package anilist_test

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/lucasskywalker64/anilist-arr-sync/internal/anilist"
	"github.com/lucasskywalker64/anilist-arr-sync/internal/apperror"
)

func TestAPIErrorAndRateLimitPublicMessages(t *testing.T) {
	t.Run("502 hides raw upstream body", func(t *testing.T) {
		err := &anilist.APIError{StatusCode: http.StatusBadGateway, Message: "<html>502 Bad Gateway stack trace</html>"}
		got := apperror.Message(err, "fallback")
		if got != "AniList is temporarily unavailable (HTTP 502)" {
			t.Fatalf("PublicMessage = %q", got)
		}
		if !strings.Contains(err.Error(), "502 Bad Gateway") {
			t.Fatalf("expected raw Error() to preserve upstream message, got %v", err)
		}
	})

	t.Run("403 temporarily disabled preserves outage hint without raw payload", func(t *testing.T) {
		err := &anilist.APIError{StatusCode: http.StatusForbidden, Message: "The API is temporarily disabled for maintenance."}
		got := apperror.Message(err, "fallback")
		if !strings.Contains(strings.ToLower(got), "temporarily disabled") {
			t.Fatalf("PublicMessage = %q, want 'temporarily disabled'", got)
		}
	})

	t.Run("rate limit error returns clean retry message", func(t *testing.T) {
		err := &anilist.RateLimitError{RetryAfter: 12 * time.Second}
		got := apperror.Message(err, "fallback")
		if got != "AniList is rate-limiting requests. Try again in 12 seconds." {
			t.Fatalf("PublicMessage = %q", got)
		}
	})
}

func TestFetchProfilePreservesRawCauseOnTransportFailure(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, _ *http.Request) {}))
	srv.Close() // force immediate connection refused

	client := anilist.NewClient(srv.URL)
	_, err := client.FetchProfile(context.Background(), "tester")
	if err == nil {
		t.Fatal("expected error")
	}
	if got := apperror.Message(err, "fallback"); got != "could not reach AniList" {
		t.Fatalf("PublicMessage = %q, want %q", got, "could not reach AniList")
	}
	if !apperror.IsTransport(err) {
		t.Fatalf("expected wrapped transport error for diagnostics/status mapping, got: %v", err)
	}
	if !strings.Contains(err.Error(), "execute http request") && !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("expected raw Error() to retain transport cause, got: %v", err)
	}
}
