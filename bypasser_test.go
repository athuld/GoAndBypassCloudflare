package goandbypasscloudflare

import (
	"bytes"
	"compress/gzip"
	"compress/zlib"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/andybalholm/brotli"
	fhttp "github.com/bogdanfinn/fhttp"
	"github.com/klauspost/compress/zstd"
)

func newUnitBypasser(t *testing.T, cfg Config) *CFBypasser {
	t.Helper()
	if cfg.CacheFile == "" {
		cfg.CacheFile = filepath.Join(t.TempDir(), "cache.json")
	}
	if cfg.BrowserCount == 0 {
		cfg.BrowserCount = 1
	}
	if cfg.Logger == nil {
		cfg.Logger = slog.New(slog.NewTextHandler(io.Discard, nil))
	}
	b, err := NewCFBypasser(cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(b.Cleanup)
	return b
}

func TestBypasserConfigStatsAndCacheManagement(t *testing.T) {
	cfg := DefaultConfig()
	cfg.CacheEnabled = true
	cfg.Locale = ""
	cfg.CacheFile = filepath.Join(t.TempDir(), "cache.json")
	b, err := NewCFBypasser(cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer b.Cleanup()
	if b.Config().Locale != "en-US" {
		t.Fatalf("default locale not applied: %q", b.Config().Locale)
	}
	if !b.CacheEnabled() {
		t.Fatal("CacheEnabled should be true")
	}
	cfg.CacheEnabled = false
	b2, err := NewCFBypasser(cfg)
	if err != nil {
		t.Fatal(err)
	}
	if b2.CacheEnabled() {
		t.Fatal("CacheEnabled should be false")
	}
	if st := b2.PoolStats(); st.Browsers == nil || len(st.Browsers) == 0 {
		t.Fatalf("PoolStats initial = %+v", st)
	}
	if st := (&CFBypasser{}).PoolStats(); st.Browsers == nil || len(st.Browsers) != 0 {
		t.Fatalf("nil pool stats = %+v", st)
	}

	url := "https://example.com/page"
	key := cacheKey(url, "")
	b.Cache.Set(key, map[string]string{"cf_clearance": "v"}, "UA", time.Minute, nil)
	b.responses.Set(responseCacheKey("html", url, ""), &BrowserData{HTML: "h"}, time.Minute)
	b.responses.Set(responseCacheKey("fetch", url, ""), &BrowserData{Body: []byte("f")}, time.Minute)
	b.responses.Set(responseCacheKey("flare", url, ""), &BrowserData{HTML: "fl"}, time.Minute)
	if st := b.CacheStats(); st.CachedEntries != 1 || st.TotalHostnames != 1 {
		t.Fatalf("CacheStats = %+v", st)
	}
	if n := b.ClearCache(); n != 1 || b.Cache.Len() != 0 || b.responses.Len() != 0 {
		t.Fatalf("ClearCache = n:%d cache:%d responses:%d", n, b.Cache.Len(), b.responses.Len())
	}
	b.Cache.Set(key, map[string]string{"cf_clearance": "v"}, "UA", time.Minute, nil)
	b.responses.Set(responseCacheKey("html", url, ""), &BrowserData{HTML: "h"}, time.Minute)
	b.responses.Set(responseCacheKey("fetch", url, ""), &BrowserData{Body: []byte("f")}, time.Minute)
	b.responses.Set(responseCacheKey("flare", url, ""), &BrowserData{HTML: "fl"}, time.Minute)
	b.InvalidateCookies(url, "")
	if b.Cache.Get(key) != nil || b.responses.Len() != 0 {
		t.Fatalf("InvalidateCookies left entries: cache=%v responses=%d", b.Cache.Get(key), b.responses.Len())
	}
	// MirrorRequest initializes a real mirror and rejects missing hostname before any network work.
	if _, err := b.MirrorRequest(context.Background(), MirrorInput{}); err == nil || !isDeterministicErr(err) || b.mirror == nil {
		t.Fatalf("MirrorRequest missing hostname err=%v mirror=%v", err, b.mirror)
	}
	// A nil CFBypasser cleanup is safe.
	(&CFBypasser{}).Cleanup()
	// Start error path: launcher failure is propagated.
	cfg.BrowserCount = 1
	cfg.CacheFile = filepath.Join(t.TempDir(), "cache.json")
	failing, err := NewCFBypasser(cfg, WithLauncher(func(context.Context) (*Browser, error) {
		return nil, fmt.Errorf("no browser")
	}))
	if err != nil {
		t.Fatal(err)
	}
	if err := failing.Start(context.Background()); err == nil || !strings.Contains(err.Error(), "no browser") {
		t.Fatalf("Start error = %v", err)
	}
}

func TestBypasserProxyHelpers(t *testing.T) {
	validCases := []string{
		"http://proxy.example:8080", "https://user:pass@proxy.example:443",
		"socks4://proxy.example:1080", "socks5://u:p@127.0.0.1:1081",
	}
	for _, raw := range validCases {
		u, err := parseProxyURL(raw)
		if err != nil || u == nil || u.Hostname() == "" {
			t.Errorf("parseProxyURL(%q) = %v, %v", raw, u, err)
		}
	}
	for _, raw := range []string{"", "ftp://proxy:21", "http://proxy", "http://proxy:0", "http://proxy:70000", "://bad", "http:///nohost"} {
		u, err := parseProxyURL(raw)
		if raw == "" {
			if err != nil || u != nil {
				t.Errorf("parseProxyURL(empty) = %v, %v", u, err)
			}
			continue
		}
		if err == nil {
			t.Errorf("parseProxyURL(%q) should fail", raw)
		}
	}

	b := newUnitBypasser(t, DefaultConfig())
	ctx := context.Background()
	if proxy, relayed, err := b.resolveProxy(ctx, ""); proxy != "" || relayed || err != nil {
		t.Fatalf("resolveProxy empty = %q %v %v", proxy, relayed, err)
	}
	if proxy, relayed, err := b.resolveProxy(ctx, "http://proxy.example:8080"); proxy != "http://proxy.example:8080" || relayed || err != nil {
		t.Fatalf("resolveProxy plain = %q %v %v", proxy, relayed, err)
	}
	if _, _, err := b.resolveProxy(ctx, "ftp://user:secret@host:21"); err == nil || strings.Contains(err.Error(), "secret") {
		t.Fatalf("resolveProxy invalid = %v", err)
	}
	relayURL, relayed, err := b.resolveProxy(ctx, "socks5://u:p@proxy.example:1080")
	if err != nil || !relayed || !strings.HasPrefix(relayURL, "http://127.0.0.1:") {
		t.Fatalf("resolveProxy relayed = %q relayed=%v err=%v", relayURL, relayed, err)
	}
	if rg := b.Relays.RefCount("socks5://u:p@proxy.example:1080"); rg != 1 {
		t.Fatalf("relay refcount = %d", rg)
	}
	b.Relays.Release("socks5://u:p@proxy.example:1080")

	if a := b.inflightLock("k"); a == nil || b.inflightLock("k") != a || b.inflightLock("other") == a {
		t.Fatal("inflightLock should return stable lock per key")
	}
	if !b.isTrustworthy(map[string]string{}, false) || b.isTrustworthy(map[string]string{}, true) || !b.isTrustworthy(map[string]string{"cf_clearance": "x"}, true) {
		t.Fatal("isTrustworthy mismatch")
	}
}

func TestBypasserIPCheckAndCacheValidation(t *testing.T) {
	ipServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, " 203.0.113.9\n")
	}))
	defer ipServer.Close()

	cfg := DefaultConfig()
	cfg.CacheEnabled = true
	cfg.IPCheckEnabled = true
	cfg.IPCheckURL = ipServer.URL
	cfg.IPCheckTimeout = time.Second
	b := newUnitBypasser(t, cfg)
	ctx := context.Background()
	if got := b.getExitIP(ctx, ""); got != "203.0.113.9" {
		t.Fatalf("getExitIP = %q", got)
	}
	// Invalid IP check URL and bad proxy fail safely.
	badCfg := cfg
	badCfg.IPCheckURL = "://bad"
	badIP := newUnitBypasser(t, badCfg)
	if got := badIP.getExitIP(ctx, ""); got != "" {
		t.Fatalf("invalid IP URL getExitIP = %q", got)
	}
	if got := b.getExitIP(ctx, "ftp://bad"); got != "" {
		t.Fatalf("invalid proxy getExitIP = %q", got)
	}
	closedServer := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
	closedURL := closedServer.URL
	closedServer.Close()
	closedCfg := cfg
	closedCfg.IPCheckURL = closedURL
	closedCfg.IPCheckTimeout = 100 * time.Millisecond
	if got := newUnitBypasser(t, closedCfg).getExitIP(ctx, ""); got != "" {
		t.Fatalf("closed IP server getExitIP = %q", got)
	}

	key := cacheKey("https://example.com", "")
	oldIP := "198.51.100.1"
	b.Cache.Set(key, map[string]string{"cf_clearance": "v"}, "UA", time.Minute, &oldIP)
	if cached := b.readValidCache(ctx, key, ""); cached != nil {
		t.Fatalf("changed exit IP should invalidate: %+v", cached)
	}
	if b.Cache.Get(key) != nil {
		t.Fatal("invalidated cache entry remains")
	}
	// Matching exit IP keeps entry.
	ip := "203.0.113.9"
	b.Cache.Set(key, map[string]string{"cf_clearance": "v"}, "UA", time.Minute, &ip)
	if cached := b.readValidCache(ctx, key, ""); cached == nil || cached.UserAgent != "UA" {
		t.Fatalf("matching exit IP cache = %+v", cached)
	}
	// No stored exit IP bypasses IP check.
	b.Cache.Set(key, map[string]string{"cf_clearance": "v2"}, "UA2", time.Minute, nil)
	if cached := b.readValidCache(ctx, key, ""); cached == nil || cached.UserAgent != "UA2" {
		t.Fatalf("no exit IP cache = %+v", cached)
	}
	// Disabled cache returns nil and missing entry returns nil.
	disabledCfg := DefaultConfig()
	disabledCfg.CacheEnabled = false
	disabled := newUnitBypasser(t, disabledCfg)
	if cached := disabled.readValidCache(ctx, "missing", ""); cached != nil {
		t.Fatalf("cache miss = %+v", cached)
	}
}

func TestDecodeBodyAllEncodings(t *testing.T) {
	payload := []byte("hello compression world")
	var gz bytes.Buffer
	gw := gzip.NewWriter(&gz)
	_, _ = gw.Write(payload)
	_ = gw.Close()
	var zl bytes.Buffer
	zw := zlib.NewWriter(&zl)
	_, _ = zw.Write(payload)
	_ = zw.Close()
	var br bytes.Buffer
	bw := brotli.NewWriter(&br)
	_, _ = bw.Write(payload)
	_ = bw.Close()
	var zs bytes.Buffer
	zsw, _ := zstd.NewWriter(&zs)
	_, _ = zsw.Write(payload)
	_ = zsw.Close()

	cases := []struct {
		name     string
		body     []byte
		encoding string
		want     string
	}{
		{"empty encoding", payload, "", string(payload)},
		{"identity", payload, " identity ", string(payload)},
		{"empty body", nil, "gzip", ""},
		{"gzip", gz.Bytes(), "GZIP", string(payload)},
		{"deflate", zl.Bytes(), "deflate", string(payload)},
		{"brotli", br.Bytes(), "br", string(payload)},
		{"zstd", zs.Bytes(), "zstd", string(payload)},
		{"unsupported keeps body", payload, "snappy", string(payload)},
		{"invalid gzip keeps body", []byte("not gzip"), "gzip", "not gzip"},
		{"invalid deflate keeps body", []byte("not deflate"), "deflate", "not deflate"},
		{"invalid brotli keeps body", []byte("not brotli"), "br", "not brotli"},
		{"invalid zstd keeps body", []byte("not zstd"), "zstd", "not zstd"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := string(decodeBody(tc.body, tc.encoding)); got != tc.want {
				t.Fatalf("decodeBody(%q) = %q, want %q", tc.encoding, got, tc.want)
			}
		})
	}
}

func TestBypasserCookieUAAndDownloadHelpers(t *testing.T) {
	_, c, p, _ := newFakeCDPPage(t, func(req fakeCDPRequest) fakeCDPResult {
		switch req.Method {
		case "Storage.getCookies":
			return fakeCDPResult{Result: map[string]any{"cookies": []map[string]any{
				{"name": "cf_clearance", "value": "tok", "domain": ".example.com", "path": "/"},
			}}}
		case "Runtime.evaluate":
			expr, _ := paramsMap(req.Params)["expression"].(string)
			if expr == "navigator.userAgent" {
				return fakeCDPResult{Result: evalResponse("PageUA")}
			}
		}
		return fakeCDPResult{}
	})
	ctx := context.Background()
	if cookies := mustGetCookies(c, "https://example.com"); cookies["cf_clearance"] != "tok" {
		t.Fatalf("mustGetCookies = %v", cookies)
	}
	if ua := mustGetUA(ctx, c, p); ua != "PageUA" {
		t.Fatalf("mustGetUA = %q", ua)
	}
	_, cErr, pErr, _ := newFakeCDPPage(t, func(req fakeCDPRequest) fakeCDPResult {
		return fakeCDPResult{Error: &cdpError{Code: -1, Message: "fail"}}
	})
	if cookies := mustGetCookies(cErr, "https://example.com"); cookies == nil || len(cookies) != 0 {
		t.Fatalf("mustGetCookies error = %v", cookies)
	}
	if ua := mustGetUA(ctx, cErr, pErr); ua != "FakeBrowser/1.0" {
		t.Fatalf("mustGetUA fallback = %q", ua)
	}

	headersSeen := make(chan http.Header, 4)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		headersSeen <- r.Header.Clone()
		switch r.URL.Path {
		case "/gzip":
			w.Header().Set("Content-Type", "text/plain")
			w.Header().Set("Content-Encoding", "gzip")
			gw := gzip.NewWriter(w)
			_, _ = gw.Write([]byte("zipped body"))
			_ = gw.Close()
		case "/notype":
			w.Header()["Content-Type"] = nil
			w.WriteHeader(200)
			_, _ = w.Write([]byte("plain"))
		default:
			w.Header().Set("Content-Type", "application/pdf")
			_, _ = w.Write([]byte("pdf"))
		}
	}))
	defer srv.Close()
	cfg := DefaultConfig()
	cfg.DownloadTimeout = time.Second
	cfg.FetchMaxBytes = 1024
	b := newUnitBypasser(t, cfg)
	res, err := b.download(ctx, srv.URL+"/file", map[string]string{"cf_clearance": "tok"}, "UA", "", "https://ref.example/")
	if err != nil || res.StatusCode != 200 || res.ContentType != "application/pdf" || string(res.Body) != "pdf" || res.URL != srv.URL+"/file" {
		t.Fatalf("download = %+v err=%v", res, err)
	}
	headers := <-headersSeen
	if headers.Get("User-Agent") != "UA" || headers.Get("Cookie") != "cf_clearance=tok" || headers.Get("Referer") != "https://ref.example/" {
		t.Fatalf("download headers = %v", headers)
	}
	res, err = b.download(ctx, srv.URL+"/gzip", nil, "UA", "", "")
	if err != nil || string(res.Body) != "zipped body" {
		t.Fatalf("gzip download = %+v err=%v", res, err)
	}
	<-headersSeen
	res, err = b.download(ctx, srv.URL+"/notype", nil, "UA", "", "")
	if err != nil || res.ContentType != "application/octet-stream" || string(res.Body) != "plain" {
		t.Fatalf("notype download = %+v err=%v", res, err)
	}
	<-headersSeen
	smallCfg := cfg
	smallCfg.FetchMaxBytes = 2
	small := newUnitBypasser(t, smallCfg)
	if _, err := small.download(ctx, srv.URL+"/file", nil, "UA", "", ""); err == nil || !strings.Contains(err.Error(), "too large") {
		t.Fatalf("download too large err=%v", err)
	}
	<-headersSeen
	if _, err := b.download(ctx, "://bad", nil, "UA", "", ""); err == nil {
		t.Fatal("invalid download URL should fail")
	}
	if _, err := b.download(ctx, closedURLFromServer(srv), nil, "UA", "", ""); err == nil {
		t.Fatal("closed download server should fail")
	}
}

func closedURLFromServer(srv *httptest.Server) string {
	url := srv.URL
	srv.Close()
	return url
}

func TestBypasserCacheAndTurnstileEntryPaths(t *testing.T) {
	cfg := DefaultConfig()
	cfg.CacheEnabled = true
	cfg.CacheFile = filepath.Join(t.TempDir(), "cache.json")
	b := newUnitBypasser(t, cfg)
	ctx := context.Background()

	// Disabled/unstarted pool failures return nil data, nil error from public wrappers.
	cfgNoPool := cfg
	cfgNoPool.CacheEnabled = false
	cfgNoPool.CacheFile = filepath.Join(t.TempDir(), "cache2.json")
	noPool := newUnitBypasser(t, cfgNoPool)
	if data, err := noPool.GetOrGenerateCookies(ctx, "https://example.com", "", false); data != nil || err != nil {
		t.Fatalf("no-pool cookies = %+v err=%v", data, err)
	}
	if tok, err := noPool.GetTurnstileToken(ctx, TurnstileRequest{URL: "https://example.com", SiteKey: "k"}, 0); tok != nil || err != nil {
		t.Fatalf("no-pool turnstile = %+v err=%v", tok, err)
	}
	if tok, err := noPool.GetTurnstileToken(ctx, TurnstileRequest{URL: "https://example.com", SiteKey: "k", Proxy: "ftp://bad"}, time.Second); tok != nil || err != nil {
		t.Fatalf("bad-proxy turnstile = %+v err=%v", tok, err)
	}

	url := "https://example.com/page"
	key := cacheKey(url, "")
	b.Cache.Set(key, map[string]string{"cf_clearance": "cached"}, "CachedUA", time.Minute, nil)
	data, err := b.GetOrGenerateCookies(ctx, url, "", false)
	if err != nil || data == nil || data.Cookies["cf_clearance"] != "cached" || data.UserAgent != "CachedUA" {
		t.Fatalf("cached cookies = %+v err=%v", data, err)
	}
	// bypassCache with requestedAt in the past accepts the cache entry after waiting.
	data, err = b.GetOrGenerateCookiesTimed(ctx, url, "", true, time.Now().Add(-time.Minute))
	if err != nil || data == nil || data.Cookies["cf_clearance"] != "cached" {
		t.Fatalf("bypass cache waiter acceptance = %+v err=%v", data, err)
	}
	// HTML responses are served from the response cache when restore/cache enabled.
	b.responses.Set(responseCacheKey("html", url, ""), &BrowserData{
		HTML: "<html>cached</html>", StatusCode: 200, URL: url, UserAgent: "UA", Cookies: map[string]string{"a": "b"},
	}, time.Minute)
	html, err := b.GetOrGenerateHTML(ctx, url, "", false)
	if err != nil || html == nil || html.HTML != "<html>cached</html>" {
		t.Fatalf("cached HTML = %+v err=%v", html, err)
	}
	// Invalid proxy errors propagate from browser bypass after fast path declines.
	if data, err := b.GetOrGenerateHTML(ctx, url, "ftp://bad", true); data != nil || err == nil {
		t.Fatalf("invalid proxy HTML = %+v err=%v", data, err)
	}
	// Fetch with empty response cache and an invalid proxy also errors cleanly.
	if data, err := b.FetchBytes(ctx, url, "ftp://bad", true); data != nil || err == nil {
		t.Fatalf("invalid proxy fetch = %+v err=%v", data, err)
	}
	// responseCacheKey differs by mode and proxy.
	if responseCacheKey("html", url, "") == responseCacheKey("fetch", url, "") || responseCacheKey("html", url, "") == responseCacheKey("html", url, "p") {
		t.Fatal("responseCacheKey collisions")
	}
	if parseSetCookieMap(nil) == nil {
		t.Fatal("parseSetCookieMap nil should return map")
	}
	h := fhttp.Header{"Set-Cookie": {"bad", "=x", "a=b=c; Path=/", "  c = d  "}}
	parsed := parseSetCookieMap(h)
	if parsed["a"] != "b=c" || parsed["c"] != "d" || len(parsed) != 2 {
		t.Fatalf("parseSetCookieMap = %v", parsed)
	}
	if got := extractHTMLTitle("<title>unclosed"); got != "" {
		t.Fatalf("unexpected title = %q", got)
	}
	if got := extractHTMLTitle("<title><b>x</b>"); got != "" {
		t.Fatalf("unterminated title = %q", got)
	}
}

// Ensure gzip/zlib/brotli/zstd imports stay linked for future helpers.
var (
	_ = gzip.BestCompression
	_ = zlib.BestCompression
	_ = brotli.BestCompression
	_ = zstd.SpeedBestCompression
)

func bypassBrowserHandler(title, html, finalURL, token, fetchBody string) fakeCDPHandler {
	return bypassBrowserStatusHandler(title, html, finalURL, token, fetchBody, 200)
}

func bypassBrowserStatusHandler(title, html, finalURL, token, fetchBody string, status int) fakeCDPHandler {
	cookies := []map[string]any{
		{"name": "cf_clearance", "value": "tok", "domain": ".example.com", "path": "/", "secure": true},
		{"name": "session", "value": "abc", "domain": "example.com", "path": "/"},
	}
	fetchPayload := map[string]any{
		"status": status, "type": "application/json", "url": finalURL,
		"body": base64.StdEncoding.EncodeToString([]byte(fetchBody)),
	}
	fetchJSON, _ := json.Marshal(fetchPayload)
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
		case "Storage.getCookies":
			return fakeCDPResult{Result: map[string]any{"cookies": cookies}}
		case "DOM.getDocument":
			return fakeCDPResult{Result: map[string]any{"root": map[string]any{"nodeId": 1, "nodeName": "HTML"}}}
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
			case expr == "document.readyState":
				return fakeCDPResult{Result: evalResponse("complete")}
			case strings.Contains(expr, "outerHTML"):
				return fakeCDPResult{Result: evalResponse(html)}
			case expr == "location.href":
				return fakeCDPResult{Result: evalResponse(finalURL)}
			case expr == "navigator.userAgent":
				return fakeCDPResult{Result: evalResponse("BypassUA")}
			case strings.Contains(expr, "fetch("):
				return fakeCDPResult{Result: evalResponse(string(fetchJSON))}
			case strings.Contains(expr, "String(Boolean"):
				return fakeCDPResult{Result: evalResponse("true")}
			case expr == "window.turnstileToken":
				if token == "" {
					return fakeCDPResult{Result: evalResponse(nil)}
				}
				return fakeCDPResult{Result: evalResponse(token)}
			case expr == "window.turnstileError":
				return fakeCDPResult{Result: evalResponse(nil)}
			}
		case "Page.captureScreenshot":
			return fakeCDPResult{Result: map[string]any{"data": "c2hvdA=="}}
		}
		return fakeCDPResult{}
	}
}

func TestBypasserBrowserJobModesAndTurnstile(t *testing.T) {
	cfg := DefaultConfig()
	cfg.CacheEnabled = false
	cfg.HTMLSettleRounds = 0
	cfg.ChallengePoll = 5 * time.Millisecond
	cfg.ClickCooldown = 5 * time.Millisecond
	cfg.TurnstilePoll = 5 * time.Millisecond
	cfg.JobTimeout = 2 * time.Second
	handler := bypassBrowserHandler("Example Domain", "<html><body>hello</body></html>", "https://example.com/final", "tok-123", `{"ok":true}`)
	b := startFlareFakeBypasser(t, cfg, handler)
	ctx := context.Background()

	cookies, err := b.GetOrGenerateCookies(ctx, "https://example.com/page", "", true)
	if err != nil || cookies == nil || cookies.Cookies["cf_clearance"] != "tok" || cookies.UserAgent != "BypassUA" {
		t.Fatalf("browser cookies = %+v err=%v", cookies, err)
	}
	html, err := b.GetOrGenerateHTML(ctx, "https://example.com/page", "", true)
	if err != nil || html == nil || html.HTML != "<html><body>hello</body></html>" || html.URL != "https://example.com/final" || html.StatusCode != 200 {
		t.Fatalf("browser html = %+v err=%v", html, err)
	}
	fetched, err := b.FetchBytes(ctx, "https://example.com/data", "", true)
	if err != nil || fetched == nil || string(fetched.Body) != `{"ok":true}` || fetched.ContentType != "application/json" || fetched.URL != "https://example.com/final" {
		t.Fatalf("browser fetch = %+v err=%v", fetched, err)
	}
	token, err := b.GetTurnstileToken(ctx, TurnstileRequest{URL: "https://example.com/login", SiteKey: "key"}, time.Second)
	if err != nil || token == nil || token.Token != "tok-123" || token.UserAgent != "BypassUA" || token.Cookies["cf_clearance"] != "tok" || token.ElapsedTime <= 0 {
		t.Fatalf("turnstile token = %+v err=%v", token, err)
	}
}

func TestBypasserHardBlockFailFast(t *testing.T) {
	wafTitle := "Attention Required! | Cloudflare"
	wafHTML := `<html><head><title>Attention Required! | Cloudflare</title></head><body><div id="cf-error-details"><h1>Sorry, you have been blocked</h1><p>You are unable to access supjav.com</p></div></body></html>`
	activeChallengeHTML := `<html><head><title>Attention Required! | Cloudflare</title><script src="/cdn-cgi/challenge-platform/h/g/orchestrate/chl_page/v1"></script></head><body><div id="turnstile-wrapper"><input name="cf-turnstile-response"></div></body></html>`
	baseCfg := func() Config {
		cfg := DefaultConfig()
		cfg.CacheEnabled = false
		cfg.HTMLSettleRounds = 0
		cfg.ChallengePoll = 5 * time.Millisecond
		cfg.ClickCooldown = 5 * time.Millisecond
		cfg.TurnstilePoll = 5 * time.Millisecond
		cfg.ChallengeTimeout = 5 * time.Second
		cfg.JobTimeout = 2 * time.Second
		return cfg
	}
	runBlocked := func(t *testing.T, call func(*CFBypasser, context.Context) error) {
		t.Helper()
		cfg := baseCfg()
		handler := bypassBrowserHandler(wafTitle, wafHTML, "https://example.com/", "", "")
		b := startFlareFakeBypasser(t, cfg, handler)
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		start := time.Now()
		err := call(b, ctx)
		if !errors.Is(err, errFlareBlocked) {
			t.Fatalf("expected hard block error, got %v", err)
		}
		if elapsed := time.Since(start); elapsed > time.Second {
			t.Fatalf("hard block did not fail fast: %v", elapsed)
		}
	}

	t.Run("cookies", func(t *testing.T) {
		runBlocked(t, func(b *CFBypasser, ctx context.Context) error {
			data, err := b.GetOrGenerateCookies(ctx, "https://example.com/page", "", true)
			if data != nil {
				t.Fatalf("cookies hard block returned data: %+v", data)
			}
			return err
		})
	})
	t.Run("html", func(t *testing.T) {
		runBlocked(t, func(b *CFBypasser, ctx context.Context) error {
			data, err := b.GetOrGenerateHTML(ctx, "https://example.com/page", "", true)
			if data != nil {
				t.Fatalf("html hard block returned data: %+v", data)
			}
			return err
		})
	})
	t.Run("fetch", func(t *testing.T) {
		runBlocked(t, func(b *CFBypasser, ctx context.Context) error {
			data, err := b.FetchBytes(ctx, "https://example.com/file", "", true)
			if data != nil {
				t.Fatalf("fetch hard block returned data: %+v", data)
			}
			return err
		})
	})
	t.Run("turnstile", func(t *testing.T) {
		runBlocked(t, func(b *CFBypasser, ctx context.Context) error {
			tok, err := b.GetTurnstileToken(ctx, TurnstileRequest{URL: "https://example.com/login", SiteKey: "key"}, 500*time.Millisecond)
			if tok != nil {
				t.Fatalf("turnstile hard block returned token: %+v", tok)
			}
			return err
		})
	})

	t.Run("in-page fetch hard block", func(t *testing.T) {
		cfg := baseCfg()
		normal := bypassBrowserHandler("Example Domain", "<html><body>normal</body></html>", "https://example.com/", "", "")
		fetchPayload := map[string]any{
			"status": 403, "type": "text/html; charset=utf-8", "url": "https://example.com/file",
			"body": base64.StdEncoding.EncodeToString([]byte(wafHTML)),
		}
		fetchJSON, _ := json.Marshal(fetchPayload)
		handler := func(req fakeCDPRequest) fakeCDPResult {
			if req.Method == "Runtime.evaluate" {
				expr, _ := paramsMap(req.Params)["expression"].(string)
				if strings.Contains(expr, "fetch(") {
					return fakeCDPResult{Result: evalResponse(string(fetchJSON))}
				}
			}
			return normal(req)
		}
		b := startFlareFakeBypasser(t, cfg, handler)
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		data, err := b.FetchBytes(ctx, "https://example.com/file", "", true)
		if !errors.Is(err, errFlareBlocked) || data != nil {
			t.Fatalf("in-page fetch hard block data=%+v err=%v", data, err)
		}
	})

	t.Run("download hard block", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "text/html; charset=utf-8")
			w.WriteHeader(http.StatusForbidden)
			_, _ = w.Write([]byte(wafHTML))
		}))
		defer srv.Close()
		cfg := baseCfg()
		cfg.DownloadTimeout = time.Second
		cfg.FetchMaxBytes = 1024
		b := newUnitBypasser(t, cfg)
		res, err := b.download(context.Background(), srv.URL+"/file", nil, "UA", "", "https://example.com/")
		if !errors.Is(err, errFlareBlocked) || res != nil {
			t.Fatalf("download hard block res=%+v err=%v", res, err)
		}
	})

	t.Run("active challenge is not a hard block", func(t *testing.T) {
		cfg := baseCfg()
		cfg.ChallengeTimeout = 25 * time.Millisecond
		handler := bypassBrowserHandler("Attention Required! | Cloudflare", activeChallengeHTML, "https://example.com/", "", "")
		b := startFlareFakeBypasser(t, cfg, handler)
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		data, err := b.GetOrGenerateHTML(ctx, "https://example.com/blocked", "", true)
		if err != nil || data != nil {
			t.Fatalf("active challenge should stay unresolved, data=%+v err=%v", data, err)
		}
		cfgTurnstile := baseCfg()
		handler = bypassBrowserHandler("Attention Required! | Cloudflare", activeChallengeHTML, "https://example.com/", "turnstile-token", "")
		tb := startFlareFakeBypasser(t, cfgTurnstile, handler)
		tok, err := tb.GetTurnstileToken(ctx, TurnstileRequest{URL: "https://example.com/login", SiteKey: "key"}, time.Second)
		if err != nil || tok == nil || tok.Token != "turnstile-token" {
			t.Fatalf("active turnstile challenge misclassified: tok=%+v err=%v", tok, err)
		}
	})
}

func TestBypasserDoesNotCacheErrorPages(t *testing.T) {
	newCacheCfg := func() Config {
		cfg := DefaultConfig()
		cfg.CacheEnabled = true
		cfg.CacheFile = filepath.Join(t.TempDir(), "cache.json")
		cfg.CookieTTL = time.Minute
		cfg.HTMLSettleRounds = 0
		cfg.ChallengePoll = 5 * time.Millisecond
		cfg.ClickCooldown = 5 * time.Millisecond
		cfg.JobTimeout = 2 * time.Second
		return cfg
	}
	origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(521)
		fmt.Fprint(w, "<html><body>521</body></html>")
	}))
	defer origin.Close()
	errorURL := origin.URL + "/"
	const errorTitle = "example.com | 521: Web server is down"
	const errorHTML = `<html><head><title>example.com | 521: Web server is down</title></head><body><div id="cf-error-details"><h1>Web server is down</h1><p>The web server is not returning a connection.</p></div></body></html>`
	ctx := context.Background()

	t.Run("html 521 is not cached", func(t *testing.T) {
		b := startFlareFakeBypasser(t, newCacheCfg(), bypassBrowserStatusHandler(errorTitle, errorHTML, errorURL, "tok", "", 521))
		data, err := b.GetOrGenerateHTML(ctx, errorURL, "", false)
		if err != nil || data == nil || data.StatusCode != 521 || data.HTML != errorHTML {
			t.Fatalf("521 html result = %+v err=%v", data, err)
		}
		if b.Cache.Len() != 0 {
			t.Fatalf("521 page wrote cookie cache entries: %d", b.Cache.Len())
		}
		if b.responses != nil && b.responses.Len() != 0 {
			t.Fatalf("521 page wrote response cache entries: %d", b.responses.Len())
		}
	})

	t.Run("cookies 521 is not cached", func(t *testing.T) {
		b := startFlareFakeBypasser(t, newCacheCfg(), bypassBrowserStatusHandler(errorTitle, errorHTML, errorURL, "tok", "", 521))
		data, err := b.GetOrGenerateCookies(ctx, errorURL, "", false)
		if err != nil || data == nil || data.StatusCode != 521 {
			t.Fatalf("521 cookies result = %+v err=%v", data, err)
		}
		if b.Cache.Len() != 0 {
			t.Fatalf("521 cookies wrote cookie cache entries: %d", b.Cache.Len())
		}
		if b.responses != nil && b.responses.Len() != 0 {
			t.Fatalf("521 cookies wrote response cache entries: %d", b.responses.Len())
		}
	})

	t.Run("521 response invalidates stale cache entries", func(t *testing.T) {
		b := startFlareFakeBypasser(t, newCacheCfg(), bypassBrowserStatusHandler(errorTitle, errorHTML, errorURL, "tok", "", 521))
		b.Cache.Set(cacheKey(errorURL, ""), map[string]string{"cf_clearance": "old"}, "OldUA", time.Minute, nil)
		if b.responses != nil {
			b.responses.Set(responseCacheKey("html", errorURL, ""), &BrowserData{HTML: "<html>old</html>", StatusCode: 200}, time.Minute)
			b.responses.Set(responseCacheKey("fetch", errorURL, ""), &BrowserData{Body: []byte("old"), StatusCode: 200}, time.Minute)
			b.responses.Set(responseCacheKey("flare", errorURL, ""), &BrowserData{HTML: "<html>old</html>", StatusCode: 200}, time.Minute)
		}
		data, err := b.GetOrGenerateHTML(ctx, errorURL, "", true)
		if err != nil || data == nil || data.StatusCode != 521 {
			t.Fatalf("521 stale cache result = %+v err=%v", data, err)
		}
		if b.Cache.Len() != 0 {
			t.Fatalf("stale cookie cache entries remain: %d", b.Cache.Len())
		}
		if b.responses != nil && b.responses.Len() != 0 {
			t.Fatalf("stale response cache entries remain: %d", b.responses.Len())
		}
	})

	t.Run("hard block invalidates stale cache entries", func(t *testing.T) {
		const wafHTML = `<html><head><title>Attention Required! | Cloudflare</title></head><body><div id="cf-error-details"><h1>Sorry, you have been blocked</h1></div></body></html>`
		b := startFlareFakeBypasser(t, newCacheCfg(), bypassBrowserStatusHandler("Attention Required! | Cloudflare", wafHTML, errorURL, "", "", 403))
		b.Cache.Set(cacheKey(errorURL, ""), map[string]string{"cf_clearance": "old"}, "OldUA", time.Minute, nil)
		if b.responses != nil {
			b.responses.Set(responseCacheKey("html", errorURL, ""), &BrowserData{HTML: "<html>old</html>", StatusCode: 200}, time.Minute)
			b.responses.Set(responseCacheKey("fetch", errorURL, ""), &BrowserData{Body: []byte("old"), StatusCode: 200}, time.Minute)
			b.responses.Set(responseCacheKey("flare", errorURL, ""), &BrowserData{HTML: "<html>old</html>", StatusCode: 200}, time.Minute)
		}
		data, err := b.GetOrGenerateHTML(ctx, errorURL, "", true)
		if !errors.Is(err, ErrCloudflareBlocked) || data != nil {
			t.Fatalf("hard block result = %+v err=%v", data, err)
		}
		if b.Cache.Len() != 0 {
			t.Fatalf("stale cookie cache entries remain after hard block: %d", b.Cache.Len())
		}
		if b.responses != nil && b.responses.Len() != 0 {
			t.Fatalf("stale response cache entries remain after hard block: %d", b.responses.Len())
		}
	})
}

func TestBypasserBrowserCacheAndErrorPaths(t *testing.T) {
	// Cache + IP check after browser jobs.
	ipServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, "203.0.113.5")
	}))
	defer ipServer.Close()
	cfg := DefaultConfig()
	cfg.CacheEnabled = true
	cfg.CacheFile = filepath.Join(t.TempDir(), "cache.json")
	cfg.CookieTTL = time.Minute
	cfg.IPCheckEnabled = true
	cfg.IPCheckURL = ipServer.URL
	cfg.HTMLSettleRounds = 0
	cfg.ChallengePoll = 5 * time.Millisecond
	cfg.ClickCooldown = 5 * time.Millisecond
	cfg.JobTimeout = 2 * time.Second
	handler := bypassBrowserHandler("Example Domain", "<html>cached</html>", "https://example.com/final", "tok", `{"ok":true}`)
	b := startFlareFakeBypasser(t, cfg, handler)
	ctx := context.Background()
	url := "https://example.com/page"
	data, err := b.GetOrGenerateCookies(ctx, url, "", true)
	if err != nil || data == nil || data.Cookies["cf_clearance"] != "tok" {
		t.Fatalf("cache browser cookies = %+v err=%v", data, err)
	}
	entry := b.Cache.Get(cacheKey(url, ""))
	if entry == nil || entry.ExitIP == nil || *entry.ExitIP != "203.0.113.5" {
		t.Fatalf("cached entry exit IP = %+v", entry)
	}
	cached, err := b.GetOrGenerateCookies(ctx, url, "", false)
	if err != nil || cached == nil || cached.UserAgent != "BypassUA" {
		t.Fatalf("cached cookies hit = %+v err=%v", cached, err)
	}
	htmlURL := "https://example.com/html-page"
	html, err := b.GetOrGenerateHTML(ctx, htmlURL, "", true)
	if err != nil || html == nil {
		t.Fatalf("browser html cache fill = %+v err=%v", html, err)
	}
	html2, err := b.GetOrGenerateHTML(ctx, htmlURL, "", false)
	if err != nil || html2 == nil || html2.HTML != html.HTML {
		t.Fatalf("browser html cache hit = %+v err=%v", html2, err)
	}

	// Persistent challenge returns nil data without an error.
	cfgChallenge := cfg
	cfgChallenge.CacheEnabled = false
	cfgChallenge.CacheFile = filepath.Join(t.TempDir(), "cache2.json")
	cfgChallenge.ChallengeTimeout = 25 * time.Millisecond
	cfgChallenge.JobTimeout = time.Second
	challengeHandler := bypassBrowserHandler("Just a moment...", `<html><script>window._cf_chl_opt={}</script></html>`, "https://example.com/", "", "")
	cb := startFlareFakeBypasser(t, cfgChallenge, challengeHandler)
	blocked, err := cb.GetOrGenerateHTML(ctx, "https://example.com/blocked", "", true)
	if err != nil || blocked != nil {
		t.Fatalf("challenge result = %+v err=%v", blocked, err)
	}

	// Browser context creation failure returns nil data.
	cfgErr := cfg
	cfgErr.CacheEnabled = false
	cfgErr.CacheFile = filepath.Join(t.TempDir(), "cache3.json")
	cfgErr.JobTimeout = time.Second
	errHandler := func(req fakeCDPRequest) fakeCDPResult {
		if req.Method == "Target.createBrowserContext" {
			return fakeCDPResult{Error: &cdpError{Code: -1, Message: "context failed"}}
		}
		return fakeCDPResult{}
	}
	eb := startFlareFakeBypasser(t, cfgErr, errHandler)
	if data, err := eb.GetOrGenerateCookies(ctx, "https://example.com/page", "", true); data != nil || err != nil {
		t.Fatalf("browser context error result = %+v err=%v", data, err)
	}

	// Turnstile errors: no token and context failure both return nil, nil.
	cfgTurnstile := cfg
	cfgTurnstile.CacheEnabled = false
	cfgTurnstile.CacheFile = filepath.Join(t.TempDir(), "cache4.json")
	cfgTurnstile.TurnstilePoll = 5 * time.Millisecond
	cfgTurnstile.ClickCooldown = 5 * time.Millisecond
	noTokenHandler := bypassBrowserHandler("Example Domain", "<html>ok</html>", "https://example.com/", "", "")
	tb := startFlareFakeBypasser(t, cfgTurnstile, noTokenHandler)
	if tok, err := tb.GetTurnstileToken(ctx, TurnstileRequest{URL: "https://example.com/login", SiteKey: "key"}, 25*time.Millisecond); tok != nil || err != nil {
		t.Fatalf("no-token turnstile = %+v err=%v", tok, err)
	}
	cfgTurnstile.CacheFile = filepath.Join(t.TempDir(), "cache5.json")
	teb := startFlareFakeBypasser(t, cfgTurnstile, errHandler)
	if tok, err := teb.GetTurnstileToken(ctx, TurnstileRequest{URL: "https://example.com/login", SiteKey: "key"}, 100*time.Millisecond); tok != nil || err != nil {
		t.Fatalf("turnstile context error = %+v err=%v", tok, err)
	}
}

func TestHTTPFastPathAdditionalBranches(t *testing.T) {
	cfg := DefaultConfig()
	cfg.CacheEnabled = true
	cfg.CacheFile = filepath.Join(t.TempDir(), "cache.json")
	cfg.FetchMaxBytes = 1024
	b := newUnitBypasser(t, cfg)
	ctx := context.Background()
	if data, ok := b.tryHTTPFastPath(ctx, "://bad", "", fastPathIdentity{}, "fetch"); ok || data != nil {
		t.Fatal("invalid URL should not use fast path")
	}
	if data, ok := b.tryHTTPFastPath(ctx, "ftp://example.com/file", "", fastPathIdentity{}, "fetch"); ok || data != nil {
		t.Fatal("non-HTTP scheme should not use fast path")
	}
	if data, ok := b.tryHTTPFastPath(ctx, "https://example.com/file", "ftp://bad", fastPathIdentity{}, "fetch"); ok || data != nil {
		t.Fatal("invalid proxy should not use fast path")
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/server-error":
			w.WriteHeader(500)
			w.Write([]byte("error"))
		case "/empty":
			w.WriteHeader(204)
		case "/large":
			w.Write([]byte(strings.Repeat("x", 2048)))
		case "/gzip":
			w.Header().Set("Content-Type", "text/plain")
			w.Header().Set("Content-Encoding", "gzip")
			gw := gzip.NewWriter(w)
			_, _ = gw.Write([]byte("gz"))
			_ = gw.Close()
		case "/notype":
			w.Header()["Content-Type"] = nil
			w.Write([]byte("ok"))
		case "/waf":
			w.Header().Set("Content-Type", "text/plain")
			w.Write([]byte(`<html><head><title>Attention Required! | Cloudflare</title></head><body>Sorry, you have been blocked</body></html>`))
		default:
			w.Header().Set("Content-Type", "text/html")
			w.Write([]byte("<html><head><title>Fast</title></head><body>ok</body></html>"))
		}
	}))
	defer srv.Close()
	for _, path := range []string{"/server-error", "/empty", "/large"} {
		if data, ok := b.tryHTTPFastPath(ctx, srv.URL+path, "", fastPathIdentity{}, "fetch"); ok || data != nil {
			t.Fatalf("%s should be rejected: %+v", path, data)
		}
	}
	// A hard-block response is never returned as successful fast-path data.
	if data, ok := b.tryHTTPFastPath(ctx, srv.URL+"/waf", "", fastPathIdentity{}, "fetch"); ok || data != nil {
		t.Fatalf("waf fast path should be rejected: %+v", data)
	}
	// gzip body decompresses and default UA is supplied when cached UA is empty.
	data, ok := b.tryHTTPFastPath(ctx, srv.URL+"/gzip", "", fastPathIdentity{}, "fetch")
	if !ok || data == nil || string(data.Body) != "gz" || data.UserAgent == "" {
		t.Fatalf("gzip fast path = %+v ok=%v", data, ok)
	}
	// Empty content type falls back to octet-stream.
	cfg2 := cfg
	cfg2.FetchMaxBytes = 1024
	b2 := newUnitBypasser(t, cfg2)
	data, ok = b2.tryHTTPFastPath(ctx, srv.URL+"/notype", "", fastPathIdentity{Cookies: map[string]string{"cf_clearance": "v"}}, "fetch")
	if !ok || data == nil || data.ContentType != "application/octet-stream" || string(data.Body) != "ok" || data.Cookies["cf_clearance"] != "v" {
		t.Fatalf("notype fast path = %+v ok=%v", data, ok)
	}
	// Default HTML response succeeds and populates HTML field.
	data, ok = b2.tryHTTPFastPath(ctx, srv.URL+"/html", "", fastPathIdentity{UserAgent: "Cached-UA"}, "html")
	if !ok || data == nil || !strings.Contains(data.HTML, "Fast") || data.UserAgent != "Cached-UA" {
		t.Fatalf("html fast path = %+v ok=%v", data, ok)
	}
	// Proxy path forwards through the local upstream fake proxy.
	up := startTestUpstream(t, "")
	proxyData, ok := b2.tryHTTPFastPath(ctx, "http://example.com/file", up.URL(""), fastPathIdentity{}, "fetch")
	if !ok || proxyData == nil || !strings.Contains(string(proxyData.Body), "echo:GET http://example.com/file") {
		t.Fatalf("proxy fast path = %+v ok=%v", proxyData, ok)
	}
	if cookieHeader(nil) != "" || cookieHeader(map[string]string{}) != "" {
		t.Fatal("empty cookieHeader should be empty")
	}
	if extractHTMLTitle("<title>unclosed") != "" || extractHTMLTitle("<title>x") != "" {
		t.Fatal("unclosed title should be empty")
	}
}

func TestGetExitIPRelayedProxy(t *testing.T) {
	ipSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, "198.51.100.44")
	}))
	defer ipSrv.Close()
	up := startTestUpstream(t, "user:pass")
	cfg := DefaultConfig()
	cfg.IPCheckURL = ipSrv.URL
	cfg.IPCheckTimeout = 2 * time.Second
	b := newUnitBypasser(t, cfg)
	proxy := strings.Replace(up.URL(""), "http://", "http://user:pass@", 1)
	if got := b.getExitIP(context.Background(), proxy); got != "198.51.100.44" {
		t.Fatalf("relayed getExitIP = %q", got)
	}
}

func TestBypasserRedirectsForIPCheckDownloadAndFastPath(t *testing.T) {
	ctx := context.Background()

	t.Run("exit IP follows redirects", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == "/redirect" {
				http.Redirect(w, r, "/ip", http.StatusFound)
				return
			}
			fmt.Fprint(w, "198.51.100.77\n")
		}))
		defer srv.Close()
		cfg := DefaultConfig()
		cfg.IPCheckURL = srv.URL + "/redirect"
		cfg.IPCheckTimeout = time.Second
		b := newUnitBypasser(t, cfg)
		if got := b.getExitIP(ctx, ""); got != "198.51.100.77" {
			t.Fatalf("getExitIP followed redirect = %q", got)
		}
	})

	t.Run("download follows redirects and returns final URL", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.Path {
			case "/start":
				http.Redirect(w, r, "/hop", http.StatusFound)
			case "/hop":
				http.Redirect(w, r, "/files/doc", http.StatusMovedPermanently)
			case "/files/doc":
				w.Header().Set("Content-Type", "application/pdf")
				_, _ = w.Write([]byte("pdf"))
			default:
				http.NotFound(w, r)
			}
		}))
		defer srv.Close()
		cfg := DefaultConfig()
		cfg.DownloadTimeout = time.Second
		cfg.FetchMaxBytes = 1024
		b := newUnitBypasser(t, cfg)
		res, err := b.download(ctx, srv.URL+"/start", map[string]string{"cf_clearance": "tok"}, "UA", "", "https://ref.example/")
		if err != nil {
			t.Fatalf("download redirect error: %v", err)
		}
		if res.URL != srv.URL+"/files/doc" || res.StatusCode != 200 || res.ContentType != "application/pdf" || string(res.Body) != "pdf" {
			t.Fatalf("download redirect result = %+v", res)
		}
	})

	t.Run("HTML and fetch fast paths follow redirects", func(t *testing.T) {
		var hopHits, finalHits, fHopHits, fFinalHits atomic.Int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.Path {
			case "/start":
				http.Redirect(w, r, "/hop", http.StatusFound)
			case "/hop":
				hopHits.Add(1)
				http.Redirect(w, r, "/final", http.StatusMovedPermanently)
			case "/final":
				finalHits.Add(1)
				w.Header().Set("Content-Type", "text/html; charset=utf-8")
				_, _ = w.Write([]byte("<html><head><title>Final</title></head><body>final</body></html>"))
			case "/fstart":
				http.Redirect(w, r, "/fhop", http.StatusFound)
			case "/fhop":
				fHopHits.Add(1)
				http.Redirect(w, r, "/ffinal", http.StatusMovedPermanently)
			case "/ffinal":
				fFinalHits.Add(1)
				w.Header().Set("Content-Type", "application/octet-stream")
				_, _ = w.Write([]byte("bytes"))
			default:
				http.NotFound(w, r)
			}
		}))
		defer srv.Close()
		cfg := DefaultConfig()
		cfg.CacheEnabled = true
		cfg.CacheFile = filepath.Join(t.TempDir(), "cache.json")
		cfg.CookieTTL = time.Minute
		cfg.FetchMaxBytes = 1024
		b := newUnitBypasser(t, cfg)
		startURL := srv.URL + "/start"
		b.Cache.Set(cacheKey(startURL, ""), map[string]string{"cf_clearance": "cached"}, "CachedUA", time.Minute, nil)

		html, err := b.GetOrGenerateHTML(ctx, startURL, "", false)
		if err != nil || html == nil {
			t.Fatalf("GetOrGenerateHTML redirect = %+v err=%v", html, err)
		}
		if html.StatusCode != 200 || html.URL != srv.URL+"/final" || !strings.Contains(html.HTML, "final") {
			t.Fatalf("GetOrGenerateHTML redirect result = %+v", html)
		}
		if hopHits.Load() != 1 || finalHits.Load() != 1 {
			t.Fatalf("HTML redirect hits = hop:%d final:%d", hopHits.Load(), finalHits.Load())
		}

		fetched, err := b.FetchBytes(ctx, srv.URL+"/fstart", "", false)
		if err != nil || fetched == nil {
			t.Fatalf("FetchBytes redirect = %+v err=%v", fetched, err)
		}
		if fetched.StatusCode != 200 || fetched.URL != srv.URL+"/ffinal" || string(fetched.Body) != "bytes" {
			t.Fatalf("FetchBytes redirect result = %+v", fetched)
		}
		if fHopHits.Load() != 1 || fFinalHits.Load() != 1 {
			t.Fatalf("fetch redirect hits = hop:%d final:%d", fHopHits.Load(), fFinalHits.Load())
		}
	})
}
