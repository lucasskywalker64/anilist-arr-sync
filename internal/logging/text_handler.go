package logging

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"log/slog"
	"strconv"
	"strings"
	"sync"
	"time"
)

const defaultComponent = "app"

type textHandler struct {
	mu     *sync.Mutex
	w      io.Writer
	level  slog.Leveler
	attrs  []slog.Attr
	groups []string
}

// NewTextHandler returns a Servarr-style single-line text handler formatted in local time:
// 2006-01-02 15:04:05.000 | LEVEL | component | message [k=v ...]
func NewTextHandler(w io.Writer, level slog.Leveler) slog.Handler {
	if level == nil {
		level = slog.LevelInfo
	}
	return &textHandler{
		mu:    &sync.Mutex{},
		w:     w,
		level: level,
	}
}

func (h *textHandler) Enabled(_ context.Context, level slog.Level) bool {
	return level >= h.level.Level()
}

func (h *textHandler) Handle(_ context.Context, r slog.Record) error {
	ts := r.Time
	if ts.IsZero() {
		ts = time.Now()
	}

	component := defaultComponent
	var kv bytes.Buffer

	appendAttr := func(prefix string, a slog.Attr) {
		appendTextAttr(&kv, prefix, a, &component)
	}

	for _, a := range h.attrs {
		appendAttr("", a)
	}

	groupPrefix := strings.Join(h.groups, ".")
	r.Attrs(func(a slog.Attr) bool {
		appendAttr(groupPrefix, a)
		return true
	})

	var line bytes.Buffer
	line.WriteString(ts.Local().Format("2006-01-02 15:04:05.000"))
	line.WriteString(" | ")
	fmt.Fprintf(&line, "%-5s", LevelName(r.Level))
	line.WriteString(" | ")
	line.WriteString(sanitizeInline(component))
	line.WriteString(" | ")
	line.WriteString(sanitizeInline(r.Message))
	if kv.Len() > 0 {
		line.Write(kv.Bytes())
	}
	line.WriteByte('\n')

	h.mu.Lock()
	defer h.mu.Unlock()
	if h.w == nil {
		return nil
	}
	_, err := h.w.Write(line.Bytes())
	return err
}

func (h *textHandler) WithAttrs(attrs []slog.Attr) slog.Handler {
	next := make([]slog.Attr, 0, len(h.attrs)+len(attrs))
	next = append(next, h.attrs...)
	groupPrefix := strings.Join(h.groups, ".")
	for _, a := range attrs {
		if groupPrefix != "" && a.Key != "" && a.Key != "component" {
			a.Key = groupPrefix + "." + a.Key
		}
		next = append(next, a)
	}
	return &textHandler{
		mu:     h.mu,
		w:      h.w,
		level:  h.level,
		attrs:  next,
		groups: append([]string(nil), h.groups...),
	}
}

func (h *textHandler) WithGroup(name string) slog.Handler {
	if name == "" {
		return h
	}
	groups := make([]string, 0, len(h.groups)+1)
	groups = append(groups, h.groups...)
	groups = append(groups, name)
	return &textHandler{
		mu:     h.mu,
		w:      h.w,
		level:  h.level,
		attrs:  append([]slog.Attr(nil), h.attrs...),
		groups: groups,
	}
}

func appendTextAttr(buf *bytes.Buffer, prefix string, a slog.Attr, component *string) {
	a.Value = a.Value.Resolve()
	if a.Equal(slog.Attr{}) {
		return
	}
	if a.Value.Kind() == slog.KindGroup {
		attrs := a.Value.Group()
		if len(attrs) == 0 {
			return
		}
		nextPrefix := prefix
		if a.Key != "" {
			if nextPrefix != "" {
				nextPrefix += "." + a.Key
			} else {
				nextPrefix = a.Key
			}
		}
		for _, sub := range attrs {
			appendTextAttr(buf, nextPrefix, sub, component)
		}
		return
	}
	if prefix == "" && a.Key == "component" {
		if s := strings.TrimSpace(a.Value.String()); s != "" {
			*component = s
		}
		return
	}
	key := a.Key
	if prefix != "" {
		key = prefix + "." + key
	}
	buf.WriteByte(' ')
	buf.WriteString(sanitizeInline(key))
	buf.WriteByte('=')
	buf.WriteString(formatAttrValue(a.Value))
}

func formatAttrValue(v slog.Value) string {
	switch v.Kind() {
	case slog.KindInt64:
		return strconv.FormatInt(v.Int64(), 10)
	case slog.KindUint64:
		return strconv.FormatUint(v.Uint64(), 10)
	case slog.KindFloat64:
		return strconv.FormatFloat(v.Float64(), 'g', -1, 64)
	case slog.KindBool:
		return strconv.FormatBool(v.Bool())
	case slog.KindDuration:
		return v.Duration().String()
	case slog.KindTime:
		return v.Time().Format(time.RFC3339Nano)
	default:
		return quoteIfNeeded(v.String())
	}
}

func quoteIfNeeded(s string) string {
	if s == "" {
		return `""`
	}
	for i := range len(s) {
		c := s[i]
		if c <= 0x20 || c == 0x7f || c == '"' || c == '=' || c == '\\' {
			return strconv.Quote(s)
		}
	}
	return s
}

func sanitizeInline(s string) string {
	needsEscape := false
	for i := range len(s) {
		c := s[i]
		if c < 0x20 || c == 0x7f {
			needsEscape = true
			break
		}
	}
	if !needsEscape {
		return s
	}
	var b strings.Builder
	b.Grow(len(s) + 8)
	for i := range len(s) {
		c := s[i]
		switch c {
		case '\n':
			b.WriteString(`\n`)
		case '\r':
			b.WriteString(`\r`)
		case '\t':
			b.WriteString(`\t`)
		default:
			if c < 0x20 || c == 0x7f {
				fmt.Fprintf(&b, `\x%02x`, c)
			} else {
				b.WriteByte(c)
			}
		}
	}
	return b.String()
}
