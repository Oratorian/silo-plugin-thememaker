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
		task.runMu.Lock()
		os.Exit(0)
	}()
	sdkruntime.ServeManifestWithOptions(manifestJSON, version,
		sdkruntime.CapabilityServers{ScheduledTask: task}, sdkruntime.WithConfigure(task.configure))
}

type settings struct {
	serverURL         string
	apiKey            string
	libraryID         string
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
		cfg.libraryID = strings.TrimSpace(fields["library_id"].GetStringValue())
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
}

func (t *themeTask) configure(_ context.Context, entries []*pluginv1.ConfigEntry) error {
	t.settingsMu.Lock()
	defer t.settingsMu.Unlock()
	t.settings, t.settingsErr = readSettings(entries)
	return nil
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
	t.settingsMu.RLock()
	cfg, err := t.settings, t.settingsErr
	t.settingsMu.RUnlock()
	if err != nil {
		return nil, status.Error(codes.FailedPrecondition, err.Error())
	}
	if mode == "generate" && !cfg.generationEnabled {
		log.Print("ThemeMaker Generate is disabled in plugin settings")
		return taskResponse(map[string]any{"mode": mode, "status": "disabled"})
	}
	if cfg.serverURL == "" || cfg.apiKey == "" || cfg.libraryID == "" || !filepath.IsAbs(cfg.mediaRoot) {
		return nil, status.Error(codes.FailedPrecondition, "configure the Silo URL, administrator API key, TV library ID, and absolute media root")
	}
	client, err := newSiloClient(cfg.serverURL, cfg.apiKey)
	if err != nil {
		return nil, status.Error(codes.FailedPrecondition, err.Error())
	}
	var ffmpeg string
	if mode == "generate" {
		ffmpeg, err = resolveFFmpeg(cfg.ffmpegPath)
		if err != nil {
			return nil, status.Error(codes.FailedPrecondition, err.Error())
		}
	}
	if !t.runMu.TryLock() {
		return nil, status.Error(codes.AlreadyExists, "another ThemeMaker task is running")
	}
	// Silo may give the RPC only 10 seconds. Keep longer work in this plugin process.
	jobCtx, cancel := context.WithTimeout(t.lifetime, 30*time.Minute)
	done := make(chan taskOutcome, 1)
	go func() {
		defer cancel()
		output, err := executeTask(jobCtx, client, cfg, mode, ffmpeg)
		if err != nil {
			log.Printf("ThemeMaker %s stopped: %v", mode, err)
		}
		t.runMu.Unlock()
		done <- taskOutcome{output: output, err: err}
	}()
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

func taskMode(key string) string {
	// Silo's scheduler prefixes the capability ID with the installation ID.
	if installed, ok := strings.CutPrefix(key, "plugin:"); ok {
		_, key, _ = strings.Cut(installed, ":")
	}
	return key
}

func executeTask(ctx context.Context, client themeCatalog, cfg settings, mode, ffmpeg string) (map[string]any, error) {
	root, err := os.OpenRoot(filepath.Clean(cfg.mediaRoot))
	if err != nil {
		return nil, status.Errorf(codes.FailedPrecondition, "open media root: %v", err)
	}
	defer root.Close()
	output, err := runThemes(ctx, client, cfg, root, mode, ffmpeg)
	if ctx.Err() != nil {
		return nil, status.FromContextError(ctx.Err()).Err()
	}
	if err != nil {
		return nil, status.Error(codes.Internal, err.Error())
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
