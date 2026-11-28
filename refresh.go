package main

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/Silo-Server/silo-plugin-sdk/pkg/pluginsdk/runtimehost"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

const refreshReportKey = "last_refresh"
const refreshSearchLimit = 15

type refreshChoice struct {
	LibraryID string
	SeriesID  string
	Title     string
}

type refreshReport struct {
	ID        string    `json:"id"`
	StartedAt time.Time `json:"started_at"`
	Title     string    `json:"title,omitempty"`
	Status    string    `json:"status"`
	Error     string    `json:"error,omitempty"`
}

func (t *themeTask) refreshConfig(ctx context.Context, store librarySelectionStore, libraryID string) (settings, *siloClient, error) {
	cfg, err := t.configuredSettings()
	if err != nil {
		return settings{}, nil, status.Error(codes.FailedPrecondition, err.Error())
	}
	if cfg.serverURL == "" || cfg.apiKey == "" || !filepath.IsAbs(cfg.mediaRoot) {
		return settings{}, nil, status.Error(codes.FailedPrecondition, "Configure the Silo URL, administrator API key, and absolute media root.")
	}
	if err := requireRefreshLibrary(ctx, store, cfg.legacyLibraryID, libraryID); err != nil {
		return settings{}, nil, err
	}
	client, err := newSiloClient(cfg.serverURL, cfg.apiKey)
	if err != nil {
		return settings{}, nil, status.Error(codes.FailedPrecondition, err.Error())
	}
	return cfg, client, nil
}

func requireRefreshLibrary(ctx context.Context, store librarySelectionStore, legacyID, libraryID string) error {
	ids, err := loadLibraryIDs(ctx, store, legacyID)
	if err != nil {
		return status.Errorf(codes.Unavailable, "Load the saved library selection: %v", err)
	}
	if libraryID == "" || !slices.Contains(ids, libraryID) {
		return status.Error(codes.InvalidArgument, "Choose a library from the saved selection.")
	}
	return nil
}

func (t *themeTask) findRefreshChoices(ctx context.Context, store librarySelectionStore, libraryID, query string) ([]refreshChoice, bool, error) {
	query = strings.ToLower(strings.TrimSpace(query))
	if query == "" || len(query) > 512 {
		return nil, false, status.Error(codes.InvalidArgument, "Enter a series title to search for.")
	}
	cfg, client, err := t.refreshConfig(ctx, store, libraryID)
	if err != nil {
		return nil, false, err
	}
	root, err := os.OpenRoot(filepath.Clean(cfg.mediaRoot))
	if err != nil {
		return nil, false, fmt.Errorf("open media root: %w", err)
	}
	defer root.Close()
	shows, err := client.listSeries(ctx, libraryID)
	if err != nil {
		return nil, false, err
	}
	var exact, partial []catalogSeries
	for _, show := range shows {
		title := strings.ToLower(show.Title)
		if title == query {
			exact = append(exact, show)
		} else if strings.Contains(title, query) {
			partial = append(partial, show)
		}
	}
	matches := append(exact, partial...)
	more := len(matches) > refreshSearchLimit
	var choices []refreshChoice
	for _, show := range matches[:min(len(matches), refreshSearchLimit)] {
		paths, episodePaths, err := catalogSeriesPaths(ctx, client, libraryID, show.ID)
		if err != nil {
			return nil, false, err
		}
		_, series, err := openSeriesDirectory(root, paths, episodePaths, show.Title)
		if err != nil {
			continue
		}
		available, err := refreshableTheme(series)
		series.Close()
		if err != nil {
			return nil, false, err
		}
		if available {
			choices = append(choices, refreshChoice{LibraryID: libraryID, SeriesID: show.ID, Title: show.Title})
		}
	}
	return choices, more, nil
}

func (t *themeTask) startRefresh(ctx context.Context, store librarySelectionStore, libraryID, seriesID string) error {
	if seriesID == "" || len(seriesID) > 512 {
		return status.Error(codes.InvalidArgument, "Choose a series to refresh.")
	}
	cfg, client, err := t.refreshConfig(ctx, store, libraryID)
	if err != nil {
		return err
	}
	ready := make(chan error, 1)
	_, _, err = t.startRun("refresh", func(jobCtx context.Context) (map[string]any, error) {
		report := refreshReport{ID: rand.Text(), StartedAt: time.Now().UTC(), Status: "running"}
		err := publishRefreshReport(jobCtx, store, report, false)
		ready <- err
		if err != nil {
			return nil, err
		}
		report.Title, err = executeRefresh(jobCtx, client, store, cfg, libraryID, seriesID)
		report.Status = "completed"
		if err != nil {
			report.Status = "failed"
			report.Error = clipPreviewText(status.Convert(err).Message(), 1024)
		}
		finishCtx, cancel := context.WithTimeout(context.WithoutCancel(jobCtx), 5*time.Second)
		defer cancel()
		return nil, errors.Join(err, publishRefreshReport(finishCtx, store, report, true))
	})
	if err != nil {
		return err
	}
	select {
	case err := <-ready:
		return err
	case <-ctx.Done():
		return status.FromContextError(ctx.Err()).Err()
	}
}

func executeRefresh(ctx context.Context, client themeCatalog, store librarySelectionStore, cfg settings, libraryID, seriesID string) (string, error) {
	shows, err := client.listSeries(ctx, libraryID)
	if err != nil {
		return "", err
	}
	index := slices.IndexFunc(shows, func(show catalogSeries) bool { return show.ID == seriesID })
	if index < 0 {
		return "", errors.New("Silo could not find that series in the selected library.")
	}
	show := shows[index]
	ffmpeg, err := resolveFFmpeg(cfg.ffmpegPath)
	if err != nil {
		return show.Title, err
	}
	root, err := os.OpenRoot(filepath.Clean(cfg.mediaRoot))
	if err != nil {
		return show.Title, fmt.Errorf("open media root: %w", err)
	}
	defer root.Close()
	paths, episodePaths, err := catalogSeriesPaths(ctx, client, libraryID, seriesID)
	if err != nil {
		return show.Title, err
	}
	directory, series, err := openSeriesDirectory(root, paths, episodePaths, show.Title)
	if err != nil {
		return show.Title, err
	}
	defer series.Close()
	available, err := refreshableTheme(series)
	if err != nil {
		return show.Title, err
	}
	if !available {
		return show.Title, errors.New("The series must have a regular theme.mp3 to refresh.")
	}
	candidate, err := pickIntro(ctx, client, libraryID, seriesID, directory, series)
	if err != nil {
		return show.Title, err
	}
	if candidate == nil {
		return show.Title, errors.New("Silo has no usable intro marker on a supported local episode in this series.")
	}
	if err := requireRefreshLibrary(ctx, store, cfg.legacyLibraryID, libraryID); err != nil {
		return show.Title, err
	}
	return show.Title, refreshTheme(ctx, ffmpeg, candidate.file.Path, series, candidate.intro)
}

func readRefreshReport(ctx context.Context, store librarySelectionStore) (*refreshReport, error) {
	if store == nil {
		return nil, errors.New("Silo's plugin state service is unavailable")
	}
	data, found, err := store.ReadInstanceState(ctx, refreshReportKey)
	if err != nil || !found {
		return nil, err
	}
	var report refreshReport
	if err := json.Unmarshal(data, &report); err != nil {
		return nil, err
	}
	if report.Status == "running" && time.Since(report.StartedAt) >= previewRunTimeout+time.Minute {
		report.Status = "failed"
		report.Error = "Refresh stopped before reporting its result. Check the series folder before retrying."
	}
	return &report, nil
}

var errRefreshSuperseded = errors.New("a later refresh is running")

func publishRefreshReport(ctx context.Context, store librarySelectionStore, report refreshReport, finished bool) error {
	report.Title = clipPreviewText(report.Title, 512)
	data, err := json.Marshal(report)
	if err != nil {
		return err
	}
	update := func(current []byte, found bool) ([]byte, error) {
		var previous refreshReport
		valid := found && json.Unmarshal(current, &previous) == nil
		if finished && (!valid || previous.ID != report.ID) {
			return nil, errRefreshSuperseded
		}
		if !finished && valid && previous.Status == "running" && time.Since(previous.StartedAt) < previewRunTimeout+time.Minute {
			return nil, status.Error(codes.AlreadyExists, "A theme refresh is already running.")
		}
		return data, nil
	}
	if versioned, ok := store.(previewStateStore); ok {
		err := versioned.UpdateInstanceState(ctx, refreshReportKey, update)
		if errors.Is(err, errRefreshSuperseded) {
			return nil
		}
		if !errors.Is(err, runtimehost.ErrInstanceStateUnversioned) {
			return err
		}
	}
	current, found, err := store.ReadInstanceState(ctx, refreshReportKey)
	if err != nil {
		return err
	}
	data, err = update(current, found)
	if errors.Is(err, errRefreshSuperseded) {
		return nil
	}
	if err != nil {
		return err
	}
	return store.WriteInstanceState(ctx, refreshReportKey, data)
}
