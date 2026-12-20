package goandbypasscloudflare

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strings"
	"testing"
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
	fm := &fakeMirror{resp: &MirrorResponse{StatusCode: 201, Headers: http.Header{"X-Upstream": []string{"yes"}}, Body: []byte("mirrored")}}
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
