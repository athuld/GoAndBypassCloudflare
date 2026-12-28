package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/signal"
	"strconv"
	"strings"
	"syscall"
	"time"

	goandbypasscloudflare "github.com/athuld/GoAndBypassCloudflare"
)

type cliConfig struct {
	host                 string
	port                 int
	workers              int
	logLevel             string
	browsers             int
	headless             bool
	enableCache          bool
	authToken            string
	dashboardHistoryFile string
	mcpEnabled           bool
}

func envIntOr(key string, def int) int {
	n, err := strconv.Atoi(os.Getenv(key))
	if err != nil {
		return def
	}
	return n
}

func envBoolOr(key string, def bool) bool {
	v := strings.TrimSpace(strings.ToLower(os.Getenv(key)))
	if v == "" {
		return def
	}
	return v == "1" || v == "true" || v == "yes" || v == "on"
}

func parseFlags(args []string, stderr io.Writer) (cliConfig, error) {
	defPort := envIntOr("PORT", goandbypasscloudflare.DefaultPort)
	defBrowsers := envIntOr("CF_BROWSERS", 3)
	defLogLevel := os.Getenv("CF_LOG_LEVEL")
	if defLogLevel == "" {
		defLogLevel = "info"
	}
	defCache := envBoolOr("CF_CACHE_ENABLED", true)
	defMCP := envBoolOr("CF_MCP_ENABLED", true)
	defDashboardHistory := os.Getenv("CF_DASHBOARD_HISTORY_FILE")
	if defDashboardHistory == "" {
		defDashboardHistory = "dashboard-history.jsonl"
	}
	cfg := cliConfig{}
	fs := flag.NewFlagSet("goandbypasscloudflare", flag.ContinueOnError)
	fs.SetOutput(stderr)
	fs.StringVar(&cfg.host, "host", goandbypasscloudflare.DefaultHost, "Host to bind to")
	fs.IntVar(&cfg.port, "port", defPort, "Port to bind to (env PORT)")
	fs.IntVar(&cfg.workers, "workers", 1, "Number of worker processes")
	fs.StringVar(&cfg.logLevel, "log-level", defLogLevel, "Log level: debug, info, warn or error (env CF_LOG_LEVEL)")
	fs.IntVar(&cfg.browsers, "browsers", defBrowsers, "Number of reused browsers per worker (default 3)")
	fs.BoolVar(&cfg.headless, "headless", true, "Run browsers headless (always enabled; accepted for compatibility)")
	fs.BoolVar(&cfg.enableCache, "enable-cache", defCache, "Cache clearance cookies and reuse mirror sessions; set false to disable (env CF_CACHE_ENABLED)")
	fs.StringVar(&cfg.authToken, "auth-token", "", "Require this value in the x-auth-token header on every request (env CF_AUTH_TOKEN)")
	fs.StringVar(&cfg.dashboardHistoryFile, "dashboard-history-file", defDashboardHistory, "Path to persistent JSONL request history (env CF_DASHBOARD_HISTORY_FILE)")
	fs.BoolVar(&cfg.mcpEnabled, "mcp", defMCP, "Expose the MCP JSON-RPC endpoint at /mcp (env CF_MCP_ENABLED)")
	if err := fs.Parse(args); err != nil {
		return cfg, err
	}
	if fs.NArg() > 0 {
		return cfg, fmt.Errorf("unexpected arguments: %v", fs.Args())
	}
	if cfg.browsers < 1 {
		return cfg, errors.New("--browsers must be >= 1")
	}
	if cfg.port < 1 || cfg.port > 65535 {
		return cfg, errors.New("--port must be between 1 and 65535")
	}
	if cfg.workers < 1 {
		return cfg, errors.New("--workers must be >= 1")
	}
	return cfg, nil
}

func applyEnv(cfg cliConfig) {
	_ = os.Setenv("CF_BROWSERS", strconv.Itoa(cfg.browsers))
	_ = os.Setenv("CF_HEADLESS", "true")
	if cfg.enableCache {
		_ = os.Setenv("CF_CACHE_ENABLED", "true")
	} else {
		_ = os.Setenv("CF_CACHE_ENABLED", "false")
	}
	if cfg.authToken != "" {
		_ = os.Setenv("CF_AUTH_TOKEN", cfg.authToken)
	}
	_ = os.Setenv("CF_LOG_LEVEL", cfg.logLevel)
	_ = os.Setenv("CF_DASHBOARD_HISTORY_FILE", cfg.dashboardHistoryFile)
	if cfg.mcpEnabled {
		_ = os.Setenv("CF_MCP_ENABLED", "true")
	} else {
		_ = os.Setenv("CF_MCP_ENABLED", "false")
	}
}

func cliLogLevel(raw string) slog.Level {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "debug":
		return slog.LevelDebug
	case "warn", "warning":
		return slog.LevelWarn
	case "error":
		return slog.LevelError
	default:
		return slog.LevelInfo
	}
}

func healthcheck() int {
	port := os.Getenv("PORT")
	if port == "" {
		port = strconv.Itoa(goandbypasscloudflare.DefaultPort)
	}
	url := "http://127.0.0.1:" + port + "/health"
	ctx, cancel := context.WithTimeout(context.Background(), 4*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return 1
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return 1
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return 1
	}
	return 0
}

func run(args []string) int {
	if len(args) > 0 && args[0] == "healthcheck" {
		return healthcheck()
	}
	if len(args) > 0 && args[0] == "dashboard" {
		return runDashboard(args[1:])
	}
	cfg, err := parseFlags(args, os.Stderr)
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 2
	}
	applyEnv(cfg)
	appCfg := goandbypasscloudflare.DefaultConfig()
	logger := goandbypasscloudflare.NewLogger(os.Stderr, cliLogLevel(cfg.logLevel))
	appCfg.Logger = logger
	addr := net.JoinHostPort(cfg.host, strconv.Itoa(cfg.port))
	logger.Info("starting GoAndBypassCloudflare", "addr", addr, "browsers", cfg.browsers, "workers", cfg.workers, "log_level", cfg.logLevel)

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	if err := goandbypasscloudflare.Start(ctx, appCfg, addr); err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	return 0
}

func main() {
	os.Exit(run(os.Args[1:]))
}
