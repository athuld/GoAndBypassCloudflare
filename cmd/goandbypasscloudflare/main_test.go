package main

import (
	"io"
	"os"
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
	if !cfg.headless || !cfg.enableCache || cfg.authToken != "" {
		t.Fatalf("unexpected default toggles: %+v", cfg)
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
