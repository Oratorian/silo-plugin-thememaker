package main

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"

	pluginv1 "github.com/Silo-Server/silo-plugin-sdk/pkg/pluginproto/silo/plugin/v1"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/structpb"
)

type pickerStateStore struct {
	values map[string][]byte
	writes int
	err    error
}

func (s *pickerStateStore) ReadInstanceState(_ context.Context, key string) ([]byte, bool, error) {
	value, found := s.values[key]
	return slices.Clone(value), found, nil
}

func (s *pickerStateStore) WriteInstanceState(_ context.Context, key string, value []byte) error {
	if s.err != nil {
		return s.err
	}
	if s.values == nil {
		s.values = make(map[string][]byte)
	}
	s.values[key] = slices.Clone(value)
	s.writes++
	return nil
}

func TestLibraryPagePreview(t *testing.T) {
	report := previewReport{
		ID: "preview", StartedAt: time.Date(2026, 11, 28, 8, 30, 0, 0, time.UTC), Status: "completed",
		Result: &previewSummary{
			Planned: 1, Skipped: 1, TotalSeries: 3, DetailsOmitted: 1,
			Details: []previewRow{
				{Title: "Show <one>", LibraryID: "tv", Status: "planned", Source: "episode01.mkv", SourcePath: "TV/Show/Season 01/episode01.mkv", StartSeconds: 12.25, EndSeconds: 47.5},
				{Title: "Show two", Status: "skipped", Reason: "No intro marker"},
			},
		},
	}
	data, err := json.Marshal(report)
	if err != nil {
		t.Fatal(err)
	}
	state := &pickerStateStore{values: map[string][]byte{previewStateKey: data}}
	page := newLibraryPage(&themeTask{})
	page.host = func() librarySelectionStore { return state }
	page.listLibraries = func(context.Context) ([]themeLibrary, error) {
		return []themeLibrary{{ID: "tv", Name: "TV & More"}}, nil
	}
	page.formKey = func() []byte { return []byte("preview-test-key") }
	starts := 0
	page.startPreview = func() error {
		starts++
		if starts > 1 {
			return status.Error(codes.AlreadyExists, "Preview is running")
		}
		return nil
	}
	call := func(method string, form url.Values, wantStatus int) *pluginv1.HandleHTTPResponse {
		t.Helper()
		response, err := page.Handle(t.Context(), &pluginv1.HandleHTTPRequest{
			Method: method,
			Path:   librariesRoute,
			Headers: map[string]string{
				"Content-Type": "application/x-www-form-urlencoded", "X-Silo-User-Id": "3",
				"X-Silo-User-Role": "admin", "X-Silo-Theme": "dark",
			},
			Body: []byte(form.Encode()),
		})
		if err != nil || int(response.GetStatusCode()) != wantStatus {
			t.Fatalf("%s /libraries: status %d, error %v, want %d", method, response.GetStatusCode(), err, wantStatus)
		}
		return response
	}

	html := string(call(http.MethodGet, nil, http.StatusOK).GetBody())
	refreshField := regexp.MustCompile(`name="refresh" value="[A-Z2-7]+"`)
	firstRefresh := refreshField.FindString(html)
	nextHTML := string(call(http.MethodGet, nil, http.StatusOK).GetBody())
	if nextRefresh := refreshField.FindString(nextHTML); firstRefresh == "" || nextRefresh == "" || firstRefresh == nextRefresh {
		t.Error("Refresh results must use a fresh URL even when the page fragment is unchanged")
	}
	for _, want := range []string{
		`href="/admin/plugins/oratorian.thememaker"`,
		`<input type="hidden" name="theme" value="dark">`,
		"Preview completed.", "Show &lt;one&gt;</strong> · TV &amp; More · planned", "TV/Show/Season 01/episode01.mkv", "12.250 to 47.500 seconds",
		"No intro marker", "This report omits details for 1 series.",
	} {
		if !strings.Contains(html, want) {
			t.Errorf("Preview page is missing %q", want)
		}
	}
	match := regexp.MustCompile(`name="form_token" value="([^"]+)"`).FindStringSubmatch(html)
	if len(match) != 2 {
		t.Fatal("Preview form is missing its form token")
	}
	call(http.MethodPost, url.Values{"action": {"preview"}}, http.StatusForbidden)
	form := url.Values{"action": {"preview"}, "form_token": {match[1]}, "library_id": {"ignored"}}
	for _, outcome := range []string{"started", "busy"} {
		response := call(http.MethodPost, form, http.StatusSeeOther)
		if got, want := response.GetHeaders()["Location"], "?preview="+outcome+"&theme=dark#preview"; got != want {
			t.Errorf("Preview redirect = %q, want %q", got, want)
		}
	}
	if starts != 2 || state.writes != 0 {
		t.Fatalf("started Preview %d times and wrote %d library selections", starts, state.writes)
	}
}

func TestLibraryPage(t *testing.T) {
	task := &themeTask{}
	legacy, err := structpb.NewStruct(map[string]any{"library_id": "anime", "api_key": "test-admin-key"})
	if err != nil {
		t.Fatal(err)
	}
	if err := task.configure(t.Context(), []*pluginv1.ConfigEntry{{Key: "thememaker", Value: legacy}}); err != nil {
		t.Fatal(err)
	}
	state := &pickerStateStore{}
	page := newLibraryPage(task)
	page.host = func() librarySelectionStore { return state }
	page.listLibraries = func(context.Context) ([]themeLibrary, error) {
		return []themeLibrary{{ID: "anime", Name: "Anime"}, {ID: "shows", Name: "Shows & <more>"}}, nil
	}
	csrfField := regexp.MustCompile(`name="form_token" value="([^"]+)"`)
	call := func(method, role, profile string, form url.Values, wantStatus int) *pluginv1.HandleHTTPResponse {
		t.Helper()
		response, err := page.Handle(t.Context(), &pluginv1.HandleHTTPRequest{
			Method: method,
			Path:   librariesRoute,
			Headers: map[string]string{
				"Content-Type": "application/x-www-form-urlencoded", "X-Silo-User-Id": "3",
				"X-Silo-User-Role": role, "X-Silo-Profile-Id": profile,
			},
			Body: []byte(form.Encode()),
		})
		if err != nil || int(response.GetStatusCode()) != wantStatus {
			t.Fatalf("%s /libraries: status %d, error %v, want %d", method, response.GetStatusCode(), err, wantStatus)
		}
		return response
	}

	call(http.MethodGet, "user", "owner", nil, http.StatusForbidden)
	pageHTML := string(call(http.MethodGet, "admin", "owner", nil, http.StatusOK).GetBody())
	if !strings.Contains(pageHTML, `value="anime" checked`) || !strings.Contains(pageHTML, "Shows &amp; &lt;more&gt;") {
		t.Fatal("picker should check the migrated library and escape display names")
	}
	match := csrfField.FindStringSubmatch(pageHTML)
	if len(match) != 2 {
		t.Fatal("picker is missing its form token")
	}
	// An API replica can validate a form issued by another process.
	replica := newLibraryPage(task)
	replica.host, replica.listLibraries = page.host, page.listLibraries
	page = replica
	form := url.Values{"form_token": {match[1]}, "library_id": {"anime", "shows"}}
	call(http.MethodPost, "user", "owner", form, http.StatusForbidden)
	call(http.MethodPost, "admin", "other", form, http.StatusForbidden)
	call(http.MethodPost, "admin", "owner", url.Values{"library_id": {"anime"}}, http.StatusForbidden)
	call(http.MethodPost, "admin", "owner", url.Values{"form_token": {match[1]}, "library_id": {"missing"}}, http.StatusBadRequest)
	if state.writes != 0 {
		t.Fatalf("rejected posts changed the selection %d times", state.writes)
	}
	state.err = errors.New("simulated state write failure")
	call(http.MethodPost, "admin", "owner", form, http.StatusServiceUnavailable)
	state.err = nil
	response := call(http.MethodPost, "admin", "owner", form, http.StatusSeeOther)
	if response.GetHeaders()["Location"] != "?saved=1" {
		t.Fatalf("save redirect = %q", response.GetHeaders()["Location"])
	}
	pageHTML = string(call(http.MethodGet, "admin", "owner", nil, http.StatusOK).GetBody())
	if !strings.Contains(pageHTML, `value="anime" checked`) || !strings.Contains(pageHTML, `value="shows" checked`) {
		t.Fatal("picker should check both saved libraries")
	}
	form.Del("library_id")
	call(http.MethodPost, "admin", "owner", form, http.StatusSeeOther)
	pageHTML = string(call(http.MethodGet, "admin", "owner", nil, http.StatusOK).GetBody())
	if strings.Contains(pageHTML, `value="anime" checked`) || strings.Contains(pageHTML, `value="shows" checked`) {
		t.Fatal("explicitly clearing the selection should override the migrated library")
	}
}
