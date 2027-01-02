package diagnostics

import (
	"runtime"
	"strings"
	"sync"
	"time"
)

type routeBucket struct {
	count         int64
	status2xx     int64
	status3xx     int64
	status4xx     int64
	status5xx     int64
	responseBytes int64
	latency       Reservoir
}

type notificationBucket struct {
	dispatches int64
	failures   int64
	timeouts   int64
	latency    Reservoir
}

type systemMetrics struct {
	mu               sync.Mutex
	maxTrackedRoutes int

	// Cumulative process-lifetime metrics for /snapshot (never cleared by Clear).
	dbReads         int64
	dbWrites        int64
	dbLockWaitMs    int64
	dbBusyCount     int64
	dbWriteLatency  Reservoir
	routes          map[string]*routeBucket
	servarrCache    CacheCounter
	updateCache     CacheCounter
	authCounts      AuthCounts
	csrfRejections  int64
	schedulerTasks  map[string]*SchedulerTaskMetrics
	notifications   map[string]*notificationBucket
	backupsCreated  int64
	backupsFailed   int64
	backupLastDurMs int64
	backupLastSize  int64
	backupLastPrune int
	flushLatency    Reservoir

	// Interval-scoped accumulators reset on every 15-minute rollup flush.
	intervalStart        time.Time
	lastRuntimeAlloc     uint64
	lastRuntimeNumGC     uint32
	lastRuntimeGCPauseNs uint64

	ivDBReads         int64
	ivDBWrites        int64
	ivDBLockWaitMs    int64
	ivDBBusyCount     int64
	ivDBWriteLatency  Reservoir
	ivHTTPRequests    int64
	ivHTTP2xx         int64
	ivHTTP3xx         int64
	ivHTTP4xx         int64
	ivHTTP5xx         int64
	ivHTTPBytes       int64
	ivHTTPLatency     Reservoir
	ivAuthCounts      AuthCounts
	ivCSRFRejections  int64
	ivServarrCache    CacheCounter
	ivUpdateCache     CacheCounter
	ivSchedRuns       int64
	ivSchedFailures   int64
	ivSchedOverlap    int64
	ivNotifDispatches int64
	ivNotifFailures   int64
	ivNotifTimeouts   int64
	ivBackupsCreated  int64
	ivBackupsFailed   int64
	ivDroppedEvents   int64
	ivWriteFailures   int64
	ivSyncCompleted   int64
	ivSyncFailed      int64
}

func newSystemMetrics(maxRoutes int, intervalStart time.Time) *systemMetrics {
	if maxRoutes <= 0 {
		maxRoutes = DefaultMaxTrackedRoutes
	}
	if intervalStart.IsZero() {
		intervalStart = time.Now().UTC()
	} else {
		intervalStart = intervalStart.UTC()
	}
	var ms runtime.MemStats
	runtime.ReadMemStats(&ms)
	return &systemMetrics{
		maxTrackedRoutes:     maxRoutes,
		routes:               make(map[string]*routeBucket),
		schedulerTasks:       make(map[string]*SchedulerTaskMetrics),
		notifications:        make(map[string]*notificationBucket),
		intervalStart:        intervalStart,
		lastRuntimeAlloc:     ms.TotalAlloc,
		lastRuntimeNumGC:     ms.NumGC,
		lastRuntimeGCPauseNs: ms.PauseTotalNs,
	}
}

func (m *systemMetrics) recordDBRead() {
	m.mu.Lock()
	m.dbReads++
	m.ivDBReads++
	m.mu.Unlock()
}

func (m *systemMetrics) recordDBWrite(duration, lockWait time.Duration, busy bool) {
	durMs := max(duration.Milliseconds(), 0)
	waitMs := max(lockWait.Milliseconds(), 0)
	m.mu.Lock()
	m.dbWrites++
	m.dbLockWaitMs += waitMs
	m.dbWriteLatency.Add(durMs)
	m.ivDBWrites++
	m.ivDBLockWaitMs += waitMs
	m.ivDBWriteLatency.Add(durMs)
	if busy {
		m.dbBusyCount++
		m.ivDBBusyCount++
	}
	m.mu.Unlock()
}

func (m *systemMetrics) recordHTTP(route string, statusCode int, duration time.Duration, respBytes int64) {
	if route == "" {
		route = RouteUnmatched
	}
	durMs := max(duration.Milliseconds(), 0)
	if respBytes < 0 {
		respBytes = 0
	}
	m.mu.Lock()
	defer m.mu.Unlock()

	rb, exists := m.routes[route]
	if !exists {
		if len(m.routes) >= m.maxTrackedRoutes {
			route = RouteOther
			rb = m.routes[route]
		}
		if rb == nil {
			rb = &routeBucket{}
			m.routes[route] = rb
		}
	}
	rb.count++
	rb.responseBytes += respBytes
	rb.latency.Add(durMs)

	m.ivHTTPRequests++
	m.ivHTTPBytes += respBytes
	m.ivHTTPLatency.Add(durMs)

	switch {
	case statusCode >= 200 && statusCode < 300:
		rb.status2xx++
		m.ivHTTP2xx++
	case statusCode >= 300 && statusCode < 400:
		rb.status3xx++
		m.ivHTTP3xx++
	case statusCode >= 400 && statusCode < 500:
		rb.status4xx++
		m.ivHTTP4xx++
	case statusCode >= 500 && statusCode < 600:
		rb.status5xx++
		m.ivHTTP5xx++
	}
}

func (m *systemMetrics) recordServerCache(cacheName, event string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	var cum, iv *CacheCounter
	switch cacheName {
	case "servarrOptions":
		cum = &m.servarrCache
		iv = &m.ivServarrCache
	case "updateStatus":
		cum = &m.updateCache
		iv = &m.ivUpdateCache
	default:
		return
	}
	switch event {
	case "hit":
		cum.Hits++
		iv.Hits++
	case "miss":
		cum.Misses++
		iv.Misses++
	case "refresh":
		cum.Refreshes++
		iv.Refreshes++
	}
}

func (m *systemMetrics) recordAuth(method AuthMethod) {
	m.mu.Lock()
	defer m.mu.Unlock()
	addAuthCount(&m.authCounts, method)
	addAuthCount(&m.ivAuthCounts, method)
}

func addAuthCount(c *AuthCounts, method AuthMethod) {
	switch method {
	case AuthMethodAPIKey:
		c.APIKey++
	case AuthMethodForms:
		c.Forms++
	case AuthMethodBasic:
		c.Basic++
	case AuthMethodLocalBypass:
		c.LocalBypass++
	case AuthMethodAnonymous:
		c.Anonymous++
	case AuthMethodFailed:
		c.Failed++
	}
}

func (m *systemMetrics) recordCSRFRejection() {
	m.mu.Lock()
	m.csrfRejections++
	m.ivCSRFRejections++
	m.mu.Unlock()
}

func normalizeSchedulerTask(name string) string {
	switch strings.ToLower(strings.TrimSpace(name)) {
	case "sync":
		return "sync"
	case "backup":
		return "backup"
	case "update check", "update_check", "update":
		return "update_check"
	default:
		return "other"
	}
}

func (m *systemMetrics) recordSchedulerTask(taskName string, duration, drift time.Duration, failed, overlapSkip bool) {
	key := normalizeSchedulerTask(taskName)
	durMs := max(duration.Milliseconds(), 0)
	driftMs := max(drift.Milliseconds(), 0)
	m.mu.Lock()
	defer m.mu.Unlock()

	t := m.schedulerTasks[key]
	if t == nil {
		t = &SchedulerTaskMetrics{}
		m.schedulerTasks[key] = t
	}
	if overlapSkip {
		t.OverlapSkips++
		t.LastDriftMs = driftMs
		m.ivSchedOverlap++
		return
	}
	t.Runs++
	t.LastDurationMs = durMs
	t.LastDriftMs = driftMs
	m.ivSchedRuns++
	if failed {
		t.Failures++
		m.ivSchedFailures++
	}
}

func normalizeNotificationProvider(provider string) string {
	switch strings.ToLower(strings.TrimSpace(provider)) {
	case "discord":
		return "discord"
	case "webhook":
		return "webhook"
	default:
		return "other"
	}
}

func (m *systemMetrics) recordNotification(provider string, duration time.Duration, failed, timedOut bool) {
	key := normalizeNotificationProvider(provider)
	durMs := max(duration.Milliseconds(), 0)
	m.mu.Lock()
	defer m.mu.Unlock()

	b := m.notifications[key]
	if b == nil {
		b = &notificationBucket{}
		m.notifications[key] = b
	}
	b.dispatches++
	b.latency.Add(durMs)
	m.ivNotifDispatches++
	if failed {
		b.failures++
		m.ivNotifFailures++
	}
	if timedOut {
		b.timeouts++
		m.ivNotifTimeouts++
	}
}

func (m *systemMetrics) recordBackup(duration time.Duration, archiveSize int64, prunedCount int, failed bool) {
	durMs := max(duration.Milliseconds(), 0)
	m.mu.Lock()
	defer m.mu.Unlock()
	m.backupLastDurMs = durMs
	if failed {
		m.backupsFailed++
		m.ivBackupsFailed++
		return
	}
	m.backupsCreated++
	m.ivBackupsCreated++
	m.backupLastSize = max(archiveSize, 0)
	m.backupLastPrune = max(prunedCount, 0)
}

func (m *systemMetrics) recordFlushLatency(d time.Duration) {
	m.mu.Lock()
	m.flushLatency.Add(d.Milliseconds())
	m.mu.Unlock()
}

func (m *systemMetrics) recordDroppedEvent() {
	m.mu.Lock()
	m.ivDroppedEvents++
	m.mu.Unlock()
}

func (m *systemMetrics) recordWriteFailure() {
	m.mu.Lock()
	m.ivWriteFailures++
	m.mu.Unlock()
}

func (m *systemMetrics) recordSyncCompleted(failed bool) {
	m.mu.Lock()
	m.ivSyncCompleted++
	if failed {
		m.ivSyncFailed++
	}
	m.mu.Unlock()
}

func (m *systemMetrics) storageCounters() (reads, writes, lockWaitMs, busy int64, latency LatencySummary) {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.dbReads, m.dbWrites, m.dbLockWaitMs, m.dbBusyCount, m.dbWriteLatency.Summary()
}

func (m *systemMetrics) httpSnapshot(activeSessions int, activeWork ActiveWorkSnapshot) HTTPSnapshot {
	m.mu.Lock()
	defer m.mu.Unlock()
	routes := make(map[string]RouteMetrics, len(m.routes))
	for k, rb := range m.routes {
		routes[k] = RouteMetrics{
			Count:         rb.count,
			Status2xx:     rb.status2xx,
			Status3xx:     rb.status3xx,
			Status4xx:     rb.status4xx,
			Status5xx:     rb.status5xx,
			ResponseBytes: rb.responseBytes,
			DurationMs:    rb.latency.Summary(),
		}
	}
	return HTTPSnapshot{
		Routes: routes,
		Caches: ServerCachesSnapshot{
			ServarrOptions: m.servarrCache,
			UpdateStatus:   m.updateCache,
		},
		ActiveSessions: activeSessions,
		AuthCounts:     m.authCounts,
		CSRFRejections: m.csrfRejections,
		ActiveWork:     activeWork,
	}
}

func (m *systemMetrics) subsystemsSnapshot(backupDirBytes int64, backupStatus, backupReason string) SubsystemsSnapshot {
	m.mu.Lock()
	defer m.mu.Unlock()
	sched := make(map[string]SchedulerTaskMetrics, len(m.schedulerTasks))
	for k, v := range m.schedulerTasks {
		sched[k] = *v
	}
	notifs := make(map[string]NotificationProviderMetrics, len(m.notifications))
	for k, v := range m.notifications {
		notifs[k] = NotificationProviderMetrics{
			Dispatches: v.dispatches,
			Failures:   v.failures,
			Timeouts:   v.timeouts,
			LatencyMs:  v.latency.Summary(),
		}
	}
	if backupStatus == "" {
		backupStatus = "ok"
	}
	return SubsystemsSnapshot{
		Scheduler:     sched,
		Notifications: notifs,
		Backups: BackupMetrics{
			Status:               backupStatus,
			ReasonCode:           backupReason,
			CreatedCount:         m.backupsCreated,
			FailedCount:          m.backupsFailed,
			LastDurationMs:       m.backupLastDurMs,
			LastArchiveSizeBytes: m.backupLastSize,
			LastPrunedCount:      m.backupLastPrune,
			TotalBackupDirBytes:  backupDirBytes,
		},
	}
}

func (m *systemMetrics) flushLatencySummary() LatencySummary {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.flushLatency.Summary()
}

type intervalSnapshot struct {
	bucketStart time.Time
	bucketEnd   time.Time
	runtime     RollupRuntimeDelta
	storage     RollupStorageDelta
	http        RollupHTTPDelta
	subsystems  RollupSubsystemsDelta
}

func (m *systemMetrics) takeInterval(now time.Time, ms runtime.MemStats) intervalSnapshot {
	m.mu.Lock()
	defer m.mu.Unlock()

	start := m.intervalStart
	end := now.UTC()
	if end.Before(start) {
		end = start
	}
	m.intervalStart = end

	var rtDelta RollupRuntimeDelta
	if ms.TotalAlloc >= m.lastRuntimeAlloc {
		rtDelta.AllocBytes = ms.TotalAlloc - m.lastRuntimeAlloc
	}
	if ms.NumGC >= m.lastRuntimeNumGC {
		rtDelta.GCCycles = ms.NumGC - m.lastRuntimeNumGC
	}
	if ms.PauseTotalNs >= m.lastRuntimeGCPauseNs {
		// #nosec G115 -- elapsed GC pause duration in ms fits comfortably in int64
		rtDelta.GCPauseMs = int64((ms.PauseTotalNs - m.lastRuntimeGCPauseNs) / uint64(time.Millisecond))
	}
	m.lastRuntimeAlloc = ms.TotalAlloc
	m.lastRuntimeNumGC = ms.NumGC
	m.lastRuntimeGCPauseNs = ms.PauseTotalNs

	snap := intervalSnapshot{
		bucketStart: start,
		bucketEnd:   end,
		runtime:     rtDelta,
		storage: RollupStorageDelta{
			ReadCount:       m.ivDBReads,
			WriteCount:      m.ivDBWrites,
			WriteDurationMs: m.ivDBWriteLatency.SnapshotAndReset(),
			LockWaitTotalMs: m.ivDBLockWaitMs,
			BusyCount:       m.ivDBBusyCount,
		},
		http: RollupHTTPDelta{
			TotalRequests:  m.ivHTTPRequests,
			Status2xx:      m.ivHTTP2xx,
			Status3xx:      m.ivHTTP3xx,
			Status4xx:      m.ivHTTP4xx,
			Status5xx:      m.ivHTTP5xx,
			ResponseBytes:  m.ivHTTPBytes,
			DurationMs:     m.ivHTTPLatency.SnapshotAndReset(),
			AuthCounts:     m.ivAuthCounts,
			CSRFRejections: m.ivCSRFRejections,
			Caches: ServerCachesSnapshot{
				ServarrOptions: m.ivServarrCache,
				UpdateStatus:   m.ivUpdateCache,
			},
		},
		subsystems: RollupSubsystemsDelta{
			SchedulerRuns:          m.ivSchedRuns,
			SchedulerFailures:      m.ivSchedFailures,
			SchedulerOverlapSkips:  m.ivSchedOverlap,
			NotificationDispatches: m.ivNotifDispatches,
			NotificationFailures:   m.ivNotifFailures,
			NotificationTimeouts:   m.ivNotifTimeouts,
			BackupsCreated:         m.ivBackupsCreated,
			BackupsFailed:          m.ivBackupsFailed,
			CaptureDroppedEvents:   m.ivDroppedEvents,
			CaptureWriteFailures:   m.ivWriteFailures,
			SyncRunsCompleted:      m.ivSyncCompleted,
			SyncRunsFailed:         m.ivSyncFailed,
		},
	}

	m.ivDBReads = 0
	m.ivDBWrites = 0
	m.ivDBLockWaitMs = 0
	m.ivDBBusyCount = 0
	m.ivHTTPRequests = 0
	m.ivHTTP2xx = 0
	m.ivHTTP3xx = 0
	m.ivHTTP4xx = 0
	m.ivHTTP5xx = 0
	m.ivHTTPBytes = 0
	m.ivAuthCounts = AuthCounts{}
	m.ivCSRFRejections = 0
	m.ivServarrCache = CacheCounter{}
	m.ivUpdateCache = CacheCounter{}
	m.ivSchedRuns = 0
	m.ivSchedFailures = 0
	m.ivSchedOverlap = 0
	m.ivNotifDispatches = 0
	m.ivNotifFailures = 0
	m.ivNotifTimeouts = 0
	m.ivBackupsCreated = 0
	m.ivBackupsFailed = 0
	m.ivDroppedEvents = 0
	m.ivWriteFailures = 0
	m.ivSyncCompleted = 0
	m.ivSyncFailed = 0

	return snap
}

func readRuntimeSnapshot() (RuntimeSnapshot, runtime.MemStats) {
	var ms runtime.MemStats
	runtime.ReadMemStats(&ms)
	var recentMs int64
	if ms.NumGC > 0 {
		// #nosec G115 -- GC pause duration in ms fits comfortably in int64
		recentMs = int64(ms.PauseNs[(ms.NumGC+255)%256] / uint64(time.Millisecond))
	}
	// #nosec G115 -- total GC pause duration in ms fits comfortably in int64
	totalMs := int64(ms.PauseTotalNs / uint64(time.Millisecond))
	return RuntimeSnapshot{
		Goroutines:      runtime.NumGoroutine(),
		HeapAllocBytes:  ms.HeapAlloc,
		HeapInuseBytes:  ms.HeapInuse,
		HeapObjects:     ms.HeapObjects,
		SysBytes:        ms.Sys,
		TotalAllocBytes: ms.TotalAlloc,
		NumGC:           ms.NumGC,
		GCPauseRecentMs: recentMs,
		GCPauseTotalMs:  totalMs,
		OpenFDs:         openFDCount(),
	}, ms
}
