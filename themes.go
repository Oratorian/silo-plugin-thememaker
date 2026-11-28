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
	listEpisodeFiles(ctx context.Context, libraryID, seriesID string) ([]episodeFile, error)
}

type themeCandidate struct {
	file  episodeFile
	intro introMarker
}

type seriesResult struct {
	status    string
	reason    string
	candidate *themeCandidate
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
	for _, entry := range series {
		if err := ctx.Err(); err != nil {
			return nil, err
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
			detail["start_seconds"] = candidate.intro.StartSeconds
			detail["end_seconds"] = candidate.intro.EndSeconds
			detail["output"] = themeName
			log.Printf("ThemeMaker %s %q: %s from %q at %.3f to %.3f seconds",
				mode, show.Title, result.status, filename, candidate.intro.StartSeconds, candidate.intro.EndSeconds)
		}
		if len(details) < 100 {
			details = append(details, detail)
		}
	}
	processed := counts["planned"] + counts["generated"] + counts["existing"] + counts["skipped"] + counts["failed"]
	log.Printf("ThemeMaker %s finished: %d planned, %d generated, %d existing, %d skipped, %d failed",
		mode, counts["planned"], counts["generated"], counts["existing"], counts["skipped"], counts["failed"])
	output := map[string]any{
		"mode": mode, "total_series": len(series), "processed_series": processed,
		"limit_reached": limitReached, "details_omitted": processed - len(details), "details": details,
	}
	for key, count := range counts {
		output[key] = count
	}
	return output, nil
}

func processSeries(ctx context.Context, client themeCatalog, libraryID string, root *os.Root, show catalogSeries, ffmpeg string) seriesResult {
	paths, err := client.seriesDirectories(ctx, libraryID, show.ID)
	if err != nil {
		return seriesResult{status: "failed", reason: err.Error()}
	}
	path, series, err := openSeriesDirectory(root, paths)
	if err != nil {
		return seriesResult{status: "skipped", reason: err.Error()}
	}
	defer series.Close()
	if exists, err := hasExistingTheme(series); err != nil {
		return seriesResult{status: "failed", reason: fmt.Sprintf("check for existing themes: %v", err)}
	} else if exists {
		return seriesResult{status: "existing", reason: "a local theme already exists"}
	}
	files, err := client.listEpisodeFiles(ctx, libraryID, show.ID)
	if err != nil {
		return seriesResult{status: "failed", reason: err.Error()}
	}
	candidate := pickIntro(files, path, series)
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

func pickIntro(files []episodeFile, directory string, series *os.Root) *themeCandidate {
	var candidates []themeCandidate
	seen := make(map[[2]int]bool)
	// Catalog versions arrive in a deterministic order. Give each episode one vote.
	for _, file := range files {
		key := [2]int{file.SeasonNumber, file.EpisodeNumber}
		if (file.EpisodeNumber > 0 && seen[key]) || !validIntro(file) || !supportedEpisodePath(file.Path) {
			continue
		}
		path, ok := localRelativePath(directory, file.Path)
		if !ok {
			continue
		}
		if info, err := lstatLocal(series, path); err != nil || !info.Mode().IsRegular() {
			continue
		}
		seen[key] = true
		candidates = append(candidates, themeCandidate{file: file, intro: *file.Intro})
	}
	if len(candidates) == 0 {
		return nil
	}
	sort.SliceStable(candidates, func(i, j int) bool {
		a := candidates[i].intro
		b := candidates[j].intro
		return a.EndSeconds-a.StartSeconds < b.EndSeconds-b.StartSeconds
	})
	return &candidates[(len(candidates)-1)/2]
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
