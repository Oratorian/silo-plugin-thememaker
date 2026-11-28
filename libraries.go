package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"

	sdkruntime "github.com/Silo-Server/silo-plugin-sdk/pkg/pluginsdk/runtime"
)

const librarySelectionKey = "selected_libraries"

type librarySelectionStore interface {
	ReadInstanceState(ctx context.Context, key string) ([]byte, bool, error)
	WriteInstanceState(ctx context.Context, key string, value []byte) error
}

func runtimeSelectionStore() librarySelectionStore {
	if host := sdkruntime.Host(); host != nil {
		return host
	}
	return nil
}

func loadLibraryIDs(ctx context.Context, store librarySelectionStore, legacyID string) ([]string, error) {
	if store == nil {
		return nil, errors.New("Silo's plugin state service is unavailable")
	}
	data, found, err := store.ReadInstanceState(ctx, librarySelectionKey)
	if err != nil {
		return nil, err
	}
	if !found {
		if legacyID != "" {
			return []string{legacyID}, nil
		}
		return nil, nil
	}
	var ids []string
	if err := json.Unmarshal(data, &ids); err != nil {
		return nil, fmt.Errorf("decode saved library selection: %w", err)
	}
	return ids, nil
}

func (t *themeTask) libraryIDs(ctx context.Context, store librarySelectionStore) ([]string, error) {
	cfg, err := t.configuredSettings()
	if err != nil {
		return nil, err
	}
	return loadLibraryIDs(ctx, store, cfg.legacyLibraryID)
}

func (t *themeTask) saveLibraryIDs(ctx context.Context, store librarySelectionStore, ids []string) error {
	if store == nil {
		return errors.New("Silo's plugin state service is unavailable")
	}
	if ids == nil {
		ids = []string{}
	}
	data, err := json.Marshal(ids)
	if err != nil {
		return fmt.Errorf("encode library selection: %w", err)
	}
	return store.WriteInstanceState(ctx, librarySelectionKey, data)
}

func (t *themeTask) themeLibraries(ctx context.Context) ([]themeLibrary, error) {
	cfg, err := t.configuredSettings()
	if err != nil {
		return nil, err
	}
	if cfg.serverURL == "" || cfg.apiKey == "" {
		return nil, errors.New("save the Silo URL and administrator API key in ThemeMaker's plugin settings first")
	}
	client, err := newSiloClient(cfg.serverURL, cfg.apiKey)
	if err != nil {
		return nil, err
	}
	return client.listThemeLibraries(ctx)
}
