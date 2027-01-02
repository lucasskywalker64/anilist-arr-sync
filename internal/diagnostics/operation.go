package diagnostics

import (
	"maps"
	"math"
	"runtime"
	"slices"
	"sync"
	"sync/atomic"
	"time"
)

// DependencyCall captures metrics for a single outbound dependency HTTP attempt or call.
type DependencyCall struct {
	Target            string
	Operation         string
	StatusCode        int
	BytesRead         int64
	NetworkDurationMs int64
	DecodeDurationMs  int64
	RetryWaitMs       int64
	TotalDurationMs   int64
	Retries           int
	Failed            bool
}

// OperationStartParams specifies immutable metadata for a new Operation.
type OperationStartParams struct {
	OperationID string
	Kind        string
	Trigger     string
	DryRun      bool
	RequestID   string
}

// OperationTracker accumulates structured timeline events and efficiency metrics
// for one in-flight Operation. All methods are nil-safe and become no-ops when
// the tracker is nil or attached to a no-op recorder.
type OperationTracker struct {
	recorder   *Recorder
	noop       bool
	id         string
	kind       string
	trigger    string
	dryRun     bool
	requestID  string
	instanceID string
	version    string
	commit     string
	startedAt  time.Time
	startMono  time.Time

	startAlloc   uint64
	startMallocs uint64
	startNumGC   uint32

	nextSeq atomic.Int64

	mu                 sync.Mutex
	finished           bool
	finishedAt         time.Time
	durationMs         int64
	outcome            string
	reasonCode         string
	historyPersistence string
	syncRunID          *int64
	droppedEvents      int
	failureDetails     int
	omittedDetails     int
	itemLoopDuration   time.Duration
	itemReservoir      Reservoir
	stats              OperationStats
	events             []OperationEvent
}

func newNoopOperationTracker(id, requestID string) *OperationTracker {
	if id == "" {
		id = NewID()
	}
	return &OperationTracker{
		noop:      true,
		id:        id,
		requestID: requestID,
	}
}

// ID returns the opaque operation identifier.
func (o *OperationTracker) ID() string {
	if o == nil {
		return ""
	}
	return o.id
}

// RequestID returns the associated HTTP requestId if the operation originated via web API.
func (o *OperationTracker) RequestID() string {
	if o == nil {
		return ""
	}
	return o.requestID
}

// SetDryRun updates the effective dry-run flag once resolved by the orchestrator.
func (o *OperationTracker) SetDryRun(dryRun bool) {
	if o == nil || o.noop {
		return
	}
	o.mu.Lock()
	o.dryRun = dryRun
	o.mu.Unlock()
}

func (o *OperationTracker) now() time.Time {
	if o != nil && o.recorder != nil && o.recorder.nowFn != nil {
		return o.recorder.nowFn()
	}
	return time.Now()
}

func (o *OperationTracker) appendEvent(ev OperationEvent) {
	ev.Sequence = o.nextSeq.Add(1)
	if ev.Timestamp == "" {
		ev.Timestamp = formatTimestamp(o.now())
	}
	o.mu.Lock()
	if len(o.events) < 256 {
		o.events = append(o.events, ev)
	}
	o.mu.Unlock()

	if o.recorder != nil {
		if !o.recorder.enqueueEvent(o.id, ev) {
			o.mu.Lock()
			o.droppedEvents++
			o.mu.Unlock()
		}
	}
}

// RecordPhase appends a phase.finished timeline event.
func (o *OperationTracker) RecordPhase(phase, outcome, reasonCode string, duration time.Duration, counts map[string]int64) {
	if o == nil || o.noop {
		return
	}
	durMs := max(duration.Milliseconds(), 0)
	var copiedCounts map[string]int64
	if len(counts) > 0 {
		copiedCounts = maps.Clone(counts)
	}
	o.appendEvent(OperationEvent{
		Event:      EventPhaseFinished,
		Phase:      phase,
		Outcome:    outcome,
		ReasonCode: reasonCode,
		DurationMs: &durMs,
		Counts:     copiedCounts,
	})
}

// RecordMappingOutcome records mapping preparation results and Fribb ingestion throughput.
func (o *OperationTracker) RecordMappingOutcome(outcome string, cacheAge time.Duration, batches, rows int, duration time.Duration) {
	if o == nil || o.noop {
		return
	}
	ageSec := int64(0)
	if cacheAge > 0 {
		ageSec = int64(cacheAge.Seconds())
	}
	rowsPerSec := 0.0
	if rows > 0 && duration > 0 {
		rowsPerSec = round2(float64(rows) / duration.Seconds())
	}

	o.mu.Lock()
	o.stats.Mapping = MappingStats{
		Outcome:         outcome,
		CacheAgeSeconds: ageSec,
		FribbBatches:    batches,
		FribbRows:       rows,
		FribbRowsPerSec: rowsPerSec,
	}
	o.mu.Unlock()
}

// RecordDependencyCall records HTTP metrics for one fixed named dependency operation.
func (o *OperationTracker) RecordDependencyCall(call DependencyCall) {
	if o == nil || o.noop {
		return
	}
	if call.Operation == "" {
		return
	}
	o.mu.Lock()
	defer o.mu.Unlock()

	if o.stats.Dependencies == nil {
		o.stats.Dependencies = make(map[string]DependencyStats)
	}
	dep := o.stats.Dependencies[call.Operation]
	dep.Target = call.Target
	dep.Operation = call.Operation
	dep.Attempts++
	dep.Retries += max(call.Retries, 0)
	dep.BytesRead += max(call.BytesRead, 0)
	dep.NetworkDurationMs += max(call.NetworkDurationMs, 0)
	dep.DecodeDurationMs += max(call.DecodeDurationMs, 0)
	dep.RetryWaitMs += max(call.RetryWaitMs, 0)
	dep.TotalDurationMs += max(call.TotalDurationMs, 0)
	if call.Failed {
		dep.Errors++
	}
	addStatusBucket(&dep.Status2xx, &dep.Status304, &dep.Status429, &dep.Status4xx, &dep.Status5xx, call.StatusCode)
	o.stats.Dependencies[call.Operation] = dep
	o.stats.OutboundCalls++

	if call.Target == "anilist" {
		al := &o.stats.AniList
		al.HTTPAttempts++
		al.Retries += max(call.Retries, 0)
		al.BytesRead += max(call.BytesRead, 0)
		al.NetworkDurationMs += max(call.NetworkDurationMs, 0)
		al.DecodeDurationMs += max(call.DecodeDurationMs, 0)
		addStatusBucket(&al.Status2xx, &al.Status304, &al.Status429, &al.Status4xx, &al.Status5xx, call.StatusCode)
	}
}

func addStatusBucket(s2xx, s304, s429, s4xx, s5xx *int, code int) {
	switch {
	case code >= 200 && code < 300:
		*s2xx++
	case code == 304:
		*s304++
	case code == 429:
		*s429++
	case code >= 400 && code < 500:
		*s4xx++
	case code >= 500 && code < 600:
		*s5xx++
	}
}

// RecordAniListChunk increments the AniList GraphQL chunk count for this operation.
func (o *OperationTracker) RecordAniListChunk() {
	if o == nil || o.noop {
		return
	}
	o.mu.Lock()
	o.stats.AniList.Chunks++
	o.mu.Unlock()
}

// RecordAniListRateLimit records AniList rate-limit headroom and pacing wait metrics.
func (o *OperationTracker) RecordAniListRateLimit(remaining *int, adaptedRPM int, cooldownWait, backoffWait time.Duration) {
	if o == nil || o.noop {
		return
	}
	o.mu.Lock()
	defer o.mu.Unlock()
	al := &o.stats.AniList
	if remaining != nil {
		v := *remaining
		if al.MinRateLimitRemaining == nil || v < *al.MinRateLimitRemaining {
			al.MinRateLimitRemaining = &v
		}
	}
	if adaptedRPM > 0 {
		al.AdaptedRPM = adaptedRPM
	}
	if cooldownWait > 0 {
		al.CooldownWaitMs += cooldownWait.Milliseconds()
	}
	if backoffWait > 0 {
		al.BackoffWaitMs += backoffWait.Milliseconds()
	}
}

// RecordFailure appends a bounded failure.detail event (at most DefaultMaxFailureDetails per operation).
// Only allowlisted codes and HTTP status integers are recorded; never raw errors, titles, IDs, or URLs.
func (o *OperationTracker) RecordFailure(phase, target, operation, reasonCode string, httpStatus int) {
	if o == nil || o.noop {
		return
	}
	o.mu.Lock()
	maxDetails := DefaultMaxFailureDetails
	if o.recorder != nil && o.recorder.maxFailureDetails > 0 {
		maxDetails = o.recorder.maxFailureDetails
	}
	if o.failureDetails >= maxDetails {
		o.omittedDetails++
		o.mu.Unlock()
		return
	}
	o.failureDetails++
	o.mu.Unlock()

	o.appendEvent(OperationEvent{
		Event:      EventFailureDetail,
		Phase:      phase,
		Target:     target,
		Operation:  operation,
		ReasonCode: reasonCode,
		HTTPStatus: httpStatus,
	})
}

// RecordItemDuration adds a single item-loop duration observation to the operation reservoir.
func (o *OperationTracker) RecordItemDuration(d time.Duration) {
	if o == nil || o.noop {
		return
	}
	o.mu.Lock()
	o.itemReservoir.Add(d.Milliseconds())
	o.mu.Unlock()
}

// SetItemsScanned records the total number of watchlist entries entering the item loop.
func (o *OperationTracker) SetItemsScanned(n int) {
	if o == nil || o.noop {
		return
	}
	o.mu.Lock()
	o.stats.ItemsScanned = max(n, 0)
	o.mu.Unlock()
}

// SetItemLoopDuration records the elapsed duration of the item processing loop
// used to compute item loop throughput (itemsPerSec).
func (o *OperationTracker) SetItemLoopDuration(d time.Duration) {
	if o == nil || o.noop {
		return
	}
	o.mu.Lock()
	if d > 0 {
		o.itemLoopDuration = d
	}
	o.mu.Unlock()
}

// RecordDecision increments a typed item-decision counter.
func (o *OperationTracker) RecordDecision(decision string) {
	if o == nil || o.noop {
		return
	}
	o.mu.Lock()
	d := &o.stats.Decisions
	switch decision {
	case ReasonFormatDiscarded:
		d.FormatDiscarded++
	case ReasonStatusFiltered:
		d.StatusFiltered++
	case ReasonBlocklisted:
		d.Blocklisted++
	case ReasonResolvedOverride:
		d.ResolvedOverride++
	case ReasonResolvedFribb:
		d.ResolvedFribb++
	case ReasonUnmapped:
		d.ReviewDiverted++
		d.ReviewDivertedUnmapped++
	case ReasonSpecialWithoutMapping:
		d.ReviewDiverted++
		d.ReviewDivertedSpecial++
	case ReasonNoChange:
		d.NoChange++
	case ReasonStagedInserted:
		d.StagedInserted++
	case ReasonStagedDeduplicated:
		d.StagedDeduplicated++
	case ReasonDispatchedSuccess:
		d.DispatchedSuccess++
	case ReasonDispatchedFailed:
		d.DispatchedFailed++
	case ReasonTargetNotConfigured:
		d.SkippedTargetUnconfigured++
	case ReasonReviewBlocked:
		d.SkippedReviewBlocked++
	case ReasonSharedLibraryFailed:
		d.SharedLibraryFailureAffected++
	}
	o.mu.Unlock()
}

// RecordSyncCache increments hit, miss, or invalidation counters for one per-run syncCache map.
func (o *OperationTracker) RecordSyncCache(cacheName, event string) {
	if o == nil || o.noop {
		return
	}
	o.mu.Lock()
	var counter *CacheCounter
	switch cacheName {
	case "seriesByTVDB":
		counter = &o.stats.Cache.SeriesByTVDB
	case "moviesByTMDB":
		counter = &o.stats.Cache.MoviesByTMDB
	case "seriesMetadata":
		counter = &o.stats.Cache.SeriesMetadata
	case "episodesBySeries":
		counter = &o.stats.Cache.EpisodesBySeries
	case "tagsByService":
		counter = &o.stats.Cache.TagsByService
	}
	if counter != nil {
		switch event {
		case "hit":
			counter.Hits++
		case "miss":
			counter.Misses++
		case "invalidation":
			counter.Invalidations++
		}
	}
	o.mu.Unlock()
}

// SetLibraryLoaded records the number of items loaded into the per-run Sonarr or Radarr cache.
func (o *OperationTracker) SetLibraryLoaded(service string, count int) {
	if o == nil || o.noop {
		return
	}
	o.mu.Lock()
	switch service {
	case "sonarr":
		o.stats.Cache.SonarrSeriesLoaded = max(count, 0)
	case "radarr":
		o.stats.Cache.RadarrMoviesLoaded = max(count, 0)
	}
	o.mu.Unlock()
}

// RecordDBRead attributes a SQLite read call to this operation.
func (o *OperationTracker) RecordDBRead() {
	if o == nil || o.noop {
		return
	}
	o.mu.Lock()
	o.stats.DB.Reads++
	o.mu.Unlock()
}

// RecordDBWrite attributes a SQLite write transaction to this operation.
func (o *OperationTracker) RecordDBWrite(duration, lockWait time.Duration, busy bool) {
	if o == nil || o.noop {
		return
	}
	o.mu.Lock()
	o.stats.DB.Writes++
	o.stats.DB.WriteDurationMs += max(duration.Milliseconds(), 0)
	o.stats.DB.LockWaitMs += max(lockWait.Milliseconds(), 0)
	if busy {
		o.stats.DB.BusyCount++
	}
	o.mu.Unlock()
}

// RecordSyncedMediaUpsert counts a synced_media upsert performed during this operation.
func (o *OperationTracker) RecordSyncedMediaUpsert() {
	if o == nil || o.noop {
		return
	}
	o.mu.Lock()
	o.stats.DB.SyncedMediaUpserts++
	o.mu.Unlock()
}

// RecordHistoryPersistence records the independent result of committing sync_history.
// syncRunID is retained and emitted ONLY when status == HistoryPersistenceCommitted.
func (o *OperationTracker) RecordHistoryPersistence(status string, syncRunID int64, duration time.Duration) {
	if o == nil || o.noop {
		return
	}
	durMs := max(duration.Milliseconds(), 0)
	o.mu.Lock()
	o.historyPersistence = status
	var emittedRunID *int64
	if status == HistoryPersistenceCommitted && syncRunID > 0 {
		id := syncRunID
		o.syncRunID = &id
		emittedRunID = &id
	} else {
		o.syncRunID = nil
	}
	o.mu.Unlock()

	outcome := OutcomeSuccess
	reasonCode := ""
	switch status {
	case HistoryPersistenceFailed:
		outcome = OutcomeFailed
		reasonCode = ReasonHistoryWriteFailed
	case HistoryPersistenceNotAttempted:
		outcome = OutcomeSkipped
	}
	o.appendEvent(OperationEvent{
		Event:              EventPhaseFinished,
		Phase:              "persist_history",
		Outcome:            outcome,
		ReasonCode:         reasonCode,
		HistoryPersistence: status,
		SyncRunID:          emittedRunID,
		DurationMs:         &durMs,
	})
}

// Finish finalizes the operation, emits dependency summary events and operation.finished,
// and enqueues the final operation summary for persistence. Safe to call more than once.
func (o *OperationTracker) Finish(outcome, reasonCode string) {
	if o == nil || o.noop {
		return
	}

	var ms runtime.MemStats
	runtime.ReadMemStats(&ms)

	o.mu.Lock()
	if o.finished {
		o.mu.Unlock()
		return
	}
	o.finished = true
	now := o.now()
	o.finishedAt = now.UTC()
	o.durationMs = max(now.Sub(o.startMono).Milliseconds(), 0)
	if outcome == "" {
		outcome = OutcomeUnknown
	}
	o.outcome = outcome
	o.reasonCode = reasonCode

	// Compute derived stats.
	o.stats.ItemDurationMs = o.itemReservoir.Summary()
	if o.stats.ItemsScanned > 0 {
		loopDur := o.itemLoopDuration
		if loopDur <= 0 {
			loopDur = now.Sub(o.startMono)
		}
		if sec := loopDur.Seconds(); sec > 0 {
			o.stats.ItemsPerSec = round2(float64(o.stats.ItemsScanned) / sec)
		}
		o.stats.OutboundCallsPerItem = round2(float64(o.stats.OutboundCalls) / float64(o.stats.ItemsScanned))
	}
	o.stats.Cache.HitRatio = computeSyncCacheHitRatio(o.stats.Cache)

	if ms.TotalAlloc >= o.startAlloc {
		o.stats.RuntimeDelta.AllocBytes = ms.TotalAlloc - o.startAlloc
	}
	if ms.Mallocs >= o.startMallocs {
		o.stats.RuntimeDelta.Mallocs = ms.Mallocs - o.startMallocs
	}
	if ms.NumGC >= o.startNumGC {
		o.stats.RuntimeDelta.GCCycles = ms.NumGC - o.startNumGC
	}

	// Copy dependency summaries sorted deterministically by operation name.
	depNames := make([]string, 0, len(o.stats.Dependencies))
	for name := range o.stats.Dependencies {
		depNames = append(depNames, name)
	}
	slices.Sort(depNames)
	depList := make([]DependencyStats, 0, len(depNames))
	for _, name := range depNames {
		depList = append(depList, o.stats.Dependencies[name])
	}

	durMs := o.durationMs
	historyStatus := o.historyPersistence
	var syncRunIDCopy *int64
	if o.syncRunID != nil {
		v := *o.syncRunID
		syncRunIDCopy = &v
	}
	o.mu.Unlock()

	// Emit one dependency.summary event per touched dependency operation.
	for _, dep := range depList {
		depDur := dep.TotalDurationMs
		netDur := dep.NetworkDurationMs
		decDur := dep.DecodeDurationMs
		waitDur := dep.RetryWaitMs
		bytesRead := dep.BytesRead
		depOutcome := OutcomeSuccess
		if dep.Errors > 0 {
			depOutcome = OutcomeFailed
		}
		o.appendEvent(OperationEvent{
			Event:             EventDependencySummary,
			Target:            dep.Target,
			Operation:         dep.Operation,
			Attempts:          dep.Attempts,
			Retries:           dep.Retries,
			Status2xx:         dep.Status2xx,
			Status304:         dep.Status304,
			Status429:         dep.Status429,
			Status4xx:         dep.Status4xx,
			Status5xx:         dep.Status5xx,
			BytesRead:         &bytesRead,
			NetworkDurationMs: &netDur,
			DecodeDurationMs:  &decDur,
			RetryWaitMs:       &waitDur,
			DurationMs:        &depDur,
			Outcome:           depOutcome,
		})
	}

	o.appendEvent(OperationEvent{
		Event:              EventOperationFinished,
		Outcome:            outcome,
		ReasonCode:         reasonCode,
		HistoryPersistence: historyStatus,
		SyncRunID:          syncRunIDCopy,
		DurationMs:         &durMs,
	})

	record := o.toRecord()
	if o.recorder != nil {
		o.recorder.finishOperation(o.id, record)
	}
}

func (o *OperationTracker) toRecord() operationRecord {
	o.mu.Lock()
	defer o.mu.Unlock()
	finishedAtStr := ""
	if !o.finishedAt.IsZero() {
		finishedAtStr = formatTimestamp(o.finishedAt)
	}
	var runID *int64
	if o.syncRunID != nil {
		v := *o.syncRunID
		runID = &v
	}
	statsCopy := o.stats
	if len(o.stats.Dependencies) > 0 {
		statsCopy.Dependencies = maps.Clone(o.stats.Dependencies)
	}
	return operationRecord{
		OperationID:        o.id,
		Kind:               o.kind,
		Trigger:            o.trigger,
		DryRun:             o.dryRun,
		RequestID:          o.requestID,
		SyncRunID:          runID,
		InstanceID:         o.instanceID,
		Version:            o.version,
		Commit:             o.commit,
		StartedAt:          formatTimestamp(o.startedAt),
		FinishedAt:         finishedAtStr,
		DurationMs:         o.durationMs,
		Outcome:            o.outcome,
		ReasonCode:         o.reasonCode,
		HistoryPersistence: o.historyPersistence,
		ExpectedEvents:     o.nextSeq.Load(),
		DroppedEvents:      o.droppedEvents,
		OmittedDetails:     o.omittedDetails,
		Stats:              statsCopy,
	}
}

func (o *OperationTracker) liveDetail() OperationDetail {
	o.mu.Lock()
	defer o.mu.Unlock()
	rec := operationRecord{
		OperationID:        o.id,
		Kind:               o.kind,
		Trigger:            o.trigger,
		DryRun:             o.dryRun,
		RequestID:          o.requestID,
		InstanceID:         o.instanceID,
		Version:            o.version,
		Commit:             o.commit,
		StartedAt:          formatTimestamp(o.startedAt),
		DurationMs:         max(o.now().Sub(o.startMono).Milliseconds(), 0),
		Outcome:            o.outcome,
		ReasonCode:         o.reasonCode,
		HistoryPersistence: o.historyPersistence,
		DroppedEvents:      o.droppedEvents,
		OmittedDetails:     o.omittedDetails,
		Stats:              o.stats,
	}
	if o.syncRunID != nil {
		v := *o.syncRunID
		rec.SyncRunID = &v
	}
	if len(o.stats.Dependencies) > 0 {
		rec.Stats.Dependencies = maps.Clone(o.stats.Dependencies)
	}
	rec.Stats.ItemDurationMs = o.itemReservoir.Summary()
	rec.Stats.Cache.HitRatio = computeSyncCacheHitRatio(rec.Stats.Cache)

	state := OperationStateActive
	if o.finished {
		state = OperationStateFinished
		rec.FinishedAt = formatTimestamp(o.finishedAt)
		rec.DurationMs = o.durationMs
	}
	coverage := CoverageIncomplete
	if o.finished && o.droppedEvents == 0 {
		coverage = CoverageComplete
	}
	eventsCopy := make([]OperationEvent, len(o.events))
	copy(eventsCopy, o.events)
	return OperationDetail{
		SchemaVersion: SchemaVersion,
		OperationSummary: OperationSummary{
			OperationID:        rec.OperationID,
			Kind:               rec.Kind,
			Trigger:            rec.Trigger,
			DryRun:             rec.DryRun,
			RequestID:          rec.RequestID,
			SyncRunID:          rec.SyncRunID,
			InstanceID:         rec.InstanceID,
			Version:            rec.Version,
			Commit:             rec.Commit,
			StartedAt:          rec.StartedAt,
			FinishedAt:         rec.FinishedAt,
			DurationMs:         rec.DurationMs,
			State:              state,
			Outcome:            rec.Outcome,
			ReasonCode:         rec.ReasonCode,
			HistoryPersistence: rec.HistoryPersistence,
			Coverage:           coverage,
			DroppedEvents:      rec.DroppedEvents,
			OmittedDetails:     rec.OmittedDetails,
		},
		Stats:  rec.Stats,
		Events: eventsCopy,
	}
}

func computeSyncCacheHitRatio(c SyncCacheStats) float64 {
	hits := c.SeriesByTVDB.Hits + c.MoviesByTMDB.Hits + c.SeriesMetadata.Hits + c.EpisodesBySeries.Hits + c.TagsByService.Hits
	misses := c.SeriesByTVDB.Misses + c.MoviesByTMDB.Misses + c.SeriesMetadata.Misses + c.EpisodesBySeries.Misses + c.TagsByService.Misses
	total := hits + misses
	if total == 0 {
		return 0
	}
	return round4(float64(hits) / float64(total))
}

func round2(v float64) float64 {
	return math.Round(v*100) / 100
}

func round4(v float64) float64 {
	return math.Round(v*10000) / 10000
}
