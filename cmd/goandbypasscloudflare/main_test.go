package main

import (
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
)

func TestParseFlagsDefaultsAndEnv(t *testing.T) {
	t.Setenv("PORT", "9123")
	t.Setenv("CF_BROWSERS", "5")
	t.Setenv("CF_LOG_LEVEL", "")
	t.Setenv("CF_CACHE_ENABLED", "")
	cfg, err := parseFlags(nil, io.Discard)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.host != "0.0.0.0" || cfg.port != 9123 || cfg.workers != 1 || cfg.logLevel != "info" || cfg.browsers != 5 {
		t.Fatalf("unexpected defaults: %+v", cfg)
	}
	if !cfg.headless || !cfg.enableCache || cfg.authToken != "" || !cfg.mcpEnabled {
		t.Fatalf("unexpected default toggles: %+v", cfg)
	}
}

func TestParseFlagsMCPCanBeDisabled(t *testing.T) {
	t.Setenv("CF_MCP_ENABLED", "false")
	cfg, err := parseFlags(nil, io.Discard)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.mcpEnabled {
		t.Fatal("CF_MCP_ENABLED=false should disable MCP")
	}
	applyEnv(cfg)
	if os.Getenv("CF_MCP_ENABLED") != "false" {
		t.Fatalf("env MCP disable not applied: %q", os.Getenv("CF_MCP_ENABLED"))
	}

	t.Setenv("CF_MCP_ENABLED", "true")
	cfg, err = parseFlags([]string{"--mcp=false"}, io.Discard)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.mcpEnabled {
		t.Fatal("--mcp=false should disable MCP")
	}
	applyEnv(cfg)
	if os.Getenv("CF_MCP_ENABLED") != "false" {
		t.Fatalf("flag MCP disable not applied: %q", os.Getenv("CF_MCP_ENABLED"))
	}

	t.Setenv("CF_MCP_ENABLED", "")
	cfg, err = parseFlags(nil, io.Discard)
	if err != nil || !cfg.mcpEnabled {
		t.Fatalf("default MCP = %+v err=%v", cfg, err)
	}
	applyEnv(cfg)
	if os.Getenv("CF_MCP_ENABLED") != "true" {
		t.Fatalf("env MCP enable not applied: %q", os.Getenv("CF_MCP_ENABLED"))
	}
}

func TestParseFlagsHeadlessCannotEnableGUI(t *testing.T) {
	t.Setenv("CF_HEADLESS", "")
	cfg, err := parseFlags([]string{"--headless=false"}, io.Discard)
	if err != nil {
		t.Fatal(err)
	}
	applyEnv(cfg)
	if os.Getenv("CF_HEADLESS") != "true" {
		t.Fatalf("CF_HEADLESS should stay enabled, got %q", os.Getenv("CF_HEADLESS"))
	}
}

func TestParseFlagsDefaultsToFlareSolverrPort(t *testing.T) {
	t.Setenv("PORT", "")
	cfg, err := parseFlags(nil, io.Discard)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.port != 8191 {
		t.Fatalf("default port = %d, want 8191", cfg.port)
	}
}

func TestParseFlagsCacheCanBeDisabled(t *testing.T) {
	t.Setenv("CF_CACHE_ENABLED", "false")
	cfg, err := parseFlags(nil, io.Discard)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.enableCache {
		t.Fatal("CF_CACHE_ENABLED=false should disable cache")
	}
	applyEnv(cfg)
	if os.Getenv("CF_CACHE_ENABLED") != "false" {
		t.Fatalf("cache disable env not applied: %q", os.Getenv("CF_CACHE_ENABLED"))
	}

	t.Setenv("CF_CACHE_ENABLED", "true")
	cfg, err = parseFlags([]string{"--enable-cache=false"}, io.Discard)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.enableCache {
		t.Fatal("--enable-cache=false should disable cache")
	}
	applyEnv(cfg)
	if os.Getenv("CF_CACHE_ENABLED") != "false" {
		t.Fatalf("flag cache disable not applied: %q", os.Getenv("CF_CACHE_ENABLED"))
	}
}

func TestParseFlagsLogLevelEnvDefault(t *testing.T) {
	t.Setenv("CF_LOG_LEVEL", "warn")
	cfg, err := parseFlags(nil, io.Discard)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.logLevel != "warn" {
		t.Fatalf("expected log level from env, got %q", cfg.logLevel)
	}
}

func TestParseFlagsOverridesAndRejectsZeroBrowsers(t *testing.T) {
	t.Setenv("PORT", "9999")
	cfg, err := parseFlags([]string{
		"--host", "127.0.0.1", "--port", "8080", "--workers", "2", "--log-level", "debug",
		"--browsers", "4", "--headless", "--enable-cache", "--auth-token", "tok",
	}, io.Discard)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.host != "127.0.0.1" || cfg.port != 8080 || cfg.workers != 2 || cfg.logLevel != "debug" ||
		cfg.browsers != 4 || !cfg.headless || !cfg.enableCache || cfg.authToken != "tok" {
		t.Fatalf("flags not applied: %+v", cfg)
	}
	applyEnv(cfg)
	if os.Getenv("CF_BROWSERS") != "4" || os.Getenv("CF_HEADLESS") != "true" ||
		os.Getenv("CF_CACHE_ENABLED") != "true" || os.Getenv("CF_AUTH_TOKEN") != "tok" ||
		os.Getenv("CF_LOG_LEVEL") != "debug" {
		t.Fatalf("env not applied: %q %q %q %q %q", os.Getenv("CF_BROWSERS"), os.Getenv("CF_HEADLESS"), os.Getenv("CF_CACHE_ENABLED"), os.Getenv("CF_AUTH_TOKEN"), os.Getenv("CF_LOG_LEVEL"))
	}

	for _, args := range [][]string{{"--browsers", "0"}, {"--port", "70000"}, {"--workers", "0"}, {"extra"}} {
		if _, err := parseFlags(args, io.Discard); err == nil {
			t.Errorf("parseFlags(%v) should fail", args)
		}
	}
}

func TestCLILogLevelEnvHelpersAndHealthcheck(t *testing.T) {
	for raw, want := range map[string]slog.Level{
		"debug": slog.LevelDebug, "DEBUG": slog.LevelDebug, "warn": slog.LevelWarn,
		"warning": slog.LevelWarn, "error": slog.LevelError, "info": slog.LevelInfo, "": slog.LevelInfo,
	} {
		if got := cliLogLevel(raw); got != want {
			t.Errorf("cliLogLevel(%q) = %v, want %v", raw, got, want)
		}
	}
	t.Setenv("GABCF_INT", "")
	if got := envIntOr("GABCF_INT", 5); got != 5 {
		t.Fatalf("envIntOr default = %d", got)
	}
	t.Setenv("GABCF_INT", "bad")
	if got := envIntOr("GABCF_INT", 5); got != 5 {
		t.Fatalf("envIntOr invalid = %d", got)
	}
	t.Setenv("GABCF_INT", "8")
	if got := envIntOr("GABCF_INT", 5); got != 8 {
		t.Fatalf("envIntOr set = %d", got)
	}
	for raw, want := range map[string]bool{"": true, "true": true, "1": true, "yes": true, "on": true, "false": false, "0": false} {
		t.Setenv("GABCF_BOOL", raw)
		if got := envBoolOr("GABCF_BOOL", true); got != want {
			t.Errorf("envBoolOr(%q) = %v, want %v", raw, got, want)
		}
	}

	status := http.StatusOK
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/health" {
			http.NotFound(w, r)
			return
		}
		w.WriteHeader(status)
	}))
	port := srv.URL[strings.LastIndex(srv.URL, ":")+1:]
	t.Setenv("PORT", port)
	if code := healthcheck(); code != 0 {
		t.Fatalf("healthcheck ok = %d", code)
	}
	if code := run([]string{"healthcheck"}); code != 0 {
		t.Fatalf("run healthcheck ok = %d", code)
	}
	status = http.StatusInternalServerError
	if code := healthcheck(); code != 1 {
		t.Fatalf("healthcheck 500 = %d", code)
	}
	srv.Close()
	if code := healthcheck(); code != 1 {
		t.Fatalf("healthcheck closed = %d", code)
	}
	if code := run([]string{"--browsers", "0"}); code != 2 {
		t.Fatalf("run invalid flags = %d", code)
	}
}

func TestDashboardHistoryCLIFlagsAndSubcommand(t *testing.T) {
	t.Setenv("CF_DASHBOARD_HISTORY_FILE", "")
	cfg, err := parseFlags(nil, io.Discard)
	if err != nil || cfg.dashboardHistoryFile != "dashboard-history.jsonl" {
		t.Fatalf("default dashboard history = %q err=%v", cfg.dashboardHistoryFile, err)
	}
	t.Setenv("CF_DASHBOARD_HISTORY_FILE", "/tmp/custom.jsonl")
	cfg, err = parseFlags(nil, io.Discard)
	if err != nil || cfg.dashboardHistoryFile != "/tmp/custom.jsonl" {
		t.Fatalf("env dashboard history = %q err=%v", cfg.dashboardHistoryFile, err)
	}
	cfg, err = parseFlags([]string{"--dashboard-history-file", "/tmp/flag.jsonl"}, io.Discard)
	if err != nil || cfg.dashboardHistoryFile != "/tmp/flag.jsonl" {
		t.Fatalf("flag dashboard history = %q err=%v", cfg.dashboardHistoryFile, err)
	}
	applyEnv(cfg)
	if got := os.Getenv("CF_DASHBOARD_HISTORY_FILE"); got != "/tmp/flag.jsonl" {
		t.Fatalf("CF_DASHBOARD_HISTORY_FILE = %q", got)
	}
	oldStderr := os.Stderr
	readPipe, writePipe, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	os.Stderr = writePipe
	helpCode := run([]string{"dashboard", "--help"})
	invalidCode := run([]string{"dashboard", "--range", "3h"})
	_ = writePipe.Close()
	os.Stderr = oldStderr
	_, _ = io.ReadAll(readPipe)
	_ = readPipe.Close()
	if helpCode != 0 || invalidCode != 2 {
		t.Fatalf("dashboard subcommand codes help=%d invalid=%d", helpCode, invalidCode)
	}
}
