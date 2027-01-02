package storage

import (
	"context"
	"database/sql"
	"errors"
	"os"
	"strings"
	"time"

	"github.com/lucasskywalker64/anilist-arr-sync/internal/diagnostics"
)

func isSQLiteBusy(err error) bool {
	if err == nil {
		return false
	}
	msg := strings.ToLower(err.Error())
	return strings.Contains(msg, "sqlite_busy") ||
		strings.Contains(msg, "database is locked") ||
		strings.Contains(msg, "database table is locked")
}

func poolStats(pool *sql.DB) *diagnostics.PoolStats {
	if pool == nil {
		return nil
	}
	st := pool.Stats()
	return &diagnostics.PoolStats{
		OpenConnections: st.OpenConnections,
		InUse:           st.InUse,
		Idle:            st.Idle,
		WaitCount:       st.WaitCount,
		WaitDurationMs:  st.WaitDuration.Milliseconds(),
	}
}

func statFileSize(path string) int64 {
	// #nosec G304 -- internal metadata probe reads stat size of configured SQLite files without returning paths
	fi, err := os.Stat(path)
	if err != nil {
		return 0
	}
	return fi.Size()
}

// ProbeDiagnostics inspects SQLite pool stats, file sizes, PRAGMAs, and core table row counts
// without exposing filesystem paths. Safely degrades when pools are drained, closed, or in-memory.
func (db *DB) ProbeDiagnostics(ctx context.Context) diagnostics.StorageProbeResult {
	if db == nil {
		return diagnostics.StorageProbeResult{
			AppDB:  diagnostics.DBFileStats{Status: "degraded", ReasonCode: diagnostics.ReasonNotConfigured},
			Tables: diagnostics.TableRowCounts{Status: "degraded", ReasonCode: diagnostics.ReasonNotConfigured},
		}
	}

	db.closeMu.RLock()
	defer db.closeMu.RUnlock()

	if db.isClosed {
		return diagnostics.StorageProbeResult{
			AppDB:  diagnostics.DBFileStats{Status: "degraded", ReasonCode: diagnostics.ReasonDBClosed, InMemory: db.isMemory},
			Tables: diagnostics.TableRowCounts{Status: "degraded", ReasonCode: diagnostics.ReasonDBClosed},
		}
	}
	if db.isDrained {
		return diagnostics.StorageProbeResult{
			AppDB:  diagnostics.DBFileStats{Status: "degraded", ReasonCode: diagnostics.ReasonDBDrained, InMemory: db.isMemory},
			Tables: diagnostics.TableRowCounts{Status: "degraded", ReasonCode: diagnostics.ReasonDBDrained},
		}
	}

	probeCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()

	if db.isMemory {
		if !acquireMemoryReadLock(probeCtx, db) {
			reason := diagnostics.ReasonDBBusy
			if errors.Is(ctx.Err(), context.Canceled) {
				reason = diagnostics.ReasonContextCanceled
			}
			return diagnostics.StorageProbeResult{
				AppDB: diagnostics.DBFileStats{
					Status:     "degraded",
					ReasonCode: reason,
					InMemory:   true,
					ReadPool:   poolStats(db.readPool),
					WritePool:  poolStats(db.writePool),
				},
				Tables: diagnostics.TableRowCounts{
					Status:     "degraded",
					ReasonCode: reason,
				},
			}
		}
		defer db.txMu.RUnlock()
	}

	res := diagnostics.StorageProbeResult{
		AppDB: diagnostics.DBFileStats{
			Status:    "ok",
			InMemory:  db.isMemory,
			ReadPool:  poolStats(db.readPool),
			WritePool: poolStats(db.writePool),
		},
		Tables: diagnostics.TableRowCounts{
			Status: "ok",
		},
	}

	if !db.isMemory && db.path != "" {
		res.AppDB.SizeBytes = statFileSize(db.path)
		res.AppDB.WalBytes = statFileSize(db.path + "-wal")
		res.AppDB.ShmBytes = statFileSize(db.path + "-shm")
	}

	var pageCount, pageSize, freelist int64
	if err := db.readPool.QueryRowContext(probeCtx, "PRAGMA page_count;").Scan(&pageCount); err != nil {
		res.AppDB.Status = "degraded"
		res.AppDB.ReasonCode = diagnostics.ReasonDBError
	} else {
		_ = db.readPool.QueryRowContext(probeCtx, "PRAGMA page_size;").Scan(&pageSize)
		_ = db.readPool.QueryRowContext(probeCtx, "PRAGMA freelist_count;").Scan(&freelist)
		res.AppDB.PageCount = pageCount
		res.AppDB.PageSize = pageSize
		res.AppDB.FreelistPages = freelist
	}

	tx, err := db.readPool.BeginTx(probeCtx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		res.Tables.Status = "degraded"
		res.Tables.ReasonCode = diagnostics.ReasonDBError
		return res
	}
	defer func() { _ = tx.Rollback() }()

	tableErr := false
	countTable := func(query string, dst *int64) {
		if err := tx.QueryRowContext(probeCtx, query).Scan(dst); err != nil {
			tableErr = true
		}
	}
	countTable(`SELECT COUNT(*) FROM synced_media;`, &res.Tables.SyncedMedia)
	countTable(`SELECT COUNT(*) FROM fribb_entries;`, &res.Tables.FribbEntries)
	countTable(`SELECT COUNT(*) FROM mapping_overrides;`, &res.Tables.MappingOverrides)
	countTable(`SELECT COUNT(*) FROM review_queue;`, &res.Tables.ReviewQueue)
	countTable(`SELECT COUNT(*) FROM review_preparations;`, &res.Tables.ReviewPreparations)
	countTable(`SELECT COUNT(*) FROM sync_history;`, &res.Tables.SyncHistory)
	countTable(`SELECT COUNT(*) FROM activity_history;`, &res.Tables.ActivityHistory)
	countTable(`SELECT COUNT(*) FROM ignored_titles;`, &res.Tables.IgnoredTitles)

	rows, err := tx.QueryContext(probeCtx, `SELECT status, COUNT(*) FROM staged_sync_actions GROUP BY status;`)
	if err != nil {
		tableErr = true
	} else {
		defer func() { _ = rows.Close() }()
		for rows.Next() {
			var status string
			var cnt int64
			if scanErr := rows.Scan(&status, &cnt); scanErr != nil {
				tableErr = true
				break
			}
			switch status {
			case "PENDING":
				res.Tables.StagedPending = cnt
			case "APPLIED":
				res.Tables.StagedApplied = cnt
			case "REJECTED":
				res.Tables.StagedRejected = cnt
			}
		}
		if rows.Err() != nil {
			tableErr = true
		}
	}

	if tableErr {
		res.Tables.Status = "degraded"
		res.Tables.ReasonCode = diagnostics.ReasonDBError
	}
	return res
}

func acquireMemoryReadLock(ctx context.Context, db *DB) bool {
	if db.txMu.TryRLock() {
		return true
	}
	timer := time.NewTimer(2 * time.Millisecond)
	defer timer.Stop()
	for {
		select {
		case <-ctx.Done():
			return false
		case <-timer.C:
			if db.txMu.TryRLock() {
				return true
			}
			timer.Reset(5 * time.Millisecond)
		}
	}
}
