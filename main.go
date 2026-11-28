package main

import (
	"context"
	_ "embed"
	"errors"
	"fmt"
	"log"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"time"

	pluginv1 "github.com/Silo-Server/silo-plugin-sdk/pkg/pluginproto/silo/plugin/v1"
	sdkruntime "github.com/Silo-Server/silo-plugin-sdk/pkg/pluginsdk/runtime"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/structpb"
)

//go:embed manifest.json
var manifestJSON []byte

var version string

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	task := &themeTask{lifetime: ctx}
	go func() {
		<-ctx.Done()
		stop()
		task.waitForRun()
		os.Exit(0)
	}()
	sdkruntime.ServeManifestWithOptions(manifestJSON, version,
		sdkruntime.CapabilityServers{ScheduledTask: task, HttpRoutes: newLibraryPage(task)},
		sdkruntime.WithConfigure(task.configure))
}

type settings struct {
	serverURL         string
	apiKey            string
	legacyLibraryID   string
	mediaRoot         string
	ffmpegPath        string
	generationEnabled bool
	maxThemes         int
}

func readSettings(entries []*pluginv1.ConfigEntry) (settings, error) {
	cfg := settings{maxThemes: 1}
	for _, entry := range entries {
		if entry.GetKey() != "thememaker" {
			continue
		}
		fields := entry.GetValue().GetFields()
		cfg.serverURL = strings.TrimSpace(fields["server_url"].GetStringValue())
		cfg.apiKey = strings.TrimSpace(fields["api_key"].GetStringValue())
		cfg.legacyLibraryID = strings.TrimSpace(fields["library_id"].GetStringValue())
		cfg.mediaRoot = strings.TrimSpace(fields["media_root"].GetStringValue())
		cfg.ffmpegPath = strings.TrimSpace(fields["ffmpeg_path"].GetStringValue())
		cfg.generationEnabled = fields["generation_enabled"].GetBoolValue()
		if field := fields["max_themes"]; field != nil {
			maxThemes := field.GetNumberValue()
			if maxThemes < 1 || maxThemes > 100 || maxThemes != float64(int(maxThemes)) {
				return settings{}, errors.New("maximum new themes must be an integer from 1 to 100")
			}
			cfg.maxThemes = int(maxThemes)
		}
	}
	return cfg, nil
}

type themeTask struct {
	pluginv1.UnimplementedScheduledTaskServer
	lifetime    context.Context
	settingsMu  sync.RWMutex
	settings    settings
	settingsErr error
	runMu       sync.Mutex
	activeRun   *themeRun
}

type themeRun struct {
	mode     string
	finished chan struct{}
}

var errPreviewAlreadyRunning = errors.New("ThemeMaker Preview is already running")

func (t *themeTask) waitForRun() {
	t.runMu.Lock()
	active := t.activeRun
	t.runMu.Unlock()
	if active != nil {
		<-active.finished
	}
}

func (t *themeTask) configure(_ context.Context, entries []*pluginv1.ConfigEntry) error {
	t.settingsMu.Lock()
	defer t.settingsMu.Unlock()
	t.settings, t.settingsErr = readSettings(entries)
	return nil
}

func (t *themeTask) configuredSettings() (settings, error) {
	t.settingsMu.RLock()
	defer t.settingsMu.RUnlock()
	return t.settings, t.settingsErr
}

type taskOutcome struct {
	output map[string]any
	err    error
}

func (t *themeTask) Run(ctx context.Context, req *pluginv1.RunScheduledTaskRequest) (*pluginv1.RunScheduledTaskResponse, error) {
	mode := taskMode(req.GetTaskKey())
	if mode != "preview" && mode != "generate" {
		return nil, status.Error(codes.InvalidArgument, "unknown ThemeMaker task")
	}
	if err := ctx.Err(); err != nil {
		return nil, status.FromContextError(err).Err()
	}
	done, cancel, err := t.startTask(mode)
	if errors.Is(err, errPreviewAlreadyRunning) {
		return taskResponse(map[string]any{"mode": mode, "status": "running", "already_running": true})
	}
	if err != nil {
		return nil, err
	}
	// Silo may give the RPC only 10 seconds. Keep longer work in this plugin process.
	timer := time.NewTimer(4 * time.Second)
	defer timer.Stop()
	select {
	case outcome := <-done:
		if outcome.err != nil {
			return nil, outcome.err
		}
		return taskResponse(outcome.output)
	case <-timer.C:
		log.Printf("ThemeMaker %s is continuing in the background", mode)
		return taskResponse(map[string]any{"mode": mode, "status": "running"})
	case <-ctx.Done():
		cancel()
		return nil, status.FromContextError(ctx.Err()).Err()
	}
}

func (t *themeTask) startTask(mode string) (<-chan taskOutcome, context.CancelFunc, error) {
	return t.startRun(mode, func(ctx context.Context) (map[string]any, error) {
		var store previewStateStore
		if host := sdkruntime.Host(); host != nil {
			store = host
		}
		return t.runTask(ctx, store, mode)
	})
}

func (t *themeTask) startRun(mode string, run func(context.Context) (map[string]any, error)) (<-chan taskOutcome, context.CancelFunc, error) {
	t.runMu.Lock()
	defer t.runMu.Unlock()
	if err := t.lifetime.Err(); err != nil {
		return nil, nil, status.FromContextError(err).Err()
	}
	if active := t.activeRun; active != nil {
		if mode == "preview" && active.mode == mode {
			return nil, nil, errPreviewAlreadyRunning
		}
		return nil, nil, status.Error(codes.AlreadyExists, "another ThemeMaker task is running")
	}
	jobCtx, cancel := context.WithTimeout(t.lifetime, previewRunTimeout)
	done := make(chan taskOutcome, 1)
	active := &themeRun{mode: mode, finished: make(chan struct{})}
	t.activeRun = active
	go func() {
		defer cancel()
		output, err := run(jobCtx)
		if err != nil {
			log.Printf("ThemeMaker %s stopped: %v", mode, err)
		}
		t.runMu.Lock()
		t.activeRun = nil
		close(active.finished)
		t.runMu.Unlock()
		done <- taskOutcome{output: output, err: err}
	}()
	return done, cancel, nil
}

func (t *themeTask) runTask(ctx context.Context, store previewStateStore, mode string) (map[string]any, error) {
	if mode != "preview" {
		return t.runConfiguredTask(ctx, store, mode)
	}
	report, err := beginPreview(ctx, store)
	if err != nil {
		return nil, status.Errorf(codes.Unavailable, "start Preview report: %v", err)
	}
	output, runErr := t.runConfiguredTask(ctx, store, mode)
	// A canceled or timed-out preview also needs a terminal result.
	finishCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	if err := completePreview(finishCtx, store, report, output, runErr); err != nil {
		log.Printf("ThemeMaker could not save the Preview report: %v", err)
		if runErr == nil {
			return nil, status.Errorf(codes.Unavailable, "save Preview report: %v", err)
		}
	}
	return output, runErr
}

func (t *themeTask) runConfiguredTask(ctx context.Context, store librarySelectionStore, mode string) (map[string]any, error) {
	cfg, err := t.configuredSettings()
	if err != nil {
		return nil, status.Error(codes.FailedPrecondition, err.Error())
	}
	if mode == "generate" && !cfg.generationEnabled {
		log.Print("ThemeMaker Generate is disabled in plugin settings")
		return map[string]any{"mode": mode, "status": "disabled"}, nil
	}
	if cfg.serverURL == "" || cfg.apiKey == "" || !filepath.IsAbs(cfg.mediaRoot) {
		return nil, status.Error(codes.FailedPrecondition, "configure the Silo URL, administrator API key, and absolute media root")
	}
	client, err := newSiloClient(cfg.serverURL, cfg.apiKey)
	if err != nil {
		return nil, status.Error(codes.FailedPrecondition, err.Error())
	}
	return executeTask(ctx, client, store, cfg, mode)
}

func taskMode(key string) string {
	// Silo's scheduler prefixes the capability ID with the installation ID.
	if installed, ok := strings.CutPrefix(key, "plugin:"); ok {
		_, key, _ = strings.Cut(installed, ":")
	}
	return key
}

func executeTask(ctx context.Context, client themeCatalog, store librarySelectionStore, cfg settings, mode string) (map[string]any, error) {
	ids, err := loadLibraryIDs(ctx, store, cfg.legacyLibraryID)
	if err != nil {
		return nil, status.Errorf(codes.Unavailable, "load ThemeMaker library selection: %v", err)
	}
	if len(ids) == 0 {
		log.Print("ThemeMaker has no selected libraries. Open ThemeMaker Libraries and Preview to select libraries")
		return map[string]any{"mode": mode, "status": "no_libraries"}, nil
	}
	var ffmpeg string
	if mode == "generate" {
		ffmpeg, err = resolveFFmpeg(cfg.ffmpegPath)
		if err != nil {
			return nil, status.Error(codes.FailedPrecondition, err.Error())
		}
	}
	root, err := os.OpenRoot(filepath.Clean(cfg.mediaRoot))
	if err != nil {
		return nil, status.Errorf(codes.FailedPrecondition, "open media root: %v", err)
	}
	defer root.Close()
	output, err := runThemes(ctx, client, ids, cfg.maxThemes, root, mode, ffmpeg)
	if ctx.Err() != nil {
		return output, status.FromContextError(ctx.Err()).Err()
	}
	var rateLimit *siloRateLimitError
	if errors.As(err, &rateLimit) {
		return output, status.Error(codes.ResourceExhausted, err.Error())
	}
	if err != nil {
		return output, status.Error(codes.Internal, err.Error())
	}
	return output, nil
}

func resolveFFmpeg(path string) (string, error) {
	if path == "" {
		path = "ffmpeg"
	} else if !filepath.IsAbs(path) {
		return "", errors.New("the FFmpeg executable path must be absolute")
	}
	executable, err := exec.LookPath(path)
	if err != nil && path == "ffmpeg" {
		executable, err = exec.LookPath("/usr/lib/jellyfin-ffmpeg/ffmpeg")
	}
	if err != nil {
		return "", errors.New("FFmpeg could not be found. Install FFmpeg or configure its absolute path")
	}
	return executable, nil
}

func taskResponse(output map[string]any) (*pluginv1.RunScheduledTaskResponse, error) {
	message, err := structpb.NewStruct(output)
	if err != nil {
		return nil, status.Error(codes.Internal, fmt.Sprintf("encode ThemeMaker result: %v", err))
	}
	return &pluginv1.RunScheduledTaskResponse{Output: message}, nil
}
