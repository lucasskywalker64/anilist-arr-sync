package server

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/lucasskywalker64/anilist-arr-sync/internal/anilist"
	"github.com/lucasskywalker64/anilist-arr-sync/internal/config"
)

func onboardingRequest(s *Server, method, path, payload, key string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(method, path, strings.NewReader(payload))
	req.Header.Set("X-Api-Key", key)
	res := httptest.NewRecorder()
	s.Handler().ServeHTTP(res, req)
	return res
}

func TestOnboardingConnectionTests(t *testing.T) {
	cfg := config.NewDefault()
	cfg.APIKey = "admin-key"
	cfg.SonarrURL, cfg.SonarrAPIKey = "http://sonarr/arr", "saved-key"
	srv := NewServer(cfg, "", nil, nil, nil)
	var requests []string
	srv.SetOutboundHTTPClient(&http.Client{Transport: syncTransportFunc(func(req *http.Request) (*http.Response, error) {
		requests = append(requests, req.Method+" "+req.URL.Path)
		status, body := http.StatusOK, ""
		if req.URL.Host == "graphql.anilist.co" {
			var query struct {
				Variables map[string]string
			}
			if err := json.NewDecoder(req.Body).Decode(&query); err != nil {
				t.Fatal(err)
			}
			switch query.Variables["username"] {
			case "viewer":
				body = `{"data":{"User":{"name":"Viewer","avatar":{"large":"https://avatar.example/viewer.jpg"},"statistics":{"anime":{"count":42},"manga":{"count":5}}}}}`
			case "missing":
				status, body = http.StatusNotFound, `{"errors":[{"message":"Not Found.","status":404}]}`
			default:
				t.Fatalf("unexpected AniList username: %v", query.Variables)
			}
		} else if key := req.Header.Get("X-Api-Key"); key != "unsaved-key" && key != "saved-key" {
			status, body = http.StatusUnauthorized, `{"message":"invalid key"}`
		} else {
			switch strings.TrimPrefix(req.URL.Path, "/arr") {
			case "/api/v3/system/status":
				body = `{"appName":"` + req.URL.Host + `"}`
			case "/api/v3/qualityprofile":
				body = `[{"id":7,"name":"HD"}]`
			case "/api/v3/rootfolder":
				body = `[{"id":2,"path":"/media"}]`
			default:
				t.Fatalf("unexpected Servarr path %s", req.URL.Path)
			}
		}
		return &http.Response{StatusCode: status, Body: io.NopCloser(strings.NewReader(body))}, nil
	})})
	for _, tc := range []struct {
		name, endpoint, payload, apiKey, contains string
		status                                    int
		calls                                     int
	}{
		{"AniList profile", "anilist", `{"username":" viewer "}`, cfg.APIKey, `"animeCount":42`, 200, 1},
		{"AniList missing", "anilist", `{"username":"missing"}`, cfg.APIKey, `not found`, 404, 1},
		{"AniList empty", "anilist", `{"username":" "}`, cfg.APIKey, `required`, 400, 0},
		{"AniList unauthenticated", "anilist", `{"username":"viewer"}`, "", `unauthorized`, 401, 0},
		{"Sonarr subpath", "servarr", `{"type":"sonarr","baseUrl":"http://sonarr/arr","apiKey":"unsaved-key"}`, cfg.APIKey, `"qualityProfiles":[{"id":7,"name":"HD"}],"rootFolders":[{"id":2,"path":"/media"}]`, 200, 3},
		{"Radarr", "servarr", `{"type":"radarr","baseUrl":"http://radarr","apiKey":"unsaved-key"}`, cfg.APIKey, `"rootFolders":[{"id":2,"path":"/media"}]`, 200, 3},
		{"Wrong service", "servarr", `{"type":"radarr","baseUrl":"http://sonarr","apiKey":"unsaved-key"}`, cfg.APIKey, `Radarr`, 400, 1},
		{"Invalid key", "servarr", `{"type":"sonarr","baseUrl":"http://sonarr","apiKey":"wrong"}`, cfg.APIKey, `401`, 400, 1},
		{"Saved key", "servarr", `{"type":"sonarr","baseUrl":"http://sonarr/arr/","apiKey":""}`, cfg.APIKey, `"qualityProfiles"`, 200, 3},
		{"Saved key with different URL", "servarr", `{"type":"sonarr","baseUrl":"http://radarr","apiKey":""}`, cfg.APIKey, `required`, 400, 0},
		{"Servarr unauthenticated", "servarr", `{"type":"sonarr","baseUrl":"http://sonarr","apiKey":"unsaved-key"}`, "", `unauthorized`, 401, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			requests = nil
			res := onboardingRequest(srv, "POST", "/api/v1/"+tc.endpoint+"/test", tc.payload, tc.apiKey)
			if res.Code != tc.status || !strings.Contains(res.Body.String(), tc.contains) || len(requests) != tc.calls {
				t.Fatalf("got %d %s, outbound requests %v", res.Code, res.Body, requests)
			}
		})
	}
	if cfg.AniListUsername != "" || cfg.SonarrAPIKey != "saved-key" || cfg.RadarrURL != "" {
		t.Fatal("pre-flight tests changed config")
	}
}

func TestServarrOptionsCache(t *testing.T) {
	cfg := config.NewDefault()
	cfg.APIKey = "admin-key"
	cfg.AuthenticationRequired = "Enabled"
	cfg.SonarrURL, cfg.SonarrAPIKey = "http://sonarr", "saved-sonarr-key"
	cfg.RadarrURL, cfg.RadarrAPIKey = "", ""
	path := filepath.Join(t.TempDir(), "config.xml")
	if err := config.Save(path, cfg); err != nil {
		t.Fatal(err)
	}

	srv := NewServer(cfg, path, nil, nil, nil)
	now := time.Date(2026, 12, 4, 18, 0, 0, 0, time.UTC)
	srv.servarrOptionsNow = func() time.Time { return now }

	profileName := "HD"
	failSonarr := false
	var calls int
	srv.SetOutboundHTTPClient(&http.Client{Transport: syncTransportFunc(func(req *http.Request) (*http.Response, error) {
		calls++
		if failSonarr {
			return &http.Response{StatusCode: http.StatusInternalServerError, Body: io.NopCloser(strings.NewReader("boom"))}, nil
		}
		var body string
		switch req.URL.Path {
		case "/api/v3/system/status":
			body = `{"appName":"Sonarr"}`
		case "/api/v3/qualityprofile":
			body = `[{"id":7,"name":"` + profileName + `"}]`
		case "/api/v3/rootfolder":
			body = `[{"id":2,"path":"/tv"}]`
		default:
			t.Fatalf("unexpected path %s", req.URL.Path)
		}
		return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(body))}, nil
	})})

	// Unauthenticated, invalid type, and unconfigured service
	if res := onboardingRequest(srv, "GET", "/api/v1/servarr/sonarr/options", "", ""); res.Code != http.StatusUnauthorized {
		t.Fatalf("unauthenticated: got %d, want 401", res.Code)
	}
	if res := onboardingRequest(srv, "GET", "/api/v1/servarr/lidarr/options", "", cfg.APIKey); res.Code != http.StatusBadRequest {
		t.Fatalf("invalid type: got %d, want 400", res.Code)
	}
	if res := onboardingRequest(srv, "GET", "/api/v1/servarr/radarr/options", "", cfg.APIKey); res.Code != http.StatusBadRequest {
		t.Fatalf("unconfigured radarr: got %d, want 400", res.Code)
	}
	if calls != 0 {
		t.Fatalf("expected 0 outbound calls for rejected requests, got %d", calls)
	}

	// First GET populates the cache
	res := onboardingRequest(srv, "GET", "/api/v1/servarr/sonarr/options", "", cfg.APIKey)
	if res.Code != http.StatusOK || !strings.Contains(res.Body.String(), `"name":"HD"`) || calls != 3 {
		t.Fatalf("first fetch: code=%d calls=%d body=%s", res.Code, calls, res.Body.String())
	}

	// Second GET within 15m TTL serves cached response without outbound requests
	profileName = "UHD"
	now = now.Add(14 * time.Minute)
	res = onboardingRequest(srv, "GET", "/api/v1/servarr/sonarr/options", "", cfg.APIKey)
	if res.Code != http.StatusOK || !strings.Contains(res.Body.String(), `"name":"HD"`) || calls != 3 {
		t.Fatalf("cached fetch: code=%d calls=%d body=%s", res.Code, calls, res.Body.String())
	}

	// ?refresh=true bypasses cache and updates it
	res = onboardingRequest(srv, "GET", "/api/v1/servarr/sonarr/options?refresh=true", "", cfg.APIKey)
	if res.Code != http.StatusOK || !strings.Contains(res.Body.String(), `"name":"UHD"`) || calls != 6 {
		t.Fatalf("refresh fetch: code=%d calls=%d body=%s", res.Code, calls, res.Body.String())
	}

	// TTL expiry triggers fresh fetch
	profileName = "Remux"
	now = now.Add(16 * time.Minute)
	res = onboardingRequest(srv, "GET", "/api/v1/servarr/sonarr/options", "", cfg.APIKey)
	if res.Code != http.StatusOK || !strings.Contains(res.Body.String(), `"name":"Remux"`) || calls != 9 {
		t.Fatalf("expired fetch: code=%d calls=%d body=%s", res.Code, calls, res.Body.String())
	}

	// Failed ?refresh=true evicts stale cache entry
	failSonarr = true
	res = onboardingRequest(srv, "GET", "/api/v1/servarr/sonarr/options?refresh=true", "", cfg.APIKey)
	if res.Code != http.StatusBadRequest {
		t.Fatalf("failed refresh: code=%d body=%s", res.Code, res.Body.String())
	}
	failSonarr = false
	profileName = "Recovered"
	prevCalls := calls
	res = onboardingRequest(srv, "GET", "/api/v1/servarr/sonarr/options", "", cfg.APIKey)
	if res.Code != http.StatusOK || !strings.Contains(res.Body.String(), `"name":"Recovered"`) || calls != prevCalls+3 {
		t.Fatalf("post-failure fetch should not serve evicted cache: code=%d calls=%d body=%s", res.Code, calls, res.Body.String())
	}

	// Updating Sonarr URL/API key via PUT /api/v1/config invalidates the cache
	profileName = "UpdatedConn"
	putRes := onboardingRequest(srv, "PUT", "/api/v1/config", `{"sonarrApiKey":"new-sonarr-key"}`, cfg.APIKey)
	if putRes.Code != http.StatusOK {
		t.Fatalf("PUT /api/v1/config: code=%d body=%s", putRes.Code, putRes.Body.String())
	}
	prevCalls = calls
	res = onboardingRequest(srv, "GET", "/api/v1/servarr/sonarr/options", "", cfg.APIKey)
	if res.Code != http.StatusOK || !strings.Contains(res.Body.String(), `"name":"UpdatedConn"`) || calls != prevCalls+3 {
		t.Fatalf("post-config-update fetch should bypass invalidated cache: code=%d calls=%d body=%s", res.Code, calls, res.Body.String())
	}
}

func TestServarrOptionsCache_OutOfOrderFetchDoesNotOverwriteRefresh(t *testing.T) {
	cfg := config.NewDefault()
	cfg.APIKey = "admin-key"
	cfg.SonarrURL, cfg.SonarrAPIKey = "http://sonarr", "saved-sonarr-key"
	srv := NewServer(cfg, "", nil, nil, nil)

	firstStarted := make(chan struct{})
	releaseFirst := make(chan struct{})
	var firstQualitySeen bool
	var mu sync.Mutex

	srv.SetOutboundHTTPClient(&http.Client{Transport: syncTransportFunc(func(req *http.Request) (*http.Response, error) {
		var body string
		switch req.URL.Path {
		case "/api/v3/system/status":
			body = `{"appName":"Sonarr"}`
		case "/api/v3/qualityprofile":
			mu.Lock()
			isFirst := !firstQualitySeen
			if isFirst {
				firstQualitySeen = true
			}
			mu.Unlock()
			if isFirst {
				close(firstStarted)
				<-releaseFirst
				body = `[{"id":7,"name":"Stale"}]`
			} else {
				body = `[{"id":7,"name":"Refreshed"}]`
			}
		case "/api/v3/rootfolder":
			body = `[{"id":2,"path":"/tv"}]`
		default:
			t.Fatalf("unexpected path %s", req.URL.Path)
		}
		return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(body))}, nil
	})})

	firstDone := make(chan *httptest.ResponseRecorder, 1)
	go func() {
		firstDone <- onboardingRequest(srv, "GET", "/api/v1/servarr/sonarr/options", "", cfg.APIKey)
	}()

	<-firstStarted
	refreshRes := onboardingRequest(srv, "GET", "/api/v1/servarr/sonarr/options?refresh=true", "", cfg.APIKey)
	if refreshRes.Code != http.StatusOK || !strings.Contains(refreshRes.Body.String(), `"name":"Refreshed"`) {
		t.Fatalf("refresh request failed: code=%d body=%s", refreshRes.Code, refreshRes.Body.String())
	}

	close(releaseFirst)
	firstRes := <-firstDone
	if firstRes.Code != http.StatusOK {
		t.Fatalf("first request failed: code=%d body=%s", firstRes.Code, firstRes.Body.String())
	}

	cachedRes := onboardingRequest(srv, "GET", "/api/v1/servarr/sonarr/options", "", cfg.APIKey)
	if cachedRes.Code != http.StatusOK || !strings.Contains(cachedRes.Body.String(), `"name":"Refreshed"`) {
		t.Fatalf("stale out-of-order fetch overwrote refreshed cache: code=%d body=%s", cachedRes.Code, cachedRes.Body.String())
	}
}

func TestOnboardingConfig(t *testing.T) {
	cfg := config.NewDefault()
	cfg.APIKey = "admin-key"
	path := filepath.Join(t.TempDir(), "config.xml")
	srv := NewServer(cfg, path, nil, nil, nil)
	assertState := func(required, completed bool) {
		t.Helper()
		res := onboardingRequest(srv, "GET", "/api/v1/auth/user", "", cfg.APIKey)
		var body map[string]json.RawMessage
		if err := json.Unmarshal(res.Body.Bytes(), &body); err != nil || res.Code != http.StatusOK {
			t.Fatalf("auth/user: %d %s", res.Code, res.Body)
		}
		for field, expected := range map[string]bool{"onboardingRequired": required, "wizardCompleted": completed} {
			var actual bool
			if err := json.Unmarshal(body[field], &actual); err != nil || actual != expected {
				t.Fatalf("%s: got %s, want %t", field, body[field], expected)
			}
		}
	}
	assertState(true, false)
	update := func(payload string) *httptest.ResponseRecorder {
		return onboardingRequest(srv, "PUT", "/api/v1/config", payload, cfg.APIKey)
	}
	if res := update(`{"aniListUsername":"viewer"}`); res.Code != http.StatusOK {
		t.Fatalf("partial configuration: %d %s", res.Code, res.Body)
	}
	assertState(true, false)
	if res := update(`{"sonarrUrl":"http://sonarr:8989"}`); res.Code != http.StatusOK {
		t.Fatalf("legacy configuration: %d %s", res.Code, res.Body)
	}
	assertState(false, false)
	if res := update(`{"wizardCompleted":true}`); res.Code != http.StatusBadRequest {
		t.Fatalf("incomplete setup: %d %s", res.Code, res.Body)
	}
	for _, invalidHours := range []string{"0", "3.5"} {
		if res := update(`{"wizardCompleted":true,"sonarrApiKey":"sonarr-secret","sonarrRootFolderPath":"/anime","syncIntervalHours":` + invalidHours + `}`); res.Code != http.StatusBadRequest {
			t.Fatalf("invalid completion with interval %s: %d %s", invalidHours, res.Code, res.Body)
		}
	}
	assertState(false, false)
	const setup = `{
		"wizardCompleted":true,"sonarrApiKey":"sonarr-secret","sonarrQualityProfileId":7,"sonarrRootFolderPath":"/anime","sonarrMonitorOnAdd":false,
		"radarrUrl":"http://radarr:7878","radarrApiKey":"radarr-secret","radarrQualityProfileId":11,"radarrRootFolderPath":"/movies","radarrMonitorOnAdd":false,
		"sonarrSearchOnAdd":true,"radarrSearchOnAdd":true,"syncIntervalHours":8
	}`
	for _, tc := range []struct {
		key   string
		value string
	}{
		{"SYNC__INTERVALHOURS", "12"},
		{"SONARR__SEARCHONADD", "false"},
		{"RADARR__SEARCHONADD", "false"},
		{"SONARR__QUALITYPROFILEOVERRIDES__CN", "4"},
		{"RADARR__QUALITYPROFILEOVERRIDES__KR", "6"},
	} {
		t.Run("conflicting environment override/"+tc.key, func(t *testing.T) {
			t.Setenv("ANILIST_SYNC__"+tc.key, tc.value)
			if res := update(setup); res.Code != http.StatusBadRequest || !strings.Contains(res.Body.String(), "environment variables override") {
				t.Fatalf("setup under a conflicting environment override: %d %s", res.Code, res.Body)
			}
		})
	}
	assertState(false, false)
	res := update(setup)
	if res.Code != http.StatusOK || !strings.Contains(res.Body.String(), `"restartRequired":false`) {
		t.Fatalf("finish setup: %d %s", res.Code, res.Body)
	}
	assertState(false, true)
	saved, err := config.Load(path, nil)
	if err != nil {
		t.Fatal(err)
	}
	if !saved.WizardCompleted || saved.SonarrQualityProfileID != 7 || saved.SonarrRootFolderPath != "/anime" || saved.SonarrMonitorOnAdd ||
		saved.RadarrMonitorOnAdd || !saved.SonarrSearchOnAdd || !saved.RadarrSearchOnAdd || saved.SyncIntervalHours != 8 {
		t.Fatalf("onboarding fields did not persist")
	}
	loaded := onboardingRequest(srv, "GET", "/api/v1/config", "", cfg.APIKey)
	if !strings.Contains(loaded.Body.String(), `"radarrMonitorOnAdd":false`) {
		t.Fatalf("GET /config did not return the saved Radarr monitor preference: %s", loaded.Body)
	}
	if !strings.Contains(loaded.Body.String(), `"sonarrApiKey":"******"`) || strings.Contains(loaded.Body.String(), "sonarr-secret") {
		t.Fatalf("GET /config did not mask the Sonarr key: %s", loaded.Body)
	}
}

func TestAniListTestEndpoint_ReusesSharedClientAndMapsErrors(t *testing.T) {
	t.Run("429_returns_429_fast_and_shares_cooldown", func(t *testing.T) {
		var calls atomic.Int32
		upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			calls.Add(1)
			w.Header().Set("Retry-After", "45")
			w.WriteHeader(http.StatusTooManyRequests)
		}))
		defer upstream.Close()

		cfg := config.NewDefault()
		cfg.APIKey = "admin-key"
		srv := NewServer(cfg, "", nil, nil, nil)
		shared := anilist.NewClient(upstream.URL, anilist.WithRateLimit(60000))
		srv.SetAniListClient(shared)

		start := time.Now()
		res := onboardingRequest(srv, "POST", "/api/v1/anilist/test", `{"username":"viewer"}`, cfg.APIKey)
		if time.Since(start) > 2*time.Second {
			t.Fatalf("expected fast 429 fail-fast, took %v", time.Since(start))
		}
		if res.Code != http.StatusTooManyRequests {
			t.Fatalf("status = %d, want 429 (body: %s)", res.Code, res.Body.String())
		}
		if res.Header().Get("Retry-After") == "" {
			t.Fatalf("expected Retry-After header on 429 response")
		}
		if !strings.Contains(strings.ToLower(res.Body.String()), "rate") {
			t.Fatalf("expected rate-limit error message, got %s", res.Body.String())
		}

		// Second call should reuse the same shared client cooldown without hitting upstream again.
		res2 := onboardingRequest(srv, "POST", "/api/v1/anilist/test", `{"username":"viewer"}`, cfg.APIKey)
		if res2.Code != http.StatusTooManyRequests {
			t.Fatalf("second status = %d, want 429 (body: %s)", res2.Code, res2.Body.String())
		}
		if calls.Load() != 1 {
			t.Fatalf("expected 1 upstream call via shared client cooldown, got %d", calls.Load())
		}
	})

	t.Run("403_outage_maps_to_503_with_message", func(t *testing.T) {
		upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusForbidden)
			_, _ = w.Write([]byte(`{"errors":[{"message":"The AniList API has been temporarily disabled.","status":403}]}`))
		}))
		defer upstream.Close()

		cfg := config.NewDefault()
		cfg.APIKey = "admin-key"
		srv := NewServer(cfg, "", nil, nil, nil)
		srv.SetAniListClient(anilist.NewClient(upstream.URL, anilist.WithRateLimit(60000)))

		res := onboardingRequest(srv, "POST", "/api/v1/anilist/test", `{"username":"viewer"}`, cfg.APIKey)
		if res.Code != http.StatusServiceUnavailable {
			t.Fatalf("status = %d, want 503 (body: %s)", res.Code, res.Body.String())
		}
		if !strings.Contains(res.Body.String(), "temporarily disabled") {
			t.Fatalf("expected outage message in body, got %s", res.Body.String())
		}
	})

	t.Run("502_maps_to_503", func(t *testing.T) {
		upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(http.StatusBadGateway)
			_, _ = w.Write([]byte("<html>Bad Gateway</html>"))
		}))
		defer upstream.Close()

		cfg := config.NewDefault()
		cfg.APIKey = "admin-key"
		srv := NewServer(cfg, "", nil, nil, nil)
		srv.SetAniListClient(anilist.NewClient(upstream.URL, anilist.WithRateLimit(60000), anilist.WithMaxRetries(0)))

		res := onboardingRequest(srv, "POST", "/api/v1/anilist/test", `{"username":"viewer"}`, cfg.APIKey)
		if res.Code != http.StatusServiceUnavailable {
			t.Fatalf("status = %d, want 503 (body: %s)", res.Code, res.Body.String())
		}
	})
}
