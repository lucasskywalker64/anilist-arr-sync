package updater

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"sync"
	"time"

	"github.com/lucasskywalker64/anilist-arr-sync/internal/apperror"
	"github.com/lucasskywalker64/anilist-arr-sync/internal/config"
	"github.com/lucasskywalker64/anilist-arr-sync/internal/logging"
	"github.com/lucasskywalker64/anilist-arr-sync/internal/storage"
)

const (
	updateLockReason = "An update worker or incomplete recovery owns staging. Check the worker log before retrying."
	cooldownReason   = "This build is in a 24-hour cooldown after a failed update."
)

// Engine is owned by the runtime; settings are read for each operation.
type Engine struct {
	DB                                         *storage.DB
	Client                                     *http.Client
	APIBase, PublicKey, Platform, Arch         string
	Current                                    Identity
	Executable, Staging, HealthURL, InstanceID string
	Args                                       []string
	Config                                     func() config.Config
	Container                                  func(string) bool
	Launch                                     func(context.Context, string) error
	mu                                         sync.Mutex
}

// Status also explains why an installation cannot replace itself.
type Status struct {
	CurrentVersion  string         `json:"currentVersion"`
	LatestVersion   string         `json:"latestVersion"`
	Branch          string         `json:"branch,omitempty"`
	Commit          string         `json:"commit"`
	LatestCommit    string         `json:"latestCommit,omitempty"`
	UpdateAvailable bool           `json:"updateAvailable"`
	CanUpdate       bool           `json:"canUpdate"`
	Owner           string         `json:"updateOwner"`
	Reason          string         `json:"reason,omitempty"`
	ReleaseNotes    string         `json:"releaseNotes,omitempty"`
	LastCheckedAt   time.Time      `json:"lastCheckedAt"`
	ReleasesSource  string         `json:"releasesSource,omitempty"`
	ReleasesError   string         `json:"releasesError,omitempty"`
	Releases        []ReleaseEntry `json:"releases,omitempty"`
}

// Ownership reports whether updates are managed by container image replacement
// or by the built-in updater.
func Ownership(container bool) (string, string) {
	if container {
		return "Docker", "Updates are managed by container image replacement."
	}
	return "BuiltIn", ""
}

func (e *Engine) status(ctx context.Context) (Status, *candidate, error) {
	cfg := e.Config()
	owner, reason := e.EffectiveOwnership()
	s := Status{CurrentVersion: e.Current.Version, LatestVersion: e.Current.Version, Branch: cfg.UpdateBranch, Commit: e.Current.Commit,
		Owner: owner, Reason: reason, LastCheckedAt: time.Now().UTC()}
	if reason != "" {
		return s, nil, nil
	}
	if lockReason, err := e.stagingLockReason(); lockReason != "" || err != nil {
		s.Reason = lockReason
		return s, nil, err
	}
	c, err := e.discover(ctx, cfg.UpdateBranch)
	if err != nil {
		logging.Component("updater").Warn("update discovery failed", "channel", cfg.UpdateBranch, "err", logging.RedactError(err, false))
		s.Reason = apperror.Message(err, "Could not check for updates. Check logs for details.")
		return s, nil, err
	}
	s.LatestVersion, s.LatestCommit, s.ReleaseNotes = c.Version, c.Commit, c.notes
	s.UpdateAvailable = IsNewerVersion(e.Current.Version, c.Version)
	blocked, err := Blocked(ctx, e.DB, c.Identity, time.Now())
	if err != nil {
		logging.Component("updater").Warn("update cooldown check failed", "err", logging.RedactError(err, false))
		s.Reason = apperror.Message(err, "Could not verify update cooldown state. Check logs for details.")
		return s, nil, err
	}
	if blocked {
		s.Reason = cooldownReason
	}
	s.CanUpdate = s.UpdateAvailable && !blocked
	logging.Component("updater").Info("update check completed",
		"currentVersion", s.CurrentVersion,
		"latestVersion", s.LatestVersion,
		"updateAvailable", s.UpdateAvailable,
		"canUpdate", s.CanUpdate,
	)
	return s, c, nil
}

func (e *Engine) stagingLockReason() (string, error) {
	if _, err := os.Stat(filepath.Join(e.Staging, "update.lock")); err == nil {
		return updateLockReason, nil
	} else if !errors.Is(err, os.ErrNotExist) {
		logging.Component("updater").Warn("update staging lock check failed", "err", logging.RedactError(err, false))
		return "Could not inspect update staging state. Check logs for details.", err
	}
	return "", nil
}

// Status checks the selected channel and reports installation restrictions.
func (e *Engine) Status(ctx context.Context) (Status, error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	s, _, err := e.status(ctx)
	return s, err
}

// EffectiveOwnership reports the current runtime ownership ("Docker" or "BuiltIn")
// without contacting the network or touching staging state.
func (e *Engine) EffectiveOwnership() (string, string) {
	cfg := e.Config()
	container := false
	if e.Container != nil {
		container = e.Container(cfg.UpdateMechanism)
	} else {
		container = config.IsContainerized(cfg.UpdateMechanism)
	}
	return Ownership(container)
}

// CheckLocalRestrictions re-evaluates local staging lock and cooldown restrictions
// against a cached BuiltIn status without making any network calls.
func (e *Engine) CheckLocalRestrictions(ctx context.Context, s *Status) {
	if s == nil || s.Owner != "BuiltIn" {
		return
	}
	if lockReason, err := e.stagingLockReason(); lockReason != "" || err != nil {
		s.CanUpdate = false
		s.Reason = lockReason
		return
	}
	if s.LatestCommit == "" {
		return
	}
	expectedChannel := "main"
	if prereleaseVersion.MatchString(s.LatestVersion) {
		expectedChannel = "develop"
	}
	id := Identity{Version: s.LatestVersion, Commit: s.LatestCommit, Channel: expectedChannel}
	blocked, err := Blocked(ctx, e.DB, id, time.Now())
	if err != nil {
		logging.Component("updater").Warn("update cooldown check failed", "err", logging.RedactError(err, false))
		s.CanUpdate = false
		s.Reason = apperror.Message(err, "Could not verify update cooldown state. Check logs for details.")
		return
	}
	if blocked {
		s.CanUpdate = false
		s.Reason = cooldownReason
		return
	}
	s.CanUpdate = s.UpdateAvailable
	s.Reason = ""
}

// Apply authenticates everything before staging executable bytes or snapshotting.
func (e *Engine) Apply(ctx context.Context) (applyErr error) {
	if !e.mu.TryLock() {
		return apperror.New("update operation already in progress")
	}
	defer e.mu.Unlock()
	defer func() {
		if applyErr != nil {
			logging.Component("updater").Error("update apply failed", "err", logging.RedactError(applyErr, false))
		}
	}()
	s, c, err := e.status(ctx)
	if err != nil {
		return err
	}
	if !s.CanUpdate {
		if s.Reason != "" {
			return apperror.New(s.Reason)
		}
		return apperror.New("no newer build available")
	}
	if e.Launch == nil {
		return apperror.New("update worker is unavailable")
	}
	data, err := fetch(ctx, e.Client, c.url, 256<<20)
	if err != nil {
		return err
	}
	if err := verifyChecksum(data, c.archive, c.sums); err != nil {
		return err
	}
	binary, err := executable(data, e.Platform)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(e.Staging, 0700); err != nil {
		return err
	}
	if err := pruneCompleted(e.Staging); err != nil {
		return err
	}
	lock := filepath.Join(e.Staging, "update.lock")
	f, err := os.OpenFile(lock, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
	if err != nil {
		if errors.Is(err, os.ErrExist) {
			return apperror.Wrap("update staging is locked", err)
		}
		return err
	}
	if err := f.Close(); err != nil {
		_ = os.Remove(lock)
		return err
	}
	dir, err := os.MkdirTemp(e.Staging, "update-*")
	if err != nil {
		_ = os.Remove(lock)
		return err
	}
	workerOwnsState := false
	defer func() {
		if !workerOwnsState {
			_ = os.RemoveAll(dir)
			_ = os.Remove(lock)
		}
	}()
	next := filepath.Join(dir, filepath.Base(e.Executable))
	if err := os.WriteFile(next, binary, 0700); err != nil {
		return err
	}
	snapshot := filepath.Join(dir, "before.db")
	if err := e.DB.VacuumInto(ctx, snapshot); err != nil {
		return err
	}
	cwd, err := os.Getwd()
	if err != nil {
		return err
	}
	service, userService, err := currentService()
	if err != nil {
		return err
	}
	p := Plan{Expected: c.Identity, Previous: e.Current, Executable: e.Executable, Next: next,
		Database: e.DB.Path(), Snapshot: snapshot, Args: e.Args, Directory: cwd, ParentPID: os.Getpid(),
		HealthURL: e.HealthURL, PreviousInstance: e.InstanceID, Service: service, UserService: userService, Lock: lock}
	path := filepath.Join(dir, "plan.json")
	b, err := json.Marshal(p)
	if err != nil {
		return err
	}
	if err := os.WriteFile(path, b, 0600); err != nil {
		return err
	}
	if err := e.Launch(ctx, path); err != nil {
		workerOwnsState = errors.Is(err, ErrWorkerActive)
		return err
	}
	workerOwnsState = true
	logging.Component("updater").Info("update started", "fromVersion", e.Current.Version, "toVersion", c.Version)
	return nil
}

// Blocked queries the exact build identity in cooldown history.
func Blocked(ctx context.Context, db *storage.DB, id Identity, now time.Time) (bool, error) {
	if db == nil {
		return false, errors.New("update database is unavailable")
	}
	var count int
	err := db.Read(ctx, func(ctx context.Context, q storage.Querier) error {
		return q.QueryRowContext(ctx, `SELECT count(*) FROM update_history WHERE version = ? AND status = 'FAILED' AND cooldown_until > ?`, id.Key(), now.UTC().Format(time.RFC3339Nano)).Scan(&count)
	})
	return count > 0, err
}

func record(ctx context.Context, database string, id Identity, failure error, now time.Time) (result error) {
	// Open without storage.Open: recording history must never run migrations.
	db, err := openDatabase(database)
	if err != nil {
		return err
	}
	defer func() { result = errors.Join(result, db.Close()) }()
	status, rolledBack, message := "SUCCESS", false, ""
	var cooldown any
	if failure != nil {
		status, rolledBack, message = "FAILED", true, failure.Error()
		cooldown = now.Add(24 * time.Hour).UTC().Format(time.RFC3339Nano)
	}
	_, err = db.ExecContext(ctx, `INSERT INTO update_history(version,status,rolled_back,error_message,cooldown_until) VALUES(?,?,?,?,?)`, id.Key(), status, rolledBack, message, cooldown)
	return err
}

func openDatabase(path string) (*sql.DB, error) {
	// Match storage's filename spelling so Windows connections share the WAL.
	return sql.Open("sqlite", "file:"+filepath.ToSlash(path)+"?_pragma=busy_timeout(5000)")
}
