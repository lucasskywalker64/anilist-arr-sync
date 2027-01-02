// Package servarr provides typed HTTP clients for Servarr REST v3 services
// including Sonarr and Radarr, supporting authentication, tag management,
// command execution, and conflict resolution.
package servarr

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/lucasskywalker64/anilist-arr-sync/internal/apperror"
	"github.com/lucasskywalker64/anilist-arr-sync/internal/diagnostics"
	"github.com/lucasskywalker64/anilist-arr-sync/internal/logging"
)

var (
	// ErrNotFound indicates the requested resource does not exist.
	ErrNotFound = errors.New("servarr resource not found")
	// ErrConflict indicates an update conflict occurred (HTTP 409).
	ErrConflict = errors.New("servarr update conflict")
	// ErrUnauthorized indicates authentication failed (HTTP 401).
	ErrUnauthorized = errors.New("servarr unauthorized")
)

const maxErrorBodyBytes = 64 * 1024

// APIError represents an error returned by the Servarr REST v3 API.
type APIError struct {
	Service    string
	StatusCode int
	Message    string
	Cause      error
}

func (e *APIError) Error() string {
	if e.Message == "" {
		return fmt.Sprintf("servarr api error: status %d", e.StatusCode)
	}
	return fmt.Sprintf("servarr api error: status %d: %s", e.StatusCode, e.Message)
}

func (e *APIError) Unwrap() error {
	return e.Cause
}

// PublicMessage returns a concise, sanitized description safe for UI and notification display.
func (e *APIError) PublicMessage() string {
	svc := strings.TrimSpace(e.Service)
	if svc == "" {
		svc = "Servarr"
	}
	switch {
	case e.StatusCode == http.StatusBadRequest || e.StatusCode == http.StatusUnprocessableEntity:
		if detail := extractValidationMessage(e.Message); detail != "" {
			return fmt.Sprintf("%s rejected the request: %s", svc, detail)
		}
		return fmt.Sprintf("%s rejected the request (HTTP %d)", svc, e.StatusCode)
	case e.StatusCode == http.StatusUnauthorized:
		return fmt.Sprintf("%s authentication failed (HTTP 401): check API key", svc)
	case e.StatusCode == http.StatusForbidden:
		return fmt.Sprintf("%s denied access (HTTP 403)", svc)
	case e.StatusCode == http.StatusNotFound:
		return fmt.Sprintf("%s resource not found (HTTP 404)", svc)
	case e.StatusCode == http.StatusConflict:
		return fmt.Sprintf("%s update conflict (HTTP 409)", svc)
	case e.StatusCode == http.StatusTooManyRequests:
		return fmt.Sprintf("%s rate limit exceeded (HTTP 429)", svc)
	case e.StatusCode >= 500:
		return fmt.Sprintf("%s is temporarily unavailable (HTTP %d)", svc, e.StatusCode)
	default:
		return fmt.Sprintf("%s returned HTTP %d", svc, e.StatusCode)
	}
}

func extractValidationMessage(raw string) string {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return ""
	}
	var items []struct {
		ErrorMessage string `json:"errorMessage"`
		Message      string `json:"message"`
	}
	if err := json.Unmarshal([]byte(trimmed), &items); err == nil && len(items) > 0 {
		parts := make([]string, 0, len(items))
		for _, item := range items {
			msg := sanitizeSingleLine(item.ErrorMessage)
			if msg == "" {
				msg = sanitizeSingleLine(item.Message)
			}
			if msg != "" {
				parts = append(parts, msg)
			}
			if len(parts) == 3 {
				break
			}
		}
		return truncatePublicDetail(strings.Join(parts, "; "))
	}
	var obj struct {
		Message string `json:"message"`
	}
	if err := json.Unmarshal([]byte(trimmed), &obj); err == nil {
		return truncatePublicDetail(sanitizeSingleLine(obj.Message))
	}
	return ""
}

func sanitizeSingleLine(s string) string {
	fields := strings.Fields(s)
	return strings.Join(fields, " ")
}

func truncatePublicDetail(s string) string {
	const maxRunes = 200
	runes := []rune(s)
	if len(runes) <= maxRunes {
		return s
	}
	return string(runes[:maxRunes-3]) + "..."
}

// Tag represents a Servarr tag entry.
type Tag struct {
	ID    int    `json:"id"`
	Label string `json:"label"`
}

// Command represents a dispatched Servarr command.
type Command struct {
	Body struct {
		SeriesIDs   []int `json:"seriesIds"`
		IsNewSeries bool  `json:"isNewSeries"`
	} `json:"body"`
	ID          int       `json:"id"`
	Name        string    `json:"name"`
	CommandName string    `json:"commandName"`
	Status      string    `json:"status"`
	Queued      time.Time `json:"queued"`
	Started     time.Time `json:"started"`
	Ended       time.Time `json:"ended"`
}

// Client represents a base HTTP client for Servarr REST v3 services.
type Client struct {
	serviceName string
	baseURL     string
	apiKey      string
	httpClient  *http.Client
	timeout     *time.Duration
}

func (c *Client) serviceLabel() string {
	if c.serviceName != "" {
		return c.serviceName
	}
	return "Servarr"
}

// Option configures a Client instance.
type Option func(*Client)

// WithHTTPClient configures a custom HTTP client.
func WithHTTPClient(client *http.Client) Option {
	return func(c *Client) {
		if client != nil {
			c.httpClient = client
		}
	}
}

// WithTimeout configures a custom timeout for the HTTP client.
func WithTimeout(timeout time.Duration) Option {
	return func(c *Client) {
		c.timeout = &timeout
	}
}

// NormalizeBaseURL validates a Servarr URL and strips surrounding whitespace and trailing slashes.
func NormalizeBaseURL(rawURL string) (string, error) {
	trimmedURL := strings.TrimRight(strings.TrimSpace(rawURL), "/")
	if trimmedURL == "" {
		return "", errors.New("servarr base url cannot be empty")
	}

	parsed, err := url.Parse(trimmedURL)
	if err != nil || (parsed.Scheme != "http" && parsed.Scheme != "https") {
		return "", fmt.Errorf("invalid servarr base url %q", rawURL)
	}
	return trimmedURL, nil
}

// NewClient creates and validates a base Servarr client.
func NewClient(rawURL, apiKey string, opts ...Option) (*Client, error) {
	baseURL, err := NormalizeBaseURL(rawURL)
	if err != nil {
		return nil, err
	}

	c := &Client{
		baseURL: baseURL,
		apiKey:  strings.TrimSpace(apiKey),
		httpClient: &http.Client{
			Timeout: 30 * time.Second,
		},
	}

	for _, opt := range opts {
		opt(c)
	}

	if c.timeout != nil {
		hc := *c.httpClient
		hc.Timeout = *c.timeout
		c.httpClient = &hc
	}

	return c, nil
}

// BaseURL returns the configured base URL.
func (c *Client) BaseURL() string {
	return c.baseURL
}

func (c *Client) newRequest(ctx context.Context, method, endpoint string, body any) (*http.Request, error) {
	relPath := strings.TrimPrefix(endpoint, "/")
	fullURL := fmt.Sprintf("%s/%s", c.baseURL, relPath)

	var bodyReader io.Reader
	if body != nil {
		buf, err := json.Marshal(body)
		if err != nil {
			return nil, fmt.Errorf("marshal request body: %w", err)
		}
		if logging.Component("servarr").Enabled(ctx, logging.LevelTrace) {
			logging.Component("servarr").Log(ctx, logging.LevelTrace, "servarr request payload", "method", method, "endpoint", relPath, "payload", string(buf))
		}
		bodyReader = bytes.NewReader(buf)
	} else if logging.Component("servarr").Enabled(ctx, logging.LevelTrace) {
		logging.Component("servarr").Log(ctx, logging.LevelTrace, "servarr request", "method", method, "endpoint", relPath)
	}

	req, err := http.NewRequestWithContext(ctx, method, fullURL, bodyReader)
	if err != nil {
		return nil, fmt.Errorf("create http request: %w", err)
	}

	if c.apiKey != "" {
		req.Header.Set("X-Api-Key", c.apiKey)
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	req.Header.Set("Accept", "application/json")

	return req, nil
}

func (c *Client) targetName() string {
	switch strings.ToLower(strings.TrimSpace(c.serviceName)) {
	case "sonarr":
		return "sonarr"
	case "radarr":
		return "radarr"
	default:
		return "servarr"
	}
}

func (c *Client) do(req *http.Request, target any) (int, error) {
	return c.doNamed(req, "request", target)
}

func (c *Client) doNamed(req *http.Request, opSuffix string, target any) (int, error) {
	svc := c.targetName()
	opName := svc + "." + opSuffix
	op := diagnostics.OperationFromContext(req.Context())
	reqStart := time.Now()

	// #nosec G704 -- requests target the administrator-configured Servarr base URL
	resp, err := c.httpClient.Do(req)
	if err != nil {
		netDur := time.Since(reqStart)
		op.RecordDependencyCall(diagnostics.DependencyCall{
			Target:            svc,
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
		op.RecordFailure("dispatch", svc, opName, reason, 0)
		return 0, fmt.Errorf("execute request: %w", err)
	}
	defer func() {
		_, _ = io.Copy(io.Discard, resp.Body)
		_ = resp.Body.Close()
	}()

	if resp.StatusCode >= 200 && resp.StatusCode < 300 {
		if target != nil && resp.StatusCode != http.StatusNoContent {
			bodyBytes, readErr := io.ReadAll(resp.Body)
			netDur := time.Since(reqStart)
			if readErr != nil {
				op.RecordDependencyCall(diagnostics.DependencyCall{
					Target:            svc,
					Operation:         opName,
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
				op.RecordFailure("dispatch", svc, opName, reason, resp.StatusCode)
				return resp.StatusCode, fmt.Errorf("read response body: %w", readErr)
			}
			decStart := time.Now()
			decErr := json.Unmarshal(bodyBytes, target)
			decDur := time.Since(decStart)
			op.RecordDependencyCall(diagnostics.DependencyCall{
				Target:            svc,
				Operation:         opName,
				StatusCode:        resp.StatusCode,
				BytesRead:         int64(len(bodyBytes)),
				NetworkDurationMs: netDur.Milliseconds(),
				DecodeDurationMs:  decDur.Milliseconds(),
				TotalDurationMs:   (netDur + decDur).Milliseconds(),
				Failed:            decErr != nil,
			})
			if decErr != nil {
				op.RecordFailure("dispatch", svc, opName, diagnostics.ReasonInvalidResponse, resp.StatusCode)
				return resp.StatusCode, fmt.Errorf("decode response json: %w", decErr)
			}
			return resp.StatusCode, nil
		}
		n, _ := io.Copy(io.Discard, resp.Body)
		netDur := time.Since(reqStart)
		op.RecordDependencyCall(diagnostics.DependencyCall{
			Target:            svc,
			Operation:         opName,
			StatusCode:        resp.StatusCode,
			BytesRead:         n,
			NetworkDurationMs: netDur.Milliseconds(),
			TotalDurationMs:   netDur.Milliseconds(),
		})
		return resp.StatusCode, nil
	}

	bodyBytes, _ := io.ReadAll(io.LimitReader(resp.Body, maxErrorBodyBytes))
	netDur := time.Since(reqStart)
	bodyStr := strings.TrimSpace(string(bodyBytes))

	apiErr := &APIError{
		Service:    c.serviceLabel(),
		StatusCode: resp.StatusCode,
		Message:    bodyStr,
	}
	reason := diagnostics.ReasonUpstreamHTTP5xx
	switch resp.StatusCode {
	case http.StatusNotFound:
		apiErr.Cause = ErrNotFound
		reason = diagnostics.ReasonUpstreamNotFound
	case http.StatusConflict:
		apiErr.Cause = ErrConflict
		reason = diagnostics.ReasonUpstreamConflict
	case http.StatusUnauthorized:
		apiErr.Cause = ErrUnauthorized
		reason = diagnostics.ReasonUpstreamUnauthorized
	case http.StatusTooManyRequests:
		reason = diagnostics.ReasonRateLimited
		logging.Component("servarr").Warn("servarr API error", "method", req.Method, "endpoint", req.URL.Path, "status", resp.StatusCode)
	default:
		if resp.StatusCode < 500 {
			reason = diagnostics.ReasonUpstreamHTTP4xx
		} else {
			logging.Component("servarr").Warn("servarr API error", "method", req.Method, "endpoint", req.URL.Path, "status", resp.StatusCode)
		}
	}
	op.RecordDependencyCall(diagnostics.DependencyCall{
		Target:            svc,
		Operation:         opName,
		StatusCode:        resp.StatusCode,
		BytesRead:         int64(len(bodyBytes)),
		NetworkDurationMs: netDur.Milliseconds(),
		TotalDurationMs:   netDur.Milliseconds(),
		Failed:            true,
	})
	if resp.StatusCode != http.StatusNotFound {
		op.RecordFailure("dispatch", svc, opName, reason, resp.StatusCode)
	}
	return resp.StatusCode, apiErr
}

// GetTags retrieves all tags defined in the Servarr instance.
func (c *Client) GetTags(ctx context.Context) ([]Tag, error) {
	req, err := c.newRequest(ctx, http.MethodGet, "/api/v3/tag", nil)
	if err != nil {
		return nil, err
	}

	var tags []Tag
	_, err = c.doNamed(req, "get_tags", &tags)
	if err != nil {
		return nil, fmt.Errorf("get tags: %w", err)
	}
	return tags, nil
}

// CreateTag creates a new tag with the specified label.
func (c *Client) CreateTag(ctx context.Context, label string) (*Tag, error) {
	payload := map[string]string{"label": label}
	req, err := c.newRequest(ctx, http.MethodPost, "/api/v3/tag", payload)
	if err != nil {
		return nil, err
	}

	var tag Tag
	_, err = c.doNamed(req, "create_tag", &tag)
	if err != nil {
		return nil, fmt.Errorf("create tag: %w", err)
	}
	return &tag, nil
}

// EnsureTag finds an existing tag by label (case-insensitive) or creates it if not found.
func (c *Client) EnsureTag(ctx context.Context, label string) (int, error) {
	tags, err := c.GetTags(ctx)
	if err != nil {
		return 0, err
	}

	cleanLabel := strings.ToLower(strings.TrimSpace(label))
	for _, t := range tags {
		if strings.ToLower(strings.TrimSpace(t.Label)) == cleanLabel {
			return t.ID, nil
		}
	}

	created, err := c.CreateTag(ctx, label)
	if err != nil {
		return 0, err
	}
	return created.ID, nil
}

// ExecuteCommand dispatches an administrative or search command via POST /api/v3/command.
func (c *Client) ExecuteCommand(ctx context.Context, body any) (*Command, error) {
	return c.executeCommandNamed(ctx, "execute_command", body)
}

func (c *Client) executeCommandNamed(ctx context.Context, opSuffix string, body any) (*Command, error) {
	req, err := c.newRequest(ctx, http.MethodPost, "/api/v3/command", body)
	if err != nil {
		return nil, err
	}

	var cmd Command
	_, err = c.doNamed(req, opSuffix, &cmd)
	if err != nil {
		return nil, fmt.Errorf("execute command: %w", err)
	}
	return &cmd, nil
}
