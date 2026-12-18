package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"os"
	"os/signal"
	"strconv"
	"syscall"
	"time"

	goandbypasscloudflare "github.com/athuld/GoAndBypassCloudflare"
)

type cliConfig struct {
	host        string
	port        int
	workers     int
	logLevel    string
	browsers    int
	headless    bool
	enableCache bool
	authToken   string
}

func envIntOr(key string, def int) int {
	n, err := strconv.Atoi(os.Getenv(key))
	if err != nil {
		return def
	}
	return n
}

func parseFlags(args []string, stderr io.Writer) (cliConfig, error) {
	defPort := envIntOr("PORT", 8000)
	defBrowsers := envIntOr("CF_BROWSERS", 3)
	cfg := cliConfig{}
	fs := flag.NewFlagSet("goandbypasscloudflare", flag.ContinueOnError)
	fs.SetOutput(stderr)
	fs.StringVar(&cfg.host, "host", "0.0.0.0", "Host to bind to")
	fs.IntVar(&cfg.port, "port", defPort, "Port to bind to (env PORT)")
	fs.IntVar(&cfg.workers, "workers", 1, "Number of worker processes")
	fs.StringVar(&cfg.logLevel, "log-level", "info", "Log level")
	fs.IntVar(&cfg.browsers, "browsers", defBrowsers, "Number of reused browsers per worker (default 3)")
	fs.BoolVar(&cfg.headless, "headless", false, "Run browsers headless (Cloudflare may detect it)")
	fs.BoolVar(&cfg.enableCache, "enable-cache", false, "Cache clearance cookies and reuse mirror sessions (env CF_CACHE_ENABLED)")
	fs.StringVar(&cfg.authToken, "auth-token", "", "Require this value in the x-auth-token header on every request (env CF_AUTH_TOKEN)")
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
	if cfg.headless {
		_ = os.Setenv("CF_HEADLESS", "true")
	}
	if cfg.enableCache {
		_ = os.Setenv("CF_CACHE_ENABLED", "true")
	}
	if cfg.authToken != "" {
		_ = os.Setenv("CF_AUTH_TOKEN", cfg.authToken)
	}
}

func healthcheck() int {
	port := os.Getenv("PORT")
	if port == "" {
		port = "8000"
	}
	url := "http://127.0.0.1:" + port + "/browsers"
	ctx, cancel := context.WithTimeout(context.Background(), 4*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return 1
	}
	if token := os.Getenv("CF_AUTH_TOKEN"); token != "" {
		req.Header.Set("x-auth-token", token)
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
	cfg, err := parseFlags(args, os.Stderr)
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 2
	}
	applyEnv(cfg)
	appCfg := goandbypasscloudflare.DefaultConfig()
	addr := net.JoinHostPort(cfg.host, strconv.Itoa(cfg.port))
	log.Printf("Starting GoAndBypassCloudflare on %s with %d browsers (workers=%d, log-level=%s)", addr, cfg.browsers, cfg.workers, cfg.logLevel)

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
