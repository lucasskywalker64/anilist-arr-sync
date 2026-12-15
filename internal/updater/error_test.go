package updater_test

import (
	"context"
	"crypto/rand"
	"errors"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"

	"aead.dev/minisign"
	"github.com/lucasskywalker64/anilist-arr-sync/internal/apperror"
	"github.com/lucasskywalker64/anilist-arr-sync/internal/config"
	"github.com/lucasskywalker64/anilist-arr-sync/internal/storage"
	"github.com/lucasskywalker64/anilist-arr-sync/internal/updater"
)

func testMinisignPubKey(t *testing.T) string {
	t.Helper()
	pub, _, err := minisign.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatalf("GenerateKey: %v", err)
	}
	b, err := pub.MarshalText()
	if err != nil {
		t.Fatalf("MarshalText: %v", err)
	}
	return string(b)
}

func TestEngineStatusSanitizesRawDiscoveryAndDBErrors(t *testing.T) {
	db, err := storage.Open(filepath.Join(t.TempDir(), "sync.db"))
	if err != nil {
		t.Fatalf("storage.Open: %v", err)
	}
	defer func() { _ = db.Close() }()

	t.Run("invalid minisign key remains explicit public reason", func(t *testing.T) {
		engine := &updater.Engine{
			Current:   updater.Identity{Version: "v1.0.0", Commit: strings.Repeat("a", 40), Channel: "main"},
			APIBase:   "http://127.0.0.1:1",
			Client:    http.DefaultClient,
			PublicKey: "not-a-valid-key",
			Staging:   t.TempDir(),
			DB:        db,
			Platform:  "linux",
			Arch:      "amd64",
			Config:    func() config.Config { return config.Config{UpdateBranch: "main"} },
			Container: func(string) bool { return false },
		}
		status, err := engine.Status(context.Background())
		if err == nil {
			t.Fatal("expected error")
		}
		if !strings.Contains(status.Reason, "trusted Minisign public key") {
			t.Fatalf("expected Minisign reason preserved, got %q", status.Reason)
		}
		if !apperror.IsExplicit(err) {
			t.Fatalf("expected Minisign error to be explicit apperror, got %T", err)
		}
	})

	t.Run("HTTP 503 release discovery returns clean status reason", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(http.StatusServiceUnavailable)
			_, _ = w.Write([]byte(`<html>503 internal trace</html>`))
		}))
		defer srv.Close()

		engine := &updater.Engine{
			Current:   updater.Identity{Version: "v1.0.0", Commit: strings.Repeat("a", 40), Channel: "main"},
			APIBase:   srv.URL,
			Client:    srv.Client(),
			PublicKey: testMinisignPubKey(t),
			Staging:   t.TempDir(),
			DB:        db,
			Platform:  "linux",
			Arch:      "amd64",
			Config:    func() config.Config { return config.Config{UpdateBranch: "main"} },
			Container: func(string) bool { return false },
		}
		status, err := engine.Status(context.Background())
		if err == nil {
			t.Fatal("expected error")
		}
		var dlErr *updater.DownloadStatusError
		if !errors.As(err, &dlErr) || dlErr.StatusCode != http.StatusServiceUnavailable {
			t.Fatalf("expected *updater.DownloadStatusError 503, got %T (%v)", err, err)
		}
		if status.Reason != "GitHub is temporarily unavailable (HTTP 503)" {
			t.Fatalf("status.Reason = %q, want clean 503 message", status.Reason)
		}
	})

	t.Run("transport failure hides raw URL and socket details from status.Reason", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, _ *http.Request) {}))
		srv.Close()

		engine := &updater.Engine{
			Current:   updater.Identity{Version: "v1.0.0", Commit: strings.Repeat("a", 40), Channel: "main"},
			APIBase:   srv.URL,
			Client:    srv.Client(),
			PublicKey: testMinisignPubKey(t),
			Staging:   t.TempDir(),
			DB:        db,
			Platform:  "linux",
			Arch:      "amd64",
			Config:    func() config.Config { return config.Config{UpdateBranch: "main"} },
			Container: func(string) bool { return false },
		}
		status, err := engine.Status(context.Background())
		if err == nil {
			t.Fatal("expected error")
		}
		if strings.Contains(status.Reason, srv.URL) || strings.Contains(status.Reason, "connect:") {
			t.Fatalf("status.Reason leaked raw transport error: %q", status.Reason)
		}
		if status.Reason != "could not connect to remote service" {
			t.Fatalf("status.Reason = %q, want %q", status.Reason, "could not connect to remote service")
		}
	})

	t.Run("CheckLocalRestrictions sanitizes raw DB errors", func(t *testing.T) {
		closedDB, err := storage.Open(filepath.Join(t.TempDir(), "closed.db"))
		if err != nil {
			t.Fatalf("storage.Open: %v", err)
		}
		_ = closedDB.Close()

		engine := &updater.Engine{
			Staging: t.TempDir(),
			DB:      closedDB,
		}
		st := updater.Status{
			Owner:           "BuiltIn",
			UpdateAvailable: true,
			LatestVersion:   "v2.0.0",
			LatestCommit:    strings.Repeat("b", 40),
		}
		engine.CheckLocalRestrictions(context.Background(), &st)
		if strings.Contains(strings.ToLower(st.Reason), "sql") || strings.Contains(strings.ToLower(st.Reason), "closed") {
			t.Fatalf("status.Reason leaked raw DB error: %q", st.Reason)
		}
		if st.Reason != "Could not verify update cooldown state. Check logs for details." {
			t.Fatalf("status.Reason = %q", st.Reason)
		}
	})
}
