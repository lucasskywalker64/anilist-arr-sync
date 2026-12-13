package orchestrator

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/lucasskywalker64/anilist-arr-sync/internal/anilist"
	"github.com/lucasskywalker64/anilist-arr-sync/internal/config"
	"github.com/lucasskywalker64/anilist-arr-sync/internal/resolver"
	"github.com/lucasskywalker64/anilist-arr-sync/internal/servarr"
	"github.com/lucasskywalker64/anilist-arr-sync/internal/storage"
)

type cleanupLibrary struct {
	series        servarr.Series
	episodes      []servarr.Episode
	movie         servarr.Movie
	calls         []string
	commandNames  []string
	commandEpIDs  [][]int
	failUnmonitor bool
	failTags      bool
	newSeries     bool
	emptyEpisodes bool
	tagLookups    int
}

func newCleanupTest(t *testing.T) (*Orchestrator, *cleanupLibrary) {
	t.Helper()
	db, err := storage.Open(filepath.Join(t.TempDir(), "cleanup.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	library := &cleanupLibrary{
		series: servarr.Series{ID: 1, TVDBID: 10, Monitored: true, Tags: []int{1}, Seasons: []servarr.Season{{SeasonNumber: 1, Monitored: true}}},
		movie:  servarr.Movie{ID: 2, TMDBID: 20, Monitored: true, Tags: []int{1}, HasFile: true, MovieFileID: 200},
		episodes: []servarr.Episode{
			{ID: 1, SeriesID: 1, SeasonNumber: 1, EpisodeNumber: 1, Monitored: true, HasFile: true, EpisodeFileID: 101},
			{ID: 2, SeriesID: 1, SeasonNumber: 1, EpisodeNumber: 2, Monitored: true, HasFile: true, EpisodeFileID: 102},
		},
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.Method != http.MethodGet {
			library.calls = append(library.calls, r.Method+" "+r.URL.Path)
		}
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/api/v3/tag":
			library.tagLookups++
			if library.failTags {
				http.Error(w, "tag failure", http.StatusUnauthorized)
				return
			}
			_ = json.NewEncoder(w).Encode([]servarr.Tag{{ID: 1, Label: "anilist-sync"}})
		case r.Method == http.MethodGet && r.URL.Path == "/api/v3/movie":
			movies := []servarr.Movie{}
			if library.movie.ID > 0 {
				movies = append(movies, library.movie)
			}
			_ = json.NewEncoder(w).Encode(movies)
		case r.Method == http.MethodGet && r.URL.Path == "/api/v3/movie/lookup/tmdb":
			_ = json.NewEncoder(w).Encode(servarr.Movie{TMDBID: 20})
		case r.Method == http.MethodGet && r.URL.Path == "/api/v3/movie/2":
			_ = json.NewEncoder(w).Encode(library.movie)
		case r.Method == http.MethodGet && r.URL.Path == "/api/v3/series":
			if library.newSeries {
				_ = json.NewEncoder(w).Encode([]servarr.Series{})
			} else {
				_ = json.NewEncoder(w).Encode([]servarr.Series{library.series})
			}
		case r.Method == http.MethodGet && r.URL.Path == "/api/v3/series/lookup":
			series := library.series
			if library.newSeries {
				series.ID = 0
			}
			_ = json.NewEncoder(w).Encode([]servarr.Series{series})
		case r.Method == http.MethodGet && r.URL.Path == "/api/v3/series/1":
			_ = json.NewEncoder(w).Encode(library.series)
		case r.Method == http.MethodGet && r.URL.Path == "/api/v3/episode":
			if library.emptyEpisodes {
				_ = json.NewEncoder(w).Encode([]servarr.Episode{})
				return
			}
			_ = json.NewEncoder(w).Encode(library.episodes)
		case r.Method == http.MethodPost && r.URL.Path == "/api/v3/series":
			var req servarr.AddSeriesRequest
			_ = json.NewDecoder(r.Body).Decode(&req)
			if req.AddOptions.SearchForMissingEpisodes {
				library.calls = append(library.calls, "search on add")
			}
			library.newSeries = false
			_ = json.NewEncoder(w).Encode(library.series)
		case r.Method == http.MethodPost && r.URL.Path == "/api/v3/movie":
			_ = json.NewEncoder(w).Encode(library.movie)
		case r.Method == http.MethodPut && r.URL.Path == "/api/v3/episode/monitor":
			var body struct {
				EpisodeIDs []int `json:"episodeIds"`
				Monitored  bool  `json:"monitored"`
			}
			_ = json.NewDecoder(r.Body).Decode(&body)
			if !body.Monitored && library.failUnmonitor {
				http.Error(w, "unmonitor failure", http.StatusUnauthorized)
				return
			}
			for i := range library.episodes {
				if containsInt(body.EpisodeIDs, library.episodes[i].ID) {
					library.episodes[i].Monitored = body.Monitored
				}
			}
			_ = json.NewEncoder(w).Encode([]any{})
		case r.Method == http.MethodPut && r.URL.Path == "/api/v3/series":
			var updated servarr.Series
			_ = json.NewDecoder(r.Body).Decode(&updated)
			for _, season := range updated.Seasons {
				for _, old := range library.series.Seasons {
					if season.SeasonNumber == old.SeasonNumber && season.Monitored != old.Monitored {
						for i := range library.episodes {
							if library.episodes[i].SeasonNumber == season.SeasonNumber {
								library.episodes[i].Monitored = season.Monitored
							}
						}
					}
				}
			}
			library.series = updated
			_ = json.NewEncoder(w).Encode(updated)
		case r.Method == http.MethodPut && r.URL.Path == "/api/v3/movie":
			_ = json.NewDecoder(r.Body).Decode(&library.movie)
			_ = json.NewEncoder(w).Encode(library.movie)
		case r.Method == http.MethodPost && r.URL.Path == "/api/v3/command":
			var body struct {
				Name       string `json:"name"`
				EpisodeIDs []int  `json:"episodeIds"`
			}
			_ = json.NewDecoder(r.Body).Decode(&body)
			library.commandNames = append(library.commandNames, body.Name)
			library.commandEpIDs = append(library.commandEpIDs, body.EpisodeIDs)
			for _, id := range body.EpisodeIDs {
				if id == 1 {
					t.Error("search includes watched episode")
				}
			}
			_ = json.NewEncoder(w).Encode(servarr.Command{ID: 1})
		case r.Method == http.MethodDelete:
			w.WriteHeader(http.StatusOK)
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(srv.Close)
	sonarr, _ := servarr.NewSonarrClient(srv.URL, "key")
	radarr, _ := servarr.NewRadarrClient(srv.URL, "key")
	cfg := config.NewDefault()
	cfg.DryRunMode = false
	cfg.TagName = "anilist-sync"
	return New(db, cfg, nil, sonarr, radarr), library
}

func cleanupEntry(status anilist.MediaListStatus) anilist.MediaListEntry {
	return anilist.MediaListEntry{Status: status, Progress: 1, Media: anilist.Media{ID: 100, Format: "TV", Title: anilist.MediaTitle{Romaji: "Anime"}}}
}

func TestApplyStagedActionRequiresOriginalEndpoint(t *testing.T) {
	o, library := newCleanupTest(t)
	ctx := t.Context()
	stage := func() {
		t.Helper()
		payload := UnmonitorMoviePayload{MovieID: 2, TMDBID: 20}
		if err := o.stageAction(ctx, ActionUnmonitorMovie, "MOVIE", "Movie", "RADARR", payload); err != nil {
			t.Fatal(err)
		}
	}
	original := strings.Replace(o.radarr.BaseURL(), "127.0.0.1", "localhost", 1)
	radarr, err := servarr.NewRadarrClient(original, "key")
	if err != nil {
		t.Fatal(err)
	}
	o.UpdateServarrConfig(*o.cfg, o.sonarr, radarr)
	stage()
	if err := o.db.Write(ctx, func(ctx context.Context, tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, "UPDATE staged_sync_actions SET target_endpoint = ?", strings.Replace(original, "localhost", "LOCALHOST", 1))
		return err
	}); err != nil {
		t.Fatal(err)
	}
	stage()

	replacement, err := servarr.NewRadarrClient(original+"/different-library", "key")
	if err != nil {
		t.Fatal(err)
	}
	o.UpdateServarrConfig(*o.cfg, o.sonarr, replacement)
	stage()
	actions, err := o.GetStagedActions(ctx, StagedStatusPending)
	if err != nil || len(actions) != 2 {
		t.Fatalf("expected independent pending actions for both endpoints: %v, %v", actions, err)
	}
	if err := o.ApplyStagedAction(ctx, actions[0].ID); !errors.Is(err, ErrStagedEndpointChanged) || len(library.calls) != 0 {
		t.Fatalf("apply with a different endpoint: calls=%v err=%v", library.calls, err)
	}
	caseChangedPath, err := servarr.NewRadarrClient(original+"/Different-Library", "key")
	if err != nil {
		t.Fatal(err)
	}
	o.UpdateServarrConfig(*o.cfg, o.sonarr, caseChangedPath)
	if err := o.ApplyStagedAction(ctx, actions[1].ID); !errors.Is(err, ErrStagedEndpointChanged) || len(library.calls) != 0 {
		t.Fatalf("apply with a case change in the path: calls=%v err=%v", library.calls, err)
	}
	if err := o.db.Write(ctx, func(ctx context.Context, tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, "UPDATE staged_sync_actions SET target_endpoint = '' WHERE id = ?", actions[1].ID)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	if err := o.ApplyStagedAction(ctx, actions[1].ID); !errors.Is(err, ErrStagedEndpointChanged) || len(library.calls) != 0 {
		t.Fatalf("apply legacy action without an endpoint: calls=%v err=%v", library.calls, err)
	}
	rotated, err := servarr.NewRadarrClient(original+"/", "rotated-key")
	if err != nil {
		t.Fatal(err)
	}
	o.UpdateServarrConfig(*o.cfg, o.sonarr, rotated)
	if err := o.ApplyStagedAction(ctx, actions[0].ID); err != nil || library.movie.Monitored {
		t.Fatalf("apply after key rotation: monitored=%v err=%v", library.movie.Monitored, err)
	}
}

func TestCleanup_UnresolvedCour(t *testing.T) {
	for _, status := range []anilist.MediaListStatus{anilist.StatusCompleted, anilist.StatusCurrent} {
		t.Run(string(status), func(t *testing.T) {
			o, lib := newCleanupTest(t)
			o.cfg.DeleteCompleted, o.cfg.DeleteWatched, o.cfg.UnmonitorWatched = true, true, true
			entry := cleanupEntry(status)
			entry.Media.Title.Romaji = "Anime Part 2"
			report := &SyncReport{}
			o.dispatchSonarr(context.Background(), entry, &resolver.Result{TargetID: 10, TVDBSeason: 1}, report)
			if len(lib.calls) != 0 || len(report.Errors) == 0 {
				t.Fatalf("expected unresolved scope error without mutations, calls=%v errors=%v", lib.calls, report.Errors)
			}
		})
	}
}

func TestCleanup_UnmatchedKnownCour(t *testing.T) {
	for _, title := range []string{"Anime Part 3", "Anime"} {
		t.Run(title, func(t *testing.T) {
			o, lib := newCleanupTest(t)
			o.cfg.DeleteCompleted = true
			lib.episodes[0].FinaleType = "midseason"
			entry := cleanupEntry(anilist.StatusCompleted)
			entry.Media.Title.Romaji = title
			report := &SyncReport{}
			o.dispatchSonarr(context.Background(), entry, &resolver.Result{TargetID: 10, TVDBSeason: 1}, report)
			if len(lib.calls) != 0 || len(report.Errors) != 1 {
				t.Fatalf("unresolved split season mutated: calls=%v errors=%v", lib.calls, report.Errors)
			}
		})
	}
}

func TestCleanup_TrailingMidseasonFinale(t *testing.T) {
	t.Run("resolves part one by word numeral and scopes cleanup to episodes", func(t *testing.T) {
		o, lib := newCleanupTest(t)
		o.cfg.UnmonitorCompleted = true
		o.cfg.DeleteCompleted = true
		lib.episodes[0].AirDate = "2026-08-14"
		lib.episodes[1].AirDate = "2026-10-23"
		lib.episodes[1].FinaleType = "midseason"
		entry := cleanupEntry(anilist.StatusCompleted)
		entry.Media.Title.Romaji = "Shiguang Dailiren III Part One"
		entry.Media.Title.English = "Link Click"
		report := &SyncReport{}

		out := o.dispatchSonarr(context.Background(), entry, &resolver.Result{TargetID: 10, TVDBSeason: 1}, report)
		if len(report.Errors) != 0 {
			t.Fatalf("unexpected errors: %v", report.Errors)
		}
		if !out.shouldUpsert || out.monitoredStatus != "UNMONITORED" {
			t.Fatalf("unexpected outcome: %+v", out)
		}
		wantCalls := []string{
			"PUT /api/v3/episode/monitor",
			"DELETE /api/v3/episodefile/101",
			"DELETE /api/v3/episodefile/102",
		}
		if !reflect.DeepEqual(lib.calls, wantCalls) {
			t.Fatalf("calls = %v, want %v", lib.calls, wantCalls)
		}
	})

	t.Run("resolves part one by premiere air date when title has no part marker", func(t *testing.T) {
		o, lib := newCleanupTest(t)
		o.cfg.UnmonitorCompleted = true
		lib.episodes[0].AirDate = "2026-08-14"
		lib.episodes[1].AirDate = "2026-10-23"
		lib.episodes[1].FinaleType = "midseason"
		year, month, day := 2026, 8, 14
		entry := cleanupEntry(anilist.StatusCompleted)
		entry.Media.Title.Romaji = "Link Click Season 3"
		entry.Media.StartDate = anilist.Date{Year: &year, Month: &month, Day: &day}
		report := &SyncReport{}

		out := o.dispatchSonarr(context.Background(), entry, &resolver.Result{TargetID: 10, TVDBSeason: 1}, report)
		if len(report.Errors) != 0 {
			t.Fatalf("unexpected errors: %v", report.Errors)
		}
		if !out.shouldUpsert || out.monitoredStatus != "UNMONITORED" {
			t.Fatalf("unexpected outcome: %+v", out)
		}
		wantCalls := []string{"PUT /api/v3/episode/monitor"}
		if !reflect.DeepEqual(lib.calls, wantCalls) {
			t.Fatalf("calls = %v, want %v", lib.calls, wantCalls)
		}
	})

	t.Run("blocks missing part two without mutating part one episodes", func(t *testing.T) {
		o, lib := newCleanupTest(t)
		o.cfg.UnmonitorCompleted = true
		o.cfg.DeleteCompleted = true
		lib.episodes[0].AirDate = "2026-08-14"
		lib.episodes[1].AirDate = "2026-10-23"
		lib.episodes[1].FinaleType = "midseason"
		entry := cleanupEntry(anilist.StatusCompleted)
		entry.Media.Title.Romaji = "Shiguang Dailiren III Part Two"
		report := &SyncReport{}

		out := o.dispatchSonarr(context.Background(), entry, &resolver.Result{TargetID: 10, TVDBSeason: 1}, report)
		if len(lib.calls) != 0 || len(report.Errors) != 1 || out.shouldUpsert {
			t.Fatalf("expected unresolved cour boundary error without mutations, calls=%v errors=%v out=%+v", lib.calls, report.Errors, out)
		}
	})
}

func TestExtractSubSeasonNumber(t *testing.T) {
	cases := []struct {
		title string
		want  int
	}{
		{"Anime Part 1", 1},
		{"Anime Cour 2", 2},
		{"Shiguang Dailiren III Part One", 1},
		{"Shiguang Dailiren III Part Two", 2},
		{"Anime cour three", 3},
		{"Link Click Season 3", 0},
		{"Partisan", 0},
	}
	for _, tc := range cases {
		if got := extractSubSeasonNumber(tc.title); got != tc.want {
			t.Errorf("extractSubSeasonNumber(%q) = %d, want %d", tc.title, got, tc.want)
		}
	}
}

func makeSplitSeasonEpisodes(total, midseasonAt int, monitoredFrom int) []servarr.Episode {
	base := time.Date(2024, 4, 2, 0, 0, 0, 0, time.UTC)
	eps := make([]servarr.Episode, total)
	for i := range total {
		epNum := i + 1
		finale := ""
		switch epNum {
		case midseasonAt:
			finale = "midseason"
		case total:
			finale = "season"
		}
		eps[i] = servarr.Episode{
			ID:            1000 + epNum,
			SeriesID:      1,
			SeasonNumber:  1,
			EpisodeNumber: epNum,
			AirDate:       base.AddDate(0, 0, i*7).Format("2006-01-02"),
			FinaleType:    finale,
			Monitored:     epNum >= monitoredFrom,
			HasFile:       epNum >= monitoredFrom,
			EpisodeFileID: 2000 + epNum,
		}
		if !eps[i].HasFile {
			eps[i].EpisodeFileID = 0
		}
	}
	return eps
}

func TestAdditive_UntaggedSeriesRespectsWatchedProgress(t *testing.T) {
	t.Run("does not re-monitor watched episodes or search season on untagged full-season entry", func(t *testing.T) {
		o, lib := newCleanupTest(t)
		o.cfg.UnmonitorWatched = true
		o.cfg.SonarrSearchOnAdd = true
		lib.series.Tags = nil
		lib.series.Seasons = []servarr.Season{{SeasonNumber: 1, Monitored: true}}
		lib.episodes = makeSplitSeasonEpisodes(25, 13, 12)

		epCount := 25
		year, month, day := 2024, 4, 2
		entry := anilist.MediaListEntry{
			Status:   anilist.StatusCurrent,
			Progress: 11,
			Media: anilist.Media{
				ID:        145728,
				Format:    "TV",
				Episodes:  &epCount,
				StartDate: anilist.Date{Year: &year, Month: &month, Day: &day},
				Title:     anilist.MediaTitle{Romaji: "Ookami to Koushinryou: MERCHANT MEETS THE WISE WOLF"},
			},
		}
		report := &SyncReport{}
		out := o.dispatchSonarr(context.Background(), entry, &resolver.Result{TargetID: 10, TVDBSeason: 1}, report)
		if len(report.Errors) != 0 {
			t.Fatalf("unexpected errors: %v", report.Errors)
		}
		if len(lib.calls) != 0 {
			t.Fatalf("expected no Sonarr mutations for already-monitored unwatched episodes, got calls=%v commands=%v", lib.calls, lib.commandNames)
		}
		if !out.shouldUpsert || out.monitoredStatus != "MONITORED" {
			t.Fatalf("unexpected outcome: %+v", out)
		}
		for i := range 11 {
			if lib.episodes[i].Monitored {
				t.Fatalf("watched episode %d was re-monitored", i+1)
			}
		}
	})

	t.Run("monitors only unwatched episodes and runs EpisodeSearch on untagged unmonitored season", func(t *testing.T) {
		o, lib := newCleanupTest(t)
		o.cfg.UnmonitorWatched = true
		o.cfg.SonarrSearchOnAdd = true
		lib.series.Tags = nil
		lib.series.Seasons = []servarr.Season{{SeasonNumber: 1, Monitored: false}}
		lib.episodes = makeSplitSeasonEpisodes(25, 13, 99) // none monitored, none have files

		epCount := 25
		year, month, day := 2024, 4, 2
		entry := anilist.MediaListEntry{
			Status:   anilist.StatusCurrent,
			Progress: 11,
			Media: anilist.Media{
				ID:        145728,
				Format:    "TV",
				Episodes:  &epCount,
				StartDate: anilist.Date{Year: &year, Month: &month, Day: &day},
				Title:     anilist.MediaTitle{Romaji: "Ookami to Koushinryou: MERCHANT MEETS THE WISE WOLF"},
			},
		}
		report := &SyncReport{}
		o.dispatchSonarr(context.Background(), entry, &resolver.Result{TargetID: 10, TVDBSeason: 1}, report)
		if len(report.Errors) != 0 {
			t.Fatalf("unexpected errors: %v", report.Errors)
		}
		for i, ep := range lib.episodes {
			wantMon := i >= 11
			if ep.Monitored != wantMon {
				t.Fatalf("episode %d monitored=%v, want %v", ep.EpisodeNumber, ep.Monitored, wantMon)
			}
		}
		if !reflect.DeepEqual(lib.commandNames, []string{"EpisodeSearch"}) {
			t.Fatalf("commands = %v, want [EpisodeSearch]", lib.commandNames)
		}
		if len(lib.commandEpIDs) != 1 || len(lib.commandEpIDs[0]) != 14 || lib.commandEpIDs[0][0] != 1012 {
			t.Fatalf("EpisodeSearch ids = %v, want 14 unwatched episodes starting at 1012", lib.commandEpIDs)
		}
	})
}

func TestCleanup_WholeSeasonEntryWithMidseasonFinale(t *testing.T) {
	t.Run("watched pruning crosses midseason boundary when AniList entry spans full season", func(t *testing.T) {
		o, lib := newCleanupTest(t)
		o.cfg.UnmonitorWatched = true
		lib.episodes = makeSplitSeasonEpisodes(25, 13, 1)

		epCount := 25
		year, month, day := 2024, 4, 2
		entry := anilist.MediaListEntry{
			Status:   anilist.StatusCurrent,
			Progress: 20,
			Media: anilist.Media{
				ID:        145728,
				Format:    "TV",
				Episodes:  &epCount,
				StartDate: anilist.Date{Year: &year, Month: &month, Day: &day},
				Title:     anilist.MediaTitle{Romaji: "Ookami to Koushinryou: MERCHANT MEETS THE WISE WOLF"},
			},
		}
		report := &SyncReport{}
		o.dispatchSonarr(context.Background(), entry, &resolver.Result{TargetID: 10, TVDBSeason: 1}, report)
		if len(report.Errors) != 0 {
			t.Fatalf("unexpected errors: %v", report.Errors)
		}
		for i, ep := range lib.episodes {
			wantMon := i >= 20
			if ep.Monitored != wantMon {
				t.Fatalf("episode %d monitored=%v, want %v", ep.EpisodeNumber, ep.Monitored, wantMon)
			}
		}
	})

	t.Run("completed cleanup unmonitors entire season without unresolved cour error", func(t *testing.T) {
		o, lib := newCleanupTest(t)
		o.cfg.UnmonitorCompleted = true
		lib.episodes = makeSplitSeasonEpisodes(25, 13, 1)

		epCount := 25
		year, month, day := 2024, 4, 2
		entry := anilist.MediaListEntry{
			Status:   anilist.StatusCompleted,
			Progress: 25,
			Media: anilist.Media{
				ID:        145728,
				Format:    "TV",
				Episodes:  &epCount,
				StartDate: anilist.Date{Year: &year, Month: &month, Day: &day},
				Title:     anilist.MediaTitle{Romaji: "Ookami to Koushinryou: MERCHANT MEETS THE WISE WOLF"},
			},
		}
		report := &SyncReport{}
		out := o.dispatchSonarr(context.Background(), entry, &resolver.Result{TargetID: 10, TVDBSeason: 1}, report)
		if len(report.Errors) != 0 {
			t.Fatalf("unexpected errors: %v", report.Errors)
		}
		if !out.shouldUpsert || out.monitoredStatus != "UNMONITORED" {
			t.Fatalf("unexpected outcome: %+v", out)
		}
		for _, ep := range lib.episodes {
			if ep.Monitored {
				t.Fatalf("episode %d still monitored after full-season completion", ep.EpisodeNumber)
			}
		}
	})

	t.Run("single-cour AniList entry with 13 episodes still slices cour 1 only", func(t *testing.T) {
		o, lib := newCleanupTest(t)
		o.cfg.UnmonitorCompleted = true
		lib.episodes = makeSplitSeasonEpisodes(25, 13, 1)

		epCount := 13
		year, month, day := 2024, 4, 2
		entry := anilist.MediaListEntry{
			Status:   anilist.StatusCompleted,
			Progress: 13,
			Media: anilist.Media{
				ID:        145729,
				Format:    "TV",
				Episodes:  &epCount,
				StartDate: anilist.Date{Year: &year, Month: &month, Day: &day},
				Title:     anilist.MediaTitle{Romaji: "Split Cour Show"},
			},
		}
		report := &SyncReport{}
		o.dispatchSonarr(context.Background(), entry, &resolver.Result{TargetID: 10, TVDBSeason: 1}, report)
		if len(report.Errors) != 0 {
			t.Fatalf("unexpected errors: %v", report.Errors)
		}
		for i, ep := range lib.episodes {
			wantMon := i >= 13
			if ep.Monitored != wantMon {
				t.Fatalf("episode %d monitored=%v, want %v", ep.EpisodeNumber, ep.Monitored, wantMon)
			}
		}
	})
}

func TestAdditive_SplitCourMonitoringUsesEpisodeSearch(t *testing.T) {
	o, lib := newCleanupTest(t)
	o.cfg.SonarrSearchOnAdd = true
	lib.episodes = []servarr.Episode{
		{ID: 101, SeriesID: 1, SeasonNumber: 1, EpisodeNumber: 1, AirDate: "2024-04-02", FinaleType: "midseason", Monitored: true, HasFile: true, EpisodeFileID: 201},
		{ID: 102, SeriesID: 1, SeasonNumber: 1, EpisodeNumber: 2, AirDate: "2024-07-02", FinaleType: "season", Monitored: false, HasFile: false},
	}
	entry := anilist.MediaListEntry{
		Status:   anilist.StatusCurrent,
		Progress: 0,
		Media:    anilist.Media{ID: 200, Format: "TV", Title: anilist.MediaTitle{Romaji: "Anime Part 2"}},
	}
	report := &SyncReport{}
	o.dispatchSonarr(context.Background(), entry, &resolver.Result{TargetID: 10, TVDBSeason: 1}, report)
	if len(report.Errors) != 0 {
		t.Fatalf("unexpected errors: %v", report.Errors)
	}
	if !reflect.DeepEqual(lib.commandNames, []string{"EpisodeSearch"}) {
		t.Fatalf("commands = %v, want [EpisodeSearch]", lib.commandNames)
	}
	if !reflect.DeepEqual(lib.commandEpIDs, [][]int{{102}}) {
		t.Fatalf("EpisodeSearch ids = %v, want [[102]]", lib.commandEpIDs)
	}
}

func TestCoversWholeSplitSeason(t *testing.T) {
	split25 := makeSplitSeasonEpisodes(25, 13, 1)
	trailing12 := makeSplitSeasonEpisodes(12, 12, 1)
	premiere := time.Date(2024, 4, 2, 0, 0, 0, 0, time.UTC)
	cour2Premiere := time.Date(2024, 7, 2, 0, 0, 0, 0, time.UTC)
	tol := 14 * 24 * time.Hour

	cases := []struct {
		name          string
		episodes      []servarr.Episode
		subSeasonNum  int
		mediaEpisodes int
		startDate     time.Time
		want          bool
	}{
		{"matches 25-ep entry on 13+12 season", split25, 0, 25, premiere, true},
		{"matches with zero startDate when counts match", split25, 0, 25, time.Time{}, true},
		{"rejects single-cour episode count", split25, 0, 13, premiere, false},
		{"rejects explicit Part 1 marker", split25, 1, 25, premiere, false},
		{"rejects cour 2 start date", split25, 0, 25, cour2Premiere, false},
		{"rejects trailing midseason single-slice season", trailing12, 0, 12, premiere, false},
		{"rejects unknown episode count", split25, 0, 0, premiere, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := coversWholeSplitSeason(tc.episodes, 1, tc.subSeasonNum, tc.mediaEpisodes, tc.startDate, tol); got != tc.want {
				t.Fatalf("coversWholeSplitSeason() = %v, want %v", got, tc.want)
			}
		})
	}
}

func TestCleanup_SharedFileAcrossCours(t *testing.T) {
	o, lib := newCleanupTest(t)
	o.cfg.DeleteCompleted = true
	lib.episodes[0].FinaleType = "midseason"
	lib.episodes[1].EpisodeFileID = 101
	entry := cleanupEntry(anilist.StatusCompleted)
	entry.Media.Title.Romaji = "Anime Part 2"
	report := &SyncReport{}
	o.dispatchSonarr(context.Background(), entry, &resolver.Result{TargetID: 10, TVDBSeason: 1}, report)
	if len(lib.calls) != 0 || len(report.Errors) != 0 {
		t.Fatalf("file shared across cour boundary deleted: calls=%v errors=%v", lib.calls, report.Errors)
	}
}

func TestCleanup_SeasonZero(t *testing.T) {
	o, lib := newCleanupTest(t)
	o.cfg.DeleteCompleted = true
	lib.series.Seasons = append(lib.series.Seasons, servarr.Season{SeasonNumber: 0, Monitored: true})
	lib.episodes = append(lib.episodes, servarr.Episode{ID: 3, SeasonNumber: 0, EpisodeNumber: 1, HasFile: true, EpisodeFileID: 103})
	entry := cleanupEntry(anilist.StatusCompleted)
	entry.Media.Title.Romaji = "Anime Season 1 Special"
	report := &SyncReport{}
	out := o.dispatchSonarr(context.Background(), entry, &resolver.Result{TargetID: 10, TVDBSeason: 0, Tier: resolver.TierOverride}, report)
	if !reflect.DeepEqual(lib.calls, []string{"DELETE /api/v3/episodefile/103"}) || out.season != 0 {
		t.Fatalf("wrong special scope: calls=%v outcome=%+v errors=%v", lib.calls, out, report.Errors)
	}
}

func TestCleanup_SharedFile(t *testing.T) {
	for _, dryRun := range []bool{false, true} {
		t.Run(map[bool]string{false: "active", true: "staged"}[dryRun], func(t *testing.T) {
			o, lib := newCleanupTest(t)
			o.cfg.DeleteWatched, o.cfg.DryRunMode = true, dryRun
			lib.episodes[1].EpisodeFileID = 101
			report := &SyncReport{}
			o.dispatchSonarr(context.Background(), cleanupEntry(anilist.StatusCurrent), &resolver.Result{TargetID: 10, TVDBSeason: 1}, report)
			if len(lib.calls) != 0 {
				t.Fatalf("deleted shared file: %v", lib.calls)
			}
			actions, err := o.GetStagedActions(context.Background(), StagedStatusPending)
			if err != nil || len(actions) != 0 {
				t.Fatalf("staged shared file: %v, %v", actions, err)
			}
		})
	}
}

func TestCleanup_WatchedMonitoringAndFailure(t *testing.T) {
	for _, fail := range []bool{false, true} {
		t.Run(map[bool]string{false: "preserve watched prefix", true: "stop deletion on failure"}[fail], func(t *testing.T) {
			o, lib := newCleanupTest(t)
			o.cfg.UnmonitorWatched, o.cfg.DeleteWatched = true, true
			lib.failUnmonitor = fail
			lib.series.Seasons[0].Monitored = false
			lib.episodes[1].Monitored = false
			report := &SyncReport{}
			o.dispatchSonarr(context.Background(), cleanupEntry(anilist.StatusCurrent), &resolver.Result{TargetID: 10, TVDBSeason: 1}, report)
			if fail {
				for _, call := range lib.calls {
					if strings.HasPrefix(call, "DELETE") {
						t.Fatalf("deleted after unmonitor failed: %v", lib.calls)
					}
				}
				if len(report.Errors) == 0 {
					t.Fatal("missing unmonitor error")
				}
			} else if lib.episodes[0].Monitored || !lib.episodes[1].Monitored {
				t.Fatalf("wrong monitoring state: %+v", lib.episodes)
			}
		})
	}
}

func TestCleanup_DryRunPreservesMonitoring(t *testing.T) {
	o, _ := newCleanupTest(t)
	o.cfg.DryRunMode, o.cfg.UnmonitorCompleted = true, true
	out := o.dispatchSonarr(context.Background(), cleanupEntry(anilist.StatusCompleted), &resolver.Result{TargetID: 10, TVDBSeason: 1}, &SyncReport{})
	if out.monitoredStatus != "MONITORED" {
		t.Fatalf("dry run changed monitoring to %s", out.monitoredStatus)
	}
}

func TestCleanup_RadarrLibraryLookup(t *testing.T) {
	o, lib := newCleanupTest(t)
	o.cfg.UnmonitorCompleted, o.cfg.DeleteCompleted = true, true
	report := &SyncReport{}
	o.dispatchRadarr(context.Background(), cleanupEntry(anilist.StatusCompleted), &resolver.Result{TargetID: 20}, report)
	if !reflect.DeepEqual(lib.calls, []string{"PUT /api/v3/movie", "DELETE /api/v3/moviefile/200"}) {
		t.Fatalf("cleanup failed: calls=%v errors=%v", lib.calls, report.Errors)
	}
}

func TestCleanup_CompletedImports(t *testing.T) {
	o, lib := newCleanupTest(t)
	o.cfg.AniListTvStatus, o.cfg.AniListMovieStatus = "COMPLETED", "COMPLETED"
	lib.newSeries, lib.movie.ID = true, 0
	report := &SyncReport{}
	o.dispatchSonarr(context.Background(), cleanupEntry(anilist.StatusCompleted), &resolver.Result{TargetID: 10, TVDBSeason: 1}, report)
	o.dispatchRadarr(context.Background(), cleanupEntry(anilist.StatusCompleted), &resolver.Result{TargetID: 20}, report)
	if !reflect.DeepEqual(lib.calls, []string{"POST /api/v3/series", "POST /api/v3/movie"}) {
		t.Fatalf("completed imports skipped: %v errors=%v", lib.calls, report.Errors)
	}
}

func TestCleanup_TagErrors(t *testing.T) {
	o, lib := newCleanupTest(t)
	o.cfg.DeleteCompleted = true
	lib.failTags = true
	report := &SyncReport{}
	o.dispatchSonarr(context.Background(), cleanupEntry(anilist.StatusCompleted), &resolver.Result{TargetID: 10, TVDBSeason: 1}, report)
	if len(report.Errors) != 1 || len(lib.calls) != 0 {
		t.Fatalf("tag failure hidden: %v calls=%v", report.Errors, lib.calls)
	}
}

func TestCleanup_StagedOrderingAndTagRemoval(t *testing.T) {
	o, lib := newCleanupTest(t)
	o.cfg.DryRunMode, o.cfg.UnmonitorCompleted, o.cfg.DeleteCompleted = true, true, true
	o.dispatchSonarr(context.Background(), cleanupEntry(anilist.StatusCompleted), &resolver.Result{TargetID: 10, TVDBSeason: 1}, &SyncReport{})
	actions, err := o.GetStagedActions(context.Background(), StagedStatusPending)
	if err != nil || len(actions) != 2 {
		t.Fatalf("staging failed: %v %v", actions, err)
	}
	if err := o.ApplyStagedAction(context.Background(), actions[1].ID); err == nil {
		t.Fatal("deletion allowed before unmonitoring")
	}
	if err := o.ApplyStagedAction(context.Background(), actions[0].ID); err != nil {
		t.Fatal(err)
	}
	lib.series.Tags = nil
	if err := o.ApplyStagedAction(context.Background(), actions[1].ID); err == nil {
		t.Fatal("deletion allowed after managed tag removed")
	}
	lib.series.Tags = []int{1}
	if err := o.ApplyStagedAction(context.Background(), actions[1].ID); err != nil {
		t.Fatal(err)
	}
}

func TestCleanup_StagedMovieGuards(t *testing.T) {
	o, lib := newCleanupTest(t)
	o.cfg.DryRunMode, o.cfg.UnmonitorCompleted, o.cfg.DeleteCompleted = true, true, true
	o.dispatchRadarr(context.Background(), cleanupEntry(anilist.StatusCompleted), &resolver.Result{TargetID: 20}, &SyncReport{})
	actions, err := o.GetStagedActions(context.Background(), StagedStatusPending)
	if err != nil || len(actions) != 2 {
		t.Fatalf("staging failed: %v %v", actions, err)
	}
	deleteID := actions[1].ID
	if err := o.ApplyStagedAction(context.Background(), deleteID); err == nil {
		t.Fatal("movie deleted before unmonitor")
	}
	if err := o.ApplyStagedAction(context.Background(), actions[0].ID); err != nil {
		t.Fatal(err)
	}
	lib.movie.Tags = nil
	if err := o.ApplyStagedAction(context.Background(), deleteID); err == nil {
		t.Fatal("untagged movie deleted")
	}
	lib.movie.Tags, lib.movie.MovieFileID = []int{1}, 201
	if err := o.ApplyStagedAction(context.Background(), deleteID); err == nil {
		t.Fatal("replaced movie file deleted")
	}
	lib.movie.MovieFileID = 200
	if err := o.ApplyStagedAction(context.Background(), deleteID); err != nil {
		t.Fatal(err)
	}
}

func TestCleanup_LegacyDeletionRequiresRestaging(t *testing.T) {
	o, lib := newCleanupTest(t)
	if err := o.stageAction(context.Background(), ActionDeleteFile, "MOVIE", "Movie", "RADARR", DeleteFilePayload{MovieID: 2, MovieFileID: 200}); err != nil {
		t.Fatal(err)
	}
	actions, err := o.GetStagedActions(context.Background(), StagedStatusPending)
	if err != nil || len(actions) != 1 {
		t.Fatalf("staging failed: %v %v", actions, err)
	}
	if err := o.ApplyStagedAction(context.Background(), actions[0].ID); err == nil || len(lib.calls) != 0 {
		t.Fatalf("legacy deletion ran without prerequisites: calls=%v err=%v", lib.calls, err)
	}
}

func TestCleanup_StagedFileScopeChanges(t *testing.T) {
	for _, change := range []string{"shared", "missing"} {
		t.Run(change, func(t *testing.T) {
			o, lib := newCleanupTest(t)
			o.cfg.DryRunMode, o.cfg.DeleteWatched = true, true
			o.dispatchSonarr(context.Background(), cleanupEntry(anilist.StatusCurrent), &resolver.Result{TargetID: 10, TVDBSeason: 1}, &SyncReport{})
			actions, err := o.GetStagedActions(context.Background(), StagedStatusPending)
			if err != nil || len(actions) != 1 {
				t.Fatalf("staging failed: %v %v", actions, err)
			}
			if change == "shared" {
				lib.episodes[1].EpisodeFileID = 101
			} else {
				lib.episodes[0].HasFile, lib.episodes[0].EpisodeFileID = false, 0
			}
			err = o.ApplyStagedAction(context.Background(), actions[0].ID)
			if (change == "shared" && err == nil) || (change == "missing" && err != nil) || len(lib.calls) != 0 {
				t.Fatalf("unsafe staged file deletion: calls=%v err=%v", lib.calls, err)
			}
		})
	}
}

func TestCleanup_OverviewErrorRecordedOnce(t *testing.T) {
	o, _ := newCleanupTest(t)
	o.cfg.AniListUsername = "user"
	if err := o.db.Write(context.Background(), func(ctx context.Context, tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `INSERT INTO synced_media (anilist_id, media_type, title_romaji, anilist_status) VALUES (1, 'SERIES', 'Seeded', 'CURRENT')`)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		http.Error(w, "anilist failure", http.StatusUnauthorized)
	}))
	defer srv.Close()
	o.al = anilist.NewClient(srv.URL, anilist.WithRateLimit(60000))
	report, err := o.Sync(context.Background(), TriggerManualWeb)
	if err == nil || report == nil || len(report.Errors) != 1 {
		t.Fatalf("expected one recorded error on AniList failure, got %v %v", report, err)
	}
}

func TestCleanup_HistoricalUnmappedTitles(t *testing.T) {
	o, _ := newCleanupTest(t)
	o.cfg.AniListUsername, o.cfg.DeleteCompleted = "user", true
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"data": map[string]any{"MediaListCollection": map[string]any{"lists": []any{map[string]any{"status": "COMPLETED", "entries": []anilist.MediaListEntry{cleanupEntry(anilist.StatusCompleted)}}}, "hasNextChunk": false}}})
	}))
	defer srv.Close()
	o.al = anilist.NewClient(srv.URL)
	report, err := o.Sync(context.Background(), TriggerManualWeb)
	if err != nil || report.QueuedReview != 0 {
		t.Fatalf("historical title queued: %v %v", report, err)
	}
	if err := o.db.Read(context.Background(), func(ctx context.Context, q storage.Querier) error {
		var count int
		if err := q.QueryRowContext(ctx, "SELECT COUNT(*) FROM review_queue").Scan(&count); err != nil {
			return err
		}
		if count != 0 {
			t.Errorf("historical title persisted in review queue")
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
}

func TestCleanup_StagingFailureStopsDeletion(t *testing.T) {
	o, lib := newCleanupTest(t)
	o.cfg.DryRunMode, o.cfg.UnmonitorWatched, o.cfg.DeleteWatched = true, true, true
	if err := o.db.Write(context.Background(), func(ctx context.Context, tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `CREATE TRIGGER reject_unmonitor BEFORE INSERT ON staged_sync_actions WHEN NEW.action_type = 'UNMONITOR_EPISODE' BEGIN SELECT RAISE(FAIL, 'staging failure'); END`)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	report := &SyncReport{}
	o.dispatchSonarr(context.Background(), cleanupEntry(anilist.StatusCurrent), &resolver.Result{TargetID: 10, TVDBSeason: 1}, report)
	actions, err := o.GetStagedActions(context.Background(), StagedStatusPending)
	if err != nil || len(actions) != 0 || len(report.Errors) == 0 || len(lib.calls) != 0 {
		t.Fatalf("deletion survived staging failure: actions=%v errors=%v err=%v", actions, report.Errors, err)
	}
}

func TestCleanup_NewSeriesPrunesBeforeSearch(t *testing.T) {
	for _, dryRun := range []bool{false, true} {
		t.Run(map[bool]string{false: "active", true: "staged"}[dryRun], func(t *testing.T) {
			o, lib := newCleanupTest(t)
			o.cfg.DryRunMode, o.cfg.UnmonitorWatched, o.cfg.SonarrSearchOnAdd = dryRun, true, true
			lib.newSeries = true
			for i := range lib.episodes {
				lib.episodes[i].HasFile = false
			}
			report := &SyncReport{}
			o.dispatchSonarr(context.Background(), cleanupEntry(anilist.StatusCurrent), &resolver.Result{TargetID: 10, TVDBSeason: 1}, report)
			if dryRun {
				if len(lib.calls) != 0 {
					t.Fatalf("dry run made changes: %v", lib.calls)
				}
				actions, err := o.GetStagedActions(context.Background(), StagedStatusPending)
				if err != nil || len(actions) != 1 {
					t.Fatalf("staging failed: %v %v", actions, err)
				}
				if err := o.ApplyStagedAction(context.Background(), actions[0].ID); err != nil {
					t.Fatal(err)
				}
			}
			want := []string{"POST /api/v3/series", "PUT /api/v3/episode/monitor", "POST /api/v3/command"}
			if !reflect.DeepEqual(lib.calls, want) || lib.episodes[0].Monitored || len(report.Errors) > 0 {
				t.Fatalf("search ran before pruning: calls=%v errors=%v", lib.calls, report.Errors)
			}
		})
	}
}

func TestCleanup_StagedAdditionRetriesPruningWithoutAddingAgain(t *testing.T) {
	o, lib := newCleanupTest(t)
	o.cfg.DryRunMode, o.cfg.UnmonitorWatched, o.cfg.SonarrSearchOnAdd = true, true, true
	lib.newSeries, lib.failUnmonitor = true, true
	for i := range lib.episodes {
		lib.episodes[i].HasFile = false
	}
	o.dispatchSonarr(context.Background(), cleanupEntry(anilist.StatusCurrent), &resolver.Result{TargetID: 10, TVDBSeason: 1}, &SyncReport{})
	actions, err := o.GetStagedActions(context.Background(), StagedStatusPending)
	if err != nil || len(actions) != 1 {
		t.Fatalf("staging failed: %v %v", actions, err)
	}
	if err := o.ApplyStagedAction(context.Background(), actions[0].ID); err == nil {
		t.Fatal("failed pruning reported success")
	}
	for _, call := range lib.calls {
		if call == "POST /api/v3/command" || call == "search on add" {
			t.Fatalf("searched after failed pruning: %v", lib.calls)
		}
	}
	lib.failUnmonitor = false
	if err := o.ApplyStagedAction(context.Background(), actions[0].ID); err != nil {
		t.Fatal(err)
	}
	adds := 0
	for _, call := range lib.calls {
		if call == "POST /api/v3/series" {
			adds++
		}
	}
	if adds != 1 || lib.episodes[0].Monitored {
		t.Fatalf("retry added twice or lost progress: %v", lib.calls)
	}
}

func setupCleanupSync(t *testing.T, o *Orchestrator) {
	t.Helper()
	o.cfg.AniListUsername = "user"
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"data": map[string]any{"MediaListCollection": map[string]any{
			"lists":        []any{map[string]any{"status": "CURRENT", "entries": []anilist.MediaListEntry{cleanupEntry(anilist.StatusCurrent)}}},
			"hasNextChunk": false,
		}}})
	}))
	t.Cleanup(srv.Close)
	o.al = anilist.NewClient(srv.URL)
	if err := o.db.Write(context.Background(), func(ctx context.Context, tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `INSERT INTO mapping_overrides (anilist_id, media_type, tvdb_id, seasons) VALUES (100, 'SERIES', 10, '1')`)
		return err
	}); err != nil {
		t.Fatal(err)
	}
}

func TestCleanup_NormalMonitoringDoesNotNeedTags(t *testing.T) {
	o, lib := newCleanupTest(t)
	setupCleanupSync(t, o)
	lib.failTags = true
	lib.series.Seasons[0].Monitored = false
	report, err := o.Sync(context.Background(), TriggerManualWeb)
	if err != nil || len(report.Errors) != 0 || !lib.series.Seasons[0].Monitored || lib.tagLookups != 0 {
		t.Fatalf("normal monitoring depended on tags: report=%+v err=%v lookups=%d", report, err, lib.tagLookups)
	}
	if err := o.db.Read(context.Background(), func(ctx context.Context, q storage.Querier) error {
		var count int
		if err := q.QueryRowContext(ctx, "SELECT COUNT(*) FROM synced_media WHERE anilist_id = 100").Scan(&count); err != nil {
			return err
		}
		if count != 1 {
			t.Errorf("monitored series was not recorded")
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
}

func TestCleanup_DelayedEpisodesRetainSearch(t *testing.T) {
	for _, dryRun := range []bool{false, true} {
		t.Run(map[bool]string{false: "active", true: "staged"}[dryRun], func(t *testing.T) {
			o, lib := newCleanupTest(t)
			setupCleanupSync(t, o)
			o.cfg.DryRunMode, o.cfg.UnmonitorWatched, o.cfg.SonarrSearchOnAdd = dryRun, true, true
			lib.newSeries, lib.emptyEpisodes = true, true
			for i := range lib.episodes {
				lib.episodes[i].HasFile = false
			}
			report, err := o.Sync(context.Background(), TriggerManualWeb)
			if err != nil || len(report.Errors) != 0 {
				t.Fatalf("initial sync failed: %+v %v", report, err)
			}
			var actionID int
			if dryRun {
				actions, err := o.GetStagedActions(context.Background(), StagedStatusPending)
				if err != nil || len(actions) != 1 {
					t.Fatalf("staging failed: %v %v", actions, err)
				}
				actionID = actions[0].ID
				if err := o.ApplyStagedAction(context.Background(), actionID); err == nil {
					t.Fatal("empty episode list completed staged addition")
				}
			}
			if !reflect.DeepEqual(lib.calls, []string{"POST /api/v3/series"}) {
				t.Fatalf("searched or pruned before refresh: %v", lib.calls)
			}
			if err := o.db.Read(context.Background(), func(ctx context.Context, q storage.Querier) error {
				var count int
				if err := q.QueryRowContext(ctx, "SELECT COUNT(*) FROM synced_media WHERE anilist_id = 100").Scan(&count); err != nil {
					return err
				}
				if count != 1 {
					t.Error("successful addition was not recorded")
				}
				return nil
			}); err != nil {
				t.Fatal(err)
			}
			// A fresh orchestrator must retain the follow-up across sync runs.
			o = New(o.db, o.cfg, o.al, o.sonarr, o.radarr)
			lib.emptyEpisodes = false
			if dryRun {
				if err := o.ApplyStagedAction(context.Background(), actionID); err != nil {
					t.Fatal(err)
				}
				actions, err := o.GetStagedActions(context.Background(), StagedStatusPending)
				if err != nil || len(actions) != 0 {
					t.Fatalf("completed addition remained pending: %v %v", actions, err)
				}
			} else {
				report, err = o.Sync(context.Background(), TriggerManualWeb)
				if err != nil || len(report.Errors) != 0 {
					t.Fatalf("follow-up sync failed: %+v %v", report, err)
				}
				if _, err := o.Sync(context.Background(), TriggerManualWeb); err != nil {
					t.Fatal(err)
				}
			}
			want := []string{"POST /api/v3/series", "PUT /api/v3/episode/monitor", "POST /api/v3/command"}
			if !reflect.DeepEqual(lib.calls, want) || lib.episodes[0].Monitored {
				t.Fatalf("deferred follow-up lost or repeated: %v", lib.calls)
			}
		})
	}
}

func TestCleanup_WatchedRulesOnCompleted(t *testing.T) {
	newSync := func(t *testing.T, entries []anilist.MediaListEntry) (*Orchestrator, *cleanupLibrary) {
		t.Helper()
		o, lib := newCleanupTest(t)
		o.cfg.AniListUsername = "user"
		o.cfg.AniListTvStatus = "CURRENT"
		o.cfg.AniListMovieStatus = "CURRENT"
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{"data": map[string]any{"MediaListCollection": map[string]any{
				"lists":        []any{map[string]any{"status": "COMPLETED", "entries": entries}},
				"hasNextChunk": false,
			}}})
		}))
		t.Cleanup(srv.Close)
		o.al = anilist.NewClient(srv.URL)
		if err := o.db.Write(context.Background(), func(ctx context.Context, tx *sql.Tx) error {
			if _, err := tx.ExecContext(ctx, `INSERT INTO mapping_overrides (anilist_id, media_type, tvdb_id, seasons) VALUES (100, 'SERIES', 10, '1')`); err != nil {
				return err
			}
			_, err := tx.ExecContext(ctx, `INSERT INTO mapping_overrides (anilist_id, media_type, tmdb_id) VALUES (200, 'MOVIE', 20)`)
			return err
		}); err != nil {
			t.Fatal(err)
		}
		return o, lib
	}

	completedSeries := anilist.MediaListEntry{
		Status:   anilist.StatusCompleted,
		Progress: 2,
		Media:    anilist.Media{ID: 100, Format: "TV", Title: anilist.MediaTitle{Romaji: "Anime"}},
	}
	completedMovie := anilist.MediaListEntry{
		Status:   anilist.StatusCompleted,
		Progress: 1,
		Media:    anilist.Media{ID: 200, Format: "MOVIE", Title: anilist.MediaTitle{Romaji: "Movie"}},
	}

	t.Run("DeleteWatched deletes final episode on COMPLETED without touching Radarr movie", func(t *testing.T) {
		o, lib := newSync(t, []anilist.MediaListEntry{completedSeries, completedMovie})
		o.cfg.DeleteWatched = true
		lib.episodes[0].HasFile, lib.episodes[0].EpisodeFileID = false, 0

		report, err := o.Sync(context.Background(), TriggerManualWeb)
		if err != nil || len(report.Errors) != 0 {
			t.Fatalf("sync failed: report=%+v err=%v", report, err)
		}
		want := []string{"DELETE /api/v3/episodefile/102"}
		if !reflect.DeepEqual(lib.calls, want) {
			t.Fatalf("calls = %v, want %v", lib.calls, want)
		}
		if !lib.movie.Monitored {
			t.Fatal("Radarr movie should remain monitored")
		}
	})

	t.Run("UnmonitorWatched unmonitors final episode on COMPLETED without touching Radarr movie", func(t *testing.T) {
		o, lib := newSync(t, []anilist.MediaListEntry{completedSeries, completedMovie})
		o.cfg.UnmonitorWatched = true
		lib.episodes[0].Monitored = false

		report, err := o.Sync(context.Background(), TriggerManualWeb)
		if err != nil || len(report.Errors) != 0 {
			t.Fatalf("sync failed: report=%+v err=%v", report, err)
		}
		want := []string{"PUT /api/v3/episode/monitor"}
		if !reflect.DeepEqual(lib.calls, want) {
			t.Fatalf("calls = %v, want %v", lib.calls, want)
		}
		if lib.episodes[1].Monitored {
			t.Fatal("final episode should be unmonitored on COMPLETED")
		}
		if !lib.movie.Monitored {
			t.Fatal("Radarr movie should remain monitored")
		}
	})

	t.Run("UnmonitorCompleted with DeleteWatched unmonitors season and deletes watched files", func(t *testing.T) {
		o, lib := newSync(t, []anilist.MediaListEntry{completedSeries})
		o.cfg.UnmonitorCompleted = true
		o.cfg.DeleteWatched = true

		report, err := o.Sync(context.Background(), TriggerManualWeb)
		if err != nil || len(report.Errors) != 0 {
			t.Fatalf("sync failed: report=%+v err=%v", report, err)
		}
		want := []string{"PUT /api/v3/series", "DELETE /api/v3/episodefile/101", "DELETE /api/v3/episodefile/102"}
		if !reflect.DeepEqual(lib.calls, want) {
			t.Fatalf("calls = %v, want %v", lib.calls, want)
		}
	})

	t.Run("Completed and watched rules together do not duplicate calls", func(t *testing.T) {
		o, lib := newSync(t, []anilist.MediaListEntry{completedSeries})
		o.cfg.UnmonitorCompleted, o.cfg.DeleteCompleted = true, true
		o.cfg.UnmonitorWatched, o.cfg.DeleteWatched = true, true

		report, err := o.Sync(context.Background(), TriggerManualWeb)
		if err != nil || len(report.Errors) != 0 {
			t.Fatalf("sync failed: report=%+v err=%v", report, err)
		}
		want := []string{"PUT /api/v3/series", "DELETE /api/v3/episodefile/101", "DELETE /api/v3/episodefile/102"}
		if !reflect.DeepEqual(lib.calls, want) {
			t.Fatalf("calls = %v, want %v", lib.calls, want)
		}
	})

	t.Run("Mapped COMPLETED series absent from Sonarr is not added when only watched rules are enabled", func(t *testing.T) {
		o, lib := newSync(t, []anilist.MediaListEntry{completedSeries})
		o.cfg.UnmonitorWatched, o.cfg.DeleteWatched = true, true
		lib.newSeries = true

		report, err := o.Sync(context.Background(), TriggerManualWeb)
		if err != nil || len(report.Errors) != 0 || len(lib.calls) != 0 {
			t.Fatalf("missing completed series should not be added: report=%+v calls=%v err=%v", report, lib.calls, err)
		}
	})
}

func TestCleanup_HistoricalUnmappedCompletedWithWatchedOnly(t *testing.T) {
	o, lib := newCleanupTest(t)
	o.cfg.AniListUsername = "user"
	o.cfg.AniListTvStatus = "CURRENT"
	o.cfg.UnmonitorWatched = true
	o.cfg.DeleteWatched = true
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"data": map[string]any{"MediaListCollection": map[string]any{
			"lists":        []any{map[string]any{"status": "COMPLETED", "entries": []anilist.MediaListEntry{cleanupEntry(anilist.StatusCompleted)}}},
			"hasNextChunk": false,
		}}})
	}))
	defer srv.Close()
	o.al = anilist.NewClient(srv.URL)

	report, err := o.Sync(context.Background(), TriggerManualWeb)
	if err != nil || report.QueuedReview != 0 || len(lib.calls) != 0 {
		t.Fatalf("historical completed entry added or queued: report=%+v calls=%v err=%v", report, lib.calls, err)
	}
	if err := o.db.Read(context.Background(), func(ctx context.Context, q storage.Querier) error {
		var count int
		if err := q.QueryRowContext(ctx, "SELECT COUNT(*) FROM review_queue").Scan(&count); err != nil {
			return err
		}
		if count != 0 {
			t.Errorf("historical completed title persisted in review_queue")
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
}

func TestCleanup_DeletionGracePeriod(t *testing.T) {
	baseNow := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)

	t.Run("defers deletion within grace window across all paths then deletes after grace elapses", func(t *testing.T) {
		tests := []struct {
			name            string
			status          anilist.MediaListStatus
			format          string
			progress        int
			configure       func(*config.Config)
			wantFirstCalls  []string
			wantSecondCalls []string
		}{
			{
				name:     "Sonarr DeleteWatched on CURRENT",
				status:   anilist.StatusCurrent,
				format:   "TV",
				progress: 1,
				configure: func(c *config.Config) {
					c.UnmonitorWatched = true
					c.DeleteWatched = true
				},
				wantFirstCalls:  []string{"PUT /api/v3/episode/monitor"},
				wantSecondCalls: []string{"DELETE /api/v3/episodefile/101"},
			},
			{
				name:     "Sonarr DeleteWatched on COMPLETED",
				status:   anilist.StatusCompleted,
				format:   "TV",
				progress: 2,
				configure: func(c *config.Config) {
					c.UnmonitorWatched = true
					c.DeleteWatched = true
				},
				wantFirstCalls:  []string{"PUT /api/v3/episode/monitor"},
				wantSecondCalls: []string{"DELETE /api/v3/episodefile/101", "DELETE /api/v3/episodefile/102"},
			},
			{
				name:     "Sonarr DeleteCompleted",
				status:   anilist.StatusCompleted,
				format:   "TV",
				progress: 2,
				configure: func(c *config.Config) {
					c.UnmonitorCompleted = true
					c.DeleteCompleted = true
				},
				wantFirstCalls:  []string{"PUT /api/v3/series"},
				wantSecondCalls: []string{"DELETE /api/v3/episodefile/101", "DELETE /api/v3/episodefile/102"},
			},
			{
				name:     "Sonarr DeleteDropped",
				status:   anilist.StatusDropped,
				format:   "TV",
				progress: 1,
				configure: func(c *config.Config) {
					c.UnmonitorDropped = true
					c.DeleteDropped = true
				},
				wantFirstCalls:  []string{"PUT /api/v3/series"},
				wantSecondCalls: []string{"DELETE /api/v3/episodefile/101", "DELETE /api/v3/episodefile/102"},
			},
			{
				name:     "Radarr DeleteCompleted",
				status:   anilist.StatusCompleted,
				format:   "MOVIE",
				progress: 1,
				configure: func(c *config.Config) {
					c.UnmonitorCompleted = true
					c.DeleteCompleted = true
				},
				wantFirstCalls:  []string{"PUT /api/v3/movie"},
				wantSecondCalls: []string{"DELETE /api/v3/moviefile/200"},
			},
			{
				name:     "Radarr DeleteDropped",
				status:   anilist.StatusDropped,
				format:   "MOVIE",
				progress: 1,
				configure: func(c *config.Config) {
					c.UnmonitorDropped = true
					c.DeleteDropped = true
				},
				wantFirstCalls:  []string{"PUT /api/v3/movie"},
				wantSecondCalls: []string{"DELETE /api/v3/moviefile/200"},
			},
		}

		for _, tc := range tests {
			t.Run(tc.name, func(t *testing.T) {
				o, lib := newCleanupTest(t)
				now := baseNow
				o.now = func() time.Time { return now }
				o.cfg.AniListUsername = "user"
				o.cfg.DeleteGraceMinutes = 60
				tc.configure(o.cfg)

				entry := anilist.MediaListEntry{
					Status:    tc.status,
					Progress:  tc.progress,
					UpdatedAt: baseNow.Add(-10 * time.Minute).Unix(),
					Media:     anilist.Media{ID: 100, Format: tc.format, Title: anilist.MediaTitle{Romaji: "Grace Title"}},
				}
				srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
					w.Header().Set("Content-Type", "application/json")
					_ = json.NewEncoder(w).Encode(map[string]any{"data": map[string]any{"MediaListCollection": map[string]any{
						"lists":        []any{map[string]any{"status": string(tc.status), "entries": []anilist.MediaListEntry{entry}}},
						"hasNextChunk": false,
					}}})
				}))
				defer srv.Close()
				o.al = anilist.NewClient(srv.URL)
				if err := o.db.Write(context.Background(), func(ctx context.Context, tx *sql.Tx) error {
					if tc.format == "MOVIE" {
						_, err := tx.ExecContext(ctx, `INSERT INTO mapping_overrides (anilist_id, media_type, tmdb_id) VALUES (100, 'MOVIE', 20)`)
						return err
					}
					_, err := tx.ExecContext(ctx, `INSERT INTO mapping_overrides (anilist_id, media_type, tvdb_id, seasons) VALUES (100, 'SERIES', 10, '1')`)
					return err
				}); err != nil {
					t.Fatal(err)
				}

				// First sync: 10m after updatedAt (within 60m grace window)
				report, err := o.Sync(context.Background(), TriggerScheduled)
				if err != nil || len(report.Errors) != 0 {
					t.Fatalf("first sync failed: report=%+v err=%v", report, err)
				}
				if !reflect.DeepEqual(lib.calls, tc.wantFirstCalls) {
					t.Fatalf("within grace window: calls = %v, want %v", lib.calls, tc.wantFirstCalls)
				}

				// Second sync: exactly 60m after updatedAt (grace elapsed)
				lib.calls = nil
				now = baseNow.Add(50 * time.Minute)
				report, err = o.Sync(context.Background(), TriggerScheduled)
				if err != nil || len(report.Errors) != 0 {
					t.Fatalf("second sync failed: report=%+v err=%v", report, err)
				}
				if !reflect.DeepEqual(lib.calls, tc.wantSecondCalls) {
					t.Fatalf("after grace elapsed: calls = %v, want %v", lib.calls, tc.wantSecondCalls)
				}
			})
		}
	})

	t.Run("zero grace minutes and missing updatedAt delete immediately", func(t *testing.T) {
		for _, tc := range []struct {
			name      string
			grace     int
			updatedAt int64
		}{
			{name: "grace disabled", grace: 0, updatedAt: baseNow.Add(-1 * time.Minute).Unix()},
			{name: "missing updatedAt", grace: 60, updatedAt: 0},
			{name: "negative updatedAt", grace: 60, updatedAt: -1},
		} {
			t.Run(tc.name, func(t *testing.T) {
				o, lib := newCleanupTest(t)
				o.now = func() time.Time { return baseNow }
				o.cfg.DeleteGraceMinutes = tc.grace
				o.cfg.DeleteWatched = true
				entry := cleanupEntry(anilist.StatusCurrent)
				entry.UpdatedAt = tc.updatedAt

				report := &SyncReport{}
				o.dispatchSonarr(context.Background(), entry, &resolver.Result{TargetID: 10, TVDBSeason: 1}, report)
				want := []string{"DELETE /api/v3/episodefile/101"}
				if !reflect.DeepEqual(lib.calls, want) || len(report.Errors) != 0 {
					t.Fatalf("calls = %v errors = %v, want %v", lib.calls, report.Errors, want)
				}
			})
		}
	})

	t.Run("future updatedAt clock skew defers safely", func(t *testing.T) {
		for _, tc := range []struct {
			name      string
			updatedAt int64
		}{
			{name: "near future", updatedAt: baseNow.Add(15 * time.Minute).Unix()},
			{name: "extreme future overflow guard", updatedAt: baseNow.UnixMilli()},
		} {
			t.Run(tc.name, func(t *testing.T) {
				o, lib := newCleanupTest(t)
				o.now = func() time.Time { return baseNow }
				o.cfg.DeleteGraceMinutes = 60
				o.cfg.DeleteCompleted = true
				entry := cleanupEntry(anilist.StatusCompleted)
				entry.UpdatedAt = tc.updatedAt

				report := &SyncReport{}
				o.dispatchRadarr(context.Background(), entry, &resolver.Result{TargetID: 20}, report)
				if len(lib.calls) != 0 || len(report.Errors) != 0 {
					t.Fatalf("future updatedAt was not deferred: calls=%v errors=%v", lib.calls, report.Errors)
				}
			})
		}
	})

	t.Run("dry run stages deletions within grace window and staged apply is not blocked", func(t *testing.T) {
		o, lib := newCleanupTest(t)
		o.now = func() time.Time { return baseNow }
		o.cfg.DryRunMode = true
		o.cfg.DeleteGraceMinutes = 60
		o.cfg.UnmonitorWatched, o.cfg.DeleteWatched = true, true
		o.cfg.UnmonitorCompleted, o.cfg.DeleteCompleted = true, true

		seriesEntry := cleanupEntry(anilist.StatusCurrent)
		seriesEntry.UpdatedAt = baseNow.Add(-5 * time.Minute).Unix()
		movieEntry := cleanupEntry(anilist.StatusCompleted)
		movieEntry.Media.ID = 200
		movieEntry.Media.Format = "MOVIE"
		movieEntry.UpdatedAt = baseNow.Add(-5 * time.Minute).Unix()

		o.dispatchSonarr(context.Background(), seriesEntry, &resolver.Result{TargetID: 10, TVDBSeason: 1}, &SyncReport{})
		o.dispatchRadarr(context.Background(), movieEntry, &resolver.Result{TargetID: 20}, &SyncReport{})

		actions, err := o.GetStagedActions(context.Background(), StagedStatusPending)
		if err != nil || len(actions) != 4 {
			t.Fatalf("expected 4 staged actions (unmonitor+delete for sonarr and radarr), got %d err=%v", len(actions), err)
		}
		for _, act := range actions {
			if err := o.ApplyStagedAction(context.Background(), act.ID); err != nil {
				t.Fatalf("ApplyStagedAction(%d %s) blocked or failed: %v", act.ID, act.ActionType, err)
			}
		}
		want := []string{
			"PUT /api/v3/episode/monitor",
			"DELETE /api/v3/episodefile/101",
			"PUT /api/v3/movie",
			"DELETE /api/v3/moviefile/200",
		}
		if !reflect.DeepEqual(lib.calls, want) {
			t.Fatalf("staged apply calls = %v, want %v", lib.calls, want)
		}
	})
}

func TestSync_CompletedCleanupUsesResolveForCleanupEvenWhenSelected(t *testing.T) {
	for _, tc := range []struct {
		name      string
		unmonitor bool
		del       bool
		wantCalls []string
	}{
		{name: "unmonitor completed", unmonitor: true, wantCalls: []string{"PUT /api/v3/series"}},
		{name: "delete completed", del: true, wantCalls: []string{"DELETE /api/v3/episodefile/101", "DELETE /api/v3/episodefile/102"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			o, lib := newCleanupTest(t)
			o.cfg.AniListUsername = "user"
			o.cfg.AniListTvStatus = "CURRENT,COMPLETED"
			o.cfg.AniListMovieStatus = "CURRENT,COMPLETED"
			o.cfg.UnmonitorCompleted = tc.unmonitor
			o.cfg.DeleteCompleted = tc.del
			o.cfg.DeleteGraceMinutes = 0

			entries := []anilist.MediaListEntry{
				{
					Status:   anilist.StatusCompleted,
					Progress: 2,
					Media:    anilist.Media{ID: 100, Format: "TV", Title: anilist.MediaTitle{Romaji: "Mapped Series"}},
				},
				{
					Status:   anilist.StatusCompleted,
					Progress: 12,
					Media:    anilist.Media{ID: 999, Format: "TV", Title: anilist.MediaTitle{Romaji: "Unmapped Completed Series"}},
				},
				{
					Status:   anilist.StatusCompleted,
					Progress: 1,
					Media:    anilist.Media{ID: 998, Format: "MOVIE", Title: anilist.MediaTitle{Romaji: "Unmapped Completed Movie"}},
				},
			}
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				_ = json.NewEncoder(w).Encode(map[string]any{"data": map[string]any{"MediaListCollection": map[string]any{
					"lists":        []any{map[string]any{"status": "COMPLETED", "entries": entries}},
					"hasNextChunk": false,
				}}})
			}))
			t.Cleanup(srv.Close)
			o.al = anilist.NewClient(srv.URL)
			if err := o.db.Write(context.Background(), func(ctx context.Context, tx *sql.Tx) error {
				_, err := tx.ExecContext(ctx, `INSERT INTO mapping_overrides (anilist_id, media_type, tvdb_id, seasons) VALUES (100, 'SERIES', 10, '1')`)
				return err
			}); err != nil {
				t.Fatal(err)
			}

			report, err := o.Sync(context.Background(), TriggerManualWeb)
			if err != nil || len(report.Errors) != 0 {
				t.Fatalf("sync failed: report=%+v err=%v", report, err)
			}
			if report.QueuedReview != 0 {
				t.Fatalf("QueuedReview = %d, want 0 (unmapped COMPLETED titles must use ResolveForCleanup)", report.QueuedReview)
			}
			var reviewCount int
			if err := o.db.Read(context.Background(), func(ctx context.Context, q storage.Querier) error {
				return q.QueryRowContext(ctx, "SELECT COUNT(*) FROM review_queue").Scan(&reviewCount)
			}); err != nil {
				t.Fatal(err)
			}
			if reviewCount != 0 {
				t.Fatalf("review_queue count = %d, want 0", reviewCount)
			}
			if !reflect.DeepEqual(lib.calls, tc.wantCalls) {
				t.Fatalf("calls = %v, want %v", lib.calls, tc.wantCalls)
			}
		})
	}
}
