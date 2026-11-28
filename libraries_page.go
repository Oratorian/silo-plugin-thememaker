package main

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"errors"
	"fmt"
	"html/template"
	"log"
	"mime"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"

	pluginv1 "github.com/Silo-Server/silo-plugin-sdk/pkg/pluginproto/silo/plugin/v1"
	"github.com/Silo-Server/silo-plugin-sdk/pkg/pluginsdk/httproute"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

const librariesRoute = "/libraries"

type libraryPage struct {
	pluginv1.UnimplementedHttpRoutesServer
	task               *themeTask
	host               func() librarySelectionStore
	listLibraries      func(context.Context) ([]themeLibrary, error)
	startPreview       func() error
	findRefreshChoices func(context.Context, librarySelectionStore, string, string) ([]refreshChoice, bool, error)
	startRefresh       func(context.Context, librarySelectionStore, string, string) error
	formKey            func() []byte
}

func newLibraryPage(task *themeTask) *libraryPage {
	return &libraryPage{
		task:          task,
		host:          runtimeSelectionStore,
		listLibraries: task.themeLibraries,
		startPreview: func() error {
			_, _, err := task.startTask("preview")
			return err
		},
		findRefreshChoices: task.findRefreshChoices,
		startRefresh:       task.startRefresh,
		formKey: func() []byte {
			cfg, err := task.configuredSettings()
			if err != nil || cfg.apiKey == "" {
				return nil
			}
			// Derive the same form key on every Silo API replica without sending
			// the configured credential to the browser.
			mac := hmac.New(sha256.New, []byte(cfg.apiKey))
			mac.Write([]byte("ThemeMaker library selection form v1"))
			return mac.Sum(nil)
		},
	}
}

func (p *libraryPage) Handle(ctx context.Context, req *pluginv1.HandleHTTPRequest) (*pluginv1.HandleHTTPResponse, error) {
	if req.GetPath() != librariesRoute {
		return libraryPageText(http.StatusNotFound, "Page unavailable."), nil
	}
	viewer, signedIn := httproute.ViewerOf(req)
	if !signedIn {
		return libraryPageText(http.StatusUnauthorized, "Open the libraries page from the ThemeMaker plugin in Silo."), nil
	}
	if !viewer.Admin {
		return libraryPageText(http.StatusForbidden, "Only a Silo administrator can change ThemeMaker libraries."), nil
	}
	method := req.GetMethod()
	if method != http.MethodGet && method != http.MethodPost {
		return libraryPageText(http.StatusMethodNotAllowed, "Method unavailable."), nil
	}
	query := req.GetQuery().GetFields()
	theme := query["theme"].GetStringValue()
	if theme != "light" && theme != "dark" {
		theme = viewer.Theme
	}
	var submitted []string
	if method == http.MethodPost {
		mediaType, _, _ := mime.ParseMediaType(httproute.Header(req, "Content-Type"))
		if mediaType != "application/x-www-form-urlencoded" {
			return libraryPageText(http.StatusUnsupportedMediaType, "Submit the libraries form from ThemeMaker."), nil
		}
		form, err := url.ParseQuery(string(req.GetBody()))
		if err != nil {
			return libraryPageText(http.StatusBadRequest, "The libraries form could not be read. Go back and reload the page."), nil
		}
		if !p.validFormToken(viewer, form.Get("form_token")) {
			return libraryPageText(http.StatusForbidden, "The form expired. Go back and reload the page before trying again."), nil
		}
		switch form.Get("action") {
		case "preview":
			outcome := "started"
			if err := p.startPreview(); err != nil {
				if errors.Is(err, errPreviewAlreadyRunning) || status.Code(err) == codes.AlreadyExists {
					outcome = "busy"
				} else {
					log.Printf("ThemeMaker could not start Preview: %v", err)
					outcome = "error"
				}
			}
			return libraryPageRedirect(theme, url.Values{"preview": {outcome}}, "#preview"), nil
		case "refresh_theme":
			libraryID, seriesID := form.Get("library_id"), form.Get("series_id")
			if libraryID == "" || seriesID == "" || form.Get("confirm_refresh") != "1" {
				return libraryPageText(http.StatusBadRequest, "Choose a series and confirm the theme replacement."), nil
			}
			outcome := "started"
			if err := p.startRefresh(ctx, p.host(), libraryID, seriesID); err != nil {
				switch status.Code(err) {
				case codes.AlreadyExists:
					outcome = "busy"
				case codes.InvalidArgument, codes.FailedPrecondition, codes.NotFound:
					outcome = "unavailable"
				default:
					log.Printf("ThemeMaker could not start the theme refresh: %v", err)
					outcome = "error"
				}
			}
			return libraryPageRedirect(theme, url.Values{"theme_refresh": {outcome}}, "#refresh"), nil
		case "":
			submitted = form["library_id"]
		default:
			return libraryPageText(http.StatusBadRequest, "Action unavailable."), nil
		}
	}
	// Change the URL on refresh so the browser fetches the report while staying at #preview.
	data := libraryPageData{Theme: theme, RefreshToken: rand.Text()}
	host := p.host()
	if host == nil {
		data.Error = "ThemeMaker could not reach Silo. Reload this page and try again."
		return renderLibraryPage(http.StatusServiceUnavailable, data)
	}
	displayStatus := query["preview"].GetStringValue()
	switch displayStatus {
	case "started":
		data.PreviewMessage = "Preview requested. Refresh results to check its progress."
	case "busy":
		data.PreviewMessage = "A ThemeMaker task is already running. Refresh results or try again when it finishes."
	case "error":
		data.PreviewError = "Preview could not start. Check the Silo URL, administrator API key and media root in ThemeMaker settings."
	}
	report, err := readPreviewReport(ctx, host)
	if err != nil {
		log.Printf("ThemeMaker could not read its Preview report: %v", err)
		data.PreviewError = "ThemeMaker could not load the latest Preview results. Refresh results and try again."
	}
	data.Preview = report
	switch query["theme_refresh"].GetStringValue() {
	case "started":
		data.ThemeRefreshMessage = "Theme refresh requested. Refresh results to check its progress."
	case "busy":
		data.ThemeRefreshMessage = "A ThemeMaker task is already running. Try again when it finishes."
	case "unavailable":
		data.ThemeRefreshError = "This theme could not be refreshed. Check ThemeMaker settings and search for the series again."
	case "error":
		data.ThemeRefreshError = "ThemeMaker could not start the theme refresh. Try again."
	}
	themeRefresh, err := readRefreshReport(ctx, host)
	if err != nil {
		log.Printf("ThemeMaker could not read its refresh report: %v", err)
		data.ThemeRefreshError = "ThemeMaker could not load the latest theme refresh results."
	}
	data.ThemeRefresh = themeRefresh
	data.FormToken = p.formToken(viewer, time.Now().Add(10*time.Minute).Unix())
	libraries, err := p.listLibraries(ctx)
	if err != nil {
		log.Printf("ThemeMaker could not list libraries: %v", err)
		data.Error = "ThemeMaker could not load libraries. Check the Silo URL and administrator API key in the plugin settings, then reload this page."
		return renderLibraryPage(http.StatusServiceUnavailable, data)
	}
	data.LibraryNames = make(map[string]string, len(libraries))
	for _, library := range libraries {
		data.LibraryNames[library.ID] = library.Name
	}
	selected, err := p.task.libraryIDs(ctx, host)
	if err != nil {
		log.Printf("ThemeMaker could not read its library selection: %v", err)
		data.Error = "ThemeMaker could not load the saved selections. Reload this page and try again."
		return renderLibraryPage(http.StatusServiceUnavailable, data)
	}
	if data.FormToken == "" {
		data.Error = "ThemeMaker could not prepare the page forms. Reload this page and try again."
		return renderLibraryPage(http.StatusServiceUnavailable, data)
	}
	data.LibraryFormReady = true
	if method == http.MethodGet {
		data.Choices = libraryChoices(libraries, selected)
		search := &data.ThemeRefreshSearch
		search.LibraryID = query["refresh_library"].GetStringValue()
		search.Query = strings.TrimSpace(query["refresh_query"].GetStringValue())
		for _, choice := range data.Choices {
			if choice.Checked {
				search.Libraries = append(search.Libraries, choice.themeLibrary)
			}
		}
		if search.LibraryID == "" && len(search.Libraries) > 0 {
			search.LibraryID = search.Libraries[0].ID
		}
		if search.Query != "" {
			if !slices.ContainsFunc(search.Libraries, func(library themeLibrary) bool { return library.ID == search.LibraryID }) {
				data.ThemeRefreshError = "Choose a saved library before searching for a series."
			} else {
				choices, more, err := p.findRefreshChoices(ctx, host, search.LibraryID, search.Query)
				if err != nil {
					log.Printf("ThemeMaker could not search for refreshable themes: %v", err)
					data.ThemeRefreshError = "ThemeMaker could not search for existing themes. Check the library and try again."
				} else {
					search.Results, search.More, search.Searched = choices, more, true
				}
			}
		}
		data.Saved = query["saved"].GetStringValue() == "1"
		return renderLibraryPage(http.StatusOK, data)
	}

	validIDs, valid := selectedLibraryIDs(libraries, submitted)
	if !valid {
		data.Choices = libraryChoices(libraries, selected)
		data.Error = "A selected library is no longer available. Review the list and save again."
		return renderLibraryPage(http.StatusBadRequest, data)
	}
	if err := p.task.saveLibraryIDs(ctx, host, validIDs); err != nil {
		log.Printf("ThemeMaker could not save its library selection: %v", err)
		data.Choices = libraryChoices(libraries, submitted)
		data.Error = "ThemeMaker could not save the selected libraries. Try again."
		return renderLibraryPage(http.StatusServiceUnavailable, data)
	}
	return libraryPageRedirect(theme, url.Values{"saved": {"1"}}, ""), nil
}

func libraryPageRedirect(theme string, query url.Values, anchor string) *pluginv1.HandleHTTPResponse {
	if theme == "light" || theme == "dark" {
		query.Set("theme", theme)
	}
	return &pluginv1.HandleHTTPResponse{
		StatusCode: http.StatusSeeOther,
		Headers:    map[string]string{"Cache-Control": "no-store", "Location": "?" + query.Encode() + anchor},
	}
}

func (p *libraryPage) formToken(viewer httproute.Viewer, expiry int64) string {
	key := p.formKey()
	if len(key) == 0 {
		return ""
	}
	mac := hmac.New(sha256.New, key)
	fmt.Fprintf(mac, "%d\x00%d\x00%s", expiry, viewer.UserID, viewer.ProfileID)
	return strconv.FormatInt(expiry, 10) + "." + base64.RawURLEncoding.EncodeToString(mac.Sum(nil))
}

func (p *libraryPage) validFormToken(viewer httproute.Viewer, token string) bool {
	timePart, _, found := strings.Cut(token, ".")
	expiry, err := strconv.ParseInt(timePart, 10, 64)
	if !found || err != nil || expiry < time.Now().Unix() {
		return false
	}
	expected := p.formToken(viewer, expiry)
	return expected != "" && hmac.Equal([]byte(token), []byte(expected))
}

func selectedLibraryIDs(libraries []themeLibrary, submitted []string) ([]string, bool) {
	eligible := make(map[string]bool, len(libraries))
	for _, library := range libraries {
		eligible[library.ID] = true
	}
	selected := make([]string, 0, len(submitted))
	for _, id := range submitted {
		if !eligible[id] || id == "" {
			return nil, false
		}
		if !slices.Contains(selected, id) {
			selected = append(selected, id)
		}
	}
	return selected, true
}

type libraryChoice struct {
	themeLibrary
	Checked bool
}

type libraryPageData struct {
	Theme               string
	Error               string
	FormToken           string
	Saved               bool
	LibraryFormReady    bool
	Choices             []libraryChoice
	LibraryNames        map[string]string
	Preview             *previewReport
	PreviewMessage      string
	PreviewError        string
	RefreshToken        string
	ThemeRefresh        *refreshReport
	ThemeRefreshMessage string
	ThemeRefreshError   string
	ThemeRefreshSearch  libraryRefreshSearch
}

type libraryRefreshSearch struct {
	Libraries []themeLibrary
	LibraryID string
	Query     string
	Searched  bool
	Results   []refreshChoice
	More      bool
}

func libraryChoices(libraries []themeLibrary, selected []string) []libraryChoice {
	choices := make([]libraryChoice, 0, len(libraries))
	for _, library := range libraries {
		choices = append(choices, libraryChoice{themeLibrary: library, Checked: slices.Contains(selected, library.ID)})
	}
	return choices
}

func libraryPageText(status int32, message string) *pluginv1.HandleHTTPResponse {
	return &pluginv1.HandleHTTPResponse{
		StatusCode: status,
		Headers:    map[string]string{"Content-Type": "text/plain; charset=utf-8", "Cache-Control": "no-store"},
		Body:       []byte(message),
	}
}

func renderLibraryPage(status int32, data libraryPageData) (*pluginv1.HandleHTTPResponse, error) {
	var body bytes.Buffer
	if err := librariesTemplate.Execute(&body, data); err != nil {
		return nil, err
	}
	return &pluginv1.HandleHTTPResponse{
		StatusCode: status,
		Headers:    map[string]string{"Content-Type": "text/html; charset=utf-8", "Cache-Control": "no-store"},
		Body:       body.Bytes(),
	}, nil
}

var librariesTemplate = template.Must(template.New("libraries").Parse(`<!doctype html>
<html lang="en" data-theme="{{.Theme}}">
<head>
  <meta charset="utf-8">
  <meta name="viewport" content="width=device-width, initial-scale=1">
  <meta http-equiv="Content-Security-Policy" content="default-src 'none'; style-src 'unsafe-inline'; form-action 'self'; base-uri 'none'">
  <title>ThemeMaker Libraries and Preview</title>
  <style>
    :root { color-scheme: light dark; font: 1rem/1.5 system-ui, sans-serif; }
    [data-theme="light"] { color-scheme: light; }
    [data-theme="dark"] { color-scheme: dark; }
    body { margin: 0; background: Canvas; color: CanvasText; }
    main { max-width: 48rem; margin: clamp(1.5rem, 6vh, 4rem) auto; padding: 0 1.25rem; }
    h1 { font-size: clamp(1.65rem, 5vw, 2.2rem); line-height: 1.15; margin-block: 0 .6rem; }
    h2 { font-size: 1.3rem; margin: 0 0 .6rem; }
    p { margin: 0 0 1rem; }
    nav { margin-bottom: 1rem; }
    a { color: LinkText; }
    section { margin-top: 1.5rem; }
    section + section { border-top: 1px solid ButtonBorder; padding-top: 1.25rem; }
    fieldset { margin: 1.4rem 0 1.15rem; padding: .25rem .85rem; border: 1px solid ButtonBorder; border-radius: .5rem; }
    legend { padding: 0 .35rem; font-weight: 650; }
    label { display: flex; align-items: center; gap: .65rem; min-height: 2.75rem; cursor: pointer; overflow-wrap: anywhere; }
    label + label { border-top: 1px solid ButtonBorder; }
    input[type="checkbox"] { margin: 0; inline-size: 1.15rem; block-size: 1.15rem; flex: none; }
    button { min-height: 2.75rem; padding: .4rem .95rem; border: 1px solid ButtonBorder; border-radius: .35rem; background: ButtonFace; color: ButtonText; font: inherit; font-weight: 650; cursor: pointer; }
    :focus-visible { outline: .16rem solid Highlight; outline-offset: .15rem; }
    .message { border-inline-start: .22rem solid currentColor; padding-inline-start: .65rem; }
    .actions { display: flex; flex-wrap: wrap; gap: .55rem; margin-bottom: 1rem; }
    .counts { display: flex; flex-wrap: wrap; gap: .4rem 1.2rem; }
    .counts div { display: flex; gap: .35rem; }
    .counts dd { margin: 0; font-weight: 650; }
    .series { list-style: none; margin: 0 0 .75rem; padding: 0; border-top: 1px solid ButtonBorder; }
    .series li { padding: .65rem 0; border-bottom: 1px solid ButtonBorder; overflow-wrap: anywhere; }
    .series p { margin: .15rem 0 0; }
    .refresh-search { display: flex; align-items: end; flex-wrap: wrap; gap: .55rem; margin: 1rem 0; }
    .refresh-search label { display: grid; flex: 1 1 12rem; gap: .25rem; }
    .refresh-search input, .refresh-search select { width: 100%; min-width: 0; box-sizing: border-box; min-height: 2.75rem; padding: .35rem .5rem; border: 1px solid ButtonBorder; border-radius: .35rem; font: inherit; }
    .theme-refresh-action { margin-top: .5rem; }
    .theme-refresh-action summary { display: list-item; width: fit-content; cursor: pointer; color: LinkText; }
    .theme-refresh-action form { margin-top: .5rem; }
  </style>
</head>
<body>
  <main>
    <nav aria-label="ThemeMaker navigation"><a href="/admin/plugins/oratorian.thememaker">Back to ThemeMaker settings</a></nav>
    <h1>ThemeMaker</h1>
    <section aria-labelledby="libraries-heading">
      <h2 id="libraries-heading">Libraries</h2>
      <p>Choose which libraries Preview and Generate process. Their series folders must be inside the media root in ThemeMaker settings.</p>
      {{if .Error}}<p class="message" role="alert">{{.Error}}</p>{{end}}
      {{if .Saved}}<p class="message" role="status">Library selection saved.</p>{{end}}
      {{if .LibraryFormReady}}
      <form method="post">
        <input type="hidden" name="form_token" value="{{.FormToken}}">
        {{if .Choices}}
          <fieldset>
            <legend>TV and mixed libraries</legend>
            {{range .Choices}}<label><input type="checkbox" name="library_id" value="{{.ID}}"{{if .Checked}} checked{{end}}> <span>{{.Name}}</span></label>{{end}}
          </fieldset>
        {{else}}
          <p>No TV or mixed libraries are available.</p>
        {{end}}
        <button type="submit">Save selection</button>
      </form>
      {{end}}
    </section>
    <section id="refresh" aria-labelledby="theme-refresh-heading">
      <h2 id="theme-refresh-heading">Refresh a theme</h2>
      <p>Find a series with an existing theme.mp3 and generate a new one from an intro. ThemeMaker keeps a backup of the previous MP3.</p>
      {{if .ThemeRefreshMessage}}<p class="message" role="status">{{.ThemeRefreshMessage}}</p>{{end}}
      {{if .ThemeRefreshError}}<p class="message" role="alert">{{.ThemeRefreshError}}</p>{{end}}
      {{with .ThemeRefresh}}
        {{if .Title}}<p><strong>{{.Title}}</strong></p>{{end}}
        {{if eq .Status "running"}}<p>Theme refresh is running.</p>
        {{else if eq .Status "completed"}}<p>Theme refreshed. The previous MP3 is saved in the series folder as <code>.thememaker-previous-*.mp3.bak</code>.</p>
        {{else if eq .Status "failed"}}<p role="alert">Theme refresh failed. {{.Error}}</p>{{end}}
      {{end}}
      {{if or .ThemeRefresh .ThemeRefreshMessage}}
      <form method="get" action="#refresh">
        <input type="hidden" name="refresh" value="{{.RefreshToken}}">
        {{if .Theme}}<input type="hidden" name="theme" value="{{.Theme}}">{{end}}
        <button type="submit">Check refresh status</button>
      </form>
      {{end}}
      {{with .ThemeRefreshSearch}}
        {{if .Libraries}}
        <form class="refresh-search" method="get" action="#refresh">
          <input type="hidden" name="refresh" value="{{$.RefreshToken}}">
          {{if $.Theme}}<input type="hidden" name="theme" value="{{$.Theme}}">{{end}}
          {{$libraryID := .LibraryID}}
          <label>Library
            <select name="refresh_library" required>
              {{range .Libraries}}<option value="{{.ID}}"{{if eq .ID $libraryID}} selected{{end}}>{{.Name}}</option>{{end}}
            </select>
          </label>
          <label>Series title <input type="search" name="refresh_query" value="{{.Query}}" maxlength="512" required></label>
          <button type="submit">Find series</button>
        </form>
        {{else if $.LibraryFormReady}}
          <p>Save at least one library above to search for a series.</p>
        {{end}}
        {{if .Searched}}
          {{if .Results}}
          <ul class="series" aria-label="Series with an existing theme MP3">
            {{range .Results}}
            <li>
              <strong>{{.Title}}</strong>
              <details class="theme-refresh-action">
                <summary aria-label="Refresh theme for {{.Title}}">Refresh theme</summary>
                <form method="post">
                  <input type="hidden" name="form_token" value="{{$.FormToken}}">
                  <input type="hidden" name="library_id" value="{{.LibraryID}}">
                  <input type="hidden" name="series_id" value="{{.SeriesID}}">
                  <label><input type="checkbox" name="confirm_refresh" value="1" required> <span>Replace the existing theme.mp3 for {{.Title}}</span></label>
                  <button type="submit" name="action" value="refresh_theme">Refresh theme</button>
                </form>
              </details>
            </li>
            {{end}}
          </ul>
          {{else}}
          <p>No matching series with an existing theme.mp3.</p>
          {{end}}
          {{if .More}}<p>More series match. Enter a more specific title to narrow the results.</p>{{end}}
        {{end}}
      {{end}}
    </section>
    <section id="preview" aria-labelledby="preview-heading">
      <h2 id="preview-heading">Preview</h2>
      <p>See which episodes would supply theme songs. Preview leaves media files untouched.</p>
      <div class="actions">
        {{if .FormToken}}
        <form method="post">
          <input type="hidden" name="form_token" value="{{.FormToken}}">
          <button type="submit" name="action" value="preview">Run Preview</button>
        </form>
        {{end}}
        <form method="get" action="#preview">
          <input type="hidden" name="refresh" value="{{.RefreshToken}}">
          {{if .Theme}}<input type="hidden" name="theme" value="{{.Theme}}">{{end}}
          <button type="submit">Refresh results</button>
        </form>
      </div>
      {{if .PreviewMessage}}<p class="message" role="status">{{.PreviewMessage}}</p>{{end}}
      {{if .PreviewError}}<p class="message" role="alert">{{.PreviewError}}</p>{{end}}
      {{with .Preview}}
        {{if eq .Status "running"}}<p>Preview is running.</p>
        {{else if eq .Status "no_libraries"}}<p>Choose and save at least one library before running Preview.</p>
        {{else if eq .Status "failed"}}<p>Preview stopped before finishing. {{.Error}}</p>
        {{else if eq .Status "completed"}}<p>Preview completed.</p>{{end}}
        {{if not .StartedAt.IsZero}}<p>Started <time datetime="{{.StartedAt.UTC.Format "2006-01-02T15:04:05Z"}}">{{.StartedAt.UTC.Format "2006-01-02 15:04:05 UTC"}}</time>.</p>{{end}}
        {{if and (eq .Status "failed") .Result}}<p>Processed {{.Result.ProcessedSeries}} of {{.Result.TotalSeries}} series.</p>{{end}}
        {{with .Result}}
          <dl class="counts">
            <div><dt>Series</dt><dd>{{.TotalSeries}}</dd></div>
            <div><dt>Planned</dt><dd>{{.Planned}}</dd></div>
            <div><dt>Existing</dt><dd>{{.Existing}}</dd></div>
            <div><dt>Skipped</dt><dd>{{.Skipped}}</dd></div>
            <div><dt>Failed</dt><dd>{{.Failed}}</dd></div>
          </dl>
          {{if .Details}}
          <ul class="series" aria-label="Preview results by series">
            {{range .Details}}
            <li>
              <strong>{{.Title}}</strong>{{with index $.LibraryNames .LibraryID}} · {{.}}{{end}} · {{.Status}}
              {{if .Source}}<p>{{or .SourcePath .Source}} · {{printf "%.3f to %.3f seconds" .StartSeconds .EndSeconds}}</p>{{end}}
              {{if .Reason}}<p>{{.Reason}}</p>{{end}}
            </li>
            {{end}}
          </ul>
          {{end}}
          {{if .DetailsOmitted}}<p>This report omits details for {{.DetailsOmitted}} series.</p>{{end}}
        {{end}}
      {{else}}
        {{if not .PreviewError}}<p>No Preview results yet.</p>{{end}}
      {{end}}
    </section>
  </main>
</body>
</html>`))
