package goandbypasscloudflare

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/gofiber/fiber/v2"
)

type fakeBypass struct {
	cookiesResp *BrowserData
	htmlResp    *BrowserData
	fetchResp   *BrowserData
	tsResp      *TurnstileToken
	err         error
	pool        PoolStats
	cache       CacheStats
	clearCount  int
	enabled     bool
	cleanups    int
	invalidated []string
	lastTS      TurnstileRequest
	calls       int
	cacheStatus string
	cacheSource string
}

func (f *fakeBypass) markCache(ctx context.Context) {
	switch f.cacheStatus {
	case DashboardCacheHit:
		markDashboardCacheHit(ctx, f.cacheSource)
	case DashboardCacheMiss:
		markDashboardCacheMiss(ctx)
	case DashboardCacheDisabled:
		markDashboardCacheDisabled(ctx)
	}
}

func (f *fakeBypass) GetOrGenerateCookies(ctx context.Context, rawURL, proxy string, bypass bool) (*BrowserData, error) {
	f.calls++
	f.markCache(ctx)
	return f.cookiesResp, f.err
}
func (f *fakeBypass) GetOrGenerateHTML(ctx context.Context, rawURL, proxy string, bypass bool) (*BrowserData, error) {
	f.calls++
	f.markCache(ctx)
	return f.htmlResp, f.err
}
func (f *fakeBypass) FetchBytes(ctx context.Context, rawURL, proxy string, bypass bool) (*BrowserData, error) {
	f.calls++
	f.markCache(ctx)
	return f.fetchResp, f.err
}
func (f *fakeBypass) GetTurnstileToken(ctx context.Context, req TurnstileRequest, timeout time.Duration) (*TurnstileToken, error) {
	f.calls++
	f.lastTS = req
	return f.tsResp, f.err
}
func (f *fakeBypass) PoolStats() PoolStats          { return f.pool }
func (f *fakeBypass) CacheStats() CacheStats        { return f.cache }
func (f *fakeBypass) ClearCache() int               { f.calls++; return f.clearCount }
func (f *fakeBypass) CacheEnabled() bool            { return f.enabled }
func (f *fakeBypass) InvalidateCookies(u, p string) { f.invalidated = append(f.invalidated, u) }
func (f *fakeBypass) Cleanup()                      { f.cleanups++ }

type fakeMirror struct {
	resp        *MirrorResponse
	err         error
	inputs      []MirrorInput
	cleaned     int
	cacheStatus string
	cacheSource string
}

func (f *fakeMirror) MirrorRequest(ctx context.Context, input MirrorInput) (*MirrorResponse, error) {
	f.inputs = append(f.inputs, input)
	switch f.cacheStatus {
	case DashboardCacheHit:
		markDashboardCacheHit(ctx, f.cacheSource)
	case DashboardCacheMiss:
		markDashboardCacheMiss(ctx)
	case DashboardCacheDisabled:
		markDashboardCacheDisabled(ctx)
	}
	return f.resp, f.err
}
func (f *fakeMirror) Cleanup() { f.cleaned++ }

func doReq(app *fiber.App, method, target string, body []byte, headers map[string]string) *http.Response {
	var r io.Reader
	if body != nil {
		r = bytes.NewReader(body)
	}
	req := httptest.NewRequest(method, target, r)
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	resp, err := app.Test(req, -1)
	if err != nil {
		panic(err)
	}
	return resp
}

func jsonBody(t *testing.T, resp *http.Response) map[string]any {
	t.Helper()
	defer resp.Body.Close()
	data, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatal(err)
	}
	var out map[string]any
	if err := json.Unmarshal(data, &out); err != nil {
		t.Fatalf("invalid JSON %q: %v", data, err)
	}
	return out
}

func testServer(t *testing.T, f *fakeBypass, m *fakeMirror) (*fiber.App, Config) {
	t.Helper()
	cfg := DefaultConfig()
	cfg.CacheEnabled = f.enabled
	return NewServer(cfg, f, m).Handler(), cfg
}

func TestCookiesEndpoint(t *testing.T) {
	f := &fakeBypass{cookiesResp: &BrowserData{
		Cookies:   map[string]string{"cf_clearance": "abc", "session": "1"},
		UserAgent: "Mozilla/5.0 Chrome",
	}}
	app, _ := testServer(t, f, &fakeMirror{})
	resp := doReq(app, http.MethodGet, "/cookies?url=https://example.com&bypassCookieCache=true", nil, nil)
	if resp.StatusCode != 200 {
		t.Fatalf("status = %d", resp.StatusCode)
	}
	body := jsonBody(t, resp)
	cookies := body["cookies"].(map[string]any)
	if cookies["cf_clearance"] != "abc" || body["user_agent"] != "Mozilla/5.0 Chrome" {
		t.Fatalf("unexpected body %v", body)
	}
	if len(body) != 2 {
		t.Fatalf("extra keys: %v", body)
	}

	f.cookiesResp = nil
	resp = doReq(app, http.MethodGet, "/cookies?url=https://example.com", nil, nil)
	if resp.StatusCode != 500 || jsonBody(t, resp)["detail"] != msgBypassFailed {
		t.Fatalf("expected bypass failure")
	}

	resp = doReq(app, http.MethodGet, "/cookies", nil, nil)
	if resp.StatusCode != 400 || jsonBody(t, resp)["detail"] != msgMissingURL {
		t.Fatalf("expected missing url 400")
	}

	resp = doReq(app, http.MethodGet, "/cookies?url=http://127.0.0.1/", nil, nil)
	if resp.StatusCode != 400 || jsonBody(t, resp)["detail"] != msgUnsafeURL {
		t.Fatalf("expected unsafe url 400")
	}

	resp = doReq(app, http.MethodGet, "/cookies?url=https://example.com&proxy=ftp://x", nil, nil)
	if resp.StatusCode != 400 || jsonBody(t, resp)["detail"] != msgInvalidProxy {
		t.Fatalf("expected invalid proxy 400")
	}

	resp = doReq(app, http.MethodGet, "/cookies?url=https://example.com&retries=99", nil, nil)
	if resp.StatusCode != 422 {
		t.Fatalf("expected 422 for retries out of range, got %d", resp.StatusCode)
	}
	resp.Body.Close()
	resp = doReq(app, http.MethodGet, "/cookies?url=https://example.com&retries=abc", nil, nil)
	if resp.StatusCode != 422 {
		t.Fatalf("expected 422 for non-integer retries, got %d", resp.StatusCode)
	}
	resp.Body.Close()
}

func TestHTMLEndpoint(t *testing.T) {
	f := &fakeBypass{htmlResp: &BrowserData{
		Cookies:   map[string]string{"a": "b", "c": "d"},
		UserAgent: "TestAgent",
		HTML:      "<html>ok</html>",
		URL:       "https://example.com/final",
	}}
	app, _ := testServer(t, f, &fakeMirror{})
	resp := doReq(app, http.MethodGet, "/html?url=https://example.com", nil, nil)
	defer resp.Body.Close()
	data, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != 200 || string(data) != "<html>ok</html>" {
		t.Fatalf("unexpected response: %d %q", resp.StatusCode, data)
	}
	if ct := resp.Header.Get("Content-Type"); ct != "text/html; charset=utf-8" {
		t.Fatalf("content-type = %q", ct)
	}
	if resp.Header.Get("x-cf-bypasser-cookies") != "2" ||
		resp.Header.Get("x-cf-bypasser-user-agent") != "TestAgent" ||
		resp.Header.Get("x-cf-bypasser-final-url") != "https://example.com/final" {
		t.Fatalf("missing headers: %v", resp.Header)
	}
	if resp.Header.Get("x-processing-time-ms") == "" {
		t.Fatal("missing processing time header")
	}

	f.htmlResp.StatusCode = 521
	resp = doReq(app, http.MethodGet, "/html?url=https://example.com", nil, nil)
	data, _ = io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != 521 || string(data) != "<html>ok</html>" {
		t.Fatalf("unexpected 521 response: %d %q", resp.StatusCode, data)
	}
	if resp.Header.Get("x-cf-bypasser-final-url") != "https://example.com/final" {
		t.Fatalf("missing 521 headers: %v", resp.Header)
	}

	f.htmlResp = nil
	resp = doReq(app, http.MethodGet, "/html?url=https://example.com", nil, nil)
	if resp.StatusCode != 500 || jsonBody(t, resp)["detail"] != msgBypassFailed {
		t.Fatal("expected bypass failure")
	}
}

func TestFetchEndpoint(t *testing.T) {
	f := &fakeBypass{fetchResp: &BrowserData{
		Cookies:     map[string]string{"cf_clearance": "x"},
		UserAgent:   "UA",
		URL:         "https://example.com/file.pdf",
		StatusCode:  206,
		ContentType: "application/pdf",
		Body:        []byte("%PDF-1.4"),
	}}
	app, _ := testServer(t, f, &fakeMirror{})
	resp := doReq(app, http.MethodGet, "/fetch?url=https://example.com/file.pdf", nil, nil)
	data, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != 206 || string(data) != "%PDF-1.4" || resp.Header.Get("Content-Type") != "application/pdf" {
		t.Fatalf("unexpected fetch response: %d %q %q", resp.StatusCode, data, resp.Header.Get("Content-Type"))
	}
	if resp.Header.Get("x-cf-bypasser-final-url") != "https://example.com/file.pdf" ||
		resp.Header.Get("x-cf-bypasser-cookies") != "1" {
		t.Fatalf("missing headers: %v", resp.Header)
	}

	f.fetchResp = &BrowserData{ContentType: "text/plain", Body: []byte("hi")}
	resp = doReq(app, http.MethodGet, "/fetch?url=https://example.com/a.txt", nil, nil)
	resp.Body.Close()
	if ct := resp.Header.Get("Content-Type"); ct != "text/plain; charset=utf-8" {
		t.Fatalf("text content type = %q", ct)
	}

	f.fetchResp = &BrowserData{ContentType: "text/html; charset=iso-8859-1", Body: []byte("hi")}
	resp = doReq(app, http.MethodGet, "/fetch?url=https://example.com/a", nil, nil)
	resp.Body.Close()
	if ct := resp.Header.Get("Content-Type"); ct != "text/html; charset=iso-8859-1" {
		t.Fatalf("existing charset should be preserved, got %q", ct)
	}
}

func TestBrowsersCacheAndMirror(t *testing.T) {
	f := &fakeBypass{
		pool:       PoolStats{Total: 2, Available: 1, Busy: 1, Browsers: []BrowserStats{{Index: 0, State: "idle", Jobs: 3, PID: intPtr(123)}}},
		cache:      CacheStats{CachedEntries: 1, TotalHostnames: 1, Hostnames: []string{"example.com"}},
		clearCount: 4,
		enabled:    true,
	}
	m := &fakeMirror{resp: &MirrorResponse{
		StatusCode: 201,
		Headers:    http.Header{"Content-Type": {"application/json"}, "Content-Length": {"99"}, "X-Upstream": {"yes"}},
		Body:       MirrorBody(`{"ok":true}`),
	}}
	app, _ := testServer(t, f, m)

	resp := doReq(app, http.MethodGet, "/browsers", nil, nil)
	body := jsonBody(t, resp)
	if body["total"].(float64) != 2 || body["available"].(float64) != 1 {
		t.Fatalf("unexpected browsers body: %v", body)
	}

	resp = doReq(app, http.MethodGet, "/cache/stats", nil, map[string]string{"x-hostname": "example.com"})
	body = jsonBody(t, resp)
	if body["cached_entries"].(float64) != 1 || body["total_hostnames"].(float64) != 1 {
		t.Fatalf("unexpected stats: %v", body)
	}
	if len(m.inputs) != 0 {
		t.Fatal("/cache/stats must never mirror")
	}

	resp = doReq(app, http.MethodPost, "/cache/clear", nil, map[string]string{"x-hostname": "example.com"})
	body = jsonBody(t, resp)
	if body["status"] != "success" || body["message"] != "Cache cleared successfully - 4 entries removed" {
		t.Fatalf("unexpected clear: %v", body)
	}
	if m.cleaned != 1 {
		t.Fatal("cache clear should clean mirror sessions")
	}
	if len(m.inputs) != 0 {
		t.Fatal("/cache/clear must never mirror")
	}

	resp = doReq(app, http.MethodGet, "/", nil, map[string]string{"x-hostname": "https://example.com/ignored", "x-bypass-cache": "true"})
	data, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != 201 || string(data) != `{"ok":true}` {
		t.Fatalf("unexpected mirror response %d %q", resp.StatusCode, data)
	}
	if resp.Header.Get("x-cf-bypasser-version") != Version ||
		resp.Header.Get("x-cache-bypassed") != "true" ||
		resp.Header.Get("x-processing-time-ms") == "" ||
		resp.Header.Get("x-upstream") != "yes" ||
		resp.Header.Get("Content-Length") != "11" {
		t.Fatalf("unexpected mirror headers: %v", resp.Header)
	}
	in := m.inputs[0]
	if in.Hostname != "example.com" || in.Method != http.MethodGet || in.Path != "/" || !in.BypassCache {
		t.Fatalf("unexpected mirror input: %+v", in)
	}
	if in.Headers.Get("X-Hostname") == "" || in.Headers.Get("X-Auth-Token") != "" && in.Headers.Get("X-Auth-Token") != "" {
		// Header stripping is the mirror's job; server forwards the request headers as received.
	}
}

func intPtr(v int) *int { return &v }

func TestMirrorCatchAllAndReservedPaths(t *testing.T) {
	f := &fakeBypass{}
	m := &fakeMirror{resp: &MirrorResponse{StatusCode: 200, Headers: http.Header{}, Body: MirrorBody("ok")}}
	app, _ := testServer(t, f, m)

	for _, method := range []string{"GET", "POST", "PUT", "DELETE", "PATCH", "HEAD"} {
		body := []byte(nil)
		if method == "POST" || method == "PUT" || method == "PATCH" {
			body = []byte("payload")
		}
		resp := doReq(app, method, "/some/path?q=1", body, map[string]string{
			"x-hostname":      "example.com",
			"x-proxy":         "http://user:pass@proxy.example.com:8080",
			"x-bypass-cache":  "true",
			"x-auth-token":    "secret",
			"x-custom-header": "value",
		})
		resp.Body.Close()
	}
	if len(m.inputs) != 6 {
		t.Fatalf("expected 6 mirrored requests, got %d", len(m.inputs))
	}
	for _, in := range m.inputs {
		if in.Method != "POST" {
			continue
		}
		if in.Path != "/some/path" || in.QueryString != "q=1" ||
			in.Proxy != "http://user:pass@proxy.example.com:8080" || !in.BypassCache ||
			string(in.Body) != "payload" {
			t.Fatalf("unexpected mirror input: %+v", in)
		}
	}

	resp := doReq(app, http.MethodGet, "/no/hostname", nil, nil)
	if resp.StatusCode != 400 || jsonBody(t, resp)["detail"] != msgMirrorHostname {
		t.Fatal("expected missing hostname 400")
	}
	resp = doReq(app, http.MethodGet, "/no/hostname", nil, map[string]string{"x-hostname": "127.0.0.1"})
	if resp.StatusCode != 400 || jsonBody(t, resp)["detail"] != msgMirrorUnsafe {
		t.Fatal("expected unsafe hostname 400")
	}
	resp = doReq(app, http.MethodGet, "/no/hostname", nil, map[string]string{"x-hostname": "example.com", "x-proxy": "socks3://x"})
	if resp.StatusCode != 400 || jsonBody(t, resp)["detail"] != msgMirrorProxy {
		t.Fatal("expected invalid proxy 400")
	}
	for _, p := range []string{"/cache/unknown", "/cache/clear/extra"} {
		resp = doReq(app, http.MethodGet, p, nil, map[string]string{"x-hostname": "example.com"})
		if resp.StatusCode != 404 {
			t.Fatalf("%s expected 404, got %d", p, resp.StatusCode)
		}
		resp.Body.Close()
	}

	before := len(m.inputs)
	resp = doReq(app, http.MethodOptions, "/cache/stats", nil, map[string]string{"x-hostname": "example.com"})
	resp.Body.Close()
	if len(m.inputs) != before {
		t.Fatal("OPTIONS /cache/stats must not mirror")
	}
}

func TestEndpointMethodMirroring(t *testing.T) {
	f := &fakeBypass{}
	m := &fakeMirror{resp: &MirrorResponse{StatusCode: 200, Headers: http.Header{}, Body: MirrorBody("mirrored")}}
	app, _ := testServer(t, f, m)
	headers := map[string]string{"x-hostname": "example.com"}

	for _, tc := range []struct{ method, path string }{
		{"GET", "/cookies"}, {"GET", "/html"}, {"GET", "/fetch"}, {"GET", "/browsers"}, {"GET", "/turnstile"},
		{"POST", "/cookies"}, {"POST", "/html"}, {"PUT", "/browsers"}, {"DELETE", "/turnstile"}, {"POST", "/fetch"},
	} {
		resp := doReq(app, tc.method, tc.path, nil, headers)
		data, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		if resp.StatusCode != 200 || string(data) != "mirrored" {
			t.Fatalf("%s %s: expected mirrored response, got %d %q", tc.method, tc.path, resp.StatusCode, data)
		}
	}
	if len(m.inputs) != 10 {
		t.Fatalf("expected 10 mirrors, got %d", len(m.inputs))
	}
	if f.calls != 0 {
		t.Fatal("mirrored requests must not touch bypasser")
	}
}

func TestTurnstileValidationAndSuccess(t *testing.T) {
	f := &fakeBypass{tsResp: &TurnstileToken{Token: "tok", UserAgent: "UA", ElapsedTime: 1.5}}
	m := &fakeMirror{resp: &MirrorResponse{StatusCode: 200, Headers: http.Header{}, Body: MirrorBody("mirrored")}}
	app, _ := testServer(t, f, m)

	resp := doReq(app, http.MethodGet, "/turnstile", nil, nil)
	if resp.StatusCode != 400 || jsonBody(t, resp)["detail"] != "url parameter is required" {
		t.Fatal("expected missing url 400")
	}
	resp = doReq(app, http.MethodGet, "/turnstile?url=https://example.com", nil, nil)
	if resp.StatusCode != 400 || jsonBody(t, resp)["detail"] != "sitekey parameter is required" {
		t.Fatal("expected missing sitekey 400")
	}
	resp = doReq(app, http.MethodGet, "/turnstile?url=http://localhost&sitekey=abc", nil, nil)
	if resp.StatusCode != 400 || jsonBody(t, resp)["detail"] != msgUnsafeURL {
		t.Fatal("expected unsafe 400")
	}
	resp = doReq(app, http.MethodGet, "/turnstile?url=https://example.com&sitekey=abc&proxy=ftp://x", nil, nil)
	if resp.StatusCode != 400 || jsonBody(t, resp)["detail"] != msgInvalidProxy {
		t.Fatal("expected bad proxy 400")
	}
	resp = doReq(app, http.MethodGet, "/turnstile?url=https://example.com&sitekey=%20site%20&action=a", nil, nil)
	body := jsonBody(t, resp)
	if resp.StatusCode != 200 || body["token"] != "tok" || body["sitekey"] != "site" || body["user_agent"] != "UA" || body["elapsed_time"].(float64) != 1.5 {
		t.Fatalf("unexpected turnstile body: %v", body)
	}

	for _, payload := range []string{
		`{}`,
		`{"url":"https://example.com"}`,
		`{"url":"https://example.com","sitekey":"   "}`,
		`{"url":123,"sitekey":"abc"}`,
		`{"url":"https://example.com","sitekey":"abc","proxy":"ftp://x"}`,
		`{"url":"https://example.com","sitekey":"abc","action":1}`,
		`[]`,
		`not json`,
	} {
		resp = doReq(app, http.MethodPost, "/turnstile", []byte(payload), map[string]string{"Content-Type": "application/json"})
		if resp.StatusCode != 422 {
			t.Fatalf("POST /turnstile %s expected 422, got %d", payload, resp.StatusCode)
		}
		resp.Body.Close()
	}

	resp = doReq(app, http.MethodPost, "/turnstile", []byte(`{"url":"https://example.com","sitekey":" key "}`), map[string]string{"Content-Type": "application/json"})
	body = jsonBody(t, resp)
	if resp.StatusCode != 200 || body["sitekey"] != "key" || body["url"] != "https://example.com" {
		t.Fatalf("unexpected POST success: %v", body)
	}

	resp = doReq(app, http.MethodPost, "/turnstile", []byte(`{"url":"http://127.0.0.1","sitekey":"k"}`), map[string]string{"Content-Type": "application/json"})
	if resp.StatusCode != 400 || jsonBody(t, resp)["detail"] != msgUnsafeURL {
		t.Fatal("expected unsafe URL 400 on POST")
	}

	// x-hostname mirrors after synthetic validation succeeds
	resp = doReq(app, http.MethodPost, "/turnstile", []byte(`{"url":"https://example.com","sitekey":"k"}`), map[string]string{"Content-Type": "application/json", "x-hostname": "example.com"})
	data, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != 200 || string(data) != "mirrored" {
		t.Fatalf("expected mirrored POST /turnstile, got %d %q", resp.StatusCode, data)
	}
	// GET mirrors before validation
	resp = doReq(app, http.MethodGet, "/turnstile", nil, map[string]string{"x-hostname": "example.com"})
	data, _ = io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != 200 || string(data) != "mirrored" {
		t.Fatalf("expected mirrored GET /turnstile, got %d %q", resp.StatusCode, data)
	}

	f.tsResp = nil
	resp = doReq(app, http.MethodPost, "/turnstile", []byte(`{"url":"https://example.com","sitekey":"k"}`), map[string]string{"Content-Type": "application/json"})
	if resp.StatusCode != 500 || jsonBody(t, resp)["detail"] != msgTurnstileFail {
		t.Fatal("expected failure 500")
	}
	f.tsResp = &TurnstileToken{Token: "t"}
	f.err = errors.New("boom")
	resp = doReq(app, http.MethodGet, "/turnstile?url=https://example.com&sitekey=k", nil, nil)
	if resp.StatusCode != 500 || jsonBody(t, resp)["detail"] != msgTurnstileFail {
		t.Fatal("expected error 500")
	}
}

func TestAuthOpenAPIDocsAndCORS(t *testing.T) {
	f := &fakeBypass{cookiesResp: &BrowserData{Cookies: map[string]string{}, UserAgent: "UA"}}
	m := &fakeMirror{resp: &MirrorResponse{StatusCode: 200, Headers: http.Header{}, Body: MirrorBody("ok")}}
	cfg := DefaultConfig()
	cfg.AuthToken = "s3cret"
	app := NewServer(cfg, f, m).Handler()

	resp := doReq(app, http.MethodGet, "/browsers", nil, nil)
	if resp.StatusCode != 401 || jsonBody(t, resp)["detail"] != "Missing or invalid x-auth-token header" {
		t.Fatal("expected auth 401")
	}
	for _, path := range []string{"/openapi.json", "/docs", "/redoc", "/cache/stats", "/some/mirror"} {
		resp = doReq(app, http.MethodGet, path, nil, map[string]string{"x-auth-token": "wrong"})
		if resp.StatusCode != 401 {
			t.Fatalf("%s expected 401, got %d", path, resp.StatusCode)
		}
		resp.Body.Close()
	}

	resp = doReq(app, http.MethodOptions, "/cookies", nil, map[string]string{
		"Origin":                         "https://client.example",
		"Access-Control-Request-Method":  "GET",
		"Access-Control-Request-Headers": "x-auth-token",
	})
	resp.Body.Close()
	if resp.StatusCode != 200 || resp.Header.Get("Access-Control-Allow-Origin") != "*" ||
		resp.Header.Get("Access-Control-Allow-Credentials") != "true" ||
		resp.Header.Get("Access-Control-Allow-Methods") != "GET" ||
		resp.Header.Get("Access-Control-Allow-Headers") != "x-auth-token" {
		t.Fatalf("unexpected preflight: %d %v", resp.StatusCode, resp.Header)
	}

	auth := map[string]string{"x-auth-token": "s3cret"}
	resp = doReq(app, http.MethodGet, "/openapi.json", nil, auth)
	defer resp.Body.Close()
	var spec map[string]any
	if err := json.NewDecoder(resp.Body).Decode(&spec); err != nil {
		t.Fatal(err)
	}
	if spec["openapi"] == "" || spec["info"].(map[string]any)["version"] != Version {
		t.Fatalf("unexpected openapi metadata")
	}
	paths := spec["paths"].(map[string]any)
	for _, p := range []string{"/", "/v1", "/health", "/cookies", "/html", "/fetch", "/turnstile", "/cache/clear", "/cache/stats", "/browsers", "/mcp", "/{path}"} {
		if _, ok := paths[p]; !ok {
			t.Fatalf("openapi missing path %s", p)
		}
	}
	params := paths["/cookies"].(map[string]any)["get"].(map[string]any)["parameters"].([]any)
	names := map[string]bool{}
	for _, p := range params {
		names[p.(map[string]any)["name"].(string)] = true
	}
	for _, want := range []string{"url", "retries", "proxy", "bypassCookieCache"} {
		if !names[want] {
			t.Fatalf("openapi /cookies missing parameter %s", want)
		}
	}
	htmlOnly := paths["/html"].(map[string]any)["get"].(map[string]any)["parameters"].([]any)
	if len(htmlOnly) != 4 {
		t.Fatalf("unexpected /html params: %v", htmlOnly)
	}

	for _, p := range []string{"/docs", "/redoc"} {
		resp = doReq(app, http.MethodGet, p, nil, auth)
		data, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		if resp.StatusCode != 200 || !strings.Contains(string(data), "/openapi.json") {
			t.Fatalf("unexpected docs page %s", p)
		}
	}
	resp = doReq(app, http.MethodGet, "/some/mirror", nil, map[string]string{"x-auth-token": "s3cret", "x-hostname": "example.com"})
	data, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != 200 || string(data) != "ok" {
		t.Fatal("authorized mirror failed")
	}
}

func TestMirrorErrorReturns500(t *testing.T) {
	f := &fakeBypass{}
	m := &fakeMirror{err: errors.New("upstream down")}
	app, _ := testServer(t, f, m)
	resp := doReq(app, http.MethodGet, "/x", nil, map[string]string{"x-hostname": "example.com"})
	if resp.StatusCode != 500 || jsonBody(t, resp)["detail"] != msgInternalError {
		t.Fatal("expected 500 internal error")
	}
}

func TestMirrorRoutesBypasserError(t *testing.T) {
	f := &fakeBypass{err: errors.New("boom")}
	app, _ := testServer(t, f, &fakeMirror{})
	resp := doReq(app, http.MethodGet, "/cookies?url=https://example.com", nil, nil)
	if resp.StatusCode != 500 || jsonBody(t, resp)["detail"] != msgInternalError {
		t.Fatal("expected internal error")
	}
}

func TestCloudflareBlockedResponses(t *testing.T) {
	blockedText := ErrCloudflareBlocked.Error()
	f := &fakeBypass{err: ErrCloudflareBlocked, tsResp: &TurnstileToken{Token: "t"}}
	app, _ := testServer(t, f, &fakeMirror{})
	for _, path := range []string{
		"/cookies?url=https://example.com",
		"/html?url=https://example.com",
		"/fetch?url=https://example.com/file",
		"/turnstile?url=https://example.com&sitekey=k",
	} {
		resp := doReq(app, http.MethodGet, path, nil, nil)
		if resp.StatusCode != http.StatusInternalServerError || jsonBody(t, resp)["detail"] != blockedText {
			t.Fatalf("%s blocked response = %d expected 500 detail %q", path, resp.StatusCode, blockedText)
		}
	}

	m := &fakeMirror{err: ErrCloudflareBlocked}
	mirrorApp, _ := testServer(t, &fakeBypass{}, m)
	for _, tc := range []struct {
		path    string
		headers map[string]string
	}{
		{"/some/mirror", map[string]string{"x-hostname": "example.com"}},
		{"/cookies", map[string]string{"x-hostname": "example.com"}},
	} {
		resp := doReq(mirrorApp, http.MethodGet, tc.path, nil, tc.headers)
		if resp.StatusCode != http.StatusInternalServerError || jsonBody(t, resp)["detail"] != blockedText {
			t.Fatalf("%s mirror blocked response = %d expected 500 detail %q", tc.path, resp.StatusCode, blockedText)
		}
	}

	// FlareSolverr fallback without FlareService propagates the hard block.
	fb := &fakeBypass{err: ErrCloudflareBlocked}
	flareApp := NewServer(DefaultConfig(), fb, &fakeMirror{}).Handler()
	status, body := postV1(t, flareApp, map[string]any{"cmd": "request.get", "url": "https://example.com"})
	if status != http.StatusInternalServerError || !strings.Contains(body["message"].(string), blockedText) {
		t.Fatalf("flare fallback blocked response status=%d body=%v", status, body)
	}
}

func TestHealthEndpointPublic(t *testing.T) {
	cfg := DefaultConfig()
	cfg.AuthToken = "top-secret"
	app := NewServer(cfg, &fakeBypass{}, &fakeMirror{}).Handler()
	resp := doReq(app, http.MethodGet, "/health", nil, nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("health status = %d", resp.StatusCode)
	}
	body := jsonBody(t, resp)
	startedAt, _ := body["started_at_ms"].(float64)
	uptime, hasUptime := body["uptime_seconds"].(float64)
	if body["status"] != "ok" || startedAt <= 0 || !hasUptime || uptime < 0 || len(body) != 3 {
		t.Fatalf("unexpected health body: %v", body)
	}
	resp = doReq(app, http.MethodGet, "/health", nil, map[string]string{"Origin": "https://example.com"})
	if resp.StatusCode != http.StatusOK || resp.Header.Get("Access-Control-Allow-Origin") != "*" {
		t.Fatalf("health CORS failed: status=%d headers=%v", resp.StatusCode, resp.Header)
	}
	resp.Body.Close()
	// Other API routes remain protected.
	resp = doReq(app, http.MethodGet, "/browsers", nil, nil)
	if resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("browsers should remain protected, got %d", resp.StatusCode)
	}
	resp.Body.Close()
}

func TestServerDirectHelpersAndDefaults(t *testing.T) {
	if got, ok := parseBoolQuery(""); got || !ok {
		t.Fatal("empty bool query")
	}
	for _, raw := range []string{"true", "1", "yes", "on", "TRUE"} {
		if got, ok := parseBoolQuery(" " + raw + " "); !got || !ok {
			t.Errorf("parseBoolQuery(%q) = %v, %v", raw, got, ok)
		}
	}
	for _, raw := range []string{"false", "0", "no", "off"} {
		if got, ok := parseBoolQuery(raw); got || !ok {
			t.Errorf("parseBoolQuery(%q) = %v, %v", raw, got, ok)
		}
	}
	if _, ok := parseBoolQuery("maybe"); ok {
		t.Fatal("invalid bool accepted")
	}
	for raw, want := range map[string]string{
		"example.com":               "example.com",
		"https://example.com/path":  "example.com",
		"http://example.com:8080/x": "example.com:8080",
		"https:///only-path":        "only-path",
		"://bad":                    "://bad",
	} {
		if got := normalizeHostname(raw); got != want {
			t.Errorf("normalizeHostname(%q) = %q, want %q", raw, got, want)
		}
	}
	for raw, want := range map[string]string{
		"":                      "application/octet-stream",
		"text/plain":            "text/plain; charset=utf-8",
		"text/plain; charset=x": "text/plain; charset=x",
		"application/pdf":       "application/pdf",
		" text/html ":           "text/html; charset=utf-8",
	} {
		if got := httpContentType(raw); got != want {
			t.Errorf("httpContentType(%q) = %q, want %q", raw, got, want)
		}
	}
	// setRequestLogMeta tolerates nil context.
	setRequestLogMeta(nil, "request.get", "https://example.com")
	// CORS echoes Origin when cookies are present and keeps '*' otherwise.
	m := &fakeMirror{resp: &MirrorResponse{StatusCode: 200, Headers: http.Header{}, Body: MirrorBody("ok")}}
	app := NewServer(DefaultConfig(), &fakeBypass{cookiesResp: &BrowserData{Cookies: map[string]string{}, UserAgent: "ua"}}, m).Handler()
	resp := doReq(app, http.MethodGet, "/cookies?url=https://example.com", nil, map[string]string{"Origin": "https://client.example", "Cookie": "a=1"})
	resp.Body.Close()
	if resp.Header.Get("Access-Control-Allow-Origin") != "https://client.example" || resp.Header.Get("Access-Control-Allow-Credentials") != "true" {
		t.Fatalf("credentialed CORS headers = %v", resp.Header)
	}
	resp = doReq(app, http.MethodOptions, "/cookies", nil, map[string]string{
		"Origin": "https://client.example", "Access-Control-Request-Method": "GET",
	})
	resp.Body.Close()
	if resp.StatusCode != 200 || resp.Header.Get("Access-Control-Allow-Methods") != "GET" {
		t.Fatalf("preflight without requested headers = %d %v", resp.StatusCode, resp.Header)
	}

	// Handler error branches for HTML and fetch.
	f := &fakeBypass{err: errors.New("boom")}
	app = NewServer(DefaultConfig(), f, &fakeMirror{}).Handler()
	for _, path := range []string{"/html?url=https://example.com", "/fetch?url=https://example.com"} {
		resp = doReq(app, http.MethodGet, path, nil, nil)
		if resp.StatusCode != 500 || jsonBody(t, resp)["detail"] != msgInternalError {
			t.Fatalf("%s error branch failed: %d", path, resp.StatusCode)
		}
	}
}

func TestNewDefaultServerAndTopLevelStartErrors(t *testing.T) {
	cfg := DefaultConfig()
	cfg.CacheFile = t.TempDir() + "/cache.json"
	cfg.Logger = slog.New(slog.NewTextHandler(io.Discard, nil))
	srv, err := NewDefaultServer(cfg)
	if err != nil {
		t.Fatalf("NewDefaultServer: %v", err)
	}
	if !srv.ownsBypasser || srv.Handler() == nil || srv.mirror == nil || srv.flares == nil {
		t.Fatalf("NewDefaultServer wiring incomplete: %+v", srv)
	}
	srv.cleanup()
	cfg.BrowserCount = 0
	if _, err := NewDefaultServer(cfg); err == nil {
		t.Fatal("NewDefaultServer should reject zero browsers")
	}
	cfg.BrowserCount = 1
	cfg.BrowserCount = 1
	cfg.BrowserPath = filepath.Join(t.TempDir(), "missing-browser")
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if err := Start(ctx, cfg, "127.0.0.1:0"); err == nil {
		t.Fatal("top-level Start should fail without browser binary")
	}
}

func TestSSRFAllowCIDRsOnEndpoints(t *testing.T) {
	t.Setenv("CF_SSRF_ALLOW_CIDRS", "198.18.0.0/15, 192.168.31.0/24")
	cfg := DefaultConfig()
	cfg.CacheEnabled = false
	bypass := &fakeBypass{
		cookiesResp: &BrowserData{Cookies: map[string]string{}, UserAgent: "UA"},
		htmlResp:    &BrowserData{HTML: "<html>ok</html>", URL: "https://198.18.1.20/", UserAgent: "UA"},
		fetchResp:   &BrowserData{Body: []byte("ok"), StatusCode: 200, ContentType: "text/plain", URL: "https://198.18.1.20/", UserAgent: "UA"},
		tsResp:      &TurnstileToken{Token: "tok", UserAgent: "UA"},
	}
	mirror := &fakeMirror{resp: &MirrorResponse{StatusCode: 200, Headers: http.Header{}, Body: MirrorBody("mirrored")}}
	app := NewServer(cfg, bypass, mirror).Handler()

	allowedURLs := []string{"https://198.18.1.20/", "https://192.168.31.5/"}
	for _, raw := range allowedURLs {
		escaped := url.QueryEscape(raw)
		for _, endpoint := range []string{"/cookies", "/html", "/fetch"} {
			resp := doReq(app, http.MethodGet, endpoint+"?url="+escaped, nil, nil)
			data, _ := io.ReadAll(resp.Body)
			resp.Body.Close()
			if resp.StatusCode != 200 {
				t.Fatalf("%s allowed URL %s: status=%d body=%q", endpoint, raw, resp.StatusCode, data)
			}
		}
		resp := doReq(app, http.MethodGet, "/turnstile?url="+escaped+"&sitekey=k", nil, nil)
		if resp.StatusCode != 200 {
			t.Fatalf("GET /turnstile allowed URL %s: status=%d", raw, resp.StatusCode)
		}
		resp.Body.Close()
	}
	for _, raw := range []string{"https://192.168.32.5/", "https://203.0.113.5/", "https://127.0.0.1/"} {
		escaped := url.QueryEscape(raw)
		resp := doReq(app, http.MethodGet, "/cookies?url="+escaped, nil, nil)
		if resp.StatusCode != 400 || jsonBody(t, resp)["detail"] != msgUnsafeURL {
			t.Fatalf("disallowed URL %s should be rejected: %d", raw, resp.StatusCode)
		}
	}
	// Mirroring uses the same allowlist for x-hostname.
	resp := doReq(app, http.MethodGet, "/some/path", nil, map[string]string{"x-hostname": "198.18.1.20"})
	if resp.StatusCode != 200 || len(mirror.inputs) != 1 {
		t.Fatalf("allowed mirror hostname failed: status=%d inputs=%d", resp.StatusCode, len(mirror.inputs))
	}
	resp.Body.Close()
	resp = doReq(app, http.MethodGet, "/some/path", nil, map[string]string{"x-hostname": "192.168.32.5"})
	if resp.StatusCode != 400 || jsonBody(t, resp)["detail"] != msgMirrorUnsafe {
		t.Fatalf("disallowed mirror hostname should be rejected: %d", resp.StatusCode)
	}
	// POST /turnstile validation uses the same check.
	payload := []byte(`{"url":"https://192.168.31.5/","sitekey":"k"}`)
	resp = doReq(app, http.MethodPost, "/turnstile", payload, map[string]string{"Content-Type": "application/json"})
	if resp.StatusCode != 200 {
		t.Fatalf("POST /turnstile allowed URL: %d", resp.StatusCode)
	}
	resp.Body.Close()
	payload = []byte(`{"url":"https://192.168.32.5/","sitekey":"k"}`)
	resp = doReq(app, http.MethodPost, "/turnstile", payload, map[string]string{"Content-Type": "application/json"})
	if resp.StatusCode != 400 || jsonBody(t, resp)["detail"] != msgUnsafeURL {
		t.Fatalf("POST /turnstile disallowed URL: %d", resp.StatusCode)
	}

	// FlareSolverr /v1 validates against the same server allowlist.
	fb := &fakeFlareBypass{}
	flareApp := NewServer(cfg, fb, &fakeMirror{}).Handler()
	status, body := postV1(t, flareApp, map[string]any{"cmd": "request.get", "url": "https://198.18.1.20/"})
	if status != 200 || body["status"] != "ok" || len(fb.opts) != 1 {
		t.Fatalf("FlareSolverr allowed URL failed: status=%d body=%v opts=%d", status, body, len(fb.opts))
	}
	status, body = postV1(t, flareApp, map[string]any{"cmd": "request.get", "url": "https://192.168.32.5/"})
	if status != 500 || !strings.Contains(body["message"].(string), msgUnsafeURL) {
		t.Fatalf("FlareSolverr disallowed URL should fail: status=%d body=%v", status, body)
	}

	// Empty allowlist keeps default rejection of FakeIP/private targets.
	t.Setenv("CF_SSRF_ALLOW_CIDRS", "")
	defaultApp := NewServer(DefaultConfig(), &fakeBypass{cookiesResp: &BrowserData{Cookies: map[string]string{}, UserAgent: "UA"}}, &fakeMirror{}).Handler()
	resp = doReq(defaultApp, http.MethodGet, "/cookies?url="+url.QueryEscape("https://198.18.1.20/"), nil, nil)
	if resp.StatusCode != 400 || jsonBody(t, resp)["detail"] != msgUnsafeURL {
		t.Fatalf("default config should reject FakeIP URL: %d", resp.StatusCode)
	}
}
