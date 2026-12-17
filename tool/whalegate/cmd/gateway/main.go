// Command gateway is the whalegate entry point: a local multi-platform reverse
// proxy that speaks OpenAI Responses, Anthropic Messages and Chat Completions on
// the client side and forwards to per-platform upstreams.
//
// Two launch modes share one binary:
//
//	whalegate.exe                       desktop window (the normal, double-click launch)
//	whalegate.exe -headless             console only, for a terminal or a service
//	whalegate.exe -config x.yaml ...    any flag implies headless
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"html"
	"log/slog"
	"net"
	"os"
	"os/signal"
	"path/filepath"
	"runtime/debug"
	"strconv"
	"syscall"
	"time"

	"whalegate/internal/config"
	"whalegate/internal/desktop"
	"whalegate/internal/gateway"
)

// version is overridable at build time with -ldflags "-X main.version=...".
var version = "dev"

func main() {
	var (
		cfgPath  = flag.String("config", "config.yaml", "path to config.yaml")
		showVer  = flag.Bool("version", false, "print version and exit")
		headless = flag.Bool("headless", false, "run without a window (terminal/service mode)")
		logLevel = flag.String("log", "info", "log level: debug|info|warn|error")
		openURL  = flag.Bool("open", false, "open the console in the default browser instead of a window")
	)
	flag.Parse()

	// A bare double-click passes no arguments: that is the desktop launch. Any
	// configuration flag means the user is driving from a terminal and expects
	// output there, not a window.
	gui := !*headless && !*openURL && flag.NFlag() == 0
	if !gui {
		// The release build is a GUI-subsystem executable, so stdio is detached
		// until it is reconnected; do it before the logger or -version writes.
		attachConsole()
	}

	if *showVer {
		fmt.Println("whalegate", version)
		return
	}

	log := newLogger(*logLevel)
	slog.SetDefault(log)

	cfg, err := config.Load(*cfgPath)
	if err != nil {
		fail(gui, log, "config load failed", err)
		return
	}
	for _, p := range cfg.Platforms {
		if p.Disabled {
			log.Warn("platform disabled", "platform", p.Name, "reason", p.DisabledReason)
		}
	}

	// A soft memory ceiling keeps a long-lived idle proxy from hoarding. It is
	// advisory: Go returns memory to the OS under pressure regardless.
	if os.Getenv("GOMEMLIMIT") == "" {
		debug.SetMemoryLimit(220 << 20) // 220 MiB
	}

	srv, err := gateway.New(cfg, log, version)
	if err != nil {
		fail(gui, log, "gateway init failed", err)
		return
	}
	// One gateway per config directory. A second desktop double-click must open
	// the running console, not start a twin that steals a fallback port and
	// fights over the vault and the WorkBuddy token chain.
	if err := srv.AcquireInstanceLock(configDir(*cfgPath)); err != nil {
		if info, running := gateway.AsInstanceConflict(err); running {
			// The lock file names the console of the instance that holds it. A
			// descriptor inherited across a crash (or a stale copy) can leave it
			// empty, so fall back to asking the usual loopback ports.
			found := gateway.ProbeRunningInstances(gateway.CommonPorts, listenedPort(cfg.Listen))
			url := info.ConsoleURL
			if url == "" {
				url = firstOr(found, "")
			}
			if url != "" {
				log.Info("another instance is running, opening its console", "url", url)
				if gui {
					if werr := desktop.Run(desktop.Options{
						Title: "鲸门 Whalegate", URL: url, Width: 1180, Height: 760,
					}, log); werr != nil {
						openInBrowser(url, log)
					}
					return
				}
				fmt.Println("whalegate 已在运行：", url)
				return
			}
			fail(gui, log, "another instance is running",
				fmt.Errorf("已在运行（pid %d），但读不到它的控制台地址；请先关闭它再启动", info.PID))
			return
		}
		log.Warn("single-instance lock unavailable, continuing", "err", err)
	}
	// A desktop launch should survive a busy port; a configured service should
	// report the failure it was told to use.
	srv.AllowPortFallback(gui)

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	log.Info("whalegate starting", "version", version, "listen", cfg.Listen, "platforms", len(cfg.Platforms))
	if err := srv.Start(); err != nil {
		fail(gui, log, "gateway start failed", err)
		return
	}
	log.Info("console ready", "url", srv.ConsoleURL())

	if !gui {
		if *openURL {
			openInBrowser(srv.ConsoleURL(), log)
		}
		if err := srv.Wait(ctx); err != nil {
			log.Error("gateway stopped with error", "err", err)
			os.Exit(1)
		}
		log.Info("whalegate stopped")
		return
	}

	// Desktop: the window owns the process lifetime.
	windowErr := desktop.Run(desktop.Options{
		Title:  "鲸门 Whalegate",
		URL:    srv.ConsoleURL(),
		Width:  1180,
		Height: 760,
		OnClose: func() {
			shutdownCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			_ = srv.Shutdown(shutdownCtx)
		},
	}, log)
	if windowErr != nil {
		// No WebView2 runtime: serve anyway and let a browser show the console,
		// rather than dying on a machine where the tool would otherwise work.
		log.Warn("native window unavailable, using the default browser", "err", windowErr)
		openInBrowser(srv.ConsoleURL(), log)
		if err := srv.Wait(ctx); err != nil {
			log.Error("gateway stopped with error", "err", err)
			os.Exit(1)
		}
	}
	log.Info("whalegate stopped")
}

// fail reports a startup failure where the user can see it.
//
// In a windowed launch there is no console, so a dialog is the only channel; in
// headless mode stderr already carries it. The window build has no message box
// of its own, so it starts a browser on a generated page — crude, but it is the
// one surface guaranteed to exist on a desktop machine.
func fail(gui bool, log *slog.Logger, msg string, err error) {
	log.Error(msg, "err", err)
	if !gui {
		os.Exit(1)
	}
	page := fmt.Sprintf(`<!doctype html><meta charset="utf-8"><title>鲸门 Whalegate</title>
<body style="font:14px/1.7 system-ui;background:#0b1220;color:#e6eefc;padding:40px">
<h2 style="color:#ff6b7a">启动失败 / start failed</h2>
<p>%s</p><pre style="white-space:pre-wrap;color:#8aa2c4">%s</pre>
<p style="color:#8aa2c4">检查 config.yaml 里的环境变量是否已设置，然后重新启动。</p>
</body>`, html.EscapeString(msg), html.EscapeString(err.Error()))
	path := filepath.Join(os.TempDir(), "whalegate-error.html")
	if writeErr := os.WriteFile(path, []byte(page), 0o600); writeErr == nil {
		openInBrowser(fileURL(path), log)
	}
	os.Exit(1)
}

func newLogger(level string) *slog.Logger {
	var lv slog.Level
	switch level {
	case "debug":
		lv = slog.LevelDebug
	case "warn":
		lv = slog.LevelWarn
	case "error":
		lv = slog.LevelError
	default:
		lv = slog.LevelInfo
	}
	return slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: lv}))
}

var _ = errors.Is

// configDir is the directory that owns the instance lock: the one holding the
// config file, so two different configs can each run a gateway.
func configDir(path string) string {
	abs, err := filepath.Abs(path)
	if err != nil {
		abs = path
	}
	return filepath.Dir(abs)
}

// listenedPort extracts the port of a listen address, 0 when unknown.
func listenedPort(listen string) int {
	_, port, err := net.SplitHostPort(listen)
	if err != nil {
		return 0
	}
	n, _ := strconv.Atoi(port)
	return n
}

func firstOr(list []string, fallback string) string {
	if len(list) > 0 {
		return list[0]
	}
	return fallback
}
