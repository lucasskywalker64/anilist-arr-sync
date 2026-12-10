package server

import (
	"archive/zip"
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"aead.dev/minisign"
	"github.com/lucasskywalker64/anilist-arr-sync/internal/config"
	"github.com/lucasskywalker64/anilist-arr-sync/internal/storage"
	"github.com/lucasskywalker64/anilist-arr-sync/internal/updater"
)

func TestSettingsCannotRaceCommittedUpdate(t *testing.T) {
	public, private, err := minisign.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal("fixture key generation failed")
	}
	var archive bytes.Buffer
	zw := zip.NewWriter(&archive)
	f, err := zw.Create("anilist-arr-sync.exe")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.Write([]byte("fixture executable")); err != nil {
		t.Fatal(err)
	}
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
	manifest := []byte(`{"version":"v2.0.0","commit":"bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb","channel":"main"}`)
	name := "anilist-arr-sync_v2.0.0_windows_amd64.zip"
	sums := fmt.Appendf(nil, "%x  release.json\n%x  %s\n", sha256.Sum256(manifest), sha256.Sum256(archive.Bytes()), name)
	assets := map[string][]byte{"release.json": manifest, name: archive.Bytes(), "checksums.txt": sums, "checksums.txt.minisig": minisign.Sign(private, sums)}
	var release *httptest.Server
	release = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/releases/latest" {
			var files []map[string]string
			for name := range assets {
				files = append(files, map[string]string{"name": name, "browser_download_url": release.URL + "/" + name})
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"tag_name": "v2.0.0", "assets": files})
			return
		}
		_, _ = w.Write(assets[strings.TrimPrefix(r.URL.Path, "/")])
	}))
	defer release.Close()
	dir := t.TempDir()
	db, err := storage.Open(filepath.Join(dir, "sync.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = db.Close() }()
	cfg := config.NewDefault()
	cfg.APIKey = "fixture-api-key"
	s := NewServer(cfg, "", db, nil, nil)
	entered, relinquish := make(chan struct{}), make(chan struct{})
	defer func() {
		select {
		case <-relinquish:
		default:
			close(relinquish)
		}
	}()
	e := &updater.Engine{DB: db, Client: release.Client(), APIBase: release.URL, PublicKey: public.String(), Current: updater.Identity{Version: "v1.0.0"},
		Platform: "windows", Arch: "amd64", Executable: filepath.Join(dir, "app.exe"), Staging: filepath.Join(dir, "staging"), Config: s.Config, Container: func(string) bool { return false },
		Launch: func(context.Context, string) error { _ = s.Config(); close(entered); <-relinquish; return nil }}
	s.SetUpdater(e)
	settingsEntered := make(chan struct{})
	handler := s.Handler()
	observedHandler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPut && r.URL.Path == "/api/v1/config" {
			close(settingsEntered)
		}
		handler.ServeHTTP(w, r)
	})
	request := func(method, path, body string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(method, path, strings.NewReader(body))
		req.Header.Set("X-Api-Key", cfg.APIKey)
		rec := httptest.NewRecorder()
		observedHandler.ServeHTTP(rec, req)
		return rec
	}
	applied := make(chan *httptest.ResponseRecorder, 1)
	go func() { applied <- request("POST", "/api/v1/update/apply", "") }()
	select {
	case <-entered:
	case <-time.After(5 * time.Second):
		t.Fatal("update did not reach handoff")
	}
	saved := make(chan *httptest.ResponseRecorder, 1)
	go func() { saved <- request("PUT", "/api/v1/config", `{"port":8181}`) }()
	select {
	case <-settingsEntered:
	case <-time.After(5 * time.Second):
		t.Fatal("configuration request did not enter the handler")
	}
	select {
	case rec := <-saved:
		t.Fatalf("settings changed during handoff: %d", rec.Code)
	case <-time.After(50 * time.Millisecond):
	}
	close(relinquish)
	if rec := <-applied; rec.Code != 202 {
		t.Fatalf("apply: %d %s", rec.Code, rec.Body.String())
	}
	if rec := <-saved; rec.Code != 409 {
		t.Fatalf("settings accepted after handoff: %d", rec.Code)
	}
}

func TestUpdatesRequireRestart(t *testing.T) {
	cfg := config.NewDefault()
	cfg.APIKey = "fixture-api-key"
	cfg.UpdateAutomatically = true
	s := NewServer(cfg, "", nil, nil, nil)
	s.SetUpdater(&updater.Engine{Executable: filepath.Join(t.TempDir(), "app"), Config: s.Config, Container: func(string) bool { return false }})
	request := func(method, path, body string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(method, path, strings.NewReader(body))
		req.Header.Set("X-Api-Key", cfg.APIKey)
		rec := httptest.NewRecorder()
		s.Handler().ServeHTTP(rec, req)
		return rec
	}
	if rec := request("PUT", "/api/v1/config", `{"port":8181}`); rec.Code != 200 {
		t.Fatal(rec.Body.String())
	}
	if rec := request("POST", "/api/v1/update/apply", ""); rec.Code != 409 || !strings.Contains(rec.Body.String(), "restart") {
		t.Fatalf("manual update: %d %s", rec.Code, rec.Body.String())
	}
	if !config.DetectContainerEnv(os.Environ()) {
		if err := s.AutomaticUpdate(context.Background()); err == nil || !strings.Contains(err.Error(), "restart") {
			t.Fatalf("automatic update: %v", err)
		}
	}
	var status updater.Status
	rec := request("GET", "/api/v1/update/status", "")
	if err := json.Unmarshal(rec.Body.Bytes(), &status); err != nil {
		t.Fatal(err)
	}
	if status.CanUpdate || !strings.Contains(status.Reason, "restart") {
		t.Fatal("update status omitted pending restart")
	}
}

func TestUpdateAPIRestrictions(t *testing.T) {
	for _, owner := range []string{"Docker", "missing verification"} {
		t.Run(owner, func(t *testing.T) {
			cfg := config.NewDefault()
			cfg.APIKey = "fixture-api-key"
			s := NewServer(cfg, "", nil, nil, nil)
			exe := filepath.Join(t.TempDir(), "app")
			e := &updater.Engine{Executable: exe, Current: updater.Identity{Version: "v1.0.0"},
				Config: s.Config, Container: func(string) bool { return owner == "Docker" }}
			s.SetUpdater(e)
			for _, method := range []string{http.MethodGet, http.MethodPost} {
				path := "/api/v1/update/status"
				if method == http.MethodPost {
					path = "/api/v1/update/apply"
				}
				req := httptest.NewRequest(method, path, nil)
				req.Header.Set("X-Api-Key", cfg.APIKey)
				rec := httptest.NewRecorder()
				s.Handler().ServeHTTP(rec, req)
				if method == http.MethodGet {
					var status updater.Status
					if rec.Code != http.StatusOK || json.Unmarshal(rec.Body.Bytes(), &status) != nil || status.CanUpdate || status.Reason == "" {
						t.Fatalf("status: %d %s", rec.Code, rec.Body.String())
					}
					if owner != "missing verification" && status.Owner != owner {
						t.Fatalf("update owner=%s", status.Owner)
					}
				} else if rec.Code != http.StatusConflict {
					t.Fatalf("apply: %d %s", rec.Code, rec.Body.String())
				}
				if owner == "missing verification" && !strings.Contains(rec.Body.String(), "trusted Minisign public key") {
					t.Fatal("missing trust configuration was not explained")
				}
				select {
				case <-s.lifecycle:
					t.Fatal("rejected update stopped the application")
				default:
				}
			}
		})
	}
}

func TestConfigAPIEnforcesUpdateMechanismAndAutomaticUpdates(t *testing.T) {
	doRequest := func(s *Server, method, body string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(method, "/api/v1/config", strings.NewReader(body))
		req.Header.Set("X-Api-Key", "fixture-api-key")
		rec := httptest.NewRecorder()
		s.Handler().ServeHTTP(rec, req)
		return rec
	}

	t.Run("detected container overrides GET and blocks automatic updates", func(t *testing.T) {
		for _, tc := range []struct {
			name, key, val string
		}{
			{"IN_DOCKER", "IN_DOCKER", "1"},
			{"lowercase container", "container", "podman"},
		} {
			t.Run(tc.name, func(t *testing.T) {
				t.Setenv(tc.key, tc.val)
				cfg := config.NewDefault()
				cfg.APIKey = "fixture-api-key"
				cfg.UpdateMechanism = "BuiltIn"
				cfg.UpdateAutomatically = true
				s := NewServer(cfg, "", nil, nil, nil)

				rec := doRequest(s, http.MethodGet, "")
				if rec.Code != http.StatusOK {
					t.Fatalf("GET /api/v1/config: %d %s", rec.Code, rec.Body.String())
				}
				var got map[string]any
				if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
					t.Fatal(err)
				}
				if got["updateMechanism"] != "Docker" {
					t.Fatalf("GET updateMechanism = %v, want Docker", got["updateMechanism"])
				}
				if got["updateAutomatically"] != false {
					t.Fatalf("GET updateAutomatically = %v, want false", got["updateAutomatically"])
				}

				if rec := doRequest(s, http.MethodPut, `{"updateAutomatically":true}`); rec.Code != http.StatusBadRequest {
					t.Fatalf("enabling updateAutomatically in container: %d %s, want 400", rec.Code, rec.Body.String())
				}
				if rec := doRequest(s, http.MethodPut, `{"updateMechanism":"BuiltIn"}`); rec.Code != http.StatusBadRequest {
					t.Fatalf("mutating updateMechanism in container: %d %s, want 400", rec.Code, rec.Body.String())
				}

				// Unrelated save or echoing effective values succeeds and keeps UpdateAutomatically false.
				if rec := doRequest(s, http.MethodPut, `{"instanceName":"Container Node","updateMechanism":"Docker","updateAutomatically":false}`); rec.Code != http.StatusOK {
					t.Fatalf("unrelated save in container: %d %s", rec.Code, rec.Body.String())
				}
				if s.Config().UpdateMechanism != "Docker" || s.Config().UpdateAutomatically {
					t.Fatalf("unexpected effective config after save: mechanism=%q automatic=%v", s.Config().UpdateMechanism, s.Config().UpdateAutomatically)
				}
			})
		}
	})

	t.Run("configured Docker fallback blocks automatic updates and mechanism mutation", func(t *testing.T) {
		cfg := config.NewDefault()
		cfg.APIKey = "fixture-api-key"
		cfg.UpdateMechanism = "Docker"
		cfg.UpdateAutomatically = true
		s := NewServer(cfg, "", nil, nil, nil)

		rec := doRequest(s, http.MethodGet, "")
		var got map[string]any
		if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
			t.Fatal(err)
		}
		if got["updateMechanism"] != "Docker" || got["updateAutomatically"] != false {
			t.Fatalf("GET config = mechanism:%v automatic:%v, want Docker/false", got["updateMechanism"], got["updateAutomatically"])
		}

		if rec := doRequest(s, http.MethodPut, `{"updateAutomatically":true}`); rec.Code != http.StatusBadRequest {
			t.Fatalf("enabling updateAutomatically with Docker mechanism: %d %s, want 400", rec.Code, rec.Body.String())
		}
		if rec := doRequest(s, http.MethodPut, `{"updateMechanism":"BuiltIn"}`); rec.Code != http.StatusBadRequest {
			t.Fatalf("mutating updateMechanism from Docker: %d %s, want 400", rec.Code, rec.Body.String())
		}
	})

	t.Run("direct install rejects updateMechanism mutation and allows toggling automatic updates", func(t *testing.T) {
		for _, key := range []string{"IN_DOCKER", "CONTAINER", "container"} {
			t.Setenv(key, "")
		}
		if config.DetectContainerEnv(nil) {
			t.Skip("host has container marker files")
		}
		cfg := config.NewDefault()
		cfg.APIKey = "fixture-api-key"
		s := NewServer(cfg, "", nil, nil, nil)

		if rec := doRequest(s, http.MethodPut, `{"updateMechanism":"Docker"}`); rec.Code != http.StatusBadRequest {
			t.Fatalf("mutating updateMechanism on direct install: %d %s, want 400", rec.Code, rec.Body.String())
		}
		if s.Config().UpdateMechanism != "BuiltIn" {
			t.Fatalf("UpdateMechanism = %q, want BuiltIn", s.Config().UpdateMechanism)
		}

		if rec := doRequest(s, http.MethodPut, `{"updateAutomatically":true}`); rec.Code != http.StatusOK {
			t.Fatalf("enabling updateAutomatically on direct install: %d %s", rec.Code, rec.Body.String())
		}
		if !s.Config().UpdateAutomatically {
			t.Fatal("UpdateAutomatically was not enabled on direct install")
		}

		if rec := doRequest(s, http.MethodPut, `{"updateMechanism":"BuiltIn","updateAutomatically":false}`); rec.Code != http.StatusOK {
			t.Fatalf("echoing BuiltIn and disabling updateAutomatically: %d %s", rec.Code, rec.Body.String())
		}
		if s.Config().UpdateAutomatically {
			t.Fatal("UpdateAutomatically was not disabled on direct install")
		}
	})

	t.Run("AutomaticUpdate is a no-op when effective mechanism is Docker", func(t *testing.T) {
		t.Setenv("IN_DOCKER", "1")
		cfg := config.NewDefault()
		cfg.APIKey = "fixture-api-key"
		cfg.UpdateAutomatically = true
		s := NewServer(cfg, "", nil, nil, nil)
		called := false
		s.SetUpdater(&updater.Engine{
			Executable: filepath.Join(t.TempDir(), "app"),
			Config:     s.Config,
			Container: func(string) bool {
				called = true
				return false
			},
		})
		if err := s.AutomaticUpdate(context.Background()); err != nil {
			t.Fatalf("AutomaticUpdate returned error in container: %v", err)
		}
		if called {
			t.Fatal("AutomaticUpdate queried updater in container")
		}
	})
}

func TestUpdateStatusAPI_DockerReleaseFeedCachingAndFallback(t *testing.T) {
	var hits atomic.Int64
	var failNext atomic.Bool
	githubSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		if failNext.Load() {
			w.Header().Set("X-RateLimit-Remaining", "0")
			w.WriteHeader(http.StatusForbidden)
			return
		}
		if r.URL.RequestURI() != "/releases?per_page=100" {
			t.Errorf("unexpected Docker GitHub request: %s", r.URL.RequestURI())
		}
		_ = json.NewEncoder(w).Encode([]map[string]any{
			{
				"tag_name":     "v1.1.0",
				"draft":        false,
				"prerelease":   false,
				"published_at": "2026-12-06T10:00:00Z",
				"html_url":     "https://github.com/lucasskywalker64/anilist-arr-sync/releases/tag/v1.1.0",
				"body":         "### Added\n- Timeline view.\n",
			},
			{
				"tag_name":     "v1.0.1",
				"draft":        false,
				"prerelease":   false,
				"published_at": "2026-11-27T17:27:50Z",
				"html_url":     "https://github.com/lucasskywalker64/anilist-arr-sync/releases/tag/v1.0.1",
				"body":         "### Added\n- Initial release.\n",
			},
		})
	}))
	defer githubSrv.Close()

	cfg := config.NewDefault()
	cfg.APIKey = "fixture-api-key"
	cfg.UpdateBranch = "main"
	s := NewServer(cfg, "", nil, nil, nil)
	now := time.Date(2026, 12, 8, 12, 0, 0, 0, time.UTC)
	s.updateStatusNow = func() time.Time { return now }

	e := &updater.Engine{
		Client:     githubSrv.Client(),
		APIBase:    githubSrv.URL,
		Current:    updater.Identity{Version: "v1.0.1"},
		Executable: filepath.Join(t.TempDir(), "app"),
		Config:     s.Config,
		Container:  func(string) bool { return true },
	}
	s.SetUpdater(e)

	// Direct Engine.Status must remain strictly network-free on Docker.
	if _, err := e.Status(context.Background()); err != nil {
		t.Fatalf("Engine.Status: %v", err)
	}
	if hits.Load() != 0 {
		t.Fatalf("Engine.Status hit GitHub %d times on Docker, want 0", hits.Load())
	}

	getStatus := func(path string) updater.Status {
		t.Helper()
		req := httptest.NewRequest(http.MethodGet, path, nil)
		req.Header.Set("X-Api-Key", cfg.APIKey)
		rec := httptest.NewRecorder()
		s.Handler().ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("GET %s: %d %s", path, rec.Code, rec.Body.String())
		}
		var st updater.Status
		if err := json.Unmarshal(rec.Body.Bytes(), &st); err != nil {
			t.Fatalf("unmarshal: %v", err)
		}
		return st
	}

	st := getStatus("/api/v1/update/status")
	if hits.Load() != 1 {
		t.Fatalf("hits = %d, want 1", hits.Load())
	}
	if st.Owner != "Docker" || st.CanUpdate || !st.UpdateAvailable || st.LatestVersion != "v1.1.0" {
		t.Fatalf("unexpected Docker status: %+v", st)
	}
	if st.ReleasesSource != "github" || st.ReleasesError != "" || len(st.Releases) != 2 {
		t.Fatalf("unexpected Docker releases: source=%q err=%q len=%d", st.ReleasesSource, st.ReleasesError, len(st.Releases))
	}
	if !st.Releases[0].Latest || st.Releases[0].Installed || st.Releases[0].Installable {
		t.Fatalf("unexpected v1.1.0 flags: %+v", st.Releases[0])
	}
	if st.Releases[1].Latest || !st.Releases[1].Installed || st.Releases[1].Installable {
		t.Fatalf("unexpected v1.0.1 flags: %+v", st.Releases[1])
	}

	// Second request within TTL must be served from cache (0 extra GitHub hits).
	_ = getStatus("/api/v1/update/status")
	if hits.Load() != 1 {
		t.Fatalf("expected cache hit, got hits=%d", hits.Load())
	}

	// Explicit refresh bypasses cache.
	_ = getStatus("/api/v1/update/status?refresh=true")
	if hits.Load() != 2 {
		t.Fatalf("expected refresh to hit GitHub, got hits=%d", hits.Load())
	}

	// TTL expiry misses cache.
	now = now.Add(16 * time.Minute)
	_ = getStatus("/api/v1/update/status")
	if hits.Load() != 3 {
		t.Fatalf("expected TTL expiry to hit GitHub, got hits=%d", hits.Load())
	}

	// Switching branch keys cache independently (main vs develop).
	putBranch := httptest.NewRequest(http.MethodPut, "/api/v1/config", strings.NewReader(`{"updateBranch":"develop"}`))
	putBranch.Header.Set("X-Api-Key", cfg.APIKey)
	putBranchRec := httptest.NewRecorder()
	s.Handler().ServeHTTP(putBranchRec, putBranch)
	if putBranchRec.Code != http.StatusOK {
		t.Fatalf("PUT updateBranch: %d %s", putBranchRec.Code, putBranchRec.Body.String())
	}
	devStatus := getStatus("/api/v1/update/status")
	if hits.Load() != 4 || devStatus.Branch != "develop" {
		t.Fatalf("expected branch switch to miss cache: hits=%d branch=%q", hits.Load(), devStatus.Branch)
	}

	// Pending restart on Docker must preserve Docker ownership reason instead of overwriting it.
	putPort := httptest.NewRequest(http.MethodPut, "/api/v1/config", strings.NewReader(`{"port":8181}`))
	putPort.Header.Set("X-Api-Key", cfg.APIKey)
	putPortRec := httptest.NewRecorder()
	s.Handler().ServeHTTP(putPortRec, putPort)
	if putPortRec.Code != http.StatusOK {
		t.Fatalf("PUT port: %d %s", putPortRec.Code, putPortRec.Body.String())
	}
	dockerRestart := getStatus("/api/v1/update/status")
	if dockerRestart.Reason != "Updates are managed by container image replacement." {
		t.Fatalf("Docker reason overwritten by pending restart: %q", dockerRestart.Reason)
	}

	// Live refresh failure falls back directly to embedded CHANGELOG.md and clears stale cache.
	failNext.Store(true)
	fallback := getStatus("/api/v1/update/status?refresh=true")
	if fallback.ReleasesSource != "embedded" || fallback.ReleasesError != "GitHub API rate limit reached. Try again later." {
		t.Fatalf("expected friendly embedded fallback on rate limit: source=%q err=%q", fallback.ReleasesSource, fallback.ReleasesError)
	}
	embedded := updater.EmbeddedReleases()
	if len(embedded) == 0 {
		t.Fatal("expected non-empty embedded releases")
	}
	if len(fallback.Releases) != len(embedded) || fallback.Releases[0].Version != embedded[0].Version {
		t.Fatalf("expected embedded %s release (%d total), got %+v", embedded[0].Version, len(embedded), fallback.Releases)
	}
}

func TestUpdateStatusAPI_BuiltInCachesRemoteAndEvaluatesLocalRestrictionsFresh(t *testing.T) {
	public, private, err := minisign.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	var archive bytes.Buffer
	zw := zip.NewWriter(&archive)
	f, err := zw.Create("anilist-arr-sync.exe")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.Write([]byte("fixture executable")); err != nil {
		t.Fatal(err)
	}
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
	manifest := []byte(`{"version":"v2.0.0","commit":"bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb","channel":"main"}`)
	name := "anilist-arr-sync_v2.0.0_windows_amd64.zip"
	sums := fmt.Appendf(nil, "%x  release.json\n%x  %s\n", sha256.Sum256(manifest), sha256.Sum256(archive.Bytes()), name)
	assets := map[string][]byte{"release.json": manifest, name: archive.Bytes(), "checksums.txt": sums, "checksums.txt.minisig": minisign.Sign(private, sums)}

	var githubHits atomic.Int64
	var githubSrv *httptest.Server
	githubSrv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		githubHits.Add(1)
		switch r.URL.Path {
		case "/releases/latest":
			var files []map[string]string
			for assetName := range assets {
				files = append(files, map[string]string{"name": assetName, "browser_download_url": githubSrv.URL + "/" + assetName})
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"tag_name": "v2.0.0", "body": "### Added\n- Big release.\n", "assets": files})
		case "/releases":
			_ = json.NewEncoder(w).Encode([]map[string]any{
				{
					"tag_name":     "v2.0.0",
					"draft":        false,
					"prerelease":   false,
					"published_at": "2026-12-08T10:00:00Z",
					"html_url":     "https://github.com/lucasskywalker64/anilist-arr-sync/releases/tag/v2.0.0",
					"body":         "### Added\n- Big release.\n",
				},
				{
					"tag_name":     "v1.0.1",
					"draft":        false,
					"prerelease":   false,
					"published_at": "2026-11-27T17:27:50Z",
					"html_url":     "https://github.com/lucasskywalker64/anilist-arr-sync/releases/tag/v1.0.1",
					"body":         "### Added\n- Initial release.\n",
				},
			})
		default:
			_, _ = w.Write(assets[strings.TrimPrefix(r.URL.Path, "/")])
		}
	}))
	defer githubSrv.Close()

	dir := t.TempDir()
	db, err := storage.Open(filepath.Join(dir, "sync.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = db.Close() }()

	cfg := config.NewDefault()
	cfg.APIKey = "fixture-api-key"
	s := NewServer(cfg, "", db, nil, nil)
	now := time.Date(2026, 12, 8, 12, 0, 0, 0, time.UTC)
	s.updateStatusNow = func() time.Time { return now }

	staging := filepath.Join(dir, "staging")
	if err := os.MkdirAll(staging, 0700); err != nil {
		t.Fatal(err)
	}
	e := &updater.Engine{
		DB:         db,
		Client:     githubSrv.Client(),
		APIBase:    githubSrv.URL,
		PublicKey:  public.String(),
		Current:    updater.Identity{Version: "v1.0.1"},
		Platform:   "windows",
		Arch:       "amd64",
		Executable: filepath.Join(dir, "app.exe"),
		Staging:    staging,
		Config:     s.Config,
		Container:  func(string) bool { return false },
	}
	s.SetUpdater(e)

	getStatus := func(path string) updater.Status {
		t.Helper()
		req := httptest.NewRequest(http.MethodGet, path, nil)
		req.Header.Set("X-Api-Key", cfg.APIKey)
		rec := httptest.NewRecorder()
		s.Handler().ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("GET %s: %d %s", path, rec.Code, rec.Body.String())
		}
		var st updater.Status
		if err := json.Unmarshal(rec.Body.Bytes(), &st); err != nil {
			t.Fatalf("unmarshal: %v", err)
		}
		return st
	}

	first := getStatus("/api/v1/update/status")
	if !first.CanUpdate || !first.UpdateAvailable || first.LatestVersion != "v2.0.0" || first.ReleaseNotes == "" {
		t.Fatalf("unexpected first BuiltIn status: %+v", first)
	}
	if len(first.Releases) != 2 || !first.Releases[0].Installable || first.Releases[1].Installable {
		t.Fatalf("unexpected installable flags: %+v", first.Releases)
	}
	hitsAfterFirst := githubHits.Load()

	// Create update.lock -> cached status must immediately report blocked with 0 extra GitHub hits.
	lockPath := filepath.Join(staging, "update.lock")
	if err := os.WriteFile(lockPath, []byte("locked"), 0600); err != nil {
		t.Fatal(err)
	}
	locked := getStatus("/api/v1/update/status")
	if githubHits.Load() != hitsAfterFirst {
		t.Fatalf("expected cache hit with update.lock, hits went %d -> %d", hitsAfterFirst, githubHits.Load())
	}
	if locked.CanUpdate || !strings.Contains(locked.Reason, "incomplete recovery") || locked.Releases[0].Installable {
		t.Fatalf("expected update.lock restriction on cached status: %+v", locked)
	}

	// Remove update.lock -> cached status must recover immediately with 0 extra GitHub hits.
	if err := os.Remove(lockPath); err != nil {
		t.Fatal(err)
	}
	unlocked := getStatus("/api/v1/update/status")
	if githubHits.Load() != hitsAfterFirst {
		t.Fatalf("expected cache hit after removing lock, hits went %d -> %d", hitsAfterFirst, githubHits.Load())
	}
	if !unlocked.CanUpdate || unlocked.Reason != "" || !unlocked.Releases[0].Installable {
		t.Fatalf("expected recovered status after removing lock: %+v", unlocked)
	}

	// Failure cooldown inserted into update_history must apply immediately on cached status with 0 extra GitHub hits.
	if err := db.Write(context.Background(), func(ctx context.Context, tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx,
			`INSERT INTO update_history(version,status,rolled_back,error_message,cooldown_until) VALUES(?,?,?,?,?)`,
			"main:v2.0.0:bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb",
			"FAILED",
			true,
			"startup failed",
			time.Now().Add(2*time.Hour).UTC().Format(time.RFC3339Nano),
		)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	cooled := getStatus("/api/v1/update/status")
	if githubHits.Load() != hitsAfterFirst {
		t.Fatalf("expected cache hit with cooldown row, hits went %d -> %d", hitsAfterFirst, githubHits.Load())
	}
	if cooled.CanUpdate || !strings.Contains(cooled.Reason, "24-hour cooldown") || cooled.Releases[0].Installable {
		t.Fatalf("expected 24-hour cooldown on cached status: %+v", cooled)
	}
	if err := db.Write(context.Background(), func(ctx context.Context, tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `DELETE FROM update_history`)
		return err
	}); err != nil {
		t.Fatal(err)
	}

	// Pending restart must also apply immediately on cached status with 0 extra GitHub hits.
	putReq := httptest.NewRequest(http.MethodPut, "/api/v1/config", strings.NewReader(`{"port":8181}`))
	putReq.Header.Set("X-Api-Key", cfg.APIKey)
	putRec := httptest.NewRecorder()
	s.Handler().ServeHTTP(putRec, putReq)
	if putRec.Code != http.StatusOK {
		t.Fatalf("PUT config: %d %s", putRec.Code, putRec.Body.String())
	}
	restartStatus := getStatus("/api/v1/update/status")
	if githubHits.Load() != hitsAfterFirst {
		t.Fatalf("expected cache hit after pending restart, hits went %d -> %d", hitsAfterFirst, githubHits.Load())
	}
	if restartStatus.CanUpdate || !strings.Contains(restartStatus.Reason, "restart") || restartStatus.Releases[0].Installable {
		t.Fatalf("expected restart restriction on cached status: %+v", restartStatus)
	}
}

func TestUpdateStatusAPI_MissingPublicKeyDoesNotCacheTransientStagingLock(t *testing.T) {
	githubSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_ = json.NewEncoder(w).Encode([]map[string]any{
			{
				"tag_name":     "v1.0.1",
				"draft":        false,
				"prerelease":   false,
				"published_at": "2026-11-27T17:27:50Z",
				"body":         "### Added\n- Initial release.\n",
			},
		})
	}))
	defer githubSrv.Close()

	dir := t.TempDir()
	staging := filepath.Join(dir, "staging")
	if err := os.MkdirAll(staging, 0700); err != nil {
		t.Fatal(err)
	}
	lockPath := filepath.Join(staging, "update.lock")
	if err := os.WriteFile(lockPath, []byte("locked"), 0600); err != nil {
		t.Fatal(err)
	}

	cfg := config.NewDefault()
	cfg.APIKey = "fixture-api-key"
	s := NewServer(cfg, "", nil, nil, nil)
	s.SetUpdater(&updater.Engine{
		Client:     githubSrv.Client(),
		APIBase:    githubSrv.URL,
		PublicKey:  "",
		Current:    updater.Identity{Version: "dev"},
		Executable: filepath.Join(dir, "app"),
		Staging:    staging,
		Config:     s.Config,
		Container:  func(string) bool { return false },
	})

	getStatus := func() updater.Status {
		t.Helper()
		req := httptest.NewRequest(http.MethodGet, "/api/v1/update/status", nil)
		req.Header.Set("X-Api-Key", cfg.APIKey)
		rec := httptest.NewRecorder()
		s.Handler().ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("GET status: %d %s", rec.Code, rec.Body.String())
		}
		var st updater.Status
		if err := json.Unmarshal(rec.Body.Bytes(), &st); err != nil {
			t.Fatal(err)
		}
		return st
	}

	locked := getStatus()
	if !strings.Contains(locked.Reason, "incomplete recovery") {
		t.Fatalf("expected staging lock reason, got %q", locked.Reason)
	}
	if err := os.Remove(lockPath); err != nil {
		t.Fatal(err)
	}
	unlocked := getStatus()
	if !strings.Contains(unlocked.Reason, "trusted Minisign public key") {
		t.Fatalf("stale staging lock remained cached after lock removal: %q", unlocked.Reason)
	}
}

func TestDecorateReleaseFlags_DoesNotMarkOlderReleaseLatestOrInstallable(t *testing.T) {
	st := updater.Status{
		CurrentVersion: "v1.0.1",
		LatestVersion:  "v2.0.0",
		CanUpdate:      true,
		Releases: []updater.ReleaseEntry{
			{Version: "v1.0.1", Branch: "main"},
		},
	}
	decorateReleaseFlags(&st)
	if !st.Releases[0].Installed || st.Releases[0].Latest || st.Releases[0].Installable {
		t.Fatalf("older release was wrongly marked latest/installable: %+v", st.Releases[0])
	}
}
