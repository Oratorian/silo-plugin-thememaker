package main

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"
)

const themeName = "theme.mp3"

func openSeriesDirectory(root *os.Root, paths []string) (string, *os.Root, error) {
	var directory string
	for _, path := range paths {
		rel, ok := localRelativePath(root.Name(), path)
		if !ok || rel == directory {
			continue
		}
		if directory != "" {
			return "", nil, errors.New("multiple series folders inside the media root")
		}
		directory = rel
	}
	if directory == "" {
		return "", nil, errors.New("no series folder inside the media root")
	}
	if info, err := lstatLocal(root, directory); err != nil || !info.IsDir() {
		return "", nil, errors.New("series folder is unavailable or uses a symlink")
	}
	series, err := root.OpenRoot(directory)
	if err != nil {
		return "", nil, fmt.Errorf("open series folder: %w", err)
	}
	return filepath.Join(root.Name(), directory), series, nil
}

func localRelativePath(base, path string) (string, bool) {
	if !filepath.IsAbs(path) {
		return "", false
	}
	rel, err := filepath.Rel(base, path)
	return rel, err == nil && rel != "." && filepath.IsLocal(rel)
}

// Check each component so a library symlink cannot redirect a write into a different series.
func lstatLocal(root *os.Root, path string) (fs.FileInfo, error) {
	var parent string
	var info fs.FileInfo
	for component := range strings.SplitSeq(path, string(filepath.Separator)) {
		parent = filepath.Join(parent, component)
		var err error
		info, err = root.Lstat(parent)
		if err != nil {
			return nil, err
		}
		if info.Mode()&fs.ModeSymlink != 0 {
			return nil, errors.New("symlinks are skipped")
		}
	}
	return info, nil
}

func supportedEpisodePath(path string) bool {
	switch strings.ToLower(filepath.Ext(path)) {
	case ".mkv", ".mp4", ".m4v", ".mov", ".webm", ".ts", ".m2ts", ".mts", ".avi", ".wmv", ".asf", ".flv", ".mpg", ".mpeg", ".ogv":
		return true
	}
	return false
}

func hasExistingTheme(series *os.Root) (bool, error) {
	dir, err := series.Open(".")
	if err != nil {
		return false, err
	}
	defer dir.Close()
	for {
		entries, err := dir.ReadDir(128)
		for _, entry := range entries {
			switch strings.ToLower(entry.Name()) {
			case "theme-music", themeName, "theme.m4a", "theme.m4b", "theme.flac", "theme.ogg", "theme.opus", "theme.wav", "theme.aac":
				return true, nil
			}
		}
		if errors.Is(err, io.EOF) {
			return false, nil
		}
		if err != nil {
			return false, err
		}
	}
}

var errThemeExists = errors.New("a theme already exists")

func writeTheme(ctx context.Context, ffmpeg, sourcePath string, series *os.Root, intro introMarker) error {
	ctx, cancel := context.WithTimeout(ctx, 2*time.Minute)
	defer cancel()
	tempName := ".thememaker-" + rand.Text() + ".tmp"
	file, err := series.OpenFile(tempName, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0644)
	if err != nil {
		return fmt.Errorf("create temporary theme: %w", err)
	}
	defer series.Remove(tempName)
	defer file.Close()

	duration := intro.EndSeconds - intro.StartSeconds
	filters := fmt.Sprintf("afade=t=in:d=0.35,afade=t=out:st=%.3f:d=0.6", duration-0.6)
	cmd := exec.CommandContext(ctx, ffmpeg,
		"-nostdin", "-hide_banner", "-loglevel", "error", "-abort_on", "empty_output",
		"-protocol_whitelist", "file", "-format_whitelist", "mov,matroska,webm,mpegts,avi,asf,flv,mpeg,mpegvideo,ogg",
		"-ss", fmt.Sprintf("%.3f", intro.StartSeconds), "-i", sourcePath, "-t", fmt.Sprintf("%.3f", duration),
		"-map", "0:a:0", "-map_metadata", "-1", "-map_chapters", "-1", "-af", filters,
		"-c:a", "libmp3lame", "-b:a", "192k", "-ac", "2", "-f", "mp3", "pipe:1")
	cmd.Stdout = file
	if err := cmd.Run(); err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		return fmt.Errorf("FFmpeg could not encode the intro audio: %w", err)
	}
	if err := file.Sync(); err != nil {
		return fmt.Errorf("flush theme audio: %w", err)
	}
	if err := file.Close(); err != nil {
		return fmt.Errorf("close theme audio: %w", err)
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if exists, err := hasExistingTheme(series); err != nil {
		return fmt.Errorf("check for existing themes: %w", err)
	} else if exists {
		return errThemeExists
	}
	// A hard link publishes the completed file and atomically refuses to replace theme.mp3.
	if err := series.Link(tempName, themeName); errors.Is(err, fs.ErrExist) {
		return errThemeExists
	} else if err != nil {
		return fmt.Errorf("publish theme.mp3: %w", err)
	}
	return nil
}
