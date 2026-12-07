package storage_test

import (
	"context"
	"database/sql"
	"testing"
	"time"

	"github.com/lucasskywalker64/anilist-arr-sync/internal/storage"
)

func intPtr(v int) *int { return &v }

func TestActivityHistory_SchemaAndConstraints(t *testing.T) {
	t.Parallel()

	db, err := storage.Open(":memory:")
	if err != nil {
		t.Fatalf("Open(:memory:) failed: %v", err)
	}
	defer func() { _ = db.Close() }()

	// Verify table and indexes exist.
	var tableName string
	if err := db.Read(context.Background(), func(ctx context.Context, q storage.Querier) error {
		return q.QueryRowContext(ctx, "SELECT name FROM sqlite_master WHERE type='table' AND name='activity_history';").Scan(&tableName)
	}); err != nil {
		t.Fatalf("activity_history table missing: %v", err)
	}

	for _, idx := range []string{
		"idx_activity_history_event_id",
		"idx_activity_history_target_id",
		"idx_activity_history_sync_run_id",
		"idx_activity_history_anilist_id",
	} {
		var name string
		if err := db.Read(context.Background(), func(ctx context.Context, q storage.Querier) error {
			return q.QueryRowContext(ctx, "SELECT name FROM sqlite_master WHERE type='index' AND name=?;", idx).Scan(&name)
		}); err != nil {
			t.Errorf("index %q missing: %v", idx, err)
		}
	}

	// Invalid event type rejected.
	if _, err := db.InsertActivity(context.Background(), storage.ActivityEntry{
		EventType:   "STAGED_ACTION_APPLIED",
		TriggerType: storage.ActivityTriggerUser,
		TitleRomaji: "Frieren",
	}); err == nil {
		t.Error("expected invalid event_type to fail CHECK constraint")
	}

	// Invalid trigger type rejected.
	if _, err := db.InsertActivity(context.Background(), storage.ActivityEntry{
		EventType:   storage.ActivityEventAdded,
		TriggerType: "MANUAL_WEB",
		TitleRomaji: "Frieren",
	}); err == nil {
		t.Error("expected invalid trigger_type to fail CHECK constraint")
	}

	// Nonexistent sync_run_id rejected by FK.
	badRunID := int64(9999)
	if _, err := db.InsertActivity(context.Background(), storage.ActivityEntry{
		EventType:   storage.ActivityEventAdded,
		TriggerType: storage.ActivityTriggerScheduled,
		SyncRunID:   &badRunID,
		TitleRomaji: "Frieren",
	}); err == nil {
		t.Error("expected nonexistent sync_run_id to fail FK constraint")
	}
}

func TestActivityHistory_InsertQueryFilterSearchAndPaginate(t *testing.T) {
	t.Parallel()

	db, err := storage.Open(":memory:")
	if err != nil {
		t.Fatalf("Open(:memory:) failed: %v", err)
	}
	defer func() { _ = db.Close() }()

	ctx := context.Background()
	t1 := time.Date(2026, 4, 1, 10, 0, 0, 0, time.UTC)
	t2 := time.Date(2026, 4, 1, 11, 0, 0, 0, time.UTC)
	t3 := time.Date(2026, 4, 1, 12, 0, 0, 0, time.UTC)
	t4 := time.Date(2026, 4, 1, 13, 0, 0, 0, time.UTC)

	id1, err := db.InsertActivity(ctx, storage.ActivityEntry{
		OccurredAt:   t1,
		EventType:    storage.ActivityEventAdded,
		TriggerType:  storage.ActivityTriggerScheduled,
		AniListID:    intPtr(154587),
		TitleRomaji:  "Sousou no Frieren",
		TitleEnglish: "Frieren: Beyond Journey's End",
		MediaType:    "SERIES",
		TVDBID:       intPtr(424536),
		ServarrID:    intPtr(42),
		Reason:       "Added to Sonarr (CURRENT)",
		Details: map[string]any{
			"season":           1,
			"qualityProfileId": 7,
		},
	})
	if err != nil {
		t.Fatalf("insert 1 failed: %v", err)
	}

	id2, err := db.InsertActivity(ctx, storage.ActivityEntry{
		OccurredAt:   t2,
		EventType:    storage.ActivityEventDeleted,
		TriggerType:  storage.ActivityTriggerUser,
		AniListID:    intPtr(21519),
		TitleRomaji:  "Kimi no Na wa.",
		TitleEnglish: "Your Name.",
		MediaType:    "MOVIE",
		TMDBID:       intPtr(372058),
		ServarrID:    intPtr(11),
		Reason:       "Deleted movie file (COMPLETED)",
		Details: map[string]any{
			"stagedActionId":   9,
			"stagedActionType": "DELETE_FILE",
		},
	})
	if err != nil {
		t.Fatalf("insert 2 failed: %v", err)
	}

	_, err = db.InsertActivity(ctx, storage.ActivityEntry{
		OccurredAt:  t3,
		EventType:   storage.ActivityEventUnignored,
		TriggerType: storage.ActivityTriggerUser,
		AniListID:   intPtr(99999),
		TitleRomaji: "100% Pascal-sensei",
		Reason:      "Removed from blocklist",
	})
	if err != nil {
		t.Fatalf("insert 3 failed: %v", err)
	}

	// Seed a sync_history row and attach id1 & id2 to it.
	var runID int64
	if err := db.Write(ctx, func(ctx context.Context, tx *sql.Tx) error {
		res, execErr := tx.ExecContext(ctx, `
			INSERT INTO sync_history (duration_ms, status, items_scanned, trigger_type)
			VALUES (120, 'SUCCESS', 10, 'SCHEDULED');
		`)
		if execErr != nil {
			return execErr
		}
		runID, execErr = res.LastInsertId()
		if execErr != nil {
			return execErr
		}
		return storage.AttachActivitySyncRunTx(ctx, tx, runID, []int64{id1, id2})
	}); err != nil {
		t.Fatalf("attach sync run failed: %v", err)
	}

	// Insert a 4th row directly inside a tx.
	if err := db.Write(ctx, func(ctx context.Context, tx *sql.Tx) error {
		_, insErr := storage.InsertActivityTx(ctx, tx, storage.ActivityEntry{
			OccurredAt:  t4,
			EventType:   storage.ActivityEventQueuedForReview,
			TriggerType: storage.ActivityTriggerManual,
			SyncRunID:   &runID,
			AniListID:   intPtr(55555),
			TitleRomaji: "Unmapped OVA",
			MediaType:   "SERIES",
			Reason:      "Queued for review (UNMAPPED)",
		})
		return insErr
	}); err != nil {
		t.Fatalf("insert 4 tx failed: %v", err)
	}

	// Default newest-first query + pagination.
	page1, err := db.QueryActivityHistory(ctx, storage.ActivityQuery{Page: 1, PageSize: 2})
	if err != nil {
		t.Fatalf("query page 1 failed: %v", err)
	}
	if page1.TotalRecords != 4 || len(page1.Records) != 2 {
		t.Fatalf("unexpected page 1: total=%d len=%d", page1.TotalRecords, len(page1.Records))
	}
	if page1.Records[0].EventType != storage.ActivityEventQueuedForReview {
		t.Errorf("expected newest record first (QUEUED_FOR_REVIEW), got %q", page1.Records[0].EventType)
	}
	if page1.Records[0].TargetService != "SONARR" {
		t.Errorf("expected SERIES mediaType to derive SONARR target, got %q", page1.Records[0].TargetService)
	}
	if page1.Records[1].TargetService != "NONE" {
		t.Errorf("expected empty mediaType to default to NONE target, got %q", page1.Records[1].TargetService)
	}

	// Filter by event type.
	delPage, err := db.QueryActivityHistory(ctx, storage.ActivityQuery{EventType: storage.ActivityEventDeleted})
	if err != nil {
		t.Fatalf("query eventType failed: %v", err)
	}
	if delPage.TotalRecords != 1 || delPage.Records[0].TitleRomaji != "Kimi no Na wa." {
		t.Fatalf("unexpected eventType filter result: %+v", delPage)
	}
	if delPage.Records[0].SyncRunID == nil || *delPage.Records[0].SyncRunID != runID {
		t.Errorf("expected attached sync_run_id=%d, got %v", runID, delPage.Records[0].SyncRunID)
	}
	if delPage.Records[0].Details["stagedActionType"] != "DELETE_FILE" {
		t.Errorf("expected details round-trip, got %+v", delPage.Records[0].Details)
	}

	// Filter by target service.
	radarrPage, err := db.QueryActivityHistory(ctx, storage.ActivityQuery{TargetService: "RADARR"})
	if err != nil {
		t.Fatalf("query target failed: %v", err)
	}
	if radarrPage.TotalRecords != 1 || radarrPage.Records[0].TMDBID == nil || *radarrPage.Records[0].TMDBID != 372058 {
		t.Fatalf("unexpected RADARR target filter result: %+v", radarrPage)
	}

	// Search by English title.
	engPage, err := db.QueryActivityHistory(ctx, storage.ActivityQuery{Search: "journey's end"})
	if err != nil {
		t.Fatalf("query english title failed: %v", err)
	}
	if engPage.TotalRecords != 1 || engPage.Records[0].ID != id1 {
		t.Fatalf("expected English title match id=%d, got %+v", id1, engPage)
	}

	// Search escapes LIKE wildcards (%).
	pctPage, err := db.QueryActivityHistory(ctx, storage.ActivityQuery{Search: "100%"})
	if err != nil {
		t.Fatalf("query wildcard escape failed: %v", err)
	}
	if pctPage.TotalRecords != 1 || pctPage.Records[0].TitleRomaji != "100% Pascal-sensei" {
		t.Fatalf("expected literal %% match only, got %+v", pctPage)
	}

	// Search by exact numeric TVDB ID.
	tvdbPage, err := db.QueryActivityHistory(ctx, storage.ActivityQuery{Search: "424536"})
	if err != nil {
		t.Fatalf("query numeric TVDB failed: %v", err)
	}
	if tvdbPage.TotalRecords != 1 || tvdbPage.Records[0].ID != id1 {
		t.Fatalf("expected TVDB ID match id=%d, got %+v", id1, tvdbPage)
	}

	// Search by exact numeric AniList ID.
	alPage, err := db.QueryActivityHistory(ctx, storage.ActivityQuery{Search: "21519"})
	if err != nil {
		t.Fatalf("query numeric AniList failed: %v", err)
	}
	if alPage.TotalRecords != 1 || alPage.Records[0].ID != id2 {
		t.Fatalf("expected AniList ID match id=%d, got %+v", id2, alPage)
	}

	// Empty result returns non-nil slice.
	emptyPage, err := db.QueryActivityHistory(ctx, storage.ActivityQuery{Search: "nonexistent-title-xyz"})
	if err != nil {
		t.Fatalf("query empty failed: %v", err)
	}
	if emptyPage.Records == nil || len(emptyPage.Records) != 0 {
		t.Fatalf("expected empty non-nil slice, got %#v", emptyPage.Records)
	}

	// Out-of-range huge page (which would overflow (page-1)*pageSize) returns empty page, not page 1.
	overflowPage, err := db.QueryActivityHistory(ctx, storage.ActivityQuery{Page: 46116860184273881, PageSize: 200})
	if err != nil {
		t.Fatalf("query huge page failed: %v", err)
	}
	if overflowPage.TotalRecords != 4 || len(overflowPage.Records) != 0 {
		t.Fatalf("expected total=4 len=0 for overflowing page, got total=%d len=%d", overflowPage.TotalRecords, len(overflowPage.Records))
	}
}
