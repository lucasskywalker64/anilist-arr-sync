package storage_test

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/lucasskywalker64/anilist-arr-sync/internal/storage"
)

func TestOpen_Memory(t *testing.T) {
	t.Parallel()

	db, err := storage.Open(":memory:")
	if err != nil {
		t.Fatalf("Open(:memory:) failed: %v", err)
	}
	defer func() {
		if err := db.Close(); err != nil {
			t.Errorf("Close failed: %v", err)
		}
	}()

	var mode string
	err = db.Read(context.Background(), func(ctx context.Context, q storage.Querier) error {
		return q.QueryRowContext(ctx, "PRAGMA journal_mode;").Scan(&mode)
	})
	if err != nil {
		t.Fatalf("query journal_mode failed: %v", err)
	}
	// In-memory SQLite uses memory journal mode
	if mode != "memory" {
		t.Errorf("expected journal_mode memory for :memory:, got %q", mode)
	}
}

func TestOpen_OnDiskWAL(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	dbPath := filepath.Join(dir, "sync.db")

	db, err := storage.Open(dbPath)
	if err != nil {
		t.Fatalf("Open(%q) failed: %v", dbPath, err)
	}
	defer func() {
		if err := db.Close(); err != nil {
			t.Errorf("Close failed: %v", err)
		}
	}()

	var mode string
	err = db.Read(context.Background(), func(ctx context.Context, q storage.Querier) error {
		return q.QueryRowContext(ctx, "PRAGMA journal_mode;").Scan(&mode)
	})
	if err != nil {
		t.Fatalf("query journal_mode failed: %v", err)
	}
	if mode != "wal" {
		t.Errorf("expected journal_mode wal for on-disk database, got %q", mode)
	}
}

func TestMigrations_TablesAndIndicesExist(t *testing.T) {
	t.Parallel()

	db, err := storage.Open(":memory:")
	if err != nil {
		t.Fatalf("Open(:memory:) failed: %v", err)
	}
	defer func() {
		if err := db.Close(); err != nil {
			t.Errorf("Close failed: %v", err)
		}
	}()

	expectedTables := []string{
		"users",
		"mapping_overrides",
		"review_queue",
		"staged_sync_actions",
		"fribb_meta",
		"fribb_entries",
		"sync_history",
		"update_history",
		"ignored_titles",
		"notification_connections",
	}

	for _, table := range expectedTables {
		var name string
		err := db.Read(context.Background(), func(ctx context.Context, q storage.Querier) error {
			return q.QueryRowContext(ctx, "SELECT name FROM sqlite_master WHERE type = 'table' AND name = ?;", table).Scan(&name)
		})
		if err != nil {
			t.Errorf("table %q does not exist: %v", table, err)
		}
	}

	expectedIndices := []string{
		"idx_fribb_tvdb",
		"idx_fribb_tmdb",
	}

	for _, index := range expectedIndices {
		var name string
		err := db.Read(context.Background(), func(ctx context.Context, q storage.Querier) error {
			return q.QueryRowContext(ctx, "SELECT name FROM sqlite_master WHERE type = 'index' AND name = ?;", index).Scan(&name)
		})
		if err != nil {
			t.Errorf("index %q does not exist: %v", index, err)
		}
	}
}

func TestMigrations_Idempotent(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	dbPath := filepath.Join(dir, "sync.db")

	// First open applies migrations
	db1, err := storage.Open(dbPath)
	if err != nil {
		t.Fatalf("first Open failed: %v", err)
	}

	// Insert sample record to verify data preservation
	err = db1.Write(context.Background(), func(ctx context.Context, tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, "INSERT INTO users (username, password_hash) VALUES (?, ?);", "admin", "hash123")
		return err
	})
	if err != nil {
		_ = db1.Close()
		t.Fatalf("failed to insert test record: %v", err)
	}

	if err := db1.Close(); err != nil {
		t.Fatalf("first Close failed: %v", err)
	}

	// Reopen existing database, triggering migrations again
	db2, err := storage.Open(dbPath)
	if err != nil {
		t.Fatalf("second Open failed: %v", err)
	}
	defer func() {
		if err := db2.Close(); err != nil {
			t.Errorf("second Close failed: %v", err)
		}
	}()

	var username string
	err = db2.Read(context.Background(), func(ctx context.Context, q storage.Querier) error {
		return q.QueryRowContext(ctx, "SELECT username FROM users WHERE id = 1;").Scan(&username)
	})
	if err != nil {
		t.Fatalf("failed to query test user after reopen: %v", err)
	}
	if username != "admin" {
		t.Errorf("expected username 'admin', got %q", username)
	}
}

func TestConcurrentReadsAndWrites(t *testing.T) {
	t.Parallel()

	testDB := func(t *testing.T, path string) {
		db, err := storage.Open(path)
		if err != nil {
			t.Fatalf("Open failed: %v", err)
		}
		defer func() {
			if err := db.Close(); err != nil {
				t.Errorf("Close failed: %v", err)
			}
		}()

		const numWriters = 8
		const writesPerGoroutine = 25
		const numReaders = 16

		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()

		var readersWg sync.WaitGroup
		var writersWg sync.WaitGroup

		// Start concurrent readers
		for range numReaders {
			readersWg.Go(func() {
				for {
					select {
					case <-ctx.Done():
						return
					default:
						var count int
						_ = db.Read(ctx, func(ctx context.Context, q storage.Querier) error {
							return q.QueryRowContext(ctx, "SELECT COUNT(*) FROM users;").Scan(&count)
						})
					}
				}
			})
		}

		// Start concurrent writers
		for workerID := range numWriters {
			writersWg.Go(func() {
				for j := range writesPerGoroutine {
					username := fmt.Sprintf("user_%d_%d", workerID, j)
					err := db.Write(ctx, func(ctx context.Context, tx *sql.Tx) error {
						_, err := tx.ExecContext(ctx, "INSERT INTO users (username, password_hash) VALUES (?, ?);", username, "hash")
						return err
					})
					if err != nil {
						t.Errorf("worker %d write %d failed: %v", workerID, j, err)
						return
					}
				}
			})
		}

		writersWg.Wait()
		cancel()
		readersWg.Wait()

		var totalUsers int
		err = db.Read(context.Background(), func(ctx context.Context, q storage.Querier) error {
			return q.QueryRowContext(ctx, "SELECT COUNT(*) FROM users;").Scan(&totalUsers)
		})
		if err != nil {
			t.Fatalf("query total users failed: %v", err)
		}

		expectedTotal := numWriters * writesPerGoroutine
		if totalUsers != expectedTotal {
			t.Errorf("expected %d total users, got %d", expectedTotal, totalUsers)
		}
	}

	t.Run("OnDisk", func(t *testing.T) {
		t.Parallel()
		dir := t.TempDir()
		testDB(t, filepath.Join(dir, "concurrency.db"))
	})

	t.Run("InMemory", func(t *testing.T) {
		t.Parallel()
		testDB(t, ":memory:")
	})
}

func TestWrite_RollbackOnError(t *testing.T) {
	t.Parallel()

	db, err := storage.Open(":memory:")
	if err != nil {
		t.Fatalf("Open failed: %v", err)
	}
	defer func() {
		_ = db.Close()
	}()

	errExpected := fmt.Errorf("intentional failure")
	err = db.Write(context.Background(), func(ctx context.Context, tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, "INSERT INTO users (username, password_hash) VALUES (?, ?);", "rollback_user", "hash"); err != nil {
			return err
		}
		return errExpected
	})
	if err != errExpected {
		t.Fatalf("expected error %v, got %v", errExpected, err)
	}

	var count int
	err = db.Read(context.Background(), func(ctx context.Context, q storage.Querier) error {
		return q.QueryRowContext(ctx, "SELECT COUNT(*) FROM users WHERE username = ?;", "rollback_user").Scan(&count)
	})
	if err != nil {
		t.Fatalf("query count failed: %v", err)
	}
	if count != 0 {
		t.Errorf("expected 0 users after rollback, got %d", count)
	}
}

func TestWrite_PanicRecoveryRollsBack(t *testing.T) {
	t.Parallel()

	db, err := storage.Open(":memory:")
	if err != nil {
		t.Fatalf("Open failed: %v", err)
	}
	defer func() {
		_ = db.Close()
	}()

	func() {
		defer func() {
			if r := recover(); r == nil {
				t.Fatal("expected panic, got nil")
			}
		}()

		_ = db.Write(context.Background(), func(ctx context.Context, tx *sql.Tx) error {
			if _, err := tx.ExecContext(ctx, "INSERT INTO users (username, password_hash) VALUES (?, ?);", "panicker", "hash"); err != nil {
				return err
			}
			panic("simulated panic inside write callback")
		})
	}()

	// Verify uncommitted rows from panicked callback were rolled back
	var count int
	err = db.Read(context.Background(), func(ctx context.Context, q storage.Querier) error {
		return q.QueryRowContext(ctx, "SELECT COUNT(*) FROM users WHERE username = ?;", "panicker").Scan(&count)
	})
	if err != nil {
		t.Fatalf("query count failed: %v", err)
	}
	if count != 0 {
		t.Errorf("expected 0 users after panic rollback, got %d", count)
	}

	// Verify write pool connection was returned to pool and subsequent writes succeed
	err = db.Write(context.Background(), func(ctx context.Context, tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, "INSERT INTO users (username, password_hash) VALUES (?, ?);", "next_user", "hash")
		return err
	})
	if err != nil {
		t.Fatalf("subsequent write after panic failed: %v", err)
	}
}

func TestClosedDB(t *testing.T) {
	t.Parallel()

	db, err := storage.Open(":memory:")
	if err != nil {
		t.Fatalf("Open failed: %v", err)
	}

	if err := db.Close(); err != nil {
		t.Fatalf("Close failed: %v", err)
	}

	// Double close should succeed idempotently
	if err := db.Close(); err != nil {
		t.Errorf("subsequent Close failed: %v", err)
	}

	err = db.Read(context.Background(), func(_ context.Context, _ storage.Querier) error {
		return nil
	})
	if err == nil {
		t.Error("expected Read on closed DB to return error")
	}

	err = db.Write(context.Background(), func(_ context.Context, _ *sql.Tx) error {
		return nil
	})
	if err == nil {
		t.Error("expected Write on closed DB to return error")
	}
}

func TestOpen_InvalidPath(t *testing.T) {
	t.Parallel()

	_, err := storage.Open("")
	if err == nil {
		t.Error("expected Open with empty path to return error")
	}
}

func TestDBAccessors(t *testing.T) {
	t.Parallel()

	db, err := storage.Open(":memory:")
	if err != nil {
		t.Fatalf("Open failed: %v", err)
	}
	defer func() {
		_ = db.Close()
	}()

	if db.Path() != ":memory:" {
		t.Errorf("expected Path :memory:, got %q", db.Path())
	}
	if db.Reader() == nil {
		t.Error("expected Reader() to not be nil")
	}
	if db.Writer() == nil {
		t.Error("expected Writer() to not be nil")
	}
}

func TestTableConstraintsAndSchema(t *testing.T) {
	t.Parallel()

	db, err := storage.Open(":memory:")
	if err != nil {
		t.Fatalf("Open failed: %v", err)
	}
	defer func() {
		_ = db.Close()
	}()

	ctx := context.Background()

	// 1. users: unique constraint
	err = db.Write(ctx, func(ctx context.Context, tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, "INSERT INTO users (username, password_hash) VALUES (?, ?);", "alice", "hash1")
		return err
	})
	if err != nil {
		t.Fatalf("inserting first user failed: %v", err)
	}
	err = db.Write(ctx, func(ctx context.Context, tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, "INSERT INTO users (username, password_hash) VALUES (?, ?);", "alice", "hash2")
		return err
	})
	if err == nil {
		t.Error("expected duplicate username to violate UNIQUE constraint")
	}

	// 2. mapping_overrides: media_type CHECK constraint
	err = db.Write(ctx, func(ctx context.Context, tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, "INSERT INTO mapping_overrides (anilist_id, media_type) VALUES (?, ?);", 101, "INVALID")
		return err
	})
	if err == nil {
		t.Error("expected invalid media_type in mapping_overrides to violate CHECK constraint")
	}
	err = db.Write(ctx, func(ctx context.Context, tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, "INSERT INTO mapping_overrides (anilist_id, media_type) VALUES (?, ?);", 101, "SERIES")
		return err
	})
	if err != nil {
		t.Errorf("valid mapping_overrides insert failed: %v", err)
	}

	// 3. review_queue: media_type and status CHECK constraints
	err = db.Write(ctx, func(ctx context.Context, tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `
			INSERT INTO review_queue (anilist_id, media_type, title_romaji, candidates_json, reason, status)
			VALUES (?, ?, ?, ?, ?, ?);`,
			202, "MOVIE", "Test Title", "[]", "ambiguous", "BAD_STATUS")
		return err
	})
	if err == nil {
		t.Error("expected invalid status in review_queue to violate CHECK constraint")
	}

	// 4. staged_sync_actions: action_type CHECK constraint
	err = db.Write(ctx, func(ctx context.Context, tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `
			INSERT INTO staged_sync_actions (action_type, media_type, title, target_service, payload_json)
			VALUES (?, ?, ?, ?, ?);`,
			"DELETE_EVERYTHING", "MOVIE", "Title", "RADARR", "{}")
		return err
	})
	if err == nil {
		t.Error("expected invalid action_type in staged_sync_actions to violate CHECK constraint")
	}

	// 5. fribb_meta and fribb_entries
	err = db.Write(ctx, func(ctx context.Context, tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, "INSERT INTO fribb_meta (key, etag, entry_count) VALUES (?, ?, ?);", "anime-list-mini", "etag1", 50); err != nil {
			return err
		}
		_, err := tx.ExecContext(ctx, "INSERT INTO fribb_entries (anilist_id, tvdb_id, tmdb_id) VALUES (?, ?, ?);", 303, 1234, 5678)
		return err
	})
	if err != nil {
		t.Errorf("inserting fribb meta and entry failed: %v", err)
	}

	// 6. sync_history: status and trigger_type CHECK constraints
	err = db.Write(ctx, func(ctx context.Context, tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `
			INSERT INTO sync_history (duration_ms, status, trigger_type)
			VALUES (?, ?, ?);`,
			150, "NOT_REAL", "CLI")
		return err
	})
	if err == nil {
		t.Error("expected invalid status in sync_history to violate CHECK constraint")
	}

	// 7. update_history: status CHECK constraint
	err = db.Write(ctx, func(ctx context.Context, tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, "INSERT INTO update_history (version, status) VALUES (?, ?);", "v1.0.0", "INVALID")
		return err
	})
	if err == nil {
		t.Error("expected invalid status in update_history to violate CHECK constraint")
	}

	// 8. ignored_titles
	err = db.Write(ctx, func(ctx context.Context, tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, "INSERT INTO ignored_titles (anilist_id, title_romaji, reason) VALUES (?, ?, ?);", 404, "Skipped Show", "User skipped")
		return err
	})
	if err != nil {
		t.Errorf("inserting ignored title failed: %v", err)
	}

	// 9. notification_connections: provider CHECK constraint
	err = db.Write(ctx, func(ctx context.Context, tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, "INSERT INTO notification_connections (name, provider, config_json) VALUES (?, ?, ?);", "Bad", "TELEGRAM", "{}")
		return err
	})
	if err == nil {
		t.Error("expected invalid provider in notification_connections to violate CHECK constraint")
	}

	err = db.Write(ctx, func(ctx context.Context, tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, "INSERT INTO notification_connections (name, provider, config_json) VALUES (?, ?, ?);", "Discord Alert", "DISCORD", "{}")
		return err
	})
	if err != nil {
		t.Errorf("inserting valid notification connection failed: %v", err)
	}
}

func TestVacuumInto(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	srcDBPath := filepath.Join(dir, "sync.db")
	dstDBPath := filepath.Join(dir, "snapshot.db")

	db, err := storage.Open(srcDBPath)
	if err != nil {
		t.Fatalf("Open failed: %v", err)
	}
	defer func() {
		_ = db.Close()
	}()

	ctx := context.Background()
	err = db.Write(ctx, func(ctx context.Context, tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, "INSERT INTO users (username, password_hash) VALUES (?, ?);", "admin", "hash123")
		return err
	})
	if err != nil {
		t.Fatalf("insert user failed: %v", err)
	}

	// VacuumInto snapshot
	if err := db.VacuumInto(ctx, dstDBPath); err != nil {
		t.Fatalf("VacuumInto failed: %v", err)
	}

	// Verify snapshot exists and can be opened
	snapshotDB, err := storage.Open(dstDBPath)
	if err != nil {
		t.Fatalf("Open snapshot DB failed: %v", err)
	}
	defer func() {
		_ = snapshotDB.Close()
	}()

	var count int
	err = snapshotDB.Read(ctx, func(ctx context.Context, q storage.Querier) error {
		return q.QueryRowContext(ctx, "SELECT COUNT(*) FROM users WHERE username = 'admin';").Scan(&count)
	})
	if err != nil {
		t.Fatalf("query snapshot failed: %v", err)
	}
	if count != 1 {
		t.Fatalf("expected 1 user in snapshot, got %d", count)
	}
}

func TestVacuumInto_ConcurrentActiveOperations(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	srcDBPath := filepath.Join(dir, "sync.db")
	dstDBPath := filepath.Join(dir, "snapshot.db")

	db, err := storage.Open(srcDBPath)
	if err != nil {
		t.Fatalf("Open failed: %v", err)
	}
	defer func() {
		_ = db.Close()
	}()

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	var wg sync.WaitGroup
	// Start active writers
	for i := 0; i < 3; i++ {
		workerID := i
		wg.Add(1)
		go func() {
			defer wg.Done()
			counter := 0
			for {
				select {
				case <-ctx.Done():
					return
				default:
					username := fmt.Sprintf("user_%d_%d", workerID, counter)
					_ = db.Write(ctx, func(ctx context.Context, tx *sql.Tx) error {
						_, err := tx.ExecContext(ctx, "INSERT OR IGNORE INTO users (username, password_hash) VALUES (?, ?);", username, "hash")
						return err
					})
					counter++
				}
			}
		}()
	}

	// Start active readers
	for i := 0; i < 3; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for {
				select {
				case <-ctx.Done():
					return
				default:
					var count int
					_ = db.Read(ctx, func(ctx context.Context, q storage.Querier) error {
						return q.QueryRowContext(ctx, "SELECT COUNT(*) FROM users;").Scan(&count)
					})
				}
			}
		}()
	}

	// Allow concurrent operations to run for a brief moment
	time.Sleep(20 * time.Millisecond)

	// Execute VacuumInto concurrently with active readers and writers
	if err := db.VacuumInto(context.Background(), dstDBPath); err != nil {
		t.Fatalf("VacuumInto during active operations failed: %v", err)
	}

	// Stop workers
	cancel()
	wg.Wait()

	// Verify snapshot file exists and passes integrity check
	if err := storage.CheckFileIntegrity(context.Background(), dstDBPath); err != nil {
		t.Fatalf("snapshot database integrity check failed: %v", err)
	}
}

func TestDrainAndResume(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	dbPath := filepath.Join(dir, "sync.db")

	db, err := storage.Open(dbPath)
	if err != nil {
		t.Fatalf("Open failed: %v", err)
	}
	defer func() {
		_ = db.Close()
	}()

	ctx := context.Background()
	err = db.Write(ctx, func(ctx context.Context, tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, "INSERT INTO users (username, password_hash) VALUES (?, ?);", "user1", "hash1")
		return err
	})
	if err != nil {
		t.Fatalf("initial write failed: %v", err)
	}

	// Drain connection pools
	if err := db.Drain(ctx); err != nil {
		t.Fatalf("Drain failed: %v", err)
	}

	// While drained, reads and writes return database is drained error
	err = db.Read(ctx, func(_ context.Context, _ storage.Querier) error {
		return nil
	})
	if err == nil || !strings.Contains(err.Error(), "database is drained") {
		t.Fatalf("expected 'database is drained' error on read, got %v", err)
	}

	err = db.Write(ctx, func(_ context.Context, _ *sql.Tx) error {
		return nil
	})
	if err == nil || !strings.Contains(err.Error(), "database is drained") {
		t.Fatalf("expected 'database is drained' error on write, got %v", err)
	}

	// Create replacement database in another path
	replacePath := filepath.Join(dir, "replacement.db")
	repDB, err := storage.Open(replacePath)
	if err != nil {
		t.Fatalf("Open replacement DB failed: %v", err)
	}
	err = repDB.Write(ctx, func(ctx context.Context, tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, "INSERT INTO users (username, password_hash) VALUES (?, ?);", "restored_user", "restored_hash")
		return err
	})
	if err != nil {
		_ = repDB.Close()
		t.Fatalf("write to replacement DB failed: %v", err)
	}
	if err := repDB.Close(); err != nil {
		t.Fatalf("close replacement DB failed: %v", err)
	}

	// While drained, atomic file swap should succeed without Windows sharing violations
	if err := os.Remove(dbPath); err != nil {
		t.Fatalf("failed to remove drained db: %v", err)
	}
	// Also clean up any WAL/SHM files
	_ = os.Remove(dbPath + "-wal")
	_ = os.Remove(dbPath + "-shm")

	if err := os.Rename(replacePath, dbPath); err != nil {
		t.Fatalf("failed to swap replacement database file: %v", err)
	}

	// Resume connection pools
	if err := db.Resume(ctx); err != nil {
		t.Fatalf("Resume failed: %v", err)
	}

	// Verify reads and writes succeed and observe the restored data
	var count int
	err = db.Read(ctx, func(ctx context.Context, q storage.Querier) error {
		return q.QueryRowContext(ctx, "SELECT COUNT(*) FROM users WHERE username = 'restored_user';").Scan(&count)
	})
	if err != nil {
		t.Fatalf("read after resume failed: %v", err)
	}
	if count != 1 {
		t.Fatalf("expected 1 restored_user, got %d", count)
	}

	// Verify new writes work on resumed connection
	err = db.Write(ctx, func(ctx context.Context, tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, "INSERT INTO users (username, password_hash) VALUES (?, ?);", "new_user", "new_hash")
		return err
	})
	if err != nil {
		t.Fatalf("write after resume failed: %v", err)
	}

	// In-memory databases are a safe no-op for Drain and Resume
	memDB, err := storage.Open(":memory:")
	if err != nil {
		t.Fatalf("Open :memory: failed: %v", err)
	}
	defer func() { _ = memDB.Close() }()
	if err := memDB.Drain(ctx); err != nil {
		t.Fatalf("Drain on memory DB failed: %v", err)
	}
	if err := memDB.Resume(ctx); err != nil {
		t.Fatalf("Resume on memory DB failed: %v", err)
	}
}

func TestCheckIntegrity(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	dbPath := filepath.Join(dir, "sync.db")

	db, err := storage.Open(dbPath)
	if err != nil {
		t.Fatalf("Open failed: %v", err)
	}
	defer func() {
		_ = db.Close()
	}()

	ctx := context.Background()
	if err := db.CheckIntegrity(ctx); err != nil {
		t.Fatalf("CheckIntegrity on healthy db failed: %v", err)
	}
}

func TestDrainAndReplace(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	dbPath := filepath.Join(dir, "sync.db")

	db, err := storage.Open(dbPath)
	if err != nil {
		t.Fatalf("Open failed: %v", err)
	}
	defer func() {
		_ = db.Close()
	}()

	ctx := context.Background()
	_ = db.Write(ctx, func(ctx context.Context, tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, "INSERT INTO users (username, password_hash) VALUES (?, ?);", "initial_user", "hash")
		return err
	})

	// 1. DrainAndReplace executes callback while drained and resumes successfully
	replacementDBPath := filepath.Join(dir, "replacement.db")
	repDB, err := storage.Open(replacementDBPath)
	if err != nil {
		t.Fatalf("Open replacement failed: %v", err)
	}
	_ = repDB.Write(ctx, func(ctx context.Context, tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, "INSERT INTO users (username, password_hash) VALUES (?, ?);", "replaced_user", "hash2")
		return err
	})
	_ = repDB.Close()

	err = db.DrainAndReplace(ctx, func() error {
		// During callback, direct reads on db should fail because it is drained
		errDrained := db.Read(ctx, func(_ context.Context, _ storage.Querier) error {
			return nil
		})
		if errDrained == nil || !strings.Contains(errDrained.Error(), "database is drained") {
			return fmt.Errorf("expected db to be drained during callback, got %v", errDrained)
		}

		_ = os.Remove(dbPath)
		_ = os.Remove(dbPath + "-wal")
		_ = os.Remove(dbPath + "-shm")
		return os.Rename(replacementDBPath, dbPath)
	})
	if err != nil {
		t.Fatalf("DrainAndReplace failed: %v", err)
	}

	// Verify reads work after resumption and observe the replaced data
	var count int
	err = db.Read(ctx, func(ctx context.Context, q storage.Querier) error {
		return q.QueryRowContext(ctx, "SELECT COUNT(*) FROM users WHERE username = 'replaced_user';").Scan(&count)
	})
	if err != nil {
		t.Fatalf("read after DrainAndReplace failed: %v", err)
	}
	if count != 1 {
		t.Fatalf("expected 1 replaced_user, got %d", count)
	}

	// 2. DrainAndReplace un-drains even if ctx is canceled during callback
	cancelingCtx, cancel := context.WithCancel(context.Background())
	err = db.DrainAndReplace(cancelingCtx, func() error {
		cancel() // Cancel context during callback
		return errors.New("simulated callback failure")
	})
	if err == nil || !strings.Contains(err.Error(), "simulated callback failure") {
		t.Fatalf("expected simulated error returned, got %v", err)
	}

	// Database pools should be resumed despite canceled context, allowing reads with a fresh context
	err = db.Read(context.Background(), func(ctx context.Context, q storage.Querier) error {
		return q.QueryRowContext(ctx, "SELECT COUNT(*) FROM users;").Scan(&count)
	})
	if err != nil {
		t.Fatalf("database remained drained after canceled callback: %v", err)
	}
}

func TestReadTx_SnapshotIsolationAndLifecycle(t *testing.T) {
	t.Parallel()

	t.Run("on-disk WAL read transaction isolates concurrent atomic writes", func(t *testing.T) {
		t.Parallel()
		dbPath := filepath.Join(t.TempDir(), "snapshot.db")
		db, err := storage.Open(dbPath)
		if err != nil {
			t.Fatalf("Open(%q): %v", dbPath, err)
		}
		defer func() { _ = db.Close() }()

		ctx := context.Background()
		if err := db.Write(ctx, func(ctx context.Context, tx *sql.Tx) error {
			if _, err := tx.ExecContext(ctx, `
				INSERT INTO synced_media (
					anilist_id, media_type, format, title_romaji, title_english,
					release_year, poster_url, anilist_status, target_service, monitored_status
				) VALUES (42, 'SERIES', 'TV', 'Test Anime', 'Test Anime', 2024, '', 'CURRENT', 'NONE', 'PENDING_REVIEW');
			`); err != nil {
				return err
			}
			_, err := tx.ExecContext(ctx, `
				INSERT INTO review_queue (
					anilist_id, media_type, title_romaji, candidates_json, reason, status
				) VALUES (42, 'SERIES', 'Test Anime', '[]', 'ambiguous', 'PENDING');
			`)
			return err
		}); err != nil {
			t.Fatalf("seed db: %v", err)
		}

		var (
			monitoredStatus string
			pendingReviews  int
		)
		if err := db.ReadTx(ctx, func(ctx context.Context, q storage.Querier) error {
			// First SELECT acquires the SQLite WAL read snapshot.
			if err := q.QueryRowContext(ctx, `SELECT monitored_status FROM synced_media WHERE anilist_id = 42;`).Scan(&monitoredStatus); err != nil {
				return err
			}

			// Commit an atomic cross-table write concurrently from another goroutine.
			writeErrCh := make(chan error, 1)
			go func() {
				writeErrCh <- db.Write(ctx, func(ctx context.Context, tx *sql.Tx) error {
					if _, err := tx.ExecContext(ctx, `UPDATE synced_media SET monitored_status = 'UNMONITORED' WHERE anilist_id = 42;`); err != nil {
						return err
					}
					_, err := tx.ExecContext(ctx, `UPDATE review_queue SET status = 'RESOLVED' WHERE anilist_id = 42;`)
					return err
				})
			}()
			if err := <-writeErrCh; err != nil {
				return fmt.Errorf("concurrent write failed: %w", err)
			}

			// Second SELECT inside the same ReadTx must still observe the pre-write snapshot.
			return q.QueryRowContext(ctx, `SELECT COUNT(*) FROM review_queue WHERE status = 'PENDING';`).Scan(&pendingReviews)
		}); err != nil {
			t.Fatalf("ReadTx: %v", err)
		}

		if monitoredStatus != "PENDING_REVIEW" || pendingReviews != 1 {
			t.Fatalf("ReadTx observed torn state: monitoredStatus=%q pendingReviews=%d, want PENDING_REVIEW/1", monitoredStatus, pendingReviews)
		}

		// Subsequent read after ReadTx completes observes the committed write.
		var afterPending int
		if err := db.Read(ctx, func(ctx context.Context, q storage.Querier) error {
			return q.QueryRowContext(ctx, `SELECT COUNT(*) FROM review_queue WHERE status = 'PENDING';`).Scan(&afterPending)
		}); err != nil {
			t.Fatalf("post-ReadTx Read: %v", err)
		}
		if afterPending != 0 {
			t.Fatalf("pending reviews after ReadTx = %d, want 0", afterPending)
		}
	})

	t.Run("memory database, drained state, and closed state", func(t *testing.T) {
		t.Parallel()
		ctx := context.Background()

		memDB, err := storage.Open(":memory:")
		if err != nil {
			t.Fatalf("Open(:memory:): %v", err)
		}
		var count int
		if err := memDB.ReadTx(ctx, func(ctx context.Context, q storage.Querier) error {
			return q.QueryRowContext(ctx, `SELECT COUNT(*) FROM review_queue;`).Scan(&count)
		}); err != nil {
			t.Fatalf("ReadTx on :memory: failed: %v", err)
		}
		if err := memDB.Close(); err != nil {
			t.Fatalf("Close(:memory:): %v", err)
		}
		if err := memDB.ReadTx(ctx, func(context.Context, storage.Querier) error { return nil }); err == nil || !strings.Contains(err.Error(), "database is closed") {
			t.Errorf("ReadTx while closed = %v, want closed error", err)
		}

		diskDB, err := storage.Open(filepath.Join(t.TempDir(), "drained.db"))
		if err != nil {
			t.Fatalf("Open(disk): %v", err)
		}
		defer func() { _ = diskDB.Close() }()
		if err := diskDB.Drain(ctx); err != nil {
			t.Fatalf("Drain: %v", err)
		}
		if err := diskDB.ReadTx(ctx, func(context.Context, storage.Querier) error { return nil }); err == nil || !strings.Contains(err.Error(), "database is drained") {
			t.Errorf("ReadTx while drained = %v, want drained error", err)
		}
	})
}
