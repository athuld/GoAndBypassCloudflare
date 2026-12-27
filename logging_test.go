package goandbypasscloudflare

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"
)

type lockedBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *lockedBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *lockedBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

func parseJSONLogs(t *testing.T, raw string) []map[string]any {
	t.Helper()
	var entries []map[string]any
	for _, line := range strings.Split(strings.TrimSpace(raw), "\n") {
		if strings.TrimSpace(line) == "" {
			continue
		}
		var entry map[string]any
		if err := json.Unmarshal([]byte(line), &entry); err != nil {
			t.Fatalf("invalid log line %q: %v", line, err)
		}
		entries = append(entries, entry)
	}
	return entries
}

func findLog(entries []map[string]any, msg string, traceID string) map[string]any {
	for _, e := range entries {
		if e["msg"] == msg && (traceID == "" || e["trace_id"] == traceID) {
			return e
		}
	}
	return nil
}

func TestRequestTraceLoggingAndRedaction(t *testing.T) {
	var buf bytes.Buffer
	logger := slog.New(slog.NewJSONHandler(&buf, &slog.HandlerOptions{Level: slog.LevelDebug}))
	cfg := DefaultConfig()
	cfg.Logger = logger
	f := &fakeBypass{
		cookiesResp: &BrowserData{
			Cookies:   map[string]string{"cf_clearance": "cookie-secret-value"},
			UserAgent: "Mozilla/5.0 Chrome",
		},
	}
	m := &fakeMirror{resp: &MirrorResponse{
		StatusCode: http.StatusCreated,
		Headers:    http.Header{"Content-Type": {"application/json"}},
		Body:       MirrorBody(`{"ok":true}`),
	}}
	app := NewServer(cfg, f, m).Handler()

	resp := doReq(app, http.MethodGet,
		"/cookies?url=https%3A%2F%2Fexample.com%2Fdata&proxy=http%3A%2F%2Fuser%3Asupersecret%40proxy.example%3A8080&bypassCookieCache=true",
		nil, map[string]string{"X-Request-ID": "trace-abc-123"})
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("cookies status = %d", resp.StatusCode)
	}
	if got := resp.Header.Get("X-Request-ID"); got != "trace-abc-123" {
		t.Fatalf("X-Request-ID = %q", got)
	}
	resp.Body.Close()

	logs := buf.String()
	if strings.Contains(logs, "supersecret") || strings.Contains(logs, "cookie-secret-value") {
		t.Fatalf("sensitive values leaked into logs: %s", logs)
	}
	entries := parseJSONLogs(t, logs)
	for _, msg := range []string{"request started", "cookies request received", "cookies generated", "request completed"} {
		e := findLog(entries, msg, "trace-abc-123")
		if e == nil {
			t.Fatalf("missing %q log with trace_id; logs:\n%s", msg, logs)
		}
	}
	completed := findLog(entries, "request completed", "trace-abc-123")
	if completed["method"] != "GET" || completed["path"] != "/cookies" || completed["status"] != float64(200) {
		t.Fatalf("unexpected completion log: %v", completed)
	}
	if _, ok := completed["duration_ms"]; !ok {
		t.Fatalf("missing duration_ms: %v", completed)
	}
	query, _ := completed["query"].(string)
	if !strings.Contains(query, "proxy=") || !strings.Contains(query, "%2A%2A%2A") {
		t.Fatalf("proxy password not redacted in query log: %q", query)
	}
	generated := findLog(entries, "cookies generated", "trace-abc-123")
	if got, _ := generated["cookies_count"].(float64); got != 1 {
		t.Fatalf("cookies_count = %v", generated["cookies_count"])
	}

	buf.Reset()
	resp = doReq(app, http.MethodPost, "/api/items?api_key=topsecret&token=hidden&keep=1",
		[]byte(`{"name":"x"}`), map[string]string{
			"X-Request-ID": "mirror-trace-1",
			"x-hostname":   "example.com",
			"x-proxy":      "http://user:pwsecret@proxy.example:8080",
		})
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("mirror status = %d", resp.StatusCode)
	}
	resp.Body.Close()
	logs = buf.String()
	if strings.Contains(logs, "topsecret") || strings.Contains(logs, "hidden") || strings.Contains(logs, "pwsecret") {
		t.Fatalf("sensitive values leaked into mirror logs: %s", logs)
	}
	entries = parseJSONLogs(t, logs)
	for _, msg := range []string{"request started", "mirror request received", "mirror request completed", "request completed"} {
		if findLog(entries, msg, "mirror-trace-1") == nil {
			t.Fatalf("missing %q mirror log; logs:\n%s", msg, logs)
		}
	}
	mirrorCompleted := findLog(entries, "mirror request completed", "mirror-trace-1")
	if mirrorCompleted["hostname"] != "example.com" || mirrorCompleted["status_code"] != float64(201) {
		t.Fatalf("unexpected mirror completion log: %v", mirrorCompleted)
	}
	access := findLog(entries, "request completed", "mirror-trace-1")
	if access["target_host"] != "example.com" || access["status"] != float64(201) {
		t.Fatalf("unexpected access log: %v", access)
	}
	if q, _ := access["query"].(string); !strings.Contains(q, "api_key=%2A%2A%2A") || !strings.Contains(q, "token=%2A%2A%2A") || !strings.Contains(q, "keep=1") {
		t.Fatalf("query secrets not redacted: %q", q)
	}
}

func TestRequestTraceErrorAuthAndGeneratedIDs(t *testing.T) {
	var buf bytes.Buffer
	logger := slog.New(slog.NewJSONHandler(&buf, &slog.HandlerOptions{Level: slog.LevelDebug}))
	cfg := DefaultConfig()
	cfg.Logger = logger
	cfg.AuthToken = "auth-super-secret"
	app := NewServer(cfg, &fakeBypass{cookiesResp: nil}, &fakeMirror{}).Handler()

	resp := doReq(app, http.MethodGet, "/cookies?url=https://example.com", nil, nil)
	if resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("unauthorized status = %d", resp.StatusCode)
	}
	traceID := resp.Header.Get("X-Request-ID")
	if len(traceID) != 32 {
		t.Fatalf("expected generated 32-char trace id, got %q", traceID)
	}
	resp.Body.Close()
	logs := buf.String()
	if strings.Contains(logs, "auth-super-secret") {
		t.Fatalf("auth token leaked into logs: %s", logs)
	}
	entries := parseJSONLogs(t, logs)
	completed := findLog(entries, "request completed", traceID)
	if completed == nil || completed["status"] != float64(401) || completed["level"] != "WARN" {
		t.Fatalf("unexpected auth completion log: %v", completed)
	}

	buf.Reset()
	resp = doReq(app, http.MethodGet, "/cookies?url=https://example.com", nil, map[string]string{
		"X-Request-ID": "bad id!",
		"x-auth-token": "auth-super-secret",
	})
	if resp.StatusCode != http.StatusInternalServerError {
		t.Fatalf("failure status = %d", resp.StatusCode)
	}
	newID := resp.Header.Get("X-Request-ID")
	if newID == "bad id!" || len(newID) != 32 {
		t.Fatalf("invalid incoming trace id was not replaced: %q", newID)
	}
	resp.Body.Close()
	entries = parseJSONLogs(t, buf.String())
	completed = findLog(entries, "request completed", newID)
	if completed == nil || completed["status"] != float64(500) || completed["level"] != "ERROR" {
		t.Fatalf("unexpected error completion log: %v", completed)
	}
	unsuccessful := findLog(entries, "cookies request unsuccessful", newID)
	if unsuccessful == nil {
		t.Fatalf("missing handler failure log: %s", buf.String())
	}
}

func TestTraceHelpersRedactSecrets(t *testing.T) {
	url := sanitizeURLForLog("https://user:pass@example.com/path?proxy=http://u:pw@proxy:8080&token=abc&keep=1")
	if strings.Contains(url, "pass") || strings.Contains(url, "pw") || strings.Contains(url, "abc") {
		t.Fatalf("URL secret leaked: %q", url)
	}
	if !strings.Contains(url, "example.com/path") || !strings.Contains(url, "keep=1") || !strings.Contains(url, "%2A%2A%2A") {
		t.Fatalf("unexpected sanitized URL: %q", url)
	}
	errText := safeErrorForLog(errors.New("proxyconnect http://user:pw@proxy.example:8080 failed"))
	if strings.Contains(errText, "pw") || !strings.Contains(errText, "http://user:***@proxy.example:8080") {
		t.Fatalf("error secret leaked: %q", errText)
	}
	ctx := WithTraceID(t.Context(), "abc-123")
	if TraceIDFromContext(ctx) != "abc-123" {
		t.Fatalf("trace id not stored")
	}
	if WithTraceID(ctx, "bad id") != ctx {
		t.Fatalf("invalid trace id should be ignored")
	}
}

func TestLiveRequestTracePropagation(t *testing.T) {
	cfg := liveBrowserConfig(t)
	var buf lockedBuffer
	cfg.Logger = slog.New(slog.NewJSONHandler(&buf, &slog.HandlerOptions{Level: slog.LevelDebug}))
	cfg.JobTimeout = 20 * time.Second
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.SetCookie(w, &http.Cookie{Name: "session", Value: "ok", Path: "/"})
		w.Header().Set("Content-Type", "text/html")
		w.Write([]byte("<html><head><title>OK</title></head><body>hello</body></html>"))
	}))
	defer srv.Close()

	ctx, cancel := context.WithTimeout(WithTraceID(context.Background(), "live-trace-1"), 60*time.Second)
	defer cancel()
	b, err := NewCFBypasser(cfg)
	if err != nil {
		t.Fatal(err)
	}
	if err := b.Start(ctx); err != nil {
		t.Skipf("browser launch unavailable in this environment: %v", err)
	}
	defer b.Cleanup()

	if data, err := b.GetOrGenerateCookies(ctx, srv.URL+"/", "", true); err != nil || data == nil {
		t.Fatalf("cookies failed: data=%+v err=%v", data, err)
	}
	entries := parseJSONLogs(t, buf.String())
	for _, msg := range []string{"browser acquired", "challenge solved", "browser job completed"} {
		g := findLog(entries, msg, "live-trace-1")
		if g == nil {
			t.Fatalf("missing %q log with trace_id; logs:\n%s", msg, buf.String())
		}
	}
}

func TestQuietStatusEndpointsDoNotLogAccessCompletion(t *testing.T) {
	var buf bytes.Buffer
	logger := slog.New(slog.NewJSONHandler(&buf, &slog.HandlerOptions{Level: slog.LevelDebug}))
	cfg := DefaultConfig()
	cfg.Logger = logger
	cfg.CacheEnabled = false
	f := &fakeBypass{
		pool:  PoolStats{Total: 2, Available: 2},
		cache: CacheStats{CachedEntries: 3, TotalHostnames: 1},
	}
	app := NewServer(cfg, f, &fakeMirror{}).Handler()

	for _, path := range []string{"/health", "/browsers", "/cache/stats"} {
		resp := doReq(app, http.MethodGet, path, nil, nil)
		resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("GET %s status = %d", path, resp.StatusCode)
		}
	}
	entries := parseJSONLogs(t, buf.String())
	for _, entry := range entries {
		if entry["msg"] == "request completed" {
			t.Fatalf("successful quiet endpoint logged request completed: %v", entry)
		}
	}

	// Real requests still log completion status.
	resp := doReq(app, http.MethodGet, "/cookies?url=https://example.com", nil, nil)
	resp.Body.Close()
	if findLog(parseJSONLogs(t, buf.String()), "request completed", "") == nil {
		t.Fatalf("normal request completion was not logged:\n%s", buf.String())
	}

	// Failures on quiet endpoints remain visible.
	buf.Reset()
	cfg.AuthToken = "secret"
	app = NewServer(cfg, f, &fakeMirror{}).Handler()
	resp = doReq(app, http.MethodGet, "/browsers", nil, nil)
	resp.Body.Close()
	completed := findLog(parseJSONLogs(t, buf.String()), "request completed", resp.Header.Get("X-Request-ID"))
	if completed == nil || completed["status"] != float64(http.StatusUnauthorized) {
		t.Fatalf("unauthorized quiet endpoint was not logged:\n%s", buf.String())
	}
}
