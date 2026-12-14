package notification_test

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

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
	var gotDesc string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var buf [8192]byte
		n, _ := r.Body.Read(buf[:])
		gotDesc = string(buf[:n])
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
	if len(gotDesc) == 0 || strings.Contains(gotDesc, strings.Repeat("a", 4050)) {
		t.Fatalf("expected Discord EventSyncError description to be capped <= 4000 chars, payload len=%d", len(gotDesc))
	}
}
