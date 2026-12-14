package server

import (
	"bytes"
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"aead.dev/minisign"
	"github.com/lucasskywalker64/anilist-arr-sync/internal/anilist"
	"github.com/lucasskywalker64/anilist-arr-sync/internal/apperror"
	"github.com/lucasskywalker64/anilist-arr-sync/internal/config"
	"github.com/lucasskywalker64/anilist-arr-sync/internal/fribb"
	"github.com/lucasskywalker64/anilist-arr-sync/internal/orchestrator"
	"github.com/lucasskywalker64/anilist-arr-sync/internal/servarr"
	"github.com/lucasskywalker64/anilist-arr-sync/internal/storage"
	"github.com/lucasskywalker64/anilist-arr-sync/internal/updater"
)

func captureLogs(t *testing.T) *bytes.Buffer {
	t.Helper()
	var buf bytes.Buffer
	prev := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&buf, &slog.HandlerOptions{Level: slog.LevelDebug})))
	t.Cleanup(func() { slog.SetDefault(prev) })
	return &buf
}

func decodeErrField(t *testing.T, body []byte) string {
	t.Helper()
	var payload struct {
		Error string `json:"error"`
	}
	if err := json.Unmarshal(body, &payload); err != nil {
		t.Fatalf("decode error JSON %q: %v", string(body), err)
	}
	return payload.Error
}

func TestHandleStartSync_SanitizesFribbAndSQLiteErrors(t *testing.T) {
	logBuf := captureLogs(t)
	dbPath := filepath.Join(t.TempDir(), "sync.db")
	db, err := storage.Open(dbPath)
	if err != nil {
		t.Fatalf("storage.Open: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })

	cfg := config.NewDefault()
	cfg.APIKey = "test-key"
	orch := orchestrator.New(db, cfg, nil, nil, nil)
	srv := NewServer(cfg, "", db, orch, nil)

	t.Run("Fribb HTTP 502 returns 503 with clean message and logs raw error", func(t *testing.T) {
		logBuf.Reset()
		srv.prepareSync = func(_ context.Context) error {
			return fmt.Errorf("fribb refresh: %w", &fribb.HTTPStatusError{StatusCode: http.StatusBadGateway})
		}
		res := onboardingRequest(srv, http.MethodPost, "/api/v1/sync/start", "", cfg.APIKey)
		if res.Code != http.StatusServiceUnavailable {
			t.Fatalf("status = %d, want 503; body=%s", res.Code, res.Body.String())
		}
		got := decodeErrField(t, res.Body.Bytes())
		if got != "could not prepare mappings for the sync: Anime mapping source is temporarily unavailable (HTTP 502)" {
			t.Fatalf("error = %q", got)
		}
		if !strings.Contains(logBuf.String(), "fribb: unexpected HTTP response status 502") {
			t.Fatalf("expected raw fribb error in logs, got:\n%s", logBuf.String())
		}
	})

	t.Run("unexpected SQLite error returns 500 with fallback and logs raw SQL error", func(t *testing.T) {
		logBuf.Reset()
		srv.prepareSync = func(_ context.Context) error {
			return errors.New("fribb: failed to query metadata: SQL logic error: database is locked (5)")
		}
		res := onboardingRequest(srv, http.MethodPost, "/api/v1/sync/start", "", cfg.APIKey)
		if res.Code != http.StatusInternalServerError {
			t.Fatalf("status = %d, want 500; body=%s", res.Code, res.Body.String())
		}
		got := decodeErrField(t, res.Body.Bytes())
		if strings.Contains(strings.ToLower(got), "sqlite") || strings.Contains(strings.ToLower(got), "sql logic") {
			t.Fatalf("error leaked raw SQLite detail: %q", got)
		}
		if !strings.Contains(got, "Check logs for details.") {
			t.Fatalf("expected fallback pointing to logs, got %q", got)
		}
		if !strings.Contains(logBuf.String(), "database is locked") {
			t.Fatalf("expected raw SQLite error in logs, got:\n%s", logBuf.String())
		}
	})
}

func TestReviewHandlers_SanitizeServarr503AndSQLiteErrors(t *testing.T) {
	logBuf := captureLogs(t)
	db, err := storage.Open(filepath.Join(t.TempDir(), "sync.db"))
	if err != nil {
		t.Fatalf("storage.Open: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })

	err = db.Write(context.Background(), func(ctx context.Context, tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `
			INSERT INTO review_queue (id, anilist_id, title_romaji, media_type, reason, candidates_json, status)
			VALUES (10, 1234, 'Review Show', 'SERIES', 'UNMAPPED', '[]', 'PENDING')
		`)
		return err
	})
	if err != nil {
		t.Fatalf("seed review_queue: %v", err)
	}

	dotNet503 := `{"message":"SQLite Error 5: database is locked","description":"System.Data.SQLite.SQLiteException\n   at NzbDrone.Core.Tv.SeriesService()"}`
	sonarrSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusServiceUnavailable)
		_, _ = w.Write([]byte(dotNet503))
	}))
	t.Cleanup(sonarrSrv.Close)

	radarrSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusServiceUnavailable)
		_, _ = w.Write([]byte(dotNet503))
	}))
	t.Cleanup(radarrSrv.Close)

	cfg := config.NewDefault()
	cfg.APIKey = "test-key"
	cfg.SonarrURL = sonarrSrv.URL
	cfg.SonarrAPIKey = "sonarr-key"
	cfg.RadarrURL = radarrSrv.URL
	cfg.RadarrAPIKey = "radarr-key"

	sonarrClient, err := servarr.NewSonarrClient(sonarrSrv.URL, "sonarr-key")
	if err != nil {
		t.Fatalf("NewSonarrClient: %v", err)
	}
	orch := orchestrator.New(db, cfg, nil, sonarrClient, nil)
	srv := NewServer(cfg, "", db, orch, nil)

	t.Run("prepare review sanitizes Sonarr 503 stack trace and returns 503", func(t *testing.T) {
		logBuf.Reset()
		res := onboardingRequest(srv, http.MethodPost, "/api/v1/review/10/prepare", `{"targetId":777}`, cfg.APIKey)
		if res.Code != http.StatusServiceUnavailable {
			t.Fatalf("status = %d, want 503; body=%s", res.Code, res.Body.String())
		}
		got := decodeErrField(t, res.Body.Bytes())
		if strings.Contains(got, "NzbDrone") || strings.Contains(got, "SQLite") {
			t.Fatalf("prepare review leaked raw stack trace: %q", got)
		}
		if got != "Sonarr is temporarily unavailable (HTTP 503)" {
			t.Fatalf("error = %q", got)
		}
		if !strings.Contains(logBuf.String(), "NzbDrone.Core.Tv.SeriesService") {
			t.Fatalf("expected raw stack trace in logs, got:\n%s", logBuf.String())
		}
	})

	t.Run("movie lookup sanitizes Radarr 503 stack trace and returns 503", func(t *testing.T) {
		logBuf.Reset()
		res := onboardingRequest(srv, http.MethodGet, "/api/v1/radarr/lookup/555", "", cfg.APIKey)
		if res.Code != http.StatusServiceUnavailable {
			t.Fatalf("status = %d, want 503; body=%s", res.Code, res.Body.String())
		}
		got := decodeErrField(t, res.Body.Bytes())
		if strings.Contains(got, "NzbDrone") || strings.Contains(got, "SQLite") {
			t.Fatalf("movie lookup leaked raw stack trace: %q", got)
		}
		if got != "Movie lookup failed: Radarr is temporarily unavailable (HTTP 503)" {
			t.Fatalf("error = %q", got)
		}
		if !strings.Contains(logBuf.String(), "NzbDrone.Core.Tv.SeriesService") {
			t.Fatalf("expected raw stack trace in logs, got:\n%s", logBuf.String())
		}
	})
}

func TestNotificationTestEndpoints_SanitizeWebhookBodyAndRedactLogs(t *testing.T) {
	logBuf := captureLogs(t)
	db, err := storage.Open(filepath.Join(t.TempDir(), "sync.db"))
	if err != nil {
		t.Fatalf("storage.Open: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })

	secret := "top-secret-webhook-token-42"
	hookSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusUnauthorized)
		_, _ = w.Write([]byte(`{"code":50027,"message":"Invalid Webhook Token"}`))
	}))
	t.Cleanup(hookSrv.Close)

	cfg := config.NewDefault()
	cfg.APIKey = "test-key"
	srv := NewServer(cfg, "", db, nil, nil)

	payload := fmt.Sprintf(`{"name":"Test","provider":"WEBHOOK","url":"%s/hooks/%s"}`, hookSrv.URL, secret)
	res := onboardingRequest(srv, http.MethodPost, "/api/v1/notifications/test", payload, cfg.APIKey)
	if res.Code != http.StatusBadGateway {
		t.Fatalf("status = %d, want 502; body=%s", res.Code, res.Body.String())
	}
	got := decodeErrField(t, res.Body.Bytes())
	if strings.Contains(got, "Invalid Webhook Token") || strings.Contains(got, secret) {
		t.Fatalf("notification test leaked body or secret: %q", got)
	}
	if got != "Webhook authentication failed (HTTP 401)" {
		t.Fatalf("error = %q", got)
	}
	logs := logBuf.String()
	if strings.Contains(logs, secret) {
		t.Fatalf("logs leaked webhook secret token:\n%s", logs)
	}
	if !strings.Contains(logs, "Invalid Webhook Token") {
		t.Fatalf("logs should keep upstream webhook body for debugging:\n%s", logs)
	}
}

func TestHandleTestAniList_SanitizesRaw500Body(t *testing.T) {
	logBuf := captureLogs(t)
	alSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
		_, _ = w.Write([]byte(`{"errors":[{"message":"Internal SQL exception detail"}]}`))
	}))
	t.Cleanup(alSrv.Close)

	cfg := config.NewDefault()
	cfg.APIKey = "test-key"
	srv := NewServer(cfg, "", nil, nil, nil)
	srv.SetAniListClient(anilist.NewClient(alSrv.URL))

	res := onboardingRequest(srv, http.MethodPost, "/api/v1/anilist/test", `{"username":"tester"}`, cfg.APIKey)
	if res.Code != http.StatusServiceUnavailable {
		t.Fatalf("status = %d, want 503; body=%s", res.Code, res.Body.String())
	}
	got := decodeErrField(t, res.Body.Bytes())
	if strings.Contains(got, "Internal SQL exception") {
		t.Fatalf("anilist test leaked raw upstream message: %q", got)
	}
	if got != "AniList is temporarily unavailable (HTTP 500)" {
		t.Fatalf("error = %q", got)
	}
	if !strings.Contains(logBuf.String(), "Internal SQL exception") {
		t.Fatalf("expected raw AniList error in logs, got:\n%s", logBuf.String())
	}
}

func TestHandleUpdateConfig_SanitizesBackupFolderOSError(t *testing.T) {
	logBuf := captureLogs(t)
	cfg := config.NewDefault()
	cfg.APIKey = "test-key"
	srv := NewServer(cfg, "", nil, nil, nil)
	srv.prepareBackupSettings = func(_, _ config.Config) (func(), error) {
		return nil, &os.PathError{Op: "mkdir", Path: "/secret/host/backup/dir", Err: os.ErrPermission}
	}

	res := onboardingRequest(srv, http.MethodPut, "/api/v1/config", `{"backupFolder":"/secret/host/backup/dir"}`, cfg.APIKey)
	if res.Code != http.StatusBadRequest {
		t.Fatalf("status = %d, want 400; body=%s", res.Code, res.Body.String())
	}
	got := decodeErrField(t, res.Body.Bytes())
	if strings.Contains(got, "/secret/host/backup/dir") || strings.Contains(got, "mkdir") {
		t.Fatalf("backup folder error leaked host path or syscall: %q", got)
	}
	if got != "invalid backup folder: permission denied" {
		t.Fatalf("error = %q", got)
	}
	if !strings.Contains(logBuf.String(), "/secret/host/backup/dir") {
		t.Fatalf("expected raw OS error logged server-side, got:\n%s", logBuf.String())
	}
}

func TestHandleApplyUpdate_SplitsStatusAndSanitizesRawFailure(t *testing.T) {
	logBuf := captureLogs(t)
	db, err := storage.Open(filepath.Join(t.TempDir(), "sync.db"))
	if err != nil {
		t.Fatalf("storage.Open: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })

	cfg := config.NewDefault()
	cfg.APIKey = "test-key"
	cfg.UpdateBranch = "main"

	engine := &updater.Engine{
		Current:   updater.Identity{Version: "v1.0.0", Commit: strings.Repeat("a", 40), Channel: "main"},
		APIBase:   "http://127.0.0.1:1",
		Client:    http.DefaultClient,
		PublicKey: "invalid-key",
		Staging:   t.TempDir(),
		DB:        db,
		Platform:  "linux",
		Arch:      "amd64",
		Config:    func() config.Config { return *cfg },
		Container: func(string) bool { return false },
	}
	srv := NewServer(cfg, "", db, nil, nil)
	srv.SetUpdater(engine)

	// Invalid Minisign key is an explicit preflight error -> 409 with clean message.
	res := onboardingRequest(srv, http.MethodPost, "/api/v1/update/apply", "", cfg.APIKey)
	if res.Code != http.StatusConflict {
		t.Fatalf("status = %d, want 409; body=%s", res.Code, res.Body.String())
	}
	if got := decodeErrField(t, res.Body.Bytes()); !strings.Contains(got, "trusted Minisign public key") {
		t.Fatalf("error = %q", got)
	}

	// Valid Minisign key + HTTP 503 from GitHub -> 503 with clean message.
	pub, _, err := minisign.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatalf("GenerateKey: %v", err)
	}
	pubBytes, err := pub.MarshalText()
	if err != nil {
		t.Fatalf("MarshalText: %v", err)
	}
	gh503 := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusServiceUnavailable)
		_, _ = w.Write([]byte(`<html>503 internal github proxy trace</html>`))
	}))
	t.Cleanup(gh503.Close)

	engine.PublicKey = string(pubBytes)
	engine.APIBase = gh503.URL
	engine.Client = gh503.Client()
	logBuf.Reset()
	res = onboardingRequest(srv, http.MethodPost, "/api/v1/update/apply", "", cfg.APIKey)
	if res.Code != http.StatusServiceUnavailable {
		t.Fatalf("status = %d, want 503; body=%s", res.Code, res.Body.String())
	}
	if got := decodeErrField(t, res.Body.Bytes()); got != "GitHub is temporarily unavailable (HTTP 503)" {
		t.Fatalf("error = %q", got)
	}
	if !strings.Contains(logBuf.String(), "release download: HTTP 503") {
		t.Fatalf("expected raw download error logged, got:\n%s", logBuf.String())
	}
}

func TestHandleFilesystem_SanitizesPermissionError(t *testing.T) {
	if runtime.GOOS == "windows" || os.Geteuid() == 0 {
		t.Skip("chmod 0000 permission test requires non-root unix")
	}
	logBuf := captureLogs(t)
	unreadable := filepath.Join(t.TempDir(), "secret-no-read")
	if err := os.Mkdir(unreadable, 0o700); err != nil {
		t.Fatalf("Mkdir: %v", err)
	}
	if err := os.Chmod(unreadable, 0o000); err != nil {
		t.Fatalf("Chmod: %v", err)
	}
	t.Cleanup(func() { _ = os.Chmod(unreadable, 0o700) })

	cfg := config.NewDefault()
	cfg.APIKey = "test-key"
	srv := NewServer(cfg, "", nil, nil, nil)

	res := onboardingRequest(srv, http.MethodGet, "/api/v1/filesystem?path="+unreadable, "", cfg.APIKey)
	if res.Code != http.StatusForbidden {
		t.Fatalf("status = %d, want 403; body=%s", res.Code, res.Body.String())
	}
	got := decodeErrField(t, res.Body.Bytes())
	if strings.Contains(got, unreadable) || strings.Contains(got, "open ") {
		t.Fatalf("filesystem error leaked host path or syscall: %q", got)
	}
	if got != "permission denied for directory" {
		t.Fatalf("error = %q, want %q", got, "permission denied for directory")
	}
	if !strings.Contains(logBuf.String(), "secret-no-read") {
		t.Fatalf("expected raw OS error logged server-side, got:\n%s", logBuf.String())
	}
}

func TestHandleApplyStaged_AppendsSanitizedCauseAndPreservesFields(t *testing.T) {
	logBuf := captureLogs(t)
	db, err := storage.Open(filepath.Join(t.TempDir(), "sync.db"))
	if err != nil {
		t.Fatalf("storage.Open: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })

	dotNet503 := `{"message":"SQLite Error 5","description":"System.Data.SQLite.SQLiteException\n   at NzbDrone.Core.Tv.AddSeries()"}`
	sonarrSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusServiceUnavailable)
		_, _ = w.Write([]byte(dotNet503))
	}))
	t.Cleanup(sonarrSrv.Close)

	payload := `{"tvdbId":12345,"title":"Staged Anime","qualityProfileId":1,"rootFolderPath":"/tv","seriesType":"anime","monitored":true,"seasonFolder":true,"seasons":[{"seasonNumber":1,"monitored":true}],"targetSeason":1,"anilistId":999}`
	var stagedID int64
	err = db.Write(context.Background(), func(ctx context.Context, tx *sql.Tx) error {
		res, execErr := tx.ExecContext(ctx, `
			INSERT INTO staged_sync_actions (action_type, media_type, title, target_service, payload_json, status)
			VALUES ('ADD_SERIES', 'SERIES', 'Staged Anime', 'SONARR', ?, 'PENDING')
		`, payload)
		if execErr != nil {
			return execErr
		}
		stagedID, execErr = res.LastInsertId()
		return execErr
	})
	if err != nil {
		t.Fatalf("seed staged_sync_actions: %v", err)
	}

	cfg := config.NewDefault()
	cfg.APIKey = "test-key"
	cfg.SonarrURL = sonarrSrv.URL
	cfg.SonarrAPIKey = "k"
	sonarrClient, err := servarr.NewSonarrClient(sonarrSrv.URL, "k")
	if err != nil {
		t.Fatalf("NewSonarrClient: %v", err)
	}
	orch := orchestrator.New(db, cfg, nil, sonarrClient, nil)
	srv := NewServer(cfg, "", db, orch, nil)

	res := onboardingRequest(srv, http.MethodPost, "/api/v1/staged/apply", fmt.Sprintf(`{"ids":[%d]}`, stagedID), cfg.APIKey)
	if res.Code != http.StatusServiceUnavailable {
		t.Fatalf("status = %d, want 503; body=%s", res.Code, res.Body.String())
	}
	var body struct {
		Error    string  `json:"error"`
		Applied  []int64 `json:"applied"`
		FailedID int64   `json:"failedId"`
	}
	if err := json.Unmarshal(res.Body.Bytes(), &body); err != nil {
		t.Fatalf("decode response: %v", err)
	}
	if body.FailedID != stagedID || len(body.Applied) != 0 {
		t.Fatalf("unexpected applied=%v failedId=%d", body.Applied, body.FailedID)
	}
	wantErr := fmt.Sprintf("apply staged action %d failed: Sonarr is temporarily unavailable (HTTP 503)", stagedID)
	if body.Error != wantErr {
		t.Fatalf("error = %q, want %q", body.Error, wantErr)
	}
	if !strings.Contains(logBuf.String(), "NzbDrone.Core.Tv.AddSeries") {
		t.Fatalf("expected raw stack trace logged server-side, got:\n%s", logBuf.String())
	}
}

func TestLogBoundaryError_LogsWrappedExplicitCauseAtWarnAndPureValidationAtDebug(t *testing.T) {
	logBuf := captureLogs(t)
	cfg := config.NewDefault()
	srv := NewServer(cfg, "", nil, nil, nil)

	// Pure validation error (no wrapped cause) -> DEBUG on 400
	w := httptest.NewRecorder()
	srv.writeFriendlyError(w, http.StatusBadRequest, "validation failed", fmt.Errorf("outer: %w", apperror.New("bad input")), false)
	if !strings.Contains(logBuf.String(), "level=DEBUG") {
		t.Fatalf("expected DEBUG level for pure validation error, got:\n%s", logBuf.String())
	}

	// Explicit apperror wrapping an unexpected cause -> WARN on 400 (visible in Info logs and System Events)
	logBuf.Reset()
	w = httptest.NewRecorder()
	srv.writeFriendlyError(w, http.StatusBadRequest, "review preparation failed", apperror.Wrap("Add outcome is pending verification", errors.New("decode response json: invalid character")), false)
	if !strings.Contains(logBuf.String(), "level=WARN") {
		t.Fatalf("expected WARN level for wrapped underlying cause, got:\n%s", logBuf.String())
	}
	if !strings.Contains(logBuf.String(), "decode response json") {
		t.Fatalf("expected wrapped cause in WARN log, got:\n%s", logBuf.String())
	}
}

func TestNotificationTestEndpoint_InvalidHeaderReturns400(t *testing.T) {
	db, err := storage.Open(filepath.Join(t.TempDir(), "sync.db"))
	if err != nil {
		t.Fatalf("storage.Open: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })

	cfg := config.NewDefault()
	cfg.APIKey = "test-key"
	srv := NewServer(cfg, "", db, nil, nil)

	body := `{"name":"Test","provider":"WEBHOOK","configJson":"{\"url\":\"https://example.com/hook\",\"headers\":{\"X-Test\":\"bad\\nvalue\"}}"}`
	res := onboardingRequest(srv, http.MethodPost, "/api/v1/notifications/test", body, cfg.APIKey)
	if res.Code != http.StatusBadRequest {
		t.Fatalf("status = %d, want 400; body=%s", res.Code, res.Body.String())
	}
	got := decodeErrField(t, res.Body.Bytes())
	if got != "invalid webhook header value" {
		t.Fatalf("error = %q, want %q", got, "invalid webhook header value")
	}
}
