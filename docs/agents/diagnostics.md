# Diagnostics runbook

Use the read-only `/api/v1/diagnostics/*` endpoints to trace **Sync Run** **Operation**s, diagnose failures or unexpected skips, inspect live system/storage/HTTP/runtime health, and run before/after A/B performance comparisons.

## Authentication

All four endpoints require explicit operator credentials and return `Cache-Control: no-store`. Anonymous and trusted-LAN bypass requests are always rejected with `401`, even when server authentication is `Disabled` or `DisabledForLocalAddresses`.

- Always accepted: `-H "X-Api-Key: <api-key>"`
- Accepted when authentication is enabled (`Enabled` or `DisabledForLocalAddresses`): only the server's configured interactive auth method (Forms session cookie or Basic credentials).

## Endpoints and lookup workflows

### 1. Locate an Operation

- **From web sync start**: `POST /api/v1/sync/start` returns `operationId` on `202 Accepted`. While running, `GET /api/v1/sync/status` exposes the active `operationId`.
- **From a pre-acceptance web sync error**: read `requestId` from the error JSON body (or the `X-Request-Id` header present on every API response) and query:
  ```bash
  curl -sf -H "X-Api-Key: $API_KEY" \
    "$BASE_URL/api/v1/diagnostics/operations?requestId=$REQUEST_ID"
  ```
- **From CLI `--sync` or System Events**: copy `operationId=<uuid>` from stdout or the `orchestrator` / `sync` log entry.
- **From Activity History (`syncRunId`)**:
  ```bash
  curl -sf -H "X-Api-Key: $API_KEY" \
    "$BASE_URL/api/v1/diagnostics/operations?syncRunId=42"
  ```
- **Browse recent attempts** (filters: `kind`, `outcome`, `trigger`, `since`, `until`, `limit`, `cursor`):
  ```bash
  curl -sf -H "X-Api-Key: $API_KEY" \
    "$BASE_URL/api/v1/diagnostics/operations?kind=sync&limit=10"
  ```

### 2. Inspect an Operation timeline and efficiency stats

```bash
curl -sf -H "X-Api-Key: $API_KEY" \
  "$BASE_URL/api/v1/diagnostics/operations/$OPERATION_ID"
```

When reporting findings, cite `operationId`, `instanceId`/`version`/`commit`, `coverage`, and exact event `sequence` numbers.

- **`state`**: `active` (still running in current boot), `finished` (terminal event recorded), or `incomplete` (process restarted or exited mid-run; `outcome` remains `unknown` and is never invented).
- **`coverage`**: `complete` requires event sequence `1..N` with start, finish, and zero `droppedEvents`. Treat `incomplete` coverage or `omittedDetails > 0` (more than 12 representative failure details) as partial evidence, not proof of absence.
- **`historyPersistence`**: `committed` (safe to follow `syncRunId` into **Activity History**), `failed` (`syncRunId` is omitted because the `sync_history` transaction rolled back; media mutations may still have succeeded), or `not_attempted` (failed or skipped before orchestration).
- **`404` vs `503`**: `404` means the ID is outside the 30-day / 500-operation retention window or awaiting async flush; `503` means the diagnostic store in `logs.db` is unavailable.
- **Phase vs. dependency timings**: `phase.finished` elapsed time encloses overlapping `dependency.summary` calls; do not sum them together.

### 3. Live snapshot and durable 15-minute history

- **Live system snapshot** (degrades per section instead of failing when a storage/backup probe fails):
  ```bash
  curl -sf -H "X-Api-Key: $API_KEY" \
    "$BASE_URL/api/v1/diagnostics/snapshot"
  ```
- **Durable 15-minute system rollups** (30-day retention, includes partial buckets flushed on graceful shutdown across restarts):
  ```bash
  curl -sf -H "X-Api-Key: $API_KEY" \
    "$BASE_URL/api/v1/diagnostics/history?since=2027-01-01T00:00:00Z&limit=96"
  ```
- Clearing **System Events** (`DELETE /api/v1/logs/events`) wipes persisted System Events, diagnostic operations/events, and persisted rollups and drops queued diagnostic events, while leaving live current-interval `/snapshot` counters intact.

## Before/after A/B comparison workflow

1. Capture baseline `GET /api/v1/diagnostics/snapshot` (and recent `/history` buckets if evaluating multi-interval trends).
2. Run a comparable workload (same trigger, `dryRun` mode, and item count) and record its `operationId`.
3. Capture post-run `GET /api/v1/diagnostics/operations/{operationId}` and `GET /api/v1/diagnostics/snapshot`.
4. Compare:
   - Per-run: `durationMs`, `stats.itemsPerSec`, `stats.outboundCallsPerItem`, `stats.itemDurationMs` (`p50`/`p95`/`max`), `stats.cache.hitRatio` and invalidations, `stats.anilist` (`minRateLimitRemaining`, `cooldownWaitMs` vs. `backoffWaitMs`, `bytesRead`, network vs. decode ms), `stats.db` (`reads`, `writes`, `writeDurationMs`, `lockWaitMs`), and `stats.runtimeDelta` (`allocBytes`, `mallocs`, `gcCycles`).
   - System-wide deltas: `storage.appDb` (`walBytes`, `writeCount`, `writeDurationMs`, `busyCount`), `http.routes` latency/bytes, `http.caches` hit ratios, `runtime.goroutines`/`heapAllocBytes`/`numGC`, and `syncRollups`.

## Reason codes

| Reason code | Meaning |
| --- | --- |
| `mapping_reused` / `mapping_refreshed` / `mapping_not_modified` / `mapping_fallback` | Mapping prerequisite satisfied via cache reuse, fresh Fribb stream, HTTP `304`, or cached fallback after refresh error. |
| `mapping_unavailable` / `mapping_empty_dataset` | Mapping prerequisite failed with no usable cached Fribb entries. |
| `not_configured` / `server_stopping` | Sync rejected before admission because AniList/Servarr is unconfigured or the server is shutting down. |
| `sync_in_progress` / `scheduled_overlap` | Attempt skipped because another sync/staged apply or scheduled task tick already owned execution. |
| `format_discarded` / `status_filtered` / `blocklisted` | Item intentionally skipped by media format router, configured AniList status filter, or **Blocklist**. |
| `unmapped` / `special_without_mapping` | Item diverted to **Review Queue** (missing mapping or TV special requiring manual episode mapping). |
| `target_not_configured` / `review_blocked` / `no_change` | Resolved item had no configured target client, was blocked by an active review preparation, or required no Servarr mutation. |
| `staged_inserted` / `staged_deduplicated` | Dry-run **Staged Action** inserted vs. skipped as identical to an existing pending action. |
| `shared_library_load_failed` | One failed Sonarr/Radarr full-library read (`list_series`/`list_movies`) was latched and affected subsequent items in the run. |
| `rate_limited` / `upstream_timeout` / `upstream_transport` | Upstream HTTP `429`, request deadline exceeded, or network/DNS error. |
| `upstream_unauthorized` / `upstream_not_found` / `upstream_conflict` / `upstream_http_4xx` / `upstream_http_5xx` | Upstream HTTP error classification without raw URLs or response bodies. |
| `invalid_response` / `graphql_error` | Upstream JSON decode error or GraphQL error payload. |
| `db_error` / `db_busy` / `db_drained` / `db_closed` / `history_write_failed` | Local SQLite error, lock contention timeout during probe, drained/closed pool state, or rolled-back `sync_history` transaction. |
| `context_canceled` / `internal_error` | Operation canceled or unexpected internal failure. |
