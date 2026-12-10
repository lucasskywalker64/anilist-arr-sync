package updater

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"
)

func TestParseReleaseBody_StableKeepAChangelog(t *testing.T) {
	raw := "Initial stable release of AniList-Arr-Sync.\r\n\r\n" +
		"### Added\r\n\r\n" +
		"- AniList synchronization to Sonarr and Radarr with\r\n" +
		"  one-shot `--sync` CLI mode.\r\n" +
		"- Reverse-proxy (`UrlBase`, `TrustedNetworks`) support.\r\n\r\n" +
		"### Fixed\r\n" +
		"- Prevent duplicate sync triggers.\r\n\r\n" +
		"---\r\n\r\n" +
		"AniList-Arr-Sync v1.0.1 from commit 1111111111111111111111111111111111111111. Final checksums are Minisign-signed.\r\n\r\n" +
		"License: AGPL-3.0-only. No warranty.\r\n"

	summary, sections, compareURL := ParseReleaseBody(raw)
	if summary != "Initial stable release of AniList-Arr-Sync." {
		t.Fatalf("summary = %q", summary)
	}
	if compareURL != "" {
		t.Fatalf("compareURL = %q, want empty", compareURL)
	}
	if len(sections) != 2 {
		t.Fatalf("sections len = %d, want 2: %+v", len(sections), sections)
	}
	if sections[0].Title != "Added" || len(sections[0].Items) != 2 {
		t.Fatalf("section[0] = %+v", sections[0])
	}
	wantFirst := "AniList synchronization to Sonarr and Radarr with one-shot `--sync` CLI mode."
	if sections[0].Items[0].Text != wantFirst {
		t.Fatalf("item[0] = %q, want %q", sections[0].Items[0].Text, wantFirst)
	}
	if sections[1].Title != "Fixed" || len(sections[1].Items) != 1 || sections[1].Items[0].Text != "Prevent duplicate sync triggers." {
		t.Fatalf("section[1] = %+v", sections[1])
	}
}

func TestParseReleaseBody_PreservesEarlierHorizontalRuleBeforeFooter(t *testing.T) {
	raw := "### Added\n" +
		"- First item.\n\n" +
		"---\n\n" +
		"### Fixed\n" +
		"- Must not be truncated by earlier separator.\n\n" +
		"---\n\n" +
		"AniList-Arr-Sync v1.0.2 from commit 2222222222222222222222222222222222222222. Final checksums are Minisign-signed.\n\n" +
		"License: AGPL-3.0-only. No warranty.\n"

	_, sections, _ := ParseReleaseBody(raw)
	if len(sections) != 2 || sections[0].Title != "Added" || sections[1].Title != "Fixed" {
		t.Fatalf("sections = %+v, want Added and Fixed preserved", sections)
	}
	if len(sections[1].Items) != 1 || sections[1].Items[0].Text != "Must not be truncated by earlier separator." {
		t.Fatalf("fixed section = %+v", sections[1])
	}
}

func TestParseReleaseBody_PrereleaseGenerateNotes(t *testing.T) {
	raw := "## What's Changed\n" +
		"* feat(web): group sync cleanup policy by @lucasskywalker64 in https://github.com/lucasskywalker64/anilist-arr-sync/pull/115\n" +
		"* fix(updater): handle `update.lock` cleanly by @contributor-1 in https://github.com/lucasskywalker64/anilist-arr-sync/pull/118\n" +
		"* chore(deps): bump svelte from 5.57.2 to 5.57.3 by @dependabot[bot] in https://github.com/lucasskywalker64/anilist-arr-sync/pull/120\n" +
		"* chore: manual note without PR link\n\n\n" +
		"**Full Changelog**: https://github.com/lucasskywalker64/anilist-arr-sync/compare/v1.1.0-rc.1...v1.1.0-rc.2\n\n" +
		"---\n\n" +
		"AniList-Arr-Sync v1.1.0-rc.2 from commit aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa. Windows artifacts omit Authenticode signatures for this release. Final checksums are Minisign-signed.\n\n" +
		"License: AGPL-3.0-only. No warranty.\n"

	summary, sections, compareURL := ParseReleaseBody(raw)
	if summary != "" {
		t.Fatalf("summary = %q, want empty", summary)
	}
	wantCompare := "https://github.com/lucasskywalker64/anilist-arr-sync/compare/v1.1.0-rc.1...v1.1.0-rc.2"
	if compareURL != wantCompare {
		t.Fatalf("compareURL = %q, want %q", compareURL, wantCompare)
	}
	if len(sections) != 1 || sections[0].Title != "What's Changed" || len(sections[0].Items) != 4 {
		t.Fatalf("sections = %+v", sections)
	}
	got0 := sections[0].Items[0]
	if got0.Text != "feat(web): group sync cleanup policy" || got0.PRNumber != 115 || got0.PRURL != "https://github.com/lucasskywalker64/anilist-arr-sync/pull/115" {
		t.Fatalf("item[0] = %+v", got0)
	}
	got1 := sections[0].Items[1]
	if got1.Text != "fix(updater): handle `update.lock` cleanly" || got1.PRNumber != 118 || got1.PRURL != "https://github.com/lucasskywalker64/anilist-arr-sync/pull/118" {
		t.Fatalf("item[1] = %+v", got1)
	}
	got2 := sections[0].Items[2]
	if got2.Text != "chore(deps): bump svelte from 5.57.2 to 5.57.3" || got2.PRNumber != 120 || got2.PRURL != "https://github.com/lucasskywalker64/anilist-arr-sync/pull/120" {
		t.Fatalf("item[2] = %+v", got2)
	}
	got3 := sections[0].Items[3]
	if got3.Text != "chore: manual note without PR link" || got3.PRNumber != 0 || got3.PRURL != "" {
		t.Fatalf("item[3] = %+v", got3)
	}
}

func TestEmbeddedReleases_ParsesRepoChangelog(t *testing.T) {
	entries := EmbeddedReleases()
	if len(entries) == 0 {
		t.Fatal("expected at least one embedded release")
	}
	var found *ReleaseEntry
	for i := range entries {
		if entries[i].Version == "v1.0.1" {
			found = &entries[i]
			break
		}
	}
	if found == nil {
		t.Fatalf("v1.0.1 missing from embedded releases: %+v", entries)
	}
	if found.Branch != "main" {
		t.Fatalf("branch = %q, want main", found.Branch)
	}
	if found.ReleaseDate != "2026-11-27T00:00:00Z" {
		t.Fatalf("releaseDate = %q, want 2026-11-27T00:00:00Z", found.ReleaseDate)
	}
	if found.URL != "https://github.com/lucasskywalker64/anilist-arr-sync/releases/tag/v1.0.1" {
		t.Fatalf("url = %q", found.URL)
	}
	if !strings.Contains(found.Summary, "Initial stable release") {
		t.Fatalf("summary = %q", found.Summary)
	}
	if len(found.Sections) == 0 || found.Sections[0].Title != "Added" || len(found.Sections[0].Items) < 5 {
		t.Fatalf("sections = %+v", found.Sections)
	}
	for _, item := range found.Sections[0].Items {
		if strings.Contains(item.Text, "\n") {
			t.Fatalf("wrapped bullet was not unwrapped: %q", item.Text)
		}
	}
}

func TestEngineFetchReleases_FiltersAndSortsBySemVer(t *testing.T) {
	var headerMu sync.Mutex
	var gotPath, gotAccept, gotUA string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		headerMu.Lock()
		gotPath = r.URL.RequestURI()
		gotAccept = r.Header.Get("Accept")
		gotUA = r.Header.Get("User-Agent")
		headerMu.Unlock()
		payload := []map[string]any{
			{
				"tag_name":     "v1.0.2",
				"draft":        false,
				"prerelease":   false,
				"published_at": "2026-12-06T12:00:00Z",
				"html_url":     "https://github.com/example/repo/releases/tag/v1.0.2",
				"body":         "### Fixed\n- Hotfix on main.\n",
			},
			{
				"tag_name":     "v1.1.0-rc.2",
				"draft":        false,
				"prerelease":   true,
				"published_at": "2026-12-05T02:08:37Z",
				"html_url":     "https://github.com/example/repo/releases/tag/v1.1.0-rc.2",
				"body":         "## What's Changed\n* feat: second rc by @dev in https://github.com/example/repo/pull/2\n",
			},
			{
				"tag_name":     "v1.1.0-rc.1",
				"draft":        false,
				"prerelease":   true,
				"published_at": "2026-12-02T23:08:37Z",
				"html_url":     "https://github.com/example/repo/releases/tag/v1.1.0-rc.1",
				"body":         "## What's Changed\n* feat: first rc by @dev in https://github.com/example/repo/pull/1\n",
			},
			{
				"tag_name":     "v1.2.0",
				"draft":        true,
				"prerelease":   false,
				"published_at": "2026-12-07T00:00:00Z",
				"html_url":     "https://github.com/example/repo/releases/tag/v1.2.0",
				"body":         "### Added\n- Draft release should be ignored.\n",
			},
			{
				"tag_name":     "v1.0.1",
				"draft":        false,
				"prerelease":   false,
				"published_at": "2026-11-27T17:27:50Z",
				"html_url":     "https://github.com/example/repo/releases/tag/v1.0.1",
				"body":         "### Added\n- Initial release.\n",
			},
		}
		_ = json.NewEncoder(w).Encode(payload)
	}))
	defer srv.Close()

	e := &Engine{Client: srv.Client(), APIBase: srv.URL, Current: Identity{Version: "v1.0.1"}}

	mainEntries, err := e.FetchReleases(context.Background(), "main")
	if err != nil {
		t.Fatalf("FetchReleases(main): %v", err)
	}
	headerMu.Lock()
	path, accept, ua := gotPath, gotAccept, gotUA
	headerMu.Unlock()
	if path != "/releases?per_page=100" {
		t.Fatalf("path = %q, want /releases?per_page=100", path)
	}
	if accept != "application/vnd.github+json" || !strings.HasPrefix(ua, "anilist-arr-sync/") {
		t.Fatalf("headers: Accept=%q User-Agent=%q", accept, ua)
	}
	if len(mainEntries) != 2 || mainEntries[0].Version != "v1.0.2" || mainEntries[1].Version != "v1.0.1" {
		t.Fatalf("main entries = %+v", mainEntries)
	}
	if mainEntries[0].Branch != "main" || mainEntries[1].Branch != "main" {
		t.Fatalf("main entry branches = %+v", mainEntries)
	}

	devEntries, err := e.FetchReleases(context.Background(), "develop")
	if err != nil {
		t.Fatalf("FetchReleases(develop): %v", err)
	}
	wantOrder := []struct{ ver, branch string }{
		{"v1.1.0-rc.2", "develop"},
		{"v1.1.0-rc.1", "develop"},
		{"v1.0.2", "main"},
		{"v1.0.1", "main"},
	}
	if len(devEntries) != len(wantOrder) {
		t.Fatalf("develop entries len = %d, want %d: %+v", len(devEntries), len(wantOrder), devEntries)
	}
	for i, want := range wantOrder {
		if devEntries[i].Version != want.ver || devEntries[i].Branch != want.branch {
			t.Fatalf("devEntries[%d] = (%s, %s), want (%s, %s)", i, devEntries[i].Version, devEntries[i].Branch, want.ver, want.branch)
		}
	}
}

func TestEngineFetchReleases_CapsAt25EntriesAfterFiltering(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		payload := make([]map[string]any, 0, 60)
		// 30 prereleases + 30 stable releases on a single per_page=100 page
		for i := 1; i <= 30; i++ {
			payload = append(payload, map[string]any{
				"tag_name":     fmt.Sprintf("v2.0.0-rc.%d", i),
				"draft":        false,
				"prerelease":   true,
				"published_at": "2026-12-08T00:00:00Z",
				"body":         "## What's Changed\n* rc\n",
			})
			payload = append(payload, map[string]any{
				"tag_name":     fmt.Sprintf("v1.0.%d", i),
				"draft":        false,
				"prerelease":   false,
				"published_at": "2026-12-07T00:00:00Z",
				"body":         "### Fixed\n- fix\n",
			})
		}
		_ = json.NewEncoder(w).Encode(payload)
	}))
	defer srv.Close()

	e := &Engine{Client: srv.Client(), APIBase: srv.URL, Current: Identity{Version: "v1.0.1"}}
	mainEntries, err := e.FetchReleases(context.Background(), "main")
	if err != nil {
		t.Fatalf("FetchReleases(main): %v", err)
	}
	if len(mainEntries) != 25 || mainEntries[0].Version != "v1.0.30" || mainEntries[24].Version != "v1.0.6" {
		t.Fatalf("mainEntries len=%d first=%s last=%s", len(mainEntries), mainEntries[0].Version, mainEntries[len(mainEntries)-1].Version)
	}
}

func TestEngineFetchReleases_RateLimitAndUnconfiguredErrors(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("X-RateLimit-Remaining", "0")
		w.WriteHeader(http.StatusForbidden)
	}))
	defer srv.Close()

	e := &Engine{Client: srv.Client(), APIBase: srv.URL, Current: Identity{Version: "v1.0.1"}}
	if _, err := e.FetchReleases(context.Background(), "main"); err == nil || !strings.Contains(strings.ToLower(err.Error()), "rate limit") {
		t.Fatalf("expected rate limit error, got %v", err)
	}

	unconfigured := &Engine{}
	if _, err := unconfigured.FetchReleases(context.Background(), "main"); err == nil {
		t.Fatal("expected error for unconfigured engine")
	}
}

func TestFriendlyReleaseFeedError_HidesRawTransportDetails(t *testing.T) {
	cases := []struct {
		name string
		err  error
		want string
	}{
		{"rate limit", ErrRateLimited, "GitHub API rate limit reached. Try again later."},
		{"unconfigured", ErrFeedUnconfigured, "Update checks are not configured for this build."},
		{"invalid json", ErrFeedResponseInvalid, "Received an unreadable release response from GitHub."},
		{"server 502", &httpStatusError{code: http.StatusBadGateway}, "GitHub is temporarily unavailable. Try again later."},
		{"client 404", &httpStatusError{code: http.StatusNotFound}, "GitHub returned an unexpected response (HTTP 404)."},
		{"timeout", context.DeadlineExceeded, "Connection to GitHub timed out. Check your internet connection or proxy settings."},
		{"proxy refused", &url.Error{Op: "Get", URL: "https://api.github.com/repos/example/releases", Err: errors.New("proxyconnect tcp: dial tcp 127.0.0.1:1: connect: connection refused")}, "Could not connect to GitHub. Check your internet connection or proxy settings."},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := FriendlyReleaseFeedError(tc.err)
			if got != tc.want {
				t.Fatalf("got %q, want %q", got, tc.want)
			}
			if strings.Contains(got, "https://") || strings.Contains(got, "dial tcp") || strings.Contains(got, "proxyconnect") {
				t.Fatalf("leaked raw transport detail: %q", got)
			}
		})
	}
}
