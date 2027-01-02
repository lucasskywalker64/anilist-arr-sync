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
