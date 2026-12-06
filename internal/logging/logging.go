// Package logging provides structured application logging built on log/slog
// with console, rotating disk file, and SQLite events database sinks.
package logging

import (
	"context"
	"io"
	"log/slog"
	"strings"
)

// LevelTrace is a severity level more verbose than slog.LevelDebug.
const LevelTrace = slog.LevelDebug - 4

// ParseLevel parses a log level name case-insensitively.
func ParseLevel(raw string) (slog.Level, bool) {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "trace":
		return LevelTrace, true
	case "debug":
		return slog.LevelDebug, true
	case "info":
		return slog.LevelInfo, true
	case "warn":
		return slog.LevelWarn, true
	case "error":
		return slog.LevelError, true
	default:
		return slog.LevelInfo, false
	}
}

// CanonicalLevel normalizes a valid log level name to Title Case.
func CanonicalLevel(raw string) (string, bool) {
	lvl, ok := ParseLevel(raw)
	if !ok {
		return "", false
	}
	return LevelTitle(lvl), true
}

// LevelName returns the uppercase text tag for a slog.Level.
func LevelName(level slog.Level) string {
	return strings.ToUpper(LevelTitle(level))
}

// ParseOperationalLevel validates and canonicalizes an events-table level filter (Info, Warn, Error).
func ParseOperationalLevel(raw string) (string, bool) {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "info":
		return "Info", true
	case "warn":
		return "Warn", true
	case "error":
		return "Error", true
	default:
		return "", false
	}
}

// LevelTitle returns the Title Case label for a slog.Level.
func LevelTitle(level slog.Level) string {
	switch {
	case level <= LevelTrace:
		return "Trace"
	case level < slog.LevelInfo:
		return "Debug"
	case level < slog.LevelWarn:
		return "Info"
	case level < slog.LevelError:
		return "Warn"
	default:
		return "Error"
	}
}

// InitEarly configures slog.Default with a Servarr-style text handler at Info level
// for early startup messages before configuration is loaded.
func InitEarly(w io.Writer) {
	var lvl slog.LevelVar
	lvl.Set(slog.LevelInfo)
	slog.SetDefault(slog.New(NewTextHandler(w, &lvl)))
}

// Component returns a logger tagged with the given component name that dynamically
// resolves slog.Default on every log call.
func Component(name string) *slog.Logger {
	return slog.New(&dynamicDefaultHandler{
		ops: []handlerOp{{attrs: []slog.Attr{slog.String("component", name)}}},
	})
}

type handlerOp struct {
	attrs []slog.Attr
	group string
}

type dynamicDefaultHandler struct {
	ops []handlerOp
}

func (h *dynamicDefaultHandler) resolve() slog.Handler {
	base := slog.Default().Handler()
	if _, self := base.(*dynamicDefaultHandler); self {
		return slog.DiscardHandler
	}
	for _, op := range h.ops {
		if op.group != "" {
			base = base.WithGroup(op.group)
		} else if len(op.attrs) > 0 {
			base = base.WithAttrs(op.attrs)
		}
	}
	return base
}

func (h *dynamicDefaultHandler) Enabled(ctx context.Context, level slog.Level) bool {
	return h.resolve().Enabled(ctx, level)
}

func (h *dynamicDefaultHandler) Handle(ctx context.Context, r slog.Record) error {
	return h.resolve().Handle(ctx, r)
}

func (h *dynamicDefaultHandler) WithAttrs(attrs []slog.Attr) slog.Handler {
	if len(attrs) == 0 {
		return h
	}
	next := make([]handlerOp, 0, len(h.ops)+1)
	next = append(next, h.ops...)
	copied := make([]slog.Attr, len(attrs))
	copy(copied, attrs)
	next = append(next, handlerOp{attrs: copied})
	return &dynamicDefaultHandler{ops: next}
}

func (h *dynamicDefaultHandler) WithGroup(name string) slog.Handler {
	if name == "" {
		return h
	}
	next := make([]handlerOp, 0, len(h.ops)+1)
	next = append(next, h.ops...)
	next = append(next, handlerOp{group: name})
	return &dynamicDefaultHandler{ops: next}
}

// multiHandler fans out records to multiple child handlers.
type multiHandler struct {
	handlers []slog.Handler
}

func newMultiHandler(handlers ...slog.Handler) slog.Handler {
	valid := make([]slog.Handler, 0, len(handlers))
	for _, h := range handlers {
		if h != nil {
			valid = append(valid, h)
		}
	}
	return &multiHandler{handlers: valid}
}

func (m *multiHandler) Enabled(ctx context.Context, level slog.Level) bool {
	for _, h := range m.handlers {
		if h.Enabled(ctx, level) {
			return true
		}
	}
	return false
}

func (m *multiHandler) Handle(ctx context.Context, r slog.Record) error {
	for _, h := range m.handlers {
		if h.Enabled(ctx, r.Level) {
			_ = h.Handle(ctx, r.Clone())
		}
	}
	return nil
}

func (m *multiHandler) WithAttrs(attrs []slog.Attr) slog.Handler {
	next := make([]slog.Handler, len(m.handlers))
	for i, h := range m.handlers {
		next[i] = h.WithAttrs(attrs)
	}
	return &multiHandler{handlers: next}
}

func (m *multiHandler) WithGroup(name string) slog.Handler {
	if name == "" {
		return m
	}
	next := make([]slog.Handler, len(m.handlers))
	for i, h := range m.handlers {
		next[i] = h.WithGroup(name)
	}
	return &multiHandler{handlers: next}
}
