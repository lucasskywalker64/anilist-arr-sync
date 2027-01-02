package orchestrator

import (
	"context"
	"database/sql"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"github.com/lucasskywalker64/anilist-arr-sync/internal/anilist"
	"github.com/lucasskywalker64/anilist-arr-sync/internal/config"
	"github.com/lucasskywalker64/anilist-arr-sync/internal/diagnostics"
	"github.com/lucasskywalker64/anilist-arr-sync/internal/servarr"
	"github.com/lucasskywalker64/anilist-arr-sync/internal/storage"
)

func setupDiagTestDB(t *testing.T) *storage.DB {
	t.Helper()
	db, err := storage.Open(":memory:")
	if err != nil {
		t.Fatalf("open db: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })
	return db
}

func setupDiagnosticsRecorder(t *testing.T) (*diagnostics.Store, *diagnostics.Recorder) {
	t.Helper()
	store, err := diagnostics.OpenStore(filepath.Join(t.TempDir(), "logs.db"), diagnostics.StoreConfig{})
	if err != nil {
		t.Fatalf("open diagnostics store: %v", err)
	}
	rec := diagnostics.NewRecorder(store, diagnostics.WithRollupInterval(0))
	rec.SetBuildIdentity("test-inst", "v1.2.0", "deadbeef")
	t.Cleanup(func() {
		_ = rec.Close(context.Background())
		_ = store.Close()
	})
	return store, rec
}

func TestDiagnostics_RecoveryAfterAniList429AndRateLimitHeadroom(t *testing.T) {
	db := setupDiagTestDB(t)
	_, rec := setupDiagnosticsRecorder(t)
	db.SetDiagnostics(rec)

	var attempts atomic.Int32
	alServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		n := attempts.Add(1)
		w.Header().Set("X-RateLimit-Limit", "90")
		if n == 1 {
			w.Header().Set("X-RateLimit-Remaining", "0")
			w.Header().Set("Retry-After", "1")
			w.WriteHeader(http.StatusTooManyRequests)
			_, _ = w.Write([]byte(`{"errors":[{"message":"Too Many Requests"}]}`))
			return
		}
		w.Header().Set("X-RateLimit-Remaining", "17")
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"data":{"MediaListCollection":{"hasNextChunk":false,"lists":[{"name":"Watching","status":"CURRENT","entries":[]}]}}}`))
	}))
	defer alServer.Close()

	cfg := config.NewDefault()
	cfg.AniListUsername = "tester"
	al := anilist.NewClient(alServer.URL, anilist.WithBackoffBase(10*time.Millisecond), anilist.WithMaxRetries(2))
	orch := New(db, cfg, al, nil, nil)
	orch.SetDiagnostics(rec)

	report, err := orch.Sync(context.Background(), TriggerManualWeb)
	if err != nil || report.Status != SyncStatusSuccess {
		t.Fatalf("expected recovery after 429, got report=%+v err=%v", report, err)
	}
	if err := rec.Flush(context.Background()); err != nil {
		t.Fatalf("flush: %v", err)
	}

	page, err := rec.ListOperations(context.Background(), diagnostics.OperationsQuery{Limit: 5})
	if err != nil || len(page.Items) != 1 {
		t.Fatalf("expected 1 operation, got %+v err=%v", page, err)
	}
	detail, err := rec.GetOperation(context.Background(), page.Items[0].OperationID)
	if err != nil {
		t.Fatalf("get detail: %v", err)
	}
	if detail.Outcome != diagnostics.OutcomeSuccess || detail.Coverage != diagnostics.CoverageComplete {
		t.Fatalf("unexpected outcome/coverage: %+v", detail.OperationSummary)
	}
	if detail.Stats.AniList.Status429 != 1 || detail.Stats.AniList.Status2xx != 1 || detail.Stats.AniList.Retries != 1 {
		t.Fatalf("expected 1x429, 1x2xx, 1 retry, got %+v", detail.Stats.AniList)
	}
	if detail.Stats.AniList.BackoffWaitMs <= 0 {
		t.Fatalf("expected reactive 429 backoffWaitMs > 0, got %d", detail.Stats.AniList.BackoffWaitMs)
	}
	if detail.Stats.AniList.MinRateLimitRemaining == nil || *detail.Stats.AniList.MinRateLimitRemaining != 0 {
		t.Fatalf("expected minRateLimitRemaining=0 (observed on 429), got %v", detail.Stats.AniList.MinRateLimitRemaining)
	}
	if detail.Stats.AniList.AdaptedRPM != 76 {
		t.Fatalf("expected adaptedRpm=76 from X-RateLimit-Limit=90, got %d", detail.Stats.AniList.AdaptedRPM)
	}
	if detail.Stats.AniList.Chunks != 1 || detail.Stats.AniList.BytesRead <= 0 {
		t.Fatalf("expected chunks=1 and bytesRead>0, got %+v", detail.Stats.AniList)
	}
}

func TestDiagnostics_RunWithOnlyExpectedSkips(t *testing.T) {
	db := setupDiagTestDB(t)
	_, rec := setupDiagnosticsRecorder(t)
	db.SetDiagnostics(rec)

	// Blocklist AniList ID 300.
	if err := db.Write(context.Background(), func(ctx context.Context, tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `INSERT INTO ignored_titles (anilist_id, title_romaji) VALUES (300, 'Ignored Show');`)
		return err
	}); err != nil {
		t.Fatalf("seed ignored_titles: %v", err)
	}

	alServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{
			"data":{"MediaListCollection":{"hasNextChunk":false,"lists":[{"name":"Watching","status":"CURRENT","entries":[
				{"id":1,"status":"CURRENT","media":{"id":100,"format":"MANGA","status":"FINISHED","title":{"romaji":"Manga Item"}}},
				{"id":2,"status":"PAUSED","media":{"id":200,"format":"TV","status":"FINISHED","title":{"romaji":"Paused Item"}}},
				{"id":3,"status":"CURRENT","media":{"id":300,"format":"TV","status":"FINISHED","title":{"romaji":"Ignored Show"}}}
			]}]}}
		}`))
	}))
	defer alServer.Close()

	cfg := config.NewDefault()
	cfg.AniListUsername = "tester"
	al := anilist.NewClient(alServer.URL)
	orch := New(db, cfg, al, nil, nil)
	orch.SetDiagnostics(rec)

	report, err := orch.Sync(context.Background(), TriggerScheduled)
	if err != nil || report.Status != SyncStatusSuccess {
		t.Fatalf("expected success, got %+v err=%v", report, err)
	}
	_ = rec.Flush(context.Background())

	page, _ := rec.ListOperations(context.Background(), diagnostics.OperationsQuery{})
	detail, err := rec.GetOperation(context.Background(), page.Items[0].OperationID)
	if err != nil {
		t.Fatalf("get detail: %v", err)
	}
	d := detail.Stats.Decisions
	if d.FormatDiscarded != 1 || d.StatusFiltered != 1 || d.Blocklisted != 1 {
		t.Fatalf("expected formatDiscarded=1 statusFiltered=1 blocklisted=1, got %+v", d)
	}
	if detail.Stats.DB.SyncedMediaUpserts != 1 {
		t.Fatalf("expected 1 synced_media upsert for ignored title, got %d", detail.Stats.DB.SyncedMediaUpserts)
	}
}

func TestDiagnostics_SharedServarrLibraryFailureAffectsMultipleItems(t *testing.T) {
	db := setupDiagTestDB(t)
	_, rec := setupDiagnosticsRecorder(t)
	db.SetDiagnostics(rec)

	// Seed 3 Fribb TV mappings.
	if err := db.Write(context.Background(), func(ctx context.Context, tx *sql.Tx) error {
		for _, id := range []int{101, 102, 103} {
			if _, err := tx.ExecContext(ctx, `INSERT INTO fribb_entries (anilist_id, tvdb_id, media_type, tvdb_season) VALUES (?, ?, 'TV', 1);`, id, id*10); err != nil {
				return err
			}
		}
		return nil
	}); err != nil {
		t.Fatalf("seed fribb: %v", err)
	}

	alServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{
			"data":{"MediaListCollection":{"hasNextChunk":false,"lists":[{"name":"Watching","status":"CURRENT","entries":[
				{"id":1,"status":"CURRENT","media":{"id":101,"format":"TV","status":"RELEASING","title":{"romaji":"Show A"}}},
				{"id":2,"status":"CURRENT","media":{"id":102,"format":"TV","status":"RELEASING","title":{"romaji":"Show B"}}},
				{"id":3,"status":"CURRENT","media":{"id":103,"format":"TV","status":"RELEASING","title":{"romaji":"Show C"}}}
			]}]}}
		}`))
	}))
	defer alServer.Close()

	var sonarrListCalls atomic.Int32
	sonarrServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		sonarrListCalls.Add(1)
		w.WriteHeader(http.StatusInternalServerError)
		_, _ = w.Write([]byte(`{"message":"sonarr down"}`))
	}))
	defer sonarrServer.Close()

	sonarrClient, err := servarr.NewSonarrClient(sonarrServer.URL, "secret-sonarr-key")
	if err != nil {
		t.Fatalf("new sonarr client: %v", err)
	}

	cfg := config.NewDefault()
	cfg.AniListUsername = "tester"
	al := anilist.NewClient(alServer.URL)
	orch := New(db, cfg, al, sonarrClient, nil)
	orch.SetDiagnostics(rec)

	report, err := orch.Sync(context.Background(), TriggerManualWeb)
	if err != nil {
		t.Fatalf("unexpected fatal error: %v", err)
	}
	if report.Status != SyncStatusFailed {
		t.Fatalf("expected FAILED status, got %s", report.Status)
	}
	if sonarrListCalls.Load() != 1 {
		t.Fatalf("expected single latched Sonarr list_series call, got %d", sonarrListCalls.Load())
	}
	_ = rec.Flush(context.Background())

	page, _ := rec.ListOperations(context.Background(), diagnostics.OperationsQuery{})
	detail, err := rec.GetOperation(context.Background(), page.Items[0].OperationID)
	if err != nil {
		t.Fatalf("get detail: %v", err)
	}
	if detail.Stats.Decisions.SharedLibraryFailureAffected != 3 {
		t.Fatalf("expected 3 items affected by shared library failure, got %d", detail.Stats.Decisions.SharedLibraryFailureAffected)
	}
	if detail.Stats.Cache.SeriesByTVDB.Misses != 1 || detail.Stats.Cache.SeriesByTVDB.Hits != 2 {
		t.Fatalf("expected seriesByTVDB misses=1 hits=2, got %+v", detail.Stats.Cache.SeriesByTVDB)
	}
	dep := detail.Stats.Dependencies["sonarr.list_series"]
	if dep.Attempts != 1 || dep.Status5xx != 1 || dep.Errors != 1 {
		t.Fatalf("unexpected sonarr.list_series dependency stats: %+v", dep)
	}
}

func TestDiagnostics_HistoryWriteFailureSeparatedFromSyncSuccess(t *testing.T) {
	db := setupDiagTestDB(t)
	_, rec := setupDiagnosticsRecorder(t)
	db.SetDiagnostics(rec)

	// Force sync_history INSERT to abort so recordHistory rolls back.
	if err := db.Write(context.Background(), func(ctx context.Context, tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `
			CREATE TRIGGER fail_sync_history_insert
			BEFORE INSERT ON sync_history
			BEGIN
				SELECT RAISE(ABORT, 'simulated history write failure');
			END;
		`)
		return err
	}); err != nil {
		t.Fatalf("create trigger: %v", err)
	}

	alServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"data":{"MediaListCollection":{"hasNextChunk":false,"lists":[{"name":"Watching","status":"CURRENT","entries":[]}]}}}`))
	}))
	defer alServer.Close()

	cfg := config.NewDefault()
	cfg.AniListUsername = "tester"
	orch := New(db, cfg, anilist.NewClient(alServer.URL), nil, nil)
	orch.SetDiagnostics(rec)

	report, err := orch.Sync(context.Background(), TriggerManualWeb)
	if err != nil {
		t.Fatalf("unexpected sync error: %v", err)
	}
	if report.Status != SyncStatusSuccess {
		t.Fatalf("expected SyncStatusSuccess despite history write failure, got %s", report.Status)
	}
	if report.RunID != 0 {
		t.Fatalf("expected report.RunID == 0 on history rollback, got %d", report.RunID)
	}
	_ = rec.Flush(context.Background())

	page, _ := rec.ListOperations(context.Background(), diagnostics.OperationsQuery{})
	detail, err := rec.GetOperation(context.Background(), page.Items[0].OperationID)
	if err != nil {
		t.Fatalf("get detail: %v", err)
	}
	if detail.Outcome != diagnostics.OutcomeSuccess {
		t.Fatalf("expected operation outcome success, got %s", detail.Outcome)
	}
	if detail.HistoryPersistence != diagnostics.HistoryPersistenceFailed {
		t.Fatalf("expected historyPersistence=failed, got %s", detail.HistoryPersistence)
	}
	if detail.SyncRunID != nil {
		t.Fatalf("syncRunId must NOT be emitted on history rollback, got %v", *detail.SyncRunID)
	}
	foundHistoryPhase := false
	for _, ev := range detail.Events {
		if ev.Event == diagnostics.EventPhaseFinished && ev.Phase == "persist_history" {
			foundHistoryPhase = true
			if ev.Outcome != diagnostics.OutcomeFailed || ev.ReasonCode != diagnostics.ReasonHistoryWriteFailed || ev.SyncRunID != nil {
				t.Fatalf("unexpected persist_history event: %+v", ev)
			}
		}
	}
	if !foundHistoryPhase {
		t.Fatalf("missing persist_history phase event in timeline: %+v", detail.Events)
	}
}

func TestDiagnostics_SyncCacheStagedDedupDBAndRuntimeMetrics(t *testing.T) {
	db := setupDiagTestDB(t)
	_, rec := setupDiagnosticsRecorder(t)
	db.SetDiagnostics(rec)

	// Seed 2 movie Fribb mappings.
	if err := db.Write(context.Background(), func(ctx context.Context, tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `
			INSERT INTO fribb_entries (anilist_id, tmdb_id, media_type) VALUES (501, 5010, 'MOVIE'), (502, 5020, 'MOVIE');
		`)
		return err
	}); err != nil {
		t.Fatalf("seed fribb: %v", err)
	}

	alServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{
			"data":{"MediaListCollection":{"hasNextChunk":false,"lists":[{"name":"Watching","status":"CURRENT","entries":[
				{"id":1,"status":"CURRENT","media":{"id":501,"format":"MOVIE","status":"FINISHED","title":{"romaji":"Movie 1"}}},
				{"id":2,"status":"CURRENT","media":{"id":502,"format":"MOVIE","status":"FINISHED","title":{"romaji":"Movie 2"}}}
			]}]}}
		}`))
	}))
	defer alServer.Close()

	radarrServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/api/v3/movie":
			_ = json.NewEncoder(w).Encode([]servarr.Movie{{ID: 10, TMDBID: 5010, Title: "Movie 1", Monitored: true}})
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer radarrServer.Close()

	radarrClient, err := servarr.NewRadarrClient(radarrServer.URL, "radarr-key")
	if err != nil {
		t.Fatalf("new radarr client: %v", err)
	}

	cfg := config.NewDefault()
	cfg.AniListUsername = "tester"
	cfg.DryRunMode = true
	cfg.RadarrRootFolderPath = "/movies"
	cfg.RadarrQualityProfileID = 1

	orch := New(db, cfg, anilist.NewClient(alServer.URL), nil, radarrClient)
	orch.SetDiagnostics(rec)

	// Run 1: stages Movie 2 (insert), Movie 1 already monitored (no_change).
	r1, err := orch.Sync(context.Background(), TriggerManualWeb)
	if err != nil || r1.Status != SyncStatusSuccess || r1.RunID == 0 {
		t.Fatalf("run 1 failed: %+v err=%v", r1, err)
	}
	// Run 2: Movie 2 staged action is deduplicated.
	r2, err := orch.Sync(context.Background(), TriggerManualWeb)
	if err != nil || r2.Status != SyncStatusSuccess || r2.RunID == 0 {
		t.Fatalf("run 2 failed: %+v err=%v", r2, err)
	}
	_ = rec.Flush(context.Background())

	page, _ := rec.ListOperations(context.Background(), diagnostics.OperationsQuery{Limit: 10})
	if len(page.Items) != 2 {
		t.Fatalf("expected 2 operations, got %d", len(page.Items))
	}
	d1, _ := rec.GetOperation(context.Background(), page.Items[1].OperationID)
	d2, _ := rec.GetOperation(context.Background(), page.Items[0].OperationID)

	if d1.Stats.Cache.RadarrMoviesLoaded != 1 || d1.Stats.Cache.MoviesByTMDB.Misses != 1 || d1.Stats.Cache.MoviesByTMDB.Hits != 1 {
		t.Fatalf("unexpected run1 radarr cache stats: %+v", d1.Stats.Cache)
	}
	if d1.Stats.Decisions.StagedInserted != 1 || d1.Stats.Decisions.NoChange != 1 {
		t.Fatalf("unexpected run1 decisions: %+v", d1.Stats.Decisions)
	}
	if d2.Stats.Decisions.StagedDeduplicated != 1 || d2.Stats.Decisions.StagedInserted != 0 {
		t.Fatalf("expected run2 staged deduplication, got %+v", d2.Stats.Decisions)
	}
	if d1.Stats.DB.Reads == 0 || d1.Stats.DB.Writes == 0 || d1.Stats.DB.SyncedMediaUpserts != 2 {
		t.Fatalf("unexpected run1 DB stats: %+v", d1.Stats.DB)
	}
	if d1.Stats.RuntimeDelta.AllocBytes == 0 || d1.Stats.RuntimeDelta.Mallocs == 0 {
		t.Fatalf("expected non-zero runtime allocation delta, got %+v", d1.Stats.RuntimeDelta)
	}
	if d1.SyncRunID == nil || *d1.SyncRunID != r1.RunID {
		t.Fatalf("expected committed syncRunId=%d, got %v", r1.RunID, d1.SyncRunID)
	}
}

func TestDiagnostics_ABComparisonEnabledVsNoopMatchesOutboundRequests(t *testing.T) {
	runFixture := func(rec *diagnostics.Recorder) (int32, time.Duration) {
		db, err := storage.Open(":memory:")
		if err != nil {
			t.Fatalf("open db: %v", err)
		}
		defer func() { _ = db.Close() }()
		db.SetDiagnostics(rec)
		_ = db.Write(context.Background(), func(ctx context.Context, tx *sql.Tx) error {
			_, err := tx.ExecContext(ctx, `INSERT INTO fribb_entries (anilist_id, tmdb_id, media_type) VALUES (1, 1001, 'MOVIE');`)
			return err
		})

		var outbound atomic.Int32
		alSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			outbound.Add(1)
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"data":{"MediaListCollection":{"hasNextChunk":false,"lists":[{"name":"Watching","status":"CURRENT","entries":[{"id":1,"status":"CURRENT","media":{"id":1,"format":"MOVIE","status":"FINISHED","title":{"romaji":"Film"}}}]}]}}}`))
		}))
		defer alSrv.Close()
		radarrSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			outbound.Add(1)
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`[{"id":1,"tmdbId":1001,"title":"Film","monitored":true}]`))
		}))
		defer radarrSrv.Close()

		radarrClient, _ := servarr.NewRadarrClient(radarrSrv.URL, "k")
		cfg := config.NewDefault()
		cfg.AniListUsername = "u"
		orch := New(db, cfg, anilist.NewClient(alSrv.URL), nil, radarrClient)
		orch.SetDiagnostics(rec)

		start := time.Now()
		report, err := orch.Sync(context.Background(), TriggerCLI)
		dur := time.Since(start)
		if err != nil || report.Status != SyncStatusSuccess {
			t.Fatalf("sync failed: %+v err=%v", report, err)
		}
		return outbound.Load(), dur
	}

	_, enabledRec := setupDiagnosticsRecorder(t)
	noopRec := diagnostics.NewNoopRecorder()

	enabledCalls, _ := runFixture(enabledRec)
	noopCalls, _ := runFixture(noopRec)
	if enabledCalls != noopCalls {
		t.Fatalf("diagnostics capture must not alter outbound HTTP requests: enabled=%d noop=%d", enabledCalls, noopCalls)
	}
}

func TestDiagnostics_AdmissionPrecedesFinishOnFastStartSync(t *testing.T) {
	db := setupDiagTestDB(t)
	_, rec := setupDiagnosticsRecorder(t)
	db.SetDiagnostics(rec)

	alSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"data":{"MediaListCollection":{"hasNextChunk":false,"lists":[]}}}`))
	}))
	defer alSrv.Close()

	cfg := config.NewDefault()
	cfg.AniListUsername = "fast-user"
	orch := New(db, cfg, anilist.NewClient(alSrv.URL), nil, nil)
	orch.SetDiagnostics(rec)

	for range 5 {
		opCtx, op := rec.StartOperation(context.Background(), diagnostics.OperationStartParams{
			Kind:    diagnostics.OperationKindSync,
			Trigger: string(TriggerManualWeb),
		})
		resCh, err := orch.StartSync(opCtx, TriggerManualWeb)
		if err != nil {
			t.Fatalf("StartSync: %v", err)
		}
		res := <-resCh
		if res.Err != nil {
			t.Fatalf("sync err: %v", res.Err)
		}
		_ = rec.Flush(context.Background())

		detail, err := rec.GetOperation(context.Background(), op.ID())
		if err != nil {
			t.Fatalf("get op: %v", err)
		}
		if detail.Coverage != diagnostics.CoverageComplete {
			t.Fatalf("expected complete coverage, got %s (events=%+v)", detail.Coverage, detail.Events)
		}
		admIdx, finIdx := -1, -1
		for i, ev := range detail.Events {
			if ev.Event == diagnostics.EventPhaseFinished && ev.Phase == "admission" {
				admIdx = i
			}
			if ev.Event == diagnostics.EventOperationFinished {
				finIdx = i
			}
		}
		if admIdx == -1 || finIdx == -1 || admIdx >= finIdx {
			t.Fatalf("expected admission event before operation.finished: admIdx=%d finIdx=%d events=%+v", admIdx, finIdx, detail.Events)
		}
	}
}

func TestDiagnostics_ReviewBlockedSonarrItemRecordsReviewBlocked(t *testing.T) {
	db := setupDiagTestDB(t)
	_, rec := setupDiagnosticsRecorder(t)
	db.SetDiagnostics(rec)

	sonarrSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`[]`))
	}))
	defer sonarrSrv.Close()

	// Seed Fribb mapping and an active review_preparations row blocking TVDB 7777 at sonarrSrv.URL.
	if err := db.Write(context.Background(), func(ctx context.Context, tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, `INSERT INTO fribb_entries (anilist_id, tvdb_id, media_type, tvdb_season) VALUES (707, 7777, 'TV', 1);`); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO review_queue (id, anilist_id, media_type, title_romaji, candidates_json, reason, status) VALUES (1, 707, 'SERIES', 'Blocked Show', '[]', 'UNMAPPED', 'PENDING');`); err != nil {
			return err
		}
		_, err := tx.ExecContext(ctx, `INSERT INTO review_preparations (review_id, endpoint, tvdb_id, token) VALUES (1, ?, 7777, 'tok');`, sonarrSrv.URL)
		return err
	}); err != nil {
		t.Fatalf("seed db: %v", err)
	}

	alSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"data":{"MediaListCollection":{"hasNextChunk":false,"lists":[{"name":"Watching","status":"CURRENT","entries":[{"id":1,"status":"CURRENT","media":{"id":707,"format":"TV","status":"RELEASING","title":{"romaji":"Blocked Show"}}}]}]}}}`))
	}))
	defer alSrv.Close()

	sonarrClient, err := servarr.NewSonarrClient(sonarrSrv.URL, "sonarr-key")
	if err != nil {
		t.Fatalf("new sonarr client: %v", err)
	}
	cfg := config.NewDefault()
	cfg.AniListUsername = "tester"
	orch := New(db, cfg, anilist.NewClient(alSrv.URL), sonarrClient, nil)
	orch.SetDiagnostics(rec)

	report, err := orch.Sync(context.Background(), TriggerManualWeb)
	if err != nil || report.Status != SyncStatusSuccess {
		t.Fatalf("sync failed: report=%+v err=%v", report, err)
	}
	_ = rec.Flush(context.Background())

	page, _ := rec.ListOperations(context.Background(), diagnostics.OperationsQuery{Limit: 5})
	detail, err := rec.GetOperation(context.Background(), page.Items[0].OperationID)
	if err != nil {
		t.Fatalf("get detail: %v", err)
	}
	if detail.Stats.Decisions.SkippedReviewBlocked != 1 || detail.Stats.Decisions.SkippedTargetUnconfigured != 0 {
		t.Fatalf("expected skippedReviewBlocked=1 skippedTargetUnconfigured=0, got %+v", detail.Stats.Decisions)
	}
}

func TestDiagnostics_StartSyncExposesActiveOperationIDBeforeWorkerRuns(t *testing.T) {
	db := setupDiagTestDB(t)
	_, rec := setupDiagnosticsRecorder(t)
	db.SetDiagnostics(rec)

	alSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"data":{"MediaListCollection":{"hasNextChunk":false,"lists":[]}}}`))
	}))
	defer alSrv.Close()

	cfg := config.NewDefault()
	cfg.AniListUsername = "active-id-user"
	orch := New(db, cfg, anilist.NewClient(alSrv.URL), nil, nil)
	orch.SetDiagnostics(rec)

	opCtx, op := rec.StartOperation(context.Background(), diagnostics.OperationStartParams{
		Kind:    diagnostics.OperationKindSync,
		Trigger: string(TriggerManualWeb),
	})

	// Hold stateMu across StartSync so the worker goroutine is paused at snapshot() before
	// executing runSync, proving startSync stored activeOpID prior to launching the worker.
	orch.stateMu.Lock()
	resCh, err := orch.StartSync(opCtx, TriggerManualWeb)
	if err != nil {
		orch.stateMu.Unlock()
		t.Fatalf("StartSync: %v", err)
	}
	gotID := orch.ActiveOperationID()
	orch.stateMu.Unlock()

	if gotID != op.ID() {
		t.Fatalf("expected ActiveOperationID() == %q immediately after StartSync, got %q", op.ID(), gotID)
	}

	res := <-resCh
	if res.Err != nil {
		t.Fatalf("sync err: %v", res.Err)
	}
	if afterID := orch.ActiveOperationID(); afterID != "" {
		t.Fatalf("expected ActiveOperationID() cleared after sync completion, got %q", afterID)
	}
}
