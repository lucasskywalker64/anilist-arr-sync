// Package anilist provides a client for querying the public AniList GraphQL API,
// supporting watchlist retrieval, rate limiting, and exponential backoff retry handling.
package anilist

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math/rand/v2" // nosemgrep: go.lang.security.audit.crypto.math_random.math-random-used -- non-cryptographic retry backoff jitter
	"net/http"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/lucasskywalker64/anilist-arr-sync/internal/apperror"
	"github.com/lucasskywalker64/anilist-arr-sync/internal/diagnostics"
	"github.com/lucasskywalker64/anilist-arr-sync/internal/logging"
)

// MediaListStatus represents the status of a media item in a user's AniList watchlist.
type MediaListStatus string

const (
	// StatusCurrent represents media actively being watched.
	StatusCurrent MediaListStatus = "CURRENT"
	// StatusPlanning represents media planned to be watched.
	StatusPlanning MediaListStatus = "PLANNING"
	// StatusCompleted represents media that has been completed.
	StatusCompleted MediaListStatus = "COMPLETED"
	// StatusDropped represents media that has been dropped.
	StatusDropped MediaListStatus = "DROPPED"
	// StatusPaused represents media that is paused.
	StatusPaused MediaListStatus = "PAUSED"
	// StatusRepeating represents media being rewatched.
	StatusRepeating MediaListStatus = "REPEATING"
)

// ParseListStatuses reads comma-separated status names, defaulting an empty value to Watching.
func ParseListStatuses(value string) []MediaListStatus {
	if strings.TrimSpace(value) == "" {
		return []MediaListStatus{StatusCurrent}
	}
	var statuses []MediaListStatus
	for status := range strings.SplitSeq(value, ",") {
		statuses = append(statuses, MediaListStatus(strings.ToUpper(strings.TrimSpace(status))))
	}
	slices.Sort(statuses)
	return slices.Compact(statuses)
}

// MediaStatus represents the release status of a media item on AniList.
type MediaStatus string

const (
	// MediaStatusFinished indicates media release has finished.
	MediaStatusFinished MediaStatus = "FINISHED"
	// MediaStatusReleasing indicates media is currently broadcasting.
	MediaStatusReleasing MediaStatus = "RELEASING"
	// MediaStatusNotYetReleased indicates media has not yet been released.
	MediaStatusNotYetReleased MediaStatus = "NOT_YET_RELEASED"
	// MediaStatusCancelled indicates media was cancelled.
	MediaStatusCancelled MediaStatus = "CANCELLED"
	// MediaStatusHiatus indicates media release is on hiatus.
	MediaStatusHiatus MediaStatus = "HIATUS"
)

// Date represents a partial or complete calendar date returned by AniList.
type Date struct {
	Year  *int `json:"year"`
	Month *int `json:"month"`
	Day   *int `json:"day"`
}

// MediaTitle represents the localized and romanized titles of a media item.
type MediaTitle struct {
	Romaji        string `json:"romaji"`
	English       string `json:"english"`
	Native        string `json:"native"`
	UserPreferred string `json:"userPreferred"`
}

// MediaCoverImage represents the cover image URLs and dominant color of a media item on AniList.
type MediaCoverImage struct {
	ExtraLarge string `json:"extraLarge"`
	Large      string `json:"large"`
	Medium     string `json:"medium"`
	Color      string `json:"color"`
}

// Media represents an anime media entity on AniList.
type Media struct {
	ID              int             `json:"id"`
	IDMal           *int            `json:"idMal"`
	Title           MediaTitle      `json:"title"`
	CoverImage      MediaCoverImage `json:"coverImage"`
	Format          string          `json:"format"`
	Status          MediaStatus     `json:"status"`
	CountryOfOrigin string          `json:"countryOfOrigin"`
	StartDate       Date            `json:"startDate"`
	Episodes        *int            `json:"episodes"`
	Synonyms        []string        `json:"synonyms"`
}

const defaultCoverPlaceholderURL = "https://dummyimage.com/400x600/2b2d42/2b2d42.png"

var hexColorRegex = regexp.MustCompile(`^[0-9a-fA-F]{6}$`)

// CoverImageURL returns the best available image URL for the media item,
// prioritizing ExtraLarge, Large, and Medium image URLs.
// If image URLs are absent, it falls back to a dummyimage.com solid color URL
// using the sanitized hex color. If Color is null, empty, or invalid, it returns
// the default placeholder color URL.
func (m Media) CoverImageURL() string {
	if m.CoverImage.ExtraLarge != "" {
		return m.CoverImage.ExtraLarge
	}
	if m.CoverImage.Large != "" {
		return m.CoverImage.Large
	}
	if m.CoverImage.Medium != "" {
		return m.CoverImage.Medium
	}

	sanitizedColor := strings.TrimPrefix(m.CoverImage.Color, "#")
	if hexColorRegex.MatchString(sanitizedColor) {
		return fmt.Sprintf("https://dummyimage.com/400x600/%s/%s.png", sanitizedColor, sanitizedColor)
	}

	return defaultCoverPlaceholderURL
}

// MediaListEntry represents an individual entry in a user's AniList media collection.
type MediaListEntry struct {
	ID        int             `json:"id"`
	Status    MediaListStatus `json:"status"`
	Progress  int             `json:"progress"`
	UpdatedAt int64           `json:"updatedAt"`
	Media     Media           `json:"media"`
}

// MediaListOverviewEntry represents minimal user watchlist status and progress.
type MediaListOverviewEntry struct {
	MediaID  int             `json:"mediaId"`
	Status   MediaListStatus `json:"status"`
	Progress int             `json:"progress"`
}

// WatchlistFilter defines the parameters used to filter user watchlist queries.
type WatchlistFilter struct {
	Username          string
	Statuses          []MediaListStatus
	IncludeUnreleased bool
}

// ErrRateLimited indicates that AniList rejected requests with HTTP 429 or an active rate-limit cooldown.
var ErrRateLimited = errors.New("AniList rate limit exceeded")

// RateLimitError describes a rate-limit failure along with any known wait duration.
type RateLimitError struct {
	RetryAfter time.Duration
	Message    string
	Err        error
}

// Error returns a human-readable description of the rate-limit error.
func (e *RateLimitError) Error() string {
	if e.Message != "" {
		return e.Message
	}
	if e.RetryAfter > 0 {
		return fmt.Sprintf("rate limit exceeded (HTTP 429): retry after %s", e.RetryAfter.Round(time.Second))
	}
	return ErrRateLimited.Error()
}

// PublicMessage returns a concise, sanitized description of the rate-limit error.
func (e *RateLimitError) PublicMessage() string {
	if e.Message != "" {
		return e.Message
	}
	if secs := int(e.RetryAfter.Round(time.Second).Seconds()); secs > 0 {
		return fmt.Sprintf("AniList is rate-limiting requests. Try again in %d seconds.", secs)
	}
	return "AniList is rate-limiting requests. Try again shortly."
}

// Unwrap exposes ErrRateLimited (and any underlying error) to errors.Is / errors.As.
func (e *RateLimitError) Unwrap() []error {
	if e.Err != nil {
		return []error{ErrRateLimited, e.Err}
	}
	return []error{ErrRateLimited}
}

// APIError represents a non-200 HTTP response from AniList, optionally carrying GraphQL error details.
type APIError struct {
	StatusCode int
	Message    string
}

// Error returns a description of the non-200 HTTP response.
func (e *APIError) Error() string {
	if e.Message != "" {
		return fmt.Sprintf("AniList returned HTTP %d: %s", e.StatusCode, e.Message)
	}
	return fmt.Sprintf("AniList returned HTTP %d", e.StatusCode)
}

// PublicMessage returns a concise, sanitized description of the HTTP error.
func (e *APIError) PublicMessage() string {
	switch {
	case e.StatusCode == http.StatusTooManyRequests:
		return "AniList is rate-limiting requests (HTTP 429). Try again shortly."
	case e.StatusCode == http.StatusForbidden:
		if strings.Contains(strings.ToLower(e.Message), "temporarily disabled") {
			return "AniList API is temporarily disabled (HTTP 403). Try again later."
		}
		return "AniList denied access (HTTP 403)"
	case e.StatusCode == http.StatusNotFound:
		return "AniList resource not found (HTTP 404)"
	case e.StatusCode >= 500:
		return fmt.Sprintf("AniList is temporarily unavailable (HTTP %d)", e.StatusCode)
	default:
		return fmt.Sprintf("AniList returned HTTP %d", e.StatusCode)
	}
}

const (
	defaultEndpoint              = "https://graphql.anilist.co"
	defaultUserAgent             = "AniList-Arr-Sync/1.0"
	defaultRequestsPerMinute     = 25
	maxAdaptedRequestsPerMinute  = 80
	defaultRemainingCooldown     = 15 * time.Second
	defaultBackoffBase           = 2 * time.Second
	defaultMinHeaderWait         = 1 * time.Second
	defaultMaxRetries            = 5
	defaultMaxServerErrorRetries = 2
	defaultMaxBackoff            = 5 * time.Minute
	defaultHTTPTimeout           = 30 * time.Second
	defaultPerChunk              = 500
	maxErrorBodyBytes            = 64 * 1024
)

type limiter struct {
	sem              chan struct{}
	mu               sync.Mutex
	interval         time.Duration
	lastExecuted     time.Time
	blockedUntil     time.Time
	rateLimitedUntil time.Time
	fixedRate        bool
}

func newLimiter(requestsPerMinute int) *limiter {
	if requestsPerMinute <= 0 {
		requestsPerMinute = defaultRequestsPerMinute
	}
	l := &limiter{
		interval: time.Minute / time.Duration(requestsPerMinute),
		sem:      make(chan struct{}, 1),
	}
	l.sem <- struct{}{}
	return l
}

func (l *limiter) setAdaptedRPM(rpm int) {
	if l == nil || rpm <= 0 {
		return
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.fixedRate {
		return
	}
	l.interval = time.Minute / time.Duration(rpm)
}

func (l *limiter) blockUntil(until time.Time, byRateLimit bool) {
	if l == nil || until.IsZero() {
		return
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	if until.After(l.blockedUntil) {
		l.blockedUntil = until
	}
	if byRateLimit && until.After(l.rateLimitedUntil) {
		l.rateLimitedUntil = until
	}
}

func (l *limiter) checkRateLimitDeadline(ctx context.Context) error {
	deadline, ok := ctx.Deadline()
	if !ok {
		return nil
	}
	l.mu.Lock()
	rlUntil := l.rateLimitedUntil
	l.mu.Unlock()
	if rlUntil.After(deadline) {
		return &RateLimitError{RetryAfter: max(time.Until(rlUntil), time.Second)}
	}
	return nil
}

func sleepWithContext(ctx context.Context, d time.Duration) error {
	if d <= 0 {
		return nil
	}
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-timer.C:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (l *limiter) currentRPM() int {
	if l == nil {
		return 0
	}
	l.mu.Lock()
	interval := l.interval
	l.mu.Unlock()
	if interval <= 0 {
		return 0
	}
	return int(time.Minute / interval)
}

func (l *limiter) wait(ctx context.Context) error {
	if l == nil {
		return nil
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := l.checkRateLimitDeadline(ctx); err != nil {
		return err
	}

	select {
	case <-l.sem:
	case <-ctx.Done():
		return ctx.Err()
	}

	defer func() {
		l.sem <- struct{}{}
	}()

	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		if err := l.checkRateLimitDeadline(ctx); err != nil {
			return err
		}

		l.mu.Lock()
		now := time.Now()
		var waitDuration time.Duration
		isReactiveBackoff := false
		if l.interval > 0 && !l.lastExecuted.IsZero() {
			if next := l.lastExecuted.Add(l.interval); next.After(now) {
				waitDuration = next.Sub(now)
			}
		}
		if l.blockedUntil.After(now) {
			if blockWait := l.blockedUntil.Sub(now); blockWait > waitDuration {
				waitDuration = blockWait
				isReactiveBackoff = l.rateLimitedUntil.After(now)
			}
		}
		if waitDuration <= 0 {
			l.lastExecuted = now
			l.mu.Unlock()
			return nil
		}
		l.mu.Unlock()

		waitStart := time.Now()
		err := sleepWithContext(ctx, waitDuration)
		waited := time.Since(waitStart)
		if op := diagnostics.OperationFromContext(ctx); op != nil {
			if isReactiveBackoff {
				op.RecordAniListRateLimit(nil, l.currentRPM(), 0, waited)
			} else {
				op.RecordAniListRateLimit(nil, l.currentRPM(), waited, 0)
			}
		}
		if err != nil {
			if errors.Is(err, context.DeadlineExceeded) {
				l.mu.Lock()
				rlUntil := l.rateLimitedUntil
				l.mu.Unlock()
				if rlUntil.After(now) {
					return &RateLimitError{RetryAfter: max(time.Until(rlUntil), time.Second), Err: err}
				}
			}
			return err
		}
	}
}

// Client is a GraphQL client for interacting with the public AniList API.
type Client struct {
	endpoint    string
	userAgent   string
	httpClient  *http.Client
	rateLimiter *limiter
	backoffBase time.Duration
	maxRetries  int
}

// ClientOption configures an AniList client.
type ClientOption func(*Client)

// WithEndpoint configures a custom GraphQL endpoint URL.
func WithEndpoint(endpoint string) ClientOption {
	return func(c *Client) {
		if endpoint != "" {
			c.endpoint = endpoint
		}
	}
}

// WithHTTPClient configures a custom HTTP client for network requests.
func WithHTTPClient(httpClient *http.Client) ClientOption {
	return func(c *Client) {
		if httpClient != nil {
			c.httpClient = httpClient
		}
	}
}

// WithRateLimit configures outbound request throttling capped at requestsPerMinute.
func WithRateLimit(requestsPerMinute int) ClientOption {
	return func(c *Client) {
		if requestsPerMinute > 0 {
			l := newLimiter(requestsPerMinute)
			l.fixedRate = true
			c.rateLimiter = l
		}
	}
}

// WithBackoffBase sets the base duration for exponential backoff on HTTP 429 responses.
func WithBackoffBase(duration time.Duration) ClientOption {
	return func(c *Client) {
		if duration > 0 {
			c.backoffBase = duration
		}
	}
}

// WithMaxRetries sets the maximum number of retry attempts upon encountering HTTP 429.
func WithMaxRetries(retries int) ClientOption {
	return func(c *Client) {
		if retries >= 0 {
			c.maxRetries = retries
		}
	}
}

// NewClient initializes an AniList client with documented defaults.
func NewClient(endpoint string, opts ...ClientOption) *Client {
	c := &Client{
		endpoint:    defaultEndpoint,
		userAgent:   defaultUserAgent,
		httpClient:  &http.Client{Timeout: defaultHTTPTimeout},
		rateLimiter: newLimiter(defaultRequestsPerMinute),
		backoffBase: defaultBackoffBase,
		maxRetries:  defaultMaxRetries,
	}
	if endpoint != "" {
		c.endpoint = endpoint
	}
	for _, opt := range opts {
		opt(c)
	}
	return c
}

func (c *Client) query(ctx context.Context, request any) (*http.Response, error) {
	resp, _, err := c.queryNamed(ctx, "anilist.query", request)
	return resp, err
}

func (c *Client) queryNamed(ctx context.Context, opName string, request any) (*http.Response, time.Duration, error) {
	body, err := json.Marshal(request)
	if err != nil {
		return nil, 0, fmt.Errorf("marshal graphql request: %w", err)
	}
	op := diagnostics.OperationFromContext(ctx)
	rateLimitAttempts := 0
	serverErrAttempts := 0
	for {
		if err := c.rateLimiter.wait(ctx); err != nil {
			return nil, 0, fmt.Errorf("rate limiter wait: %w", err)
		}
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.endpoint, bytes.NewReader(body))
		if err != nil {
			return nil, 0, fmt.Errorf("create http request: %w", err)
		}
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("User-Agent", c.userAgent)
		reqStart := time.Now()
		resp, err := c.httpClient.Do(req)
		netDur := time.Since(reqStart)
		if err != nil {
			op.RecordDependencyCall(diagnostics.DependencyCall{
				Target:            "anilist",
				Operation:         opName,
				NetworkDurationMs: netDur.Milliseconds(),
				TotalDurationMs:   netDur.Milliseconds(),
				Failed:            true,
			})
			reason := diagnostics.ReasonUpstreamTransport
			if errors.Is(err, context.Canceled) {
				reason = diagnostics.ReasonContextCanceled
			} else if apperror.IsTimeout(err) {
				reason = diagnostics.ReasonUpstreamTimeout
			}
			op.RecordFailure("fetch_anilist", "anilist", opName, reason, 0)
			return nil, 0, fmt.Errorf("execute http request: %w", err)
		}
		c.observeRateLimitHeaders(ctx, resp.Header, resp.StatusCode)
		if resp.StatusCode == http.StatusTooManyRequests {
			_ = resp.Body.Close()
			wait := c.retryDelay(resp.Header, rateLimitAttempts)
			c.rateLimiter.blockUntil(time.Now().Add(wait), true)
			logging.Component("anilist").Warn("AniList rate limited (HTTP 429)", "attempt", rateLimitAttempts+1, "retryAfter", wait.String())
			if rateLimitAttempts >= c.maxRetries {
				op.RecordDependencyCall(diagnostics.DependencyCall{
					Target:            "anilist",
					Operation:         opName,
					StatusCode:        resp.StatusCode,
					NetworkDurationMs: netDur.Milliseconds(),
					TotalDurationMs:   netDur.Milliseconds(),
					Failed:            true,
				})
				op.RecordFailure("fetch_anilist", "anilist", opName, diagnostics.ReasonRateLimited, resp.StatusCode)
				return nil, 0, &RateLimitError{
					RetryAfter: wait,
					Message:    fmt.Sprintf("rate limit exceeded (HTTP 429): max retries (%d) reached", c.maxRetries),
				}
			}
			if deadline, ok := ctx.Deadline(); ok && time.Now().Add(wait).After(deadline) {
				op.RecordDependencyCall(diagnostics.DependencyCall{
					Target:            "anilist",
					Operation:         opName,
					StatusCode:        resp.StatusCode,
					NetworkDurationMs: netDur.Milliseconds(),
					TotalDurationMs:   netDur.Milliseconds(),
					Failed:            true,
				})
				op.RecordFailure("fetch_anilist", "anilist", opName, diagnostics.ReasonRateLimited, resp.StatusCode)
				return nil, 0, &RateLimitError{RetryAfter: wait}
			}
			waitStart := time.Now()
			sleepErr := sleepWithContext(ctx, wait)
			waited := time.Since(waitStart)
			op.RecordAniListRateLimit(nil, c.rateLimiter.currentRPM(), 0, waited)
			op.RecordDependencyCall(diagnostics.DependencyCall{
				Target:            "anilist",
				Operation:         opName,
				StatusCode:        resp.StatusCode,
				NetworkDurationMs: netDur.Milliseconds(),
				RetryWaitMs:       waited.Milliseconds(),
				TotalDurationMs:   (netDur + waited).Milliseconds(),
				Retries:           1,
				Failed:            sleepErr != nil,
			})
			if sleepErr != nil {
				if errors.Is(sleepErr, context.DeadlineExceeded) {
					return nil, 0, &RateLimitError{RetryAfter: wait, Err: sleepErr}
				}
				return nil, 0, sleepErr
			}
			rateLimitAttempts++
			continue
		}
		if isRetryableServerError(resp.StatusCode) {
			max5xx := min(defaultMaxServerErrorRetries, c.maxRetries)
			if serverErrAttempts >= max5xx {
				return resp, netDur, nil
			}
			wait := c.serverErrorDelay(serverErrAttempts)
			logging.Component("anilist").Warn("AniList transient server error, retrying", "status", resp.StatusCode, "attempt", serverErrAttempts+1, "retryAfter", wait.String())
			if deadline, ok := ctx.Deadline(); ok && time.Now().Add(wait).After(deadline) {
				return resp, netDur, nil
			}
			_ = resp.Body.Close()
			waitStart := time.Now()
			sleepErr := sleepWithContext(ctx, wait)
			waited := time.Since(waitStart)
			op.RecordDependencyCall(diagnostics.DependencyCall{
				Target:            "anilist",
				Operation:         opName,
				StatusCode:        resp.StatusCode,
				NetworkDurationMs: netDur.Milliseconds(),
				RetryWaitMs:       waited.Milliseconds(),
				TotalDurationMs:   (netDur + waited).Milliseconds(),
				Retries:           1,
				Failed:            sleepErr != nil,
			})
			if sleepErr != nil {
				return nil, 0, sleepErr
			}
			serverErrAttempts++
			continue
		}
		return resp, netDur, nil
	}
}

func (c *Client) observeRateLimitHeaders(ctx context.Context, header http.Header, statusCode int) {
	if c.rateLimiter == nil || header == nil {
		return
	}
	var observedRem *int
	if limitStr := strings.TrimSpace(header.Get("X-RateLimit-Limit")); limitStr != "" {
		if limit, err := strconv.Atoi(limitStr); err == nil && limit > 0 {
			adapted := min(max(limit*85/100, 1), maxAdaptedRequestsPerMinute)
			c.rateLimiter.setAdaptedRPM(adapted)
		}
	}
	if remStr := strings.TrimSpace(header.Get("X-RateLimit-Remaining")); remStr != "" {
		if remaining, err := strconv.Atoi(remStr); err == nil {
			v := remaining
			observedRem = &v
			if statusCode != http.StatusTooManyRequests && remaining <= 0 {
				if resetWait, ok := parseRateLimitReset(header.Get("X-RateLimit-Reset")); ok {
					if resetWait > 0 {
						c.rateLimiter.blockUntil(time.Now().Add(min(resetWait, defaultMaxBackoff)), false)
					}
				} else {
					c.rateLimiter.blockUntil(time.Now().Add(defaultRemainingCooldown), false)
				}
			}
		}
	}
	if op := diagnostics.OperationFromContext(ctx); op != nil {
		op.RecordAniListRateLimit(observedRem, c.rateLimiter.currentRPM(), 0, 0)
	}
}

func parseRateLimitReset(header string) (time.Duration, bool) {
	trimmed := strings.TrimSpace(header)
	if trimmed == "" {
		return 0, false
	}
	epoch, err := strconv.ParseInt(trimmed, 10, 64)
	if err != nil {
		return 0, false
	}
	return time.Until(time.Unix(epoch, 0)), true
}

func isRetryableServerError(statusCode int) bool {
	switch statusCode {
	case http.StatusInternalServerError, http.StatusBadGateway, http.StatusServiceUnavailable, http.StatusGatewayTimeout:
		return true
	default:
		return false
	}
}

func clampHeaderWait(d time.Duration) time.Duration {
	if d < defaultMinHeaderWait {
		return defaultMinHeaderWait
	}
	if d > defaultMaxBackoff {
		return defaultMaxBackoff
	}
	return d
}

func addJitter(d time.Duration) time.Duration {
	if d <= 0 || d >= defaultMaxBackoff {
		return d
	}
	maxExtra := d / 4
	if maxExtra <= 0 {
		return d
	}
	// #nosec G404 -- non-cryptographic retry backoff jitter
	jittered := d + rand.N(maxExtra+1)
	if jittered > defaultMaxBackoff {
		return defaultMaxBackoff
	}
	return jittered
}

func exponentialDelay(base time.Duration, attempt int) time.Duration {
	d := base
	for i := 0; i < attempt && d < defaultMaxBackoff; i++ {
		if d > defaultMaxBackoff/2 {
			return defaultMaxBackoff
		}
		d *= 2
	}
	if d > defaultMaxBackoff {
		return defaultMaxBackoff
	}
	return addJitter(d)
}

func (c *Client) retryDelay(header http.Header, attempt int) time.Duration {
	if retryAfter := strings.TrimSpace(header.Get("Retry-After")); retryAfter != "" {
		if sec, err := strconv.Atoi(retryAfter); err == nil {
			return clampHeaderWait(time.Duration(sec) * time.Second)
		}
		if t, err := http.ParseTime(retryAfter); err == nil {
			return clampHeaderWait(time.Until(t))
		}
	}
	if resetWait, ok := parseRateLimitReset(header.Get("X-RateLimit-Reset")); ok {
		return clampHeaderWait(resetWait)
	}
	return exponentialDelay(c.backoffBase, attempt)
}

func (c *Client) serverErrorDelay(attempt int) time.Duration {
	base := min(c.backoffBase, time.Second)
	return exponentialDelay(base, attempt)
}

func parseHTTPError(resp *http.Response) *APIError {
	apiErr := &APIError{StatusCode: resp.StatusCode}
	if resp.Body == nil {
		return apiErr
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxErrorBodyBytes))
	if err != nil || len(body) == 0 {
		return apiErr
	}
	var payload struct {
		Errors []struct {
			Message string `json:"message"`
		} `json:"errors"`
	}
	if err := json.Unmarshal(body, &payload); err != nil || len(payload.Errors) == 0 {
		return apiErr
	}
	var messages []string
	for _, gqlErr := range payload.Errors {
		if msg := strings.TrimSpace(gqlErr.Message); msg != "" {
			messages = append(messages, msg)
		}
	}
	apiErr.Message = strings.Join(messages, "; ")
	return apiErr
}

const watchlistQuery = `
query ($userName: String, $type: MediaType, $statusIn: [MediaListStatus], $chunk: Int, $perChunk: Int) {
  MediaListCollection(userName: $userName, type: $type, status_in: $statusIn, chunk: $chunk, perChunk: $perChunk) {
    hasNextChunk
    lists {
      name
      status
      entries {
        id
        status
        progress
        updatedAt
        media {
          id
          idMal
          title {
            romaji
            english
            native
            userPreferred
          }
          format
          status
          countryOfOrigin
          startDate {
            year
            month
            day
          }
          episodes
          synonyms
          coverImage {
            extraLarge
            large
            medium
            color
          }
        }
      }
    }
  }
}
`

type watchlistVariables struct {
	UserName string            `json:"userName"`
	Type     string            `json:"type"`
	StatusIn []MediaListStatus `json:"statusIn,omitempty"`
	Chunk    int               `json:"chunk"`
	PerChunk int               `json:"perChunk"`
}

type graphQLRequest struct {
	Query     string             `json:"query"`
	Variables watchlistVariables `json:"variables"`
}

type graphQLResponse struct {
	Data struct {
		MediaListCollection *struct {
			HasNextChunk bool `json:"hasNextChunk"`
			Lists        []struct {
				Name    string           `json:"name"`
				Status  MediaListStatus  `json:"status"`
				Entries []MediaListEntry `json:"entries"`
			} `json:"lists"`
		} `json:"MediaListCollection"`
	} `json:"data"`
	Errors []struct {
		Message string `json:"message"`
	} `json:"errors"`
}

const overviewQuery = `
query ($userName: String, $type: MediaType, $chunk: Int, $perChunk: Int) {
  MediaListCollection(userName: $userName, type: $type, chunk: $chunk, perChunk: $perChunk) {
    hasNextChunk
    lists {
      name
      status
      entries {
        id
        mediaId
        status
        progress
        media {
          id
        }
      }
    }
  }
}
`

type overviewVariables struct {
	UserName string `json:"userName"`
	Type     string `json:"type"`
	Chunk    int    `json:"chunk"`
	PerChunk int    `json:"perChunk"`
}

type overviewGraphQLRequest struct {
	Query     string            `json:"query"`
	Variables overviewVariables `json:"variables"`
}

type overviewGraphQLResponse struct {
	Data struct {
		MediaListCollection *struct {
			HasNextChunk bool `json:"hasNextChunk"`
			Lists        []struct {
				Name    string          `json:"name"`
				Status  MediaListStatus `json:"status"`
				Entries []struct {
					ID       int             `json:"id"`
					MediaID  int             `json:"mediaId"`
					Status   MediaListStatus `json:"status"`
					Progress int             `json:"progress"`
					Media    *struct {
						ID int `json:"id"`
					} `json:"media"`
				} `json:"entries"`
			} `json:"lists"`
		} `json:"MediaListCollection"`
	} `json:"data"`
	Errors []struct {
		Message string `json:"message"`
	} `json:"errors"`
}

// FetchUserMediaListOverview queries AniList for the user's entire collection with minimal fields.
func (c *Client) FetchUserMediaListOverview(ctx context.Context, username string) ([]MediaListOverviewEntry, error) {
	if strings.TrimSpace(username) == "" {
		return nil, errors.New("username is required")
	}

	var allEntries []MediaListOverviewEntry
	seenMediaIDs := make(map[int]bool)
	chunk := 1

	for {
		vars := overviewVariables{
			UserName: username,
			Type:     "ANIME",
			Chunk:    chunk,
			PerChunk: defaultPerChunk,
		}

		reqBody := overviewGraphQLRequest{
			Query:     overviewQuery,
			Variables: vars,
		}
		logging.Component("anilist").Log(ctx, logging.LevelTrace, "fetching AniList overview chunk", "username", username, "chunk", chunk, "perChunk", defaultPerChunk)

		op := diagnostics.OperationFromContext(ctx)
		resp, headersDur, err := c.queryNamed(ctx, "anilist.fetch_overview", reqBody)
		if err != nil {
			return nil, err
		}

		if resp.StatusCode != http.StatusOK {
			apiErr := parseHTTPError(resp)
			_ = resp.Body.Close()
			op.RecordDependencyCall(diagnostics.DependencyCall{
				Target:            "anilist",
				Operation:         "anilist.fetch_overview",
				StatusCode:        resp.StatusCode,
				NetworkDurationMs: headersDur.Milliseconds(),
				TotalDurationMs:   headersDur.Milliseconds(),
				Failed:            true,
			})
			return nil, apiErr
		}

		bodyStart := time.Now()
		bodyBytes, readErr := io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		netDur := headersDur + time.Since(bodyStart)
		if readErr != nil {
			op.RecordDependencyCall(diagnostics.DependencyCall{
				Target:            "anilist",
				Operation:         "anilist.fetch_overview",
				StatusCode:        resp.StatusCode,
				BytesRead:         int64(len(bodyBytes)),
				NetworkDurationMs: netDur.Milliseconds(),
				TotalDurationMs:   netDur.Milliseconds(),
				Failed:            true,
			})
			return nil, fmt.Errorf("read graphql response: %w", readErr)
		}

		var gqlResp overviewGraphQLResponse
		decStart := time.Now()
		err = json.Unmarshal(bodyBytes, &gqlResp)
		decDur := time.Since(decStart)
		op.RecordAniListChunk()
		op.RecordDependencyCall(diagnostics.DependencyCall{
			Target:            "anilist",
			Operation:         "anilist.fetch_overview",
			StatusCode:        resp.StatusCode,
			BytesRead:         int64(len(bodyBytes)),
			NetworkDurationMs: netDur.Milliseconds(),
			DecodeDurationMs:  decDur.Milliseconds(),
			TotalDurationMs:   (netDur + decDur).Milliseconds(),
			Failed:            err != nil || len(gqlResp.Errors) > 0 || gqlResp.Data.MediaListCollection == nil,
		})
		if err != nil {
			return nil, fmt.Errorf("decode graphql response: %w", err)
		}

		if len(gqlResp.Errors) > 0 {
			errs := make([]error, len(gqlResp.Errors))
			for i, e := range gqlResp.Errors {
				errs[i] = errors.New(e.Message)
			}
			return nil, fmt.Errorf("graphql error: %w", errors.Join(errs...))
		}

		if gqlResp.Data.MediaListCollection == nil {
			return nil, errors.New("media list collection not found or inaccessible")
		}

		for _, l := range gqlResp.Data.MediaListCollection.Lists {
			for _, entry := range l.Entries {
				mediaID := entry.MediaID
				if mediaID == 0 && entry.Media != nil {
					mediaID = entry.Media.ID
				}
				if mediaID == 0 || seenMediaIDs[mediaID] {
					continue
				}
				seenMediaIDs[mediaID] = true

				entryStatus := entry.Status
				if entryStatus == "" {
					entryStatus = l.Status
				}

				allEntries = append(allEntries, MediaListOverviewEntry{
					MediaID:  mediaID,
					Status:   entryStatus,
					Progress: entry.Progress,
				})
			}
		}

		if !gqlResp.Data.MediaListCollection.HasNextChunk {
			break
		}
		chunk++
	}

	return allEntries, nil
}

// FetchWatchlist queries AniList for the user's media collection applying the provided filters.
func (c *Client) FetchWatchlist(ctx context.Context, filter WatchlistFilter) ([]MediaListEntry, error) {
	if filter.Username == "" {
		return nil, errors.New("username is required")
	}

	var allEntries []MediaListEntry
	seenMediaIDs := make(map[int]bool)
	chunk := 1

	for {
		vars := watchlistVariables{
			UserName: filter.Username,
			Type:     "ANIME",
			StatusIn: filter.Statuses,
			Chunk:    chunk,
			PerChunk: defaultPerChunk,
		}

		reqBody := graphQLRequest{
			Query:     watchlistQuery,
			Variables: vars,
		}
		logging.Component("anilist").Log(ctx, logging.LevelTrace, "fetching AniList watchlist chunk",
			"username", filter.Username,
			"chunk", chunk,
			"perChunk", defaultPerChunk,
			"statusCount", len(filter.Statuses),
		)

		op := diagnostics.OperationFromContext(ctx)
		resp, headersDur, err := c.queryNamed(ctx, "anilist.fetch_watchlist", reqBody)
		if err != nil {
			return nil, err
		}

		if resp.StatusCode != http.StatusOK {
			apiErr := parseHTTPError(resp)
			_ = resp.Body.Close()
			op.RecordDependencyCall(diagnostics.DependencyCall{
				Target:            "anilist",
				Operation:         "anilist.fetch_watchlist",
				StatusCode:        resp.StatusCode,
				NetworkDurationMs: headersDur.Milliseconds(),
				TotalDurationMs:   headersDur.Milliseconds(),
				Failed:            true,
			})
			reason := diagnostics.ReasonUpstreamHTTP5xx
			if resp.StatusCode < 500 {
				reason = diagnostics.ReasonUpstreamHTTP4xx
			}
			op.RecordFailure("fetch_anilist", "anilist", "anilist.fetch_watchlist", reason, resp.StatusCode)
			return nil, apiErr
		}

		bodyStart := time.Now()
		bodyBytes, readErr := io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		netDur := headersDur + time.Since(bodyStart)
		if readErr != nil {
			op.RecordDependencyCall(diagnostics.DependencyCall{
				Target:            "anilist",
				Operation:         "anilist.fetch_watchlist",
				StatusCode:        resp.StatusCode,
				BytesRead:         int64(len(bodyBytes)),
				NetworkDurationMs: netDur.Milliseconds(),
				TotalDurationMs:   netDur.Milliseconds(),
				Failed:            true,
			})
			reason := diagnostics.ReasonUpstreamTransport
			if errors.Is(readErr, context.Canceled) {
				reason = diagnostics.ReasonContextCanceled
			} else if apperror.IsTimeout(readErr) {
				reason = diagnostics.ReasonUpstreamTimeout
			}
			op.RecordFailure("fetch_anilist", "anilist", "anilist.fetch_watchlist", reason, resp.StatusCode)
			return nil, fmt.Errorf("read graphql response: %w", readErr)
		}

		var gqlResp graphQLResponse
		decStart := time.Now()
		err = json.Unmarshal(bodyBytes, &gqlResp)
		decDur := time.Since(decStart)
		op.RecordAniListChunk()
		op.RecordDependencyCall(diagnostics.DependencyCall{
			Target:            "anilist",
			Operation:         "anilist.fetch_watchlist",
			StatusCode:        resp.StatusCode,
			BytesRead:         int64(len(bodyBytes)),
			NetworkDurationMs: netDur.Milliseconds(),
			DecodeDurationMs:  decDur.Milliseconds(),
			TotalDurationMs:   (netDur + decDur).Milliseconds(),
			Failed:            err != nil || len(gqlResp.Errors) > 0 || gqlResp.Data.MediaListCollection == nil,
		})
		if err != nil {
			op.RecordFailure("fetch_anilist", "anilist", "anilist.fetch_watchlist", diagnostics.ReasonInvalidResponse, resp.StatusCode)
			return nil, fmt.Errorf("decode graphql response: %w", err)
		}

		if len(gqlResp.Errors) > 0 {
			op.RecordFailure("fetch_anilist", "anilist", "anilist.fetch_watchlist", diagnostics.ReasonGraphQLError, resp.StatusCode)
			errs := make([]error, len(gqlResp.Errors))
			for i, e := range gqlResp.Errors {
				errs[i] = errors.New(e.Message)
			}
			return nil, fmt.Errorf("graphql error: %w", errors.Join(errs...))
		}

		if gqlResp.Data.MediaListCollection == nil {
			op.RecordFailure("fetch_anilist", "anilist", "anilist.fetch_watchlist", diagnostics.ReasonInvalidResponse, resp.StatusCode)
			return nil, errors.New("media list collection not found or inaccessible")
		}

		for _, l := range gqlResp.Data.MediaListCollection.Lists {
			for _, entry := range l.Entries {
				if seenMediaIDs[entry.Media.ID] {
					continue
				}
				if entry.Status == "" {
					entry.Status = l.Status
				}
				if !filter.IncludeUnreleased && entry.Media.Status == MediaStatusNotYetReleased {
					continue
				}
				seenMediaIDs[entry.Media.ID] = true
				allEntries = append(allEntries, entry)
			}
		}

		if !gqlResp.Data.MediaListCollection.HasNextChunk {
			break
		}
		chunk++
	}

	return allEntries, nil
}
