package fribb

import (
	"context"
	"database/sql"
	"io"
	"net/http"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/lucasskywalker64/anilist-arr-sync/internal/diagnostics"
	"github.com/lucasskywalker64/anilist-arr-sync/internal/storage"
)

type diagRoundTripFunc func(*http.Request) (*http.Response, error)

func (f diagRoundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

type delayedReader struct {
	r       io.Reader
	delay   time.Duration
	delayed bool
}

func (d *delayedReader) Read(p []byte) (int, error) {
	if !d.delayed {
		d.delayed = true
		time.Sleep(d.delay)
	}
	return d.r.Read(p)
}

func newFribbDiagTestEnv(t *testing.T) (*storage.DB, *diagnostics.Recorder) {
	t.Helper()
	db, err := storage.Open(":memory:")
	if err != nil {
		t.Fatalf("open db: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })

	store, err := diagnostics.OpenStore(filepath.Join(t.TempDir(), "logs.db"), diagnostics.StoreConfig{})
	if err != nil {
		t.Fatalf("open diag store: %v", err)
	}
	t.Cleanup(func() { _ = store.Close() })

	rec := diagnostics.NewRecorder(store, diagnostics.WithRollupInterval(0))
	t.Cleanup(func() { _ = rec.Close(context.Background()) })
	return db, rec
}

func findFailureEvent(events []diagnostics.OperationEvent) *diagnostics.OperationEvent {
	for i := range events {
		if events[i].Event == diagnostics.EventFailureDetail {
			return &events[i]
		}
	}
	return nil
}

func TestFribbDiagnosticsBodyReadTimingSeparatedFromDecode(t *testing.T) {
	db, rec := newFribbDiagTestEnv(t)

	const readDelay = 60 * time.Millisecond
	payload := `[{"anilist_id":1,"thetvdb_id":100,"type":"TV"},{"anilist_id":2,"themoviedb_id":200,"type":"MOVIE"}]`
	client := &http.Client{
		Transport: diagRoundTripFunc(func(_ *http.Request) (*http.Response, error) {
			return &http.Response{
				StatusCode: http.StatusOK,
				Header:     http.Header{"ETag": []string{`"v1"`}},
				Body:       io.NopCloser(&delayedReader{r: strings.NewReader(payload), delay: readDelay}),
			}, nil
		}),
	}

	loader := NewLoader(db, WithHTTPClient(client), WithURL("http://fribb.local/anime-list.json"))
	ctx, op := rec.StartOperation(context.Background(), diagnostics.OperationStartParams{
		Kind:    diagnostics.OperationKindSync,
		Trigger: "manual",
	})
	res, err := loader.Sync(ctx)
	if err != nil {
		t.Fatalf("Sync failed: %v", err)
	}
	if res.EntryCount != 2 {
		t.Fatalf("expected 2 entries, got %d", res.EntryCount)
	}
	op.Finish(diagnostics.OutcomeSuccess, "")
	_ = rec.Flush(context.Background())

	detail, err := rec.GetOperation(context.Background(), op.ID())
	if err != nil {
		t.Fatalf("GetOperation: %v", err)
	}
	dep := detail.Stats.Dependencies["fribb.fetch_dataset"]
	if dep.Attempts != 1 || dep.Status2xx != 1 || dep.Errors != 0 {
		t.Fatalf("unexpected fribb dependency stats: %+v", dep)
	}
	if dep.NetworkDurationMs < 50 {
		t.Fatalf("expected body read delay in NetworkDurationMs (>=50ms), got %+v", dep)
	}
	if dep.DecodeDurationMs >= 40 {
		t.Fatalf("expected body read delay excluded from DecodeDurationMs (<40ms), got %+v", dep)
	}
	if detail.Stats.Mapping.Outcome != diagnostics.MappingRefreshed || detail.Stats.Mapping.FribbRows != 2 {
		t.Fatalf("unexpected mapping stats: %+v", detail.Stats.Mapping)
	}
}

func TestFribbDiagnosticsStagingDBErrorClassifiedAsDBError(t *testing.T) {
	db, rec := newFribbDiagTestEnv(t)

	client := &http.Client{
		Transport: diagRoundTripFunc(func(_ *http.Request) (*http.Response, error) {
			return &http.Response{
				StatusCode: http.StatusOK,
				Header:     http.Header{"ETag": []string{`"v1"`}},
				Body:       io.NopCloser(strings.NewReader(`[{"anilist_id":1,"thetvdb_id":100,"type":"TV"}]`)),
			}, nil
		}),
	}
	loader := NewLoader(db, WithHTTPClient(client), WithURL("http://fribb.local/anime-list.json"))
	if err := loader.initStagingTable(context.Background()); err != nil {
		t.Fatalf("initStagingTable: %v", err)
	}
	if err := db.Write(context.Background(), func(ctx context.Context, tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `
			CREATE TRIGGER fail_fribb_staging BEFORE INSERT ON fribb_entries_staging
			BEGIN
				SELECT RAISE(ABORT, 'injected staging error');
			END;
		`)
		return err
	}); err != nil {
		t.Fatalf("create trigger: %v", err)
	}

	ctx, op := rec.StartOperation(context.Background(), diagnostics.OperationStartParams{
		Kind:    diagnostics.OperationKindSync,
		Trigger: "manual",
	})
	if _, err := loader.Sync(ctx); err == nil {
		t.Fatal("expected staging DB error")
	}
	op.Finish(diagnostics.OutcomeFailed, diagnostics.ReasonDBError)
	_ = rec.Flush(context.Background())

	detail, err := rec.GetOperation(context.Background(), op.ID())
	if err != nil {
		t.Fatalf("GetOperation: %v", err)
	}
	failEv := findFailureEvent(detail.Events)
	if failEv == nil {
		t.Fatalf("expected failure.detail event, got %+v", detail.Events)
	}
	if failEv.ReasonCode != diagnostics.ReasonDBError {
		t.Fatalf("expected ReasonDBError for staging failure, got %+v", failEv)
	}
	if failEv.Target != "storage" {
		t.Fatalf("expected failure target storage, got %+v", failEv)
	}
	dep := detail.Stats.Dependencies["fribb.fetch_dataset"]
	if dep.Attempts != 1 || dep.Status2xx != 1 || dep.Errors != 0 {
		t.Fatalf("expected HTTP dependency call recorded as non-HTTP error on local DB staging error, got %+v", dep)
	}
}

func TestFribbDiagnosticsCommitFailureStillRecordsCompletedHTTPCall(t *testing.T) {
	db, rec := newFribbDiagTestEnv(t)

	if err := db.Write(context.Background(), func(ctx context.Context, tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `
			CREATE TRIGGER fail_fribb_commit BEFORE INSERT ON fribb_entries
			BEGIN
				SELECT RAISE(ABORT, 'injected commit error');
			END;
		`)
		return err
	}); err != nil {
		t.Fatalf("create trigger: %v", err)
	}

	client := &http.Client{
		Transport: diagRoundTripFunc(func(_ *http.Request) (*http.Response, error) {
			return &http.Response{
				StatusCode: http.StatusOK,
				Header:     http.Header{"ETag": []string{`"v1"`}},
				Body:       io.NopCloser(strings.NewReader(`[{"anilist_id":1,"thetvdb_id":100,"type":"TV"}]`)),
			}, nil
		}),
	}
	loader := NewLoader(db, WithHTTPClient(client), WithURL("http://fribb.local/anime-list.json"))

	ctx, op := rec.StartOperation(context.Background(), diagnostics.OperationStartParams{
		Kind:    diagnostics.OperationKindSync,
		Trigger: "manual",
	})
	if _, err := loader.Sync(ctx); err == nil {
		t.Fatal("expected commit failure")
	}
	op.Finish(diagnostics.OutcomeFailed, diagnostics.ReasonDBError)
	_ = rec.Flush(context.Background())

	detail, err := rec.GetOperation(context.Background(), op.ID())
	if err != nil {
		t.Fatalf("GetOperation: %v", err)
	}
	dep := detail.Stats.Dependencies["fribb.fetch_dataset"]
	if dep.Attempts != 1 || dep.Status2xx != 1 || dep.Errors != 0 {
		t.Fatalf("expected completed Fribb HTTP dependency call recorded once on commit failure, got %+v", dep)
	}
	failEv := findFailureEvent(detail.Events)
	if failEv == nil || failEv.ReasonCode != diagnostics.ReasonDBError || failEv.Operation != "fribb.commit_dataset" {
		t.Fatalf("expected commit DB failure.detail event, got %+v", failEv)
	}
}

func TestFribbDiagnosticsNotModifiedReportsZeroIngestedRows(t *testing.T) {
	db, rec := newFribbDiagTestEnv(t)

	calls := 0
	client := &http.Client{
		Transport: diagRoundTripFunc(func(_ *http.Request) (*http.Response, error) {
			calls++
			if calls == 1 {
				return &http.Response{
					StatusCode: http.StatusOK,
					Header:     http.Header{"ETag": []string{`"v1"`}},
					Body:       io.NopCloser(strings.NewReader(`[{"anilist_id":1,"thetvdb_id":100,"type":"TV"}]`)),
				}, nil
			}
			return &http.Response{
				StatusCode: http.StatusNotModified,
				Header:     http.Header{"ETag": []string{`"v1"`}},
				Body:       io.NopCloser(strings.NewReader("")),
			}, nil
		}),
	}
	loader := NewLoader(db, WithHTTPClient(client), WithURL("http://fribb.local/anime-list.json"))
	if _, err := loader.Sync(context.Background()); err != nil {
		t.Fatalf("initial Sync failed: %v", err)
	}

	ctx, op := rec.StartOperation(context.Background(), diagnostics.OperationStartParams{
		Kind:    diagnostics.OperationKindSync,
		Trigger: "manual",
	})
	res, err := loader.Sync(ctx)
	if err != nil {
		t.Fatalf("304 Sync failed: %v", err)
	}
	if !res.NotModified || res.EntryCount != 1 {
		t.Fatalf("unexpected 304 result: %+v", res)
	}
	op.Finish(diagnostics.OutcomeSuccess, "")
	_ = rec.Flush(context.Background())

	detail, err := rec.GetOperation(context.Background(), op.ID())
	if err != nil {
		t.Fatalf("GetOperation: %v", err)
	}
	if detail.Stats.Mapping.Outcome != diagnostics.MappingNotModified {
		t.Fatalf("expected MappingNotModified, got %+v", detail.Stats.Mapping)
	}
	if detail.Stats.Mapping.FribbRows != 0 || detail.Stats.Mapping.FribbRowsPerSec != 0 {
		t.Fatalf("expected zero ingested rows/throughput on 304, got %+v", detail.Stats.Mapping)
	}
	dep := detail.Stats.Dependencies["fribb.fetch_dataset"]
	if dep.Attempts != 1 || dep.Status304 != 1 || dep.Errors != 0 {
		t.Fatalf("expected 304 dependency call recorded, got %+v", dep)
	}

	// Verify 304 metadata DB update failure still records the completed 304 HTTP dependency call.
	if err := db.Write(context.Background(), func(ctx context.Context, tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `
			CREATE TRIGGER fail_fribb_meta_update BEFORE UPDATE ON fribb_meta
			BEGIN
				SELECT RAISE(ABORT, 'injected meta update error');
			END;
		`)
		return err
	}); err != nil {
		t.Fatalf("create trigger: %v", err)
	}
	ctx2, op2 := rec.StartOperation(context.Background(), diagnostics.OperationStartParams{
		Kind:    diagnostics.OperationKindSync,
		Trigger: "manual",
	})
	if _, err := loader.Sync(ctx2); err == nil {
		t.Fatal("expected 304 metadata update error")
	}
	op2.Finish(diagnostics.OutcomeFailed, diagnostics.ReasonDBError)
	_ = rec.Flush(context.Background())

	detail2, err := rec.GetOperation(context.Background(), op2.ID())
	if err != nil {
		t.Fatalf("GetOperation 2: %v", err)
	}
	dep2 := detail2.Stats.Dependencies["fribb.fetch_dataset"]
	if dep2.Attempts != 1 || dep2.Status304 != 1 || dep2.Errors != 0 {
		t.Fatalf("expected 304 dependency call recorded on meta DB failure, got %+v", dep2)
	}
	failEv2 := findFailureEvent(detail2.Events)
	if failEv2 == nil || failEv2.ReasonCode != diagnostics.ReasonDBError {
		t.Fatalf("expected ReasonDBError on 304 meta failure, got %+v", failEv2)
	}
}
