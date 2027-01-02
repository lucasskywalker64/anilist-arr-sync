package server

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"math"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/lucasskywalker64/anilist-arr-sync/internal/backup"
	"github.com/lucasskywalker64/anilist-arr-sync/internal/config"
	"github.com/lucasskywalker64/anilist-arr-sync/internal/diagnostics"
	"github.com/lucasskywalker64/anilist-arr-sync/internal/logging"
	"github.com/lucasskywalker64/anilist-arr-sync/internal/orchestrator"
	"github.com/lucasskywalker64/anilist-arr-sync/internal/servarr"
	"github.com/lucasskywalker64/anilist-arr-sync/internal/storage"
)

var errMissingInitialCredentials = errors.New("both username and password are required when creating initial user")

// MappingOverride represents a row in mapping_overrides table.
type MappingOverride struct {
	AniListID      int       `json:"anilistId"`
	MediaType      string    `json:"mediaType"`
	TVDBID         *int      `json:"tvdbId,omitempty"`
	TMDBID         *int      `json:"tmdbId,omitempty"`
	Seasons        string    `json:"seasons"`
	EpisodeNumbers []int     `json:"episodeNumbers,omitempty"`
	TitleOverride  *string   `json:"titleOverride,omitempty"`
	CreatedAt      time.Time `json:"createdAt"`
	UpdatedAt      time.Time `json:"updatedAt"`
}

type createOverrideRequest struct {
	AniListID      int    `json:"anilistId"`
	MediaType      string `json:"mediaType"`
	TVDBID         *int   `json:"tvdbId"`
	TMDBID         *int   `json:"tmdbId"`
	Seasons        string `json:"seasons"`
	EpisodeNumbers []int  `json:"episodeNumbers"`
	TitleOverride  string `json:"titleOverride"`
}

// handleListOverrides returns all custom mapping overrides.
func (s *Server) handleListOverrides(w http.ResponseWriter, r *http.Request) {
	if s.db == nil {
		s.writeJSONError(w, http.StatusInternalServerError, "database not configured")
		return
	}

	var list []MappingOverride
	err := s.db.Read(r.Context(), func(ctx context.Context, q storage.Querier) error {
		rows, err := q.QueryContext(ctx, `
			SELECT anilist_id, media_type, tvdb_id, tmdb_id, seasons, title_override, created_at, updated_at, episode_numbers
			FROM mapping_overrides
			ORDER BY anilist_id ASC;
		`)
		if err != nil {
			return err
		}
		defer func() { _ = rows.Close() }()

		for rows.Next() {
			var o MappingOverride
			var tvdb, tmdb sql.NullInt64
			var title sql.NullString
			var episodeNumbersJSON string
			if scanErr := rows.Scan(
				&o.AniListID, &o.MediaType, &tvdb, &tmdb, &o.Seasons, &title, &o.CreatedAt, &o.UpdatedAt, &episodeNumbersJSON,
			); scanErr != nil {
				return scanErr
			}
			if tvdb.Valid {
				v := int(tvdb.Int64)
				o.TVDBID = &v
			}
			if err := json.Unmarshal([]byte(episodeNumbersJSON), &o.EpisodeNumbers); err != nil {
				return err
			}
			if tmdb.Valid {
				v := int(tmdb.Int64)
				o.TMDBID = &v
			}
			if title.Valid {
				o.TitleOverride = &title.String
			}
			list = append(list, o)
		}
		return rows.Err()
	})
	if err != nil {
		logging.Component("server").Error("query overrides failed", "err", err)
		s.writeJSONError(w, http.StatusInternalServerError, "query overrides failed")
		return
	}

	if list == nil {
		list = []MappingOverride{}
	}

	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusOK)
	_ = json.NewEncoder(w).Encode(list)
}

// handleCreateOverride inserts or updates a mapping override.
func (s *Server) handleCreateOverride(w http.ResponseWriter, r *http.Request) {
	if s.db == nil {
		s.writeJSONError(w, http.StatusInternalServerError, "database not configured")
		return
	}

	var req createOverrideRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		s.writeJSONError(w, http.StatusBadRequest, "invalid request body")
		return
	}

	if req.AniListID <= 0 {
		s.writeJSONError(w, http.StatusBadRequest, "anilistId must be positive integer")
		return
	}

	req.MediaType = strings.ToUpper(strings.TrimSpace(req.MediaType))
	if req.MediaType != "MOVIE" && req.MediaType != "SERIES" {
		s.writeJSONError(w, http.StatusBadRequest, "mediaType must be MOVIE or SERIES")
		return
	}

	seasons := strings.TrimSpace(req.Seasons)
	if seasons == "" {
		seasons = "1"
	}
	if err := validateEpisodeOverride(req.MediaType, seasons, req.EpisodeNumbers); err != nil {
		s.writeJSONError(w, http.StatusBadRequest, err.Error())
		return
	}
	if len(req.EpisodeNumbers) > 0 && (req.TVDBID == nil || *req.TVDBID <= 0) {
		s.writeJSONError(w, http.StatusBadRequest, "tvdbId is required for SERIES")
		return
	}
	sort.Ints(req.EpisodeNumbers)
	if req.EpisodeNumbers == nil {
		req.EpisodeNumbers = []int{}
	}
	episodeNumbersJSON, _ := json.Marshal(req.EpisodeNumbers)

	var titleVal any
	if trimmed := strings.TrimSpace(req.TitleOverride); trimmed != "" {
		titleVal = trimmed
	}

	err := s.db.Write(r.Context(), func(ctx context.Context, tx *sql.Tx) error {
		var existing int
		updated := tx.QueryRowContext(ctx, "SELECT 1 FROM mapping_overrides WHERE anilist_id = ?;", req.AniListID).Scan(&existing) == nil

		_, execErr := tx.ExecContext(ctx, `
			INSERT INTO mapping_overrides (
				anilist_id, media_type, tvdb_id, tmdb_id, seasons, title_override, episode_numbers, updated_at
			)
			VALUES (?, ?, ?, ?, ?, ?, ?, CURRENT_TIMESTAMP)
			ON CONFLICT(anilist_id) DO UPDATE SET
				media_type = excluded.media_type,
				tvdb_id = excluded.tvdb_id,
				tmdb_id = excluded.tmdb_id,
				seasons = excluded.seasons,
				episode_numbers = excluded.episode_numbers,
				whole_season = CASE WHEN mapping_overrides.media_type = excluded.media_type AND mapping_overrides.tvdb_id = excluded.tvdb_id AND mapping_overrides.seasons = excluded.seasons AND excluded.episode_numbers = '[]' THEN mapping_overrides.whole_season ELSE 0 END,
				title_override = excluded.title_override,
				updated_at = CURRENT_TIMESTAMP;
		`, req.AniListID, req.MediaType, req.TVDBID, req.TMDBID, seasons, titleVal, string(episodeNumbersJSON))
		if execErr != nil {
			return execErr
		}
		if _, execErr = tx.ExecContext(ctx, "UPDATE synced_media SET arr_title = ? WHERE anilist_id = ?;", titleVal, req.AniListID); execErr != nil {
			return execErr
		}

		meta := lookupSyncedMediaMeta(ctx, tx, req.AniListID)
		reason := fmt.Sprintf("Created mapping override (%s)", req.MediaType)
		if updated {
			reason = fmt.Sprintf("Updated mapping override (%s)", req.MediaType)
		}
		entry := buildOverrideActivityEntry(
			storage.ActivityEventOverrideSaved,
			req.AniListID,
			meta,
			req.MediaType,
			req.TVDBID,
			req.TMDBID,
			seasons,
			req.EpisodeNumbers,
			req.TitleOverride,
			reason,
		)
		entry.Details["updated"] = updated
		_, actErr := storage.InsertActivityTx(ctx, tx, entry)
		return actErr
	})
	if err != nil {
		logging.Component("server").Error("save override failed", "anilistId", req.AniListID, "err", err)
		s.writeJSONError(w, http.StatusInternalServerError, "save override failed")
		return
	}

	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusCreated)
	_ = json.NewEncoder(w).Encode(map[string]any{
		"status":    "ok",
		"anilistId": req.AniListID,
	})
}

// handleDeleteOverride removes a mapping override by AniList ID.
func (s *Server) handleDeleteOverride(w http.ResponseWriter, r *http.Request) {
	if s.db == nil {
		s.writeJSONError(w, http.StatusInternalServerError, "database not configured")
		return
	}

	idStr := r.PathValue("id")
	id, err := strconv.Atoi(idStr)
	if err != nil || id <= 0 {
		s.writeJSONError(w, http.StatusBadRequest, "invalid anilist id")
		return
	}

	err = s.db.Write(r.Context(), func(ctx context.Context, tx *sql.Tx) error {
		var (
			mediaType, seasons string
			tvdbID, tmdbID     sql.NullInt64
			titleOverride      sql.NullString
			episodeNumbersJSON sql.NullString
		)
		hadExisting := tx.QueryRowContext(ctx, `
			SELECT media_type, tvdb_id, tmdb_id, COALESCE(seasons, ''), title_override, episode_numbers
			FROM mapping_overrides
			WHERE anilist_id = ?;
		`, id).Scan(&mediaType, &tvdbID, &tmdbID, &seasons, &titleOverride, &episodeNumbersJSON) == nil

		res, execErr := tx.ExecContext(ctx, "DELETE FROM mapping_overrides WHERE anilist_id = ?;", id)
		if execErr != nil {
			return execErr
		}
		if _, execErr = tx.ExecContext(ctx, "UPDATE synced_media SET arr_title = NULL WHERE anilist_id = ?;", id); execErr != nil {
			return execErr
		}

		rowsAffected, _ := res.RowsAffected()
		if !hadExisting || rowsAffected == 0 {
			return nil
		}

		meta := lookupSyncedMediaMeta(ctx, tx, id)
		var tvdbPtr, tmdbPtr *int
		if tvdbID.Valid && tvdbID.Int64 > 0 {
			v := int(tvdbID.Int64)
			tvdbPtr = &v
		}
		if tmdbID.Valid && tmdbID.Int64 > 0 {
			v := int(tmdbID.Int64)
			tmdbPtr = &v
		}
		var eps []int
		if episodeNumbersJSON.Valid && episodeNumbersJSON.String != "" && episodeNumbersJSON.String != "[]" {
			_ = json.Unmarshal([]byte(episodeNumbersJSON.String), &eps)
		}
		entry := buildOverrideActivityEntry(
			storage.ActivityEventOverrideDeleted,
			id,
			meta,
			mediaType,
			tvdbPtr,
			tmdbPtr,
			seasons,
			eps,
			titleOverride.String,
			fmt.Sprintf("Deleted mapping override (%s)", mediaType),
		)
		_, actErr := storage.InsertActivityTx(ctx, tx, entry)
		return actErr
	})
	if err != nil {
		logging.Component("server").Error("delete override failed", "anilistId", id, "err", err)
		s.writeJSONError(w, http.StatusInternalServerError, "delete override failed")
		return
	}

	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusOK)
	_ = json.NewEncoder(w).Encode(map[string]any{
		"status":    "deleted",
		"anilistId": id,
	})
}

// requiresRestart compares saved settings with active settings. The caller holds cfgMu.
func (s *Server) requiresRestart(next config.Config) bool {
	listenerNext := s.listenerConfig(next)
	running := s.runtimeCfg
	return (s.boundPort != listenerNext.Port) ||
		(s.boundBindAddress != listenerNext.BindAddress) ||
		(s.boundURLBase != next.URLBase) ||
		(s.boundEnableSsl != next.EnableSsl) ||
		(s.boundSslPort != next.SslPort) ||
		(running.SslCertPath != next.SslCertPath) || (running.SslKeyPath != next.SslKeyPath) ||
		(running.DatabasePath != next.DatabasePath) ||
		(running.UseProxy != next.UseProxy) || (running.ProxyType != next.ProxyType) ||
		(running.ProxyHostname != next.ProxyHostname) || (running.ProxyPort != next.ProxyPort) ||
		(running.ProxyUsername != next.ProxyUsername) || (running.ProxyPassword != next.ProxyPassword) ||
		(running.ProxyIgnoredAddresses != next.ProxyIgnoredAddresses) ||
		(running.ProxyBypassLocalAddresses != next.ProxyBypassLocalAddresses)
}

// handleGetConfig returns the sanitized runtime configuration.
func (s *Server) handleGetConfig(w http.ResponseWriter, r *http.Request) {
	s.cfgMu.RLock()
	sanitized := s.cfg.Clone().EffectiveUpdateConfig()
	restartRequired := s.requiresRestart(sanitized)
	s.cfgMu.RUnlock()
	if sanitized.RadarrAPIKey != "" {
		sanitized.RadarrAPIKey = "******"
	}
	if sanitized.SonarrAPIKey != "" {
		sanitized.SonarrAPIKey = "******"
	}
	if sanitized.ProxyPassword != "" {
		sanitized.ProxyPassword = "******"
	}

	var adminUsername string
	if s.db != nil {
		_ = s.db.Read(r.Context(), func(ctx context.Context, q storage.Querier) error {
			return q.QueryRowContext(ctx, "SELECT username FROM users ORDER BY id ASC LIMIT 1;").Scan(&adminUsername)
		})
	}

	radarrOverrides := sanitized.RadarrQualityProfileOverrides
	if radarrOverrides == nil {
		radarrOverrides = config.CountryQualityProfiles{}
	}
	sonarrOverrides := sanitized.SonarrQualityProfileOverrides
	if sonarrOverrides == nil {
		sonarrOverrides = config.CountryQualityProfiles{}
	}

	if canonical, ok := logging.CanonicalLevel(sanitized.LogLevel); ok {
		sanitized.LogLevel = canonical
	}
	if canonical, ok := logging.CanonicalLevel(sanitized.ConsoleLogLevel); ok {
		sanitized.ConsoleLogLevel = canonical
	}

	// serialize to JSON map
	m := map[string]any{
		"bindAddress":                   sanitized.BindAddress,
		"port":                          sanitized.Port,
		"urlBase":                       sanitized.URLBase,
		"allowedHosts":                  sanitized.AllowedHosts,
		"applicationUrl":                sanitized.ApplicationURL,
		"enableSsl":                     sanitized.EnableSsl,
		"sslPort":                       sanitized.SslPort,
		"authenticationMethod":          sanitized.AuthenticationMethod,
		"authenticationRequired":        sanitized.AuthenticationRequired,
		"trustedNetworks":               sanitized.TrustedNetworks,
		"apiKey":                        sanitized.APIKey,
		"username":                      adminUsername,
		"useProxy":                      sanitized.UseProxy,
		"proxyType":                     sanitized.ProxyType,
		"proxyHostname":                 sanitized.ProxyHostname,
		"proxyPort":                     sanitized.ProxyPort,
		"proxyUsername":                 sanitized.ProxyUsername,
		"proxyPassword":                 sanitized.ProxyPassword,
		"proxyIgnoredAddresses":         sanitized.ProxyIgnoredAddresses,
		"proxyBypassLocalAddresses":     sanitized.ProxyBypassLocalAddresses,
		"logLevel":                      sanitized.LogLevel,
		"consoleLogLevel":               sanitized.ConsoleLogLevel,
		"logSizeLimit":                  sanitized.LogSizeLimit,
		"logRotate":                     sanitized.LogRotate,
		"instanceName":                  sanitized.InstanceName,
		"wizardCompleted":               sanitized.WizardCompleted,
		"restartRequired":               restartRequired,
		"updateBranch":                  sanitized.UpdateBranch,
		"updateAutomatically":           sanitized.UpdateAutomatically,
		"updateMechanism":               sanitized.UpdateMechanism,
		"backupFolder":                  sanitized.BackupFolder,
		"backupInterval":                sanitized.BackupInterval,
		"backupRetention":               sanitized.BackupRetention,
		"databasePath":                  sanitized.DatabasePath,
		"aniListUsername":               sanitized.AniListUsername,
		"aniListTvStatus":               sanitized.AniListTvStatus,
		"aniListMovieStatus":            sanitized.AniListMovieStatus,
		"radarrUrl":                     sanitized.RadarrURL,
		"radarrApiKey":                  sanitized.RadarrAPIKey,
		"radarrQualityProfileId":        sanitized.RadarrQualityProfileID,
		"radarrQualityProfileOverrides": radarrOverrides,
		"radarrRootFolderPath":          sanitized.RadarrRootFolderPath,
		"radarrMonitorOnAdd":            sanitized.RadarrMonitorOnAdd,
		"radarrSearchOnAdd":             sanitized.RadarrSearchOnAdd,
		"sonarrUrl":                     sanitized.SonarrURL,
		"sonarrApiKey":                  sanitized.SonarrAPIKey,
		"sonarrQualityProfileId":        sanitized.SonarrQualityProfileID,
		"sonarrQualityProfileOverrides": sonarrOverrides,
		"sonarrRootFolderPath":          sanitized.SonarrRootFolderPath,
		"sonarrMonitorOnAdd":            sanitized.SonarrMonitorOnAdd,
		"sonarrSearchOnAdd":             sanitized.SonarrSearchOnAdd,
		"tagName":                       sanitized.TagName,
		"syncIntervalHours":             sanitized.SyncIntervalHours,
		"dateToleranceDays":             sanitized.DateToleranceDays,
		"confidenceThreshold":           sanitized.ConfidenceThreshold,
		"unmonitorDropped":              sanitized.UnmonitorDropped,
		"unmonitorCompleted":            sanitized.UnmonitorCompleted,
		"deleteDropped":                 sanitized.DeleteDropped,
		"deleteCompleted":               sanitized.DeleteCompleted,
		"unmonitorWatched":              sanitized.UnmonitorWatched,
		"deleteWatched":                 sanitized.DeleteWatched,
		"deleteGraceMinutes":            sanitized.DeleteGraceMinutes,
		"dryRunMode":                    sanitized.DryRunMode,
	}

	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusOK)
	_ = json.NewEncoder(w).Encode(m)
}

// handleUpdateConfig validates, persists, and hot-reloads configuration changes.
func (s *Server) handleUpdateConfig(w http.ResponseWriter, r *http.Request) {
	s.updateMu.Lock()
	defer s.updateMu.Unlock()
	if s.updatePending {
		s.writeJSONError(w, http.StatusConflict, "settings cannot change during an update handoff")
		return
	}
	var updates map[string]any
	if err := json.NewDecoder(r.Body).Decode(&updates); err != nil {
		s.writeJSONError(w, http.StatusBadRequest, "invalid request body")
		return
	}

	var newUsername, newPassword string
	hasUsernameUpdate := false
	hasPasswordUpdate := false

	s.cfgMu.Lock()
	defer s.cfgMu.Unlock()

	next := *s.cfg.Clone()
	effectiveMechanism := config.EffectiveUpdateMechanism(next.UpdateMechanism)
	completingSetup := false
	hasDryRunMode := false
	var legacyDryRunMode *bool

	// Apply known fields to copy
	for key, v := range updates {
		k := strings.ToLower(key)
		switch k {
		case "bindaddress":
			if str, ok := v.(string); ok {
				next.BindAddress = str
			}
		case "port":
			if num, ok := v.(float64); ok {
				next.Port = int(num)
			}
		case "urlbase":
			if str, ok := v.(string); ok {
				next.URLBase = str
			}
		case "allowedhosts":
			if str, ok := v.(string); ok {
				next.AllowedHosts = str
			}
		case "applicationurl":
			if str, ok := v.(string); ok {
				next.ApplicationURL = str
			}
		case "enablessl":
			if b, ok := v.(bool); ok {
				next.EnableSsl = b
			}
		case "sslport":
			if num, ok := v.(float64); ok {
				next.SslPort = int(num)
			}
		case "authenticationmethod":
			if str, ok := v.(string); ok {
				next.AuthenticationMethod = str
			}
		case "authenticationrequired":
			if str, ok := v.(string); ok {
				next.AuthenticationRequired = str
			}
		case "trustednetworks":
			if str, ok := v.(string); ok {
				next.TrustedNetworks = str
			}
		case "apikey":
			if str, ok := v.(string); ok && str != "" && str != "******" {
				next.APIKey = str
			}
		case "username":
			if str, ok := v.(string); ok && strings.TrimSpace(str) != "" {
				newUsername = strings.TrimSpace(str)
				hasUsernameUpdate = true
			}
		case "password":
			if str, ok := v.(string); ok && strings.TrimSpace(str) != "" {
				newPassword = str
				hasPasswordUpdate = true
			}
		case "useproxy":
			if b, ok := v.(bool); ok {
				next.UseProxy = b
			}
		case "proxytype":
			if str, ok := v.(string); ok {
				next.ProxyType = str
			}
		case "proxyhostname":
			if str, ok := v.(string); ok {
				next.ProxyHostname = str
			}
		case "proxyport":
			if num, ok := v.(float64); ok {
				next.ProxyPort = int(num)
			}
		case "proxyusername":
			if str, ok := v.(string); ok {
				next.ProxyUsername = str
			}
		case "proxypassword":
			if str, ok := v.(string); ok && str != "******" {
				next.ProxyPassword = str
			}
		case "proxyignoredaddresses":
			if str, ok := v.(string); ok {
				next.ProxyIgnoredAddresses = str
			}
		case "proxybypasslocaladdresses":
			if b, ok := v.(bool); ok {
				next.ProxyBypassLocalAddresses = b
			}
		case "loglevel":
			if str, ok := v.(string); ok {
				next.LogLevel = str
			}
		case "consoleloglevel":
			if str, ok := v.(string); ok {
				next.ConsoleLogLevel = str
			}
		case "logsizelimit":
			num, ok := v.(float64)
			if !ok || math.Trunc(num) != num {
				s.writeJSONError(w, http.StatusBadRequest, "log size limit must be a whole number of MB")
				return
			}
			next.LogSizeLimit = int(num)
		case "logrotate":
			num, ok := v.(float64)
			if !ok || math.Trunc(num) != num {
				s.writeJSONError(w, http.StatusBadRequest, "log rotate count must be a whole integer")
				return
			}
			next.LogRotate = int(num)
		case "instancename":
			if str, ok := v.(string); ok {
				next.InstanceName = str
			}
		case "updatebranch":
			if str, ok := v.(string); ok {
				next.UpdateBranch = str
			}
		case "updateautomatically":
			if b, ok := v.(bool); ok {
				if b && effectiveMechanism != config.UpdateMechanismBuiltIn {
					s.writeJSONError(w, http.StatusBadRequest, "automatic updates cannot be enabled when update mechanism is Docker")
					return
				}
				next.UpdateAutomatically = b
			}
		case "updatemechanism":
			str, ok := v.(string)
			if !ok || !strings.EqualFold(str, effectiveMechanism) {
				s.writeJSONError(w, http.StatusBadRequest, "update mechanism is determined by the deployment environment and cannot be changed")
				return
			}
		case "backupfolder":
			if str, ok := v.(string); ok {
				next.BackupFolder = str
			}
		case "backupinterval":
			if num, ok := v.(float64); ok {
				next.BackupInterval = int(num)
			}
		case "backupretention":
			if num, ok := v.(float64); ok {
				next.BackupRetention = int(num)
			}
		case "syncintervalhours":
			num, ok := v.(float64)
			if !ok || float64(int(num)) != num {
				s.writeJSONError(w, http.StatusBadRequest, "sync interval must be a whole number of hours")
				return
			}
			next.SyncIntervalHours = int(num)
		case "datetolerancedays":
			if num, ok := v.(float64); ok {
				next.DateToleranceDays = int(num)
			}
		case "confidencethreshold":
			if num, ok := v.(float64); ok {
				next.ConfidenceThreshold = num
			}
		case "unmonitordropped":
			if b, ok := v.(bool); ok {
				next.UnmonitorDropped = b
			}
		case "unmonitorcompleted":
			if b, ok := v.(bool); ok {
				next.UnmonitorCompleted = b
			}
		case "deletedropped":
			if b, ok := v.(bool); ok {
				next.DeleteDropped = b
			}
		case "deletecompleted":
			if b, ok := v.(bool); ok {
				next.DeleteCompleted = b
			}
		case "unmonitorwatched":
			if b, ok := v.(bool); ok {
				next.UnmonitorWatched = b
			}
		case "deletewatched":
			if b, ok := v.(bool); ok {
				next.DeleteWatched = b
			}
		case "deletegraceminutes":
			num, ok := v.(float64)
			if !ok || float64(int(num)) != num {
				s.writeJSONError(w, http.StatusBadRequest, "delete grace period must be a whole number of minutes")
				return
			}
			next.DeleteGraceMinutes = int(num)
		case "dryrunmode":
			if b, ok := v.(bool); ok {
				next.DryRunMode = b
				hasDryRunMode = true
			}
		case "firstrundryrun":
			if b, ok := v.(bool); ok {
				val := b
				legacyDryRunMode = &val
			}
		case "wizardcompleted":
			if b, ok := v.(bool); ok && b {
				next.WizardCompleted = true
				completingSetup = true
			}
		case "sonarrmonitoronadd":
			if b, ok := v.(bool); ok {
				next.SonarrMonitorOnAdd = b
			}
		case "radarrmonitoronadd":
			if b, ok := v.(bool); ok {
				next.RadarrMonitorOnAdd = b
			}
		case "sonarrsearchonadd":
			if b, ok := v.(bool); ok {
				next.SonarrSearchOnAdd = b
			}
		case "radarrsearchonadd":
			if b, ok := v.(bool); ok {
				next.RadarrSearchOnAdd = b
			}
		case "sonarrqualityprofileid", "radarrqualityprofileid":
			num, ok := v.(float64)
			if !ok || num < 0 || float64(int(num)) != num {
				s.writeJSONError(w, http.StatusBadRequest, "quality profile ID must be a non-negative integer")
				return
			}
			if k == "sonarrqualityprofileid" {
				next.SonarrQualityProfileID = int(num)
			} else {
				next.RadarrQualityProfileID = int(num)
			}
		case "sonarrqualityprofileoverrides", "radarrqualityprofileoverrides":
			overrides, err := parseQualityProfileOverridesJSON(v)
			if err != nil {
				s.writeJSONError(w, http.StatusBadRequest, err.Error())
				return
			}
			if k == "sonarrqualityprofileoverrides" {
				next.SonarrQualityProfileOverrides = overrides
			} else {
				next.RadarrQualityProfileOverrides = overrides
			}
		case "sonarrrootfolderpath":
			if str, ok := v.(string); ok {
				next.SonarrRootFolderPath = str
			}
		case "radarrrootfolderpath":
			if str, ok := v.(string); ok {
				next.RadarrRootFolderPath = str
			}
		case "tagname":
			if str, ok := v.(string); ok {
				next.TagName = str
			}
		case "anilistusername":
			if str, ok := v.(string); ok {
				next.AniListUsername = str
			}
		case "anilisttvstatus":
			if str, ok := v.(string); ok {
				next.AniListTvStatus = str
			}
		case "anilistmoviestatus":
			if str, ok := v.(string); ok {
				next.AniListMovieStatus = str
			}
		case "radarrurl":
			if str, ok := v.(string); ok {
				next.RadarrURL = str
			}
		case "sonarrurl":
			if str, ok := v.(string); ok {
				next.SonarrURL = str
			}
		case "radarrapikey":
			if str, ok := v.(string); ok && str != "******" {
				next.RadarrAPIKey = str
			}
		case "sonarrapikey":
			if str, ok := v.(string); ok && str != "******" {
				next.SonarrAPIKey = str
			}
		}
	}

	if !hasDryRunMode && legacyDryRunMode != nil {
		next.DryRunMode = *legacyDryRunMode
	}

	if effectiveMechanism != config.UpdateMechanismBuiltIn {
		next.UpdateAutomatically = false
	}

	if completingSetup {
		if err := validateOnboardingConfig(next); err != nil {
			s.writeJSONError(w, http.StatusBadRequest, err.Error())
			return
		}
	}

	if err := next.Validate(); err != nil {
		s.writeJSONError(w, http.StatusBadRequest, "invalid configuration: "+err.Error())
		return
	}
	if err := next.ValidateCompletedCleanupConflict(); err != nil {
		s.writeJSONError(w, http.StatusBadRequest, err.Error())
		return
	}

	connectionsChanged := servarrConnectionsChanged(*s.cfg, next)
	var sonarrClient *servarr.SonarrClient
	var radarrClient *servarr.RadarrClient
	if connectionsChanged && s.orch != nil {
		var err error
		sonarrClient, radarrClient, err = servarr.NewClients(next.SonarrURL, next.SonarrAPIKey, next.RadarrURL, next.RadarrAPIKey,
			servarr.WithHTTPClient(s.outboundHTTPClient))
		if err != nil {
			s.writeJSONError(w, http.StatusBadRequest, "invalid service connection: "+err.Error())
			return
		}
	}

	newTrustedNets, err := ParseCIDRs(next.TrustedNetworks)
	if err != nil {
		s.writeJSONError(w, http.StatusBadRequest, "invalid trusted networks: "+err.Error())
		return
	}
	var activateBackupSettings func()
	if s.prepareBackupSettings != nil && (s.cfg.BackupFolder != next.BackupFolder || s.cfg.BackupRetention != next.BackupRetention) {
		activateBackupSettings, err = s.prepareBackupSettings(*s.cfg, next)
		if err != nil {
			logging.Component("server").Warn("invalid backup folder", "err", logging.RedactError(err, false))
			reason := sanitizeDirectoryError(err, "directory is not writable")
			s.writeJSONError(w, http.StatusBadRequest, "invalid backup folder: "+reason)
			return
		}
	}
	var activateLoggingSettings func()
	if s.prepareLoggingSettings != nil && (s.cfg.LogLevel != next.LogLevel || s.cfg.ConsoleLogLevel != next.ConsoleLogLevel || s.cfg.LogSizeLimit != next.LogSizeLimit || s.cfg.LogRotate != next.LogRotate) {
		activateLoggingSettings, err = s.prepareLoggingSettings(*s.cfg, next)
		if err != nil {
			s.writeJSONError(w, http.StatusBadRequest, "invalid logging settings: "+err.Error())
			return
		}
	}

	// Update user credentials if requested
	credentialsChanged := hasPasswordUpdate
	if (hasUsernameUpdate || hasPasswordUpdate) && s.db != nil {
		err := s.db.Write(r.Context(), func(ctx context.Context, tx *sql.Tx) error {
			var count int
			if err := tx.QueryRowContext(ctx, "SELECT COUNT(*) FROM users;").Scan(&count); err != nil {
				return err
			}
			if count == 0 {
				if !hasUsernameUpdate || !hasPasswordUpdate {
					return errMissingInitialCredentials
				}
				hash, err := HashPassword(newPassword, "pbkdf2")
				if err != nil {
					return err
				}
				if _, err = tx.ExecContext(ctx, "INSERT INTO users (username, password_hash) VALUES (?, ?);", newUsername, hash); err != nil {
					return err
				}
			} else if hasPasswordUpdate && hasUsernameUpdate {
				hash, err := HashPassword(newPassword, "pbkdf2")
				if err != nil {
					return err
				}
				if _, err = tx.ExecContext(ctx, "UPDATE users SET username = ?, password_hash = ? WHERE id = (SELECT id FROM users ORDER BY id ASC LIMIT 1);", newUsername, hash); err != nil {
					return err
				}
			} else if hasPasswordUpdate {
				hash, err := HashPassword(newPassword, "pbkdf2")
				if err != nil {
					return err
				}
				if _, err = tx.ExecContext(ctx, "UPDATE users SET password_hash = ? WHERE id = (SELECT id FROM users ORDER BY id ASC LIMIT 1);", hash); err != nil {
					return err
				}
			} else if hasUsernameUpdate {
				result, err := tx.ExecContext(ctx, "UPDATE users SET username = ? WHERE id = (SELECT id FROM users ORDER BY id ASC LIMIT 1) AND username != ?;", newUsername, newUsername)
				if err != nil {
					return err
				}
				changed, err := result.RowsAffected()
				if err != nil {
					return err
				}
				credentialsChanged = changed > 0
			}

			if s.configPath != "" {
				if err := config.Save(s.configPath, &next); err != nil {
					return err
				}
			}
			return nil
		})
		if err != nil {
			if errors.Is(err, errMissingInitialCredentials) {
				s.writeJSONError(w, http.StatusBadRequest, err.Error())
				return
			}
			logging.Component("server").Error("failed to update user credentials", "err", err)
			s.writeJSONError(w, http.StatusInternalServerError, "failed to update user credentials")
			return
		}

		if credentialsChanged && s.sessions != nil {
			s.sessions.RevokeAll()
		}
	} else if s.configPath != "" {
		if err := config.Save(s.configPath, &next); err != nil {
			logging.Component("server").Error("save config failed", "err", err)
			s.writeJSONError(w, http.StatusInternalServerError, "save config failed")
			return
		}
	}

	prevCfg := *s.cfg
	*s.cfg = next
	s.invalidateServarrOptionsCache(prevCfg, next)
	s.trustedNets = newTrustedNets
	if activateBackupSettings != nil {
		activateBackupSettings()
	}
	if activateLoggingSettings != nil {
		activateLoggingSettings()
	}
	if s.orch != nil {
		if connectionsChanged {
			s.orch.UpdateServarrConfig(next, sonarrClient, radarrClient)
		} else {
			s.orch.UpdateConfig(next)
		}
	}
	if s.scheduler != nil {
		s.scheduler.UpdateConfig(next.EffectiveUpdateConfig())
	}
	logging.Component("server").Debug("configuration updated",
		"restartRequired", s.requiresRestart(next),
		"logLevel", next.LogLevel,
		"consoleLogLevel", next.ConsoleLogLevel,
		"logSizeLimit", next.LogSizeLimit,
		"logRotate", next.LogRotate,
	)

	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusOK)
	_ = json.NewEncoder(w).Encode(map[string]any{
		"status":          "ok",
		"message":         "configuration updated",
		"restartRequired": s.requiresRestart(next),
	})
}

func parseQualityProfileOverridesJSON(v any) (config.CountryQualityProfiles, error) {
	if v == nil {
		return nil, nil
	}
	raw, ok := v.(map[string]any)
	if !ok {
		return nil, errors.New("quality profile overrides must be an object mapping country codes to profile IDs")
	}
	if len(raw) == 0 {
		return nil, nil
	}
	parsed := make(config.CountryQualityProfiles, len(raw))
	for rawKey, rawVal := range raw {
		code, valid := config.NormalizeCountryCode(rawKey)
		if !valid {
			return nil, fmt.Errorf("invalid country code %q (expected 2-letter ASCII code)", rawKey)
		}
		if _, exists := parsed[code]; exists {
			return nil, fmt.Errorf("duplicate country code %q in quality profile overrides", code)
		}
		num, ok := rawVal.(float64)
		if !ok || num <= 0 || num > math.MaxInt32 || math.Trunc(num) != num {
			return nil, fmt.Errorf("quality profile ID for %s must be a positive integer", code)
		}
		parsed[code] = int(num)
	}
	return parsed, nil
}

func (s *Server) writeSyncStartError(w http.ResponseWriter, r *http.Request, status int, msg string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	body := map[string]string{"error": msg}
	if reqID := diagnostics.RequestIDFromContext(r.Context()); reqID != "" {
		body["requestId"] = reqID
	}
	_ = json.NewEncoder(w).Encode(body)
}

// handleStartSync triggers a manual sync run in the background.
func (s *Server) handleStartSync(w http.ResponseWriter, r *http.Request) {
	dryRun := r.URL.Query().Get("dryRun") == "true"
	effectiveDryRun := dryRun || s.Config().DryRunMode
	reqID := diagnostics.RequestIDFromContext(r.Context())

	opCtx, op := s.diagnosticsRecorder().StartOperation(r.Context(), diagnostics.OperationStartParams{
		Kind:      diagnostics.OperationKindSync,
		Trigger:   string(orchestrator.TriggerManualWeb),
		DryRun:    effectiveDryRun,
		RequestID: reqID,
	})

	if s.orch == nil {
		op.RecordPhase("admission", diagnostics.OutcomeFailed, diagnostics.ReasonNotConfigured, 0, nil)
		op.Finish(diagnostics.OutcomeFailed, diagnostics.ReasonNotConfigured)
		s.writeSyncStartError(w, r, http.StatusBadRequest, "orchestrator not configured")
		return
	}
	if s.prepareSync != nil {
		if err := s.prepareSync(opCtx); err != nil {
			op.Finish(diagnostics.OutcomeFailed, diagnostics.ReasonMappingUnavailable)
			status := classifyUpstreamStatus(err, http.StatusInternalServerError)
			s.logBoundaryError(status, "could not prepare mappings for the sync", err, false, "operationId", op.ID(), "requestId", reqID)
			msg := formatPrefixedPublicError("could not prepare mappings for the sync", "could not prepare mappings for the sync. Check logs for details.", err)
			s.writeSyncStartError(w, r, status, msg)
			return
		}
	}
	s.workMu.Lock()
	defer s.workMu.Unlock()
	if s.stopping {
		op.RecordPhase("admission", diagnostics.OutcomeFailed, diagnostics.ReasonServerStopping, 0, nil)
		op.Finish(diagnostics.OutcomeFailed, diagnostics.ReasonServerStopping)
		s.writeSyncStartError(w, r, http.StatusServiceUnavailable, "server is stopping")
		return
	}
	start := s.orch.StartSync
	if dryRun {
		start = s.orch.StartDryRun
	}
	// Copy only correlation fields onto the server-owned context so HTTP disconnect
	// after acceptance does not cancel the background sync or lose Operation tracking.
	bgCtx := diagnostics.CopyCorrelation(s.workCtx, opCtx)
	result, err := start(bgCtx, orchestrator.TriggerManualWeb)
	if err != nil {
		op.RecordPhase("admission", diagnostics.OutcomeSkipped, diagnostics.ReasonSyncInProgress, 0, nil)
		op.Finish(diagnostics.OutcomeSkipped, diagnostics.ReasonSyncInProgress)
		s.writeSyncStartError(w, r, http.StatusConflict, err.Error())
		return
	}
	op.RecordPhase("admission", diagnostics.OutcomeSuccess, "", 0, nil)

	s.work.Add(1)
	go func() {
		defer s.work.Done()
		completed := <-result
		if completed.Report != nil {
			s.syncMu.Lock()
			if s.lastSyncReport == nil || completed.Report.StartTime.After(s.lastSyncReport.StartTime) {
				s.lastSyncReport = completed.Report
			}
			s.syncMu.Unlock()
		}
	}()

	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusAccepted)
	_ = json.NewEncoder(w).Encode(map[string]any{
		"status":      "started",
		"trigger":     orchestrator.TriggerManualWeb,
		"operationId": op.ID(),
	})
}

func queryLatestSyncReport(ctx context.Context, q storage.Querier) (*orchestrator.SyncReport, error) {
	var rec SyncHistoryRecord
	var errs sql.NullString
	rowErr := q.QueryRowContext(ctx, `
		SELECT id, run_timestamp, duration_ms, status, items_scanned, added_radarr,
		       monitored_sonarr, unmonitored_sonarr, unmonitored_radarr, queued_review,
		       errors_json, trigger_type
		FROM sync_history
		ORDER BY id DESC
		LIMIT 1;
	`).Scan(
		&rec.ID, &rec.RunTimestamp, &rec.DurationMs, &rec.Status, &rec.ItemsScanned,
		&rec.AddedRadarr, &rec.MonitoredSonarr, &rec.UnmonitoredSonarr, &rec.UnmonitoredRadarr,
		&rec.QueuedReview, &errs, &rec.TriggerType,
	)
	if errors.Is(rowErr, sql.ErrNoRows) {
		return nil, nil
	}
	if rowErr != nil {
		return nil, rowErr
	}

	var errList []string
	if errs.Valid && errs.String != "" {
		_ = json.Unmarshal([]byte(errs.String), &errList)
	}
	return &orchestrator.SyncReport{
		RunID:             int64(rec.ID),
		DurationMs:        rec.DurationMs,
		Status:            orchestrator.SyncStatus(rec.Status),
		ItemsScanned:      rec.ItemsScanned,
		AddedRadarr:       rec.AddedRadarr,
		MonitoredSonarr:   rec.MonitoredSonarr,
		UnmonitoredSonarr: rec.UnmonitoredSonarr,
		UnmonitoredRadarr: rec.UnmonitoredRadarr,
		QueuedReview:      rec.QueuedReview,
		Errors:            errList,
		Trigger:           orchestrator.TriggerType(rec.TriggerType),
		StartTime:         rec.RunTimestamp,
	}, nil
}

func formatUTCRFC3339(t time.Time) *string {
	if t.IsZero() {
		return nil
	}
	formatted := t.UTC().Format(time.RFC3339)
	return &formatted
}

const (
	summaryStatusIdle    = "IDLE"
	summaryStatusRunning = "RUNNING"
)

func (s *Server) syncSnapshot() (bool, *orchestrator.SyncReport) {
	s.syncMu.Lock()
	defer s.syncMu.Unlock()
	return s.orch != nil && s.orch.IsSyncing(), s.lastSyncReport
}

func newerSyncReport(current, candidate *orchestrator.SyncReport) *orchestrator.SyncReport {
	if candidate != nil && (current == nil || candidate.StartTime.After(current.StartTime)) {
		return candidate
	}
	return current
}

// handleGetSyncStatus returns orchestrator progress and active sync state.
func (s *Server) handleGetSyncStatus(w http.ResponseWriter, r *http.Request) {
	running, lastReport := s.syncSnapshot()
	activeOpID := ""
	if running && s.orch != nil {
		activeOpID = s.orch.ActiveOperationID()
	}

	if s.db != nil {
		_ = s.db.Read(r.Context(), func(ctx context.Context, q storage.Querier) error {
			dbReport, err := queryLatestSyncReport(ctx, q)
			if err == nil {
				lastReport = newerSyncReport(lastReport, dbReport)
			}
			return nil
		})
	}

	resp := map[string]any{
		"running":    running,
		"lastReport": lastReport,
	}
	if activeOpID != "" {
		resp["operationId"] = activeOpID
	}

	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusOK)
	_ = json.NewEncoder(w).Encode(resp)
}

// SummaryResponse is the flat overview payload returned by GET /api/v1/summary
// for external dashboard widgets.
type SummaryResponse struct {
	Status             string  `json:"status"`
	Running            bool    `json:"running"`
	PendingReview      int     `json:"pendingReview"`
	PendingStaged      int     `json:"pendingStaged"`
	ItemsScanned       int     `json:"itemsScanned"`
	LastSyncDurationMs int64   `json:"lastSyncDurationMs"`
	LastSyncAt         *string `json:"lastSyncAt"`
	NextSyncAt         *string `json:"nextSyncAt"`
	LastSyncErrorCount int     `json:"lastSyncErrorCount"`
	LibraryStats
}

// handleGetSummary returns a flat JSON snapshot of sync, review/staged queues,
// scheduler, and library metrics for dashboard widgets.
func (s *Server) handleGetSummary(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	if s.db == nil {
		s.writeJSONError(w, http.StatusInternalServerError, "database not configured")
		return
	}

	running, lastReport := s.syncSnapshot()

	var (
		libraryStats  LibraryStats
		pendingReview int
		pendingStaged int
	)

	if err := s.db.ReadTx(r.Context(), func(ctx context.Context, q storage.Querier) error {
		dbReport, err := queryLatestSyncReport(ctx, q)
		if err != nil {
			return err
		}
		lastReport = newerSyncReport(lastReport, dbReport)
		if libraryStats, err = queryLibraryStats(ctx, q); err != nil {
			return err
		}
		if err = q.QueryRowContext(ctx, `SELECT COUNT(*) FROM review_queue WHERE status = 'PENDING';`).Scan(&pendingReview); err != nil {
			return err
		}
		if err = q.QueryRowContext(ctx, `SELECT COUNT(*) FROM staged_sync_actions WHERE status = 'PENDING';`).Scan(&pendingStaged); err != nil {
			return err
		}
		return nil
	}); err != nil {
		logging.Component("server").Error("summary query failed", "err", err)
		s.writeJSONError(w, http.StatusInternalServerError, "failed to load summary")
		return
	}

	s.cfgMu.RLock()
	sched := s.scheduler
	s.cfgMu.RUnlock()

	var nextSyncAt *string
	if sched != nil {
		nextSyncAt = formatUTCRFC3339(sched.Status().Sync.Next)
	}

	resp := SummaryResponse{
		Status:        summaryStatusIdle,
		Running:       running,
		PendingReview: pendingReview,
		PendingStaged: pendingStaged,
		NextSyncAt:    nextSyncAt,
		LibraryStats:  libraryStats,
	}
	if lastReport != nil {
		if lastReport.Status != "" {
			resp.Status = string(lastReport.Status)
		}
		resp.ItemsScanned = lastReport.ItemsScanned
		resp.LastSyncDurationMs = lastReport.DurationMs
		resp.LastSyncAt = formatUTCRFC3339(lastReport.StartTime)
		resp.LastSyncErrorCount = len(lastReport.Errors)
	}
	if running {
		resp.Status = summaryStatusRunning
	}

	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusOK)
	_ = json.NewEncoder(w).Encode(resp)
}

// SyncHistoryRecord represents a historical synchronization run log.
type SyncHistoryRecord struct {
	ID                int       `json:"id"`
	RunTimestamp      time.Time `json:"runTimestamp"`
	DurationMs        int64     `json:"durationMs"`
	Status            string    `json:"status"`
	ItemsScanned      int       `json:"itemsScanned"`
	AddedRadarr       int       `json:"addedRadarr"`
	MonitoredSonarr   int       `json:"monitoredSonarr"`
	UnmonitoredSonarr int       `json:"unmonitoredSonarr"`
	UnmonitoredRadarr int       `json:"unmonitoredRadarr"`
	QueuedReview      int       `json:"queuedReview"`
	ErrorsJSON        *string   `json:"errorsJson,omitempty"`
	TriggerType       string    `json:"triggerType"`
}

// handleGetSyncHistory returns recent sync run logs and execution summaries.
func (s *Server) handleGetSyncHistory(w http.ResponseWriter, r *http.Request) {
	if s.db == nil {
		s.writeJSONError(w, http.StatusInternalServerError, "database not configured")
		return
	}

	var history []SyncHistoryRecord
	err := s.db.Read(r.Context(), func(ctx context.Context, q storage.Querier) error {
		rows, err := q.QueryContext(ctx, `
			SELECT id, run_timestamp, duration_ms, status, items_scanned, added_radarr,
			       monitored_sonarr, unmonitored_sonarr, unmonitored_radarr, queued_review,
			       errors_json, trigger_type
			FROM sync_history
			ORDER BY id DESC
			LIMIT 50;
		`)
		if err != nil {
			return err
		}
		defer func() { _ = rows.Close() }()

		for rows.Next() {
			var rec SyncHistoryRecord
			var errs sql.NullString
			if scanErr := rows.Scan(
				&rec.ID, &rec.RunTimestamp, &rec.DurationMs, &rec.Status, &rec.ItemsScanned,
				&rec.AddedRadarr, &rec.MonitoredSonarr, &rec.UnmonitoredSonarr, &rec.UnmonitoredRadarr,
				&rec.QueuedReview, &errs, &rec.TriggerType,
			); scanErr != nil {
				return scanErr
			}
			if errs.Valid {
				rec.ErrorsJSON = &errs.String
			}
			history = append(history, rec)
		}
		return rows.Err()
	})
	if err != nil {
		logging.Component("server").Error("query sync history failed", "err", err)
		s.writeJSONError(w, http.StatusInternalServerError, "query sync history failed")
		return
	}

	if history == nil {
		history = []SyncHistoryRecord{}
	}

	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusOK)
	_ = json.NewEncoder(w).Encode(history)
}

// handleListStaged returns pending sync actions requiring manual confirmation.
func (s *Server) handleListStaged(w http.ResponseWriter, r *http.Request) {
	if s.orch != nil {
		actions, err := s.orch.GetStagedActions(r.Context(), orchestrator.StagedStatusPending)
		if err != nil {
			logging.Component("server").Error("query staged actions failed", "err", err)
			s.writeJSONError(w, http.StatusInternalServerError, "query staged actions failed")
			return
		}
		if actions == nil {
			actions = []orchestrator.StagedAction{}
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		_ = json.NewEncoder(w).Encode(actions)
		return
	}

	if s.db == nil {
		s.writeJSONError(w, http.StatusInternalServerError, "database not configured")
		return
	}

	var actions []map[string]any
	err := s.db.Read(r.Context(), func(ctx context.Context, q storage.Querier) error {
		rows, err := q.QueryContext(ctx, `
			SELECT id, run_id, action_type, media_type, title, target_service, payload_json, status, created_at
			FROM staged_sync_actions
			WHERE status = 'PENDING'
			ORDER BY id ASC;
		`)
		if err != nil {
			return err
		}
		defer func() { _ = rows.Close() }()

		for rows.Next() {
			var id int
			var runID sql.NullInt64
			var actionType, mediaType, title, targetService, payload, status string
			var createdAt time.Time
			if scanErr := rows.Scan(&id, &runID, &actionType, &mediaType, &title, &targetService, &payload, &status, &createdAt); scanErr != nil {
				return scanErr
			}
			actions = append(actions, map[string]any{
				"id":            id,
				"actionType":    actionType,
				"mediaType":     mediaType,
				"title":         title,
				"targetService": targetService,
				"payloadJson":   payload,
				"status":        status,
				"createdAt":     createdAt,
			})
		}
		return rows.Err()
	})
	if err != nil {
		logging.Component("server").Error("query staged actions failed", "err", err)
		s.writeJSONError(w, http.StatusInternalServerError, "query staged actions failed")
		return
	}

	if actions == nil {
		actions = []map[string]any{}
	}

	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusOK)
	_ = json.NewEncoder(w).Encode(actions)
}

type batchStagedRequest struct {
	IDs []int `json:"ids"`
}

// handleApplyStaged executes pending staged sync actions.
func (s *Server) handleApplyStaged(w http.ResponseWriter, r *http.Request) {
	if s.orch == nil {
		s.writeJSONError(w, http.StatusBadRequest, "orchestrator unavailable")
		return
	}

	var req batchStagedRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		s.writeJSONError(w, http.StatusBadRequest, "invalid request body")
		return
	}

	applied, err := s.orch.ApplyStagedActions(r.Context(), req.IDs)
	if err != nil {
		if errors.Is(err, orchestrator.ErrDuplicateStagedAction) {
			s.writeJSONError(w, http.StatusBadRequest, err.Error())
			return
		}
		if errors.Is(err, orchestrator.ErrSyncInProgress) {
			s.writeJSONError(w, http.StatusConflict, err.Error())
			return
		}

		failedID := req.IDs[len(applied)]
		var status int
		message := fmt.Sprintf("apply staged action %d failed", failedID)
		if errors.Is(err, orchestrator.ErrStagedEndpointChanged) {
			status = http.StatusConflict
			message = err.Error()
		} else {
			status = classifyUpstreamStatus(err, http.StatusInternalServerError)
			s.logBoundaryError(status, "apply staged actions failed", err, false, "failedId", failedID, "appliedCount", len(applied))
			message = formatPrefixedPublicError(message, message+". Check logs for details.", err)
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		_ = json.NewEncoder(w).Encode(map[string]any{
			"error":    message,
			"applied":  applied,
			"failedId": failedID,
		})
		return
	}
	logging.Component("server").Info("staged actions applied", "count", len(applied))

	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusOK)
	_ = json.NewEncoder(w).Encode(map[string]any{
		"status":  "ok",
		"applied": applied,
	})
}

// handleRejectStaged marks staged sync actions as rejected.
func (s *Server) handleRejectStaged(w http.ResponseWriter, r *http.Request) {
	var req batchStagedRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		s.writeJSONError(w, http.StatusBadRequest, "invalid request body")
		return
	}

	rejected := []int{}
	if s.orch != nil {
		var err error
		rejected, err = s.orch.RejectStagedActions(r.Context(), req.IDs)
		if err != nil {
			if errors.Is(err, orchestrator.ErrSyncInProgress) {
				s.writeJSONError(w, http.StatusConflict, err.Error())
			} else {
				logging.Component("server").Error("reject staged actions failed", "err", err)
				s.writeJSONError(w, http.StatusInternalServerError, "reject staged actions failed")
			}
			return
		}
	} else if s.db != nil {
		for _, id := range req.IDs {
			err := s.db.Write(r.Context(), func(ctx context.Context, tx *sql.Tx) error {
				var exists int
				if scanErr := tx.QueryRowContext(ctx, "SELECT 1 FROM staged_sync_actions WHERE id = ? AND status = 'PENDING';", id).Scan(&exists); scanErr != nil {
					if errors.Is(scanErr, sql.ErrNoRows) {
						return nil
					}
					return scanErr
				}
				if rejectErr := orchestrator.RejectStagedActionTx(ctx, tx, id); rejectErr != nil {
					return rejectErr
				}
				rejected = append(rejected, id)
				return nil
			})
			if err != nil {
				logging.Component("server").Error("reject staged action failed", "actionId", id, "err", err)
				s.writeJSONError(w, http.StatusInternalServerError, fmt.Sprintf("reject staged action %d failed", id))
				return
			}
		}
	}
	logging.Component("server").Info("staged actions rejected", "count", len(rejected))

	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusOK)
	_ = json.NewEncoder(w).Encode(map[string]any{
		"status":   "ok",
		"rejected": rejected,
	})
}

// handleListBackups enumerates available backup archives.
func (s *Server) handleListBackups(w http.ResponseWriter, _ *http.Request) {
	if s.backup == nil {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		_ = json.NewEncoder(w).Encode([]any{})
		return
	}

	backups, err := s.backup.List()
	if err != nil {
		logging.Component("server").Error("list backups failed", "err", err)
		s.writeJSONError(w, http.StatusInternalServerError, "list backups failed")
		return
	}
	if backups == nil {
		backups = []backup.Info{}
	}

	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusOK)
	_ = json.NewEncoder(w).Encode(backups)
}

// handleCreateBackup produces a new manual backup archive.
func (s *Server) handleCreateBackup(w http.ResponseWriter, r *http.Request) {
	if s.backup == nil {
		s.writeJSONError(w, http.StatusBadRequest, "backup engine not configured")
		return
	}

	info, err := s.backup.Create(r.Context(), backup.TypeManual)
	if err != nil {
		logging.Component("server").Error("create backup failed", "err", err)
		s.writeJSONError(w, http.StatusInternalServerError, "create backup failed")
		return
	}

	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusCreated)
	_ = json.NewEncoder(w).Encode(info)
}

type restoreBackupRequest struct {
	Filename    string `json:"filename"`
	ArchivePath string `json:"archivePath"`
}

// handleRestoreBackup validates and applies a backup archive.
func (s *Server) handleRestoreBackup(w http.ResponseWriter, r *http.Request) {
	if s.backup == nil {
		s.writeJSONError(w, http.StatusBadRequest, "backup engine not configured")
		return
	}

	var req restoreBackupRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		s.writeJSONError(w, http.StatusBadRequest, "invalid request body")
		return
	}

	name := strings.TrimSpace(req.Filename)
	if name == "" && req.ArchivePath != "" {
		name = filepath.Base(req.ArchivePath)
	}

	if name == "" {
		s.writeJSONError(w, http.StatusBadRequest, "filename or archivePath required")
		return
	}

	backups, err := s.backup.List()
	if err != nil {
		logging.Component("server").Error("failed to locate backup", "err", err)
		s.writeJSONError(w, http.StatusInternalServerError, "failed to locate backup")
		return
	}

	var targetPath string
	for _, b := range backups {
		if b.Filename == name || filepath.Base(b.Path) == name {
			targetPath = b.Path
			break
		}
	}

	if targetPath == "" {
		s.writeJSONError(w, http.StatusNotFound, "backup archive not found")
		return
	}

	if err := s.backup.Restore(r.Context(), targetPath); err != nil {
		logging.Component("server").Error("restore backup failed", "filename", name, "err", err)
		s.writeJSONError(w, http.StatusInternalServerError, "restore failed")
		return
	}

	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusOK)
	_ = json.NewEncoder(w).Encode(map[string]any{
		"status":  "restored",
		"message": "backup restored successfully",
	})
}

// handleGetUpdateStatus returns current application version and update availability.
func (s *Server) handleGetUpdateStatus(w http.ResponseWriter, r *http.Request) {
	if s.updater == nil {
		s.writeJSONError(w, http.StatusServiceUnavailable, "update supervisor is unavailable")
		return
	}
	refresh := r.URL.Query().Get("refresh") == "true"
	status := s.resolveUpdateStatus(r.Context(), refresh)
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusOK)
	_ = json.NewEncoder(w).Encode(status)
}

// handleApplyUpdate downloads and applies the latest application update.
func (s *Server) handleApplyUpdate(w http.ResponseWriter, r *http.Request) {
	if s.updater == nil {
		s.writeJSONError(w, http.StatusServiceUnavailable, "update supervisor is unavailable")
		return
	}
	if err := s.applyUpdate(r.Context(), false); err != nil {
		status := resolveBoundaryStatus(err, http.StatusConflict)
		s.writeFriendlyError(w, status, "Could not apply update", err, false)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusAccepted)
	_ = json.NewEncoder(w).Encode(map[string]any{
		"status":  "updating",
		"message": "worker will verify startup and roll back on failure",
	})
}

// FilesystemDirectory represents a directory item returned in the filesystem listing.
type FilesystemDirectory struct {
	Name string `json:"name"`
	Path string `json:"path"`
}

// FilesystemResponse represents the response containing directory listings for folder browsing.
type FilesystemResponse struct {
	Current     string                `json:"current"`
	Parent      string                `json:"parent,omitempty"`
	Roots       []string              `json:"roots"`
	Directories []FilesystemDirectory `json:"directories"`
}

// getSystemRoots returns available drive roots on Windows or root directory on Unix.
func getSystemRoots() []string {
	var roots []string
	if runtime.GOOS == "windows" {
		for c := 'A'; c <= 'Z'; c++ {
			drive := fmt.Sprintf("%c:\\", c)
			if fi, err := os.Stat(drive); err == nil && fi.IsDir() {
				roots = append(roots, drive)
			}
		}
		if len(roots) == 0 {
			roots = append(roots, "C:\\")
		}
	} else {
		roots = []string{"/"}
	}
	return roots
}

// handleFilesystem lists directories for the folder browser.
func (s *Server) handleFilesystem(w http.ResponseWriter, r *http.Request) {
	roots := getSystemRoots()
	reqPath := strings.TrimSpace(r.URL.Query().Get("path"))

	target := reqPath
	if target == "" {
		cfg := s.Config()
		if cfg.BackupFolder != "" {
			if abs, err := filepath.Abs(cfg.BackupFolder); err == nil {
				if fi, err := os.Stat(abs); err == nil && fi.IsDir() {
					target = abs
				}
			}
		}
		if target == "" {
			if wd, err := os.Getwd(); err == nil {
				target = wd
			} else if len(roots) > 0 {
				target = roots[0]
			}
		}
	}

	// Normalize Windows drive letters ending without slash e.g. "C:" -> "C:\"
	if len(target) == 2 && target[1] == ':' {
		target += string(filepath.Separator)
	}

	// nosemgrep: go.lang.security.filepath-clean-misuse.filepath-clean-misuse -- authenticated host folder browser intentionally browses host roots
	target = filepath.Clean(target)
	// #nosec G703 -- authenticated host folder browser intentionally browses host directories
	fi, err := os.Stat(target)
	if err != nil || !fi.IsDir() {
		// If path doesn't exist, try parent directory or first root
		if parent := filepath.Dir(target); parent != target {
			// #nosec G703 -- falls back to parent directory in authenticated host folder browser
			if pfi, perr := os.Stat(parent); perr == nil && pfi.IsDir() {
				target = parent
			} else if len(roots) > 0 {
				target = roots[0]
			}
		} else if len(roots) > 0 {
			target = roots[0]
		}
	}

	// Re-check target after fallback
	if len(target) == 2 && target[1] == ':' {
		target += string(filepath.Separator)
	}

	entries, err := os.ReadDir(target)
	if err != nil {
		logging.Component("server").Warn("cannot read directory", "err", logging.RedactError(err, false))
		msg := sanitizeDirectoryError(err, "cannot read directory")
		if msg == "permission denied" {
			msg = "permission denied for directory"
		}
		s.writeJSONError(w, http.StatusForbidden, msg)
		return
	}

	var parent string
	cleanDir := filepath.Dir(target)
	if cleanDir != target && cleanDir != "." {
		parent = cleanDir
	}

	dirs := make([]FilesystemDirectory, 0)
	for _, entry := range entries {
		name := entry.Name()
		if strings.HasPrefix(name, ".") || strings.HasPrefix(name, "$") {
			continue
		}

		isDir := entry.IsDir()
		if !isDir && (entry.Type()&fs.ModeSymlink != 0) {
			// #nosec G703 -- resolves symlink target type inside the browsed host directory
			if resolved, err := os.Stat(filepath.Join(target, name)); err == nil && resolved.IsDir() {
				isDir = true
			}
		}

		if isDir {
			dirs = append(dirs, FilesystemDirectory{
				Name: name,
				Path: filepath.Join(target, name),
			})
		}
	}

	sort.Slice(dirs, func(i, j int) bool {
		return strings.ToLower(dirs[i].Name) < strings.ToLower(dirs[j].Name)
	})

	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusOK)
	_ = json.NewEncoder(w).Encode(FilesystemResponse{
		Current:     target,
		Parent:      parent,
		Roots:       roots,
		Directories: dirs,
	})
}
