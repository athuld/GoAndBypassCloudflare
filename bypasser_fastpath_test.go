package goandbypasscloudflare

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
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
