package orchestrator_test

import (
	"context"
	"database/sql"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/lucasskywalker64/anilist-arr-sync/internal/anilist"
	"github.com/lucasskywalker64/anilist-arr-sync/internal/config"
	"github.com/lucasskywalker64/anilist-arr-sync/internal/orchestrator"
	"github.com/lucasskywalker64/anilist-arr-sync/internal/servarr"
)

type concurrencyTransportFunc func(*http.Request) (*http.Response, error)

func (f concurrencyTransportFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestSyncRejectsConcurrentTriggers(t *testing.T) {
	for _, active := range []orchestrator.TriggerType{
		orchestrator.TriggerScheduled, orchestrator.TriggerManualWeb, orchestrator.TriggerCLI,
	} {
		t.Run(string(active), func(t *testing.T) {
			entered := make(chan struct{})
			release := make(chan struct{})
			var once sync.Once
			remote := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				once.Do(func() { close(entered) })
				<-release
				_, _ = w.Write([]byte(`{"data":{"MediaListCollection":{"lists":[],"hasNextChunk":false}}}`))
			}))
			defer remote.Close()
			defer close(release)
			cfg := config.NewDefault()
			cfg.AniListUsername = "testuser"
			o := orchestrator.New(setupTestDB(t), cfg, anilist.NewClient(remote.URL), nil, nil)
			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()
			done := make(chan error, 1)
			go func() { _, err := o.Sync(ctx, active); done <- err }()
			select {
			case <-entered:
			case err := <-done:
				t.Fatalf("sync ended before reaching AniList: %v", err)
			case <-ctx.Done():
				t.Fatal("sync never reached AniList")
			}
			for _, trigger := range []orchestrator.TriggerType{
				orchestrator.TriggerScheduled, orchestrator.TriggerManualWeb, orchestrator.TriggerCLI,
			} {
				cancelled, stop := context.WithCancel(ctx)
				stop()
				if report, err := o.Sync(cancelled, trigger); !errors.Is(err, orchestrator.ErrSyncInProgress) || report != nil {
					t.Errorf("concurrent %s: report=%v err=%v", trigger, report, err)
				}
			}
			live, stop := context.WithTimeout(ctx, time.Second)
			if report, err := o.Sync(live, orchestrator.TriggerCLI); !errors.Is(err, orchestrator.ErrSyncInProgress) || report != nil || live.Err() != nil {
				t.Errorf("live CLI contender: report=%v err=%v context=%v", report, err, live.Err())
			}
			stop()
			cancel()
			<-done
			cancelled, stop := context.WithCancel(t.Context())
			stop()
			if _, err := o.Sync(cancelled, active); errors.Is(err, orchestrator.ErrSyncInProgress) {
				t.Fatal("cancelled run did not release the sync guard")
			}
		})
	}
}

func TestApplyBatchReservesSyncUntilAllActionsFinish(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	db := setupTestDB(t)
	if err := db.Write(ctx, func(ctx context.Context, tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `
			INSERT INTO staged_sync_actions (id, action_type, media_type, title, target_service, payload_json, status)
			VALUES (1, 'ADD_MOVIE', 'MOVIE', 'First', 'RADARR', '{"tmdbId":11}', 'PENDING'),
			       (2, 'ADD_MOVIE', 'MOVIE', 'Second', 'RADARR', '{"tmdbId":22}', 'PENDING');
		`)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	entered, release := make(chan struct{}, 1), make(chan struct{}, 1)
	remote := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		entered <- struct{}{}
		select {
		case <-release:
			_, _ = w.Write([]byte(`{"id":1}`))
		case <-r.Context().Done():
		}
	}))
	t.Cleanup(remote.Close)
	radarr, err := servarr.NewRadarrClient(remote.URL, "key")
	if err != nil {
		t.Fatal(err)
	}
	cfg := config.NewDefault()
	cfg.TagName = ""
	o := orchestrator.New(db, cfg, nil, nil, radarr)
	type applyResult struct {
		ids []int
		err error
	}
	done := make(chan applyResult, 1)
	go func() {
		applied, err := o.ApplyStagedActions(ctx, []int{1, 2})
		done <- applyResult{ids: applied, err: err}
	}()
	for i := range 2 {
		select {
		case <-entered:
		case result := <-done:
			t.Fatalf("apply ended before action %d: %+v", i+1, result)
		case <-ctx.Done():
			t.Fatalf("apply never reached action %d", i+1)
		}
		if o.IsSyncing() {
			t.Error("staged apply was reported as a sync")
		}
		cancelled, stop := context.WithCancel(ctx)
		stop()
		if _, err := o.StartSync(cancelled, orchestrator.TriggerScheduled); !errors.Is(err, orchestrator.ErrSyncInProgress) {
			t.Errorf("scheduled sync during action %d: %v", i+1, err)
		}
		if ids, err := o.ApplyStagedActions(cancelled, []int{1, 2}); !errors.Is(err, orchestrator.ErrSyncInProgress) || len(ids) != 0 {
			t.Errorf("concurrent batch during action %d: applied=%v err=%v", i+1, ids, err)
		}
		if ids, err := o.RejectStagedActions(ctx, []int{2, 1}); !errors.Is(err, orchestrator.ErrSyncInProgress) || len(ids) != 0 {
			t.Errorf("rejection during action %d: rejected=%v err=%v", i+1, ids, err)
		}
		if err := o.RejectStagedAction(ctx, i+1); !errors.Is(err, orchestrator.ErrSyncInProgress) {
			t.Errorf("single rejection during action %d: %v", i+1, err)
		}
		release <- struct{}{}
	}
	if result := <-done; result.err != nil || !slices.Equal(result.ids, []int{1, 2}) {
		t.Fatalf("expected both IDs applied in order: %+v", result)
	}
}

func TestMaintainReviewPreparationsSkipsLockAndWriteWhenIdle(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	db := setupTestDB(t)

	// Hold workMu via an in-flight sync so any workMu acquisition returns ErrSyncInProgress.
	syncEntered, releaseSync := make(chan struct{}), make(chan struct{})
	var enterOnce, releaseSyncOnce sync.Once
	stopSync := func() { releaseSyncOnce.Do(func() { close(releaseSync) }) }
	defer stopSync()
	remote := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		enterOnce.Do(func() { close(syncEntered) })
		select {
		case <-releaseSync:
			_, _ = w.Write([]byte(`{"data":{"MediaListCollection":{"lists":[],"hasNextChunk":false}}}`))
		case <-r.Context().Done():
		}
	}))
	t.Cleanup(remote.Close)

	cfg := config.NewDefault()
	cfg.AniListUsername = "testuser"
	o := orchestrator.New(db, cfg, anilist.NewClient(remote.URL), nil, nil)
	syncDone := make(chan error, 1)
	go func() {
		_, err := o.Sync(ctx, orchestrator.TriggerCLI)
		syncDone <- err
	}()
	select {
	case <-syncEntered:
	case err := <-syncDone:
		t.Fatalf("sync ended before reaching AniList: %v", err)
	case <-ctx.Done():
		t.Fatal("sync never reached AniList")
	}

	assertIdleWithoutWrite := func(label string) {
		t.Helper()
		held, release := make(chan struct{}), make(chan struct{})
		done := make(chan error, 1)
		go func() {
			done <- db.Write(ctx, func(ctx context.Context, _ *sql.Tx) error {
				close(held)
				select {
				case <-release:
				case <-ctx.Done():
				}
				return nil
			})
		}()
		select {
		case <-held:
		case err := <-done:
			t.Fatalf("%s: writer hold failed before acquiring lock: %v", label, err)
		case <-ctx.Done():
			t.Fatalf("%s: timed out waiting for writer hold: %v", label, ctx.Err())
		}
		defer func() {
			close(release)
			if err := <-done; err != nil {
				t.Errorf("%s: writer hold failed: %v", label, err)
			}
		}()
		if err := o.MaintainReviewPreparations(ctx); err != nil {
			t.Fatalf("%s: expected nil, got %v", label, err)
		}
	}

	// Empty review_preparations: returns nil without acquiring workMu or opening a write tx.
	assertIdleWithoutWrite("empty review_preparations")

	// Insert an active, non-expired preparation row.
	if err := db.Write(ctx, func(ctx context.Context, tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, `INSERT INTO review_queue(id,anilist_id,media_type,title_romaji,candidates_json,reason,status) VALUES(1,100,'SERIES','Active Anime','[]','UNMAPPED','PENDING')`); err != nil {
			return err
		}
		_, err := tx.ExecContext(ctx, `INSERT INTO review_preparations(review_id,endpoint,tvdb_id,series_id,token,created,cancelled,confirmed) VALUES(1,'http://sonarr.example',123,10,'tok',0,0,0)`)
		return err
	}); err != nil {
		t.Fatal(err)
	}

	// Active uncancelled, unconfirmed, non-expired row: still returns nil without acquiring workMu or writing.
	assertIdleWithoutWrite("active non-expired review_preparations")

	// Cancelled row: needs cleanup, so maintenance attempts to acquire workMu and sees ErrSyncInProgress.
	if err := db.Write(ctx, func(ctx context.Context, tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `UPDATE review_preparations SET cancelled=1 WHERE review_id=1`)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	if err := o.MaintainReviewPreparations(ctx); !errors.Is(err, orchestrator.ErrSyncInProgress) {
		t.Fatalf("cancelled review_preparations during sync: expected ErrSyncInProgress, got %v", err)
	}

	// Release sync so it finishes cleanly.
	stopSync()
	if err := <-syncDone; err != nil {
		t.Fatal(err)
	}

	// With workMu free and no pending rows, maintenance still must not open a write transaction.
	if err := db.Write(ctx, func(ctx context.Context, tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `DELETE FROM review_preparations`)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	assertIdleWithoutWrite("empty review_preparations with writer held")
}

func TestScheduledSyncWaitsForMaintenanceAndHonorsCancellation(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
		defer cancel()
		db := setupTestDB(t)

		maintEntered, releaseMaint := make(chan struct{}), make(chan struct{})
		var enterMaintOnce, releaseMaintOnce sync.Once
		stopMaint := func() { releaseMaintOnce.Do(func() { close(releaseMaint) }) }
		defer stopMaint()

		sonarrClient, err := servarr.NewSonarrClient("http://sonarr.example", "key", servarr.WithHTTPClient(&http.Client{
			Transport: concurrencyTransportFunc(func(r *http.Request) (*http.Response, error) {
				if r.URL.Path == "/api/v3/series/10" {
					enterMaintOnce.Do(func() { close(maintEntered) })
					select {
					case <-releaseMaint:
						return &http.Response{
							StatusCode: http.StatusNotFound,
							Header:     make(http.Header),
							Body:       io.NopCloser(strings.NewReader(`{}`)),
						}, nil
					case <-r.Context().Done():
						return nil, r.Context().Err()
					}
				}
				return &http.Response{
					StatusCode: http.StatusOK,
					Header:     make(http.Header),
					Body:       io.NopCloser(strings.NewReader(`[]`)),
				}, nil
			}),
		}))
		if err != nil {
			t.Fatal(err)
		}

		anilistClient := anilist.NewClient("", anilist.WithHTTPClient(&http.Client{
			Transport: concurrencyTransportFunc(func(*http.Request) (*http.Response, error) {
				return &http.Response{
					StatusCode: http.StatusOK,
					Header:     make(http.Header),
					Body:       io.NopCloser(strings.NewReader(`{"data":{"MediaListCollection":{"lists":[],"hasNextChunk":false}}}`)),
				}, nil
			}),
		}))

		if err := db.Write(ctx, func(ctx context.Context, tx *sql.Tx) error {
			if _, err := tx.ExecContext(ctx, `INSERT INTO review_queue(id,anilist_id,media_type,title_romaji,candidates_json,reason,status) VALUES(1,100,'SERIES','Cancelled Anime','[]','UNMAPPED','PENDING')`); err != nil {
				return err
			}
			_, err := tx.ExecContext(ctx, `INSERT INTO review_preparations(review_id,endpoint,tvdb_id,series_id,token,created,cancelled,confirmed) VALUES(1,?,123,10,'tok',1,1,0)`, sonarrClient.BaseURL())
			return err
		}); err != nil {
			t.Fatal(err)
		}

		cfg := config.NewDefault()
		cfg.AniListUsername = "testuser"
		cfg.SonarrURL, cfg.SonarrAPIKey = "http://sonarr.example", "key"
		o := orchestrator.New(db, cfg, anilistClient, sonarrClient, nil)

		maintDone := make(chan error, 1)
		go func() { maintDone <- o.MaintainReviewPreparations(ctx) }()
		select {
		case <-maintEntered:
		case err := <-maintDone:
			t.Fatalf("maintenance ended before reaching Sonarr: %v", err)
		case <-ctx.Done():
			t.Fatal("maintenance never reached Sonarr")
		}

		// Pre-cancelled scheduled sync returns context.Canceled immediately without blocking.
		cancelled, stopCancelled := context.WithCancel(ctx)
		stopCancelled()
		if _, err := o.StartSync(cancelled, orchestrator.TriggerScheduled); !errors.Is(err, context.Canceled) {
			t.Fatalf("pre-cancelled scheduled sync during maintenance: expected context.Canceled, got %v", err)
		}

		// Live scheduled sync blocked in acquireSync unblocks with context.Canceled when cancelled mid-wait.
		waitCtx, cancelWait := context.WithCancel(ctx)
		defer cancelWait()
		waitErr := make(chan error, 1)
		go func() {
			_, err := o.StartSync(waitCtx, orchestrator.TriggerScheduled)
			waitErr <- err
		}()
		synctest.Wait()
		select {
		case err := <-waitErr:
			t.Fatalf("waiting scheduled sync returned before cancellation: %v", err)
		default:
		}
		cancelWait()
		synctest.Wait()
		select {
		case err := <-waitErr:
			if !errors.Is(err, context.Canceled) {
				t.Fatalf("cancelled live scheduled sync during maintenance: expected context.Canceled, got %v", err)
			}
		default:
			t.Fatal("waiting scheduled sync did not unblock after cancellation")
		}

		// Manual web sync does not block waiting on maintenance.
		if _, err := o.StartSync(ctx, orchestrator.TriggerManualWeb); !errors.Is(err, orchestrator.ErrSyncInProgress) {
			t.Fatalf("manual web sync during maintenance: expected ErrSyncInProgress, got %v", err)
		}

		// Live scheduled sync waits until maintenance finishes, then runs and completes.
		type startOutcome struct {
			res <-chan orchestrator.SyncResult
			err error
		}
		started := make(chan startOutcome, 1)
		go func() {
			res, err := o.StartSync(ctx, orchestrator.TriggerScheduled)
			started <- startOutcome{res: res, err: err}
		}()
		synctest.Wait()
		select {
		case out := <-started:
			t.Fatalf("scheduled sync returned before maintenance finished: err=%v", out.err)
		default:
		}

		stopMaint()
		if err := <-maintDone; err != nil {
			t.Fatalf("maintenance failed: %v", err)
		}

		out := <-started
		if out.err != nil {
			t.Fatalf("scheduled sync failed after maintenance released: %v", out.err)
		}
		res := <-out.res
		if res.Err != nil || res.Report == nil || res.Report.Status != orchestrator.SyncStatusSuccess {
			t.Fatalf("scheduled sync result: report=%+v err=%v", res.Report, res.Err)
		}

		// A pre-cancelled scheduled sync when idle must not claim work or start a doomed run.
		if _, err := o.StartSync(cancelled, orchestrator.TriggerScheduled); !errors.Is(err, context.Canceled) {
			t.Fatalf("pre-cancelled scheduled sync when idle: expected context.Canceled, got %v", err)
		}
	})
}
