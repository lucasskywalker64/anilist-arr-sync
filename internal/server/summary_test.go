package server

import (
	"context"
	"database/sql"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"testing/synctest"
	"time"

	"github.com/lucasskywalker64/anilist-arr-sync/internal/anilist"
	"github.com/lucasskywalker64/anilist-arr-sync/internal/config"
	"github.com/lucasskywalker64/anilist-arr-sync/internal/orchestrator"
	"github.com/lucasskywalker64/anilist-arr-sync/internal/scheduler"
	"github.com/lucasskywalker64/anilist-arr-sync/internal/storage"
)

func TestSummaryEndpoint_FreshDatabaseIdle(t *testing.T) {
	db := newTestStorage(t)
	cfg := config.NewDefault()
	cfg.AuthenticationRequired = "DisabledForLocalAddresses"
	cfg.APIKey = "summary-key"

	srv := NewServer(cfg, "", db, nil, nil)
	handler := srv.Handler()

	req := httptest.NewRequest(http.MethodGet, "/api/v1/summary", nil)
	req.RemoteAddr = "127.0.0.1:1234"
	req.Header.Set("X-Api-Key", cfg.APIKey)
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200; body = %s", rec.Code, rec.Body.String())
	}
	if got := rec.Header().Get("Content-Type"); got != "application/json" {
		t.Errorf("Content-Type = %q, want %q", got, "application/json")
	}
	if got := rec.Header().Get("Cache-Control"); got != "no-store" {
		t.Errorf("Cache-Control = %q, want %q", got, "no-store")
	}

	var raw map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &raw); err != nil {
		t.Fatalf("failed to decode JSON: %v (body=%s)", err, rec.Body.String())
	}

	want := map[string]any{
		"status":             "IDLE",
		"running":            false,
		"pendingReview":      float64(0),
		"pendingStaged":      float64(0),
		"itemsScanned":       float64(0),
		"lastSyncDurationMs": float64(0),
		"lastSyncAt":         nil,
		"nextSyncAt":         nil,
		"lastSyncErrorCount": float64(0),
		"total":              float64(0),
		"monitored":          float64(0),
		"unmonitored":        float64(0),
		"sonarrCount":        float64(0),
		"radarrCount":        float64(0),
		"watchingCount":      float64(0),
		"planningCount":      float64(0),
		"completedCount":     float64(0),
	}

	if len(raw) != len(want) {
		t.Fatalf("field count = %d, want %d; body = %s", len(raw), len(want), rec.Body.String())
	}
	for k, wantVal := range want {
		gotVal, exists := raw[k]
		if !exists {
			t.Errorf("missing key %q in response", k)
			continue
		}
		if gotVal != wantVal {
			t.Errorf("field %q = %#v, want %#v", k, gotVal, wantVal)
		}
	}
}

func TestSummaryEndpoint_PopulatedDataAndLiveQueues(t *testing.T) {
	db := newTestStorage(t)
	olderRun := time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)
	// Store with non-UTC offset and sub-second nanos to verify UTC RFC 3339 seconds normalization.
	latestRun := time.Date(2026, 12, 1, 17, 19, 33, 654321000, time.FixedZone("CET", 3600))

	err := db.Write(context.Background(), func(ctx context.Context, tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, `
			INSERT INTO sync_history (
				run_timestamp, duration_ms, status, items_scanned,
				added_radarr, monitored_sonarr, unmonitored_sonarr, unmonitored_radarr,
				queued_review, errors_json, trigger_type
			) VALUES
			(?, 5000, 'SUCCESS', 100, 1, 2, 0, 0, 1, NULL, 'SCHEDULED'),
			(?, 16156, 'PARTIAL', 433, 0, 1, 0, 0, 5, '["sonarr timeout","radarr 503"]', 'MANUAL_WEB');
		`, olderRun, latestRun); err != nil {
			return err
		}

		if _, err := tx.ExecContext(ctx, `
			INSERT INTO review_queue (
				anilist_id, media_type, title_romaji, candidates_json, reason, status
			) VALUES
			(101, 'SERIES', 'Review One', '[]', 'ambiguous', 'PENDING'),
			(102, 'MOVIE', 'Review Two', '[]', 'ambiguous', 'PENDING'),
			(103, 'SERIES', 'Resolved One', '[]', 'ambiguous', 'RESOLVED');
		`); err != nil {
			return err
		}

		if _, err := tx.ExecContext(ctx, `
			INSERT INTO staged_sync_actions (
				run_id, action_type, media_type, title, target_service, payload_json, status
			) VALUES
			(2, 'ADD_MOVIE', 'MOVIE', 'Staged One', 'RADARR', '{}', 'PENDING'),
			(2, 'MONITOR_SEASON', 'SERIES', 'Staged Two', 'SONARR', '{}', 'PENDING'),
			(2, 'UNMONITOR_SEASON', 'SERIES', 'Staged Three', 'SONARR', '{}', 'PENDING'),
			(1, 'ADD_MOVIE', 'MOVIE', 'Applied One', 'RADARR', '{}', 'APPLIED'),
			(1, 'UNMONITOR_MOVIE', 'MOVIE', 'Rejected One', 'RADARR', '{}', 'REJECTED');
		`); err != nil {
			return err
		}

		_, err := tx.ExecContext(ctx, `
			INSERT INTO synced_media (
				anilist_id, media_type, format, title_romaji, title_english,
				release_year, poster_url, anilist_status, target_service,
				tvdb_id, tmdb_id, arr_title, monitored_status, seasons
			) VALUES
			(1, 'SERIES', 'TV', 'Series A', 'Series A', 2020, '', 'CURRENT', 'SONARR', 1001, NULL, 'Series A', 'MONITORED', '1'),
			(2, 'SERIES', 'TV', 'Series B', 'Series B', 2021, '', 'COMPLETED', 'SONARR', 1002, NULL, 'Series B', 'UNMONITORED', '1'),
			(3, 'MOVIE', 'MOVIE', 'Movie A', 'Movie A', 2022, '', 'PLANNING', 'RADARR', NULL, 2001, 'Movie A', 'MONITORED', NULL),
			(4, 'SERIES', 'TV', 'Series C', 'Series C', 2023, '', 'PAUSED', 'NONE', NULL, NULL, NULL, 'PENDING_REVIEW', NULL);
		`)
		return err
	})
	if err != nil {
		t.Fatalf("seed db: %v", err)
	}

	cfg := config.NewDefault()
	cfg.AuthenticationRequired = "DisabledForLocalAddresses"
	cfg.APIKey = "summary-key"
	srv := NewServer(cfg, "", db, nil, nil)
	handler := srv.Handler()

	getSummary := func() SummaryResponse {
		t.Helper()
		req := httptest.NewRequest(http.MethodGet, "/api/v1/summary", nil)
		req.RemoteAddr = "127.0.0.1:1234"
		req.Header.Set("X-Api-Key", cfg.APIKey)
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("GET /api/v1/summary status = %d, want 200; body = %s", rec.Code, rec.Body.String())
		}
		var resp SummaryResponse
		if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
			t.Fatalf("decode summary: %v", err)
		}
		return resp
	}

	got := getSummary()
	wantLastSyncAt := "2026-12-01T16:19:33Z"
	want := SummaryResponse{
		Status:             "PARTIAL",
		Running:            false,
		PendingReview:      2, // Live PENDING count, not stale lastReport.queuedReview (5).
		PendingStaged:      3,
		ItemsScanned:       433,
		LastSyncDurationMs: 16156,
		LastSyncAt:         &wantLastSyncAt,
		NextSyncAt:         nil,
		LastSyncErrorCount: 2,
		LibraryStats: LibraryStats{
			Total:          4,
			Monitored:      2,
			Unmonitored:    1,
			SonarrCount:    2,
			RadarrCount:    1,
			WatchingCount:  1,
			PlanningCount:  1,
			CompletedCount: 1,
		},
	}

	if got.Status != want.Status ||
		got.Running != want.Running ||
		got.PendingReview != want.PendingReview ||
		got.PendingStaged != want.PendingStaged ||
		got.ItemsScanned != want.ItemsScanned ||
		got.LastSyncDurationMs != want.LastSyncDurationMs ||
		got.LastSyncErrorCount != want.LastSyncErrorCount ||
		got.LibraryStats != want.LibraryStats {
		t.Fatalf("summary = %+v, want %+v", got, want)
	}
	if got.LastSyncAt == nil || *got.LastSyncAt != wantLastSyncAt {
		t.Fatalf("lastSyncAt = %v, want %q", got.LastSyncAt, wantLastSyncAt)
	}
	if got.NextSyncAt != nil {
		t.Fatalf("nextSyncAt = %v, want nil", *got.NextSyncAt)
	}

	// Verify library counts match GET /api/v1/library/stats directly.
	statsReq := httptest.NewRequest(http.MethodGet, "/api/v1/library/stats", nil)
	statsReq.RemoteAddr = "127.0.0.1:1234"
	statsReq.Header.Set("X-Api-Key", cfg.APIKey)
	statsRec := httptest.NewRecorder()
	handler.ServeHTTP(statsRec, statsReq)
	if statsRec.Code != http.StatusOK {
		t.Fatalf("GET /api/v1/library/stats status = %d", statsRec.Code)
	}
	var libStats LibraryStats
	if err := json.Unmarshal(statsRec.Body.Bytes(), &libStats); err != nil {
		t.Fatalf("decode library stats: %v", err)
	}
	if got.LibraryStats != libStats {
		t.Fatalf("summary library stats %+v != /api/v1/library/stats %+v", got.LibraryStats, libStats)
	}

	// Triaging a Review Queue item between Sync Runs immediately lowers pendingReview.
	if err := db.Write(context.Background(), func(ctx context.Context, tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `UPDATE review_queue SET status = 'RESOLVED' WHERE anilist_id = 101;`)
		return err
	}); err != nil {
		t.Fatalf("resolve review item: %v", err)
	}
	afterTriage := getSummary()
	if afterTriage.PendingReview != 1 {
		t.Errorf("pendingReview after triage = %d, want 1", afterTriage.PendingReview)
	}
}

func TestSummaryEndpoint_PersistedSuccessAndFailedStatuses(t *testing.T) {
	tests := []struct {
		name           string
		status         string
		errorsJSON     sql.NullString
		wantErrorCount int
	}{
		{
			name:           "persisted SUCCESS with null errors",
			status:         "SUCCESS",
			errorsJSON:     sql.NullString{},
			wantErrorCount: 0,
		},
		{
			name:           "persisted FAILED with recorded errors",
			status:         "FAILED",
			errorsJSON:     sql.NullString{String: `["anilist rate limit"]`, Valid: true},
			wantErrorCount: 1,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			db := newTestStorage(t)
			runTime := time.Date(2026, 12, 3, 8, 15, 0, 0, time.UTC)
			if err := db.Write(context.Background(), func(ctx context.Context, tx *sql.Tx) error {
				_, err := tx.ExecContext(ctx, `
					INSERT INTO sync_history (
						run_timestamp, duration_ms, status, items_scanned,
						added_radarr, monitored_sonarr, unmonitored_sonarr, unmonitored_radarr,
						queued_review, errors_json, trigger_type
					) VALUES (?, 3210, ?, 99, 0, 0, 0, 0, 0, ?, 'SCHEDULED');
				`, runTime, tc.status, tc.errorsJSON)
				return err
			}); err != nil {
				t.Fatalf("seed sync_history: %v", err)
			}

			cfg := config.NewDefault()
			cfg.APIKey = "summary-key"
			srv := NewServer(cfg, "", db, nil, nil)

			req := httptest.NewRequest(http.MethodGet, "/api/v1/summary", nil)
			req.Header.Set("X-Api-Key", cfg.APIKey)
			rec := httptest.NewRecorder()
			srv.Handler().ServeHTTP(rec, req)

			if rec.Code != http.StatusOK {
				t.Fatalf("status = %d, want 200; body = %s", rec.Code, rec.Body.String())
			}
			var got SummaryResponse
			if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
				t.Fatalf("decode: %v", err)
			}
			if got.Status != tc.status || got.Running || got.LastSyncErrorCount != tc.wantErrorCount {
				t.Errorf("got status=%q running=%v errors=%d, want %q/false/%d",
					got.Status, got.Running, got.LastSyncErrorCount, tc.status, tc.wantErrorCount)
			}
			if got.LastSyncAt == nil || *got.LastSyncAt != "2026-12-03T08:15:00Z" {
				t.Errorf("lastSyncAt = %v, want %q", got.LastSyncAt, "2026-12-03T08:15:00Z")
			}
		})
	}
}

func startBlockingSync(t *testing.T, db *storage.DB, cfg *config.Config) (*Server, func()) {
	t.Helper()
	entered := make(chan struct{}, 1)
	release := make(chan struct{})
	client := anilist.NewClient("", anilist.WithHTTPClient(&http.Client{Transport: syncTransportFunc(
		func(r *http.Request) (*http.Response, error) {
			select {
			case entered <- struct{}{}:
			default:
			}
			select {
			case <-r.Context().Done():
			case <-release:
			}
			return nil, context.Canceled
		})}))

	o := orchestrator.New(db, cfg, client, nil, nil)
	srv := NewServer(cfg, "", db, o, nil)

	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan struct{})
	go func() {
		defer close(done)
		_, _ = o.Sync(ctx, orchestrator.TriggerCLI)
	}()

	select {
	case <-entered:
	case <-done:
		cancel()
		t.Fatal("sync exited before reaching AniList transport")
	case <-ctx.Done():
		close(release)
		<-done
		t.Fatal("context canceled before sync reached AniList transport")
	}

	stop := func() {
		cancel()
		close(release)
		<-done
		synctest.Wait()
	}
	return srv, stop
}

func TestSummaryEndpoint_ActiveSyncRunning(t *testing.T) {
	t.Run("first run in progress keeps zero metrics and null lastSyncAt", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			cfg := config.NewDefault()
			cfg.APIKey = "summary-key"
			cfg.AniListUsername = "testuser"

			db := newTestStorage(t)
			srv, stop := startBlockingSync(t, db, cfg)
			defer stop()

			req := httptest.NewRequest(http.MethodGet, "/api/v1/summary", nil)
			req.Header.Set("X-Api-Key", cfg.APIKey)
			rec := httptest.NewRecorder()
			srv.Handler().ServeHTTP(rec, req)

			if rec.Code != http.StatusOK {
				t.Fatalf("status = %d, want 200; body = %s", rec.Code, rec.Body.String())
			}
			var got SummaryResponse
			if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
				t.Fatalf("decode: %v", err)
			}
			if got.Status != "RUNNING" || !got.Running {
				t.Errorf("got status=%q running=%v, want RUNNING/true", got.Status, got.Running)
			}
			if got.ItemsScanned != 0 || got.LastSyncDurationMs != 0 || got.LastSyncErrorCount != 0 || got.LastSyncAt != nil {
				t.Errorf("expected zero/null last-run metrics on first run, got %+v", got)
			}
		})
	})

	t.Run("subsequent run in progress retains previous completed run metrics", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			cfg := config.NewDefault()
			cfg.APIKey = "summary-key"
			cfg.AniListUsername = "testuser"

			db := newTestStorage(t)
			prevRun := time.Date(2026, 12, 1, 10, 30, 45, 0, time.UTC)
			if err := db.Write(context.Background(), func(ctx context.Context, tx *sql.Tx) error {
				_, err := tx.ExecContext(ctx, `
					INSERT INTO sync_history (
						run_timestamp, duration_ms, status, items_scanned,
						added_radarr, monitored_sonarr, unmonitored_sonarr, unmonitored_radarr,
						queued_review, errors_json, trigger_type
					) VALUES (?, 8123, 'FAILED', 210, 0, 0, 0, 0, 0, '["anilist 429"]', 'SCHEDULED');
				`, prevRun)
				return err
			}); err != nil {
				t.Fatalf("seed previous run: %v", err)
			}

			srv, stop := startBlockingSync(t, db, cfg)
			defer stop()

			req := httptest.NewRequest(http.MethodGet, "/api/v1/summary", nil)
			req.Header.Set("X-Api-Key", cfg.APIKey)
			rec := httptest.NewRecorder()
			srv.Handler().ServeHTTP(rec, req)

			if rec.Code != http.StatusOK {
				t.Fatalf("status = %d, want 200; body = %s", rec.Code, rec.Body.String())
			}
			var got SummaryResponse
			if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
				t.Fatalf("decode: %v", err)
			}
			if got.Status != "RUNNING" || !got.Running {
				t.Errorf("got status=%q running=%v, want RUNNING/true", got.Status, got.Running)
			}
			if got.ItemsScanned != 210 || got.LastSyncDurationMs != 8123 || got.LastSyncErrorCount != 1 {
				t.Errorf("expected previous run metrics retained, got %+v", got)
			}
			if got.LastSyncAt == nil || *got.LastSyncAt != "2026-12-01T10:30:45Z" {
				t.Errorf("lastSyncAt = %v, want %q", got.LastSyncAt, "2026-12-01T10:30:45Z")
			}
		})
	})

	t.Run("in-memory lastSyncReport newer than DB is honored and normalized to UTC", func(t *testing.T) {
		db := newTestStorage(t)
		cfg := config.NewDefault()
		cfg.APIKey = "summary-key"
		srv := NewServer(cfg, "", db, nil, nil)

		srv.syncMu.Lock()
		srv.lastSyncReport = &orchestrator.SyncReport{
			Status:       orchestrator.SyncStatusSuccess,
			ItemsScanned: 77,
			DurationMs:   4321,
			StartTime:    time.Date(2026, 12, 2, 14, 5, 9, 987654321, time.FixedZone("EST", -5*3600)),
			Errors:       []string{"warn"},
		}
		srv.syncMu.Unlock()

		req := httptest.NewRequest(http.MethodGet, "/api/v1/summary", nil)
		req.Header.Set("X-Api-Key", cfg.APIKey)
		rec := httptest.NewRecorder()
		srv.Handler().ServeHTTP(rec, req)

		if rec.Code != http.StatusOK {
			t.Fatalf("status = %d, want 200; body = %s", rec.Code, rec.Body.String())
		}
		var got SummaryResponse
		if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
			t.Fatalf("decode: %v", err)
		}
		if got.Status != "SUCCESS" || got.ItemsScanned != 77 || got.LastSyncDurationMs != 4321 || got.LastSyncErrorCount != 1 {
			t.Errorf("unexpected summary from in-memory report: %+v", got)
		}
		if got.LastSyncAt == nil || *got.LastSyncAt != "2026-12-02T19:05:09Z" {
			t.Errorf("lastSyncAt = %v, want %q", got.LastSyncAt, "2026-12-02T19:05:09Z")
		}
	})
}

func TestSummaryEndpoint_NextSyncAt(t *testing.T) {
	t.Run("configured started scheduler exposes UTC RFC 3339 seconds nextSyncAt", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			cfg := config.NewDefault()
			cfg.APIKey = "summary-key"
			cfg.AniListUsername = "testuser"
			cfg.SonarrURL = "http://127.0.0.1:8989"
			cfg.SonarrAPIKey = "sonarr-key"
			cfg.SyncIntervalHours = 4

			db := newTestStorage(t)
			o := orchestrator.New(db, cfg, nil, nil, nil)
			sched := scheduler.New(*cfg, o, nil, nil)
			sched.Start(t.Context())
			defer sched.Stop()

			srv := NewServer(cfg, "", db, o, nil)
			srv.SetScheduler(sched)

			req := httptest.NewRequest(http.MethodGet, "/api/v1/summary", nil)
			req.Header.Set("X-Api-Key", cfg.APIKey)
			rec := httptest.NewRecorder()
			srv.Handler().ServeHTTP(rec, req)

			if rec.Code != http.StatusOK {
				t.Fatalf("status = %d, want 200; body = %s", rec.Code, rec.Body.String())
			}
			var got SummaryResponse
			if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
				t.Fatalf("decode: %v", err)
			}
			wantNext := "2000-01-01T04:00:00Z"
			if got.NextSyncAt == nil || *got.NextSyncAt != wantNext {
				t.Fatalf("nextSyncAt = %v, want %q", got.NextSyncAt, wantNext)
			}
		})
	})

	t.Run("unconfigured scheduler returns null nextSyncAt", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			cfg := config.NewDefault()
			cfg.APIKey = "summary-key"
			// Blank AniListUsername => SyncConfigured() == false.
			db := newTestStorage(t)
			o := orchestrator.New(db, cfg, nil, nil, nil)
			sched := scheduler.New(*cfg, o, nil, nil)
			sched.Start(t.Context())
			defer sched.Stop()

			srv := NewServer(cfg, "", db, o, nil)
			srv.SetScheduler(sched)

			req := httptest.NewRequest(http.MethodGet, "/api/v1/summary", nil)
			req.Header.Set("X-Api-Key", cfg.APIKey)
			rec := httptest.NewRecorder()
			srv.Handler().ServeHTTP(rec, req)

			if rec.Code != http.StatusOK {
				t.Fatalf("status = %d, want 200; body = %s", rec.Code, rec.Body.String())
			}
			var got SummaryResponse
			if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
				t.Fatalf("decode: %v", err)
			}
			if got.NextSyncAt != nil {
				t.Fatalf("nextSyncAt = %q, want nil", *got.NextSyncAt)
			}
		})
	})
}

func TestSummaryEndpoint_ErrorsAndMiddleware(t *testing.T) {
	assertSummary500 := func(t *testing.T, srv *Server, apiKey string) {
		t.Helper()
		req := httptest.NewRequest(http.MethodGet, "/api/v1/summary", nil)
		req.RemoteAddr = "127.0.0.1:1234"
		req.Header.Set("X-Api-Key", apiKey)
		rec := httptest.NewRecorder()
		srv.Handler().ServeHTTP(rec, req)

		if rec.Code != http.StatusInternalServerError {
			t.Fatalf("status = %d, want 500; body = %s", rec.Code, rec.Body.String())
		}
		if got := rec.Header().Get("Cache-Control"); got != "no-store" {
			t.Errorf("500 Cache-Control = %q, want %q", got, "no-store")
		}
		var errResp map[string]string
		if err := json.Unmarshal(rec.Body.Bytes(), &errResp); err != nil || errResp["error"] == "" {
			t.Errorf("expected JSON error body, got %q (err=%v)", rec.Body.String(), err)
		}
	}

	t.Run("nil database returns 500 JSON error", func(t *testing.T) {
		cfg := config.NewDefault()
		cfg.AuthenticationRequired = "DisabledForLocalAddresses"
		cfg.APIKey = "summary-key"
		srv := NewServer(cfg, "", nil, nil, nil)
		assertSummary500(t, srv, cfg.APIKey)
	})

	t.Run("database read error fails closed with 500 instead of IDLE", func(t *testing.T) {
		db := newTestStorage(t)
		cfg := config.NewDefault()
		cfg.AuthenticationRequired = "DisabledForLocalAddresses"
		cfg.APIKey = "summary-key"
		srv := NewServer(cfg, "", db, nil, nil)
		_ = db.Close()
		assertSummary500(t, srv, cfg.APIKey)
	})

	t.Run("enforces auth middleware, host-header validation, and HEAD", func(t *testing.T) {
		db := newTestStorage(t)
		cfg := config.NewDefault()
		cfg.AuthenticationMethod = "Forms"
		cfg.AuthenticationRequired = "Enabled"
		cfg.APIKey = "secret-summary-key"
		srv := NewServer(cfg, "", db, nil, nil)
		handler := srv.Handler()

		// Missing credentials -> 401
		req := httptest.NewRequest(http.MethodGet, "/api/v1/summary", nil)
		req.RemoteAddr = "203.0.113.10:5555"
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)
		if rec.Code != http.StatusUnauthorized {
			t.Errorf("unauthenticated status = %d, want 401", rec.Code)
		}

		// Wrong API key -> 401
		req = httptest.NewRequest(http.MethodGet, "/api/v1/summary", nil)
		req.RemoteAddr = "203.0.113.10:5555"
		req.Header.Set("X-Api-Key", "wrong-key")
		rec = httptest.NewRecorder()
		handler.ServeHTTP(rec, req)
		if rec.Code != http.StatusUnauthorized {
			t.Errorf("wrong API key status = %d, want 401", rec.Code)
		}

		// Disallowed Host header -> 400
		req = httptest.NewRequest(http.MethodGet, "/api/v1/summary", nil)
		req.Host = "evil.invalid:7171"
		req.RemoteAddr = "203.0.113.10:5555"
		req.Header.Set("X-Api-Key", cfg.APIKey)
		rec = httptest.NewRecorder()
		handler.ServeHTTP(rec, req)
		if rec.Code != http.StatusBadRequest {
			t.Errorf("disallowed host status = %d, want 400; body = %s", rec.Code, rec.Body.String())
		}

		// Valid API key -> 200
		req = httptest.NewRequest(http.MethodGet, "/api/v1/summary", nil)
		req.RemoteAddr = "203.0.113.10:5555"
		req.Header.Set("X-Api-Key", cfg.APIKey)
		rec = httptest.NewRecorder()
		handler.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			t.Errorf("valid API key status = %d, want 200; body = %s", rec.Code, rec.Body.String())
		}

		// HEAD request -> 200 with Cache-Control: no-store
		req = httptest.NewRequest(http.MethodHead, "/api/v1/summary", nil)
		req.RemoteAddr = "203.0.113.10:5555"
		req.Header.Set("X-Api-Key", cfg.APIKey)
		rec = httptest.NewRecorder()
		handler.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			t.Errorf("HEAD status = %d, want 200", rec.Code)
		}
		if got := rec.Header().Get("Cache-Control"); got != "no-store" {
			t.Errorf("HEAD Cache-Control = %q, want %q", got, "no-store")
		}
	})
}
