package orchestrator_test

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/lucasskywalker64/anilist-arr-sync/internal/anilist"
	"github.com/lucasskywalker64/anilist-arr-sync/internal/apperror"
	"github.com/lucasskywalker64/anilist-arr-sync/internal/config"
	"github.com/lucasskywalker64/anilist-arr-sync/internal/notification"
	"github.com/lucasskywalker64/anilist-arr-sync/internal/orchestrator"
	"github.com/lucasskywalker64/anilist-arr-sync/internal/servarr"
	"github.com/lucasskywalker64/anilist-arr-sync/internal/storage"
)

type captureNotifier struct {
	mu     sync.Mutex
	events []notification.SyncEvent
}

func (c *captureNotifier) Dispatch(ev notification.SyncEvent) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.events = append(c.events, ev)
}

func (c *captureNotifier) syncErrors() []notification.SyncEvent {
	c.mu.Lock()
	defer c.mu.Unlock()
	var out []notification.SyncEvent
	for _, ev := range c.events {
		if ev.Type == notification.EventSyncError {
			out = append(out, ev)
		}
	}
	return out
}

func TestSync_SanitizesSonarr503StackTraceWhileLoggingVerbose(t *testing.T) {
	var logBuf bytes.Buffer
	prev := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&logBuf, &slog.HandlerOptions{Level: slog.LevelDebug})))
	t.Cleanup(func() { slog.SetDefault(prev) })

	db := setupTestDB(t)
	err := db.Write(context.Background(), func(ctx context.Context, tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `
			INSERT INTO fribb_entries (anilist_id, tvdb_id, media_type, tvdb_season)
			VALUES (16498, 267440, 'TV', 1)
		`)
		return err
	})
	if err != nil {
		t.Fatalf("seed fribb_mappings: %v", err)
	}

	entries := []anilist.MediaListEntry{
		{
			Status: anilist.StatusCurrent,
			Media: anilist.Media{
				ID:     16498,
				Format: "TV",
				Status: "FINISHED",
				Title:  anilist.MediaTitle{Romaji: "Shingeki no Kyojin", English: "Attack on Titan"},
			},
		},
	}
	alSrv := setupMockAniList(t, entries)

	dotNet503 := `{"message":"SQLite Error 5: 'database is locked'","description":"System.Data.SQLite.SQLiteException: database is locked\n   at NzbDrone.Core.Tv.AddSeriesService.AddSeries()"}`
	sonarrSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/api/v3/tag":
			_ = json.NewEncoder(w).Encode([]servarr.Tag{{ID: 1, Label: "anilist-sync"}})
		case r.Method == http.MethodGet && r.URL.Path == "/api/v3/series":
			_ = json.NewEncoder(w).Encode([]servarr.Series{})
		case r.Method == http.MethodGet && r.URL.Path == "/api/v3/series/lookup":
			_ = json.NewEncoder(w).Encode([]servarr.Series{{
				TVDBID: 267440,
				Title:  "Attack on Titan",
				Seasons: []servarr.Season{
					{SeasonNumber: 1, Monitored: false},
				},
			}})
		case r.Method == http.MethodPost && r.URL.Path == "/api/v3/series":
			w.WriteHeader(http.StatusServiceUnavailable)
			_, _ = w.Write([]byte(dotNet503))
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(sonarrSrv.Close)

	alClient := anilist.NewClient(alSrv.URL)
	sonarrClient, err := servarr.NewSonarrClient(sonarrSrv.URL, "test-key")
	if err != nil {
		t.Fatalf("NewSonarrClient: %v", err)
	}
	cfg := config.NewDefault()
	cfg.AniListUsername = "tester"
	cfg.SonarrURL = sonarrSrv.URL
	cfg.SonarrAPIKey = "test-key"
	cfg.SonarrQualityProfileID = 1
	cfg.SonarrRootFolderPath = "/tv"
	cfg.SonarrSeriesType = "anime"
	cfg.TagName = "anilist-sync"

	notifier := &captureNotifier{}
	orch := orchestrator.New(db, cfg, alClient, sonarrClient, nil)
	orch.SetNotifier(notifier)

	report, err := orch.Sync(context.Background(), orchestrator.TriggerManualWeb)
	if err != nil {
		t.Fatalf("Sync returned unexpected error: %v", err)
	}
	if len(report.Errors) != 1 {
		t.Fatalf("expected 1 report error, got %d: %v", len(report.Errors), report.Errors)
	}
	gotErr := report.Errors[0]
	if strings.Contains(gotErr, "NzbDrone") || strings.Contains(gotErr, "SQLite") || strings.Contains(gotErr, "description") {
		t.Fatalf("report.Errors leaked raw stack trace or SQLite error: %q", gotErr)
	}
	if !strings.Contains(gotErr, "Shingeki no Kyojin") || !strings.Contains(gotErr, "Sonarr is temporarily unavailable (HTTP 503)") {
		t.Fatalf("expected title-aware sanitized error, got: %q", gotErr)
	}

	// Verify persisted sync_history.errors_json matches sanitized output.
	var errorsJSON string
	err = db.Read(context.Background(), func(ctx context.Context, q storage.Querier) error {
		return q.QueryRowContext(ctx, `SELECT errors_json FROM sync_history ORDER BY id DESC LIMIT 1`).Scan(&errorsJSON)
	})
	if err != nil {
		t.Fatalf("query sync_history: %v", err)
	}
	if strings.Contains(errorsJSON, "NzbDrone") || strings.Contains(errorsJSON, "SQLite") {
		t.Fatalf("sync_history.errors_json leaked raw details: %s", errorsJSON)
	}

	// Verify EventSyncError notification also contains sanitized message.
	syncErrEvents := notifier.syncErrors()
	if len(syncErrEvents) != 1 {
		t.Fatalf("expected 1 EventSyncError notification, got %d", len(syncErrEvents))
	}
	if strings.Contains(syncErrEvents[0].Error, "NzbDrone") || !strings.Contains(syncErrEvents[0].Error, "Sonarr is temporarily unavailable (HTTP 503)") {
		t.Fatalf("EventSyncError payload = %q", syncErrEvents[0].Error)
	}

	// Verify server logs retained the full raw stack trace and structured IDs.
	logs := logBuf.String()
	if !strings.Contains(logs, "NzbDrone.Core.Tv.AddSeriesService.AddSeries") {
		t.Fatalf("expected verbose logs to preserve .NET stack trace, got:\n%s", logs)
	}
	if !strings.Contains(logs, "anilistId=16498") || !strings.Contains(logs, "tvdbId=267440") {
		t.Fatalf("expected verbose logs to include structured IDs, got:\n%s", logs)
	}
}

func TestSync_CapsSyncErrorNotificationPayload(t *testing.T) {
	db := setupTestDB(t)
	var entries []anilist.MediaListEntry
	err := db.Write(context.Background(), func(ctx context.Context, tx *sql.Tx) error {
		for i := 1; i <= 7; i++ {
			id := 1000 + i
			tvdb := 2000 + i
			if _, err := tx.ExecContext(ctx, `
				INSERT INTO fribb_entries (anilist_id, tvdb_id, media_type, tvdb_season)
				VALUES (?, ?, 'TV', 1)
			`, id, tvdb); err != nil {
				return err
			}
			entries = append(entries, anilist.MediaListEntry{
				Status: anilist.StatusCurrent,
				Media: anilist.Media{
					ID:     id,
					Format: "TV",
					Status: "FINISHED",
					Title:  anilist.MediaTitle{English: fmt.Sprintf("Anime %d", i)},
				},
			})
		}
		return nil
	})
	if err != nil {
		t.Fatalf("seed: %v", err)
	}

	alSrv := setupMockAniList(t, entries)

	// Return matching tvdbID dynamically so all 7 hit AddSeries 503.
	sonarrSrv2 := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/api/v3/tag":
			_ = json.NewEncoder(w).Encode([]servarr.Tag{{ID: 1, Label: "anilist-sync"}})
		case r.Method == http.MethodGet && r.URL.Path == "/api/v3/series":
			_ = json.NewEncoder(w).Encode([]servarr.Series{})
		case r.Method == http.MethodGet && r.URL.Path == "/api/v3/series/lookup":
			var tvdb int
			_, _ = fmt.Sscanf(r.URL.Query().Get("term"), "tvdb:%d", &tvdb)
			_ = json.NewEncoder(w).Encode([]servarr.Series{{
				TVDBID:  tvdb,
				Title:   fmt.Sprintf("Series %d", tvdb),
				Seasons: []servarr.Season{{SeasonNumber: 1}},
			}})
		case r.Method == http.MethodPost && r.URL.Path == "/api/v3/series":
			w.WriteHeader(http.StatusServiceUnavailable)
			_, _ = w.Write([]byte(`{"message":"down","description":"stack"}`))
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(sonarrSrv2.Close)

	alClient := anilist.NewClient(alSrv.URL)
	sonarrClient, err := servarr.NewSonarrClient(sonarrSrv2.URL, "test-key")
	if err != nil {
		t.Fatalf("NewSonarrClient: %v", err)
	}
	cfg := config.NewDefault()
	cfg.AniListUsername = "tester"
	cfg.SonarrURL = sonarrSrv2.URL
	cfg.SonarrAPIKey = "test-key"
	cfg.SonarrQualityProfileID = 1
	cfg.SonarrRootFolderPath = "/tv"
	cfg.SonarrSeriesType = "anime"
	cfg.TagName = "anilist-sync"

	notifier := &captureNotifier{}
	orch := orchestrator.New(db, cfg, alClient, sonarrClient, nil)
	orch.SetNotifier(notifier)

	report, err := orch.Sync(context.Background(), orchestrator.TriggerManualWeb)
	if err != nil {
		t.Fatalf("Sync: %v", err)
	}
	if len(report.Errors) != 7 {
		t.Fatalf("expected 7 report errors, got %d: %v", len(report.Errors), report.Errors)
	}
	syncErrEvents := notifier.syncErrors()
	if len(syncErrEvents) != 1 {
		t.Fatalf("expected 1 EventSyncError, got %d", len(syncErrEvents))
	}
	if !strings.Contains(syncErrEvents[0].Error, "...and 2 more (check logs)") {
		t.Fatalf("expected EventSyncError capped with '...and 2 more (check logs)', got: %q", syncErrEvents[0].Error)
	}
}

func TestPrepareReview_ErrorClassification(t *testing.T) {
	db := setupTestDB(t)
	cfg := &config.Config{}

	t.Run("unconfigured sonarr returns explicit public error", func(t *testing.T) {
		orch := orchestrator.New(db, cfg, nil, nil, nil)
		_, err := orch.PrepareReview(context.Background(), 1, 123)
		if err == nil {
			t.Fatal("expected error")
		}
		if !apperror.IsExplicit(err) {
			t.Fatalf("expected explicit apperror, got %T (%v)", err, err)
		}
		if got := apperror.Message(err, "fallback"); got != "sonarr is not configured" {
			t.Fatalf("PublicMessage = %q", got)
		}
	})

	t.Run("AddSeries 503 wraps pending verification while preserving raw stack trace", func(t *testing.T) {
		err := db.Write(context.Background(), func(ctx context.Context, tx *sql.Tx) error {
			_, err := tx.ExecContext(ctx, `
				INSERT INTO review_queue (id, anilist_id, title_romaji, media_type, reason, candidates_json, status)
				VALUES (42, 999, 'Test Anime', 'SERIES', 'UNMAPPED', '[]', 'PENDING')
			`)
			return err
		})
		if err != nil {
			t.Fatalf("seed review_queue: %v", err)
		}

		sonarrSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			switch {
			case r.Method == http.MethodGet && r.URL.Path == "/api/v3/series":
				_ = json.NewEncoder(w).Encode([]servarr.Series{})
			case r.Method == http.MethodGet && r.URL.Path == "/api/v3/series/lookup":
				_ = json.NewEncoder(w).Encode([]servarr.Series{{TVDBID: 555, Title: "Test Anime"}})
			case r.Method == http.MethodGet && r.URL.Path == "/api/v3/tag":
				_ = json.NewEncoder(w).Encode([]servarr.Tag{})
			case r.Method == http.MethodPost && r.URL.Path == "/api/v3/tag":
				_ = json.NewEncoder(w).Encode(servarr.Tag{ID: 7, Label: "tag"})
			case r.Method == http.MethodPost && r.URL.Path == "/api/v3/series":
				w.WriteHeader(http.StatusServiceUnavailable)
				_, _ = w.Write([]byte(`{"message":"db locked","description":"System.Data.SQLite stack"}`))
			default:
				http.NotFound(w, r)
			}
		}))
		t.Cleanup(sonarrSrv.Close)

		sonarrClient, err := servarr.NewSonarrClient(sonarrSrv.URL, "k")
		if err != nil {
			t.Fatalf("NewSonarrClient: %v", err)
		}
		orch := orchestrator.New(db, &config.Config{
			SonarrQualityProfileID: 1,
			SonarrRootFolderPath:   "/tv",
			SonarrSeriesType:       "anime",
		}, nil, sonarrClient, nil)

		_, err = orch.PrepareReview(context.Background(), 42, 555)
		if err == nil {
			t.Fatal("expected error")
		}
		pub := apperror.Message(err, "fallback")
		if pub != "Add outcome is pending verification; cancel or retry this preparation" {
			t.Fatalf("PublicMessage = %q", pub)
		}
		if !strings.Contains(err.Error(), "System.Data.SQLite") {
			t.Fatalf("expected raw Error() to preserve upstream stack trace for logs, got: %v", err)
		}
	})
}
