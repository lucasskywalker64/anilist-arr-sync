package apperror_test

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/url"
	"testing"

	"github.com/lucasskywalker64/anilist-arr-sync/internal/apperror"
)

type fakeUpstreamErr struct {
	raw    string
	public string
}

func (e *fakeUpstreamErr) Error() string         { return e.raw }
func (e *fakeUpstreamErr) PublicMessage() string { return e.public }

type timeoutNetErr struct{}

func (timeoutNetErr) Error() string   { return "i/o timeout" }
func (timeoutNetErr) Timeout() bool   { return true }
func (timeoutNetErr) Temporary() bool { return true }

func TestMessageResolvesPublicMessager(t *testing.T) {
	upstream := &fakeUpstreamErr{
		raw:    "servarr api error: status 503: System.Data.SQLite.SQLiteException stack trace",
		public: "Sonarr is temporarily unavailable (HTTP 503)",
	}
	wrapped := fmt.Errorf("add series: %w", upstream)

	got := apperror.Message(wrapped, "Could not add series. Check logs for details.")
	if got != "Sonarr is temporarily unavailable (HTTP 503)" {
		t.Fatalf("Message() = %q, want upstream public message", got)
	}
}

func TestWrapOverridesInnerPublicMessagerAndPreservesCause(t *testing.T) {
	inner := &fakeUpstreamErr{
		raw:    "raw upstream failure",
		public: "Sonarr is temporarily unavailable (HTTP 503)",
	}
	outer := apperror.Wrap("Add outcome is pending verification; cancel or retry this preparation", inner)

	if got := apperror.Message(outer, "fallback"); got != "Add outcome is pending verification; cancel or retry this preparation" {
		t.Fatalf("Message() = %q, want outer wrapped message", got)
	}
	if !errors.Is(outer, inner) {
		t.Fatal("expected errors.Is to match wrapped cause")
	}
	if !apperror.IsExplicit(outer) {
		t.Fatal("expected IsExplicit to be true for apperror.Wrap")
	}
	if !apperror.HasCause(outer) {
		t.Fatal("expected HasCause to be true for apperror.Wrap with non-nil cause")
	}
	if apperror.IsExplicit(inner) {
		t.Fatal("expected IsExplicit to be false for upstream PublicMessager")
	}
	pureWrapped := fmt.Errorf("context: %w", apperror.New("bad input"))
	if !apperror.IsExplicit(pureWrapped) || apperror.HasCause(pureWrapped) {
		t.Fatal("expected fmt.Errorf wrapping apperror.New to have IsExplicit=true and HasCause=false")
	}
}

func TestMessageClassifiesStdlibTransportAndTimeouts(t *testing.T) {
	tests := []struct {
		name      string
		err       error
		want      string
		timeout   bool
		transport bool
	}{
		{
			name:      "deadline exceeded",
			err:       fmt.Errorf("query: %w", context.DeadlineExceeded),
			want:      "request timed out",
			timeout:   true,
			transport: true,
		},
		{
			name:      "net timeout",
			err:       &url.Error{Op: "Get", URL: "http://127.0.0.1:8989/api", Err: timeoutNetErr{}},
			want:      "request timed out",
			timeout:   true,
			transport: true,
		},
		{
			name:      "dns error",
			err:       &url.Error{Op: "Get", URL: "http://sonarr.local/api", Err: &net.DNSError{Err: "no such host", Name: "sonarr.local"}},
			want:      "could not connect to remote service",
			timeout:   false,
			transport: true,
		},
		{
			name:      "op error",
			err:       &net.OpError{Op: "dial", Net: "tcp", Err: errors.New("connection refused")},
			want:      "could not connect to remote service",
			timeout:   false,
			transport: true,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := apperror.Message(tc.err, "fallback"); got != tc.want {
				t.Fatalf("Message() = %q, want %q", got, tc.want)
			}
			if got := apperror.IsTimeout(tc.err); got != tc.timeout {
				t.Fatalf("IsTimeout() = %v, want %v", got, tc.timeout)
			}
			if got := apperror.IsTransport(tc.err); got != tc.transport {
				t.Fatalf("IsTransport() = %v, want %v", got, tc.transport)
			}
		})
	}
}

func TestMessageFallsBackForInternalErrors(t *testing.T) {
	sqlLike := errors.New("SQL logic error: database is locked (5) (SQLITE_BUSY)")
	fallback := "Could not save review state. Check logs for details."

	if got := apperror.Message(sqlLike, fallback); got != fallback {
		t.Fatalf("Message() = %q, want fallback %q", got, fallback)
	}
	if apperror.IsTimeout(sqlLike) || apperror.IsTransport(sqlLike) || apperror.IsExplicit(sqlLike) {
		t.Fatal("expected internal error not to match timeout/transport/explicit")
	}
}
