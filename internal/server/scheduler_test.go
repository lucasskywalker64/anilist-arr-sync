package server

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/lucasskywalker64/anilist-arr-sync/internal/anilist"
	"github.com/lucasskywalker64/anilist-arr-sync/internal/backup"
	"github.com/lucasskywalker64/anilist-arr-sync/internal/config"
	"github.com/lucasskywalker64/anilist-arr-sync/internal/logging"
	"github.com/lucasskywalker64/anilist-arr-sync/internal/orchestrator"
	"github.com/lucasskywalker64/anilist-arr-sync/internal/scheduler"
	"github.com/lucasskywalker64/anilist-arr-sync/internal/servarr"
	"github.com/lucasskywalker64/anilist-arr-sync/internal/storage"
)

type syncTransportFunc func(*http.Request) (*http.Response, error)

func (f syncTransportFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestSyncEndpointsRecognizeOtherTriggers(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		cfg := config.NewDefault()
		cfg.APIKey = "test-key"
		cfg.AniListUsername = "testuser"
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
		db := newTestStorage(t)
		o := orchestrator.New(db, cfg, client, nil, nil)
		srv := NewServer(cfg, "", db, o, nil)
		handler := srv.Handler()
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		go func() { _, _ = o.Sync(ctx, orchestrator.TriggerCLI) }()
		<-entered
		req := httptest.NewRequest(http.MethodPost, "/api/v1/sync/start", nil)
		req.Header.Set("X-Api-Key", cfg.APIKey)
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)
		if rec.Code != http.StatusConflict {
			t.Errorf("manual request during CLI sync: %d, %s", rec.Code, rec.Body.String())
		}
		req = httptest.NewRequest(http.MethodPost, "/api/v1/staged/apply", strings.NewReader(`{"ids":[1,2]}`))
		req.Header.Set("X-Api-Key", cfg.APIKey)
		rec = httptest.NewRecorder()
		handler.ServeHTTP(rec, req)
		if rec.Code != http.StatusConflict {
			t.Errorf("staged apply during CLI sync: %d, %s", rec.Code, rec.Body.String())
		}
		req = httptest.NewRequest(http.MethodPost, "/api/v1/staged/reject", strings.NewReader(`{"ids":[1,2]}`))
		req.Header.Set("X-Api-Key", cfg.APIKey)
		rec = httptest.NewRecorder()
		handler.ServeHTTP(rec, req)
		if rec.Code != http.StatusConflict {
			t.Errorf("staged rejection during CLI sync: %d, %s", rec.Code, rec.Body.String())
		}
		req = httptest.NewRequest(http.MethodGet, "/api/v1/sync/status", nil)
		req.Header.Set("X-Api-Key", cfg.APIKey)
		rec = httptest.NewRecorder()
		handler.ServeHTTP(rec, req)
		var status struct{ Running bool }
		if err := json.Unmarshal(rec.Body.Bytes(), &status); err != nil || !status.Running {
			t.Errorf("sync status must include CLI runs: %s, err=%v", rec.Body.String(), err)
		}
		cancel()
		time.Sleep(time.Second)
		synctest.Wait()
		req = httptest.NewRequest(http.MethodPost, "/api/v1/sync/start", nil)
		req.Header.Set("X-Api-Key", cfg.APIKey)
		rec = httptest.NewRecorder()
		handler.ServeHTTP(rec, req)
		if rec.Code != http.StatusAccepted {
			t.Fatalf("manual start after CLI completion: %d, %s", rec.Code, rec.Body.String())
		}
		if _, err := o.Sync(ctx, orchestrator.TriggerCLI); !errors.Is(err, orchestrator.ErrSyncInProgress) {
			t.Errorf("accepted HTTP start did not reserve sync: %v", err)
		}
		close(release)
		time.Sleep(2 * time.Second)
		synctest.Wait()
		if o.IsSyncing() {
			t.Fatal("completed HTTP sync did not release its reservation")
		}
	})
}

func TestSyncStatusKeepsNewestReportWhenHistoryWriteFails(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		cfg := config.NewDefault()
		cfg.APIKey = "test-key"
		cfg.AniListUsername = "testuser"
		db := newTestStorage(t)
		client := anilist.NewClient("", anilist.WithHTTPClient(&http.Client{Transport: syncTransportFunc(
			func(*http.Request) (*http.Response, error) {
				return &http.Response{StatusCode: http.StatusOK, Header: make(http.Header),
					Body: io.NopCloser(strings.NewReader(`{"data":{"MediaListCollection":{"lists":[],"hasNextChunk":false}}}`))}, nil
			})}))
		o := orchestrator.New(db, cfg, client, nil, nil)
		old, err := o.Sync(t.Context(), orchestrator.TriggerCLI)
		if err != nil {
			t.Fatal(err)
		}
		if err := db.Write(t.Context(), func(ctx context.Context, tx *sql.Tx) error {
			_, err := tx.ExecContext(ctx, `CREATE TRIGGER reject_history BEFORE INSERT ON sync_history
				BEGIN SELECT RAISE(FAIL, 'history unavailable'); END;`)
			return err
		}); err != nil {
			t.Fatal(err)
		}
		cfg.AniListUsername = ""
		o.UpdateConfig(*cfg)
		srv := NewServer(cfg, "", db, o, nil)
		handler := srv.Handler()
		time.Sleep(time.Second)
		req := httptest.NewRequest(http.MethodPost, "/api/v1/sync/start", nil)
		req.Header.Set("X-Api-Key", cfg.APIKey)
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)
		if rec.Code != http.StatusAccepted {
			t.Fatalf("sync start: %d, %s", rec.Code, rec.Body.String())
		}
		synctest.Wait()
		readStatus := func() *orchestrator.SyncReport {
			t.Helper()
			req := httptest.NewRequest(http.MethodGet, "/api/v1/sync/status", nil)
			req.Header.Set("X-Api-Key", cfg.APIKey)
			rec := httptest.NewRecorder()
			handler.ServeHTTP(rec, req)
			var status struct {
				LastReport *orchestrator.SyncReport `json:"lastReport"`
			}
			if err := json.Unmarshal(rec.Body.Bytes(), &status); err != nil || status.LastReport == nil {
				t.Fatalf("sync status: %s, err=%v", rec.Body.String(), err)
			}
			return status.LastReport
		}
		latest := readStatus()
		if latest.Status != orchestrator.SyncStatusFailed || !latest.StartTime.After(old.StartTime) {
			t.Fatalf("old success masked the newer failure: %+v", latest)
		}
		if err := db.Write(t.Context(), func(ctx context.Context, tx *sql.Tx) error {
			_, err := tx.ExecContext(ctx, "DROP TRIGGER reject_history")
			return err
		}); err != nil {
			t.Fatal(err)
		}
		time.Sleep(time.Second)
		cfg.AniListUsername = "testuser"
		o.UpdateConfig(*cfg)
		newest, err := o.Sync(t.Context(), orchestrator.TriggerCLI)
		if err != nil {
			t.Fatal(err)
		}
		if got := readStatus(); got.RunID != newest.RunID || got.Status != orchestrator.SyncStatusSuccess {
			t.Fatalf("newer CLI history was hidden by cached failure: %+v", got)
		}
	})
}

func TestConfigEndpointResetsSchedulerIntervals(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		cfg := config.NewDefault()
		cfg.APIKey = "test-key"
		cfg.SonarrURL, cfg.SonarrAPIKey = "http://sonarr.example", "key"
		db := newTestStorage(t)
		var usernames []string
		client := anilist.NewClient("", anilist.WithHTTPClient(&http.Client{Transport: syncTransportFunc(
			func(r *http.Request) (*http.Response, error) {
				var query struct {
					Variables struct {
						UserName string `json:"userName"`
					} `json:"variables"`
				}
				if err := json.NewDecoder(r.Body).Decode(&query); err != nil {
					return nil, err
				}
				usernames = append(usernames, query.Variables.UserName)
				return &http.Response{StatusCode: http.StatusOK, Header: make(http.Header),
					Body: io.NopCloser(strings.NewReader(`{"data":{"MediaListCollection":{"lists":[],"hasNextChunk":false}}}`))}, nil
			})}))
		o := orchestrator.New(db, cfg, client, nil, nil)
		engine := backup.NewEngine(db, "", t.TempDir())
		scheduled := scheduler.New(*cfg, o, engine, nil)
		scheduled.Start(t.Context())
		defer scheduled.Stop()
		srv := NewServer(cfg, "", db, o, engine)
		srv.SetScheduler(scheduled)
		req := httptest.NewRequest(http.MethodPut, "/api/v1/config", strings.NewReader(
			`{"syncIntervalHours":8,"backupInterval":2,"aniListUsername":"updated-user"}`))
		req.Header.Set("X-Api-Key", cfg.APIKey)
		rec := httptest.NewRecorder()
		srv.Handler().ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("config update: %d, %s", rec.Code, rec.Body.String())
		}
		status := scheduled.Status()
		if !status.Sync.Next.Equal(time.Now().Add(8*time.Hour)) || !status.Backup.Next.Equal(time.Now().Add(48*time.Hour)) {
			t.Fatalf("HTTP update did not reschedule tasks: %+v", status)
		}
		if _, err := o.Sync(t.Context(), orchestrator.TriggerManualWeb); err != nil {
			t.Fatal(err)
		}
		if len(usernames) == 0 {
			t.Fatal("sync made no AniList requests after saving the username")
		}
		for _, username := range usernames {
			if username != "updated-user" {
				t.Errorf("AniList request used stale username %q", username)
			}
		}
		// Rejected settings leave both the config and ticker deadlines untouched.
		req = httptest.NewRequest(http.MethodPut, "/api/v1/config", strings.NewReader(`{"backupInterval":0}`))
		req.Header.Set("X-Api-Key", cfg.APIKey)
		rec = httptest.NewRecorder()
		srv.Handler().ServeHTTP(rec, req)
		if rec.Code != http.StatusBadRequest || scheduled.Status() != status || srv.Config().BackupInterval != 2 {
			t.Fatalf("invalid interval: status=%d, schedule=%+v, backupInterval=%d", rec.Code, scheduled.Status(), srv.Config().BackupInterval)
		}
	})
}

type syncLogBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *syncLogBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *syncLogBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

func TestScheduledSyncsNeverSkippedDuringReviewMaintenance(t *testing.T) {
	for _, tc := range []struct {
		name              string
		seedCancelledWork bool
	}{
		{name: "empty_review_preparations"},
		{name: "maintenance_holds_work_lock", seedCancelledWork: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				var logs syncLogBuffer
				var lvl slog.LevelVar
				lvl.Set(slog.LevelWarn)
				previousLog := slog.Default()
				slog.SetDefault(slog.New(logging.NewTextHandler(&logs, &lvl)))
				defer slog.SetDefault(previousLog)

				db := newTestStorage(t)

				if err := db.Write(t.Context(), func(ctx context.Context, tx *sql.Tx) error {
					_, err := tx.ExecContext(ctx, `INSERT INTO fribb_meta(key, entry_count) VALUES('fribb', 100) ON CONFLICT(key) DO UPDATE SET entry_count=100`)
					return err
				}); err != nil {
					t.Fatal(err)
				}

				cfg := config.NewDefault()
				cfg.APIKey = "test-key"
				cfg.AniListUsername = "testuser"
				cfg.SonarrURL, cfg.SonarrAPIKey = "http://sonarr.example", "key"
				cfg.SyncIntervalHours = 1

				anilistClient := anilist.NewClient("", anilist.WithHTTPClient(&http.Client{Transport: syncTransportFunc(
					func(*http.Request) (*http.Response, error) {
						return &http.Response{
							StatusCode: http.StatusOK,
							Header:     make(http.Header),
							Body:       io.NopCloser(strings.NewReader(`{"data":{"MediaListCollection":{"lists":[],"hasNextChunk":false}}}`)),
						}, nil
					})}))

				var sonarrCleanupHits int
				var sonarrMu sync.Mutex
				sonarrClient, err := servarr.NewSonarrClient(cfg.SonarrURL, cfg.SonarrAPIKey, servarr.WithHTTPClient(&http.Client{Transport: syncTransportFunc(
					func(r *http.Request) (*http.Response, error) {
						if r.URL.Path == "/api/v3/series/10" {
							sonarrMu.Lock()
							sonarrCleanupHits++
							sonarrMu.Unlock()
							// Hold workMu across the 1h scheduled sync boundary (0h59m45s -> 1h00m05s).
							timer := time.NewTimer(20 * time.Second)
							select {
							case <-timer.C:
							case <-r.Context().Done():
								timer.Stop()
								return nil, r.Context().Err()
							}
							return &http.Response{
								StatusCode: http.StatusNotFound,
								Header:     make(http.Header),
								Body:       io.NopCloser(strings.NewReader(`{}`)),
							}, nil
						}
						return &http.Response{
							StatusCode: http.StatusOK,
							Header:     make(http.Header),
							Body:       io.NopCloser(strings.NewReader(`[]`)),
						}, nil
					})}))
				if err != nil {
					t.Fatal(err)
				}

				orch := orchestrator.New(db, cfg, anilistClient, sonarrClient, nil)
				srv := NewServer(cfg, "", db, orch, nil)
				sched := scheduler.New(*cfg, orch, nil, nil)
				sched.SetSyncPreparation(func(ctx context.Context) error {
					var count int
					return db.Read(ctx, func(ctx context.Context, q storage.Querier) error {
						return q.QueryRowContext(ctx, `SELECT entry_count FROM fribb_meta WHERE key='fribb'`).Scan(&count)
					})
				})

				// Match startup ordering: 15s maintenance ticker starts immediately before 1h scheduler ticker.
				srv.maintainReviewPreparations()
				sched.Start(t.Context())
				defer func() {
					sched.Stop()
					_ = srv.Shutdown(context.Background())
				}()

				if tc.seedCancelledWork {
					// Advance just before the 0h59m45s maintenance tick and insert a cancelled preparation
					// so maintenance legitimately holds workMu across the 1h00m00s scheduled sync boundary.
					time.Sleep(59*time.Minute + 40*time.Second)
					synctest.Wait()
					if err := db.Write(t.Context(), func(ctx context.Context, tx *sql.Tx) error {
						if _, err := tx.ExecContext(ctx, `INSERT INTO review_queue(id,anilist_id,media_type,title_romaji,candidates_json,reason,status) VALUES(1,100,'SERIES','Cancelled Anime','[]','UNMAPPED','PENDING')`); err != nil {
							return err
						}
						_, err := tx.ExecContext(ctx, `INSERT INTO review_preparations(review_id,endpoint,tvdb_id,series_id,token,created,cancelled,confirmed) VALUES(1,?,123,10,'tok',1,1,0)`, sonarrClient.BaseURL())
						return err
					}); err != nil {
						t.Fatal(err)
					}
					// Advance the rest of the 24h window plus margin for the final sync to finish.
					time.Sleep(23*time.Hour + 20*time.Second + 10*time.Second)
				} else {
					time.Sleep(24*time.Hour + 10*time.Second)
				}
				synctest.Wait()

				var recorded int
				if err := db.Read(t.Context(), func(ctx context.Context, q storage.Querier) error {
					return q.QueryRowContext(ctx, `SELECT COUNT(*) FROM sync_history WHERE trigger_type = 'SCHEDULED'`).Scan(&recorded)
				}); err != nil {
					t.Fatal(err)
				}
				if recorded != 24 {
					t.Fatalf("expected 24/24 scheduled syncs recorded, got %d; logs:\n%s", recorded, logs.String())
				}
				if skipped := strings.Count(logs.String(), "skipping sync tick"); skipped != 0 {
					t.Fatalf("expected 0 skipped sync ticks, got %d; logs:\n%s", skipped, logs.String())
				}
				if tc.seedCancelledWork {
					sonarrMu.Lock()
					hits := sonarrCleanupHits
					sonarrMu.Unlock()
					if hits == 0 {
						t.Fatal("expected maintenance to execute Sonarr cleanup while holding workMu")
					}
					var remaining int
					if err := db.Read(t.Context(), func(ctx context.Context, q storage.Querier) error {
						return q.QueryRowContext(ctx, `SELECT COUNT(*) FROM review_preparations`).Scan(&remaining)
					}); err != nil {
						t.Fatal(err)
					}
					if remaining != 0 {
						t.Fatalf("expected cancelled review preparation to be cleaned up, %d remaining", remaining)
					}
				}
			})
		})
	}
}
