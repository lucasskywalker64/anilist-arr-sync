# AniList-Arr-Sync

[![Latest stable release](https://img.shields.io/github/v/release/lucasskywalker64/anilist-arr-sync?label=stable)](https://github.com/lucasskywalker64/anilist-arr-sync/releases/latest)    [![CI (main)](https://img.shields.io/github/actions/workflow/status/lucasskywalker64/anilist-arr-sync/ci.yml?branch=main&event=push&label=CI%20%28main%29)](https://github.com/lucasskywalker64/anilist-arr-sync/actions/workflows/ci.yml?query=branch%3Amain+event%3Apush)    [![Latest pre-release](https://img.shields.io/github/v/release/lucasskywalker64/anilist-arr-sync?include_prereleases&sort=semver&label=pre-release)](https://github.com/lucasskywalker64/anilist-arr-sync/releases)    [![CI (develop)](https://img.shields.io/github/actions/workflow/status/lucasskywalker64/anilist-arr-sync/ci.yml?branch=develop&event=push&label=CI%20%28develop%29)](https://github.com/lucasskywalker64/anilist-arr-sync/actions/workflows/ci.yml?query=branch%3Adevelop+event%3Apush)    [![License: AGPL-3.0-only](https://img.shields.io/badge/license-AGPL--3.0--only-blue)](LICENSE)    [![Platforms: Windows and Linux](<https://img.shields.io/badge/platforms-Windows%20%7C%20Linux-blue>)](#install-and-run)

**Keep your anime library in sync with AniList.**

AniList-Arr-Sync connects your AniList lists to Sonarr and Radarr, so you can manage
what you want to watch without adding every title by hand. Choose which list
statuses to follow, then synchronize manually or on a schedule.

A web dashboard helps you review matches, resolve ambiguous titles, and preview
changes before applying them. Anime series go to Sonarr, movies go to Radarr,
and your existing download and library settings stay under your control.

[Download](https://github.com/lucasskywalker64/anilist-arr-sync/releases)
| [Installation](#install-and-run)
| [Features](#features)
| [Report a problem](https://github.com/lucasskywalker64/anilist-arr-sync/issues)
| [Privacy](PRIVACY.md)

[![Dashboard overview showing synchronization status, review queue, and staged actions](.github/images/dashboard.png)](.github/images/dashboard.png)

Screenshots show sample data. Open any image to view it at full resolution.

## Features

### Follow the lists you choose

Choose which AniList statuses to follow, such as Watching or Planning, with
separate selections for series and movies. Match your Sonarr and Radarr libraries
to the lists you actually use.

[![AniList status selections for series and movie lists](.github/images/selected-lists.png)](.github/images/selected-lists.png)

### Resolve uncertain matches

Review titles that need a closer look, compare suggested matches, and confirm
the right series, movie, or season. Save manual overrides for future syncs, or
ignore a title you do not want to import.

[![Reviewing an ambiguous Attack on Titan season and its suggested match](.github/images/resolve-match.png)](.github/images/resolve-match.png)

### Preview changes before applying them

Use a dry run to inspect proposed additions and monitoring changes before sending
them to Sonarr or Radarr. The staged preview lets you apply or reject individual
actions. The setup wizard offers a one-time dry run after saving your settings,
or you can enable persistent Dry Run Mode in Settings.

[![Staged additions and monitoring changes with Apply and Reject controls](.github/images/staged-changes.png)](.github/images/staged-changes.png)

### Keep synchronization running automatically

Set a synchronization schedule and check the history to see when each run
finished, how many titles it scanned, and what changed in Sonarr and Radarr.
You can also start a sync manually whenever you need one.

[![Synchronization history with scheduled and manual runs and their results](.github/images/sync-history.png)](.github/images/sync-history.png)

Local backups, Discord notifications, and custom webhooks help you keep track of
your installation. Run the app directly, as a Windows service, in the Windows tray,
or in a container.

## Getting started

You need your AniList username and an existing Sonarr or Radarr installation for
the types of anime you want to manage. Have its URL and API key ready for setup.
Sonarr and Radarr continue to manage downloads and media files through their own
settings.

Choose an installation method below, open the dashboard, and follow the setup
wizard to connect your services. Review your first dry run before applying
changes. Prebuilt downloads do not require Go, Node.js, or other developer tools.

## Install and run

Choose the native architecture for your machine from [GitHub Releases](https://github.com/lucasskywalker64/anilist-arr-sync/releases).

| Installation      | Supported targets                      | How to run                                       |
| ----------------- | -------------------------------------- | ------------------------------------------------ |
| Portable archive  | Linux amd64/arm64, Windows amd64/arm64 | Extract the executable and run it directly.      |
| Windows installer | Windows amd64/arm64                    | Choose Windows service or desktop tray mode.     |
| Container         | Linux amd64/arm64                      | Persist application data at `/config`.         |

Verify direct downloads using the [code signing policy](CODE_SIGNING.md).

### Portable executable

On Windows, extract the ZIP and start the executable from PowerShell:

```powershell
.\anilist-arr-sync.exe --bind-address 127.0.0.1
```

Launching the Windows executable without arguments opens a visible console;
closing it shuts down the application. Installed tray shortcuts use `--tray`
and run without a console window. Command-line launches reuse the calling
terminal and preserve redirected output. Windows shells
can return immediately for GUI executables. For scripts that need to wait and
read the exit code, use `Start-Process -Wait -PassThru` in PowerShell or
`start /wait "" anilist-arr-sync.exe --sync` in cmd.exe.

On Linux, extract the archive and run:

```sh
./anilist-arr-sync --bind-address 127.0.0.1
```

Open `http://localhost:7171`. Complete the administrator and service setup,
configure the AniList username and at least one Sonarr or Radarr connection, then
select its quality profile and root folder. Review the first dry-run results
before applying changes.

These commands bind to localhost. The configuration default is `0.0.0.0`, with
Forms authentication and authentication bypass for configured local networks.
Configure authentication, TLS or a trusted reverse proxy, and network access
before making the dashboard available remotely.

### Windows installer

The installer requires administrator privileges. On **Select Additional Tasks**,
you can create a desktop icon and choose whether the app starts at boot as a
Windows service, at sign-in as a tray app, or only when you start it manually.
Manual startup runs the same tray app from the Start menu or desktop shortcut.
Installing the tray app requires the signed-in account to be an administrator.
The desktop icon opens the dashboard in either mode. If the service is stopped,
Windows may prompt for administrator approval to start it. In tray mode, the
icon starts the app if needed.

On the final page, **Start AniList-Arr-Sync** is checked by default. Click
**Finish** to start the selected mode and open the dashboard. Clear the box
to skip the immediate launch. Fresh silent installs also skip the immediate
launch. Silent upgrades resume a Windows service that was already running.

Double-click the tray icon to open the dashboard, or use its right-click menu to
open the dashboard or quit.

Both modes retain data in `%ProgramData%\AniList-Arr-Sync` by default. Upgrades
preserve the data location. Use Windows Installed
Apps or the generated uninstaller to remove an installer-based installation.
Uninstalling preserves local application data by default, with an opt-in option
during interactive uninstall (or `/DELETEAPPDATA` for unattended uninstall) to
permanently remove the recorded local data directory without affecting Sonarr,
Radarr, or AniList.

### Container

```sh
docker run --detach --name anilist-arr-sync \
  --publish 127.0.0.1:7171:7171 \
  --volume anilist-arr-sync:/config \
  ghcr.io/lucasskywalker64/anilist-arr-sync:latest
```

Or save this as `compose.yaml` and run `docker compose up -d`:

```yaml
services:
  anilist-arr-sync:
    image: ghcr.io/lucasskywalker64/anilist-arr-sync:latest
    restart: unless-stopped
    ports:
      - "127.0.0.1:7171:7171"
    volumes:
      - anilist-arr-sync:/config

volumes:
  anilist-arr-sync:
```

The image runs as uid 65532. Named volumes retain configuration, database, and
backups; bind mounts must allow that uid to write to `/config`. Replace the
container image to update. Use `:latest` for the highest stable version or
`:develop` for the highest version across stable releases and release candidates.
Use a version tag to pin a release. Stop and remove the container to uninstall it;
remove its persistent volume separately only when you intend to delete its data.

For a portable installation, stop the application and delete its executable to
remove the program.
Deleting the executable does not delete configuration, database, or backups.

## Runtime and data

| Option                         | Purpose                                                                           |
| ------------------------------ | --------------------------------------------------------------------------------- |
| `--config`                   | Choose the configuration file.                                                    |
| `--data-dir`                 | Choose persistent application storage.                                            |
| `--port`, `--bind-address` | Override the listener for this process without saving those overrides.            |
| `--sync`                     | Run one synchronization, print a summary, and exit.                               |
| `--no-browser`               | Suppress automatic browser launch.                                                |
| `--tray`                     | Run with a Windows notification-area icon.                                        |
| `--version`                  | Print build version and commit.                                                   |
| `--license`                  | Print the license, dependency notices, and source links without starting the app. |

`--sync` exits with code 0 on success and 1 on error.

Environment overrides use `ANILIST_SYNC__[NAMESPACE]__[KEY]`. Common examples:

| Variable                                                           | Purpose                                                               |
| ------------------------------------------------------------------ | --------------------------------------------------------------------- |
| `ANILIST_SYNC__SERVER__BINDADDRESS`                              | Listener address, for example `0.0.0.0`.                            |
| `ANILIST_SYNC__SERVER__PORT`                                     | HTTP port, for example `7171`.                                      |
| `ANILIST_SYNC__SERVER__URLBASE`                                  | Reverse-proxy subpath, for example `/anilist-sync`.                 |
| `ANILIST_SYNC__SERVER__ENABLESSL`                                | Enable the application's HTTPS listener with `true`.                |
| `ANILIST_SYNC__SERVER__SSLPORT`                                  | HTTPS listener port; must differ from the HTTP port.                  |
| `ANILIST_SYNC__SERVER__SSLCERTPATH`                              | Path to the TLS certificate inside the application host or container. |
| `ANILIST_SYNC__SERVER__SSLKEYPATH`                               | Path to the TLS private key inside the application host or container. |
| `ANILIST_SYNC__ANILIST__USERNAME`                                | AniList username to synchronize.                                      |
| `ANILIST_SYNC__SONARR__URL`, `ANILIST_SYNC__RADARR__URL`       | Sonarr and Radarr base URLs.                                          |
| `ANILIST_SYNC__SONARR__APIKEY`, `ANILIST_SYNC__RADARR__APIKEY` | Credentials for the respective service.                               |
| `ANILIST_SYNC__LOG__LEVEL`                                       | Application log level, for example `Info`.                          |

The [environment parser](internal/config/env.go) lists all supported overrides.
At startup, environment values override `config.xml`; explicit `--port` and
`--bind-address` flags override the effective listener values for that process.
Change the environment in your service or Compose configuration and restart the
process or recreate the container to apply it. Environment overrides are reapplied
when configuration loads, so change them at their source rather than relying on
dashboard edits to override them.

Set **URL Base** under Settings > General for a reverse-proxy subpath. The advanced
**Enable SSL** and **SSL Port** settings control the application's HTTPS listener;
provide certificate and private-key paths through `SslCertPath` and `SslKeyPath`
in `config.xml`, or the environment variables above. The corresponding XML fields
are `UrlBase`, `EnableSsl`, and `SslPort`. Restart after listener changes.
When a reverse proxy terminates TLS, configure its certificate at the proxy.

Default data locations are:

- Containers: `/config`.
- Windows: `%ProgramData%\AniList-Arr-Sync`, falling back to
  `%APPDATA%\AniList-Arr-Sync` for a directly launched process when necessary.
- Linux and other direct launches: `$XDG_CONFIG_HOME/anilist-arr-sync`, or
  `~/.config/anilist-arr-sync` when `XDG_CONFIG_HOME` is unset.

Startup creates configuration and an API key when missing. Relative database and
backup paths resolve under the data directory. The scheduler stays idle until
AniList and at least one Servarr connection are configured. Backups follow the
configured retention policy. Restart after changing settings that the dashboard
marks as requiring a restart.

The header actions menu provides Restart, Shutdown, and Keyboard Shortcuts.
Restart reloads configuration and reconstructs the runtime in the same process.
Browser sessions survive regular restarts; process restarts, protocol changes,
and database changes require signing in again. Shutdown is disabled in containers.
SIGINT and SIGTERM request graceful shutdown with a 15-second deadline.

When changing from HTTPS to HTTP, a temporary status listener on the old HTTPS
address allows the dashboard to reconnect to the new instance. It expires after
one minute. The overlay offers a manual reconnect link if automatic reconnection
fails. Browser HTTPS enforcement and reverse-proxy routing still apply.

See the [privacy policy](PRIVACY.md) for stored data and external requests. Stop
the application before removing its data directory, backups, or storage paths
configured outside that directory.

## Dashboard widgets

`GET /api/v1/summary` returns a flat JSON snapshot of sync status, live queue
counts, schedule state, and library totals for external dashboards such as
Homepage, Homarr, or Glance. Responses set `Cache-Control: no-store` and use
the same authentication and `AllowedHosts` checks as other `/api/v1/` endpoints.
Authenticate widget requests with the `X-Api-Key` header using the API key from
Settings > General (or `ApiKey` in `config.xml`).

| Field                | Type            | Description                                                                                 |
| -------------------- | --------------- | ------------------------------------------------------------------------------------------- |
| `status`             | string          | `"RUNNING"` during a Sync Run, else latest run status (`"SUCCESS"`, `"PARTIAL"`, `"FAILED"`), or `"IDLE"` before any run. |
| `running`            | boolean         | Whether a Sync Run is currently in progress.                                                |
| `pendingReview`      | integer         | Live count of pending items in the Review Queue.                                            |
| `pendingStaged`      | integer         | Live count of pending Staged Actions from dry-run syncs.                                    |
| `itemsScanned`       | integer         | Items scanned during the latest completed Sync Run (`0` before any run).                    |
| `lastSyncDurationMs` | integer         | Duration in milliseconds of the latest completed Sync Run (`0` before any run).             |
| `lastSyncAt`         | string or `null` | UTC RFC 3339 start time of the latest completed Sync Run, or `null` before any run.         |
| `nextSyncAt`         | string or `null` | UTC RFC 3339 time of the next scheduled Sync Run, or `null` when unscheduled.               |
| `lastSyncErrorCount` | integer         | Number of errors recorded by the latest completed Sync Run (`0` before any run).            |
| `total`              | integer         | Total entries tracked in the library.                                                       |
| `monitored`          | integer         | Library entries currently monitored.                                                        |
| `unmonitored`        | integer         | Library entries currently unmonitored.                                                      |
| `sonarrCount`        | integer         | Library entries mapped to Sonarr.                                                           |
| `radarrCount`        | integer         | Library entries mapped to Radarr.                                                           |
| `watchingCount`      | integer         | Library entries with AniList status `CURRENT`.                                              |
| `planningCount`      | integer         | Library entries with AniList status `PLANNING`.                                             |
| `completedCount`     | integer         | Library entries with AniList status `COMPLETED`.                                            |

Example [Homepage](https://gethomepage.dev/) `customapi` widget in
`services.yaml`:

```yaml
- AniList-Arr-Sync:
    href: http://anilist-arr-sync:7171
    widget:
      type: customapi
      url: http://anilist-arr-sync:7171/api/v1/summary
      headers:
        X-Api-Key: your-api-key
      mappings:
        - field: status
          label: Status
        - field: pendingReview
          label: Review
          format: number
        - field: monitored
          label: Monitored
          format: number
        - field: total
          label: Library
          format: number
```

## Releases and updates

| Channel | Identity and signing                                                                                       |
| ------- | ---------------------------------------------------------------------------------------------------------- |
| Stable  | Semantic version from `main`; Windows Authenticode signatures apply when enabled for the release (see release notes). |
| Pre-release | Semantic version `-rc.N` tag from `develop`; Windows executables omit Authenticode signing. |

Both channels require final SHA256 checksums and a Minisign signature of
`checksums.txt`. The [code signing policy](CODE_SIGNING.md) defines verification
and signing requirements for each channel.

For SignPath Foundation-sponsored releases: Free code signing provided by
[SignPath.io](https://about.signpath.io/), certificate by
[SignPath Foundation](https://signpath.org/).

Direct downloads and Windows installer installations use the built-in updater.
Stable is the default: `UpdateBranch=main`. Select `UpdateBranch=develop` to opt
into pre-releases. Automatic updating is a separate setting and defaults to false.
Source builds require the trusted public-key build input to verify updates;
missing verification configuration blocks built-in updates.

Containers update through image replacement, so built-in executable replacement
is disabled in containerized deployments. A directly launched process also needs
permission to replace its executable, which can require elevation under Program
Files.

## Build and development

See [SOURCE.md](SOURCE.md) for source downloads, dependency sources, prerequisites,
and build instructions.

The frontend is embedded in the executable. Build it before compiling the Go
application so the executable includes the current dashboard.

With GNU Make installed, `make build` creates the application executable and
`make help` lists every individual target. `make all` builds the app and runs
frontend tests, Go race tests, typechecking, license-notice verification, Go
format/lint checks, packaging tests, and (on Windows) the installer build and
non-admin process tests. Run `make verify-elevated` in an Administrator shell to
also run the elevated Windows installer lifecycle tests. See the
[Make targets and prerequisites](SOURCE.md#build-and-run-a-modified-version)
for details and cleanup. The equivalent development checks can also
be run directly:

```sh
npm ci --prefix web
npm run check --prefix web
npm test --prefix web
npm run build --prefix web
python packaging/licenses.py --check
go build ./cmd/anilist-arr-sync
go test -race ./...
go vet ./...
go run github.com/golangci/golangci-lint/v2/cmd/golangci-lint@v2.14.0 run
```

The race detector requires a working CGO C compiler. Normal release executables
support builds with CGO disabled.

Release builds support `CGO_ENABLED=0` and embed their version, full commit, and
build date. The trusted Minisign public-key line is supplied with
`-X main.updatePublicKey=PUBLIC_KEY_LINE`; private signing material is not a build
input to the application.

## Credits

- [Fribb/anime-lists](https://github.com/Fribb/anime-lists) for community anime
  ID mappings used to match AniList entries with TVDB and TMDB.
- [AniList](https://anilist.co/) for the GraphQL API and anime metadata.
- [Sonarr](https://sonarr.tv/) and [Radarr](https://radarr.video/) for media
  management APIs and Servarr interface conventions.

## License and source

Copyright (C) 2026 AniList-Arr-Sync contributors. The project's original code is
licensed under the [GNU Affero General Public License, version 3 only](LICENSE),
SPDX identifier `AGPL-3.0-only`. This software comes with no warranty.
Third-party components retain the licenses and notices in
[THIRD_PARTY_NOTICES.txt](THIRD_PARTY_NOTICES.txt).

The application's **License and source** link and `anilist-arr-sync --license`
provide source for the exact build. [SOURCE.md](SOURCE.md) explains dependency
source, build instructions, and requirements for modified hosted versions.
