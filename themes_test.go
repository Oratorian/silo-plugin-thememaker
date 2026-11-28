package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"testing"
)

type rateLimitedThemeCatalog struct {
	themeCatalog
	checked int
}

func (c *rateLimitedThemeCatalog) listSeries(_ context.Context, _ string) ([]catalogSeries, error) {
	return []catalogSeries{{ID: "one"}, {ID: "two"}, {ID: "three"}}, nil
}

func (c *rateLimitedThemeCatalog) seriesDirectories(_ context.Context, _, id string) ([]string, error) {
	c.checked++
	if id == "one" {
		return nil, errors.New("folder unavailable")
	}
	return nil, &siloRateLimitError{Attempts: 4}
}

func TestThemeRunKeepsPartialProgressAfterRateLimit(t *testing.T) {
	catalog := &rateLimitedThemeCatalog{}
	report, err := runThemes(t.Context(), catalog, []string{"library"}, 1, nil, "preview", "")
	var throttle *siloRateLimitError
	if !errors.As(err, &throttle) || catalog.checked != 2 || report["processed_series"] != 2 || report["total_series"] != 3 {
		t.Fatalf("expected a partial report without querying the last series: checked = %d, report = %v, err = %v", catalog.checked, report, err)
	}
}

type sampleEpisodeCatalog struct {
	themeCatalog
	files   []episodeFile
	visited int
}

func (c *sampleEpisodeCatalog) visitEpisodeFiles(_ context.Context, _, _ string, _ func(string) bool, visit func([]episodeFile) bool) error {
	for _, file := range c.files {
		c.visited++
		if !visit([]episodeFile{file}) {
			break
		}
	}
	return nil
}

func TestPickIntroKeepsSearchingNestedEpisodesUntilSampleIsFull(t *testing.T) {
	directory := t.TempDir()
	root, err := os.OpenRoot(directory)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = root.Close() })
	catalog := &sampleEpisodeCatalog{}
	for i := range 12 {
		season := "Season 01"
		if i >= 2 {
			season = "Season 02"
		}
		path := filepath.Join(directory, season, "Disc 1", fmt.Sprintf("episode-%02d.mkv", i))
		if err := os.MkdirAll(filepath.Dir(path), 0755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, nil, 0600); err != nil {
			t.Fatal(err)
		}
		file := episodeFile{Path: path}
		if i >= 2 {
			file.Intro = &introMarker{StartSeconds: 1, EndSeconds: float64(10 + i)}
		}
		catalog.files = append(catalog.files, file)
	}
	candidate, err := pickIntro(t.Context(), catalog, "library", "show", directory, root)
	if err != nil || candidate == nil {
		t.Fatalf("no candidate from Season 02: %v", err)
	}
	if catalog.visited != 2+introSampleSize || filepath.Base(candidate.file.Path) != "episode-05.mkv" {
		t.Fatalf("visited %d episodes and selected %q", catalog.visited, candidate.file.Path)
	}
}
