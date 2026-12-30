package notification_test

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/lucasskywalker64/anilist-arr-sync/internal/apperror"
	"github.com/lucasskywalker64/anilist-arr-sync/internal/notification"
)

func TestWebhookHTTPStatusErrorSanitizesBodyAndPreservesRaw(t *testing.T) {
	rawBody := `{"code":50027,"message":"Invalid Webhook Token","stack":"internal trace"}`
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusUnauthorized)
		_, _ = w.Write([]byte(rawBody))
	}))
	defer srv.Close()

	provider, err := notification.NewWebhookProvider(srv.URL+"/hooks/secret-token-123", nil, srv.Client())
	if err != nil {
		t.Fatalf("NewWebhookProvider: %v", err)
	}

	err = provider.Test(context.Background())
	if err == nil {
		t.Fatal("expected error")
	}
	var statusErr *notification.HTTPStatusError
	if !errors.As(err, &statusErr) || statusErr.StatusCode != http.StatusUnauthorized {
		t.Fatalf("expected *notification.HTTPStatusError 401, got %T (%v)", err, err)
	}
	if !strings.Contains(err.Error(), "Invalid Webhook Token") {
		t.Fatalf("expected raw Error() to retain response body for logs, got %v", err)
	}
	pub := apperror.Message(err, "fallback")
	if strings.Contains(pub, "Invalid Webhook Token") || strings.Contains(pub, "secret-token-123") {
		t.Fatalf("PublicMessage leaked upstream body or token: %q", pub)
	}
	if pub != "Webhook authentication failed (HTTP 401)" {
		t.Fatalf("PublicMessage = %q, want %q", pub, "Webhook authentication failed (HTTP 401)")
	}
}

func TestWebhookTransportErrorPreservesUnwrapAndRedactsToken(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		time.Sleep(200 * time.Millisecond)
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()

	client := &http.Client{Timeout: 20 * time.Millisecond}
	provider, err := notification.NewWebhookProvider(srv.URL+"/hooks/super-secret-token", nil, client)
	if err != nil {
		t.Fatalf("NewWebhookProvider: %v", err)
	}

	err = provider.Test(context.Background())
	if err == nil {
		t.Fatal("expected timeout error")
	}
	if strings.Contains(err.Error(), "super-secret-token") {
		t.Fatalf("Error() leaked webhook token: %v", err)
	}
	if !apperror.IsTimeout(err) {
		t.Fatalf("expected IsTimeout(err) == true via Unwrap, got false for: %v", err)
	}
	if got := apperror.Message(err, "fallback"); got != "request timed out" {
		t.Fatalf("PublicMessage = %q, want %q", got, "request timed out")
	}
}

func TestDiscordSyncErrorTruncatesOverlongDescription(t *testing.T) {
	longErr := strings.Repeat("a", 5000)
	bodyCh := make(chan []byte, 1)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, err := io.ReadAll(r.Body)
		if err != nil {
			t.Errorf("read request body: %v", err)
		}
		bodyCh <- b
		w.WriteHeader(http.StatusNoContent)
	}))
	defer srv.Close()

	provider, err := notification.NewDiscordProvider(srv.URL+"/api/webhooks/1/tok", srv.Client())
	if err != nil {
		t.Fatalf("NewDiscordProvider: %v", err)
	}
	if err := provider.Send(context.Background(), notification.SyncEvent{
		Type:  notification.EventSyncError,
		Error: longErr,
	}); err != nil {
		t.Fatalf("Send: %v", err)
	}

	rawBody := <-bodyCh
	var payload notification.DiscordPayload
	if err := json.Unmarshal(rawBody, &payload); err != nil {
		t.Fatalf("unmarshal discord payload: %v", err)
	}
	if len(payload.Embeds) != 1 {
		t.Fatalf("expected 1 embed, got %d", len(payload.Embeds))
	}
	desc := payload.Embeds[0].Description
	if got := utf8.RuneCountInString(desc); got != 4000 {
		t.Fatalf("expected Discord EventSyncError description rune count == 4000, got %d", got)
	}
	if !strings.HasSuffix(desc, "...") {
		t.Fatalf("expected truncated description to end with '...', got suffix %q", desc[len(desc)-10:])
	}
}

func TestWebhookProviderRejectsInvalidHeadersAsExplicitValidation(t *testing.T) {
	secretVal := "Bearer secret-val\r\nInjected: yes"
	_, err := notification.NewWebhookProvider("https://example.com/hook", map[string]string{"Authorization": secretVal}, nil)
	if err == nil {
		t.Fatal("expected error for header value containing CRLF")
	}
	if !apperror.IsExplicit(err) || apperror.IsTransport(err) {
		t.Fatalf("expected explicit validation error (not transport), got %v", err)
	}
	if strings.Contains(err.Error(), "secret-val") {
		t.Fatalf("error echoed header value: %v", err)
	}

	_, err = notification.NewWebhookProvider("https://example.com/hook", map[string]string{"Bad Header": "ok"}, nil)
	if err == nil || !apperror.IsExplicit(err) {
		t.Fatalf("expected explicit validation error for invalid header name, got %v", err)
	}
}
