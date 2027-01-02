package scheduler

import (
	"context"
	"io"
	"net/http"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/lucasskywalker64/anilist-arr-sync/internal/anilist"
	"github.com/lucasskywalker64/anilist-arr-sync/internal/config"
	"github.com/lucasskywalker64/anilist-arr-sync/internal/diagnostics"
	"github.com/lucasskywalker64/anilist-arr-sync/internal/orchestrator"
	"github.com/lucasskywalker64/anilist-arr-sync/internal/storage"
)

type diagRoundTripFunc func(*http.Request) (*http.Response, error)

func (f diagRoundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestSchedulerDiagnosticsOverlapSkipsAndTaskMetrics(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		db, err := storage.Open(":memory:")
		if err != nil {
			t.Fatalf("open db: %v", err)
		}
		defer func() { _ = db.Close() }()

		store, err := diagnostics.OpenStore(filepath.Join(t.TempDir(), "logs.db"), diagnostics.StoreConfig{})
		if err != nil {
			t.Fatalf("open diag store: %v", err)
		}
		defer func() { _ = store.Close() }()
		rec := diagnostics.NewRecorder(store, diagnostics.WithRollupInterval(0))
		rec.SetBuildIdentity("sched-inst", "v1.2.0", "abc")
		defer func() { _ = rec.Close(context.Background()) }()

		block := make(chan struct{})
		httpClient := &http.Client{
			Transport: diagRoundTripFunc(func(r *http.Request) (*http.Response, error) {
				select {
				case <-block:
				case <-r.Context().Done():
					return nil, r.Context().Err()
				}
				return &http.Response{
					StatusCode: http.StatusOK,
					Header:     http.Header{"Content-Type": []string{"application/json"}},
					Body:       io.NopCloser(strings.NewReader(`{"data":{"MediaListCollection":{"hasNextChunk":false,"lists":[]}}}`)),
				}, nil
			}),
		}

		cfg := config.NewDefault()
		cfg.AniListUsername = "tester"
		cfg.SonarrURL = "http://sonarr.example"
		cfg.SonarrAPIKey = "key"
		cfg.SyncIntervalHours = 1

		orch := orchestrator.New(db, cfg, anilist.NewClient("", anilist.WithHTTPClient(httpClient)), nil, nil)
		orch.SetDiagnostics(rec)
		s := New(*cfg, orch, nil, nil)
		s.SetDiagnostics(rec)

		prepStarted := make(chan struct{})
		prepRelease := make(chan struct{})
		var prepCalls atomic.Int32
		s.SetSyncPreparation(func(ctx context.Context) error {
			// Call 1 runs while manual sync holds orchestrator -> passes immediately and hits ErrSyncInProgress.
			// Call 2 blocks across tick 3 to trigger running-task overlap skip.
			if prepCalls.Add(1) == 2 {
				close(prepStarted)
				select {
				case <-prepRelease:
				case <-ctx.Done():
					return ctx.Err()
				}
			}
			return nil
		})

		// 1. Hold orchestrator busy with a manual sync -> scheduled tick hits ErrSyncInProgress overlap skip.
		manualRes, err := orch.StartSync(t.Context(), orchestrator.TriggerManualWeb)
		if err != nil {
			t.Fatalf("start manual sync: %v", err)
		}
		s.Start(t.Context())
		defer s.Stop()

		time.Sleep(time.Hour)
		synctest.Wait()

		// Release manual sync so tick 2 can start and block inside prepareSync across tick 3.
		close(block)
		<-manualRes

		time.Sleep(time.Hour)
		<-prepStarted
		// Tick 3 fires while tick 2 is still t.running -> running-task overlap skip.
		time.Sleep(time.Hour)
		synctest.Wait()

		close(prepRelease)
		synctest.Wait()

		_ = rec.Flush(context.Background())

		snap := rec.Snapshot(context.Background())
		syncMetrics := snap.Subsystems.Scheduler["sync"]
		if syncMetrics.OverlapSkips < 2 {
			t.Fatalf("expected >= 2 overlap skips (orchestrator-busy + running-task), got %+v", syncMetrics)
		}
		if syncMetrics.Runs < 1 {
			t.Fatalf("expected >= 1 completed sync run, got %+v", syncMetrics)
		}

		ops, err := rec.ListOperations(context.Background(), diagnostics.OperationsQuery{Outcome: diagnostics.OutcomeSkipped, Limit: 10})
		if err != nil || len(ops.Items) < 2 {
			t.Fatalf("expected >= 2 skipped scheduled sync Operations, got %+v err=%v", ops, err)
		}
	})
}

func TestSchedulerDiagnosticsDelayedTickRecordsNonZeroDrift(t *testing.T) {
	db, err := storage.Open(":memory:")
	if err != nil {
		t.Fatalf("open db: %v", err)
	}
	defer func() { _ = db.Close() }()

	store, err := diagnostics.OpenStore(filepath.Join(t.TempDir(), "logs.db"), diagnostics.StoreConfig{})
	if err != nil {
		t.Fatalf("open diag store: %v", err)
	}
	defer func() { _ = store.Close() }()
	rec := diagnostics.NewRecorder(store, diagnostics.WithRollupInterval(0))
	defer func() { _ = rec.Close(context.Background()) }()

	httpClient := &http.Client{
		Transport: diagRoundTripFunc(func(_ *http.Request) (*http.Response, error) {
			return &http.Response{
				StatusCode: http.StatusOK,
				Header:     http.Header{"Content-Type": []string{"application/json"}},
				Body:       io.NopCloser(strings.NewReader(`{"data":{"MediaListCollection":{"hasNextChunk":false,"lists":[]}}}`)),
			}, nil
		}),
	}

	cfg := config.NewDefault()
	cfg.AniListUsername = "tester"
	cfg.SonarrURL = "http://sonarr.example"
	cfg.SonarrAPIKey = "key"
	cfg.SyncIntervalHours = 1

	orch := orchestrator.New(db, cfg, anilist.NewClient("", anilist.WithHTTPClient(httpClient)), nil, nil)
	orch.SetDiagnostics(rec)
	s := New(*cfg, orch, nil, nil)
	s.SetDiagnostics(rec)
	s.Start(t.Context())
	defer s.Stop()

	// Schedule the first sync tick 15ms out while holding s.mu for 75ms so tick handling is delayed by ~60ms.
	// Setting initial=true ensures loop() resets the ticker back to t.interval (1h) on tick 1 so no 15ms follow-ups fire.
	s.mu.Lock()
	s.tasks[0].initial = true
	s.tasks[0].status.Next = time.Now().Add(15 * time.Millisecond)
	s.tasks[0].ticker.Reset(15 * time.Millisecond)
	time.Sleep(75 * time.Millisecond)
	s.mu.Unlock()

	deadline := time.Now().Add(2 * time.Second)
	var syncMetrics diagnostics.SchedulerTaskMetrics
	for time.Now().Before(deadline) {
		syncMetrics = rec.Snapshot(context.Background()).Subsystems.Scheduler["sync"]
		if syncMetrics.Runs >= 1 {
			break
		}
		time.Sleep(5 * time.Millisecond)
	}
	if syncMetrics.Runs < 1 {
		t.Fatalf("expected >= 1 completed sync run, got %+v", syncMetrics)
	}
	if syncMetrics.OverlapSkips != 0 {
		t.Fatalf("expected 0 overlap skips after resetting ticker to full interval, got %+v", syncMetrics)
	}
	if syncMetrics.LastDriftMs < 35 {
		t.Fatalf("expected delayed tick handling to record LastDriftMs >= 35, got %+v", syncMetrics)
	}
}
