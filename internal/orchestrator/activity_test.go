package orchestrator_test

import (
	"context"
	"database/sql"
	"encoding/json"
	"net/http"
	"net/http/httptest"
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

	radarrAdded := false
	radarrUnmonitored := false
	radarrDeleted := false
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
					Monitored:   !radarrUnmonitored,
					HasFile:     !radarrDeleted,
					MovieFileID: 77,
					Tags:        []int{1},
				},
			}
			if radarrAdded {
				movies = append(movies, servarr.Movie{ID: 21, TMDBID: 501, Title: "Kimi no Na wa.", Monitored: true, Tags: []int{1}})
			}
			_ = json.NewEncoder(w).Encode(movies)
		case r.Method == http.MethodPost && r.URL.Path == "/api/v3/movie":
			radarrAdded = true
			w.WriteHeader(http.StatusCreated)
			_ = json.NewEncoder(w).Encode(servarr.Movie{ID: 21, TMDBID: 501, Title: "Kimi no Na wa.", Monitored: true})
		case r.Method == http.MethodPut && r.URL.Path == "/api/v3/movie":
			radarrUnmonitored = true
			_ = json.NewEncoder(w).Encode(servarr.Movie{ID: 22, TMDBID: 502, Title: "Dropped Movie", Monitored: false})
		case r.Method == http.MethodDelete && r.URL.Path == "/api/v3/moviefile/77":
			radarrDeleted = true
			w.WriteHeader(http.StatusOK)
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(radarrSrv.Close)

	sonarrAdded := false
	watchedUnmonitored := false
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
			if sonarrAdded {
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
				if sonarrAdded {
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
			sonarrAdded = true
			w.WriteHeader(http.StatusCreated)
			_ = json.NewEncoder(w).Encode(servarr.Series{ID: 33, TVDBID: 603, Title: "Sousou no Frieren", Monitored: true, Tags: []int{1}})
		case r.Method == http.MethodGet && r.URL.Path == "/api/v3/episode":
			eps := []servarr.Episode{
				{ID: 401, SeriesID: 34, SeasonNumber: 1, EpisodeNumber: 1, Monitored: !watchedUnmonitored, HasFile: !watchedDeleted[901], EpisodeFileID: 901},
				{ID: 402, SeriesID: 34, SeasonNumber: 1, EpisodeNumber: 2, Monitored: !watchedUnmonitored, HasFile: !watchedDeleted[902], EpisodeFileID: 902},
				{ID: 403, SeriesID: 34, SeasonNumber: 1, EpisodeNumber: 3, Monitored: true, HasFile: false},
			}
			_ = json.NewEncoder(w).Encode(eps)
		case r.Method == http.MethodPut && r.URL.Path == "/api/v3/episode/monitor":
			watchedUnmonitored = true
			w.WriteHeader(http.StatusAccepted)
		case r.Method == http.MethodDelete && r.URL.Path == "/api/v3/episodefile/901":
			watchedDeleted[901] = true
			w.WriteHeader(http.StatusOK)
		case r.Method == http.MethodDelete && r.URL.Path == "/api/v3/episodefile/902":
			watchedDeleted[902] = true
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
	seriesAdded := false
	episodesReady := false
	sonarrSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/api/v3/tag":
			_ = json.NewEncoder(w).Encode([]servarr.Tag{{ID: 1, Label: "anilist-sync"}})
		case r.Method == http.MethodGet && r.URL.Path == "/api/v3/series/lookup":
			if !seriesAdded {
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
			seriesAdded = true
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
				if !episodesReady {
					_ = json.NewEncoder(w).Encode([]servarr.Episode{})
					return
				}
				_ = json.NewEncoder(w).Encode([]servarr.Episode{
					{ID: 701, SeriesID: 77, SeasonNumber: 1, EpisodeNumber: 1, Monitored: true},
					{ID: 702, SeriesID: 77, SeasonNumber: 1, EpisodeNumber: 2, Monitored: true},
				})
				return
			}
			// Part 2: series 88 has 3 episodes in scope; ep 1 file was already removed (HasFile=false), ep 2 has file 8002 (deleted), ep 3 has no file.
			_ = json.NewEncoder(w).Encode([]servarr.Episode{
				{ID: 801, SeriesID: 88, SeasonNumber: 1, EpisodeNumber: 1, Monitored: false, HasFile: false, EpisodeFileID: 8001},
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
	episodesReady = true
	if err := orch.ApplyStagedAction(ctx, addActionID); err != nil {
		t.Fatalf("retry compound apply failed: %v", err)
	}

	// Apply partial episode delete (file 8001 is 404, file 8002 deleted).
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
