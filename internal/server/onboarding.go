package server

import (
	"context"
	"encoding/json"
	"errors"
	"maps"
	"net/http"
	"net/url"
	"os"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/lucasskywalker64/anilist-arr-sync/internal/anilist"
	"github.com/lucasskywalker64/anilist-arr-sync/internal/config"
	"github.com/lucasskywalker64/anilist-arr-sync/internal/servarr"
)

// SetOutboundHTTPClient installs the runtime's outbound transport before serving requests.
func (s *Server) SetOutboundHTTPClient(client *http.Client) {
	s.anilistClientMu.Lock()
	s.outboundHTTPClient = client
	if !s.anilistClientInjected {
		s.anilistClient = nil
	}
	s.anilistClientMu.Unlock()
}

// SetAniListClient installs the shared AniList client before serving requests.
func (s *Server) SetAniListClient(client *anilist.Client) {
	s.anilistClientMu.Lock()
	s.anilistClient = client
	s.anilistClientInjected = client != nil
	s.anilistClientMu.Unlock()
}

func (s *Server) getAniListClient() *anilist.Client {
	s.anilistClientMu.Lock()
	defer s.anilistClientMu.Unlock()
	if s.anilistClient == nil {
		s.anilistClient = anilist.NewClient("", anilist.WithHTTPClient(s.outboundHTTPClient))
	}
	return s.anilistClient
}

// SetSyncPreparation installs the mapping prerequisite before serving requests.
func (s *Server) SetSyncPreparation(prepare func(context.Context) error) {
	s.prepareSync = prepare
}

func servarrConnectionsChanged(running, saved config.Config) bool {
	return running.SonarrURL != saved.SonarrURL || running.SonarrAPIKey != saved.SonarrAPIKey ||
		running.RadarrURL != saved.RadarrURL || running.RadarrAPIKey != saved.RadarrAPIKey
}

func validateOnboardingConfig(next config.Config) error {
	if strings.TrimSpace(next.AniListUsername) == "" || strings.TrimSpace(next.SonarrURL) == "" ||
		strings.TrimSpace(next.SonarrAPIKey) == "" || next.SonarrQualityProfileID <= 0 || strings.TrimSpace(next.SonarrRootFolderPath) == "" {
		return errors.New("completing setup requires an AniList username and Sonarr connection, profile, and root folder")
	}
	if next.RadarrURL != "" && (strings.TrimSpace(next.RadarrAPIKey) == "" || next.RadarrQualityProfileID <= 0 || strings.TrimSpace(next.RadarrRootFolderPath) == "") {
		return errors.New("completing setup with Radarr requires its API key, profile, and root folder")
	}
	effective := *next.Clone()
	if err := effective.ApplyEnv(os.Environ()); err != nil {
		return errors.New("could not validate setup against environment variables")
	}
	if servarrConnectionsChanged(next, effective) || effective.AniListUsername != next.AniListUsername ||
		!slices.Equal(anilist.ParseListStatuses(effective.AniListTvStatus), anilist.ParseListStatuses(next.AniListTvStatus)) ||
		!slices.Equal(anilist.ParseListStatuses(effective.AniListMovieStatus), anilist.ParseListStatuses(next.AniListMovieStatus)) ||
		effective.SonarrQualityProfileID != next.SonarrQualityProfileID || effective.SonarrRootFolderPath != next.SonarrRootFolderPath ||
		!maps.Equal(effective.SonarrQualityProfileOverrides, next.SonarrQualityProfileOverrides) ||
		effective.RadarrQualityProfileID != next.RadarrQualityProfileID || effective.RadarrRootFolderPath != next.RadarrRootFolderPath ||
		!maps.Equal(effective.RadarrQualityProfileOverrides, next.RadarrQualityProfileOverrides) ||
		effective.SonarrSearchOnAdd != next.SonarrSearchOnAdd || effective.RadarrSearchOnAdd != next.RadarrSearchOnAdd ||
		effective.SyncIntervalHours != next.SyncIntervalHours {
		return errors.New("environment variables override setup settings. Adjust those variables and restart before saving setup")
	}
	return nil
}

func (s *Server) handleTestAniList(w http.ResponseWriter, r *http.Request) {
	var req struct{ Username string }
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 8192)).Decode(&req); err != nil {
		s.writeJSONError(w, http.StatusBadRequest, "invalid request body")
		return
	}
	username := strings.TrimSpace(req.Username)
	if username == "" {
		s.writeJSONError(w, http.StatusBadRequest, "AniList username is required")
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 30*time.Second)
	defer cancel()
	profile, err := s.getAniListClient().FetchProfile(ctx, username)
	if err != nil {
		status := http.StatusBadRequest
		switch {
		case errors.Is(err, anilist.ErrProfileNotFound):
			status = http.StatusNotFound
		case errors.Is(err, anilist.ErrRateLimited):
			status = http.StatusTooManyRequests
			if rlErr, ok := errors.AsType[*anilist.RateLimitError](err); ok && rlErr.RetryAfter > 0 {
				secs := max(1, int(rlErr.RetryAfter.Round(time.Second).Seconds()))
				w.Header().Set("Retry-After", strconv.Itoa(secs))
			}
		default:
			if apiErr, ok := errors.AsType[*anilist.APIError](err); ok &&
				(apiErr.StatusCode == http.StatusForbidden || apiErr.StatusCode >= http.StatusInternalServerError) {
				status = http.StatusServiceUnavailable
			}
		}
		s.writeFriendlyError(w, status, "Could not verify AniList profile", err, false, "username", username)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(profile)
}

const servarrOptionsCacheTTL = 15 * time.Minute

type cachedServarrOptions struct {
	baseURL   string
	apiKey    string
	options   servarr.ConnectionOptions
	fetchedAt time.Time
}

type servarrOptionsSlot struct {
	nextSeq     uint64
	minWriteSeq uint64
	cached      *cachedServarrOptions
}

func (s *Server) servarrOptionsSlotLocked(kind string) *servarrOptionsSlot {
	if s.servarrOptionsCache == nil {
		s.servarrOptionsCache = make(map[string]*servarrOptionsSlot)
	}
	slot := s.servarrOptionsCache[kind]
	if slot == nil {
		slot = &servarrOptionsSlot{}
		s.servarrOptionsCache[kind] = slot
	}
	return slot
}

func (s *Server) currentServarrOptionsTime() time.Time {
	if s.servarrOptionsNow != nil {
		return s.servarrOptionsNow()
	}
	return time.Now()
}

func (s *Server) invalidateServarrOptionsCache(prev, next config.Config) {
	s.servarrOptionsMu.Lock()
	defer s.servarrOptionsMu.Unlock()
	invalidate := func(kind string) {
		slot := s.servarrOptionsSlotLocked(kind)
		slot.nextSeq++
		slot.minWriteSeq = slot.nextSeq
		slot.cached = nil
	}
	if prev.SonarrURL != next.SonarrURL || prev.SonarrAPIKey != next.SonarrAPIKey {
		invalidate("sonarr")
	}
	if prev.RadarrURL != next.RadarrURL || prev.RadarrAPIKey != next.RadarrAPIKey {
		invalidate("radarr")
	}
}

func servarrConfigForKind(cfg config.Config, kind string) (app, savedURL, savedKey string, ok bool) {
	switch kind {
	case "sonarr":
		return "Sonarr", cfg.SonarrURL, cfg.SonarrAPIKey, true
	case "radarr":
		return "Radarr", cfg.RadarrURL, cfg.RadarrAPIKey, true
	default:
		return "", "", "", false
	}
}

func normalizeValidatedServarrURL(rawURL string) (string, bool) {
	baseURL, err := servarr.NormalizeBaseURL(rawURL)
	parsed, parseErr := url.Parse(baseURL)
	if err != nil || parseErr != nil || parsed.Hostname() == "" || parsed.User != nil || strings.ContainsAny(baseURL, "?#") {
		return "", false
	}
	return baseURL, true
}

func (s *Server) fetchServarrOptions(ctx context.Context, app, baseURL, key string) (servarr.ConnectionOptions, error) {
	client := s.outboundHTTPClient
	if client == nil {
		client = http.DefaultClient
	}
	outbound := *client
	// Keep X-Api-Key scoped to the URL the administrator provided.
	outbound.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	servarrClient, err := servarr.NewClient(baseURL, key, servarr.WithHTTPClient(&outbound))
	if err != nil {
		return servarr.ConnectionOptions{}, errors.New("enter a valid HTTP or HTTPS base URL")
	}
	reqCtx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	return servarrClient.TestConnection(reqCtx, app)
}

func (s *Server) handleGetServarrOptions(w http.ResponseWriter, r *http.Request) {
	kind := r.PathValue("type")
	cfg := s.Config()
	app, savedURL, savedKey, ok := servarrConfigForKind(cfg, kind)
	if !ok {
		s.writeJSONError(w, http.StatusBadRequest, "type must be sonarr or radarr")
		return
	}
	baseURL, validURL := normalizeValidatedServarrURL(savedURL)
	key := strings.TrimSpace(savedKey)
	if !validURL || key == "" || key == "******" {
		s.writeJSONError(w, http.StatusBadRequest, app+" is not configured")
		return
	}

	refresh := r.URL.Query().Get("refresh") == "true"
	now := s.currentServarrOptionsTime()
	s.servarrOptionsMu.Lock()
	slot := s.servarrOptionsSlotLocked(kind)
	if !refresh && slot.cached != nil &&
		slot.cached.baseURL == baseURL && slot.cached.apiKey == key &&
		now.Sub(slot.cached.fetchedAt) < servarrOptionsCacheTTL {
		cachedOptions := slot.cached.options
		s.servarrOptionsMu.Unlock()
		s.diagnosticsRecorder().RecordServerCache("servarrOptions", "hit")
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(cachedOptions)
		return
	}
	slot.nextSeq++
	reqSeq := slot.nextSeq
	s.servarrOptionsMu.Unlock()
	if refresh {
		s.diagnosticsRecorder().RecordServerCache("servarrOptions", "refresh")
	} else {
		s.diagnosticsRecorder().RecordServerCache("servarrOptions", "miss")
	}

	options, err := s.fetchServarrOptions(r.Context(), app, baseURL, key)
	if err != nil {
		if refresh {
			s.servarrOptionsMu.Lock()
			slot := s.servarrOptionsSlotLocked(kind)
			if reqSeq >= slot.minWriteSeq {
				slot.minWriteSeq = reqSeq
				slot.cached = nil
			}
			s.servarrOptionsMu.Unlock()
		}
		s.writeFriendlyError(w, http.StatusBadRequest, "Could not load options from "+app, err, false, "service", app)
		return
	}

	// Only populate cache if saved credentials did not change and no newer fetch or invalidation won.
	_, currentURL, currentKey, currentOK := servarrConfigForKind(s.Config(), kind)
	if currentOK {
		if currentNorm, valid := normalizeValidatedServarrURL(currentURL); valid && currentNorm == baseURL && strings.TrimSpace(currentKey) == key {
			s.servarrOptionsMu.Lock()
			slot := s.servarrOptionsSlotLocked(kind)
			if reqSeq >= slot.minWriteSeq {
				slot.minWriteSeq = reqSeq
				slot.cached = &cachedServarrOptions{
					baseURL:   baseURL,
					apiKey:    key,
					options:   options,
					fetchedAt: s.currentServarrOptionsTime(),
				}
			}
			s.servarrOptionsMu.Unlock()
		}
	}

	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(options)
}

func (s *Server) handleTestServarr(w http.ResponseWriter, r *http.Request) {
	var req struct{ Type, BaseURL, APIKey string }
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 8192)).Decode(&req); err != nil {
		s.writeJSONError(w, http.StatusBadRequest, "invalid request body")
		return
	}
	cfg := s.Config()
	app, savedURL, savedKey, ok := servarrConfigForKind(cfg, req.Type)
	if !ok {
		s.writeJSONError(w, http.StatusBadRequest, "type must be sonarr or radarr")
		return
	}
	baseURL, validURL := normalizeValidatedServarrURL(req.BaseURL)
	if !validURL {
		s.writeJSONError(w, http.StatusBadRequest, "enter a valid HTTP or HTTPS base URL")
		return
	}
	key := strings.TrimSpace(req.APIKey)
	if key == "" {
		if saved, err := servarr.NormalizeBaseURL(savedURL); err == nil && saved == baseURL {
			key = savedKey
		}
	}
	if strings.TrimSpace(key) == "" || key == "******" {
		s.writeJSONError(w, http.StatusBadRequest, "API key is required")
		return
	}
	options, err := s.fetchServarrOptions(r.Context(), app, baseURL, key)
	if err != nil {
		s.writeFriendlyError(w, http.StatusBadRequest, "Could not connect to "+app, err, false, "service", app)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(options)
}
