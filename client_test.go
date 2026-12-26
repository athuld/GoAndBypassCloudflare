package goandbypasscloudflare

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func startClientTestServer(t *testing.T, srv *Server) string {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() { done <- srv.app.Listener(ln) }()
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		_ = srv.app.ShutdownWithContext(ctx)
		select {
		case <-done:
		case <-time.After(2 * time.Second):
			t.Error("test HTTP server did not stop")
		}
	})
	return "http://" + ln.Addr().String()
}

func clientTestServer(t *testing.T, cfg Config) (*fakeFlareBypass, *fakeMirror, string) {
	t.Helper()
	cfg.LogLevel = "error"
	bypass := &fakeFlareBypass{fakeBypass: &fakeBypass{
		cookiesResp: &BrowserData{Cookies: map[string]string{"cf_clearance": "cookie"}, UserAgent: "UA"},
		htmlResp:    &BrowserData{HTML: "<html>ok</html>", URL: "https://example.com/final", UserAgent: "UA", Cookies: map[string]string{"a": "b"}},
		fetchResp:   &BrowserData{Body: []byte(`{"ok":true}`), StatusCode: 200, ContentType: "application/json", URL: "https://example.com/final", UserAgent: "UA", Cookies: map[string]string{"a": "b"}},
		tsResp:      &TurnstileToken{Token: "ts-token", UserAgent: "UA", ElapsedTime: 1.5},
		pool:        PoolStats{Total: 1, Available: 1, Browsers: []BrowserStats{{Index: 0, State: "idle"}}},
		cache:       CacheStats{CachedEntries: 2, TotalHostnames: 1, Hostnames: []string{"example.com"}},
		clearCount:  3,
		enabled:     true,
	}}
	mirror := &fakeMirror{resp: &MirrorResponse{
		StatusCode: 201,
		Headers:    http.Header{"X-Upstream": []string{"yes"}, "Content-Type": []string{"text/plain"}},
		Body:       MirrorBody("mirrored"),
	}}
	srv := NewServer(cfg, bypass, mirror)
	return bypass, mirror, startClientTestServer(t, srv)
}

func TestClientCoversEveryEndpoint(t *testing.T) {
	bypass, mirror, baseURL := clientTestServer(t, DefaultConfig())
	client := NewClient(baseURL, "")
	ctx := context.Background()

	health, err := client.Health(ctx)
	if err != nil || health.Status != "ok" {
		t.Fatalf("Health = %#v, %v", health, err)
	}
	index, err := client.Index(ctx)
	if err != nil || index.Msg != "FlareSolverr is ready!" || index.Version != Version {
		t.Fatalf("Index = %#v, %v", index, err)
	}
	cookies, err := client.Cookies(ctx, CookiesRequest{URL: "https://example.com", Retries: 2, BypassCookieCache: true})
	if err != nil || cookies.Cookies["cf_clearance"] != "cookie" || cookies.UserAgent != "UA" {
		t.Fatalf("Cookies = %#v, %v", cookies, err)
	}
	html, err := client.HTML(ctx, HTMLRequest{URL: "https://example.com", BypassCookieCache: true})
	if err != nil || html.HTML != "<html>ok</html>" || html.FinalURL != "https://example.com/final" || html.UserAgent != "UA" || html.CookieCount != 1 {
		t.Fatalf("HTML = %#v, %v", html, err)
	}
	fetched, err := client.Fetch(ctx, FetchRequest{URL: "https://example.com"})
	if err != nil || string(fetched.Body) != `{"ok":true}` || fetched.ContentType != "application/json" || fetched.StatusCode != 200 || fetched.FinalURL == "" {
		t.Fatalf("Fetch = %#v, %v", fetched, err)
	}
	turnstile, err := client.Turnstile(ctx, TurnstileRequest{URL: "https://example.com", SiteKey: "site"})
	if err != nil || turnstile.Token != "ts-token" || turnstile.SiteKey != "site" || turnstile.ElapsedTime != 1.5 {
		t.Fatalf("Turnstile = %#v, %v", turnstile, err)
	}
	turnstileGet, err := client.TurnstileGet(ctx, TurnstileRequest{URL: "https://example.com", SiteKey: "site"})
	if err != nil || turnstileGet.Token != "ts-token" || turnstileGet.URL != "https://example.com" {
		t.Fatalf("TurnstileGet = %#v, %v", turnstileGet, err)
	}
	browsers, err := client.Browsers(ctx)
	if err != nil || browsers.Total != 1 || len(browsers.Browsers) != 1 {
		t.Fatalf("Browsers = %#v, %v", browsers, err)
	}
	stats, err := client.CacheStats(ctx)
	if err != nil || stats.CachedEntries != 2 || stats.TotalHostnames != 1 {
		t.Fatalf("CacheStats = %#v, %v", stats, err)
	}
	cleared, err := client.ClearCache(ctx)
	if err != nil || cleared.Status != "success" || cleared.Message != "Cache cleared successfully - 3 entries removed" {
		t.Fatalf("ClearCache = %#v, %v", cleared, err)
	}
	openapi, err := client.OpenAPI(ctx)
	if err != nil || !json.Valid(openapi) || !bytes.Contains(openapi, []byte(`"/v1"`)) {
		t.Fatalf("OpenAPI err=%v body=%s", err, openapi)
	}
	docs, err := client.Docs(ctx)
	if err != nil || !bytes.Contains(docs, []byte("openapi.json")) {
		t.Fatalf("Docs err=%v body=%s", err, docs)
	}
	redoc, err := client.Redoc(ctx)
	if err != nil || !bytes.Contains(redoc, []byte("openapi.json")) {
		t.Fatalf("Redoc err=%v body=%s", err, redoc)
	}

	mirrored, err := client.Mirror(ctx, MirrorInput{
		Method:      http.MethodPost,
		Hostname:    "example.com",
		Path:        "/api/submit",
		QueryString: "a=1",
		Headers:     http.Header{"X-Custom": []string{"client"}},
		Body:        []byte("payload"),
		BypassCache: true,
	})
	if err != nil || mirrored.StatusCode != 201 || mirrored.Body.String() != "mirrored" || mirrored.Headers.Get("X-Upstream") != "yes" {
		t.Fatalf("Mirror = %#v, %v", mirrored, err)
	}
	if len(mirror.inputs) != 1 {
		t.Fatalf("mirror inputs = %d", len(mirror.inputs))
	}
	in := mirror.inputs[0]
	if in.Method != http.MethodPost || in.Hostname != "example.com" || in.Path != "/api/submit" || in.QueryString != "a=1" || !in.BypassCache || string(in.Body) != "payload" || in.Headers.Get("X-Custom") != "client" {
		t.Fatalf("unexpected mirror input: %#v", in)
	}
	// Upstream 404s still carry the mirror version header and are not API errors.
	mirror.resp.StatusCode = 404
	missing, err := client.Mirror(ctx, MirrorInput{Hostname: "example.com", Path: "/missing"})
	if err != nil || missing.StatusCode != 404 {
		t.Fatalf("missing mirror result = %#v, %v", missing, err)
	}
	// Upstream fetch failures return a response too.
	bypass.fetchResp = &BrowserData{Body: []byte("missing"), StatusCode: 404, ContentType: "text/plain", URL: "https://example.com/missing"}
	fetchNotFound, err := client.Fetch(ctx, FetchRequest{URL: "https://example.com/missing"})
	if err != nil || fetchNotFound.StatusCode != 404 || string(fetchNotFound.Body) != "missing" {
		t.Fatalf("fetch 404 = %#v, %v", fetchNotFound, err)
	}

	created, err := client.CreateSession(ctx, "worker", nil, 0)
	if err != nil || created.Status != "ok" || created.Session == nil || *created.Session != "worker" {
		t.Fatalf("CreateSession = %#v, %v", created, err)
	}
	listed, err := client.ListSessions(ctx)
	if err != nil || len(listed.Sessions) != 1 || listed.Sessions[0] != "worker" {
		t.Fatalf("ListSessions = %#v, %v", listed, err)
	}
	got, err := client.RequestGet(ctx, FlareRequest{URL: "https://example.com", Session: "worker"})
	if err != nil || got.Solution == nil || got.Solution.URL != "https://example.com" || got.Solution.Response == nil || *got.Solution.Response != "<html><title>Example Domain</title></html>" {
		t.Fatalf("RequestGet = %#v, %v", got, err)
	}
	postData := "a=1"
	posted, err := client.RequestPost(ctx, FlareRequest{URL: "https://example.com", PostData: &postData})
	if err != nil || posted.Solution == nil || len(posted.Solution.Cookies) == 0 {
		t.Fatalf("RequestPost = %#v, %v", posted, err)
	}
	destroyed, err := client.DestroySession(ctx, "worker")
	if err != nil || destroyed.Status != "ok" || destroyed.Message != "The session has been removed." {
		t.Fatalf("DestroySession = %#v, %v", destroyed, err)
	}
}

func TestClientAPIAndValidationErrors(t *testing.T) {
	cfg := DefaultConfig()
	cfg.AuthToken = "secret"
	_, _, baseURL := clientTestServer(t, cfg)
	ctx := context.Background()

	noAuth := NewClient(baseURL, "")
	// /health remains public even with auth enabled.
	health, err := noAuth.Health(ctx)
	if err != nil || health.Status != "ok" {
		t.Fatalf("public health = %#v, %v", health, err)
	}
	_, err = noAuth.Index(ctx)
	var apiErr *APIError
	if !errors.As(err, &apiErr) || apiErr.StatusCode != http.StatusUnauthorized || apiErr.Detail != "Missing or invalid x-auth-token header" || !IsAPIError(err) {
		t.Fatalf("expected 401 APIError, got %v", err)
	}

	client := NewClient(baseURL, "secret")
	_, err = client.Cookies(ctx, CookiesRequest{})
	if !errors.As(err, &apiErr) || apiErr.StatusCode != http.StatusBadRequest || !strings.Contains(apiErr.Detail, "url parameter is required") {
		t.Fatalf("expected cookies 400 APIError, got %v", err)
	}
	_, err = client.Turnstile(ctx, TurnstileRequest{URL: "https://example.com", SiteKey: " "})
	if !errors.As(err, &apiErr) || apiErr.StatusCode != http.StatusUnprocessableEntity || len(apiErr.Validation) != 1 || apiErr.Validation[0].Msg != "Value error, sitekey cannot be empty" {
		t.Fatalf("expected turnstile validation APIError, got %#v", apiErr)
	}
	resp, err := client.Flare(ctx, FlareRequest{Cmd: "request.bad"})
	if err == nil || resp == nil || resp.Status != "error" || !strings.Contains(resp.Message, "is invalid") {
		t.Fatalf("expected flare command error response, got resp=%#v err=%v", resp, err)
	}
	if !errors.As(err, &apiErr) || apiErr.Flare == nil || apiErr.StatusCode != http.StatusInternalServerError {
		t.Fatalf("expected flare APIError, got %#v", apiErr)
	}
}

func TestNewClientDefaults(t *testing.T) {
	client := NewClient("", "")
	if client.BaseURL != DefaultBaseURL || DefaultPort != 8191 || DefaultListenAddr != "0.0.0.0:8191" || DefaultBaseURL != "http://localhost:8191" {
		t.Fatalf("unexpected defaults: %#v", client)
	}
	endpoint, err := client.endpoint("/health", "")
	if err != nil || endpoint != "http://localhost:8191/health" {
		t.Fatalf("endpoint = %q, %v", endpoint, err)
	}
}

func TestClientMirrorUpstreamErrorKeepsBody(t *testing.T) {
	_, mirror, baseURL := clientTestServer(t, DefaultConfig())
	mirror.resp.StatusCode = http.StatusBadGateway
	mirror.resp.Body = MirrorBody("upstream unavailable")
	resp, err := NewClient(baseURL, "").Mirror(context.Background(), MirrorInput{Hostname: "example.com", Path: "/bad"})
	if err != nil || resp.StatusCode != http.StatusBadGateway || resp.Body.String() != "upstream unavailable" {
		t.Fatalf("mirror upstream failure = %#v, %v", resp, err)
	}
	// A client-side API error on mirror still maps to APIError.
	req, _ := http.NewRequest(http.MethodGet, baseURL+"/missing-host", nil)
	httpResp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	body, _ := io.ReadAll(httpResp.Body)
	httpResp.Body.Close()
	if httpResp.StatusCode != http.StatusBadRequest || !strings.Contains(string(body), msgMirrorHostname) {
		t.Fatalf("direct mirror error = %d %s", httpResp.StatusCode, body)
	}
}

func TestClientInvalidBaseURLAndDecodeErrors(t *testing.T) {
	ctx := context.Background()
	bad := NewClient("://bad", "")
	checks := map[string]func() error{
		"Health":  func() error { _, err := bad.Health(ctx); return err },
		"Index":   func() error { _, err := bad.Index(ctx); return err },
		"Cookies": func() error { _, err := bad.Cookies(ctx, CookiesRequest{URL: "https://example.com"}); return err },
		"HTML":    func() error { _, err := bad.HTML(ctx, HTMLRequest{URL: "https://example.com"}); return err },
		"Fetch":   func() error { _, err := bad.Fetch(ctx, FetchRequest{URL: "https://example.com"}); return err },
		"Turnstile": func() error {
			_, err := bad.Turnstile(ctx, TurnstileRequest{URL: "https://example.com", SiteKey: "k"})
			return err
		},
		"TurnstileGet": func() error {
			_, err := bad.TurnstileGet(ctx, TurnstileRequest{URL: "https://example.com", SiteKey: "k"})
			return err
		},
		"Browsers":       func() error { _, err := bad.Browsers(ctx); return err },
		"CacheStats":     func() error { _, err := bad.CacheStats(ctx); return err },
		"ClearCache":     func() error { _, err := bad.ClearCache(ctx); return err },
		"Flare":          func() error { _, err := bad.Flare(ctx, FlareRequest{Cmd: "request.get"}); return err },
		"CreateSession":  func() error { _, err := bad.CreateSession(ctx, "s", nil, 0); return err },
		"ListSessions":   func() error { _, err := bad.ListSessions(ctx); return err },
		"DestroySession": func() error { _, err := bad.DestroySession(ctx, "s"); return err },
		"RequestGet":     func() error { _, err := bad.RequestGet(ctx, FlareRequest{URL: "https://example.com"}); return err },
		"RequestPost":    func() error { _, err := bad.RequestPost(ctx, FlareRequest{URL: "https://example.com"}); return err },
		"Mirror":         func() error { _, err := bad.Mirror(ctx, MirrorInput{Hostname: "example.com"}); return err },
		"OpenAPI":        func() error { _, err := bad.OpenAPI(ctx); return err },
		"Docs":           func() error { _, err := bad.Docs(ctx); return err },
		"Redoc":          func() error { _, err := bad.Redoc(ctx); return err },
	}
	for name, call := range checks {
		if err := call(); err == nil {
			t.Errorf("%s with invalid base URL should fail", name)
		}
	}

	malformed := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
		w.Write([]byte("not-json"))
	}))
	defer malformed.Close()
	c := NewClient(malformed.URL, "")
	if _, err := c.Health(ctx); err == nil {
		t.Error("Health malformed JSON should fail")
	}
	if _, err := c.Index(ctx); err == nil {
		t.Error("Index malformed JSON should fail")
	}
	if _, err := c.Cookies(ctx, CookiesRequest{URL: "https://example.com"}); err == nil {
		t.Error("Cookies malformed JSON should fail")
	}
	if _, err := c.Turnstile(ctx, TurnstileRequest{URL: "https://example.com", SiteKey: "k"}); err == nil {
		t.Error("Turnstile malformed JSON should fail")
	}
	if _, err := c.TurnstileGet(ctx, TurnstileRequest{URL: "https://example.com", SiteKey: "k"}); err == nil {
		t.Error("TurnstileGet malformed JSON should fail")
	}
	if _, err := c.Browsers(ctx); err == nil {
		t.Error("Browsers malformed JSON should fail")
	}
	if _, err := c.CacheStats(ctx); err == nil {
		t.Error("CacheStats malformed JSON should fail")
	}
	if _, err := c.ClearCache(ctx); err == nil {
		t.Error("ClearCache malformed JSON should fail")
	}
	if _, err := c.Flare(ctx, FlareRequest{Cmd: "sessions.list"}); err == nil {
		t.Error("Flare malformed JSON should fail")
	}
	// Non-decode endpoints treat malformed bodies as raw bodies/statuses.
	if html, err := c.HTML(ctx, HTMLRequest{URL: "https://example.com"}); err != nil || html.HTML != "not-json" {
		t.Errorf("HTML raw body = %+v err=%v", html, err)
	}
	if fetched, err := c.Fetch(ctx, FetchRequest{URL: "https://example.com"}); err != nil || string(fetched.Body) != "not-json" {
		t.Errorf("Fetch raw body = %+v err=%v", fetched, err)
	}
	if api, err := c.OpenAPI(ctx); err != nil || string(api) != "not-json" {
		t.Errorf("OpenAPI raw body = %q err=%v", api, err)
	}
	if docs, err := c.Docs(ctx); err != nil || string(docs) != "not-json" {
		t.Errorf("Docs raw body = %q err=%v", docs, err)
	}
	if redoc, err := c.Redoc(ctx); err != nil || string(redoc) != "not-json" {
		t.Errorf("Redoc raw body = %q err=%v", redoc, err)
	}

	// A nil HTTPClient falls back to http.DefaultClient and reports connection errors.
	closed := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
	closedURL := closed.URL
	closed.Close()
	c2 := &Client{BaseURL: closedURL}
	if _, err := c2.Health(ctx); err == nil {
		t.Fatal("nil HTTPClient connection failure should return error")
	}
	// Insecure/invalid base URL forms.
	invalidBase := NewClient("https://example.com", "")
	invalidBase.BaseURL = "example.com"
	if _, err := invalidBase.Health(ctx); err == nil {
		t.Fatal("scheme-less base URL should fail endpoint parsing")
	}
}

func TestClientHTMLUpstreamStatus(t *testing.T) {
	ctx := context.Background()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		w.Header().Set(HeaderFinalURL, "https://example.com/")
		w.Header().Set("x-cf-bypasser-user-agent", "UA")
		w.Header().Set("x-cf-bypasser-cookies", "2")
		w.WriteHeader(521)
		io.WriteString(w, "521 page")
	}))
	defer srv.Close()
	got, err := NewClient(srv.URL, "").HTML(ctx, HTMLRequest{URL: "https://example.com"})
	if err != nil {
		t.Fatalf("HTML 521 error = %v", err)
	}
	if got.StatusCode != 521 || got.HTML != "521 page" || got.FinalURL != "https://example.com/" || got.UserAgent != "UA" || got.CookieCount != 2 {
		t.Fatalf("HTML 521 response = %+v", got)
	}

	noHeader := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(521)
		io.WriteString(w, "bad")
	}))
	defer noHeader.Close()
	_, err = NewClient(noHeader.URL, "").HTML(ctx, HTMLRequest{URL: "https://example.com"})
	var apiErr *APIError
	if !errors.As(err, &apiErr) || apiErr.StatusCode != 521 {
		t.Fatalf("HTML 521 without final-url header error = %v", err)
	}
}
