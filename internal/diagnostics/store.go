package diagnostics

import (
	"context"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	_ "modernc.org/sqlite" // Register pure-Go SQLite driver for standalone test stores.
)

// ErrStoreUnavailable indicates the diagnostic SQLite store is unavailable or closed.
var ErrStoreUnavailable = errors.New("diagnostics store unavailable")

// ErrOperationNotFound indicates an operationId was not found in the diagnostic store.
var ErrOperationNotFound = errors.New("operation not found")

// ErrInvalidCursor indicates a malformed pagination cursor.
var ErrInvalidCursor = errors.New("invalid cursor")

type operationRecord struct {
	SeqID              int64
	OperationID        string
	Kind               string
	Trigger            string
	DryRun             bool
	RequestID          string
	SyncRunID          *int64
	InstanceID         string
	Version            string
	Commit             string
	StartedAt          string
	FinishedAt         string
	DurationMs         int64
	Outcome            string
	ReasonCode         string
	HistoryPersistence string
	ExpectedEvents     int64
	DroppedEvents      int
	OmittedDetails     int
	Stats              OperationStats
}

// OperationsQuery filters and paginates persisted operations.
type OperationsQuery struct {
	Limit     int
	Cursor    string
	Kind      string
	Outcome   string
	Trigger   string
	Since     *time.Time
	Until     *time.Time
	RequestID string
	SyncRunID *int64
}

// HistoryQuery filters and paginates persisted 15-minute system rollup buckets.
type HistoryQuery struct {
	Limit  int
	Cursor string
	Since  *time.Time
	Until  *time.Time
}

// StoreConfig tunes retention windows and safety caps (for internal testing).
type StoreConfig struct {
	RetentionWindow time.Duration
	MaxOperations   int
	MaxEvents       int
	MaxRollups      int
	NowFunc         func() time.Time
}

// Store manages diagnostic tables inside logs.db.
type Store struct {
	mu              sync.RWMutex
	db              *sql.DB
	ownsDB          bool
	path            string
	isMemory        bool
	closed          bool
	unavailable     bool
	retentionWindow time.Duration
	maxOperations   int
	maxEvents       int
	maxRollups      int
	nowFn           func() time.Time
}

const diagnosticsSchema = `
CREATE TABLE IF NOT EXISTS diagnostic_operations (
	seq_id              INTEGER PRIMARY KEY AUTOINCREMENT,
	operation_id        TEXT NOT NULL UNIQUE,
	kind                TEXT NOT NULL,
	trigger_type        TEXT NOT NULL,
	dry_run             INTEGER NOT NULL DEFAULT 0,
	request_id          TEXT NOT NULL DEFAULT '',
	sync_run_id         INTEGER,
	instance_id         TEXT NOT NULL,
	version             TEXT NOT NULL DEFAULT '',
	build_commit        TEXT NOT NULL DEFAULT '',
	started_at          TEXT NOT NULL,
	finished_at         TEXT NOT NULL DEFAULT '',
	duration_ms         INTEGER NOT NULL DEFAULT 0,
	outcome             TEXT NOT NULL DEFAULT 'unknown',
	reason_code         TEXT NOT NULL DEFAULT '',
	history_persistence TEXT NOT NULL DEFAULT 'not_attempted',
	expected_events     INTEGER NOT NULL DEFAULT 0,
	dropped_events      INTEGER NOT NULL DEFAULT 0,
	omitted_details     INTEGER NOT NULL DEFAULT 0,
	stats_json          TEXT NOT NULL DEFAULT '{}'
);
CREATE INDEX IF NOT EXISTS idx_diag_ops_started_seq ON diagnostic_operations(started_at DESC, seq_id DESC);
CREATE INDEX IF NOT EXISTS idx_diag_ops_request_id ON diagnostic_operations(request_id) WHERE request_id != '';
CREATE INDEX IF NOT EXISTS idx_diag_ops_sync_run_id ON diagnostic_operations(sync_run_id) WHERE sync_run_id IS NOT NULL;
CREATE INDEX IF NOT EXISTS idx_diag_ops_kind_outcome ON diagnostic_operations(kind, outcome, seq_id DESC);

CREATE TABLE IF NOT EXISTS diagnostic_events (
	id            INTEGER PRIMARY KEY AUTOINCREMENT,
	operation_id  TEXT NOT NULL,
	sequence      INTEGER NOT NULL,
	timestamp     TEXT NOT NULL,
	event_type    TEXT NOT NULL,
	payload_json  TEXT NOT NULL DEFAULT '{}',
	UNIQUE(operation_id, sequence)
);
CREATE INDEX IF NOT EXISTS idx_diag_events_op_seq ON diagnostic_events(operation_id, sequence ASC);
CREATE INDEX IF NOT EXISTS idx_diag_events_ts ON diagnostic_events(timestamp);

CREATE TABLE IF NOT EXISTS diagnostic_system_rollups (
	id            INTEGER PRIMARY KEY AUTOINCREMENT,
	bucket_start  TEXT NOT NULL,
	bucket_end    TEXT NOT NULL,
	instance_id   TEXT NOT NULL,
	version       TEXT NOT NULL DEFAULT '',
	build_commit  TEXT NOT NULL DEFAULT '',
	partial       INTEGER NOT NULL DEFAULT 0,
	payload_json  TEXT NOT NULL DEFAULT '{}'
);
CREATE INDEX IF NOT EXISTS idx_diag_rollups_start_id ON diagnostic_system_rollups(bucket_start DESC, id DESC);
`

func applyStoreDefaults(cfg StoreConfig) StoreConfig {
	if cfg.RetentionWindow <= 0 {
		cfg.RetentionWindow = DefaultRetentionWindow
	}
	if cfg.MaxOperations <= 0 {
		cfg.MaxOperations = DefaultMaxOperations
	}
	if cfg.MaxEvents <= 0 {
		cfg.MaxEvents = DefaultMaxEvents
	}
	if cfg.MaxRollups <= 0 {
		cfg.MaxRollups = DefaultMaxRollups
	}
	if cfg.NowFunc == nil {
		cfg.NowFunc = time.Now
	}
	return cfg
}

// NewStoreFromDB attaches diagnostic tables to an existing logs.db connection.
// The caller retains ownership of closing db.
func NewStoreFromDB(db *sql.DB, path string, cfg StoreConfig) (*Store, error) {
	if db == nil {
		return nil, fmt.Errorf("diagnostics: nil database handle")
	}
	cfg = applyStoreDefaults(cfg)
	isMemory := path == "" || path == ":memory:" || strings.HasPrefix(path, "file::memory:") || strings.Contains(path, "mode=memory")

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if _, err := db.ExecContext(ctx, diagnosticsSchema); err != nil {
		return nil, fmt.Errorf("diagnostics: initialize schema: %w", err)
	}

	s := &Store{
		db:              db,
		ownsDB:          false,
		path:            path,
		isMemory:        isMemory,
		retentionWindow: cfg.RetentionWindow,
		maxOperations:   cfg.MaxOperations,
		maxEvents:       cfg.MaxEvents,
		maxRollups:      cfg.MaxRollups,
		nowFn:           cfg.NowFunc,
	}
	_ = s.Prune(ctx)
	return s, nil
}

// OpenStore opens a standalone SQLite database for diagnostic tables (used in tests).
func OpenStore(path string, cfg StoreConfig) (*Store, error) {
	if path == "" {
		return nil, fmt.Errorf("diagnostics: store path cannot be empty")
	}
	isMemory := path == ":memory:" || strings.HasPrefix(path, "file::memory:") || strings.Contains(path, "mode=memory")
	var dsn string
	if isMemory {
		dsn = "file::memory:?mode=memory&_pragma=busy_timeout(5000)"
	} else {
		dir := filepath.Dir(path)
		if err := os.MkdirAll(dir, 0700); err != nil {
			return nil, fmt.Errorf("diagnostics: create directory: %w", err)
		}
		dsn = fmt.Sprintf("file:%s?_pragma=busy_timeout(5000)", filepath.ToSlash(path))
	}
	db, err := sql.Open("sqlite", dsn)
	if err != nil {
		return nil, fmt.Errorf("diagnostics: open db: %w", err)
	}
	db.SetMaxOpenConns(1)
	db.SetMaxIdleConns(1)
	ctx := context.Background()
	if !isMemory {
		if _, err := db.ExecContext(ctx, "PRAGMA journal_mode = WAL;"); err != nil {
			_ = db.Close()
			return nil, fmt.Errorf("diagnostics: set WAL mode: %w", err)
		}
		if _, err := db.ExecContext(ctx, "PRAGMA synchronous = NORMAL;"); err != nil {
			_ = db.Close()
			return nil, fmt.Errorf("diagnostics: set synchronous mode: %w", err)
		}
	}
	store, err := NewStoreFromDB(db, path, cfg)
	if err != nil {
		_ = db.Close()
		return nil, err
	}
	store.ownsDB = true
	return store, nil
}

// SetUnavailable forces the store into unavailable mode (for failure-mode tests).
func (s *Store) SetUnavailable(unavailable bool) {
	if s == nil {
		return
	}
	s.mu.Lock()
	s.unavailable = unavailable
	s.mu.Unlock()
}

// Available reports whether the diagnostic store is open and accepting queries.
func (s *Store) Available() bool {
	if s == nil {
		return false
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	return !s.closed && !s.unavailable && s.db != nil
}

// Close marks the store closed and closes the underlying *sql.DB only if owned.
func (s *Store) Close() error {
	if s == nil {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return nil
	}
	s.closed = true
	if s.ownsDB && s.db != nil {
		return s.db.Close()
	}
	return nil
}

func (s *Store) getDB() (*sql.DB, error) {
	if s == nil {
		return nil, ErrStoreUnavailable
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	if s.closed || s.unavailable || s.db == nil {
		return nil, ErrStoreUnavailable
	}
	return s.db, nil
}

func (s *Store) writeBatch(ctx context.Context, items []writeItem) error {
	db, err := s.getDB()
	if err != nil {
		return err
	}
	if len(items) == 0 {
		return nil
	}
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("diagnostics: begin write tx: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	shouldPrune := false
	for _, it := range items {
		switch it.kind {
		case writeItemOpUpsert:
			if err := upsertOperationTx(ctx, tx, it.op); err != nil {
				return err
			}
			if it.op.FinishedAt != "" {
				shouldPrune = true
			}
		case writeItemEvent:
			if err := insertEventTx(ctx, tx, it.opID, it.ev); err != nil {
				return err
			}
		case writeItemRollup:
			if err := insertRollupTx(ctx, tx, it.rollup); err != nil {
				return err
			}
			shouldPrune = true
		}
	}

	if shouldPrune {
		if err := s.pruneTx(ctx, tx); err != nil {
			return err
		}
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("diagnostics: commit write tx: %w", err)
	}
	return nil
}

func upsertOperationTx(ctx context.Context, tx *sql.Tx, rec operationRecord) error {
	statsBytes, err := json.Marshal(rec.Stats)
	if err != nil {
		statsBytes = []byte("{}")
	}
	dryRunInt := 0
	if rec.DryRun {
		dryRunInt = 1
	}
	var syncRunID any
	if rec.SyncRunID != nil {
		syncRunID = *rec.SyncRunID
	}
	_, err = tx.ExecContext(ctx, `
		INSERT INTO diagnostic_operations (
			operation_id, kind, trigger_type, dry_run, request_id, sync_run_id,
			instance_id, version, build_commit, started_at, finished_at, duration_ms,
			outcome, reason_code, history_persistence, expected_events, dropped_events,
			omitted_details, stats_json
		) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT(operation_id) DO UPDATE SET
			dry_run = excluded.dry_run,
			sync_run_id = excluded.sync_run_id,
			finished_at = excluded.finished_at,
			duration_ms = excluded.duration_ms,
			outcome = excluded.outcome,
			reason_code = excluded.reason_code,
			history_persistence = excluded.history_persistence,
			expected_events = excluded.expected_events,
			dropped_events = excluded.dropped_events,
			omitted_details = excluded.omitted_details,
			stats_json = excluded.stats_json;
	`, rec.OperationID, rec.Kind, rec.Trigger, dryRunInt, rec.RequestID, syncRunID,
		rec.InstanceID, rec.Version, rec.Commit, rec.StartedAt, rec.FinishedAt, rec.DurationMs,
		rec.Outcome, rec.ReasonCode, rec.HistoryPersistence, rec.ExpectedEvents, rec.DroppedEvents,
		rec.OmittedDetails, string(statsBytes))
	if err != nil {
		return fmt.Errorf("diagnostics: upsert operation: %w", err)
	}
	return nil
}

func insertEventTx(ctx context.Context, tx *sql.Tx, opID string, ev OperationEvent) error {
	payloadBytes, err := json.Marshal(ev)
	if err != nil {
		return fmt.Errorf("diagnostics: marshal event: %w", err)
	}
	_, err = tx.ExecContext(ctx, `
		INSERT OR REPLACE INTO diagnostic_events (operation_id, sequence, timestamp, event_type, payload_json)
		VALUES (?, ?, ?, ?, ?);
	`, opID, ev.Sequence, ev.Timestamp, ev.Event, string(payloadBytes))
	if err != nil {
		return fmt.Errorf("diagnostics: insert event: %w", err)
	}
	return nil
}

func insertRollupTx(ctx context.Context, tx *sql.Tx, bucket SystemRollupBucket) error {
	payloadBytes, err := json.Marshal(bucket)
	if err != nil {
		return fmt.Errorf("diagnostics: marshal rollup: %w", err)
	}
	partialInt := 0
	if bucket.Partial {
		partialInt = 1
	}
	_, err = tx.ExecContext(ctx, `
		INSERT INTO diagnostic_system_rollups (
			bucket_start, bucket_end, instance_id, version, build_commit, partial, payload_json
		) VALUES (?, ?, ?, ?, ?, ?, ?);
	`, bucket.BucketStart, bucket.BucketEnd, bucket.InstanceID, bucket.Version, bucket.Commit, partialInt, string(payloadBytes))
	if err != nil {
		return fmt.Errorf("diagnostics: insert rollup: %w", err)
	}
	return nil
}

// Prune enforces the 30-day retention window and hard safety caps across all diagnostic tables.
func (s *Store) Prune(ctx context.Context) error {
	db, err := s.getDB()
	if err != nil {
		return err
	}
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	if err := s.pruneTx(ctx, tx); err != nil {
		return err
	}
	return tx.Commit()
}

func (s *Store) pruneTx(ctx context.Context, tx *sql.Tx) error {
	cutoff := s.nowFn().UTC().Add(-s.retentionWindow).Format(time.RFC3339Nano)

	if _, err := tx.ExecContext(ctx, `DELETE FROM diagnostic_operations WHERE started_at < ?;`, cutoff); err != nil {
		return fmt.Errorf("diagnostics: prune old operations: %w", err)
	}
	if _, err := tx.ExecContext(ctx, `
		DELETE FROM diagnostic_operations
		WHERE seq_id NOT IN (SELECT seq_id FROM diagnostic_operations ORDER BY seq_id DESC LIMIT ?);
	`, s.maxOperations); err != nil {
		return fmt.Errorf("diagnostics: cap operations: %w", err)
	}
	if _, err := tx.ExecContext(ctx, `
		DELETE FROM diagnostic_events
		WHERE timestamp < ? OR operation_id NOT IN (SELECT operation_id FROM diagnostic_operations);
	`, cutoff); err != nil {
		return fmt.Errorf("diagnostics: prune orphan/old events: %w", err)
	}
	if _, err := tx.ExecContext(ctx, `
		DELETE FROM diagnostic_events
		WHERE id NOT IN (SELECT id FROM diagnostic_events ORDER BY id DESC LIMIT ?);
	`, s.maxEvents); err != nil {
		return fmt.Errorf("diagnostics: cap events: %w", err)
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM diagnostic_system_rollups WHERE bucket_end < ?;`, cutoff); err != nil {
		return fmt.Errorf("diagnostics: prune old rollups: %w", err)
	}
	if _, err := tx.ExecContext(ctx, `
		DELETE FROM diagnostic_system_rollups
		WHERE id NOT IN (SELECT id FROM diagnostic_system_rollups ORDER BY id DESC LIMIT ?);
	`, s.maxRollups); err != nil {
		return fmt.Errorf("diagnostics: cap rollups: %w", err)
	}
	return nil
}

// Clear wipes all persisted diagnostic operations, events, and system rollups.
func (s *Store) Clear(ctx context.Context) error {
	db, err := s.getDB()
	if err != nil {
		return err
	}
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("diagnostics: begin clear tx: %w", err)
	}
	defer func() { _ = tx.Rollback() }()
	for _, stmt := range []string{
		`DELETE FROM diagnostic_events;`,
		`DELETE FROM diagnostic_operations;`,
		`DELETE FROM diagnostic_system_rollups;`,
	} {
		if _, err := tx.ExecContext(ctx, stmt); err != nil {
			return fmt.Errorf("diagnostics: clear table: %w", err)
		}
	}
	return tx.Commit()
}

type seqCursor struct {
	MaxID    int64 `json:"m"`
	BeforeID int64 `json:"b"`
}

func encodeCursor(maxID, beforeID int64) string {
	raw, _ := json.Marshal(seqCursor{MaxID: maxID, BeforeID: beforeID})
	return base64.RawURLEncoding.EncodeToString(raw)
}

func decodeCursor(raw string) (seqCursor, error) {
	if raw == "" {
		return seqCursor{}, nil
	}
	decoded, err := base64.RawURLEncoding.DecodeString(raw)
	if err != nil {
		return seqCursor{}, ErrInvalidCursor
	}
	var c seqCursor
	if err := json.Unmarshal(decoded, &c); err != nil || c.MaxID <= 0 || c.BeforeID <= 0 {
		return seqCursor{}, ErrInvalidCursor
	}
	return c, nil
}

// ListOperations queries persisted operations with filters and capped snapshot-bounded cursor pagination.
func (s *Store) ListOperations(ctx context.Context, q OperationsQuery, currentInstanceID string, activeOps map[string]*OperationTracker) (OperationsPage, error) {
	db, err := s.getDB()
	if err != nil {
		return OperationsPage{}, err
	}
	limit := q.Limit
	if limit <= 0 {
		limit = 20
	}
	if limit > 100 {
		limit = 100
	}
	cur, err := decodeCursor(q.Cursor)
	if err != nil {
		return OperationsPage{}, err
	}

	maxSeq := cur.MaxID
	if maxSeq == 0 {
		var latest sql.NullInt64
		if err := db.QueryRowContext(ctx, `SELECT MAX(seq_id) FROM diagnostic_operations;`).Scan(&latest); err != nil {
			return OperationsPage{}, fmt.Errorf("diagnostics: snapshot max seq: %w", err)
		}
		if !latest.Valid || latest.Int64 == 0 {
			return OperationsPage{SchemaVersion: SchemaVersion, Items: []OperationSummary{}}, nil
		}
		maxSeq = latest.Int64
	}

	where := []string{"o.seq_id <= ?"}
	args := []any{maxSeq}
	if cur.BeforeID > 0 {
		where = append(where, "o.seq_id < ?")
		args = append(args, cur.BeforeID)
	}
	if q.Kind != "" {
		where = append(where, "o.kind = ?")
		args = append(args, q.Kind)
	}
	if q.Outcome != "" {
		where = append(where, "o.outcome = ?")
		args = append(args, q.Outcome)
	}
	if q.Trigger != "" {
		where = append(where, "o.trigger_type = ?")
		args = append(args, q.Trigger)
	}
	if q.Since != nil {
		where = append(where, "o.started_at >= ?")
		args = append(args, q.Since.UTC().Format(time.RFC3339Nano))
	}
	if q.Until != nil {
		where = append(where, "o.started_at <= ?")
		args = append(args, q.Until.UTC().Format(time.RFC3339Nano))
	}
	if q.RequestID != "" {
		where = append(where, "o.request_id = ?")
		args = append(args, q.RequestID)
	}
	if q.SyncRunID != nil {
		where = append(where, "o.sync_run_id = ?")
		args = append(args, *q.SyncRunID)
	}

	args = append(args, limit+1)
	// #nosec G202 -- WHERE clauses are static SQL fragments with parameterized placeholders
	query := `
		SELECT o.seq_id, o.operation_id, o.kind, o.trigger_type, o.dry_run, o.request_id, o.sync_run_id,
		       o.instance_id, o.version, o.build_commit, o.started_at, o.finished_at, o.duration_ms,
		       o.outcome, o.reason_code, o.history_persistence, o.expected_events, o.dropped_events, o.omitted_details,
		       (SELECT COUNT(*) FROM diagnostic_events e WHERE e.operation_id = o.operation_id) AS stored_events
		FROM diagnostic_operations o
		WHERE ` + strings.Join(where, " AND ") + `
		ORDER BY o.seq_id DESC
		LIMIT ?;
	`
	rows, err := db.QueryContext(ctx, query, args...)
	if err != nil {
		return OperationsPage{}, fmt.Errorf("diagnostics: list operations: %w", err)
	}
	defer func() { _ = rows.Close() }()

	items := make([]OperationSummary, 0, limit)
	var lastSeq int64
	hasMore := false
	for rows.Next() {
		var (
			seqID        int64
			rec          operationRecord
			dryRunInt    int
			syncRunID    sql.NullInt64
			storedEvents int64
		)
		if scanErr := rows.Scan(
			&seqID, &rec.OperationID, &rec.Kind, &rec.Trigger, &dryRunInt, &rec.RequestID, &syncRunID,
			&rec.InstanceID, &rec.Version, &rec.Commit, &rec.StartedAt, &rec.FinishedAt, &rec.DurationMs,
			&rec.Outcome, &rec.ReasonCode, &rec.HistoryPersistence, &rec.ExpectedEvents, &rec.DroppedEvents, &rec.OmittedDetails,
			&storedEvents,
		); scanErr != nil {
			return OperationsPage{}, fmt.Errorf("diagnostics: scan operation: %w", scanErr)
		}
		if len(items) == limit {
			hasMore = true
			break
		}
		rec.DryRun = dryRunInt != 0
		if syncRunID.Valid {
			v := syncRunID.Int64
			rec.SyncRunID = &v
		}
		state, outcome, coverage := deriveSummaryState(rec, storedEvents, currentInstanceID, activeOps[rec.OperationID] != nil)
		items = append(items, OperationSummary{
			OperationID:        rec.OperationID,
			Kind:               rec.Kind,
			Trigger:            rec.Trigger,
			DryRun:             rec.DryRun,
			RequestID:          rec.RequestID,
			SyncRunID:          rec.SyncRunID,
			InstanceID:         rec.InstanceID,
			Version:            rec.Version,
			Commit:             rec.Commit,
			StartedAt:          rec.StartedAt,
			FinishedAt:         rec.FinishedAt,
			DurationMs:         rec.DurationMs,
			State:              state,
			Outcome:            outcome,
			ReasonCode:         rec.ReasonCode,
			HistoryPersistence: rec.HistoryPersistence,
			Coverage:           coverage,
			DroppedEvents:      rec.DroppedEvents,
			OmittedDetails:     rec.OmittedDetails,
		})
		lastSeq = seqID
	}
	if err := rows.Err(); err != nil {
		return OperationsPage{}, fmt.Errorf("diagnostics: iterate operations: %w", err)
	}

	nextCursor := ""
	if hasMore && lastSeq > 0 {
		nextCursor = encodeCursor(maxSeq, lastSeq)
	}
	return OperationsPage{
		SchemaVersion: SchemaVersion,
		Items:         items,
		NextCursor:    nextCursor,
		HasMore:       hasMore,
	}, nil
}

func deriveSummaryState(rec operationRecord, storedEvents int64, currentInstanceID string, isActive bool) (state, outcome, coverage string) {
	if rec.FinishedAt != "" {
		state = OperationStateFinished
		outcome = rec.Outcome
		if outcome == "" {
			outcome = OutcomeUnknown
		}
		if rec.DroppedEvents == 0 && rec.ExpectedEvents > 0 && storedEvents == rec.ExpectedEvents {
			coverage = CoverageComplete
		} else {
			coverage = CoverageIncomplete
		}
		return state, outcome, coverage
	}
	if isActive && rec.InstanceID == currentInstanceID {
		return OperationStateActive, OutcomeUnknown, CoverageIncomplete
	}
	return OperationStateIncomplete, OutcomeUnknown, CoverageIncomplete
}

// GetOperation returns the full summary, stats, coverage, and ordered timeline for one operationId.
func (s *Store) GetOperation(ctx context.Context, operationID, currentInstanceID string, active *OperationTracker) (OperationDetail, error) {
	db, err := s.getDB()
	if err != nil {
		return OperationDetail{}, err
	}
	var (
		rec       operationRecord
		dryRunInt int
		syncRunID sql.NullInt64
		statsJSON string
	)
	err = db.QueryRowContext(ctx, `
		SELECT seq_id, operation_id, kind, trigger_type, dry_run, request_id, sync_run_id,
		       instance_id, version, build_commit, started_at, finished_at, duration_ms,
		       outcome, reason_code, history_persistence, expected_events, dropped_events,
		       omitted_details, stats_json
		FROM diagnostic_operations
		WHERE operation_id = ?;
	`, operationID).Scan(
		&rec.SeqID, &rec.OperationID, &rec.Kind, &rec.Trigger, &dryRunInt, &rec.RequestID, &syncRunID,
		&rec.InstanceID, &rec.Version, &rec.Commit, &rec.StartedAt, &rec.FinishedAt, &rec.DurationMs,
		&rec.Outcome, &rec.ReasonCode, &rec.HistoryPersistence, &rec.ExpectedEvents, &rec.DroppedEvents,
		&rec.OmittedDetails, &statsJSON,
	)
	if errors.Is(err, sql.ErrNoRows) {
		if active != nil {
			return active.liveDetail(), nil
		}
		return OperationDetail{}, ErrOperationNotFound
	}
	if err != nil {
		return OperationDetail{}, fmt.Errorf("diagnostics: query operation: %w", err)
	}
	rec.DryRun = dryRunInt != 0
	if syncRunID.Valid {
		v := syncRunID.Int64
		rec.SyncRunID = &v
	}
	if statsJSON != "" && statsJSON != "{}" {
		_ = json.Unmarshal([]byte(statsJSON), &rec.Stats)
	}

	rows, err := db.QueryContext(ctx, `
		SELECT payload_json
		FROM diagnostic_events
		WHERE operation_id = ?
		ORDER BY sequence ASC;
	`, operationID)
	if err != nil {
		return OperationDetail{}, fmt.Errorf("diagnostics: query operation events: %w", err)
	}
	defer func() { _ = rows.Close() }()

	events := make([]OperationEvent, 0)
	for rows.Next() {
		var raw string
		if scanErr := rows.Scan(&raw); scanErr != nil {
			return OperationDetail{}, fmt.Errorf("diagnostics: scan event: %w", scanErr)
		}
		var ev OperationEvent
		if unmarshalErr := json.Unmarshal([]byte(raw), &ev); unmarshalErr == nil {
			events = append(events, ev)
		}
	}
	if err := rows.Err(); err != nil {
		return OperationDetail{}, fmt.Errorf("diagnostics: iterate events: %w", err)
	}

	if active != nil && rec.FinishedAt == "" {
		live := active.liveDetail()
		if len(live.Events) > len(events) {
			return live, nil
		}
	}

	state, outcome, coverage := deriveDetailState(rec, events, currentInstanceID, active != nil)
	return OperationDetail{
		SchemaVersion: SchemaVersion,
		OperationSummary: OperationSummary{
			OperationID:        rec.OperationID,
			Kind:               rec.Kind,
			Trigger:            rec.Trigger,
			DryRun:             rec.DryRun,
			RequestID:          rec.RequestID,
			SyncRunID:          rec.SyncRunID,
			InstanceID:         rec.InstanceID,
			Version:            rec.Version,
			Commit:             rec.Commit,
			StartedAt:          rec.StartedAt,
			FinishedAt:         rec.FinishedAt,
			DurationMs:         rec.DurationMs,
			State:              state,
			Outcome:            outcome,
			ReasonCode:         rec.ReasonCode,
			HistoryPersistence: rec.HistoryPersistence,
			Coverage:           coverage,
			DroppedEvents:      rec.DroppedEvents,
			OmittedDetails:     rec.OmittedDetails,
		},
		Stats:  rec.Stats,
		Events: events,
	}, nil
}

func deriveDetailState(rec operationRecord, events []OperationEvent, currentInstanceID string, isActive bool) (state, outcome, coverage string) {
	if rec.FinishedAt == "" {
		if isActive && rec.InstanceID == currentInstanceID {
			return OperationStateActive, OutcomeUnknown, CoverageIncomplete
		}
		return OperationStateIncomplete, OutcomeUnknown, CoverageIncomplete
	}
	state = OperationStateFinished
	outcome = rec.Outcome
	if outcome == "" {
		outcome = OutcomeUnknown
	}
	if rec.DroppedEvents > 0 || len(events) == 0 || (rec.ExpectedEvents > 0 && int64(len(events)) != rec.ExpectedEvents) {
		return state, outcome, CoverageIncomplete
	}
	hasStart := false
	hasFinish := false
	for i, ev := range events {
		if ev.Sequence != int64(i+1) {
			return state, outcome, CoverageIncomplete
		}
		if ev.Event == EventOperationStarted {
			hasStart = true
		}
		if ev.Event == EventOperationFinished {
			hasFinish = true
		}
	}
	if !hasStart || !hasFinish {
		return state, outcome, CoverageIncomplete
	}
	return state, outcome, CoverageComplete
}

// ListHistory queries persisted 15-minute system rollup buckets with time filters and cursor pagination.
func (s *Store) ListHistory(ctx context.Context, q HistoryQuery) (HistoryPage, error) {
	db, err := s.getDB()
	if err != nil {
		return HistoryPage{}, err
	}
	limit := q.Limit
	if limit <= 0 {
		limit = 96
	}
	if limit > 500 {
		limit = 500
	}
	cur, err := decodeCursor(q.Cursor)
	if err != nil {
		return HistoryPage{}, err
	}
	maxID := cur.MaxID
	if maxID == 0 {
		var latest sql.NullInt64
		if err := db.QueryRowContext(ctx, `SELECT MAX(id) FROM diagnostic_system_rollups;`).Scan(&latest); err != nil {
			return HistoryPage{}, fmt.Errorf("diagnostics: snapshot max rollup id: %w", err)
		}
		if !latest.Valid || latest.Int64 == 0 {
			return HistoryPage{
				SchemaVersion:         SchemaVersion,
				BucketDurationSeconds: int(DefaultRollupInterval.Seconds()),
				RetentionDays:         DefaultRetentionDays,
				Items:                 []SystemRollupBucket{},
			}, nil
		}
		maxID = latest.Int64
	}

	where := []string{"id <= ?"}
	args := []any{maxID}
	if cur.BeforeID > 0 {
		where = append(where, "id < ?")
		args = append(args, cur.BeforeID)
	}
	if q.Since != nil {
		where = append(where, "bucket_end >= ?")
		args = append(args, q.Since.UTC().Format(time.RFC3339Nano))
	}
	if q.Until != nil {
		where = append(where, "bucket_start <= ?")
		args = append(args, q.Until.UTC().Format(time.RFC3339Nano))
	}
	args = append(args, limit+1)

	// #nosec G202 -- WHERE clauses are static SQL fragments with parameterized placeholders
	query := `
		SELECT id, bucket_start, bucket_end, instance_id, version, build_commit, partial, payload_json
		FROM diagnostic_system_rollups
		WHERE ` + strings.Join(where, " AND ") + `
		ORDER BY id DESC
		LIMIT ?;
	`
	rows, err := db.QueryContext(ctx, query, args...)
	if err != nil {
		return HistoryPage{}, fmt.Errorf("diagnostics: list history: %w", err)
	}
	defer func() { _ = rows.Close() }()

	items := make([]SystemRollupBucket, 0, limit)
	var lastID int64
	hasMore := false
	for rows.Next() {
		var (
			id                                            int64
			bStart, bEnd, instID, ver, commit, rawPayload string
			partialInt                                    int
		)
		if scanErr := rows.Scan(&id, &bStart, &bEnd, &instID, &ver, &commit, &partialInt, &rawPayload); scanErr != nil {
			return HistoryPage{}, fmt.Errorf("diagnostics: scan rollup: %w", scanErr)
		}
		if len(items) == limit {
			hasMore = true
			break
		}
		var b SystemRollupBucket
		if rawPayload != "" {
			_ = json.Unmarshal([]byte(rawPayload), &b)
		}
		b.ID = id
		b.BucketStart = bStart
		b.BucketEnd = bEnd
		b.InstanceID = instID
		b.Version = ver
		b.Commit = commit
		b.Partial = partialInt != 0
		items = append(items, b)
		lastID = id
	}
	if err := rows.Err(); err != nil {
		return HistoryPage{}, fmt.Errorf("diagnostics: iterate rollups: %w", err)
	}

	nextCursor := ""
	if hasMore && lastID > 0 {
		nextCursor = encodeCursor(maxID, lastID)
	}
	return HistoryPage{
		SchemaVersion:         SchemaVersion,
		BucketDurationSeconds: int(DefaultRollupInterval.Seconds()),
		RetentionDays:         DefaultRetentionDays,
		Items:                 items,
		NextCursor:            nextCursor,
		HasMore:               hasMore,
	}, nil
}

// SyncRollups computes cross-run statistics over the last N retained completed sync operations,
// grouped by trigger and dryRun mode.
func (s *Store) SyncRollups(ctx context.Context, window int) (map[string]SyncRollupSummary, error) {
	db, err := s.getDB()
	if err != nil {
		return nil, err
	}
	if window <= 0 {
		window = DefaultSyncRollupWindow
	}
	rows, err := db.QueryContext(ctx, `
		SELECT trigger_type, dry_run, duration_ms, outcome, stats_json
		FROM diagnostic_operations
		WHERE kind = ? AND finished_at != ''
		ORDER BY seq_id DESC
		LIMIT ?;
	`, OperationKindSync, window)
	if err != nil {
		return nil, fmt.Errorf("diagnostics: query sync rollups: %w", err)
	}
	defer func() { _ = rows.Close() }()

	type acc struct {
		runs          int
		failures      int
		partials      int
		durations     Reservoir
		outboundSum   float64
		outboundCount int
		cacheHits     int64
		cacheMisses   int64
	}
	groups := make(map[string]*acc)
	for rows.Next() {
		var (
			trigger, outcome, statsJSON string
			dryRunInt                   int
			durationMs                  int64
		)
		if scanErr := rows.Scan(&trigger, &dryRunInt, &durationMs, &outcome, &statsJSON); scanErr != nil {
			return nil, fmt.Errorf("diagnostics: scan sync rollup: %w", scanErr)
		}
		mode := "live"
		if dryRunInt != 0 {
			mode = "dry_run"
		}
		key := strings.ToLower(strings.TrimSpace(trigger)) + "_" + mode
		g := groups[key]
		if g == nil {
			g = &acc{}
			groups[key] = g
		}
		g.runs++
		switch outcome {
		case OutcomeFailed:
			g.failures++
		case OutcomePartial:
			g.partials++
		}
		g.durations.Add(durationMs)

		var st OperationStats
		if statsJSON != "" && statsJSON != "{}" {
			if json.Unmarshal([]byte(statsJSON), &st) == nil {
				if st.ItemsScanned > 0 {
					g.outboundSum += st.OutboundCallsPerItem
					g.outboundCount++
				}
				g.cacheHits += st.Cache.SeriesByTVDB.Hits + st.Cache.MoviesByTMDB.Hits + st.Cache.SeriesMetadata.Hits + st.Cache.EpisodesBySeries.Hits + st.Cache.TagsByService.Hits
				g.cacheMisses += st.Cache.SeriesByTVDB.Misses + st.Cache.MoviesByTMDB.Misses + st.Cache.SeriesMetadata.Misses + st.Cache.EpisodesBySeries.Misses + st.Cache.TagsByService.Misses
			}
		}
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("diagnostics: iterate sync rollups: %w", err)
	}

	out := make(map[string]SyncRollupSummary, len(groups))
	for k, g := range groups {
		avgOutbound := 0.0
		if g.outboundCount > 0 {
			avgOutbound = round4(g.outboundSum / float64(g.outboundCount))
		}
		hitRatio := 0.0
		if total := g.cacheHits + g.cacheMisses; total > 0 {
			hitRatio = round4(float64(g.cacheHits) / float64(total))
		}
		failRate := 0.0
		if g.runs > 0 {
			failRate = round4(float64(g.failures) / float64(g.runs))
		}
		out[k] = SyncRollupSummary{
			Runs:                    g.runs,
			Failures:                g.failures,
			Partials:                g.partials,
			DurationMs:              g.durations.Summary(),
			AvgOutboundCallsPerItem: avgOutbound,
			CacheHitRatio:           hitRatio,
			FailureRate:             failRate,
		}
	}
	return out, nil
}

// ProbeLogsDB inspects logs.db file sizes, SQLite page metadata, and row counts safely without exposing paths.
func (s *Store) ProbeLogsDB(ctx context.Context) (DBFileStats, int64, int64, int64, int64) {
	db, err := s.getDB()
	if err != nil {
		return DBFileStats{Status: "degraded", ReasonCode: ReasonDBClosed}, 0, 0, 0, 0
	}
	s.mu.RLock()
	path := s.path
	isMem := s.isMemory
	s.mu.RUnlock()

	stats := DBFileStats{
		Status:   "ok",
		InMemory: isMem,
	}
	if !isMem && path != "" {
		stats.SizeBytes = fileSizeOrZero(path)
		stats.WalBytes = fileSizeOrZero(path + "-wal")
		stats.ShmBytes = fileSizeOrZero(path + "-shm")
	}

	probeCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()

	var pageCount, pageSize, freelist int64
	if err := db.QueryRowContext(probeCtx, "PRAGMA page_count;").Scan(&pageCount); err != nil {
		stats.Status = "degraded"
		stats.ReasonCode = ReasonDBError
		return stats, 0, 0, 0, 0
	}
	_ = db.QueryRowContext(probeCtx, "PRAGMA page_size;").Scan(&pageSize)
	_ = db.QueryRowContext(probeCtx, "PRAGMA freelist_count;").Scan(&freelist)
	stats.PageCount = pageCount
	stats.PageSize = pageSize
	stats.FreelistPages = freelist

	var logsCount, opsCount, eventsCount, rollupsCount int64
	_ = db.QueryRowContext(probeCtx, `SELECT COUNT(*) FROM logs;`).Scan(&logsCount)
	_ = db.QueryRowContext(probeCtx, `SELECT COUNT(*) FROM diagnostic_operations;`).Scan(&opsCount)
	_ = db.QueryRowContext(probeCtx, `SELECT COUNT(*) FROM diagnostic_events;`).Scan(&eventsCount)
	_ = db.QueryRowContext(probeCtx, `SELECT COUNT(*) FROM diagnostic_system_rollups;`).Scan(&rollupsCount)

	return stats, logsCount, opsCount, eventsCount, rollupsCount
}

func fileSizeOrZero(path string) int64 {
	// #nosec G304 -- internal metadata probe reads stat size of configured SQLite files without returning paths
	fi, err := os.Stat(path)
	if err != nil {
		return 0
	}
	return fi.Size()
}
