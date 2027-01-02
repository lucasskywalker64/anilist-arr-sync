package orchestrator

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/lucasskywalker64/anilist-arr-sync/internal/anilist"
	"github.com/lucasskywalker64/anilist-arr-sync/internal/diagnostics"
	"github.com/lucasskywalker64/anilist-arr-sync/internal/logging"
	"github.com/lucasskywalker64/anilist-arr-sync/internal/resolver"
	"github.com/lucasskywalker64/anilist-arr-sync/internal/servarr"
	"github.com/lucasskywalker64/anilist-arr-sync/internal/storage"
)

// StagedActionType represents a planned Servarr operation.
type StagedActionType string

// Supported types of staged operations.
const (
	// ActionAddMovie represents a planned addition of a movie to Radarr.
	ActionAddMovie StagedActionType = "ADD_MOVIE"
	// ActionAddSeries represents a planned addition of a series to Sonarr.
	ActionAddSeries StagedActionType = "ADD_SERIES"
	// ActionMonitorSeason represents a planned monitoring toggle for a Sonarr season or episode slice.
	ActionMonitorSeason StagedActionType = "MONITOR_SEASON"
	// ActionUnmonitorSeason represents a planned unmonitoring toggle for a Sonarr season or episode slice.
	ActionUnmonitorSeason StagedActionType = "UNMONITOR_SEASON"
	// ActionUnmonitorMovie represents a planned unmonitoring toggle for a Radarr movie.
	ActionUnmonitorMovie StagedActionType = "UNMONITOR_MOVIE"
	// ActionDeleteFile represents a planned deletion of a movie file in Radarr or episode file(s) in Sonarr.
	ActionDeleteFile StagedActionType = "DELETE_FILE"
	// ActionUnmonitorEpisode represents a planned unmonitoring toggle for specific episodes in Sonarr.
	ActionUnmonitorEpisode StagedActionType = "UNMONITOR_EPISODE"
	// ActionDeleteEpisodeFile represents a planned deletion of episode file(s) for watched episodes in Sonarr.
	ActionDeleteEpisodeFile StagedActionType = "DELETE_EPISODE_FILE"
)

func (t StagedActionType) usesLocalIDs() bool {
	switch t {
	case ActionMonitorSeason, ActionUnmonitorSeason, ActionUnmonitorMovie, ActionDeleteFile, ActionUnmonitorEpisode, ActionDeleteEpisodeFile:
		return true
	default:
		return false
	}
}

// ErrStagedEndpointChanged indicates that an action's original endpoint cannot be verified.
var ErrStagedEndpointChanged = errors.New("staged action endpoint changed or is unknown. Reject it and run a new dry run")

// ErrDuplicateStagedAction indicates that a batch repeats an action ID.
var ErrDuplicateStagedAction = errors.New("duplicate staged action ID")

// StagedActionStatus represents the execution lifecycle of a staged action.
type StagedActionStatus string

// Supported lifecycle states for staged operations.
const (
	// StagedStatusPending indicates the action is awaiting user confirmation.
	StagedStatusPending StagedActionStatus = "PENDING"
	// StagedStatusApplied indicates the action has been successfully applied to the downstream service.
	StagedStatusApplied StagedActionStatus = "APPLIED"
	// StagedStatusRejected indicates the action was discarded without downstream execution.
	StagedStatusRejected StagedActionStatus = "REJECTED"
)

// StagedAction represents a row in the staged_sync_actions table.
type StagedAction struct {
	ID            int                `json:"id"`
	RunID         sql.NullInt64      `json:"runId"`
	ActionType    StagedActionType   `json:"actionType"`
	MediaType     string             `json:"mediaType"`
	Title         string             `json:"title"`
	TargetService string             `json:"targetService"`
	PayloadJSON   string             `json:"payloadJson"`
	Status        StagedActionStatus `json:"status"`
	ExecutedAt    *time.Time         `json:"executedAt,omitempty"`
	CreatedAt     time.Time          `json:"createdAt"`
}

// StagedActivityMeta preserves display titles, AniList status, and reason across dry-run staging.
type StagedActivityMeta struct {
	TitleRomaji   string `json:"titleRomaji,omitempty"`
	TitleEnglish  string `json:"titleEnglish,omitempty"`
	AnilistStatus string `json:"anilistStatus,omitempty"`
	Reason        string `json:"reason,omitempty"`
}

// AddMoviePayload wraps AddMovieRequest with item identity and context for Activity History.
type AddMoviePayload struct {
	servarr.AddMovieRequest
	StagedActivityMeta
	AnilistID      int    `json:"anilistId,omitempty"`
	ResolutionTier string `json:"resolutionTier,omitempty"`
}

// AddSeriesPayload retains watched progress when searching must follow pruning.
type AddSeriesPayload struct {
	servarr.AddSeriesRequest
	StagedActivityMeta
	WatchedEntry   *anilist.MediaListEntry `json:"watchedEntry,omitempty"`
	TargetSeason   int                     `json:"targetSeason,omitempty"`
	AnilistID      int                     `json:"anilistId,omitempty"`
	ResolutionTier string                  `json:"resolutionTier,omitempty"`
}

// MonitorSeasonPayload stores parameters for monitoring or unmonitoring a season or episode slice.
type MonitorSeasonPayload struct {
	StagedActivityMeta
	EpisodeOverride *EpisodeOverrideScope `json:"specialsOverride,omitempty"`
	EpisodeNumbers  []int                 `json:"episodeNumbers,omitempty"`
	SeriesID        int                   `json:"seriesId"`
	TVDBID          int                   `json:"tvdbId"`
	SeasonNumber    int                   `json:"seasonNumber"`
	EpisodeIDs      []int                 `json:"episodeIds,omitempty"`
	AnilistID       int                   `json:"anilistId,omitempty"`
	Rule            string                `json:"rule,omitempty"`
	SplitCour       bool                  `json:"splitCour,omitempty"`
}

// UnmonitorMoviePayload stores parameters for unmonitoring a movie in Radarr.
type UnmonitorMoviePayload struct {
	StagedActivityMeta
	MovieID   int    `json:"movieId"`
	TMDBID    int    `json:"tmdbId"`
	Title     string `json:"title"`
	AnilistID int    `json:"anilistId,omitempty"`
	Rule      string `json:"rule,omitempty"`
}

// DeleteFilePayload stores parameters for deleting files in Sonarr or Radarr.
type DeleteFilePayload struct {
	StagedActivityMeta
	EpisodeSeason      int                   `json:"episodeSeason,omitempty"`
	EpisodeOverride    *EpisodeOverrideScope `json:"specialsOverride,omitempty"`
	EpisodeNumbers     []int                 `json:"episodeNumbers,omitempty"`
	MovieID            int                   `json:"movieId,omitempty"`
	MovieFileID        int                   `json:"movieFileId,omitempty"`
	SeriesID           int                   `json:"seriesId,omitempty"`
	EpisodeFileIDs     []int                 `json:"episodeFileIds,omitempty"`
	Title              string                `json:"title,omitempty"`
	EpisodeIDs         []int                 `json:"episodeIds,omitempty"`
	RequireUnmonitored *bool                 `json:"requireUnmonitored,omitempty"`
	AnilistID          int                   `json:"anilistId,omitempty"`
	TVDBID             int                   `json:"tvdbId,omitempty"`
	TMDBID             int                   `json:"tmdbId,omitempty"`
	Rule               string                `json:"rule,omitempty"`
}

// UnmonitorEpisodePayload stores parameters for unmonitoring episodes in Sonarr.
type UnmonitorEpisodePayload struct {
	StagedActivityMeta
	EpisodeSeason   int                   `json:"episodeSeason,omitempty"`
	EpisodeOverride *EpisodeOverrideScope `json:"specialsOverride,omitempty"`
	EpisodeNumbers  []int                 `json:"episodeNumbers,omitempty"`
	SeriesID        int                   `json:"seriesId"`
	EpisodeIDs      []int                 `json:"episodeIds"`
	Title           string                `json:"title,omitempty"`
	AnilistID       int                   `json:"anilistId,omitempty"`
	TVDBID          int                   `json:"tvdbId,omitempty"`
	Progress        int                   `json:"progress,omitempty"`
}

// DeleteEpisodeFilePayload stores parameters for deleting episode files in Sonarr.
type DeleteEpisodeFilePayload struct {
	StagedActivityMeta
	EpisodeSeason      int                   `json:"episodeSeason,omitempty"`
	EpisodeOverride    *EpisodeOverrideScope `json:"specialsOverride,omitempty"`
	EpisodeNumbers     []int                 `json:"episodeNumbers,omitempty"`
	SeriesID           int                   `json:"seriesId"`
	EpisodeFileIDs     []int                 `json:"episodeFileIds"`
	Title              string                `json:"title,omitempty"`
	EpisodeIDs         []int                 `json:"episodeIds,omitempty"`
	RequireUnmonitored *bool                 `json:"requireUnmonitored,omitempty"`
	AnilistID          int                   `json:"anilistId,omitempty"`
	TVDBID             int                   `json:"tvdbId,omitempty"`
	Progress           int                   `json:"progress,omitempty"`
}

// EpisodeOverrideScope pins the complete mapping for validation before staged execution.
type EpisodeOverrideScope struct {
	SeasonNumber   int   `json:"seasonNumber,omitempty"`
	AniListID      int   `json:"anilistId"`
	EpisodeNumbers []int `json:"episodeNumbers"`
	EpisodeIDs     []int `json:"episodeIds"`
}

func (o *Orchestrator) servarrEndpoint(service string) string {
	switch service {
	case "SONARR":
		if o.sonarr != nil {
			return o.sonarr.BaseURL()
		}
	case "RADARR":
		if o.radarr != nil {
			return o.radarr.BaseURL()
		}
	}
	return ""
}

func stagedEndpointKey(endpoint string) string {
	parsed, err := url.Parse(endpoint)
	if err != nil {
		return endpoint
	}
	// An IPv6 zone names an interface, so preserve its case.
	host, zone, hasZone := strings.Cut(parsed.Host, "%")
	parsed.Host = strings.ToLower(host)
	if hasZone {
		parsed.Host += "%" + zone
	}
	return parsed.String()
}

// stageAction persists a planned Servarr action and skips identical pending actions at the same endpoint.
func (o *Orchestrator) stageAction(
	ctx context.Context,
	actionType StagedActionType,
	mediaType string,
	title string,
	targetService string,
	payload any,
) error {
	payloadBytes, err := json.Marshal(payload)
	if err != nil {
		return fmt.Errorf("marshal staged action payload: %w", err)
	}
	var endpoint string
	if actionType.usesLocalIDs() {
		endpoint = stagedEndpointKey(o.servarrEndpoint(targetService))
	}

	deduplicated := false
	err = o.db.Write(ctx, func(ctx context.Context, tx *sql.Tx) error {
		rows, err := tx.QueryContext(ctx, `
			SELECT target_endpoint, payload_json FROM staged_sync_actions
			WHERE action_type = ? AND target_service = ? AND status = 'PENDING';
		`, string(actionType), targetService)
		if err != nil {
			return err
		}
		defer func() { _ = rows.Close() }()
		for rows.Next() {
			var storedEndpoint, storedPayload string
			if err := rows.Scan(&storedEndpoint, &storedPayload); err != nil {
				return err
			}
			if stagedEndpointKey(storedEndpoint) == endpoint && stagedMutationEqual(actionType, storedPayload, string(payloadBytes)) {
				deduplicated = true
				return nil
			}
		}
		if err := rows.Err(); err != nil {
			return err
		}

		_, execErr := tx.ExecContext(ctx, `
			INSERT INTO staged_sync_actions (
				action_type, media_type, title, target_service, target_endpoint, payload_json, status
			)
			VALUES (?, ?, ?, ?, ?, ?, 'PENDING');
		`, string(actionType), mediaType, title, targetService, endpoint, string(payloadBytes))
		return execErr
	})
	if err == nil {
		o.itemStaged = true
		if deduplicated {
			diagnostics.OperationFromContext(ctx).RecordDecision(diagnostics.ReasonStagedDeduplicated)
		} else {
			diagnostics.OperationFromContext(ctx).RecordDecision(diagnostics.ReasonStagedInserted)
		}
	}
	return err
}

var stagedAuditOnlyKeys = []string{
	"anilistId",
	"titleRomaji",
	"titleEnglish",
	"anilistStatus",
	"reason",
	"resolutionTier",
	"rule",
	"progress",
	"splitCour",
}

func stagedMutationEqual(actionType StagedActionType, a, b string) bool {
	if a == b {
		return true
	}
	var mapA, mapB map[string]any
	if err := json.Unmarshal([]byte(a), &mapA); err != nil {
		return false
	}
	if err := json.Unmarshal([]byte(b), &mapB); err != nil {
		return false
	}
	stripAuditKeys := func(m map[string]any) {
		for _, k := range stagedAuditOnlyKeys {
			delete(m, k)
		}
		switch actionType {
		case ActionDeleteFile, ActionUnmonitorEpisode, ActionDeleteEpisodeFile:
			delete(m, "tvdbId")
			delete(m, "tmdbId")
		}
	}
	stripAuditKeys(mapA)
	stripAuditKeys(mapB)
	return reflect.DeepEqual(mapA, mapB)
}

// GetStagedActions retrieves staged actions matching the given status.
func (o *Orchestrator) GetStagedActions(ctx context.Context, status StagedActionStatus) ([]StagedAction, error) {
	var actions []StagedAction
	err := o.db.Read(ctx, func(ctx context.Context, q storage.Querier) error {
		rows, err := q.QueryContext(ctx, `
			SELECT id, run_id, action_type, media_type, title, target_service, payload_json, status, executed_at, created_at
			FROM staged_sync_actions
			WHERE status = ?
			ORDER BY id ASC;
		`, string(status))
		if err != nil {
			return err
		}
		defer func() { _ = rows.Close() }()

		for rows.Next() {
			var a StagedAction
			var executedAt sql.NullTime
			if scanErr := rows.Scan(
				&a.ID, &a.RunID, &a.ActionType, &a.MediaType, &a.Title,
				&a.TargetService, &a.PayloadJSON, &a.Status, &executedAt, &a.CreatedAt,
			); scanErr != nil {
				return scanErr
			}
			if executedAt.Valid {
				t := executedAt.Time
				a.ExecutedAt = &t
			}
			actions = append(actions, a)
		}
		return rows.Err()
	})
	if err != nil {
		return nil, fmt.Errorf("get staged actions: %w", err)
	}
	return actions, nil
}

// ApplyStagedAction executes a single pending staged action against Sonarr or Radarr.
func (o *Orchestrator) ApplyStagedAction(ctx context.Context, id int) error {
	_, err := o.ApplyStagedActions(ctx, []int{id})
	return err
}

// ApplyStagedActions executes a batch in order, returning any IDs applied before an error.
func (o *Orchestrator) ApplyStagedActions(ctx context.Context, ids []int) ([]int, error) {
	applied := make([]int, 0, len(ids))
	if len(ids) == 0 {
		return applied, nil
	}
	seen := make(map[int]struct{}, len(ids))
	for _, id := range ids {
		if _, exists := seen[id]; exists {
			return applied, fmt.Errorf("%w %d", ErrDuplicateStagedAction, id)
		}
		seen[id] = struct{}{}
	}
	if !o.tryAcquireWork(workStaged) {
		return applied, ErrSyncInProgress
	}
	defer o.releaseWork()
	run := o.snapshot()
	for _, id := range ids {
		if err := run.applyStagedAction(ctx, id); err != nil {
			return applied, fmt.Errorf("apply staged action %d: %w", id, err)
		}
		applied = append(applied, id)
	}
	return applied, nil
}

func (o *Orchestrator) applyStagedAction(ctx context.Context, id int) error {
	var action StagedAction
	var endpoint string
	err := o.db.Read(ctx, func(ctx context.Context, q storage.Querier) error {
		row := q.QueryRowContext(ctx, `
			SELECT id, run_id, action_type, media_type, title, target_service, payload_json, status, target_endpoint, created_at
			FROM staged_sync_actions
			WHERE id = ? AND status = 'PENDING';
		`, id)
		return row.Scan(
			&action.ID, &action.RunID, &action.ActionType, &action.MediaType, &action.Title,
			&action.TargetService, &action.PayloadJSON, &action.Status, &endpoint, &action.CreatedAt,
		)
	})
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return fmt.Errorf("staged action %d not found or not pending", id)
		}
		return fmt.Errorf("query staged action %d: %w", id, err)
	}
	if action.ActionType.usesLocalIDs() && (endpoint == "" || stagedEndpointKey(endpoint) != stagedEndpointKey(o.servarrEndpoint(action.TargetService))) {
		return ErrStagedEndpointChanged
	}
	if action.TargetService == "SONARR" {
		var payload struct {
			TVDBID          int                   `json:"tvdbId"`
			SeriesID        int                   `json:"seriesId"`
			EpisodeOverride *EpisodeOverrideScope `json:"specialsOverride"`
		}
		if err := json.Unmarshal([]byte(action.PayloadJSON), &payload); err != nil {
			return fmt.Errorf("unmarshal Sonarr scope: %w", err)
		}
		if blocked, err := o.reviewBlocksSeries(ctx, payload.SeriesID, payload.TVDBID); err != nil {
			return err
		} else if blocked {
			return errors.New("series is being prepared in review")
		}
		if scope := payload.EpisodeOverride; scope != nil {
			if o.sonarr == nil {
				return errors.New("sonarr client is nil")
			}
			episodes, err := o.sonarr.GetEpisodes(ctx, payload.SeriesID)
			if err != nil {
				return err
			}
			ids, resolved := resolveOverrideEpisodes(episodes, scope.SeasonNumber, scope.EpisodeNumbers)
			if !resolved || len(ids) == 0 || !slices.Equal(ids, scope.EpisodeIDs) {
				report := &SyncReport{}
				o.reviewMissingEpisodes(ctx, anilist.MediaListEntry{Media: anilist.Media{ID: scope.AniListID, Title: anilist.MediaTitle{Romaji: action.Title}}}, scope.SeasonNumber, scope.EpisodeNumbers, report)
				if len(report.Errors) > 0 {
					return errors.New(strings.Join(report.Errors, "; "))
				}
				return errors.New("episode override scope changed or is missing. Resolve the entry in review and run a new sync")
			}
		}
	}

	var syncUpdateFn func(ctx context.Context, tx *sql.Tx) error
	var activityEntry *storage.ActivityEntry

	switch action.ActionType {
	case ActionAddMovie:
		var payload AddMoviePayload
		if unmarshalErr := json.Unmarshal([]byte(action.PayloadJSON), &payload); unmarshalErr != nil {
			return fmt.Errorf("unmarshal add movie payload: %w", unmarshalErr)
		}
		req := payload.AddMovieRequest
		if o.radarr == nil {
			return errors.New("radarr client is nil")
		}
		if len(req.Tags) == 0 && o.cfg.TagName != "" {
			if tagID, tagErr := o.radarr.EnsureTag(ctx, o.cfg.TagName); tagErr == nil {
				req.Tags = []int{tagID}
			}
		}
		addedMovie, addErr := o.radarr.AddMovie(ctx, req)
		if addErr != nil {
			return fmt.Errorf("execute add movie: %w", addErr)
		}
		var servarrID *int
		if addedMovie != nil {
			servarrID = intPtrIfPositive(addedMovie.ID)
		}
		searchRequested := req.AddOptions != nil && req.AddOptions.SearchForMovie
		details := map[string]any{
			"qualityProfileId": req.QualityProfileID,
			"rootFolderPath":   req.RootFolderPath,
			"monitored":        req.Monitored,
			"searchRequested":  searchRequested,
			"stagedActionId":   action.ID,
			"stagedActionType": string(action.ActionType),
		}
		if payload.AnilistStatus != "" {
			details["anilistStatus"] = payload.AnilistStatus
		}
		if payload.ResolutionTier != "" {
			details["resolutionTier"] = payload.ResolutionTier
		}
		reason := "Added movie to Radarr (staged action)"
		if payload.AnilistStatus != "" {
			reason = fmt.Sprintf("Added movie to Radarr (%s, staged action)", payload.AnilistStatus)
		}
		activityEntry = &storage.ActivityEntry{
			EventType:     storage.ActivityEventAdded,
			TriggerType:   storage.ActivityTriggerUser,
			MediaType:     "MOVIE",
			TargetService: storage.ActivityTargetRadarr,
			TMDBID:        intPtrIfPositive(req.TMDBID),
			ServarrID:     servarrID,
			Reason:        reason,
			Details:       details,
		}
		monitoredStatus := "UNMONITORED"
		if req.Monitored {
			monitoredStatus = "MONITORED"
		}
		syncUpdateFn = func(ctx context.Context, tx *sql.Tx) error {
			_, err := tx.ExecContext(ctx, `
				UPDATE synced_media
				SET monitored_status = ?, updated_at = CURRENT_TIMESTAMP
				WHERE tmdb_id = ? AND monitored_status != 'IGNORED';
			`, monitoredStatus, req.TMDBID)
			return err
		}

	case ActionAddSeries:
		var payload AddSeriesPayload
		if unmarshalErr := json.Unmarshal([]byte(action.PayloadJSON), &payload); unmarshalErr != nil {
			return fmt.Errorf("unmarshal add series payload: %w", unmarshalErr)
		}
		req := payload.AddSeriesRequest
		if o.sonarr == nil {
			return errors.New("sonarr client is nil")
		}
		if len(req.Tags) == 0 && o.cfg.TagName != "" {
			if tagID, tagErr := o.sonarr.EnsureTag(ctx, o.cfg.TagName); tagErr == nil {
				req.Tags = []int{tagID}
			}
		}
		var existing *servarr.Series
		if payload.WatchedEntry != nil {
			var lookupErr error
			existing, lookupErr = o.sonarr.LookupSeriesByTVDBID(ctx, req.TVDBID)
			if lookupErr != nil && !errors.Is(lookupErr, servarr.ErrNotFound) {
				return fmt.Errorf("lookup staged series: %w", lookupErr)
			}
		}
		var addedSeries *servarr.Series
		didAddSeries := false
		if existing == nil || existing.ID == 0 {
			var addErr error
			addedSeries, addErr = o.sonarr.AddSeries(ctx, req)
			if addErr != nil {
				return fmt.Errorf("execute add series: %w", addErr)
			}
			didAddSeries = true
		}
		var targetSeasonStr string
		targetSeasonNum := payload.TargetSeason
		for _, s := range req.Seasons {
			if s.Monitored {
				targetSeasonStr = strconv.Itoa(s.SeasonNumber)
				if targetSeasonNum == 0 {
					targetSeasonNum = s.SeasonNumber
				}
				break
			}
		}
		var addedEntry *storage.ActivityEntry
		if didAddSeries {
			var servarrID *int
			if addedSeries != nil {
				servarrID = intPtrIfPositive(addedSeries.ID)
			}
			searchRequested := req.AddOptions != nil && req.AddOptions.SearchForMissingEpisodes
			details := map[string]any{
				"qualityProfileId": req.QualityProfileID,
				"rootFolderPath":   req.RootFolderPath,
				"monitored":        req.Monitored,
				"searchRequested":  searchRequested,
				"seriesType":       req.SeriesType,
				"season":           targetSeasonNum,
				"stagedActionId":   action.ID,
				"stagedActionType": string(action.ActionType),
			}
			if payload.AnilistStatus != "" {
				details["anilistStatus"] = payload.AnilistStatus
			}
			if payload.ResolutionTier != "" {
				details["resolutionTier"] = payload.ResolutionTier
			}
			reason := payload.Reason
			if reason == "" {
				reason = "Added series to Sonarr (staged action)"
				if payload.AnilistStatus != "" {
					reason = fmt.Sprintf("Added series to Sonarr (%s, staged action)", payload.AnilistStatus)
				}
			}
			addedEntry = &storage.ActivityEntry{
				EventType:     storage.ActivityEventAdded,
				TriggerType:   storage.ActivityTriggerUser,
				MediaType:     "SERIES",
				TargetService: storage.ActivityTargetSonarr,
				TVDBID:        intPtrIfPositive(req.TVDBID),
				ServarrID:     servarrID,
				Reason:        reason,
				Details:       details,
			}
		}
		if payload.WatchedEntry != nil {
			// Record ADDED immediately before watched-episode pruning so the event
			// preserves chronological order and is not lost if Sonarr refresh defers retry.
			if addedEntry != nil {
				o.recordStagedActivityImmediate(ctx, action, addedEntry)
			}
			report := &SyncReport{
				stagedActionID:   action.ID,
				stagedActionType: action.ActionType,
			}
			outcome := o.dispatchSonarrWithDryRun(ctx, *payload.WatchedEntry, &resolver.Result{TargetID: req.TVDBID, TVDBSeason: payload.TargetSeason}, report, false, true)
			if len(report.Errors) > 0 {
				return fmt.Errorf("prune staged series before search: %s", strings.Join(report.Errors, "; "))
			}
			if outcome.pendingSonarrFollowup {
				return errors.New("waiting for Sonarr episode refresh; retry this staged action")
			}
		} else {
			activityEntry = addedEntry
		}
		syncUpdateFn = func(ctx context.Context, tx *sql.Tx) error {
			if targetSeasonStr != "" {
				_, err := tx.ExecContext(ctx, `
					UPDATE synced_media
					SET monitored_status = 'MONITORED', updated_at = CURRENT_TIMESTAMP
					WHERE tvdb_id = ?
					  AND monitored_status != 'IGNORED'
					  AND (seasons IS NULL OR seasons = '' OR seasons = ? OR (',' || REPLACE(seasons, ' ', '') || ',') LIKE ('%,' || ? || ',%'));
				`, req.TVDBID, targetSeasonStr, targetSeasonStr)
				return err
			}
			monitoredStatus := "UNMONITORED"
			if req.Monitored {
				monitoredStatus = "MONITORED"
			}
			_, err := tx.ExecContext(ctx, `
				UPDATE synced_media
				SET monitored_status = ?, updated_at = CURRENT_TIMESTAMP
				WHERE tvdb_id = ? AND monitored_status != 'IGNORED';
			`, monitoredStatus, req.TVDBID)
			return err
		}

	case ActionMonitorSeason:
		var payload MonitorSeasonPayload
		if unmarshalErr := json.Unmarshal([]byte(action.PayloadJSON), &payload); unmarshalErr != nil {
			return fmt.Errorf("unmarshal monitor season payload: %w", unmarshalErr)
		}
		if o.sonarr == nil {
			return errors.New("sonarr client is nil")
		}
		if len(payload.EpisodeIDs) > 0 {
			if payload.SeriesID > 0 {
				series, getErr := o.sonarr.GetSeriesByID(ctx, payload.SeriesID)
				if getErr != nil {
					return fmt.Errorf("get series %d: %w", payload.SeriesID, getErr)
				}
				if !series.Monitored {
					series.Monitored = true
					if _, updateErr := o.sonarr.UpdateSeries(ctx, series); updateErr != nil {
						return fmt.Errorf("update series %d monitored: %w", payload.SeriesID, updateErr)
					}
				}
			}
			if monErr := o.sonarr.MonitorEpisodes(ctx, payload.EpisodeIDs, true); monErr != nil {
				return fmt.Errorf("execute monitor episodes: %w", monErr)
			}
		} else {
			series, getErr := o.sonarr.GetSeriesByID(ctx, payload.SeriesID)
			if getErr != nil {
				return fmt.Errorf("get series %d: %w", payload.SeriesID, getErr)
			}
			series.Monitored = true
			found := false
			for i := range series.Seasons {
				if series.Seasons[i].SeasonNumber == payload.SeasonNumber {
					series.Seasons[i].Monitored = true
					found = true
					break
				}
			}
			if !found {
				series.Seasons = append(series.Seasons, servarr.Season{
					SeasonNumber: payload.SeasonNumber,
					Monitored:    true,
				})
			}
			if _, updateErr := o.sonarr.UpdateSeries(ctx, series); updateErr != nil {
				return fmt.Errorf("update series season monitoring: %w", updateErr)
			}
		}
		searchRequested := o.cfg.SonarrSearchOnAdd && payload.SeriesID > 0 && payload.SeasonNumber >= 0
		if searchRequested {
			if len(payload.EpisodeIDs) > 0 {
				_, _ = o.sonarr.ExecuteCommand(ctx, map[string]any{"name": "EpisodeSearch", "episodeIds": payload.EpisodeIDs})
			} else {
				_, _ = o.sonarr.SearchSeason(ctx, payload.SeriesID, payload.SeasonNumber)
			}
		}
		details := map[string]any{
			"season":           payload.SeasonNumber,
			"splitCour":        payload.SplitCour,
			"episodeOverride":  payload.EpisodeOverride != nil,
			"searchRequested":  searchRequested,
			"stagedActionId":   action.ID,
			"stagedActionType": string(action.ActionType),
		}
		if payload.AnilistStatus != "" {
			details["anilistStatus"] = payload.AnilistStatus
		}
		reason := fmt.Sprintf("Monitored season %d in Sonarr (staged action)", payload.SeasonNumber)
		if len(payload.EpisodeNumbers) > 0 {
			details["episodes"] = payload.EpisodeNumbers
			reason = fmt.Sprintf("Monitored %d episode(s) in season %d (staged action)", len(payload.EpisodeNumbers), payload.SeasonNumber)
		} else if len(payload.EpisodeIDs) > 0 {
			reason = fmt.Sprintf("Monitored %d episode(s) in season %d (staged action)", len(payload.EpisodeIDs), payload.SeasonNumber)
		}
		activityEntry = &storage.ActivityEntry{
			EventType:     storage.ActivityEventMonitored,
			TriggerType:   storage.ActivityTriggerUser,
			MediaType:     "SERIES",
			TargetService: storage.ActivityTargetSonarr,
			TVDBID:        intPtrIfPositive(payload.TVDBID),
			ServarrID:     intPtrIfPositive(payload.SeriesID),
			Reason:        reason,
			Details:       details,
		}
		seasonStr := strconv.Itoa(payload.SeasonNumber)
		syncUpdateFn = func(ctx context.Context, tx *sql.Tx) error {
			if payload.AnilistID > 0 {
				_, err := tx.ExecContext(ctx, `
					UPDATE synced_media
					SET monitored_status = 'MONITORED', updated_at = CURRENT_TIMESTAMP
					WHERE anilist_id = ? AND monitored_status != 'IGNORED';
				`, payload.AnilistID)
				return err
			}
			_, err := tx.ExecContext(ctx, `
				UPDATE synced_media
				SET monitored_status = 'MONITORED', updated_at = CURRENT_TIMESTAMP
				WHERE tvdb_id = ?
				  AND monitored_status != 'IGNORED'
				  AND (seasons IS NULL OR seasons = '' OR seasons = ? OR (',' || REPLACE(seasons, ' ', '') || ',') LIKE ('%,' || ? || ',%'));
			`, payload.TVDBID, seasonStr, seasonStr)
			return err
		}

	case ActionUnmonitorSeason:
		var payload MonitorSeasonPayload
		if unmarshalErr := json.Unmarshal([]byte(action.PayloadJSON), &payload); unmarshalErr != nil {
			return fmt.Errorf("unmarshal unmonitor season payload: %w", unmarshalErr)
		}
		if o.sonarr == nil {
			return errors.New("sonarr client is nil")
		}
		if len(payload.EpisodeIDs) > 0 {
			if monErr := o.sonarr.MonitorEpisodes(ctx, payload.EpisodeIDs, false); monErr != nil {
				return fmt.Errorf("execute unmonitor episodes: %w", monErr)
			}
		} else {
			series, getErr := o.sonarr.GetSeriesByID(ctx, payload.SeriesID)
			if getErr != nil {
				return fmt.Errorf("get series %d: %w", payload.SeriesID, getErr)
			}
			for i := range series.Seasons {
				if series.Seasons[i].SeasonNumber == payload.SeasonNumber {
					series.Seasons[i].Monitored = false
					break
				}
			}
			if _, updateErr := o.sonarr.UpdateSeries(ctx, series); updateErr != nil {
				return fmt.Errorf("update series season monitoring: %w", updateErr)
			}
		}
		details := map[string]any{
			"season":           payload.SeasonNumber,
			"stagedActionId":   action.ID,
			"stagedActionType": string(action.ActionType),
		}
		if payload.AnilistStatus != "" {
			details["anilistStatus"] = payload.AnilistStatus
		}
		if payload.Rule != "" {
			details["rule"] = payload.Rule
		}
		reason := fmt.Sprintf("Unmonitored season %d in Sonarr (staged action)", payload.SeasonNumber)
		if len(payload.EpisodeNumbers) > 0 {
			details["episodes"] = payload.EpisodeNumbers
			reason = fmt.Sprintf("Unmonitored %d episode(s) in season %d (staged action)", len(payload.EpisodeNumbers), payload.SeasonNumber)
		}
		activityEntry = &storage.ActivityEntry{
			EventType:     storage.ActivityEventUnmonitored,
			TriggerType:   storage.ActivityTriggerUser,
			MediaType:     "SERIES",
			TargetService: storage.ActivityTargetSonarr,
			TVDBID:        intPtrIfPositive(payload.TVDBID),
			ServarrID:     intPtrIfPositive(payload.SeriesID),
			Reason:        reason,
			Details:       details,
		}
		seasonStr := strconv.Itoa(payload.SeasonNumber)
		syncUpdateFn = func(ctx context.Context, tx *sql.Tx) error {
			if payload.AnilistID > 0 {
				_, err := tx.ExecContext(ctx, `
					UPDATE synced_media
					SET monitored_status = 'UNMONITORED', updated_at = CURRENT_TIMESTAMP
					WHERE anilist_id = ? AND monitored_status != 'IGNORED';
				`, payload.AnilistID)
				return err
			}
			_, err := tx.ExecContext(ctx, `
				UPDATE synced_media
				SET monitored_status = 'UNMONITORED', updated_at = CURRENT_TIMESTAMP
				WHERE tvdb_id = ?
				  AND monitored_status != 'IGNORED'
				  AND (seasons IS NULL OR seasons = '' OR seasons = ? OR (',' || REPLACE(seasons, ' ', '') || ',') LIKE ('%,' || ? || ',%'));
			`, payload.TVDBID, seasonStr, seasonStr)
			return err
		}

	case ActionUnmonitorMovie:
		var payload UnmonitorMoviePayload
		if unmarshalErr := json.Unmarshal([]byte(action.PayloadJSON), &payload); unmarshalErr != nil {
			return fmt.Errorf("unmarshal unmonitor movie payload: %w", unmarshalErr)
		}
		if o.radarr == nil {
			return errors.New("radarr client is nil")
		}
		movie, getErr := o.radarr.GetMovieByID(ctx, payload.MovieID)
		if getErr != nil {
			return fmt.Errorf("get movie %d: %w", payload.MovieID, getErr)
		}
		movie.Monitored = false
		if _, updateErr := o.radarr.UpdateMovie(ctx, movie); updateErr != nil {
			return fmt.Errorf("update movie monitoring: %w", updateErr)
		}
		details := map[string]any{
			"stagedActionId":   action.ID,
			"stagedActionType": string(action.ActionType),
		}
		if payload.AnilistStatus != "" {
			details["anilistStatus"] = payload.AnilistStatus
		}
		if payload.Rule != "" {
			details["rule"] = payload.Rule
		}
		reason := "Unmonitored movie in Radarr (staged action)"
		if payload.AnilistStatus != "" {
			reason = fmt.Sprintf("Unmonitored movie in Radarr (%s, staged action)", payload.AnilistStatus)
		}
		activityEntry = &storage.ActivityEntry{
			EventType:     storage.ActivityEventUnmonitored,
			TriggerType:   storage.ActivityTriggerUser,
			MediaType:     "MOVIE",
			TargetService: storage.ActivityTargetRadarr,
			TMDBID:        intPtrIfPositive(payload.TMDBID),
			ServarrID:     intPtrIfPositive(payload.MovieID),
			Reason:        reason,
			Details:       details,
		}
		syncUpdateFn = func(ctx context.Context, tx *sql.Tx) error {
			_, err := tx.ExecContext(ctx, `
				UPDATE synced_media
				SET monitored_status = 'UNMONITORED', updated_at = CURRENT_TIMESTAMP
				WHERE tmdb_id = ? AND monitored_status != 'IGNORED';
			`, payload.TMDBID)
			return err
		}

	case ActionDeleteFile:
		var payload DeleteFilePayload
		if unmarshalErr := json.Unmarshal([]byte(action.PayloadJSON), &payload); unmarshalErr != nil {
			return fmt.Errorf("unmarshal delete file payload: %w", unmarshalErr)
		}
		if payload.RequireUnmonitored == nil {
			return errors.New("staged deletion predates safety checks; reject it and sync again")
		}
		switch action.TargetService {
		case "RADARR":
			if o.radarr == nil {
				return errors.New("radarr client is nil")
			}
			movie, err := o.radarr.GetMovieByID(ctx, payload.MovieID)
			if err != nil {
				return fmt.Errorf("validate movie deletion: %w", err)
			}
			managed, err := o.hasManagedTag(ctx, o.radarr.Client, movie.Tags)
			if err != nil {
				return fmt.Errorf("validate movie managed tag: %w", err)
			}
			if !managed {
				return errors.New("movie no longer has the managed tag")
			}
			if *payload.RequireUnmonitored && movie.Monitored {
				return errors.New("unmonitor movie before applying file deletion")
			}
			if !movie.HasFile {
				break
			}
			if movie.MovieFileID != payload.MovieFileID {
				return errors.New("movie file changed since staging")
			}
			if payload.MovieFileID > 0 {
				deleted, err := o.radarr.DeleteMovieFile(ctx, payload.MovieFileID)
				if err != nil {
					return fmt.Errorf("execute delete movie file: %w", err)
				}
				if deleted {
					details := map[string]any{
						"filesDeleted":     1,
						"stagedActionId":   action.ID,
						"stagedActionType": string(action.ActionType),
					}
					if payload.AnilistStatus != "" {
						details["anilistStatus"] = payload.AnilistStatus
					}
					if payload.Rule != "" {
						details["rule"] = payload.Rule
					}
					tmdbID := payload.TMDBID
					if tmdbID == 0 {
						tmdbID = movie.TMDBID
					}
					reason := "Deleted movie file in Radarr (staged action)"
					if payload.AnilistStatus != "" {
						reason = fmt.Sprintf("Deleted movie file in Radarr (%s, staged action)", payload.AnilistStatus)
					}
					activityEntry = &storage.ActivityEntry{
						EventType:     storage.ActivityEventDeleted,
						TriggerType:   storage.ActivityTriggerUser,
						MediaType:     "MOVIE",
						TargetService: storage.ActivityTargetRadarr,
						TMDBID:        intPtrIfPositive(tmdbID),
						ServarrID:     intPtrIfPositive(payload.MovieID),
						Reason:        reason,
						Details:       details,
					}
				}
			}
		case "SONARR":
			if o.sonarr == nil {
				return errors.New("sonarr client is nil")
			}
			entry, err := o.applyStagedSonarrEpisodeDelete(ctx, action, stagedEpisodeDeleteSpec{
				seriesID:           payload.SeriesID,
				tvdbID:             payload.TVDBID,
				season:             payload.EpisodeSeason,
				episodeIDs:         payload.EpisodeIDs,
				fileIDs:            payload.EpisodeFileIDs,
				requireUnmonitored: *payload.RequireUnmonitored,
				anilistStatus:      payload.AnilistStatus,
				rule:               payload.Rule,
				reasonTemplate:     "Deleted %d episode file(s) in season %d (staged action)",
			})
			if err != nil {
				return err
			}
			activityEntry = entry
		}

	case ActionUnmonitorEpisode:
		var payload UnmonitorEpisodePayload
		if unmarshalErr := json.Unmarshal([]byte(action.PayloadJSON), &payload); unmarshalErr != nil {
			return fmt.Errorf("unmarshal unmonitor episode payload: %w", unmarshalErr)
		}
		if o.sonarr == nil {
			return errors.New("sonarr client is nil")
		}
		if len(payload.EpisodeIDs) > 0 {
			if monErr := o.sonarr.MonitorEpisodes(ctx, payload.EpisodeIDs, false); monErr != nil {
				return fmt.Errorf("execute unmonitor episodes: %w", monErr)
			}
			details := map[string]any{
				"rule":             "UNMONITOR_WATCHED",
				"season":           payload.EpisodeSeason,
				"stagedActionId":   action.ID,
				"stagedActionType": string(action.ActionType),
			}
			if len(payload.EpisodeNumbers) > 0 {
				details["episodes"] = payload.EpisodeNumbers
			}
			if payload.AnilistStatus != "" {
				details["anilistStatus"] = payload.AnilistStatus
			}
			if payload.Progress > 0 {
				details["progress"] = payload.Progress
			}
			activityEntry = &storage.ActivityEntry{
				EventType:     storage.ActivityEventUnmonitored,
				TriggerType:   storage.ActivityTriggerUser,
				MediaType:     "SERIES",
				TargetService: storage.ActivityTargetSonarr,
				TVDBID:        intPtrIfPositive(payload.TVDBID),
				ServarrID:     intPtrIfPositive(payload.SeriesID),
				Reason:        fmt.Sprintf("Unmonitored %d watched episode(s) in season %d (staged action)", len(payload.EpisodeIDs), payload.EpisodeSeason),
				Details:       details,
			}
		}

	case ActionDeleteEpisodeFile:
		var payload DeleteEpisodeFilePayload
		if unmarshalErr := json.Unmarshal([]byte(action.PayloadJSON), &payload); unmarshalErr != nil {
			return fmt.Errorf("unmarshal delete episode file payload: %w", unmarshalErr)
		}
		if payload.RequireUnmonitored == nil {
			return errors.New("staged deletion predates safety checks; reject it and sync again")
		}
		if o.sonarr == nil {
			return errors.New("sonarr client is nil")
		}
		entry, err := o.applyStagedSonarrEpisodeDelete(ctx, action, stagedEpisodeDeleteSpec{
			seriesID:           payload.SeriesID,
			tvdbID:             payload.TVDBID,
			season:             payload.EpisodeSeason,
			episodeIDs:         payload.EpisodeIDs,
			fileIDs:            payload.EpisodeFileIDs,
			requireUnmonitored: *payload.RequireUnmonitored,
			anilistStatus:      payload.AnilistStatus,
			rule:               "DELETE_WATCHED",
			progress:           payload.Progress,
			reasonTemplate:     "Deleted %d watched episode file(s) in season %d (staged action)",
		})
		if err != nil {
			return err
		}
		activityEntry = entry

	default:
		return fmt.Errorf("unknown action type: %s", action.ActionType)
	}

	return o.db.Write(ctx, func(ctx context.Context, tx *sql.Tx) error {
		res, execErr := tx.ExecContext(ctx, `
			UPDATE staged_sync_actions
			SET status = 'APPLIED', executed_at = CURRENT_TIMESTAMP
			WHERE id = ? AND status = 'PENDING';
		`, id)
		if execErr != nil {
			return execErr
		}
		n, err := res.RowsAffected()
		if err != nil {
			return err
		}
		if n == 0 {
			return fmt.Errorf("staged action %d changed state during apply", id)
		}
		if syncUpdateFn != nil {
			if updateErr := syncUpdateFn(ctx, tx); updateErr != nil {
				logging.Component("orchestrator").Warn("update synced_media after staged apply failed", "actionId", id, "err", updateErr)
			}
		}
		if activityEntry != nil {
			ident := resolveStagedIdentity(ctx, tx, action)
			fillStagedActivityIdentity(activityEntry, ident)
			if _, actErr := storage.InsertActivityTx(ctx, tx, *activityEntry); actErr != nil {
				return actErr
			}
		}
		return nil
	})
}

type stagedEpisodeDeleteSpec struct {
	seriesID           int
	tvdbID             int
	season             int
	episodeIDs         []int
	fileIDs            []int
	requireUnmonitored bool
	anilistStatus      string
	rule               string
	progress           int
	reasonTemplate     string
}

func (o *Orchestrator) recordStagedActivityImmediate(ctx context.Context, action StagedAction, entry *storage.ActivityEntry) {
	if entry == nil || o.db == nil {
		return
	}
	var ident stagedItemIdentity
	_ = o.db.Read(ctx, func(ctx context.Context, q storage.Querier) error {
		ident = resolveStagedIdentity(ctx, q, action)
		return nil
	})
	fillStagedActivityIdentity(entry, ident)
	if _, actErr := o.db.InsertActivity(ctx, *entry); actErr != nil {
		logging.Component("orchestrator").Warn("record staged activity failed", "actionId", action.ID, "eventType", entry.EventType, "err", actErr)
	}
}

func buildStagedSonarrDeleteActivity(action StagedAction, spec stagedEpisodeDeleteSpec, episodes []servarr.Episode, deletedFileIDs []int) *storage.ActivityEntry {
	details := map[string]any{
		"season":           spec.season,
		"filesDeleted":     len(deletedFileIDs),
		"stagedActionId":   action.ID,
		"stagedActionType": string(action.ActionType),
	}
	if deletedEpNums := episodeNumbersForFileIDs(episodes, deletedFileIDs); len(deletedEpNums) > 0 {
		details["episodes"] = deletedEpNums
	}
	if spec.anilistStatus != "" {
		details["anilistStatus"] = spec.anilistStatus
	}
	if spec.rule != "" {
		details["rule"] = spec.rule
	}
	if spec.progress > 0 {
		details["progress"] = spec.progress
	}
	return &storage.ActivityEntry{
		EventType:     storage.ActivityEventDeleted,
		TriggerType:   storage.ActivityTriggerUser,
		MediaType:     "SERIES",
		TargetService: storage.ActivityTargetSonarr,
		TVDBID:        intPtrIfPositive(spec.tvdbID),
		ServarrID:     intPtrIfPositive(spec.seriesID),
		Reason:        fmt.Sprintf(spec.reasonTemplate, len(deletedFileIDs), spec.season),
		Details:       details,
	}
}

func (o *Orchestrator) applyStagedSonarrEpisodeDelete(ctx context.Context, action StagedAction, spec stagedEpisodeDeleteSpec) (*storage.ActivityEntry, error) {
	fileIDs, episodes, err := o.validateEpisodeDeletion(ctx, spec.seriesID, spec.episodeIDs, spec.fileIDs, spec.requireUnmonitored)
	if err != nil {
		return nil, err
	}
	var deletedFileIDs []int
	for _, fid := range fileIDs {
		deleted, delErr := o.sonarr.DeleteEpisodeFile(ctx, fid)
		if delErr != nil {
			if len(deletedFileIDs) > 0 {
				partial := buildStagedSonarrDeleteActivity(action, spec, episodes, deletedFileIDs)
				o.recordStagedActivityImmediate(ctx, action, partial)
			}
			return nil, fmt.Errorf("execute delete episode file %d: %w", fid, delErr)
		}
		if deleted {
			deletedFileIDs = append(deletedFileIDs, fid)
		}
	}
	if len(deletedFileIDs) == 0 {
		return nil, nil
	}
	return buildStagedSonarrDeleteActivity(action, spec, episodes, deletedFileIDs), nil
}

func fillStagedActivityIdentity(entry *storage.ActivityEntry, ident stagedItemIdentity) {
	if entry.AniListID == nil {
		entry.AniListID = ident.AniListID
	}
	if entry.TitleRomaji == "" {
		entry.TitleRomaji = ident.TitleRomaji
	}
	if entry.TitleEnglish == "" {
		entry.TitleEnglish = ident.TitleEnglish
	}
	if entry.TVDBID == nil {
		entry.TVDBID = ident.TVDBID
	}
	if entry.TMDBID == nil {
		entry.TMDBID = ident.TMDBID
	}
}

func (o *Orchestrator) validateEpisodeDeletion(ctx context.Context, seriesID int, episodeIDs, fileIDs []int, requireUnmonitored bool) ([]int, []servarr.Episode, error) {
	if len(episodeIDs) == 0 {
		return nil, nil, errors.New("staged deletion has no episode scope; reject it and sync again")
	}
	series, err := o.sonarr.GetSeriesByID(ctx, seriesID)
	if err != nil {
		return nil, nil, fmt.Errorf("validate deletion series: %w", err)
	}
	managed, err := o.hasManagedTag(ctx, o.sonarr.Client, series.Tags)
	if err != nil {
		return nil, nil, fmt.Errorf("validate series managed tag: %w", err)
	}
	if !managed {
		return nil, nil, errors.New("series no longer has the managed tag")
	}
	episodes, err := o.sonarr.GetEpisodes(ctx, seriesID)
	if err != nil {
		return nil, nil, fmt.Errorf("validate deletion episodes: %w", err)
	}
	var presentFileIDs []int
	for _, ep := range episodes {
		if !containsInt(fileIDs, ep.EpisodeFileID) {
			continue
		}
		if !containsInt(episodeIDs, ep.ID) {
			return nil, nil, fmt.Errorf("file %d includes an episode outside the approved scope", ep.EpisodeFileID)
		}
		if requireUnmonitored && ep.Monitored {
			return nil, nil, errors.New("unmonitor episodes before applying file deletion")
		}
		if ep.HasFile && !containsInt(presentFileIDs, ep.EpisodeFileID) {
			presentFileIDs = append(presentFileIDs, ep.EpisodeFileID)
		}
	}
	return presentFileIDs, episodes, nil
}

// RejectStagedAction marks a pending staged action as rejected.
func (o *Orchestrator) RejectStagedAction(ctx context.Context, id int) error {
	_, err := o.RejectStagedActions(ctx, []int{id})
	return err
}

// RejectStagedActions rejects a batch atomically while reserving Servarr work.
func (o *Orchestrator) RejectStagedActions(ctx context.Context, ids []int) ([]int, error) {
	if !o.tryAcquireWork(workStaged) {
		return nil, ErrSyncInProgress
	}
	defer o.releaseWork()
	err := o.db.Write(ctx, func(ctx context.Context, tx *sql.Tx) error {
		for _, id := range ids {
			if err := RejectStagedActionTx(ctx, tx, id); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return append([]int{}, ids...), nil
}
