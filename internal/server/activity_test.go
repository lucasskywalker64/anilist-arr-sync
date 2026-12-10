package server

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/lucasskywalker64/anilist-arr-sync/internal/config"
	"github.com/lucasskywalker64/anilist-arr-sync/internal/storage"
)

func TestActivityHistoryEndpoint_QueryValidationAndFiltering(t *testing.T) {
	t.Parallel()

	db := newTestStorage(t)
	cfg := config.NewDefault()
	cfg.AuthenticationRequired = "DisabledForLocalAddresses"
	cfg.APIKey = "test-key"
	srv := NewServer(cfg, "", db, nil, nil)
	handler := srv.Handler()

	// Seed activity rows directly through storage.
	al1 := 154587
	tvdb1 := 424536
	al2 := 21519
	tmdb2 := 372058
	if _, err := db.InsertActivity(context.Background(), storage.ActivityEntry{
		EventType:     storage.ActivityEventAdded,
		TriggerType:   storage.ActivityTriggerScheduled,
		AniListID:     &al1,
		TitleRomaji:   "Sousou no Frieren",
		TitleEnglish:  "Frieren: Beyond Journey's End",
		MediaType:     "SERIES",
		TargetService: storage.ActivityTargetSonarr,
		TVDBID:        &tvdb1,
		Reason:        "Added series to Sonarr (CURRENT)",
	}); err != nil {
		t.Fatalf("insert 1 failed: %v", err)
	}
	if _, err := db.InsertActivity(context.Background(), storage.ActivityEntry{
		EventType:     storage.ActivityEventDeleted,
		TriggerType:   storage.ActivityTriggerUser,
		AniListID:     &al2,
		TitleRomaji:   "Kimi no Na wa.",
		TitleEnglish:  "Your Name.",
		MediaType:     "MOVIE",
		TargetService: storage.ActivityTargetRadarr,
		TMDBID:        &tmdb2,
		Reason:        "Deleted movie file (COMPLETED)",
	}); err != nil {
		t.Fatalf("insert 2 failed: %v", err)
	}

	// Valid query with filters.
	req := httptest.NewRequest(http.MethodGet, "/api/v1/activity/history?page=1&pageSize=10&eventType=added&target=sonarr&search=frieren", nil)
	req.RemoteAddr = "127.0.0.1:1234"
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d: %s", rec.Code, rec.Body.String())
	}

	var page storage.ActivityPage
	if err := json.Unmarshal(rec.Body.Bytes(), &page); err != nil {
		t.Fatalf("decode page: %v", err)
	}
	if page.Page != 1 || page.PageSize != 10 || page.TotalRecords != 1 || len(page.Records) != 1 {
		t.Fatalf("unexpected page: %+v", page)
	}
	if page.Records[0].TitleRomaji != "Sousou no Frieren" {
		t.Errorf("unexpected record: %+v", page.Records[0])
	}

	// Invalid query params return 400.
	badQueries := []string{
		"/api/v1/activity/history?page=0",
		"/api/v1/activity/history?pageSize=-1",
		"/api/v1/activity/history?eventType=STAGED_ACTION_APPLIED",
		"/api/v1/activity/history?target=PLEX",
	}
	for _, u := range badQueries {
		req := httptest.NewRequest(http.MethodGet, u, nil)
		req.RemoteAddr = "127.0.0.1:1234"
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)
		if rec.Code != http.StatusBadRequest {
			t.Errorf("GET %s: expected 400, got %d (%s)", u, rec.Code, rec.Body.String())
		}
	}
}

func TestActivityHistory_ServerMutationsRecordedAtomically(t *testing.T) {
	t.Parallel()

	db := newTestStorage(t)
	cfg := config.NewDefault()
	cfg.AuthenticationRequired = "DisabledForLocalAddresses"
	cfg.APIKey = "test-key"
	srv := NewServer(cfg, "", db, nil, nil)
	handler := srv.Handler()

	// Seed 2 pending review items, 1 synced_media row for override, and 1 pending staged action.
	if err := db.Write(context.Background(), func(ctx context.Context, tx *sql.Tx) error {
		stmts := []string{
			`INSERT INTO review_queue (id, anilist_id, media_type, title_romaji, title_english, candidates_json, reason, status)
			 VALUES (1, 1001, 'SERIES', 'Resolve Me', 'Resolve English', '[]', 'UNMAPPED', 'PENDING');`,
			`INSERT INTO review_queue (id, anilist_id, media_type, title_romaji, title_english, candidates_json, reason, status)
			 VALUES (2, 1002, 'MOVIE', 'Ignore Me', 'Ignore English', '[]', 'UNMAPPED', 'PENDING');`,
			`INSERT INTO synced_media (anilist_id, media_type, title_romaji, title_english, anilist_status, target_service, monitored_status)
			 VALUES (1002, 'MOVIE', 'Ignore Me', 'Ignore English', 'CURRENT', 'RADARR', 'PENDING_REVIEW');`,
			`INSERT INTO synced_media (anilist_id, media_type, title_romaji, title_english, anilist_status, target_service, monitored_status)
			 VALUES (1003, 'SERIES', 'Override Anime', 'Override English', 'CURRENT', 'SONARR', 'MONITORED');`,
			`INSERT INTO staged_sync_actions (id, action_type, media_type, title, target_service, payload_json, status)
			 VALUES (10, 'ADD_MOVIE', 'MOVIE', 'Staged Movie', 'RADARR', '{"tmdbId":777,"title":"Staged Movie","anilistId":1004,"titleRomaji":"Staged Movie"}', 'PENDING');`,
		}
		for _, s := range stmts {
			if _, err := tx.ExecContext(ctx, s); err != nil {
				return err
			}
		}
		return nil
	}); err != nil {
		t.Fatalf("seed failed: %v", err)
	}

	doJSON := func(method, path string, body any) *httptest.ResponseRecorder {
		var reader *bytes.Reader
		if body != nil {
			b, _ := json.Marshal(body)
			reader = bytes.NewReader(b)
		} else {
			reader = bytes.NewReader(nil)
		}
		req := httptest.NewRequest(method, path, reader)
		req.RemoteAddr = "127.0.0.1:1234"
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("X-Api-Key", "test-key")
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)
		return rec
	}

	// 1. Resolve review -> REVIEW_RESOLVED only (no duplicate OVERRIDE_SAVED).
	if rec := doJSON(http.MethodPost, "/api/v1/review/1/resolve", map[string]any{
		"mediaType": "SERIES",
		"tvdbId":    54321,
		"seasons":   "1",
	}); rec.Code != http.StatusOK {
		t.Fatalf("resolve review failed: %d %s", rec.Code, rec.Body.String())
	}

	// 2. Ignore review -> IGNORED.
	if rec := doJSON(http.MethodPost, "/api/v1/review/2/ignore", map[string]any{
		"reason": "Not interested",
	}); rec.Code != http.StatusOK {
		t.Fatalf("ignore review failed: %d %s", rec.Code, rec.Body.String())
	}

	// 3. Unignore -> UNIGNORED.
	if rec := doJSON(http.MethodDelete, "/api/v1/ignored/1002", nil); rec.Code != http.StatusOK {
		t.Fatalf("delete ignored failed: %d %s", rec.Code, rec.Body.String())
	}

	// 4. Create override -> OVERRIDE_SAVED (updated: false).
	if rec := doJSON(http.MethodPost, "/api/v1/overrides", map[string]any{
		"anilistId": 1003,
		"mediaType": "SERIES",
		"tvdbId":    88888,
		"seasons":   "2",
	}); rec.Code != http.StatusCreated {
		t.Fatalf("create override failed: %d %s", rec.Code, rec.Body.String())
	}

	// 5. Update override -> OVERRIDE_SAVED (updated: true).
	if rec := doJSON(http.MethodPost, "/api/v1/overrides", map[string]any{
		"anilistId": 1003,
		"mediaType": "SERIES",
		"tvdbId":    88888,
		"seasons":   "3",
	}); rec.Code != http.StatusCreated {
		t.Fatalf("update override failed: %d %s", rec.Code, rec.Body.String())
	}

	// 6. Delete override -> OVERRIDE_DELETED.
	if rec := doJSON(http.MethodDelete, "/api/v1/overrides/1003", nil); rec.Code != http.StatusOK {
		t.Fatalf("delete override failed: %d %s", rec.Code, rec.Body.String())
	}

	// 7. Reject staged action (fallback s.orch == nil path) -> STAGED_REJECTED.
	if rec := doJSON(http.MethodPost, "/api/v1/staged/reject", map[string]any{
		"ids": []int{10},
	}); rec.Code != http.StatusOK {
		t.Fatalf("reject staged failed: %d %s", rec.Code, rec.Body.String())
	}

	rec := doJSON(http.MethodGet, "/api/v1/activity/history?page=1&pageSize=50", nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("get activity history failed: %d %s", rec.Code, rec.Body.String())
	}
	var page storage.ActivityPage
	if err := json.Unmarshal(rec.Body.Bytes(), &page); err != nil {
		t.Fatalf("decode page: %v", err)
	}

	// Newest first order of the 7 recorded actions:
	want := []string{
		storage.ActivityEventStagedRejected,
		storage.ActivityEventOverrideDeleted,
		storage.ActivityEventOverrideSaved,
		storage.ActivityEventOverrideSaved,
		storage.ActivityEventUnignored,
		storage.ActivityEventIgnored,
		storage.ActivityEventReviewResolved,
	}
	if page.TotalRecords != len(want) || len(page.Records) != len(want) {
		t.Fatalf("expected %d records, got total=%d len=%d: %+v", len(want), page.TotalRecords, len(page.Records), page.Records)
	}
	for i, w := range want {
		if page.Records[i].EventType != w {
			t.Errorf("record[%d]: got eventType=%q, want %q", i, page.Records[i].EventType, w)
		}
		if page.Records[i].TriggerType != storage.ActivityTriggerUser {
			t.Errorf("record[%d]: got trigger=%q, want USER", i, page.Records[i].TriggerType)
		}
	}

	// Verify updated flag on the two OVERRIDE_SAVED rows (index 2 is update, index 3 is create).
	if updated, _ := page.Records[2].Details["updated"].(bool); !updated {
		t.Errorf("expected second OVERRIDE_SAVED to have details.updated=true, got %+v", page.Records[2].Details)
	}
	if updated, _ := page.Records[3].Details["updated"].(bool); updated {
		t.Errorf("expected first OVERRIDE_SAVED to have details.updated=false, got %+v", page.Records[3].Details)
	}
}
