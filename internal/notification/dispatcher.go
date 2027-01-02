package notification

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"sync"
	"time"

	"github.com/lucasskywalker64/anilist-arr-sync/internal/apperror"
	"github.com/lucasskywalker64/anilist-arr-sync/internal/diagnostics"
	"github.com/lucasskywalker64/anilist-arr-sync/internal/logging"
)

// Dispatcher manages asynchronous dispatching of notification events across
// configured destinations.
type Dispatcher struct {
	store   *Store
	client  *http.Client
	wg      sync.WaitGroup
	closeMu sync.RWMutex
	closed  bool
	ctx     context.Context
	cancel  context.CancelFunc
	diagMu  sync.RWMutex
	diag    *diagnostics.Recorder
}

// SetDiagnostics attaches a diagnostics recorder for notification delivery metrics.
func (d *Dispatcher) SetDiagnostics(rec *diagnostics.Recorder) {
	if d == nil {
		return
	}
	d.diagMu.Lock()
	d.diag = rec
	d.diagMu.Unlock()
}

func (d *Dispatcher) diagnosticsRecorder() *diagnostics.Recorder {
	if d == nil {
		return nil
	}
	d.diagMu.RLock()
	rec := d.diag
	d.diagMu.RUnlock()
	return rec
}

// NewDispatcher creates a new notification dispatcher.
func NewDispatcher(store *Store, client *http.Client) *Dispatcher {
	c := client
	if c == nil {
		c = &http.Client{Timeout: defaultRequestTimeout}
	}
	ctx, cancel := context.WithCancel(context.Background())
	return &Dispatcher{
		store:  store,
		client: c,
		ctx:    ctx,
		cancel: cancel,
	}
}

// Dispatch sends a SyncEvent asynchronously in a background goroutine
// to all active connections matching the event type, using a strict 10-second
// context timeout per delivery.
func (d *Dispatcher) Dispatch(event SyncEvent) {
	if d == nil || d.store == nil {
		return
	}

	d.closeMu.RLock()
	if d.closed {
		d.closeMu.RUnlock()
		return
	}
	d.wg.Add(1)
	d.closeMu.RUnlock()

	go func() {
		defer d.wg.Done()

		// Read connections from store with a short query timeout
		fetchCtx, fetchCancel := context.WithTimeout(d.ctx, 5*time.Second)
		connections, err := d.store.List(fetchCtx)
		fetchCancel()
		if err != nil {
			logging.Component("notification").Error("failed to load notification connections", "err", err)
			return
		}

		var sendWg sync.WaitGroup
		for _, conn := range connections {
			if !conn.Matches(event.Type) {
				continue
			}

			c := conn
			sendWg.Add(1)
			go func() {
				defer sendWg.Done()

				sendStart := time.Now()
				provider, provErr := NewProviderFromConnection(c, d.client)
				if provErr != nil {
					d.diagnosticsRecorder().RecordNotification(c.Provider, time.Since(sendStart), true, false)
					logging.Component("notification").Error("failed to create notification provider",
						"connectionName", c.Name,
						"connectionId", c.ID,
						"provider", c.Provider,
						"err", logging.RedactError(provErr, true),
					)
					return
				}

				sendCtx, sendCancel := context.WithTimeout(d.ctx, defaultRequestTimeout)
				defer sendCancel()

				sendErr := provider.Send(sendCtx, event)
				sendDur := time.Since(sendStart)
				if sendErr != nil {
					timedOut := errors.Is(sendErr, context.DeadlineExceeded) || apperror.IsTimeout(sendErr)
					d.diagnosticsRecorder().RecordNotification(c.Provider, sendDur, true, timedOut)
					logging.Component("notification").Error("failed to send notification",
						"eventType", string(event.Type),
						"connectionName", c.Name,
						"connectionId", c.ID,
						"provider", c.Provider,
						"err", logging.RedactError(sendErr, true),
					)
				} else {
					d.diagnosticsRecorder().RecordNotification(c.Provider, sendDur, false, false)
					logging.Component("notification").Info("notification sent",
						"eventType", string(event.Type),
						"connectionName", c.Name,
						"connectionId", c.ID,
						"provider", c.Provider,
					)
				}
			}()
		}
		sendWg.Wait()
	}()
}

// TestConnection verifies connectivity for a specific connection record.
func (d *Dispatcher) TestConnection(ctx context.Context, conn Connection) error {
	provider, err := NewProviderFromConnection(conn, d.client)
	if err != nil {
		return fmt.Errorf("failed to create provider: %w", err)
	}

	testCtx, cancel := context.WithTimeout(ctx, defaultRequestTimeout)
	defer cancel()

	if testErr := provider.Test(testCtx); testErr != nil {
		return fmt.Errorf("connection test failed: %w", testErr)
	}

	return nil
}

// Wait blocks until all ongoing background dispatches have finished.
func (d *Dispatcher) Wait() {
	d.wg.Wait()
}

// Close waits for pending deliveries, canceling them at the cleanup deadline.
func (d *Dispatcher) Close(ctx context.Context) error {
	d.closeMu.Lock()
	d.closed = true
	d.closeMu.Unlock()

	stop := context.AfterFunc(ctx, d.cancel)
	defer stop()
	defer d.cancel()
	d.wg.Wait()
	return ctx.Err()
}
