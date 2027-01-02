package fribb

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"sync"
	"time"

	"github.com/lucasskywalker64/anilist-arr-sync/internal/apperror"
	"github.com/lucasskywalker64/anilist-arr-sync/internal/diagnostics"
	"github.com/lucasskywalker64/anilist-arr-sync/internal/logging"
	"github.com/lucasskywalker64/anilist-arr-sync/internal/storage"
)

var errStagingDB = errors.New("fribb staging db error")

type countingReader struct {
	r       io.Reader
	n       int64
	readDur time.Duration
	readErr error
}

func (c *countingReader) Read(p []byte) (int, error) {
	start := time.Now()
	n, err := c.r.Read(p)
	c.readDur += time.Since(start)
	c.n += int64(n)
	if err != nil && !errors.Is(err, io.EOF) && c.readErr == nil {
		c.readErr = err
	}
	return n, err
}

const (
	// DefaultURL is the upstream GitHub Raw URL for the community Fribb mapping dataset.
	DefaultURL = "https://raw.githubusercontent.com/Fribb/anime-lists/master/anime-list-mini.json"

	// DefaultMetaKey is the primary key used in the fribb_meta table.
	DefaultMetaKey = "anime-list-mini.json"

	// DefaultBatchSize is the number of rows inserted per SQLite transaction.
	DefaultBatchSize = 1000

	// DefaultTimeout is the HTTP request timeout.
	DefaultTimeout = 60 * time.Second
)

// Option configures a Loader instance.
type Option func(*Loader)

// WithURL sets a custom dataset download URL.
func WithURL(u string) Option {
	return func(l *Loader) {
		l.url = u
	}
}

// WithHTTPClient sets a custom HTTP client.
func WithHTTPClient(client *http.Client) Option {
	return func(l *Loader) {
		l.httpClient = client
	}
}

// WithBatchSize sets the database batch insertion chunk size.
func WithBatchSize(size int) Option {
	return func(l *Loader) {
		if size > 0 {
			l.batchSize = size
		}
	}
}

// WithMetaKey sets the metadata primary key for fribb_meta.
func WithMetaKey(key string) Option {
	return func(l *Loader) {
		l.metaKey = key
	}
}

// Loader manages streaming ingestion of the community Fribb dataset into SQLite.
type Loader struct {
	db         *storage.DB
	httpClient *http.Client
	url        string
	batchSize  int
	metaKey    string
	syncMu     sync.Mutex
}

// NewLoader creates a Loader instance with configured options.
func NewLoader(db *storage.DB, opts ...Option) *Loader {
	l := &Loader{
		db:         db,
		httpClient: &http.Client{Timeout: DefaultTimeout},
		url:        DefaultURL,
		batchSize:  DefaultBatchSize,
		metaKey:    DefaultMetaKey,
	}
	for _, opt := range opts {
		opt(l)
	}
	return l
}

// Sync performs conditional HTTP fetch and streaming database ingestion.
func (l *Loader) Sync(ctx context.Context) (*Result, error) {
	if !l.syncMu.TryLock() {
		return nil, ErrSyncInProgress
	}
	defer l.syncMu.Unlock()

	var existingMeta *Meta
	m, err := l.GetMeta(ctx)
	if err == nil {
		existingMeta = m
	} else if !errors.Is(err, ErrMetaNotFound) {
		return nil, fmt.Errorf("fribb: failed to query metadata: %w", err)
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, l.url, nil)
	if err != nil {
		return nil, fmt.Errorf("fribb: failed to create request: %w", err)
	}

	if existingMeta != nil && existingMeta.EntryCount > 0 && existingMeta.ETag != "" {
		req.Header.Set("If-None-Match", existingMeta.ETag)
	}

	reqStart := time.Now()
	resp, err := l.httpClient.Do(req)
	netDur := time.Since(reqStart)
	op := diagnostics.OperationFromContext(ctx)
	if err != nil {
		reason := diagnostics.ReasonUpstreamTransport
		if errors.Is(err, context.Canceled) {
			reason = diagnostics.ReasonContextCanceled
		} else if apperror.IsTimeout(err) {
			reason = diagnostics.ReasonUpstreamTimeout
		}
		op.RecordDependencyCall(diagnostics.DependencyCall{
			Target:            "fribb",
			Operation:         "fribb.fetch_dataset",
			NetworkDurationMs: netDur.Milliseconds(),
			TotalDurationMs:   netDur.Milliseconds(),
			Failed:            true,
		})
		op.RecordFailure("prepare_mappings", "fribb", "fribb.fetch_dataset", reason, 0)
		return nil, fmt.Errorf("fribb: request failed: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()

	if resp.StatusCode == http.StatusNotModified {
		if existingMeta == nil || existingMeta.EntryCount == 0 {
			op.RecordDependencyCall(diagnostics.DependencyCall{
				Target:            "fribb",
				Operation:         "fribb.fetch_dataset",
				StatusCode:        resp.StatusCode,
				NetworkDurationMs: netDur.Milliseconds(),
				TotalDurationMs:   netDur.Milliseconds(),
				Failed:            true,
			})
			op.RecordFailure("prepare_mappings", "fribb", "fribb.fetch_dataset", diagnostics.ReasonInvalidResponse, resp.StatusCode)
			return nil, errors.New("fribb: received HTTP 304 without cached mappings")
		}
		err = l.db.Write(ctx, func(ctx context.Context, tx *sql.Tx) error {
			_, err := tx.ExecContext(ctx, `UPDATE fribb_meta SET last_checked_at = CURRENT_TIMESTAMP WHERE key = ?;`, l.metaKey)
			return err
		})
		op.RecordDependencyCall(diagnostics.DependencyCall{
			Target:            "fribb",
			Operation:         "fribb.fetch_dataset",
			StatusCode:        resp.StatusCode,
			NetworkDurationMs: netDur.Milliseconds(),
			TotalDurationMs:   netDur.Milliseconds(),
		})
		if err != nil {
			op.RecordFailure("prepare_mappings", "storage", "fribb.update_meta", diagnostics.ReasonDBError, resp.StatusCode)
			return nil, fmt.Errorf("fribb: failed to update last_checked_at on 304: %w", err)
		}
		totalDur := time.Since(reqStart)
		var cacheAge time.Duration
		if !existingMeta.LastCheckedAt.IsZero() {
			cacheAge = time.Since(existingMeta.LastCheckedAt)
		}
		op.RecordMappingOutcome(diagnostics.MappingNotModified, cacheAge, 0, 0, totalDur)
		logging.Component("fribb").Info("Fribb mappings up to date", "entryCount", existingMeta.EntryCount, "notModified", true)

		return &Result{
			NotModified: true,
			ETag:        existingMeta.ETag,
			EntryCount:  existingMeta.EntryCount,
		}, nil
	}

	if resp.StatusCode != http.StatusOK {
		reason := diagnostics.ReasonUpstreamHTTP5xx
		if resp.StatusCode == http.StatusTooManyRequests {
			reason = diagnostics.ReasonRateLimited
		} else if resp.StatusCode < 500 {
			reason = diagnostics.ReasonUpstreamHTTP4xx
		}
		op.RecordDependencyCall(diagnostics.DependencyCall{
			Target:            "fribb",
			Operation:         "fribb.fetch_dataset",
			StatusCode:        resp.StatusCode,
			NetworkDurationMs: netDur.Milliseconds(),
			TotalDurationMs:   netDur.Milliseconds(),
			Failed:            true,
		})
		op.RecordFailure("prepare_mappings", "fribb", "fribb.fetch_dataset", reason, resp.StatusCode)
		return nil, &HTTPStatusError{StatusCode: resp.StatusCode}
	}

	etag := resp.Header.Get("ETag")
	lastModified := resp.Header.Get("Last-Modified")

	if err := l.initStagingTable(ctx); err != nil {
		op.RecordDependencyCall(diagnostics.DependencyCall{
			Target:            "fribb",
			Operation:         "fribb.fetch_dataset",
			StatusCode:        resp.StatusCode,
			NetworkDurationMs: netDur.Milliseconds(),
			TotalDurationMs:   netDur.Milliseconds(),
		})
		op.RecordFailure("prepare_mappings", "storage", "fribb.init_staging", diagnostics.ReasonDBError, resp.StatusCode)
		return nil, err
	}

	cr := &countingReader{r: resp.Body}
	streamStart := time.Now()
	count, batches, dbWriteDur, err := l.loadStream(ctx, cr)
	streamWallDur := time.Since(streamStart)
	totalNetDur := netDur + cr.readDur
	pureDecodeDur := max(streamWallDur-cr.readDur-dbWriteDur, 0)
	httpTotalDur := totalNetDur + pureDecodeDur
	if err != nil {
		_ = l.clearStaging(ctx)
		isDBErr := errors.Is(err, errStagingDB)
		reason := diagnostics.ReasonInvalidResponse
		target := "fribb"
		failOp := "fribb.fetch_dataset"
		switch {
		case isDBErr:
			reason = diagnostics.ReasonDBError
			target = "storage"
			failOp = "fribb.stage_batch"
		case errors.Is(err, context.Canceled) || errors.Is(cr.readErr, context.Canceled):
			reason = diagnostics.ReasonContextCanceled
		case apperror.IsTimeout(err) || apperror.IsTimeout(cr.readErr):
			reason = diagnostics.ReasonUpstreamTimeout
		case cr.readErr != nil || apperror.IsTransport(err):
			reason = diagnostics.ReasonUpstreamTransport
		}
		op.RecordDependencyCall(diagnostics.DependencyCall{
			Target:            "fribb",
			Operation:         "fribb.fetch_dataset",
			StatusCode:        resp.StatusCode,
			BytesRead:         cr.n,
			NetworkDurationMs: totalNetDur.Milliseconds(),
			DecodeDurationMs:  pureDecodeDur.Milliseconds(),
			TotalDurationMs:   httpTotalDur.Milliseconds(),
			Failed:            !isDBErr,
		})
		op.RecordFailure("prepare_mappings", target, failOp, reason, resp.StatusCode)
		return nil, err
	}
	if count == 0 {
		op.RecordDependencyCall(diagnostics.DependencyCall{
			Target:            "fribb",
			Operation:         "fribb.fetch_dataset",
			StatusCode:        resp.StatusCode,
			BytesRead:         cr.n,
			NetworkDurationMs: totalNetDur.Milliseconds(),
			DecodeDurationMs:  pureDecodeDur.Milliseconds(),
			TotalDurationMs:   httpTotalDur.Milliseconds(),
			Failed:            true,
		})
		op.RecordFailure("prepare_mappings", "fribb", "fribb.fetch_dataset", diagnostics.ReasonMappingEmptyDataset, resp.StatusCode)
		return nil, ErrEmptyDataset
	}

	op.RecordDependencyCall(diagnostics.DependencyCall{
		Target:            "fribb",
		Operation:         "fribb.fetch_dataset",
		StatusCode:        resp.StatusCode,
		BytesRead:         cr.n,
		NetworkDurationMs: totalNetDur.Milliseconds(),
		DecodeDurationMs:  pureDecodeDur.Milliseconds(),
		TotalDurationMs:   httpTotalDur.Milliseconds(),
	})
	if err := l.commitStagedDataset(ctx, etag, lastModified, count); err != nil {
		_ = l.clearStaging(ctx)
		op.RecordFailure("prepare_mappings", "storage", "fribb.commit_dataset", diagnostics.ReasonDBError, resp.StatusCode)
		return nil, err
	}
	totalDur := time.Since(reqStart)
	op.RecordMappingOutcome(diagnostics.MappingRefreshed, 0, batches, count, totalDur)
	logging.Component("fribb").Log(ctx, logging.LevelTrace, "committed Fribb dataset", "entryCount", count, "etag", etag, "lastModified", lastModified)
	logging.Component("fribb").Info("Fribb mappings refreshed", "entryCount", count, "notModified", false)

	return &Result{
		NotModified: false,
		ETag:        etag,
		EntryCount:  count,
	}, nil
}

// initStagingTable creates the staging table if needed and purges leftover rows.
func (l *Loader) initStagingTable(ctx context.Context) error {
	return l.db.Write(ctx, func(ctx context.Context, tx *sql.Tx) error {
		query := `
			CREATE TABLE IF NOT EXISTS fribb_entries_staging (
				anilist_id       INTEGER PRIMARY KEY,
				tvdb_id          INTEGER,
				tmdb_id          INTEGER,
				mal_id           INTEGER,
				media_type       TEXT,
				tvdb_season      INTEGER DEFAULT 1,
				updated_at       DATETIME DEFAULT CURRENT_TIMESTAMP
			);
			DELETE FROM fribb_entries_staging;
		`
		_, err := tx.ExecContext(ctx, query)
		if err != nil {
			return fmt.Errorf("fribb: failed to initialize staging table: %w", err)
		}
		return nil
	})
}

// clearStaging truncates any data in the staging table.
func (l *Loader) clearStaging(ctx context.Context) error {
	return l.db.Write(ctx, func(ctx context.Context, tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, "DELETE FROM fribb_entries_staging;")
		return err
	})
}

// commitStagedDataset atomically swaps staged entries into the live table and updates caching metadata.
func (l *Loader) commitStagedDataset(ctx context.Context, etag, lastModified string, count int) error {
	return l.db.Write(ctx, func(ctx context.Context, tx *sql.Tx) error {
		swapQuery := `
			DELETE FROM fribb_entries;
			INSERT INTO fribb_entries (anilist_id, tvdb_id, tmdb_id, mal_id, media_type, tvdb_season, updated_at)
			SELECT anilist_id, tvdb_id, tmdb_id, mal_id, media_type, tvdb_season, updated_at
			FROM fribb_entries_staging;
			DELETE FROM fribb_entries_staging;
		`
		if _, err := tx.ExecContext(ctx, swapQuery); err != nil {
			return fmt.Errorf("fribb: failed to swap staging entries into fribb_entries: %w", err)
		}

		metaQuery := `
			INSERT INTO fribb_meta (key, etag, last_modified, last_checked_at, entry_count)
			VALUES (?, ?, ?, CURRENT_TIMESTAMP, ?)
			ON CONFLICT(key) DO UPDATE SET
				etag = excluded.etag,
				last_modified = excluded.last_modified,
				last_checked_at = CURRENT_TIMESTAMP,
				entry_count = excluded.entry_count;
		`
		if _, err := tx.ExecContext(ctx, metaQuery, l.metaKey, etag, lastModified, count); err != nil {
			return fmt.Errorf("fribb: failed to update metadata: %w", err)
		}

		return nil
	})
}

// loadStream deserializes the incoming JSON array stream and batch inserts rows into staging.
func (l *Loader) loadStream(ctx context.Context, r io.Reader) (int, int, time.Duration, error) {
	dec := json.NewDecoder(r)

	t, err := dec.Token()
	if err != nil {
		return 0, 0, 0, fmt.Errorf("fribb: failed to read JSON opening token: %w", err)
	}
	delim, ok := t.(json.Delim)
	if !ok || delim != '[' {
		return 0, 0, 0, fmt.Errorf("fribb: expected JSON array delimiter '['")
	}

	batch := make([]Entry, 0, l.batchSize)
	totalInserted := 0
	batches := 0
	var dbWriteDur time.Duration

	for dec.More() {
		var raw rawEntry
		if err := dec.Decode(&raw); err != nil {
			return 0, batches, dbWriteDur, fmt.Errorf("fribb: failed to decode JSON entry: %w", err)
		}

		if raw.AnilistID == nil || *raw.AnilistID <= 0 {
			continue
		}

		mediaType := ""
		if raw.Type != nil {
			mediaType = *raw.Type
		}

		entry := Entry{
			AnilistID:  *raw.AnilistID,
			TVDBID:     raw.TVDBID,
			TMDBID:     parseTMDBID(raw.TheMovieDBID),
			MALID:      raw.MALID,
			MediaType:  mediaType,
			TVDBSeason: parseTVDBSeason(raw.Season),
		}

		batch = append(batch, entry)
		if len(batch) >= l.batchSize {
			writeStart := time.Now()
			err := l.insertStagingBatch(ctx, batch)
			dbWriteDur += time.Since(writeStart)
			if err != nil {
				return 0, batches, dbWriteDur, fmt.Errorf("%w: %w", errStagingDB, err)
			}
			batches++
			totalInserted += len(batch)
			batch = batch[:0]
		}
	}

	if len(batch) > 0 {
		writeStart := time.Now()
		err := l.insertStagingBatch(ctx, batch)
		dbWriteDur += time.Since(writeStart)
		if err != nil {
			return 0, batches, dbWriteDur, fmt.Errorf("%w: %w", errStagingDB, err)
		}
		batches++
		totalInserted += len(batch)
	}

	t, err = dec.Token()
	if err != nil {
		return 0, batches, dbWriteDur, fmt.Errorf("fribb: failed to read JSON closing token: %w", err)
	}
	delim, ok = t.(json.Delim)
	if !ok || delim != ']' {
		return 0, batches, dbWriteDur, fmt.Errorf("fribb: expected JSON array closing delimiter ']'")
	}

	t, err = dec.Token()
	if err == nil {
		return 0, batches, dbWriteDur, fmt.Errorf("fribb: unexpected token %v after JSON array", t)
	}
	if err != io.EOF {
		return 0, batches, dbWriteDur, fmt.Errorf("fribb: unexpected data after JSON array: %w", err)
	}

	return totalInserted, batches, dbWriteDur, nil
}

// insertStagingBatch commits a slice of entries inside a single database transaction into staging.
func (l *Loader) insertStagingBatch(ctx context.Context, batch []Entry) error {
	if len(batch) == 0 {
		return nil
	}

	return l.db.Write(ctx, func(ctx context.Context, tx *sql.Tx) error {
		query := `
			INSERT INTO fribb_entries_staging (anilist_id, tvdb_id, tmdb_id, mal_id, media_type, tvdb_season, updated_at)
			VALUES (?, ?, ?, ?, ?, ?, CURRENT_TIMESTAMP)
			ON CONFLICT(anilist_id) DO UPDATE SET
				tvdb_id = excluded.tvdb_id,
				tmdb_id = excluded.tmdb_id,
				mal_id = excluded.mal_id,
				media_type = excluded.media_type,
				tvdb_season = excluded.tvdb_season,
				updated_at = CURRENT_TIMESTAMP;
		`
		stmt, err := tx.PrepareContext(ctx, query)
		if err != nil {
			return fmt.Errorf("fribb: failed to prepare batch insert statement: %w", err)
		}
		defer func() { _ = stmt.Close() }()

		for _, entry := range batch {
			_, err := stmt.ExecContext(ctx,
				entry.AnilistID,
				entry.TVDBID,
				entry.TMDBID,
				entry.MALID,
				entry.MediaType,
				entry.TVDBSeason,
			)
			if err != nil {
				return fmt.Errorf("fribb: failed to execute batch insert for anilist_id %d: %w", entry.AnilistID, err)
			}
		}
		return nil
	})
}

// GetMeta retrieves upstream Fribb dataset caching metadata from storage.
func (l *Loader) GetMeta(ctx context.Context) (*Meta, error) {
	var meta Meta
	var rawChecked string
	err := l.db.Read(ctx, func(ctx context.Context, q storage.Querier) error {
		row := q.QueryRowContext(ctx, `
			SELECT key, COALESCE(etag, ''), COALESCE(last_modified, ''), COALESCE(last_checked_at, ''), entry_count
			FROM fribb_meta
			WHERE key = ?;
		`, l.metaKey)
		return row.Scan(&meta.Key, &meta.ETag, &meta.LastModified, &rawChecked, &meta.EntryCount)
	})
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrMetaNotFound
	}
	if err != nil {
		return nil, fmt.Errorf("fribb: failed to get meta: %w", err)
	}

	if rawChecked != "" {
		if t, err := time.Parse(time.RFC3339, rawChecked); err == nil {
			meta.LastCheckedAt = t
		} else if t, err := time.Parse("2006-01-02 15:04:05", rawChecked); err == nil {
			meta.LastCheckedAt = t
		} else if t, err := time.Parse("2006-01-02T15:04:05Z", rawChecked); err == nil {
			meta.LastCheckedAt = t
		}
	}
	return &meta, nil
}

// GetEntry retrieves a single cached mapping record by AniList ID.
func (l *Loader) GetEntry(ctx context.Context, anilistID int) (*Entry, error) {
	var entry Entry
	var tvdbID, tmdbID, malID sql.NullInt64
	var mediaType sql.NullString
	var rawUpdated string

	err := l.db.Read(ctx, func(ctx context.Context, q storage.Querier) error {
		row := q.QueryRowContext(ctx, `
			SELECT anilist_id, tvdb_id, tmdb_id, mal_id, media_type, tvdb_season, COALESCE(updated_at, '')
			FROM fribb_entries
			WHERE anilist_id = ?;
		`, anilistID)
		return row.Scan(&entry.AnilistID, &tvdbID, &tmdbID, &malID, &mediaType, &entry.TVDBSeason, &rawUpdated)
	})
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, fmt.Errorf("fribb: failed to get entry %d: %w", anilistID, err)
	}

	if tvdbID.Valid {
		v := int(tvdbID.Int64)
		entry.TVDBID = &v
	}
	if tmdbID.Valid {
		v := int(tmdbID.Int64)
		entry.TMDBID = &v
	}
	if malID.Valid {
		v := int(malID.Int64)
		entry.MALID = &v
	}
	if mediaType.Valid {
		entry.MediaType = mediaType.String
	}
	if rawUpdated != "" {
		if t, err := time.Parse(time.RFC3339, rawUpdated); err == nil {
			entry.UpdatedAt = t
		} else if t, err := time.Parse("2006-01-02 15:04:05", rawUpdated); err == nil {
			entry.UpdatedAt = t
		}
	}

	return &entry, nil
}
