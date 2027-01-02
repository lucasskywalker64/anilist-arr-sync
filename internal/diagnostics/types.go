// Package diagnostics provides local Sync Run operation timelines, per-run
// efficiency metrics, live system statistics, and durable 15-minute system
// rollup storage backed by logs.db.
package diagnostics

import (
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"time"
)

const (
	// SchemaVersion is the versioned JSON contract for all diagnostics endpoints.
	SchemaVersion = 1

	// DefaultRetentionDays is the fixed multi-day retention window for persisted diagnostics.
	DefaultRetentionDays = 30
	// DefaultRetentionWindow is the retention duration corresponding to DefaultRetentionDays.
	DefaultRetentionWindow = DefaultRetentionDays * 24 * time.Hour

	// DefaultMaxOperations is the hard safety cap on retained operation rows in logs.db.
	DefaultMaxOperations = 500
	// DefaultMaxEvents is the hard safety cap on retained timeline event rows in logs.db.
	DefaultMaxEvents = 2000
	// DefaultMaxRollups is the hard safety cap on retained 15-minute system rollup rows (30 days = 2880 + restart headroom).
	DefaultMaxRollups = 3000

	// DefaultQueueSize is the bounded async queue capacity for persisted diagnostic records.
	DefaultQueueSize = 512
	// DefaultMaxFailureDetails caps representative failure events per operation.
	DefaultMaxFailureDetails = 12
	// DefaultRollupInterval is the fixed cadence for durable system rollup buckets.
	DefaultRollupInterval = 15 * time.Minute
	// DefaultMaxTrackedRoutes bounds HTTP route metric cardinality.
	DefaultMaxTrackedRoutes = 128
	// DefaultSyncRollupWindow is the number of recent completed sync operations aggregated into cross-run rollups.
	DefaultSyncRollupWindow = 50
)

// Operation kinds.
const (
	OperationKindSync = "sync"
)

// Operation lifecycle states.
const (
	OperationStateActive     = "active"
	OperationStateFinished   = "finished"
	OperationStateIncomplete = "incomplete"
)

// Operation outcomes.
const (
	OutcomeSuccess = "success"
	OutcomePartial = "partial"
	OutcomeFailed  = "failed"
	OutcomeSkipped = "skipped"
	OutcomeUnknown = "unknown"
)

// History persistence outcomes.
const (
	HistoryPersistenceCommitted    = "committed"
	HistoryPersistenceFailed       = "failed"
	HistoryPersistenceNotAttempted = "not_attempted"
)

// Timeline coverage states.
const (
	CoverageComplete   = "complete"
	CoverageIncomplete = "incomplete"
)

// Timeline event types.
const (
	EventOperationStarted  = "operation.started"
	EventPhaseFinished     = "phase.finished"
	EventDependencySummary = "dependency.summary"
	EventFailureDetail     = "failure.detail"
	EventOperationFinished = "operation.finished"
)

// Mapping outcomes.
const (
	MappingReused      = "reused"
	MappingRefreshed   = "refreshed"
	MappingNotModified = "not_modified"
	MappingFallback    = "fallback"
	MappingUnavailable = "unavailable"
)

// Stable reason codes assigned at decision and error sites.
const (
	ReasonMappingReused         = "mapping_reused"
	ReasonMappingRefreshed      = "mapping_refreshed"
	ReasonMappingNotModified    = "mapping_not_modified"
	ReasonMappingFallback       = "mapping_fallback"
	ReasonMappingUnavailable    = "mapping_unavailable"
	ReasonMappingEmptyDataset   = "mapping_empty_dataset"
	ReasonNotConfigured         = "not_configured"
	ReasonSyncInProgress        = "sync_in_progress"
	ReasonScheduledOverlap      = "scheduled_overlap"
	ReasonServerStopping        = "server_stopping"
	ReasonFormatDiscarded       = "format_discarded"
	ReasonStatusFiltered        = "status_filtered"
	ReasonBlocklisted           = "blocklisted"
	ReasonSpecialWithoutMapping = "special_without_mapping"
	ReasonUnmapped              = "unmapped"
	ReasonResolvedOverride      = "resolved_override"
	ReasonResolvedFribb         = "resolved_fribb"
	ReasonTargetNotConfigured   = "target_not_configured"
	ReasonReviewBlocked         = "review_blocked"
	ReasonNoChange              = "no_change"
	ReasonStagedInserted        = "staged_inserted"
	ReasonStagedDeduplicated    = "staged_deduplicated"
	ReasonDispatchedSuccess     = "dispatched_success"
	ReasonDispatchedFailed      = "dispatched_failed"
	ReasonRateLimited           = "rate_limited"
	ReasonUpstreamTimeout       = "upstream_timeout"
	ReasonUpstreamTransport     = "upstream_transport"
	ReasonUpstreamUnauthorized  = "upstream_unauthorized"
	ReasonUpstreamNotFound      = "upstream_not_found"
	ReasonUpstreamConflict      = "upstream_conflict"
	ReasonUpstreamHTTP4xx       = "upstream_http_4xx"
	ReasonUpstreamHTTP5xx       = "upstream_http_5xx"
	ReasonInvalidResponse       = "invalid_response"
	ReasonGraphQLError          = "graphql_error"
	ReasonSharedLibraryFailed   = "shared_library_load_failed"
	ReasonDBError               = "db_error"
	ReasonDBBusy                = "db_busy"
	ReasonDBDrained             = "db_drained"
	ReasonDBClosed              = "db_closed"
	ReasonHistoryWriteFailed    = "history_write_failed"
	ReasonContextCanceled       = "context_canceled"
	ReasonInternalError         = "internal_error"
)

// Fixed fallback HTTP route labels (never raw paths or IDs).
const (
	RouteUnmatched       = "UNMATCHED"
	RouteSPA             = "SPA"
	RouteEarlyRejectHost = "EARLY_REJECT_HOST"
	RouteEarlyRejectAuth = "EARLY_REJECT_AUTH"
	RouteEarlyRejectCSRF = "EARLY_REJECT_CSRF"
	RouteOther           = "OTHER"
)

// AuthMethod classifies authentication outcomes for HTTP metrics.
type AuthMethod string

// Supported authentication classification values.
const (
	AuthMethodAPIKey      AuthMethod = "api_key"
	AuthMethodForms       AuthMethod = "forms"
	AuthMethodBasic       AuthMethod = "basic"
	AuthMethodLocalBypass AuthMethod = "local_bypass"
	AuthMethodAnonymous   AuthMethod = "anonymous"
	AuthMethodFailed      AuthMethod = "failed"
)

// LatencySummary reports count and millisecond percentiles from a bounded reservoir.
type LatencySummary struct {
	Count int64 `json:"count"`
	P50   int64 `json:"p50"`
	P95   int64 `json:"p95"`
	Max   int64 `json:"max"`
}

// CacheCounter reports hits, misses, and optional invalidation or refresh counts.
type CacheCounter struct {
	Hits          int64 `json:"hits"`
	Misses        int64 `json:"misses"`
	Invalidations int64 `json:"invalidations,omitempty"`
	Refreshes     int64 `json:"refreshes,omitempty"`
}

// MappingStats summarizes mapping preparation and Fribb streaming ingestion for an operation.
type MappingStats struct {
	Outcome         string  `json:"outcome,omitempty"`
	CacheAgeSeconds int64   `json:"cacheAgeSeconds,omitempty"`
	FribbBatches    int     `json:"fribbBatches,omitempty"`
	FribbRows       int     `json:"fribbRows,omitempty"`
	FribbRowsPerSec float64 `json:"fribbRowsPerSec,omitempty"`
}

// DecisionStats summarizes item-level decisions across the sync pipeline.
type DecisionStats struct {
	FormatDiscarded              int `json:"formatDiscarded"`
	StatusFiltered               int `json:"statusFiltered"`
	Blocklisted                  int `json:"blocklisted"`
	ResolvedOverride             int `json:"resolvedOverride"`
	ResolvedFribb                int `json:"resolvedFribb"`
	ReviewDiverted               int `json:"reviewDiverted"`
	ReviewDivertedUnmapped       int `json:"reviewDivertedUnmapped"`
	ReviewDivertedSpecial        int `json:"reviewDivertedSpecial"`
	NoChange                     int `json:"noChange"`
	StagedInserted               int `json:"stagedInserted"`
	StagedDeduplicated           int `json:"stagedDeduplicated"`
	DispatchedSuccess            int `json:"dispatchedSuccess"`
	DispatchedFailed             int `json:"dispatchedFailed"`
	SkippedTargetUnconfigured    int `json:"skippedTargetUnconfigured"`
	SkippedReviewBlocked         int `json:"skippedReviewBlocked"`
	SharedLibraryFailureAffected int `json:"sharedLibraryFailureAffected"`
}

// SyncCacheStats summarizes per-run syncCache performance and loaded library sizes.
type SyncCacheStats struct {
	SonarrSeriesLoaded int          `json:"sonarrSeriesLoaded"`
	RadarrMoviesLoaded int          `json:"radarrMoviesLoaded"`
	SeriesByTVDB       CacheCounter `json:"seriesByTVDB"`
	MoviesByTMDB       CacheCounter `json:"moviesByTMDB"`
	SeriesMetadata     CacheCounter `json:"seriesMetadata"`
	EpisodesBySeries   CacheCounter `json:"episodesBySeries"`
	TagsByService      CacheCounter `json:"tagsByService"`
	HitRatio           float64      `json:"hitRatio"`
}

// AniListStats summarizes AniList GraphQL client activity and rate-limit headroom for an operation.
type AniListStats struct {
	Chunks                int   `json:"chunks"`
	HTTPAttempts          int   `json:"httpAttempts"`
	Status2xx             int   `json:"status2xx"`
	Status304             int   `json:"status304"`
	Status429             int   `json:"status429"`
	Status4xx             int   `json:"status4xx"`
	Status5xx             int   `json:"status5xx"`
	BytesRead             int64 `json:"bytesRead"`
	NetworkDurationMs     int64 `json:"networkDurationMs"`
	DecodeDurationMs      int64 `json:"decodeDurationMs"`
	Retries               int   `json:"retries"`
	MinRateLimitRemaining *int  `json:"minRateLimitRemaining,omitempty"`
	AdaptedRPM            int   `json:"adaptedRpm,omitempty"`
	CooldownWaitMs        int64 `json:"cooldownWaitMs"`
	BackoffWaitMs         int64 `json:"backoffWaitMs"`
}

// DependencyStats summarizes HTTP activity for one fixed named dependency operation.
type DependencyStats struct {
	Target            string `json:"target"`
	Operation         string `json:"operation"`
	Attempts          int    `json:"attempts"`
	Retries           int    `json:"retries"`
	Status2xx         int    `json:"status2xx"`
	Status304         int    `json:"status304"`
	Status429         int    `json:"status429"`
	Status4xx         int    `json:"status4xx"`
	Status5xx         int    `json:"status5xx"`
	BytesRead         int64  `json:"bytesRead"`
	NetworkDurationMs int64  `json:"networkDurationMs"`
	DecodeDurationMs  int64  `json:"decodeDurationMs"`
	RetryWaitMs       int64  `json:"retryWaitMs"`
	TotalDurationMs   int64  `json:"totalDurationMs"`
	Errors            int    `json:"errors"`
}

// OperationDBStats summarizes SQLite usage attributed to a single operation.
type OperationDBStats struct {
	Reads              int64 `json:"reads"`
	Writes             int64 `json:"writes"`
	WriteDurationMs    int64 `json:"writeDurationMs"`
	LockWaitMs         int64 `json:"lockWaitMs"`
	BusyCount          int64 `json:"busyCount"`
	SyncedMediaUpserts int64 `json:"syncedMediaUpserts"`
}

// RuntimeDeltaStats captures Go allocation and GC deltas across an operation.
type RuntimeDeltaStats struct {
	AllocBytes uint64 `json:"allocBytes"`
	Mallocs    uint64 `json:"mallocs"`
	GCCycles   uint32 `json:"gcCycles"`
}

// OperationStats bundles per-run quantitative efficiency metrics.
type OperationStats struct {
	ItemsScanned         int                        `json:"itemsScanned"`
	ItemsPerSec          float64                    `json:"itemsPerSec"`
	OutboundCalls        int64                      `json:"outboundCalls"`
	OutboundCallsPerItem float64                    `json:"outboundCallsPerItem"`
	ItemDurationMs       LatencySummary             `json:"itemDurationMs"`
	Mapping              MappingStats               `json:"mapping"`
	Decisions            DecisionStats              `json:"decisions"`
	Cache                SyncCacheStats             `json:"cache"`
	AniList              AniListStats               `json:"anilist"`
	Dependencies         map[string]DependencyStats `json:"dependencies,omitempty"`
	DB                   OperationDBStats           `json:"db"`
	RuntimeDelta         RuntimeDeltaStats          `json:"runtimeDelta"`
}

// OperationEvent is a single allowlisted timeline entry belonging to an operation.
type OperationEvent struct {
	Sequence           int64            `json:"sequence"`
	Timestamp          string           `json:"timestamp"`
	Event              string           `json:"event"`
	Phase              string           `json:"phase,omitempty"`
	Target             string           `json:"target,omitempty"`
	Operation          string           `json:"operation,omitempty"`
	Trigger            string           `json:"trigger,omitempty"`
	DryRun             *bool            `json:"dryRun,omitempty"`
	Outcome            string           `json:"outcome,omitempty"`
	ReasonCode         string           `json:"reasonCode,omitempty"`
	HistoryPersistence string           `json:"historyPersistence,omitempty"`
	SyncRunID          *int64           `json:"syncRunId,omitempty"`
	DurationMs         *int64           `json:"durationMs,omitempty"`
	NetworkDurationMs  *int64           `json:"networkDurationMs,omitempty"`
	DecodeDurationMs   *int64           `json:"decodeDurationMs,omitempty"`
	RetryWaitMs        *int64           `json:"retryWaitMs,omitempty"`
	BytesRead          *int64           `json:"bytesRead,omitempty"`
	Attempts           int              `json:"attempts,omitempty"`
	Retries            int              `json:"retries,omitempty"`
	HTTPStatus         int              `json:"httpStatus,omitempty"`
	Status2xx          int              `json:"status2xx,omitempty"`
	Status304          int              `json:"status304,omitempty"`
	Status429          int              `json:"status429,omitempty"`
	Status4xx          int              `json:"status4xx,omitempty"`
	Status5xx          int              `json:"status5xx,omitempty"`
	Counts             map[string]int64 `json:"counts,omitempty"`
}

// OperationSummary is a compact operation record returned in GET /api/v1/diagnostics/operations.
type OperationSummary struct {
	OperationID        string `json:"operationId"`
	Kind               string `json:"kind"`
	Trigger            string `json:"trigger"`
	DryRun             bool   `json:"dryRun"`
	RequestID          string `json:"requestId,omitempty"`
	SyncRunID          *int64 `json:"syncRunId,omitempty"`
	InstanceID         string `json:"instanceId"`
	Version            string `json:"version"`
	Commit             string `json:"commit"`
	StartedAt          string `json:"startedAt"`
	FinishedAt         string `json:"finishedAt,omitempty"`
	DurationMs         int64  `json:"durationMs"`
	State              string `json:"state"`
	Outcome            string `json:"outcome"`
	ReasonCode         string `json:"reasonCode,omitempty"`
	HistoryPersistence string `json:"historyPersistence"`
	Coverage           string `json:"coverage"`
	DroppedEvents      int    `json:"droppedEvents"`
	OmittedDetails     int    `json:"omittedDetails"`
}

// OperationDetail is the full response for GET /api/v1/diagnostics/operations/{operationId}.
type OperationDetail struct {
	SchemaVersion int `json:"schemaVersion"`
	OperationSummary
	Stats  OperationStats   `json:"stats"`
	Events []OperationEvent `json:"events"`
}

// OperationsPage is the paginated response for GET /api/v1/diagnostics/operations.
type OperationsPage struct {
	SchemaVersion int                `json:"schemaVersion"`
	Items         []OperationSummary `json:"items"`
	NextCursor    string             `json:"nextCursor,omitempty"`
	HasMore       bool               `json:"hasMore"`
}

// PoolStats mirrors safe fields of sql.DBStats.
type PoolStats struct {
	OpenConnections int   `json:"openConnections"`
	InUse           int   `json:"inUse"`
	Idle            int   `json:"idle"`
	WaitCount       int64 `json:"waitCount"`
	WaitDurationMs  int64 `json:"waitDurationMs"`
}

// DBFileStats captures SQLite storage size, page metadata, and write metrics without paths.
type DBFileStats struct {
	Status          string         `json:"status"`
	ReasonCode      string         `json:"reasonCode,omitempty"`
	InMemory        bool           `json:"inMemory,omitempty"`
	SizeBytes       int64          `json:"sizeBytes"`
	WalBytes        int64          `json:"walBytes"`
	ShmBytes        int64          `json:"shmBytes"`
	PageCount       int64          `json:"pageCount"`
	PageSize        int64          `json:"pageSize"`
	FreelistPages   int64          `json:"freelistPages"`
	ReadPool        *PoolStats     `json:"readPool,omitempty"`
	WritePool       *PoolStats     `json:"writePool,omitempty"`
	ReadCount       int64          `json:"readCount,omitempty"`
	WriteCount      int64          `json:"writeCount,omitempty"`
	WriteDurationMs LatencySummary `json:"writeDurationMs"`
	LockWaitTotalMs int64          `json:"lockWaitTotalMs,omitempty"`
	BusyCount       int64          `json:"busyCount"`
}

// TableRowCounts captures core SQLite table row counts.
type TableRowCounts struct {
	Status               string `json:"status"`
	ReasonCode           string `json:"reasonCode,omitempty"`
	SyncedMedia          int64  `json:"syncedMedia"`
	FribbEntries         int64  `json:"fribbEntries"`
	MappingOverrides     int64  `json:"mappingOverrides"`
	ReviewQueue          int64  `json:"reviewQueue"`
	ReviewPreparations   int64  `json:"reviewPreparations"`
	StagedPending        int64  `json:"stagedPending"`
	StagedApplied        int64  `json:"stagedApplied"`
	StagedRejected       int64  `json:"stagedRejected"`
	SyncHistory          int64  `json:"syncHistory"`
	ActivityHistory      int64  `json:"activityHistory"`
	IgnoredTitles        int64  `json:"ignoredTitles"`
	Logs                 int64  `json:"logs"`
	DiagnosticOperations int64  `json:"diagnosticOperations"`
	DiagnosticEvents     int64  `json:"diagnosticEvents"`
	DiagnosticRollups    int64  `json:"diagnosticRollups"`
}

// StorageSnapshot combines main DB, logs DB, and core table statistics.
type StorageSnapshot struct {
	AppDB  DBFileStats    `json:"appDb"`
	LogsDB DBFileStats    `json:"logsDb"`
	Tables TableRowCounts `json:"tables"`
}

// RouteMetrics summarizes HTTP traffic for one Go ServeMux route pattern or fallback label.
type RouteMetrics struct {
	Count         int64          `json:"count"`
	Status2xx     int64          `json:"status2xx"`
	Status3xx     int64          `json:"status3xx"`
	Status4xx     int64          `json:"status4xx"`
	Status5xx     int64          `json:"status5xx"`
	ResponseBytes int64          `json:"responseBytes"`
	DurationMs    LatencySummary `json:"durationMs"`
}

// ServerCachesSnapshot reports hit/miss/refresh counts for in-memory HTTP caches.
type ServerCachesSnapshot struct {
	ServarrOptions CacheCounter `json:"servarrOptions"`
	UpdateStatus   CacheCounter `json:"updateStatus"`
}

// AuthCounts tracks authentication decisions by method.
type AuthCounts struct {
	APIKey      int64 `json:"apiKey"`
	Forms       int64 `json:"forms"`
	Basic       int64 `json:"basic"`
	LocalBypass int64 `json:"localBypass"`
	Anonymous   int64 `json:"anonymous"`
	Failed      int64 `json:"failed"`
}

// ActiveWorkSnapshot reports currently running background server tasks.
type ActiveWorkSnapshot struct {
	ActiveSync                 bool   `json:"activeSync"`
	ActiveSyncOperationID      string `json:"activeSyncOperationId,omitempty"`
	InFlightReviewPreparations int    `json:"inFlightReviewPreparations"`
}

// HTTPSnapshot summarizes HTTP server traffic, caches, sessions, auth, and active work.
type HTTPSnapshot struct {
	Routes         map[string]RouteMetrics `json:"routes"`
	Caches         ServerCachesSnapshot    `json:"caches"`
	ActiveSessions int                     `json:"activeSessions"`
	AuthCounts     AuthCounts              `json:"authCounts"`
	CSRFRejections int64                   `json:"csrfRejections"`
	ActiveWork     ActiveWorkSnapshot      `json:"activeWork"`
}

// RuntimeSnapshot summarizes Go runtime memory, GC, goroutines, and file descriptors.
type RuntimeSnapshot struct {
	Goroutines      int    `json:"goroutines"`
	HeapAllocBytes  uint64 `json:"heapAllocBytes"`
	HeapInuseBytes  uint64 `json:"heapInuseBytes"`
	HeapObjects     uint64 `json:"heapObjects"`
	SysBytes        uint64 `json:"sysBytes"`
	TotalAllocBytes uint64 `json:"totalAllocBytes"`
	NumGC           uint32 `json:"numGC"`
	GCPauseRecentMs int64  `json:"gcPauseRecentMs"`
	GCPauseTotalMs  int64  `json:"gcPauseTotalMs"`
	OpenFDs         *int   `json:"openFds,omitempty"`
}

// SchedulerTaskMetrics summarizes execution health for one scheduled task.
type SchedulerTaskMetrics struct {
	Runs           int64 `json:"runs"`
	Failures       int64 `json:"failures"`
	OverlapSkips   int64 `json:"overlapSkips"`
	LastDurationMs int64 `json:"lastDurationMs"`
	LastDriftMs    int64 `json:"lastDriftMs"`
}

// NotificationProviderMetrics summarizes delivery health for one allowlisted provider type.
type NotificationProviderMetrics struct {
	Dispatches int64          `json:"dispatches"`
	Failures   int64          `json:"failures"`
	Timeouts   int64          `json:"timeouts"`
	LatencyMs  LatencySummary `json:"latencyMs"`
}

// BackupMetrics summarizes recent backup activity and total directory size without paths.
type BackupMetrics struct {
	Status               string `json:"status"`
	ReasonCode           string `json:"reasonCode,omitempty"`
	CreatedCount         int64  `json:"createdCount"`
	FailedCount          int64  `json:"failedCount"`
	LastDurationMs       int64  `json:"lastDurationMs"`
	LastArchiveSizeBytes int64  `json:"lastArchiveSizeBytes"`
	LastPrunedCount      int    `json:"lastPrunedCount"`
	TotalBackupDirBytes  int64  `json:"totalBackupDirBytes"`
}

// SubsystemsSnapshot groups scheduler, notification, and backup diagnostics.
type SubsystemsSnapshot struct {
	Scheduler     map[string]SchedulerTaskMetrics        `json:"scheduler"`
	Notifications map[string]NotificationProviderMetrics `json:"notifications"`
	Backups       BackupMetrics                          `json:"backups"`
}

// CaptureHealth reports diagnostics subsystem self-health.
type CaptureHealth struct {
	Enabled        bool           `json:"enabled"`
	StoreAvailable bool           `json:"storeAvailable"`
	QueueDepth     int            `json:"queueDepth"`
	QueueCapacity  int            `json:"queueCapacity"`
	QueueHighWater int            `json:"queueHighWater"`
	DroppedEvents  int64          `json:"droppedEvents"`
	WriteFailures  int64          `json:"writeFailures"`
	FlushLatencyMs LatencySummary `json:"flushLatencyMs"`
}

// SyncRollupSummary summarizes recent completed Sync Runs grouped by trigger and mode.
type SyncRollupSummary struct {
	Runs                    int            `json:"runs"`
	Failures                int            `json:"failures"`
	Partials                int            `json:"partials"`
	DurationMs              LatencySummary `json:"durationMs"`
	AvgOutboundCallsPerItem float64        `json:"avgOutboundCallsPerItem"`
	CacheHitRatio           float64        `json:"cacheHitRatio"`
	FailureRate             float64        `json:"failureRate"`
}

// Snapshot is the live point-in-time document returned by GET /api/v1/diagnostics/snapshot.
type Snapshot struct {
	SchemaVersion int                          `json:"schemaVersion"`
	GeneratedAt   string                       `json:"generatedAt"`
	InstanceID    string                       `json:"instanceId"`
	Version       string                       `json:"version"`
	Commit        string                       `json:"commit"`
	UptimeSeconds int64                        `json:"uptimeSeconds"`
	Runtime       RuntimeSnapshot              `json:"runtime"`
	Storage       StorageSnapshot              `json:"storage"`
	HTTP          HTTPSnapshot                 `json:"http"`
	Subsystems    SubsystemsSnapshot           `json:"subsystems"`
	Capture       CaptureHealth                `json:"capture"`
	SyncRollups   map[string]SyncRollupSummary `json:"syncRollups"`
}

// RollupGauges holds point-in-time gauge measurements persisted with a 15-minute rollup bucket.
type RollupGauges struct {
	UptimeSeconds   int64  `json:"uptimeSeconds"`
	Goroutines      int    `json:"goroutines"`
	HeapAllocBytes  uint64 `json:"heapAllocBytes"`
	HeapInuseBytes  uint64 `json:"heapInuseBytes"`
	HeapObjects     uint64 `json:"heapObjects"`
	SysBytes        uint64 `json:"sysBytes"`
	OpenFDs         *int   `json:"openFds,omitempty"`
	ActiveSessions  int    `json:"activeSessions"`
	AppDBSizeBytes  int64  `json:"appDbSizeBytes"`
	AppDBWalBytes   int64  `json:"appDbWalBytes"`
	LogsDBSizeBytes int64  `json:"logsDbSizeBytes"`
	LogsDBWalBytes  int64  `json:"logsDbWalBytes"`
	QueueDepth      int    `json:"queueDepth"`
	QueueHighWater  int    `json:"queueHighWater"`
}

// RollupHTTPDelta holds per-interval HTTP counter and latency deltas.
type RollupHTTPDelta struct {
	TotalRequests  int64                `json:"totalRequests"`
	Status2xx      int64                `json:"status2xx"`
	Status3xx      int64                `json:"status3xx"`
	Status4xx      int64                `json:"status4xx"`
	Status5xx      int64                `json:"status5xx"`
	ResponseBytes  int64                `json:"responseBytes"`
	DurationMs     LatencySummary       `json:"durationMs"`
	AuthCounts     AuthCounts           `json:"authCounts"`
	CSRFRejections int64                `json:"csrfRejections"`
	Caches         ServerCachesSnapshot `json:"caches"`
}

// RollupStorageDelta holds per-interval SQLite counter and latency deltas.
type RollupStorageDelta struct {
	ReadCount       int64          `json:"readCount"`
	WriteCount      int64          `json:"writeCount"`
	WriteDurationMs LatencySummary `json:"writeDurationMs"`
	LockWaitTotalMs int64          `json:"lockWaitTotalMs"`
	BusyCount       int64          `json:"busyCount"`
}

// RollupSubsystemsDelta holds per-interval background subsystem deltas.
type RollupSubsystemsDelta struct {
	SchedulerRuns          int64 `json:"schedulerRuns"`
	SchedulerFailures      int64 `json:"schedulerFailures"`
	SchedulerOverlapSkips  int64 `json:"schedulerOverlapSkips"`
	NotificationDispatches int64 `json:"notificationDispatches"`
	NotificationFailures   int64 `json:"notificationFailures"`
	NotificationTimeouts   int64 `json:"notificationTimeouts"`
	BackupsCreated         int64 `json:"backupsCreated"`
	BackupsFailed          int64 `json:"backupsFailed"`
	CaptureDroppedEvents   int64 `json:"captureDroppedEvents"`
	CaptureWriteFailures   int64 `json:"captureWriteFailures"`
	SyncRunsCompleted      int64 `json:"syncRunsCompleted"`
	SyncRunsFailed         int64 `json:"syncRunsFailed"`
}

// RollupRuntimeDelta holds per-interval Go runtime allocation and GC deltas.
type RollupRuntimeDelta struct {
	AllocBytes uint64 `json:"allocBytes"`
	GCCycles   uint32 `json:"gcCycles"`
	GCPauseMs  int64  `json:"gcPauseMs"`
}

// SystemRollupBucket is one persisted 15-minute (or graceful-shutdown partial) rollup bucket.
type SystemRollupBucket struct {
	ID          int64                 `json:"id"`
	BucketStart string                `json:"bucketStart"`
	BucketEnd   string                `json:"bucketEnd"`
	InstanceID  string                `json:"instanceId"`
	Version     string                `json:"version"`
	Commit      string                `json:"commit"`
	Partial     bool                  `json:"partial"`
	Gauges      RollupGauges          `json:"gauges"`
	Runtime     RollupRuntimeDelta    `json:"runtime"`
	Storage     RollupStorageDelta    `json:"storage"`
	HTTP        RollupHTTPDelta       `json:"http"`
	Subsystems  RollupSubsystemsDelta `json:"subsystems"`
}

// HistoryPage is the paginated response for GET /api/v1/diagnostics/history.
type HistoryPage struct {
	SchemaVersion         int                  `json:"schemaVersion"`
	BucketDurationSeconds int                  `json:"bucketDurationSeconds"`
	RetentionDays         int                  `json:"retentionDays"`
	Items                 []SystemRollupBucket `json:"items"`
	NextCursor            string               `json:"nextCursor,omitempty"`
	HasMore               bool                 `json:"hasMore"`
}

// timestampFormat is fixed-width UTC RFC3339 with nanosecond precision so SQLite
// lexicographical text comparisons (<, >=, <=) match chronological order across
// mixed whole-second and sub-second timestamps.
const timestampFormat = "2006-01-02T15:04:05.000000000Z"

func formatTimestamp(t time.Time) string {
	return t.UTC().Format(timestampFormat)
}

// NewID generates an opaque cryptographically random UUIDv4 identifier.
func NewID() string {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		// Fallback to monotonic timestamp hex only if OS CSPRNG fails.
		return fmt.Sprintf("fallback-%x", time.Now().UnixNano())
	}
	b[6] = (b[6] & 0x0f) | 0x40
	b[8] = (b[8] & 0x3f) | 0x80
	var out [36]byte
	hex.Encode(out[0:8], b[0:4])
	out[8] = '-'
	hex.Encode(out[9:13], b[4:6])
	out[13] = '-'
	hex.Encode(out[14:18], b[6:8])
	out[18] = '-'
	hex.Encode(out[19:23], b[8:10])
	out[23] = '-'
	hex.Encode(out[24:36], b[10:16])
	return string(out[:])
}
