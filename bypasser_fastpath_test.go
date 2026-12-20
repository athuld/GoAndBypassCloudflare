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
	if data, ok := b.tryHTTPFastPath(context.Background(), srv.URL, "", nil, "", "html"); ok || data != nil {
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
