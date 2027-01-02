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

func TestRuntimeFribbMappingPrepFailureAndFallback(t *testing.T) {
	dir := t.TempDir()
	cfg := config.NewDefault()
	cfg.APIKey = "fribb-diag-key"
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
	defer func() { _ = r.close() }()

	failFribb := true
	r.client.Transport = runtimeTransportFunc(func(req *http.Request) (*http.Response, error) {
		if req.Method == http.MethodGet {
			if failFribb {
				return &http.Response{
					StatusCode: http.StatusServiceUnavailable,
					Header:     make(http.Header),
					Body:       io.NopCloser(strings.NewReader("unavailable")),
				}, nil
			}
			return &http.Response{
				StatusCode: http.StatusOK,
				Header:     http.Header{"ETag": []string{`"etag-2"`}},
				Body:       io.NopCloser(strings.NewReader(`[{"anilist_id":10,"tvdb_id":100,"type":"TV"},{"anilist_id":11,"tvdb_id":101,"type":"TV"}]`)),
			}, nil
		}
		return &http.Response{
			StatusCode: http.StatusOK,
			Header:     make(http.Header),
			Body:       io.NopCloser(strings.NewReader(`{"data":{"MediaListCollection":{"hasNextChunk":false,"lists":[]}}}`)),
		}, nil
	})

	// 1. No cached mappings + Fribb 503 -> failed mapping preparation (unavailable).
	var out bytes.Buffer
	if err := r.syncOnce(t.Context(), &out); err == nil {
		t.Fatalf("expected syncOnce to fail when Fribb unavailable without cache")
	}

	// 2. Fribb succeeds -> refreshed mapping outcome with batch count and rows.
	failFribb = false
	out.Reset()
	if err := r.syncOnce(t.Context(), &out); err != nil {
		t.Fatalf("expected syncOnce to succeed on Fribb refresh: %v", err)
	}

	// 3. Fribb fails again while cache is populated -> fallback mapping outcome.
	failFribb = true
	out.Reset()
	if err := r.syncOnce(t.Context(), &out); err != nil {
		t.Fatalf("expected syncOnce to fall back to cached mappings: %v", err)
	}

	diagRec := r.logMgr.Diagnostics()
	_ = diagRec.Flush(t.Context())
	page, err := diagRec.ListOperations(t.Context(), diagnostics.OperationsQuery{Limit: 10})
	if err != nil || len(page.Items) != 3 {
		t.Fatalf("expected 3 CLI operations, got %+v err=%v", page, err)
	}
	// Newest-first: [0]=fallback, [1]=refreshed, [2]=unavailable.
	dFallback, _ := diagRec.GetOperation(t.Context(), page.Items[0].OperationID)
	dRefreshed, _ := diagRec.GetOperation(t.Context(), page.Items[1].OperationID)
	dUnavail, _ := diagRec.GetOperation(t.Context(), page.Items[2].OperationID)

	if dUnavail.Outcome != diagnostics.OutcomeFailed || dUnavail.Stats.Mapping.Outcome != diagnostics.MappingUnavailable {
		t.Fatalf("expected unavailable failed op, got outcome=%s mapping=%+v", dUnavail.Outcome, dUnavail.Stats.Mapping)
	}
	if dRefreshed.Outcome != diagnostics.OutcomeSuccess || dRefreshed.Stats.Mapping.Outcome != diagnostics.MappingRefreshed || dRefreshed.Stats.Mapping.FribbRows != 2 || dRefreshed.Stats.Mapping.FribbBatches != 1 {
		t.Fatalf("expected refreshed op with 2 rows / 1 batch, got %+v", dRefreshed.Stats.Mapping)
	}
	if dFallback.Outcome != diagnostics.OutcomeSuccess || dFallback.Stats.Mapping.Outcome != diagnostics.MappingFallback || dFallback.Stats.Mapping.FribbRows != 0 || dFallback.Stats.Mapping.FribbRowsPerSec != 0 {
		t.Fatalf("expected fallback op with 0 ingested rows, got outcome=%s mapping=%+v", dFallback.Outcome, dFallback.Stats.Mapping)
	}
}
