package main

import (
	"bytes"
	"context"
	"io"
	"net/http"
	"path/filepath"
	"strings"
	"testing"

	"github.com/lucasskywalker64/anilist-arr-sync/internal/config"
	"github.com/lucasskywalker64/anilist-arr-sync/internal/diagnostics"
)

func TestRuntimeCLISyncPersistsOperationAndPrintsOperationID(t *testing.T) {
	dir := t.TempDir()
	cfg := config.NewDefault()
	cfg.APIKey = "cli-diag-key"
	cfg.AniListUsername = "cli-user"
	cfg.SonarrURL = "http://sonarr.example"
	cfg.SonarrAPIKey = "sonarr-key"
	cfgPath := filepath.Join(dir, "config.xml")
	if err := config.Save(cfgPath, cfg); err != nil {
		t.Fatal(err)
	}

	r, err := bootstrap(t.Context(), options{}, runtimePaths{data: dir, config: cfgPath})
	if err != nil {
		t.Fatal(err)
	}
	r.client.Transport = runtimeTransportFunc(func(req *http.Request) (*http.Response, error) {
		if req.Method == http.MethodGet {
			return &http.Response{
				StatusCode: http.StatusOK,
				Header:     http.Header{"ETag": []string{`"etag-1"`}},
				Body:       io.NopCloser(strings.NewReader(`[{"anilist_id":1,"tvdb_id":10,"type":"TV"}]`)),
			}, nil
		}
		return &http.Response{
			StatusCode: http.StatusOK,
			Header:     http.Header{"X-RateLimit-Limit": []string{"90"}, "X-RateLimit-Remaining": []string{"88"}},
			Body:       io.NopCloser(strings.NewReader(`{"data":{"MediaListCollection":{"hasNextChunk":false,"lists":[]}}}`)),
		}, nil
	})

	var out bytes.Buffer
	if err := r.syncOnce(t.Context(), &out); err != nil {
		t.Fatalf("syncOnce: %v", err)
	}
	if !strings.Contains(out.String(), "operationId=") {
		t.Fatalf("expected operationId in CLI output, got: %s", out.String())
	}
	if err := r.close(); err != nil {
		t.Fatalf("close runtime: %v", err)
	}

	// Re-open logs.db after CLI exit to verify Operation timeline and shutdown rollup were durably persisted.
	store, err := diagnostics.OpenStore(filepath.Join(dir, "logs.db"), diagnostics.StoreConfig{})
	if err != nil {
		t.Fatalf("reopen logs.db: %v", err)
	}
	defer func() { _ = store.Close() }()

	ops, err := store.ListOperations(context.Background(), diagnostics.OperationsQuery{Limit: 10}, "new-boot", nil)
	if err != nil || len(ops.Items) != 1 {
		t.Fatalf("expected 1 persisted CLI operation, got %+v err=%v", ops, err)
	}
	op := ops.Items[0]
	if op.Trigger != "CLI" || op.Outcome != diagnostics.OutcomeSuccess || op.Coverage != diagnostics.CoverageComplete {
		t.Fatalf("unexpected CLI operation summary: %+v", op)
	}
	if !strings.Contains(out.String(), "operationId="+op.OperationID) {
		t.Fatalf("CLI stdout operationId did not match persisted %s: %s", op.OperationID, out.String())
	}
	if op.SyncRunID == nil || *op.SyncRunID != 1 {
		t.Fatalf("expected committed syncRunId=1 on CLI operation, got %v", op.SyncRunID)
	}

	hist, err := store.ListHistory(context.Background(), diagnostics.HistoryQuery{Limit: 10})
	if err != nil || len(hist.Items) == 0 {
		t.Fatalf("expected shutdown rollup persisted in logs.db, got %+v err=%v", hist, err)
	}
}
