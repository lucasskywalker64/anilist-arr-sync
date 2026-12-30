package orchestrator_test

import (
	"context"
	"database/sql"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/lucasskywalker64/anilist-arr-sync/internal/anilist"
	"github.com/lucasskywalker64/anilist-arr-sync/internal/config"
	"github.com/lucasskywalker64/anilist-arr-sync/internal/orchestrator"
	"github.com/lucasskywalker64/anilist-arr-sync/internal/servarr"
	"github.com/lucasskywalker64/anilist-arr-sync/internal/storage"
)

func TestActivityHistory_LiveSyncMutationsAndDeduplication(t *testing.T) {
	t.Parallel()

	db := setupTestDB(t)
	ctx := context.Background()

	// Seed Fribb mappings for:
	// 101: Movie added to Radarr
	// 102: Movie dropped -> unmonitored + file deleted
	// 103: Series added to Sonarr
	// 104: Series watching -> watched episodes unmonitored & deleted (batched into 1 row each)
	// 105: Unmapped series -> queued for review (deduplicated on 2nd sync)
	if err := db.Write(ctx, func(ctx context.Context, tx *sql.Tx) error {
		stmts := []string{
			`INSERT INTO fribb_entries (anilist_id, tmdb_id, media_type) VALUES (101, 501, 'MOVIE');`,
			`INSERT INTO fribb_entries (anilist_id, tmdb_id, media_type) VALUES (102, 502, 'MOVIE');`,
			`INSERT INTO fribb_entries (anilist_id, tvdb_id, media_type, tvdb_season) VALUES (103, 603, 'TV', 1);`,
			`INSERT INTO fribb_entries (anilist_id, tvdb_id, media_type, tvdb_season) VALUES (104, 604, 'TV', 1);`,
		}
		for _, s := range stmts {
			if _, err := tx.ExecContext(ctx, s); err != nil {
				return err
			}
		}
		return nil
	}); err != nil {
		t.Fatalf("seed fribb failed: %v", err)
	}

	oldUpdate := time.Now().Add(-48 * time.Hour).Unix()
	entries := []anilist.MediaListEntry{
		{
			Status: anilist.StatusCurrent,
			Media: anilist.Media{
				ID:     101,
				Format: "MOVIE",
				Title:  anilist.MediaTitle{Romaji: "Kimi no Na wa.", English: "Your Name."},
			},
		},
		{
			Status:    anilist.StatusDropped,
			UpdatedAt: oldUpdate,
			Media: anilist.Media{
				ID:     102,
				Format: "MOVIE",
				Title:  anilist.MediaTitle{Romaji: "Dropped Movie"},
			},
		},
		{
			Status: anilist.StatusCurrent,
			Media: anilist.Media{
				ID:     103,
				Format: "TV",
				Title:  anilist.MediaTitle{Romaji: "Sousou no Frieren", English: "Frieren"},
			},
		},
		{
			Status:    anilist.StatusCurrent,
			Progress:  2,
			UpdatedAt: oldUpdate,
			Media: anilist.Media{
				ID:     104,
				Format: "TV",
				Title:  anilist.MediaTitle{Romaji: "Watched Series"},
			},
		},
		{
			Status: anilist.StatusCurrent,
			Media: anilist.Media{
				ID:     105,
				Format: "TV",
				Title:  anilist.MediaTitle{Romaji: "Unmapped Show"},
			},
		},
	}

	alSrv := setupMockAniList(t, entries)

	var radarrAdded, radarrUnmonitored, radarrDeleted atomic.Bool
	radarrSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/api/v3/tag":
			_ = json.NewEncoder(w).Encode([]servarr.Tag{{ID: 1, Label: "anilist-sync"}})
		case r.Method == http.MethodGet && r.URL.Path == "/api/v3/movie":
			movies := []servarr.Movie{
				{
					ID:          22,
					TMDBID:      502,
					Title:       "Dropped Movie",
					Monitored:   !radarrUnmonitored.Load(),
					HasFile:     !radarrDeleted.Load(),
					MovieFileID: 77,
					Tags:        []int{1},
				},
			}
			if radarrAdded.Load() {
				movies = append(movies, servarr.Movie{ID: 21, TMDBID: 501, Title: "Kimi no Na wa.", Monitored: true, Tags: []int{1}})
			}
			_ = json.NewEncoder(w).Encode(movies)
		case r.Method == http.MethodPost && r.URL.Path == "/api/v3/movie":
			radarrAdded.Store(true)
			w.WriteHeader(http.StatusCreated)
			_ = json.NewEncoder(w).Encode(servarr.Movie{ID: 21, TMDBID: 501, Title: "Kimi no Na wa.", Monitored: true})
		case r.Method == http.MethodPut && r.URL.Path == "/api/v3/movie":
			radarrUnmonitored.Store(true)
			_ = json.NewEncoder(w).Encode(servarr.Movie{ID: 22, TMDBID: 502, Title: "Dropped Movie", Monitored: false})
		case r.Method == http.MethodDelete && r.URL.Path == "/api/v3/moviefile/77":
			radarrDeleted.Store(true)
			w.WriteHeader(http.StatusOK)
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(radarrSrv.Close)

	var sonarrAdded, watchedUnmonitored atomic.Bool
	var watchedMu sync.Mutex
	watchedDeleted := map[int]bool{}
	sonarrSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/api/v3/tag":
			_ = json.NewEncoder(w).Encode([]servarr.Tag{{ID: 1, Label: "anilist-sync"}})
		case r.Method == http.MethodGet && r.URL.Path == "/api/v3/series":
			list := []servarr.Series{
				{
					ID:        34,
					TVDBID:    604,
					Title:     "Watched Series",
					Monitored: true,
					Tags:      []int{1},
					Seasons:   []servarr.Season{{SeasonNumber: 1, Monitored: true}},
				},
			}
			if sonarrAdded.Load() {
				list = append(list, servarr.Series{
					ID:        33,
					TVDBID:    603,
					Title:     "Sousou no Frieren",
					Monitored: true,
					Tags:      []int{1},
					Seasons:   []servarr.Season{{SeasonNumber: 1, Monitored: true}},
				})
			}
			_ = json.NewEncoder(w).Encode(list)
		case r.Method == http.MethodGet && r.URL.Path == "/api/v3/series/lookup":
			term := r.URL.Query().Get("term")
			switch term {
			case "tvdb:604":
				_ = json.NewEncoder(w).Encode([]servarr.Series{{
					ID:        34,
					TVDBID:    604,
					Title:     "Watched Series",
					Monitored: true,
					Tags:      []int{1},
					Seasons:   []servarr.Season{{SeasonNumber: 1, Monitored: true}},
				}})
			case "tvdb:603":
				if sonarrAdded.Load() {
					_ = json.NewEncoder(w).Encode([]servarr.Series{{
						ID:        33,
						TVDBID:    603,
						Title:     "Sousou no Frieren",
						Monitored: true,
						Tags:      []int{1},
						Seasons:   []servarr.Season{{SeasonNumber: 1, Monitored: true}},
					}})
				} else {
					_ = json.NewEncoder(w).Encode([]servarr.Series{{TVDBID: 603, Title: "Sousou no Frieren", Seasons: []servarr.Season{{SeasonNumber: 1}}}})
				}
			default:
				_ = json.NewEncoder(w).Encode([]servarr.Series{})
			}
		case r.Method == http.MethodPost && r.URL.Path == "/api/v3/series":
			sonarrAdded.Store(true)
			w.WriteHeader(http.StatusCreated)
			_ = json.NewEncoder(w).Encode(servarr.Series{ID: 33, TVDBID: 603, Title: "Sousou no Frieren", Monitored: true, Tags: []int{1}})
		case r.Method == http.MethodGet && r.URL.Path == "/api/v3/episode":
			watchedMu.Lock()
			del901 := watchedDeleted[901]
			del902 := watchedDeleted[902]
			watchedMu.Unlock()
			eps := []servarr.Episode{
				{ID: 401, SeriesID: 34, SeasonNumber: 1, EpisodeNumber: 1, Monitored: !watchedUnmonitored.Load(), HasFile: !del901, EpisodeFileID: 901},
				{ID: 402, SeriesID: 34, SeasonNumber: 1, EpisodeNumber: 2, Monitored: !watchedUnmonitored.Load(), HasFile: !del902, EpisodeFileID: 902},
				{ID: 403, SeriesID: 34, SeasonNumber: 1, EpisodeNumber: 3, Monitored: true, HasFile: false},
			}
			_ = json.NewEncoder(w).Encode(eps)
		case r.Method == http.MethodPut && r.URL.Path == "/api/v3/episode/monitor":
			watchedUnmonitored.Store(true)
			w.WriteHeader(http.StatusAccepted)
		case r.Method == http.MethodDelete && r.URL.Path == "/api/v3/episodefile/901":
			watchedMu.Lock()
			watchedDeleted[901] = true
			watchedMu.Unlock()
			w.WriteHeader(http.StatusOK)
		case r.Method == http.MethodDelete && r.URL.Path == "/api/v3/episodefile/902":
			watchedMu.Lock()
			watchedDeleted[902] = true
			watchedMu.Unlock()
			w.WriteHeader(http.StatusOK)
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(sonarrSrv.Close)

	cfg := config.NewDefault()
	cfg.DryRunMode = false
	cfg.AniListUsername = "tester"
	cfg.AniListTvStatus = "CURRENT"
	cfg.AniListMovieStatus = "CURRENT"
	cfg.TagName = "anilist-sync"
	cfg.RadarrQualityProfileID = 4
	cfg.RadarrRootFolderPath = "/movies"
	cfg.SonarrQualityProfileID = 6
	cfg.SonarrRootFolderPath = "/anime"
	cfg.UnmonitorDropped = true
	cfg.DeleteDropped = true
	cfg.UnmonitorWatched = true
	cfg.DeleteWatched = true
	cfg.DeleteGraceMinutes = 0

	alClient := anilist.NewClient(alSrv.URL)
	sonarrClient, err := servarr.NewSonarrClient(sonarrSrv.URL, "key")
	if err != nil {
		t.Fatalf("create sonarr client: %v", err)
	}
	radarrClient, err := servarr.NewRadarrClient(radarrSrv.URL, "key")
	if err != nil {
		t.Fatalf("create radarr client: %v", err)
	}
	orch := orchestrator.New(db, cfg, alClient, sonarrClient, radarrClient)

	report1, err := orch.Sync(ctx, orchestrator.TriggerScheduled)
	if err != nil {
		t.Fatalf("first sync failed: %v", err)
	}
	if report1.RunID <= 0 {
		t.Fatalf("expected positive run ID, got %d", report1.RunID)
	}

	page1, err := db.QueryActivityHistory(ctx, storage.ActivityQuery{Page: 1, PageSize: 50})
	if err != nil {
		t.Fatalf("query activity failed: %v", err)
	}
	// Expect 7 rows:
	// 101 ADDED (RADARR)
	// 102 UNMONITORED (RADARR)
	// 102 DELETED (RADARR)
	// 103 ADDED (SONARR)
	// 104 UNMONITORED (SONARR, batched episodes [1, 2])
	// 104 DELETED (SONARR, batched 2 files)
	// 105 QUEUED_FOR_REVIEW (SONARR)
	if page1.TotalRecords != 7 {
		t.Fatalf("expected 7 activity rows after first sync, got %d: %+v", page1.TotalRecords, page1.Records)
	}

	for _, rec := range page1.Records {
		if rec.SyncRunID == nil || *rec.SyncRunID != report1.RunID {
			t.Errorf("record %d (%s) missing expected syncRunId=%d, got %v", rec.ID, rec.EventType, report1.RunID, rec.SyncRunID)
		}
		if rec.TriggerType != storage.ActivityTriggerScheduled {
			t.Errorf("record %d expected trigger SCHEDULED, got %q", rec.ID, rec.TriggerType)
		}
	}

	// Second sync is a complete no-op (and 105 is already pending in review_queue) -> zero new activity rows.
	report2, err := orch.Sync(ctx, orchestrator.TriggerManualWeb)
	if err != nil {
		t.Fatalf("second sync failed: %v", err)
	}
	if report2.RunID == report1.RunID {
		t.Fatalf("expected new sync run ID on second sync")
	}

	page2, err := db.QueryActivityHistory(ctx, storage.ActivityQuery{Page: 1, PageSize: 50})
	if err != nil {
		t.Fatalf("query activity after second sync failed: %v", err)
	}
	if page2.TotalRecords != 7 {
		t.Fatalf("expected no-op second sync to add 0 rows (total still 7), got %d", page2.TotalRecords)
	}
}

func TestActivityHistory_DryRunApplyAndRejectStagedActions(t *testing.T) {
	t.Parallel()

	db := setupTestDB(t)
	ctx := context.Background()

	if err := db.Write(ctx, func(ctx context.Context, tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `INSERT INTO fribb_entries (anilist_id, tmdb_id, media_type) VALUES (201, 801, 'MOVIE');`)
		if err != nil {
			return err
		}
		_, err = tx.ExecContext(ctx, `INSERT INTO fribb_entries (anilist_id, tmdb_id, media_type) VALUES (202, 802, 'MOVIE');`)
		return err
	}); err != nil {
		t.Fatalf("seed fribb failed: %v", err)
	}

	entries := []anilist.MediaListEntry{
		{
			Status: anilist.StatusCurrent,
			Media: anilist.Media{
				ID:     201,
				Format: "MOVIE",
				Title:  anilist.MediaTitle{Romaji: "Suzume no Tojimari", English: "Suzume"},
			},
		},
		{
			Status: anilist.StatusCurrent,
			Media: anilist.Media{
				ID:     202,
				Format: "MOVIE",
				Title:  anilist.MediaTitle{Romaji: "Rejected Movie"},
			},
		},
	}

	alSrv := setupMockAniList(t, entries)
	radarrSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/api/v3/tag":
			_ = json.NewEncoder(w).Encode([]servarr.Tag{{ID: 1, Label: "anilist-sync"}})
		case r.Method == http.MethodGet && r.URL.Path == "/api/v3/movie":
			_ = json.NewEncoder(w).Encode([]servarr.Movie{})
		case r.Method == http.MethodPost && r.URL.Path == "/api/v3/movie":
			w.WriteHeader(http.StatusCreated)
			_ = json.NewEncoder(w).Encode(servarr.Movie{ID: 55, TMDBID: 801, Title: "Suzume no Tojimari", Monitored: true})
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(radarrSrv.Close)

	cfg := config.NewDefault()
	cfg.AniListUsername = "tester"
	cfg.DryRunMode = true
	cfg.AniListTvStatus = "CURRENT"
	cfg.AniListMovieStatus = "CURRENT"
	cfg.RadarrQualityProfileID = 4
	cfg.RadarrRootFolderPath = "/movies"

	radarrClient, err := servarr.NewRadarrClient(radarrSrv.URL, "key")
	if err != nil {
		t.Fatalf("create radarr client: %v", err)
	}
	orch := orchestrator.New(db, cfg, anilist.NewClient(alSrv.URL), nil, radarrClient)

	if _, err := orch.Sync(ctx, orchestrator.TriggerManualWeb); err != nil {
		t.Fatalf("dry-run sync failed: %v", err)
	}

	// Dry-run staging itself must produce zero activity rows.
	afterDryRun, err := db.QueryActivityHistory(ctx, storage.ActivityQuery{})
	if err != nil {
		t.Fatalf("query activity after dry-run failed: %v", err)
	}
	if afterDryRun.TotalRecords != 0 {
		t.Fatalf("expected 0 activity rows after dry-run staging, got %d", afterDryRun.TotalRecords)
	}

	staged, err := orch.GetStagedActions(ctx, orchestrator.StagedStatusPending)
	if err != nil || len(staged) != 2 {
		t.Fatalf("expected 2 staged actions, got %d (err=%v)", len(staged), err)
	}

	var applyID, rejectID int
	for _, a := range staged {
		if a.Title == "Suzume no Tojimari" {
			applyID = a.ID
		} else {
			rejectID = a.ID
		}
	}

	// Apply first staged action -> concrete ADDED event with trigger USER and staged metadata.
	if err := orch.ApplyStagedAction(ctx, applyID); err != nil {
		t.Fatalf("ApplyStagedAction failed: %v", err)
	}

	// Reject second staged action -> STAGED_REJECTED event with trigger USER.
	if err := orch.RejectStagedAction(ctx, rejectID); err != nil {
		t.Fatalf("RejectStagedAction failed: %v", err)
	}

	finalPage, err := db.QueryActivityHistory(ctx, storage.ActivityQuery{Page: 1, PageSize: 20})
	if err != nil {
		t.Fatalf("query final activity failed: %v", err)
	}
	if finalPage.TotalRecords != 2 {
		t.Fatalf("expected 2 activity rows (ADDED + STAGED_REJECTED), got %d: %+v", finalPage.TotalRecords, finalPage.Records)
	}

	// Newest first: STAGED_REJECTED, then ADDED.
	rej := finalPage.Records[0]
	if rej.EventType != storage.ActivityEventStagedRejected || rej.TriggerType != storage.ActivityTriggerUser {
		t.Errorf("unexpected reject record: %+v", rej)
	}
	if rej.AniListID == nil || *rej.AniListID != 202 {
		t.Errorf("expected reject anilistId=202, got %v", rej.AniListID)
	}

	add := finalPage.Records[1]
	if add.EventType != storage.ActivityEventAdded || add.TriggerType != storage.ActivityTriggerUser {
		t.Errorf("unexpected add record: %+v", add)
	}
	if add.AniListID == nil || *add.AniListID != 201 || add.TitleEnglish != "Suzume" {
		t.Errorf("expected enriched metadata anilistId=201 titleEnglish=Suzume, got %+v", add)
	}
	if add.ServarrID == nil || *add.ServarrID != 55 {
		t.Errorf("expected servarrId=55, got %v", add.ServarrID)
	}
	if add.Details["stagedActionType"] != string(orchestrator.ActionAddMovie) {
		t.Errorf("expected stagedActionType=ADD_MOVIE in details, got %+v", add.Details)
	}
}

func TestActivityHistory_LegacyStagedFallbackAndFailedMutationExcluded(t *testing.T) {
	t.Parallel()

	db := setupTestDB(t)
	ctx := context.Background()

	// Seed synced_media and a legacy pre-upgrade UNMONITOR_MOVIE staged action without anilistId/titleRomaji.
	var legacyActionID int
	radarrSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/api/v3/movie/99":
			_ = json.NewEncoder(w).Encode(servarr.Movie{ID: 99, TMDBID: 9901, Title: "Legacy Movie", Monitored: true})
		case r.Method == http.MethodPut && r.URL.Path == "/api/v3/movie":
			_ = json.NewEncoder(w).Encode(servarr.Movie{ID: 99, TMDBID: 9901, Title: "Legacy Movie", Monitored: false})
		case r.Method == http.MethodGet && r.URL.Path == "/api/v3/movie/100":
			http.Error(w, "boom", http.StatusInternalServerError)
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(radarrSrv.Close)

	if err := db.Write(ctx, func(ctx context.Context, tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, `
			INSERT INTO synced_media (anilist_id, media_type, title_romaji, title_english, anilist_status, target_service, tmdb_id, monitored_status)
			VALUES (301, 'MOVIE', 'Legacy Romaji', 'Legacy English', 'DROPPED', 'RADARR', 9901, 'MONITORED');
		`); err != nil {
			return err
		}
		res, err := tx.ExecContext(ctx, `
			INSERT INTO staged_sync_actions (action_type, media_type, title, target_service, target_endpoint, payload_json, status)
			VALUES ('UNMONITOR_MOVIE', 'MOVIE', 'Legacy Movie', 'RADARR', ?, '{"movieId":99,"tmdbId":9901,"title":"Legacy Movie"}', 'PENDING');
		`, radarrSrv.URL)
		if err != nil {
			return err
		}
		id, _ := res.LastInsertId()
		legacyActionID = int(id)

		_, err = tx.ExecContext(ctx, `
			INSERT INTO staged_sync_actions (action_type, media_type, title, target_service, target_endpoint, payload_json, status)
			VALUES ('UNMONITOR_MOVIE', 'MOVIE', 'Failing Movie', 'RADARR', ?, '{"movieId":100,"tmdbId":9902,"title":"Failing Movie"}', 'PENDING');
		`, radarrSrv.URL)
		return err
	}); err != nil {
		t.Fatalf("seed legacy staged actions failed: %v", err)
	}

	cfg := config.NewDefault()
	radarrClient, err := servarr.NewRadarrClient(radarrSrv.URL, "key")
	if err != nil {
		t.Fatalf("create radarr client: %v", err)
	}
	orch := orchestrator.New(db, cfg, nil, nil, radarrClient)

	if err := orch.ApplyStagedAction(ctx, legacyActionID); err != nil {
		t.Fatalf("apply legacy staged action failed: %v", err)
	}
	// Failing staged action must return error and NOT emit an activity row.
	if err := orch.ApplyStagedAction(ctx, legacyActionID+1); err == nil {
		t.Fatalf("expected failing staged action to return error")
	}

	page, err := db.QueryActivityHistory(ctx, storage.ActivityQuery{})
	if err != nil {
		t.Fatalf("query activity failed: %v", err)
	}
	if page.TotalRecords != 1 {
		t.Fatalf("expected exactly 1 activity row (legacy succeeded, failed excluded), got %d: %+v", page.TotalRecords, page.Records)
	}
	rec := page.Records[0]
	if rec.AniListID == nil || *rec.AniListID != 301 || rec.TitleEnglish != "Legacy English" {
		t.Errorf("expected synced_media fallback anilistId=301 titleEnglish='Legacy English', got %+v", rec)
	}
}

func TestActivityHistory_CompoundStagedAddSeriesAndPartialStagedEpisodeDelete(t *testing.T) {
	t.Parallel()

	db := setupTestDB(t)
	ctx := context.Background()

	// Part 1: Compound ADD_SERIES with WatchedEntry where first apply defers on empty episodes,
	// and second apply prunes watched episode 1.
	var seriesAdded, episodesReady atomic.Bool
	sonarrSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/api/v3/tag":
			_ = json.NewEncoder(w).Encode([]servarr.Tag{{ID: 1, Label: "anilist-sync"}})
		case r.Method == http.MethodGet && r.URL.Path == "/api/v3/series":
			if !seriesAdded.Load() {
				_ = json.NewEncoder(w).Encode([]servarr.Series{})
				return
			}
			_ = json.NewEncoder(w).Encode([]servarr.Series{{
				ID:        77,
				TVDBID:    7701,
				Title:     "Compound Anime",
				Monitored: true,
				Tags:      []int{1},
				Seasons:   []servarr.Season{{SeasonNumber: 1, Monitored: true}},
			}})
		case r.Method == http.MethodPost && r.URL.Path == "/api/v3/series":
			seriesAdded.Store(true)
			w.WriteHeader(http.StatusCreated)
			_ = json.NewEncoder(w).Encode(servarr.Series{
				ID:        77,
				TVDBID:    7701,
				Title:     "Compound Anime",
				Monitored: true,
				Tags:      []int{1},
				Seasons:   []servarr.Season{{SeasonNumber: 1, Monitored: true}},
			})
		case r.Method == http.MethodGet && r.URL.Path == "/api/v3/series/77":
			_ = json.NewEncoder(w).Encode(servarr.Series{
				ID:        77,
				TVDBID:    7701,
				Title:     "Compound Anime",
				Monitored: true,
				Tags:      []int{1},
				Seasons:   []servarr.Season{{SeasonNumber: 1, Monitored: true}},
			})
		case r.Method == http.MethodGet && r.URL.Path == "/api/v3/episode":
			if r.URL.Query().Get("seriesId") == "77" {
				if !episodesReady.Load() {
					_ = json.NewEncoder(w).Encode([]servarr.Episode{})
					return
				}
				_ = json.NewEncoder(w).Encode([]servarr.Episode{
					{ID: 701, SeriesID: 77, SeasonNumber: 1, EpisodeNumber: 1, Monitored: true},
					{ID: 702, SeriesID: 77, SeasonNumber: 1, EpisodeNumber: 2, Monitored: true},
				})
				return
			}
			// Part 2: series 88 has 3 episodes in scope; ep 1 has file 8001 (returns 404 on DELETE), ep 2 has file 8002 (deleted), ep 3 has no file.
			_ = json.NewEncoder(w).Encode([]servarr.Episode{
				{ID: 801, SeriesID: 88, SeasonNumber: 1, EpisodeNumber: 1, Monitored: false, HasFile: true, EpisodeFileID: 8001},
				{ID: 802, SeriesID: 88, SeasonNumber: 1, EpisodeNumber: 2, Monitored: false, HasFile: true, EpisodeFileID: 8002},
				{ID: 803, SeriesID: 88, SeasonNumber: 1, EpisodeNumber: 3, Monitored: false, HasFile: false},
			})
		case r.Method == http.MethodGet && r.URL.Path == "/api/v3/series/88":
			_ = json.NewEncoder(w).Encode(servarr.Series{ID: 88, TVDBID: 8801, Title: "Delete Scope Anime", Tags: []int{1}})
		case r.Method == http.MethodPut && r.URL.Path == "/api/v3/episode/monitor":
			w.WriteHeader(http.StatusAccepted)
		case r.Method == http.MethodPost && r.URL.Path == "/api/v3/command":
			w.WriteHeader(http.StatusCreated)
			_ = json.NewEncoder(w).Encode(map[string]any{"id": 1})
		case r.Method == http.MethodDelete && r.URL.Path == "/api/v3/episodefile/8001":
			http.NotFound(w, r)
		case r.Method == http.MethodDelete && r.URL.Path == "/api/v3/episodefile/8002":
			w.WriteHeader(http.StatusOK)
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(sonarrSrv.Close)

	reqUnmon := true
	addPayload, _ := json.Marshal(orchestrator.AddSeriesPayload{
		AddSeriesRequest: servarr.AddSeriesRequest{
			Title:            "Compound Anime",
			TVDBID:           7701,
			QualityProfileID: 6,
			RootFolderPath:   "/anime",
			SeriesType:       "anime",
			Monitored:        true,
			Seasons:          []servarr.Season{{SeasonNumber: 1, Monitored: true}},
		},
		StagedActivityMeta: orchestrator.StagedActivityMeta{
			TitleRomaji:   "Compound Anime",
			AnilistStatus: "CURRENT",
		},
		AnilistID:    401,
		TargetSeason: 1,
		WatchedEntry: &anilist.MediaListEntry{
			Status:   anilist.StatusCurrent,
			Progress: 1,
			Media: anilist.Media{
				ID:     401,
				Format: "TV",
				Title:  anilist.MediaTitle{Romaji: "Compound Anime"},
			},
		},
	})
	delPayload, _ := json.Marshal(orchestrator.DeleteFilePayload{
		StagedActivityMeta: orchestrator.StagedActivityMeta{
			TitleRomaji:   "Delete Scope Anime",
			AnilistStatus: "DROPPED",
		},
		SeriesID:           88,
		TVDBID:             8801,
		AnilistID:          402,
		EpisodeSeason:      1,
		EpisodeIDs:         []int{801, 802, 803},
		EpisodeNumbers:     []int{1, 2, 3},
		EpisodeFileIDs:     []int{8001, 8002},
		RequireUnmonitored: &reqUnmon,
		Rule:               "DELETE_DROPPED",
	})

	var addActionID, delActionID int
	if err := db.Write(ctx, func(ctx context.Context, tx *sql.Tx) error {
		res1, err := tx.ExecContext(ctx, `
			INSERT INTO staged_sync_actions (action_type, media_type, title, target_service, target_endpoint, payload_json, status)
			VALUES ('ADD_SERIES', 'SERIES', 'Compound Anime', 'SONARR', ?, ?, 'PENDING');
		`, sonarrSrv.URL, string(addPayload))
		if err != nil {
			return err
		}
		id1, _ := res1.LastInsertId()
		addActionID = int(id1)

		res2, err := tx.ExecContext(ctx, `
			INSERT INTO staged_sync_actions (action_type, media_type, title, target_service, target_endpoint, payload_json, status)
			VALUES ('DELETE_FILE', 'SERIES', 'Delete Scope Anime', 'SONARR', ?, ?, 'PENDING');
		`, sonarrSrv.URL, string(delPayload))
		if err != nil {
			return err
		}
		id2, _ := res2.LastInsertId()
		delActionID = int(id2)
		return nil
	}); err != nil {
		t.Fatalf("seed staged actions failed: %v", err)
	}

	cfg := config.NewDefault()
	cfg.TagName = "anilist-sync"
	cfg.UnmonitorWatched = true
	sonarrClient, err := servarr.NewSonarrClient(sonarrSrv.URL, "key")
	if err != nil {
		t.Fatalf("create sonarr client: %v", err)
	}
	orch := orchestrator.New(db, cfg, nil, sonarrClient, nil)

	// First apply adds series, then defers waiting for Sonarr episode refresh.
	if err := orch.ApplyStagedAction(ctx, addActionID); err == nil {
		t.Fatalf("expected first compound apply to defer while episodes are empty")
	}

	// Retry after Sonarr finishes refreshing episodes -> unmonitors ep 1 and completes staged action.
	episodesReady.Store(true)
	if err := orch.ApplyStagedAction(ctx, addActionID); err != nil {
		t.Fatalf("retry compound apply failed: %v", err)
	}

	// Apply partial episode delete (file 8001 returns HTTP 404, file 8002 deleted).
	if err := orch.ApplyStagedAction(ctx, delActionID); err != nil {
		t.Fatalf("partial episode delete apply failed: %v", err)
	}

	page, err := db.QueryActivityHistory(ctx, storage.ActivityQuery{Page: 1, PageSize: 20})
	if err != nil {
		t.Fatalf("query activity failed: %v", err)
	}
	// Expect 3 rows newest-first: DELETED (id 3), UNMONITORED (id 2), ADDED (id 1).
	if page.TotalRecords != 3 {
		t.Fatalf("expected 3 activity rows (ADDED, UNMONITORED, DELETED), got %d: %+v", page.TotalRecords, page.Records)
	}
	if page.Records[2].EventType != storage.ActivityEventAdded || page.Records[1].EventType != storage.ActivityEventUnmonitored {
		t.Errorf("expected ADDED before UNMONITORED chronologically, got newest-first: %s, %s", page.Records[1].EventType, page.Records[2].EventType)
	}
	delRec := page.Records[0]
	if delRec.EventType != storage.ActivityEventDeleted {
		t.Fatalf("expected newest row DELETED, got %q", delRec.EventType)
	}
	if gotFiles, _ := delRec.Details["filesDeleted"].(float64); gotFiles != 1 {
		t.Errorf("expected filesDeleted=1, got %+v", delRec.Details["filesDeleted"])
	}
	gotEps, _ := delRec.Details["episodes"].([]any)
	if len(gotEps) != 1 || gotEps[0].(float64) != 2 {
		t.Errorf("expected episodes=[2] (only actually deleted episode), got %+v", delRec.Details["episodes"])
	}
}

func TestActivityHistory_MidBatchDeleteFailureDedupAndAmbiguousTVDBFallback(t *testing.T) {
	t.Parallel()

	db := setupTestDB(t)
	ctx := context.Background()

	// 1. Mid-batch failure: file 9001 succeeds, file 9002 fails with 500 on first try and succeeds on retry.
	var file9001Deleted, allowFile9002 atomic.Bool
	sonarrSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/api/v3/tag":
			_ = json.NewEncoder(w).Encode([]servarr.Tag{{ID: 1, Label: "anilist-sync"}})
		case r.Method == http.MethodGet && r.URL.Path == "/api/v3/series/90":
			_ = json.NewEncoder(w).Encode(servarr.Series{ID: 90, TVDBID: 9090, Title: "Multi Season Show", Tags: []int{1}})
		case r.Method == http.MethodGet && r.URL.Path == "/api/v3/episode":
			_ = json.NewEncoder(w).Encode([]servarr.Episode{
				{ID: 911, SeriesID: 90, SeasonNumber: 1, EpisodeNumber: 1, Monitored: false, HasFile: !file9001Deleted.Load(), EpisodeFileID: 9001},
				{ID: 912, SeriesID: 90, SeasonNumber: 1, EpisodeNumber: 2, Monitored: false, HasFile: true, EpisodeFileID: 9002},
			})
		case r.Method == http.MethodDelete && r.URL.Path == "/api/v3/episodefile/9001":
			file9001Deleted.Store(true)
			w.WriteHeader(http.StatusOK)
		case r.Method == http.MethodDelete && r.URL.Path == "/api/v3/episodefile/9002":
			if !allowFile9002.Load() {
				http.Error(w, "temporary error", http.StatusInternalServerError)
				return
			}
			w.WriteHeader(http.StatusOK)
		case r.Method == http.MethodPut && r.URL.Path == "/api/v3/series":
			_ = json.NewEncoder(w).Encode(servarr.Series{ID: 90, TVDBID: 9090, Title: "Multi Season Show", Monitored: true})
		case r.Method == http.MethodPost && r.URL.Path == "/api/v3/command":
			w.WriteHeader(http.StatusCreated)
			_ = json.NewEncoder(w).Encode(map[string]any{"id": 1})
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(sonarrSrv.Close)

	// Radarr mock for 404 delete (must emit 0 DELETED rows) and legacy ADD_MOVIE dedup.
	radarrSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/api/v3/tag":
			_ = json.NewEncoder(w).Encode([]servarr.Tag{{ID: 1, Label: "anilist-sync"}})
		case r.Method == http.MethodGet && r.URL.Path == "/api/v3/movie":
			_ = json.NewEncoder(w).Encode([]servarr.Movie{})
		case r.Method == http.MethodGet && r.URL.Path == "/api/v3/movie/95":
			_ = json.NewEncoder(w).Encode(servarr.Movie{ID: 95, TMDBID: 9501, Title: "Gone Movie", Monitored: false, HasFile: true, MovieFileID: 9502, Tags: []int{1}})
		case r.Method == http.MethodDelete && r.URL.Path == "/api/v3/moviefile/9502":
			http.NotFound(w, r)
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(radarrSrv.Close)

	reqUnmon := true
	midBatchPayload, _ := json.Marshal(orchestrator.DeleteFilePayload{
		StagedActivityMeta: orchestrator.StagedActivityMeta{TitleRomaji: "Mid Batch Anime", AnilistStatus: "DROPPED"},
		SeriesID:           90,
		TVDBID:             9090,
		AnilistID:          501,
		EpisodeSeason:      1,
		EpisodeIDs:         []int{911, 912},
		EpisodeNumbers:     []int{1, 2},
		EpisodeFileIDs:     []int{9001, 9002},
		RequireUnmonitored: &reqUnmon,
		Rule:               "DELETE_DROPPED",
	})
	radarr404Payload, _ := json.Marshal(orchestrator.DeleteFilePayload{
		StagedActivityMeta: orchestrator.StagedActivityMeta{TitleRomaji: "Gone Movie", AnilistStatus: "DROPPED"},
		MovieID:            95,
		MovieFileID:        9502,
		TMDBID:             9501,
		AnilistID:          502,
		RequireUnmonitored: &reqUnmon,
		Rule:               "DELETE_DROPPED",
	})
	// Legacy bare AddMovieRequest staged before upgrade (must dedup with enriched AddMoviePayload).
	legacyAddMovieJSON, _ := json.Marshal(servarr.AddMovieRequest{
		Title:               "Dedup Movie",
		TMDBID:              9601,
		QualityProfileID:    4,
		RootFolderPath:      "/movies",
		Monitored:           true,
		MinimumAvailability: "announced",
		AddOptions:          &servarr.AddMovieOptions{SearchForMovie: false},
	})

	var midBatchID, radarr404ID, ambiguousTVDBID int
	if err := db.Write(ctx, func(ctx context.Context, tx *sql.Tx) error {
		// Two synced_media rows sharing tvdb_id = 9090 (Season 1 and Season 2).
		stmts := []string{
			`INSERT INTO synced_media (anilist_id, media_type, title_romaji, anilist_status, target_service, tvdb_id, monitored_status) VALUES (601, 'SERIES', 'Show S1', 'CURRENT', 'SONARR', 9090, 'MONITORED');`,
			`INSERT INTO synced_media (anilist_id, media_type, title_romaji, anilist_status, target_service, tvdb_id, monitored_status) VALUES (602, 'SERIES', 'Show S2', 'CURRENT', 'SONARR', 9090, 'MONITORED');`,
			`INSERT INTO fribb_entries (anilist_id, tmdb_id, media_type) VALUES (603, 9601, 'MOVIE');`,
		}
		for _, s := range stmts {
			if _, err := tx.ExecContext(ctx, s); err != nil {
				return err
			}
		}
		res1, err := tx.ExecContext(ctx, `
			INSERT INTO staged_sync_actions (action_type, media_type, title, target_service, target_endpoint, payload_json, status)
			VALUES ('DELETE_FILE', 'SERIES', 'Mid Batch Anime', 'SONARR', ?, ?, 'PENDING');
		`, sonarrSrv.URL, string(midBatchPayload))
		if err != nil {
			return err
		}
		id1, _ := res1.LastInsertId()
		midBatchID = int(id1)

		res2, err := tx.ExecContext(ctx, `
			INSERT INTO staged_sync_actions (action_type, media_type, title, target_service, target_endpoint, payload_json, status)
			VALUES ('DELETE_FILE', 'MOVIE', 'Gone Movie', 'RADARR', ?, ?, 'PENDING');
		`, radarrSrv.URL, string(radarr404Payload))
		if err != nil {
			return err
		}
		id2, _ := res2.LastInsertId()
		radarr404ID = int(id2)

		// Legacy pre-upgrade ADD_MOVIE row without audit metadata.
		if _, err := tx.ExecContext(ctx, `
			INSERT INTO staged_sync_actions (action_type, media_type, title, target_service, target_endpoint, payload_json, status)
			VALUES ('ADD_MOVIE', 'MOVIE', 'Dedup Movie', 'RADARR', '', ?, 'PENDING');
		`, string(legacyAddMovieJSON)); err != nil {
			return err
		}

		// Legacy TVDB-only MONITOR_SEASON without anilistId where tvdb_id=9090 matches 2 seasons.
		res3, err := tx.ExecContext(ctx, `
			INSERT INTO staged_sync_actions (action_type, media_type, title, target_service, target_endpoint, payload_json, status)
			VALUES ('MONITOR_SEASON', 'SERIES', 'Show S2', 'SONARR', ?, '{"seriesId":90,"tvdbId":9090,"seasonNumber":2}', 'PENDING');
		`, sonarrSrv.URL)
		if err != nil {
			return err
		}
		id3, _ := res3.LastInsertId()
		ambiguousTVDBID = int(id3)
		return nil
	}); err != nil {
		t.Fatalf("seed failed: %v", err)
	}

	alSrv := setupMockAniList(t, []anilist.MediaListEntry{
		{
			Status: anilist.StatusCurrent,
			Media: anilist.Media{
				ID:     603,
				Format: "MOVIE",
				Title:  anilist.MediaTitle{Romaji: "Dedup Movie", English: "Dedup Movie EN"},
			},
		},
	})

	cfg := config.NewDefault()
	cfg.AniListUsername = "tester"
	cfg.DryRunMode = true
	cfg.AniListMovieStatus = "CURRENT"
	cfg.TagName = "anilist-sync"
	cfg.RadarrQualityProfileID = 4
	cfg.RadarrRootFolderPath = "/movies"
	cfg.RadarrMonitorOnAdd = true
	cfg.RadarrSearchOnAdd = false

	sonarrClient, err := servarr.NewSonarrClient(sonarrSrv.URL, "key")
	if err != nil {
		t.Fatalf("create sonarr client: %v", err)
	}
	radarrClient, err := servarr.NewRadarrClient(radarrSrv.URL, "key")
	if err != nil {
		t.Fatalf("create radarr client: %v", err)
	}
	orch := orchestrator.New(db, cfg, anilist.NewClient(alSrv.URL), sonarrClient, radarrClient)

	// A. Dry-run sync must deduplicate against the pre-upgrade ADD_MOVIE row (total ADD_MOVIE pending stays 1).
	if _, err := orch.Sync(ctx, orchestrator.TriggerManualWeb); err != nil {
		t.Fatalf("dry-run sync failed: %v", err)
	}
	pending, err := orch.GetStagedActions(ctx, orchestrator.StagedStatusPending)
	if err != nil {
		t.Fatalf("get pending staged actions failed: %v", err)
	}
	addMovieCount := 0
	for _, a := range pending {
		if a.ActionType == orchestrator.ActionAddMovie {
			addMovieCount++
		}
	}
	if addMovieCount != 1 {
		t.Fatalf("expected legacy ADD_MOVIE to deduplicate (count=1), got %d", addMovieCount)
	}

	// B. Mid-batch delete failure must record partial DELETED for ep 1 immediately, then retry records ep 2.
	if err := orch.ApplyStagedAction(ctx, midBatchID); err == nil {
		t.Fatalf("expected mid-batch delete to fail on file 9002")
	}
	allowFile9002.Store(true)
	if err := orch.ApplyStagedAction(ctx, midBatchID); err != nil {
		t.Fatalf("retry mid-batch delete failed: %v", err)
	}

	// C. Radarr DELETE returning HTTP 404 must emit zero DELETED events.
	if err := orch.ApplyStagedAction(ctx, radarr404ID); err != nil {
		t.Fatalf("radarr 404 delete apply failed: %v", err)
	}

	// D. Ambiguous legacy TVDB-only staged action must leave anilistId nil rather than guessing a season.
	if err := orch.ApplyStagedAction(ctx, ambiguousTVDBID); err != nil {
		t.Fatalf("ambiguous TVDB apply failed: %v", err)
	}

	page, err := db.QueryActivityHistory(ctx, storage.ActivityQuery{Page: 1, PageSize: 20})
	if err != nil {
		t.Fatalf("query activity failed: %v", err)
	}
	// Expect 3 rows newest-first: MONITORED (ambiguous TVDB), DELETED (ep 2), DELETED (ep 1). Zero rows for Gone Movie (404).
	if page.TotalRecords != 3 {
		t.Fatalf("expected 3 activity rows, got %d: %+v", page.TotalRecords, page.Records)
	}
	if page.Records[0].EventType != storage.ActivityEventMonitored || page.Records[0].AniListID != nil {
		t.Errorf("expected ambiguous TVDB fallback to leave anilistId=nil, got %+v", page.Records[0])
	}
	if eps2, _ := page.Records[1].Details["episodes"].([]any); len(eps2) != 1 || eps2[0].(float64) != 2 {
		t.Errorf("expected retry delete episodes=[2], got %+v", page.Records[1].Details)
	}
	if eps1, _ := page.Records[2].Details["episodes"].([]any); len(eps1) != 1 || eps1[0].(float64) != 1 {
		t.Errorf("expected partial delete episodes=[1], got %+v", page.Records[2].Details)
	}
}

func TestActivityHistory_RejectStagedActionPreservesScopeAndCleanupContext(t *testing.T) {
	t.Parallel()

	db := setupTestDB(t)
	ctx := context.Background()

	reqUnmon := true
	mustJSON := func(v any) string {
		t.Helper()
		b, err := json.Marshal(v)
		if err != nil {
			t.Fatalf("marshal payload: %v", err)
		}
		return string(b)
	}

	type testCase struct {
		name          string
		actionType    orchestrator.StagedActionType
		mediaType     string
		targetService string
		title         string
		payloadJSON   string
		wantSeason    *int
		wantEpisodes  []int
		wantRule      string
		wantStatus    string
	}

	intPtr := func(v int) *int { return &v }

	cases := []testCase{
		{
			name:          "add_series_season_2",
			actionType:    orchestrator.ActionAddSeries,
			mediaType:     "SERIES",
			targetService: "SONARR",
			title:         "Add Series S2",
			payloadJSON: mustJSON(orchestrator.AddSeriesPayload{
				AddSeriesRequest: servarr.AddSeriesRequest{
					Title:   "Add Series S2",
					TVDBID:  1001,
					Seasons: []servarr.Season{{SeasonNumber: 1, Monitored: false}, {SeasonNumber: 2, Monitored: true}},
				},
				StagedActivityMeta: orchestrator.StagedActivityMeta{TitleRomaji: "Add Series S2", AnilistStatus: "CURRENT"},
				TargetSeason:       2,
				AnilistID:          1001,
			}),
			wantSeason: intPtr(2),
			wantStatus: "CURRENT",
		},
		{
			name:          "add_series_specials_monitored",
			actionType:    orchestrator.ActionAddSeries,
			mediaType:     "SERIES",
			targetService: "SONARR",
			title:         "Add Specials Monitored",
			payloadJSON: mustJSON(orchestrator.AddSeriesPayload{
				AddSeriesRequest: servarr.AddSeriesRequest{
					Title:   "Add Specials Monitored",
					TVDBID:  1002,
					Seasons: []servarr.Season{{SeasonNumber: 0, Monitored: true}, {SeasonNumber: 1, Monitored: false}},
				},
				StagedActivityMeta: orchestrator.StagedActivityMeta{TitleRomaji: "Add Specials Monitored", AnilistStatus: "PLANNING"},
				TargetSeason:       0,
				AnilistID:          1002,
			}),
			wantSeason: intPtr(0),
			wantStatus: "PLANNING",
		},
		{
			name:          "add_series_specials_unmonitored_single_season",
			actionType:    orchestrator.ActionAddSeries,
			mediaType:     "SERIES",
			targetService: "SONARR",
			title:         "Add Specials Single",
			payloadJSON: mustJSON(orchestrator.AddSeriesPayload{
				AddSeriesRequest: servarr.AddSeriesRequest{
					Title:   "Add Specials Single",
					TVDBID:  1003,
					Seasons: []servarr.Season{{SeasonNumber: 0, Monitored: false}},
				},
				StagedActivityMeta: orchestrator.StagedActivityMeta{TitleRomaji: "Add Specials Single"},
				TargetSeason:       0,
				AnilistID:          1003,
			}),
			wantSeason: intPtr(0),
		},
		{
			name:          "add_series_specials_unmonitored_multi_season",
			actionType:    orchestrator.ActionAddSeries,
			mediaType:     "SERIES",
			targetService: "SONARR",
			title:         "Add Specials Multi Unmonitored",
			payloadJSON: mustJSON(orchestrator.AddSeriesPayload{
				AddSeriesRequest: servarr.AddSeriesRequest{
					Title:   "Add Specials Multi Unmonitored",
					TVDBID:  1010,
					Seasons: []servarr.Season{{SeasonNumber: 0, Monitored: false}, {SeasonNumber: 1, Monitored: false}},
				},
				StagedActivityMeta: orchestrator.StagedActivityMeta{TitleRomaji: "Add Specials Multi Unmonitored"},
				TargetSeason:       0,
				AnilistID:          1010,
			}),
			wantSeason: intPtr(0),
		},
		{
			name:          "legacy_add_series_unmonitored_multi_season_omits_season",
			actionType:    orchestrator.ActionAddSeries,
			mediaType:     "SERIES",
			targetService: "SONARR",
			title:         "Legacy Add Series Unmonitored",
			payloadJSON: mustJSON(servarr.AddSeriesRequest{
				Title:   "Legacy Add Series Unmonitored",
				TVDBID:  1011,
				Seasons: []servarr.Season{{SeasonNumber: 0, Monitored: false}, {SeasonNumber: 1, Monitored: false}},
			}),
		},
		{
			name:          "legacy_pre_specials_unmonitor_episode_omits_season",
			actionType:    orchestrator.ActionUnmonitorEpisode,
			mediaType:     "SERIES",
			targetService: "SONARR",
			title:         "Legacy Pre-Specials Unmonitor Ep",
			payloadJSON:   `{"seriesId":10,"episodeIds":[101,102],"title":"Legacy Pre-Specials Unmonitor Ep"}`,
			wantRule:      "UNMONITOR_WATCHED",
		},
		{
			name:          "legacy_pre_specials_delete_episode_file_omits_season",
			actionType:    orchestrator.ActionDeleteEpisodeFile,
			mediaType:     "SERIES",
			targetService: "SONARR",
			title:         "Legacy Pre-Specials Delete Ep",
			payloadJSON:   `{"seriesId":10,"episodeFileIds":[501,502],"title":"Legacy Pre-Specials Delete Ep","episodeIds":[101,102],"requireUnmonitored":true}`,
			wantRule:      "DELETE_WATCHED",
		},
		{
			name:          "legacy_pre_specials_delete_file_sonarr_omits_season",
			actionType:    orchestrator.ActionDeleteFile,
			mediaType:     "SERIES",
			targetService: "SONARR",
			title:         "Legacy Pre-Specials Delete File",
			payloadJSON:   `{"seriesId":10,"episodeFileIds":[501,502],"title":"Legacy Pre-Specials Delete File","episodeIds":[101,102],"requireUnmonitored":true}`,
		},
		{
			name:          "add_movie",
			actionType:    orchestrator.ActionAddMovie,
			mediaType:     "MOVIE",
			targetService: "RADARR",
			title:         "Add Movie",
			payloadJSON: mustJSON(orchestrator.AddMoviePayload{
				AddMovieRequest:    servarr.AddMovieRequest{Title: "Add Movie", TMDBID: 2001},
				StagedActivityMeta: orchestrator.StagedActivityMeta{TitleRomaji: "Add Movie", AnilistStatus: "CURRENT"},
				AnilistID:          2001,
			}),
			wantStatus: "CURRENT",
		},
		{
			name:          "monitor_season_episode_slice",
			actionType:    orchestrator.ActionMonitorSeason,
			mediaType:     "SERIES",
			targetService: "SONARR",
			title:         "Monitor Split Cour",
			payloadJSON: mustJSON(orchestrator.MonitorSeasonPayload{
				StagedActivityMeta: orchestrator.StagedActivityMeta{TitleRomaji: "Monitor Split Cour", AnilistStatus: "CURRENT"},
				SeriesID:           10,
				TVDBID:             1004,
				SeasonNumber:       1,
				EpisodeNumbers:     []int{13, 14},
				AnilistID:          1004,
				SplitCour:          true,
			}),
			wantSeason:   intPtr(1),
			wantEpisodes: []int{13, 14},
			wantStatus:   "CURRENT",
		},
		{
			name:          "monitor_season_specials_whole",
			actionType:    orchestrator.ActionMonitorSeason,
			mediaType:     "SERIES",
			targetService: "SONARR",
			title:         "Monitor Specials",
			payloadJSON: mustJSON(orchestrator.MonitorSeasonPayload{
				StagedActivityMeta: orchestrator.StagedActivityMeta{TitleRomaji: "Monitor Specials"},
				SeriesID:           11,
				TVDBID:             1005,
				SeasonNumber:       0,
				AnilistID:          1005,
			}),
			wantSeason: intPtr(0),
		},
		{
			name:          "unmonitor_season_completed",
			actionType:    orchestrator.ActionUnmonitorSeason,
			mediaType:     "SERIES",
			targetService: "SONARR",
			title:         "Unmonitor S2",
			payloadJSON: mustJSON(orchestrator.MonitorSeasonPayload{
				StagedActivityMeta: orchestrator.StagedActivityMeta{TitleRomaji: "Unmonitor S2", AnilistStatus: "COMPLETED"},
				SeriesID:           12,
				TVDBID:             1006,
				SeasonNumber:       2,
				Rule:               "UNMONITOR_COMPLETED",
				AnilistID:          1006,
			}),
			wantSeason: intPtr(2),
			wantRule:   "UNMONITOR_COMPLETED",
			wantStatus: "COMPLETED",
		},
		{
			name:          "unmonitor_movie_dropped",
			actionType:    orchestrator.ActionUnmonitorMovie,
			mediaType:     "MOVIE",
			targetService: "RADARR",
			title:         "Unmonitor Movie",
			payloadJSON: mustJSON(orchestrator.UnmonitorMoviePayload{
				StagedActivityMeta: orchestrator.StagedActivityMeta{TitleRomaji: "Unmonitor Movie", AnilistStatus: "DROPPED"},
				MovieID:            20,
				TMDBID:             2002,
				Title:              "Unmonitor Movie",
				Rule:               "UNMONITOR_DROPPED",
				AnilistID:          2002,
			}),
			wantRule:   "UNMONITOR_DROPPED",
			wantStatus: "DROPPED",
		},
		{
			name:          "unmonitor_episode_specials",
			actionType:    orchestrator.ActionUnmonitorEpisode,
			mediaType:     "SERIES",
			targetService: "SONARR",
			title:         "Unmonitor Watched Specials",
			payloadJSON: mustJSON(orchestrator.UnmonitorEpisodePayload{
				StagedActivityMeta: orchestrator.StagedActivityMeta{TitleRomaji: "Unmonitor Watched Specials", AnilistStatus: "CURRENT"},
				SeriesID:           13,
				TVDBID:             1007,
				EpisodeSeason:      0,
				EpisodeIDs:         []int{1, 2},
				EpisodeNumbers:     []int{1, 2},
				AnilistID:          1007,
			}),
			wantSeason:   intPtr(0),
			wantEpisodes: []int{1, 2},
			wantRule:     "UNMONITOR_WATCHED",
			wantStatus:   "CURRENT",
		},
		{
			name:          "delete_episode_file_watched",
			actionType:    orchestrator.ActionDeleteEpisodeFile,
			mediaType:     "SERIES",
			targetService: "SONARR",
			title:         "Delete Watched Ep",
			payloadJSON: mustJSON(orchestrator.DeleteEpisodeFilePayload{
				StagedActivityMeta: orchestrator.StagedActivityMeta{TitleRomaji: "Delete Watched Ep", AnilistStatus: "CURRENT"},
				SeriesID:           14,
				TVDBID:             1008,
				EpisodeSeason:      1,
				EpisodeIDs:         []int{5},
				EpisodeNumbers:     []int{5},
				EpisodeFileIDs:     []int{500},
				RequireUnmonitored: &reqUnmon,
				AnilistID:          1008,
			}),
			wantSeason:   intPtr(1),
			wantEpisodes: []int{5},
			wantRule:     "DELETE_WATCHED",
			wantStatus:   "CURRENT",
		},
		{
			name:          "delete_file_sonarr_specials_dropped",
			actionType:    orchestrator.ActionDeleteFile,
			mediaType:     "SERIES",
			targetService: "SONARR",
			title:         "Delete Dropped Specials",
			payloadJSON: mustJSON(orchestrator.DeleteFilePayload{
				StagedActivityMeta: orchestrator.StagedActivityMeta{TitleRomaji: "Delete Dropped Specials", AnilistStatus: "DROPPED"},
				SeriesID:           15,
				TVDBID:             1009,
				EpisodeSeason:      0,
				EpisodeIDs:         []int{3, 4},
				EpisodeNumbers:     []int{3, 4},
				EpisodeFileIDs:     []int{601, 602},
				RequireUnmonitored: &reqUnmon,
				Rule:               "DELETE_DROPPED",
				AnilistID:          1009,
			}),
			wantSeason:   intPtr(0),
			wantEpisodes: []int{3, 4},
			wantRule:     "DELETE_DROPPED",
			wantStatus:   "DROPPED",
		},
		{
			name:          "delete_file_radarr_completed",
			actionType:    orchestrator.ActionDeleteFile,
			mediaType:     "MOVIE",
			targetService: "RADARR",
			title:         "Delete Completed Movie",
			payloadJSON: mustJSON(orchestrator.DeleteFilePayload{
				StagedActivityMeta: orchestrator.StagedActivityMeta{TitleRomaji: "Delete Completed Movie", AnilistStatus: "COMPLETED"},
				MovieID:            21,
				MovieFileID:        701,
				TMDBID:             2003,
				RequireUnmonitored: &reqUnmon,
				Rule:               "DELETE_COMPLETED",
				AnilistID:          2003,
			}),
			wantRule:   "DELETE_COMPLETED",
			wantStatus: "COMPLETED",
		},
	}

	ids := make([]int, len(cases))
	if err := db.Write(ctx, func(ctx context.Context, tx *sql.Tx) error {
		for i, tc := range cases {
			res, err := tx.ExecContext(ctx, `
				INSERT INTO staged_sync_actions (action_type, media_type, title, target_service, target_endpoint, payload_json, status)
				VALUES (?, ?, ?, ?, 'http://example.invalid', ?, 'PENDING');
			`, string(tc.actionType), tc.mediaType, tc.title, tc.targetService, tc.payloadJSON)
			if err != nil {
				return err
			}
			id, _ := res.LastInsertId()
			ids[i] = int(id)
		}
		return nil
	}); err != nil {
		t.Fatalf("seed staged actions: %v", err)
	}

	if err := db.Write(ctx, func(ctx context.Context, tx *sql.Tx) error {
		for _, id := range ids {
			if err := orchestrator.RejectStagedActionTx(ctx, tx, id); err != nil {
				return err
			}
		}
		return nil
	}); err != nil {
		t.Fatalf("RejectStagedActionTx failed: %v", err)
	}

	page, err := db.QueryActivityHistory(ctx, storage.ActivityQuery{Page: 1, PageSize: 50, EventType: storage.ActivityEventStagedRejected})
	if err != nil {
		t.Fatalf("query activity: %v", err)
	}
	if page.TotalRecords != len(cases) {
		t.Fatalf("expected %d STAGED_REJECTED rows, got %d", len(cases), page.TotalRecords)
	}

	byStagedID := make(map[int]storage.ActivityRecord, len(page.Records))
	for _, rec := range page.Records {
		sid, ok := rec.Details["stagedActionId"].(float64)
		if !ok {
			t.Fatalf("record %d missing stagedActionId: %+v", rec.ID, rec.Details)
		}
		byStagedID[int(sid)] = rec
	}

	for i, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			rec, ok := byStagedID[ids[i]]
			if !ok {
				t.Fatalf("missing activity record for staged action %d", ids[i])
			}
			if tc.wantSeason != nil {
				got, exists := rec.Details["season"]
				if !exists {
					t.Errorf("expected season=%d, got missing in details=%+v", *tc.wantSeason, rec.Details)
				} else if gotNum, ok := got.(float64); !ok || int(gotNum) != *tc.wantSeason {
					t.Errorf("expected season=%d, got %T(%v)", *tc.wantSeason, got, got)
				}
			} else if _, exists := rec.Details["season"]; exists {
				t.Errorf("expected no season key, got %+v", rec.Details["season"])
			}

			if len(tc.wantEpisodes) > 0 {
				rawEps, ok := rec.Details["episodes"].([]any)
				if !ok || len(rawEps) != len(tc.wantEpisodes) {
					t.Errorf("expected episodes=%v, got %+v", tc.wantEpisodes, rec.Details["episodes"])
				} else {
					for j, wantEp := range tc.wantEpisodes {
						if int(rawEps[j].(float64)) != wantEp {
							t.Errorf("episodes[%d]: want %d, got %v", j, wantEp, rawEps[j])
						}
					}
				}
			} else if _, exists := rec.Details["episodes"]; exists {
				t.Errorf("expected no episodes key, got %+v", rec.Details["episodes"])
			}

			if tc.wantRule != "" {
				if got, _ := rec.Details["rule"].(string); got != tc.wantRule {
					t.Errorf("expected rule=%q, got %+v", tc.wantRule, rec.Details["rule"])
				}
			} else if _, exists := rec.Details["rule"]; exists {
				t.Errorf("expected no rule key, got %+v", rec.Details["rule"])
			}

			if tc.wantStatus != "" {
				if got, _ := rec.Details["anilistStatus"].(string); got != tc.wantStatus {
					t.Errorf("expected anilistStatus=%q, got %+v", tc.wantStatus, rec.Details["anilistStatus"])
				}
			} else if _, exists := rec.Details["anilistStatus"]; exists {
				t.Errorf("expected no anilistStatus key, got %+v", rec.Details["anilistStatus"])
			}
		})
	}
}
