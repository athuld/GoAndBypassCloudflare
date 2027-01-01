package goandbypasscloudflare

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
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
	out := prepareMirrorHeaders(headers, cf, "en-US", true)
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
	if out.Get("Accept") == "" || out.Get("Upgrade-Insecure-Requests") != "1" {
		t.Errorf("browser headers missing: %v", out)
	}
	if v := out.Get("Cache-Control"); v != "" {
		t.Errorf("Cache-Control = %q; browsers send it only on a reload", v)
	}
	if strings.Contains(strings.ToLower(out.Get("Accept-Language")), "q=") {
		t.Errorf("locale header unexpectedly has weights")
	}

	// The Chrome profile adds the solving browser's client hints, and leaves
	// them out when the browser had none.
	hints := &ClientHints{Brands: `"Chromium";v="159", "Not/A)Brand";v="8"`, Mobile: "?0", Platform: `"Linux"`}
	withHints := prepareMirrorHeaders(nil, &BrowserData{UserAgent: "UA", ClientHints: hints}, "en-US", true, "chrome-latest")
	for name, want := range map[string]string{"Sec-Ch-Ua": hints.Brands, "Sec-Ch-Ua-Mobile": "?0", "Sec-Ch-Ua-Platform": `"Linux"`} {
		if v := withHints.Get(name); v != want {
			t.Errorf("chrome mirror %s = %q, want %q", name, v, want)
		}
	}
	noHints := prepareMirrorHeaders(nil, &BrowserData{UserAgent: "UA"}, "en-US", true, "chrome-latest")
	insecure := prepareMirrorHeaders(nil, &BrowserData{UserAgent: "UA", ClientHints: hints}, "en-US", false, "chrome-latest")
	for _, name := range []string{"Sec-Ch-Ua", "Sec-Ch-Ua-Mobile", "Sec-Ch-Ua-Platform"} {
		if _, ok := noHints[name]; ok {
			t.Errorf("chrome mirror without hints sent %s", name)
		}
		if _, ok := insecure[name]; ok {
			t.Errorf("chrome mirror to an insecure origin sent %s", name)
		}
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
	if resp.StatusCode != 200 || resp.Body.String() != "hello" {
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

	t.Run("hard block cookie error fails fast without retry", func(t *testing.T) {
		fb := &fakeBypass{err: errFlareBlocked}
		attempts := 0
		m := newFakeMirror(t, cfg, fb, func(string) (mirrorDoer, error) {
			attempts++
			return &fakeDoer{}, nil
		})
		resp, err := m.MirrorRequest(context.Background(), MirrorInput{Hostname: "example.com", Path: "/"})
		if !errors.Is(err, errFlareBlocked) || resp != nil || fb.calls != 1 || attempts != 0 || len(fb.invalidated) != 1 || fb.invalidated[0] != "https://example.com/" {
			t.Fatalf("hard block cookie error resp=%v err=%v calls=%d factory=%d invalidated=%v", resp, err, fb.calls, attempts, fb.invalidated)
		}
	})

	for _, tc := range []struct {
		name   string
		status int
	}{
		{"hard block 403 response fails fast", 403},
		{"hard block 200 response fails fast", 200},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fb := &fakeBypass{cookiesResp: &BrowserData{Cookies: map[string]string{"cf_clearance": "cf"}, UserAgent: "UA"}}
			attempts := 0
			body := `<html><head><title>Attention Required! | Cloudflare</title></head><body><div id="cf-error-details"><h1>Sorry, you have been blocked</h1><p>You are unable to access supjav.com</p></div></body></html>`
			doer := &fakeDoer{do: func(req *fhttp.Request) (*fhttp.Response, error) {
				attempts++
				return &fhttp.Response{
					StatusCode: tc.status,
					Header:     fhttp.Header{"Content-Type": {"text/html; charset=utf-8"}},
					Body:       io.NopCloser(strings.NewReader(body)),
				}, nil
			}}
			m := newFakeMirror(t, cfg, fb, func(string) (mirrorDoer, error) { return doer, nil })
			resp, err := m.MirrorRequest(context.Background(), MirrorInput{Hostname: "example.com", Path: "/"})
			if !errors.Is(err, errFlareBlocked) || resp != nil || attempts != 1 || len(fb.invalidated) != 1 || fb.invalidated[0] != "https://example.com/" {
				t.Fatalf("hard block response resp=%v err=%v attempts=%d invalidated=%v", resp, err, attempts, fb.invalidated)
			}
		})
	}

	t.Run("403 active challenge is not misclassified as hard block", func(t *testing.T) {
		fb := &fakeBypass{cookiesResp: &BrowserData{Cookies: map[string]string{"cf_clearance": "cf"}, UserAgent: "UA"}}
		attempts := 0
		body := `<html><head><title>Attention Required! | Cloudflare</title><script src="/cdn-cgi/challenge-platform/h/g/orchestrate/chl_page/v1"></script></head><body><div id="turnstile-wrapper"><input name="cf-turnstile-response">Sorry, you have been blocked</div></body></html>`
		doer := &fakeDoer{do: func(req *fhttp.Request) (*fhttp.Response, error) {
			attempts++
			return &fhttp.Response{
				StatusCode: 403,
				Header:     fhttp.Header{"Content-Type": {"text/html; charset=utf-8"}},
				Body:       io.NopCloser(strings.NewReader(body)),
			}, nil
		}}
		m := newFakeMirror(t, cfg, fb, func(string) (mirrorDoer, error) { return doer, nil })
		resp, err := m.MirrorRequest(context.Background(), MirrorInput{Hostname: "example.com", Path: "/"})
		if err != nil || resp == nil || resp.StatusCode != 403 || attempts != 3 || len(fb.invalidated) != 2 {
			t.Fatalf("active challenge 403 resp=%v err=%v attempts=%d invalidated=%v", resp, err, attempts, fb.invalidated)
		}
	})
}

type failingReader struct{}

func (failingReader) Read([]byte) (int, error) { return 0, errors.New("read failed") }

func TestMirrorAdditionalScenarios(t *testing.T) {
	cfg := testMirrorCfg()
	cfg.MirrorMaxRetries = 2

	t.Run("deterministic error wrappers and releasing doer", func(t *testing.T) {
		inner := errors.New("bad input")
		det := &DeterministicError{Err: inner}
		if det.Error() != "bad input" || det.Unwrap() != inner {
			t.Fatalf("DeterministicError = %q unwrap=%v", det.Error(), det.Unwrap())
		}
		released := 0
		base := &fakeDoer{}
		rd := &releasingDoer{mirrorDoer: base, release: func() { released++ }}
		rd.Close()
		if base.closed.Load() != 1 || released != 1 {
			t.Fatalf("releasingDoer Close = closed:%d released:%d", base.closed.Load(), released)
		}
		// safeClose recovers panics and does not propagate them.
		safeClose(panickingDoer{})
	})

	t.Run("missing hostname is deterministic", func(t *testing.T) {
		fb := &fakeBypass{}
		m := newFakeMirror(t, cfg, fb, nil)
		_, err := m.MirrorRequest(context.Background(), MirrorInput{})
		if err == nil || !isDeterministicErr(err) || fb.calls != 0 {
			t.Fatalf("missing hostname err=%v calls=%d", err, fb.calls)
		}
	})

	t.Run("cookie errors retry then fail", func(t *testing.T) {
		fb := &fakeBypass{err: errors.New("temporary cookie failure")}
		m := newFakeMirror(t, cfg, fb, func(string) (mirrorDoer, error) {
			t.Fatal("factory should not be called when cookies fail")
			return nil, nil
		})
		_, err := m.MirrorRequest(context.Background(), MirrorInput{Hostname: "example.com", Path: "/"})
		if err == nil || fb.calls != 3 {
			t.Fatalf("cookie retry err=%v calls=%d", err, fb.calls)
		}
	})

	t.Run("nil cookies retry", func(t *testing.T) {
		fb := &fakeBypass{}
		m := newFakeMirror(t, cfg, fb, func(string) (mirrorDoer, error) {
			t.Fatal("factory should not run for nil cookies")
			return nil, nil
		})
		_, err := m.MirrorRequest(context.Background(), MirrorInput{Hostname: "example.com", Path: "/"})
		if err == nil || !strings.Contains(err.Error(), "Failed to get Cloudflare clearance cookies") || fb.calls != 3 {
			t.Fatalf("nil cookie retry err=%v calls=%d", err, fb.calls)
		}
	})

	t.Run("session factory errors retry", func(t *testing.T) {
		fb := &fakeBypass{cookiesResp: &BrowserData{Cookies: map[string]string{"cf_clearance": "cf"}, UserAgent: "UA"}}
		attempts := 0
		doer := &fakeDoer{do: func(req *fhttp.Request) (*fhttp.Response, error) {
			return &fhttp.Response{StatusCode: 200, Header: fhttp.Header{}, Body: io.NopCloser(strings.NewReader("ok"))}, nil
		}}
		m := newFakeMirror(t, cfg, fb, func(string) (mirrorDoer, error) {
			attempts++
			if attempts < 3 {
				return nil, errors.New("factory failed")
			}
			return doer, nil
		})
		resp, err := m.MirrorRequest(context.Background(), MirrorInput{Hostname: "example.com", Path: "/"})
		if err != nil || resp.StatusCode != 200 || attempts != 3 {
			t.Fatalf("factory retry err=%v attempts=%d", err, attempts)
		}
	})

	t.Run("request construction error is deterministic", func(t *testing.T) {
		fb := &fakeBypass{cookiesResp: &BrowserData{Cookies: map[string]string{"cf_clearance": "cf"}, UserAgent: "UA"}}
		closed := 0
		m := newFakeMirror(t, cfg, fb, func(string) (mirrorDoer, error) {
			d := &fakeDoer{do: func(req *fhttp.Request) (*fhttp.Response, error) {
				t.Fatal("Do should not be called for invalid method")
				return nil, nil
			}}
			return &closeTrackingDoer{fakeDoer: d, onClose: func() { closed++ }}, nil
		})
		_, err := m.MirrorRequest(context.Background(), MirrorInput{Hostname: "example.com", Path: "/", Method: "BAD METHOD"})
		if err == nil || !isDeterministicErr(err) || closed != 1 {
			t.Fatalf("invalid method err=%v closed=%d", err, closed)
		}
	})

	t.Run("response read errors retry then succeed", func(t *testing.T) {
		fb := &fakeBypass{cookiesResp: &BrowserData{Cookies: map[string]string{"cf_clearance": "cf"}, UserAgent: "UA"}}
		attempts := 0
		doer := &fakeDoer{do: func(req *fhttp.Request) (*fhttp.Response, error) {
			attempts++
			if attempts == 1 {
				return &fhttp.Response{StatusCode: 200, Header: fhttp.Header{}, Body: io.NopCloser(failingReader{})}, nil
			}
			return &fhttp.Response{StatusCode: 200, Header: fhttp.Header{}, Body: io.NopCloser(strings.NewReader("ok"))}, nil
		}}
		m := newFakeMirror(t, cfg, fb, func(string) (mirrorDoer, error) { return doer, nil })
		resp, err := m.MirrorRequest(context.Background(), MirrorInput{Hostname: "example.com", Path: "/"})
		if err != nil || resp.StatusCode != 200 || attempts != 2 {
			t.Fatalf("read retry err=%v attempts=%d", err, attempts)
		}
	})

	t.Run("context cancellation stops retry sleep", func(t *testing.T) {
		fb := &fakeBypass{err: errors.New("temporary")}
		cfgSlow := cfg
		cfgSlow.MirrorRetryDelay = time.Second
		m := newFakeMirror(t, cfgSlow, fb, nil)
		ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
		defer cancel()
		start := time.Now()
		_, err := m.MirrorRequest(ctx, MirrorInput{Hostname: "example.com", Path: "/"})
		if err == nil || time.Since(start) > 500*time.Millisecond {
			t.Fatalf("canceled retry err=%v duration=%v", err, time.Since(start))
		}
	})

	t.Run("negative max retries clamps to zero and final 403 returns", func(t *testing.T) {
		fb := &fakeBypass{cookiesResp: &BrowserData{Cookies: map[string]string{"cf_clearance": "cf"}, UserAgent: "UA"}}
		attempts := 0
		doer := &fakeDoer{do: func(req *fhttp.Request) (*fhttp.Response, error) {
			attempts++
			return &fhttp.Response{StatusCode: 403, Header: fhttp.Header{}, Body: io.NopCloser(strings.NewReader("denied"))}, nil
		}}
		m := newFakeMirror(t, cfg, fb, func(string) (mirrorDoer, error) { return doer, nil })
		neg := -5
		resp, err := m.MirrorRequest(context.Background(), MirrorInput{Hostname: "example.com", Path: "/", MaxRetries: &neg})
		if err != nil || resp.StatusCode != 403 || attempts != 1 {
			t.Fatalf("negative retries err=%v status=%d attempts=%d", err, resp.StatusCode, attempts)
		}
	})

	t.Run("reusing session with cache enabled", func(t *testing.T) {
		cfgReuse := cfg
		cfgReuse.CacheEnabled = true
		cfgReuse.MaxSessions = 1
		fb := &fakeBypass{enabled: true, cookiesResp: &BrowserData{Cookies: map[string]string{"cf_clearance": "cf"}, UserAgent: "UA"}}
		doer := &fakeDoer{do: func(req *fhttp.Request) (*fhttp.Response, error) {
			return &fhttp.Response{StatusCode: 200, Header: fhttp.Header{}, Body: io.NopCloser(strings.NewReader("ok"))}, nil
		}}
		m := newFakeMirror(t, cfgReuse, fb, func(string) (mirrorDoer, error) { return doer, nil })
		for i := 0; i < 2; i++ {
			if _, err := m.MirrorRequest(context.Background(), MirrorInput{Hostname: "example.com", Path: "/"}); err != nil {
				t.Fatal(err)
			}
		}
		if m.SessionCount() != 1 || doer.closed.Load() != 0 {
			t.Fatalf("session reuse count=%d closed=%d", m.SessionCount(), doer.closed.Load())
		}
		if m.maxSessions() != 1 {
			t.Fatalf("maxSessions = %d", m.maxSessions())
		}
		if m.sleep(context.Background(), time.Millisecond) != true {
			t.Fatal("sleep should succeed")
		}
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		if m.sleep(ctx, time.Second) {
			t.Fatal("sleep should fail on canceled context")
		}
	})
}

type panickingDoer struct{}

func (panickingDoer) Do(*fhttp.Request) (*fhttp.Response, error) { panic("boom") }
func (panickingDoer) Close()                                     { panic("close boom") }

type closeTrackingDoer struct {
	*fakeDoer
	onClose func()
}

func (d *closeTrackingDoer) Close() {
	d.fakeDoer.Close()
	if d.onClose != nil {
		d.onClose()
	}
}

func TestMirrorFollowRedirectsConfigurable(t *testing.T) {
	var hopHits, finalHits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/start":
			http.Redirect(w, r, "/hop", http.StatusFound)
		case "/hop":
			hopHits.Add(1)
			http.Redirect(w, r, "/final", http.StatusMovedPermanently)
		case "/final":
			finalHits.Add(1)
			w.Header().Set("Content-Type", "text/html")
			_, _ = w.Write([]byte("<html>final</html>"))
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()
	host := "http://" + strings.TrimPrefix(srv.URL, "http://")
	fb := &fakeBypass{cookiesResp: &BrowserData{Cookies: map[string]string{"cf_clearance": "cf"}, UserAgent: "UA"}}
	cfg := testMirrorCfg()
	if !cfg.MirrorFollowRedirects {
		t.Fatal("test config should follow redirects by default")
	}
	m := NewRequestMirror(cfg, fb)
	defer m.Cleanup()
	resp, err := m.MirrorRequest(context.Background(), MirrorInput{Hostname: host, Path: "/start"})
	if err != nil {
		t.Fatalf("follow redirects mirror error: %v", err)
	}
	if resp.StatusCode != http.StatusOK || resp.Body.String() != "<html>final</html>" || resp.Headers.Get("Content-Type") != "text/html" {
		t.Fatalf("followed mirror response = status:%d body:%q headers:%v", resp.StatusCode, resp.Body.String(), resp.Headers)
	}
	if hopHits.Load() != 1 || finalHits.Load() != 1 {
		t.Fatalf("redirect chain hits = hop:%d final:%d", hopHits.Load(), finalHits.Load())
	}

	cfg.MirrorFollowRedirects = false
	m2 := NewRequestMirror(cfg, fb)
	defer m2.Cleanup()
	resp, err = m2.MirrorRequest(context.Background(), MirrorInput{Hostname: host, Path: "/start"})
	if err != nil {
		t.Fatalf("no-follow mirror error: %v", err)
	}
	if resp.StatusCode != http.StatusFound || resp.Headers.Get("Location") != "/hop" {
		t.Fatalf("no-follow response = status:%d location:%q", resp.StatusCode, resp.Headers.Get("Location"))
	}
	if hopHits.Load() != 1 || finalHits.Load() != 1 {
		t.Fatalf("redirect-following disabled but redirect followed: hop:%d final:%d", hopHits.Load(), finalHits.Load())
	}
}

func TestMirrorBodyString(t *testing.T) {
	raw := []byte{0xff, 'a', 0x00, 'b'}
	body := MirrorBody(raw)
	if got := body.String(); got != string(raw) {
		t.Fatalf("MirrorBody.String() = %q, want %q", got, string(raw))
	}
	if len(body) != len(raw) || body[1] != 'a' {
		t.Fatalf("MirrorBody byte access mismatch: %v", []byte(body))
	}
	body[0] = 0x01
	if raw[0] != 0x01 {
		t.Fatal("MirrorBody should keep zero-copy byte-slice semantics")
	}
}
