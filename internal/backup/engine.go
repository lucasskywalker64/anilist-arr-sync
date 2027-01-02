// Package backup provides a unified engine for database snapshots, config archiving,
// rolling retention pruning, integrity verification, and connection-drained restore.
package backup

import (
	"archive/zip"
	"context"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/lucasskywalker64/anilist-arr-sync/internal/config"
	"github.com/lucasskywalker64/anilist-arr-sync/internal/diagnostics"
	"github.com/lucasskywalker64/anilist-arr-sync/internal/logging"
	"github.com/lucasskywalker64/anilist-arr-sync/internal/storage"
)

// Engine coordinates database snapshots, configuration archiving, retention pruning,
// and safe restore workflows.
type Engine struct {
	db         *storage.DB
	configPath string
	version    string
	nowFn      func() time.Time
	settingsMu sync.RWMutex
	settings   backupSettings
	diagMu     sync.RWMutex
	diag       *diagnostics.Recorder
}

// SetDiagnostics attaches a diagnostics recorder for backup telemetry.
func (e *Engine) SetDiagnostics(rec *diagnostics.Recorder) {
	if e == nil {
		return
	}
	e.diagMu.Lock()
	e.diag = rec
	e.diagMu.Unlock()
}

func (e *Engine) diagnosticsRecorder() *diagnostics.Recorder {
	if e == nil {
		return nil
	}
	e.diagMu.RLock()
	rec := e.diag
	e.diagMu.RUnlock()
	return rec
}

// ProbeDiagnostics computes the total backup archive directory size without exposing filesystem paths.
func (e *Engine) ProbeDiagnostics() diagnostics.BackupProbeResult {
	if e == nil {
		return diagnostics.BackupProbeResult{Status: "degraded", ReasonCode: diagnostics.ReasonNotConfigured}
	}
	backups, err := e.List()
	if err != nil {
		return diagnostics.BackupProbeResult{Status: "degraded", ReasonCode: diagnostics.ReasonInternalError}
	}
	var total int64
	for _, b := range backups {
		total += b.SizeBytes
	}
	return diagnostics.BackupProbeResult{
		Status:     "ok",
		TotalBytes: total,
	}
}

type backupSettings struct {
	dir       string
	retention int
}

type contextWriter struct {
	ctx context.Context
	dst io.Writer
}

func (w contextWriter) Write(p []byte) (int, error) {
	if err := w.ctx.Err(); err != nil {
		return 0, err
	}
	return w.dst.Write(p)
}

// Option configures optional parameters on Engine.
type Option func(*Engine)

// WithVersion sets the application version used in new archive filenames.
func WithVersion(version string) Option {
	return func(e *Engine) {
		e.version = version
	}
}

// WithRetention sets the rolling retention window in days.
func WithRetention(retention int) Option {
	return func(e *Engine) {
		e.settings.retention = retention
	}
}

// WithNowFunc overrides the clock for deterministic timestamps in tests.
func WithNowFunc(fn func() time.Time) Option {
	return func(e *Engine) {
		e.nowFn = fn
	}
}

// NewEngine creates a new backup and restore Engine instance.
func NewEngine(db *storage.DB, configPath, backupDir string, opts ...Option) *Engine {
	e := &Engine{
		db:         db,
		configPath: configPath,
		version:    "dev",
		nowFn:      time.Now,
		settings:   backupSettings{dir: backupDir, retention: DefaultRetention},
	}
	for _, opt := range opts {
		opt(e)
	}
	return e
}

// UpdateSettings changes the directory and retention for future backup operations.
func (e *Engine) UpdateSettings(backupDir string, retention int) {
	e.settingsMu.Lock()
	defer e.settingsMu.Unlock()
	e.settings = backupSettings{dir: backupDir, retention: retention}
}

func (e *Engine) currentSettings() backupSettings {
	e.settingsMu.RLock()
	defer e.settingsMu.RUnlock()
	return e.settings
}

// Create generates a timestamped zip archive containing an online SQLite snapshot
// and config.xml, then automatically prunes older backups according to the retention window.
func (e *Engine) Create(ctx context.Context, backupType Type) (info *Info, retErr error) {
	createStart := time.Now()
	prunedCount := 0
	defer func() {
		var archiveSize int64
		if info != nil {
			archiveSize = info.SizeBytes
		}
		e.diagnosticsRecorder().RecordBackup(time.Since(createStart), archiveSize, prunedCount, retErr != nil)
	}()

	settings := e.currentSettings()
	if backupType == "" {
		backupType = TypeManual
	}

	if err := os.MkdirAll(settings.dir, 0750); err != nil {
		return nil, fmt.Errorf("backup: failed to create backup directory: %w", err)
	}

	now := e.nowFn()
	archiveName := FormatBackupFilename(e.version, now)
	archivePath := filepath.Join(settings.dir, archiveName)

	stagingDir, err := os.MkdirTemp("", "anilist-backup-snapshot-*")
	if err != nil {
		return nil, fmt.Errorf("backup: failed to create staging directory: %w", err)
	}
	defer func() {
		_ = os.RemoveAll(stagingDir)
	}()

	stagedDBPath := filepath.Join(stagingDir, "sync.db")
	if err := e.db.VacuumInto(ctx, stagedDBPath); err != nil {
		return nil, fmt.Errorf("backup: failed to snapshot database via VACUUM INTO: %w", err)
	}

	tempZipPath := filepath.Join(settings.dir, fmt.Sprintf(".%s.tmp", archiveName))
	// #nosec G304 -- archive path is constructed from the configured backup directory and timestamped filename
	zipFile, err := os.OpenFile(tempZipPath, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0600)
	if err != nil {
		return nil, fmt.Errorf("backup: failed to create temporary zip archive: %w", err)
	}

	zw := zip.NewWriter(zipFile)

	// 1. Add sync.db to zip archive
	// #nosec G304 -- reads snapshot created inside the private staging directory
	dbIn, err := os.Open(stagedDBPath)
	if err != nil {
		_ = zw.Close()
		_ = zipFile.Close()
		_ = os.Remove(tempZipPath)
		return nil, fmt.Errorf("backup: failed to read snapshot database: %w", err)
	}

	dbEntry, err := zw.Create("sync.db")
	if err != nil {
		_ = dbIn.Close()
		_ = zw.Close()
		_ = zipFile.Close()
		_ = os.Remove(tempZipPath)
		return nil, fmt.Errorf("backup: failed to create sync.db zip entry: %w", err)
	}

	if _, err := io.Copy(contextWriter{ctx: ctx, dst: dbEntry}, dbIn); err != nil {
		_ = dbIn.Close()
		_ = zw.Close()
		_ = zipFile.Close()
		_ = os.Remove(tempZipPath)
		return nil, fmt.Errorf("backup: failed to write sync.db into zip archive: %w", err)
	}
	_ = dbIn.Close()

	// 2. Add config.xml to zip archive if available
	if e.configPath != "" {
		if cfgData, err := os.ReadFile(e.configPath); err == nil {
			cfgEntry, err := zw.Create("config.xml")
			if err != nil {
				_ = zw.Close()
				_ = zipFile.Close()
				_ = os.Remove(tempZipPath)
				return nil, fmt.Errorf("backup: failed to create config.xml zip entry: %w", err)
			}
			if _, err := (contextWriter{ctx: ctx, dst: cfgEntry}).Write(cfgData); err != nil {
				_ = zw.Close()
				_ = zipFile.Close()
				_ = os.Remove(tempZipPath)
				return nil, fmt.Errorf("backup: failed to write config.xml into zip archive: %w", err)
			}
		}
	}

	if err := ctx.Err(); err != nil {
		_ = zw.Close()
		_ = zipFile.Close()
		_ = os.Remove(tempZipPath)
		return nil, fmt.Errorf("backup: archive creation canceled: %w", err)
	}
	if err := zw.Close(); err != nil {
		_ = zipFile.Close()
		_ = os.Remove(tempZipPath)
		return nil, fmt.Errorf("backup: failed to finalize zip archive: %w", err)
	}
	if err := zipFile.Close(); err != nil {
		_ = os.Remove(tempZipPath)
		return nil, fmt.Errorf("backup: failed to close zip file: %w", err)
	}
	if err := ctx.Err(); err != nil {
		_ = os.Remove(tempZipPath)
		return nil, fmt.Errorf("backup: archive creation canceled: %w", err)
	}

	// Move temporary zip archive to final path
	_ = os.Remove(archivePath)
	if err := os.Rename(tempZipPath, archivePath); err != nil {
		// Fallback to copy if rename fails
		if errCopy := copyFile(ctx, tempZipPath, archivePath); errCopy != nil {
			_ = os.Remove(tempZipPath)
			_ = os.Remove(archivePath)
			return nil, fmt.Errorf("backup: failed to place backup archive at %s: %w", archivePath, errCopy)
		}
		_ = os.Remove(tempZipPath)
	}

	stat, err := os.Stat(archivePath)
	var sizeBytes int64
	if err == nil {
		sizeBytes = stat.Size()
	}

	// Automatically prune old archives according to rolling retention window
	pruned, _ := settings.prune(now)
	prunedCount = len(pruned)
	logging.Component("backup").Info("backup created",
		"filename", archiveName,
		"type", string(backupType),
		"sizeBytes", sizeBytes,
		"prunedCount", len(pruned),
	)

	return &Info{
		Filename:  archiveName,
		Path:      archivePath,
		Type:      backupType,
		CreatedAt: now.UTC(),
		SizeBytes: sizeBytes,
	}, nil
}

// List returns all valid backup archives currently stored in the backup directory,
// sorted chronologically with newest first.
func (e *Engine) List() ([]Info, error) {
	return e.currentSettings().list()
}

func (s backupSettings) list() ([]Info, error) {
	if _, err := os.Stat(s.dir); os.IsNotExist(err) {
		return []Info{}, nil
	}

	entries, err := os.ReadDir(s.dir)
	if err != nil {
		return nil, fmt.Errorf("backup: failed to read backup directory: %w", err)
	}

	var results []Info
	for _, entry := range entries {
		if entry.IsDir() {
			continue
		}
		name := entry.Name()
		if !strings.HasSuffix(name, Extension) {
			continue
		}

		fullPath := filepath.Join(s.dir, name)
		info, err := ParseBackupFilename(fullPath)
		if err != nil {
			continue
		}

		fi, err := entry.Info()
		if err == nil {
			info.SizeBytes = fi.Size()
		}

		results = append(results, *info)
	}

	// Sort descending by CreatedAt (newest first)
	sort.Slice(results, func(i, j int) bool {
		return results[i].CreatedAt.After(results[j].CreatedAt)
	})

	return results, nil
}

// Prune deletes backup archives that exceed the rolling retention limit,
// returning the list of deleted archive file paths.
func (e *Engine) Prune(_ context.Context) ([]string, error) {
	return e.currentSettings().prune(e.nowFn())
}

func (s backupSettings) prune(now time.Time) ([]string, error) {
	backups, err := s.list()
	if err != nil {
		return nil, err
	}

	toPrune := SelectBackupsToPrune(backups, s.retention, now)
	var purged []string
	for _, item := range toPrune {
		if err := os.Remove(item.Path); err == nil {
			purged = append(purged, item.Path)
		}
	}
	return purged, nil
}

// ValidateArchive checks whether a zip file is a valid backup archive and validates
// the embedded database using PRAGMA integrity_check.
func ValidateArchive(archivePath string) error {
	stagingDir, err := os.MkdirTemp("", "anilist-backup-validate-*")
	if err != nil {
		return fmt.Errorf("backup: failed to create validation directory: %w", err)
	}
	defer func() {
		_ = os.RemoveAll(stagingDir)
	}()

	stagedDBPath, _, err := extractArchive(archivePath, stagingDir)
	if err != nil {
		return err
	}

	if err := storage.CheckFileIntegrity(context.Background(), stagedDBPath); err != nil {
		return fmt.Errorf("backup: integrity check failed: %w", err)
	}
	return nil
}

// Restore unpacks the archive into staging, verifies SQLite database integrity,
// drains active storage.DB connection pools to avoid Windows file locks, executes
// atomic file replacements, and resumes database connections.
func (e *Engine) Restore(ctx context.Context, archivePath string) error {
	if _, err := os.Stat(archivePath); err != nil {
		return fmt.Errorf("backup: backup archive does not exist at %s: %w", archivePath, err)
	}

	stagingDir, err := os.MkdirTemp("", "anilist-restore-staging-*")
	if err != nil {
		return fmt.Errorf("backup: failed to create staging directory: %w", err)
	}
	defer func() {
		_ = os.RemoveAll(stagingDir)
	}()

	stagedDBPath, stagedConfigPath, err := extractArchive(archivePath, stagingDir)
	if err != nil {
		return fmt.Errorf("backup: failed to extract archive: %w", err)
	}

	// 1. Validate database integrity using PRAGMA integrity_check before touching live files
	if err := storage.CheckFileIntegrity(ctx, stagedDBPath); err != nil {
		return fmt.Errorf("backup: archive database integrity check failed: %w", err)
	}

	// 2. Validate staged configuration XML if present
	if stagedConfigPath != "" {
		// #nosec G304 -- reads staged config.xml extracted into the private staging directory
		cfgData, err := os.ReadFile(stagedConfigPath)
		if err != nil {
			return fmt.Errorf("backup: failed to read staged config: %w", err)
		}
		if _, err := config.ParseXML(cfgData); err != nil {
			return fmt.Errorf("backup: staged config is invalid XML: %w", err)
		}
	}

	// 3. Drain active database connection pools in storage.DB to eliminate Windows sharing violations
	if err := e.db.Drain(ctx); err != nil {
		return fmt.Errorf("backup: failed to drain database connection pools: %w", err)
	}
	drained := true
	defer func() {
		if drained {
			_ = e.db.Resume(context.Background())
		}
	}()

	// 4. Atomically swap live database file on disk
	liveDBPath := e.db.Path()
	isMemory := liveDBPath == ":memory:" || strings.HasPrefix(liveDBPath, "file::memory:") || strings.Contains(liveDBPath, "mode=memory")
	if !isMemory {
		// Clean up old WAL and SHM files to prevent replay corruption
		_ = os.Remove(liveDBPath + "-wal")
		_ = os.Remove(liveDBPath + "-shm")

		if err := atomicReplace(stagedDBPath, liveDBPath); err != nil {
			return fmt.Errorf("backup: failed to replace live database file: %w", err)
		}
	}

	// 5. Replace config.xml if included in archive
	if stagedConfigPath != "" && e.configPath != "" {
		if err := atomicReplace(stagedConfigPath, e.configPath); err != nil {
			return fmt.Errorf("backup: failed to replace live config file: %w", err)
		}
	}

	// 6. Resume database connections
	if err := e.db.Resume(ctx); err != nil {
		return fmt.Errorf("backup: failed to resume database connection pools: %w", err)
	}
	drained = false
	logging.Component("backup").Info("backup restored", "filename", filepath.Base(archivePath))

	return nil
}

const (
	maxDBEntrySize     int64 = 2 << 30  // 2 GiB maximum for SQLite database snapshot
	maxConfigEntrySize int64 = 10 << 20 // 10 MiB maximum for config.xml
)

// extractArchive unpacks a backup zip into stagingDir, returning the paths to sync.db and config.xml.
func extractArchive(archivePath, stagingDir string) (string, string, error) {
	zr, err := zip.OpenReader(archivePath)
	if err != nil {
		return "", "", fmt.Errorf("backup: failed to open zip archive: %w", err)
	}
	defer func() {
		_ = zr.Close()
	}()

	var stagedDBPath, stagedConfigPath string

	for _, file := range zr.File {
		cleanName := filepath.Base(file.Name)
		if cleanName != "sync.db" && cleanName != "config.xml" {
			continue
		}

		if (cleanName == "sync.db" && stagedDBPath != "") || (cleanName == "config.xml" && stagedConfigPath != "") {
			return "", "", fmt.Errorf("backup: duplicate %s entry in zip archive", cleanName)
		}

		// Security check: zip slip prevention
		destPath := filepath.Join(stagingDir, cleanName)
		if !strings.HasPrefix(filepath.Clean(destPath), filepath.Clean(stagingDir)) {
			return "", "", fmt.Errorf("backup: illegal file path in zip archive: %s", file.Name)
		}

		rc, err := file.Open()
		if err != nil {
			return "", "", fmt.Errorf("backup: failed to open zip entry %s: %w", file.Name, err)
		}

		// #nosec G304 -- destPath is constrained to a validated allowlisted filename inside stagingDir
		outFile, err := os.OpenFile(destPath, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0600)
		if err != nil {
			_ = rc.Close()
			return "", "", fmt.Errorf("backup: failed to create staging file %s: %w", destPath, err)
		}

		maxSize := maxConfigEntrySize
		if cleanName == "sync.db" {
			maxSize = maxDBEntrySize
		}

		n, err := io.Copy(outFile, io.LimitReader(rc, maxSize+1))
		_ = outFile.Close()
		_ = rc.Close()
		if err != nil {
			return "", "", fmt.Errorf("backup: failed to extract zip entry %s: %w", file.Name, err)
		}
		if n > maxSize {
			return "", "", fmt.Errorf("backup: zip entry %s exceeds maximum allowed size of %d bytes", file.Name, maxSize)
		}

		switch cleanName {
		case "sync.db":
			stagedDBPath = destPath
		case "config.xml":
			stagedConfigPath = destPath
		}
	}

	if stagedDBPath == "" {
		return "", "", fmt.Errorf("backup: archive does not contain sync.db")
	}

	return stagedDBPath, stagedConfigPath, nil
}

// atomicReplace replaces dst with src, handling Windows file locking and cross-volume boundaries.
func atomicReplace(src, dst string) error {
	dstDir := filepath.Dir(dst)
	if err := os.MkdirAll(dstDir, 0750); err != nil {
		return err
	}

	// Try atomic rename first (succeeds if on the same filesystem)
	if err := os.Rename(src, dst); err == nil {
		return nil
	}

	// Fallback for cross-device moves: copy to a temp file in dstDir, then atomically rename
	tmpFile, err := os.CreateTemp(dstDir, ".replace-*")
	if err != nil {
		return err
	}
	tmpPath := tmpFile.Name()
	_ = tmpFile.Close()
	defer func() {
		_ = os.Remove(tmpPath)
	}()

	if err := copyFile(context.Background(), src, tmpPath); err != nil {
		return fmt.Errorf("failed to stage replacement file for %s: %w", dst, err)
	}

	if err := os.Rename(tmpPath, dst); err != nil {
		return fmt.Errorf("failed to replace destination file %s: %w", dst, err)
	}
	return nil
}

// copyFile copies src contents to dst and flushes buffers to disk.
func copyFile(ctx context.Context, src, dst string) error {
	// #nosec G304 -- internal backup helper copies staged snapshot files to configured backup targets
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer func() {
		_ = in.Close()
	}()

	// #nosec G304 -- internal backup helper writes replacement files in the configured destination directory
	out, err := os.OpenFile(dst, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0600)
	if err != nil {
		return err
	}
	defer func() {
		_ = out.Close()
	}()

	if _, err := io.Copy(contextWriter{ctx: ctx, dst: out}, in); err != nil {
		return err
	}
	return out.Sync()
}
