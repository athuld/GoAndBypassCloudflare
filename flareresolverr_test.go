package goandbypasscloudflare

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/gofiber/fiber/v2"
)

type fakeFlareBypass struct {
	*fakeBypass
	opts []FlareRequestOptions
	fn   func(context.Context, FlareRequestOptions) (*FlareRequestResult, error)
}

func (f *fakeFlareBypass) FlareRequest(ctx context.Context, opts FlareRequestOptions) (*FlareRequestResult, error) {
	f.opts = append(f.opts, opts)
	if f.fn != nil {
		return f.fn(ctx, opts)
	}
	return &FlareRequestResult{
		URL:       opts.URL,
		HTML:      "<html><title>Example Domain</title></html>",
		UserAgent: "Mozilla/5.0 Test",
		Cookies: []CookieInfo{{
			Name: "cf_clearance", Value: "token", Domain: ".example.com", Path: "/", Secure: true, HTTPOnly: true,
		}},
		AllCookies: []CookieInfo{{
			Name: "cf_clearance", Value: "token", Domain: ".example.com", Path: "/", Secure: true, HTTPOnly: true,
		}},
	}, nil
}

func newFlareTestServer(t *testing.T, fb *fakeFlareBypass) (*fiber.App, *fakeMirror) {
	t.Helper()
	fm := &fakeMirror{resp: &MirrorResponse{StatusCode: 201, Headers: http.Header{"X-Upstream": []string{"yes"}}, Body: MirrorBody("mirrored")}}
	if fb.fakeBypass == nil {
		fb.fakeBypass = &fakeBypass{}
	}
	return NewServer(DefaultConfig(), fb, fm).Handler(), fm
}

func postV1(t *testing.T, app *fiber.App, payload any) (int, map[string]any) {
	t.Helper()
	var body []byte
	if payload != nil {
		var err error
		body, err = json.Marshal(payload)
		if err != nil {
			t.Fatal(err)
		}
	}
	resp := doReq(app, http.MethodPost, "/v1", body, map[string]string{"content-type": "application/json"})
	return resp.StatusCode, jsonBody(t, resp)
}

func TestFlareIndexAndHealth(t *testing.T) {
	app, fm := newFlareTestServer(t, &fakeFlareBypass{})
	resp := doReq(app, http.MethodGet, "/health", nil, nil)
	if resp.StatusCode != 200 || jsonBody(t, resp)["status"] != "ok" {
		t.Fatalf("health mismatch: %d", resp.StatusCode)
	}
	resp = doReq(app, http.MethodGet, "/", nil, nil)
	body := jsonBody(t, resp)
	if resp.StatusCode != 200 || body["msg"] != "FlareSolverr is ready!" || body["version"] != Version || body["userAgent"] == "" {
		t.Fatalf("unexpected index response: %d %v", resp.StatusCode, body)
	}
	resp = doReq(app, http.MethodGet, "/", nil, map[string]string{"x-hostname": "example.com"})
	if resp.StatusCode != 201 || len(fm.inputs) != 1 || fm.inputs[0].Hostname != "example.com" {
		t.Fatalf("root mirror failed: status=%d inputs=%v", resp.StatusCode, fm.inputs)
	}
	resp.Body.Close()
	resp = doReq(app, http.MethodPost, "/v1", []byte(`{}`), map[string]string{"x-hostname": "example.com"})
	if resp.StatusCode != 201 || len(fm.inputs) != 2 {
		t.Fatalf("v1 mirror failed: status=%d", resp.StatusCode)
	}
	resp.Body.Close()
}

func TestFlareV1CommandValidation(t *testing.T) {
	fb := &fakeFlareBypass{}
	app, _ := newFlareTestServer(t, fb)
	cases := []struct {
		payload map[string]any
		message string
	}{
		{map[string]any{}, "Error: Request parameter 'cmd' is mandatory."},
		{map[string]any{"cmd": "request.bad"}, "Error: Request parameter 'cmd' = 'request.bad' is invalid."},
		{map[string]any{"cmd": "request.get"}, "Error: Request parameter 'url' is mandatory in 'request.get' command."},
		{map[string]any{"cmd": "request.get", "url": "https://example.com", "postData": "a=b"}, "Error: Cannot use 'postBody' when sending a GET request."},
		{map[string]any{"cmd": "request.post", "url": "https://example.com"}, "Error: Request parameter 'postData' is mandatory in 'request.post' command."},
		{map[string]any{"cmd": "request.get", "url": "http://127.0.0.1/"}, "Error: " + msgUnsafeURL},
		{map[string]any{"cmd": "request.get", "url": "https://example.com", "proxy": map[string]any{"url": "ftp://127.0.0.1"}}, "Error: " + msgInvalidProxy},
	}
	for _, tc := range cases {
		status, body := postV1(t, app, tc.payload)
		if status != http.StatusInternalServerError || body["status"] != "error" || body["message"] != tc.message || body["solution"] != nil {
			t.Errorf("payload %v => status=%d body=%v, want message %q", tc.payload, status, body, tc.message)
		}
		if body["version"] != Version {
			t.Errorf("missing version in error response: %v", body)
		}
	}
	if len(fb.opts) != 0 {
		t.Fatalf("invalid commands should not reach backend")
	}
}

func TestFlareV1Sessions(t *testing.T) {
	fb := &fakeFlareBypass{}
	app, _ := newFlareTestServer(t, fb)

	_, body := postV1(t, app, map[string]any{"cmd": "sessions.create", "session": "s1", "proxy": map[string]any{"url": "http://127.0.0.1:8888", "username": "u", "password": "p"}})
	if body["status"] != "ok" || body["message"] != "Session created successfully." || body["session"] != "s1" {
		t.Fatalf("create failed: %v", body)
	}
	_, body = postV1(t, app, map[string]any{"cmd": "sessions.create", "session": "s1"})
	if body["status"] != "ok" || body["message"] != "Session already exists." || body["session"] != "s1" {
		t.Fatalf("duplicate create failed: %v", body)
	}
	_, body = postV1(t, app, map[string]any{"cmd": "sessions.create"})
	autoID, _ := body["session"].(string)
	if autoID == "" || body["message"] != "Session created successfully." {
		t.Fatalf("auto create failed: %v", body)
	}
	_, body = postV1(t, app, map[string]any{"cmd": "sessions.list"})
	list, ok := body["sessions"].([]any)
	if !ok || len(list) != 2 || body["message"] != "" {
		t.Fatalf("unexpected sessions list: %v", body)
	}
	seen := map[string]bool{}
	for _, id := range list {
		seen[id.(string)] = true
	}
	if !seen["s1"] || !seen[autoID] {
		t.Fatalf("sessions list missing ids: %v", list)
	}

	// Session proxy is stored with credentials and used instead of request proxy.
	_, body = postV1(t, app, map[string]any{
		"cmd": "request.get", "session": "s1", "url": "https://example.com",
		"proxy": map[string]any{"url": "http://127.0.0.1:9999"},
	})
	if body["status"] != "ok" || body["session"] != "s1" || body["message"] != "Challenge not detected!" {
		t.Fatalf("request with session failed: %v", body)
	}
	if len(fb.opts) != 1 || fb.opts[0].Proxy != "http://u:p@127.0.0.1:8888" {
		t.Fatalf("session proxy not applied: %+v", fb.opts)
	}

	// Session cookies persist across requests.
	fb.fn = func(_ context.Context, opts FlareRequestOptions) (*FlareRequestResult, error) {
		return &FlareRequestResult{
			URL: opts.URL, HTML: "<html>ok</html>", UserAgent: "UA",
			Cookies:    []CookieInfo{{Name: "cf_clearance", Value: "updated", Domain: ".example.com", Path: "/"}},
			AllCookies: []CookieInfo{{Name: "cf_clearance", Value: "updated", Domain: ".example.com", Path: "/"}},
		}, nil
	}
	_, body = postV1(t, app, map[string]any{"cmd": "request.get", "session": "s1", "url": "https://example.com"})
	if body["status"] != "ok" || len(fb.opts) != 2 || len(fb.opts[1].SessionCookies) != 1 || fb.opts[1].SessionCookies[0].Value != "token" {
		t.Fatalf("second session request failed: %v opts=%+v", body, fb.opts)
	}

	_, body = postV1(t, app, map[string]any{"cmd": "sessions.destroy", "session": "s1"})
	if body["status"] != "ok" || body["message"] != "The session has been removed." || body["session"] != nil {
		t.Fatalf("destroy failed: %v", body)
	}
	status, body := postV1(t, app, map[string]any{"cmd": "sessions.destroy", "session": "s1"})
	if status != 500 || body["message"] != "Error: The session doesn't exist." {
		t.Fatalf("destroy missing failed: %d %v", status, body)
	}

	// Unknown session id is created on demand.
	_, body = postV1(t, app, map[string]any{"cmd": "request.get", "session": "fresh", "url": "https://example.com"})
	if body["status"] != "ok" || body["session"] != "fresh" || len(fb.opts) != 3 || fb.opts[2].Proxy != "" {
		t.Fatalf("fresh session request failed: %v opts=%+v", body, fb.opts)
	}

	// TTL expiry recreates the session.
	fb.opts = nil
	_, _ = postV1(t, app, map[string]any{"cmd": "request.get", "session": "ttl-session", "session_ttl_minutes": 1, "url": "https://example.com"})
	_, _ = postV1(t, app, map[string]any{"cmd": "request.get", "session": "ttl-session", "session_ttl_minutes": 1, "url": "https://example.com"})
	if len(fb.opts) != 2 || len(fb.opts[1].SessionCookies) == 0 {
		t.Fatalf("expected persisted session cookies before TTL: %+v", fb.opts)
	}
}

// A named session keeps the client hints its browser solve returned and hands
// them to later requests. A result without hints keeps them while the
// User-Agent is unchanged, and drops them when the User-Agent changes.
func TestFlareSessionCarriesClientHints(t *testing.T) {
	hints := &ClientHints{Brands: `"Chromium";v="159", "Not/A)Brand";v="8"`, Mobile: "?0", Platform: `"Linux"`}
	results := []struct {
		ua    string
		hints *ClientHints
	}{{"Chrome UA", hints}, {"Chrome UA", nil}, {"Chrome UA", nil}, {"Firefox UA", nil}, {"Firefox UA", nil}}
	fb := &fakeFlareBypass{}
	fb.fn = func(_ context.Context, opts FlareRequestOptions) (*FlareRequestResult, error) {
		r := results[len(fb.opts)-1]
		return &FlareRequestResult{URL: opts.URL, HTML: "<html>ok</html>", UserAgent: r.ua, ClientHints: r.hints}, nil
	}
	app, _ := newFlareTestServer(t, fb)
	post := func() {
		t.Helper()
		if _, body := postV1(t, app, map[string]any{"cmd": "request.get", "session": "ch", "url": "https://example.com"}); body["status"] != "ok" {
			t.Fatalf("session request failed: %v", body)
		}
	}
	for range 3 {
		post()
	}
	if fb.opts[0].SessionClientHints != nil {
		t.Fatalf("fresh session has hints: %+v", fb.opts[0].SessionClientHints)
	}
	for i := 1; i < 3; i++ {
		if got := fb.opts[i].SessionClientHints; got == nil || *got != *hints {
			t.Fatalf("request %d session hints = %+v, want %+v", i, got, hints)
		}
	}
	// Session snapshots don't share the stored hints.
	fb.opts[1].SessionClientHints.Brands = "changed"
	post()
	if got := fb.opts[3].SessionClientHints; got == nil || got.Brands != hints.Brands {
		t.Fatalf("session snapshot aliases the stored hints: %+v", got)
	}
	// Request 4 returned a Firefox UA without hints: the Chrome hints go.
	post()
	if got := fb.opts[4]; got.SessionUserAgent != "Firefox UA" || got.SessionClientHints != nil {
		t.Fatalf("after a UA change: ua=%q hints=%+v", got.SessionUserAgent, got.SessionClientHints)
	}
}

func TestFlareStoreTTLAndList(t *testing.T) {
	st := newFlareStore()
	sess, fresh := st.create("", "", false)
	if !fresh || sess.ID == "" {
		t.Fatal("auto session creation failed")
	}
	st.mu.Lock()
	st.sessions[sess.ID].CreatedAt = time.Now().Add(-2 * time.Minute)
	st.mu.Unlock()
	again, fresh := st.get(sess.ID, time.Minute)
	if !fresh || len(again.Cookies) != 0 {
		t.Fatalf("expired session was not recreated: %+v fresh=%v", again, fresh)
	}
	st.mu.Lock()
	st.sessions[again.ID].CreatedAt = time.Now().Add(-2 * time.Minute)
	st.mu.Unlock()
	kept, fresh := st.get(again.ID, 0)
	if fresh || kept.ID != again.ID {
		t.Fatalf("session without ttl should not expire: %+v fresh=%v", kept, fresh)
	}
}

func TestFlareV1RequestOptionsAndSolutions(t *testing.T) {
	fb := &fakeFlareBypass{}
	app, _ := newFlareTestServer(t, fb)

	_, body := postV1(t, app, map[string]any{
		"cmd": "request.get", "url": "https://example.com", "disableMedia": true,
		"waitInSeconds": 2, "cookies": []map[string]any{{"name": "testcookie1", "value": "one", "domain": "example.com", "path": "/"}},
	})
	if body["status"] != "ok" || body["message"] != "Challenge not detected!" || body["session"] != nil {
		t.Fatalf("unexpected request response: %v", body)
	}
	sol, ok := body["solution"].(map[string]any)
	if !ok || sol["url"] != "https://example.com" || sol["status"].(float64) != 200 || sol["userAgent"] != "Mozilla/5.0 Test" {
		t.Fatalf("unexpected solution: %v", sol)
	}
	if headers, ok := sol["headers"].(map[string]any); !ok || len(headers) != 0 {
		t.Fatalf("headers should be empty object: %v", sol["headers"])
	}
	if sol["response"] != "<html><title>Example Domain</title></html>" || sol["screenshot"] != nil || sol["turnstile_token"] != nil {
		t.Fatalf("unexpected solution fields: %v", sol)
	}
	cookies, ok := sol["cookies"].([]any)
	if !ok || len(cookies) != 1 {
		t.Fatalf("cookies missing: %v", sol["cookies"])
	}
	ck := cookies[0].(map[string]any)
	if ck["name"] != "cf_clearance" || ck["domain"] != ".example.com" || ck["secure"] != true {
		t.Fatalf("unexpected cookie metadata: %v", ck)
	}
	if len(fb.opts) != 1 || !fb.opts[0].DisableMedia || fb.opts[0].WaitInSeconds != 2 || fb.opts[0].Method != "GET" || len(fb.opts[0].Cookies) != 1 {
		t.Fatalf("options not forwarded: %+v", fb.opts)
	}

	fb.fn = func(_ context.Context, opts FlareRequestOptions) (*FlareRequestResult, error) {
		return &FlareRequestResult{URL: opts.URL, StatusCode: 521, HTML: "<html>521</html>", UserAgent: "UA"}, nil
	}
	_, body = postV1(t, app, map[string]any{"cmd": "request.get", "url": "https://example.com/521"})
	if body["status"] != "ok" {
		t.Fatalf("status 521 response = %+v", body)
	}
	sol = body["solution"].(map[string]any)
	if sol["status"].(float64) != 521 || sol["response"] != "<html>521</html>" {
		t.Fatalf("status 521 solution = %+v", sol)
	}

	fb.fn = func(_ context.Context, opts FlareRequestOptions) (*FlareRequestResult, error) {
		return &FlareRequestResult{
			URL: opts.URL, HTML: "<html>solved</html>", UserAgent: "UA", ChallengeSolved: true,
			Cookies:    []CookieInfo{{Name: "cf_clearance", Value: "x"}},
			Screenshot: "iVBORw0KGgo=",
		}, nil
	}
	_, body = postV1(t, app, map[string]any{
		"cmd": "request.get", "url": "https://example.com", "returnOnlyCookies": true, "returnScreenshot": true,
	})
	if body["message"] != "Challenge solved!" {
		t.Fatalf("expected solved message: %v", body)
	}
	sol = body["solution"].(map[string]any)
	if sol["headers"] != nil || sol["response"] != nil || sol["screenshot"] != "iVBORw0KGgo=" {
		t.Fatalf("returnOnlyCookies/screenshot mismatch: %v", sol)
	}

	fb.fn = func(_ context.Context, opts FlareRequestOptions) (*FlareRequestResult, error) {
		return &FlareRequestResult{URL: opts.URL, HTML: "<html>posted</html>", UserAgent: "UA"}, nil
	}
	_, body = postV1(t, app, map[string]any{"cmd": "request.post", "url": "https://example.com/form", "postData": "a=1&b=two"})
	if body["status"] != "ok" {
		t.Fatalf("POST request failed: %v", body)
	}
	last := fb.opts[len(fb.opts)-1]
	if last.Method != "POST" || last.PostData != "a=1&b=two" || last.URL != "https://example.com/form" {
		t.Fatalf("POST options mismatch: %+v", last)
	}
}

func TestFlareV1ProxyEnvAndErrors(t *testing.T) {
	fb := &fakeFlareBypass{}
	app, _ := newFlareTestServer(t, fb)

	t.Setenv("PROXY_URL", "http://127.0.0.1:7777")
	t.Setenv("PROXY_USERNAME", "pu")
	t.Setenv("PROXY_PASSWORD", "pp")
	_, body := postV1(t, app, map[string]any{"cmd": "request.get", "url": "https://example.com"})
	if body["status"] != "ok" || len(fb.opts) != 1 || fb.opts[0].Proxy != "http://pu:pp@127.0.0.1:7777" {
		t.Fatalf("PROXY_URL env not applied: %v opts=%+v", body, fb.opts)
	}

	fb.fn = func(ctx context.Context, _ FlareRequestOptions) (*FlareRequestResult, error) {
		<-ctx.Done()
		return nil, ctx.Err()
	}
	status, body := postV1(t, app, map[string]any{"cmd": "request.get", "url": "https://example.com", "maxTimeout": 10})
	if status != 500 || body["message"] != "Error: Error solving the challenge. Timeout after 0.01 seconds." {
		t.Fatalf("timeout mismatch: %d %v", status, body)
	}

	fb.fn = func(context.Context, FlareRequestOptions) (*FlareRequestResult, error) {
		return nil, errFlareBlocked
	}
	_, body = postV1(t, app, map[string]any{"cmd": "request.get", "url": "https://example.com"})
	if body["message"] != "Error: Error solving the challenge. Cloudflare has blocked this request. Probably your IP is banned for this site, check in your web browser." {
		t.Fatalf("blocked message mismatch: %v", body["message"])
	}

	fb.fn = func(context.Context, FlareRequestOptions) (*FlareRequestResult, error) {
		return nil, errors.New("dial failure")
	}
	_, body = postV1(t, app, map[string]any{"cmd": "request.get", "url": "https://example.com"})
	if !strings.Contains(body["message"].(string), "Error: Error solving the challenge. dial failure") {
		t.Fatalf("generic error mismatch: %v", body["message"])
	}

	// Malformed JSON returns a FlareSolverr-style error payload.
	resp := doReq(app, http.MethodPost, "/v1", []byte("{bad"), map[string]string{"content-type": "application/json"})
	if resp.StatusCode != 500 {
		t.Fatalf("malformed JSON status=%d", resp.StatusCode)
	}
	body = jsonBody(t, resp)
	if body["status"] != "error" || !strings.HasPrefix(body["message"].(string), "Error: ") {
		t.Fatalf("malformed JSON body=%v", body)
	}
}

func TestFlareV1FallbackWithoutFlareService(t *testing.T) {
	fb := &fakeBypass{htmlResp: &BrowserData{URL: "https://example.com/", HTML: "<html>fallback</html>", UserAgent: "FallbackUA", Cookies: map[string]string{"cf_clearance": "c"}}}
	app := NewServer(DefaultConfig(), fb, &fakeMirror{}).Handler()
	status, body := postV1(t, app, map[string]any{"cmd": "request.get", "url": "https://example.com"})
	if status != 200 || body["status"] != "ok" || body["message"] != "Challenge not detected!" {
		t.Fatalf("fallback failed: %d %v", status, body)
	}
	sol := body["solution"].(map[string]any)
	if sol["response"] != "<html>fallback</html>" || sol["userAgent"] != "FallbackUA" || len(sol["cookies"].([]any)) != 1 {
		t.Fatalf("fallback solution mismatch: %v", sol)
	}
	status, body = postV1(t, app, map[string]any{"cmd": "request.post", "url": "https://example.com", "postData": "a=b"})
	if status != 500 || !strings.Contains(body["message"].(string), "backend unavailable") {
		t.Fatalf("unexpected POST fallback: %d %v", status, body)
	}
}

func TestFlareIDsAndHelpers(t *testing.T) {
	a, b := newFlareSessionID(), newFlareSessionID()
	if a == b || len(a) != 36 || len(b) != 36 {
		t.Fatalf("bad session ids: %q %q", a, b)
	}
	if got := flareFormatSeconds(60000); got != "60.0" {
		t.Fatalf("seconds integer: %q", got)
	}
	if got := flareFormatSeconds(1500); got != "1.5" {
		t.Fatalf("seconds decimal: %q", got)
	}
	if got := flareFormatSeconds(10); got != "0.01" {
		t.Fatalf("seconds fraction: %q", got)
	}
	form := flarePostFormURL("https://example.com/form", "?a=hello+world&submit=Go&b=%3Cx%3E")
	if !strings.HasPrefix(form, "data:text/html;charset=utf-8;base64,") {
		t.Fatalf("bad form url: %s", form)
	}
	if err := flareNavigationError(errors.New("net::ERR_NAME_NOT_RESOLVED at x")); err == nil || err.Error() != "Message: unknown error: net::ERR_NAME_NOT_RESOLVED" {
		t.Fatalf("navigation error mismatch: %v", err)
	}
}

func TestFetchQueryParityWithCFBS(t *testing.T) {
	f := &fakeBypass{fetchResp: &BrowserData{ContentType: "text/plain", Body: []byte("fetched"), StatusCode: 200}}
	app := NewServer(DefaultConfig(), f, &fakeMirror{}).Handler()
	// /fetch has no retries parameter in cfbs, so extra retries values are ignored.
	resp := doReq(app, http.MethodGet, "/fetch?url=https://example.com/file&retries=99", nil, nil)
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != 200 || string(body) != "fetched" {
		t.Fatalf("/fetch should ignore retries: status=%d body=%q", resp.StatusCode, body)
	}
	resp = doReq(app, http.MethodGet, "/fetch?url=https://example.com/file&bypassCookieCache=maybe", nil, nil)
	if resp.StatusCode != 422 {
		t.Fatalf("invalid bypassCookieCache should still be 422, got %d", resp.StatusCode)
	}
	resp.Body.Close()
}

func flareSuccessHandler(title, html, finalURL string) fakeCDPHandler {
	return flareStatusHandler(title, html, finalURL, 200)
}

func flareStatusHandler(title, html, finalURL string, status int) fakeCDPHandler {
	cookies := []map[string]any{
		{"name": "cf_clearance", "value": "token", "domain": ".example.com", "path": "/", "secure": true, "httpOnly": true},
		{"name": "session", "value": "abc", "domain": "example.com", "path": "/"},
		{"name": "other", "value": "x", "domain": "other.test", "path": "/"},
	}
	return func(req fakeCDPRequest) fakeCDPResult {
		switch req.Method {
		case "Target.createBrowserContext":
			return fakeCDPResult{Result: map[string]any{"browserContextId": "ctx-1"}}
		case "Target.createTarget":
			return fakeCDPResult{Result: map[string]any{"targetId": "target-1"}}
		case "Target.attachToTarget":
			return fakeCDPResult{Result: map[string]any{"sessionId": "sess-1"}}
		case "Page.navigate":
			return fakeCDPResult{Events: []fakeCDPEvent{{Method: "Page.loadEventFired", SessionID: "sess-1"}}}
		case "Page.captureScreenshot":
			return fakeCDPResult{Result: map[string]any{"data": "c2hvdA=="}}
		case "Storage.getCookies":
			return fakeCDPResult{Result: map[string]any{"cookies": cookies}}
		case "Runtime.evaluate":
			expr, _ := paramsMap(req.Params)["expression"].(string)
			switch {
			case strings.Contains(expr, "performance.getEntriesByType"):
				if strings.Contains(expr, "outerHTML") {
					return fakeCDPResult{Result: evalResponse(map[string]any{"title": title, "html": html, "status": status})}
				}
				return fakeCDPResult{Result: evalResponse(status)}
			case expr == "document.title":
				return fakeCDPResult{Result: evalResponse(title)}
			case strings.Contains(expr, "outerHTML"):
				return fakeCDPResult{Result: evalResponse(html)}
			case expr == "location.href":
				return fakeCDPResult{Result: evalResponse(finalURL)}
			case expr == "navigator.userAgent":
				return fakeCDPResult{Result: evalResponse("FlareUA/1.0")}
			case expr == "document.readyState":
				return fakeCDPResult{Result: evalResponse("complete")}
			}
		}
		return fakeCDPResult{}
	}
}

func startFlareFakeBypasser(t *testing.T, cfg Config, handler fakeCDPHandler) *CFBypasser {
	t.Helper()
	if cfg.CacheFile == "" {
		cfg.CacheFile = filepath.Join(t.TempDir(), "cache.json")
	}
	cfg.BrowserCount = 1
	cfg.Logger = slog.New(slog.NewTextHandler(io.Discard, nil))
	var launches atomic.Int32
	b, err := NewCFBypasser(cfg, WithBackoff(time.Hour), WithLauncher(func(context.Context) (*Browser, error) {
		if launches.Add(1) == 1 {
			br, _ := newFakeCDPBrowser(t, handler)
			return br, nil
		}
		return nil, errors.New("no more test browsers")
	}))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(b.Cleanup)
	if err := b.Start(context.Background()); err != nil {
		t.Fatal(err)
	}
	return b
}

func TestFlareRequestBrowserPathAndCache(t *testing.T) {
	html := "<html><head><title>Example Domain</title></head><body>ok</body></html>"
	cfg := DefaultConfig()
	cfg.CacheEnabled = true
	cfg.CookieTTL = time.Minute
	cfg.ChallengePoll = 5 * time.Millisecond
	cfg.ClickCooldown = 5 * time.Millisecond
	b := startFlareFakeBypasser(t, cfg, flareSuccessHandler("Example Domain", html, "https://example.com/final"))
	ctx := context.Background()
	opts := FlareRequestOptions{
		URL: "https://example.com/page", Method: "GET", MaxTimeout: 5 * time.Second,
		Cookies: []CookieInfo{{Name: "extra", Value: "1"}}, SessionCookies: []CookieInfo{{Name: "session", Value: "existing", Domain: ".example.com", Path: "/"}},
		DisableMedia: true, ReturnScreenshot: true,
	}
	res, err := b.FlareRequest(ctx, opts)
	if err != nil || res == nil {
		t.Fatalf("FlareRequest browser path = %+v err=%v", res, err)
	}
	if res.URL != "https://example.com/final" || res.StatusCode != 200 || res.HTML != html || res.UserAgent != "FlareUA/1.0" || res.Screenshot != "c2hvdA==" || res.ChallengeSolved {
		t.Fatalf("unexpected FlareRequest result: %+v", res)
	}
	if len(res.Cookies) == 0 || len(res.AllCookies) < 3 {
		t.Fatalf("cookie details missing: cookies=%+v all=%+v", res.Cookies, res.AllCookies)
	}
	if b.Cache.Len() == 0 {
		t.Fatal("successful GET FlareRequest should cache cookies")
	}
	// Second call without cookies/screenshot uses the cached response fast path.
	res2, err := b.FlareRequest(ctx, FlareRequestOptions{URL: opts.URL, Method: "GET", MaxTimeout: 5 * time.Second})
	if err != nil || res2 == nil || res2.URL != "https://example.com/final" || res2.HTML != html || res2.UserAgent != "FlareUA/1.0" {
		t.Fatalf("FlareRequest cached response = %+v err=%v", res2, err)
	}
	// ReturnOnlyCookies from response cache blanks HTML but keeps cookie metadata.
	res3, err := b.FlareRequest(ctx, FlareRequestOptions{URL: opts.URL, Method: "GET", MaxTimeout: 5 * time.Second, ReturnOnlyCookies: true})
	if err != nil || res3 == nil || res3.HTML != "" || len(res3.Cookies) == 0 {
		t.Fatalf("FlareRequest returnOnlyCookies = %+v err=%v", res3, err)
	}
}

func TestFlareRequestDoesNotCache521(t *testing.T) {
	html := `<html><head><title>example.com | 521: Web server is down</title></head><body><div id="cf-error-details"><h1>Web server is down</h1><p>The web server is not returning a connection.</p></div></body></html>`
	cfg := DefaultConfig()
	cfg.CacheEnabled = true
	cfg.CacheFile = filepath.Join(t.TempDir(), "cache.json")
	cfg.CookieTTL = time.Minute
	cfg.ChallengePoll = 5 * time.Millisecond
	cfg.ClickCooldown = 5 * time.Millisecond
	b := startFlareFakeBypasser(t, cfg, flareStatusHandler("example.com | 521: Web server is down", html, "https://example.com/", 521))
	res, err := b.FlareRequest(context.Background(), FlareRequestOptions{
		URL: "https://example.com/", Method: "GET", MaxTimeout: 5 * time.Second,
	})
	if err != nil || res == nil {
		t.Fatalf("521 FlareRequest = %+v err=%v", res, err)
	}
	if res.StatusCode != 521 || res.HTML != html || res.ChallengeSolved {
		t.Fatalf("unexpected 521 FlareRequest result: %+v", res)
	}
	if b.Cache.Len() != 0 {
		t.Fatalf("521 FlareRequest wrote cookie cache entries: %d", b.Cache.Len())
	}
	if b.responses != nil && b.responses.Len() != 0 {
		t.Fatalf("521 FlareRequest wrote response cache entries: %d", b.responses.Len())
	}
}

func TestFlareRequestErrorScenarios(t *testing.T) {
	t.Run("blocked page", func(t *testing.T) {
		cfg := DefaultConfig()
		cfg.CacheEnabled = false
		b := startFlareFakeBypasser(t, cfg, flareSuccessHandler("Access Denied | example", "<html>blocked</html>", "https://example.com/"))
		_, err := b.FlareRequest(context.Background(), FlareRequestOptions{URL: "https://example.com/", MaxTimeout: time.Second})
		if !errors.Is(err, errFlareBlocked) {
			t.Fatalf("blocked error = %v", err)
		}
	})
	t.Run("body hard block fails fast", func(t *testing.T) {
		cfg := DefaultConfig()
		cfg.CacheEnabled = false
		cfg.ChallengeTimeout = 5 * time.Second
		handler := flareSuccessHandler("Example Domain", `<html><body><div id="cf-error-details">Sorry, you have been blocked. You are unable to access example.com</div></body></html>`, "https://example.com/")
		b := startFlareFakeBypasser(t, cfg, handler)
		start := time.Now()
		_, err := b.FlareRequest(context.Background(), FlareRequestOptions{URL: "https://example.com/", MaxTimeout: 5 * time.Second})
		if !errors.Is(err, errFlareBlocked) {
			t.Fatalf("body hard block error = %v", err)
		}
		if time.Since(start) > time.Second {
			t.Fatalf("hard block did not fail fast: %v", time.Since(start))
		}
		b2 := startFlareFakeBypasser(t, cfg, handler)
		start = time.Now()
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		if data, err := b2.GetOrGenerateCookies(ctx, "https://example.com/", "", true); !errors.Is(err, errFlareBlocked) || data != nil {
			t.Fatalf("bypasser hard block result data=%+v err=%v", data, err)
		}
		if time.Since(start) > time.Second {
			t.Fatalf("bypasser hard block did not fail fast: %v", time.Since(start))
		}
	})
	t.Run("navigation error", func(t *testing.T) {
		cfg := DefaultConfig()
		cfg.CacheEnabled = false
		handler := func(req fakeCDPRequest) fakeCDPResult {
			if req.Method == "Page.navigate" {
				return fakeCDPResult{Result: map[string]any{"errorText": "net::ERR_CONNECTION_REFUSED extra"}}
			}
			return fakeCDPResult{}
		}
		b := startFlareFakeBypasser(t, cfg, handler)
		_, err := b.FlareRequest(context.Background(), FlareRequestOptions{URL: "https://example.com/", MaxTimeout: time.Second})
		if err == nil || err.Error() != "Message: unknown error: net::ERR_CONNECTION_REFUSED" {
			t.Fatalf("navigation error = %v", err)
		}
	})
	t.Run("challenge timeout", func(t *testing.T) {
		cfg := DefaultConfig()
		cfg.CacheEnabled = false
		cfg.ChallengePoll = 5 * time.Millisecond
		cfg.ClickCooldown = 5 * time.Millisecond
		handler := flareSuccessHandler("Just a moment...", `<html><script>window._cf_chl_opt={}</script></html>`, "https://example.com/")
		base := handler
		handler = func(req fakeCDPRequest) fakeCDPResult {
			if req.Method == "DOM.getDocument" {
				return fakeCDPResult{Result: map[string]any{"root": map[string]any{"nodeId": 1, "nodeName": "HTML"}}}
			}
			return base(req)
		}
		b := startFlareFakeBypasser(t, cfg, handler)
		_, err := b.FlareRequest(context.Background(), FlareRequestOptions{URL: "https://example.com/", MaxTimeout: 80 * time.Millisecond})
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("challenge timeout error = %v", err)
		}
	})
	t.Run("invalid proxy and pool errors", func(t *testing.T) {
		cfg := DefaultConfig()
		cfg.CacheEnabled = false
		cfg.CacheFile = filepath.Join(t.TempDir(), "cache.json")
		cfg.Logger = slog.New(slog.NewTextHandler(io.Discard, nil))
		unstarted, err := NewCFBypasser(cfg)
		if err != nil {
			t.Fatal(err)
		}
		defer unstarted.Cleanup()
		if _, err := unstarted.FlareRequest(context.Background(), FlareRequestOptions{URL: "https://example.com/", Proxy: "ftp://bad", MaxTimeout: time.Second}); err == nil {
			t.Fatal("invalid proxy should fail")
		}
		if _, err := unstarted.FlareRequest(context.Background(), FlareRequestOptions{URL: "https://example.com/", MaxTimeout: time.Second}); err == nil || !strings.Contains(err.Error(), "not running") {
			t.Fatalf("unstarted pool error = %v", err)
		}
	})
}

func TestFlarePageHelpers(t *testing.T) {
	ctx := context.Background()
	for _, tc := range []struct {
		title string
		html  string
		want  bool
	}{
		{"Access Denied", "<html>blocked</html>", true},
		{"attention required! | cloudflare", "<html>blocked</html>", true},
		{"Example Domain", "<html>ok</html>", false},
		{"", "<html>Sorry, you have been blocked</html>", true},
		{"Attention Required! | Cloudflare", `<html><script src="/cdn-cgi/challenge-platform/h/g/orchestrate/chl_page/v1"></script></html>`, false},
	} {
		title, html := tc.title, tc.html
		_, _, p, _ := newFakeCDPPage(t, func(req fakeCDPRequest) fakeCDPResult {
			if req.Method != "Runtime.evaluate" {
				return fakeCDPResult{}
			}
			expr, _ := paramsMap(req.Params)["expression"].(string)
			if strings.Contains(expr, "performance.getEntriesByType") {
				if strings.Contains(expr, "outerHTML") {
					return fakeCDPResult{Result: evalResponse(map[string]any{"title": title, "html": html, "status": 200})}
				}
				return fakeCDPResult{Result: evalResponse(200)}
			}
			if expr == "document.title" {
				return fakeCDPResult{Result: evalResponse(title)}
			}
			return fakeCDPResult{}
		})
		if got := flarePageBlocked(ctx, p); got != tc.want {
			t.Errorf("flarePageBlocked(%q, %q) = %v, want %v", tc.title, tc.html, got, tc.want)
		}
	}

	var calls []string
	_, _, p, srv := newFakeCDPPage(t, func(req fakeCDPRequest) fakeCDPResult {
		calls = append(calls, req.Method)
		return fakeCDPResult{}
	})
	blockFlareMedia(ctx, p)
	if !containsString(calls, "Network.enable") || !containsString(calls, "Network.setBlockedURLs") {
		t.Fatalf("blockFlareMedia calls = %v", calls)
	}
	foundURLs := false
	for _, rec := range srv.recorded() {
		if rec.Method == "Network.setBlockedURLs" {
			urls, _ := paramsMap(rec.Params)["urls"].([]any)
			if len(urls) == 0 {
				t.Fatal("no blocked URLs supplied")
			}
			for _, u := range urls {
				if u == "*.png" || u == "*.PNG" {
					foundURLs = true
				}
			}
		}
	}
	if !foundURLs {
		t.Fatal("blockFlareMedia missing image extensions")
	}

	// waitForFlareTarget: data/about:blank resolves after several polls.
	var hits atomic.Int32
	_, _, pWait, _ := newFakeCDPPage(t, func(req fakeCDPRequest) fakeCDPResult {
		n := hits.Add(1)
		switch n {
		case 1:
			return fakeCDPResult{Result: evalResponse("about:blank")}
		case 2:
			return fakeCDPResult{Result: evalResponse("data:text/html,x")}
		default:
			return fakeCDPResult{Result: evalResponse("https://example.com/final")}
		}
	})
	if err := waitForFlareTarget(ctx, pWait); err != nil {
		t.Fatalf("waitForFlareTarget success = %v", err)
	}
	_, _, pErr, _ := newFakeCDPPage(t, func(req fakeCDPRequest) fakeCDPResult {
		return fakeCDPResult{Result: evalResponse("chrome-error://chromewebdata/")}
	})
	if err := waitForFlareTarget(ctx, pErr); err == nil || !strings.Contains(err.Error(), "chrome-error://") {
		t.Fatalf("waitForFlareTarget chrome error = %v", err)
	}
	_, _, pBlank, _ := newFakeCDPPage(t, func(req fakeCDPRequest) fakeCDPResult {
		return fakeCDPResult{Result: evalResponse("about:blank")}
	})
	canceled, cancel := context.WithCancel(ctx)
	cancel()
	if err := waitForFlareTarget(canceled, pBlank); !errors.Is(err, context.Canceled) {
		t.Fatalf("waitForFlareTarget canceled = %v", err)
	}

	synctest.Test(t, func(t *testing.T) {
		if err := flareWait(t.Context(), 0); err != nil {
			t.Fatalf("flareWait 0 = %v", err)
		}
		if err := flareWait(t.Context(), 3); err != nil {
			t.Fatalf("flareWait 3s = %v", err)
		}
	})
	if err := flareWait(canceled, 5); !errors.Is(err, context.Canceled) {
		t.Fatalf("flareWait canceled = %v", err)
	}
	deadlineCtx, dcancel := context.WithTimeout(ctx, time.Millisecond)
	defer dcancel()
	time.Sleep(2 * time.Millisecond)
	if err := flareWait(deadlineCtx, 5); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("flareWait deadline = %v", err)
	}
}

func TestFlareCookieAndURLHelpers(t *testing.T) {
	if err := flareNavigationError(nil); err != nil {
		t.Fatal(err)
	}
	if err := flareNavigationError(errors.New("chrome-error://chromewebdata/")); err == nil || err.Error() != "Message: unknown error: net::ERR_FAILED" {
		t.Fatalf("chrome error = %v", err)
	}
	plain := errors.New("plain failure")
	if got := flareNavigationError(plain); got != plain {
		t.Fatalf("plain navigation error changed: %v", got)
	}
	if proxy, err := flareProxyURL(nil); proxy != "" || err != nil {
		t.Fatalf("nil proxy = %q %v", proxy, err)
	}
	if proxy, err := flareProxyURL(&FlareProxy{URL: "  "}); proxy != "" || err != nil {
		t.Fatalf("blank proxy = %q %v", proxy, err)
	}
	if _, err := flareProxyURL(&FlareProxy{Username: "u"}); err == nil {
		t.Fatal("username without url should fail")
	}
	if _, err := flareProxyURL(&FlareProxy{URL: "ftp://host"}); err == nil {
		t.Fatal("unsupported proxy scheme should fail")
	}
	if got, err := flareProxyURL(&FlareProxy{URL: "http://host:8080", Username: "u", Password: "p"}); err != nil || got != "http://u:p@host:8080" {
		t.Fatalf("proxy with creds = %q %v", got, err)
	}
	if got, err := flareProxyURL(&FlareProxy{URL: "http://host:8080", Password: "p"}); err != nil || !strings.Contains(got, "p@host") {
		t.Fatalf("proxy password only = %q %v", got, err)
	}

	if got := flareCookieMap([]CookieInfo{{Name: "a", Value: "1"}, {Name: "", Value: "x"}, {Name: "b", Value: "2"}}); len(got) != 2 || got["a"] != "1" || got["b"] != "2" {
		t.Fatalf("flareCookieMap = %v", got)
	}
	previous := []CookieInfo{
		{Name: "a", Value: "old", Domain: ".example.com", Path: "/", Secure: true},
		{Name: "a", Value: "duplicate", Domain: "dup", Path: "/"},
		{Name: "drop", Value: "x", Domain: "drop", Path: "/"},
	}
	cookies := map[string]string{"a": "new", "b": "2", "c": "3"}
	merged := mergeCookieDetails(previous, cookies, "https://sub.example.com/path")
	if len(merged) != 3 || merged[0].Name != "a" || merged[0].Value != "new" || merged[0].Secure != true || merged[0].Domain != ".example.com" {
		t.Fatalf("mergeCookieDetails preserve/update = %+v", merged)
	}
	if merged[1].Name != "b" || merged[1].Domain != "sub.example.com" || merged[1].Path != "/" || merged[2].Name != "c" {
		t.Fatalf("mergeCookieDetails new cookies = %+v", merged)
	}
	mergedBad := mergeCookieDetails(nil, map[string]string{"x": "1"}, "://bad")
	if len(mergedBad) != 1 || mergedBad[0].Domain != "" {
		t.Fatalf("mergeCookieDetails invalid URL = %+v", mergedBad)
	}
	if !sameCookieMap(map[string]string{}, map[string]string{}) || !sameCookieMap(map[string]string{"a": "1"}, map[string]string{"a": "1"}) || sameCookieMap(map[string]string{"a": "1"}, map[string]string{"a": "2"}) || sameCookieMap(map[string]string{"a": "1"}, map[string]string{}) {
		t.Fatal("sameCookieMap mismatch")
	}
	preserved := preserveCookieDetails(
		[]CookieInfo{{Name: "a", Value: "old", Domain: ".example.com"}, {Name: "keep", Value: "v", Domain: ".example.com"}, {Name: "a", Value: "dup"}},
		map[string]string{"a": "new", "b": "2"}, "https://example.com/",
	)
	byName := map[string]CookieInfo{}
	for _, c := range preserved {
		byName[c.Name] = c
	}
	if len(preserved) != 3 || byName["a"].Value != "new" || byName["keep"].Value != "v" || byName["b"].Value != "2" || byName["b"].Domain != "example.com" {
		t.Fatalf("preserveCookieDetails = %+v", preserved)
	}
	appended := appendMissingCookieDetails(nil, map[string]bool{"seen": true}, map[string]string{"seen": "1", "new": "2"}, "://bad")
	if len(appended) != 1 || appended[0].Name != "new" || appended[0].Domain != "" {
		t.Fatalf("appendMissingCookieDetails = %+v", appended)
	}

	sessionCookies := []CookieInfo{
		{Name: "domain", Domain: ".example.com", Path: "/"},
		{Name: "host", Domain: "example.com", Path: "/private"},
		{Name: "secure", Domain: ".example.com", Path: "/", Secure: true},
		{Name: "other", Domain: "other.test", Path: "/"},
		{Name: "anydomain", Domain: "", Path: ""},
	}
	filtered := flareSessionCookiesForURL(sessionCookies, "https://sub.example.com/private/page")
	names := map[string]bool{}
	for _, c := range filtered {
		names[c.Name] = true
	}
	if !names["domain"] || !names["host"] || !names["secure"] || !names["anydomain"] || names["other"] {
		t.Fatalf("flareSessionCookiesForURL = %+v", filtered)
	}
	if got := flareSessionCookiesForURL(sessionCookies, "://bad"); got != nil {
		t.Fatalf("invalid URL session cookies = %+v", got)
	}
	httpFiltered := flareSessionCookiesForURL(sessionCookies, "http://sub.example.com/")
	for _, c := range httpFiltered {
		if c.Name == "secure" {
			t.Fatalf("secure cookies leaked to http: %+v", httpFiltered)
		}
	}
}
