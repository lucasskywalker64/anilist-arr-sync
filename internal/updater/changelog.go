package updater

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"regexp"
	"sort"
	"strconv"
	"strings"

	licensing "github.com/lucasskywalker64/anilist-arr-sync"
	"golang.org/x/mod/semver"
)

// ReleaseItem represents a single changelog bullet, with an optional PR link
// extracted from GitHub generate-notes entries.
type ReleaseItem struct {
	Text     string `json:"text"`
	PRNumber int    `json:"prNumber,omitempty"`
	PRURL    string `json:"prUrl,omitempty"`
}

// ReleaseSection represents a categorized group of changelog items.
type ReleaseSection struct {
	Title string        `json:"title"`
	Items []ReleaseItem `json:"items"`
}

// ReleaseEntry represents a published release in the Updates changelog feed.
type ReleaseEntry struct {
	Version     string           `json:"version"`
	Branch      string           `json:"branch"`
	ReleaseDate string           `json:"releaseDate,omitempty"`
	Summary     string           `json:"summary,omitempty"`
	Sections    []ReleaseSection `json:"sections,omitempty"`
	URL         string           `json:"url,omitempty"`
	CompareURL  string           `json:"compareUrl,omitempty"`
	Installed   bool             `json:"installed"`
	Latest      bool             `json:"latest"`
	Installable bool             `json:"installable"`
}

type githubReleaseEntry struct {
	Tag         string `json:"tag_name"`
	Draft       bool   `json:"draft"`
	Prerelease  bool   `json:"prerelease"`
	PublishedAt string `json:"published_at"`
	HTMLURL     string `json:"html_url"`
	Body        string `json:"body"`
}

var (
	changelogHeadingRe = regexp.MustCompile(`^##\s+\[?(v(?:0|[1-9][0-9]*)\.(?:0|[1-9][0-9]*)\.(?:0|[1-9][0-9]*))\]?(?:\s+-\s+(\d{4}-\d{2}-\d{2}))?\s*$`)
	linkRefRe          = regexp.MustCompile(`^\[([^\]]+)\]:\s+(\S+)\s*$`)
	fullChangelogRe    = regexp.MustCompile(`^\*\*Full Changelog\*\*:\s*(\S+)\s*$`)
	prSuffixRe         = regexp.MustCompile(`(?:\s+by\s+@[A-Za-z0-9][A-Za-z0-9-]*(?:\[bot\])?)?\s+in\s+(https://github\.com/[^\s]+/pull/([1-9][0-9]*))\s*$`)
)

// IsNewerVersion reports whether candidate should be treated as an available
// update relative to current, matching Engine.Status semantics.
func IsNewerVersion(current, candidate string) bool {
	if !semver.IsValid(candidate) {
		return false
	}
	return !semver.IsValid(current) || semver.Compare(candidate, current) > 0
}

// ParseReleaseBody parses a single GitHub release body or CHANGELOG.md section
// into an optional intro summary, categorized sections, and optional compare URL.
func ParseReleaseBody(body string) (summary string, sections []ReleaseSection, compareURL string) {
	normalized := strings.ReplaceAll(body, "\r\n", "\n")
	normalized = strings.ReplaceAll(normalized, "\r", "\n")
	lines := stripReleaseFooter(strings.Split(normalized, "\n"))

	var summaryParagraphs []string
	var currentParagraph []string
	flushParagraph := func() {
		if len(currentParagraph) > 0 {
			summaryParagraphs = append(summaryParagraphs, strings.Join(currentParagraph, " "))
			currentParagraph = nil
		}
	}

	sectionIdx := -1
	ensureSection := func(title string) {
		sections = append(sections, ReleaseSection{Title: title})
		sectionIdx = len(sections) - 1
	}

	inBullet := false
	for _, rawLine := range lines {
		trimmed := strings.TrimSpace(rawLine)
		if trimmed == "" {
			if sectionIdx == -1 {
				flushParagraph()
			}
			inBullet = false
			continue
		}
		if linkRefRe.MatchString(trimmed) {
			inBullet = false
			continue
		}
		if m := fullChangelogRe.FindStringSubmatch(trimmed); m != nil {
			if isHTTPURL(m[1]) {
				compareURL = m[1]
			}
			inBullet = false
			continue
		}
		if title, ok := parseSectionHeading(trimmed); ok {
			flushParagraph()
			ensureSection(title)
			inBullet = false
			continue
		}
		if bulletText, ok := parseBulletStart(rawLine); ok {
			flushParagraph()
			if sectionIdx == -1 {
				ensureSection("Changes")
			}
			sections[sectionIdx].Items = append(sections[sectionIdx].Items, ReleaseItem{Text: bulletText})
			inBullet = true
			continue
		}
		if inBullet && sectionIdx >= 0 && len(sections[sectionIdx].Items) > 0 {
			last := &sections[sectionIdx].Items[len(sections[sectionIdx].Items)-1]
			last.Text = strings.TrimSpace(last.Text + " " + trimmed)
			continue
		}
		if sectionIdx == -1 {
			currentParagraph = append(currentParagraph, trimmed)
		}
	}
	flushParagraph()

	cleaned := make([]ReleaseSection, 0, len(sections))
	for _, sec := range sections {
		if len(sec.Items) == 0 {
			continue
		}
		items := make([]ReleaseItem, 0, len(sec.Items))
		for _, item := range sec.Items {
			parsed := parseReleaseItem(item.Text)
			if parsed.Text != "" {
				items = append(items, parsed)
			}
		}
		if len(items) > 0 {
			cleaned = append(cleaned, ReleaseSection{Title: sec.Title, Items: items})
		}
	}
	return strings.Join(summaryParagraphs, "\n\n"), cleaned, compareURL
}

func stripReleaseFooter(lines []string) []string {
	for i := len(lines) - 1; i >= 0; i-- {
		if strings.TrimSpace(lines[i]) != "---" {
			continue
		}
		tail := strings.Join(lines[i+1:], "\n")
		if strings.Contains(tail, "AniList-Arr-Sync ") &&
			(strings.Contains(tail, "from commit ") || strings.Contains(tail, "License: ")) {
			return lines[:i]
		}
	}
	return lines
}

func parseSectionHeading(trimmed string) (string, bool) {
	for _, prefix := range []string{"### ", "## "} {
		if strings.HasPrefix(trimmed, prefix) {
			title := strings.TrimSpace(strings.TrimPrefix(trimmed, prefix))
			if title != "" {
				return title, true
			}
		}
	}
	return "", false
}

func parseBulletStart(rawLine string) (string, bool) {
	// Only top-level bullets start a new item; indented lines continue the prior bullet.
	if strings.HasPrefix(rawLine, "- ") {
		return strings.TrimSpace(rawLine[2:]), true
	}
	if strings.HasPrefix(rawLine, "* ") {
		return strings.TrimSpace(rawLine[2:]), true
	}
	return "", false
}

func parseReleaseItem(text string) ReleaseItem {
	text = strings.TrimSpace(text)
	if m := prSuffixRe.FindStringSubmatchIndex(text); m != nil {
		prURL := text[m[2]:m[3]]
		prNum, err := strconv.Atoi(text[m[4]:m[5]])
		if err == nil && prNum > 0 && isHTTPURL(prURL) {
			cleaned := strings.TrimSpace(text[:m[0]])
			return ReleaseItem{Text: cleaned, PRNumber: prNum, PRURL: prURL}
		}
	}
	return ReleaseItem{Text: text}
}

func isHTTPURL(raw string) bool {
	return strings.HasPrefix(raw, "https://") || strings.HasPrefix(raw, "http://")
}

// ParseChangelog parses a Keep a Changelog markdown document into sorted release entries.
func ParseChangelog(markdown string) []ReleaseEntry {
	normalized := strings.ReplaceAll(markdown, "\r\n", "\n")
	normalized = strings.ReplaceAll(normalized, "\r", "\n")
	lines := strings.Split(normalized, "\n")

	refs := make(map[string]string)
	for _, line := range lines {
		if m := linkRefRe.FindStringSubmatch(strings.TrimSpace(line)); m != nil {
			if isHTTPURL(m[2]) {
				refs[m[1]] = m[2]
			}
		}
	}

	type rawSection struct {
		version string
		date    string
		lines   []string
	}
	var rawSections []rawSection
	currentIdx := -1
	for _, line := range lines {
		trimmed := strings.TrimSpace(line)
		if m := changelogHeadingRe.FindStringSubmatch(trimmed); m != nil {
			rawSections = append(rawSections, rawSection{
				version: m[1],
				date:    m[2],
			})
			currentIdx = len(rawSections) - 1
			continue
		}
		if strings.HasPrefix(trimmed, "## ") {
			currentIdx = -1
			continue
		}
		if currentIdx >= 0 {
			rawSections[currentIdx].lines = append(rawSections[currentIdx].lines, line)
		}
	}

	entries := make([]ReleaseEntry, 0, len(rawSections))
	for _, sec := range rawSections {
		if !semver.IsValid(sec.version) {
			continue
		}
		summary, sections, compareURL := ParseReleaseBody(strings.Join(sec.lines, "\n"))
		url := refs[sec.version]
		if url == "" {
			url = licensing.Repository + "/releases/tag/" + sec.version
		}
		releaseDate := ""
		if sec.date != "" {
			releaseDate = sec.date + "T00:00:00Z"
		}
		entries = append(entries, ReleaseEntry{
			Version:     sec.version,
			Branch:      "main",
			ReleaseDate: releaseDate,
			Summary:     summary,
			Sections:    sections,
			URL:         url,
			CompareURL:  compareURL,
		})
	}
	sortReleaseEntries(entries)
	return entries
}

// EmbeddedReleases parses the binary's embedded CHANGELOG.md as an offline fallback.
func EmbeddedReleases() []ReleaseEntry {
	return ParseChangelog(licensing.Changelog)
}

func sortReleaseEntries(entries []ReleaseEntry) {
	sort.SliceStable(entries, func(i, j int) bool {
		if cmp := semver.Compare(entries[i].Version, entries[j].Version); cmp != 0 {
			return cmp > 0
		}
		return entries[i].ReleaseDate > entries[j].ReleaseDate
	})
}

var (
	// ErrRateLimited indicates GitHub rejected a release feed request due to rate limiting.
	ErrRateLimited = errors.New("GitHub API rate limit exceeded")
	// ErrFeedUnconfigured indicates the updater has no HTTP client or release API base URL.
	ErrFeedUnconfigured = errors.New("release feed is not configured")
	// ErrFeedResponseInvalid indicates GitHub returned an unreadable or oversized release payload.
	ErrFeedResponseInvalid = errors.New("invalid release feed response")
)

type httpStatusError struct {
	code int
}

func (e *httpStatusError) Error() string {
	return fmt.Sprintf("GitHub API returned HTTP %d", e.code)
}

// FriendlyReleaseFeedError maps a release-feed fetch error to a plain,
// user-facing message without exposing raw transport, URL, or socket details.
func FriendlyReleaseFeedError(err error) string {
	if err == nil {
		return ""
	}
	if errors.Is(err, ErrRateLimited) {
		return "GitHub API rate limit reached. Try again later."
	}
	if errors.Is(err, ErrFeedUnconfigured) {
		return "Update checks are not configured for this build."
	}
	if errors.Is(err, ErrFeedResponseInvalid) {
		return "Received an unreadable release response from GitHub."
	}
	var statusErr *httpStatusError
	if errors.As(err, &statusErr) {
		if statusErr.code >= http.StatusInternalServerError {
			return "GitHub is temporarily unavailable. Try again later."
		}
		return fmt.Sprintf("GitHub returned an unexpected response (HTTP %d).", statusErr.code)
	}
	var netErr net.Error
	if errors.Is(err, context.DeadlineExceeded) || (errors.As(err, &netErr) && netErr.Timeout()) {
		return "Connection to GitHub timed out. Check your internet connection or proxy settings."
	}
	var urlErr *url.Error
	var opErr *net.OpError
	if errors.As(err, &urlErr) || errors.As(err, &opErr) {
		return "Could not connect to GitHub. Check your internet connection or proxy settings."
	}
	return "Could not reach GitHub right now. Try again later."
}

// FetchReleases fetches read-only release metadata from GitHub for the selected
// branch without modifying Engine.Status() restrictions.
func (e *Engine) FetchReleases(ctx context.Context, branch string) ([]ReleaseEntry, error) {
	if branch != "main" && branch != "develop" {
		return nil, errors.New("unsupported update branch")
	}
	if e.Client == nil || strings.TrimSpace(e.APIBase) == "" {
		return nil, ErrFeedUnconfigured
	}
	reqURL := strings.TrimRight(e.APIBase, "/") + "/releases?per_page=100"
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, reqURL, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Accept", "application/vnd.github+json")
	uaVersion := e.Current.Version
	if uaVersion == "" {
		uaVersion = "dev"
	}
	req.Header.Set("User-Agent", "anilist-arr-sync/"+uaVersion)

	resp, err := e.Client.Do(req)
	if err != nil {
		return nil, err
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode == http.StatusTooManyRequests ||
		(resp.StatusCode == http.StatusForbidden && resp.Header.Get("X-RateLimit-Remaining") == "0") {
		return nil, fmt.Errorf("%w (HTTP %d)", ErrRateLimited, resp.StatusCode)
	}
	if resp.StatusCode != http.StatusOK {
		return nil, &httpStatusError{code: resp.StatusCode}
	}
	const limit = 16 << 20
	body, err := io.ReadAll(io.LimitReader(resp.Body, limit+1))
	if err != nil {
		return nil, err
	}
	if int64(len(body)) > limit {
		return nil, fmt.Errorf("%w: exceeds size limit", ErrFeedResponseInvalid)
	}
	var raw []githubReleaseEntry
	if err := json.Unmarshal(body, &raw); err != nil {
		return nil, fmt.Errorf("%w: %w", ErrFeedResponseInvalid, err)
	}

	entries := make([]ReleaseEntry, 0, len(raw))
	for _, r := range raw {
		if r.Draft || !semver.IsValid(r.Tag) {
			continue
		}
		entryBranch := ""
		switch branch {
		case "main":
			if !r.Prerelease && stableVersion.MatchString(r.Tag) {
				entryBranch = "main"
			}
		case "develop":
			if r.Prerelease && prereleaseVersion.MatchString(r.Tag) {
				entryBranch = "develop"
			} else if !r.Prerelease && stableVersion.MatchString(r.Tag) {
				entryBranch = "main"
			}
		}
		if entryBranch == "" {
			continue
		}
		summary, sections, compareURL := ParseReleaseBody(r.Body)
		entryURL := r.HTMLURL
		if !isHTTPURL(entryURL) {
			entryURL = licensing.Repository + "/releases/tag/" + r.Tag
		}
		entries = append(entries, ReleaseEntry{
			Version:     r.Tag,
			Branch:      entryBranch,
			ReleaseDate: r.PublishedAt,
			Summary:     summary,
			Sections:    sections,
			URL:         entryURL,
			CompareURL:  compareURL,
		})
	}
	sortReleaseEntries(entries)
	const maxReleaseFeedEntries = 25
	if len(entries) > maxReleaseFeedEntries {
		entries = entries[:maxReleaseFeedEntries]
	}
	return entries, nil
}
