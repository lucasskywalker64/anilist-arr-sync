package server

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/lucasskywalker64/anilist-arr-sync/internal/anilist"
	"github.com/lucasskywalker64/anilist-arr-sync/internal/backup"
	"github.com/lucasskywalker64/anilist-arr-sync/internal/config"
	"github.com/lucasskywalker64/anilist-arr-sync/internal/diagnostics"
	"github.com/lucasskywalker64/anilist-arr-sync/internal/logging"
	"github.com/lucasskywalker64/anilist-arr-sync/internal/orchestrator"
	"github.com/lucasskywalker64/anilist-arr-sync/internal/storage"
)

func newDiagnosticsTestServer(t *testing.T, cfg *config.Config) (*Server, *storage.DB, *logging.Manager) {
	t.Helper()
	dir := t.TempDir()
	db, err := storage.Open(filepath.Join(dir, "sync.db"))
	if err != nil {
		t.Fatalf("open db: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })

	logMgr, err := logging.NewManager(dir, io.Discard, logging.Settings{LogLevel: "Info", ConsoleLogLevel: "Info", LogSizeLimit: 1, LogRotate: 1})
	if err != nil {
		t.Fatalf("new log manager: %v", err)
	}
	t.Cleanup(func() { _ = logMgr.Close() })

	backups := backup.NewEngine(db, "", filepath.Join(dir, "backups"))
	al := anilist.NewClient("http://127.0.0.1:1")
	orch := orchestrator.New(db, cfg, al, nil, nil)

	srv := NewServer(cfg, filepath.Join(dir, "config.xml"), db, orch, backups)
	srv.SetVersion("v1.2.0-test")
	srv.SetBuildCommit("abcdef123456")
	srv.SetLogManager(logMgr)

	rec := logMgr.Diagnostics()
	rec.SetBuildIdentity(srv.InstanceID(), "v1.2.0-test", "abcdef123456")
	rec.SetStorageProbe(db.ProbeDiagnostics)
	rec.SetServerProbe(srv.ProbeDiagnostics)
	rec.SetBackupProbe(backups.ProbeDiagnostics)
	db.SetDiagnostics(rec)
	orch.SetDiagnostics(rec)
	backups.SetDiagnostics(rec)

	return srv, db, logMgr
}

func seedAdminUser(t *testing.T, db *storage.DB, username, password string) {
	t.Helper()
	hash, err := HashPassword(password, "pbkdf2")
	if err != nil {
		t.Fatalf("hash password: %v", err)
	}
	if err := db.Write(context.Background(), func(ctx context.Context, tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `INSERT INTO users (username, password_hash) VALUES (?, ?);`, username, hash)
		return err
	}); err != nil {
		t.Fatalf("insert user: %v", err)
	}
}

func TestDiagnosticsAuthMatrixAcrossAllFourEndpoints(t *testing.T) {
	endpoints := []string{
		"/api/v1/diagnostics/operations",
		"/api/v1/diagnostics/operations/nonexistent-op",
		"/api/v1/diagnostics/snapshot",
		"/api/v1/diagnostics/history",
	}

	encodedTraversal := "/api/v1/diagnostics/operations/%2e%2e%2f%2e%2e%2f%2e%2e"

	type authMode struct {
		name         string
		authRequired string
		authMethod   string
		allowForms   bool
		allowBasic   bool
	}
	modes := []authMode{
		{name: "Disabled_Forms", authRequired: "Disabled", authMethod: "Forms", allowForms: false, allowBasic: false},
		{name: "Disabled_Basic", authRequired: "Disabled", authMethod: "Basic", allowForms: false, allowBasic: false},
		{name: "LocalBypass_Forms", authRequired: "DisabledForLocalAddresses", authMethod: "Forms", allowForms: true, allowBasic: false},
		{name: "LocalBypass_Basic", authRequired: "DisabledForLocalAddresses", authMethod: "Basic", allowForms: false, allowBasic: true},
		{name: "Enabled_Forms", authRequired: "Enabled", authMethod: "Forms", allowForms: true, allowBasic: false},
		{name: "Enabled_Basic", authRequired: "Enabled", authMethod: "Basic", allowForms: false, allowBasic: true},
	}

	for _, mode := range modes {
		t.Run(mode.name, func(t *testing.T) {
			cfg := config.NewDefault()
			cfg.APIKey = "diag-secret-api-key"
			cfg.AuthenticationRequired = mode.authRequired
			cfg.AuthenticationMethod = mode.authMethod

			srv, db, _ := newDiagnosticsTestServer(t, cfg)
			seedAdminUser(t, db, "admin", "super-secret-pass")
			sessionToken := srv.sessions.Create("admin")
			handler := srv.Handler()

			for _, ep := range endpoints {
				expectedAuthedStatus := http.StatusOK
				if strings.HasSuffix(ep, "/nonexistent-op") {
					expectedAuthedStatus = http.StatusNotFound
				}

				// 1. Anonymous / Local LAN bypass (127.0.0.1) MUST be rejected with 401 + Cache-Control: no-store.
				req := httptest.NewRequest(http.MethodGet, ep, nil)
				req.RemoteAddr = "127.0.0.1:12345"
				rec := httptest.NewRecorder()
				handler.ServeHTTP(rec, req)
				if rec.Code != http.StatusUnauthorized {
					t.Fatalf("%s anonymous/LAN-bypass: got %d, want 401", ep, rec.Code)
				}
				if cc := rec.Header().Get("Cache-Control"); cc != "no-store" {
					t.Fatalf("%s 401 missing Cache-Control: no-store, got %q", ep, cc)
				}
				if reqID := rec.Header().Get("X-Request-Id"); reqID == "" {
					t.Fatalf("%s 401 missing X-Request-Id header", ep)
				}

				// 1b. Percent-encoded traversal inside wildcard MUST NOT bypass strict auth under Disabled or LAN bypass.
				if ep == "/api/v1/diagnostics/operations" {
					travReq := httptest.NewRequest(http.MethodGet, encodedTraversal, nil)
					travReq.RemoteAddr = "127.0.0.1:12345"
					travRec := httptest.NewRecorder()
					handler.ServeHTTP(travRec, travReq)
					if travRec.Code != http.StatusUnauthorized {
						t.Fatalf("%s encoded traversal bypass: got %d, want 401", encodedTraversal, travRec.Code)
					}
					if cc := travRec.Header().Get("Cache-Control"); cc != "no-store" {
						t.Fatalf("%s encoded traversal 401 missing Cache-Control: no-store, got %q", encodedTraversal, cc)
					}
				}

				// 2. Valid X-Api-Key MUST always be accepted.
				reqKey := httptest.NewRequest(http.MethodGet, ep, nil)
				reqKey.Header.Set("X-Api-Key", cfg.APIKey)
				recKey := httptest.NewRecorder()
				handler.ServeHTTP(recKey, reqKey)
				if recKey.Code != expectedAuthedStatus {
					t.Fatalf("%s valid API key: got %d, want %d (body=%s)", ep, recKey.Code, expectedAuthedStatus, recKey.Body.String())
				}
				if cc := recKey.Header().Get("Cache-Control"); cc != "no-store" {
					t.Fatalf("%s authed missing Cache-Control: no-store, got %q", ep, cc)
				}

				// 3. Forms session cookie.
				reqForms := httptest.NewRequest(http.MethodGet, ep, nil)
				reqForms.AddCookie(&http.Cookie{Name: sessionCookieName, Value: sessionToken})
				recForms := httptest.NewRecorder()
				handler.ServeHTTP(recForms, reqForms)
				wantForms := http.StatusUnauthorized
				if mode.allowForms {
					wantForms = expectedAuthedStatus
				}
				if recForms.Code != wantForms {
					t.Fatalf("%s Forms cookie: got %d, want %d", ep, recForms.Code, wantForms)
				}

				// 4. Basic credentials.
				reqBasic := httptest.NewRequest(http.MethodGet, ep, nil)
				reqBasic.SetBasicAuth("admin", "super-secret-pass")
				recBasic := httptest.NewRecorder()
				handler.ServeHTTP(recBasic, reqBasic)
				wantBasic := http.StatusUnauthorized
				if mode.allowBasic {
					wantBasic = expectedAuthedStatus
				}
				if recBasic.Code != wantBasic {
					t.Fatalf("%s Basic auth: got %d, want %d", ep, recBasic.Code, wantBasic)
				}
			}
		})
	}
}

func TestDiagnosticsCanaryRedactionAcrossAllFourEndpoints(t *testing.T) {
	const (
		canaryAPIKey     = "CANARY_API_KEY_9911"
		canarySonarrKey  = "CANARY_SONARR_KEY_8822"
		canaryUsername   = "CANARY_ALICE_USER"
		canaryTitle      = "CANARY_SECRET_ANIME_TITLE"
		canaryQueryParam = "CANARY_QUERY_TOKEN_7733"
		canaryClientIP   = "198.51.100.77"
		canaryURLHost    = "canary-upstream.invalid"
	)

	alSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{
			"data":{"MediaListCollection":{"hasNextChunk":false,"lists":[{"name":"Watching","status":"CURRENT","entries":[
				{"id":999,"status":"CURRENT","media":{"id":777777,"format":"TV","status":"RELEASING","title":{"romaji":"` + canaryTitle + `","english":"` + canaryTitle + `"}}}
			]}]}}
		}`))
	}))
	defer alSrv.Close()

	cfg := config.NewDefault()
	cfg.APIKey = canaryAPIKey
	cfg.SonarrAPIKey = canarySonarrKey
	cfg.AniListUsername = canaryUsername
	cfg.AuthenticationRequired = "Enabled"
	cfg.AuthenticationMethod = "Forms"
	cfg.URLBase = "/subpath"

	srv, db, logMgr := newDiagnosticsTestServer(t, cfg)
	orch := orchestrator.New(db, cfg, anilist.NewClient(alSrv.URL), nil, nil)
	orch.SetDiagnostics(logMgr.Diagnostics())
	srv.orch = orch
	handler := srv.Handler()

	// Exercise sync with canary title & username (unmapped -> diverted to review_queue).
	startReq := httptest.NewRequest(http.MethodPost, "/subpath/api/v1/sync/start?canary="+canaryQueryParam, nil)
	startReq.Header.Set("X-Api-Key", canaryAPIKey)
	startReq.RemoteAddr = canaryClientIP + ":5555"
	startRec := httptest.NewRecorder()
	handler.ServeHTTP(startRec, startReq)
	if startRec.Code != http.StatusAccepted {
		t.Fatalf("start sync: got %d %s", startRec.Code, startRec.Body.String())
	}
	var startBody struct {
		OperationID string `json:"operationId"`
	}
	if err := json.Unmarshal(startRec.Body.Bytes(), &startBody); err != nil || startBody.OperationID == "" {
		t.Fatalf("missing operationId in start response: %s", startRec.Body.String())
	}

	// Wait for background sync to finish.
	srv.work.Wait()

	// Also exercise an error route with canary URL/query values.
	badReq := httptest.NewRequest(http.MethodGet, "/subpath/api/v1/review/999999?token="+canaryQueryParam+"&host="+canaryURLHost, nil)
	badReq.Header.Set("X-Api-Key", canaryAPIKey)
	badReq.RemoteAddr = canaryClientIP + ":5556"
	handler.ServeHTTP(httptest.NewRecorder(), badReq)

	_ = logMgr.Diagnostics().FlushRollup(context.Background(), false)
	_ = logMgr.Diagnostics().Flush(context.Background())

	canaries := []string{
		canaryAPIKey,
		canarySonarrKey,
		canaryUsername,
		canaryTitle,
		canaryQueryParam,
		canaryClientIP,
		canaryURLHost,
		"777777",
		"sync.db",
		"logs.db",
	}

	for _, ep := range []string{
		"/subpath/api/v1/diagnostics/operations",
		"/subpath/api/v1/diagnostics/operations/" + startBody.OperationID,
		"/subpath/api/v1/diagnostics/snapshot",
		"/subpath/api/v1/diagnostics/history",
	} {
		req := httptest.NewRequest(http.MethodGet, ep, nil)
		req.Header.Set("X-Api-Key", canaryAPIKey)
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("%s returned %d: %s", ep, rec.Code, rec.Body.String())
		}
		raw := rec.Body.String()
		for _, c := range canaries {
			if strings.Contains(raw, c) {
				t.Fatalf("CANARY LEAK on %s: found %q in response: %s", ep, c, raw)
			}
		}
	}

	// Verify urlBase route pattern normalization in /snapshot.
	snapReq := httptest.NewRequest(http.MethodGet, "/subpath/api/v1/diagnostics/snapshot", nil)
	snapReq.Header.Set("X-Api-Key", canaryAPIKey)
	snapRec := httptest.NewRecorder()
	handler.ServeHTTP(snapRec, snapReq)
	var snap diagnostics.Snapshot
	if err := json.Unmarshal(snapRec.Body.Bytes(), &snap); err != nil {
		t.Fatalf("decode snapshot: %v", err)
	}
	if _, ok := snap.HTTP.Routes["POST /api/v1/sync/start"]; !ok {
		t.Fatalf("expected urlBase-stripped pattern 'POST /api/v1/sync/start' in snapshot routes, got %+v", snap.HTTP.Routes)
	}
	for routeKey := range snap.HTTP.Routes {
		if strings.Contains(routeKey, "/subpath") || strings.Contains(routeKey, "999999") {
			t.Fatalf("route key leaked urlBase or raw ID: %q", routeKey)
		}
	}
}

func TestDiagnosticsSyncPreAcceptanceErrorDisconnectAndClear(t *testing.T) {
	cfg := config.NewDefault()
	cfg.APIKey = "test-api-key"
	cfg.AniListUsername = "tester"

	srv, db, logMgr := newDiagnosticsTestServer(t, cfg)

	// 1. Failed mapping preparation returns requestId in JSON body + X-Request-Id header and records failed Operation.
	srv.SetSyncPreparation(func(_ context.Context) error {
		return errors.New("fribb unavailable")
	})
	handler := srv.Handler()

	failReq := httptest.NewRequest(http.MethodPost, "/api/v1/sync/start", nil)
	failReq.Header.Set("X-Api-Key", cfg.APIKey)
	failRec := httptest.NewRecorder()
	handler.ServeHTTP(failRec, failReq)
	if failRec.Code != http.StatusInternalServerError {
		t.Fatalf("expected 500 on prep error, got %d %s", failRec.Code, failRec.Body.String())
	}
	var errBody struct {
		Error     string `json:"error"`
		RequestID string `json:"requestId"`
	}
	if err := json.Unmarshal(failRec.Body.Bytes(), &errBody); err != nil || errBody.RequestID == "" {
		t.Fatalf("expected requestId in pre-acceptance error body, got %s", failRec.Body.String())
	}
	if errBody.RequestID != failRec.Header().Get("X-Request-Id") {
		t.Fatalf("body requestId %q != header X-Request-Id %q", errBody.RequestID, failRec.Header().Get("X-Request-Id"))
	}
	_ = logMgr.Diagnostics().Flush(context.Background())

	lookupReq := httptest.NewRequest(http.MethodGet, "/api/v1/diagnostics/operations?requestId="+errBody.RequestID, nil)
	lookupReq.Header.Set("X-Api-Key", cfg.APIKey)
	lookupRec := httptest.NewRecorder()
	handler.ServeHTTP(lookupRec, lookupReq)
	var opsPage diagnostics.OperationsPage
	if err := json.Unmarshal(lookupRec.Body.Bytes(), &opsPage); err != nil || len(opsPage.Items) != 1 {
		t.Fatalf("lookup failed attempt by requestId: %d %s", lookupRec.Code, lookupRec.Body.String())
	}
	if opsPage.Items[0].Outcome != diagnostics.OutcomeFailed || opsPage.Items[0].ReasonCode != diagnostics.ReasonMappingUnavailable {
		t.Fatalf("unexpected failed prep op summary: %+v", opsPage.Items[0])
	}

	// 2. Disconnect after acceptance preserves Operation correlation + /api/v1/sync/status exposes active operationId.
	entered := make(chan struct{})
	release := make(chan struct{})
	var releaseOnce sync.Once
	releaseServer := func() { releaseOnce.Do(func() { close(release) }) }
	alSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		close(entered)
		<-release
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"data":{"MediaListCollection":{"hasNextChunk":false,"lists":[]}}}`))
	}))
	defer alSrv.Close()
	// Registered after alSrv.Close so LIFO unblocks the handler before alSrv.Close waits.
	defer releaseServer()

	srv.SetSyncPreparation(nil)
	orch := orchestrator.New(db, cfg, anilist.NewClient(alSrv.URL), nil, nil)
	orch.SetDiagnostics(logMgr.Diagnostics())
	srv.orch = orch

	reqCtx, cancelReq := context.WithCancel(context.Background())
	startReq := httptest.NewRequest(http.MethodPost, "/api/v1/sync/start", nil).WithContext(reqCtx)
	startReq.Header.Set("X-Api-Key", cfg.APIKey)
	startRec := httptest.NewRecorder()
	handler.ServeHTTP(startRec, startReq)
	if startRec.Code != http.StatusAccepted {
		t.Fatalf("expected 202, got %d %s", startRec.Code, startRec.Body.String())
	}
	var started struct {
		OperationID string `json:"operationId"`
	}
	_ = json.Unmarshal(startRec.Body.Bytes(), &started)
	// Simulate client HTTP disconnect right after acceptance.
	cancelReq()

	<-entered
	// Poll /api/v1/sync/status while running -> must expose active operationId.
	stReq := httptest.NewRequest(http.MethodGet, "/api/v1/sync/status", nil)
	stReq.Header.Set("X-Api-Key", cfg.APIKey)
	stRec := httptest.NewRecorder()
	handler.ServeHTTP(stRec, stReq)
	var stBody struct {
		Running     bool   `json:"running"`
		OperationID string `json:"operationId"`
	}
	_ = json.Unmarshal(stRec.Body.Bytes(), &stBody)
	if !stBody.Running || stBody.OperationID != started.OperationID {
		t.Fatalf("expected running=true operationId=%s, got %+v", started.OperationID, stBody)
	}

	releaseServer()
	srv.work.Wait()
	_ = logMgr.Diagnostics().Flush(context.Background())

	detReq := httptest.NewRequest(http.MethodGet, "/api/v1/diagnostics/operations/"+started.OperationID, nil)
	detReq.Header.Set("X-Api-Key", cfg.APIKey)
	detRec := httptest.NewRecorder()
	handler.ServeHTTP(detRec, detReq)
	var det diagnostics.OperationDetail
	if err := json.Unmarshal(detRec.Body.Bytes(), &det); err != nil {
		t.Fatalf("decode detail: %v", err)
	}
	if det.State != diagnostics.OperationStateFinished || det.Outcome != diagnostics.OutcomeSuccess || det.Coverage != diagnostics.CoverageComplete {
		t.Fatalf("expected finished/success/complete after client disconnect, got %+v", det.OperationSummary)
	}

	// 3. Degraded storage probe when db is drained still returns 200 on /snapshot.
	if err := db.Drain(context.Background()); err != nil {
		t.Fatalf("drain db: %v", err)
	}
	snapReq := httptest.NewRequest(http.MethodGet, "/api/v1/diagnostics/snapshot", nil)
	snapReq.Header.Set("X-Api-Key", cfg.APIKey)
	snapRec := httptest.NewRecorder()
	handler.ServeHTTP(snapRec, snapReq)
	if snapRec.Code != http.StatusOK {
		t.Fatalf("expected 200 on /snapshot with drained DB, got %d", snapRec.Code)
	}
	var drainedSnap diagnostics.Snapshot
	_ = json.Unmarshal(snapRec.Body.Bytes(), &drainedSnap)
	if drainedSnap.Storage.AppDB.Status != "degraded" || drainedSnap.Storage.AppDB.ReasonCode != diagnostics.ReasonDBDrained {
		t.Fatalf("expected degraded appDb on drained DB, got %+v", drainedSnap.Storage.AppDB)
	}
	if err := db.Resume(context.Background()); err != nil {
		t.Fatalf("resume db: %v", err)
	}

	// 4. DELETE /api/v1/logs/events clears persisted operations, rollups, and System Events while leaving live snapshot counters intact.
	_ = logMgr.Diagnostics().FlushRollup(context.Background(), false)
	preClearSnapReq := httptest.NewRequest(http.MethodGet, "/api/v1/diagnostics/snapshot", nil)
	preClearSnapReq.Header.Set("X-Api-Key", cfg.APIKey)
	preClearSnapRec := httptest.NewRecorder()
	handler.ServeHTTP(preClearSnapRec, preClearSnapReq)
	if preClearSnapRec.Code != http.StatusOK {
		t.Fatalf("pre-clear snapshot: got %d %s", preClearSnapRec.Code, preClearSnapRec.Body.String())
	}
	var preClearSnap diagnostics.Snapshot
	if err := json.Unmarshal(preClearSnapRec.Body.Bytes(), &preClearSnap); err != nil {
		t.Fatalf("decode pre-clear snapshot: %v", err)
	}
	preClearAPIKey := preClearSnap.HTTP.AuthCounts.APIKey

	clearReq := httptest.NewRequest(http.MethodDelete, "/api/v1/logs/events", nil)
	clearReq.Header.Set("X-Api-Key", cfg.APIKey)
	clearRec := httptest.NewRecorder()
	handler.ServeHTTP(clearRec, clearReq)
	if clearRec.Code != http.StatusOK {
		t.Fatalf("clear events: got %d %s", clearRec.Code, clearRec.Body.String())
	}

	opsAfterReq := httptest.NewRequest(http.MethodGet, "/api/v1/diagnostics/operations", nil)
	opsAfterReq.Header.Set("X-Api-Key", cfg.APIKey)
	opsAfterRec := httptest.NewRecorder()
	handler.ServeHTTP(opsAfterRec, opsAfterReq)
	if opsAfterRec.Code != http.StatusOK {
		t.Fatalf("post-clear operations: got %d %s", opsAfterRec.Code, opsAfterRec.Body.String())
	}
	var opsAfter diagnostics.OperationsPage
	if err := json.Unmarshal(opsAfterRec.Body.Bytes(), &opsAfter); err != nil {
		t.Fatalf("decode post-clear operations: %v", err)
	}
	if len(opsAfter.Items) != 0 {
		t.Fatalf("expected 0 operations after clear, got %d", len(opsAfter.Items))
	}

	histAfterReq := httptest.NewRequest(http.MethodGet, "/api/v1/diagnostics/history", nil)
	histAfterReq.Header.Set("X-Api-Key", cfg.APIKey)
	histAfterRec := httptest.NewRecorder()
	handler.ServeHTTP(histAfterRec, histAfterReq)
	if histAfterRec.Code != http.StatusOK {
		t.Fatalf("post-clear history: got %d %s", histAfterRec.Code, histAfterRec.Body.String())
	}
	var histAfter diagnostics.HistoryPage
	if err := json.Unmarshal(histAfterRec.Body.Bytes(), &histAfter); err != nil {
		t.Fatalf("decode post-clear history: %v", err)
	}
	if len(histAfter.Items) != 0 {
		t.Fatalf("expected 0 history rollups after clear, got %d", len(histAfter.Items))
	}

	snapAfterReq := httptest.NewRequest(http.MethodGet, "/api/v1/diagnostics/snapshot", nil)
	snapAfterReq.Header.Set("X-Api-Key", cfg.APIKey)
	snapAfterRec := httptest.NewRecorder()
	handler.ServeHTTP(snapAfterRec, snapAfterReq)
	if snapAfterRec.Code != http.StatusOK {
		t.Fatalf("post-clear snapshot: got %d %s", snapAfterRec.Code, snapAfterRec.Body.String())
	}
	var snapAfter diagnostics.Snapshot
	if err := json.Unmarshal(snapAfterRec.Body.Bytes(), &snapAfter); err != nil {
		t.Fatalf("decode post-clear snapshot: %v", err)
	}
	// Four authenticated requests occurred after preClearSnap (DELETE + /operations + /history + /snapshot).
	if snapAfter.HTTP.AuthCounts.APIKey < preClearAPIKey+4 {
		t.Fatalf("expected live in-memory authCounts not to reset after clear: before=%d after=%d", preClearAPIKey, snapAfter.HTTP.AuthCounts.APIKey)
	}

	// 5. Store unavailable returns 503 on /operations, /operations/{id}, and /history while /snapshot stays 200.
	logMgr.Diagnostics().Store().SetUnavailable(true)
	for _, ep := range []string{
		"/api/v1/diagnostics/operations",
		"/api/v1/diagnostics/operations/" + started.OperationID,
		"/api/v1/diagnostics/history",
	} {
		req := httptest.NewRequest(http.MethodGet, ep, nil)
		req.Header.Set("X-Api-Key", cfg.APIKey)
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)
		if rec.Code != http.StatusServiceUnavailable {
			t.Fatalf("%s with unavailable store: got %d, want 503", ep, rec.Code)
		}
	}
	unavailSnapReq := httptest.NewRequest(http.MethodGet, "/api/v1/diagnostics/snapshot", nil)
	unavailSnapReq.Header.Set("X-Api-Key", cfg.APIKey)
	unavailSnapRec := httptest.NewRecorder()
	handler.ServeHTTP(unavailSnapRec, unavailSnapReq)
	if unavailSnapRec.Code != http.StatusOK {
		t.Fatalf("/snapshot with unavailable logs store: got %d, want 200", unavailSnapRec.Code)
	}
	logMgr.Diagnostics().Store().SetUnavailable(false)

	// Wait briefly to ensure no background goroutine race on cleanup.
	time.Sleep(10 * time.Millisecond)
}

func TestDiagnosticsABComparisonViaEndpoints(t *testing.T) {
	alSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"data":{"MediaListCollection":{"hasNextChunk":false,"lists":[{"name":"Watching","status":"CURRENT","entries":[{"id":1,"status":"CURRENT","media":{"id":901,"format":"MANGA","status":"FINISHED","title":{"romaji":"Skipped Manga"}}}]}]}}}`))
	}))
	defer alSrv.Close()

	cfg := config.NewDefault()
	cfg.APIKey = "ab-test-key"
	cfg.AniListUsername = "ab-user"
	srv, db, logMgr := newDiagnosticsTestServer(t, cfg)
	orch := orchestrator.New(db, cfg, anilist.NewClient(alSrv.URL), nil, nil)
	orch.SetDiagnostics(logMgr.Diagnostics())
	srv.orch = orch
	handler := srv.Handler()

	// Non-canonical path under LAN bypass must be rejected immediately with 401.
	dotReq := httptest.NewRequest(http.MethodGet, "/api/v1/./diagnostics/snapshot", nil)
	dotReq.RemoteAddr = "127.0.0.1:4444"
	dotRec := httptest.NewRecorder()
	handler.ServeHTTP(dotRec, dotReq)
	if dotRec.Code != http.StatusUnauthorized {
		t.Fatalf("expected 401 on non-canonical /api/v1/./diagnostics/snapshot, got %d", dotRec.Code)
	}

	getJSON := func(path string, dst any) {
		t.Helper()
		req := httptest.NewRequest(http.MethodGet, path, nil)
		req.Header.Set("X-Api-Key", cfg.APIKey)
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("GET %s: got %d %s", path, rec.Code, rec.Body.String())
		}
		if err := json.Unmarshal(rec.Body.Bytes(), dst); err != nil {
			t.Fatalf("decode %s: %v", path, err)
		}
	}

	// 1. Capture baseline /snapshot.
	var beforeSnap diagnostics.Snapshot
	getJSON("/api/v1/diagnostics/snapshot", &beforeSnap)

	// 2. Run one sync workload via POST /api/v1/sync/start.
	startReq := httptest.NewRequest(http.MethodPost, "/api/v1/sync/start", nil)
	startReq.Header.Set("X-Api-Key", cfg.APIKey)
	startRec := httptest.NewRecorder()
	handler.ServeHTTP(startRec, startReq)
	if startRec.Code != http.StatusAccepted {
		t.Fatalf("start sync: got %d %s", startRec.Code, startRec.Body.String())
	}
	var started struct {
		OperationID string `json:"operationId"`
	}
	_ = json.Unmarshal(startRec.Body.Bytes(), &started)
	srv.work.Wait()
	_ = logMgr.Diagnostics().Flush(context.Background())
	_ = logMgr.Diagnostics().FlushRollup(context.Background(), false)

	// 3. Capture post-run /operations/{operationId}, /snapshot, and /history for A/B comparison.
	var opDetail diagnostics.OperationDetail
	getJSON("/api/v1/diagnostics/operations/"+started.OperationID, &opDetail)
	if opDetail.Outcome != diagnostics.OutcomeSuccess || opDetail.Stats.ItemsScanned != 1 || opDetail.Stats.Decisions.FormatDiscarded != 1 {
		t.Fatalf("unexpected operation detail: %+v", opDetail)
	}

	var afterSnap diagnostics.Snapshot
	getJSON("/api/v1/diagnostics/snapshot", &afterSnap)
	if afterSnap.Storage.AppDB.WriteCount <= beforeSnap.Storage.AppDB.WriteCount {
		t.Fatalf("expected appDb writeCount delta > 0: before=%d after=%d", beforeSnap.Storage.AppDB.WriteCount, afterSnap.Storage.AppDB.WriteCount)
	}
	if afterSnap.SyncRollups["manual_web_live"].Runs != 1 {
		t.Fatalf("expected manual_web_live rollup runs=1, got %+v", afterSnap.SyncRollups)
	}

	var hist diagnostics.HistoryPage
	getJSON("/api/v1/diagnostics/history", &hist)
	if len(hist.Items) != 1 || hist.Items[0].Subsystems.SyncRunsCompleted != 1 || hist.Items[0].HTTP.TotalRequests == 0 {
		t.Fatalf("unexpected history rollup for A/B comparison: %+v", hist.Items)
	}
}
