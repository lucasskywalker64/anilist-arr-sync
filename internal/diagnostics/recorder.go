package diagnostics

import (
	"context"
	"runtime"
	"sync"
	"sync/atomic"
	"time"
)

type writeItemKind uint8

const (
	writeItemOpUpsert writeItemKind = iota + 1
	writeItemEvent
	writeItemRollup
)

type writeItem struct {
	kind   writeItemKind
	opID   string
	op     operationRecord
	ev     OperationEvent
	rollup SystemRollupBucket
}

type controlCmdKind uint8

const (
	cmdFlush controlCmdKind = iota + 1
	cmdClear
	cmdRollup
)

type controlCmd struct {
	kind    controlCmdKind
	partial bool
	done    chan error
}

// StorageProbeResult carries main application database stats supplied by storage.DB.
type StorageProbeResult struct {
	AppDB  DBFileStats
	Tables TableRowCounts
}

// ServerProbeResult carries live HTTP session and active work counts supplied by server.Server.
type ServerProbeResult struct {
	ActiveSessions int
	ActiveWork     ActiveWorkSnapshot
}

// BackupProbeResult carries total backup directory size supplied by backup.Engine without exposing paths.
type BackupProbeResult struct {
	Status     string
	ReasonCode string
	TotalBytes int64
}

// RecorderOption configures internal Recorder parameters (used by tests and benchmarks).
type RecorderOption func(*Recorder)

// WithQueueSize overrides the bounded async queue capacity.
func WithQueueSize(size int) RecorderOption {
	return func(r *Recorder) {
		if size > 0 {
			r.queueCap = size
		}
	}
}

// WithRollupInterval overrides the periodic rollup cadence (defaults to 15 minutes).
func WithRollupInterval(d time.Duration) RecorderOption {
	return func(r *Recorder) {
		r.rollupInterval = d
	}
}

// WithMaxFailureDetails overrides the per-operation failure detail cap (defaults to 12).
func WithMaxFailureDetails(n int) RecorderOption {
	return func(r *Recorder) {
		if n > 0 {
			r.maxFailureDetails = n
		}
	}
}

// WithMaxTrackedRoutes overrides the HTTP route map cardinality cap (defaults to 128).
func WithMaxTrackedRoutes(n int) RecorderOption {
	return func(r *Recorder) {
		if n > 0 {
			r.maxTrackedRoutes = n
		}
	}
}

// WithNowFunc overrides the clock used for timestamps and rollup intervals in tests.
func WithNowFunc(fn func() time.Time) RecorderOption {
	return func(r *Recorder) {
		if fn != nil {
			r.nowFn = fn
		}
	}
}

// Recorder owns diagnostics capture, in-memory metric aggregation, bounded async
// persistence to logs.db, and periodic 15-minute system rollup flushing.
// All methods are nil-safe and become zero-cost no-ops on a no-op recorder.
type Recorder struct {
	noop              bool
	store             *Store
	metrics           *systemMetrics
	queueCap          int
	rollupInterval    time.Duration
	maxFailureDetails int
	maxTrackedRoutes  int
	nowFn             func() time.Time
	bootTime          time.Time

	idMu       sync.RWMutex
	instanceID string
	version    string
	commit     string

	probeMu      sync.RWMutex
	storageProbe func(context.Context) StorageProbeResult
	serverProbe  func() ServerProbeResult
	backupProbe  func() BackupProbeResult

	activeMu  sync.RWMutex
	activeOps map[string]*OperationTracker

	queue             chan writeItem
	cmdCh             chan controlCmd
	stopCh            chan struct{}
	doneCh            chan struct{}
	closed            atomic.Bool
	shutdownMu        sync.Mutex
	shutdownCommitted bool
	closeOnce         sync.Once
	queueHighWater    atomic.Int64
	droppedEvents     atomic.Int64
	writeFailures     atomic.Int64
}

// NewNoopRecorder returns an internal no-op recorder for overhead benchmarks and tests.
func NewNoopRecorder() *Recorder {
	return &Recorder{
		noop:     true,
		bootTime: time.Now(),
		nowFn:    time.Now,
	}
}

// NewRecorder creates an active diagnostics Recorder backed by store (may be nil for in-memory-only mode).
func NewRecorder(store *Store, opts ...RecorderOption) *Recorder {
	r := &Recorder{
		store:             store,
		queueCap:          DefaultQueueSize,
		rollupInterval:    DefaultRollupInterval,
		maxFailureDetails: DefaultMaxFailureDetails,
		maxTrackedRoutes:  DefaultMaxTrackedRoutes,
		nowFn:             time.Now,
		activeOps:         make(map[string]*OperationTracker),
	}
	for _, opt := range opts {
		opt(r)
	}
	r.bootTime = r.nowFn()
	r.metrics = newSystemMetrics(r.maxTrackedRoutes, r.nowFn().UTC())
	r.queue = make(chan writeItem, r.queueCap)
	r.cmdCh = make(chan controlCmd, 8)
	r.stopCh = make(chan struct{})
	r.doneCh = make(chan struct{})

	go r.writerLoop()
	return r
}

// Enabled reports whether this recorder is active (false for nil or no-op recorders).
func (r *Recorder) Enabled() bool {
	return r != nil && !r.noop
}

// Store returns the backing diagnostic Store, or nil if none is attached.
func (r *Recorder) Store() *Store {
	if r == nil {
		return nil
	}
	return r.store
}

// StoreAvailable reports whether persisted diagnostic storage is available.
func (r *Recorder) StoreAvailable() bool {
	if r == nil || r.noop || r.store == nil {
		return false
	}
	return r.store.Available()
}

// SetBuildIdentity updates the boot instanceId, version, and build commit stamped on operations and rollups.
func (r *Recorder) SetBuildIdentity(instanceID, version, commit string) {
	if r == nil || r.noop {
		return
	}
	r.idMu.Lock()
	r.instanceID = instanceID
	r.version = version
	r.commit = commit
	r.idMu.Unlock()
	r.shutdownMu.Lock()
	r.shutdownCommitted = false
	r.shutdownMu.Unlock()
}

func (r *Recorder) identity() (instanceID, version, commit string) {
	r.idMu.RLock()
	defer r.idMu.RUnlock()
	return r.instanceID, r.version, r.commit
}

// SetStorageProbe registers the callback that inspects main SQLite pools, sizes, and table row counts.
func (r *Recorder) SetStorageProbe(fn func(context.Context) StorageProbeResult) {
	if r == nil || r.noop {
		return
	}
	r.probeMu.Lock()
	r.storageProbe = fn
	r.probeMu.Unlock()
}

// SetServerProbe registers the callback that inspects live HTTP sessions and active work.
func (r *Recorder) SetServerProbe(fn func() ServerProbeResult) {
	if r == nil || r.noop {
		return
	}
	r.probeMu.Lock()
	r.serverProbe = fn
	r.probeMu.Unlock()
}

// SetBackupProbe registers the callback that computes total backup directory size without exposing paths.
func (r *Recorder) SetBackupProbe(fn func() BackupProbeResult) {
	if r == nil || r.noop {
		return
	}
	r.probeMu.Lock()
	r.backupProbe = fn
	r.probeMu.Unlock()
}

// StartOperation creates a new OperationTracker, attaches it to a derived context,
// records operation.started (seq 1), and enqueues the initial operation row.
func (r *Recorder) StartOperation(ctx context.Context, params OperationStartParams) (context.Context, *OperationTracker) {
	if r == nil || r.noop {
		op := newNoopOperationTracker(params.OperationID, params.RequestID)
		return WithOperation(ctx, op), op
	}
	opID := params.OperationID
	if opID == "" {
		opID = NewID()
	}
	kind := params.Kind
	if kind == "" {
		kind = OperationKindSync
	}
	instID, ver, commit := r.identity()
	now := r.nowFn()

	var ms runtime.MemStats
	runtime.ReadMemStats(&ms)

	op := &OperationTracker{
		recorder:           r,
		id:                 opID,
		kind:               kind,
		trigger:            params.Trigger,
		dryRun:             params.DryRun,
		requestID:          params.RequestID,
		instanceID:         instID,
		version:            ver,
		commit:             commit,
		startedAt:          now.UTC(),
		startMono:          now,
		startAlloc:         ms.TotalAlloc,
		startMallocs:       ms.Mallocs,
		startNumGC:         ms.NumGC,
		outcome:            OutcomeUnknown,
		historyPersistence: HistoryPersistenceNotAttempted,
	}

	r.activeMu.Lock()
	r.activeOps[opID] = op
	r.activeMu.Unlock()

	r.enqueue(writeItem{
		kind: writeItemOpUpsert,
		opID: opID,
		op:   op.toRecord(),
	})

	dryRunVal := params.DryRun
	op.appendEvent(OperationEvent{
		Event:   EventOperationStarted,
		Trigger: params.Trigger,
		DryRun:  &dryRunVal,
	})

	return WithOperation(ctx, op), op
}

func (r *Recorder) enqueueEvent(opID string, ev OperationEvent) bool {
	return r.enqueue(writeItem{
		kind: writeItemEvent,
		opID: opID,
		ev:   ev,
	})
}

func (r *Recorder) finishOperation(opID string, rec operationRecord) {
	if r.metrics != nil && rec.Kind == OperationKindSync && rec.Outcome != OutcomeSkipped {
		r.metrics.recordSyncCompleted(rec.Outcome == OutcomeFailed)
	}
	// Enqueue the terminal upsert BEFORE removing opID from activeOps so any reader
	// observing opID absent from activeOps is guaranteed to see the terminal upsert
	// once Flush drains the queue.
	r.enqueue(writeItem{
		kind: writeItemOpUpsert,
		opID: opID,
		op:   rec,
	})

	r.activeMu.Lock()
	delete(r.activeOps, opID)
	r.activeMu.Unlock()
}

func (r *Recorder) enqueue(item writeItem) bool {
	if r == nil || r.noop || r.closed.Load() {
		return false
	}
	select {
	case r.queue <- item:
		depth := int64(len(r.queue))
		for {
			hw := r.queueHighWater.Load()
			if depth <= hw || r.queueHighWater.CompareAndSwap(hw, depth) {
				break
			}
		}
		return true
	default:
		r.droppedEvents.Add(1)
		if r.metrics != nil {
			r.metrics.recordDroppedEvent()
		}
		return false
	}
}

// RecordDBRead records a SQLite read globally and on any active operation in ctx.
func (r *Recorder) RecordDBRead(ctx context.Context) {
	if r != nil && !r.noop && r.metrics != nil {
		r.metrics.recordDBRead()
	}
	if op := OperationFromContext(ctx); op != nil {
		op.RecordDBRead()
	}
}

// RecordDBWrite records a SQLite write globally and on any active operation in ctx.
func (r *Recorder) RecordDBWrite(ctx context.Context, duration, lockWait time.Duration, busy bool) {
	if r != nil && !r.noop && r.metrics != nil {
		r.metrics.recordDBWrite(duration, lockWait, busy)
	}
	if op := OperationFromContext(ctx); op != nil {
		op.RecordDBWrite(duration, lockWait, busy)
	}
}

// RecordHTTPRequest records HTTP traffic keyed by ServeMux route pattern or fallback label.
func (r *Recorder) RecordHTTPRequest(route string, statusCode int, duration time.Duration, respBytes int64) {
	if r == nil || r.noop || r.metrics == nil {
		return
	}
	r.metrics.recordHTTP(route, statusCode, duration, respBytes)
}

// RecordServerCache records hit/miss/refresh counts for server in-memory caches.
func (r *Recorder) RecordServerCache(cacheName, event string) {
	if r == nil || r.noop || r.metrics == nil {
		return
	}
	r.metrics.recordServerCache(cacheName, event)
}

// RecordAuth records an authentication decision by method.
func (r *Recorder) RecordAuth(method AuthMethod) {
	if r == nil || r.noop || r.metrics == nil {
		return
	}
	r.metrics.recordAuth(method)
}

// RecordCSRFRejection increments the CSRF rejection counter.
func (r *Recorder) RecordCSRFRejection() {
	if r == nil || r.noop || r.metrics == nil {
		return
	}
	r.metrics.recordCSRFRejection()
}

// RecordSchedulerTask records a scheduled task execution or overlap skip.
func (r *Recorder) RecordSchedulerTask(taskName string, duration, drift time.Duration, failed, overlapSkip bool) {
	if r == nil || r.noop || r.metrics == nil {
		return
	}
	r.metrics.recordSchedulerTask(taskName, duration, drift, failed, overlapSkip)
}

// RecordNotification records a notification delivery attempt by allowlisted provider type.
func (r *Recorder) RecordNotification(provider string, duration time.Duration, failed, timedOut bool) {
	if r == nil || r.noop || r.metrics == nil {
		return
	}
	r.metrics.recordNotification(provider, duration, failed, timedOut)
}

// RecordBackup records a backup creation attempt and archive stats.
func (r *Recorder) RecordBackup(duration time.Duration, archiveSize int64, prunedCount int, failed bool) {
	if r == nil || r.noop || r.metrics == nil {
		return
	}
	r.metrics.recordBackup(duration, archiveSize, prunedCount, failed)
}

// Flush synchronously drains all currently queued diagnostic items to logs.db.
func (r *Recorder) Flush(ctx context.Context) error {
	if r == nil || r.noop || r.closed.Load() {
		return nil
	}
	return r.sendCmd(ctx, controlCmd{kind: cmdFlush, done: make(chan error, 1)})
}

// FlushRollup captures and persists a system rollup bucket synchronously.
func (r *Recorder) FlushRollup(ctx context.Context, partial bool) error {
	if r == nil || r.noop || r.closed.Load() {
		return nil
	}
	return r.sendCmd(ctx, controlCmd{kind: cmdRollup, partial: partial, done: make(chan error, 1)})
}

// Clear discards previously queued diagnostic events and wipes all persisted
// diagnostic tables in logs.db while leaving live in-memory snapshot counters intact.
func (r *Recorder) Clear(ctx context.Context) error {
	if r == nil || r.noop {
		return nil
	}
	if r.closed.Load() {
		if r.store == nil {
			return nil
		}
		return r.store.Clear(ctx)
	}
	return r.sendCmd(ctx, controlCmd{kind: cmdClear, done: make(chan error, 1)})
}

func (r *Recorder) sendCmd(ctx context.Context, cmd controlCmd) error {
	select {
	case r.cmdCh <- cmd:
	case <-r.doneCh:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
	select {
	case err := <-cmd.done:
		return err
	case <-r.doneCh:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// FlushShutdown persists the final partial system rollup bucket and drains queued
// diagnostic events before storage pools close. If flushing fails or is canceled before
// commit, a subsequent FlushShutdown or Close call will retry. Once committed, duplicate
// shutdown partial buckets are suppressed for the same boot.
func (r *Recorder) FlushShutdown(ctx context.Context) error {
	if r == nil || r.noop || r.closed.Load() {
		return nil
	}
	var err error
	r.shutdownMu.Lock()
	if !r.shutdownCommitted {
		err = r.FlushRollup(ctx, true)
		if err == nil {
			r.shutdownCommitted = true
		}
	}
	r.shutdownMu.Unlock()
	if flushErr := r.Flush(ctx); err == nil {
		err = flushErr
	}
	return err
}

// Close flushes a final partial rollup bucket (if not already committed by FlushShutdown),
// drains pending events within a bounded deadline, and terminates the background writer goroutine.
func (r *Recorder) Close(ctx context.Context) error {
	if r == nil || r.noop {
		return nil
	}
	var closeErr error
	r.closeOnce.Do(func() {
		if ctx == nil || ctx.Err() != nil {
			var cancel context.CancelFunc
			ctx, cancel = context.WithTimeout(context.Background(), 2*time.Second)
			defer cancel()
		}
		r.shutdownMu.Lock()
		if !r.shutdownCommitted {
			if err := r.FlushRollup(ctx, true); err == nil {
				r.shutdownCommitted = true
			}
		}
		r.shutdownMu.Unlock()
		_ = r.Flush(ctx)
		r.closed.Store(true)
		close(r.stopCh)
		select {
		case <-r.doneCh:
		case <-ctx.Done():
			closeErr = ctx.Err()
		}
	})
	return closeErr
}

const maxPendingRollups = 8

func (r *Recorder) writerLoop() {
	defer close(r.doneCh)

	var ticker *time.Ticker
	var tickCh <-chan time.Time
	if r.rollupInterval > 0 {
		ticker = time.NewTicker(r.rollupInterval)
		tickCh = ticker.C
		defer ticker.Stop()
	}

	var pendingRollups []SystemRollupBucket

	flushPendingRollups := func(newBucket *SystemRollupBucket) error {
		if newBucket != nil {
			pendingRollups = append(pendingRollups, *newBucket)
			if len(pendingRollups) > maxPendingRollups {
				pendingRollups = pendingRollups[len(pendingRollups)-maxPendingRollups:]
			}
		}
		if len(pendingRollups) == 0 || r.store == nil {
			return nil
		}
		if !r.store.Available() {
			r.writeFailures.Add(1)
			if r.metrics != nil {
				r.metrics.recordWriteFailure()
			}
			return ErrStoreUnavailable
		}
		items := make([]writeItem, len(pendingRollups))
		for i, b := range pendingRollups {
			items[i] = writeItem{kind: writeItemRollup, rollup: b}
		}
		start := time.Now()
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		err := r.store.writeBatch(ctx, items)
		cancel()
		if r.metrics != nil {
			r.metrics.recordFlushLatency(time.Since(start))
		}
		if err != nil {
			r.writeFailures.Add(1)
			if r.metrics != nil {
				r.metrics.recordWriteFailure()
			}
			return err
		}
		pendingRollups = pendingRollups[:0]
		return nil
	}

	flushBatch := func(batch []writeItem) {
		if len(batch) == 0 || r.store == nil {
			return
		}
		start := time.Now()
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		err := r.store.writeBatch(ctx, batch)
		cancel()
		if r.metrics != nil {
			r.metrics.recordFlushLatency(time.Since(start))
		}
		if err != nil {
			r.writeFailures.Add(1)
			if r.metrics != nil {
				r.metrics.recordWriteFailure()
			}
		}
	}

	drainQueue := func(maxBatch int) {
		batch := make([]writeItem, 0, maxBatch)
		for len(batch) < maxBatch {
			select {
			case it := <-r.queue:
				batch = append(batch, it)
			default:
				flushBatch(batch)
				return
			}
		}
		flushBatch(batch)
	}

	drainAll := func() {
		for len(r.queue) > 0 {
			drainQueue(32)
		}
	}

	for {
		select {
		case it := <-r.queue:
			batch := make([]writeItem, 1, 32)
			batch[0] = it
			for len(batch) < 32 {
				select {
				case more := <-r.queue:
					batch = append(batch, more)
				default:
					goto write
				}
			}
		write:
			flushBatch(batch)

		case cmd := <-r.cmdCh:
			switch cmd.kind {
			case cmdFlush:
				drainAll()
				cmd.done <- nil
			case cmdClear:
				// Discard all previously queued diagnostic events and pending rollups before clearing persisted tables.
				pendingRollups = nil
				for {
					select {
					case <-r.queue:
					default:
						goto doClear
					}
				}
			doClear:
				var err error
				if r.store != nil {
					ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
					err = r.store.Clear(ctx)
					cancel()
				}
				cmd.done <- err
			case cmdRollup:
				var bucket *SystemRollupBucket
				if r.store != nil {
					b := r.buildRollupBucket(cmd.partial)
					bucket = &b
				}
				cmd.done <- flushPendingRollups(bucket)
			}

		case <-tickCh:
			if r.store != nil {
				b := r.buildRollupBucket(false)
				_ = flushPendingRollups(&b)
			}

		case <-r.stopCh:
			drainAll()
			return
		}
	}
}

func (r *Recorder) buildRollupBucket(partial bool) SystemRollupBucket {
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()

	rtSnap, memStats := readRuntimeSnapshot()
	iv := r.metrics.takeInterval(r.nowFn(), memStats)

	r.probeMu.RLock()
	storageProbe := r.storageProbe
	serverProbe := r.serverProbe
	r.probeMu.RUnlock()

	var appSize, appWal int64
	if storageProbe != nil {
		res := storageProbe(ctx)
		appSize = res.AppDB.SizeBytes
		appWal = res.AppDB.WalBytes
	}
	var logsStats DBFileStats
	if r.store != nil && r.store.Available() {
		logsStats, _, _, _, _ = r.store.ProbeLogsDB(ctx)
	}

	activeSessions := 0
	if serverProbe != nil {
		activeSessions = serverProbe().ActiveSessions
	}

	instID, ver, commit := r.identity()
	uptimeSec := max(int64(r.nowFn().Sub(r.bootTime).Seconds()), 0)

	return SystemRollupBucket{
		BucketStart: formatTimestamp(iv.bucketStart),
		BucketEnd:   formatTimestamp(iv.bucketEnd),
		InstanceID:  instID,
		Version:     ver,
		Commit:      commit,
		Partial:     partial,
		Gauges: RollupGauges{
			UptimeSeconds:   uptimeSec,
			Goroutines:      rtSnap.Goroutines,
			HeapAllocBytes:  rtSnap.HeapAllocBytes,
			HeapInuseBytes:  rtSnap.HeapInuseBytes,
			HeapObjects:     rtSnap.HeapObjects,
			SysBytes:        rtSnap.SysBytes,
			OpenFDs:         rtSnap.OpenFDs,
			ActiveSessions:  activeSessions,
			AppDBSizeBytes:  appSize,
			AppDBWalBytes:   appWal,
			LogsDBSizeBytes: logsStats.SizeBytes,
			LogsDBWalBytes:  logsStats.WalBytes,
			QueueDepth:      len(r.queue),
			QueueHighWater:  int(r.queueHighWater.Load()),
		},
		Runtime:    iv.runtime,
		Storage:    iv.storage,
		HTTP:       iv.http,
		Subsystems: iv.subsystems,
	}
}

// ListOperations queries recent persisted operations.
func (r *Recorder) ListOperations(ctx context.Context, q OperationsQuery) (OperationsPage, error) {
	if r == nil || r.noop || r.store == nil || !r.store.Available() {
		return OperationsPage{}, ErrStoreUnavailable
	}
	// Snapshot activeOps BEFORE flushing so any operation that leaves activeOps
	// before this snapshot already has its terminal upsert queued for Flush.
	r.activeMu.RLock()
	activeCopy := make(map[string]*OperationTracker, len(r.activeOps))
	for k, v := range r.activeOps {
		activeCopy[k] = v
	}
	r.activeMu.RUnlock()
	if err := r.Flush(ctx); err != nil && ctx.Err() != nil {
		return OperationsPage{}, ctx.Err()
	}
	if !r.store.Available() {
		return OperationsPage{}, ErrStoreUnavailable
	}
	instID, _, _ := r.identity()
	return r.store.ListOperations(ctx, q, instID, activeCopy)
}

// GetOperation returns full operation detail and timeline for operationID.
func (r *Recorder) GetOperation(ctx context.Context, operationID string) (OperationDetail, error) {
	if r == nil || r.noop || r.store == nil || !r.store.Available() {
		return OperationDetail{}, ErrStoreUnavailable
	}
	// Snapshot activeOps BEFORE flushing so if active is nil, any terminal upsert
	// enqueued before Finish deleted opID is already in r.queue and drained by Flush.
	r.activeMu.RLock()
	active := r.activeOps[operationID]
	r.activeMu.RUnlock()
	if err := r.Flush(ctx); err != nil && ctx.Err() != nil {
		return OperationDetail{}, ctx.Err()
	}
	if !r.store.Available() {
		return OperationDetail{}, ErrStoreUnavailable
	}
	instID, _, _ := r.identity()
	return r.store.GetOperation(ctx, operationID, instID, active)
}

// ListHistory queries persisted 15-minute system rollup buckets.
func (r *Recorder) ListHistory(ctx context.Context, q HistoryQuery) (HistoryPage, error) {
	if r == nil || r.noop || r.store == nil || !r.store.Available() {
		return HistoryPage{}, ErrStoreUnavailable
	}
	return r.store.ListHistory(ctx, q)
}

// Snapshot assembles a live point-in-time Snapshot document, degrading individual
// storage or backup sections gracefully if a probe fails.
func (r *Recorder) Snapshot(ctx context.Context) Snapshot {
	now := time.Now()
	if r != nil && r.nowFn != nil {
		now = r.nowFn()
	}
	rtSnap, _ := readRuntimeSnapshot()
	if r == nil || r.noop {
		return Snapshot{
			SchemaVersion: SchemaVersion,
			GeneratedAt:   formatTimestamp(now),
			Runtime:       rtSnap,
			HTTP:          HTTPSnapshot{Routes: map[string]RouteMetrics{}},
			Subsystems: SubsystemsSnapshot{
				Scheduler:     map[string]SchedulerTaskMetrics{},
				Notifications: map[string]NotificationProviderMetrics{},
				Backups:       BackupMetrics{Status: "degraded", ReasonCode: ReasonNotConfigured},
			},
			Capture:     CaptureHealth{Enabled: false, StoreAvailable: false},
			SyncRollups: map[string]SyncRollupSummary{},
		}
	}

	instID, ver, commit := r.identity()
	uptimeSec := max(int64(now.Sub(r.bootTime).Seconds()), 0)

	r.probeMu.RLock()
	storageProbe := r.storageProbe
	serverProbe := r.serverProbe
	backupProbe := r.backupProbe
	r.probeMu.RUnlock()

	var storageSnap StorageSnapshot
	if storageProbe != nil {
		res := storageProbe(ctx)
		storageSnap.AppDB = res.AppDB
		storageSnap.Tables = res.Tables
	} else {
		storageSnap.AppDB = DBFileStats{Status: "degraded", ReasonCode: ReasonNotConfigured}
		storageSnap.Tables = TableRowCounts{Status: "degraded", ReasonCode: ReasonNotConfigured}
	}
	reads, writes, lockWaitMs, busyCount, writeLat := r.metrics.storageCounters()
	storageSnap.AppDB.ReadCount = reads
	storageSnap.AppDB.WriteCount = writes
	storageSnap.AppDB.LockWaitTotalMs = lockWaitMs
	storageSnap.AppDB.BusyCount = busyCount
	storageSnap.AppDB.WriteDurationMs = writeLat

	if r.store != nil && r.store.Available() {
		logsStats, logsCount, opsCount, eventsCount, rollupsCount := r.store.ProbeLogsDB(ctx)
		storageSnap.LogsDB = logsStats
		storageSnap.Tables.Logs = logsCount
		storageSnap.Tables.DiagnosticOperations = opsCount
		storageSnap.Tables.DiagnosticEvents = eventsCount
		storageSnap.Tables.DiagnosticRollups = rollupsCount
	} else {
		storageSnap.LogsDB = DBFileStats{Status: "degraded", ReasonCode: ReasonDBClosed}
	}

	var srvRes ServerProbeResult
	if serverProbe != nil {
		srvRes = serverProbe()
	}
	httpSnap := r.metrics.httpSnapshot(srvRes.ActiveSessions, srvRes.ActiveWork)

	backupStatus := "ok"
	backupReason := ""
	var backupBytes int64
	if backupProbe != nil {
		bp := backupProbe()
		if bp.Status != "" {
			backupStatus = bp.Status
		}
		backupReason = bp.ReasonCode
		backupBytes = bp.TotalBytes
	}
	subsystemsSnap := r.metrics.subsystemsSnapshot(backupBytes, backupStatus, backupReason)

	captureHealth := CaptureHealth{
		Enabled:        true,
		StoreAvailable: r.StoreAvailable(),
		QueueDepth:     len(r.queue),
		QueueCapacity:  r.queueCap,
		QueueHighWater: int(r.queueHighWater.Load()),
		DroppedEvents:  r.droppedEvents.Load(),
		WriteFailures:  r.writeFailures.Load(),
		FlushLatencyMs: r.metrics.flushLatencySummary(),
	}

	syncRollups := map[string]SyncRollupSummary{}
	if r.store != nil && r.store.Available() {
		if rollups, err := r.store.SyncRollups(ctx, DefaultSyncRollupWindow); err == nil && rollups != nil {
			syncRollups = rollups
		}
	}

	return Snapshot{
		SchemaVersion: SchemaVersion,
		GeneratedAt:   formatTimestamp(now),
		InstanceID:    instID,
		Version:       ver,
		Commit:        commit,
		UptimeSeconds: uptimeSec,
		Runtime:       rtSnap,
		Storage:       storageSnap,
		HTTP:          httpSnap,
		Subsystems:    subsystemsSnap,
		Capture:       captureHealth,
		SyncRollups:   syncRollups,
	}
}
