// Package orchestrator coordinates AniList watchlist synchronization with Sonarr
// and Radarr, supporting selective season monitoring, dry-run staged actions,
// and execution metrics tracking.
package orchestrator

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/lucasskywalker64/anilist-arr-sync/internal/anilist"
	"github.com/lucasskywalker64/anilist-arr-sync/internal/apperror"
	"github.com/lucasskywalker64/anilist-arr-sync/internal/config"
	"github.com/lucasskywalker64/anilist-arr-sync/internal/diagnostics"
	"github.com/lucasskywalker64/anilist-arr-sync/internal/domain/router"
	"github.com/lucasskywalker64/anilist-arr-sync/internal/domain/season"
	"github.com/lucasskywalker64/anilist-arr-sync/internal/logging"
	"github.com/lucasskywalker64/anilist-arr-sync/internal/notification"
	"github.com/lucasskywalker64/anilist-arr-sync/internal/resolver"
	"github.com/lucasskywalker64/anilist-arr-sync/internal/servarr"
	"github.com/lucasskywalker64/anilist-arr-sync/internal/storage"
)

// TriggerType indicates how a synchronization run was initiated.
type TriggerType string

// Supported trigger mechanisms for synchronization passes.
const (
	// TriggerScheduled indicates a scheduled background cron pass.
	TriggerScheduled TriggerType = "SCHEDULED"
	// TriggerManualWeb indicates an on-demand trigger initiated from the web dashboard.
	TriggerManualWeb TriggerType = "MANUAL_WEB"
	// TriggerCLI indicates a trigger executed via the command-line interface.
	TriggerCLI TriggerType = "CLI"
)

// SyncStatus indicates the overall result of a synchronization pass.
type SyncStatus string

// Supported outcome statuses for synchronization passes.
const (
	// SyncStatusSuccess indicates all entries processed without uncaught errors.
	SyncStatusSuccess SyncStatus = "SUCCESS"
	// SyncStatusPartial indicates some entries encountered errors while others succeeded.
	SyncStatusPartial SyncStatus = "PARTIAL"
	// SyncStatusFailed indicates the synchronization pass could not complete.
	SyncStatusFailed SyncStatus = "FAILED"
)

// SyncReport summarizes the results of a completed synchronization pass.
type SyncReport struct {
	RunID             int64       `json:"runId"`
	DurationMs        int64       `json:"durationMs"`
	Status            SyncStatus  `json:"status"`
	ItemsScanned      int         `json:"itemsScanned"`
	AddedRadarr       int         `json:"addedRadarr"`
	MonitoredSonarr   int         `json:"monitoredSonarr"`
	UnmonitoredSonarr int         `json:"unmonitoredSonarr"`
	UnmonitoredRadarr int         `json:"unmonitoredRadarr"`
	QueuedReview      int         `json:"queuedReview"`
	Errors            []string    `json:"errors"`
	Trigger           TriggerType `json:"trigger"`
	StartTime         time.Time   `json:"startTime"`

	activityIDs      []int64
	stagedActionID   int
	stagedActionType StagedActionType
}

// Notifier defines the interface for dispatching notification events.
type Notifier interface {
	Dispatch(event notification.SyncEvent)
}

type workKind uint8

const (
	workNone workKind = iota
	workSync
	workStaged
	workReview
	workMaintenance
)

// Orchestrator coordinates the end-to-end synchronization workflow.
type Orchestrator struct {
	stateMu    sync.RWMutex
	workMu     sync.Mutex
	workOwner  workKind
	workDone   chan struct{}
	running    atomic.Bool
	activeOpID atomic.Value
	db         *storage.DB
	cfg        *config.Config
	al         *anilist.Client
	sonarr     *servarr.SonarrClient
	radarr     *servarr.RadarrClient
	resolver   *resolver.Resolver
	notifier   Notifier
	diag       *diagnostics.Recorder
	now        func() time.Time
	cache      *syncCache
	itemStaged bool
}

// SetDiagnostics attaches a diagnostics recorder for Sync Run Operation tracking.
func (o *Orchestrator) SetDiagnostics(rec *diagnostics.Recorder) {
	o.stateMu.Lock()
	defer o.stateMu.Unlock()
	o.diag = rec
}

// ActiveOperationID returns the operationId of the currently running Sync Run, or empty if idle.
func (o *Orchestrator) ActiveOperationID() string {
	if !o.running.Load() {
		return ""
	}
	v, _ := o.activeOpID.Load().(string)
	return v
}

// ErrSyncInProgress indicates that a sync or staged apply already owns Servarr work.
var ErrSyncInProgress = errors.New("a sync or staged apply is already in progress")

// SetNotifier sets a notification dispatcher on the Orchestrator.
func (o *Orchestrator) SetNotifier(n Notifier) {
	o.stateMu.Lock()
	defer o.stateMu.Unlock()
	o.notifier = n
}

// UpdateConfig installs an immutable configuration snapshot for future runs.
func (o *Orchestrator) UpdateConfig(cfg config.Config) {
	o.stateMu.Lock()
	defer o.stateMu.Unlock()
	o.cfg = cfg.Clone()
}

// UpdateServarrConfig installs the configuration and its clients together for future work.
func (o *Orchestrator) UpdateServarrConfig(cfg config.Config, sonarr *servarr.SonarrClient, radarr *servarr.RadarrClient) {
	o.stateMu.Lock()
	defer o.stateMu.Unlock()
	o.cfg, o.sonarr, o.radarr = cfg.Clone(), sonarr, radarr
}

func (o *Orchestrator) snapshot() *Orchestrator {
	o.stateMu.RLock()
	defer o.stateMu.RUnlock()
	return &Orchestrator{
		db: o.db, cfg: o.cfg, al: o.al, sonarr: o.sonarr, radarr: o.radarr,
		resolver: o.resolver, notifier: o.notifier, diag: o.diag, now: o.now,
	}
}

// New creates an Orchestrator instance.
func New(
	db *storage.DB,
	cfg *config.Config,
	al *anilist.Client,
	sonarr *servarr.SonarrClient,
	radarr *servarr.RadarrClient,
) *Orchestrator {
	return &Orchestrator{
		db:       db,
		cfg:      cfg.Clone(),
		al:       al,
		sonarr:   sonarr,
		radarr:   radarr,
		resolver: resolver.New(db),
	}
}

func (o *Orchestrator) claimWorkLocked(kind workKind) {
	o.workOwner = kind
	o.workDone = make(chan struct{})
	if kind == workSync {
		o.running.Store(true)
	}
}

func (o *Orchestrator) tryAcquireWork(kind workKind) bool {
	o.workMu.Lock()
	defer o.workMu.Unlock()
	if o.workOwner != workNone {
		return false
	}
	o.claimWorkLocked(kind)
	return true
}

func (o *Orchestrator) acquireSync(ctx context.Context, trigger TriggerType) error {
	if trigger != TriggerScheduled {
		if !o.tryAcquireWork(workSync) {
			return ErrSyncInProgress
		}
		return nil
	}
	for {
		o.workMu.Lock()
		switch o.workOwner {
		case workNone:
			if err := ctx.Err(); err != nil {
				o.workMu.Unlock()
				return err
			}
			o.claimWorkLocked(workSync)
			o.workMu.Unlock()
			return nil
		case workMaintenance, workReview:
			done := o.workDone
			o.workMu.Unlock()
			if err := ctx.Err(); err != nil {
				return err
			}
			select {
			case <-done:
			case <-ctx.Done():
				return ctx.Err()
			}
		default:
			o.workMu.Unlock()
			return ErrSyncInProgress
		}
	}
}

func (o *Orchestrator) releaseWork() {
	o.workMu.Lock()
	done := o.workDone
	if o.workOwner == workSync {
		o.running.Store(false)
	}
	o.workOwner = workNone
	o.workDone = nil
	o.workMu.Unlock()
	if done != nil {
		close(done)
	}
}

// Sync executes the core synchronization loop following the four-step sequence.
func (o *Orchestrator) Sync(ctx context.Context, trigger TriggerType) (*SyncReport, error) {
	if err := o.acquireSync(ctx, trigger); err != nil {
		return nil, err
	}
	if op := diagnostics.OperationFromContext(ctx); op != nil {
		o.activeOpID.Store(op.ID())
		op.RecordPhase("admission", diagnostics.OutcomeSuccess, "", 0, nil)
	}
	return o.runSync(ctx, trigger, false)
}

// SyncResult contains the outcome of an asynchronous synchronization run.
type SyncResult struct {
	Report *SyncReport
	Err    error
}

// StartSync reserves execution before returning, then runs asynchronously.
// The buffered result channel never blocks completion if the caller goes away.
func (o *Orchestrator) StartSync(ctx context.Context, trigger TriggerType) (<-chan SyncResult, error) {
	return o.startSync(ctx, trigger, false)
}

// StartDryRun starts a sync that stages changes regardless of the saved preference.
func (o *Orchestrator) StartDryRun(ctx context.Context, trigger TriggerType) (<-chan SyncResult, error) {
	return o.startSync(ctx, trigger, true)
}

func (o *Orchestrator) startSync(ctx context.Context, trigger TriggerType, dryRun bool) (<-chan SyncResult, error) {
	if err := o.acquireSync(ctx, trigger); err != nil {
		return nil, err
	}
	if op := diagnostics.OperationFromContext(ctx); op != nil {
		o.activeOpID.Store(op.ID())
		op.RecordPhase("admission", diagnostics.OutcomeSuccess, "", 0, nil)
	}
	result := make(chan SyncResult, 1)
	go func() {
		defer close(result)
		report, err := o.runSync(ctx, trigger, dryRun)
		result <- SyncResult{Report: report, Err: err}
	}()
	return result, nil
}

// IsSyncing reports whether any trigger currently owns synchronization.
func (o *Orchestrator) IsSyncing() bool {
	return o.running.Load()
}

func (o *Orchestrator) runSync(ctx context.Context, trigger TriggerType, dryRun bool) (*SyncReport, error) {
	defer func() {
		o.activeOpID.Store("")
		o.releaseWork()
	}()
	run := o.snapshot()
	if dryRun {
		cfg := run.cfg.Clone()
		cfg.DryRunMode = true
		run.cfg = cfg
	}
	op := diagnostics.OperationFromContext(ctx)
	if op != nil {
		op.SetDryRun(run.cfg.DryRunMode)
	} else if run.diag != nil {
		ctx, op = run.diag.StartOperation(ctx, diagnostics.OperationStartParams{
			Kind:    diagnostics.OperationKindSync,
			Trigger: string(trigger),
			DryRun:  run.cfg.DryRunMode,
		})
	}
	if op != nil {
		o.activeOpID.Store(op.ID())
	}
	return run.sync(ctx, trigger)
}

func classifyOrchestratorErrorReason(err error) string {
	if err == nil {
		return ""
	}
	if errors.Is(err, context.Canceled) {
		return diagnostics.ReasonContextCanceled
	}
	if errors.Is(err, anilist.ErrRateLimited) {
		return diagnostics.ReasonRateLimited
	}
	if apperror.IsTimeout(err) {
		return diagnostics.ReasonUpstreamTimeout
	}
	var alErr *anilist.APIError
	if errors.As(err, &alErr) {
		if alErr.StatusCode >= 500 {
			return diagnostics.ReasonUpstreamHTTP5xx
		}
		return diagnostics.ReasonUpstreamHTTP4xx
	}
	var svErr *servarr.APIError
	if errors.As(err, &svErr) {
		if svErr.StatusCode == 401 {
			return diagnostics.ReasonUpstreamUnauthorized
		}
		if svErr.StatusCode == 409 {
			return diagnostics.ReasonUpstreamConflict
		}
		if svErr.StatusCode == 429 {
			return diagnostics.ReasonRateLimited
		}
		if svErr.StatusCode >= 500 {
			return diagnostics.ReasonUpstreamHTTP5xx
		}
		return diagnostics.ReasonUpstreamHTTP4xx
	}
	if apperror.IsTransport(err) {
		return diagnostics.ReasonUpstreamTransport
	}
	if strings.Contains(strings.ToLower(err.Error()), "graphql") {
		return diagnostics.ReasonGraphQLError
	}
	return diagnostics.ReasonInternalError
}

func (o *Orchestrator) sync(ctx context.Context, trigger TriggerType) (*SyncReport, error) {
	startTime := time.Now()
	op := diagnostics.OperationFromContext(ctx)
	opID := op.ID()
	logging.Component("orchestrator").Info("sync started", "operationId", opID, "trigger", string(trigger), "dryRun", o.cfg.DryRunMode)
	report := &SyncReport{
		Trigger: trigger,
		Status:  SyncStatusSuccess,
		Errors:  make([]string, 0),
	}

	// Step 1: Load local sync state (purge expired staged actions, ignored titles, synced_media presence)
	loadStateStart := time.Now()
	_, _ = o.PurgeExpiredStagedActions(ctx, 7*24*time.Hour)

	ignoredSet := make(map[int]bool)
	err := o.db.Read(ctx, func(ctx context.Context, q storage.Querier) error {
		rows, qErr := q.QueryContext(ctx, "SELECT anilist_id FROM ignored_titles;")
		if qErr != nil {
			return qErr
		}
		defer func() { _ = rows.Close() }()

		for rows.Next() {
			var id int
			if scanErr := rows.Scan(&id); scanErr != nil {
				return scanErr
			}
			ignoredSet[id] = true
		}
		return rows.Err()
	})
	if err != nil {
		op.RecordPhase("load_state", diagnostics.OutcomeFailed, diagnostics.ReasonDBError, time.Since(loadStateStart), nil)
		op.RecordFailure("load_state", "storage", "storage.load_ignored", diagnostics.ReasonDBError, 0)
		report.Status = SyncStatusFailed
		recordError(report, "Load ignored titles failed", err, "operationId", opID)
		o.finishSync(ctx, report, startTime)
		op.Finish(diagnostics.OutcomeFailed, diagnostics.ReasonDBError)
		return report, fmt.Errorf("load ignored titles: %w", err)
	}

	hasSyncedMedia, err := o.hasSyncedMediaRows(ctx)
	if err != nil {
		op.RecordPhase("load_state", diagnostics.OutcomeFailed, diagnostics.ReasonDBError, time.Since(loadStateStart), nil)
		op.RecordFailure("load_state", "storage", "storage.check_synced_media", diagnostics.ReasonDBError, 0)
		report.Status = SyncStatusFailed
		recordError(report, "Inspect synced media failed", err, "operationId", opID)
		o.finishSync(ctx, report, startTime)
		op.Finish(diagnostics.OutcomeFailed, diagnostics.ReasonDBError)
		return report, fmt.Errorf("inspect synced media: %w", err)
	}
	op.RecordPhase("load_state", diagnostics.OutcomeSuccess, "", time.Since(loadStateStart), map[string]int64{
		"ignoredTitles": int64(len(ignoredSet)),
	})

	// Fetch AniList watchlist in a single traversal. When synced_media already has rows,
	// fetch the unfiltered collection once so reconciliation and status filtering share one pass.
	seriesStatuses := anilist.ParseListStatuses(o.cfg.AniListTvStatus)
	movieStatuses := anilist.ParseListStatuses(o.cfg.AniListMovieStatus)
	configuredStatuses := o.configuredStatuses(seriesStatuses, movieStatuses)
	filter := anilist.WatchlistFilter{
		Username:          o.cfg.AniListUsername,
		Statuses:          configuredStatuses,
		IncludeUnreleased: o.cfg.AniListIncludeUnreleased,
	}
	if hasSyncedMedia {
		filter.Statuses = nil
		filter.IncludeUnreleased = true
	}

	fetchStart := time.Now()
	entries, err := o.al.FetchWatchlist(ctx, filter)
	if err != nil {
		reason := classifyOrchestratorErrorReason(err)
		op.RecordPhase("fetch_anilist", diagnostics.OutcomeFailed, reason, time.Since(fetchStart), nil)
		report.Status = SyncStatusFailed
		recordError(report, "Fetch AniList watchlist failed", err, "operationId", opID)
		o.finishSync(ctx, report, startTime)
		op.Finish(diagnostics.OutcomeFailed, reason)
		return report, fmt.Errorf("fetch anilist watchlist: %w", err)
	}
	op.RecordPhase("fetch_anilist", diagnostics.OutcomeSuccess, "", time.Since(fetchStart), map[string]int64{
		"entriesFetched": int64(len(entries)),
	})

	if hasSyncedMedia {
		recStart := time.Now()
		if recErr := o.reconcileWatchlistStatusFromEntries(ctx, entries); recErr != nil {
			op.RecordPhase("reconcile_watchlist", diagnostics.OutcomeFailed, diagnostics.ReasonDBError, time.Since(recStart), nil)
			op.RecordFailure("reconcile_watchlist", "storage", "storage.reconcile_watchlist", diagnostics.ReasonDBError, 0)
			recordError(report, "Reconcile watchlist failed", recErr, "operationId", opID)
		} else {
			op.RecordPhase("reconcile_watchlist", diagnostics.OutcomeSuccess, "", time.Since(recStart), nil)
		}
		entries = filterWatchlistEntries(entries, configuredStatuses, o.cfg.AniListIncludeUnreleased)
	}

	report.ItemsScanned = len(entries)
	op.SetItemsScanned(len(entries))
	o.cache = newSyncCache()
	defer func() { o.cache = nil }()
	succeededDispatches := 0
	processStart := time.Now()

	for _, entry := range entries {
		itemStart := time.Now()
		o.itemStaged = false

		// Step 1: Discard non-video entries immediately using router.Route without querying database
		normalizedFormat := router.MediaFormat(strings.ToUpper(strings.TrimSpace(entry.Media.Format)))
		decision := router.Route(normalizedFormat)
		if decision == router.RouteDiscard {
			op.RecordDecision(diagnostics.ReasonFormatDiscarded)
			op.RecordItemDuration(time.Since(itemStart))
			continue
		}

		mediaType := "SERIES"
		allowedStatuses := seriesStatuses
		if decision == router.RouteRadarr {
			mediaType = "MOVIE"
			allowedStatuses = movieStatuses
		}
		status := entry.Status
		if status == "" {
			status = anilist.StatusCurrent
		}
		selected := slices.Contains(allowedStatuses, status)
		if !selected && !o.isCleanupStatus(status, decision) {
			op.RecordDecision(diagnostics.ReasonStatusFiltered)
			op.RecordItemDuration(time.Since(itemStart))
			continue
		}

		// Step 2: Skip titles present in ignored_titles table before resolution
		if ignoredSet[entry.Media.ID] {
			op.RecordDecision(diagnostics.ReasonBlocklisted)
			logging.Component("orchestrator").Debug("skipping ignored title", "anilistId", entry.Media.ID, "mediaType", mediaType)
			if err := o.upsertSyncedMedia(ctx, entry, mediaType, "NONE", nil, nil, "", "IGNORED", "", false); err != nil {
				op.RecordFailure("process_items", "storage", "storage.upsert_synced_media", diagnostics.ReasonDBError, 0)
				recordError(report, fmt.Sprintf("%s: save synced media failed", entryDisplayTitle(entry, "")), err, "anilistId", entry.Media.ID)
			}
			op.RecordItemDuration(time.Since(itemStart))
			continue
		}

		// Step 3 & 4: Check established database mappings and divert unmapped entries
		var res *resolver.Result
		var resErr error
		completedCleanup := status == anilist.StatusCompleted && (o.cfg.UnmonitorCompleted || o.cfg.DeleteCompleted)
		if !selected || status == anilist.StatusDropped || completedCleanup {
			res, resErr = o.resolver.ResolveForCleanup(ctx, entry.Media)
		} else {
			res, resErr = o.resolver.ResolveWithTrigger(ctx, entry.Media, activityTriggerFor(report.Trigger))
		}
		if resErr != nil {
			op.RecordFailure("process_items", "resolver", "resolver.resolve", diagnostics.ReasonDBError, 0)
			recordError(report, fmt.Sprintf("%s: resolve media failed", entryDisplayTitle(entry, "")), resErr, "anilistId", entry.Media.ID)
			op.RecordItemDuration(time.Since(itemStart))
			continue
		}

		if res.Diverted {
			if res.DivertReason == "SPECIAL_WITHOUT_MAPPING" {
				op.RecordDecision(diagnostics.ReasonSpecialWithoutMapping)
			} else {
				op.RecordDecision(diagnostics.ReasonUnmapped)
			}
			report.QueuedReview++
			if res.ActivityID > 0 {
				report.activityIDs = append(report.activityIDs, res.ActivityID)
			}
			if err := o.upsertSyncedMedia(ctx, entry, mediaType, "NONE", nil, nil, "", "PENDING_REVIEW", "", false); err != nil {
				op.RecordFailure("process_items", "storage", "storage.upsert_synced_media", diagnostics.ReasonDBError, 0)
				recordError(report, fmt.Sprintf("%s: save synced media failed", entryDisplayTitle(entry, "")), err, "anilistId", entry.Media.ID)
			}
			if o.notifier != nil {
				title := entry.Media.Title.Romaji
				if title == "" {
					title = entry.Media.Title.UserPreferred
				}
				if title == "" {
					title = entry.Media.Title.English
				}
				o.notifier.Dispatch(notification.SyncEvent{
					Type:      notification.EventReviewRequired,
					Timestamp: time.Now().UTC(),
					Title:     title,
					MediaType: entry.Media.Format,
					AniListID: entry.Media.ID,
					Reason:    res.DivertReason,
					PosterURL: entry.Media.CoverImageURL(),
				})
			}
			op.RecordItemDuration(time.Since(itemStart))
			continue
		}

		if !res.Resolved {
			op.RecordDecision(diagnostics.ReasonNoChange)
			op.RecordItemDuration(time.Since(itemStart))
			continue
		}

		switch res.Tier {
		case resolver.TierOverride:
			op.RecordDecision(diagnostics.ReasonResolvedOverride)
		case resolver.TierFribb:
			op.RecordDecision(diagnostics.ReasonResolvedFribb)
		}

		// Dispatch to Servarr service and record to synced_media
		logging.Component("orchestrator").Debug("dispatching resolved title",
			"anilistId", entry.Media.ID,
			"status", string(status),
			"targetService", res.TargetService,
			"targetId", res.TargetID,
			"dryRun", o.cfg.DryRunMode,
		)
		actBefore := len(report.activityIDs)
		mutBefore := report.AddedRadarr + report.MonitoredSonarr + report.UnmonitoredSonarr + report.UnmonitoredRadarr
		errBefore := len(report.Errors)
		var outcome dispatchOutcome
		switch res.TargetService {
		case "RADARR":
			outcome = o.dispatchRadarr(ctx, entry, res, report)
			if outcome.shouldUpsert {
				if err := o.upsertSyncedMedia(ctx, entry, "MOVIE", "RADARR", nil, &res.TargetID, res.TitleOverride, outcome.monitoredStatus, "", false); err != nil {
					op.RecordFailure("process_items", "storage", "storage.upsert_synced_media", diagnostics.ReasonDBError, 0)
					recordError(report, fmt.Sprintf("%s: save synced media failed", entryDisplayTitle(entry, res.TitleOverride)), err, "anilistId", entry.Media.ID, "tmdbId", res.TargetID)
				}
			}
		case "SONARR":
			outcome = o.dispatchSonarr(ctx, entry, res, report)
			if outcome.shouldUpsert {
				seasonsStr := ""
				if outcome.season >= 0 {
					seasonsStr = strconv.Itoa(outcome.season)
				}
				if err := o.upsertSyncedMedia(ctx, entry, "SERIES", "SONARR", &res.TargetID, nil, res.TitleOverride, outcome.monitoredStatus, seasonsStr, outcome.pendingSonarrFollowup); err != nil {
					op.RecordFailure("process_items", "storage", "storage.upsert_synced_media", diagnostics.ReasonDBError, 0)
					recordError(report, fmt.Sprintf("%s: save synced media failed", entryDisplayTitle(entry, res.TitleOverride)), err, "anilistId", entry.Media.ID, "tvdbId", res.TargetID)
				}
			}
		}
		if res.TargetService == "RADARR" || res.TargetService == "SONARR" {
			mutAfter := report.AddedRadarr + report.MonitoredSonarr + report.UnmonitoredSonarr + report.UnmonitoredRadarr
			switch {
			case outcome.skipped:
				reason := outcome.skipReason
				if reason == "" {
					reason = diagnostics.ReasonTargetNotConfigured
				}
				op.RecordDecision(reason)
			case outcome.failed || len(report.Errors) > errBefore:
				op.RecordDecision(diagnostics.ReasonDispatchedFailed)
			default:
				succeededDispatches++
				if mutAfter == mutBefore && len(report.activityIDs) == actBefore && !o.itemStaged {
					op.RecordDecision(diagnostics.ReasonNoChange)
				} else {
					op.RecordDecision(diagnostics.ReasonDispatchedSuccess)
				}
			}
		}
		op.RecordItemDuration(time.Since(itemStart))
	}

	processDur := time.Since(processStart)
	op.SetItemLoopDuration(processDur)
	processOutcome := diagnostics.OutcomeSuccess
	if len(report.Errors) > 0 {
		if report.ItemsScanned > 0 && (succeededDispatches > 0 || report.QueuedReview > 0) && len(report.Errors) < report.ItemsScanned {
			report.Status = SyncStatusPartial
			processOutcome = diagnostics.OutcomePartial
		} else {
			report.Status = SyncStatusFailed
			processOutcome = diagnostics.OutcomeFailed
		}
	}
	op.RecordPhase("process_items", processOutcome, "", processDur, map[string]int64{
		"itemsScanned":      int64(report.ItemsScanned),
		"addedRadarr":       int64(report.AddedRadarr),
		"monitoredSonarr":   int64(report.MonitoredSonarr),
		"unmonitoredSonarr": int64(report.UnmonitoredSonarr),
		"unmonitoredRadarr": int64(report.UnmonitoredRadarr),
		"queuedReview":      int64(report.QueuedReview),
		"errors":            int64(len(report.Errors)),
	})

	o.finishSync(ctx, report, startTime)
	opOutcome := diagnostics.OutcomeSuccess
	switch report.Status {
	case SyncStatusPartial:
		opOutcome = diagnostics.OutcomePartial
	case SyncStatusFailed:
		opOutcome = diagnostics.OutcomeFailed
	}
	op.Finish(opOutcome, "")
	return report, nil
}

const maxSyncNotificationErrors = 5

func entryDisplayTitle(entry anilist.MediaListEntry, override string) string {
	if override != "" {
		return override
	}
	if entry.Media.Title.Romaji != "" {
		return entry.Media.Title.Romaji
	}
	if entry.Media.Title.UserPreferred != "" {
		return entry.Media.Title.UserPreferred
	}
	if entry.Media.Title.English != "" {
		return entry.Media.Title.English
	}
	return fmt.Sprintf("AniList #%d", entry.Media.ID)
}

func recordError(report *SyncReport, label string, err error, logAttrs ...any) {
	attrs := make([]any, 0, len(logAttrs)+2)
	attrs = append(attrs, logAttrs...)
	if err != nil {
		attrs = append(attrs, "err", logging.RedactError(err, false))
	}
	logging.Component("sync").Error(label, attrs...)

	if report == nil {
		return
	}
	if err == nil {
		report.Errors = append(report.Errors, label)
		return
	}
	detail := apperror.Message(err, "")
	if detail == "" {
		report.Errors = append(report.Errors, fmt.Sprintf("%s. Check logs for details.", label))
		return
	}
	report.Errors = append(report.Errors, fmt.Sprintf("%s: %s", label, detail))
}

func formatSyncErrorNotification(errs []string) string {
	if len(errs) == 0 {
		return ""
	}
	if len(errs) <= maxSyncNotificationErrors {
		return strings.Join(errs, "; ")
	}
	return fmt.Sprintf("%s; ...and %d more (check logs)", strings.Join(errs[:maxSyncNotificationErrors], "; "), len(errs)-maxSyncNotificationErrors)
}

func (o *Orchestrator) finishSync(ctx context.Context, report *SyncReport, startTime time.Time) {
	o.recordHistory(ctx, report, startTime)

	opID := diagnostics.OperationIDFromContext(ctx)
	logger := logging.Component("orchestrator")
	attrs := []any{
		"operationId", opID,
		"syncId", report.RunID,
		"trigger", string(report.Trigger),
		"status", string(report.Status),
		"durationMs", report.DurationMs,
		"itemsScanned", report.ItemsScanned,
		"addedRadarr", report.AddedRadarr,
		"monitoredSonarr", report.MonitoredSonarr,
		"unmonitoredSonarr", report.UnmonitoredSonarr,
		"unmonitoredRadarr", report.UnmonitoredRadarr,
		"queuedReview", report.QueuedReview,
		"errorCount", len(report.Errors),
	}
	if len(report.Errors) > 0 {
		attrs = append(attrs, "err", formatSyncErrorNotification(report.Errors))
	}
	switch report.Status {
	case SyncStatusFailed:
		logger.Error("sync failed", attrs...)
	case SyncStatusPartial:
		logger.Warn("sync completed with errors", attrs...)
	default:
		logger.Info("sync completed", attrs...)
	}

	if o.notifier != nil {
		if report.Status == SyncStatusFailed || len(report.Errors) > 0 {
			o.notifier.Dispatch(notification.SyncEvent{
				Type:      notification.EventSyncError,
				Timestamp: time.Now().UTC(),
				Error:     formatSyncErrorNotification(report.Errors),
			})
		}
		o.notifier.Dispatch(notification.SyncEvent{
			Type:              notification.EventSyncComplete,
			Timestamp:         time.Now().UTC(),
			DurationMs:        report.DurationMs,
			ItemsScanned:      report.ItemsScanned,
			AddedRadarr:       report.AddedRadarr,
			MonitoredSonarr:   report.MonitoredSonarr,
			UnmonitoredSonarr: report.UnmonitoredSonarr,
			UnmonitoredRadarr: report.UnmonitoredRadarr,
			QueuedReview:      report.QueuedReview,
		})
	}
}

type dispatchOutcome struct {
	monitoredStatus       string
	season                int
	shouldUpsert          bool
	pendingSonarrFollowup bool
	failed                bool
	skipped               bool
	skipReason            string
}

func (o *Orchestrator) dispatchRadarr(ctx context.Context, entry anilist.MediaListEntry, res *resolver.Result, report *SyncReport) dispatchOutcome {
	if o.radarr == nil {
		return dispatchOutcome{shouldUpsert: false, skipped: true, skipReason: diagnostics.ReasonTargetNotConfigured}
	}

	title := entry.Media.Title.Romaji
	if title == "" {
		title = entry.Media.Title.UserPreferred
	}
	if title == "" {
		title = entry.Media.Title.English
	}
	if res.TitleOverride != "" {
		title = res.TitleOverride
	}

	movie, alreadyReported, lookupErr := o.lookupLocalMovie(ctx, res.TargetID)
	if lookupErr != nil && !errors.Is(lookupErr, servarr.ErrNotFound) {
		if !alreadyReported {
			recordError(report, fmt.Sprintf("%s: look up movie in Radarr failed", title), lookupErr, "anilistId", entry.Media.ID, "tmdbId", res.TargetID)
		}
		return dispatchOutcome{shouldUpsert: false, failed: true}
	}

	movieExists := lookupErr == nil && movie != nil && movie.ID > 0

	if movieExists {
		isDropped := entry.Status == anilist.StatusDropped
		isCompleted := entry.Status == anilist.StatusCompleted

		if isDropped || isCompleted {
			unmonitorEnabled := (isDropped && o.cfg.UnmonitorDropped) || (isCompleted && o.cfg.UnmonitorCompleted)
			deleteEnabled := (isDropped && o.cfg.DeleteDropped) || (isCompleted && o.cfg.DeleteCompleted)

			hasManagedTag := false
			if unmonitorEnabled || deleteEnabled {
				var tagErr error
				hasManagedTag, tagErr = o.hasManagedTag(ctx, o.radarr.Client, movie.Tags)
				if tagErr != nil {
					recordError(report, fmt.Sprintf("%s: check Radarr managed tag failed", title), tagErr, "anilistId", entry.Media.ID, "tmdbId", movie.TMDBID, "movieId", movie.ID)
					return dispatchOutcome{shouldUpsert: false, failed: true}
				}
			}

			if hasManagedTag {
				romaji, english := entryTitles(entry)
				// Step 1: Unmonitor first if enabled
				if unmonitorEnabled && movie.Monitored {
					rule := cleanupRuleName("UNMONITOR", entry.Status)
					if o.cfg.DryRunMode {
						if err := o.stageAction(ctx, ActionUnmonitorMovie, "MOVIE", title, "RADARR", UnmonitorMoviePayload{
							StagedActivityMeta: StagedActivityMeta{
								TitleRomaji:   romaji,
								TitleEnglish:  english,
								AnilistStatus: string(entry.Status),
								Reason:        fmt.Sprintf("Unmonitored movie in Radarr (%s)", entry.Status),
							},
							MovieID:   movie.ID,
							TMDBID:    movie.TMDBID,
							Title:     movie.Title,
							AnilistID: entry.Media.ID,
							Rule:      rule,
						}); err != nil {
							recordError(report, fmt.Sprintf("%s: stage unmonitor movie failed", title), err, "anilistId", entry.Media.ID, "tmdbId", movie.TMDBID, "movieId", movie.ID)
							return dispatchOutcome{shouldUpsert: false}
						}
					} else {
						movie.Monitored = false
						updatedMovie, updErr := o.radarr.UpdateMovie(ctx, movie)
						if updErr != nil {
							recordError(report, fmt.Sprintf("%s: unmonitor movie failed", title), updErr, "anilistId", entry.Media.ID, "tmdbId", movie.TMDBID, "movieId", movie.ID)
							return dispatchOutcome{shouldUpsert: false}
						}
						if updatedMovie != nil && updatedMovie.ID > 0 {
							if !updatedMovie.HasFile && updatedMovie.MovieFileID == 0 && movie.HasFile {
								updatedMovie.HasFile = movie.HasFile
								updatedMovie.MovieFileID = movie.MovieFileID
							}
							movie = updatedMovie
						}
						o.cache.putMovie(movie)
						report.UnmonitoredRadarr++
						o.recordActivity(ctx, report, storage.ActivityEntry{
							EventType:     storage.ActivityEventUnmonitored,
							AniListID:     intPtrIfPositive(entry.Media.ID),
							TitleRomaji:   romaji,
							TitleEnglish:  english,
							MediaType:     "MOVIE",
							TargetService: storage.ActivityTargetRadarr,
							TMDBID:        intPtrIfPositive(movie.TMDBID),
							ServarrID:     intPtrIfPositive(movie.ID),
							Reason:        fmt.Sprintf("Unmonitored movie in Radarr (%s)", entry.Status),
							Details: map[string]any{
								"anilistStatus": string(entry.Status),
								"rule":          rule,
							},
						})
					}
				}

				// Step 2: Delete file if enabled (after unmonitoring)
				if deleteEnabled && movie.HasFile && movie.MovieFileID > 0 {
					rule := cleanupRuleName("DELETE", entry.Status)
					if o.cfg.DryRunMode {
						if err := o.stageAction(ctx, ActionDeleteFile, "MOVIE", title, "RADARR", DeleteFilePayload{
							StagedActivityMeta: StagedActivityMeta{
								TitleRomaji:   romaji,
								TitleEnglish:  english,
								AnilistStatus: string(entry.Status),
								Reason:        fmt.Sprintf("Deleted movie file in Radarr (%s)", entry.Status),
							},
							MovieID:            movie.ID,
							MovieFileID:        movie.MovieFileID,
							Title:              movie.Title,
							RequireUnmonitored: &unmonitorEnabled,
							AnilistID:          entry.Media.ID,
							TMDBID:             movie.TMDBID,
							Rule:               rule,
						}); err != nil {
							recordError(report, fmt.Sprintf("%s: stage delete movie file failed", title), err, "anilistId", entry.Media.ID, "tmdbId", movie.TMDBID, "movieId", movie.ID, "fileId", movie.MovieFileID)
							return dispatchOutcome{shouldUpsert: false}
						}
					} else if !o.shouldDeferDeletion(entry, "Radarr movie file", title) {
						if deleted, delErr := o.radarr.DeleteMovieFile(ctx, movie.MovieFileID); delErr != nil {
							recordError(report, fmt.Sprintf("%s: delete movie file failed", title), delErr, "anilistId", entry.Media.ID, "tmdbId", movie.TMDBID, "movieId", movie.ID, "fileId", movie.MovieFileID)
						} else if deleted {
							o.cache.clearMovieFile(ctx, movie.TMDBID)
							o.recordActivity(ctx, report, storage.ActivityEntry{
								EventType:     storage.ActivityEventDeleted,
								AniListID:     intPtrIfPositive(entry.Media.ID),
								TitleRomaji:   romaji,
								TitleEnglish:  english,
								MediaType:     "MOVIE",
								TargetService: storage.ActivityTargetRadarr,
								TMDBID:        intPtrIfPositive(movie.TMDBID),
								ServarrID:     intPtrIfPositive(movie.ID),
								Reason:        fmt.Sprintf("Deleted movie file in Radarr (%s)", entry.Status),
								Details: map[string]any{
									"anilistStatus": string(entry.Status),
									"rule":          rule,
									"filesDeleted":  1,
								},
							})
						}
					}
				}

				monStatus := "MONITORED"
				if !movie.Monitored || (unmonitorEnabled && !o.cfg.DryRunMode) {
					monStatus = "UNMONITORED"
				}
				return dispatchOutcome{monitoredStatus: monStatus, shouldUpsert: true}
			}

			monStatus := "MONITORED"
			if !movie.Monitored {
				monStatus = "UNMONITORED"
			}
			return dispatchOutcome{monitoredStatus: monStatus, shouldUpsert: true}
		}

		monStatus := "MONITORED"
		if !movie.Monitored {
			monStatus = "UNMONITORED"
		}
		return dispatchOutcome{monitoredStatus: monStatus, shouldUpsert: true}
	}

	// Movie is not in Radarr library
	if entry.Status == anilist.StatusDropped || (entry.Status == anilist.StatusCompleted &&
		(o.cleanupOnly(entry) || o.cfg.UnmonitorCompleted || o.cfg.DeleteCompleted)) {
		return dispatchOutcome{shouldUpsert: false}
	}

	var tags []int
	if !o.cfg.DryRunMode && o.cfg.TagName != "" {
		if tagID, tagErr := o.ensureTag(ctx, o.radarr.Client, o.cfg.TagName); tagErr == nil {
			tags = []int{tagID}
		}
	}

	year := 0
	if entry.Media.StartDate.Year != nil {
		year = *entry.Media.StartDate.Year
	}

	addReq := servarr.AddMovieRequest{
		Title:               title,
		TMDBID:              res.TargetID,
		Year:                year,
		QualityProfileID:    o.cfg.ResolveRadarrQualityProfileID(entry.Media.CountryOfOrigin),
		RootFolderPath:      o.cfg.RadarrRootFolderPath,
		Monitored:           o.cfg.RadarrMonitorOnAdd,
		MinimumAvailability: "announced",
		Tags:                tags,
		AddOptions: &servarr.AddMovieOptions{
			SearchForMovie: o.cfg.RadarrMonitorOnAdd && o.cfg.RadarrSearchOnAdd,
		},
	}

	romaji, english := entryTitles(entry)
	if o.cfg.DryRunMode {
		payload := AddMoviePayload{
			AddMovieRequest: addReq,
			StagedActivityMeta: StagedActivityMeta{
				TitleRomaji:   romaji,
				TitleEnglish:  english,
				AnilistStatus: string(entry.Status),
				Reason:        fmt.Sprintf("Added movie to Radarr (%s)", entry.Status),
			},
			AnilistID:      entry.Media.ID,
			ResolutionTier: res.Tier.String(),
		}
		if err := o.stageAction(ctx, ActionAddMovie, "MOVIE", title, "RADARR", payload); err != nil {
			recordError(report, fmt.Sprintf("%s: stage add movie failed", title), err, "anilistId", entry.Media.ID, "tmdbId", res.TargetID)
			return dispatchOutcome{shouldUpsert: false}
		}
		return dispatchOutcome{monitoredStatus: "UNMONITORED", shouldUpsert: true}
	}

	addedMovie, addErr := o.radarr.AddMovie(ctx, addReq)
	if addErr != nil {
		recordError(report, fmt.Sprintf("%s: add movie failed", title), addErr, "anilistId", entry.Media.ID, "tmdbId", res.TargetID)
		return dispatchOutcome{shouldUpsert: false}
	}
	o.cache.putMovie(addedMovie)

	report.AddedRadarr++
	var servarrID *int
	if addedMovie != nil {
		servarrID = intPtrIfPositive(addedMovie.ID)
	}
	o.recordActivity(ctx, report, storage.ActivityEntry{
		EventType:     storage.ActivityEventAdded,
		AniListID:     intPtrIfPositive(entry.Media.ID),
		TitleRomaji:   romaji,
		TitleEnglish:  english,
		MediaType:     "MOVIE",
		TargetService: storage.ActivityTargetRadarr,
		TMDBID:        intPtrIfPositive(res.TargetID),
		ServarrID:     servarrID,
		Reason:        fmt.Sprintf("Added movie to Radarr (%s)", entry.Status),
		Details: map[string]any{
			"anilistStatus":    string(entry.Status),
			"resolutionTier":   res.Tier.String(),
			"qualityProfileId": addReq.QualityProfileID,
			"rootFolderPath":   addReq.RootFolderPath,
			"monitored":        addReq.Monitored,
			"searchRequested":  addReq.AddOptions != nil && addReq.AddOptions.SearchForMovie,
		},
	})
	if o.notifier != nil {
		o.notifier.Dispatch(notification.SyncEvent{
			Type:          notification.EventMediaAdded,
			Timestamp:     time.Now().UTC(),
			Title:         title,
			MediaType:     "MOVIE",
			TargetService: "Radarr",
			AniListID:     entry.Media.ID,
			PosterURL:     entry.Media.CoverImageURL(),
		})
	}
	monitoredStatus := "UNMONITORED"
	if addReq.Monitored {
		monitoredStatus = "MONITORED"
	}
	return dispatchOutcome{monitoredStatus: monitoredStatus, shouldUpsert: true}
}

func (o *Orchestrator) dispatchSonarr(ctx context.Context, entry anilist.MediaListEntry, res *resolver.Result, report *SyncReport) dispatchOutcome {
	var pending bool
	if o.db != nil && (entry.Status == "" || entry.Status == anilist.StatusCurrent) {
		err := o.db.Read(ctx, func(ctx context.Context, q storage.Querier) error {
			return q.QueryRowContext(ctx, `SELECT sonarr_followup_pending FROM synced_media WHERE anilist_id = ? AND tvdb_id = ? AND target_service = 'SONARR'`, entry.Media.ID, res.TargetID).Scan(&pending)
		})
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			recordError(report, fmt.Sprintf("%s: load Sonarr follow-up failed", entryDisplayTitle(entry, res.TitleOverride)), err, "anilistId", entry.Media.ID, "tvdbId", res.TargetID)
			return dispatchOutcome{}
		}
	}
	outcome := o.dispatchSonarrWithDryRun(ctx, entry, res, report, o.cfg.DryRunMode, pending && !o.cfg.DryRunMode)
	if o.cfg.DryRunMode && pending {
		outcome.pendingSonarrFollowup = true
	}
	return outcome
}

func (o *Orchestrator) dispatchSonarrWithDryRun(ctx context.Context, entry anilist.MediaListEntry, res *resolver.Result, report *SyncReport, dryRun, searchAfterPruning bool) (outcome dispatchOutcome) {
	if o.sonarr == nil {
		return dispatchOutcome{shouldUpsert: false, skipped: true, skipReason: diagnostics.ReasonTargetNotConfigured}
	}

	title := entry.Media.Title.Romaji
	if title == "" {
		title = entry.Media.Title.UserPreferred
	}
	if title == "" {
		title = entry.Media.Title.English
	}
	if res.TitleOverride != "" {
		title = res.TitleOverride
	}

	targetSeason := res.TVDBSeason
	if targetSeason < 0 {
		targetSeason = 1
	}

	if blocked, err := o.reviewBlocksSeries(ctx, 0, res.TargetID); err != nil {
		recordError(report, fmt.Sprintf("%s: check active review preparation failed", title), err, "anilistId", entry.Media.ID, "tvdbId", res.TargetID)
		return dispatchOutcome{}
	} else if blocked {
		return dispatchOutcome{skipped: true, skipReason: diagnostics.ReasonReviewBlocked}
	}
	series, alreadyReported, lookupErr := o.lookupLocalSeries(ctx, res.TargetID)
	if lookupErr != nil && !errors.Is(lookupErr, servarr.ErrNotFound) {
		if !alreadyReported {
			recordError(report, fmt.Sprintf("%s: look up series in Sonarr failed", title), lookupErr, "anilistId", entry.Media.ID, "tvdbId", res.TargetID)
		}
		return dispatchOutcome{shouldUpsert: false, failed: true}
	}

	seriesExists := lookupErr == nil && series != nil && series.ID > 0
	if !seriesExists && (entry.Status == anilist.StatusDropped || (entry.Status == anilist.StatusCompleted &&
		(o.cleanupOnly(entry) || o.cfg.UnmonitorCompleted || o.cfg.DeleteCompleted))) {
		return dispatchOutcome{shouldUpsert: false}
	}
	if len(res.EpisodeNumbers) > 0 && !seriesExists {
		o.reviewMissingEpisodes(ctx, entry, targetSeason, res.EpisodeNumbers, report)
		return dispatchOutcome{monitoredStatus: "PENDING_REVIEW", season: targetSeason, shouldUpsert: true}
	}

	if !seriesExists {
		metaSeries, metaErr := o.lookupSeriesMetadata(ctx, res.TargetID)
		if metaErr != nil && !errors.Is(metaErr, servarr.ErrNotFound) {
			recordError(report, fmt.Sprintf("%s: look up series metadata failed", title), metaErr, "anilistId", entry.Media.ID, "tvdbId", res.TargetID)
			return dispatchOutcome{shouldUpsert: false, failed: true}
		}
		if metaErr == nil {
			series = metaSeries
		}

		monitorOnAdd := o.cfg.SonarrMonitorOnAdd
		pruneOnAdd := monitorOnAdd && o.cfg.UnmonitorWatched && entry.Progress > 0 &&
			(entry.Status == "" || entry.Status == anilist.StatusCurrent) && o.cfg.TagName != ""

		var seasons []servarr.Season
		if series != nil && len(series.Seasons) > 0 {
			targetFound := false
			for _, s := range series.Seasons {
				isTarget := s.SeasonNumber == targetSeason
				if isTarget {
					targetFound = true
				}
				seasons = append(seasons, servarr.Season{
					SeasonNumber: s.SeasonNumber,
					Monitored:    monitorOnAdd && isTarget,
				})
			}
			if !targetFound {
				seasons = append(seasons, servarr.Season{
					SeasonNumber: targetSeason,
					Monitored:    monitorOnAdd,
				})
			}
		} else {
			seasons = []servarr.Season{{SeasonNumber: targetSeason, Monitored: monitorOnAdd}}
		}

		var tags []int
		if !dryRun && o.cfg.TagName != "" {
			if tagID, tagErr := o.ensureTag(ctx, o.sonarr.Client, o.cfg.TagName); tagErr == nil {
				tags = []int{tagID}
			} else if pruneOnAdd {
				recordError(report, fmt.Sprintf("%s: tag new series failed", title), tagErr, "anilistId", entry.Media.ID, "tvdbId", res.TargetID)
				return dispatchOutcome{shouldUpsert: false}
			}
		}

		addReq := servarr.AddSeriesRequest{
			Title:            title,
			TVDBID:           res.TargetID,
			QualityProfileID: o.cfg.ResolveSonarrQualityProfileID(entry.Media.CountryOfOrigin),
			RootFolderPath:   o.cfg.SonarrRootFolderPath,
			SeriesType:       o.cfg.SonarrSeriesType,
			Monitored:        monitorOnAdd,
			SeasonFolder:     true,
			Seasons:          seasons,
			Tags:             tags,
			AddOptions: &servarr.AddSeriesOptions{
				SearchForMissingEpisodes: monitorOnAdd && o.cfg.SonarrSearchOnAdd && !pruneOnAdd,
			},
		}
		if !monitorOnAdd {
			addReq.AddOptions.Monitor = "none"
		}

		romaji, english := entryTitles(entry)
		if dryRun {
			payload := AddSeriesPayload{
				AddSeriesRequest: addReq,
				StagedActivityMeta: StagedActivityMeta{
					TitleRomaji:   romaji,
					TitleEnglish:  english,
					AnilistStatus: string(entry.Status),
					Reason:        fmt.Sprintf("Added series to Sonarr (%s)", entry.Status),
				},
				TargetSeason:   targetSeason,
				AnilistID:      entry.Media.ID,
				ResolutionTier: res.Tier.String(),
			}
			if pruneOnAdd {
				payload.WatchedEntry = &entry
			}
			if err := o.stageAction(ctx, ActionAddSeries, "SERIES", title, "SONARR", payload); err != nil {
				recordError(report, fmt.Sprintf("%s: stage add series failed", title), err, "anilistId", entry.Media.ID, "tvdbId", res.TargetID)
				return dispatchOutcome{shouldUpsert: false}
			}
			return dispatchOutcome{monitoredStatus: "UNMONITORED", season: targetSeason, shouldUpsert: true}
		}

		var addErr error
		series, addErr = o.sonarr.AddSeries(ctx, addReq)
		if addErr != nil {
			recordError(report, fmt.Sprintf("%s: add series failed", title), addErr, "anilistId", entry.Media.ID, "tvdbId", res.TargetID)
			return dispatchOutcome{shouldUpsert: false}
		}
		o.cache.putSeries(series)
		if series != nil {
			o.cache.invalidateEpisodes(ctx, series.ID)
		}

		monitoredStatus := "UNMONITORED"
		if monitorOnAdd {
			report.MonitoredSonarr++
			monitoredStatus = "MONITORED"
		}
		var servarrID *int
		if series != nil {
			servarrID = intPtrIfPositive(series.ID)
		}
		o.recordActivity(ctx, report, storage.ActivityEntry{
			EventType:     storage.ActivityEventAdded,
			AniListID:     intPtrIfPositive(entry.Media.ID),
			TitleRomaji:   romaji,
			TitleEnglish:  english,
			MediaType:     "SERIES",
			TargetService: storage.ActivityTargetSonarr,
			TVDBID:        intPtrIfPositive(res.TargetID),
			ServarrID:     servarrID,
			Reason:        fmt.Sprintf("Added series to Sonarr (%s)", entry.Status),
			Details: map[string]any{
				"anilistStatus":    string(entry.Status),
				"resolutionTier":   res.Tier.String(),
				"qualityProfileId": addReq.QualityProfileID,
				"rootFolderPath":   addReq.RootFolderPath,
				"monitored":        addReq.Monitored,
				"searchRequested":  addReq.AddOptions != nil && addReq.AddOptions.SearchForMissingEpisodes,
				"seriesType":       addReq.SeriesType,
				"season":           targetSeason,
			},
		})
		if o.notifier != nil {
			o.notifier.Dispatch(notification.SyncEvent{
				Type:          notification.EventMediaAdded,
				Timestamp:     time.Now().UTC(),
				Title:         title,
				MediaType:     "SERIES",
				TargetService: "Sonarr",
				AniListID:     entry.Media.ID,
				Season:        &targetSeason,
				PosterURL:     entry.Media.CoverImageURL(),
			})
		}
		if !pruneOnAdd {
			return dispatchOutcome{monitoredStatus: monitoredStatus, season: targetSeason, shouldUpsert: true}
		}
		searchAfterPruning = true
	}

	if searchAfterPruning {
		// Adding succeeded even if Sonarr has not refreshed episodes yet.
		defer func() {
			outcome.shouldUpsert = true
			outcome.season = targetSeason
			outcome.pendingSonarrFollowup = searchAfterPruning
			if outcome.monitoredStatus == "" {
				outcome.monitoredStatus = "UNMONITORED"
				if series.Monitored {
					outcome.monitoredStatus = "MONITORED"
				}
			}
		}()
	}

	// Series already exists in Sonarr library
	episodes, epErr := o.getEpisodes(ctx, series.ID)
	if epErr != nil {
		recordError(report, fmt.Sprintf("%s: load episodes failed", title), epErr, "anilistId", entry.Media.ID, "tvdbId", res.TargetID, "seriesId", series.ID)
		return dispatchOutcome{shouldUpsert: false}
	}
	if searchAfterPruning && len(episodes) == 0 {
		return dispatchOutcome{}
	}
	overrideEpisodeIDs, resolved := resolveOverrideEpisodes(episodes, targetSeason, res.EpisodeNumbers)
	if !resolved {
		o.reviewMissingEpisodes(ctx, entry, targetSeason, res.EpisodeNumbers, report)
		return dispatchOutcome{monitoredStatus: "PENDING_REVIEW", season: targetSeason, shouldUpsert: true}
	}
	var episodeOverride *EpisodeOverrideScope
	if len(overrideEpisodeIDs) > 0 {
		episodeOverride = &EpisodeOverrideScope{SeasonNumber: targetSeason, AniListID: entry.Media.ID, EpisodeNumbers: res.EpisodeNumbers, EpisodeIDs: overrideEpisodeIDs}
	}

	var startDate time.Time
	if entry.Media.StartDate.Year != nil && *entry.Media.StartDate.Year > 0 {
		m := 1
		if entry.Media.StartDate.Month != nil && *entry.Media.StartDate.Month > 0 {
			m = *entry.Media.StartDate.Month
		}
		d := 1
		if entry.Media.StartDate.Day != nil && *entry.Media.StartDate.Day > 0 {
			d = *entry.Media.StartDate.Day
		}
		startDate = time.Date(*entry.Media.StartDate.Year, time.Month(m), d, 0, 0, 0, 0, time.UTC)
	}

	titles := []string{entry.Media.Title.Romaji, entry.Media.Title.English, entry.Media.Title.UserPreferred}
	titles = append(titles, entry.Media.Synonyms...)

	domainEpisodes := make([]season.Episode, len(episodes))
	for i, ep := range episodes {
		pDate, _ := ep.PremiereDate()
		domainEpisodes[i] = season.Episode{
			SeasonNumber:  ep.SeasonNumber,
			EpisodeNumber: ep.EpisodeNumber,
			AirDate:       pDate,
			FinaleType:    ep.FinaleType,
		}
	}

	tolerance := time.Duration(o.cfg.DateToleranceDays) * 24 * time.Hour
	matchRes := season.MatchSeason(startDate, titles, domainEpisodes, tolerance)
	if res.Tier != resolver.TierOverride && targetSeason != 0 && matchRes.Season > 0 && !matchRes.Conflict {
		if matchRes.MatchedBy == season.MatchMethodBoth || matchRes.MatchedBy == season.MatchMethodAirDate {
			targetSeason = matchRes.Season
		} else if hasExplicitSeason(titles...) {
			targetSeason = matchRes.Season
		}
	}
	subSeasonNum := extractSubSeasonNumber(titles...)
	wholeSeason := res.WholeSeason
	if !wholeSeason && len(overrideEpisodeIDs) == 0 && entry.Media.Episodes != nil {
		wholeSeason = coversWholeSplitSeason(episodes, targetSeason, subSeasonNum, *entry.Media.Episodes, startDate, tolerance)
	}
	var sliceEpisodeIDs []int
	var isSplitCour bool
	if !wholeSeason {
		sliceEpisodeIDs, isSplitCour = FindSubSeasonEpisodeSlice(episodes, targetSeason, subSeasonNum, startDate, tolerance)
	}
	if len(overrideEpisodeIDs) > 0 {
		sliceEpisodeIDs, isSplitCour = overrideEpisodeIDs, true
	}
	watchedPruningStatus := entry.Status == "" || entry.Status == anilist.StatusCurrent || entry.Status == anilist.StatusCompleted
	watchedPruningActive := watchedPruningStatus && entry.Progress > 0 && (o.cfg.UnmonitorWatched || o.cfg.DeleteWatched)
	hasActiveCleanup := (entry.Status == anilist.StatusCompleted && (o.cfg.UnmonitorCompleted || o.cfg.DeleteCompleted)) ||
		(entry.Status == anilist.StatusDropped && (o.cfg.UnmonitorDropped || o.cfg.DeleteDropped)) ||
		watchedPruningActive

	hasManagedTag := false
	if searchAfterPruning || hasActiveCleanup {
		var tagErr error
		hasManagedTag, tagErr = o.hasManagedTag(ctx, o.sonarr.Client, series.Tags)
		if tagErr != nil {
			recordError(report, fmt.Sprintf("%s: check Sonarr managed tag failed", title), tagErr, "anilistId", entry.Media.ID, "tvdbId", series.TVDBID, "seriesId", series.ID)
			return dispatchOutcome{shouldUpsert: false}
		}
	}
	if hasManagedTag && !wholeSeason && !isSplitCour && (subSeasonNum > 0 || hasMidseasonBoundary(episodes, targetSeason)) && hasActiveCleanup {
		recordError(report, fmt.Sprintf("%s: unresolved cour boundary for season %d", title, targetSeason), nil, "anilistId", entry.Media.ID, "tvdbId", series.TVDBID, "seriesId", series.ID, "season", targetSeason)
		return dispatchOutcome{shouldUpsert: false}
	}

	var candidateEpisodes []servarr.Episode
	for _, ep := range episodes {
		if (isSplitCour && containsInt(sliceEpisodeIDs, ep.ID)) || (!isSplitCour && ep.SeasonNumber == targetSeason) {
			candidateEpisodes = append(candidateEpisodes, ep)
		}
	}
	sort.Slice(candidateEpisodes, func(i, j int) bool {
		return candidateEpisodes[i].EpisodeNumber < candidateEpisodes[j].EpisodeNumber
	})

	isDropped := entry.Status == anilist.StatusDropped
	isCompleted := entry.Status == anilist.StatusCompleted

	if isDropped || isCompleted {
		unmonitorEnabled := (isDropped && o.cfg.UnmonitorDropped) || (isCompleted && o.cfg.UnmonitorCompleted)
		deleteEnabled := (isDropped && o.cfg.DeleteDropped) || (isCompleted && o.cfg.DeleteCompleted)
		watchedEpisodes := watchedEpisodeSlice(candidateEpisodes, entry.Progress)

		if hasManagedTag {
			romaji, english := entryTitles(entry)
			// Step 1: Unmonitor if enabled
			if unmonitorEnabled {
				rule := cleanupRuleName("UNMONITOR", entry.Status)
				if isSplitCour && len(sliceEpisodeIDs) > 0 {
					anyMonitored := false
					for _, ep := range episodes {
						if containsInt(sliceEpisodeIDs, ep.ID) && ep.Monitored {
							anyMonitored = true
							break
						}
					}
					if anyMonitored {
						epNums := selectedEpisodeNumbers(episodes, sliceEpisodeIDs)
						if dryRun {
							if err := o.stageAction(ctx, ActionUnmonitorSeason, "SERIES", title, "SONARR", MonitorSeasonPayload{
								StagedActivityMeta: StagedActivityMeta{
									TitleRomaji:   romaji,
									TitleEnglish:  english,
									AnilistStatus: string(entry.Status),
									Reason:        fmt.Sprintf("Unmonitored %d episode(s) in season %d (%s)", len(sliceEpisodeIDs), targetSeason, entry.Status),
								},
								SeriesID:        series.ID,
								TVDBID:          series.TVDBID,
								SeasonNumber:    targetSeason,
								EpisodeIDs:      sliceEpisodeIDs,
								EpisodeNumbers:  epNums,
								EpisodeOverride: episodeOverride,
								AnilistID:       entry.Media.ID,
								Rule:            rule,
								SplitCour:       true,
							}); err != nil {
								recordError(report, fmt.Sprintf("%s: stage unmonitor episodes failed", title), err, "anilistId", entry.Media.ID, "tvdbId", series.TVDBID, "seriesId", series.ID)
								return dispatchOutcome{shouldUpsert: false}
							}
						} else {
							if monErr := o.sonarr.MonitorEpisodes(ctx, sliceEpisodeIDs, false); monErr != nil {
								recordError(report, fmt.Sprintf("%s: unmonitor episodes failed", title), monErr, "anilistId", entry.Media.ID, "tvdbId", series.TVDBID, "seriesId", series.ID)
								return dispatchOutcome{shouldUpsert: false}
							}
							o.cache.invalidateEpisodes(ctx, series.ID)
							report.UnmonitoredSonarr++
							o.recordActivity(ctx, report, storage.ActivityEntry{
								EventType:     storage.ActivityEventUnmonitored,
								AniListID:     intPtrIfPositive(entry.Media.ID),
								TitleRomaji:   romaji,
								TitleEnglish:  english,
								MediaType:     "SERIES",
								TargetService: storage.ActivityTargetSonarr,
								TVDBID:        intPtrIfPositive(series.TVDBID),
								ServarrID:     intPtrIfPositive(series.ID),
								Reason:        fmt.Sprintf("Unmonitored %d episode(s) in season %d (%s)", len(sliceEpisodeIDs), targetSeason, entry.Status),
								Details: map[string]any{
									"anilistStatus": string(entry.Status),
									"rule":          rule,
									"season":        targetSeason,
									"episodes":      epNums,
								},
							})
							for i := range episodes {
								if containsInt(sliceEpisodeIDs, episodes[i].ID) {
									episodes[i].Monitored = false
								}
							}
						}
					}
				} else {
					seasonMonitored := false
					for i := range series.Seasons {
						if series.Seasons[i].SeasonNumber == targetSeason && series.Seasons[i].Monitored {
							seasonMonitored = true
							if !dryRun {
								series.Seasons[i].Monitored = false
							}
							break
						}
					}
					if seasonMonitored {
						if dryRun {
							if err := o.stageAction(ctx, ActionUnmonitorSeason, "SERIES", title, "SONARR", MonitorSeasonPayload{
								StagedActivityMeta: StagedActivityMeta{
									TitleRomaji:   romaji,
									TitleEnglish:  english,
									AnilistStatus: string(entry.Status),
									Reason:        fmt.Sprintf("Unmonitored season %d in Sonarr (%s)", targetSeason, entry.Status),
								},
								SeriesID:     series.ID,
								TVDBID:       series.TVDBID,
								SeasonNumber: targetSeason,
								AnilistID:    entry.Media.ID,
								Rule:         rule,
							}); err != nil {
								recordError(report, fmt.Sprintf("%s: stage unmonitor season %d failed", title, targetSeason), err, "anilistId", entry.Media.ID, "tvdbId", series.TVDBID, "seriesId", series.ID, "season", targetSeason)
								return dispatchOutcome{shouldUpsert: false}
							}
						} else {
							updatedSeries, updErr := o.updateSonarrSeries(ctx, series)
							if updErr != nil {
								recordError(report, fmt.Sprintf("%s: unmonitor season %d failed", title, targetSeason), updErr, "anilistId", entry.Media.ID, "tvdbId", series.TVDBID, "seriesId", series.ID, "season", targetSeason)
								return dispatchOutcome{shouldUpsert: false}
							}
							series = updatedSeries
							report.UnmonitoredSonarr++
							o.recordActivity(ctx, report, storage.ActivityEntry{
								EventType:     storage.ActivityEventUnmonitored,
								AniListID:     intPtrIfPositive(entry.Media.ID),
								TitleRomaji:   romaji,
								TitleEnglish:  english,
								MediaType:     "SERIES",
								TargetService: storage.ActivityTargetSonarr,
								TVDBID:        intPtrIfPositive(series.TVDBID),
								ServarrID:     intPtrIfPositive(series.ID),
								Reason:        fmt.Sprintf("Unmonitored season %d in Sonarr (%s)", targetSeason, entry.Status),
								Details: map[string]any{
									"anilistStatus": string(entry.Status),
									"rule":          rule,
									"season":        targetSeason,
								},
							})
							for i := range episodes {
								if episodes[i].SeasonNumber == targetSeason {
									episodes[i].Monitored = false
								}
							}
						}
					}
				}
			} else if isCompleted && o.cfg.UnmonitorWatched && len(watchedEpisodes) > 0 {
				scope := watchedCleanupScope{
					dryRun:          dryRun,
					series:          series,
					episodes:        episodes,
					watchedEpisodes: watchedEpisodes,
					entry:           entry,
					title:           title,
					targetSeason:    targetSeason,
					episodeOverride: episodeOverride,
					report:          report,
				}
				if !o.unmonitorWatchedEpisodes(ctx, scope) {
					return dispatchOutcome{shouldUpsert: false}
				}
			}

			// Step 2: Delete files if enabled (executed after unmonitoring)
			if deleteEnabled {
				rule := cleanupRuleName("DELETE", entry.Status)
				var targetEpisodeIDs []int
				if isSplitCour && len(sliceEpisodeIDs) > 0 {
					for _, ep := range episodes {
						if containsInt(sliceEpisodeIDs, ep.ID) {
							targetEpisodeIDs = append(targetEpisodeIDs, ep.ID)
						}
					}
				} else {
					for _, ep := range episodes {
						if ep.SeasonNumber == targetSeason {
							targetEpisodeIDs = append(targetEpisodeIDs, ep.ID)
						}
					}
				}

				targetFileIDs := scopedEpisodeFileIDs(episodes, targetEpisodeIDs)
				if len(targetFileIDs) > 0 {
					if dryRun {
						if err := o.stageAction(ctx, ActionDeleteFile, "SERIES", title, "SONARR", DeleteFilePayload{
							StagedActivityMeta: StagedActivityMeta{
								TitleRomaji:   romaji,
								TitleEnglish:  english,
								AnilistStatus: string(entry.Status),
								Reason:        fmt.Sprintf("Deleted %d episode file(s) in season %d (%s)", len(targetFileIDs), targetSeason, entry.Status),
							},
							SeriesID:           series.ID,
							EpisodeFileIDs:     targetFileIDs,
							Title:              series.Title,
							EpisodeIDs:         targetEpisodeIDs,
							EpisodeNumbers:     selectedEpisodeNumbers(episodes, targetEpisodeIDs),
							EpisodeSeason:      targetSeason,
							EpisodeOverride:    episodeOverride,
							RequireUnmonitored: &unmonitorEnabled,
							AnilistID:          entry.Media.ID,
							TVDBID:             series.TVDBID,
							Rule:               rule,
						}); err != nil {
							recordError(report, fmt.Sprintf("%s: stage delete episode files failed", title), err, "anilistId", entry.Media.ID, "tvdbId", series.TVDBID, "seriesId", series.ID, "season", targetSeason)
							return dispatchOutcome{shouldUpsert: false}
						}
					} else if !o.shouldDeferDeletion(entry, "Sonarr episode file", title) {
						o.deleteSonarrEpisodeFilesAndRecord(ctx, liveEpisodeDeleteSpec{
							entry:          entry,
							series:         series,
							episodes:       episodes,
							fileIDs:        targetFileIDs,
							season:         targetSeason,
							rule:           rule,
							errPrefix:      "delete episode file",
							reasonTemplate: fmt.Sprintf("Deleted %%d episode file(s) in season %d (%s)", targetSeason, entry.Status),
							report:         report,
						})
					}
				}
			} else if isCompleted && o.cfg.DeleteWatched && len(watchedEpisodes) > 0 {
				scope := watchedCleanupScope{
					dryRun:          dryRun,
					series:          series,
					episodes:        episodes,
					watchedEpisodes: watchedEpisodes,
					entry:           entry,
					title:           title,
					targetSeason:    targetSeason,
					episodeOverride: episodeOverride,
					report:          report,
				}
				o.deleteWatchedEpisodes(ctx, scope, o.cfg.UnmonitorWatched || o.cfg.UnmonitorCompleted)
			}

			// Untagged series do not undergo unmonitoring or deletion
		}

		// Determine monitoredStatus for synced_media
		isMon := false
		if isSplitCour && len(sliceEpisodeIDs) > 0 {
			for _, ep := range episodes {
				if containsInt(sliceEpisodeIDs, ep.ID) && ep.Monitored {
					isMon = true
					break
				}
			}
		} else if isCompleted && !unmonitorEnabled && o.cfg.UnmonitorWatched && len(candidateEpisodes) > 0 {
			for _, ep := range episodes {
				if ep.SeasonNumber == targetSeason && ep.Monitored {
					isMon = true
					break
				}
			}
		} else {
			for _, s := range series.Seasons {
				if s.SeasonNumber == targetSeason && s.Monitored {
					isMon = true
					break
				}
			}
		}
		monStatus := "UNMONITORED"
		if isMon && series.Monitored {
			monStatus = "MONITORED"
		}
		return dispatchOutcome{monitoredStatus: monStatus, season: targetSeason, shouldUpsert: true}
	}

	// Watched episode unmonitoring and file deletion (pruning)
	var watchedCount int
	var watchedEpisodes []servarr.Episode
	if (entry.Status == "" || entry.Status == anilist.StatusCurrent) && entry.Progress > 0 && (o.cfg.UnmonitorWatched || o.cfg.DeleteWatched) {
		watchedEpisodes = watchedEpisodeSlice(candidateEpisodes, entry.Progress)
		watchedCount = len(watchedEpisodes)
	}
	if searchAfterPruning && len(candidateEpisodes) == 0 {
		return dispatchOutcome{}
	}
	if searchAfterPruning && !hasManagedTag {
		recordError(report, fmt.Sprintf("%s: cannot prune new series before search (missing managed tag)", title), nil, "anilistId", entry.Media.ID, "tvdbId", series.TVDBID, "seriesId", series.ID)
		return dispatchOutcome{shouldUpsert: false}
	}
	if hasManagedTag && watchedCount > 0 {
		scope := watchedCleanupScope{
			dryRun:          dryRun,
			series:          series,
			episodes:        episodes,
			watchedEpisodes: watchedEpisodes,
			entry:           entry,
			title:           title,
			targetSeason:    targetSeason,
			episodeOverride: episodeOverride,
			report:          report,
		}

		// Step 1: Unmonitor watched episodes if enabled
		if o.cfg.UnmonitorWatched {
			if !o.unmonitorWatchedEpisodes(ctx, scope) {
				return dispatchOutcome{shouldUpsert: false}
			}
		}

		// Step 2: Delete episode files if enabled (after unmonitoring)
		if o.cfg.DeleteWatched {
			o.deleteWatchedEpisodes(ctx, scope, o.cfg.UnmonitorWatched)
		}
	}

	if searchAfterPruning {
		if o.cfg.SonarrSearchOnAdd {
			if err := o.searchUnwatchedEpisodes(ctx, candidateEpisodes, watchedCount); err != nil {
				recordError(report, fmt.Sprintf("%s: search new series episodes failed", title), err, "anilistId", entry.Media.ID, "tvdbId", series.TVDBID, "seriesId", series.ID)
				return dispatchOutcome{shouldUpsert: false}
			}
		}
		searchAfterPruning = false
		return dispatchOutcome{monitoredStatus: "MONITORED", season: targetSeason, shouldUpsert: true}
	}

	// Additive: selectively monitor target season / sub-season
	romaji, english := entryTitles(entry)
	if (isSplitCour && len(sliceEpisodeIDs) > 0) || (o.cfg.UnmonitorWatched && watchedCount > 0) {
		var episodesToMonitor []int
		for i, ep := range candidateEpisodes {
			if o.cfg.UnmonitorWatched && i < watchedCount {
				continue
			}
			if !ep.Monitored {
				episodesToMonitor = append(episodesToMonitor, ep.ID)
			}
		}

		if len(episodesToMonitor) > 0 {
			epNums := selectedEpisodeNumbers(episodes, episodesToMonitor)
			if dryRun {
				if err := o.stageAction(ctx, ActionMonitorSeason, "SERIES", title, "SONARR", MonitorSeasonPayload{
					StagedActivityMeta: StagedActivityMeta{
						TitleRomaji:   romaji,
						TitleEnglish:  english,
						AnilistStatus: string(entry.Status),
						Reason:        fmt.Sprintf("Monitored %d episode(s) in season %d (%s)", len(episodesToMonitor), targetSeason, entry.Status),
					},
					SeriesID:        series.ID,
					TVDBID:          series.TVDBID,
					SeasonNumber:    targetSeason,
					EpisodeIDs:      episodesToMonitor,
					EpisodeNumbers:  epNums,
					EpisodeOverride: episodeOverride,
					AnilistID:       entry.Media.ID,
					SplitCour:       isSplitCour,
				}); err != nil {
					recordError(report, fmt.Sprintf("%s: stage monitor episodes failed", title), err, "anilistId", entry.Media.ID, "tvdbId", series.TVDBID, "seriesId", series.ID)
					return dispatchOutcome{shouldUpsert: false}
				}
				return dispatchOutcome{monitoredStatus: "UNMONITORED", season: targetSeason, shouldUpsert: true}
			}
			if !series.Monitored {
				series.Monitored = true
				updatedSeries, updErr := o.updateSonarrSeries(ctx, series)
				if updErr != nil {
					recordError(report, fmt.Sprintf("%s: update series failed", title), updErr, "anilistId", entry.Media.ID, "tvdbId", series.TVDBID, "seriesId", series.ID)
					return dispatchOutcome{shouldUpsert: false}
				}
				series = updatedSeries
			}
			if monErr := o.sonarr.MonitorEpisodes(ctx, episodesToMonitor, true); monErr != nil {
				recordError(report, fmt.Sprintf("%s: monitor episodes failed", title), monErr, "anilistId", entry.Media.ID, "tvdbId", series.TVDBID, "seriesId", series.ID)
				return dispatchOutcome{shouldUpsert: false}
			}
			o.cache.invalidateEpisodes(ctx, series.ID)
			report.MonitoredSonarr++
			o.recordActivity(ctx, report, storage.ActivityEntry{
				EventType:     storage.ActivityEventMonitored,
				AniListID:     intPtrIfPositive(entry.Media.ID),
				TitleRomaji:   romaji,
				TitleEnglish:  english,
				MediaType:     "SERIES",
				TargetService: storage.ActivityTargetSonarr,
				TVDBID:        intPtrIfPositive(series.TVDBID),
				ServarrID:     intPtrIfPositive(series.ID),
				Reason:        fmt.Sprintf("Monitored %d episode(s) in season %d (%s)", len(episodesToMonitor), targetSeason, entry.Status),
				Details: map[string]any{
					"anilistStatus":   string(entry.Status),
					"season":          targetSeason,
					"episodes":        epNums,
					"splitCour":       isSplitCour,
					"episodeOverride": episodeOverride != nil,
					"searchRequested": o.cfg.SonarrSearchOnAdd,
				},
			})
			if o.notifier != nil {
				o.notifier.Dispatch(notification.SyncEvent{
					Type:          notification.EventMediaAdded,
					Timestamp:     time.Now().UTC(),
					Title:         title,
					MediaType:     "SERIES",
					TargetService: "Sonarr",
					AniListID:     entry.Media.ID,
					Season:        &targetSeason,
					Episodes:      sliceEpisodeIDs,
					PosterURL:     entry.Media.CoverImageURL(),
				})
			}
			if o.cfg.SonarrSearchOnAdd {
				searchWatched := 0
				if o.cfg.UnmonitorWatched {
					searchWatched = watchedCount
				}
				if err := o.searchUnwatchedEpisodes(ctx, candidateEpisodes, searchWatched); err != nil {
					recordError(report, fmt.Sprintf("%s: search unwatched episodes failed", title), err, "anilistId", entry.Media.ID, "tvdbId", series.TVDBID, "seriesId", series.ID)
				}
			}
			return dispatchOutcome{monitoredStatus: "MONITORED", season: targetSeason, shouldUpsert: true}
		}
		monStatus := "UNMONITORED"
		if series.Monitored {
			monStatus = "MONITORED"
		}
		return dispatchOutcome{monitoredStatus: monStatus, season: targetSeason, shouldUpsert: true}
	}

	// Entire season selective monitoring
	seasonNeedsMonitor := true
	for i := range series.Seasons {
		if series.Seasons[i].SeasonNumber == targetSeason {
			if series.Seasons[i].Monitored {
				seasonNeedsMonitor = false
			} else if !dryRun {
				series.Seasons[i].Monitored = true
			}
			break
		}
	}

	if seasonNeedsMonitor {
		if dryRun {
			if err := o.stageAction(ctx, ActionMonitorSeason, "SERIES", title, "SONARR", MonitorSeasonPayload{
				StagedActivityMeta: StagedActivityMeta{
					TitleRomaji:   romaji,
					TitleEnglish:  english,
					AnilistStatus: string(entry.Status),
					Reason:        fmt.Sprintf("Monitored season %d in Sonarr (%s)", targetSeason, entry.Status),
				},
				SeriesID:     series.ID,
				TVDBID:       series.TVDBID,
				SeasonNumber: targetSeason,
				AnilistID:    entry.Media.ID,
			}); err != nil {
				recordError(report, fmt.Sprintf("%s: stage monitor season %d failed", title, targetSeason), err, "anilistId", entry.Media.ID, "tvdbId", series.TVDBID, "seriesId", series.ID, "season", targetSeason)
				return dispatchOutcome{shouldUpsert: false}
			}
			return dispatchOutcome{monitoredStatus: "UNMONITORED", season: targetSeason, shouldUpsert: true}
		}
		series.Monitored = true
		found := false
		for i := range series.Seasons {
			if series.Seasons[i].SeasonNumber == targetSeason {
				series.Seasons[i].Monitored = true
				found = true
				break
			}
		}
		if !found {
			series.Seasons = append(series.Seasons, servarr.Season{
				SeasonNumber: targetSeason,
				Monitored:    true,
			})
		}
		updatedSeries, updErr := o.updateSonarrSeries(ctx, series)
		if updErr != nil {
			recordError(report, fmt.Sprintf("%s: monitor season %d failed", title, targetSeason), updErr, "anilistId", entry.Media.ID, "tvdbId", series.TVDBID, "seriesId", series.ID, "season", targetSeason)
			return dispatchOutcome{shouldUpsert: false}
		}
		series = updatedSeries
		report.MonitoredSonarr++
		o.recordActivity(ctx, report, storage.ActivityEntry{
			EventType:     storage.ActivityEventMonitored,
			AniListID:     intPtrIfPositive(entry.Media.ID),
			TitleRomaji:   romaji,
			TitleEnglish:  english,
			MediaType:     "SERIES",
			TargetService: storage.ActivityTargetSonarr,
			TVDBID:        intPtrIfPositive(series.TVDBID),
			ServarrID:     intPtrIfPositive(series.ID),
			Reason:        fmt.Sprintf("Monitored season %d in Sonarr (%s)", targetSeason, entry.Status),
			Details: map[string]any{
				"anilistStatus":   string(entry.Status),
				"season":          targetSeason,
				"splitCour":       false,
				"episodeOverride": false,
				"searchRequested": o.cfg.SonarrSearchOnAdd,
			},
		})
		if o.notifier != nil {
			o.notifier.Dispatch(notification.SyncEvent{
				Type:          notification.EventMediaAdded,
				Timestamp:     time.Now().UTC(),
				Title:         title,
				MediaType:     "SERIES",
				TargetService: "Sonarr",
				AniListID:     entry.Media.ID,
				Season:        &targetSeason,
				PosterURL:     entry.Media.CoverImageURL(),
			})
		}
		if o.cfg.SonarrSearchOnAdd {
			_, _ = o.sonarr.SearchSeason(ctx, series.ID, targetSeason)
		}
		return dispatchOutcome{monitoredStatus: "MONITORED", season: targetSeason, shouldUpsert: true}
	}

	monStatus := "UNMONITORED"
	if series.Monitored {
		monStatus = "MONITORED"
	}
	return dispatchOutcome{monitoredStatus: monStatus, season: targetSeason, shouldUpsert: true}
}

func (o *Orchestrator) searchUnwatchedEpisodes(ctx context.Context, episodes []servarr.Episode, watchedCount int) error {
	var ids []int
	for i, ep := range episodes {
		if i >= watchedCount && !ep.HasFile {
			ids = append(ids, ep.ID)
		}
	}
	if len(ids) == 0 {
		return nil
	}
	_, err := o.sonarr.ExecuteCommand(ctx, map[string]any{"name": "EpisodeSearch", "episodeIds": ids})
	return err
}

func selectedEpisodeNumbers(episodes []servarr.Episode, ids []int) []int {
	var numbers []int
	for _, ep := range episodes {
		if containsInt(ids, ep.ID) {
			numbers = append(numbers, ep.EpisodeNumber)
		}
	}
	sort.Ints(numbers)
	return numbers
}

func resolveOverrideEpisodes(episodes []servarr.Episode, seasonNumber int, numbers []int) ([]int, bool) {
	var ids []int
	for _, number := range numbers {
		found := false
		for _, ep := range episodes {
			if ep.SeasonNumber == seasonNumber && ep.EpisodeNumber == number && ep.ID > 0 {
				ids = append(ids, ep.ID)
				found = true
				break
			}
		}
		if !found {
			return nil, false
		}
	}
	return ids, true
}

func (o *Orchestrator) reviewMissingEpisodes(ctx context.Context, entry anilist.MediaListEntry, season int, episodes []int, report *SyncReport) {
	countryOfOrigin := strings.ToUpper(strings.TrimSpace(entry.Media.CountryOfOrigin))
	romaji, english := entryTitles(entry)
	var insertedActivityID int64
	err := o.db.Write(ctx, func(ctx context.Context, tx *sql.Tx) error {
		res, err := tx.ExecContext(ctx, `
			INSERT INTO review_queue (anilist_id, media_type, title_romaji, title_english, reason, status, candidates_json, country_of_origin)
			SELECT ?, 'SERIES', ?, ?, 'MISSING_OVERRIDE_EPISODES', 'PENDING', '[]', ?
			WHERE NOT EXISTS (SELECT 1 FROM review_queue WHERE anilist_id = ? AND status = 'PENDING');
		`, entry.Media.ID, entry.Media.Title.Romaji, entry.Media.Title.English, countryOfOrigin, entry.Media.ID)
		if err != nil {
			return err
		}
		if rows, rErr := res.RowsAffected(); rErr == nil && rows > 0 {
			details := map[string]any{
				"queueReason": "MISSING_OVERRIDE_EPISODES",
			}
			if reviewID, idErr := res.LastInsertId(); idErr == nil && reviewID > 0 {
				details["reviewId"] = reviewID
			}
			if season >= 0 {
				details["season"] = season
			}
			if len(episodes) > 0 {
				details["episodes"] = episodes
			}
			trigger := storage.ActivityTriggerUser
			if report != nil {
				trigger = activityTriggerFor(report.Trigger)
			}
			actID, actErr := storage.InsertActivityTx(ctx, tx, storage.ActivityEntry{
				EventType:     storage.ActivityEventQueuedForReview,
				TriggerType:   trigger,
				AniListID:     intPtrIfPositive(entry.Media.ID),
				TitleRomaji:   romaji,
				TitleEnglish:  english,
				MediaType:     "SERIES",
				TargetService: storage.ActivityTargetSonarr,
				Reason:        "Queued for review (MISSING_OVERRIDE_EPISODES)",
				Details:       details,
			})
			if actErr != nil {
				return actErr
			}
			insertedActivityID = actID
		}
		_, err = tx.ExecContext(ctx, "UPDATE synced_media SET monitored_status = 'PENDING_REVIEW', updated_at = CURRENT_TIMESTAMP WHERE anilist_id = ?", entry.Media.ID)
		return err
	})
	if err != nil {
		recordError(report, fmt.Sprintf("%s: queue missing override episodes failed", entryDisplayTitle(entry, "")), err, "anilistId", entry.Media.ID)
		return
	}
	if insertedActivityID > 0 && report != nil && report.Trigger != "" {
		report.activityIDs = append(report.activityIDs, insertedActivityID)
	}
	report.QueuedReview++
}

func containsInt(slice []int, val int) bool {
	for _, v := range slice {
		if v == val {
			return true
		}
	}
	return false
}

func (o *Orchestrator) hasManagedTag(ctx context.Context, client *servarr.Client, mediaTags []int) (bool, error) {
	if o.cfg.TagName == "" {
		return false, nil
	}
	tags, err := o.getTags(ctx, client)
	if err != nil {
		return false, err
	}
	for _, tag := range tags {
		if tag.ID > 0 && strings.EqualFold(strings.TrimSpace(tag.Label), strings.TrimSpace(o.cfg.TagName)) {
			return containsInt(mediaTags, tag.ID), nil
		}
	}
	return false, nil
}

// cleanupOnly distinguishes historical cleanup inputs from explicitly configured imports.
func (o *Orchestrator) cleanupOnly(entry anilist.MediaListEntry) bool {
	if entry.Status != anilist.StatusCompleted && entry.Status != anilist.StatusDropped {
		return false
	}
	configured := o.cfg.AniListTvStatus
	if router.Route(router.MediaFormat(strings.ToUpper(strings.TrimSpace(entry.Media.Format)))) == router.RouteRadarr {
		configured = o.cfg.AniListMovieStatus
	}
	return !slices.Contains(anilist.ParseListStatuses(configured), entry.Status)
}

var subSeasonPattern = regexp.MustCompile(`(?i)\b(?:part|cour)\s+(\d+|one|two|three|four|five|six|seven|eight|nine|ten)\b`)

var subSeasonWordNumbers = map[string]int{
	"one":   1,
	"two":   2,
	"three": 3,
	"four":  4,
	"five":  5,
	"six":   6,
	"seven": 7,
	"eight": 8,
	"nine":  9,
	"ten":   10,
}

func extractSubSeasonNumber(titles ...string) int {
	for _, title := range titles {
		clean := strings.TrimSpace(title)
		if clean == "" {
			continue
		}
		matches := subSeasonPattern.FindStringSubmatch(clean)
		if len(matches) >= 2 {
			token := strings.ToLower(matches[1])
			if val, ok := subSeasonWordNumbers[token]; ok {
				return val
			}
			if val, err := strconv.Atoi(token); err == nil && val > 0 {
				return val
			}
		}
	}
	return 0
}

var explicitSeasonPattern = regexp.MustCompile(`(?i)\b(?:season\s+(\d+)|(\d+)(?:st|nd|rd|th)\s+season)\b`)

func hasExplicitSeason(titles ...string) bool {
	for _, t := range titles {
		if explicitSeasonPattern.MatchString(t) {
			return true
		}
	}
	return false
}

func (o *Orchestrator) hasSyncedMediaRows(ctx context.Context) (bool, error) {
	if o.db == nil {
		return false, nil
	}
	var exists int
	err := o.db.Read(ctx, func(ctx context.Context, q storage.Querier) error {
		return q.QueryRowContext(ctx, "SELECT EXISTS(SELECT 1 FROM synced_media LIMIT 1);").Scan(&exists)
	})
	if err != nil {
		return false, err
	}
	return exists == 1, nil
}

func filterWatchlistEntries(entries []anilist.MediaListEntry, statuses []anilist.MediaListStatus, includeUnreleased bool) []anilist.MediaListEntry {
	filtered := make([]anilist.MediaListEntry, 0, len(entries))
	for _, entry := range entries {
		if !includeUnreleased && entry.Media.Status == anilist.MediaStatusNotYetReleased {
			continue
		}
		status := entry.Status
		if status == "" {
			status = anilist.StatusCurrent
		}
		if len(statuses) > 0 && !slices.Contains(statuses, status) {
			continue
		}
		filtered = append(filtered, entry)
	}
	return filtered
}

func (o *Orchestrator) reconcileWatchlistStatusFromEntries(ctx context.Context, entries []anilist.MediaListEntry) error {
	if o.db == nil {
		return nil
	}

	userMap := make(map[int]anilist.MediaListStatus, len(entries))
	for _, it := range entries {
		if it.Media.ID == 0 {
			continue
		}
		userMap[it.Media.ID] = it.Status
	}

	return o.db.Write(ctx, func(ctx context.Context, tx *sql.Tx) error {
		rows, qErr := tx.QueryContext(ctx, "SELECT anilist_id, anilist_status FROM synced_media;")
		if qErr != nil {
			return qErr
		}
		defer func() {
			_ = rows.Close()
		}()

		type updateRow struct {
			anilistID int
			newStatus string
		}
		var updates []updateRow

		for rows.Next() {
			var id int
			var currentStatus string
			if scanErr := rows.Scan(&id, &currentStatus); scanErr != nil {
				return scanErr
			}

			if newSt, ok := userMap[id]; ok {
				newStStr := string(newSt)
				if newStStr != currentStatus {
					updates = append(updates, updateRow{anilistID: id, newStatus: newStStr})
				}
			} else {
				// Title removed entirely from user's AniList profile
				if currentStatus != "REMOVED" {
					updates = append(updates, updateRow{anilistID: id, newStatus: "REMOVED"})
				}
			}
		}
		if rowsErr := rows.Err(); rowsErr != nil {
			return rowsErr
		}

		for _, u := range updates {
			_, execErr := tx.ExecContext(ctx, `
				UPDATE synced_media
				SET anilist_status = ?, updated_at = CURRENT_TIMESTAMP
				WHERE anilist_id = ?;
			`, u.newStatus, u.anilistID)
			if execErr != nil {
				return execErr
			}
		}

		return nil
	})
}

func watchedEpisodeSlice(candidateEpisodes []servarr.Episode, progress int) []servarr.Episode {
	if progress <= 0 || len(candidateEpisodes) == 0 {
		return nil
	}
	if progress > len(candidateEpisodes) {
		progress = len(candidateEpisodes)
	}
	return candidateEpisodes[:progress]
}

type watchedCleanupScope struct {
	dryRun          bool
	series          *servarr.Series
	episodes        []servarr.Episode
	watchedEpisodes []servarr.Episode
	entry           anilist.MediaListEntry
	title           string
	targetSeason    int
	episodeOverride *EpisodeOverrideScope
	report          *SyncReport
}

func (o *Orchestrator) unmonitorWatchedEpisodes(ctx context.Context, s watchedCleanupScope) bool {
	var epIDsToUnmonitor []int
	for _, ep := range s.watchedEpisodes {
		if ep.Monitored {
			epIDsToUnmonitor = append(epIDsToUnmonitor, ep.ID)
		}
	}
	if len(epIDsToUnmonitor) == 0 {
		return true
	}
	romaji, english := entryTitles(s.entry)
	epNums := selectedEpisodeNumbers(s.episodes, epIDsToUnmonitor)
	if s.dryRun {
		if err := o.stageAction(ctx, ActionUnmonitorEpisode, "SERIES", s.title, "SONARR", UnmonitorEpisodePayload{
			StagedActivityMeta: StagedActivityMeta{
				TitleRomaji:   romaji,
				TitleEnglish:  english,
				AnilistStatus: string(s.entry.Status),
				Reason:        fmt.Sprintf("Unmonitored %d watched episode(s) in season %d", len(epIDsToUnmonitor), s.targetSeason),
			},
			SeriesID:        s.series.ID,
			EpisodeIDs:      epIDsToUnmonitor,
			EpisodeNumbers:  epNums,
			EpisodeSeason:   s.targetSeason,
			EpisodeOverride: s.episodeOverride,
			Title:           s.series.Title,
			AnilistID:       s.entry.Media.ID,
			TVDBID:          s.series.TVDBID,
			Progress:        s.entry.Progress,
		}); err != nil {
			recordError(s.report, fmt.Sprintf("%s: stage unmonitor watched episodes failed", s.title), err, "anilistId", s.entry.Media.ID, "tvdbId", s.series.TVDBID, "seriesId", s.series.ID)
			return false
		}
		return true
	}
	if monErr := o.sonarr.MonitorEpisodes(ctx, epIDsToUnmonitor, false); monErr != nil {
		recordError(s.report, fmt.Sprintf("%s: unmonitor watched episodes failed", s.title), monErr, "anilistId", s.entry.Media.ID, "tvdbId", s.series.TVDBID, "seriesId", s.series.ID)
		return false
	}
	o.cache.invalidateEpisodes(ctx, s.series.ID)
	s.report.UnmonitoredSonarr++
	o.recordActivity(ctx, s.report, storage.ActivityEntry{
		EventType:     storage.ActivityEventUnmonitored,
		AniListID:     intPtrIfPositive(s.entry.Media.ID),
		TitleRomaji:   romaji,
		TitleEnglish:  english,
		MediaType:     "SERIES",
		TargetService: storage.ActivityTargetSonarr,
		TVDBID:        intPtrIfPositive(s.series.TVDBID),
		ServarrID:     intPtrIfPositive(s.series.ID),
		Reason:        fmt.Sprintf("Unmonitored %d watched episode(s) in season %d", len(epIDsToUnmonitor), s.targetSeason),
		Details: map[string]any{
			"anilistStatus": string(s.entry.Status),
			"rule":          "UNMONITOR_WATCHED",
			"season":        s.targetSeason,
			"episodes":      epNums,
			"progress":      s.entry.Progress,
		},
	})
	for i := range s.episodes {
		if containsInt(epIDsToUnmonitor, s.episodes[i].ID) {
			s.episodes[i].Monitored = false
		}
	}
	return true
}

func (o *Orchestrator) deleteWatchedEpisodes(ctx context.Context, s watchedCleanupScope, requireUnmonitored bool) {
	var watchedEpisodeIDs []int
	for _, ep := range s.watchedEpisodes {
		watchedEpisodeIDs = append(watchedEpisodeIDs, ep.ID)
	}
	fileIDsToDelete := scopedEpisodeFileIDs(s.episodes, watchedEpisodeIDs)
	if len(fileIDsToDelete) == 0 {
		return
	}
	romaji, english := entryTitles(s.entry)
	if s.dryRun {
		if err := o.stageAction(ctx, ActionDeleteEpisodeFile, "SERIES", s.title, "SONARR", DeleteEpisodeFilePayload{
			StagedActivityMeta: StagedActivityMeta{
				TitleRomaji:   romaji,
				TitleEnglish:  english,
				AnilistStatus: string(s.entry.Status),
				Reason:        fmt.Sprintf("Deleted %d watched episode file(s) in season %d", len(fileIDsToDelete), s.targetSeason),
			},
			SeriesID:           s.series.ID,
			EpisodeFileIDs:     fileIDsToDelete,
			Title:              s.series.Title,
			EpisodeIDs:         watchedEpisodeIDs,
			EpisodeNumbers:     selectedEpisodeNumbers(s.episodes, watchedEpisodeIDs),
			EpisodeSeason:      s.targetSeason,
			EpisodeOverride:    s.episodeOverride,
			RequireUnmonitored: &requireUnmonitored,
			AnilistID:          s.entry.Media.ID,
			TVDBID:             s.series.TVDBID,
			Progress:           s.entry.Progress,
		}); err != nil {
			recordError(s.report, fmt.Sprintf("%s: stage delete watched episode files failed", s.title), err, "anilistId", s.entry.Media.ID, "tvdbId", s.series.TVDBID, "seriesId", s.series.ID)
		}
		return
	}
	if o.shouldDeferDeletion(s.entry, "Sonarr watched episode file", s.title) {
		return
	}
	o.deleteSonarrEpisodeFilesAndRecord(ctx, liveEpisodeDeleteSpec{
		entry:          s.entry,
		series:         s.series,
		episodes:       s.episodes,
		fileIDs:        fileIDsToDelete,
		season:         s.targetSeason,
		rule:           "DELETE_WATCHED",
		progress:       s.entry.Progress,
		errPrefix:      "delete watched episode file",
		reasonTemplate: fmt.Sprintf("Deleted %%d watched episode file(s) in season %d", s.targetSeason),
		report:         s.report,
	})
}

type liveEpisodeDeleteSpec struct {
	entry          anilist.MediaListEntry
	series         *servarr.Series
	episodes       []servarr.Episode
	fileIDs        []int
	season         int
	rule           string
	progress       int
	errPrefix      string
	reasonTemplate string
	report         *SyncReport
}

func (o *Orchestrator) deleteSonarrEpisodeFilesAndRecord(ctx context.Context, spec liveEpisodeDeleteSpec) {
	var deletedFileIDs []int
	title := entryDisplayTitle(spec.entry, "")
	for _, fid := range spec.fileIDs {
		if deleted, delErr := o.sonarr.DeleteEpisodeFile(ctx, fid); delErr != nil {
			recordError(spec.report, fmt.Sprintf("%s: %s failed", title, spec.errPrefix), delErr, "anilistId", spec.entry.Media.ID, "tvdbId", spec.series.TVDBID, "seriesId", spec.series.ID, "fileId", fid)
		} else if deleted {
			deletedFileIDs = append(deletedFileIDs, fid)
		}
	}
	if len(deletedFileIDs) == 0 {
		return
	}
	o.cache.invalidateEpisodes(ctx, spec.series.ID)
	romaji, english := entryTitles(spec.entry)
	details := map[string]any{
		"anilistStatus": string(spec.entry.Status),
		"rule":          spec.rule,
		"season":        spec.season,
		"filesDeleted":  len(deletedFileIDs),
	}
	if deletedEpNums := episodeNumbersForFileIDs(spec.episodes, deletedFileIDs); len(deletedEpNums) > 0 {
		details["episodes"] = deletedEpNums
	}
	if spec.progress > 0 {
		details["progress"] = spec.progress
	}
	o.recordActivity(ctx, spec.report, storage.ActivityEntry{
		EventType:     storage.ActivityEventDeleted,
		AniListID:     intPtrIfPositive(spec.entry.Media.ID),
		TitleRomaji:   romaji,
		TitleEnglish:  english,
		MediaType:     "SERIES",
		TargetService: storage.ActivityTargetSonarr,
		TVDBID:        intPtrIfPositive(spec.series.TVDBID),
		ServarrID:     intPtrIfPositive(spec.series.ID),
		Reason:        fmt.Sprintf(spec.reasonTemplate, len(deletedFileIDs)),
		Details:       details,
	})
}

func (o *Orchestrator) currentTime() time.Time {
	if o.now != nil {
		return o.now()
	}
	return time.Now()
}

func (o *Orchestrator) shouldDeferDeletion(entry anilist.MediaListEntry, target, title string) bool {
	if o.cfg.DeleteGraceMinutes <= 0 || entry.UpdatedAt <= 0 {
		return false
	}
	grace := time.Duration(o.cfg.DeleteGraceMinutes) * time.Minute
	elapsed := o.currentTime().Sub(time.Unix(entry.UpdatedAt, 0))
	if elapsed >= grace {
		return false
	}
	if elapsed < 0 {
		logging.Component("orchestrator").Debug("deferring deletion: updatedAt ahead of local clock",
			"target", target,
			"title", title,
			"anilistId", entry.Media.ID,
		)
	} else {
		logging.Component("orchestrator").Debug("deferring deletion during grace period",
			"target", target,
			"title", title,
			"anilistId", entry.Media.ID,
			"remaining", (grace - elapsed).Round(time.Second).String(),
		)
	}
	return true
}

func (o *Orchestrator) isCleanupStatus(status anilist.MediaListStatus, decision router.RouteDecision) bool {
	if status == anilist.StatusDropped {
		return o.cfg.UnmonitorDropped || o.cfg.DeleteDropped
	}
	if status == anilist.StatusCompleted {
		if o.cfg.UnmonitorCompleted || o.cfg.DeleteCompleted {
			return true
		}
		return decision == router.RouteSonarr && (o.cfg.UnmonitorWatched || o.cfg.DeleteWatched)
	}
	return false
}

func (o *Orchestrator) configuredStatuses(series, movies []anilist.MediaListStatus) []anilist.MediaListStatus {
	statuses := slices.Concat(series, movies)
	for _, status := range []anilist.MediaListStatus{anilist.StatusDropped, anilist.StatusCompleted} {
		if o.isCleanupStatus(status, router.RouteSonarr) || o.isCleanupStatus(status, router.RouteRadarr) {
			statuses = append(statuses, status)
		}
	}
	slices.Sort(statuses)
	return slices.Compact(statuses)
}

func (o *Orchestrator) recordHistory(ctx context.Context, report *SyncReport, start time.Time) {
	duration := time.Since(start)
	report.DurationMs = duration.Milliseconds()
	report.StartTime = start

	var errsJSON *string
	if len(report.Errors) > 0 {
		if b, err := json.Marshal(report.Errors); err == nil {
			str := string(b)
			errsJSON = &str
		}
	}

	histStart := time.Now()
	var committedID int64
	writeErr := o.db.Write(ctx, func(ctx context.Context, tx *sql.Tx) error {
		res, err := tx.ExecContext(ctx, `
			INSERT INTO sync_history (
				run_timestamp, duration_ms, status, items_scanned, added_radarr,
				monitored_sonarr, unmonitored_sonarr, unmonitored_radarr,
				queued_review, errors_json, trigger_type
			)
			VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?);
		`, start.UTC(), report.DurationMs, string(report.Status), report.ItemsScanned,
			report.AddedRadarr, report.MonitoredSonarr, report.UnmonitoredSonarr,
			report.UnmonitoredRadarr, report.QueuedReview, errsJSON, string(report.Trigger))
		if err != nil {
			return err
		}
		id, idErr := res.LastInsertId()
		if idErr != nil {
			return idErr
		}
		if attachErr := storage.AttachActivitySyncRunTx(ctx, tx, id, report.activityIDs); attachErr != nil {
			return attachErr
		}
		committedID = id
		return nil
	})
	histDur := time.Since(histStart)
	op := diagnostics.OperationFromContext(ctx)
	if writeErr != nil {
		logging.Component("orchestrator").Warn("failed to persist sync history",
			"operationId", op.ID(),
			"err", logging.RedactError(writeErr, false),
		)
		op.RecordHistoryPersistence(diagnostics.HistoryPersistenceFailed, 0, histDur)
		op.RecordFailure("persist_history", "storage", "storage.insert_sync_history", diagnostics.ReasonHistoryWriteFailed, 0)
		return
	}
	report.RunID = committedID
	op.RecordHistoryPersistence(diagnostics.HistoryPersistenceCommitted, committedID, histDur)
}

func (o *Orchestrator) upsertSyncedMedia(
	ctx context.Context,
	entry anilist.MediaListEntry,
	mediaType string,
	targetService string,
	tvdbID *int,
	tmdbID *int,
	arrTitle string,
	monitoredStatus string,
	seasons string,
	pendingSonarrFollowup bool,
) error {
	if o.db == nil {
		return nil
	}
	err := o.db.Write(ctx, func(ctx context.Context, tx *sql.Tx) error {
		poster := entry.Media.CoverImageURL()
		var eng *string
		if entry.Media.Title.English != "" {
			eng = &entry.Media.Title.English
		}
		romaji := entry.Media.Title.Romaji
		if romaji == "" {
			romaji = entry.Media.Title.UserPreferred
		}
		if romaji == "" {
			romaji = entry.Media.Title.English
		}
		var year *int
		if entry.Media.StartDate.Year != nil {
			year = entry.Media.StartDate.Year
		}
		var arrTitleVal *string
		if arrTitle != "" {
			arrTitleVal = &arrTitle
		}
		var seasonsVal *string
		if seasons != "" {
			seasonsVal = &seasons
		}
		countryOfOrigin := strings.ToUpper(strings.TrimSpace(entry.Media.CountryOfOrigin))
		_, err := tx.ExecContext(ctx, `
			INSERT INTO synced_media (
				anilist_id, media_type, format, title_romaji, title_english,
				release_year, poster_url, anilist_status, target_service,
				tvdb_id, tmdb_id, arr_title, monitored_status, seasons, sonarr_followup_pending,
				country_of_origin, last_synced_at, updated_at
			) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, CURRENT_TIMESTAMP, CURRENT_TIMESTAMP)
			ON CONFLICT(anilist_id) DO UPDATE SET
				media_type = excluded.media_type,
				format = excluded.format,
				title_romaji = excluded.title_romaji,
				title_english = excluded.title_english,
				release_year = excluded.release_year,
				poster_url = excluded.poster_url,
				anilist_status = excluded.anilist_status,
				target_service = CASE WHEN excluded.monitored_status = 'IGNORED' THEN synced_media.target_service ELSE excluded.target_service END,
				tvdb_id = CASE WHEN excluded.monitored_status = 'IGNORED' THEN synced_media.tvdb_id ELSE excluded.tvdb_id END,
				tmdb_id = CASE WHEN excluded.monitored_status = 'IGNORED' THEN synced_media.tmdb_id ELSE excluded.tmdb_id END,
				arr_title = CASE WHEN excluded.monitored_status = 'IGNORED' THEN synced_media.arr_title ELSE excluded.arr_title END,
				monitored_status = excluded.monitored_status,
				seasons = CASE WHEN excluded.monitored_status = 'IGNORED' THEN synced_media.seasons ELSE excluded.seasons END,
				sonarr_followup_pending = excluded.sonarr_followup_pending,
				country_of_origin = COALESCE(NULLIF(excluded.country_of_origin, ''), synced_media.country_of_origin),
				last_synced_at = CURRENT_TIMESTAMP,
				updated_at = CURRENT_TIMESTAMP;
		`, entry.Media.ID, mediaType, entry.Media.Format, romaji, eng,
			year, poster, string(entry.Status), targetService,
			tvdbID, tmdbID, arrTitleVal, monitoredStatus, seasonsVal, pendingSonarrFollowup, countryOfOrigin,
		)
		return err
	})
	if err == nil {
		diagnostics.OperationFromContext(ctx).RecordSyncedMediaUpsert()
	}
	return err
}

// PurgeExpiredStagedActions removes pending staged actions older than maxAge.
func (o *Orchestrator) PurgeExpiredStagedActions(ctx context.Context, maxAge time.Duration) (int64, error) {
	if maxAge <= 0 {
		maxAge = 7 * 24 * time.Hour
	}
	cutoff := time.Now().Add(-maxAge).UTC().Format("2006-01-02 15:04:05")

	var rowsAffected int64
	err := o.db.Write(ctx, func(ctx context.Context, tx *sql.Tx) error {
		res, execErr := tx.ExecContext(ctx, `
			DELETE FROM staged_sync_actions
			WHERE status = 'PENDING' AND created_at < ?;
		`, cutoff)
		if execErr != nil {
			return execErr
		}
		var affErr error
		rowsAffected, affErr = res.RowsAffected()
		return affErr
	})
	if err != nil {
		return 0, fmt.Errorf("purge expired staged actions: %w", err)
	}
	return rowsAffected, nil
}

// SyncRecord represents an entry in the sync_history table.
type SyncRecord struct {
	ID                int64       `json:"id"`
	RunTimestamp      time.Time   `json:"runTimestamp"`
	DurationMs        int64       `json:"durationMs"`
	Status            SyncStatus  `json:"status"`
	ItemsScanned      int         `json:"itemsScanned"`
	AddedRadarr       int         `json:"addedRadarr"`
	MonitoredSonarr   int         `json:"monitoredSonarr"`
	UnmonitoredSonarr int         `json:"unmonitoredSonarr"`
	UnmonitoredRadarr int         `json:"unmonitoredRadarr"`
	QueuedReview      int         `json:"queuedReview"`
	Errors            []string    `json:"errors"`
	Trigger           TriggerType `json:"triggerType"`
}

// GetSyncHistory retrieves historical synchronization runs up to limit.
func (o *Orchestrator) GetSyncHistory(ctx context.Context, limit int) ([]SyncRecord, error) {
	if limit <= 0 {
		limit = 50
	}

	var records []SyncRecord
	err := o.db.Read(ctx, func(ctx context.Context, q storage.Querier) error {
		rows, err := q.QueryContext(ctx, `
			SELECT id, run_timestamp, duration_ms, status, items_scanned, added_radarr,
				   monitored_sonarr, unmonitored_sonarr, unmonitored_radarr,
				   queued_review, errors_json, trigger_type
			FROM sync_history
			ORDER BY id DESC
			LIMIT ?;
		`, limit)
		if err != nil {
			return err
		}
		defer func() { _ = rows.Close() }()

		for rows.Next() {
			var r SyncRecord
			var errsJSON sql.NullString
			if scanErr := rows.Scan(
				&r.ID, &r.RunTimestamp, &r.DurationMs, &r.Status,
				&r.ItemsScanned, &r.AddedRadarr, &r.MonitoredSonarr,
				&r.UnmonitoredSonarr, &r.UnmonitoredRadarr, &r.QueuedReview,
				&errsJSON, &r.Trigger,
			); scanErr != nil {
				return scanErr
			}
			if errsJSON.Valid && errsJSON.String != "" {
				_ = json.Unmarshal([]byte(errsJSON.String), &r.Errors)
			}
			records = append(records, r)
		}
		return rows.Err()
	})
	if err != nil {
		return nil, fmt.Errorf("get sync history: %w", err)
	}
	return records, nil
}
