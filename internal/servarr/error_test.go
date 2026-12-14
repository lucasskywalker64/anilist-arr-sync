package servarr_test

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/lucasskywalker64/anilist-arr-sync/internal/apperror"
	"github.com/lucasskywalker64/anilist-arr-sync/internal/servarr"
)

func TestSonarrAPIErrorPublicMessageAndRawPreservation(t *testing.T) {
	t.Run("503 drops .NET stack trace and exception message from public output", func(t *testing.T) {
		body := `{"message":"SQLite Error 5: 'database is locked'","description":"System.Data.SQLite.SQLiteException (0x80004005): database is locked\n   at NzbDrone.Core.Datastore.BasicRepository.Insert()"}`
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusServiceUnavailable)
			_, _ = w.Write([]byte(body))
		}))
		defer srv.Close()

		client, err := servarr.NewSonarrClient(srv.URL, "secret-key")
		if err != nil {
			t.Fatalf("NewSonarrClient: %v", err)
		}

		_, err = client.GetTags(context.Background())
		if err == nil {
			t.Fatal("expected error")
		}
		if !strings.Contains(err.Error(), "NzbDrone.Core.Datastore") {
			t.Fatalf("expected raw Error() to preserve stack trace for logs, got: %v", err)
		}
		got := apperror.Message(err, "fallback")
		want := "Sonarr is temporarily unavailable (HTTP 503)"
		if got != want {
			t.Fatalf("PublicMessage = %q, want %q", got, want)
		}
	})

	t.Run("400 validation array extracts concise errorMessage", func(t *testing.T) {
		body := `[{"propertyName":"Path","errorMessage":"Path is already configured for an existing series","attemptedValue":"/tv/foo"}]`
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(http.StatusBadRequest)
			_, _ = w.Write([]byte(body))
		}))
		defer srv.Close()

		client, err := servarr.NewSonarrClient(srv.URL, "secret-key")
		if err != nil {
			t.Fatalf("NewSonarrClient: %v", err)
		}
		_, err = client.GetTags(context.Background())
		if err == nil {
			t.Fatal("expected error")
		}
		got := apperror.Message(err, "fallback")
		want := "Sonarr rejected the request: Path is already configured for an existing series"
		if got != want {
			t.Fatalf("PublicMessage = %q, want %q", got, want)
		}
	})

	t.Run("400 object drops description stack trace", func(t *testing.T) {
		body := `{"message":"Series already exists\nin library","description":"System.Exception: stack trace here"}`
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(http.StatusBadRequest)
			_, _ = w.Write([]byte(body))
		}))
		defer srv.Close()

		client, err := servarr.NewSonarrClient(srv.URL, "secret-key")
		if err != nil {
			t.Fatalf("NewSonarrClient: %v", err)
		}
		_, err = client.GetTags(context.Background())
		if err == nil {
			t.Fatal("expected error")
		}
		got := apperror.Message(err, "fallback")
		want := "Sonarr rejected the request: Series already exists in library"
		if got != want {
			t.Fatalf("PublicMessage = %q, want %q", got, want)
		}
		if strings.Contains(got, "System.Exception") {
			t.Fatalf("PublicMessage leaked description: %q", got)
		}
	})

	t.Run("401/404/409 preserve sentinel errors, service name, and capped body", func(t *testing.T) {
		oversized := strings.Repeat("x", 100*1024)
		cases := []struct {
			status   int
			sentinel error
			wantMsg  string
		}{
			{http.StatusUnauthorized, servarr.ErrUnauthorized, "Radarr authentication failed (HTTP 401): check API key"},
			{http.StatusNotFound, servarr.ErrNotFound, "Radarr resource not found (HTTP 404)"},
			{http.StatusConflict, servarr.ErrConflict, "Radarr update conflict (HTTP 409)"},
		}
		for _, tc := range cases {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.WriteHeader(tc.status)
				_, _ = w.Write([]byte(oversized))
			}))
			client, err := servarr.NewRadarrClient(srv.URL, "secret-key")
			if err != nil {
				srv.Close()
				t.Fatalf("NewRadarrClient: %v", err)
			}
			_, err = client.GetTags(context.Background())
			srv.Close()
			if !errors.Is(err, tc.sentinel) {
				t.Fatalf("status %d: expected errors.Is(%v), got %v", tc.status, tc.sentinel, err)
			}
			var apiErr *servarr.APIError
			if !errors.As(err, &apiErr) {
				t.Fatalf("status %d: expected *servarr.APIError, got %T", tc.status, err)
			}
			if len(apiErr.Message) != 64*1024 {
				t.Fatalf("status %d: expected body capped at 64 KiB, got %d", tc.status, len(apiErr.Message))
			}
			if got := apperror.Message(err, "fallback"); got != tc.wantMsg {
				t.Fatalf("status %d: PublicMessage = %q, want %q", tc.status, got, tc.wantMsg)
			}
		}
	})
}

func TestTestConnectionPreservesRawCauseAndPublicMessage(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusUnauthorized)
		_, _ = w.Write([]byte(`{"message":"Invalid API key"}`))
	}))
	defer srv.Close()

	client, err := servarr.NewClient(srv.URL, "bad-key")
	if err != nil {
		t.Fatalf("NewClient: %v", err)
	}
	_, err = client.TestConnection(context.Background(), "Sonarr")
	if err == nil {
		t.Fatal("expected error")
	}
	if !errors.Is(err, servarr.ErrUnauthorized) {
		t.Fatalf("expected TestConnection error to wrap ErrUnauthorized, got %v", err)
	}
	if !strings.Contains(err.Error(), "Invalid API key") {
		t.Fatalf("expected raw Error() to include upstream body for logs, got %v", err)
	}
	wantPublic := "could not load system status from Sonarr (HTTP 401)"
	if got := apperror.Message(err, "fallback"); got != wantPublic {
		t.Fatalf("PublicMessage = %q, want %q", got, wantPublic)
	}
}
