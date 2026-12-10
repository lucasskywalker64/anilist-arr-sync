package server

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"net/http"
	"strconv"
	"strings"

	"github.com/lucasskywalker64/anilist-arr-sync/internal/logging"
	"github.com/lucasskywalker64/anilist-arr-sync/internal/storage"
)

func (s *Server) handleListActivityHistory(w http.ResponseWriter, r *http.Request) {
	if s.db == nil {
		s.writeJSONError(w, http.StatusInternalServerError, "database not configured")
		return
	}

	q := storage.ActivityQuery{
		Page:     1,
		PageSize: storage.DefaultActivityPageSize,
		Search:   strings.TrimSpace(r.URL.Query().Get("search")),
	}
	if rawPage := strings.TrimSpace(r.URL.Query().Get("page")); rawPage != "" {
		p, err := strconv.Atoi(rawPage)
		if err != nil || p < 1 {
			s.writeJSONError(w, http.StatusBadRequest, "page must be a positive integer")
			return
		}
		q.Page = p
	}
	if rawSize := strings.TrimSpace(r.URL.Query().Get("pageSize")); rawSize != "" {
		ps, err := strconv.Atoi(rawSize)
		if err != nil || ps < 1 {
			s.writeJSONError(w, http.StatusBadRequest, "pageSize must be a positive integer")
			return
		}
		q.PageSize = ps
	}
	if rawEvent := strings.TrimSpace(r.URL.Query().Get("eventType")); rawEvent != "" {
		ev, ok := storage.ParseActivityEventType(rawEvent)
		if !ok {
			s.writeJSONError(w, http.StatusBadRequest, "invalid eventType")
			return
		}
		q.EventType = ev
	}
	if rawTarget := strings.TrimSpace(r.URL.Query().Get("target")); rawTarget != "" {
		target, ok := storage.ParseActivityTarget(rawTarget)
		if !ok {
			s.writeJSONError(w, http.StatusBadRequest, "target must be SONARR, RADARR, or NONE")
			return
		}
		q.TargetService = target
	}

	page, err := s.db.QueryActivityHistory(r.Context(), q)
	if err != nil {
		logging.Component("server").Error("query activity history failed", "err", err)
		s.writeJSONError(w, http.StatusInternalServerError, "failed to query activity history")
		return
	}

	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusOK)
	_ = json.NewEncoder(w).Encode(page)
}

type syncedMediaMeta struct {
	TitleRomaji   string
	TitleEnglish  string
	MediaType     string
	TargetService string
	TVDBID        *int
	TMDBID        *int
}

func lookupSyncedMediaMeta(ctx context.Context, q storage.Querier, anilistID int) syncedMediaMeta {
	var (
		romaji, english, mediaType, target sql.NullString
		tvdb, tmdb                         sql.NullInt64
	)
	err := q.QueryRowContext(ctx, `
		SELECT title_romaji, title_english, media_type, target_service, tvdb_id, tmdb_id
		FROM synced_media
		WHERE anilist_id = ?
		LIMIT 1;
	`, anilistID).Scan(&romaji, &english, &mediaType, &target, &tvdb, &tmdb)
	if err != nil {
		return syncedMediaMeta{}
	}
	meta := syncedMediaMeta{
		TitleRomaji:   strings.TrimSpace(romaji.String),
		TitleEnglish:  strings.TrimSpace(english.String),
		MediaType:     strings.ToUpper(strings.TrimSpace(mediaType.String)),
		TargetService: strings.ToUpper(strings.TrimSpace(target.String)),
	}
	if tvdb.Valid && tvdb.Int64 > 0 {
		v := int(tvdb.Int64)
		meta.TVDBID = &v
	}
	if tmdb.Valid && tmdb.Int64 > 0 {
		v := int(tmdb.Int64)
		meta.TMDBID = &v
	}
	return meta
}

func buildOverrideActivityEntry(
	eventType string,
	anilistID int,
	meta syncedMediaMeta,
	mediaType string,
	tvdbID *int,
	tmdbID *int,
	seasons string,
	episodes []int,
	titleOverride string,
	reason string,
) storage.ActivityEntry {
	titleRomaji := meta.TitleRomaji
	if titleRomaji == "" {
		titleRomaji = strings.TrimSpace(titleOverride)
	}
	if titleRomaji == "" {
		titleRomaji = fmt.Sprintf("AniList #%d", anilistID)
	}
	details := map[string]any{
		"mediaType": mediaType,
	}
	var tvdbPtr, tmdbPtr *int
	if tvdbID != nil && *tvdbID > 0 {
		v := *tvdbID
		tvdbPtr = &v
		details["tvdbId"] = v
	}
	if tmdbID != nil && *tmdbID > 0 {
		v := *tmdbID
		tmdbPtr = &v
		details["tmdbId"] = v
	}
	if mediaType == "SERIES" {
		if seasons != "" {
			details["seasons"] = seasons
		}
		if len(episodes) > 0 {
			details["episodes"] = episodes
		}
	}
	if trimmed := strings.TrimSpace(titleOverride); trimmed != "" {
		details["titleOverride"] = trimmed
	}
	alID := anilistID
	return storage.ActivityEntry{
		EventType:    eventType,
		TriggerType:  storage.ActivityTriggerUser,
		AniListID:    &alID,
		TitleRomaji:  titleRomaji,
		TitleEnglish: meta.TitleEnglish,
		MediaType:    mediaType,
		TVDBID:       tvdbPtr,
		TMDBID:       tmdbPtr,
		Reason:       reason,
		Details:      details,
	}
}
