package logging

import (
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"sync"
	"time"
)

// ActiveLogFilename is the active disk log filename inside <dataDir>/logs.
const ActiveLogFilename = "anilist-arr-sync.log"

const bytesPerMiB int64 = 1 << 20

var rotatedLogPattern = regexp.MustCompile(`^anilist-arr-sync-(\d{4}-\d{2}-\d{2}T\d{2}-\d{2}-\d{2}Z)(?:\.(\d+))?\.log$`)

func parseRotatedArchiveKey(name string) (time.Time, int, bool) {
	m := rotatedLogPattern.FindStringSubmatch(name)
	if len(m) != 3 {
		return time.Time{}, 0, false
	}
	ts, err := time.Parse("2006-01-02T15-04-05Z", m[1])
	if err != nil {
		return time.Time{}, 0, false
	}
	seq := 0
	if m[2] != "" {
		seq, err = strconv.Atoi(m[2])
		if err != nil {
			return time.Time{}, 0, false
		}
	}
	return ts, seq, true
}

// IsManagedLogFilename reports whether name is the active log or a managed rotated archive.
func IsManagedLogFilename(name string) bool {
	if name == ActiveLogFilename {
		return true
	}
	return rotatedLogPattern.MatchString(name)
}

// IsRotatedLogFilename reports whether name is a managed rotated archive filename.
func IsRotatedLogFilename(name string) bool {
	return rotatedLogPattern.MatchString(name)
}

// FileInfo describes a managed log file on disk.
type FileInfo struct {
	Filename     string    `json:"filename"`
	SizeBytes    int64     `json:"sizeBytes"`
	LastModified time.Time `json:"lastModified"`
}

// RotatorOption configures optional RotatingFile settings.
type RotatorOption func(*RotatingFile)

// WithNowFunc overrides the clock used for rotated archive timestamps.
func WithNowFunc(fn func() time.Time) RotatorOption {
	return func(rf *RotatingFile) {
		if fn != nil {
			rf.nowFn = fn
		}
	}
}

// WithUnitBytes overrides the bytes-per-unit multiplier (defaults to 1 MiB) for tests.
func WithUnitBytes(unit int64) RotatorOption {
	return func(rf *RotatingFile) {
		if unit > 0 {
			rf.unitBytes = unit
		}
	}
}

// RotatingFile writes to <dir>/anilist-arr-sync.log and rotates to timestamped UTC archives.
type RotatingFile struct {
	mu          sync.Mutex
	dir         string
	file        *os.File
	currentSize int64
	maxSizeMB   int
	maxArchives int
	unitBytes   int64
	nowFn       func() time.Time
	closed      bool
}

// NewRotatingFile opens or creates the active log file in dir.
func NewRotatingFile(dir string, maxSizeMB, maxArchives int, opts ...RotatorOption) (*RotatingFile, error) {
	if maxSizeMB < 1 {
		maxSizeMB = 1
	}
	if maxArchives < 0 {
		maxArchives = 0
	}
	if err := os.MkdirAll(dir, 0700); err != nil {
		return nil, fmt.Errorf("logging: create log directory %s: %w", dir, err)
	}
	rf := &RotatingFile{
		dir:         dir,
		maxSizeMB:   maxSizeMB,
		maxArchives: maxArchives,
		unitBytes:   bytesPerMiB,
		nowFn:       time.Now,
	}
	for _, opt := range opts {
		opt(rf)
	}
	if err := rf.openActiveLocked(); err != nil {
		return nil, err
	}
	return rf, nil
}

func (rf *RotatingFile) activePath() string {
	return filepath.Join(rf.dir, ActiveLogFilename)
}

func (rf *RotatingFile) maxBytesLocked() int64 {
	return int64(rf.maxSizeMB) * rf.unitBytes
}

func (rf *RotatingFile) openActiveLocked() error {
	// Avoid O_APPEND so Truncate(0) works on Windows (O_APPEND omits FILE_WRITE_DATA).
	// All writes are serialized by rf.mu, so seeking to EOF preserves append semantics.
	f, err := os.OpenFile(rf.activePath(), os.O_CREATE|os.O_WRONLY, 0600)
	if err != nil {
		return fmt.Errorf("logging: open active log file: %w", err)
	}
	size, err := f.Seek(0, io.SeekEnd)
	if err != nil {
		_ = f.Close()
		return fmt.Errorf("logging: seek active log file: %w", err)
	}
	rf.file = f
	rf.currentSize = size
	return nil
}

// Write appends p to the active log file, rotating or truncating when the size limit is exceeded.
func (rf *RotatingFile) Write(p []byte) (int, error) {
	rf.mu.Lock()
	defer rf.mu.Unlock()
	if rf.closed {
		return 0, errors.New("logging: rotating file is closed")
	}
	if rf.file == nil {
		if err := rf.openActiveLocked(); err != nil {
			return 0, err
		}
	}
	if rf.currentSize > 0 && rf.currentSize+int64(len(p)) > rf.maxBytesLocked() {
		if err := rf.rotateLocked(); err != nil {
			return 0, err
		}
	}
	n, err := rf.file.Write(p)
	rf.currentSize += int64(n)
	return n, err
}

func (rf *RotatingFile) truncateActiveLocked() error {
	if err := rf.file.Truncate(0); err != nil {
		return err
	}
	if _, err := rf.file.Seek(0, io.SeekStart); err != nil {
		return err
	}
	rf.currentSize = 0
	return nil
}

func (rf *RotatingFile) rotateLocked() error {
	if rf.maxArchives == 0 {
		return rf.truncateActiveLocked()
	}

	archivePath, err := rf.nextArchivePathLocked()
	if err != nil {
		return err
	}
	active := rf.activePath()

	if err := rf.file.Close(); err != nil {
		rf.file = nil
		return err
	}
	rf.file = nil

	if err := os.Rename(active, archivePath); err != nil {
		// On Windows, a concurrent reader may hold a lock blocking Rename.
		// Fall back to copying into the archive and truncating the active file.
		if copyErr := copyRegularFile(active, archivePath); copyErr != nil {
			_ = rf.openActiveLocked()
			return errors.Join(err, copyErr)
		}
		if err := rf.openActiveLocked(); err != nil {
			return err
		}
		if err := rf.truncateActiveLocked(); err != nil {
			return err
		}
		_ = pruneArchives(rf.dir, rf.maxArchives)
		return nil
	}

	if err := rf.openActiveLocked(); err != nil {
		return err
	}
	_ = pruneArchives(rf.dir, rf.maxArchives)
	return nil
}

func (rf *RotatingFile) nextArchivePathLocked() (string, error) {
	ts := rf.nowFn().UTC().Format("2006-01-02T15-04-05Z")
	base := "anilist-arr-sync-" + ts

	entries, err := os.ReadDir(rf.dir)
	if err != nil {
		return "", fmt.Errorf("logging: read log directory for rotation: %w", err)
	}

	found := false
	maxSeq := -1
	for _, entry := range entries {
		name := entry.Name()
		m := rotatedLogPattern.FindStringSubmatch(name)
		if len(m) != 3 || m[1] != ts {
			continue
		}
		seq := 0
		if m[2] != "" {
			parsed, parseErr := strconv.Atoi(m[2])
			if parseErr != nil {
				continue
			}
			seq = parsed
		}
		found = true
		if seq > maxSeq {
			maxSeq = seq
		}
	}

	if !found {
		return filepath.Join(rf.dir, base+".log"), nil
	}
	return filepath.Join(rf.dir, fmt.Sprintf("%s.%d.log", base, maxSeq+1)), nil
}

// UpdateLimits updates rotation limits and immediately prunes excess rotated archives.
func (rf *RotatingFile) UpdateLimits(maxSizeMB, maxArchives int) error {
	if maxSizeMB < 1 {
		maxSizeMB = 1
	}
	if maxArchives < 0 {
		maxArchives = 0
	}
	rf.mu.Lock()
	defer rf.mu.Unlock()
	rf.maxSizeMB = maxSizeMB
	rf.maxArchives = maxArchives
	return pruneArchives(rf.dir, maxArchives)
}

// Close closes the active log file handle.
func (rf *RotatingFile) Close() error {
	rf.mu.Lock()
	defer rf.mu.Unlock()
	if rf.closed {
		return nil
	}
	rf.closed = true
	if rf.file != nil {
		err := rf.file.Close()
		rf.file = nil
		return err
	}
	return nil
}

// ListLogFiles lists managed regular non-symlink log files in dir, with the active log first
// followed by rotated archives newest-first.
func ListLogFiles(dir string) ([]FileInfo, error) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return []FileInfo{}, nil
		}
		return nil, fmt.Errorf("logging: read log directory: %w", err)
	}

	var active *FileInfo
	var archives []FileInfo
	for _, entry := range entries {
		name := entry.Name()
		if !IsManagedLogFilename(name) {
			continue
		}
		fullPath := filepath.Join(dir, name)
		fi, err := os.Lstat(fullPath)
		if err != nil || !fi.Mode().IsRegular() {
			continue
		}
		item := FileInfo{
			Filename:     name,
			SizeBytes:    fi.Size(),
			LastModified: fi.ModTime().UTC(),
		}
		if name == ActiveLogFilename {
			active = &item
		} else {
			archives = append(archives, item)
		}
	}

	sort.Slice(archives, func(i, j int) bool {
		tsI, seqI, okI := parseRotatedArchiveKey(archives[i].Filename)
		tsJ, seqJ, okJ := parseRotatedArchiveKey(archives[j].Filename)
		if okI && okJ {
			if !tsI.Equal(tsJ) {
				return tsI.After(tsJ)
			}
			if seqI != seqJ {
				return seqI > seqJ
			}
		}
		if !archives[i].LastModified.Equal(archives[j].LastModified) {
			return archives[i].LastModified.After(archives[j].LastModified)
		}
		return archives[i].Filename > archives[j].Filename
	})

	result := make([]FileInfo, 0, len(archives)+1)
	if active != nil {
		result = append(result, *active)
	}
	result = append(result, archives...)
	return result, nil
}

// OpenLogFile safely opens a managed regular non-symlink log file inside dir for reading.
func OpenLogFile(dir, filename string) (*os.File, os.FileInfo, error) {
	if !IsManagedLogFilename(filename) {
		return nil, nil, os.ErrNotExist
	}
	fullPath := filepath.Join(dir, filename)
	fi, err := os.Lstat(fullPath)
	if err != nil {
		return nil, nil, err
	}
	if !fi.Mode().IsRegular() {
		return nil, nil, os.ErrNotExist
	}
	// #nosec G304 -- filename is validated by IsManagedLogFilename and verified as a non-symlink regular file
	f, err := os.Open(fullPath)
	if err != nil {
		return nil, nil, err
	}
	return f, fi, nil
}

func pruneArchives(dir string, keep int) error {
	files, err := ListLogFiles(dir)
	if err != nil {
		return err
	}
	var archives []FileInfo
	for _, f := range files {
		if IsRotatedLogFilename(f.Filename) {
			archives = append(archives, f)
		}
	}
	if len(archives) <= keep {
		return nil
	}
	var errs []error
	for _, excess := range archives[keep:] {
		if err := os.Remove(filepath.Join(dir, excess.Filename)); err != nil && !errors.Is(err, os.ErrNotExist) {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

func copyRegularFile(src, dst string) error {
	// #nosec G304 -- internal log rotation copies managed active log files inside the configured log directory
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer func() { _ = in.Close() }()
	// #nosec G304 -- internal log rotation writes archive files inside the configured log directory
	out, err := os.OpenFile(dst, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0600)
	if err != nil {
		return err
	}
	_, copyErr := io.Copy(out, in)
	closeErr := out.Close()
	if copyErr != nil || closeErr != nil {
		_ = os.Remove(dst)
		return errors.Join(copyErr, closeErr)
	}
	return nil
}
