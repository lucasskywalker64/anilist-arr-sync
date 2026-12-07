package storage

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"strconv"
	"strings"
	"time"
)

// Canonical Activity History event types.
const (
	ActivityEventAdded           = "ADDED"
	ActivityEventMonitored       = "MONITORED"
	ActivityEventUnmonitored     = "UNMONITORED"
	ActivityEventDeleted         = "DELETED"
	ActivityEventStagedRejected  = "STAGED_REJECTED"
	ActivityEventQueuedForReview = "QUEUED_FOR_REVIEW"
	ActivityEventReviewResolved  = "REVIEW_RESOLVED"
	ActivityEventIgnored         = "IGNORED"
	ActivityEventUnignored       = "UNIGNORED"
	ActivityEventOverrideSaved   = "OVERRIDE_SAVED"
	ActivityEventOverrideDeleted = "OVERRIDE_DELETED"
)

// Canonical Activity History triggers.
const (
	ActivityTriggerScheduled = "SCHEDULED"
	ActivityTriggerManual    = "MANUAL"
	ActivityTriggerCLI       = "CLI"
	ActivityTriggerUser      = "USER"
)

// Activity History target service values.
const (
	ActivityTargetSonarr = "SONARR"
	ActivityTargetRadarr = "RADARR"
	ActivityTargetNone   = "NONE"
)

// Default and maximum page sizes for Activity History queries.
const (
	DefaultActivityPageSize = 50
	MaxActivityPageSize     = 200
)

var validActivityEventTypes = map[string]struct{}{
	ActivityEventAdded:           {},
	ActivityEventMonitored:       {},
	ActivityEventUnmonitored:     {},
	ActivityEventDeleted:         {},
	ActivityEventStagedRejected:  {},
	ActivityEventQueuedForReview: {},
	ActivityEventReviewResolved:  {},
	ActivityEventIgnored:         {},
	ActivityEventUnignored:       {},
	ActivityEventOverrideSaved:   {},
	ActivityEventOverrideDeleted: {},
}

var validActivityTargets = map[string]struct{}{
	ActivityTargetSonarr: {},
	ActivityTargetRadarr: {},
	ActivityTargetNone:   {},
}

// ParseActivityEventType normalizes a raw event type string and validates it.
func ParseActivityEventType(raw string) (string, bool) {
	normalized := strings.ToUpper(strings.TrimSpace(raw))
	_, ok := validActivityEventTypes[normalized]
	return normalized, ok
}

// ParseActivityTarget normalizes a raw target service string and validates it.
func ParseActivityTarget(raw string) (string, bool) {
	normalized := strings.ToUpper(strings.TrimSpace(raw))
	_, ok := validActivityTargets[normalized]
	return normalized, ok
}

// TargetServiceForMediaType derives SONARR/RADARR from media_type, or NONE if unknown.
func TargetServiceForMediaType(mediaType string) string {
	switch strings.ToUpper(strings.TrimSpace(mediaType)) {
	case "SERIES":
		return ActivityTargetSonarr
	case "MOVIE":
		return ActivityTargetRadarr
	default:
		return ActivityTargetNone
	}
}

// ActivityEntry describes a new item-level Activity History record to persist.
type ActivityEntry struct {
	OccurredAt    time.Time
	EventType     string
	TriggerType   string
	SyncRunID     *int64
	AniListID     *int
	TitleRomaji   string
	TitleEnglish  string
	MediaType     string
	TargetService string
	TVDBID        *int
	TMDBID        *int
	ServarrID     *int
	Reason        string
	Details       map[string]any
}

// ActivityRecord is a persisted item-level Activity History row.
type ActivityRecord struct {
	ID            int64          `json:"id"`
	OccurredAt    string         `json:"occurredAt"`
	EventType     string         `json:"eventType"`
	TriggerType   string         `json:"triggerType"`
	SyncRunID     *int64         `json:"syncRunId,omitempty"`
	AniListID     *int           `json:"anilistId,omitempty"`
	TitleRomaji   string         `json:"titleRomaji"`
	TitleEnglish  string         `json:"titleEnglish,omitempty"`
	MediaType     string         `json:"mediaType,omitempty"`
	TargetService string         `json:"targetService"`
	TVDBID        *int           `json:"tvdbId,omitempty"`
	TMDBID        *int           `json:"tmdbId,omitempty"`
	ServarrID     *int           `json:"servarrId,omitempty"`
	Reason        string         `json:"reason"`
	Details       map[string]any `json:"details,omitempty"`
}

// ActivityQuery filters and paginates Activity History records.
type ActivityQuery struct {
	Page          int
	PageSize      int
	EventType     string
	TargetService string
	Search        string
}

// ActivityPage is a paginated Activity History response.
type ActivityPage struct {
	Page         int              `json:"page"`
	PageSize     int              `json:"pageSize"`
	TotalRecords int              `json:"totalRecords"`
	Records      []ActivityRecord `json:"records"`
}

// InsertActivityTx inserts a single Activity History row using an existing transaction or querier.
func InsertActivityTx(ctx context.Context, q Querier, entry ActivityEntry) (int64, error) {
	occurredAt := entry.OccurredAt
	if occurredAt.IsZero() {
		occurredAt = time.Now().UTC()
	} else {
		occurredAt = occurredAt.UTC()
	}

	mediaType := strings.ToUpper(strings.TrimSpace(entry.MediaType))
	targetService := strings.ToUpper(strings.TrimSpace(entry.TargetService))
	if targetService == "" {
		targetService = TargetServiceForMediaType(mediaType)
	}

	var titleEnglish any
	if trimmed := strings.TrimSpace(entry.TitleEnglish); trimmed != "" {
		titleEnglish = trimmed
	}

	var detailsJSON any
	if len(entry.Details) > 0 {
		encoded, err := json.Marshal(entry.Details)
		if err != nil {
			return 0, fmt.Errorf("storage: marshal activity details: %w", err)
		}
		detailsJSON = string(encoded)
	}

	res, err := q.ExecContext(ctx, `
		INSERT INTO activity_history (
			occurred_at, event_type, trigger_type, sync_run_id, anilist_id,
			title_romaji, title_english, media_type, target_service,
			tvdb_id, tmdb_id, servarr_id, reason, details_json
		)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?);
	`,
		occurredAt.Format(time.RFC3339Nano),
		strings.TrimSpace(entry.EventType),
		strings.TrimSpace(entry.TriggerType),
		entry.SyncRunID,
		entry.AniListID,
		strings.TrimSpace(entry.TitleRomaji),
		titleEnglish,
		mediaType,
		targetService,
		entry.TVDBID,
		entry.TMDBID,
		entry.ServarrID,
		strings.TrimSpace(entry.Reason),
		detailsJSON,
	)
	if err != nil {
		return 0, fmt.Errorf("storage: insert activity history: %w", err)
	}
	id, err := res.LastInsertId()
	if err != nil {
		return 0, fmt.Errorf("storage: read inserted activity id: %w", err)
	}
	return id, nil
}

// InsertActivity writes a single Activity History row in its own write transaction.
func (db *DB) InsertActivity(ctx context.Context, entry ActivityEntry) (int64, error) {
	var id int64
	err := db.Write(ctx, func(ctx context.Context, tx *sql.Tx) error {
		var insErr error
		id, insErr = InsertActivityTx(ctx, tx, entry)
		return insErr
	})
	return id, err
}

// AttachActivitySyncRunTx links previously inserted activity rows to a completed sync_history row.
func AttachActivitySyncRunTx(ctx context.Context, q Querier, syncRunID int64, activityIDs []int64) error {
	if len(activityIDs) == 0 {
		return nil
	}
	const chunkSize = 500
	for start := 0; start < len(activityIDs); start += chunkSize {
		end := min(start+chunkSize, len(activityIDs))
		chunk := activityIDs[start:end]

		placeholders := make([]string, len(chunk))
		args := make([]any, 0, len(chunk)+1)
		args = append(args, syncRunID)
		for i, id := range chunk {
			placeholders[i] = "?"
			args = append(args, id)
		}

		query := fmt.Sprintf(
			"UPDATE activity_history SET sync_run_id = ? WHERE id IN (%s);",
			strings.Join(placeholders, ","),
		)
		if _, err := q.ExecContext(ctx, query, args...); err != nil {
			return fmt.Errorf("storage: attach activity sync run: %w", err)
		}
	}
	return nil
}

func escapeLikePattern(s string) string {
	r := strings.NewReplacer(`\`, `\\`, `%`, `\%`, `_`, `\_`)
	return r.Replace(s)
}

// QueryActivityHistory returns paginated, newest-first Activity History records.
func (db *DB) QueryActivityHistory(ctx context.Context, query ActivityQuery) (ActivityPage, error) {
	page := query.Page
	if page <= 0 {
		page = 1
	}
	pageSize := query.PageSize
	if pageSize <= 0 {
		pageSize = DefaultActivityPageSize
	}
	if pageSize > MaxActivityPageSize {
		pageSize = MaxActivityPageSize
	}

	var conditions []string
	var args []any

	if ev := strings.ToUpper(strings.TrimSpace(query.EventType)); ev != "" {
		conditions = append(conditions, "event_type = ?")
		args = append(args, ev)
	}
	if target := strings.ToUpper(strings.TrimSpace(query.TargetService)); target != "" {
		conditions = append(conditions, "target_service = ?")
		args = append(args, target)
	}
	if search := strings.TrimSpace(query.Search); search != "" {
		pattern := "%" + escapeLikePattern(strings.ToLower(search)) + "%"
		if num, err := strconv.Atoi(search); err == nil && num > 0 {
			conditions = append(conditions, `(
				LOWER(title_romaji) LIKE ? ESCAPE '\'
				OR LOWER(COALESCE(title_english, '')) LIKE ? ESCAPE '\'
				OR LOWER(reason) LIKE ? ESCAPE '\'
				OR anilist_id = ?
				OR tvdb_id = ?
				OR tmdb_id = ?
			)`)
			args = append(args, pattern, pattern, pattern, num, num, num)
		} else {
			conditions = append(conditions, `(
				LOWER(title_romaji) LIKE ? ESCAPE '\'
				OR LOWER(COALESCE(title_english, '')) LIKE ? ESCAPE '\'
				OR LOWER(reason) LIKE ? ESCAPE '\'
			)`)
			args = append(args, pattern, pattern, pattern)
		}
	}

	whereClause := ""
	if len(conditions) > 0 {
		whereClause = "WHERE " + strings.Join(conditions, " AND ")
	}

	result := ActivityPage{
		Page:     page,
		PageSize: pageSize,
		Records:  []ActivityRecord{},
	}

	err := db.Read(ctx, func(ctx context.Context, q Querier) error {
		countSQL := "SELECT COUNT(*) FROM activity_history " + whereClause + ";"
		if err := q.QueryRowContext(ctx, countSQL, args...).Scan(&result.TotalRecords); err != nil {
			return fmt.Errorf("storage: count activity history: %w", err)
		}
		if result.TotalRecords == 0 {
			return nil
		}
		maxPage := (result.TotalRecords-1)/pageSize + 1
		if page > maxPage {
			return nil
		}

		offset := (page - 1) * pageSize
		selectSQL := fmt.Sprintf(`
			SELECT id, occurred_at, event_type, trigger_type, sync_run_id, anilist_id,
			       title_romaji, title_english, media_type, target_service,
			       tvdb_id, tmdb_id, servarr_id, reason, details_json
			FROM activity_history
			%s
			ORDER BY id DESC
			LIMIT ? OFFSET ?;
		`, whereClause)
		selectArgs := make([]any, 0, len(args)+2)
		selectArgs = append(selectArgs, args...)
		selectArgs = append(selectArgs, pageSize, offset)

		rows, err := q.QueryContext(ctx, selectSQL, selectArgs...)
		if err != nil {
			return fmt.Errorf("storage: query activity history: %w", err)
		}
		defer func() { _ = rows.Close() }()

		for rows.Next() {
			var (
				rec          ActivityRecord
				syncRunID    sql.NullInt64
				anilistID    sql.NullInt64
				titleEnglish sql.NullString
				tvdbID       sql.NullInt64
				tmdbID       sql.NullInt64
				servarrID    sql.NullInt64
				detailsJSON  sql.NullString
			)
			if err := rows.Scan(
				&rec.ID,
				&rec.OccurredAt,
				&rec.EventType,
				&rec.TriggerType,
				&syncRunID,
				&anilistID,
				&rec.TitleRomaji,
				&titleEnglish,
				&rec.MediaType,
				&rec.TargetService,
				&tvdbID,
				&tmdbID,
				&servarrID,
				&rec.Reason,
				&detailsJSON,
			); err != nil {
				return fmt.Errorf("storage: scan activity history: %w", err)
			}
			if syncRunID.Valid {
				v := syncRunID.Int64
				rec.SyncRunID = &v
			}
			if anilistID.Valid {
				v := int(anilistID.Int64)
				rec.AniListID = &v
			}
			if titleEnglish.Valid {
				rec.TitleEnglish = titleEnglish.String
			}
			if tvdbID.Valid {
				v := int(tvdbID.Int64)
				rec.TVDBID = &v
			}
			if tmdbID.Valid {
				v := int(tmdbID.Int64)
				rec.TMDBID = &v
			}
			if servarrID.Valid {
				v := int(servarrID.Int64)
				rec.ServarrID = &v
			}
			if detailsJSON.Valid && detailsJSON.String != "" {
				var details map[string]any
				if err := json.Unmarshal([]byte(detailsJSON.String), &details); err == nil {
					rec.Details = details
				}
			}
			result.Records = append(result.Records, rec)
		}
		return rows.Err()
	})
	if err != nil {
		return ActivityPage{}, err
	}
	return result, nil
}
