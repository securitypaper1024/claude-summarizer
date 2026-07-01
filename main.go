package main

import (
	"context"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"runtime"
	"strings"
	"syscall"
	"time"

	"github.com/admin/claude-summarizer/internal/config"
	"github.com/admin/claude-summarizer/internal/feishu"
	"github.com/admin/claude-summarizer/internal/runner"
	"github.com/admin/claude-summarizer/internal/service"
	"github.com/admin/claude-summarizer/internal/store"
	"github.com/admin/claude-summarizer/internal/summarize"
)

const serviceName = "ClaudeSummarizer"

func main() {
	// Windows: when the SCM starts the service, it re-invokes this binary with
	// the configured Arguments (e.g. ["run","--config","..."]). kardianos/service
	// hooks the binary via a windows-init function; we must call svc.Run() for
	// the SCM handshake to complete. Detect service mode by checking the parent
	// process — SCM launches services under services.exe.
	if isWindowsServiceMode() {
		runAsService()
		return
	}

	if len(os.Args) < 2 {
		usage()
		os.Exit(2)
	}
	cmd := os.Args[1]
	args := os.Args[2:]

	switch cmd {
	case "run":
		cmdRun(args)
	case "once":
		cmdOnce(args)
	case "install":
		cmdInstall(args)
	case "uninstall":
		cmdUninstall(args)
	case "start":
		cmdControl(args, "start")
	case "stop":
		cmdControl(args, "stop")
	case "restart":
		cmdControl(args, "restart")
	case "-h", "--help", "help":
		usage()
	case "version":
		fmt.Println(serviceName + " v0.1.0")
	default:
		fmt.Fprintf(os.Stderr, "unknown command: %s\n\n", cmd)
		usage()
		os.Exit(2)
	}
}

// runAsService is the entry point when invoked by the Windows SCM.
// It builds the same Program used by `install` and hands control to
// kardianos/service's Run(), which handles the SCM status handshake
// (SERVICE_START_PENDING → SERVICE_RUNNING → SERVICE_STOPPED).
func runAsService() {
	// In service mode, os.Args is what we set in Config.Arguments at install
	// time: ["run","--config","<path>"]. Parse those flags to recover the
	// config path.
	configPath, _ := parseCommonFlags(os.Args[1:])
	cfg, err := loadConfig(configPath)
	if err != nil {
		fmt.Fprintln(os.Stderr, "service config load failed:", err)
		os.Exit(1)
	}
	logger, cleanup, err := setupLogger(cfg)
	if err != nil {
		fmt.Fprintln(os.Stderr, "service logger setup failed:", err)
		os.Exit(1)
	}
	defer cleanup()
	slog.SetDefault(logger)

	prog := &service.Program{RunFunc: func(ctx context.Context) error {
		r, _, err := buildRunner(cfg, logger)
		if err != nil {
			return err
		}
		c, err := runner.NewCron(r, cfg.Schedule, nil, logger)
		if err != nil {
			return err
		}
		c.Start()
		logger.Info("service started (SCM-managed)",
			"schedule", cfg.Schedule, "timezone", cfg.Timezone)
		<-ctx.Done()
		logger.Info("service stopping")
		stopCtx := c.Stop()
		<-stopCtx.Done()
		return nil
	}}

	s, err := service.Make(prog, service.Config{
		Name:        serviceName,
		DisplayName: cfg.Service.DisplayName,
		Description: cfg.Service.Description,
		Arguments:   []string{"run", "--config", configPath},
	})
	if err != nil {
		logger.Error("service init failed", "err", err)
		os.Exit(1)
	}
	if err := s.Run(); err != nil {
		logger.Error("service Run returned error", "err", err)
		os.Exit(1)
	}
}

func usage() {
	fmt.Fprint(os.Stderr, "Claude Summarizer — scheduled Claude Code session summaries to Feishu.\n\n")
	fmt.Fprint(os.Stderr, "Usage:\n  "+filepath.Base(os.Args[0])+" <command> [flags]\n\n")
	fmt.Fprint(os.Stderr, `Commands:
  run          Run as a foreground daemon (cron-driven). Use this for testing or Task Scheduler.
  once         Do a single sweep and exit. Use --session <id> to process only one.
  install      Register as a Windows Service. Requires --user/--password to run as a real user.
  uninstall    Remove the Windows Service.
  start        Start the installed Windows Service.
  stop         Stop the installed Windows Service.
  restart      Restart the installed Windows Service.

Common flags:
  --config <path>   Path to config.yaml (defaults to config.yaml next to the binary)

Examples:
  claude-summarizer.exe once --config config.yaml
  claude-summarizer.exe run  --config config.yaml
  claude-summarizer.exe install --config config.yaml --user <your-user> --password ***
`)
}

// parseCommonFlags extracts --config (and ignores --user/--password when irrelevant).
// It returns the config path and the remaining non-flag args.
func parseCommonFlags(args []string) (configPath string, rest []string) {
	fs := flag.NewFlagSet("common", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	var cp string
	fs.StringVar(&cp, "config", "", "path to config.yaml")
	_ = fs.Parse(args)
	return cp, fs.Args()
}

func loadConfig(configPath string) (*config.Config, error) {
	if configPath == "" {
		// default: next to the binary
		exe, err := os.Executable()
		if err == nil {
			candidate := filepath.Join(filepath.Dir(exe), "config.yaml")
			if _, err := os.Stat(candidate); err == nil {
				configPath = candidate
			}
		}
	}
	if configPath == "" {
		return nil, fmt.Errorf("config.yaml not found; pass --config explicitly")
	}
	cfg, err := config.Load(configPath)
	if err != nil {
		return nil, err
	}
	cfg.ApplyEnv()
	return cfg, nil
}

func setupLogger(cfg *config.Config) (*slog.Logger, func(), error) {
	if err := cfg.EnsureParentDirs(); err != nil {
		return nil, nil, err
	}
	var level slog.Level
	switch cfg.LogLevel {
	case "DEBUG":
		level = slog.LevelDebug
	case "WARN":
		level = slog.LevelWarn
	case "ERROR":
		level = slog.LevelError
	default:
		level = slog.LevelInfo
	}

	var w io.Writer
	cleanup := func() {}
	if cfg.LogFile == "" {
		w = os.Stdout
	} else {
		f, err := os.OpenFile(cfg.LogFile, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o644)
		if err != nil {
			return nil, nil, fmt.Errorf("open log file %s: %w", cfg.LogFile, err)
		}
		w = io.MultiWriter(os.Stdout, f)
		cleanup = func() { _ = f.Close() }
	}
	handler := slog.NewTextHandler(w, &slog.HandlerOptions{Level: level})
	return slog.New(handler), cleanup, nil
}

func buildRunner(cfg *config.Config, logger *slog.Logger) (*runner.Runner, *store.Store, error) {
	st, err := store.Load(cfg.StateFile)
	if err != nil {
		return nil, nil, fmt.Errorf("load state: %w", err)
	}
	sum := summarize.New(summarize.Config{
		Bin:        cfg.Claude.Bin,
		TimeoutSec: cfg.Claude.TimeoutSec,
		Model:      cfg.Claude.Model,
	}, logger)
	fc := feishu.New(cfg.LarkCLI.Bin, cfg.LarkCLI.WikiSpaceID, logger)
	r := runner.New(cfg, st, sum, fc, logger)
	return r, st, nil
}

func cmdOnce(args []string) {
	fs := flag.NewFlagSet("once", flag.ContinueOnError)
	var configPath, onlySession, onlyDate string
	fs.StringVar(&configPath, "config", "", "path to config.yaml")
	fs.StringVar(&onlySession, "session", "", "only process this session id (debug)")
	fs.StringVar(&onlyDate, "date", "", "only regenerate this date (YYYY-MM-DD), scanning all files (debug/backfill)")
	if err := fs.Parse(args); err != nil {
		fail(err)
	}
	if rest := fs.Args(); len(rest) > 0 && onlySession == "" {
		onlySession = rest[0] // positional alias for --session
	}

	cfg, err := loadConfig(configPath)
	if err != nil {
		fail(err)
	}
	logger, cleanup, err := setupLogger(cfg)
	if err != nil {
		fail(err)
	}
	defer cleanup()
	slog.SetDefault(logger)

	r, _, err := buildRunner(cfg, logger)
	if err != nil {
		fail(err)
	}

	ctx, cancel := context.WithTimeout(context.Background(), time.Duration(cfg.Run.PerTriggerMaxSec)*time.Second)
	defer cancel()

	stats, err := r.RunOnce(ctx, onlySession, onlyDate)
	if err != nil {
		logger.Error("once failed", "err", err)
		os.Exit(1)
	}
	fmt.Printf("Scanned=%d Insufficient=%d FeedbackLoop=%d New=%d Updated=%d Unchanged=%d Failed=%d Duration=%s\n",
		stats.FilesScanned, stats.Insufficient, stats.FeedbackLoop,
		stats.SummarizedNew, stats.Updated, stats.Unchanged, stats.Failed,
		stats.FinishedAt.Sub(stats.StartedAt).String())
	for _, e := range stats.Errors {
		fmt.Fprintln(os.Stderr, " - "+e)
	}
	if stats.Failed > 0 {
		os.Exit(1)
	}
}

func cmdRun(args []string) {
	configPath, _ := parseCommonFlags(args)
	cfg, err := loadConfig(configPath)
	if err != nil {
		fail(err)
	}
	logger, cleanup, err := setupLogger(cfg)
	if err != nil {
		fail(err)
	}
	defer cleanup()
	slog.SetDefault(logger)

	if isWindowsService() {
		logger.Info("detected Windows Service environment; ensure account has access to user credentials (run install with --user)")
	}

	r, _, err := buildRunner(cfg, logger)
	if err != nil {
		fail(err)
	}

	ctx, cancel := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer cancel()

	c, err := runner.NewCron(r, cfg.Schedule, nil, logger)
	if err != nil {
		fail(err)
	}
	c.Start()
	logger.Info("daemon running",
		"schedule", cfg.Schedule,
		"timezone", cfg.Timezone,
		"session_root", cfg.SessionRoot)

	<-ctx.Done()
	logger.Info("shutdown signal received")
	stopCtx := c.Stop()
	<-stopCtx.Done()
}

func cmdInstall(args []string) {
	fs := flag.NewFlagSet("install", flag.ContinueOnError)
	var configPath, user, password string
	fs.StringVar(&configPath, "config", "", "path to config.yaml")
	fs.StringVar(&user, "user", "", "Windows account to run the service as (DOMAIN\\user or .\\user)")
	fs.StringVar(&password, "password", "", "password for the account (use .\\user for local)")
	if err := fs.Parse(args); err != nil {
		fail(err)
	}
	cfg, err := loadConfig(configPath)
	if err != nil {
		fail(err)
	}
	if user == "" {
		fmt.Fprintln(os.Stderr, "WARNING: --user not provided. The service will run as LocalSystem and likely")
		fmt.Fprintln(os.Stderr, "         FAIL to access Claude OAuth / lark-cli keychain. Re-install with:")
		fmt.Fprintln(os.Stderr, "         --user <your-user> --password <your-password>")
		fmt.Fprintln(os.Stderr, "")
	}
	// absolute config path for service args
	absConfig, _ := filepath.Abs(configPath)
	if _, err := os.Stat(absConfig); err != nil {
		fail(fmt.Errorf("config path invalid: %w", err))
	}
	prog := &service.Program{RunFunc: func(ctx context.Context) error {
		logger, cleanup, err := setupLogger(cfg)
		if err != nil {
			return err
		}
		defer cleanup()
		slog.SetDefault(logger)

		r, _, err := buildRunner(cfg, logger)
		if err != nil {
			return err
		}
		c, err := runner.NewCron(r, cfg.Schedule, nil, logger)
		if err != nil {
			return err
		}
		c.Start()
		logger.Info("service started", "schedule", cfg.Schedule)
		<-ctx.Done()
		c.Stop()
		return nil
	}}
	s, err := service.Make(prog, service.Config{
		Name:        serviceName,
		DisplayName: cfg.Service.DisplayName,
		Description: cfg.Service.Description,
		UserName:    user,
		Password:    password,
		Arguments:   []string{"run", "--config", absConfig},
	})
	if err != nil {
		fail(err)
	}
	if err := s.Install(); err != nil {
		fail(fmt.Errorf("install service: %w", err))
	}
	// Install() already set the logon account + password via kardianos
	// (Option["Password"]). This sc.exe call is now a redundant re-affirmation /
	// safety net in case the CreateService path ever diverges.
	if user != "" {
		if err := service.ConfigureCredentials(serviceName, user, password); err != nil {
			fmt.Fprintf(os.Stderr, "WARN: sc.exe config failed: %v\n", err)
			fmt.Fprintln(os.Stderr, "       Set the service's logon account manually via services.msc.")
		}
	}
	fmt.Printf("Service %q installed.\n", serviceName)
	if user == "" {
		fmt.Println("Re-run install with --user <name> --password <pwd> if authentication fails.")
	} else {
		fmt.Printf("Configured to run as %q. Use 'start' to launch it.\n", user)
	}
}

func cmdUninstall(args []string) {
	configPath, _ := parseCommonFlags(args)
	cfg, err := loadConfig(configPath)
	if err != nil {
		// allow uninstall even if config moved; build a minimal default
		cfg, _ = config.Load("")
	}
	prog := &service.Program{}
	s, err := service.Make(prog, service.Config{
		Name:        serviceName,
		DisplayName: cfg.Service.DisplayName,
		Description: cfg.Service.Description,
	})
	if err != nil {
		fail(err)
	}
	if err := s.Uninstall(); err != nil {
		fail(fmt.Errorf("uninstall service: %w", err))
	}
	fmt.Printf("Service %q uninstalled.\n", serviceName)
}

func cmdControl(args []string, op string) {
	configPath, _ := parseCommonFlags(args)
	cfg, _ := loadConfigOrDefault(configPath)
	prog := &service.Program{}
	s, err := service.Make(prog, service.Config{
		Name:        serviceName,
		DisplayName: cfg.Service.DisplayName,
		Description: cfg.Service.Description,
	})
	if err != nil {
		fail(err)
	}
	switch op {
	case "start":
		if err := s.Start(); err != nil {
			fail(fmt.Errorf("start service: %w", err))
		}
		fmt.Println("Service started.")
	case "stop":
		if err := s.Stop(); err != nil {
			fail(fmt.Errorf("stop service: %w", err))
		}
		fmt.Println("Service stopped.")
	case "restart":
		_ = s.Stop()
		time.Sleep(time.Second)
		if err := s.Start(); err != nil {
			fail(fmt.Errorf("restart service: %w", err))
		}
		fmt.Println("Service restarted.")
	}
}

func loadConfigOrDefault(configPath string) (*config.Config, error) {
	if configPath == "" {
		return config.Load("")
	}
	cfg, err := config.Load(configPath)
	if err != nil {
		return config.Load("")
	}
	return cfg, nil
}

func fail(err error) {
	fmt.Fprintln(os.Stderr, "error:", err)
	os.Exit(1)
}

// isWindowsServiceMode reports whether we're running under service control.
// SCM launches services with parent = services.exe; we detect that to route
// into svc.Run() instead of the CLI command dispatcher.
func isWindowsServiceMode() bool {
	if runtime.GOOS != "windows" {
		return false
	}
	ppid := os.Getppid()
	if ppid <= 0 {
		return false
	}
	exe, err := exec.Command("powershell.exe", "-NoProfile",
		"-Command", "(Get-Process -Id "+itoa(ppid)+").ProcessName").Output()
	if err != nil {
		return false
	}
	name := strings.TrimSpace(string(exe))
	return strings.EqualFold(name, "services")
}

// isInteractive reports whether stdout is attached to a console.
// Kept for backward-compat with any callers.
func isWindowsService() bool {
	return isWindowsServiceMode()
}

func itoa(n int) string {
	if n == 0 {
		return "0"
	}
	neg := n < 0
	if neg {
		n = -n
	}
	var buf [16]byte
	i := len(buf)
	for n > 0 {
		i--
		buf[i] = byte('0' + n%10)
		n /= 10
	}
	if neg {
		i--
		buf[i] = '-'
	}
	return string(buf[i:])
}
