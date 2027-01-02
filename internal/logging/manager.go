package logging

import (
	"context"
	"errors"
	"io"
	"log"
	"log/slog"
	"path/filepath"
	"time"

	"github.com/lucasskywalker64/anilist-arr-sync/internal/diagnostics"
)

// Settings holds runtime-configurable logging options.
type Settings struct {
	LogLevel        string
	ConsoleLogLevel string
	LogSizeLimit    int
	LogRotate       int
}

// Manager coordinates the console, rotating disk file, and logs.db event sinks,
// alongside the co-located diagnostics recorder and store.
type Manager struct {
	logDir       string
	consoleLevel *slog.LevelVar
	fileLevel    *slog.LevelVar
	rotator      *RotatingFile
	events       *EventStore
	diagStore    *diagnostics.Store
	diagnostics  *diagnostics.Recorder
	handler      slog.Handler
}

// NewManager initializes all three logging sinks under dataDir.
func NewManager(dataDir string, console io.Writer, settings Settings) (*Manager, error) {
	logDir := filepath.Join(dataDir, "logs")
	rotator, err := NewRotatingFile(logDir, settings.LogSizeLimit, settings.LogRotate)
	if err != nil {
		return nil, err
	}
	events, err := OpenEventStore(filepath.Join(dataDir, "logs.db"), DefaultEventCap, DefaultPruneInterval)
	if err != nil {
		_ = rotator.Close()
		return nil, err
	}
	diagStore, err := diagnostics.NewStoreFromDB(events.DB(), events.Path(), diagnostics.StoreConfig{})
	if err != nil {
		_ = events.Close()
		_ = rotator.Close()
		return nil, err
	}
	diagRecorder := diagnostics.NewRecorder(diagStore)

	consoleLevel := &slog.LevelVar{}
	fileLevel := &slog.LevelVar{}
	if lvl, ok := ParseLevel(settings.ConsoleLogLevel); ok {
		consoleLevel.Set(lvl)
	} else {
		consoleLevel.Set(slog.LevelInfo)
	}
	if lvl, ok := ParseLevel(settings.LogLevel); ok {
		fileLevel.Set(lvl)
	} else {
		fileLevel.Set(slog.LevelInfo)
	}

	var consoleHandler slog.Handler
	if console != nil {
		consoleHandler = NewTextHandler(console, consoleLevel)
	}
	fileHandler := NewTextHandler(rotator, fileLevel)
	handler := newMultiHandler(consoleHandler, fileHandler, events.Handler())

	return &Manager{
		logDir:       logDir,
		consoleLevel: consoleLevel,
		fileLevel:    fileLevel,
		rotator:      rotator,
		events:       events,
		diagStore:    diagStore,
		diagnostics:  diagRecorder,
		handler:      handler,
	}, nil
}

// Handler returns the fan-out slog.Handler.
func (m *Manager) Handler() slog.Handler {
	return m.handler
}

// Logger returns a *slog.Logger backed by all configured sinks.
func (m *Manager) Logger() *slog.Logger {
	return slog.New(m.handler)
}

// Events returns the logs.db EventStore.
func (m *Manager) Events() *EventStore {
	return m.events
}

// Diagnostics returns the co-located diagnostics Recorder backed by logs.db.
func (m *Manager) Diagnostics() *diagnostics.Recorder {
	if m == nil {
		return nil
	}
	return m.diagnostics
}

// ClearAll clears persisted System Events, diagnostic operations/events, and
// persisted system rollups, discarding queued diagnostic events while leaving
// live current-interval in-memory counters intact.
func (m *Manager) ClearAll(ctx context.Context) error {
	if m == nil {
		return nil
	}
	var errs []error
	if m.diagnostics != nil {
		if err := m.diagnostics.Clear(ctx); err != nil {
			errs = append(errs, err)
		}
	}
	if m.events != nil {
		if err := m.events.Clear(ctx); err != nil {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

// LogDir returns the directory holding rotating disk log files.
func (m *Manager) LogDir() string {
	return m.logDir
}

// Reconfigure updates log levels and rotation limits live without restarting.
func (m *Manager) Reconfigure(settings Settings) error {
	if lvl, ok := ParseLevel(settings.ConsoleLogLevel); ok {
		m.consoleLevel.Set(lvl)
	}
	if lvl, ok := ParseLevel(settings.LogLevel); ok {
		m.fileLevel.Set(lvl)
	}
	return m.rotator.UpdateLimits(settings.LogSizeLimit, settings.LogRotate)
}

// NewHTTPErrorLogger returns a stdlib *log.Logger bridged to slog at Debug level
// for http.Server.ErrorLog so TLS/disconnect chatter does not pollute logs.db.
func (m *Manager) NewHTTPErrorLogger() *log.Logger {
	return slog.NewLogLogger(m.handler.WithAttrs([]slog.Attr{slog.String("component", "server")}), slog.LevelDebug)
}

// Close flushes diagnostics, closes the disk file handle, and closes logs.db.
func (m *Manager) Close() error {
	var errs []error
	if m.diagnostics != nil {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		errs = append(errs, m.diagnostics.Close(ctx))
		cancel()
	}
	if m.diagStore != nil {
		errs = append(errs, m.diagStore.Close())
	}
	if m.rotator != nil {
		errs = append(errs, m.rotator.Close())
	}
	if m.events != nil {
		errs = append(errs, m.events.Close())
	}
	return errors.Join(errs...)
}
