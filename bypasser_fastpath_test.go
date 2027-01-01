package goandbypasscloudflare

import (
	"bytes"
	"context"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// The Chrome fast path sends the solving browser's client hints with a
// Chrome navigation's headers, and no reload-only Cache-Control.
func TestHTTPFastPathChromeClientHints(t *testing.T) {
	got := make(chan http.Header, 1)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got <- r.Header.Clone()
		w.Header().Set("Content-Type", "text/html")
		fmt.Fprint(w, "<html><head><title>Fast</title></head><body>ok</body></html>")
	}))
	defer srv.Close()

	cfg := DefaultConfig()
	cfg.TLSProfile = "chrome-latest"
	b := newUnitBypasser(t, cfg)
	hints := &ClientHints{Brands: `"Google Chrome";v="159", "Not/A)Brand";v="8", "Chromium";v="159"`, Mobile: "?0", Platform: `"Linux"`}
	data, ok := b.tryHTTPFastPath(context.Background(), srv.URL, "", fastPathIdentity{Cookies: map[string]string{"cf_clearance": "v"}, UserAgent: "UA", Hints: hints}, "html")
	if !ok || data == nil || data.ClientHints == nil || *data.ClientHints != *hints {
		t.Fatalf("fast path = %+v ok=%v", data, ok)
	}
	h := <-got
	for name, want := range map[string]string{
		"Sec-Ch-Ua":          hints.Brands,
		"Sec-Ch-Ua-Mobile":   "?0",
		"Sec-Ch-Ua-Platform": `"Linux"`,
		"Sec-Fetch-Mode":     "navigate",
		"Sec-Fetch-Dest":     "document",
		"Priority":           "u=0, i",
	} {
		if v := h.Get(name); v != want {
			t.Errorf("%s = %q, want %q", name, v, want)
		}
	}
	if v := h.Get("Cache-Control"); v != "" {
		t.Errorf("Cache-Control = %q", v)
	}
}

func TestHTTPFastPathAndResponseCache(t *testing.T) {
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		w.Header().Set("Set-Cookie", "probe=1; Path=/")
		fmt.Fprint(w, "<html><head><title>Fast Page</title></head><body>hello</body></html>")
	}))
	defer srv.Close()

	cfg := DefaultConfig()
	cfg.CacheEnabled = true
	cfg.CacheFile = filepath.Join(t.TempDir(), "cache.json")
	cfg.BrowserCount = 1
	b, err := NewCFBypasser(cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer b.Cleanup()

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	data, err := b.GetOrGenerateHTML(ctx, srv.URL, "", false)
	if err != nil || data == nil {
		t.Fatalf("fast path failed: data=%v err=%v", data, err)
	}
	if data.HTML == "" || data.UserAgent == "" || data.StatusCode != 200 {
		t.Fatalf("unexpected fast path data: %+v", data)
	}
	if data.Cookies["probe"] != "1" {
		t.Fatalf("expected Set-Cookie parsed, got %v", data.Cookies)
	}
	if hits.Load() != 1 {
		t.Fatalf("expected 1 upstream hit, got %d", hits.Load())
	}
	// Warm request is answered from the response cache without touching upstream.
	data2, err := b.GetOrGenerateHTML(ctx, srv.URL, "", false)
	if err != nil || data2 == nil || data2.HTML != data.HTML {
		t.Fatalf("cached response failed: data=%v err=%v", data2, err)
	}
	if hits.Load() != 1 {
		t.Fatalf("expected cache hit without upstream request, got %d hits", hits.Load())
	}
	if b.ClearCache() < 0 || b.responses.Len() != 0 {
		t.Fatalf("ClearCache must clear responses, len=%d", b.responses.Len())
	}
}

// A cached Chrome solve's client hints reach the server on the public
// GetOrGenerateHTML fast path, and the entry it rewrites keeps them.
func TestGetOrGenerateHTMLReplaysCachedClientHints(t *testing.T) {
	got := make(chan http.Header, 1)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got <- r.Header.Clone()
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		w.Header().Set("Set-Cookie", "probe=1; Path=/")
		fmt.Fprint(w, "<html><head><title>Fast Page</title></head><body>hello</body></html>")
	}))
	defer srv.Close()

	cfg := DefaultConfig()
	cfg.TLSProfile = "chrome-latest"
	cfg.CacheEnabled = true
	b := newUnitBypasser(t, cfg)
	hints := &ClientHints{Brands: `"Google Chrome";v="159", "Not/A)Brand";v="8", "Chromium";v="159"`, Mobile: "?0", Platform: `"macOS"`}
	key := cacheKey(srv.URL, "")
	b.Cache.SetWithHostnameAndHints("127.0.0.1", key, map[string]string{"cf_clearance": "token"}, "Chrome UA", hints, time.Minute, nil)

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	data, err := b.GetOrGenerateHTML(ctx, srv.URL, "", false)
	if err != nil || data == nil || data.ClientHints == nil || *data.ClientHints != *hints {
		t.Fatalf("GetOrGenerateHTML = %+v err=%v", data, err)
	}
	h := <-got
	for name, want := range map[string]string{"Sec-Ch-Ua": hints.Brands, "Sec-Ch-Ua-Mobile": "?0", "Sec-Ch-Ua-Platform": `"macOS"`, "User-Agent": "Chrome UA", "Cookie": "cf_clearance=token"} {
		if v := h.Get(name); v != want {
			t.Errorf("%s = %q, want %q", name, v, want)
		}
	}
	entry := b.Cache.Get(key)
	if entry == nil || entry.Cookies["probe"] != "1" || entry.ClientHints == nil || *entry.ClientHints != *hints {
		t.Fatalf("rewritten cache entry = %+v", entry)
	}
}

func TestFlareRequestFastPathUsesCachedClearance(t *testing.T) {
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		if r.URL.Path == "/start" {
			http.Redirect(w, r, "/final", http.StatusFound)
			return
		}
		if r.Header.Get("Cookie") != "cf_clearance=token" || r.Header.Get("User-Agent") != "Cached UA" {
			http.Error(w, "missing clearance headers", http.StatusForbidden)
			return
		}
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		fmt.Fprint(w, "<html><head><title>Fast Page</title></head><body>fresh</body></html>")
	}))
	defer srv.Close()

	cfg := DefaultConfig()
	cfg.CacheEnabled = true
	cfg.CacheFile = filepath.Join(t.TempDir(), "cache.json")
	var logBuf bytes.Buffer
	cfg.Logger = NewLogger(&logBuf, slog.LevelInfo)
	b, err := NewCFBypasser(cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer b.Cleanup()
	target := srv.URL + "/start"
	details := []CookieInfo{{Name: "cf_clearance", Value: "token", Domain: "127.0.0.1", Path: "/"}}
	b.Cache.SetDetailed(cacheKey(target, ""), map[string]string{"cf_clearance": "token"}, "Cached UA", time.Minute, nil, details, details)

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	for attempt := 1; attempt <= 2; attempt++ {
		res, err := b.FlareRequest(ctx, FlareRequestOptions{URL: target, Method: "GET", MaxTimeout: 5 * time.Second})
		if err != nil || res == nil {
			t.Fatalf("attempt %d: res=%v err=%v", attempt, res, err)
		}
		if res.URL != srv.URL+"/final" || res.StatusCode != 200 || res.HTML == "" || res.UserAgent != "Cached UA" {
			t.Fatalf("attempt %d: unexpected result: %+v", attempt, res)
		}
		if len(res.Cookies) != 1 || res.Cookies[0].Name != "cf_clearance" || res.Cookies[0].Value != "token" {
			t.Fatalf("attempt %d: unexpected cookies: %+v", attempt, res.Cookies)
		}
		if res.ChallengeSolved {
			t.Fatalf("attempt %d: fast path should not claim a browser challenge solve", attempt)
		}
	}
	if hits.Load() != 2 { // first request follows one redirect; second request uses the response cache
		t.Fatalf("expected one fresh fast-path fetch with redirect, got %d upstream hits", hits.Load())
	}
	if !strings.Contains(logBuf.String(), "[CACHE HIT]") || !strings.Contains(logBuf.String(), "flare request served from response cache") {
		t.Fatalf("response cache hit not logged as CACHE HIT:\n%s", logBuf.String())
	}
	logBuf.Reset()
	b.responses.Clear()
	res, err := b.FlareRequest(ctx, FlareRequestOptions{URL: target, Method: "GET", MaxTimeout: 5 * time.Second})
	if err != nil || res == nil || res.URL != srv.URL+"/final" {
		t.Fatalf("after response-cache clear: res=%v err=%v", res, err)
	}
	if hits.Load() != 4 {
		t.Fatalf("expected a fresh fast-path fetch after cache clear, got %d upstream hits", hits.Load())
	}
	if !strings.Contains(logBuf.String(), "[CACHE HIT]") || !strings.Contains(logBuf.String(), "flare request served from cache") || !strings.Contains(logBuf.String(), "cookies") {
		t.Fatalf("cached-cookie fast path hit not logged as CACHE HIT:\n%s", logBuf.String())
	}
}

func TestFlareSessionFastPathHitLogsCacheHit(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Cookie") != "cf_clearance=session-token" {
			http.Error(w, "missing session cookie", http.StatusForbidden)
			return
		}
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		fmt.Fprint(w, "<html><head><title>Session Page</title></head><body>ok</body></html>")
	}))
	defer srv.Close()

	cfg := DefaultConfig()
	cfg.CacheEnabled = true
	cfg.CacheFile = filepath.Join(t.TempDir(), "cache.json")
	var logBuf bytes.Buffer
	cfg.Logger = NewLogger(&logBuf, slog.LevelInfo)
	b, err := NewCFBypasser(cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer b.Cleanup()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	_, err = b.FlareRequest(ctx, FlareRequestOptions{
		URL:              srv.URL,
		Method:           "GET",
		MaxTimeout:       5 * time.Second,
		Session:          true,
		SessionUserAgent: "Cached UA",
		SessionCookies:   []CookieInfo{{Name: "cf_clearance", Value: "session-token", Domain: "127.0.0.1", Path: "/"}},
	})
	if err != nil {
		t.Fatal(err)
	}
	out := logBuf.String()
	if !strings.Contains(out, "[CACHE HIT]") || !strings.Contains(out, "flare session request served from cache") {
		t.Fatalf("session cache hit not logged as CACHE HIT:\n%s", out)
	}
}

// A Chrome named session's fast path replays the client hints its browser
// solve recorded.
func TestFlareSessionFastPathSendsClientHints(t *testing.T) {
	got := make(chan http.Header, 1)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got <- r.Header.Clone()
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		fmt.Fprint(w, "<html><head><title>Session Page</title></head><body>ok</body></html>")
	}))
	defer srv.Close()

	cfg := DefaultConfig()
	cfg.TLSProfile = "chrome-latest"
	cfg.CacheEnabled = true
	b := newUnitBypasser(t, cfg)
	hints := &ClientHints{Brands: `"Google Chrome";v="159", "Not/A)Brand";v="8", "Chromium";v="159"`, Mobile: "?0", Platform: `"Windows"`}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	res, err := b.FlareRequest(ctx, FlareRequestOptions{
		URL:                srv.URL,
		Method:             "GET",
		MaxTimeout:         5 * time.Second,
		Session:            true,
		SessionUserAgent:   "Chrome UA",
		SessionClientHints: hints,
		SessionCookies:     []CookieInfo{{Name: "cf_clearance", Value: "session-token", Domain: "127.0.0.1", Path: "/"}},
	})
	if err != nil {
		t.Fatal(err)
	}
	if res.ClientHints == nil || *res.ClientHints != *hints {
		t.Fatalf("result hints = %+v, want %+v", res.ClientHints, hints)
	}
	h := <-got
	for name, want := range map[string]string{"Sec-Ch-Ua": hints.Brands, "Sec-Ch-Ua-Mobile": "?0", "Sec-Ch-Ua-Platform": `"Windows"`, "User-Agent": "Chrome UA"} {
		if v := h.Get(name); v != want {
			t.Errorf("%s = %q, want %q", name, v, want)
		}
	}
}

func TestHTTPFastPathRejectsChallengePage(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html")
		w.WriteHeader(http.StatusOK)
		fmt.Fprint(w, "<html><head><title>Just a moment...</title></head><body>_cf_chl_opt</body></html>")
	}))
	defer srv.Close()

	cfg := DefaultConfig()
	cfg.CacheEnabled = true
	cfg.CacheFile = filepath.Join(t.TempDir(), "cache.json")
	b, err := NewCFBypasser(cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer b.Cleanup()

	// Fast path rejects the challenge page; without a browser job it falls
	// through, which we detect by checking no response was cached.
	if data, ok := b.tryHTTPFastPath(context.Background(), srv.URL, "", fastPathIdentity{}, "html"); ok || data != nil {
		t.Fatalf("challenge page should be rejected, got %+v", data)
	}
}

func TestHTMLTitleAndCookieHelpers(t *testing.T) {
	if got := extractHTMLTitle("<html><head><TITLE>Hello World</TITLE></head></html>"); got != "Hello World" {
		t.Fatalf("extractHTMLTitle = %q", got)
	}
	if got := extractHTMLTitle("<html>no title</html>"); got != "" {
		t.Fatalf("extractHTMLTitle without title = %q", got)
	}
	if got := cookieHeader(map[string]string{"b": "2", "a": "1"}); got != "a=1; b=2" {
		t.Fatalf("cookieHeader = %q", got)
	}
}
