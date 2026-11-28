# ThemeMaker for Silo

ThemeMaker creates one `theme.mp3` in each TV series folder from an episode intro that Silo has already marked. Tick the libraries you want to process. Episodes can be in season, disc, or other subfolders under the series. ThemeMaker uses the median intro length from up to seven eligible episodes, looking through seasons for intros between 5 and 180 seconds. FFmpeg extracts the audio and fades both ends.

## Install and configure

Use a Silo build that supports the v2 admin catalog listing, local theme songs, plugin default schedules, `stay_running`, and plugin admin pages. Build the binary for the operating system and architecture where Silo runs. In **Admin > Integrations > Plugins > Catalog**, open **Install from a file** and upload your trusted binary. Open ThemeMaker on the **Installed** tab and save its settings. [Silo plugin upload](https://github.com/Silo-Server/silo-server/blob/main/web/src/components/admin/plugins/PluginSourcePanels.tsx) · [SDK compatibility](https://github.com/Silo-Server/silo-plugin-sdk/blob/main/docs/compatibility.md)

| Setting | Value |
| --- | --- |
| `server_url` | Silo's base URL, reachable from the plugin process, such as `http://127.0.0.1:8090`. |
| `api_key` | In **Admin > Access > API Keys**, create a dedicated key owned by an administrator with `admin:catalog:paths` and `catalog:read`. On a compatible build without those scopes, use an unscoped administrator key. |
| `media_root` | Absolute folder path containing the series folders you want to process, as seen by Silo and the plugin. For libraries under `/media/tv` and `/media/anime`, use `/media` to cover both. |
| `ffmpeg_path` | Absolute path to FFmpeg with `libmp3lame` support. If blank, ThemeMaker checks `PATH` and then `/usr/lib/jellyfin-ffmpeg/ffmpeg`. |
| `generation_enabled` | Off by default. Turn it on after reviewing a preview. |
| `max_themes` | Maximum number of new themes written per Generate run across all selected libraries. Defaults to `1`. |

After saving the connection settings, open **ThemeMaker Libraries and Preview** from ThemeMaker's actions menu. Tick the enabled TV or mixed libraries you want and select **Save selection**. The new selection applies on the next run. An empty selection pauses Preview and Generate. Use **Back to ThemeMaker settings** to return to the Silo admin page.

If you are upgrading from v0.1, open the picker before editing the connection settings. Your previous library appears checked if it is still available. Save the checklist to keep the selection separately from the connection settings.

Preview needs read access to the library. Generation also needs a writable media mount and a filesystem that supports hard links for publishing completed files. ThemeMaker preserves existing themes, including series with a `theme-music` directory. It skips ambiguous series folders, symlinks, `.strm` files, and episodes without a usable intro.

## Run and play themes

Select **Run Preview** in **ThemeMaker Libraries and Preview**. The page shows the latest report with the proposed episodes, intro timestamps, skip reasons, and errors. Use **Refresh results** while a run is in progress. Preview runs started from **Admin > Server > Scheduled Tasks** also update the report there. Additional Preview requests acknowledge the active run. The report shows when the background scan has finished.

ThemeMaker paces its catalog reads. If Silo returns HTTP 429, ThemeMaker honors `Retry-After` and retries. If the rate limit persists, Preview shows the results collected before the run stopped.

After reviewing the preview, enable generation in the plugin settings and run **ThemeMaker Generate** from **Scheduled Tasks**.

To replace an existing `theme.mp3`, open **Refresh a theme** in **ThemeMaker Libraries and Preview**. Choose a saved library, search for the series title, then confirm **Refresh theme** on that series. This manual action is available with scheduled generation disabled. ThemeMaker stores the previous MP3 in the series folder as `.thememaker-previous-*.mp3.bak`. Use **Check refresh status** to see the result.

Preview defaults to startup. Generate defaults to 03:19 in the Silo process time zone. Clear a task's triggers in Silo to keep it available through **Run Now** alone. Jobs still running after four seconds continue in the plugin process for up to 30 minutes. [Silo task schedules](https://github.com/Silo-Server/silo-server/blob/main/docs/admin-tasks-api.md)

Silo discovers the saved audio through library monitoring or a scan. If the theme does not appear after generation, scan the library. Turn on **Theme music** in the web profile's title page settings to hear it. [Silo theme audio](https://github.com/Silo-Server/silo-server/blob/main/docs/catalog-api.md#local-theme-songs)

## Network access and data

ThemeMaker sends authenticated GET requests to the Silo URL you configure and refuses redirects. It reads the selected libraries, catalog file paths, and stored intro markers. Silo stores the API key as a plugin secret and keeps the library selection and latest Preview and refresh reports in plugin state.

FFmpeg reads local episode files. ThemeMaker writes `theme.mp3`, temporary encoding files, and explicit refresh backups in the selected series folders under the configured media root.

## Support

Report setup problems and bugs on [GitHub Issues](https://github.com/Oratorian/silo-plugin-thememaker/issues). Include the ThemeMaker and Silo versions, your platform, and the relevant Preview or refresh error with private paths and credentials removed.

## Build

Use Go 1.26.11 or newer. Run `go test ./...` from the repository root.

### Windows PowerShell

```powershell
New-Item -ItemType Directory -Force dist | Out-Null
go build -trimpath -o dist/thememaker-windows-amd64.exe .
```

### Linux amd64 from a POSIX shell

```sh
mkdir -p dist
CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build -trimpath -o dist/thememaker-linux-amd64 .
```

For Linux ARM64, use `GOARCH=arm64` and name the output `dist/thememaker-linux-arm64`. The resulting binary includes its manifest and supports the `manifest` subcommand.

## License

ThemeMaker is licensed under the GNU General Public License version 3 (`GPL-3.0-only`). See [LICENSE](LICENSE).
