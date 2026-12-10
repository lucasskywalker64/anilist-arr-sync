// Package resolver provides a two-tier entity resolution pipeline linking AniList
// entries to TVDB and TMDb identifiers, diverting unmapped entries to the review queue.
package resolver

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"

	"github.com/lucasskywalker64/anilist-arr-sync/internal/anilist"
	"github.com/lucasskywalker64/anilist-arr-sync/internal/domain/router"
	"github.com/lucasskywalker64/anilist-arr-sync/internal/logging"
	"github.com/lucasskywalker64/anilist-arr-sync/internal/storage"
)

// Tier identifies which tier resolved a media entry.
type Tier int

const (
	// TierNone indicates the entry was not resolved by either tier.
	TierNone Tier = iota
	// TierOverride indicates resolution through Tier 1 local database overrides.
	TierOverride
	// TierFribb indicates resolution through Tier 2 cached Fribb community mappings.
	TierFribb
)

// String returns the string representation of the resolution tier.
func (t Tier) String() string {
	switch t {
	case TierOverride:
		return "OVERRIDE"
	case TierFribb:
		return "FRIBB"
	default:
		return "NONE"
	}
}

// Result encapsulates the outcome of resolving an AniList entry.
type Result struct {
	Resolved       bool
	Tier           Tier
	TargetService  string
	TargetID       int
	TVDBSeason     int
	EpisodeNumbers []int
	WholeSeason    bool
	TitleOverride  string
	Diverted       bool
	DivertReason   string
	ReviewID       int64
	NewlyQueued    bool
	ActivityID     int64
}

// Resolver coordinates two-tier entity resolution and review queue diversion.
type Resolver struct {
	db *storage.DB
}

// New creates a Resolver instance backed by the given database.
func New(db *storage.DB) *Resolver {
	return &Resolver{db: db}
}

// Resolve attempts to resolve an AniList media item across Tier 1 (mapping_overrides)
// and Tier 2 (fribb_entries), diverting unmapped entries into the review queue.
func (r *Resolver) Resolve(ctx context.Context, media anilist.Media) (*Result, error) {
	return r.resolve(ctx, media, true, "")
}

// ResolveWithTrigger resolves an AniList media item and, when newly diverted to the
// review queue, atomically records a QUEUED_FOR_REVIEW Activity History row in the same
// database transaction using activityTrigger.
func (r *Resolver) ResolveWithTrigger(ctx context.Context, media anilist.Media, activityTrigger string) (*Result, error) {
	return r.resolve(ctx, media, true, activityTrigger)
}

// ResolveForCleanup resolves existing mappings without queueing historical imports.
func (r *Resolver) ResolveForCleanup(ctx context.Context, media anilist.Media) (*Result, error) {
	return r.resolve(ctx, media, false, "")
}

func (r *Resolver) resolve(ctx context.Context, media anilist.Media, queueReview bool, activityTrigger string) (*Result, error) {
	normalizedFormat := router.MediaFormat(strings.ToUpper(strings.TrimSpace(media.Format)))
	decision := router.Route(normalizedFormat)
	if decision == router.RouteDiscard {
		return &Result{
			Resolved: false,
			Diverted: false,
		}, nil
	}

	var overrideMediaType sql.NullString
	var tvdbID, tmdbID sql.NullInt64
	var seasons, titleOverride sql.NullString
	var episodeNumbersJSON string
	var wholeSeason bool

	err := r.db.Read(ctx, func(ctx context.Context, q storage.Querier) error {
		row := q.QueryRowContext(ctx, `
			SELECT media_type, tvdb_id, tmdb_id, seasons, title_override, episode_numbers, whole_season
			FROM mapping_overrides
			WHERE anilist_id = ?;
		`, media.ID)
		return row.Scan(&overrideMediaType, &tvdbID, &tmdbID, &seasons, &titleOverride, &episodeNumbersJSON, &wholeSeason)
	})

	if err == nil {
		seasonNum := 1
		if seasons.Valid && seasons.String != "" {
			parts := strings.FieldsFunc(seasons.String, func(c rune) bool {
				return c == ',' || c == ' ' || c == ';'
			})
			if len(parts) > 0 {
				if parsed, parseErr := strconv.Atoi(parts[0]); parseErr == nil && parsed >= 0 {
					seasonNum = parsed
				}
			}
		}

		switch overrideMediaType.String {
		case "MOVIE":
			if tmdbID.Valid && tmdbID.Int64 > 0 {
				logging.Component("resolver").Debug("resolved via override", "anilistId", media.ID, "targetService", "RADARR", "targetId", tmdbID.Int64)
				return &Result{
					Resolved:      true,
					Tier:          TierOverride,
					TargetService: "RADARR",
					TargetID:      int(tmdbID.Int64),
					TVDBSeason:    seasonNum,
					TitleOverride: titleOverride.String,
				}, nil
			}
		case "SERIES":
			if tvdbID.Valid && tvdbID.Int64 > 0 {
				var episodeNumbers []int
				if err := json.Unmarshal([]byte(episodeNumbersJSON), &episodeNumbers); err != nil {
					return nil, fmt.Errorf("resolver: invalid override episodes: %w", err)
				}
				logging.Component("resolver").Debug("resolved via override", "anilistId", media.ID, "targetService", "SONARR", "targetId", tvdbID.Int64, "season", seasonNum)
				return &Result{
					Resolved:       true,
					Tier:           TierOverride,
					TargetService:  "SONARR",
					EpisodeNumbers: episodeNumbers,
					WholeSeason:    wholeSeason,
					TargetID:       int(tvdbID.Int64),
					TVDBSeason:     seasonNum,
					TitleOverride:  titleOverride.String,
				}, nil
			}
		}
	} else if !errors.Is(err, sql.ErrNoRows) {
		return nil, fmt.Errorf("resolver: query mapping_overrides failed: %w", err)
	}

	// Tier 2: Fribb community mappings (bypassed for specials to prevent inaccurate season 0 assignments)
	if normalizedFormat != router.FormatSpecial {
		var fribbTVDBID, fribbTMDBID sql.NullInt64
		var fribbSeason sql.NullInt64

		err = r.db.Read(ctx, func(ctx context.Context, q storage.Querier) error {
			row := q.QueryRowContext(ctx, `
				SELECT tvdb_id, tmdb_id, tvdb_season
				FROM fribb_entries
				WHERE anilist_id = ?;
			`, media.ID)
			return row.Scan(&fribbTVDBID, &fribbTMDBID, &fribbSeason)
		})

		if err == nil {
			season := 1
			if fribbSeason.Valid && fribbSeason.Int64 >= 0 {
				season = int(fribbSeason.Int64)
			}

			if decision == router.RouteRadarr {
				if fribbTMDBID.Valid && fribbTMDBID.Int64 > 0 {
					logging.Component("resolver").Debug("resolved via Fribb", "anilistId", media.ID, "targetService", "RADARR", "targetId", fribbTMDBID.Int64)
					return &Result{
						Resolved:      true,
						Tier:          TierFribb,
						TargetService: "RADARR",
						TargetID:      int(fribbTMDBID.Int64),
						TVDBSeason:    season,
					}, nil
				}
			} else {
				if fribbTVDBID.Valid && fribbTVDBID.Int64 > 0 {
					logging.Component("resolver").Debug("resolved via Fribb", "anilistId", media.ID, "targetService", "SONARR", "targetId", fribbTVDBID.Int64, "season", season)
					return &Result{
						Resolved:      true,
						Tier:          TierFribb,
						TargetService: "SONARR",
						TargetID:      int(fribbTVDBID.Int64),
						TVDBSeason:    season,
					}, nil
				}
			}
		} else if !errors.Is(err, sql.ErrNoRows) {
			return nil, fmt.Errorf("resolver: query fribb_entries failed: %w", err)
		}
	}

	// Unmapped: divert to review_queue
	if !queueReview {
		return &Result{}, nil
	}
	queueMediaType := "SERIES"
	if decision == router.RouteRadarr {
		queueMediaType = "MOVIE"
	}

	reason := "UNMAPPED"
	if normalizedFormat == router.FormatSpecial {
		reason = "SPECIAL_WITHOUT_MAPPING"
	}

	titleRomaji := media.Title.Romaji
	if titleRomaji == "" {
		titleRomaji = media.Title.UserPreferred
	}
	if titleRomaji == "" {
		titleRomaji = "Unknown"
	}

	var titleEnglish *string
	if media.Title.English != "" {
		titleEnglish = &media.Title.English
	}

	posterURL := media.CoverImageURL()
	countryOfOrigin := strings.ToUpper(strings.TrimSpace(media.CountryOfOrigin))

	var reviewID int64
	var newlyQueued bool
	var activityID int64
	err = r.db.Write(ctx, func(ctx context.Context, tx *sql.Tx) error {
		var exists int
		checkErr := tx.QueryRowContext(ctx, `
			SELECT 1 FROM review_queue
			WHERE anilist_id = ? AND status = 'PENDING'
			LIMIT 1;
		`, media.ID).Scan(&exists)
		if checkErr == nil {
			if countryOfOrigin != "" {
				_, updErr := tx.ExecContext(ctx, `
					UPDATE review_queue
					SET country_of_origin = ?
					WHERE anilist_id = ? AND status = 'PENDING' AND country_of_origin = '';
				`, countryOfOrigin, media.ID)
				return updErr
			}
			return nil
		} else if !errors.Is(checkErr, sql.ErrNoRows) {
			return checkErr
		}

		res, writeErr := tx.ExecContext(ctx, `
			INSERT INTO review_queue (
				anilist_id, media_type, title_romaji, title_english,
				release_year, poster_url, candidates_json, reason, status, country_of_origin
			)
			VALUES (?, ?, ?, ?, ?, ?, '[]', ?, 'PENDING', ?);
		`, media.ID, queueMediaType, titleRomaji, titleEnglish, media.StartDate.Year, posterURL, reason, countryOfOrigin)
		if writeErr != nil {
			return writeErr
		}
		newlyQueued = true
		if id, idErr := res.LastInsertId(); idErr == nil {
			reviewID = id
		}
		if activityTrigger != "" {
			details := map[string]any{
				"queueReason": reason,
			}
			if reviewID > 0 {
				details["reviewId"] = reviewID
			}
			var alID *int
			if media.ID > 0 {
				v := media.ID
				alID = &v
			}
			actID, actErr := storage.InsertActivityTx(ctx, tx, storage.ActivityEntry{
				EventType:    storage.ActivityEventQueuedForReview,
				TriggerType:  activityTrigger,
				AniListID:    alID,
				TitleRomaji:  titleRomaji,
				TitleEnglish: media.Title.English,
				MediaType:    queueMediaType,
				Reason:       fmt.Sprintf("Queued for review (%s)", reason),
				Details:      details,
			})
			if actErr != nil {
				return actErr
			}
			activityID = actID
		}
		return nil
	})
	if err != nil {
		return nil, fmt.Errorf("resolver: failed to divert to review_queue: %w", err)
	}
	logging.Component("resolver").Debug("diverted unmapped title to review queue", "anilistId", media.ID, "mediaType", queueMediaType, "reason", reason)

	return &Result{
		Resolved:     false,
		Diverted:     true,
		DivertReason: reason,
		ReviewID:     reviewID,
		NewlyQueued:  newlyQueued,
		ActivityID:   activityID,
	}, nil
}
