# Activity History separation, outcome-based events, and sync run linkage

**Activity History** lives in `sync.db` as an uncapped, backed-up audit trail of succeeded media actions, separate from **System Events** in `logs.db` (which holds capped, clearable operational logs and failures). Event types describe the concrete media outcome (`ADDED`, `MONITORED`, `UNMONITORED`, `DELETED`) rather than execution mechanics: applied **Staged Action**s emit their concrete outcome type with staging metadata in structured details, so filtering by an outcome finds both live and staged mutations. During a **Sync Run**, activity rows are inserted immediately after each succeeded mutation and backfilled with `sync_run_id` inside the `finishSync()` transaction that inserts into `sync_history`, leaving `sync_history` uncapped so `sync_run_id` remains a valid foreign key without introducing a `RUNNING` sync status.

## Considered Options

- **Generic `STAGED_ACTION_APPLIED` event type**: Rejected because users filtering **Activity History** for deletions or additions would miss mutations applied from dry-run staging.
- **Recording failed mutations in `activity_history`**: Rejected to avoid duplicating operational errors that already belong in **System Events** (`logs.db`).
- **Inserting a `RUNNING` row into `sync_history` at sync start**: Rejected because it changes the `sync_history` status contract, requires filtering in-flight rows from status/history queries, and requires crash recovery for orphaned `RUNNING` rows.
- **Pruning `sync_history` to 50 rows**: Rejected because `sync_history` grows by ~200 KB/year at the 4-hour default (~850 KB/year at 1-hour minimum) and all queries read via primary-key `ORDER BY id DESC LIMIT N` in O(log N); leaving it uncapped keeps `activity_history.sync_run_id REFERENCES sync_history(id)` intact.

## Consequences

- `activity_history` rows emitted during an active sync briefly have `sync_run_id = NULL` until `finishSync()` commits, and survive mid-sync crashes without losing audit entries for completed Servarr calls.
- Because `staged_sync_actions` payloads previously omitted `anilistId`, `tvdbId`/`tmdbId`, and cleanup reason on several action types, newly staged payloads must include them while legacy pending rows fall back to `synced_media` lookups.
