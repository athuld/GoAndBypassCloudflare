package goandbypasscloudflare

import (
	"bytes"
	"log/slog"
	"net/http"
	"strings"
	"testing"
)

func stripColoredTag(line, color, tag string) string {
	return strings.TrimPrefix(line, color+"["+tag+"]"+ansiReset+" ")
}

func TestNewLoggerMinimalHumanFormat(t *testing.T) {
	t.Setenv("CF_LOG_COLOR", "true")
	t.Setenv("NO_COLOR", "")
	t.Setenv("CF_LOG_TRACE_ID", "")
	var buf bytes.Buffer
	logger := NewLogger(&buf, slog.LevelDebug)
	logger.Error("request completed", "method", "GET", "path", "/fetch", "query", "url=x", "status", 500, "duration_ms", 12, "ip", "1.2.3.4", "error", "boom")
	logger.Info("cookies served from cache", "url", "https://example.com/", "cache_key", "k", "cookies_count", 3)
	logger.Debug("cookie cache hit", "cache_key", "k")
	logger.Info("flare request served from response cache", "url", "https://example.com/", "bytes", 557)
	logger.Info("request completed", "method", "GET", "path", "/fetch", "query", "url=x", "status", 200, "duration_ms", 4, "ip", "1.2.3.4")
	logger.Warn("request completed", "method", "GET", "path", "/cookies", "status", 404, "duration_ms", 1)
	logger.Info("starting GoAndBypassCloudflare", "addr", "0.0.0.0:8191", "browsers", 3, "workers", 3, "log_level", "info")
	logger.Debug("request started", "method", "GET", "path", "/fetch", "query", "url=x", "ip", "1.2.3.4", "target_host", "example.com")

	lines := strings.Split(strings.TrimSpace(buf.String()), "\n")
	if len(lines) != 8 {
		t.Fatalf("expected 8 log lines, got %d:\n%s", len(lines), buf.String())
	}
	want := []struct {
		tag   string
		color string
		body  string
	}{
		{logTagError, ansiRed, "GET /fetch?url=x -> 500 in 12ms: boom"},
		{logTagCache, ansiCyan, "cookies served from cache: https://example.com/ (3 cookies)"},
		{logTagCache, ansiCyan, "cookie cache hit"},
		{logTagCache, ansiCyan, "flare request served from response cache: https://example.com/ (557 bytes)"},
		{logTagRequest, ansiGreen, "GET /fetch?url=x -> 200 in 4ms"},
		{logTagWarn, ansiYellow, "GET /cookies -> 404 in 1ms"},
		{logTagInfo, ansiBlue, "starting GoAndBypassCloudflare on 0.0.0.0:8191 (3 browsers, 3 workers)"},
		{logTagRequest, ansiGreen, "GET /fetch?url=x (example.com)"},
	}
	for i, tc := range want {
		prefix := tc.color + "[" + tc.tag + "]" + ansiReset + " "
		if !strings.HasPrefix(lines[i], prefix) {
			t.Errorf("line %d = %q, want prefix %q", i, lines[i], prefix)
			continue
		}
		if got := stripColoredTag(lines[i], tc.color, tc.tag); got != tc.body {
			t.Errorf("line %d body = %q, want %q", i, got, tc.body)
		}
	}
	out := buf.String()
	for _, noisy := range []string{"time=", "level=", "msg=", "trace_id=", "cache_key=", "1.2.3.4", "log_level"} {
		if strings.Contains(out, noisy) {
			t.Errorf("default logs should omit %q:\n%s", noisy, out)
		}
	}
}

func TestNewLoggerColorCanBeDisabled(t *testing.T) {
	for _, tc := range []struct {
		name     string
		logColor string
		noColor  string
	}{
		{name: "config false", logColor: "false"},
		{name: "config zero", logColor: "0"},
		{name: "no color env", noColor: "1"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("CF_LOG_COLOR", tc.logColor)
			t.Setenv("NO_COLOR", tc.noColor)
			t.Setenv("CF_LOG_TRACE_ID", "")
			var buf bytes.Buffer
			logger := NewLogger(&buf, slog.LevelInfo)
			logger.Error("request failed")
			logger.Info("cookies served from cache", "url", "https://example.com/", "cookies_count", 1)
			logger.Info("request completed", "method", "GET", "path", "/health", "status", 200)
			out := buf.String()
			if strings.Contains(out, "\x1b[") {
				t.Fatalf("unexpected ANSI escape in plain logs: %q", out)
			}
			for _, tag := range []string{"[ERROR]", "[CACHE HIT]", "[REQUEST]"} {
				if !strings.Contains(out, tag+" ") {
					t.Fatalf("plain logs should include readable tag %q: %q", tag, out)
				}
			}
			for _, noisy := range []string{"time=", "level=", "msg=", "trace_id="} {
				if strings.Contains(out, noisy) {
					t.Fatalf("plain logs should omit %q: %q", noisy, out)
				}
			}
		})
	}
}

func TestNewLoggerTraceIDOptIn(t *testing.T) {
	t.Setenv("CF_LOG_COLOR", "false")
	ctx := WithTraceID(t.Context(), "trace-abc-123")

	t.Setenv("CF_LOG_TRACE_ID", "")
	var plain bytes.Buffer
	traced(NewLogger(&plain, slog.LevelInfo), ctx).Info("request completed", "method", "GET", "path", "/health", "status", 200)
	if strings.Contains(plain.String(), "trace-abc-123") || strings.Contains(plain.String(), "trace_id=") {
		t.Fatalf("trace_id should be hidden by default: %q", plain.String())
	}

	t.Setenv("CF_LOG_TRACE_ID", "true")
	var withID bytes.Buffer
	traced(NewLogger(&withID, slog.LevelInfo), ctx).Info("request completed", "method", "GET", "path", "/health", "status", 200)
	if !strings.Contains(withID.String(), "trace_id=trace-abc-123") {
		t.Fatalf("trace_id should be appended when opted in: %q", withID.String())
	}
}

func TestNewLoggerFlareCacheAndRequestDetails(t *testing.T) {
	t.Setenv("CF_LOG_COLOR", "false")
	t.Setenv("CF_LOG_TRACE_ID", "")
	var buf bytes.Buffer
	logger := NewLogger(&buf, slog.LevelInfo)
	logger.Info("flare request served from cache", "url", "https://example.com/a", "final_url", "https://example.com/b", "cookies_count", 2, "bytes", 1000)
	logger.Info("flare session request served from cache", "url", "https://example.com/", "cookies_count", 1, "bytes", 1200)

	cfg := DefaultConfig()
	cfg.Logger = logger
	fb := &fakeFlareBypass{fakeBypass: &fakeBypass{}}
	app := NewServer(cfg, fb, &fakeMirror{}).Handler()
	resp := doReq(app, http.MethodPost, "/v1", []byte(`{"cmd":"request.get","url":"https://example.com/page?token=secret&keep=1"}`), map[string]string{"content-type": "application/json"})
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("v1 status = %d", resp.StatusCode)
	}
	resp.Body.Close()

	lines := strings.Split(strings.TrimSpace(buf.String()), "\n")
	if len(lines) != 3 {
		t.Fatalf("expected 3 log lines, got %d:\n%s", len(lines), buf.String())
	}
	if want := "[CACHE HIT] flare request served from cache: https://example.com/a -> https://example.com/b (2 cookies, 1000 bytes)"; lines[0] != want {
		t.Errorf("line 0 = %q, want %q", lines[0], want)
	}
	if want := "[CACHE HIT] flare session request served from cache: https://example.com/ (1 cookies, 1200 bytes)"; lines[1] != want {
		t.Errorf("line 1 = %q, want %q", lines[1], want)
	}
	if !strings.HasPrefix(lines[2], "[REQUEST] POST /v1 (cmd=request.get, url=https://example.com/page?token=%2A%2A%2A&keep=1) -> 200 in ") {
		t.Errorf("unexpected request line: %q", lines[2])
	}
	if strings.Contains(buf.String(), "secret") || strings.Contains(buf.String(), "trace_id=") || strings.Contains(buf.String(), "time=") || strings.Contains(buf.String(), "level=") {
		t.Errorf("logs leaked technical/secret fields:\n%s", buf.String())
	}
}

func TestDefaultResolveLoggerColorOptOut(t *testing.T) {
	t.Setenv("CF_LOG_COLOR", "false")
	cfg := DefaultConfig()
	cfg.Logger = nil
	cfg.LogLevel = "info"
	logger := resolveLogger(cfg)
	if logger == nil {
		t.Fatal("resolveLogger returned nil")
	}
	if logColorEnabled() {
		t.Fatal("CF_LOG_COLOR=false should disable colors")
	}
}
