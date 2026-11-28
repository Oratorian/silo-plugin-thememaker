package main

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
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
)

const librariesRoute = "/libraries"

type libraryPage struct {
	pluginv1.UnimplementedHttpRoutesServer
	task          *themeTask
	host          func() librarySelectionStore
	listLibraries func(context.Context) ([]themeLibrary, error)
	formKey       func() []byte
}

func newLibraryPage(task *themeTask) *libraryPage {
	return &libraryPage{
		task:          task,
		host:          runtimeSelectionStore,
		listLibraries: task.themeLibraries,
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
			return libraryPageText(http.StatusForbidden, "The libraries form expired. Go back and reload the page before saving."), nil
		}
		submitted = form["library_id"]
	}
	query := req.GetQuery().GetFields()
	theme := query["theme"].GetStringValue()
	if theme != "light" && theme != "dark" {
		theme = viewer.Theme
	}
	data := libraryPageData{Theme: theme}
	host := p.host()
	if host == nil {
		data.Error = "ThemeMaker could not reach Silo. Reload this page and try again."
		return renderLibraryPage(http.StatusServiceUnavailable, data)
	}
	libraries, err := p.listLibraries(ctx)
	if err != nil {
		log.Printf("ThemeMaker could not list libraries: %v", err)
		data.Error = "ThemeMaker could not load libraries. Check the Silo URL and administrator API key in the plugin settings, then reload this page."
		return renderLibraryPage(http.StatusServiceUnavailable, data)
	}
	selected, err := p.task.libraryIDs(ctx, host)
	if err != nil {
		log.Printf("ThemeMaker could not read its library selection: %v", err)
		data.Error = "ThemeMaker could not load the saved selections. Reload this page and try again."
		return renderLibraryPage(http.StatusServiceUnavailable, data)
	}
	data.FormToken = p.formToken(viewer, time.Now().Add(10*time.Minute).Unix())
	if data.FormToken == "" {
		data.Error = "ThemeMaker could not prepare the libraries form. Reload this page and try again."
		return renderLibraryPage(http.StatusServiceUnavailable, data)
	}
	if method == http.MethodGet {
		data.Choices = libraryChoices(libraries, selected)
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
	redirect := url.Values{"saved": {"1"}}
	if theme == "light" || theme == "dark" {
		redirect.Set("theme", theme)
	}
	return &pluginv1.HandleHTTPResponse{
		StatusCode: http.StatusSeeOther,
		Headers:    map[string]string{"Cache-Control": "no-store", "Location": "?" + redirect.Encode()},
	}, nil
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
	Theme     string
	Error     string
	FormToken string
	Saved     bool
	Choices   []libraryChoice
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
  <title>ThemeMaker Libraries</title>
  <style>
    :root { color-scheme: light dark; font: 1rem/1.5 system-ui, sans-serif; }
    [data-theme="light"] { color-scheme: light; }
    [data-theme="dark"] { color-scheme: dark; }
    body { margin: 0; background: Canvas; color: CanvasText; }
    main { max-width: 39rem; margin: clamp(2rem, 7vh, 5rem) auto; padding: 0 1.25rem; }
    h1 { font-size: clamp(1.65rem, 5vw, 2.2rem); line-height: 1.15; margin-block: 0 .6rem; }
    p { margin: 0 0 1rem; }
    fieldset { margin: 1.4rem 0 1.15rem; padding: .25rem .85rem; border: 1px solid ButtonBorder; border-radius: .5rem; }
    legend { padding: 0 .35rem; font-weight: 650; }
    label { display: flex; align-items: center; gap: .65rem; min-height: 2.75rem; cursor: pointer; overflow-wrap: anywhere; }
    label + label { border-top: 1px solid ButtonBorder; }
    input[type="checkbox"] { margin: 0; inline-size: 1.15rem; block-size: 1.15rem; flex: none; }
    button { min-height: 2.75rem; padding: .4rem .95rem; border: 1px solid ButtonBorder; border-radius: .35rem; background: ButtonFace; color: ButtonText; font: inherit; font-weight: 650; cursor: pointer; }
    :focus-visible { outline: .16rem solid Highlight; outline-offset: .15rem; }
    .message { border-inline-start: .22rem solid currentColor; padding-inline-start: .65rem; }
  </style>
</head>
<body>
  <main>
    <h1>ThemeMaker Libraries</h1>
    <p>Choose which libraries Preview and Generate process. Their series folders must be inside the media root in ThemeMaker settings.</p>
    {{if .Error}}<p class="message" role="alert">{{.Error}}</p>{{end}}
    {{if .Saved}}<p class="message" role="status">Library selection saved.</p>{{end}}
    {{if .FormToken}}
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
  </main>
</body>
</html>`))
