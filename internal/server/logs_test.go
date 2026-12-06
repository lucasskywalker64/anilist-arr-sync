package server

import (
	"bytes"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/lucasskywalker64/anilist-arr-sync/internal/config"
	"github.com/lucasskywalker64/anilist-arr-sync/internal/logging"
)

func TestLogEventsEndpoints(t *testing.T) {
	dataDir := t.TempDir()
	mgr, err := logging.NewManager(dataDir, &bytes.Buffer{}, logging.Settings{
		LogLevel:        "Debug",
		ConsoleLogLevel: "Error",
		LogSizeLimit:    1,
		LogRotate:       3,
	})
	if err != nil {
		t.Fatalf("NewManager: %v", err)
	}
	defer func() { _ = mgr.Close() }()

	cfg := config.NewDefault()
	cfg.APIKey = "test-api-key"
	cfg.AuthenticationRequired = "Enabled"
	srv := NewServer(cfg, "", nil, nil, nil)
	srv.SetLogManager(mgr)

	logger := mgr.Logger()
	logger.With("component", "orchestrator").Info("sync done", "items", 12)
	logger.With("component", "fribb").Warn("using cache")
	logger.With("component", "server").Error("request failed", "err", errors.New("boom"))

	h := srv.Handler()

	// List all events (newest-first).
	req := httptest.NewRequest(http.MethodGet, "/api/v1/logs/events?page=1&pageSize=2", nil)
	req.Header.Set("X-Api-Key", cfg.APIKey)
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /api/v1/logs/events status = %d, body = %s", rec.Code, rec.Body.String())
	}
	var page logging.EventPage
	if err := json.Unmarshal(rec.Body.Bytes(), &page); err != nil {
		t.Fatalf("unmarshal page: %v", err)
	}
	if page.TotalRecords != 3 || len(page.Records) != 2 || page.Page != 1 || page.PageSize != 2 {
		t.Fatalf("unexpected page: %+v", page)
	}
	if page.Records[0].Level != "Error" || page.Records[0].Error != "boom" {
		t.Fatalf("expected newest Error record first, got %+v", page.Records[0])
	}

	// Exact-match level filter: warn returns only Warn (not Error).
	req = httptest.NewRequest(http.MethodGet, "/api/v1/logs/events?level=warn", nil)
	req.Header.Set("X-Api-Key", cfg.APIKey)
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("GET warn status = %d, body = %s", rec.Code, rec.Body.String())
	}
	page = logging.EventPage{}
	if err := json.Unmarshal(rec.Body.Bytes(), &page); err != nil {
		t.Fatal(err)
	}
	if page.TotalRecords != 1 || len(page.Records) != 1 || page.Records[0].Level != "Warn" {
		t.Fatalf("expected exact-match warn result, got %+v", page)
	}

	// Invalid level returns 400.
	req = httptest.NewRequest(http.MethodGet, "/api/v1/logs/events?level=debug", nil)
	req.Header.Set("X-Api-Key", cfg.APIKey)
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 for invalid level, got %d", rec.Code)
	}

	// Overflow page returns empty records (not page 1).
	req = httptest.NewRequest(http.MethodGet, "/api/v1/logs/events?page=4611686018427387905&pageSize=4", nil)
	req.Header.Set("X-Api-Key", cfg.APIKey)
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("GET overflow page status = %d, body = %s", rec.Code, rec.Body.String())
	}
	page = logging.EventPage{}
	if err := json.Unmarshal(rec.Body.Bytes(), &page); err != nil {
		t.Fatal(err)
	}
	if page.TotalRecords != 3 || len(page.Records) != 0 {
		t.Fatalf("expected empty records for overflow page, got %+v", page)
	}

	// DELETE clears logs.db and leaves it empty.
	req = httptest.NewRequest(http.MethodDelete, "/api/v1/logs/events", nil)
	req.Header.Set("X-Api-Key", cfg.APIKey)
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("DELETE /api/v1/logs/events status = %d, body = %s", rec.Code, rec.Body.String())
	}

	req = httptest.NewRequest(http.MethodGet, "/api/v1/logs/events", nil)
	req.Header.Set("X-Api-Key", cfg.APIKey)
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	page = logging.EventPage{}
	if err := json.Unmarshal(rec.Body.Bytes(), &page); err != nil {
		t.Fatal(err)
	}
	if page.TotalRecords != 0 || len(page.Records) != 0 {
		t.Fatalf("expected empty logs.db after DELETE, got %+v", page)
	}
}

func TestLogFilesAPIAndInlineRouteSecurity(t *testing.T) {
	dataDir := t.TempDir()
	mgr, err := logging.NewManager(dataDir, &bytes.Buffer{}, logging.Settings{
		LogLevel:        "Info",
		ConsoleLogLevel: "Error",
		LogSizeLimit:    1,
		LogRotate:       3,
	})
	if err != nil {
		t.Fatalf("NewManager: %v", err)
	}
	defer func() { _ = mgr.Close() }()

	mgr.Logger().With("component", "runtime").Info("server started")
	if err := os.WriteFile(filepath.Join(mgr.LogDir(), "not-managed.txt"), []byte("nope"), 0600); err != nil {
		t.Fatal(err)
	}

	cfg := config.NewDefault()
	cfg.APIKey = "secret-key"
	cfg.URLBase = "/arr"
	cfg.AuthenticationMethod = "Forms"
	cfg.AuthenticationRequired = "Enabled"

	sessions := NewSessionStore(time.Hour)
	token := sessions.Create("admin")

	srv := NewServer(cfg, "", nil, nil, nil)
	srv.SetSessionStore(sessions)
	srv.SetLogManager(mgr)
	h := srv.Handler()

	// 1. Unauthenticated /logfile/{filename} must return 401 (never bypass authMiddleware).
	req := httptest.NewRequest(http.MethodGet, "/arr/logfile/anilist-arr-sync.log", nil)
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("unauthenticated /logfile status = %d, want 401", rec.Code)
	}

	// 2. Authenticated GET /api/v1/logs/files lists only managed files with URLBase prefix.
	req = httptest.NewRequest(http.MethodGet, "/arr/api/v1/logs/files", nil)
	req.AddCookie(&http.Cookie{Name: sessionCookieName, Value: token})
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /api/v1/logs/files status = %d, body = %s", rec.Code, rec.Body.String())
	}
	var files []struct {
		Filename     string `json:"filename"`
		SizeBytes    int64  `json:"sizeBytes"`
		LastModified string `json:"lastModified"`
		URL          string `json:"url"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &files); err != nil {
		t.Fatal(err)
	}
	if len(files) != 1 || files[0].Filename != logging.ActiveLogFilename || files[0].URL != "/arr/logfile/anilist-arr-sync.log" {
		t.Fatalf("unexpected log files response: %+v", files)
	}

	// 3. Authenticated /logfile/{filename} serves inline plain text with nosniff + no-store.
	req = httptest.NewRequest(http.MethodGet, "/arr/logfile/anilist-arr-sync.log", nil)
	req.AddCookie(&http.Cookie{Name: sessionCookieName, Value: token})
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /logfile status = %d, body = %s", rec.Code, rec.Body.String())
	}
	if got := rec.Header().Get("Content-Type"); !strings.HasPrefix(got, "text/plain; charset=utf-8") {
		t.Fatalf("Content-Type = %q", got)
	}
	if got := rec.Header().Get("Content-Disposition"); !strings.HasPrefix(got, "inline") {
		t.Fatalf("Content-Disposition = %q", got)
	}
	if got := rec.Header().Get("X-Content-Type-Options"); got != "nosniff" {
		t.Fatalf("X-Content-Type-Options = %q", got)
	}
	if got := rec.Header().Get("Cache-Control"); got != "no-store" {
		t.Fatalf("Cache-Control = %q", got)
	}
	if !strings.Contains(rec.Body.String(), "server started") {
		t.Fatalf("expected log body to contain server started, got %q", rec.Body.String())
	}

	// 4. Non-managed, missing, and nested /logfile/ paths return 404 (never SPA index.html).
	for _, p := range []string{
		"/arr/logfile/not-managed.txt",
		"/arr/logfile/missing.log",
		"/arr/logfile/",
		"/arr/logfile/a/b.log",
	} {
		req = httptest.NewRequest(http.MethodGet, p, nil)
		req.AddCookie(&http.Cookie{Name: sessionCookieName, Value: token})
		rec = httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		if rec.Code != http.StatusNotFound {
			t.Fatalf("GET %s status = %d, want 404 (content-type=%q)", p, rec.Code, rec.Header().Get("Content-Type"))
		}
	}
}

func TestConfigLoggingSettingsAPIAndLiveReload(t *testing.T) {
	cfgPath := filepath.Join(t.TempDir(), "config.xml")
	cfg := config.NewDefault()
	cfg.APIKey = "test-key"
	cfg.LogLevel = "debug"
	cfg.ConsoleLogLevel = "WARN"
	if err := config.Save(cfgPath, cfg); err != nil {
		t.Fatal(err)
	}

	srv := NewServer(cfg, cfgPath, nil, nil, nil)
	var applied config.Config
	applyCount := 0
	srv.SetLoggingSettingsPreparation(func(_, next config.Config) (func(), error) {
		return func() {
			applied = next
			applyCount++
		}, nil
	})
	h := srv.Handler()

	// GET returns logRotate and canonicalized levels.
	req := httptest.NewRequest(http.MethodGet, "/api/v1/config", nil)
	req.Header.Set("X-Api-Key", cfg.APIKey)
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /api/v1/config status = %d", rec.Code)
	}
	var got map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
		t.Fatal(err)
	}
	if got["logLevel"] != "Debug" || got["consoleLogLevel"] != "Warn" || got["logRotate"] != float64(5) {
		t.Fatalf("unexpected GET config logging fields: logLevel=%v consoleLogLevel=%v logRotate=%v",
			got["logLevel"], got["consoleLogLevel"], got["logRotate"])
	}

	// PUT rejects fractional logRotate.
	req = httptest.NewRequest(http.MethodPut, "/api/v1/config", strings.NewReader(`{"logRotate": 2.5}`))
	req.Header.Set("X-Api-Key", cfg.APIKey)
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 for fractional logRotate, got %d", rec.Code)
	}

	// PUT accepts consoleLogLevel, logRotate, logSizeLimit and invokes live reload without restartRequired.
	req = httptest.NewRequest(http.MethodPut, "/api/v1/config", strings.NewReader(`{"logLevel":"trace","consoleLogLevel":"debug","logSizeLimit":4,"logRotate":0}`))
	req.Header.Set("X-Api-Key", cfg.APIKey)
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("PUT /api/v1/config status = %d, body = %s", rec.Code, rec.Body.String())
	}
	var putResp map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &putResp); err != nil {
		t.Fatal(err)
	}
	if putResp["restartRequired"] != false {
		t.Fatalf("expected restartRequired=false for logging changes, got %v", putResp["restartRequired"])
	}
	if applyCount != 1 || applied.LogLevel != "Trace" || applied.ConsoleLogLevel != "Debug" || applied.LogSizeLimit != 4 || applied.LogRotate != 0 {
		t.Fatalf("live reload not applied as expected: count=%d applied=%+v", applyCount, applied)
	}
}

func TestAuthMiddlewareRedactsWebhookPathInLogs(t *testing.T) {
	var buf bytes.Buffer
	var lvl slog.LevelVar
	lvl.Set(logging.LevelTrace)
	prev := slog.Default()
	slog.SetDefault(slog.New(logging.NewTextHandler(&buf, &lvl)))
	defer slog.SetDefault(prev)

	cfg := config.NewDefault()
	cfg.APIKey = "secret-key"
	cfg.AuthenticationMethod = "Forms"
	cfg.AuthenticationRequired = "Enabled"
	srv := NewServer(cfg, "", nil, nil, nil)

	req := httptest.NewRequest(http.MethodGet, "/api/webhooks/123456/very-secret-token", nil)
	rec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("status = %d, want 401", rec.Code)
	}
	if strings.Contains(buf.String(), "very-secret-token") {
		t.Fatalf("auth log leaked webhook token:\n%s", buf.String())
	}
	if !strings.Contains(buf.String(), "/api/webhooks/123456/REDACTED") {
		t.Fatalf("expected redacted webhook path in auth log:\n%s", buf.String())
	}
}
