package logging_test

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/lucasskywalker64/anilist-arr-sync/internal/logging"
)

func TestLevelsAndTextFormatting(t *testing.T) {
	t.Run("parse and canonicalize levels case-insensitively", func(t *testing.T) {
		cases := []struct {
			input     string
			wantLevel slog.Level
			wantTitle string
			wantTag   string
		}{
			{"trace", logging.LevelTrace, "Trace", "TRACE"},
			{"TRACE", logging.LevelTrace, "Trace", "TRACE"},
			{"debug", slog.LevelDebug, "Debug", "DEBUG"},
			{"Info", slog.LevelInfo, "Info", "INFO"},
			{"WARN", slog.LevelWarn, "Warn", "WARN"},
			{"error", slog.LevelError, "Error", "ERROR"},
		}
		for _, tc := range cases {
			lvl, ok := logging.ParseLevel(tc.input)
			if !ok || lvl != tc.wantLevel {
				t.Fatalf("ParseLevel(%q) = (%v, %v), want (%v, true)", tc.input, lvl, ok, tc.wantLevel)
			}
			title, ok := logging.CanonicalLevel(tc.input)
			if !ok || title != tc.wantTitle {
				t.Fatalf("CanonicalLevel(%q) = (%q, %v), want (%q, true)", tc.input, title, ok, tc.wantTitle)
			}
			if got := logging.LevelName(lvl); got != tc.wantTag {
				t.Fatalf("LevelName(%v) = %q, want %q", lvl, got, tc.wantTag)
			}
		}
		if _, ok := logging.ParseLevel("verbose"); ok {
			t.Fatal("expected unknown level to fail ParseLevel")
		}
	})

	t.Run("servarr text format escapes newlines and defaults component to app", func(t *testing.T) {
		var buf bytes.Buffer
		var levelVar slog.LevelVar
		levelVar.Set(logging.LevelTrace)

		logger := slog.New(logging.NewTextHandler(&buf, &levelVar))
		logger.Log(context.Background(), logging.LevelTrace, "hello\nworld", "detail", "line1\r\nline2")
		logger.With("component", "orchestrator").Info("Sync completed", "trigger", "MANUAL_WEB", "err", errors.New("boom\ntrace"))

		lines := strings.Split(strings.TrimSpace(buf.String()), "\n")
		if len(lines) != 2 {
			t.Fatalf("expected 2 single-line log entries, got %d:\n%s", len(lines), buf.String())
		}
		if !strings.Contains(lines[0], " | TRACE | app | hello\\nworld detail=\"line1\\r\\nline2\"") {
			t.Fatalf("unexpected trace line: %s", lines[0])
		}
		if !strings.Contains(lines[1], " | INFO  | orchestrator | Sync completed trigger=MANUAL_WEB err=\"boom\\ntrace\"") {
			t.Fatalf("unexpected info line: %s", lines[1])
		}
	})

	t.Run("dynamic component follows slog.SetDefault", func(t *testing.T) {
		prev := slog.Default()
		defer slog.SetDefault(prev)

		comp := logging.Component("scheduler")
		var buf bytes.Buffer
		var lvl slog.LevelVar
		lvl.Set(slog.LevelInfo)
		slog.SetDefault(slog.New(logging.NewTextHandler(&buf, &lvl)))

		comp.Warn("tick skipped", "task", "sync")
		if !strings.Contains(buf.String(), " | WARN  | scheduler | tick skipped task=sync") {
			t.Fatalf("expected dynamic component to route through updated default logger, got: %s", buf.String())
		}

		// Chained WithGroup().With() must preserve group scope on derived attributes.
		buf.Reset()
		comp.WithGroup("req").With("id", 42).Info("handled")
		if !strings.Contains(buf.String(), " | INFO  | scheduler | handled req.id=42") {
			t.Fatalf("expected WithGroup().With() to scope attribute under req.id, got: %s", buf.String())
		}
	})
}

func TestRotatingFileAndAllowlist(t *testing.T) {
	dir := t.TempDir()
	now := time.Date(2026, 12, 5, 17, 0, 0, 0, time.UTC)
	rf, err := logging.NewRotatingFile(dir, 1, 2, logging.WithNowFunc(func() time.Time { return now }), logging.WithUnitBytes(60))
	if err != nil {
		t.Fatalf("NewRotatingFile: %v", err)
	}
	defer func() { _ = rf.Close() }()

	// Write enough bytes to trigger 4 rotations in the same second -> monotonic sequences (.log, .1.log, .2.log, .3.log) with retention cap 2.
	for i := range 5 {
		payload := strings.Repeat(string(rune('a'+i)), 45) + "\n"
		if _, err := rf.Write([]byte(payload)); err != nil {
			t.Fatalf("Write %d: %v", i, err)
		}
	}

	// Place an unrelated file in the logs dir; it must never be listed, opened, or pruned.
	if err := os.WriteFile(filepath.Join(dir, "unrelated.txt"), []byte("keep"), 0600); err != nil {
		t.Fatal(err)
	}

	files, err := logging.ListLogFiles(dir)
	if err != nil {
		t.Fatalf("ListLogFiles: %v", err)
	}
	// Active file + at most 2 rotated archives = 3 files.
	if len(files) != 3 {
		t.Fatalf("expected 3 managed log files (active + 2 archives), got %d: %+v", len(files), files)
	}
	if files[0].Filename != logging.ActiveLogFilename {
		t.Fatalf("expected active log file first, got %q", files[0].Filename)
	}
	// Same-second rotations 1..4 create seq 0, 1, 2, 3; pruning to 2 must keep the two newest (.3.log, .2.log) without reusing seq 0.
	if files[1].Filename != "anilist-arr-sync-2026-12-05T17-00-00Z.3.log" || files[2].Filename != "anilist-arr-sync-2026-12-05T17-00-00Z.2.log" {
		t.Fatalf("expected newest same-second archives retained newest-first, got %+v", files)
	}
	newestArchive, err := os.ReadFile(filepath.Join(dir, files[1].Filename))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(newestArchive), "dddd") {
		t.Fatalf("expected newest archive to contain 4th batch ('d'), got %q", string(newestArchive))
	}

	// Lowering LogRotate live immediately prunes excess archives.
	if err := rf.UpdateLimits(1, 1); err != nil {
		t.Fatalf("UpdateLimits(1, 1): %v", err)
	}
	files, err = logging.ListLogFiles(dir)
	if err != nil {
		t.Fatalf("ListLogFiles after shrink: %v", err)
	}
	if len(files) != 2 {
		t.Fatalf("expected immediate prune to 2 files (active + 1 archive), got %d: %+v", len(files), files)
	}

	// Lowering LogRotate to 0 prunes all archives and truncates active file in place on next overflow.
	if err := rf.UpdateLimits(1, 0); err != nil {
		t.Fatalf("UpdateLimits(1, 0): %v", err)
	}
	if _, err := rf.Write([]byte(strings.Repeat("b", 45) + "\n")); err != nil {
		t.Fatalf("Write after LogRotate=0: %v", err)
	}
	files, err = logging.ListLogFiles(dir)
	if err != nil {
		t.Fatalf("ListLogFiles after LogRotate=0: %v", err)
	}
	if len(files) != 1 || files[0].Filename != logging.ActiveLogFilename {
		t.Fatalf("expected only active log file when LogRotate=0, got %+v", files)
	}
	content, err := os.ReadFile(filepath.Join(dir, logging.ActiveLogFilename))
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(content), "e") || !strings.Contains(string(content), "b") {
		t.Fatalf("expected in-place truncation when LogRotate=0, got %q", string(content))
	}

	// Unrelated file still untouched, and OpenLogFile rejects traversal and non-managed names.
	if _, err := os.Stat(filepath.Join(dir, "unrelated.txt")); err != nil {
		t.Fatalf("unrelated file should not be pruned: %v", err)
	}
	for _, bad := range []string{"../config.xml", "unrelated.txt", "sub/anilist-arr-sync.log", ""} {
		if _, _, err := logging.OpenLogFile(dir, bad); err == nil {
			t.Fatalf("expected OpenLogFile(%q) to fail", bad)
		}
	}
}

func TestEventStoreQueryFilterCapAndClear(t *testing.T) {
	store, err := logging.OpenEventStore(filepath.Join(t.TempDir(), "logs.db"), 5, 2)
	if err != nil {
		t.Fatalf("OpenEventStore: %v", err)
	}
	defer func() { _ = store.Close() }()

	logger := slog.New(store.Handler())
	logger.Debug("ignored debug")
	logger.With("component", "orchestrator").Info("event 1", "syncId", 1)
	logger.With("component", "fribb").Warn("event 2", "fallback", true)
	logger.With("component", "server").Error("event 3", "err", errors.New("db failed"), "status", 500)
	for i := 4; i <= 7; i++ {
		logger.With("component", "runtime").Info("event", "n", i)
	}

	// 7 Info+ records inserted, cap is 5, prune interval is 2 -> pruned down to 5 (or 6 before next prune).
	// Insert 1 more (8th, multiple of 2) to trigger prune deterministically.
	logger.With("component", "runtime").Info("event 8", "n", 8)

	page, err := store.Query(context.Background(), logging.EventQuery{Page: 1, PageSize: 10})
	if err != nil {
		t.Fatalf("Query: %v", err)
	}
	if page.TotalRecords != 5 || len(page.Records) != 5 {
		t.Fatalf("expected 5 retained events after cap prune, got total=%d len=%d", page.TotalRecords, len(page.Records))
	}
	if page.Records[0].Message != "event 8" {
		t.Fatalf("expected newest-first ordering, got first message %q", page.Records[0].Message)
	}

	// Exact-match level filter: Warn must not include Error or Info.
	logger.With("component", "fribb").Warn("warn only", "retry", 1)
	logger.With("component", "server").Error("err only", "err", errors.New("boom"))

	warnPage, err := store.Query(context.Background(), logging.EventQuery{Page: 1, PageSize: 10, Level: "warn"})
	if err != nil {
		t.Fatalf("Query warn: %v", err)
	}
	if warnPage.TotalRecords != 1 || warnPage.Records[0].Level != "Warn" || warnPage.Records[0].Message != "warn only" {
		t.Fatalf("expected exact-match warn filter, got %+v", warnPage)
	}

	errPage, err := store.Query(context.Background(), logging.EventQuery{Page: 1, PageSize: 10, Level: "ERROR"})
	if err != nil {
		t.Fatalf("Query error: %v", err)
	}
	if errPage.TotalRecords != 1 || errPage.Records[0].Error != "boom" {
		t.Fatalf("expected extracted error column, got %+v", errPage)
	}

	// Clear leaves table empty.
	if err := store.Clear(context.Background()); err != nil {
		t.Fatalf("Clear: %v", err)
	}
	afterClear, err := store.Query(context.Background(), logging.EventQuery{Page: 1, PageSize: 10})
	if err != nil {
		t.Fatalf("Query after clear: %v", err)
	}
	if afterClear.TotalRecords != 0 || len(afterClear.Records) != 0 {
		t.Fatalf("expected empty events after Clear, got %+v", afterClear)
	}

	// Overflowing page must return an empty slice, never wrap offset back to page 1.
	logger.With("component", "runtime").Info("overflow-check")
	overflowPage, err := store.Query(context.Background(), logging.EventQuery{Page: 4611686018427387905, PageSize: 4})
	if err != nil {
		t.Fatalf("Query overflow page: %v", err)
	}
	if overflowPage.TotalRecords != 1 || len(overflowPage.Records) != 0 {
		t.Fatalf("expected empty records on overflow page, got %+v", overflowPage)
	}
}

func TestEventStoreCapEnforcedAcrossReopens(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "logs.db")
	for session := range 3 {
		store, err := logging.OpenEventStore(dbPath, 4, 100)
		if err != nil {
			t.Fatalf("OpenEventStore session %d: %v", session, err)
		}
		logger := slog.New(store.Handler())
		for i := range 3 {
			logger.With("component", "runtime").Info("session-event", "session", session, "i", i)
		}
		page, err := store.Query(context.Background(), logging.EventQuery{Page: 1, PageSize: 20})
		if err != nil {
			_ = store.Close()
			t.Fatalf("Query session %d: %v", session, err)
		}
		if page.TotalRecords > 4 {
			_ = store.Close()
			t.Fatalf("session %d exceeded cap 4: got %d", session, page.TotalRecords)
		}
		if err := store.Close(); err != nil {
			t.Fatal(err)
		}
	}
}

func TestRedactURL(t *testing.T) {
	cases := []struct {
		raw  string
		want string
	}{
		{"https://user:secret@proxy.example.com:8080/path", "https://proxy.example.com:8080/path"},
		{"https://discord.com/api/webhooks/123456/super-secret-token", "https://discord.com/api/webhooks/123456/REDACTED"},
		{"http://sonarr:8989/api/v3/series?apikey=abc123&tvdbId=42", "http://sonarr:8989/api/v3/series?apikey=REDACTED&tvdbId=42"},
		{"https://host/path?apikey=secret;v=1", "https://host/path?apikey=REDACTED;v=1"},
		{"https://s3.example.com/asset.zip?X-Amz-Signature=deadbeef&X-Amz-Credential=cred&ok=1", "https://s3.example.com/asset.zip?X-Amz-Signature=REDACTED&X-Amz-Credential=REDACTED&ok=1"},
	}
	for _, tc := range cases {
		u, err := url.Parse(tc.raw)
		if err != nil {
			t.Fatal(err)
		}
		if got := logging.RedactURL(u); got != tc.want {
			t.Fatalf("RedactURL(%q) = %q, want %q", tc.raw, got, tc.want)
		}
	}

	urlErr := &url.Error{
		Op:  "Post",
		URL: "https://discord.com/api/webhooks/123456/secret-webhook-token",
		Err: errors.New("proxyconnect tcp: dial tcp https://user:secretpass@proxy.example:8080 failed"),
	}
	sanitized := logging.RedactError(urlErr, true)
	if strings.Contains(sanitized, "secret-webhook-token") || strings.Contains(sanitized, "secretpass") {
		t.Fatalf("RedactError leaked secrets: %q", sanitized)
	}
}

func TestManagerThreeSinkFanOutAndLiveReconfigure(t *testing.T) {
	dataDir := t.TempDir()
	var console bytes.Buffer

	mgr, err := logging.NewManager(dataDir, &console, logging.Settings{
		LogLevel:        "Info",
		ConsoleLogLevel: "Warn",
		LogSizeLimit:    1,
		LogRotate:       3,
	})
	if err != nil {
		t.Fatalf("NewManager: %v", err)
	}
	defer func() { _ = mgr.Close() }()

	logger := mgr.Logger().With("component", "runtime")
	logger.Debug("debug-before")
	logger.Info("info-before")
	logger.Warn("warn-before")

	// Console is at Warn -> only warn-before.
	if strings.Contains(console.String(), "info-before") || !strings.Contains(console.String(), "warn-before") {
		t.Fatalf("unexpected console output before reconfigure:\n%s", console.String())
	}

	// Disk is at Info -> info-before + warn-before, no debug-before.
	diskBytes, err := os.ReadFile(filepath.Join(mgr.LogDir(), logging.ActiveLogFilename))
	if err != nil {
		t.Fatal(err)
	}
	diskStr := string(diskBytes)
	if strings.Contains(diskStr, "debug-before") || !strings.Contains(diskStr, "info-before") || !strings.Contains(diskStr, "warn-before") {
		t.Fatalf("unexpected disk log before reconfigure:\n%s", diskStr)
	}

	// Reconfigure live to Trace on disk and Debug on console.
	if err := mgr.Reconfigure(logging.Settings{
		LogLevel:        "Trace",
		ConsoleLogLevel: "Debug",
		LogSizeLimit:    2,
		LogRotate:       1,
	}); err != nil {
		t.Fatalf("Reconfigure: %v", err)
	}

	logger.Log(context.Background(), logging.LevelTrace, "trace-after")
	logger.Debug("debug-after")
	mgr.NewHTTPErrorLogger().Print("http: TLS handshake error: EOF")

	if strings.Contains(console.String(), "trace-after") || !strings.Contains(console.String(), "debug-after") {
		t.Fatalf("unexpected console output after reconfigure:\n%s", console.String())
	}
	diskBytes, err = os.ReadFile(filepath.Join(mgr.LogDir(), logging.ActiveLogFilename))
	if err != nil {
		t.Fatal(err)
	}
	diskStr = string(diskBytes)
	if !strings.Contains(diskStr, "trace-after") || !strings.Contains(diskStr, "TLS handshake error") {
		t.Fatalf("expected trace + http error log on disk after reconfigure:\n%s", diskStr)
	}

	// logs.db must only contain Info+ (info-before and warn-before), NOT debug/trace/http ErrorLog.
	page, err := mgr.Events().Query(context.Background(), logging.EventQuery{Page: 1, PageSize: 20})
	if err != nil {
		t.Fatalf("Events().Query: %v", err)
	}
	if page.TotalRecords != 2 {
		t.Fatalf("expected exactly 2 Info+ rows in logs.db, got %d: %+v", page.TotalRecords, page.Records)
	}
}
