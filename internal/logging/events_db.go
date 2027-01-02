package logging

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"log/slog"
	"math"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	_ "modernc.org/sqlite" // Register pure-Go SQLite driver.
)

const (
	// DefaultEventCap is the maximum number of operational events retained in logs.db.
	DefaultEventCap = 2000
	// DefaultPruneInterval is the number of inserts between retention prunes.
	DefaultPruneInterval = 100
	// DefaultPageSize is the default number of events per page.
	DefaultPageSize = 50
	// MaxPageSize is the upper bound for pageSize queries.
	MaxPageSize = 200
)

// Event represents a single operational log record stored in logs.db.
type Event struct {
	ID        int64          `json:"id"`
	Time      string         `json:"time"`
	Level     string         `json:"level"`
	Component string         `json:"component"`
	Message   string         `json:"message"`
	Error     string         `json:"error,omitempty"`
	Fields    map[string]any `json:"fields,omitempty"`
}

// EventQuery filters and paginates operational events.
type EventQuery struct {
	Page     int
	PageSize int
	Level    string
}

// EventPage is a paginated response from EventStore.Query.
type EventPage struct {
	Page         int     `json:"page"`
	PageSize     int     `json:"pageSize"`
	TotalRecords int     `json:"totalRecords"`
	Records      []Event `json:"records"`
}

// EventStore persists Info+ operational log events in a dedicated SQLite database.
type EventStore struct {
	mu       sync.Mutex
	db       *sql.DB
	path     string
	maxRows  int
	rowCount int
	closed   bool
}

// OpenEventStore opens or creates logs.db with WAL mode and initializes the logs table.
func OpenEventStore(path string, maxRows, _ int) (*EventStore, error) {
	if path == "" {
		return nil, fmt.Errorf("logging: event database path cannot be empty")
	}
	if maxRows <= 0 {
		maxRows = DefaultEventCap
	}

	isMemory := path == ":memory:" || strings.HasPrefix(path, "file::memory:") || strings.Contains(path, "mode=memory")
	var dsn string
	if isMemory {
		dsn = "file::memory:?mode=memory&_pragma=busy_timeout(5000)"
	} else {
		dir := filepath.Dir(path)
		if err := os.MkdirAll(dir, 0700); err != nil {
			return nil, fmt.Errorf("logging: create event db directory %s: %w", dir, err)
		}
		dsn = fmt.Sprintf("file:%s?_pragma=busy_timeout(5000)", filepath.ToSlash(path))
	}

	db, err := sql.Open("sqlite", dsn)
	if err != nil {
		return nil, fmt.Errorf("logging: open event db: %w", err)
	}
	db.SetMaxOpenConns(1)
	db.SetMaxIdleConns(1)

	ctx := context.Background()
	if !isMemory {
		if _, err := db.ExecContext(ctx, "PRAGMA journal_mode = WAL;"); err != nil {
			_ = db.Close()
			return nil, fmt.Errorf("logging: set WAL mode on logs.db: %w", err)
		}
		if _, err := db.ExecContext(ctx, "PRAGMA synchronous = NORMAL;"); err != nil {
			_ = db.Close()
			return nil, fmt.Errorf("logging: set synchronous mode on logs.db: %w", err)
		}
	}
	if _, err := db.ExecContext(ctx, "PRAGMA busy_timeout = 5000;"); err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("logging: set busy_timeout on logs.db: %w", err)
	}

	const schema = `
		CREATE TABLE IF NOT EXISTS logs (
			id INTEGER PRIMARY KEY AUTOINCREMENT,
			time TEXT NOT NULL,
			level TEXT NOT NULL,
			component TEXT NOT NULL,
			message TEXT NOT NULL,
			error TEXT NOT NULL DEFAULT '',
			fields_json TEXT NOT NULL DEFAULT '{}'
		);
		CREATE INDEX IF NOT EXISTS idx_logs_level_id ON logs(level, id DESC);
	`
	if _, err := db.ExecContext(ctx, schema); err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("logging: initialize logs.db schema: %w", err)
	}

	var existing int
	if err := db.QueryRowContext(ctx, `SELECT COUNT(*) FROM logs;`).Scan(&existing); err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("logging: count existing logs: %w", err)
	}
	if existing > maxRows {
		if _, err := db.ExecContext(ctx, `DELETE FROM logs WHERE id NOT IN (SELECT id FROM logs ORDER BY id DESC LIMIT ?);`, maxRows); err != nil {
			_ = db.Close()
			return nil, fmt.Errorf("logging: prune logs.db on open: %w", err)
		}
		existing = maxRows
	}

	return &EventStore{
		db:       db,
		path:     path,
		maxRows:  maxRows,
		rowCount: existing,
	}, nil
}

// DB returns the underlying logs.db connection handle for co-located tables.
func (s *EventStore) DB() *sql.DB {
	if s == nil {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return nil
	}
	return s.db
}

// Path returns the configured logs.db file path or URI.
func (s *EventStore) Path() string {
	if s == nil {
		return ""
	}
	return s.path
}

// Handler returns a slog.Handler that records Info+ events synchronously into logs.db.
func (s *EventStore) Handler() slog.Handler {
	return &eventDBHandler{store: s}
}

// Close closes the underlying SQLite connection.
func (s *EventStore) Close() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return nil
	}
	s.closed = true
	if s.db != nil {
		return s.db.Close()
	}
	return nil
}

func (s *EventStore) insert(ts time.Time, level, component, message, errStr string, fields map[string]any) {
	fieldsJSON := "{}"
	if len(fields) > 0 {
		if raw, err := json.Marshal(fields); err == nil {
			fieldsJSON = string(raw)
		}
	}
	if ts.IsZero() {
		ts = time.Now()
	}
	tsStr := ts.UTC().Format(time.RFC3339Nano)

	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed || s.db == nil {
		return
	}
	ctx := context.Background()
	if _, err := s.db.ExecContext(
		ctx,
		`INSERT INTO logs (time, level, component, message, error, fields_json) VALUES (?, ?, ?, ?, ?, ?);`,
		tsStr, level, component, message, errStr, fieldsJSON,
	); err != nil {
		return
	}
	s.rowCount++
	if s.rowCount > s.maxRows {
		if _, err := s.db.ExecContext(
			ctx,
			`DELETE FROM logs WHERE id NOT IN (SELECT id FROM logs ORDER BY id DESC LIMIT ?);`,
			s.maxRows,
		); err == nil {
			s.rowCount = s.maxRows
		}
	}
}

// Query returns a newest-first page of operational events filtered by optional exact level.
func (s *EventStore) Query(ctx context.Context, q EventQuery) (EventPage, error) {
	page := q.Page
	if page < 1 {
		page = 1
	}
	pageSize := q.PageSize
	if pageSize <= 0 {
		pageSize = DefaultPageSize
	}
	if pageSize > MaxPageSize {
		pageSize = MaxPageSize
	}

	var levelFilter string
	if raw := strings.TrimSpace(q.Level); raw != "" {
		canonical, ok := ParseOperationalLevel(raw)
		if !ok {
			return EventPage{}, fmt.Errorf("invalid level filter %q (expected info, warn, or error)", raw)
		}
		levelFilter = canonical
	}

	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed || s.db == nil {
		return EventPage{}, fmt.Errorf("logging: event store is closed")
	}

	var total int
	var err error
	if levelFilter != "" {
		err = s.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM logs WHERE level = ?;`, levelFilter).Scan(&total)
	} else {
		err = s.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM logs;`).Scan(&total)
	}
	if err != nil {
		return EventPage{}, fmt.Errorf("logging: count events: %w", err)
	}

	if total == 0 || page-1 > math.MaxInt/pageSize || (page-1)*pageSize >= total {
		return EventPage{
			Page:         page,
			PageSize:     pageSize,
			TotalRecords: total,
			Records:      []Event{},
		}, nil
	}

	offset := (page - 1) * pageSize
	var rows *sql.Rows
	if levelFilter != "" {
		rows, err = s.db.QueryContext(ctx, `
			SELECT id, time, level, component, message, error, fields_json
			FROM logs
			WHERE level = ?
			ORDER BY id DESC
			LIMIT ? OFFSET ?;
		`, levelFilter, pageSize, offset)
	} else {
		rows, err = s.db.QueryContext(ctx, `
			SELECT id, time, level, component, message, error, fields_json
			FROM logs
			ORDER BY id DESC
			LIMIT ? OFFSET ?;
		`, pageSize, offset)
	}
	if err != nil {
		return EventPage{}, fmt.Errorf("logging: query events: %w", err)
	}
	defer func() { _ = rows.Close() }()

	records := make([]Event, 0)
	for rows.Next() {
		var ev Event
		var fieldsJSON string
		if scanErr := rows.Scan(&ev.ID, &ev.Time, &ev.Level, &ev.Component, &ev.Message, &ev.Error, &fieldsJSON); scanErr != nil {
			return EventPage{}, fmt.Errorf("logging: scan event: %w", scanErr)
		}
		if fieldsJSON != "" && fieldsJSON != "{}" {
			var m map[string]any
			if unmarshalErr := json.Unmarshal([]byte(fieldsJSON), &m); unmarshalErr == nil && len(m) > 0 {
				ev.Fields = m
			}
		}
		records = append(records, ev)
	}
	if err := rows.Err(); err != nil {
		return EventPage{}, fmt.Errorf("logging: iterate events: %w", err)
	}

	return EventPage{
		Page:         page,
		PageSize:     pageSize,
		TotalRecords: total,
		Records:      records,
	}, nil
}

// Clear removes all rows from logs.db.
func (s *EventStore) Clear(ctx context.Context) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed || s.db == nil {
		return fmt.Errorf("logging: event store is closed")
	}
	if _, err := s.db.ExecContext(ctx, `DELETE FROM logs;`); err != nil {
		return fmt.Errorf("logging: clear events: %w", err)
	}
	s.rowCount = 0
	return nil
}

type eventDBHandler struct {
	store  *EventStore
	attrs  []slog.Attr
	groups []string
}

func (h *eventDBHandler) Enabled(_ context.Context, level slog.Level) bool {
	return level >= slog.LevelInfo
}

func (h *eventDBHandler) Handle(_ context.Context, r slog.Record) error {
	if r.Level < slog.LevelInfo {
		return nil
	}
	component := defaultComponent
	errStr := ""
	fields := make(map[string]any)

	collect := func(prefix string, a slog.Attr) {
		collectEventAttr(fields, prefix, a, &component, &errStr)
	}
	for _, a := range h.attrs {
		collect("", a)
	}
	groupPrefix := strings.Join(h.groups, ".")
	r.Attrs(func(a slog.Attr) bool {
		collect(groupPrefix, a)
		return true
	})

	h.store.insert(r.Time, LevelTitle(r.Level), component, r.Message, errStr, fields)
	return nil
}

func (h *eventDBHandler) WithAttrs(attrs []slog.Attr) slog.Handler {
	next := make([]slog.Attr, 0, len(h.attrs)+len(attrs))
	next = append(next, h.attrs...)
	groupPrefix := strings.Join(h.groups, ".")
	for _, a := range attrs {
		if groupPrefix != "" && a.Key != "" && a.Key != "component" {
			a.Key = groupPrefix + "." + a.Key
		}
		next = append(next, a)
	}
	return &eventDBHandler{
		store:  h.store,
		attrs:  next,
		groups: append([]string(nil), h.groups...),
	}
}

func (h *eventDBHandler) WithGroup(name string) slog.Handler {
	if name == "" {
		return h
	}
	groups := make([]string, 0, len(h.groups)+1)
	groups = append(groups, h.groups...)
	groups = append(groups, name)
	return &eventDBHandler{
		store:  h.store,
		attrs:  append([]slog.Attr(nil), h.attrs...),
		groups: groups,
	}
}

func collectEventAttr(fields map[string]any, prefix string, a slog.Attr, component, errStr *string) {
	a.Value = a.Value.Resolve()
	if a.Equal(slog.Attr{}) {
		return
	}
	if a.Value.Kind() == slog.KindGroup {
		attrs := a.Value.Group()
		if len(attrs) == 0 {
			return
		}
		nextPrefix := prefix
		if a.Key != "" {
			if nextPrefix != "" {
				nextPrefix += "." + a.Key
			} else {
				nextPrefix = a.Key
			}
		}
		for _, sub := range attrs {
			collectEventAttr(fields, nextPrefix, sub, component, errStr)
		}
		return
	}
	if prefix == "" && a.Key == "component" {
		if s := strings.TrimSpace(a.Value.String()); s != "" {
			*component = s
		}
		return
	}
	if prefix == "" && (a.Key == "err" || a.Key == "error") && *errStr == "" {
		*errStr = a.Value.String()
		return
	}
	key := a.Key
	if prefix != "" {
		key = prefix + "." + key
	}
	fields[key] = attrToJSONValue(a.Value)
}

func attrToJSONValue(v slog.Value) any {
	switch v.Kind() {
	case slog.KindInt64:
		return v.Int64()
	case slog.KindUint64:
		return v.Uint64()
	case slog.KindFloat64:
		return v.Float64()
	case slog.KindBool:
		return v.Bool()
	case slog.KindDuration:
		return v.Duration().String()
	case slog.KindTime:
		return v.Time().UTC().Format(time.RFC3339Nano)
	case slog.KindString:
		return v.String()
	default:
		return v.String()
	}
}
