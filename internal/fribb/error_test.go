package fribb_test

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"testing"

	"github.com/lucasskywalker64/anilist-arr-sync/internal/apperror"
	"github.com/lucasskywalker64/anilist-arr-sync/internal/fribb"
	"github.com/lucasskywalker64/anilist-arr-sync/internal/storage"
)

func TestLoaderSyncHTTPStatusErrorPublicMessage(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusBadGateway)
	}))
	defer srv.Close()

	db, err := storage.Open(filepath.Join(t.TempDir(), "sync.db"))
	if err != nil {
		t.Fatalf("storage.Open: %v", err)
	}
	defer func() { _ = db.Close() }()

	loader := fribb.NewLoader(db, fribb.WithURL(srv.URL), fribb.WithHTTPClient(srv.Client()))
	_, err = loader.Sync(context.Background())
	if err == nil {
		t.Fatal("expected error")
	}
	var statusErr *fribb.HTTPStatusError
	if !errors.As(err, &statusErr) || statusErr.StatusCode != http.StatusBadGateway {
		t.Fatalf("expected *fribb.HTTPStatusError 502, got %T (%v)", err, err)
	}
	want := "Anime mapping source is temporarily unavailable (HTTP 502)"
	if got := apperror.Message(err, "fallback"); got != want {
		t.Fatalf("PublicMessage = %q, want %q", got, want)
	}
}
