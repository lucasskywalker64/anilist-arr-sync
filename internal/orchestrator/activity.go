package orchestrator

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"sort"
	"strings"

	"github.com/lucasskywalker64/anilist-arr-sync/internal/anilist"
	"github.com/lucasskywalker64/anilist-arr-sync/internal/logging"
	"github.com/lucasskywalker64/anilist-arr-sync/internal/servarr"
	"github.com/lucasskywalker64/anilist-arr-sync/internal/storage"
)

func activityTriggerFor(trigger TriggerType) string {
	switch trigger {
	case TriggerScheduled:
		return storage.ActivityTriggerScheduled
	case TriggerManualWeb:
		return storage.ActivityTriggerManual
	case TriggerCLI:
		return storage.ActivityTriggerCLI
	default:
		return storage.ActivityTriggerUser
	}
}

func intPtrIfPositive(v int) *int {
	if v <= 0 {
		return nil
	}
	cp := v
	return &cp
}

func entryTitles(entry anilist.MediaListEntry) (string, string) {
	romaji := strings.TrimSpace(entry.Media.Title.Romaji)
	if romaji == "" {
		romaji = strings.TrimSpace(entry.Media.Title.UserPreferred)
	}
	english := strings.TrimSpace(entry.Media.Title.English)
	if romaji == "" {
		romaji = english
	}
	if romaji == "" {
		romaji = "Unknown"
	}
	return romaji, english
}

func (o *Orchestrator) recordActivity(ctx context.Context, report *SyncReport, entry storage.ActivityEntry) {
	if o.db == nil {
		return
	}
	if entry.TriggerType == "" {
		if report != nil {
			entry.TriggerType = activityTriggerFor(report.Trigger)
		} else {
			entry.TriggerType = storage.ActivityTriggerUser
		}
	}
	if report != nil && report.stagedActionID > 0 {
		if entry.Details == nil {
			entry.Details = map[string]any{}
		}
		entry.Details["stagedActionId"] = report.stagedActionID
		entry.Details["stagedActionType"] = string(report.stagedActionType)
	}
	id, err := o.db.InsertActivity(ctx, entry)
	if err != nil {
		logging.Component("orchestrator").Warn("record activity history failed",
			"eventType", entry.EventType,
			"anilistId", entry.AniListID,
			"err", err,
		)
		return
	}
	if report != nil && report.Trigger != "" {
		report.activityIDs = append(report.activityIDs, id)
	}
}

func cleanupRuleName(prefix string, status anilist.MediaListStatus) string {
	switch status {
	case anilist.StatusDropped:
		return prefix + "_DROPPED"
	case anilist.StatusCompleted:
		return prefix + "_COMPLETED"
	default:
		return prefix
	}
}

func episodeNumbersForFileIDs(episodes []servarr.Episode, deletedFileIDs []int) []int {
	if len(deletedFileIDs) == 0 {
		return nil
	}
	var numbers []int
	for _, ep := range episodes {
		if ep.EpisodeFileID > 0 && containsInt(deletedFileIDs, ep.EpisodeFileID) {
			if !containsInt(numbers, ep.EpisodeNumber) {
				numbers = append(numbers, ep.EpisodeNumber)
			}
		}
	}
	sort.Ints(numbers)
	return numbers
}

type stagedItemIdentity struct {
	AniListID    *int
	TitleRomaji  string
	TitleEnglish string
	TVDBID       *int
	TMDBID       *int
}

func resolveStagedIdentity(ctx context.Context, q storage.Querier, action StagedAction) stagedItemIdentity {
	var raw struct {
		AnilistID    int    `json:"anilistId"`
		TitleRomaji  string `json:"titleRomaji"`
		TitleEnglish string `json:"titleEnglish"`
		TVDBID       int    `json:"tvdbId"`
		TMDBID       int    `json:"tmdbId"`
		Title        string `json:"title"`
		WatchedEntry *struct {
			Media struct {
				ID    int `json:"id"`
				Title struct {
					Romaji        string `json:"romaji"`
					English       string `json:"english"`
					UserPreferred string `json:"userPreferred"`
				} `json:"title"`
			} `json:"media"`
		} `json:"watchedEntry"`
		EpisodeOverride *EpisodeOverrideScope `json:"specialsOverride"`
	}
	_ = json.Unmarshal([]byte(action.PayloadJSON), &raw)

	id := stagedItemIdentity{
		AniListID:    intPtrIfPositive(raw.AnilistID),
		TitleRomaji:  strings.TrimSpace(raw.TitleRomaji),
		TitleEnglish: strings.TrimSpace(raw.TitleEnglish),
		TVDBID:       intPtrIfPositive(raw.TVDBID),
		TMDBID:       intPtrIfPositive(raw.TMDBID),
	}

	if id.AniListID == nil && raw.WatchedEntry != nil && raw.WatchedEntry.Media.ID > 0 {
		id.AniListID = intPtrIfPositive(raw.WatchedEntry.Media.ID)
		if id.TitleRomaji == "" {
			id.TitleRomaji = strings.TrimSpace(raw.WatchedEntry.Media.Title.Romaji)
			if id.TitleRomaji == "" {
				id.TitleRomaji = strings.TrimSpace(raw.WatchedEntry.Media.Title.UserPreferred)
			}
		}
		if id.TitleEnglish == "" {
			id.TitleEnglish = strings.TrimSpace(raw.WatchedEntry.Media.Title.English)
		}
	}
	if id.AniListID == nil && raw.EpisodeOverride != nil && raw.EpisodeOverride.AniListID > 0 {
		id.AniListID = intPtrIfPositive(raw.EpisodeOverride.AniListID)
	}

	if id.TitleRomaji == "" {
		id.TitleRomaji = strings.TrimSpace(action.Title)
	}
	if id.TitleRomaji == "" {
		id.TitleRomaji = strings.TrimSpace(raw.Title)
	}

	// Best-effort fallback lookup from synced_media for pre-upgrade pending rows.
	if q != nil && (id.AniListID == nil || id.TitleEnglish == "" || (action.TargetService == "SONARR" && id.TVDBID == nil) || (action.TargetService == "RADARR" && id.TMDBID == nil)) {
		var (
			dbAnilist int
			dbRomaji  sql.NullString
			dbEnglish sql.NullString
			dbTVDB    sql.NullInt64
			dbTMDB    sql.NullInt64
			rowErr    error
		)
		switch {
		case id.AniListID != nil:
			rowErr = q.QueryRowContext(ctx, `
				SELECT anilist_id, title_romaji, title_english, tvdb_id, tmdb_id
				FROM synced_media WHERE anilist_id = ? LIMIT 1;
			`, *id.AniListID).Scan(&dbAnilist, &dbRomaji, &dbEnglish, &dbTVDB, &dbTMDB)
		case id.TVDBID != nil:
			// Only use TVDB fallback when a single unique AniList entry maps to this TVDB ID,
			// so multi-season series do not misattribute a legacy staged action to another season.
			rows, qErr := q.QueryContext(ctx, `
				SELECT anilist_id, title_romaji, title_english, tvdb_id, tmdb_id
				FROM synced_media WHERE tvdb_id = ? LIMIT 2;
			`, *id.TVDBID)
			if qErr != nil {
				rowErr = qErr
			} else {
				defer func() { _ = rows.Close() }()
				matches := 0
				for rows.Next() {
					matches++
					if matches > 1 {
						break
					}
					if scanErr := rows.Scan(&dbAnilist, &dbRomaji, &dbEnglish, &dbTVDB, &dbTMDB); scanErr != nil {
						rowErr = scanErr
						break
					}
				}
				if rowErr == nil {
					if err := rows.Err(); err != nil {
						rowErr = err
					} else if matches != 1 {
						rowErr = sql.ErrNoRows
					}
				}
			}
		case id.TMDBID != nil:
			rowErr = q.QueryRowContext(ctx, `
				SELECT anilist_id, title_romaji, title_english, tvdb_id, tmdb_id
				FROM synced_media WHERE tmdb_id = ? ORDER BY updated_at DESC LIMIT 1;
			`, *id.TMDBID).Scan(&dbAnilist, &dbRomaji, &dbEnglish, &dbTVDB, &dbTMDB)
		case id.TitleRomaji != "":
			rowErr = q.QueryRowContext(ctx, `
				SELECT anilist_id, title_romaji, title_english, tvdb_id, tmdb_id
				FROM synced_media
				WHERE LOWER(title_romaji) = LOWER(?) OR LOWER(COALESCE(title_english, '')) = LOWER(?)
				ORDER BY updated_at DESC LIMIT 1;
			`, id.TitleRomaji, id.TitleRomaji).Scan(&dbAnilist, &dbRomaji, &dbEnglish, &dbTVDB, &dbTMDB)
		default:
			rowErr = sql.ErrNoRows
		}
		if rowErr == nil {
			if id.AniListID == nil && dbAnilist > 0 {
				id.AniListID = intPtrIfPositive(dbAnilist)
			}
			if id.TitleRomaji == "" && dbRomaji.Valid {
				id.TitleRomaji = dbRomaji.String
			}
			if id.TitleEnglish == "" && dbEnglish.Valid {
				id.TitleEnglish = dbEnglish.String
			}
			if id.TVDBID == nil && dbTVDB.Valid && dbTVDB.Int64 > 0 {
				id.TVDBID = intPtrIfPositive(int(dbTVDB.Int64))
			}
			if id.TMDBID == nil && dbTMDB.Valid && dbTMDB.Int64 > 0 {
				id.TMDBID = intPtrIfPositive(int(dbTMDB.Int64))
			}
		}
	}

	return id
}

func stagedRejectionDetails(action StagedAction) map[string]any {
	details := map[string]any{
		"stagedActionId":   action.ID,
		"stagedActionType": string(action.ActionType),
	}

	switch action.ActionType {
	case ActionAddSeries:
		var payload AddSeriesPayload
		if err := json.Unmarshal([]byte(action.PayloadJSON), &payload); err == nil {
			season := payload.TargetSeason
			hasSeason := season > 0
			if !hasSeason {
				for _, s := range payload.Seasons {
					if s.Monitored {
						season = s.SeasonNumber
						hasSeason = true
						break
					}
				}
			}
			if !hasSeason && len(payload.Seasons) == 1 {
				season = payload.Seasons[0].SeasonNumber
				hasSeason = true
			}
			if hasSeason {
				details["season"] = season
			}
			if payload.AnilistStatus != "" {
				details["anilistStatus"] = payload.AnilistStatus
			}
		}
	case ActionAddMovie:
		var payload AddMoviePayload
		if err := json.Unmarshal([]byte(action.PayloadJSON), &payload); err == nil {
			if payload.AnilistStatus != "" {
				details["anilistStatus"] = payload.AnilistStatus
			}
		}
	case ActionMonitorSeason, ActionUnmonitorSeason:
		var payload MonitorSeasonPayload
		if err := json.Unmarshal([]byte(action.PayloadJSON), &payload); err == nil {
			details["season"] = payload.SeasonNumber
			if len(payload.EpisodeNumbers) > 0 {
				details["episodes"] = payload.EpisodeNumbers
			}
			if payload.Rule != "" {
				details["rule"] = payload.Rule
			}
			if payload.AnilistStatus != "" {
				details["anilistStatus"] = payload.AnilistStatus
			}
		}
	case ActionUnmonitorMovie:
		var payload UnmonitorMoviePayload
		if err := json.Unmarshal([]byte(action.PayloadJSON), &payload); err == nil {
			if payload.Rule != "" {
				details["rule"] = payload.Rule
			}
			if payload.AnilistStatus != "" {
				details["anilistStatus"] = payload.AnilistStatus
			}
		}
	case ActionUnmonitorEpisode:
		var payload UnmonitorEpisodePayload
		if err := json.Unmarshal([]byte(action.PayloadJSON), &payload); err == nil {
			// EpisodeSeason uses omitempty, so Season 0 (Specials) omits the key and unmarshals as 0.
			details["season"] = payload.EpisodeSeason
			if len(payload.EpisodeNumbers) > 0 {
				details["episodes"] = payload.EpisodeNumbers
			}
			details["rule"] = "UNMONITOR_WATCHED"
			if payload.AnilistStatus != "" {
				details["anilistStatus"] = payload.AnilistStatus
			}
		}
	case ActionDeleteEpisodeFile:
		var payload DeleteEpisodeFilePayload
		if err := json.Unmarshal([]byte(action.PayloadJSON), &payload); err == nil {
			// EpisodeSeason uses omitempty, so Season 0 (Specials) omits the key and unmarshals as 0.
			details["season"] = payload.EpisodeSeason
			if len(payload.EpisodeNumbers) > 0 {
				details["episodes"] = payload.EpisodeNumbers
			}
			details["rule"] = "DELETE_WATCHED"
			if payload.AnilistStatus != "" {
				details["anilistStatus"] = payload.AnilistStatus
			}
		}
	case ActionDeleteFile:
		var payload DeleteFilePayload
		if err := json.Unmarshal([]byte(action.PayloadJSON), &payload); err == nil {
			isSonarr := strings.EqualFold(action.TargetService, storage.ActivityTargetSonarr) ||
				(strings.TrimSpace(action.TargetService) == "" && strings.EqualFold(action.MediaType, "SERIES"))
			if isSonarr {
				// EpisodeSeason uses omitempty, so Season 0 (Specials) omits the key and unmarshals as 0.
				details["season"] = payload.EpisodeSeason
				if len(payload.EpisodeNumbers) > 0 {
					details["episodes"] = payload.EpisodeNumbers
				}
			}
			if payload.Rule != "" {
				details["rule"] = payload.Rule
			}
			if payload.AnilistStatus != "" {
				details["anilistStatus"] = payload.AnilistStatus
			}
		}
	}

	return details
}

// RejectStagedActionTx marks a single pending staged action as REJECTED and atomically
// records a STAGED_REJECTED Activity History entry inside the caller's transaction.
func RejectStagedActionTx(ctx context.Context, tx *sql.Tx, id int) error {
	var action StagedAction
	err := tx.QueryRowContext(ctx, `
		SELECT id, action_type, media_type, title, target_service, payload_json
		FROM staged_sync_actions
		WHERE id = ? AND status = 'PENDING';
	`, id).Scan(&action.ID, &action.ActionType, &action.MediaType, &action.Title, &action.TargetService, &action.PayloadJSON)
	if err != nil {
		if err == sql.ErrNoRows {
			return fmt.Errorf("staged action %d not found or not pending", id)
		}
		return err
	}

	res, execErr := tx.ExecContext(ctx, `
		UPDATE staged_sync_actions
		SET status = 'REJECTED'
		WHERE id = ? AND status = 'PENDING';
	`, id)
	if execErr != nil {
		return execErr
	}
	rows, rowsErr := res.RowsAffected()
	if rowsErr != nil {
		return rowsErr
	}
	if rows == 0 {
		return fmt.Errorf("staged action %d not found or not pending", id)
	}

	ident := resolveStagedIdentity(ctx, tx, action)
	_, err = storage.InsertActivityTx(ctx, tx, storage.ActivityEntry{
		EventType:     storage.ActivityEventStagedRejected,
		TriggerType:   storage.ActivityTriggerUser,
		AniListID:     ident.AniListID,
		TitleRomaji:   ident.TitleRomaji,
		TitleEnglish:  ident.TitleEnglish,
		MediaType:     action.MediaType,
		TargetService: action.TargetService,
		TVDBID:        ident.TVDBID,
		TMDBID:        ident.TMDBID,
		Reason:        fmt.Sprintf("Rejected staged %s action", strings.ToLower(strings.ReplaceAll(string(action.ActionType), "_", " "))),
		Details:       stagedRejectionDetails(action),
	})
	return err
}
