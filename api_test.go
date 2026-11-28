package main

import (
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"testing"
)

func TestSiloClientListsSeriesAndMixedLibrariesFromPrimaryProfile(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet || r.Header.Get("Authorization") != "Bearer sa_test" {
			t.Errorf("unexpected method or API authorization on %s", r.URL.Path)
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		switch r.URL.Path {
		case "/api/v2/profiles":
			_, _ = io.WriteString(w, `{"items":[{"id":"child"},{"id":"owner","is_primary":true}]}`)
		case "/api/v2/user/libraries":
			if r.Header.Get("X-Profile-Id") != "owner" {
				t.Error("library discovery should use the same primary profile as catalog reads")
			}
			_, _ = io.WriteString(w, `{"items":[{"id":"10","name":"Mixed","type":"mixed"},{"id":"2","name":"Movies","type":"movies"},{"id":"5","name":"TV Shows","type":"series"},{"id":"6","name":"Books","type":"audiobooks"}]}`)
		default:
			t.Errorf("unexpected API request %s", r.URL)
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(server.Close)
	client, err := newSiloClient(server.URL, "sa_test")
	if err != nil {
		t.Fatal(err)
	}
	libraries, err := client.listThemeLibraries(t.Context())
	want := []themeLibrary{{ID: "10", Name: "Mixed"}, {ID: "5", Name: "TV Shows"}}
	if err != nil || !slices.Equal(libraries, want) {
		t.Fatalf("libraries = %+v, err = %v, want %+v", libraries, err, want)
	}
}

func TestSiloClientUsesStoredIntroFromSelectedLibrary(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet || r.Header.Get("Authorization") != "Bearer sa_test" {
			t.Errorf("unexpected method or API authorization on %s", r.URL.Path)
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		if r.URL.Path != "/api/v2/profiles" && r.URL.Query().Get("library_id") != "3" {
			t.Errorf("missing selected library on %s", r.URL.Path)
		}
		var body string
		switch r.URL.Path {
		case "/api/v2/profiles":
			body = `{"items":[{"id":"child"},{"id":"owner","is_primary":true}]}`
		case "/api/v2/admin/catalog/items":
			query := r.URL.Query()
			switch query.Get("type") {
			case "series":
				body = `{"items":[{"content_id":"series:one","type":"series","title":"Show","library_ids":["3"]}],"page":{"has_more":false}}`
			case "episode":
				if query.Get("include_file_paths") != "true" {
					t.Error("episode listing should request paths in bulk")
				}
				switch query.Get("cursor") {
				case "":
					body = `{"items":[],"page":{"has_more":true,"next_cursor":"opaque+word="}}`
				case "opaque+word=":
					body = `{"items":[{"content_id":"episode:outside","type":"episode","series_id":"series:one","season_number":1,"episode_number":1,"library_ids":["3"],"versions":[{"file_id":"0","library_id":"3","file_path":"/other/Show/Episode.mkv"}]},{"content_id":"episode:one","type":"episode","series_id":"series:one","season_number":1,"episode_number":2,"library_ids":["3","4"],"versions":[{"file_id":"1","library_id":"3","file_path":"/media/Show/Season 01/Episode.mkv"},{"file_id":"2","library_id":"4","file_path":"/media/Other/Episode.mkv"}]}],"page":{"has_more":false}}`
				}
			}
		case "/api/v2/catalog/items/series:one":
			if r.Header.Get("X-Profile-Id") != "owner" {
				t.Error("series details should use the primary profile")
			}
			body = `{"content_id":"series:one","type":"series","folder_paths":["/media/Show"]}`
		case "/api/v2/catalog/items/episode:one/versions":
			if r.Header.Get("X-Profile-Id") != "owner" {
				t.Error("version details should use the primary profile")
			}
			body = `{"items":[{"file_id":"2","file_path":"/media/Other/Episode.mkv","duration":100,"intro":{"start":2,"end":50}},{"file_id":"1","file_path":"/media/Show/Season 01/Episode.mkv","duration":90,"intro":{"start":0,"end":20.5}}]}`
		}
		if body == "" {
			t.Errorf("unexpected API request %s", r.URL)
			w.WriteHeader(http.StatusNotFound)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, body)
	}))
	t.Cleanup(server.Close)
	client, err := newSiloClient(server.URL, "sa_test")
	if err != nil {
		t.Fatal(err)
	}
	series, err := client.listSeries(t.Context(), "3")
	if err != nil || len(series) != 1 || series[0].ID != "series:one" || series[0].Title != "Show" {
		t.Fatalf("series = %+v, err = %v", series, err)
	}
	dirs, err := client.seriesDirectories(t.Context(), "3", series[0].ID)
	if err != nil || len(dirs) != 1 || dirs[0] != "/media/Show" {
		t.Fatalf("directories = %v, err = %v", dirs, err)
	}
	paths, err := client.episodePaths(t.Context(), "3", series[0].ID)
	if err != nil || !slices.Equal(paths, []string{"/other/Show/Episode.mkv", "/media/Show/Season 01/Episode.mkv"}) {
		t.Fatalf("selected library episode paths = %v, err = %v", paths, err)
	}
	var files []episodeFile
	err = client.visitEpisodeFiles(t.Context(), "3", series[0].ID, func(path string) bool {
		return path == "/media/Show/Season 01/Episode.mkv"
	}, func(versions []episodeFile) bool {
		files = append(files, versions...)
		return true
	})
	if err != nil || len(files) != 1 {
		t.Fatalf("files = %+v, err = %v", files, err)
	}
	file := files[0]
	if file.ID != "1" || file.Path != "/media/Show/Season 01/Episode.mkv" || file.DurationSeconds != 90 || file.SeasonNumber != 1 || file.EpisodeNumber != 2 {
		t.Fatalf("unexpected selected library file %+v", file)
	}
	if file.Intro == nil || file.Intro.StartSeconds != 0 || file.Intro.EndSeconds != 20.5 {
		t.Fatalf("unexpected intro %+v", file.Intro)
	}
}

func TestSiloClientFallsBackWhenBulkPathsAreUnavailable(t *testing.T) {
	var includePaths []string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/v2/admin/catalog/items":
			includePaths = append(includePaths, r.URL.Query().Get("include_file_paths"))
			if r.URL.Query().Has("include_file_paths") {
				w.WriteHeader(http.StatusUnprocessableEntity)
				return
			}
			_, _ = io.WriteString(w, `{"items":[{"content_id":"episode:one","type":"episode","series_id":"series:one","library_ids":["3"],"versions":[{"file_id":"1","library_id":"3"}]}],"page":{"has_more":false}}`)
		case "/api/v2/profiles":
			_, _ = io.WriteString(w, `{"items":[{"id":"owner","is_primary":true}]}`)
		case "/api/v2/catalog/items/episode:one/versions":
			_, _ = io.WriteString(w, `{"items":[{"file_id":"1","file_path":"/media/Show/Season 01/Episode.mkv","duration":90,"intro":{"start":0,"end":20.5}}]}`)
		default:
			t.Errorf("unexpected API request %s", r.URL)
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(server.Close)
	client, err := newSiloClient(server.URL, "sa_test")
	if err != nil {
		t.Fatal(err)
	}
	paths, err := client.episodePaths(t.Context(), "3", "series:one")
	if err != nil || paths != nil || !slices.Equal(includePaths, []string{"true", ""}) {
		t.Fatalf("expected older catalog fallback, got paths = %v, queries = %v, err = %v", paths, includePaths, err)
	}
	var files []episodeFile
	err = client.visitEpisodeFiles(t.Context(), "3", "series:one", func(string) bool { return false }, func(versions []episodeFile) bool {
		files = append(files, versions...)
		return false
	})
	if err != nil || len(files) != 1 || files[0].Intro == nil {
		t.Fatalf("stored intro unavailable after fallback: files = %v, err = %v", files, err)
	}
}
