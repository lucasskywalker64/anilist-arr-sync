package orchestrator_test

import (
	"context"
	"database/sql"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"

	"github.com/lucasskywalker64/anilist-arr-sync/internal/anilist"
	"github.com/lucasskywalker64/anilist-arr-sync/internal/config"
	"github.com/lucasskywalker64/anilist-arr-sync/internal/orchestrator"
	"github.com/lucasskywalker64/anilist-arr-sync/internal/servarr"
)

func TestSync_NoSkyHookCallsAndCachesLibraryTagsAndEpisodes(t *testing.T) {
	db := setupTestDB(t)
	err := db.Write(context.Background(), func(ctx context.Context, tx *sql.Tx) error {
		stmts := []string{
			// Existing multi-season show in Sonarr (two AniList entries -> same TVDB ID 81797)
			`INSERT INTO mapping_overrides (anilist_id, media_type, tvdb_id, seasons) VALUES (1001, 'SERIES', 81797, '1')`,
			`INSERT INTO mapping_overrides (anilist_id, media_type, tvdb_id, seasons) VALUES (1002, 'SERIES', 81797, '2')`,
			// Absent COMPLETED and DROPPED shows -> must NEVER trigger SkyHook
			`INSERT INTO mapping_overrides (anilist_id, media_type, tvdb_id, seasons) VALUES (1003, 'SERIES', 99001, '1')`,
			`INSERT INTO mapping_overrides (anilist_id, media_type, tvdb_id, seasons) VALUES (1004, 'SERIES', 99002, '1')`,
			// Two existing movies in Radarr
			`INSERT INTO mapping_overrides (anilist_id, media_type, tmdb_id) VALUES (2001, 'MOVIE', 55001)`,
			`INSERT INTO mapping_overrides (anilist_id, media_type, tmdb_id) VALUES (2002, 'MOVIE', 55002)`,
		}
		for _, stmt := range stmts {
			if _, execErr := tx.ExecContext(ctx, stmt); execErr != nil {
				return execErr
			}
		}
		return nil
	})
	if err != nil {
		t.Fatalf("seed mappings: %v", err)
	}

	entries := []anilist.MediaListEntry{
		{ID: 1, Status: anilist.StatusCompleted, Media: anilist.Media{ID: 1001, Format: "TV", Title: anilist.MediaTitle{Romaji: "Multi Show S1"}}},
		{ID: 2, Status: anilist.StatusCurrent, Media: anilist.Media{ID: 1002, Format: "TV", Title: anilist.MediaTitle{Romaji: "Multi Show S2"}}},
		{ID: 3, Status: anilist.StatusCompleted, Media: anilist.Media{ID: 1003, Format: "TV", Title: anilist.MediaTitle{Romaji: "Absent Completed"}}},
		{ID: 4, Status: anilist.StatusDropped, Media: anilist.Media{ID: 1004, Format: "TV", Title: anilist.MediaTitle{Romaji: "Absent Dropped"}}},
		{ID: 5, Status: anilist.StatusCompleted, Media: anilist.Media{ID: 2001, Format: "MOVIE", Title: anilist.MediaTitle{Romaji: "Movie One"}}},
		{ID: 6, Status: anilist.StatusCompleted, Media: anilist.Media{ID: 2002, Format: "MOVIE", Title: anilist.MediaTitle{Romaji: "Movie Two"}}},
	}

	var sonarrListCalls, sonarrLookupCalls, sonarrTagCalls, sonarrEpisodeCalls atomic.Int32
	sonarrSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/api/v3/series":
			if r.URL.Query().Get("tvdbId") != "" {
				t.Errorf("expected bulk GET /api/v3/series during Sync Run, got query %q", r.URL.RawQuery)
			}
			sonarrListCalls.Add(1)
			_ = json.NewEncoder(w).Encode([]servarr.Series{{
				ID:        10,
				TVDBID:    81797,
				Title:     "Multi Show",
				Monitored: true,
				Tags:      []int{1},
				Seasons: []servarr.Season{
					{SeasonNumber: 1, Monitored: false},
					{SeasonNumber: 2, Monitored: true},
				},
			}})
		case r.Method == http.MethodGet && r.URL.Path == "/api/v3/series/lookup":
			sonarrLookupCalls.Add(1)
			http.Error(w, "skyhook should not be called", http.StatusInternalServerError)
		case r.Method == http.MethodGet && r.URL.Path == "/api/v3/tag":
			sonarrTagCalls.Add(1)
			_ = json.NewEncoder(w).Encode([]servarr.Tag{{ID: 1, Label: "anilist-sync"}})
		case r.Method == http.MethodGet && r.URL.Path == "/api/v3/episode":
			sonarrEpisodeCalls.Add(1)
			_ = json.NewEncoder(w).Encode([]servarr.Episode{
				{ID: 101, SeriesID: 10, SeasonNumber: 1, EpisodeNumber: 1, Monitored: false},
				{ID: 201, SeriesID: 10, SeasonNumber: 2, EpisodeNumber: 1, Monitored: true},
			})
		default:
			http.NotFound(w, r)
		}
	}))
	defer sonarrSrv.Close()

	var radarrListCalls, radarrTagCalls atomic.Int32
	radarrSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/api/v3/movie":
			if r.URL.Query().Get("tmdbId") != "" {
				t.Errorf("expected bulk GET /api/v3/movie during Sync Run, got query %q", r.URL.RawQuery)
			}
			radarrListCalls.Add(1)
			_ = json.NewEncoder(w).Encode([]servarr.Movie{
				{ID: 20, TMDBID: 55001, Title: "Movie One", Monitored: false, Tags: []int{1}},
				{ID: 21, TMDBID: 55002, Title: "Movie Two", Monitored: false, Tags: []int{1}},
			})
		case r.Method == http.MethodGet && r.URL.Path == "/api/v3/tag":
			radarrTagCalls.Add(1)
			_ = json.NewEncoder(w).Encode([]servarr.Tag{{ID: 1, Label: "anilist-sync"}})
		default:
			http.NotFound(w, r)
		}
	}))
	defer radarrSrv.Close()

	alSrv := setupMockAniList(t, entries)
	cfg := config.NewDefault()
	cfg.AniListUsername = "testuser"
	cfg.AniListTvStatus = "CURRENT,COMPLETED,DROPPED"
	cfg.AniListMovieStatus = "CURRENT,COMPLETED,DROPPED"
	cfg.UnmonitorCompleted = true
	cfg.UnmonitorDropped = true
	cfg.TagName = "anilist-sync"

	sonarrClient, _ := servarr.NewSonarrClient(sonarrSrv.URL, "key")
	radarrClient, _ := servarr.NewRadarrClient(radarrSrv.URL, "key")
	orc := orchestrator.New(db, cfg, anilist.NewClient(alSrv.URL), sonarrClient, radarrClient)

	report, err := orc.Sync(context.Background(), orchestrator.TriggerScheduled)
	if err != nil {
		t.Fatalf("Sync failed: %v", err)
	}
	if report.Status != orchestrator.SyncStatusSuccess {
		t.Fatalf("expected SUCCESS, got %s (errors: %v)", report.Status, report.Errors)
	}
	if got := sonarrLookupCalls.Load(); got != 0 {
		t.Fatalf("expected 0 SkyHook lookup calls, got %d", got)
	}
	if got := sonarrListCalls.Load(); got != 1 {
		t.Fatalf("expected 1 bulk Sonarr series call, got %d", got)
	}
	if got := sonarrEpisodeCalls.Load(); got != 1 {
		t.Fatalf("expected 1 Sonarr episode fetch across multi-season entries, got %d", got)
	}
	if got := sonarrTagCalls.Load(); got > 1 {
		t.Fatalf("expected at most 1 Sonarr tag fetch, got %d", got)
	}
	if got := radarrListCalls.Load(); got != 1 {
		t.Fatalf("expected 1 bulk Radarr movie call, got %d", got)
	}
	if got := radarrTagCalls.Load(); got > 1 {
		t.Fatalf("expected at most 1 Radarr tag fetch, got %d", got)
	}
}

func TestSync_InvalidatesEpisodeCacheOnMutationWithinRun(t *testing.T) {
	db := setupTestDB(t)
	err := db.Write(context.Background(), func(ctx context.Context, tx *sql.Tx) error {
		_, e1 := tx.ExecContext(ctx, `INSERT INTO mapping_overrides (anilist_id, media_type, tvdb_id, seasons) VALUES (1101, 'SERIES', 81797, '1')`)
		if e1 != nil {
			return e1
		}
		_, e2 := tx.ExecContext(ctx, `INSERT INTO mapping_overrides (anilist_id, media_type, tvdb_id, seasons) VALUES (1102, 'SERIES', 81797, '2')`)
		return e2
	})
	if err != nil {
		t.Fatalf("seed mappings: %v", err)
	}

	entries := []anilist.MediaListEntry{
		{ID: 1, Status: anilist.StatusCompleted, Media: anilist.Media{ID: 1101, Format: "TV", Title: anilist.MediaTitle{Romaji: "Show S1"}}},
		{ID: 2, Status: anilist.StatusCurrent, Media: anilist.Media{ID: 1102, Format: "TV", Title: anilist.MediaTitle{Romaji: "Show S2"}}},
	}

	var episodeCalls, updateCalls atomic.Int32
	sonarrSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/api/v3/series":
			_ = json.NewEncoder(w).Encode([]servarr.Series{{
				ID:        10,
				TVDBID:    81797,
				Title:     "Show",
				Monitored: true,
				Tags:      []int{1},
				Seasons: []servarr.Season{
					{SeasonNumber: 1, Monitored: true},
					{SeasonNumber: 2, Monitored: true},
				},
			}})
		case r.Method == http.MethodGet && r.URL.Path == "/api/v3/tag":
			_ = json.NewEncoder(w).Encode([]servarr.Tag{{ID: 1, Label: "anilist-sync"}})
		case r.Method == http.MethodGet && r.URL.Path == "/api/v3/episode":
			episodeCalls.Add(1)
			_ = json.NewEncoder(w).Encode([]servarr.Episode{
				{ID: 101, SeriesID: 10, SeasonNumber: 1, EpisodeNumber: 1, Monitored: updateCalls.Load() == 0},
				{ID: 201, SeriesID: 10, SeasonNumber: 2, EpisodeNumber: 1, Monitored: true},
			})
		case r.Method == http.MethodPut && r.URL.Path == "/api/v3/series":
			updateCalls.Add(1)
			var body servarr.Series
			_ = json.NewDecoder(r.Body).Decode(&body)
			_ = json.NewEncoder(w).Encode(body)
		default:
			http.NotFound(w, r)
		}
	}))
	defer sonarrSrv.Close()

	alSrv := setupMockAniList(t, entries)
	cfg := config.NewDefault()
	cfg.AniListUsername = "testuser"
	cfg.AniListTvStatus = "CURRENT,COMPLETED"
	cfg.UnmonitorCompleted = true
	cfg.TagName = "anilist-sync"

	sonarrClient, _ := servarr.NewSonarrClient(sonarrSrv.URL, "key")
	orc := orchestrator.New(db, cfg, anilist.NewClient(alSrv.URL), sonarrClient, nil)

	report, err := orc.Sync(context.Background(), orchestrator.TriggerScheduled)
	if err != nil {
		t.Fatalf("Sync failed: %v", err)
	}
	if report.Status != orchestrator.SyncStatusSuccess {
		t.Fatalf("expected SUCCESS, got %s (errors: %v)", report.Status, report.Errors)
	}
	if got := updateCalls.Load(); got != 1 {
		t.Fatalf("expected 1 UpdateSeries call, got %d", got)
	}
	if got := episodeCalls.Load(); got != 2 {
		t.Fatalf("expected 2 episode fetches (re-fetched after mutation), got %d", got)
	}
}

func TestSync_NewMultiSeasonSeriesAddsOnceAndDeduplicatesSkyHookAndTagCreate(t *testing.T) {
	db := setupTestDB(t)
	err := db.Write(context.Background(), func(ctx context.Context, tx *sql.Tx) error {
		_, e1 := tx.ExecContext(ctx, `INSERT INTO mapping_overrides (anilist_id, media_type, tvdb_id, seasons) VALUES (1201, 'SERIES', 77777, '1')`)
		if e1 != nil {
			return e1
		}
		_, e2 := tx.ExecContext(ctx, `INSERT INTO mapping_overrides (anilist_id, media_type, tvdb_id, seasons) VALUES (1202, 'SERIES', 77777, '2')`)
		return e2
	})
	if err != nil {
		t.Fatalf("seed mappings: %v", err)
	}

	entries := []anilist.MediaListEntry{
		{ID: 1, Status: anilist.StatusCurrent, Media: anilist.Media{ID: 1201, Format: "TV", Title: anilist.MediaTitle{Romaji: "Brand New S1"}}},
		{ID: 2, Status: anilist.StatusCurrent, Media: anilist.Media{ID: 1202, Format: "TV", Title: anilist.MediaTitle{Romaji: "Brand New S2"}}},
	}

	var lookupCalls, addCalls, updateCalls, tagGetCalls, tagCreateCalls atomic.Int32
	sonarrSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/api/v3/series":
			_ = json.NewEncoder(w).Encode([]servarr.Series{})
		case r.Method == http.MethodGet && r.URL.Path == "/api/v3/series/lookup":
			lookupCalls.Add(1)
			_ = json.NewEncoder(w).Encode([]servarr.Series{{
				TVDBID: 77777,
				Title:  "Brand New",
				Seasons: []servarr.Season{
					{SeasonNumber: 1, Monitored: true},
					{SeasonNumber: 2, Monitored: true},
				},
			}})
		case r.Method == http.MethodGet && r.URL.Path == "/api/v3/tag":
			tagGetCalls.Add(1)
			_ = json.NewEncoder(w).Encode([]servarr.Tag{})
		case r.Method == http.MethodPost && r.URL.Path == "/api/v3/tag":
			tagCreateCalls.Add(1)
			_ = json.NewEncoder(w).Encode(servarr.Tag{ID: 99, Label: "anilist-sync"})
		case r.Method == http.MethodPost && r.URL.Path == "/api/v3/series":
			addCalls.Add(1)
			var req servarr.AddSeriesRequest
			_ = json.NewDecoder(r.Body).Decode(&req)
			_ = json.NewEncoder(w).Encode(servarr.Series{
				ID:        50,
				TVDBID:    req.TVDBID,
				Title:     req.Title,
				Monitored: req.Monitored,
				Seasons:   req.Seasons,
				Tags:      req.Tags,
			})
		case r.Method == http.MethodGet && r.URL.Path == "/api/v3/episode":
			_ = json.NewEncoder(w).Encode([]servarr.Episode{
				{ID: 1, SeriesID: 50, SeasonNumber: 1, EpisodeNumber: 1, Monitored: true},
				{ID: 2, SeriesID: 50, SeasonNumber: 2, EpisodeNumber: 1, Monitored: false},
			})
		case r.Method == http.MethodPut && r.URL.Path == "/api/v3/series":
			updateCalls.Add(1)
			var body servarr.Series
			_ = json.NewDecoder(r.Body).Decode(&body)
			_ = json.NewEncoder(w).Encode(body)
		case r.Method == http.MethodPost && r.URL.Path == "/api/v3/command":
			_ = json.NewEncoder(w).Encode(servarr.Command{ID: 1, Name: "SeasonSearch"})
		default:
			http.NotFound(w, r)
		}
	}))
	defer sonarrSrv.Close()

	alSrv := setupMockAniList(t, entries)
	cfg := config.NewDefault()
	cfg.AniListUsername = "testuser"
	cfg.TagName = "anilist-sync"

	sonarrClient, _ := servarr.NewSonarrClient(sonarrSrv.URL, "key")
	orc := orchestrator.New(db, cfg, anilist.NewClient(alSrv.URL), sonarrClient, nil)

	report, err := orc.Sync(context.Background(), orchestrator.TriggerScheduled)
	if err != nil {
		t.Fatalf("Sync failed: %v", err)
	}
	if report.Status != orchestrator.SyncStatusSuccess {
		t.Fatalf("expected SUCCESS, got %s (errors: %v)", report.Status, report.Errors)
	}
	if got := lookupCalls.Load(); got != 1 {
		t.Fatalf("expected 1 SkyHook metadata call, got %d", got)
	}
	if got := addCalls.Load(); got != 1 {
		t.Fatalf("expected 1 AddSeries call (second entry sees cached series), got %d", got)
	}
	if got := updateCalls.Load(); got != 1 {
		t.Fatalf("expected 1 UpdateSeries call for season 2, got %d", got)
	}
	if got := tagGetCalls.Load(); got != 1 {
		t.Fatalf("expected 1 GET /api/v3/tag call, got %d", got)
	}
	if got := tagCreateCalls.Load(); got != 1 {
		t.Fatalf("expected 1 POST /api/v3/tag call, got %d", got)
	}
}

func TestSync_DryRunDeduplicatesSkyHookAndDoesNotMutateCachedSeries(t *testing.T) {
	db := setupTestDB(t)
	err := db.Write(context.Background(), func(ctx context.Context, tx *sql.Tx) error {
		stmts := []string{
			// Absent multi-season show (both entries in dry-run should share 1 SkyHook call)
			`INSERT INTO mapping_overrides (anilist_id, media_type, tvdb_id, seasons) VALUES (1301, 'SERIES', 88888, '1')`,
			`INSERT INTO mapping_overrides (anilist_id, media_type, tvdb_id, seasons) VALUES (1302, 'SERIES', 88888, '2')`,
			// Existing show where two entries reference the same unmonitored season in dry-run
			`INSERT INTO mapping_overrides (anilist_id, media_type, tvdb_id, seasons) VALUES (1303, 'SERIES', 88889, '2')`,
			`INSERT INTO mapping_overrides (anilist_id, media_type, tvdb_id, seasons) VALUES (1304, 'SERIES', 88889, '2')`,
		}
		for _, stmt := range stmts {
			if _, execErr := tx.ExecContext(ctx, stmt); execErr != nil {
				return execErr
			}
		}
		return nil
	})
	if err != nil {
		t.Fatalf("seed mappings: %v", err)
	}

	entries := []anilist.MediaListEntry{
		{ID: 1, Status: anilist.StatusCurrent, Media: anilist.Media{ID: 1301, Format: "TV", Title: anilist.MediaTitle{Romaji: "DryRun New S1"}}},
		{ID: 2, Status: anilist.StatusCurrent, Media: anilist.Media{ID: 1302, Format: "TV", Title: anilist.MediaTitle{Romaji: "DryRun New S2"}}},
		{ID: 3, Status: anilist.StatusCurrent, Media: anilist.Media{ID: 1303, Format: "TV", Title: anilist.MediaTitle{Romaji: "DryRun Existing A"}}},
		{ID: 4, Status: anilist.StatusCompleted, Media: anilist.Media{ID: 1304, Format: "TV", Title: anilist.MediaTitle{Romaji: "DryRun Existing B"}}},
	}

	var lookupCalls atomic.Int32
	sonarrSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/api/v3/series":
			_ = json.NewEncoder(w).Encode([]servarr.Series{{
				ID:        60,
				TVDBID:    88889,
				Title:     "DryRun Existing",
				Monitored: true,
				Tags:      []int{1},
				Seasons: []servarr.Season{
					{SeasonNumber: 1, Monitored: true},
					{SeasonNumber: 2, Monitored: false},
				},
			}})
		case r.Method == http.MethodGet && r.URL.Path == "/api/v3/tag":
			_ = json.NewEncoder(w).Encode([]servarr.Tag{{ID: 1, Label: "anilist-sync"}})
		case r.Method == http.MethodGet && r.URL.Path == "/api/v3/series/lookup":
			lookupCalls.Add(1)
			_ = json.NewEncoder(w).Encode([]servarr.Series{{
				TVDBID: 88888,
				Title:  "DryRun New",
				Seasons: []servarr.Season{
					{SeasonNumber: 1, Monitored: true},
					{SeasonNumber: 2, Monitored: true},
				},
			}})
		case r.Method == http.MethodGet && r.URL.Path == "/api/v3/episode":
			_ = json.NewEncoder(w).Encode([]servarr.Episode{
				{ID: 1, SeriesID: 60, SeasonNumber: 2, EpisodeNumber: 1, Monitored: false},
			})
		default:
			http.NotFound(w, r)
		}
	}))
	defer sonarrSrv.Close()

	alSrv := setupMockAniList(t, entries)
	cfg := config.NewDefault()
	cfg.AniListUsername = "testuser"
	cfg.AniListTvStatus = "CURRENT,COMPLETED"
	cfg.UnmonitorCompleted = true
	cfg.DryRunMode = true
	cfg.TagName = "anilist-sync"

	sonarrClient, _ := servarr.NewSonarrClient(sonarrSrv.URL, "key")
	orc := orchestrator.New(db, cfg, anilist.NewClient(alSrv.URL), sonarrClient, nil)

	report, err := orc.Sync(context.Background(), orchestrator.TriggerScheduled)
	if err != nil {
		t.Fatalf("Sync failed: %v", err)
	}
	if report.Status != orchestrator.SyncStatusSuccess {
		t.Fatalf("expected SUCCESS, got %s (errors: %v)", report.Status, report.Errors)
	}
	if got := lookupCalls.Load(); got != 1 {
		t.Fatalf("expected 1 deduplicated SkyHook call in dry-run, got %d", got)
	}
	staged, err := orc.GetStagedActions(context.Background(), orchestrator.StagedStatusPending)
	if err != nil {
		t.Fatalf("GetStagedActions: %v", err)
	}
	// If dry-run corrupted the cached Series.Seasons[1].Monitored = true, entry 1304 (COMPLETED) would falsely stage ActionUnmonitorSeason.
	monitorCount, unmonitorCount := 0, 0
	for _, a := range staged {
		if a.ActionType == orchestrator.ActionMonitorSeason {
			monitorCount++
		}
		if a.ActionType == orchestrator.ActionUnmonitorSeason {
			unmonitorCount++
		}
	}
	if monitorCount != 1 || unmonitorCount != 0 {
		t.Fatalf("expected 1 MONITOR_SEASON and 0 UNMONITOR_SEASON (cached series must remain unmutated), got monitor=%d unmonitor=%d", monitorCount, unmonitorCount)
	}
}

func TestSync_SkyHook503FailsNewSeriesWithoutAdding(t *testing.T) {
	db := setupTestDB(t)
	err := db.Write(context.Background(), func(ctx context.Context, tx *sql.Tx) error {
		_, e1 := tx.ExecContext(ctx, `INSERT INTO mapping_overrides (anilist_id, media_type, tvdb_id, seasons) VALUES (1401, 'SERIES', 66666, '1')`)
		if e1 != nil {
			return e1
		}
		_, e2 := tx.ExecContext(ctx, `INSERT INTO mapping_overrides (anilist_id, media_type, tvdb_id, seasons) VALUES (1402, 'SERIES', 66666, '2')`)
		return e2
	})
	if err != nil {
		t.Fatalf("seed mapping: %v", err)
	}

	entries := []anilist.MediaListEntry{
		{ID: 1, Status: anilist.StatusCurrent, Media: anilist.Media{ID: 1401, Format: "TV", Title: anilist.MediaTitle{Romaji: "Failing SkyHook Show S1"}}},
		{ID: 2, Status: anilist.StatusCurrent, Media: anilist.Media{ID: 1402, Format: "TV", Title: anilist.MediaTitle{Romaji: "Failing SkyHook Show S2"}}},
	}

	var lookupCalls, addCalls atomic.Int32
	sonarrSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/api/v3/series":
			_ = json.NewEncoder(w).Encode([]servarr.Series{})
		case r.Method == http.MethodGet && r.URL.Path == "/api/v3/series/lookup":
			lookupCalls.Add(1)
			http.Error(w, "skyhook 503", http.StatusServiceUnavailable)
		case r.Method == http.MethodPost && r.URL.Path == "/api/v3/series":
			addCalls.Add(1)
			http.Error(w, "should not add", http.StatusInternalServerError)
		default:
			http.NotFound(w, r)
		}
	}))
	defer sonarrSrv.Close()

	alSrv := setupMockAniList(t, entries)
	cfg := config.NewDefault()
	cfg.AniListUsername = "testuser"

	sonarrClient, _ := servarr.NewSonarrClient(sonarrSrv.URL, "key")
	orc := orchestrator.New(db, cfg, anilist.NewClient(alSrv.URL), sonarrClient, nil)

	report, err := orc.Sync(context.Background(), orchestrator.TriggerScheduled)
	if err != nil {
		t.Fatalf("Sync returned err: %v", err)
	}
	if lookupCalls.Load() != 1 {
		t.Fatalf("expected 1 deduplicated SkyHook call for shared tvdbId, got %d", lookupCalls.Load())
	}
	if addCalls.Load() != 0 {
		t.Fatalf("expected 0 AddSeries calls on SkyHook 503, got %d", addCalls.Load())
	}
	if len(report.Errors) != 2 {
		t.Fatalf("expected 2 item errors, got %v", report.Errors)
	}
	if report.Status != orchestrator.SyncStatusFailed {
		t.Fatalf("expected FAILED status, got %s", report.Status)
	}
}

func TestSync_DoesNotCacheEmptyEpisodesForSeriesAddedInSameRun(t *testing.T) {
	db := setupTestDB(t)
	err := db.Write(context.Background(), func(ctx context.Context, tx *sql.Tx) error {
		stmts := []string{
			`INSERT INTO mapping_overrides (anilist_id, media_type, tvdb_id, seasons) VALUES (1451, 'SERIES', 71111, '1')`,
			`INSERT INTO mapping_overrides (anilist_id, media_type, tvdb_id, seasons) VALUES (1452, 'SERIES', 71111, '2')`,
			`INSERT INTO mapping_overrides (anilist_id, media_type, tvdb_id, seasons) VALUES (1453, 'SERIES', 71111, '2')`,
		}
		for _, s := range stmts {
			if _, execErr := tx.ExecContext(ctx, s); execErr != nil {
				return execErr
			}
		}
		return nil
	})
	if err != nil {
		t.Fatalf("seed mappings: %v", err)
	}

	entries := []anilist.MediaListEntry{
		{ID: 1, Status: anilist.StatusCurrent, Media: anilist.Media{ID: 1451, Format: "TV", Title: anilist.MediaTitle{Romaji: "Async Refresh S1"}}},
		{ID: 2, Status: anilist.StatusCompleted, Media: anilist.Media{ID: 1452, Format: "TV", Title: anilist.MediaTitle{Romaji: "Async Refresh S2a"}}},
		{ID: 3, Status: anilist.StatusCompleted, Media: anilist.Media{ID: 1453, Format: "TV", Title: anilist.MediaTitle{Romaji: "Async Refresh S2b"}}},
	}

	var epCalls atomic.Int32
	sonarrSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/api/v3/series":
			_ = json.NewEncoder(w).Encode([]servarr.Series{})
		case r.Method == http.MethodGet && r.URL.Path == "/api/v3/series/lookup":
			_ = json.NewEncoder(w).Encode([]servarr.Series{{
				TVDBID: 71111,
				Title:  "Async Refresh",
				Seasons: []servarr.Season{
					{SeasonNumber: 1, Monitored: true},
					{SeasonNumber: 2, Monitored: false},
				},
			}})
		case r.Method == http.MethodGet && r.URL.Path == "/api/v3/tag":
			_ = json.NewEncoder(w).Encode([]servarr.Tag{{ID: 1, Label: "anilist-sync"}})
		case r.Method == http.MethodPost && r.URL.Path == "/api/v3/series":
			var req servarr.AddSeriesRequest
			_ = json.NewDecoder(r.Body).Decode(&req)
			_ = json.NewEncoder(w).Encode(servarr.Series{
				ID:        71,
				TVDBID:    req.TVDBID,
				Title:     req.Title,
				Monitored: req.Monitored,
				Seasons:   req.Seasons,
				Tags:      req.Tags,
			})
		case r.Method == http.MethodGet && r.URL.Path == "/api/v3/episode":
			n := epCalls.Add(1)
			if n == 1 {
				// First fetch after AddSeries sees empty episodes while Sonarr refreshes asynchronously.
				_ = json.NewEncoder(w).Encode([]servarr.Episode{})
				return
			}
			_ = json.NewEncoder(w).Encode([]servarr.Episode{
				{ID: 1, SeriesID: 71, SeasonNumber: 2, EpisodeNumber: 1, Monitored: false},
			})
		default:
			http.NotFound(w, r)
		}
	}))
	defer sonarrSrv.Close()

	alSrv := setupMockAniList(t, entries)
	cfg := config.NewDefault()
	cfg.AniListUsername = "testuser"
	cfg.AniListTvStatus = "CURRENT,COMPLETED"

	sonarrClient, _ := servarr.NewSonarrClient(sonarrSrv.URL, "key")
	orc := orchestrator.New(db, cfg, anilist.NewClient(alSrv.URL), sonarrClient, nil)

	report, err := orc.Sync(context.Background(), orchestrator.TriggerScheduled)
	if err != nil {
		t.Fatalf("Sync failed: %v", err)
	}
	if report.Status != orchestrator.SyncStatusSuccess {
		t.Fatalf("expected SUCCESS, got %s (errors: %v)", report.Status, report.Errors)
	}
	// Call 1 returned [] (must NOT be cached); call 2 re-fetched and got non-empty episodes.
	if got := epCalls.Load(); got != 2 {
		t.Fatalf("expected 2 episode fetches (empty result after AddSeries must not be cached), got %d", got)
	}
}

func TestSync_DoesNotCacheEmptyEpisodesForPreExistingSeries(t *testing.T) {
	db := setupTestDB(t)
	err := db.Write(context.Background(), func(ctx context.Context, tx *sql.Tx) error {
		stmts := []string{
			`INSERT INTO mapping_overrides (anilist_id, media_type, tvdb_id, seasons) VALUES (1461, 'SERIES', 72222, '1')`,
			`INSERT INTO mapping_overrides (anilist_id, media_type, tvdb_id, seasons) VALUES (1462, 'SERIES', 72222, '2')`,
			`INSERT INTO mapping_overrides (anilist_id, media_type, tvdb_id, seasons) VALUES (1463, 'SERIES', 72222, '2')`,
		}
		for _, s := range stmts {
			if _, execErr := tx.ExecContext(ctx, s); execErr != nil {
				return execErr
			}
		}
		return nil
	})
	if err != nil {
		t.Fatalf("seed mappings: %v", err)
	}

	entries := []anilist.MediaListEntry{
		{ID: 1, Status: anilist.StatusCompleted, Media: anilist.Media{ID: 1461, Format: "TV", Title: anilist.MediaTitle{Romaji: "PreExisting S1"}}},
		{ID: 2, Status: anilist.StatusCompleted, Media: anilist.Media{ID: 1462, Format: "TV", Title: anilist.MediaTitle{Romaji: "PreExisting S2a"}}},
		{ID: 3, Status: anilist.StatusCompleted, Media: anilist.Media{ID: 1463, Format: "TV", Title: anilist.MediaTitle{Romaji: "PreExisting S2b"}}},
	}

	var epCalls atomic.Int32
	sonarrSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/api/v3/series":
			_ = json.NewEncoder(w).Encode([]servarr.Series{{
				ID:        72,
				TVDBID:    72222,
				Title:     "PreExisting Show",
				Monitored: true,
				Seasons: []servarr.Season{
					{SeasonNumber: 1, Monitored: false},
					{SeasonNumber: 2, Monitored: false},
				},
			}})
		case r.Method == http.MethodGet && r.URL.Path == "/api/v3/episode":
			n := epCalls.Add(1)
			if n == 1 {
				_ = json.NewEncoder(w).Encode([]servarr.Episode{})
				return
			}
			_ = json.NewEncoder(w).Encode([]servarr.Episode{
				{ID: 1, SeriesID: 72, SeasonNumber: 2, EpisodeNumber: 1, Monitored: false},
			})
		default:
			http.NotFound(w, r)
		}
	}))
	defer sonarrSrv.Close()

	alSrv := setupMockAniList(t, entries)
	cfg := config.NewDefault()
	cfg.AniListUsername = "testuser"
	cfg.AniListTvStatus = "CURRENT,COMPLETED"

	sonarrClient, _ := servarr.NewSonarrClient(sonarrSrv.URL, "key")
	orc := orchestrator.New(db, cfg, anilist.NewClient(alSrv.URL), sonarrClient, nil)

	report, err := orc.Sync(context.Background(), orchestrator.TriggerScheduled)
	if err != nil {
		t.Fatalf("Sync failed: %v", err)
	}
	if report.Status != orchestrator.SyncStatusSuccess {
		t.Fatalf("expected SUCCESS, got %s (errors: %v)", report.Status, report.Errors)
	}
	// Call 1 returned [] (must NOT be cached); call 2 returned non-empty episodes and IS cached for entry 3.
	if got := epCalls.Load(); got != 2 {
		t.Fatalf("expected 2 episode fetches (empty result not cached, non-empty cached), got %d", got)
	}
}

func TestSync_BulkFetchLazyAndLatchesFailure(t *testing.T) {
	t.Run("sonarr down with no radarr items latches error and reports FAILED", func(t *testing.T) {
		db := setupTestDB(t)
		err := db.Write(context.Background(), func(ctx context.Context, tx *sql.Tx) error {
			for i := 0; i < 3; i++ {
				if _, e := tx.ExecContext(ctx, `INSERT INTO mapping_overrides (anilist_id, media_type, tvdb_id, seasons) VALUES (?, 'SERIES', ?, '1')`, 1500+i, 50000+i); e != nil {
					return e
				}
			}
			return nil
		})
		if err != nil {
			t.Fatalf("seed mappings: %v", err)
		}

		entries := []anilist.MediaListEntry{
			{ID: 1, Status: anilist.StatusCurrent, Media: anilist.Media{ID: 1500, Format: "TV", Title: anilist.MediaTitle{Romaji: "S1"}}},
			{ID: 2, Status: anilist.StatusCurrent, Media: anilist.Media{ID: 1501, Format: "TV", Title: anilist.MediaTitle{Romaji: "S2"}}},
			{ID: 3, Status: anilist.StatusCurrent, Media: anilist.Media{ID: 1502, Format: "TV", Title: anilist.MediaTitle{Romaji: "S3"}}},
		}

		var sonarrCalls, radarrCalls atomic.Int32
		sonarrSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			sonarrCalls.Add(1)
			http.Error(w, "sonarr down", http.StatusInternalServerError)
		}))
		defer sonarrSrv.Close()

		radarrSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			radarrCalls.Add(1)
			_ = json.NewEncoder(w).Encode([]servarr.Movie{})
		}))
		defer radarrSrv.Close()

		alSrv := setupMockAniList(t, entries)
		cfg := config.NewDefault()
		cfg.AniListUsername = "testuser"

		sonarrClient, _ := servarr.NewSonarrClient(sonarrSrv.URL, "key")
		radarrClient, _ := servarr.NewRadarrClient(radarrSrv.URL, "key")
		orc := orchestrator.New(db, cfg, anilist.NewClient(alSrv.URL), sonarrClient, radarrClient)

		report, err := orc.Sync(context.Background(), orchestrator.TriggerScheduled)
		if err != nil {
			t.Fatalf("Sync returned err: %v", err)
		}
		if got := sonarrCalls.Load(); got != 1 {
			t.Fatalf("expected 1 latched Sonarr call, got %d", got)
		}
		if got := radarrCalls.Load(); got != 0 {
			t.Fatalf("expected 0 Radarr calls (lazy load unused), got %d", got)
		}
		if len(report.Errors) != 1 {
			t.Fatalf("expected 1 latched error, got %d: %v", len(report.Errors), report.Errors)
		}
		if report.Status != orchestrator.SyncStatusFailed {
			t.Fatalf("expected FAILED when all dispatched items failed, got %s", report.Status)
		}
	})

	t.Run("sonarr down while radarr succeeds reports PARTIAL", func(t *testing.T) {
		db := setupTestDB(t)
		err := db.Write(context.Background(), func(ctx context.Context, tx *sql.Tx) error {
			stmts := []string{
				`INSERT INTO mapping_overrides (anilist_id, media_type, tvdb_id, seasons) VALUES (1600, 'SERIES', 51000, '1')`,
				`INSERT INTO mapping_overrides (anilist_id, media_type, tvdb_id, seasons) VALUES (1601, 'SERIES', 51001, '1')`,
				`INSERT INTO mapping_overrides (anilist_id, media_type, tmdb_id) VALUES (1602, 'MOVIE', 61000)`,
			}
			for _, s := range stmts {
				if _, e := tx.ExecContext(ctx, s); e != nil {
					return e
				}
			}
			return nil
		})
		if err != nil {
			t.Fatalf("seed mappings: %v", err)
		}

		entries := []anilist.MediaListEntry{
			{ID: 1, Status: anilist.StatusCurrent, Media: anilist.Media{ID: 1600, Format: "TV", Title: anilist.MediaTitle{Romaji: "S1"}}},
			{ID: 2, Status: anilist.StatusCurrent, Media: anilist.Media{ID: 1601, Format: "TV", Title: anilist.MediaTitle{Romaji: "S2"}}},
			{ID: 3, Status: anilist.StatusCurrent, Media: anilist.Media{ID: 1602, Format: "MOVIE", Title: anilist.MediaTitle{Romaji: "M1"}}},
		}

		var sonarrCalls, radarrCalls atomic.Int32
		sonarrSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			sonarrCalls.Add(1)
			http.Error(w, "sonarr down", http.StatusInternalServerError)
		}))
		defer sonarrSrv.Close()

		radarrSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			radarrCalls.Add(1)
			w.Header().Set("Content-Type", "application/json")
			if r.URL.Path == "/api/v3/movie" {
				_ = json.NewEncoder(w).Encode([]servarr.Movie{{ID: 1, TMDBID: 61000, Title: "M1", Monitored: true}})
				return
			}
			http.NotFound(w, r)
		}))
		defer radarrSrv.Close()

		alSrv := setupMockAniList(t, entries)
		cfg := config.NewDefault()
		cfg.AniListUsername = "testuser"

		sonarrClient, _ := servarr.NewSonarrClient(sonarrSrv.URL, "key")
		radarrClient, _ := servarr.NewRadarrClient(radarrSrv.URL, "key")
		orc := orchestrator.New(db, cfg, anilist.NewClient(alSrv.URL), sonarrClient, radarrClient)

		report, err := orc.Sync(context.Background(), orchestrator.TriggerScheduled)
		if err != nil {
			t.Fatalf("Sync returned err: %v", err)
		}
		if got := sonarrCalls.Load(); got != 1 {
			t.Fatalf("expected 1 latched Sonarr call, got %d", got)
		}
		if got := radarrCalls.Load(); got != 1 {
			t.Fatalf("expected 1 Radarr call, got %d", got)
		}
		if report.Status != orchestrator.SyncStatusPartial {
			t.Fatalf("expected PARTIAL when Radarr succeeded and Sonarr failed, got %s", report.Status)
		}
	})

	t.Run("sonarr down with unconfigured radarr and review-blocked series still reports FAILED", func(t *testing.T) {
		db := setupTestDB(t)
		err := db.Write(context.Background(), func(ctx context.Context, tx *sql.Tx) error {
			stmts := []string{
				`INSERT INTO mapping_overrides (anilist_id, media_type, tvdb_id, seasons) VALUES (1700, 'SERIES', 52000, '1')`,
				`INSERT INTO mapping_overrides (anilist_id, media_type, tvdb_id, seasons) VALUES (1701, 'SERIES', 52001, '1')`,
				`INSERT INTO mapping_overrides (anilist_id, media_type, tmdb_id) VALUES (1702, 'MOVIE', 62000)`,
				`INSERT INTO review_queue (id, anilist_id, title_romaji, media_type, reason, candidates_json, status) VALUES (99, 1799, 'Blocked', 'SERIES', 'UNMAPPED', '[]', 'PENDING')`,
				`INSERT INTO review_preparations (review_id, endpoint, tvdb_id, series_id, token, created) VALUES (99, 'http://sonarr.local', 52001, 0, 'tok', 1)`,
			}
			for _, s := range stmts {
				if _, e := tx.ExecContext(ctx, s); e != nil {
					return e
				}
			}
			return nil
		})
		if err != nil {
			t.Fatalf("seed mappings: %v", err)
		}

		entries := []anilist.MediaListEntry{
			{ID: 1, Status: anilist.StatusCurrent, Media: anilist.Media{ID: 1700, Format: "TV", Title: anilist.MediaTitle{Romaji: "S1"}}},
			{ID: 2, Status: anilist.StatusCurrent, Media: anilist.Media{ID: 1701, Format: "TV", Title: anilist.MediaTitle{Romaji: "S2 Blocked"}}},
			{ID: 3, Status: anilist.StatusCurrent, Media: anilist.Media{ID: 1702, Format: "MOVIE", Title: anilist.MediaTitle{Romaji: "M1 Unconfigured Radarr"}}},
		}

		sonarrSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			http.Error(w, "sonarr down", http.StatusInternalServerError)
		}))
		defer sonarrSrv.Close()

		alSrv := setupMockAniList(t, entries)
		cfg := config.NewDefault()
		cfg.AniListUsername = "testuser"

		sonarrClient, _ := servarr.NewSonarrClient(sonarrSrv.URL, "key")
		// Radarr client is nil (Sonarr-only setup).
		orc := orchestrator.New(db, cfg, anilist.NewClient(alSrv.URL), sonarrClient, nil)

		report, err := orc.Sync(context.Background(), orchestrator.TriggerScheduled)
		if err != nil {
			t.Fatalf("Sync returned err: %v", err)
		}
		if report.Status != orchestrator.SyncStatusFailed {
			t.Fatalf("expected FAILED when only non-skipped dispatch failed, got %s", report.Status)
		}
	})
}

func TestPrepareReview_LocalFirstThenSkyHookFallback(t *testing.T) {
	t.Run("uses local library without SkyHook when series exists", func(t *testing.T) {
		db := setupTestDB(t)
		var reviewID int64
		err := db.Write(context.Background(), func(ctx context.Context, tx *sql.Tx) error {
			res, e := tx.ExecContext(ctx, `INSERT INTO review_queue (anilist_id, title_romaji, media_type, reason, candidates_json, status) VALUES (3001, 'Existing Review', 'SERIES', 'UNMAPPED', '[]', 'PENDING')`)
			if e != nil {
				return e
			}
			reviewID, e = res.LastInsertId()
			return e
		})
		if err != nil {
			t.Fatalf("insert review: %v", err)
		}

		var localCalls, skyhookCalls atomic.Int32
		sonarrSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			switch {
			case r.Method == http.MethodGet && r.URL.Path == "/api/v3/series" && r.URL.Query().Get("tvdbId") == "81797":
				localCalls.Add(1)
				_ = json.NewEncoder(w).Encode([]servarr.Series{{ID: 44, TVDBID: 81797, Title: "Existing Show"}})
			case r.Method == http.MethodGet && r.URL.Path == "/api/v3/series/lookup":
				skyhookCalls.Add(1)
				http.Error(w, "unexpected skyhook call", http.StatusInternalServerError)
			case r.Method == http.MethodGet && r.URL.Path == "/api/v3/series/44":
				_ = json.NewEncoder(w).Encode(servarr.Series{ID: 44, TVDBID: 81797, Title: "Existing Show"})
			case r.Method == http.MethodGet && r.URL.Path == "/api/v3/episode":
				_ = json.NewEncoder(w).Encode([]servarr.Episode{{ID: 1, SeriesID: 44, SeasonNumber: 1, EpisodeNumber: 1}})
			default:
				http.NotFound(w, r)
			}
		}))
		defer sonarrSrv.Close()

		cfg := config.NewDefault()
		sonarrClient, _ := servarr.NewSonarrClient(sonarrSrv.URL, "key")
		orc := orchestrator.New(db, cfg, nil, sonarrClient, nil)

		prep, err := orc.PrepareReview(context.Background(), int(reviewID), 81797)
		if err != nil {
			t.Fatalf("PrepareReview failed: %v", err)
		}
		if prep.Created {
			t.Fatalf("expected Created=false for existing local series")
		}
		if localCalls.Load() != 1 || skyhookCalls.Load() != 0 {
			t.Fatalf("expected local=1 skyhook=0, got local=%d skyhook=%d", localCalls.Load(), skyhookCalls.Load())
		}
	})

	t.Run("falls back to SkyHook when series absent locally", func(t *testing.T) {
		db := setupTestDB(t)
		var reviewID int64
		err := db.Write(context.Background(), func(ctx context.Context, tx *sql.Tx) error {
			res, e := tx.ExecContext(ctx, `INSERT INTO review_queue (anilist_id, title_romaji, media_type, reason, candidates_json, status) VALUES (3002, 'Absent Review', 'SERIES', 'UNMAPPED', '[]', 'PENDING')`)
			if e != nil {
				return e
			}
			reviewID, e = res.LastInsertId()
			return e
		})
		if err != nil {
			t.Fatalf("insert review: %v", err)
		}

		var localCalls, skyhookCalls atomic.Int32
		sonarrSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			switch {
			case r.Method == http.MethodGet && r.URL.Path == "/api/v3/series" && r.URL.Query().Get("tvdbId") == "91234":
				localCalls.Add(1)
				_ = json.NewEncoder(w).Encode([]servarr.Series{})
			case r.Method == http.MethodGet && r.URL.Path == "/api/v3/series/lookup":
				skyhookCalls.Add(1)
				_ = json.NewEncoder(w).Encode([]servarr.Series{{
					TVDBID:  91234,
					Title:   "Absent Show",
					Seasons: []servarr.Season{{SeasonNumber: 1, Monitored: true}},
				}})
			case r.Method == http.MethodGet && r.URL.Path == "/api/v3/tag":
				_ = json.NewEncoder(w).Encode([]servarr.Tag{{ID: 1, Label: "anilist-sync"}})
			case r.Method == http.MethodPost && r.URL.Path == "/api/v3/tag":
				_ = json.NewEncoder(w).Encode(servarr.Tag{ID: 2, Label: "anilist-review-tok"})
			case r.Method == http.MethodPost && r.URL.Path == "/api/v3/series":
				_ = json.NewEncoder(w).Encode(servarr.Series{ID: 77, TVDBID: 91234, Title: "Absent Show", Tags: []int{2, 1}})
			case r.Method == http.MethodGet && r.URL.Path == "/api/v3/series/77":
				_ = json.NewEncoder(w).Encode(servarr.Series{ID: 77, TVDBID: 91234, Title: "Absent Show", Tags: []int{2, 1}})
			case r.Method == http.MethodGet && r.URL.Path == "/api/v3/episode":
				_ = json.NewEncoder(w).Encode([]servarr.Episode{{ID: 1, SeriesID: 77, SeasonNumber: 1, EpisodeNumber: 1}})
			case r.Method == http.MethodGet && r.URL.Path == "/api/v3/command":
				_ = json.NewEncoder(w).Encode([]servarr.Command{})
			default:
				http.NotFound(w, r)
			}
		}))
		defer sonarrSrv.Close()

		cfg := config.NewDefault()
		cfg.SonarrQualityProfileID = 1
		cfg.SonarrRootFolderPath = "/tv"
		sonarrClient, _ := servarr.NewSonarrClient(sonarrSrv.URL, "key")
		orc := orchestrator.New(db, cfg, nil, sonarrClient, nil)

		prep, err := orc.PrepareReview(context.Background(), int(reviewID), 91234)
		if err != nil {
			t.Fatalf("PrepareReview failed: %v", err)
		}
		if !prep.Created {
			t.Fatalf("expected Created=true for absent series")
		}
		if localCalls.Load() != 1 || skyhookCalls.Load() != 1 {
			t.Fatalf("expected local=1 skyhook=1, got local=%d skyhook=%d", localCalls.Load(), skyhookCalls.Load())
		}
	})
}
