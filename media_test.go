package main

import (
	"os"
	"path/filepath"
	"testing"
)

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
