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
	"regexp"
	"slices"
	"strings"
	"time"
	"unicode"
)

const themeName = "theme.mp3"

var seriesSubdirectory = regexp.MustCompile(`(?i)^(?:(?:season|staffel|stagione|sæson|temporada|kausi|säsong|seizoen|seasong|sezon|sezona|sezóna|sezonul|saison|시즌|シーズン|сезон)(?:[ ._-]*\d{1,4})?|s[ ._-]*\d{1,4}|specials?|extras?|(?:disc|disk|cd)[ ._-]*\d{1,3})$`)
var seriesFolderSuffix = regexp.MustCompile(`(?i)(?:[ ._-]*[\[(](?:18|19|20|21)\d{2}[\])]|[ ._-]+(?:18|19|20|21)\d{2}|[ ._-]*[\[{(](?:tmdb|tvdb|imdb|anidb|tvmaze)[ ._:=\-]+[a-z0-9]+[\]})])$`)

func openSeriesDirectory(root *os.Root, paths, episodePaths []string, seriesTitle string) (string, *os.Root, error) {
	var hints []string
	var unsafeDirectory bool
	for _, path := range paths {
		rel, ok := localRelativePath(root.Name(), path)
		if !ok {
			continue
		}
		path = filepath.Join(root.Name(), rel)
		if episodePaths != nil && !slices.ContainsFunc(episodePaths, func(file string) bool {
			_, inside := localRelativePath(path, file)
			return inside
		}) {
			continue
		}
		if info, err := lstatLocal(root, rel); err != nil || !info.IsDir() {
			unsafeDirectory = true
			continue
		}
		hints = append(hints, rel)
	}
	if len(hints) == 0 {
		if unsafeDirectory {
			return "", nil, errors.New("series folder is unavailable or uses a symlink")
		}
		return "", nil, errors.New("no series folder inside the media root")
	}
	// A reported ancestor supplies the directory for its nested hints.
	slices.SortFunc(hints, func(a, b string) int { return len(a) - len(b) })
	var outermost []string
	for _, hint := range hints {
		if !slices.ContainsFunc(outermost, func(ancestor string) bool { return containsDirectory(ancestor, hint) }) {
			outermost = append(outermost, hint)
		}
	}
	titleKey := seriesTitleKey(seriesTitle)
	var directory string
	for _, hint := range outermost {
		candidate := hint
		parent := stripSeriesSubdirectories(hint, titleKey)
		if parent != hint {
			// Season-like names can also be real show titles. Move up only
			// when the title or distinct season branches corroborate the parent.
			if parent != "." && (folderMatchesSeriesTitle(parent, titleKey) || hasSeasonSibling(outermost, parent, hint, titleKey)) {
				candidate = parent
			} else if !slices.ContainsFunc(hints, func(other string) bool {
				return len(other) > len(hint) && containsDirectory(hint, other)
			}) {
				return "", nil, errors.New("could not determine the series folder above its season folders")
			}
		}
		switch {
		case directory == "" || containsDirectory(candidate, directory):
			directory = candidate
		case !containsDirectory(directory, candidate):
			return "", nil, errors.New("multiple series folders inside the media root")
		}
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

func containsDirectory(base, path string) bool {
	rel, err := filepath.Rel(base, path)
	return err == nil && filepath.IsLocal(rel)
}

func stripSeriesSubdirectories(path, titleKey string) string {
	for seriesSubdirectory.MatchString(strings.TrimSpace(filepath.Base(path))) && !folderMatchesSeriesTitle(path, titleKey) {
		path = filepath.Dir(path)
	}
	return path
}

func hasSeasonSibling(hints []string, parent, path, titleKey string) bool {
	rel, _ := filepath.Rel(parent, path)
	branch, _, _ := strings.Cut(rel, string(filepath.Separator))
	var found bool
	for _, hint := range hints {
		if folderMatchesSeriesTitle(hint, titleKey) && containsDirectory(parent, hint) {
			return false
		}
		otherParent := stripSeriesSubdirectories(hint, titleKey)
		if relative, err := filepath.Rel(parent, otherParent); err != nil || relative != "." {
			continue
		}
		other, _ := filepath.Rel(parent, hint)
		otherBranch, _, _ := strings.Cut(other, string(filepath.Separator))
		if otherBranch != "." && !strings.EqualFold(branch, otherBranch) {
			found = true
		}
	}
	return found
}

func folderMatchesSeriesTitle(path, titleKey string) bool {
	if titleKey == "" {
		return false
	}
	name := strings.TrimSpace(filepath.Base(path))
	for {
		if seriesTitleKey(name) == titleKey {
			return true
		}
		withoutSuffix := seriesFolderSuffix.ReplaceAllString(name, "")
		if withoutSuffix == name {
			return false
		}
		name = withoutSuffix
	}
}

func seriesTitleKey(name string) string {
	return strings.Map(func(r rune) rune {
		if unicode.IsLetter(r) || unicode.IsDigit(r) {
			return unicode.ToLower(r)
		}
		return -1
	}, name)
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
var errRefreshThemeUnavailable = errors.New("refresh requires an existing regular theme.mp3")
var errRefreshThemeChanged = errors.New("theme.mp3 changed during refresh")

func writeTheme(ctx context.Context, ffmpeg, sourcePath string, series *os.Root, intro introMarker) error {
	ctx, cancel := context.WithTimeout(ctx, 2*time.Minute)
	defer cancel()
	tempName, err := encodeTheme(ctx, ffmpeg, sourcePath, series, intro)
	if err != nil {
		return err
	}
	defer series.Remove(tempName)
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

func refreshableTheme(series *os.Root) (bool, error) {
	_, err := refreshTarget(series)
	if errors.Is(err, errRefreshThemeUnavailable) {
		return false, nil
	}
	return err == nil, err
}

func refreshTarget(series *os.Root) (fs.FileInfo, error) {
	info, err := series.Lstat(themeName)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, errRefreshThemeUnavailable
	}
	if err != nil {
		return nil, fmt.Errorf("inspect theme.mp3: %w", err)
	}
	if !info.Mode().IsRegular() {
		return nil, errRefreshThemeUnavailable
	}
	return info, nil
}

func refreshTheme(ctx context.Context, ffmpeg, sourcePath string, series *os.Root, intro introMarker) error {
	ctx, cancel := context.WithTimeout(ctx, 2*time.Minute)
	defer cancel()
	original, err := refreshTarget(series)
	if err != nil {
		return err
	}
	tempName, err := encodeTheme(ctx, ffmpeg, sourcePath, series, intro)
	if err != nil {
		return err
	}
	defer series.Remove(tempName)
	return publishRefreshedTheme(ctx, series, original, tempName)
}

func publishRefreshedTheme(ctx context.Context, series *os.Root, original fs.FileInfo, tempName string) error {
	current, err := refreshTarget(series)
	if err != nil {
		return err
	}
	if !sameThemeFile(original, current) {
		return errRefreshThemeChanged
	}
	if err := series.Chmod(tempName, original.Mode().Perm()); err != nil {
		return fmt.Errorf("preserve theme.mp3 permissions: %w", err)
	}
	backupName := ".thememaker-previous-" + rand.Text() + ".mp3.bak"
	if err := series.Link(themeName, backupName); err != nil {
		return fmt.Errorf("preserve previous theme.mp3: %w", err)
	}
	keepBackup := false
	defer func() {
		if !keepBackup {
			_ = series.Remove(backupName)
		}
	}()
	backup, err := series.Lstat(backupName)
	if err != nil {
		return fmt.Errorf("inspect previous theme backup: %w", err)
	}
	if !sameThemeFile(original, backup) {
		return errRefreshThemeChanged
	}
	current, err = refreshTarget(series)
	if err != nil || !sameThemeFile(original, current) {
		return errRefreshThemeChanged
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	keepBackup = true
	if err := series.Rename(tempName, themeName); err != nil {
		return fmt.Errorf("replace theme.mp3 (previous theme saved as %s): %w", backupName, err)
	}
	return nil
}

func sameThemeFile(original, current fs.FileInfo) bool {
	return current.Mode().IsRegular() && os.SameFile(original, current) &&
		original.Size() == current.Size() && original.ModTime().Equal(current.ModTime())
}

func encodeTheme(ctx context.Context, ffmpeg, sourcePath string, series *os.Root, intro introMarker) (string, error) {
	tempName := ".thememaker-" + rand.Text() + ".tmp"
	file, err := series.OpenFile(tempName, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0644)
	if err != nil {
		return "", fmt.Errorf("create temporary theme: %w", err)
	}
	encoded := false
	defer func() {
		if !encoded {
			_ = file.Close()
			_ = series.Remove(tempName)
		}
	}()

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
			return "", ctx.Err()
		}
		return "", fmt.Errorf("FFmpeg could not encode the intro audio: %w", err)
	}
	if err := file.Sync(); err != nil {
		return "", fmt.Errorf("flush theme audio: %w", err)
	}
	if err := file.Close(); err != nil {
		return "", fmt.Errorf("close theme audio: %w", err)
	}
	if err := ctx.Err(); err != nil {
		return "", err
	}
	encoded = true
	return tempName, nil
}
