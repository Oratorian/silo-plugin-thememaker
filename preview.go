package main

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/Silo-Server/silo-plugin-sdk/pkg/pluginsdk/runtimehost"
	"google.golang.org/grpc/status"
)

const previewStateKey = "last_preview"
const previewRunTimeout = 30 * time.Minute

type previewStateStore interface {
	librarySelectionStore
	UpdateInstanceState(ctx context.Context, key string, update func(current []byte, found bool) ([]byte, error)) error
}

type previewReport struct {
	ID          string          `json:"id"`
	StartedAt   time.Time       `json:"started_at"`
	FinishedAt  time.Time       `json:"finished_at,omitempty"`
	Status      string          `json:"status"`
	Error       string          `json:"error,omitempty"`
	Result      *previewSummary `json:"result,omitempty"`
	unversioned bool
}

type previewSummary struct {
	Planned         int          `json:"planned"`
	Existing        int          `json:"existing"`
	Skipped         int          `json:"skipped"`
	Failed          int          `json:"failed"`
	TotalSeries     int          `json:"total_series"`
	ProcessedSeries int          `json:"processed_series"`
	DetailsOmitted  int          `json:"details_omitted"`
	Details         []previewRow `json:"details"`
}

type previewRow struct {
	Title        string  `json:"title"`
	LibraryID    string  `json:"library_id"`
	SeriesID     string  `json:"series_id"`
	Status       string  `json:"status"`
	Reason       string  `json:"reason,omitempty"`
	Source       string  `json:"source,omitempty"`
	SourcePath   string  `json:"source_path,omitempty"`
	StartSeconds float64 `json:"start_seconds,omitempty"`
	EndSeconds   float64 `json:"end_seconds,omitempty"`
}

var errPreviewSuperseded = errors.New("a later preview has already been recorded")

func beginPreview(ctx context.Context, store previewStateStore) (*previewReport, error) {
	if store == nil {
		return nil, errors.New("Silo's plugin state service is unavailable")
	}
	report := &previewReport{ID: rand.Text(), StartedAt: time.Now().UTC(), Status: "running"}
	data, err := json.Marshal(report)
	if err != nil {
		return nil, err
	}
	err = store.UpdateInstanceState(ctx, previewStateKey, func(current []byte, found bool) ([]byte, error) {
		if found {
			// A new Preview can replace a damaged report. A delayed write cannot
			// replace the newer report from another Silo API server.
			previous, err := decodePreviewReport(current)
			if err == nil && previous.StartedAt.After(report.StartedAt) {
				return nil, errPreviewSuperseded
			}
		}
		return data, nil
	})
	if errors.Is(err, runtimehost.ErrInstanceStateUnversioned) {
		// Older hosts can publish a final report without replacing it with a
		// running snapshot that a different API node may be unable to finish.
		report.unversioned = true
		return report, nil
	}
	if err != nil && !errors.Is(err, errPreviewSuperseded) {
		return nil, err
	}
	return report, nil
}

func completePreview(ctx context.Context, store previewStateStore, report *previewReport, output map[string]any, runErr error) error {
	if report == nil {
		return nil
	}
	result := *report
	result.FinishedAt = time.Now().UTC()
	switch {
	case runErr != nil:
		result.Status = "failed"
		result.Error = clipPreviewText(status.Convert(runErr).Message(), 1024)
	case output["status"] == "no_libraries":
		result.Status = "no_libraries"
	default:
		result.Status = "completed"
	}
	if output != nil && (result.Status == "completed" || output["total_series"] != nil) {
		data, err := json.Marshal(output)
		if err != nil {
			return fmt.Errorf("encode Preview results: %w", err)
		}
		var summary previewSummary
		if err := json.Unmarshal(data, &summary); err != nil {
			return fmt.Errorf("read Preview results: %w", err)
		}
		result.Result = &summary
	}
	data, err := encodePreviewReport(&result)
	if err != nil {
		return err
	}
	if report.unversioned {
		return store.WriteInstanceState(ctx, previewStateKey, data)
	}
	err = store.UpdateInstanceState(ctx, previewStateKey, func(current []byte, found bool) ([]byte, error) {
		if !found {
			return nil, errPreviewSuperseded
		}
		latest, err := decodePreviewReport(current)
		if err != nil {
			return nil, err
		}
		if latest.ID != report.ID || latest.Status != "running" {
			return nil, errPreviewSuperseded
		}
		return data, nil
	})
	if errors.Is(err, errPreviewSuperseded) {
		return nil
	}
	return err
}

func readPreviewReport(ctx context.Context, store librarySelectionStore) (*previewReport, error) {
	if store == nil {
		return nil, errors.New("Silo's plugin state service is unavailable")
	}
	data, found, err := store.ReadInstanceState(ctx, previewStateKey)
	if err != nil || !found {
		return nil, err
	}
	report, err := decodePreviewReport(data)
	if err != nil {
		return nil, err
	}
	if report.Status == "running" && time.Since(report.StartedAt) > previewRunTimeout+time.Minute {
		report.Status = "failed"
		report.Error = "Preview stopped before it reported a result. Run Preview again."
	}
	return report, nil
}

func decodePreviewReport(data []byte) (*previewReport, error) {
	var report previewReport
	if err := json.Unmarshal(data, &report); err != nil {
		return nil, fmt.Errorf("read saved Preview: %w", err)
	}
	if report.ID == "" || report.StartedAt.IsZero() {
		return nil, errors.New("saved Preview is missing its run identity")
	}
	return &report, nil
}

func encodePreviewReport(report *previewReport) ([]byte, error) {
	if report.Result != nil {
		for i := range report.Result.Details {
			row := &report.Result.Details[i]
			row.Title = clipPreviewText(row.Title, 512)
			row.LibraryID = clipPreviewText(row.LibraryID, 256)
			row.SeriesID = clipPreviewText(row.SeriesID, 256)
			row.Reason = clipPreviewText(row.Reason, 1024)
			row.Source = clipPreviewText(row.Source, 512)
			row.SourcePath = clipPreviewText(row.SourcePath, 1024)
		}
	}
	data, err := json.Marshal(report)
	if err != nil || len(data) <= runtimehost.MaxInstanceStateValueBytes {
		return data, err
	}
	if report.Result == nil {
		return nil, errors.New("Preview report exceeds Silo's plugin state limit")
	}
	// JSON can use six bytes per character. Reserve room for the larger
	// omitted count and remove trailing rows until the report fits.
	estimatedSize := len(data) + 20
	details := report.Result.Details
	for estimatedSize > runtimehost.MaxInstanceStateValueBytes && len(details) > 0 {
		last := len(details) - 1
		rowData, err := json.Marshal(details[last])
		if err != nil {
			return nil, err
		}
		estimatedSize -= len(rowData)
		if last > 0 {
			estimatedSize-- // JSON comma separating this row from the previous row.
		}
		details = details[:last]
	}
	if estimatedSize > runtimehost.MaxInstanceStateValueBytes {
		return nil, errors.New("Preview report exceeds Silo's plugin state limit")
	}
	report.Result.DetailsOmitted += len(report.Result.Details) - len(details)
	report.Result.Details = details
	return json.Marshal(report)
}

func clipPreviewText(value string, limit int) string {
	if len(value) <= limit {
		return value
	}
	return strings.ToValidUTF8(value[:limit-len("…")], "") + "…"
}
