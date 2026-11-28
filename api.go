package main

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"time"
)

const (
	siloAPIPath        = "/api/v2"
	adminCatalogPath   = "/admin/catalog/items"
	maxSiloAPIResponse = 16 << 20
)

// A client belongs to one task run. Its cached episode index and profile are
// reused by that run's sequential series processing.
type siloClient struct {
	baseURL      string
	apiKey       string
	httpClient   *http.Client
	profileID    string
	episodeIndex map[string]map[string][]adminCatalogItem
}

type catalogSeries struct {
	ID    string
	Title string
}

type themeLibrary struct {
	ID   string `json:"id"`
	Name string `json:"name"`
}

type episodeFile struct {
	ID              string
	Path            string
	SeasonNumber    int
	EpisodeNumber   int
	DurationSeconds float64
	Intro           *introMarker
}

type introMarker struct {
	StartSeconds float64 `json:"start"`
	EndSeconds   float64 `json:"end"`
}

type adminCatalogItem struct {
	ID            string   `json:"content_id"`
	Title         string   `json:"title"`
	Type          string   `json:"type"`
	LibraryIDs    []string `json:"library_ids"`
	SeriesID      string   `json:"series_id"`
	SeasonNumber  int      `json:"season_number"`
	EpisodeNumber int      `json:"episode_number"`
	Versions      []struct {
		ID        string `json:"file_id"`
		LibraryID string `json:"library_id"`
	} `json:"versions"`
}

func newSiloClient(baseURL, apiKey string) (*siloClient, error) {
	parsed, err := url.Parse(strings.TrimSpace(baseURL))
	if err != nil || parsed.Hostname() == "" || (parsed.Scheme != "http" && parsed.Scheme != "https") || parsed.User != nil || parsed.ForceQuery || parsed.RawQuery != "" || parsed.Fragment != "" {
		return nil, fmt.Errorf("Silo URL must be an absolute HTTP or HTTPS URL without credentials, a query, or a fragment")
	}
	apiKey = strings.TrimSpace(apiKey)
	if apiKey == "" {
		return nil, fmt.Errorf("a Silo administrator API key is required")
	}
	return &siloClient{
		baseURL: strings.TrimRight(parsed.String(), "/"),
		apiKey:  apiKey,
		httpClient: &http.Client{
			Timeout: 30 * time.Second,
			CheckRedirect: func(*http.Request, []*http.Request) error {
				// Keep the credential on the configured server and path.
				return http.ErrUseLastResponse
			},
		},
		episodeIndex: make(map[string]map[string][]adminCatalogItem),
	}, nil
}

func (c *siloClient) listThemeLibraries(ctx context.Context) ([]themeLibrary, error) {
	profile, err := c.primaryProfile(ctx)
	if err != nil {
		return nil, err
	}
	var result struct {
		Items []struct {
			themeLibrary
			Type string `json:"type"`
		} `json:"items"`
	}
	if err := c.get(ctx, "/user/libraries", nil, profile, &result); err != nil {
		return nil, fmt.Errorf("list Silo libraries: %w", err)
	}
	if result.Items == nil {
		return nil, fmt.Errorf("Silo library response is missing its items list")
	}
	libraries := make([]themeLibrary, 0, len(result.Items))
	for _, library := range result.Items {
		switch library.Type {
		case "series", "tv", "mixed":
			if library.ID != "" {
				libraries = append(libraries, library.themeLibrary)
			}
		}
	}
	return libraries, nil
}

func (c *siloClient) listSeries(ctx context.Context, libraryID string) ([]catalogSeries, error) {
	var series []catalogSeries
	err := c.visitAdminCatalog(ctx, libraryID, "series", func(item adminCatalogItem) {
		series = append(series, catalogSeries{ID: item.ID, Title: item.Title})
	})
	return series, err
}

func (c *siloClient) seriesDirectories(ctx context.Context, libraryID, seriesID string) ([]string, error) {
	profile, err := c.primaryProfile(ctx)
	if err != nil {
		return nil, err
	}
	var item struct {
		ID          string   `json:"content_id"`
		Type        string   `json:"type"`
		Directories []string `json:"folder_paths"`
	}
	query := url.Values{"library_id": {libraryID}}
	path := "/catalog/items/" + url.PathEscape(seriesID)
	if err := c.get(ctx, path, query, profile, &item); err != nil {
		return nil, fmt.Errorf("read series directory: %w", err)
	}
	if item.ID != seriesID || item.Type != "series" {
		return nil, fmt.Errorf("Silo returned unexpected catalog detail for series %q", seriesID)
	}
	return item.Directories, nil
}

func (c *siloClient) listEpisodeFiles(ctx context.Context, libraryID, seriesID string) ([]episodeFile, error) {
	episodes, err := c.libraryEpisodes(ctx, libraryID)
	if err != nil || len(episodes[seriesID]) == 0 {
		return nil, err
	}
	profile, err := c.primaryProfile(ctx)
	if err != nil {
		return nil, err
	}
	query := url.Values{"library_id": {libraryID}}
	var files []episodeFile
	for _, episode := range episodes[seriesID] {
		allowedIDs := make(map[string]bool)
		for _, version := range episode.Versions {
			// The admin catalog lists versions from all enabled libraries even
			// when the item listing is filtered by library_id.
			if version.LibraryID == libraryID && version.ID != "" {
				allowedIDs[version.ID] = true
			}
		}
		if len(allowedIDs) == 0 {
			continue
		}
		var result struct {
			Items []struct {
				ID       string       `json:"file_id"`
				Path     string       `json:"file_path"`
				Duration float64      `json:"duration"`
				Intro    *introMarker `json:"intro"`
			} `json:"items"`
		}
		// This response includes the file's stored intro without a marker
		// lookup, which can contact online providers and populate markers.
		path := "/catalog/items/" + url.PathEscape(episode.ID) + "/versions"
		if err := c.get(ctx, path, query, profile, &result); err != nil {
			return nil, fmt.Errorf("read versions of episode %q: %w", episode.ID, err)
		}
		for _, version := range result.Items {
			if !allowedIDs[version.ID] {
				continue
			}
			if version.Path == "" {
				return nil, fmt.Errorf("Silo omitted the path for file %q. Verify the API key belongs to an administrator", version.ID)
			}
			files = append(files, episodeFile{
				ID: version.ID, Path: version.Path, DurationSeconds: version.Duration,
				SeasonNumber: episode.SeasonNumber, EpisodeNumber: episode.EpisodeNumber, Intro: version.Intro,
			})
		}
	}
	return files, nil
}

func (c *siloClient) libraryEpisodes(ctx context.Context, libraryID string) (map[string][]adminCatalogItem, error) {
	if episodes, found := c.episodeIndex[libraryID]; found {
		return episodes, nil
	}
	episodes := make(map[string][]adminCatalogItem)
	err := c.visitAdminCatalog(ctx, libraryID, "episode", func(item adminCatalogItem) {
		if item.SeriesID != "" {
			episodes[item.SeriesID] = append(episodes[item.SeriesID], item)
		}
	})
	if err != nil {
		return nil, err
	}
	c.episodeIndex[libraryID] = episodes
	return episodes, nil
}

func (c *siloClient) visitAdminCatalog(ctx context.Context, libraryID, itemType string, visit func(adminCatalogItem)) error {
	if libraryID == "" {
		return fmt.Errorf("a Silo library ID is required")
	}
	query := url.Values{"type": {itemType}, "library_id": {libraryID}, "limit": {"200"}}
	seenCursors := make(map[string]bool)
	for {
		var result struct {
			Items []adminCatalogItem `json:"items"`
			Page  struct {
				HasMore    bool   `json:"has_more"`
				NextCursor string `json:"next_cursor"`
			} `json:"page"`
		}
		if err := c.get(ctx, adminCatalogPath, query, "", &result); err != nil {
			return fmt.Errorf("list %s catalog items: %w", itemType, err)
		}
		if result.Items == nil {
			return fmt.Errorf("Silo catalog response is missing its items list")
		}
		for _, item := range result.Items {
			if item.Type == itemType && item.ID != "" && slices.Contains(item.LibraryIDs, libraryID) {
				visit(item)
			}
		}
		if !result.Page.HasMore {
			return nil
		}
		cursor := result.Page.NextCursor
		if cursor == "" || seenCursors[cursor] {
			return fmt.Errorf("Silo catalog returned a missing or repeated pagination cursor")
		}
		seenCursors[cursor] = true
		query.Set("cursor", cursor)
	}
}

func (c *siloClient) primaryProfile(ctx context.Context) (string, error) {
	if c.profileID != "" {
		return c.profileID, nil
	}
	var result struct {
		Items []struct {
			ID      string `json:"id"`
			Primary bool   `json:"is_primary"`
		} `json:"items"`
	}
	if err := c.get(ctx, "/profiles", nil, "", &result); err != nil {
		return "", fmt.Errorf("find the API key owner's primary profile: %w", err)
	}
	for _, profile := range result.Items {
		if profile.Primary && profile.ID != "" {
			c.profileID = profile.ID
			return c.profileID, nil
		}
	}
	return "", fmt.Errorf("Silo returned no primary profile for the API key owner")
}

func (c *siloClient) get(ctx context.Context, path string, query url.Values, profileID string, dest any) error {
	endpoint := c.baseURL + siloAPIPath + path
	if len(query) != 0 {
		endpoint += "?" + query.Encode()
	}
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return fmt.Errorf("create Silo request: %w", err)
	}
	request.Header.Set("Authorization", "Bearer "+c.apiKey)
	request.Header.Set("Accept", "application/json")
	if profileID != "" {
		request.Header.Set("X-Profile-Id", profileID)
	}
	response, err := c.httpClient.Do(request)
	if err != nil {
		return fmt.Errorf("request Silo: %w", err)
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusOK {
		if response.StatusCode == http.StatusUnauthorized || response.StatusCode == http.StatusForbidden {
			return fmt.Errorf("Silo returned HTTP %d. Verify the administrator API key and its scopes", response.StatusCode)
		}
		return fmt.Errorf("Silo returned HTTP %d", response.StatusCode)
	}
	data, err := io.ReadAll(io.LimitReader(response.Body, maxSiloAPIResponse+1))
	if err != nil {
		return fmt.Errorf("read Silo response: %w", err)
	}
	if len(data) > maxSiloAPIResponse {
		return fmt.Errorf("Silo response exceeds %d MiB", maxSiloAPIResponse>>20)
	}
	if err := json.Unmarshal(data, dest); err != nil {
		return fmt.Errorf("decode Silo response: %w", err)
	}
	return nil
}
