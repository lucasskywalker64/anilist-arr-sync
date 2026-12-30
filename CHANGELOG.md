# Changelog

All notable changes to AniList-Arr-Sync are documented in this file.

The format is based on [Keep a Changelog](https://keepachangelog.com/en/1.1.0/), and
this project uses [Semantic Versioning](https://semver.org/spec/v2.0.0.html).

## [v1.2.0] - 2026-12-30

Feature and reliability release adding concise episode and scope details to
Activity History, sanitized user-facing errors at API and sync boundaries,
reduced Servarr/SkyHook API traffic during syncs, and reactive UI fixes in
Settings.

### Added

- Concise `Details` column and modal `Summary` row in `Activity -> History`
  using existing event metadata, preserving scope and cleanup context when
  rejecting a Staged Action.

### Changed

- Separated verbose diagnostic errors (kept in console, file logs, and System
  Events) from sanitized user-facing messages at HTTP, Sync Run, Review Queue,
  Staged Action, and notification boundaries.
- Added local and CI security scanning gates (gitleaks, semgrep, trivy, and
  govulncheck) and expanded `golangci-lint` checks.

### Fixed

- Split local Sonarr library lookups from SkyHook metadata lookups and cached
  libraries, tags, episodes, and new-series lookups per Sync Run to reduce
  redundant API calls.
- Resolved Country Profile Override profile names reactively once Sonarr and
  Radarr quality profiles load or refresh.
- Updated Settings per-field dirty indicators reactively from `savedConfig` and
  `formConfig`, including the General tab password fields.
- Kept the `:develop` container tag pointed at the highest stable or RC image
  and serialized container publication across stable and RC workflows.

**Full Changelog**: https://github.com/lucasskywalker64/anilist-arr-sync/compare/v1.1.1...v1.2.0

## [v1.1.1] - 2026-12-11

Patch release fixing Sonarr episode monitoring and search scoping for untagged
series with existing watch progress and full-season multi-cour AniList entries.

### Fixed

- Preserved watched-episode progress during additive Sonarr monitoring on
  untagged series so already-watched episodes are not re-monitored when
  `UnmonitorWatched` is enabled.
- Recognized multi-cour Sonarr seasons spanned by a single full-season AniList
  entry (without `Part` or `Cour` markers) as whole-season instead of slicing
  to cour 1, fixing both monitoring and post-midseason watched/completed
  cleanup.
- Scoped episode-level Sonarr monitoring searches to `EpisodeSearch` instead of
  falling back to `SeasonSearch` on split-cour slices.

**Full Changelog**: https://github.com/lucasskywalker64/anilist-arr-sync/compare/v1.1.0...v1.1.1

## [v1.1.0] - 2026-12-10

Major feature and reliability update adding item-level Activity History,
structured logging with System Events and Log Files views, an in-app Updates
changelog feed, a dashboard widget summary endpoint, and hardened AniList rate
limiting.

### Added

- Item-level Activity History (`Activity -> History` and
  `GET /api/v1/activity/history`) recording concrete Sonarr and Radarr
  additions, monitoring changes, deletions, Review Queue resolutions, Blocklist
  updates, Mapping Override edits, and rejected Staged Actions with filtering,
  search, pagination, and detail modals.
- Structured `log/slog` logging pipeline writing to console, size-rotated log
  files (`logs/anilist-arr-sync.log`), and a capped `logs.db` events database,
  with live reconfiguration in `Settings -> General` (`LogLevel`,
  `ConsoleLogLevel`, `LogSizeLimit`, `LogRotate`) and new `System -> Events`
  and `System -> Log Files` views.
- Per-version changelog feed on `System -> Updates` for both `main` and
  `develop` branches (including read-only visibility on container installs),
  with 15-minute caching and an embedded `CHANGELOG.md` offline fallback.
- Read-only `GET /api/v1/summary` endpoint returning a flat 17-field JSON
  snapshot of Sync Run state, live Review Queue and Staged Action counts,
  schedule timing, and library totals for dashboard widgets such as Homepage,
  Homarr, and Glance.
- Configurable deletion grace period (`DeleteGraceMinutes`, default 60 minutes,
  override via `ANILIST_SYNC__SYNC__DELETEGRACEMINUTES`) that defers live media
  file deletions shortly after AniList updates to avoid removing files during
  playback.
- Automatic concurrent loading of Sonarr and Radarr quality profiles and root
  folders when opening `Settings -> Servarr`.

### Changed

- Reorganized `Settings -> Sync` into `AniList & Sync`, `Cleanup Policy`, and
  advanced `Matching Rules`, renamed `FirstRunDryRun` to `DryRunMode`
  (preserving legacy XML, environment, and API aliases), and updated the setup
  wizard to offer a one-time dry run after saving.
- Hardened AniList API client with adaptive rate-limit pacing based on
  `X-RateLimit-Limit` and `X-RateLimit-Remaining`, jittered retry backoff for
  HTTP 429 and 5xx responses, shared client state for profile tests, and
  consolidated single-request watchlist fetching during syncs.
- Replaced rolling nightly releases with on-demand semantic pre-release tags
  (`vX.Y.Z-rc.N`) on the `develop` update channel, and staged stable releases
  as draft GitHub releases before container publication.

### Fixed

- Resolved trailing `midseason` cour boundaries and word-numeral part titles
  (such as `Part One` / `Part Two`) during split-cour Sonarr cleanup.
- Applied watched-episode unmonitor and delete rules when a Sonarr series
  transitions to `COMPLETED`.
- Prevented conflicting configurations that both sync the `COMPLETED` AniList
  list and enable `COMPLETED` cleanup rules, ensuring unmapped completed titles
  are not queued for manual review.
- Prevented background review preparation maintenance from holding the work
  lock and causing scheduled Sync Runs to be skipped.
- Enforced the detected container update mechanism (`Docker`) across
  configuration, API validation, scheduler, and Settings UI so automatic
  built-in updates stay disabled in containers.

### Removed

- Removed package manager release automation and runtime ownership support
  (Scoop, AUR, WinGet, and Chocolatey); legacy `Package` update configurations
  normalize automatically to `BuiltIn`.

**Full Changelog**: https://github.com/lucasskywalker64/anilist-arr-sync/compare/v1.0.1...v1.1.0

## [v1.0.1] - 2026-11-27

Initial stable release of AniList-Arr-Sync.

### Added

- AniList synchronization to Sonarr (series) and Radarr (movies) with separate
  status selection, scheduled and manual runs, and one-shot `--sync` CLI mode.
- Title matching using Fribb community anime mappings, with manual overrides,
  ignored titles, and country-of-origin quality profile overrides.
- Dry-run preview and staged action queue to inspect, apply, or reject proposed
  library additions and monitoring changes before modifying Sonarr or Radarr.
- Embedded web dashboard with a first-run setup wizard, ambiguous match and
  episode/season review flow, synchronization history, unsaved-changes guard,
  and in-app restart and shutdown controls.
- Forms and Basic authentication, API key support, configurable local-network
  authentication bypass, CSRF protection, `AllowedHosts` checks, reverse-proxy
  (`UrlBase`, `TrustedNetworks`) support, and optional HTTPS listener.
- Online SQLite and configuration zip backups with rolling retention and
  restore support.
- Discord and custom webhook notifications.
- Built-in updater with Minisign checksum signature verification, release
  identity checks, and automatic rollback on startup or health-check failure.
- Portable executables for Linux and Windows (`amd64`, `arm64`), Windows
  installer with service and console-free tray modes (plus optional app-data
  removal during uninstall), and Linux container images.

[v1.2.0]: https://github.com/lucasskywalker64/anilist-arr-sync/releases/tag/v1.2.0
[v1.1.1]: https://github.com/lucasskywalker64/anilist-arr-sync/releases/tag/v1.1.1
[v1.1.0]: https://github.com/lucasskywalker64/anilist-arr-sync/releases/tag/v1.1.0
[v1.0.1]: https://github.com/lucasskywalker64/anilist-arr-sync/releases/tag/v1.0.1
