package goandbypasscloudflare

import (
	"context"
	"errors"
	"io"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	fhttp "github.com/bogdanfinn/fhttp"
)

type fakeDoer struct {
	do     func(req *fhttp.Request) (*fhttp.Response, error)
	closed atomic.Int32
}

func (d *fakeDoer) Do(req *fhttp.Request) (*fhttp.Response, error) {
	return d.do(req)
}
func (d *fakeDoer) Close() {
	d.closed.Add(1)
}

func newFakeMirror(t *testing.T, cfg Config, b BypassService, factory func(proxy string) (mirrorDoer, error)) *RequestMirror {
	t.Helper()
	m := NewRequestMirror(cfg, b)
	if factory != nil {
		m.factory = factory
	}
	return m
}

func testMirrorCfg() Config {
	cfg := DefaultConfig()
	cfg.MirrorRetryDelay = time.Millisecond
	cfg.MirrorTimeout = time.Second
	return cfg
}

func TestMergeCookies(t *testing.T) {
	cases := []struct {
		incoming string
		cf       map[string]string
		want     string
	}{
		{"", map[string]string{}, ""},
		{"", map[string]string{"cf_clearance": "cf"}, "cf_clearance=cf"},
		{"a=1; b=2", map[string]string{"cf_clearance": "cf"}, "a=1; b=2; cf_clearance=cf"},
		{"a=1; cf_clearance=old; b=2", map[string]string{"cf_clearance": "new"}, "a=1; cf_clearance=new; b=2"},
		{"a=1; a=2; =bad; novalue", map[string]string{"__cf_bm": "bm", "cf_clearance": "cf"}, "a=2; =bad; __cf_bm=bm; cf_clearance=cf"},
		{"token=a=b", map[string]string{}, "token=a=b"},
	}
	for _, tc := range cases {
		if got := MergeCookies(tc.incoming, tc.cf); got != tc.want {
			t.Errorf("MergeCookies(%q, %v) = %q, want %q", tc.incoming, tc.cf, got, tc.want)
		}
	}
}

func TestBuildTargetURL(t *testing.T) {
	cases := []struct {
		host, path, query, want string
	}{
		{"example.com", "/a/b", "x=1", "https://example.com/a/b?x=1"},
		{"example.com", "a", "", "https://example.com/a"},
		{"example.com", "", "", "https://example.com/"},
		{"example.com:8443", "//evil.com/path", "a=b", "https://example.com:8443/evil.com/path?a=b"},
		{"http://example.com", "/p", "", "http://example.com/p"},
		{"https://example.com/base", "/p", "q=1", "https://example.com/p?q=1"},
	}
	for _, tc := range cases {
		if got := BuildTargetURL(tc.host, tc.path, tc.query); got != tc.want {
			t.Errorf("BuildTargetURL(%q,%q,%q) = %q, want %q", tc.host, tc.path, tc.query, got, tc.want)
		}
	}
}

func TestPrepareMirrorHeaders(t *testing.T) {
	headers := http.Header{
		"X-Hostname":      {"example.com"},
		"X-Proxy":         {"http://proxy"},
		"X-Bypass-Cache":  {"true"},
		"X-Auth-Token":    {"secret"},
		"Host":            {"client.local"},
		"User-Agent":      {"client-ua"},
		"Cookie":          {"a=1; cf_clearance=old"},
		"X-Custom":        {"keep"},
		"Accept-Language": {"fr-FR"},
	}
	cf := &BrowserData{UserAgent: "BrowserUA", Cookies: map[string]string{"cf_clearance": "new", "session": "s"}}
	out := prepareMirrorHeaders(headers, cf, "en-US")
	for _, gone := range []string{"X-Hostname", "X-Proxy", "X-Bypass-Cache", "X-Auth-Token", "Host"} {
		if _, ok := out[gone]; ok {
			t.Errorf("header %s should be stripped", gone)
		}
	}
	if out.Get("User-Agent") != "BrowserUA" {
		t.Errorf("user-agent = %q", out.Get("User-Agent"))
	}
	if out.Get("Cookie") != "a=1; cf_clearance=new; session=s" {
		t.Errorf("cookie = %q", out.Get("Cookie"))
	}
	if out.Get("X-Custom") != "keep" || out.Get("Accept-Language") != "fr-FR" {
		t.Errorf("client headers lost: %v", out)
	}
	if out.Get("Accept") == "" || out.Get("Upgrade-Insecure-Requests") != "1" || out.Get("Cache-Control") != "max-age=0" {
		t.Errorf("chrome headers missing: %v", out)
	}
	if strings.Contains(strings.ToLower(out.Get("Accept-Language")), "q=") {
		t.Errorf("locale header unexpectedly has weights")
	}

	empty := PrepareMirrorHeaders(nil, &BrowserData{UserAgent: "UA", Cookies: map[string]string{}})
	if v, ok := empty["Cookie"]; !ok || len(v) != 1 || v[0] != "" {
		t.Errorf("Cookie should be explicitly empty, got %v", empty["Cookie"])
	}
	if !strings.HasPrefix(empty.Get("Accept-Language"), "en-US") {
		t.Errorf("default locale header = %q", empty.Get("Accept-Language"))
	}
}

func TestSanitizeResponseHeaders(t *testing.T) {
	in := fhttp.Header{
		"Content-Encoding": {"gzip"},
		"Content-Length":   {"1234"},
		"Content-Type":     {"application/json"},
		"X-Multi":          {"a", "b"},
	}
	out := sanitizeResponseHeaders(in, 42)
	if out.Get("Content-Encoding") != "identity" || out.Get("Content-Length") != "42" ||
		out.Get("Content-Type") != "application/json" || len(out.Values("X-Multi")) != 2 {
		t.Fatalf("unexpected rewritten headers: %v", out)
	}
}

func TestMirrorRequestSuccessAndHeaders(t *testing.T) {
	cfg := testMirrorCfg()
	fb := &fakeBypass{cookiesResp: &BrowserData{Cookies: map[string]string{"cf_clearance": "cf"}, UserAgent: "BrowserUA"}}
	doer := &fakeDoer{do: func(req *fhttp.Request) (*fhttp.Response, error) {
		if req.URL.String() != "https://example.com/path?q=1" {
			t.Errorf("unexpected url %s", req.URL.String())
		}
		if req.Method != http.MethodPost {
			t.Errorf("method = %s", req.Method)
		}
		if req.Header.Get("User-Agent") != "BrowserUA" || req.Header.Get("Cookie") != "a=1; cf_clearance=cf" {
			t.Errorf("unexpected headers: %v", req.Header)
		}
		if req.Header.Get("X-Hostname") != "" || req.Header.Get("X-Auth-Token") != "" {
			t.Errorf("control headers leaked: %v", req.Header)
		}
		body, _ := io.ReadAll(req.Body)
		if string(body) != "payload" {
			t.Errorf("body = %q", body)
		}
		return &fhttp.Response{
			StatusCode: 200,
			Header: fhttp.Header{
				"Content-Encoding": {"gzip"},
				"Content-Length":   {"999"},
				"Content-Type":     {"text/plain"},
			},
			Body: io.NopCloser(strings.NewReader("hello")),
		}, nil
	}}
	m := newFakeMirror(t, cfg, fb, func(proxy string) (mirrorDoer, error) { return doer, nil })
	resp, err := m.MirrorRequest(context.Background(), MirrorInput{
		Method: "POST", Hostname: "example.com", Path: "/path", QueryString: "q=1",
		Headers: http.Header{"Cookie": {"a=1"}, "X-Auth-Token": {"secret"}},
		Body:    []byte("payload"),
	})
	if err != nil {
		t.Fatal(err)
	}
	if resp.StatusCode != 200 || string(resp.Body) != "hello" {
		t.Fatalf("unexpected response: %+v", resp)
	}
	if resp.Headers.Get("Content-Encoding") != "identity" || resp.Headers.Get("Content-Length") != "5" {
		t.Fatalf("unexpected rewritten headers: %v", resp.Headers)
	}
	if doer.closed.Load() != 1 {
		t.Fatalf("cache-disabled mirror must close fresh session, closed=%d", doer.closed.Load())
	}
}

func TestMirrorReusesAndEvictsSessions(t *testing.T) {
	cfg := testMirrorCfg()
	cfg.CacheEnabled = true
	cfg.MaxSessions = 2
	fb := &fakeBypass{enabled: true, cookiesResp: &BrowserData{Cookies: map[string]string{"cf_clearance": "cf"}, UserAgent: "UA"}}
	var mu sync.Mutex
	created := []*fakeDoer{}
	factory := func(proxy string) (mirrorDoer, error) {
		d := &fakeDoer{do: func(req *fhttp.Request) (*fhttp.Response, error) {
			return &fhttp.Response{StatusCode: 200, Header: fhttp.Header{}, Body: io.NopCloser(strings.NewReader("ok"))}, nil
		}}
		mu.Lock()
		created = append(created, d)
		mu.Unlock()
		return d, nil
	}
	m := newFakeMirror(t, cfg, fb, factory)
	call := func(host, proxy string) {
		if _, err := m.MirrorRequest(context.Background(), MirrorInput{Hostname: host, Path: "/", Proxy: proxy}); err != nil {
			t.Fatal(err)
		}
	}
	call("a.com", "")
	call("a.com", "")
	if len(created) != 1 || m.SessionCount() != 1 {
		t.Fatalf("expected one reused session, created=%d count=%d", len(created), m.SessionCount())
	}
	if created[0].closed.Load() != 0 {
		t.Fatal("reused session closed early")
	}
	call("b.com", "")
	call("a.com", "") // refresh a.com recency
	call("c.com", "") // evicts b.com
	if m.SessionCount() != 2 || len(created) != 3 {
		t.Fatalf("expected 2 sessions after eviction, count=%d created=%d", m.SessionCount(), len(created))
	}
	deadline := time.Now().Add(time.Second)
	for created[1].closed.Load() == 0 && time.Now().Before(deadline) {
		time.Sleep(time.Millisecond)
	}
	if created[1].closed.Load() != 1 {
		t.Fatal("oldest session b.com should have been closed")
	}
	if created[0].closed.Load() != 0 || created[2].closed.Load() != 0 {
		t.Fatal("recent sessions should stay open")
	}
	// Same hostname with a different proxy is a different session key.
	call("a.com", "http://proxy:8080")
	if len(created) != 4 {
		t.Fatal("proxy should be part of session key")
	}
	m.Cleanup()
	if m.SessionCount() != 0 {
		t.Fatal("cleanup should clear sessions")
	}
	for _, d := range created[1:] {
		if d.closed.Load() != 1 {
			t.Fatalf("cleanup should close each session once, got %d", d.closed.Load())
		}
	}
}

func TestMirrorRetries(t *testing.T) {
	cfg := testMirrorCfg()
	cfg.MirrorMaxRetries = 2

	t.Run("runtime errors retried then succeed", func(t *testing.T) {
		fb := &fakeBypass{cookiesResp: &BrowserData{Cookies: map[string]string{"cf_clearance": "cf"}, UserAgent: "UA"}}
		attempts := 0
		doer := &fakeDoer{do: func(req *fhttp.Request) (*fhttp.Response, error) {
			attempts++
			if attempts < 3 {
				return nil, errors.New("network blip")
			}
			return &fhttp.Response{StatusCode: 200, Header: fhttp.Header{}, Body: io.NopCloser(strings.NewReader("ok"))}, nil
		}}
		m := newFakeMirror(t, cfg, fb, func(string) (mirrorDoer, error) { return doer, nil })
		resp, err := m.MirrorRequest(context.Background(), MirrorInput{Hostname: "example.com", Path: "/"})
		if err != nil || resp.StatusCode != 200 || attempts != 3 {
			t.Fatalf("expected success on third attempt, err=%v attempts=%d", err, attempts)
		}
	})

	t.Run("runtime errors exhausted", func(t *testing.T) {
		fb := &fakeBypass{cookiesResp: &BrowserData{Cookies: map[string]string{"cf_clearance": "cf"}, UserAgent: "UA"}}
		attempts := 0
		doer := &fakeDoer{do: func(req *fhttp.Request) (*fhttp.Response, error) {
			attempts++
			return nil, errors.New("boom")
		}}
		m := newFakeMirror(t, cfg, fb, func(string) (mirrorDoer, error) { return doer, nil })
		_, err := m.MirrorRequest(context.Background(), MirrorInput{Hostname: "example.com", Path: "/"})
		if err == nil || attempts != 3 {
			t.Fatalf("expected 3 attempts and error, attempts=%d err=%v", attempts, err)
		}
	})

	t.Run("deterministic errors are not retried", func(t *testing.T) {
		fb := &fakeBypass{cookiesResp: &BrowserData{Cookies: map[string]string{"cf_clearance": "cf"}, UserAgent: "UA"}}
		attempts := 0
		doer := &fakeDoer{do: func(req *fhttp.Request) (*fhttp.Response, error) {
			attempts++
			return nil, &DeterministicError{Err: errors.New("bad request")}
		}}
		m := newFakeMirror(t, cfg, fb, func(string) (mirrorDoer, error) { return doer, nil })
		_, err := m.MirrorRequest(context.Background(), MirrorInput{Hostname: "example.com", Path: "/"})
		if err == nil || attempts != 1 {
			t.Fatalf("deterministic error retried: attempts=%d err=%v", attempts, err)
		}
	})

	t.Run("deterministic cookie errors are not retried", func(t *testing.T) {
		fb := &fakeBypass{err: &DeterministicError{Err: errors.New("bad url")}}
		calls := 0
		m := newFakeMirror(t, cfg, fb, func(string) (mirrorDoer, error) {
			calls++
			return &fakeDoer{}, nil
		})
		_, err := m.MirrorRequest(context.Background(), MirrorInput{Hostname: "example.com", Path: "/"})
		if err == nil || calls != 0 || fb.calls != 1 {
			t.Fatalf("expected one bypass attempt without session creation; calls=%d fcalls=%d err=%v", calls, fb.calls, err)
		}
	})

	t.Run("403 invalidates cache and retries", func(t *testing.T) {
		fb := &fakeBypass{cookiesResp: &BrowserData{Cookies: map[string]string{"cf_clearance": "cf"}, UserAgent: "UA"}}
		attempts := 0
		doer := &fakeDoer{do: func(req *fhttp.Request) (*fhttp.Response, error) {
			attempts++
			code := 403
			if attempts == 3 {
				code = 200
			}
			return &fhttp.Response{StatusCode: code, Header: fhttp.Header{}, Body: io.NopCloser(strings.NewReader("body"))}, nil
		}}
		m := newFakeMirror(t, cfg, fb, func(string) (mirrorDoer, error) { return doer, nil })
		resp, err := m.MirrorRequest(context.Background(), MirrorInput{Hostname: "example.com", Path: "/p", MaxRetries: intPtr(2)})
		if err != nil || resp.StatusCode != 200 || attempts != 3 {
			t.Fatalf("expected success after 403 retries, err=%v attempts=%d", err, attempts)
		}
		if len(fb.invalidated) != 2 || fb.invalidated[0] != "https://example.com/p" {
			t.Fatalf("unexpected invalidations: %v", fb.invalidated)
		}
	})

	t.Run("final 403 returned", func(t *testing.T) {
		fb := &fakeBypass{cookiesResp: &BrowserData{Cookies: map[string]string{"cf_clearance": "cf"}, UserAgent: "UA"}}
		attempts := 0
		doer := &fakeDoer{do: func(req *fhttp.Request) (*fhttp.Response, error) {
			attempts++
			return &fhttp.Response{StatusCode: 403, Header: fhttp.Header{}, Body: io.NopCloser(strings.NewReader("denied"))}, nil
		}}
		m := newFakeMirror(t, cfg, fb, func(string) (mirrorDoer, error) { return doer, nil })
		resp, err := m.MirrorRequest(context.Background(), MirrorInput{Hostname: "example.com", Path: "/", MaxRetries: intPtr(1)})
		if err != nil || resp.StatusCode != 403 || attempts != 2 {
			t.Fatalf("expected final 403, err=%v attempts=%d", err, attempts)
		}
	})

	t.Run("bypass cache invalidates before fetching cookies", func(t *testing.T) {
		fb := &fakeBypass{cookiesResp: &BrowserData{Cookies: map[string]string{"cf_clearance": "cf"}, UserAgent: "UA"}}
		doer := &fakeDoer{do: func(req *fhttp.Request) (*fhttp.Response, error) {
			return &fhttp.Response{StatusCode: 200, Header: fhttp.Header{}, Body: io.NopCloser(strings.NewReader("ok"))}, nil
		}}
		m := newFakeMirror(t, cfg, fb, func(string) (mirrorDoer, error) { return doer, nil })
		_, err := m.MirrorRequest(context.Background(), MirrorInput{Hostname: "example.com", Path: "/x", BypassCache: true})
		if err != nil || len(fb.invalidated) != 1 || fb.invalidated[0] != "https://example.com/x" {
			t.Fatalf("bypass cache did not invalidate: %v err=%v", fb.invalidated, err)
		}
	})
}
