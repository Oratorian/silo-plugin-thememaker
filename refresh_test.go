package main

import (
	"testing"
	"time"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

func TestRefreshRejectsAnUnselectedLibrary(t *testing.T) {
	task := &themeTask{
		lifetime: t.Context(),
		settings: settings{serverURL: "http://silo.example", apiKey: "test-key", mediaRoot: t.TempDir(), legacyLibraryID: "old-library"},
	}
	store := &pickerStateStore{values: map[string][]byte{librarySelectionKey: []byte(`["anime"]`)}}
	if _, _, err := task.findRefreshChoices(t.Context(), store, "old-library", "Show"); status.Code(err) != codes.InvalidArgument {
		t.Fatalf("search accepted a library outside the saved selection: %v", err)
	}
	if err := task.startRefresh(t.Context(), store, "old-library", "show-id"); status.Code(err) != codes.InvalidArgument {
		t.Fatalf("refresh accepted a library outside the saved selection: %v", err)
	}
	if task.activeRun != nil || store.writes != 0 {
		t.Fatal("an invalid refresh should not start a task or save a report")
	}
}

func TestRefreshReportKeepsTheActiveJob(t *testing.T) {
	store := &pickerStateStore{}
	first := refreshReport{ID: "first", StartedAt: time.Now(), Status: "running"}
	if err := publishRefreshReport(t.Context(), store, first, false); err != nil {
		t.Fatal(err)
	}
	second := refreshReport{ID: "second", StartedAt: time.Now(), Status: "running"}
	if err := publishRefreshReport(t.Context(), store, second, false); status.Code(err) != codes.AlreadyExists {
		t.Fatalf("a second job should not replace an active refresh: %v", err)
	}
	second.Status = "completed"
	if err := publishRefreshReport(t.Context(), store, second, true); err != nil {
		t.Fatal(err)
	}
	report, err := readRefreshReport(t.Context(), store)
	if err != nil || report == nil || report.ID != first.ID || report.Status != "running" {
		t.Fatalf("a different job overwrote the active report: %+v, %v", report, err)
	}
	first.Status, first.Title = "completed", "Selected Show"
	if err := publishRefreshReport(t.Context(), store, first, true); err != nil {
		t.Fatal(err)
	}
	report, err = readRefreshReport(t.Context(), store)
	if err != nil || report == nil || report.ID != first.ID || report.Title != first.Title || report.Status != "completed" {
		t.Fatalf("the active job did not save its result: %+v, %v", report, err)
	}
}
