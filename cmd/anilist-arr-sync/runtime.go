package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/lucasskywalker64/anilist-arr-sync/internal/anilist"
	"github.com/lucasskywalker64/anilist-arr-sync/internal/backup"
	"github.com/lucasskywalker64/anilist-arr-sync/internal/config"
	"github.com/lucasskywalker64/anilist-arr-sync/internal/diagnostics"
	"github.com/lucasskywalker64/anilist-arr-sync/internal/fribb"
	"github.com/lucasskywalker64/anilist-arr-sync/internal/logging"
	"github.com/lucasskywalker64/anilist-arr-sync/internal/notification"
	"github.com/lucasskywalker64/anilist-arr-sync/internal/orchestrator"
	"github.com/lucasskywalker64/anilist-arr-sync/internal/scheduler"
	"github.com/lucasskywalker64/anilist-arr-sync/internal/servarr"
	"github.com/lucasskywalker64/anilist-arr-sync/internal/server"
	"github.com/lucasskywalker64/anilist-arr-sync/internal/storage"
	"github.com/lucasskywalker64/anilist-arr-sync/internal/updater"
)

type appRuntime struct {
	cfg         *config.Config
	listenerCfg config.Config
	db          *storage.DB
	server      *server.Server
	orch        *orchestrator.Orchestrator
	scheduler   *scheduler.Scheduler
	loader      *fribb.Loader
	client      *http.Client
	logMgr      *logging.Manager
	ownedLogMgr *logging.Manager
	prevDefault *slog.Logger
	ctx         context.Context
	cancel      context.CancelFunc
	workers     sync.WaitGroup
}

func bootstrap(ctx context.Context, o options, paths runtimePaths) (*appRuntime, error) {
	return bootstrapWithLogging(ctx, o, paths, false, nil)
}

func bootstrapWithLogging(ctx context.Context, o options, paths runtimePaths, service bool, logMgrPtr **logging.Manager) (*appRuntime, error) {
	cfg, err := loadConfig(paths)
	if err != nil {
		return nil, err
	}
	listenerCfg := *cfg
	var portOverride *int
	var bindOverride *string
	if o.portSet {
		portOverride = &o.port
		listenerCfg.Port = o.port
	}
	if o.bindSet {
		bindOverride = &o.bindAddress
		listenerCfg.BindAddress = o.bindAddress
	}
	if err := listenerCfg.Validate(); err != nil {
		return nil, err
	}
	logSettings := logging.Settings{
		LogLevel:        cfg.LogLevel,
		ConsoleLogLevel: cfg.ConsoleLogLevel,
		LogSizeLimit:    cfg.LogSizeLimit,
		LogRotate:       cfg.LogRotate,
	}
	var logMgr *logging.Manager
	var ownedLogMgr *logging.Manager
	var prevDefault *slog.Logger
	if logMgrPtr == nil || *logMgrPtr == nil {
		var console io.Writer = os.Stderr
		if service {
			console = nil
		}
		mgr, err := logging.NewManager(paths.data, console, logSettings)
		if err != nil {
			return nil, err
		}
		logMgr = mgr
		if logMgrPtr != nil {
			*logMgrPtr = mgr
		} else {
			ownedLogMgr = mgr
			prevDefault = slog.Default()
		}
	} else {
		if err := (*logMgrPtr).Reconfigure(logSettings); err != nil {
			return nil, err
		}
		logMgr = *logMgrPtr
	}
	slog.SetDefault(logMgr.Logger())
	closeOwnedLog := func() error {
		if ownedLogMgr == nil {
			return nil
		}
		if prevDefault != nil {
			slog.SetDefault(prevDefault)
		}
		return ownedLogMgr.Close()
	}
	backupDir := dataPath(paths.data, cfg.BackupFolder)
	if err := os.MkdirAll(backupDir, 0700); err != nil {
		return nil, errors.Join(err, closeOwnedLog())
	}
	client, err := outboundClient(*cfg)
	if err != nil {
		return nil, errors.Join(err, closeOwnedLog())
	}
	db, err := storage.Open(dataPath(paths.data, cfg.DatabasePath)) // Open runs migrations on every boot.
	if err != nil {
		client.CloseIdleConnections()
		return nil, errors.Join(err, closeOwnedLog())
	}
	fail := func(err error) (*appRuntime, error) {
		client.CloseIdleConnections()
		return nil, errors.Join(err, db.Close(), closeOwnedLog())
	}
	sonarrClient, radarrClient, err := servarr.NewClients(cfg.SonarrURL, cfg.SonarrAPIKey, cfg.RadarrURL, cfg.RadarrAPIKey, servarr.WithHTTPClient(client))
	if err != nil {
		return fail(err)
	}
	al := anilist.NewClient("", anilist.WithHTTPClient(client))
	orch := orchestrator.New(db, cfg, al, sonarrClient, radarrClient)
	backups := backup.NewEngine(db, paths.config, backupDir, backup.WithVersion(version), backup.WithRetention(cfg.BackupRetention))
	srv := server.NewServer(cfg, paths.config, db, orch, backups)
	srv.SetBackupSettingsPreparation(func(current, next config.Config) (func(), error) {
		dir := dataPath(paths.data, next.BackupFolder)
		if next.BackupFolder != current.BackupFolder {
			if err := writableDirectory(dir); err != nil {
				return nil, err
			}
		}
		return func() { backups.UpdateSettings(dir, next.BackupRetention) }, nil
	})
	srv.SetLogManager(logMgr)
	srv.SetLoggingSettingsPreparation(func(_, next config.Config) (func(), error) {
		nextSettings := logging.Settings{
			LogLevel:        next.LogLevel,
			ConsoleLogLevel: next.ConsoleLogLevel,
			LogSizeLimit:    next.LogSizeLimit,
			LogRotate:       next.LogRotate,
		}
		return func() {
			if err := logMgr.Reconfigure(nextSettings); err != nil {
				logging.Component("runtime").Warn("failed to apply logging settings", "err", err)
			}
		}, nil
	})
	srv.SetOutboundHTTPClient(client)
	srv.SetAniListClient(al)
	srv.SetListenerOverrides(portOverride, bindOverride)
	srv.SetVersion(version)
	srv.SetBuildCommit(commit)
	notifier := notification.NewDispatcher(notification.NewStore(db), client)
	srv.SetNotifier(notifier)
	if !cfg.SyncConfigured() {
		logging.Component("runtime").Warn("scheduled sync idle: configure AniList and a Servarr URL/API key")
	}
	scheduled := scheduler.New(*cfg, orch, backups, srv.AutomaticUpdate)
	srv.SetScheduler(scheduled)
	if diagRec := logMgr.Diagnostics(); diagRec != nil {
		diagRec.SetBuildIdentity(srv.InstanceID(), version, commit)
		diagRec.SetStorageProbe(db.ProbeDiagnostics)
		diagRec.SetServerProbe(srv.ProbeDiagnostics)
		diagRec.SetBackupProbe(backups.ProbeDiagnostics)
		db.SetDiagnostics(diagRec)
		orch.SetDiagnostics(diagRec)
		backups.SetDiagnostics(diagRec)
		notifier.SetDiagnostics(diagRec)
		scheduled.SetDiagnostics(diagRec)
	}
	ctx, cancel := context.WithCancel(ctx)
	r := &appRuntime{cfg: cfg, listenerCfg: listenerCfg, db: db, server: srv, orch: orch, scheduler: scheduled,
		loader: fribb.NewLoader(db, fribb.WithHTTPClient(client)), client: client, logMgr: logMgr, ownedLogMgr: ownedLogMgr, prevDefault: prevDefault, ctx: ctx, cancel: cancel}
	scheduled.SetSyncPreparation(r.ensureSyncMappings)
	srv.SetSyncPreparation(r.ensureSyncMappings)
	exe, err := os.Executable()
	if err != nil {
		return fail(err)
	}
	exe, err = filepath.EvalSymlinks(exe)
	if err != nil {
		return fail(err)
	}
	args := append([]string(nil), os.Args[1:]...)
	args = append(args, "--data-dir", paths.data, "--config", paths.config)
	engine := &updater.Engine{DB: db, Client: client, APIBase: "https://api.github.com/repos/lucasskywalker64/anilist-arr-sync",
		PublicKey: updatePublicKey, Platform: runtime.GOOS, Arch: runtime.GOARCH,
		Current: updater.Identity{Version: version, Commit: commit, Channel: cfg.UpdateBranch}, Executable: exe,
		Staging: filepath.Join(paths.data, "staging"), HealthURL: r.healthURL(), InstanceID: srv.InstanceID(),
		Args: args, Config: srv.Config, Container: server.IsContainerized}
	engine.Launch = func(ctx context.Context, plan string) error {
		managed, err := updater.SpawnWorker(ctx, plan, exe)
		if err != nil {
			return err
		}
		if !managed {
			srv.NotifyLifecycle(server.LifecycleShutdown)
		}
		return nil
	}
	srv.SetUpdater(engine)
	return r, nil
}

func (r *appRuntime) refreshMappings(ctx context.Context) error {
	start := time.Now()
	op := diagnostics.OperationFromContext(ctx)
	res, err := r.loader.Sync(ctx)
	if err != nil {
		if errors.Is(err, fribb.ErrSyncInProgress) {
			return err
		}
		meta, cachedErr := r.loader.GetMeta(ctx)
		if cachedErr != nil || meta.EntryCount == 0 {
			dur := time.Since(start)
			op.RecordMappingOutcome(diagnostics.MappingUnavailable, 0, 0, 0, dur)
			op.RecordPhase("prepare_mappings", diagnostics.OutcomeFailed, diagnostics.ReasonMappingUnavailable, dur, nil)
			return err
		}
		dur := time.Since(start)
		var cacheAge time.Duration
		if !meta.LastCheckedAt.IsZero() {
			cacheAge = time.Since(meta.LastCheckedAt)
		}
		op.RecordMappingOutcome(diagnostics.MappingFallback, cacheAge, 0, meta.EntryCount, dur)
		op.RecordPhase("prepare_mappings", diagnostics.OutcomeSuccess, diagnostics.ReasonMappingFallback, dur, map[string]int64{
			"cachedEntries":   int64(meta.EntryCount),
			"cacheAgeSeconds": max(int64(cacheAge.Seconds()), 0),
		})
		logging.Component("fribb").Warn("Fribb refresh failed, using cached mappings", "err", err, "cachedEntries", meta.EntryCount)
		return nil
	}
	dur := time.Since(start)
	if res != nil && res.NotModified {
		op.RecordPhase("prepare_mappings", diagnostics.OutcomeSuccess, diagnostics.ReasonMappingNotModified, dur, map[string]int64{
			"cachedEntries": int64(res.EntryCount),
		})
	} else {
		entries := int64(0)
		if res != nil {
			entries = int64(res.EntryCount)
		}
		op.RecordPhase("prepare_mappings", diagnostics.OutcomeSuccess, diagnostics.ReasonMappingRefreshed, dur, map[string]int64{
			"entries": entries,
		})
	}
	return nil
}

func (r *appRuntime) ensureSyncMappings(ctx context.Context) error {
	start := time.Now()
	op := diagnostics.OperationFromContext(ctx)
	for {
		meta, err := r.loader.GetMeta(ctx)
		if err == nil && meta.EntryCount > 0 {
			dur := time.Since(start)
			var cacheAge time.Duration
			if !meta.LastCheckedAt.IsZero() {
				cacheAge = time.Since(meta.LastCheckedAt)
			}
			op.RecordMappingOutcome(diagnostics.MappingReused, cacheAge, 0, meta.EntryCount, dur)
			op.RecordPhase("prepare_mappings", diagnostics.OutcomeSuccess, diagnostics.ReasonMappingReused, dur, map[string]int64{
				"cachedEntries":   int64(meta.EntryCount),
				"cacheAgeSeconds": max(int64(cacheAge.Seconds()), 0),
			})
			return nil
		}
		if err := r.refreshMappings(ctx); !errors.Is(err, fribb.ErrSyncInProgress) {
			return err
		}
		// The startup refresh is already loading mappings. Wait for it to publish them.
		timer := time.NewTimer(100 * time.Millisecond)
		select {
		case <-ctx.Done():
			timer.Stop()
			dur := time.Since(start)
			op.RecordMappingOutcome(diagnostics.MappingUnavailable, 0, 0, 0, dur)
			op.RecordPhase("prepare_mappings", diagnostics.OutcomeFailed, diagnostics.ReasonContextCanceled, dur, nil)
			return ctx.Err()
		case <-timer.C:
		}
	}
}

func (r *appRuntime) syncOnce(ctx context.Context, out io.Writer) error {
	var diagRec *diagnostics.Recorder
	if r.logMgr != nil {
		diagRec = r.logMgr.Diagnostics()
	}
	opCtx, op := diagRec.StartOperation(ctx, diagnostics.OperationStartParams{
		Kind:    diagnostics.OperationKindSync,
		Trigger: string(orchestrator.TriggerCLI),
		DryRun:  r.cfg.DryRunMode,
	})
	if !r.cfg.SyncConfigured() {
		op.RecordPhase("admission", diagnostics.OutcomeFailed, diagnostics.ReasonNotConfigured, 0, nil)
		op.Finish(diagnostics.OutcomeFailed, diagnostics.ReasonNotConfigured)
		return errors.New("sync requires an AniList username and a Servarr URL/API key")
	}
	if err := r.refreshMappings(opCtx); err != nil {
		op.Finish(diagnostics.OutcomeFailed, diagnostics.ReasonMappingUnavailable)
		_, writeErr := fmt.Fprintf(out, "FAILED: could not prepare mappings (operationId=%s): %v\n", op.ID(), err)
		return errors.Join(fmt.Errorf("fribb mappings: %w", err), writeErr)
	}
	op.RecordPhase("admission", diagnostics.OutcomeSuccess, "", 0, nil)
	report, err := r.orch.Sync(opCtx, orchestrator.TriggerCLI)
	if report != nil {
		_, writeErr := fmt.Fprintf(out, "%s: scanned=%d addedRadarr=%d monitoredSonarr=%d queuedReview=%d errors=%d operationId=%s\n",
			report.Status, report.ItemsScanned, report.AddedRadarr, report.MonitoredSonarr, report.QueuedReview, len(report.Errors), op.ID())
		err = errors.Join(err, writeErr)
		if report.Status != orchestrator.SyncStatusSuccess {
			err = errors.Join(err, fmt.Errorf("sync %s: %s", report.Status, strings.Join(report.Errors, "; ")))
		}
	} else if err != nil {
		op.Finish(diagnostics.OutcomeFailed, diagnostics.ReasonInternalError)
	}
	return err
}

func (r *appRuntime) start() {
	r.scheduler.Start(r.ctx)
	r.workers.Add(1)
	go func() {
		defer r.workers.Done()
		ticker := time.NewTicker(24 * time.Hour)
		defer ticker.Stop()
		for {
			if err := r.refreshMappings(r.ctx); err != nil && r.ctx.Err() == nil {
				logging.Component("fribb").Error("Fribb refresh failed", "err", err)
			}
			select {
			case <-r.ctx.Done():
				return
			case <-ticker.C:
			}
		}
	}()
}

func (r *appRuntime) close() error {
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	return r.shutdown(ctx)
}

func (r *appRuntime) shutdown(ctx context.Context) error {
	r.cancel()
	shutdownErr := r.server.Shutdown(ctx)
	r.scheduler.Stop()
	r.workers.Wait()
	notificationErr := r.server.Notifier().Close(ctx)
	r.client.CloseIdleConnections()
	// Flush the final partial system rollup bucket and queued diagnostic events while r.db
	// and logs.db are still open so appDb gauges are captured before pools drain.
	if r.logMgr != nil {
		if diagRec := r.logMgr.Diagnostics(); diagRec != nil {
			flushCtx, flushCancel := context.WithTimeout(context.Background(), 2*time.Second)
			_ = diagRec.FlushShutdown(flushCtx)
			flushCancel()
		}
	}
	drainErr := r.db.Drain(ctx)
	closeDBErr := r.db.Close()
	var logErr error
	if r.ownedLogMgr != nil {
		if r.prevDefault != nil {
			slog.SetDefault(r.prevDefault)
		}
		logErr = r.ownedLogMgr.Close()
	}
	return errors.Join(shutdownErr, notificationErr, drainErr, closeDBErr, logErr)
}

func (r *appRuntime) browserURL() string {
	return dashboardURL(r.listenerCfg)
}

func dashboardURL(cfg config.Config) string {
	host := cfg.BindAddress
	if host == "" || host == "0.0.0.0" || host == "::" {
		host = "localhost"
	}
	scheme, port := "http", cfg.Port
	if cfg.EnableSsl {
		scheme, port = "https", cfg.SslPort
	}
	return scheme + "://" + net.JoinHostPort(host, strconv.Itoa(port)) + "/" + strings.Trim(cfg.URLBase, "/")
}

func (r *appRuntime) healthURL() string {
	host := r.listenerCfg.BindAddress
	if host == "" || host == "0.0.0.0" {
		host = "127.0.0.1"
	}
	if host == "::" {
		host = "::1"
	}
	// The existing HTTP listener remains available alongside HTTPS. Probe locally
	// without reading certificate/key files or weakening TLS verification.
	base := strings.Trim(strings.TrimSpace(r.listenerCfg.URLBase), "/")
	if base != "" {
		base = "/" + base
	}
	return "http://" + net.JoinHostPort(host, strconv.Itoa(r.listenerCfg.Port)) + base + "/api/v1/health"
}
