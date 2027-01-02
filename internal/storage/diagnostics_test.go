package storage

import (
	"context"
	"database/sql"
	"testing"
	"time"

	"github.com/lucasskywalker64/anilist-arr-sync/internal/diagnostics"
)

func TestProbeDiagnosticsInMemoryBusyAndCanceled(t *testing.T) {
	db, err := Open(":memory:")
	if err != nil {
		t.Fatalf("open in-memory db: %v", err)
	}
	defer func() { _ = db.Close() }()

	writeHeld := make(chan struct{})
	releaseWrite := make(chan struct{})
	writeDone := make(chan error, 1)
	go func() {
		writeDone <- db.Write(context.Background(), func(_ context.Context, _ *sql.Tx) error {
			close(writeHeld)
			<-releaseWrite
			return nil
		})
	}()
	select {
	case <-writeHeld:
	case err := <-writeDone:
		t.Fatalf("background write failed before holding lock: %v", err)
	}

	t.Run("deadline_exceeded_degrades_as_db_busy", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Millisecond)
		defer cancel()

		start := time.Now()
		res := db.ProbeDiagnostics(ctx)
		elapsed := time.Since(start)

		if elapsed > 500*time.Millisecond {
			t.Fatalf("expected prompt degradation on busy in-memory lock, took %v", elapsed)
		}
		if res.AppDB.Status != "degraded" || res.AppDB.ReasonCode != diagnostics.ReasonDBBusy {
			t.Fatalf("expected AppDB degraded with ReasonDBBusy, got %+v", res.AppDB)
		}
		if res.Tables.Status != "degraded" || res.Tables.ReasonCode != diagnostics.ReasonDBBusy {
			t.Fatalf("expected Tables degraded with ReasonDBBusy, got %+v", res.Tables)
		}
	})

	t.Run("canceled_degrades_as_context_canceled", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		cancel()

		res := db.ProbeDiagnostics(ctx)
		if res.AppDB.Status != "degraded" || res.AppDB.ReasonCode != diagnostics.ReasonContextCanceled {
			t.Fatalf("expected AppDB degraded with ReasonContextCanceled, got %+v", res.AppDB)
		}
		if res.Tables.Status != "degraded" || res.Tables.ReasonCode != diagnostics.ReasonContextCanceled {
			t.Fatalf("expected Tables degraded with ReasonContextCanceled, got %+v", res.Tables)
		}
	})

	close(releaseWrite)
	if err := <-writeDone; err != nil {
		t.Fatalf("background write failed: %v", err)
	}

	res := db.ProbeDiagnostics(context.Background())
	if res.AppDB.Status != "ok" || res.Tables.Status != "ok" {
		t.Fatalf("expected healthy probe after write lock released, got %+v", res)
	}
}
