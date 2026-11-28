package main

import (
	"context"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"testing"
)

func TestPublishRefreshedThemePreservesPreviousMP3AndCuratedAudio(t *testing.T) {
	series, err := os.OpenRoot(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer series.Close()
	if err := series.Mkdir("theme-music", 0755); err != nil {
		t.Fatal(err)
	}
	for _, file := range []struct{ path, contents string }{
		{themeName, "previous theme"},
		{"theme.flac", "curated theme"},
		{filepath.Join("theme-music", "theme.mp3"), "curated folder theme"},
		{".stage.tmp", "new theme"},
	} {
		if err := series.WriteFile(file.path, []byte(file.contents), 0644); err != nil {
			t.Fatal(err)
		}
	}
	if err := series.Chmod(themeName, 0600); err != nil {
		t.Fatal(err)
	}
	original, err := refreshTarget(series)
	if err != nil {
		t.Fatal(err)
	}
	if err := publishRefreshedTheme(t.Context(), series, original, ".stage.tmp"); err != nil {
		t.Fatal(err)
	}
	replacement, err := refreshTarget(series)
	if err != nil {
		t.Fatal(err)
	}
	if replacement.Mode().Perm() != original.Mode().Perm() {
		t.Fatalf("theme mode = %o, original mode = %o", replacement.Mode().Perm(), original.Mode().Perm())
	}
	backups, err := fs.Glob(series.FS(), ".thememaker-previous-*.mp3.bak")
	if err != nil || len(backups) != 1 {
		t.Fatalf("backup files = %v, err = %v", backups, err)
	}
	for _, file := range []struct{ path, contents string }{
		{themeName, "new theme"},
		{backups[0], "previous theme"},
		{"theme.flac", "curated theme"},
		{filepath.Join("theme-music", "theme.mp3"), "curated folder theme"},
	} {
		got, err := series.ReadFile(file.path)
		if err != nil || string(got) != file.contents {
			t.Errorf("%s = %q, err = %v; want %q", file.path, got, err, file.contents)
		}
	}
}

func TestPublishRefreshedThemeRefusesRemovedOrReplacedTarget(t *testing.T) {
	for _, change := range []struct {
		name     string
		replace  bool
		expected error
	}{
		{"removed", false, errRefreshThemeUnavailable},
		{"replaced", true, errRefreshThemeChanged},
	} {
		t.Run(change.name, func(t *testing.T) {
			series, err := os.OpenRoot(t.TempDir())
			if err != nil {
				t.Fatal(err)
			}
			defer series.Close()
			if err := series.WriteFile(themeName, []byte("old"), 0644); err != nil {
				t.Fatal(err)
			}
			original, err := refreshTarget(series)
			if err != nil {
				t.Fatal(err)
			}
			if err := series.WriteFile(".stage.tmp", []byte("new"), 0644); err != nil {
				t.Fatal(err)
			}
			if err := series.Remove(themeName); err != nil {
				t.Fatal(err)
			}
			if change.replace {
				if err := series.WriteFile(themeName, []byte("separately replaced theme"), 0644); err != nil {
					t.Fatal(err)
				}
			}
			if err := publishRefreshedTheme(t.Context(), series, original, ".stage.tmp"); !errors.Is(err, change.expected) {
				t.Fatalf("publish returned %v, want %v", err, change.expected)
			}
			got, err := series.ReadFile(themeName)
			if change.replace {
				if err != nil || string(got) != "separately replaced theme" {
					t.Fatalf("replaced theme = %q, err = %v", got, err)
				}
			} else if !errors.Is(err, fs.ErrNotExist) {
				t.Fatalf("removed theme should stay absent: %v", err)
			}
			backups, err := fs.Glob(series.FS(), ".thememaker-previous-*.mp3.bak")
			if err != nil || len(backups) != 0 {
				t.Fatalf("backup files = %v, err = %v", backups, err)
			}
		})
	}
}

func TestRefreshThemeLeavesExistingThemeWhenEncodingCannotStart(t *testing.T) {
	series, err := os.OpenRoot(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer series.Close()
	if err := series.WriteFile("theme.m4a", []byte("curated"), 0644); err != nil {
		t.Fatal(err)
	}
	if canRefresh, err := refreshableTheme(series); err != nil || canRefresh {
		t.Fatalf("curated alternate theme was offered for refresh: %t, %v", canRefresh, err)
	}
	if err := series.WriteFile(themeName, []byte("original"), 0644); err != nil {
		t.Fatal(err)
	}
	if canRefresh, err := refreshableTheme(series); err != nil || !canRefresh {
		t.Fatalf("flat MP3 was not offered for refresh: %t, %v", canRefresh, err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if err := refreshTheme(ctx, ".missing-ffmpeg", ".input.mkv", series, introMarker{StartSeconds: 1, EndSeconds: 5}); !errors.Is(err, context.Canceled) {
		t.Fatalf("refresh returned %v, want context cancellation", err)
	}
	got, err := series.ReadFile(themeName)
	if err != nil || string(got) != "original" {
		t.Fatalf("theme = %q, err = %v", got, err)
	}
	privateFiles, err := fs.Glob(series.FS(), ".thememaker-*")
	if err != nil || len(privateFiles) != 0 {
		t.Fatalf("private files = %v, err = %v", privateFiles, err)
	}
}

func TestSeriesDirectoryUsesSelectedLibraryAndSeasonLayout(t *testing.T) {
	tests := []struct {
		name     string
		title    string
		paths    []string
		episodes []string
		want     string
	}{
		{
			name:     "reported parent with descendant hints",
			paths:    []string{"TV/Show/Saison 01/Disc 1", "TV/Show/Custom/Season 02", "TV/Show"},
			episodes: []string{"TV/Show/Saison 01/Disc 1/a.mkv", "TV/Show/Custom/Season 02/b.mkv"},
			want:     "TV/Show",
		},
		{
			name:     "sibling season folders without reported parent",
			title:    "Translated Show Name",
			paths:    []string{"TV/Show/Staffel 01/Disc 1", "TV/Show/S02", "TV/Show/Specials"},
			episodes: []string{"TV/Show/Staffel 01/Disc 1/a.mkv", "TV/Show/S02/b.mkv", "TV/Show/Specials/c.mkv"},
			want:     "TV/Show",
		},
		{
			name:     "reported copies narrowed to selected-library evidence",
			paths:    []string{"Archive/Show/Season 01", "TV/Show/Season 01"},
			episodes: []string{"TV/Show/Season 01/Episode.mkv"},
			want:     "TV/Show",
		},
		{
			name:  "older Silo without per-file paths and with a tagged show folder",
			paths: []string{"Show (2016) {tvdb-123}/Season 01/Disc 1"},
			want:  "Show (2016) {tvdb-123}",
		},
		{
			name:     "show actually named Specials stays under its TV library",
			title:    "SPECIALS",
			paths:    []string{"TV/Specials", "TV/Specials/Season 01"},
			episodes: []string{"TV/Specials/Season 01/a.mkv"},
			want:     "TV/Specials",
		},
		{
			name:     "a disc folder can identify a show actually named Season 01",
			title:    "Season 01",
			paths:    []string{"TV/Season 01/Disc 1"},
			episodes: []string{"TV/Season 01/Disc 1/a.mkv"},
			want:     "TV/Season 01",
		},
		{
			name:     "a similar sibling does not move a literal show into the library folder",
			title:    "Season 01",
			paths:    []string{"TV/Season 01", "TV/Season 02"},
			episodes: []string{"TV/Season 01/a.mkv", "TV/Season 02/b.mkv"},
		},
		{
			name:     "unverified season folder does not grant ownership of the parent",
			paths:    []string{"TV/Season 01"},
			episodes: []string{"TV/Season 01/a.mkv"},
		},
		{
			name:     "sibling discs are not distinct season branches",
			paths:    []string{"TV/Season 01/Disc 1", "TV/Season 01/Disc 2"},
			episodes: []string{"TV/Season 01/Disc 1/a.mkv", "TV/Season 01/Disc 2/b.mkv"},
		},
		{
			name:     "independent copies stay ambiguous",
			paths:    []string{"TV/Show/Season 01", "TV/Show (2024)/Season 01"},
			episodes: []string{"TV/Show/Season 01/a.mkv", "TV/Show (2024)/Season 01/b.mkv"},
		},
		{
			name:     "never use the configured media root as the series folder",
			paths:    []string{"Season 01", "S02"},
			episodes: []string{"Season 01/a.mkv", "S02/b.mkv"},
		},
		{
			name:     "ignore unrelated catalog hints",
			paths:    []string{"TV/Show/Season 01"},
			episodes: []string{"TV/Another Show/Season 01/a.mkv"},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			root, err := os.OpenRoot(t.TempDir())
			if err != nil {
				t.Fatal(err)
			}
			defer root.Close()
			var paths []string
			for _, name := range tt.paths {
				path := filepath.Join(root.Name(), name)
				if err := os.MkdirAll(path, 0755); err != nil {
					t.Fatal(err)
				}
				paths = append(paths, path)
			}
			var episodes []string
			for _, name := range tt.episodes {
				episodes = append(episodes, filepath.Join(root.Name(), name))
			}
			title := tt.title
			if title == "" {
				title = "Show"
			}
			path, directory, err := openSeriesDirectory(root, paths, episodes, title)
			if directory != nil {
				defer directory.Close()
			}
			if tt.want == "" {
				if err == nil {
					t.Fatalf("unexpected series directory %q", path)
				}
				return
			}
			if want := filepath.Join(root.Name(), tt.want); err != nil || path != want {
				t.Fatalf("series directory = %q, err = %v; want %q", path, err, want)
			}
		})
	}
}

func TestSeriesDirectoryCanReadCatalogEpisodeBelowSeasonFolder(t *testing.T) {
	root, err := os.OpenRoot(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer root.Close()
	seriesPath := filepath.Join(root.Name(), "TV", "Show")
	episodePath := filepath.Join(seriesPath, "Season 03", "Disc 2", "1080p", "Episode.mkv")
	if err := os.MkdirAll(filepath.Dir(episodePath), 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(episodePath, nil, 0644); err != nil {
		t.Fatal(err)
	}
	path, series, err := openSeriesDirectory(root, []string{seriesPath}, []string{episodePath}, "Show")
	if err != nil {
		t.Fatal(err)
	}
	defer series.Close()
	relative, ok := localRelativePath(path, episodePath)
	if !ok {
		t.Fatalf("nested episode isn't inside %q", path)
	}
	if info, err := lstatLocal(series, relative); err != nil || !info.Mode().IsRegular() {
		t.Fatalf("could not open nested catalog episode: %v", err)
	}
}

func TestSeasonFallbackDoesNotPromoteSymlink(t *testing.T) {
	path := t.TempDir()
	showDirectory := filepath.Join(path, "Show")
	if err := os.Mkdir(showDirectory, 0755); err != nil {
		t.Fatal(err)
	}
	season := filepath.Join(showDirectory, "Season 01")
	if err := os.Symlink(t.TempDir(), season); err != nil {
		t.Skipf("symlink fixture unavailable: %v", err)
	}
	root, err := os.OpenRoot(path)
	if err != nil {
		t.Fatal(err)
	}
	defer root.Close()
	if path, directory, err := openSeriesDirectory(root, []string{season}, []string{filepath.Join(season, "Episode.mkv")}, "Show"); err == nil {
		directory.Close()
		t.Fatalf("promoted unsafe season to %q", path)
	}
}
