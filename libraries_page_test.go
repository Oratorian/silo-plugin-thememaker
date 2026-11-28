package main

import (
	"context"
	"errors"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"strings"
	"testing"

	pluginv1 "github.com/Silo-Server/silo-plugin-sdk/pkg/pluginproto/silo/plugin/v1"
	"google.golang.org/protobuf/types/known/structpb"
)

type pickerStateStore struct {
	value  []byte
	writes int
	err    error
}

func (s *pickerStateStore) ReadInstanceState(context.Context, string) ([]byte, bool, error) {
	return slices.Clone(s.value), s.value != nil, nil
}

func (s *pickerStateStore) WriteInstanceState(_ context.Context, _ string, value []byte) error {
	if s.err != nil {
		return s.err
	}
	s.value = slices.Clone(value)
	s.writes++
	return nil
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
