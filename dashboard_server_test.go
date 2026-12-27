package goandbypasscloudflare

import (
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestServerRecordsSafeDashboardHistory(t *testing.T) {
	cfg := DefaultConfig()
	cfg.CacheEnabled = false
	cfg.DashboardHistoryFile = filepath.Join(t.TempDir(), "dashboard.jsonl")
	f := &fakeBypass{
		htmlResp: &BrowserData{
			HTML:      "<html><body>ok</body></html>",
			URL:       "https://secret.example/private/path?token=path-token",
			UserAgent: "TestUA",
		},
		pool:  PoolStats{Total: 1, Available: 1},
		cache: CacheStats{CachedEntries: 2, TotalHostnames: 1},
	}
	m := &fakeMirror{resp: &MirrorResponse{
		StatusCode: 200,
		Headers:    http.Header{"Content-Type": {"text/html"}},
		Body:       MirrorBody("<html>mirrored</html>"),
	}}
	server := NewServer(cfg, f, m)
	app := server.Handler()

	sensitiveHeaders := map[string]string{
		"X-Secret": "header-secret",
		"Cookie":   "session=cookie-secret",
	}
	// Meta and health endpoints must not pollute request analytics.
	for _, target := range []string{"/health", "/cache/stats", "/browsers", "/openapi.json", "/docs", "/redoc"} {
		resp := doReq(app, http.MethodGet, target, nil, nil)
		resp.Body.Close()
	}
	resp := doReq(app, http.MethodPost, "/cache/clear", nil, nil)
	resp.Body.Close()
	resp = doReq(app, http.MethodOptions, "/html", nil, map[string]string{
		"Origin": "https://caller.test", "Access-Control-Request-Method": "GET",
	})
	resp.Body.Close()

	// FlareSolverr /v1 fallback request.
	flareBody := []byte(`{"cmd":"request.get","url":"https://Example.COM/private/path?token=query-token","maxTimeout":5000}`)
	resp = doReq(app, http.MethodPost, "/v1", flareBody, sensitiveHeaders)
	resp.Body.Close()

	// Direct HTML request.
	resp = doReq(app, http.MethodGet, "/html?url=https://Example.COM:8443/private/path?token=query-token", nil, sensitiveHeaders)
	resp.Body.Close()

	// Mirrored catch-all request with x-hostname.
	resp = doReq(app, http.MethodGet, "/some/mirrored/path?token=query-token", nil, map[string]string{
		"X-Hostname": "https://Example.COM/ignored",
		"X-Secret":   "header-secret",
		"Cookie":     "session=cookie-secret",
	})
	resp.Body.Close()

	// Mirrored route endpoint with x-hostname.
	resp = doReq(app, http.MethodGet, "/html?url=https://ignored-target.example/private", nil, map[string]string{
		"X-Hostname": "Example.COM",
	})
	resp.Body.Close()

	// Hard block failure through /cookies.
	f.err = ErrCloudflareBlocked
	resp = doReq(app, http.MethodGet, "/cookies?url=https://Example.COM/private", nil, sensitiveHeaders)
	resp.Body.Close()
	f.err = nil

	// Close the server recorder so pending events are flushed and compacted.
	server.cleanup()

	raw, err := os.ReadFile(cfg.DashboardHistoryFile)
	if err != nil {
		t.Fatalf("dashboard history file: %v", err)
	}
	text := string(raw)
	for _, secret := range []string{"path-token", "query-token", "header-secret", "cookie-secret", "/private", "ignored-target"} {
		if strings.Contains(text, secret) {
			t.Fatalf("history leaked %q: %s", secret, text)
		}
	}
	tailer := NewDashboardTailer(cfg.DashboardHistoryFile)
	if _, err := tailer.Poll(); err != nil {
		t.Fatal(err)
	}
	events := tailer.Events()
	if len(events) != 5 {
		t.Fatalf("recorded events = %d: %+v", len(events), events)
	}
	bySource := map[string]DashboardEvent{}
	var blocked *DashboardEvent
	for i := range events {
		event := events[i]
		bySource[event.Source] = event
		if event.Source == "cookies" {
			blocked = &events[i]
		}
		if event.TimestampUnixMS <= 0 || event.DurationMS < 0 || event.Method == "" || event.Bytes < 0 {
			t.Fatalf("incomplete event: %+v", event)
		}
		if event.Category == "" || event.Success != (event.Category == DashboardCategorySuccess) {
			t.Fatalf("inconsistent outcome: %+v", event)
		}
	}
	if _, exists := bySource["flaresolverr"]; !exists || bySource["flaresolverr"].Command != "request.get" ||
		bySource["flaresolverr"].Domain != "example.com" || bySource["flaresolverr"].Status != 200 ||
		!bySource["flaresolverr"].Success {
		t.Fatalf("flare event = %+v", bySource["flaresolverr"])
	}
	if event := bySource["html"]; event.Domain != "example.com" || event.Status != 200 || !event.Success || event.Command != "" {
		t.Fatalf("html event = %+v", event)
	}
	if event := bySource["mirror"]; event.Domain != "example.com" || event.Status != 200 {
		t.Fatalf("mirror events missing: %+v", events)
	}
	if blocked == nil || blocked.Domain != "example.com" || blocked.Status != 500 || blocked.Success ||
		blocked.Category != DashboardCategoryBlocked || blocked.Severity != DashboardSeverityError {
		t.Fatalf("blocked event = %+v", blocked)
	}
}

func TestDashboardRecorderHistoryIsJSONLines(t *testing.T) {
	path := filepath.Join(t.TempDir(), "dashboard.jsonl")
	cfg := DefaultConfig()
	cfg.CacheEnabled = false
	cfg.DashboardHistoryFile = path
	server := NewServer(cfg, &fakeBypass{}, &fakeMirror{})
	server.Handler()
	server.cleanup()
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	lines := strings.Split(strings.TrimSpace(string(raw)), "\n")
	if len(lines) == 1 && lines[0] == "" {
		lines = nil
	}
	for _, line := range lines {
		var event DashboardEvent
		if err := json.Unmarshal([]byte(line), &event); err != nil {
			t.Fatalf("invalid JSONL line %q: %v", line, err)
		}
	}
}
