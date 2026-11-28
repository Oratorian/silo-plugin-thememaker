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
				switch query.Get("cursor") {
				case "":
					body = `{"items":[],"page":{"has_more":true,"next_cursor":"opaque+word="}}`
				case "opaque+word=":
					body = `{"items":[{"content_id":"episode:one","type":"episode","series_id":"series:one","season_number":1,"episode_number":2,"library_ids":["3","4"],"versions":[{"file_id":"1","library_id":"3"},{"file_id":"2","library_id":"4"}]}],"page":{"has_more":false}}`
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
			body = `{"items":[{"file_id":"2","file_path":"/media/Other/Episode.mkv","duration":100,"intro":{"start":2,"end":50}},{"file_id":"1","file_path":"/media/Show/Episode.mkv","duration":90,"intro":{"start":0,"end":20.5}}]}`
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
	files, err := client.listEpisodeFiles(t.Context(), "3", series[0].ID)
	if err != nil || len(files) != 1 {
		t.Fatalf("files = %+v, err = %v", files, err)
	}
	file := files[0]
	if file.ID != "1" || file.Path != "/media/Show/Episode.mkv" || file.DurationSeconds != 90 || file.SeasonNumber != 1 || file.EpisodeNumber != 2 {
		t.Fatalf("unexpected selected library file %+v", file)
	}
	if file.Intro == nil || file.Intro.StartSeconds != 0 || file.Intro.EndSeconds != 20.5 {
		t.Fatalf("unexpected intro %+v", file.Intro)
	}
}
