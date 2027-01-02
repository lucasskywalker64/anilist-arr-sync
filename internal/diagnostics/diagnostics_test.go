package diagnostics

import (
	"context"
	"errors"
	"path/filepath"
	"sync"
	"testing"
	"time"
)

func TestReservoirPercentilesAndReset(t *testing.T) {
	var r Reservoir
	for i := int64(1); i <= 100; i++ {
		r.Add(i)
	}
	s := r.Summary()
	if s.Count != 100 || s.P50 != 50 || s.P95 != 95 || s.Max != 100 {
		t.Fatalf("unexpected reservoir summary: %+v", s)
	}
	// Overflow beyond reservoirCap keeps exact count and max.
	for i := int64(101); i <= 300; i++ {
		r.Add(i)
	}
	s2 := r.SnapshotAndReset()
	if s2.Count != 300 || s2.Max != 300 {
		t.Fatalf("unexpected overflow summary: %+v", s2)
	}
	if after := r.Summary(); after.Count != 0 || after.Max != 0 {
		t.Fatalf("expected reset reservoir to be empty, got %+v", after)
	}
}

func TestOperationLifecycleFailureCapAndPagination(t *testing.T) {
	store, err := OpenStore(filepath.Join(t.TempDir(), "logs.db"), StoreConfig{})
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	defer func() { _ = store.Close() }()

	rec := NewRecorder(store, WithRollupInterval(0))
	rec.SetBuildIdentity("inst-1", "v1.2.0", "abc1234")
	defer func() { _ = rec.Close(context.Background()) }()

	// Create 3 operations to test filtering and cursor pagination.
	var opIDs []string
	for i := range 3 {
		ctx := WithRequestID(context.Background(), NewID())
		opCtx, op := rec.StartOperation(ctx, OperationStartParams{
			Kind:      OperationKindSync,
			Trigger:   "MANUAL_WEB",
			DryRun:    i == 1,
			RequestID: RequestIDFromContext(ctx),
		})
		op.SetItemsScanned(5)
		op.RecordPhase("prepare_mappings", OutcomeSuccess, ReasonMappingReused, 12*time.Millisecond, map[string]int64{"cachedEntries": 100})
		op.RecordDependencyCall(DependencyCall{
			Target:            "anilist",
			Operation:         "anilist.fetch_watchlist",
			StatusCode:        200,
			BytesRead:         4096,
			NetworkDurationMs: 20,
			DecodeDurationMs:  3,
			TotalDurationMs:   23,
		})
		if i == 0 {
			// Exceed failure detail cap (12) -> expect 12 recorded, 3 omitted.
			for range 15 {
				op.RecordFailure("process_items", "sonarr", "sonarr.add_series", ReasonUpstreamHTTP5xx, 500)
			}
			op.RecordHistoryPersistence(HistoryPersistenceCommitted, 42, 4*time.Millisecond)
			op.Finish(OutcomePartial, "")
		} else {
			op.RecordHistoryPersistence(HistoryPersistenceCommitted, int64(42+i), 2*time.Millisecond)
			op.Finish(OutcomeSuccess, "")
		}
		if OperationIDFromContext(opCtx) != op.ID() {
			t.Fatalf("context operationId mismatch")
		}
		opIDs = append(opIDs, op.ID())
	}

	if err := rec.Flush(context.Background()); err != nil {
		t.Fatalf("flush: %v", err)
	}

	detail, err := rec.GetOperation(context.Background(), opIDs[0])
	if err != nil {
		t.Fatalf("get operation: %v", err)
	}
	if detail.State != OperationStateFinished || detail.Outcome != OutcomePartial || detail.Coverage != CoverageComplete {
		t.Fatalf("unexpected detail state/outcome/coverage: %+v", detail.OperationSummary)
	}
	if detail.OmittedDetails != 3 {
		t.Fatalf("expected 3 omitted details, got %d", detail.OmittedDetails)
	}
	if detail.SyncRunID == nil || *detail.SyncRunID != 42 {
		t.Fatalf("expected syncRunId 42, got %v", detail.SyncRunID)
	}
	if detail.InstanceID != "inst-1" || detail.Version != "v1.2.0" || detail.Commit != "abc1234" {
		t.Fatalf("unexpected build identity: %+v", detail.OperationSummary)
	}
	// Verify events are strictly ordered 1..N.
	for i, ev := range detail.Events {
		if ev.Sequence != int64(i+1) {
			t.Fatalf("event %d has sequence %d, expected %d", i, ev.Sequence, i+1)
		}
	}

	// Lookup by exact syncRunId.
	runID := int64(42)
	byRun, err := rec.ListOperations(context.Background(), OperationsQuery{SyncRunID: &runID})
	if err != nil || len(byRun.Items) != 1 || byRun.Items[0].OperationID != opIDs[0] {
		t.Fatalf("lookup by syncRunId failed: items=%+v err=%v", byRun.Items, err)
	}

	// Lookup by exact requestId.
	byReq, err := rec.ListOperations(context.Background(), OperationsQuery{RequestID: detail.RequestID})
	if err != nil || len(byReq.Items) != 1 || byReq.Items[0].OperationID != opIDs[0] {
		t.Fatalf("lookup by requestId failed: items=%+v err=%v", byReq.Items, err)
	}

	// Cursor pagination with limit=2.
	page1, err := rec.ListOperations(context.Background(), OperationsQuery{Limit: 2})
	if err != nil || len(page1.Items) != 2 || !page1.HasMore || page1.NextCursor == "" {
		t.Fatalf("page1 unexpected: %+v err=%v", page1, err)
	}
	page2, err := rec.ListOperations(context.Background(), OperationsQuery{Limit: 2, Cursor: page1.NextCursor})
	if err != nil || len(page2.Items) != 1 || page2.HasMore {
		t.Fatalf("page2 unexpected: %+v err=%v", page2, err)
	}
	if page2.Items[0].OperationID != opIDs[0] {
		t.Fatalf("expected oldest op %s on page2, got %s", opIDs[0], page2.Items[0].OperationID)
	}
}

func TestRestartMidRunExposesIncompleteCoverageAndPreservesRollups(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "logs.db")

	// Boot 1: start an operation and leave it unfinished (simulating crash/restart mid-run),
	// record live metrics, and perform graceful-shutdown rollup flush.
	store1, err := OpenStore(dbPath, StoreConfig{})
	if err != nil {
		t.Fatalf("open store1: %v", err)
	}
	rec1 := NewRecorder(store1, WithRollupInterval(0))
	rec1.SetBuildIdentity("boot-1", "v1.2.0", "commit-1")

	_, op := rec1.StartOperation(context.Background(), OperationStartParams{
		Kind:    OperationKindSync,
		Trigger: "SCHEDULED",
	})
	op.RecordPhase("prepare_mappings", OutcomeSuccess, ReasonMappingReused, 5*time.Millisecond, nil)
	rec1.RecordHTTPRequest("GET /api/v1/sync/status", 200, 3*time.Millisecond, 128)
	rec1.RecordAuth(AuthMethodAPIKey)
	rec1.RecordDBWrite(context.Background(), 2*time.Millisecond, 0, false)
	rec1.RecordSchedulerTask("sync", 50*time.Millisecond, 10*time.Millisecond, false, false)

	if err := rec1.Close(context.Background()); err != nil {
		t.Fatalf("close rec1: %v", err)
	}
	_ = store1.Close()

	// Boot 2: open same logs.db with a new instanceId.
	store2, err := OpenStore(dbPath, StoreConfig{})
	if err != nil {
		t.Fatalf("open store2: %v", err)
	}
	defer func() { _ = store2.Close() }()
	rec2 := NewRecorder(store2, WithRollupInterval(0))
	rec2.SetBuildIdentity("boot-2", "v1.2.0", "commit-2")
	defer func() { _ = rec2.Close(context.Background()) }()

	// Unfinished op from boot-1 must be incomplete with unknown outcome (never invented).
	detail, err := rec2.GetOperation(context.Background(), op.ID())
	if err != nil {
		t.Fatalf("get op after restart: %v", err)
	}
	if detail.State != OperationStateIncomplete || detail.Outcome != OutcomeUnknown || detail.Coverage != CoverageIncomplete {
		t.Fatalf("expected incomplete/unknown/incomplete after restart, got state=%s outcome=%s coverage=%s",
			detail.State, detail.Outcome, detail.Coverage)
	}

	// Shutdown rollup bucket from boot-1 must be persisted and readable via ListHistory.
	hist, err := rec2.ListHistory(context.Background(), HistoryQuery{Limit: 10})
	if err != nil {
		t.Fatalf("list history: %v", err)
	}
	if len(hist.Items) != 1 {
		t.Fatalf("expected 1 persisted shutdown rollup bucket, got %d", len(hist.Items))
	}
	b := hist.Items[0]
	if !b.Partial || b.InstanceID != "boot-1" || b.HTTP.TotalRequests != 1 || b.HTTP.AuthCounts.APIKey != 1 || b.Storage.WriteCount != 1 {
		t.Fatalf("unexpected persisted rollup bucket: %+v", b)
	}
}

func TestRetentionWindowAndHardSafetyCaps(t *testing.T) {
	var clockMu sync.Mutex
	now := time.Date(2027, 1, 15, 12, 0, 0, 0, time.UTC)
	clock := func() time.Time {
		clockMu.Lock()
		defer clockMu.Unlock()
		return now
	}
	setNow := func(ts time.Time) {
		clockMu.Lock()
		now = ts
		clockMu.Unlock()
	}

	store, err := OpenStore(filepath.Join(t.TempDir(), "logs.db"), StoreConfig{
		RetentionWindow: 30 * 24 * time.Hour,
		MaxOperations:   3,
		MaxEvents:       20,
		MaxRollups:      4,
		NowFunc:         clock,
	})
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	defer func() { _ = store.Close() }()

	rec := NewRecorder(store, WithRollupInterval(0), WithNowFunc(clock))
	rec.SetBuildIdentity("inst-cap", "v1.2.0", "abc")
	defer func() { _ = rec.Close(context.Background()) }()

	// Insert 1 expired op (31 days old) and 5 recent ops (exceeding MaxOperations=3).
	baseTime := time.Date(2027, 1, 15, 12, 0, 0, 0, time.UTC)
	setNow(baseTime.Add(-31 * 24 * time.Hour))
	_, oldOp := rec.StartOperation(context.Background(), OperationStartParams{Kind: OperationKindSync, Trigger: "CLI"})
	oldOp.Finish(OutcomeSuccess, "")
	_ = rec.Flush(context.Background())
	_ = rec.FlushRollup(context.Background(), false)

	for i := range 5 {
		setNow(baseTime.Add(time.Duration(i+1) * time.Minute))
		_, op := rec.StartOperation(context.Background(), OperationStartParams{Kind: OperationKindSync, Trigger: "CLI"})
		op.Finish(OutcomeSuccess, "")
		_ = rec.Flush(context.Background())
		_ = rec.FlushRollup(context.Background(), false)
	}

	ops, err := rec.ListOperations(context.Background(), OperationsQuery{Limit: 20})
	if err != nil {
		t.Fatalf("list ops: %v", err)
	}
	if len(ops.Items) != 3 {
		t.Fatalf("expected MaxOperations=3 retained, got %d", len(ops.Items))
	}
	for _, item := range ops.Items {
		if item.OperationID == oldOp.ID() {
			t.Fatalf("expired operation %s should have been pruned", oldOp.ID())
		}
	}

	hist, err := rec.ListHistory(context.Background(), HistoryQuery{Limit: 20})
	if err != nil {
		t.Fatalf("list history: %v", err)
	}
	if len(hist.Items) != 4 {
		t.Fatalf("expected MaxRollups=4 retained, got %d", len(hist.Items))
	}
}

func TestClearDropsPersistedDataAndKeepsLiveSnapshotCounters(t *testing.T) {
	store, err := OpenStore(filepath.Join(t.TempDir(), "logs.db"), StoreConfig{})
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	defer func() { _ = store.Close() }()

	rec := NewRecorder(store, WithRollupInterval(0))
	rec.SetBuildIdentity("inst-clear", "v1.2.0", "abc")
	defer func() { _ = rec.Close(context.Background()) }()

	rec.RecordHTTPRequest("GET /api/v1/health", 200, 1*time.Millisecond, 64)
	_, op := rec.StartOperation(context.Background(), OperationStartParams{Kind: OperationKindSync, Trigger: "CLI"})
	op.Finish(OutcomeSuccess, "")
	if err := rec.FlushRollup(context.Background(), false); err != nil {
		t.Fatalf("flush rollup: %v", err)
	}
	if err := rec.Flush(context.Background()); err != nil {
		t.Fatalf("flush: %v", err)
	}

	if err := rec.Clear(context.Background()); err != nil {
		t.Fatalf("clear: %v", err)
	}

	ops, err := rec.ListOperations(context.Background(), OperationsQuery{})
	if err != nil || len(ops.Items) != 0 {
		t.Fatalf("expected 0 operations after clear, got %d err=%v", len(ops.Items), err)
	}
	hist, err := rec.ListHistory(context.Background(), HistoryQuery{})
	if err != nil || len(hist.Items) != 0 {
		t.Fatalf("expected 0 history rollups after clear, got %d err=%v", len(hist.Items), err)
	}
	// Live current-interval in-memory snapshot counters remain intact.
	snap := rec.Snapshot(context.Background())
	if snap.HTTP.Routes["GET /api/v1/health"].Count != 1 {
		t.Fatalf("expected live HTTP counter to remain 1 after clear, got %+v", snap.HTTP.Routes)
	}
}

func TestBoundedRouteCardinalityAndUnavailableStore(t *testing.T) {
	store, err := OpenStore(filepath.Join(t.TempDir(), "logs.db"), StoreConfig{})
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	defer func() { _ = store.Close() }()

	rec := NewRecorder(store, WithRollupInterval(0), WithMaxTrackedRoutes(3))
	defer func() { _ = rec.Close(context.Background()) }()

	rec.RecordHTTPRequest("GET /r1", 200, time.Millisecond, 10)
	rec.RecordHTTPRequest("GET /r2", 200, time.Millisecond, 10)
	rec.RecordHTTPRequest("GET /r3", 200, time.Millisecond, 10)
	rec.RecordHTTPRequest("GET /r4", 200, time.Millisecond, 10)
	rec.RecordHTTPRequest("GET /r5", 200, time.Millisecond, 10)

	snap := rec.Snapshot(context.Background())
	if len(snap.HTTP.Routes) != 4 { // r1, r2, r3, OTHER
		t.Fatalf("expected bounded route map (3 + OTHER), got %d: %+v", len(snap.HTTP.Routes), snap.HTTP.Routes)
	}
	if snap.HTTP.Routes[RouteOther].Count != 2 {
		t.Fatalf("expected 2 overflow routes in OTHER, got %+v", snap.HTTP.Routes[RouteOther])
	}

	// Simulate store unavailability: read methods return ErrStoreUnavailable, snapshot degrades gracefully.
	store.SetUnavailable(true)
	if _, err := rec.ListOperations(context.Background(), OperationsQuery{}); !errors.Is(err, ErrStoreUnavailable) {
		t.Fatalf("expected ErrStoreUnavailable from ListOperations, got %v", err)
	}
	if _, err := rec.GetOperation(context.Background(), "missing"); !errors.Is(err, ErrStoreUnavailable) {
		t.Fatalf("expected ErrStoreUnavailable from GetOperation, got %v", err)
	}
	if _, err := rec.ListHistory(context.Background(), HistoryQuery{}); !errors.Is(err, ErrStoreUnavailable) {
		t.Fatalf("expected ErrStoreUnavailable from ListHistory, got %v", err)
	}
	degraded := rec.Snapshot(context.Background())
	if degraded.Storage.LogsDB.Status != "degraded" || degraded.Capture.StoreAvailable {
		t.Fatalf("expected degraded logsDb snapshot when store unavailable, got %+v", degraded.Storage.LogsDB)
	}
}

func TestQueueSaturationMarksIncompleteAndDoesNotBlock(t *testing.T) {
	// Construct a recorder with a tiny queue and slow/no writer blocking via direct saturation check.
	store, err := OpenStore(filepath.Join(t.TempDir(), "logs.db"), StoreConfig{})
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	defer func() { _ = store.Close() }()

	rec := NewRecorder(store, WithQueueSize(1), WithRollupInterval(0))
	defer func() { _ = rec.Close(context.Background()) }()

	// Blast many events in a tight loop to force queue drops without blocking.
	_, op := rec.StartOperation(context.Background(), OperationStartParams{Kind: OperationKindSync, Trigger: "CLI"})
	for range 200 {
		op.RecordPhase("process_items", OutcomeSuccess, "", time.Millisecond, nil)
	}
	op.Finish(OutcomeSuccess, "")
	_ = rec.Flush(context.Background())

	snap := rec.Snapshot(context.Background())
	if snap.Capture.QueueCapacity != 1 {
		t.Fatalf("expected queue capacity 1, got %d", snap.Capture.QueueCapacity)
	}
	// If any event dropped, coverage must be incomplete; if writer kept up, coverage is complete.
	detail, err := rec.GetOperation(context.Background(), op.ID())
	if err != nil {
		t.Fatalf("get op: %v", err)
	}
	if detail.DroppedEvents > 0 && detail.Coverage != CoverageIncomplete {
		t.Fatalf("expected incomplete coverage when droppedEvents=%d, got %s", detail.DroppedEvents, detail.Coverage)
	}
}

func TestFixedWidthTimestampFilteringOnWholeSecondSince(t *testing.T) {
	subSec := time.Date(2027, 1, 1, 0, 0, 0, 250_000_000, time.UTC)
	clock := func() time.Time { return subSec }

	store, err := OpenStore(filepath.Join(t.TempDir(), "logs.db"), StoreConfig{NowFunc: clock})
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	defer func() { _ = store.Close() }()

	rec := NewRecorder(store, WithRollupInterval(0), WithNowFunc(clock))
	rec.SetBuildIdentity("ts-inst", "v1.2.0", "abc")
	defer func() { _ = rec.Close(context.Background()) }()

	_, op := rec.StartOperation(context.Background(), OperationStartParams{Kind: OperationKindSync, Trigger: "CLI"})
	op.Finish(OutcomeSuccess, "")
	_ = rec.Flush(context.Background())
	_ = rec.FlushRollup(context.Background(), false)

	since := time.Date(2027, 1, 1, 0, 0, 0, 0, time.UTC)
	ops, err := rec.ListOperations(context.Background(), OperationsQuery{Since: &since})
	if err != nil || len(ops.Items) != 1 {
		t.Fatalf("whole-second since must match sub-second stored timestamp, got %+v err=%v", ops, err)
	}
	hist, err := rec.ListHistory(context.Background(), HistoryQuery{Since: &since})
	if err != nil || len(hist.Items) != 1 {
		t.Fatalf("whole-second since must match sub-second stored rollup, got %+v err=%v", hist, err)
	}
}

func TestShutdownFlushRetriesAfterFailureAndSuppressesDuplicates(t *testing.T) {
	store, err := OpenStore(filepath.Join(t.TempDir(), "logs.db"), StoreConfig{})
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	defer func() { _ = store.Close() }()

	rec := NewRecorder(store, WithRollupInterval(0))
	rec.SetBuildIdentity("retry-inst", "v1.2.0", "abc")

	rec.RecordHTTPRequest("GET /api/v1/health", 200, time.Millisecond, 32)
	// Simulate transient unavailability during first FlushShutdown.
	store.SetUnavailable(true)
	if err := rec.FlushShutdown(context.Background()); err == nil {
		t.Fatalf("expected error when store is unavailable during FlushShutdown")
	}

	// Recover store -> retry FlushShutdown should commit the partial bucket, and Close must not add a duplicate.
	store.SetUnavailable(false)
	if err := rec.FlushShutdown(context.Background()); err != nil {
		t.Fatalf("retry FlushShutdown failed: %v", err)
	}
	if err := rec.Close(context.Background()); err != nil {
		t.Fatalf("close after committed FlushShutdown: %v", err)
	}

	hist, err := store.ListHistory(context.Background(), HistoryQuery{Limit: 10})
	if err != nil {
		t.Fatalf("list history: %v", err)
	}
	if len(hist.Items) != 2 {
		// Note: failed first FlushShutdown retained bucket 1 in pendingRollups; retry FlushShutdown built bucket 2
		// and persisted both together without losing the interval, and Close wrote 0 additional buckets.
		t.Fatalf("expected retained + retry buckets persisted with zero duplicates from Close, got %d: %+v", len(hist.Items), hist.Items)
	}
	if hist.Items[1].HTTP.TotalRequests != 1 {
		t.Fatalf("expected original interval HTTP request preserved in retained bucket, got %+v", hist.Items[1].HTTP)
	}
}

func TestPendingRollupsRetainedOnFailureAndClearedOnClear(t *testing.T) {
	store, err := OpenStore(filepath.Join(t.TempDir(), "logs.db"), StoreConfig{})
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	defer func() { _ = store.Close() }()

	rec := NewRecorder(store, WithRollupInterval(0))
	rec.SetBuildIdentity("pending-inst", "v1.2.0", "abc")
	defer func() { _ = rec.Close(context.Background()) }()

	// Interval 1 fails write -> retained in pendingRollups.
	rec.RecordHTTPRequest("GET /api/v1/sync/status", 200, time.Millisecond, 64)
	store.SetUnavailable(true)
	if err := rec.FlushRollup(context.Background(), false); err == nil {
		t.Fatalf("expected FlushRollup error when store unavailable")
	}

	// Store recovers -> Interval 2 flush writes both Interval 1 and Interval 2.
	store.SetUnavailable(false)
	rec.RecordHTTPRequest("GET /api/v1/health", 200, time.Millisecond, 16)
	if err := rec.FlushRollup(context.Background(), false); err != nil {
		t.Fatalf("recovery FlushRollup failed: %v", err)
	}
	hist, err := rec.ListHistory(context.Background(), HistoryQuery{Limit: 10})
	if err != nil || len(hist.Items) != 2 {
		t.Fatalf("expected 2 persisted buckets after recovery, got %d err=%v", len(hist.Items), err)
	}
	// Newest-first: Items[1] is recovered interval 1 (64B), Items[0] is interval 2 (16B).
	if hist.Items[1].HTTP.ResponseBytes != 64 || hist.Items[0].HTTP.ResponseBytes != 16 {
		t.Fatalf("unexpected bucket bytes after recovery: %+v", hist.Items)
	}

	// Failed rollup followed by Clear drops pending buckets so they are not resurrected on later flush.
	rec.RecordHTTPRequest("GET /api/v1/health", 200, time.Millisecond, 99)
	store.SetUnavailable(true)
	_ = rec.FlushRollup(context.Background(), false)
	store.SetUnavailable(false)
	if err := rec.Clear(context.Background()); err != nil {
		t.Fatalf("clear: %v", err)
	}
	if err := rec.FlushRollup(context.Background(), false); err != nil {
		t.Fatalf("post-clear flush: %v", err)
	}
	histAfter, err := rec.ListHistory(context.Background(), HistoryQuery{Limit: 10})
	if err != nil || len(histAfter.Items) != 1 || histAfter.Items[0].HTTP.ResponseBytes == 99 {
		t.Fatalf("expected pre-clear pending rollup to be discarded, got %+v err=%v", histAfter.Items, err)
	}
}

func TestGetOperationReturnsLiveStatsWhenEventCountMatchesSQLite(t *testing.T) {
	store, err := OpenStore(filepath.Join(t.TempDir(), "logs.db"), StoreConfig{})
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	defer func() { _ = store.Close() }()

	rec := NewRecorder(store, WithRollupInterval(0))
	rec.SetBuildIdentity("live-inst", "v1.2.0", "abc")
	defer func() { _ = rec.Close(context.Background()) }()

	_, op := rec.StartOperation(context.Background(), OperationStartParams{Kind: OperationKindSync, Trigger: "MANUAL_WEB"})
	// Flush so SQLite has the exact same event count (1) as the live tracker.
	if err := rec.Flush(context.Background()); err != nil {
		t.Fatalf("flush: %v", err)
	}
	// Mutate stats without adding a new timeline event.
	op.SetItemsScanned(42)
	op.RecordSyncCache("seriesByTVDB", "hit")
	op.RecordDBRead()

	detail, err := rec.GetOperation(context.Background(), op.ID())
	if err != nil {
		t.Fatalf("get active operation: %v", err)
	}
	if detail.State != OperationStateActive {
		t.Fatalf("expected active state, got %s", detail.State)
	}
	if detail.Stats.ItemsScanned != 42 || detail.Stats.Cache.SeriesByTVDB.Hits != 1 || detail.Stats.DB.Reads != 1 {
		t.Fatalf("expected live in-progress stats even when event counts match, got %+v", detail.Stats)
	}
	op.Finish(OutcomeSuccess, "")
}

func TestSyncRollupsAndIntervalCountsExcludeSkippedOperations(t *testing.T) {
	store, err := OpenStore(filepath.Join(t.TempDir(), "logs.db"), StoreConfig{})
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	defer func() { _ = store.Close() }()

	rec := NewRecorder(store, WithRollupInterval(0))
	rec.SetBuildIdentity("skip-inst", "v1.2.0", "abc")
	defer func() { _ = rec.Close(context.Background()) }()

	// 1 real failed run, 1 real success run, and 3 skipped overlap runs.
	_, opFail := rec.StartOperation(context.Background(), OperationStartParams{Kind: OperationKindSync, Trigger: "SCHEDULED"})
	opFail.Finish(OutcomeFailed, ReasonUpstreamTimeout)

	_, opOK := rec.StartOperation(context.Background(), OperationStartParams{Kind: OperationKindSync, Trigger: "SCHEDULED"})
	opOK.Finish(OutcomeSuccess, "")

	for range 3 {
		_, opSkip := rec.StartOperation(context.Background(), OperationStartParams{Kind: OperationKindSync, Trigger: "SCHEDULED"})
		opSkip.RecordPhase("admission", OutcomeSkipped, ReasonScheduledOverlap, 0, nil)
		opSkip.Finish(OutcomeSkipped, ReasonScheduledOverlap)
	}
	if err := rec.Flush(context.Background()); err != nil {
		t.Fatalf("flush: %v", err)
	}
	if err := rec.FlushRollup(context.Background(), false); err != nil {
		t.Fatalf("flush rollup: %v", err)
	}

	// All 5 operations remain queryable in diagnostic_operations.
	allOps, err := rec.ListOperations(context.Background(), OperationsQuery{Limit: 10})
	if err != nil || len(allOps.Items) != 5 {
		t.Fatalf("expected all 5 operations persisted, got %d err=%v", len(allOps.Items), err)
	}

	// SyncRollups with window=2 must still see both real runs (skipped excluded before LIMIT) and failureRate=0.5.
	rollups, err := store.SyncRollups(context.Background(), 2)
	if err != nil {
		t.Fatalf("sync rollups: %v", err)
	}
	sched := rollups["scheduled_live"]
	if sched.Runs != 2 || sched.Failures != 1 || sched.FailureRate != 0.5 {
		t.Fatalf("expected runs=2 failures=1 failureRate=0.5 (excluding skipped), got %+v", sched)
	}

	// Interval SyncRunsCompleted must count only the 2 non-skipped runs.
	hist, err := rec.ListHistory(context.Background(), HistoryQuery{Limit: 5})
	if err != nil || len(hist.Items) != 1 {
		t.Fatalf("expected 1 rollup bucket, got %+v err=%v", hist, err)
	}
	if hist.Items[0].Subsystems.SyncRunsCompleted != 2 || hist.Items[0].Subsystems.SyncRunsFailed != 1 {
		t.Fatalf("expected syncRunsCompleted=2 syncRunsFailed=1, got %+v", hist.Items[0].Subsystems)
	}
}

func TestFinishFollowedImmediatelyByReadWithoutManualFlush(t *testing.T) {
	store, err := OpenStore(filepath.Join(t.TempDir(), "logs.db"), StoreConfig{})
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	defer func() { _ = store.Close() }()

	rec := NewRecorder(store, WithRollupInterval(0))
	rec.SetBuildIdentity("raw-inst", "v1.2.0", "abc")
	defer func() { _ = rec.Close(context.Background()) }()

	for range 10 {
		_, op := rec.StartOperation(context.Background(), OperationStartParams{
			Kind:    OperationKindSync,
			Trigger: "MANUAL_WEB",
		})
		op.RecordPhase("admission", OutcomeSuccess, "", time.Millisecond, nil)
		op.Finish(OutcomeSuccess, "")

		// Immediately read with NO manual rec.Flush call.
		detail, err := rec.GetOperation(context.Background(), op.ID())
		if err != nil {
			t.Fatalf("GetOperation immediately after Finish failed: %v", err)
		}
		if detail.State != OperationStateFinished || detail.Outcome != OutcomeSuccess || detail.Coverage != CoverageComplete {
			t.Fatalf("expected finished/success/complete immediately after Finish, got state=%s outcome=%s coverage=%s events=%d",
				detail.State, detail.Outcome, detail.Coverage, len(detail.Events))
		}

		page, err := rec.ListOperations(context.Background(), OperationsQuery{Limit: 1})
		if err != nil || len(page.Items) != 1 {
			t.Fatalf("ListOperations immediately after Finish failed: %+v err=%v", page, err)
		}
		got := page.Items[0]
		if got.OperationID != op.ID() || got.State != OperationStateFinished || got.Outcome != OutcomeSuccess || got.Coverage != CoverageComplete {
			t.Fatalf("unexpected ListOperations summary immediately after Finish: %+v", got)
		}
	}
}

func TestInjectedClockUsedAcrossBootRollupsOperationsAndEvents(t *testing.T) {
	var clockMu sync.Mutex
	current := time.Date(2020, 1, 1, 0, 0, 0, 0, time.UTC)
	nowFn := func() time.Time {
		clockMu.Lock()
		defer clockMu.Unlock()
		return current
	}
	advance := func(d time.Duration) {
		clockMu.Lock()
		current = current.Add(d)
		clockMu.Unlock()
	}

	store, err := OpenStore(filepath.Join(t.TempDir(), "logs.db"), StoreConfig{NowFunc: nowFn})
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	defer func() { _ = store.Close() }()

	rec := NewRecorder(store, WithRollupInterval(0), WithNowFunc(nowFn))
	rec.SetBuildIdentity("clock-inst", "v1.2.0", "abc")
	defer func() { _ = rec.Close(context.Background()) }()

	t0 := time.Date(2020, 1, 1, 0, 0, 0, 0, time.UTC)
	if !rec.bootTime.Equal(t0) {
		t.Fatalf("expected bootTime=%s, got %s", t0, rec.bootTime)
	}

	_, op := rec.StartOperation(context.Background(), OperationStartParams{
		Kind:    OperationKindSync,
		Trigger: "CLI",
	})
	advance(2 * time.Second)
	op.RecordPhase("fetch_anilist", OutcomeSuccess, "", 2*time.Second, nil)

	// Verify liveDetail uses the injected clock for in-flight duration.
	live, err := rec.GetOperation(context.Background(), op.ID())
	if err != nil {
		t.Fatalf("GetOperation live: %v", err)
	}
	if live.DurationMs != 2000 {
		t.Fatalf("expected live DurationMs=2000 from injected clock, got %d", live.DurationMs)
	}

	advance(3 * time.Second)
	op.Finish(OutcomeSuccess, "")

	detail, err := rec.GetOperation(context.Background(), op.ID())
	if err != nil {
		t.Fatalf("GetOperation finished: %v", err)
	}
	wantStart := formatTimestamp(t0)
	wantPhase := formatTimestamp(t0.Add(2 * time.Second))
	wantEnd := formatTimestamp(t0.Add(5 * time.Second))

	if detail.StartedAt != wantStart || detail.FinishedAt != wantEnd || detail.DurationMs != 5000 {
		t.Fatalf("expected startedAt=%s finishedAt=%s durationMs=5000, got startedAt=%s finishedAt=%s durationMs=%d",
			wantStart, wantEnd, detail.StartedAt, detail.FinishedAt, detail.DurationMs)
	}
	if len(detail.Events) != 3 {
		t.Fatalf("expected 3 events, got %d: %+v", len(detail.Events), detail.Events)
	}
	if detail.Events[0].Timestamp != wantStart || detail.Events[1].Timestamp != wantPhase || detail.Events[2].Timestamp != wantEnd {
		t.Fatalf("event timestamps did not follow injected clock: %+v", detail.Events)
	}

	if err := rec.FlushRollup(context.Background(), false); err != nil {
		t.Fatalf("FlushRollup: %v", err)
	}
	hist, err := rec.ListHistory(context.Background(), HistoryQuery{Limit: 5})
	if err != nil || len(hist.Items) != 1 {
		t.Fatalf("ListHistory: %+v err=%v", hist, err)
	}
	bucket := hist.Items[0]
	if bucket.BucketStart != wantStart || bucket.BucketEnd != wantEnd {
		t.Fatalf("expected rollup bucketStart=%s bucketEnd=%s, got start=%s end=%s",
			wantStart, wantEnd, bucket.BucketStart, bucket.BucketEnd)
	}
	if bucket.Gauges.UptimeSeconds != 5 {
		t.Fatalf("expected rollup uptimeSeconds=5, got %d", bucket.Gauges.UptimeSeconds)
	}

	snap := rec.Snapshot(context.Background())
	if snap.GeneratedAt != wantEnd || snap.UptimeSeconds != 5 {
		t.Fatalf("expected snapshot generatedAt=%s uptimeSeconds=5, got generatedAt=%s uptimeSeconds=%d",
			wantEnd, snap.GeneratedAt, snap.UptimeSeconds)
	}
}

func BenchmarkOperationCaptureEnabled(b *testing.B) {
	store, err := OpenStore(":memory:", StoreConfig{})
	if err != nil {
		b.Fatal(err)
	}
	defer func() { _ = store.Close() }()
	rec := NewRecorder(store, WithRollupInterval(0))
	defer func() { _ = rec.Close(context.Background()) }()
	benchmarkOperationLoop(b, rec)
}

func BenchmarkOperationCaptureNoop(b *testing.B) {
	rec := NewNoopRecorder()
	benchmarkOperationLoop(b, rec)
}

func benchmarkOperationLoop(b *testing.B, rec *Recorder) {
	b.Helper()
	b.ReportAllocs()
	for b.Loop() {
		_, op := rec.StartOperation(context.Background(), OperationStartParams{
			Kind:    OperationKindSync,
			Trigger: "CLI",
		})
		op.SetItemsScanned(20)
		for range 20 {
			op.RecordSyncCache("seriesByTVDB", "hit")
			op.RecordDecision(ReasonResolvedFribb)
			op.RecordItemDuration(time.Millisecond)
		}
		op.RecordHistoryPersistence(HistoryPersistenceCommitted, 1, time.Millisecond)
		op.Finish(OutcomeSuccess, "")
	}
}
