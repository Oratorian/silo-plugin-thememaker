package main

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/Silo-Server/silo-plugin-sdk/pkg/pluginsdk/runtimehost"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

type previewMemoryStore struct {
	data      []byte
	updateErr error
}

func (s *previewMemoryStore) ReadInstanceState(_ context.Context, key string) ([]byte, bool, error) {
	if key != previewStateKey {
		return nil, false, nil
	}
	return s.data, s.data != nil, nil
}

func (s *previewMemoryStore) WriteInstanceState(_ context.Context, _ string, data []byte) error {
	s.data = data
	return nil
}

func (s *previewMemoryStore) UpdateInstanceState(ctx context.Context, key string, update func([]byte, bool) ([]byte, error)) error {
	if s.updateErr != nil {
		return s.updateErr
	}
	current, found, err := s.ReadInstanceState(ctx, key)
	if err != nil {
		return err
	}
	next, err := update(current, found)
	if err != nil {
		return err
	}
	return s.WriteInstanceState(ctx, key, next)
}

func TestPreviewPublishesFinalReportOnUnversionedHost(t *testing.T) {
	ctx := t.Context()
	store := &previewMemoryStore{updateErr: runtimehost.ErrInstanceStateUnversioned}
	report, err := beginPreview(ctx, store)
	if err != nil || report == nil {
		t.Fatalf("begin Preview = %#v, %v", report, err)
	}
	if current, err := readPreviewReport(ctx, store); err != nil || current != nil {
		t.Fatalf("unversioned host stored a running snapshot: %#v, %v", current, err)
	}
	if err := completePreview(ctx, store, report, nil, status.Error(codes.FailedPrecondition, "Configure the Silo URL")); err != nil {
		t.Fatal(err)
	}
	current, err := readPreviewReport(ctx, store)
	if err != nil || current == nil || current.Status != "failed" || current.Error != "Configure the Silo URL" {
		t.Fatalf("final Preview = %#v, %v", current, err)
	}
}

func TestPreviewCompletionPreservesLatestRun(t *testing.T) {
	ctx := t.Context()
	store := &previewMemoryStore{}
	if got, err := readPreviewReport(ctx, store); err != nil || got != nil {
		t.Fatalf("initial preview = %#v, %v", got, err)
	}
	first, err := beginPreview(ctx, store)
	if err != nil {
		t.Fatal(err)
	}
	last, err := beginPreview(ctx, store)
	if err != nil {
		t.Fatal(err)
	}
	if err := completePreview(ctx, store, first, nil, status.Error(codes.Internal, "old failure")); err != nil {
		t.Fatal(err)
	}
	current, err := readPreviewReport(ctx, store)
	if err != nil || current == nil || current.ID != last.ID || current.Status != "running" {
		t.Fatalf("current preview = %#v, %v", current, err)
	}
	output := map[string]any{
		"planned": 1, "total_series": 2, "details_omitted": 1,
		"details": []any{map[string]any{"title": "Test show", "status": "planned", "source": "Episode.mkv", "start_seconds": 0, "end_seconds": 11.25}},
	}
	if err := completePreview(ctx, store, last, output, nil); err != nil {
		t.Fatal(err)
	}
	current, err = readPreviewReport(ctx, store)
	if err != nil || current == nil || current.Result == nil || current.Status != "completed" || current.FinishedAt.IsZero() {
		t.Fatalf("completed preview = %#v, %v", current, err)
	}
	if current.Result.Planned != 1 || current.Result.TotalSeries != 2 || current.Result.DetailsOmitted != 1 || len(current.Result.Details) != 1 {
		t.Fatalf("preview summary = %#v", current.Result)
	}
	row := current.Result.Details[0]
	if row.Source != "Episode.mkv" || row.StartSeconds != 0 || row.EndSeconds != 11.25 {
		t.Fatalf("preview row = %#v", row)
	}
}

func TestPreviewStateLimitAndStalledRun(t *testing.T) {
	store := &previewMemoryStore{}
	ctx := t.Context()
	report := &previewReport{ID: "example", StartedAt: time.Now().Add(-previewRunTimeout - 2*time.Minute), Status: "running"}
	data, err := json.Marshal(report)
	if err != nil {
		t.Fatal(err)
	}
	store.data = data
	current, err := readPreviewReport(ctx, store)
	if err != nil || current == nil || current.Status != "failed" || current.Error == "" {
		t.Fatalf("stalled preview = %#v, %v", current, err)
	}
	report.Status = "completed"
	report.Result = &previewSummary{TotalSeries: 100, Details: make([]previewRow, 100)}
	for index := range report.Result.Details {
		report.Result.Details[index].Reason = strings.Repeat("<", 10000)
	}
	data, err = encodePreviewReport(report)
	if err != nil || len(data) > runtimehost.MaxInstanceStateValueBytes {
		t.Fatalf("saved preview size = %d, %v", len(data), err)
	}
	if got := report.Result; got.DetailsOmitted == 0 || len(got.Details) == 0 || got.DetailsOmitted+len(got.Details) != 100 {
		t.Fatalf("saved preview rows = %d, omitted = %d", len(got.Details), got.DetailsOmitted)
	}
}
