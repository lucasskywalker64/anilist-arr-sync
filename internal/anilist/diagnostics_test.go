package anilist

import (
	"context"
	"net/http"
	"path/filepath"
	"testing"

	"github.com/lucasskywalker64/anilist-arr-sync/internal/diagnostics"
)

type diagRoundTripFunc func(*http.Request) (*http.Response, error)

func (f diagRoundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

type errReadCloser struct {
	err error
}

func (e errReadCloser) Read(_ []byte) (int, error) { return 0, e.err }
func (e errReadCloser) Close() error               { return nil }

type timeoutNetErr struct{}

func (timeoutNetErr) Error() string   { return "i/o timeout" }
func (timeoutNetErr) Timeout() bool   { return true }
func (timeoutNetErr) Temporary() bool { return true }

func TestFetchWatchlistBodyReadErrorClassification(t *testing.T) {
	tests := []struct {
		name       string
		readErr    error
		wantReason string
	}{
		{
			name:       "canceled",
			readErr:    context.Canceled,
			wantReason: diagnostics.ReasonContextCanceled,
		},
		{
			name:       "deadline_exceeded",
			readErr:    context.DeadlineExceeded,
			wantReason: diagnostics.ReasonUpstreamTimeout,
		},
		{
			name:       "net_timeout",
			readErr:    timeoutNetErr{},
			wantReason: diagnostics.ReasonUpstreamTimeout,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			store, err := diagnostics.OpenStore(filepath.Join(t.TempDir(), "logs.db"), diagnostics.StoreConfig{})
			if err != nil {
				t.Fatalf("open diag store: %v", err)
			}
			defer func() { _ = store.Close() }()
			rec := diagnostics.NewRecorder(store, diagnostics.WithRollupInterval(0))
			defer func() { _ = rec.Close(context.Background()) }()

			httpClient := &http.Client{
				Transport: diagRoundTripFunc(func(_ *http.Request) (*http.Response, error) {
					return &http.Response{
						StatusCode: http.StatusOK,
						Header:     http.Header{"Content-Type": []string{"application/json"}},
						Body:       errReadCloser{err: tc.readErr},
					}, nil
				}),
			}
			client := NewClient("http://anilist.local/graphql", WithHTTPClient(httpClient))

			ctx, op := rec.StartOperation(context.Background(), diagnostics.OperationStartParams{
				Kind:    diagnostics.OperationKindSync,
				Trigger: "manual",
			})
			_, err = client.FetchWatchlist(ctx, WatchlistFilter{
				Username: "tester",
				Statuses: []MediaListStatus{StatusCurrent},
			})
			if err == nil {
				t.Fatal("expected body read error")
			}
			op.Finish(diagnostics.OutcomeFailed, tc.wantReason)
			_ = rec.Flush(context.Background())

			detail, err := rec.GetOperation(context.Background(), op.ID())
			if err != nil {
				t.Fatalf("GetOperation: %v", err)
			}
			var failEv *diagnostics.OperationEvent
			for i := range detail.Events {
				if detail.Events[i].Event == diagnostics.EventFailureDetail {
					failEv = &detail.Events[i]
					break
				}
			}
			if failEv == nil {
				t.Fatalf("expected failure.detail event, got %+v", detail.Events)
			}
			if failEv.ReasonCode != tc.wantReason {
				t.Fatalf("expected reason %q, got %+v", tc.wantReason, failEv)
			}
		})
	}
}
