package goandbypasscloudflare

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func liveBrowserConfig(t *testing.T) Config {
	t.Helper()
	if testing.Short() || os.Getenv("CF_TEST_LIVE") == "0" {
		t.Skip("live browser tests disabled")
	}
	cfg := DefaultConfig()
	if p, _, err := FindBrowser(cfg.BrowserPath); err != nil || p == "" {
		t.Skip("no browser binary available")
	}
	cfg.BrowserCount = 1
	cfg.Headless = true
	cfg.BrowserNoSandbox = true
	cfg.BrowserMaxJobs = 50
	cfg.JobTimeout = 30 * time.Second
	cfg.ChallengeTimeout = 2 * time.Second
	cfg.ChallengePoll = 50 * time.Millisecond
	cfg.HTMLSettlePoll = 50 * time.Millisecond
	cfg.HTMLSettleRounds = 2
	cfg.HTMLSettleMax = 2 * time.Second
	cfg.FetchMaxBytes = 1 << 20
	cfg.CacheEnabled = false
	cfg.CacheFile = t.TempDir() + "/cache.json"
	return cfg
}

func TestLiveBrowserCookiesHTMLFetchAndChallenge(t *testing.T) {
	cfg := liveBrowserConfig(t)
	var pageHits int
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/page":
			pageHits++
			http.SetCookie(w, &http.Cookie{Name: "foo", Value: "bar", Path: "/"})
			w.Header().Set("Content-Type", "text/html")
			w.Write([]byte("<html><head><title>Hello Page</title></head><body><p>hello world</p></body></html>"))
		case "/gate":
			http.SetCookie(w, &http.Cookie{Name: "cf_clearance", Value: "local-test", Path: "/"})
			w.Header().Set("Content-Type", "text/html")
			w.Write([]byte("<html><head><title>Just a Moment...</title></head><body><!-- cloudflare --><p>waiting</p><script>setTimeout(function(){document.title='Ready';},250)</script></body></html>"))
		case "/blocked":
			w.Header().Set("Content-Type", "text/html")
			w.Write([]byte("<html><head><title>Just a Moment...</title></head><body>cloudflare checking</body></html>"))
		case "/data":
			w.Header().Set("Content-Type", "application/json")
			w.Write([]byte(`{"ok":true,"items":[1,2,3]}`))
		case "/doc":
			w.Header().Set("Content-Type", "application/pdf")
			w.Write([]byte("%PDF-1.4\nfake"))
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	defer cancel()
	b, err := NewCFBypasser(cfg)
	if err != nil {
		t.Fatal(err)
	}
	if err := b.Start(ctx); err != nil {
		t.Skipf("browser launch unavailable in this environment: %v", err)
	}
	defer b.Cleanup()

	// Cookies
	data, err := b.GetOrGenerateCookies(ctx, srv.URL+"/page", "", true)
	if err != nil || data == nil {
		t.Fatalf("cookies failed: %v %+v", err, data)
	}
	if data.Cookies["foo"] != "bar" {
		t.Fatalf("cookie foo=bar missing: %v", data.Cookies)
	}
	if data.UserAgent == "" || strings.Contains(data.UserAgent, "HeadlessChrome") {
		t.Fatalf("unexpected UA: %q", data.UserAgent)
	}

	// HTML
	html, err := b.GetOrGenerateHTML(ctx, srv.URL+"/page", "", true)
	if err != nil || html == nil {
		t.Fatalf("html failed: %v %+v", err, html)
	}
	if !strings.Contains(html.HTML, "hello world") || !strings.HasSuffix(html.URL, "/page") {
		t.Fatalf("unexpected html %q url=%q", html.HTML, html.URL)
	}
	if html.StatusCode != 200 {
		t.Fatalf("html status = %d", html.StatusCode)
	}

	// Fetch JSON bytes
	fetched, err := b.FetchBytes(ctx, srv.URL+"/data", "", true)
	if err != nil || fetched == nil {
		t.Fatalf("fetch failed: %v %+v", err, fetched)
	}
	if fetched.StatusCode != 200 || !strings.HasPrefix(fetched.ContentType, "application/json") || string(fetched.Body) != `{"ok":true,"items":[1,2,3]}` {
		t.Fatalf("unexpected fetch: status=%d ct=%q body=%q", fetched.StatusCode, fetched.ContentType, fetched.Body)
	}

	// Fetch binary (non-HTML) must not navigate or follow.
	doc, err := b.FetchBytes(ctx, srv.URL+"/doc", "", true)
	if err != nil || doc == nil {
		t.Fatalf("fetch doc failed: %v %+v", err, doc)
	}
	if doc.StatusCode != 200 || doc.ContentType != "application/pdf" || string(doc.Body) != "%PDF-1.4\nfake" {
		t.Fatalf("unexpected doc fetch: %+v", doc)
	}

	// Challenge page that resolves after a title change.
	gate, err := b.GetOrGenerateHTML(ctx, srv.URL+"/gate", "", true)
	if err != nil || gate == nil {
		t.Fatalf("gate html failed: %v %+v", err, gate)
	}
	if !strings.Contains(gate.HTML, "waiting") {
		t.Fatalf("gate html missing content: %q", gate.HTML)
	}

	// Persistent challenge must fail.
	blocked, err := b.GetOrGenerateHTML(ctx, srv.URL+"/blocked", "", true)
	if err != nil {
		t.Fatalf("blocked returned unexpected error: %v", err)
	}
	if blocked != nil {
		t.Fatalf("blocked challenge should return nil data, got %+v", blocked)
	}

	stats := b.PoolStats()
	if stats.Total != 1 || stats.Restarting != 0 || stats.Available != 1 {
		t.Fatalf("unexpected pool stats after jobs: %+v", stats)
	}
	if stats.Browsers[0].Jobs < 5 {
		t.Fatalf("expected at least 5 jobs, got %+v", stats.Browsers[0])
	}
}

func TestLiveTurnstileDummyKeys(t *testing.T) {
	if os.Getenv("CF_TEST_TURNSTILE_LIVE") != "1" {
		t.Skip("set CF_TEST_TURNSTILE_LIVE=1 to run network-dependent Turnstile tests")
	}
	cfg := liveBrowserConfig(t)
	cfg.TurnstileTimeout = 20 * time.Second
	cfg.ClickCooldown = 500 * time.Millisecond
	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	defer cancel()
	b, err := NewCFBypasser(cfg)
	if err != nil {
		t.Fatal(err)
	}
	if err := b.Start(ctx); err != nil {
		t.Fatal(err)
	}
	defer b.Cleanup()

	for _, key := range []string{"1x00000000000000000000AA", "3x00000000000000000000FF"} {
		token, err := b.GetTurnstileToken(ctx, TurnstileRequest{URL: "https://example.com", SiteKey: key}, 20*time.Second)
		if err != nil || token == nil || token.Token == "" {
			t.Fatalf("sitekey %s: token=%+v err=%v", key, token, err)
		}
		t.Logf("sitekey %s solved in %.2fs", key, token.ElapsedTime)
	}
}

func TestLiveBrowserContextDisposeIsClean(t *testing.T) {
	cfg := liveBrowserConfig(t)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	browser, err := LaunchBrowser(ctx, cfg)
	if err != nil {
		t.Skipf("browser launch unavailable: %v", err)
	}
	defer browser.Quit()
	if !browser.Alive() {
		t.Fatal("fresh browser should be alive")
	}
	for i := 0; i < 3; i++ {
		c, err := OpenContext(browser, "")
		if err != nil {
			t.Fatal(err)
		}
		if err := c.SetCookies(map[string]string{"a": "1"}, "https://example.com/"); err != nil {
			c.Dispose()
			t.Fatal(err)
		}
		c.Dispose()
		if browser.Dirty() {
			t.Fatal("clean dispose marked browser dirty")
		}
	}
	if !browser.Alive() {
		t.Fatal("browser died during context lifecycle")
	}
}

func TestLiveBrowserPerContextProxy(t *testing.T) {
	cfg := liveBrowserConfig(t)
	ctx, cancel := context.WithTimeout(context.Background(), 45*time.Second)
	defer cancel()
	browser, err := LaunchBrowser(ctx, cfg)
	if err != nil {
		t.Skipf("browser launch unavailable: %v", err)
	}
	defer browser.Quit()
	if browser.Kind() != browserKindCamoufox && browser.Kind() != browserKindCloak && browser.Kind() != browserKindChromium {
		t.Skipf("proxy context test supports CDP/Camoufox browsers, got %s", browser.Kind())
	}

	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html")
		w.Write([]byte("<html><head><title>Proxied Page</title></head><body>ok</body></html>"))
	}))
	defer target.Close()
	var proxyHits atomic.Int32
	var proxyMu sync.Mutex
	var proxiedURLs []string
	direct := &http.Transport{}
	defer direct.CloseIdleConnections()
	proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		proxyHits.Add(1)
		proxyMu.Lock()
		proxiedURLs = append(proxiedURLs, r.URL.String())
		proxyMu.Unlock()
		outReq := r.Clone(r.Context())
		outReq.RequestURI = ""
		if outReq.URL.IsAbs() {
			outReq.Host = outReq.URL.Host
		}
		outReq.Header.Del("Proxy-Connection")
		resp, err := direct.RoundTrip(outReq)
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadGateway)
			return
		}
		defer resp.Body.Close()
		for k, vals := range resp.Header {
			for _, v := range vals {
				w.Header().Add(k, v)
			}
		}
		w.WriteHeader(resp.StatusCode)
		_, _ = io.Copy(w, resp.Body)
	}))
	defer proxy.Close()

	c, err := OpenContext(browser, proxy.URL)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Dispose()
	p := c.Page()
	if err := p.Navigate(ctx, target.URL+"/via-proxy", 10*time.Second); err != nil {
		t.Fatal(err)
	}
	title, err := p.Title(ctx)
	if err != nil || title != "Proxied Page" {
		t.Fatalf("proxied page title=%q err=%v", title, err)
	}
	if proxyHits.Load() == 0 {
		t.Fatal("browser did not route the context through its proxy")
	}

	c2, err := OpenContext(browser, "")
	if err != nil {
		t.Fatal(err)
	}
	defer c2.Dispose()
	p2 := c2.Page()
	if err := p2.Navigate(ctx, target.URL+"/direct", 10*time.Second); err != nil {
		t.Fatal(err)
	}
	proxyMu.Lock()
	defer proxyMu.Unlock()
	for _, u := range proxiedURLs {
		if strings.Contains(u, "/direct") {
			t.Fatalf("non-proxied context traffic leaked through the previous context's proxy: %v", proxiedURLs)
		}
	}
}

func TestLiveRealCloudflareSites(t *testing.T) {
	if os.Getenv("CF_TEST_REAL_SITES") != "1" {
		t.Skip("set CF_TEST_REAL_SITES=1 to run live Cloudflare site tests")
	}
	cfg := liveBrowserConfig(t)
	cfg.ChallengeTimeout = 20 * time.Second
	cfg.JobTimeout = 45 * time.Second
	cfg.TLSProfile = ""
	ctx, cancel := context.WithTimeout(context.Background(), 120*time.Second)
	defer cancel()
	b, err := NewCFBypasser(cfg)
	if err != nil {
		t.Fatal(err)
	}
	if err := b.Start(ctx); err != nil {
		t.Fatal(err)
	}
	defer b.Cleanup()

	// radar.cloudflare.com is fronted by Cloudflare. Camoufox may pass without
	// an interactive challenge; in that case Cloudflare issues __cf_bm only.
	radarCookies, err := b.GetOrGenerateCookies(ctx, "https://radar.cloudflare.com", "", true)
	if err != nil || radarCookies == nil || radarCookies.UserAgent == "" {
		t.Fatalf("radar cookies failed: %+v err=%v", radarCookies, err)
	}
	if len(radarCookies.Cookies) == 0 {
		t.Fatalf("radar returned no cookies")
	}
	t.Logf("radar cookies: %d keys, cf_clearance=%v", len(radarCookies.Cookies), radarCookies.Cookies["cf_clearance"] != "")

	radarHTML, err := b.GetOrGenerateHTML(ctx, "https://radar.cloudflare.com", "", true)
	if err != nil || radarHTML == nil || !strings.Contains(radarHTML.HTML, "Cloudflare Radar") {
		t.Fatalf("radar html failed: err=%v data=%v", err, radarHTML != nil)
	}

	radarMirror, err := b.MirrorRequest(ctx, MirrorInput{
		Method: "GET", Hostname: "radar.cloudflare.com", Path: "/", BypassCache: true,
	})
	if err != nil || radarMirror == nil || radarMirror.StatusCode != 200 {
		t.Fatalf("radar mirror failed: status=%v err=%v", radarMirror, err)
	}

	// nowsecure.nl presents a real interactive Cloudflare challenge and issues
	// cf_clearance once cleared.
	clearance, err := b.GetOrGenerateCookies(ctx, "https://nowsecure.nl/", "", true)
	if err != nil || clearance == nil {
		t.Fatalf("nowsecure cookies failed: %+v err=%v", clearance, err)
	}
	if clearance.Cookies["cf_clearance"] == "" {
		t.Fatalf("nowsecure did not return cf_clearance: %v", clearance.Cookies)
	}
	t.Logf("nowsecure cf_clearance received (%d bytes)", len(clearance.Cookies["cf_clearance"]))

	nowHTML, err := b.GetOrGenerateHTML(ctx, "https://nowsecure.nl/", "", true)
	if err != nil || nowHTML == nil || nowHTML.StatusCode != 200 {
		t.Fatalf("nowsecure html failed: err=%v data=%v", err, nowHTML != nil)
	}
}
