// Command anilist-arr-sync runs the production service or a single CLI sync.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"math"
	"os"
	"os/exec"
	"os/signal"
	"runtime"
	"syscall"
	"time"

	licensing "github.com/lucasskywalker64/anilist-arr-sync"
	"github.com/lucasskywalker64/anilist-arr-sync/internal/logging"
	"github.com/lucasskywalker64/anilist-arr-sync/internal/server"
	"github.com/lucasskywalker64/anilist-arr-sync/internal/updater"
	"github.com/mattn/go-isatty"
)

var (
	version         = "dev"
	commit          = "unknown"
	date            = "unknown"
	updatePublicKey = ""
	launchBrowser   = openBrowser
)

type options struct {
	configPath, dataDir, bindAddress   string
	port                               int
	sync, noBrowser, showVersion, tray bool
	openDashboard                      bool
	showLicense                        bool
	portSet, bindSet                   bool
}

func parseFlags(args []string, out io.Writer) (options, error) {
	var o options
	fs := flag.NewFlagSet("anilist-arr-sync", flag.ContinueOnError)
	fs.SetOutput(out)
	fs.StringVar(&o.configPath, "config", "", "Path to config.xml")
	fs.StringVar(&o.dataDir, "data-dir", "", "Data directory")
	fs.IntVar(&o.port, "port", 0, "HTTP port override")
	fs.StringVar(&o.bindAddress, "bind-address", "", "Bind address override")
	fs.BoolVar(&o.sync, "sync", false, "Run one sync and exit")
	fs.BoolVar(&o.noBrowser, "no-browser", false, "Suppress browser launch")
	fs.BoolVar(&o.showVersion, "version", false, "Print build version")
	fs.BoolVar(&o.showLicense, "license", false, "Print license, third-party notices, and source links")
	fs.BoolVar(&o.tray, "tray", false, "Run with a Windows notification-area icon")
	fs.BoolVar(&o.openDashboard, "open-dashboard", false, "Open the dashboard from a Windows tray shortcut")
	if err := fs.Parse(args); err != nil {
		return o, err
	}
	fs.Visit(func(f *flag.Flag) {
		switch f.Name {
		case "port":
			o.portSet = true
		case "bind-address":
			o.bindSet = true
		}
	})
	if fs.NArg() != 0 {
		return o, fmt.Errorf("unexpected arguments: %v", fs.Args())
	}
	if o.portSet && (o.port < 1 || o.port > 65535) {
		return o, fmt.Errorf("port must be between 1 and 65535")
	}
	return o, nil
}

func main() {
	logging.InitEarly(os.Stderr)
	if len(os.Args) == 3 && os.Args[1] == "--update-worker" {
		if err := updater.RunWorker(os.Args[2]); err != nil {
			logging.Component("updater").Error("update worker failed", "err", err)
			os.Exit(1)
		}
		return
	}
	if handled, err := runPlatformService(); handled || err != nil {
		if err != nil {
			logging.Component("runtime").Error("service exited with error", "err", err)
			os.Exit(1)
		}
		return
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	prepareConsole(stop)
	logging.InitEarly(os.Stderr)
	if err := run(ctx, os.Args[1:], os.Stdout); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return
		}
		logging.Component("runtime").Error("application exited with error", "err", err)
		os.Exit(1)
	}
}

func run(ctx context.Context, args []string, out io.Writer) error {
	return runWithReady(ctx, args, out, func() {})
}

func runWithReady(ctx context.Context, args []string, out io.Writer, ready func()) error {
	return runInstance(ctx, args, out, ready, false)
}

func runInstance(ctx context.Context, args []string, out io.Writer, ready func(), service bool) error {
	o, err := parseFlags(args, out)
	if err != nil {
		return err
	}
	if o.showVersion {
		_, err := fmt.Fprintf(out, "anilist-arr-sync %s (commit %s, built %s)\n", version, commit, date)
		return err
	}
	if o.showLicense {
		_, err := io.WriteString(out, licensing.Information(commit))
		return err
	}
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	paths, err := resolvePaths(o, runtime.GOOS, server.IsContainerized(""))
	if err != nil {
		return err
	}
	openTrayDashboard := o.tray && o.openDashboard && !o.noBrowser && !o.sync
	if openTrayDashboard {
		opened, err := openExistingTrayDashboard(paths.config)
		if opened || err != nil {
			return err
		}
	}
	sessions := server.NewSessionStore(24 * time.Hour)
	sessionDatabase := ""
	sessionSSL := false
	var logMgr *logging.Manager
	prevDefaultLogger := slog.Default()
	defer func() {
		slog.SetDefault(prevDefaultLogger)
		if logMgr != nil {
			_ = logMgr.Close()
		}
	}()
	var handoff *server.RestartHandoff
	defer func() {
		if handoff != nil {
			handoff.Close()
		}
	}()
	logger := logging.Component("runtime")
	failRestart := func(err error) error {
		if handoff != nil {
			logger.Error("restart failed", "err", err)
			handoff.Fail()
			handoff.Wait(ctx)
		}
		return err
	}
	for {
		if ctx.Err() != nil {
			return nil
		}
		r, err := bootstrapWithLogging(ctx, o, paths, service, &logMgr)
		if err != nil {
			return failRestart(err)
		}
		database := dataPath(paths.data, r.cfg.DatabasePath)
		if sessionDatabase != "" && (sessionDatabase != database || sessionSSL != r.listenerCfg.EnableSsl) {
			sessions.RevokeAll()
		}
		sessionDatabase = database
		sessionSSL = r.listenerCfg.EnableSsl
		r.server.SetSessionStore(sessions)
		if o.sync {
			err := r.syncOnce(ctx, out)
			return errors.Join(err, r.close())
		}
		url := r.browserURL()
		removeDashboard := func() {}
		if runtime.GOOS == "windows" && (o.tray || service) {
			// Publish before shortcuts can discover the tray window or running service.
			if pid := os.Getpid(); pid > 0 && uint64(pid) <= math.MaxUint32 {
				path := dashboardEndpointPath(paths.config, uint32(pid))
				if err := publishDashboardEndpoint(path, url); err != nil {
					logger.Warn("publish dashboard URL failed", "err", err)
				} else {
					removeDashboard = func() { _ = os.Remove(path) }
				}
			}
		}
		stopTray := func() {}
		if o.tray {
			stopTray, err = startTray(paths.config, r.browserURL, cancel)
			if err != nil {
				removeDashboard()
				return failRestart(errors.Join(err, r.close()))
			}
		}
		if err := r.server.Start(); err != nil {
			stopTray()
			removeDashboard()
			return failRestart(errors.Join(err, r.close()))
		}
		ready()
		if handoff != nil {
			if err := handoff.Ready(ctx, r.server); err != nil {
				logger.Warn("restart readiness handoff failed", "err", err)
			}
		}
		r.start()
		logger.Info("server listening",
			"url", url,
			"version", version,
			"commit", commit,
			"dataDir", paths.data,
			"logLevel", r.cfg.LogLevel,
			"consoleLogLevel", r.cfg.ConsoleLogLevel,
		)
		if openTrayDashboard || (r.listenerCfg.LaunchBrowser && !o.noBrowser && out == os.Stdout && (runtime.GOOS == "windows" || isatty.IsTerminal(os.Stdout.Fd())) && !server.IsContainerized(r.listenerCfg.UpdateMechanism)) {
			openTrayDashboard = false
			if err := launchBrowser(url); err != nil {
				logger.Warn("failed to open browser", "err", err)
			}
		}
		var listenerErr error
		watched := make(chan struct{})
		stopWatching := make(chan struct{})
		go func() {
			defer close(watched)
			select {
			case <-ctx.Done():
				r.server.NotifyLifecycle(server.LifecycleShutdown)
			case listenerErr = <-r.server.Errors():
				logger.Error("http listener error", "err", listenerErr)
				r.server.NotifyLifecycle(server.LifecycleShutdown)
			case <-stopWatching:
			}
		}()
		action := r.server.WaitLifecycle()
		stopTray()
		removeDashboard()
		close(stopWatching)
		if handoff != nil {
			handoff.Close()
			handoff = nil
		}
		pendingHandoff := r.server.RestartHandoff()
		closeErr := r.close()
		<-watched
		if action == server.LifecycleRestart && ctx.Err() == nil && pendingHandoff != nil {
			if err := pendingHandoff.Start(ctx); err != nil {
				logger.Warn("restart handoff unavailable", "err", err)
				pendingHandoff.Close()
			} else {
				handoff = pendingHandoff
			}
		}
		if err := errors.Join(listenerErr, closeErr); err != nil {
			return failRestart(err)
		}
		if action != server.LifecycleRestart || ctx.Err() != nil {
			logger.Info("server shutdown complete")
			return nil
		}
		logger.Info("restarting from configuration")
	}
}

func openBrowser(url string) error {
	ctx := context.Background()
	var cmd *exec.Cmd
	switch runtime.GOOS {
	case "windows":
		// #nosec G204,G702 -- launches the local dashboard URL in the desktop browser
		cmd = exec.CommandContext(ctx, "rundll32", "url.dll,FileProtocolHandler", url)
	case "darwin":
		// #nosec G204,G702 -- launches the local dashboard URL in the desktop browser
		cmd = exec.CommandContext(ctx, "open", url)
	default:
		// #nosec G204,G702 -- launches the local dashboard URL in the desktop browser
		cmd = exec.CommandContext(ctx, "xdg-open", url)
	}
	if err := cmd.Start(); err != nil {
		return err
	}
	go func() { _ = cmd.Wait() }()
	return nil
}
