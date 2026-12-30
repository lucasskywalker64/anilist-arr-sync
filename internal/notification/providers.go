package notification

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/lucasskywalker64/anilist-arr-sync/internal/apperror"
	"github.com/lucasskywalker64/anilist-arr-sync/internal/logging"
)

const defaultRequestTimeout = 10 * time.Second

// DiscordConfig holds parsed connection parameters for Discord webhooks.
type DiscordConfig struct {
	URL string `json:"url"`
}

// WebhookConfig holds parsed connection parameters for generic webhooks.
type WebhookConfig struct {
	URL     string            `json:"url"`
	Headers map[string]string `json:"headers,omitempty"`
}

// DiscordProvider sends formatted event embeds to Discord webhook endpoints.
type DiscordProvider struct {
	webhookURL string
	client     *http.Client
}

// NewDiscordProvider validates the webhook URL and constructs a DiscordProvider.
func NewDiscordProvider(rawURL string, client *http.Client) (*DiscordProvider, error) {
	trimmed := strings.TrimSpace(rawURL)
	if trimmed == "" {
		return nil, apperror.New("discord webhook URL is required")
	}
	parsed, err := url.ParseRequestURI(trimmed)
	if err != nil || (parsed.Scheme != "http" && parsed.Scheme != "https") {
		return nil, apperror.New("invalid discord webhook URL: expected http or https URL")
	}

	c := client
	if c == nil {
		c = &http.Client{Timeout: defaultRequestTimeout}
	}

	return &DiscordProvider{
		webhookURL: trimmed,
		client:     c,
	}, nil
}

// Name returns the provider identifier.
func (d *DiscordProvider) Name() string {
	return "DISCORD"
}

// Test sends a lightweight verification embed to the Discord webhook.
func (d *DiscordProvider) Test(ctx context.Context) error {
	testEvent := SyncEvent{
		Type:      EventSyncComplete,
		Timestamp: time.Now().UTC(),
		Title:     "AniList Arr Sync: Webhook connection verified successfully.",
	}
	return d.Send(ctx, testEvent)
}

// Send formats the event and posts it to the Discord webhook with a 10-second timeout.
func (d *DiscordProvider) Send(ctx context.Context, event SyncEvent) error {
	payload, err := BuildDiscordPayload(event)
	if err != nil {
		return fmt.Errorf("failed to build discord payload: %w", err)
	}

	body, err := json.Marshal(payload)
	if err != nil {
		return fmt.Errorf("failed to marshal discord payload: %w", err)
	}

	return postJSON(ctx, d.client, d.webhookURL, body, nil)
}

// WebhookProvider sends structured JSON events to generic webhook destinations.
type WebhookProvider struct {
	webhookURL string
	headers    map[string]string
	client     *http.Client
}

// NewWebhookProvider validates the URL and constructs a generic WebhookProvider.
func NewWebhookProvider(rawURL string, headers map[string]string, client *http.Client) (*WebhookProvider, error) {
	trimmed := strings.TrimSpace(rawURL)
	if trimmed == "" {
		return nil, apperror.New("webhook URL is required")
	}
	parsed, err := url.ParseRequestURI(trimmed)
	if err != nil || (parsed.Scheme != "http" && parsed.Scheme != "https") {
		return nil, apperror.New("invalid webhook URL: expected http or https URL")
	}
	if err := validateWebhookHeaders(headers); err != nil {
		return nil, err
	}

	c := client
	if c == nil {
		c = &http.Client{Timeout: defaultRequestTimeout}
	}

	return &WebhookProvider{
		webhookURL: trimmed,
		headers:    headers,
		client:     c,
	}, nil
}

func validateWebhookHeaders(headers map[string]string) error {
	for k, v := range headers {
		if !isValidHeaderName(k) {
			return apperror.New("invalid webhook header name")
		}
		if !isValidHeaderValue(v) {
			return apperror.New("invalid webhook header value")
		}
	}
	return nil
}

func isValidHeaderName(name string) bool {
	if name == "" {
		return false
	}
	for i := 0; i < len(name); i++ {
		c := name[i]
		isAlpha := (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z')
		isDigit := c >= '0' && c <= '9'
		if isAlpha || isDigit {
			continue
		}
		switch c {
		case '!', '#', '$', '%', '&', '\'', '*', '+', '-', '.', '^', '_', '`', '|', '~':
			continue
		default:
			return false
		}
	}
	return true
}

func isValidHeaderValue(val string) bool {
	for i := 0; i < len(val); i++ {
		c := val[i]
		if c == '\r' || c == '\n' || c == 0 {
			return false
		}
	}
	return true
}

// Name returns the provider identifier.
func (w *WebhookProvider) Name() string {
	return "WEBHOOK"
}

// Test dispatches a verification payload to the generic webhook destination.
func (w *WebhookProvider) Test(ctx context.Context) error {
	testEvent := SyncEvent{
		Type:      EventSyncComplete,
		Timestamp: time.Now().UTC(),
		Title:     "AniList Arr Sync: Webhook connection verified successfully.",
	}
	return w.Send(ctx, testEvent)
}

// Send formats the generic JSON payload and posts it with a 10-second timeout.
func (w *WebhookProvider) Send(ctx context.Context, event SyncEvent) error {
	payload, err := BuildWebhookPayload(event)
	if err != nil {
		return fmt.Errorf("failed to build webhook payload: %w", err)
	}

	body, err := json.Marshal(payload)
	if err != nil {
		return fmt.Errorf("failed to marshal webhook payload: %w", err)
	}

	return postJSON(ctx, w.client, w.webhookURL, body, w.headers)
}

// NewProviderFromConnection instantiates the appropriate Provider
// according to the Connection database record.
func NewProviderFromConnection(conn Connection, client *http.Client) (Provider, error) {
	switch strings.ToUpper(conn.Provider) {
	case "DISCORD":
		var cfg DiscordConfig
		if err := json.Unmarshal([]byte(conn.ConfigJSON), &cfg); err != nil {
			return nil, apperror.Wrap("invalid Discord notification configuration", err)
		}
		return NewDiscordProvider(cfg.URL, client)

	case "WEBHOOK":
		var cfg WebhookConfig
		if err := json.Unmarshal([]byte(conn.ConfigJSON), &cfg); err != nil {
			return nil, apperror.Wrap("invalid webhook notification configuration", err)
		}
		return NewWebhookProvider(cfg.URL, cfg.Headers, client)

	default:
		return nil, apperror.New(fmt.Sprintf("unsupported notification provider %q", conn.Provider))
	}
}

// HTTPStatusError represents a non-2xx HTTP response from a webhook endpoint.
type HTTPStatusError struct {
	StatusCode int
	Body       string
}

func (e *HTTPStatusError) Error() string {
	if e.Body == "" {
		return fmt.Sprintf("webhook endpoint returned status %d", e.StatusCode)
	}
	return fmt.Sprintf("webhook endpoint returned status %d: %s", e.StatusCode, e.Body)
}

// PublicMessage returns a concise, sanitized description without exposing response bodies.
func (e *HTTPStatusError) PublicMessage() string {
	switch {
	case e.StatusCode == http.StatusUnauthorized || e.StatusCode == http.StatusForbidden:
		return fmt.Sprintf("Webhook authentication failed (HTTP %d)", e.StatusCode)
	case e.StatusCode == http.StatusNotFound:
		return "Webhook endpoint not found (HTTP 404)"
	case e.StatusCode == http.StatusTooManyRequests:
		return "Webhook endpoint rate-limited the request (HTTP 429)"
	case e.StatusCode >= 500:
		return fmt.Sprintf("Webhook endpoint is temporarily unavailable (HTTP %d)", e.StatusCode)
	default:
		return fmt.Sprintf("Webhook endpoint returned HTTP %d", e.StatusCode)
	}
}

// redactedTransportError preserves Unwrap() for errors.Is/errors.As classification
// while ensuring Error() never exposes raw webhook URL paths or tokens.
type redactedTransportError struct {
	cause error
}

func (e *redactedTransportError) Error() string {
	return fmt.Sprintf("http request failed: %s", logging.RedactError(e.cause, true))
}

func (e *redactedTransportError) Unwrap() error {
	return e.cause
}

func postJSON(
	ctx context.Context,
	client *http.Client,
	endpoint string,
	body []byte,
	headers map[string]string,
) error {
	reqCtx, cancel := context.WithTimeout(logging.WithRedactedOutboundPath(ctx), defaultRequestTimeout)
	defer cancel()

	req, err := http.NewRequestWithContext(reqCtx, http.MethodPost, endpoint, bytes.NewReader(body))
	if err != nil {
		return fmt.Errorf("failed to create http request: %w", err)
	}

	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("User-Agent", "AniList-Arr-Sync-Notifier/1.0")

	for k, v := range headers {
		req.Header.Set(k, v)
	}

	resp, err := client.Do(req)
	if err != nil {
		return &redactedTransportError{cause: err}
	}
	defer func() { _ = resp.Body.Close() }()

	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		respSnippet, _ := io.ReadAll(io.LimitReader(resp.Body, 512))
		return &HTTPStatusError{
			StatusCode: resp.StatusCode,
			Body:       strings.TrimSpace(string(respSnippet)),
		}
	}

	_, _ = io.Copy(io.Discard, resp.Body)
	return nil
}
