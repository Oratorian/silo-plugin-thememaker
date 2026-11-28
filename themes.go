package main

import (
	"context"
	"errors"
	"fmt"
	"log"
	"math"
	"os"
	"path/filepath"
	"sort"
)

type themeCatalog interface {
	listSeries(ctx context.Context, libraryID string) ([]catalogSeries, error)
	seriesDirectories(ctx context.Context, libraryID, seriesID string) ([]string, error)
	episodePaths(ctx context.Context, libraryID, seriesID string) ([]string, error)
	visitEpisodeFiles(ctx context.Context, libraryID, seriesID string, usePath func(string) bool, visit func([]episodeFile) bool) error
}

type themeCandidate struct {
	file  episodeFile
	intro introMarker
}

type seriesResult struct {
	status     string
	reason     string
	candidate  *themeCandidate
	requestErr error
}

func runThemes(ctx context.Context, client themeCatalog, libraryIDs []string, maxThemes int, root *os.Root, mode, ffmpeg string) (map[string]any, error) {
	type librarySeries struct {
		libraryID string
		show      catalogSeries
	}
	var series []librarySeries
	for _, id := range libraryIDs {
		shows, err := client.listSeries(ctx, id)
		if err != nil {
			return nil, fmt.Errorf("list TV series in library %q: %w", id, err)
		}
		for _, show := range shows {
			series = append(series, librarySeries{libraryID: id, show: show})
		}
	}
	counts := map[string]int{"planned": 0, "generated": 0, "existing": 0, "skipped": 0, "failed": 0}
	details := []any{}
	limitReached := false
	var runErr error
	for _, entry := range series {
		if err := ctx.Err(); err != nil {
			runErr = err
			break
		}
		if mode == "generate" && counts["generated"] >= maxThemes {
			limitReached = true
			break
		}
		show := entry.show
		result := processSeries(ctx, client, entry.libraryID, root, show, ffmpeg)
		counts[result.status]++
		detail := map[string]any{"library_id": entry.libraryID, "series_id": show.ID, "title": show.Title, "status": result.status}
		if result.reason != "" {
			detail["reason"] = result.reason
			log.Printf("ThemeMaker %s %q: %s (%s)", mode, show.Title, result.status, result.reason)
		}
		if candidate := result.candidate; candidate != nil {
			filename := filepath.Base(candidate.file.Path)
			detail["source"] = filename
			if relative, ok := localRelativePath(root.Name(), candidate.file.Path); ok {
				detail["source_path"] = filepath.ToSlash(relative)
			}
			detail["start_seconds"] = candidate.intro.StartSeconds
			detail["end_seconds"] = candidate.intro.EndSeconds
			detail["output"] = themeName
			log.Printf("ThemeMaker %s %q: %s from %q at %.3f to %.3f seconds",
				mode, show.Title, result.status, filename, candidate.intro.StartSeconds, candidate.intro.EndSeconds)
		}
		if len(details) < 100 {
			details = append(details, detail)
		}
		var rateLimit *siloRateLimitError
		if errors.As(result.requestErr, &rateLimit) {
			runErr = result.requestErr
			break
		}
	}
	processed := counts["planned"] + counts["generated"] + counts["existing"] + counts["skipped"] + counts["failed"]
	var rateLimit *siloRateLimitError
	if errors.As(runErr, &rateLimit) {
		runErr = fmt.Errorf("Silo kept rate-limiting ThemeMaker after %d of %d series. %w", processed, len(series), runErr)
	}
	log.Printf("ThemeMaker %s finished: %d planned, %d generated, %d existing, %d skipped, %d failed",
		mode, counts["planned"], counts["generated"], counts["existing"], counts["skipped"], counts["failed"])
	output := map[string]any{
		"mode": mode, "total_series": len(series), "processed_series": processed,
		"limit_reached": limitReached, "details_omitted": processed - len(details), "details": details,
	}
	for key, count := range counts {
		output[key] = count
	}
	return output, runErr
}

func processSeries(ctx context.Context, client themeCatalog, libraryID string, root *os.Root, show catalogSeries, ffmpeg string) seriesResult {
	paths, episodePaths, err := catalogSeriesPaths(ctx, client, libraryID, show.ID)
	if err != nil {
		return catalogFailure(err)
	}
	path, series, err := openSeriesDirectory(root, paths, episodePaths, show.Title)
	if err != nil {
		return seriesResult{status: "skipped", reason: err.Error()}
	}
	defer series.Close()
	if exists, err := hasExistingTheme(series); err != nil {
		return seriesResult{status: "failed", reason: fmt.Sprintf("check for existing themes: %v", err)}
	} else if exists {
		return seriesResult{status: "existing", reason: "a local theme already exists"}
	}
	candidate, err := pickIntro(ctx, client, libraryID, show.ID, path, series)
	if err != nil {
		return catalogFailure(err)
	}
	if candidate == nil {
		return seriesResult{status: "skipped", reason: "no supported local episode with a usable intro marker"}
	}
	if ffmpeg == "" {
		return seriesResult{status: "planned", candidate: candidate}
	}
	if err := writeTheme(ctx, ffmpeg, candidate.file.Path, series, candidate.intro); errors.Is(err, errThemeExists) {
		return seriesResult{status: "existing", reason: err.Error()}
	} else if err != nil {
		return seriesResult{status: "failed", reason: err.Error(), candidate: candidate}
	}
	return seriesResult{status: "generated", candidate: candidate}
}

func catalogSeriesPaths(ctx context.Context, client themeCatalog, libraryID, seriesID string) ([]string, []string, error) {
	paths, err := client.seriesDirectories(ctx, libraryID, seriesID)
	if err != nil {
		return nil, nil, err
	}
	episodePaths, err := client.episodePaths(ctx, libraryID, seriesID)
	return paths, episodePaths, err
}

func catalogFailure(err error) seriesResult {
	return seriesResult{status: "failed", reason: err.Error(), requestErr: err}
}

const introSampleSize = 7

func pickIntro(ctx context.Context, client themeCatalog, libraryID, seriesID, directory string, series *os.Root) (*themeCandidate, error) {
	var candidates []themeCandidate
	usePath := func(path string) bool {
		if !supportedEpisodePath(path) {
			return false
		}
		relative, ok := localRelativePath(directory, path)
		if !ok {
			return false
		}
		info, err := lstatLocal(series, relative)
		return err == nil && info.Mode().IsRegular()
	}
	// Use one version per episode and stop once there are enough valid clips for the median.
	err := client.visitEpisodeFiles(ctx, libraryID, seriesID, usePath, func(files []episodeFile) bool {
		for _, file := range files {
			if validIntro(file) && usePath(file.Path) {
				candidates = append(candidates, themeCandidate{file: file, intro: *file.Intro})
				break
			}
		}
		return len(candidates) < introSampleSize
	})
	if err != nil || len(candidates) == 0 {
		return nil, err
	}
	sort.SliceStable(candidates, func(i, j int) bool {
		a := candidates[i].intro
		b := candidates[j].intro
		return a.EndSeconds-a.StartSeconds < b.EndSeconds-b.StartSeconds
	})
	return &candidates[(len(candidates)-1)/2], nil
}

func validIntro(file episodeFile) bool {
	if file.Intro == nil {
		return false
	}
	start, end := file.Intro.StartSeconds, file.Intro.EndSeconds
	length := end - start
	return !math.IsNaN(start) && !math.IsNaN(end) && start >= 0 && length >= 5 && length <= 180 &&
		(file.DurationSeconds <= 0 || end <= file.DurationSeconds)
}
