-- Item-level Activity History audit log
CREATE TABLE IF NOT EXISTS activity_history (
    id             INTEGER PRIMARY KEY AUTOINCREMENT,
    occurred_at    TEXT NOT NULL,
    event_type     TEXT NOT NULL CHECK(event_type IN (
                       'ADDED',
                       'MONITORED',
                       'UNMONITORED',
                       'DELETED',
                       'STAGED_REJECTED',
                       'QUEUED_FOR_REVIEW',
                       'REVIEW_RESOLVED',
                       'IGNORED',
                       'UNIGNORED',
                       'OVERRIDE_SAVED',
                       'OVERRIDE_DELETED'
                   )),
    trigger_type   TEXT NOT NULL CHECK(trigger_type IN ('SCHEDULED', 'MANUAL', 'CLI', 'USER')),
    sync_run_id    INTEGER REFERENCES sync_history(id),
    anilist_id     INTEGER,
    title_romaji   TEXT NOT NULL DEFAULT '',
    title_english  TEXT,
    media_type     TEXT NOT NULL DEFAULT '' CHECK(media_type IN ('', 'MOVIE', 'SERIES')),
    target_service TEXT NOT NULL DEFAULT 'NONE' CHECK(target_service IN ('SONARR', 'RADARR', 'NONE')),
    tvdb_id        INTEGER,
    tmdb_id        INTEGER,
    servarr_id     INTEGER,
    reason         TEXT NOT NULL DEFAULT '',
    details_json   TEXT
);

CREATE INDEX IF NOT EXISTS idx_activity_history_event_id ON activity_history(event_type, id DESC);
CREATE INDEX IF NOT EXISTS idx_activity_history_target_id ON activity_history(target_service, id DESC);
CREATE INDEX IF NOT EXISTS idx_activity_history_sync_run_id ON activity_history(sync_run_id);
CREATE INDEX IF NOT EXISTS idx_activity_history_anilist_id ON activity_history(anilist_id);
