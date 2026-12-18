package goandbypasscloudflare

import (
	"bytes"
	"compress/gzip"
	"compress/zlib"
	"context"
	"errors"
	"fmt"
	"io"
	"log"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/andybalholm/brotli"
	fhttp "github.com/bogdanfinn/fhttp"
	tlsclient "github.com/bogdanfinn/tls-client"
	"github.com/bogdanfinn/tls-client/profiles"
	"github.com/klauspost/compress/zstd"
)

// BrowserData is the result of a cookies, HTML or bytes job.
type BrowserData struct {
	Cookies     map[string]string
	UserAgent   string
	HTML        string
	URL         string
	StatusCode  int
	ContentType string
	Body        []byte
}

// TurnstileToken is the successful result of a Turnstile solve.
type TurnstileToken struct {
	Token       string
	UserAgent   string
	ElapsedTime float64
	Cookies     map[string]string
}

// CFBypasser runs Cloudflare bypass jobs on a pool of reused browsers with optional cookie caching.
type CFBypasser struct {
	cfg        Config
	Cache      *CookieCache
	Pool       *BrowserPool
	Relays     *RelayRegistry
	logger     *log.Logger
	inflight   sync.Map // key -> *sync.Mutex
	mirror     *RequestMirror
	mirrorOnce sync.Once
}

// NewCFBypasser constructs a bypasser. Call Start before sending requests.
func NewCFBypasser(cfg Config, opts ...PoolOption) (*CFBypasser, error) {
	pool, err := NewBrowserPool(cfg, opts...)
	if err != nil {
		return nil, err
	}
	if cfg.Locale == "" {
		cfg.Locale = "en-US"
	}
	return &CFBypasser{
		cfg:    cfg,
		Cache:  NewCookieCache(cfg.CacheFile, cfg.CacheEnabled, cfg.CookieTTL),
		Pool:   pool,
		Relays: NewRelayRegistry(),
		logger: log.Default(),
	}, nil
}

// Config returns the bypasser configuration.
func (b *CFBypasser) Config() Config { return b.cfg }

// CacheEnabled reports whether cookie caching is on.
func (b *CFBypasser) CacheEnabled() bool { return b.cfg.CacheEnabled }

// PoolStats returns the current browser pool status.
func (b *CFBypasser) PoolStats() PoolStats {
	if b.Pool == nil {
		return PoolStats{Browsers: []BrowserStats{}}
	}
	return b.Pool.Stats()
}

// CacheStats returns active and total cache entry counts.
func (b *CFBypasser) CacheStats() CacheStats { return b.Cache.Stats() }

// ClearCache removes every cache entry and returns how many were removed.
func (b *CFBypasser) ClearCache() int {
	n := b.Cache.Len()
	b.Cache.ClearAll()
	return n
}

// InvalidateCookies drops the cached cookies for a URL and proxy pair.
func (b *CFBypasser) InvalidateCookies(rawURL, proxy string) {
	b.Cache.Invalidate(cacheKey(rawURL, proxy))
}

// MirrorRequest replays a request through the TLS-impersonating mirror.
func (b *CFBypasser) MirrorRequest(ctx context.Context, input MirrorInput) (*MirrorResponse, error) {
	b.mirrorOnce.Do(func() {
		if b.mirror == nil {
			b.mirror = NewRequestMirror(b.cfg, b)
		}
	})
	return b.mirror.MirrorRequest(ctx, input)
}

func (b *CFBypasser) logf(format string, args ...any) {
	b.logger.Printf("goandbypasscloudflare: "+format, args...)
}

// Start launches the browser pool.
func (b *CFBypasser) Start(ctx context.Context) error { return b.Pool.Start(ctx) }

// Cleanup stops all browsers and closes relays.
func (b *CFBypasser) Cleanup() {
	if b.mirror != nil {
		b.mirror.Cleanup()
	}
	if b.Pool != nil {
		b.Pool.Stop()
	}
	if b.Relays != nil {
		b.Relays.CloseAll()
	}
}

func parseProxyURL(proxy string) (*url.URL, error) {
	if proxy == "" {
		return nil, nil
	}
	if !validProxy(proxy) {
		return nil, errors.New("unsupported scheme")
	}
	u, err := url.Parse(proxy)
	if err != nil || u.Scheme == "" || u.Hostname() == "" {
		return nil, errors.New("invalid proxy")
	}
	port, err := strconv.Atoi(u.Port())
	if err != nil || port < 1 || port > 65535 {
		return nil, errors.New("invalid port")
	}
	return u, nil
}

func (b *CFBypasser) resolveProxy(proxy string) (string, bool, error) {
	if proxy == "" {
		return "", false, nil
	}
	u, err := parseProxyURL(proxy)
	if err != nil {
		return "", false, fmt.Errorf("Invalid proxy, refusing to continue direct: %s", RedactProxy(proxy))
	}
	if needsRelay(proxy) {
		relayURL, err := b.Relays.Acquire(proxy)
		if err != nil {
			return "", false, err
		}
		return relayURL, true, nil
	}
	b.logf("Using proxy: %s://%s:%s", u.Scheme, u.Hostname(), u.Port())
	return proxy, false, nil
}

func (b *CFBypasser) inflightLock(key string) *sync.Mutex {
	m, _ := b.inflight.LoadOrStore(key, &sync.Mutex{})
	return m.(*sync.Mutex)
}

func (b *CFBypasser) isTrustworthy(cookies map[string]string, cfDetected bool) bool {
	if !cfDetected {
		return true
	}
	return cookies["cf_clearance"] != ""
}

// getExitIP fetches the current egress IP through the proxy (used by the optional IP check).
func (b *CFBypasser) getExitIP(proxy string) string {
	targetProxy := ""
	if proxy != "" {
		if needsRelay(proxy) {
			relayURL, err := b.Relays.Acquire(proxy)
			if err != nil {
				return ""
			}
			defer b.Relays.Release(proxy)
			targetProxy = relayURL
		} else {
			targetProxy = proxy
		}
	}
	sess, err := newHTTPClient(targetProxy, b.cfg.IPCheckTimeout, false)
	if err != nil {
		return ""
	}
	defer sess.Close()
	ctx, cancel := context.WithTimeout(context.Background(), b.cfg.IPCheckTimeout)
	defer cancel()
	req, err := fhttp.NewRequestWithContext(ctx, "GET", b.cfg.IPCheckURL, nil)
	if err != nil {
		return ""
	}
	resp, err := sess.Do(req)
	if err != nil {
		return ""
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 256))
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(raw))
}

func (b *CFBypasser) readValidCache(key, proxy string) *CacheEntry {
	if !b.cfg.CacheEnabled {
		return nil
	}
	cached := b.Cache.Get(key)
	if cached == nil {
		return nil
	}
	if b.cfg.IPCheckEnabled && cached.ExitIP != nil && *cached.ExitIP != "" {
		if current := b.getExitIP(proxy); current != "" && current != *cached.ExitIP {
			b.logf("Proxy exit IP changed (%s -> %s); invalidating cookies", *cached.ExitIP, current)
			b.Cache.Invalidate(key)
			return nil
		}
	}
	return cached
}

type jobResult struct {
	data       *BrowserData
	cfDetected bool
	err        error
}

func (b *CFBypasser) runJob(ctx context.Context, mode string, rawURL, proxyServer string, cachedCookies map[string]string) (*BrowserData, bool, error) {
	// Acquire a live browser; a dead idle slot is recycled and skipped.
	var lease *Lease
	for i := 0; i < 2; i++ {
		l, err := b.Pool.Acquire(ctx)
		if err != nil {
			return nil, false, err
		}
		if l.Alive() {
			lease = l
			break
		}
		l.Release(true)
	}
	if lease == nil {
		return nil, false, errors.New("no live browser available")
	}
	if b.cfg.JobTimeout <= 0 {
		b.cfg.JobTimeout = 120 * time.Second
	}
	jobCtx, cancel := context.WithTimeout(ctx, b.cfg.JobTimeout)
	ch := make(chan jobResult, 1)
	go func() {
		defer func() {
			if r := recover(); r != nil {
				ch <- jobResult{err: fmt.Errorf("browser job panic: %v", r)}
			}
		}()
		data, cf, err := b.job(jobCtx, lease.Browser(), mode, rawURL, proxyServer, cachedCookies)
		ch <- jobResult{data: data, cfDetected: cf, err: err}
	}()
	var res jobResult
	poison := false
	select {
	case res = <-ch:
		if res.err != nil {
			poison = true
		}
	case <-jobCtx.Done():
		cancel()
		poison = true
		res.err = fmt.Errorf("browser job for %s exceeded %s", rawURL, b.cfg.JobTimeout)
		b.logf("%v; restarting that browser", res.err)
	}
	cancel()
	lease.Release(poison)
	if res.err != nil {
		if poison && strings.Contains(res.err.Error(), "exceeded") {
			return nil, false, nil
		}
		return nil, false, res.err
	}
	return res.data, res.cfDetected, nil
}

func (b *CFBypasser) job(ctx context.Context, browser *Browser, mode, rawURL, proxyServer string, cachedCookies map[string]string) (*BrowserData, bool, error) {
	if browser == nil {
		return nil, false, errors.New("no browser")
	}
	session, err := openContext(ctx, browser, proxyServer)
	if err != nil {
		return nil, false, err
	}
	defer session.Dispose()
	p := session.Page()
	if len(cachedCookies) > 0 {
		if err := session.SetCookies(cachedCookies, rawURL); err != nil {
			return nil, false, err
		}
	}
	target := rawURL
	if mode == "fetch" {
		target = originOf(rawURL)
	}
	result := Solve(ctx, p, b.cfg, target, b.logf)
	if !result.Success {
		return nil, result.CFDetected, nil
	}
	data := &BrowserData{StatusCode: result.Status}
	switch mode {
	case "html":
		html, err := p.StableHTML(ctx, b.cfg)
		if err != nil {
			return nil, result.CFDetected, err
		}
		data.HTML = html
		data.URL, _ = p.URL(ctx)
	case "fetch":
		status, ct, finalURL, body, err := p.FetchInPage(ctx, rawURL, b.cfg.FetchMaxBytes)
		if err != nil {
			return nil, result.CFDetected, err
		}
		data.StatusCode, data.ContentType, data.URL, data.Body = status, ct, finalURL, body
		if strings.HasPrefix(strings.ToLower(ct), "text/html") {
			if fileURL := FindFileURL(ctx, p, b.cfg, rawURL, b.logf, 6*time.Second, 25*time.Second); fileURL != "" {
				dl, err := b.download(ctx, fileURL, mustGetCookies(session), mustGetUA(ctx, session, p), proxyServer, rawURL)
				if err != nil {
					return nil, result.CFDetected, err
				}
				data.StatusCode, data.ContentType, data.URL, data.Body = dl.StatusCode, dl.ContentType, dl.URL, dl.Body
			}
		}
	}
	cookies, err := session.GetCookies()
	if err != nil {
		return nil, result.CFDetected, err
	}
	data.Cookies = cookies
	data.UserAgent = mustGetUA(ctx, session, p)
	return data, result.CFDetected, nil
}

func mustGetCookies(c *Context) map[string]string {
	cookies, err := c.GetCookies()
	if err != nil || cookies == nil {
		return map[string]string{}
	}
	return cookies
}

func mustGetUA(ctx context.Context, c *Context, p *Page) string {
	if ua, err := p.EvalString(ctx, "navigator.userAgent"); err == nil && ua != "" {
		return ua
	}
	if c != nil && c.browser != nil {
		return c.browser.UA
	}
	return ""
}

type downloadResult struct {
	StatusCode  int
	ContentType string
	URL         string
	Body        []byte
}

// decodeBody decodes Content-Encoding bodies that a TLS-impersonating client left untouched.
func decodeBody(body []byte, encoding string) []byte {
	enc := strings.ToLower(strings.TrimSpace(encoding))
	if enc == "" || enc == "identity" || len(body) == 0 {
		return body
	}
	try := func(dec func(io.Reader) (io.ReadCloser, error)) []byte {
		r, err := dec(bytes.NewReader(body))
		if err != nil {
			return nil
		}
		defer r.Close()
		out, err := io.ReadAll(r)
		if err != nil {
			return nil
		}
		return out
	}
	switch {
	case strings.Contains(enc, "gzip"):
		if out := try(func(r io.Reader) (io.ReadCloser, error) { return gzip.NewReader(r) }); out != nil {
			return out
		}
	case strings.Contains(enc, "br"):
		r := brotli.NewReader(bytes.NewReader(body))
		if out, err := io.ReadAll(r); err == nil {
			return out
		}
	case strings.Contains(enc, "zstd"):
		if zr, err := zstd.NewReader(bytes.NewReader(body)); err == nil {
			defer zr.Close()
			if out, err := io.ReadAll(zr); err == nil {
				return out
			}
		}
	case strings.Contains(enc, "deflate"):
		if out := try(func(r io.Reader) (io.ReadCloser, error) { return zlib.NewReader(r) }); out != nil {
			return out
		}
	}
	return body
}

func (b *CFBypasser) download(ctx context.Context, rawURL string, cookies map[string]string, userAgent, proxyServer, referer string) (*downloadResult, error) {
	sess, err := newHTTPClient(proxyServer, b.cfg.DownloadTimeout, false)
	if err != nil {
		return nil, err
	}
	defer sess.Close()
	dctx, cancel := context.WithTimeout(ctx, b.cfg.DownloadTimeout)
	defer cancel()
	req, err := fhttp.NewRequestWithContext(dctx, "GET", rawURL, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("User-Agent", userAgent)
	req.Header.Set("Referer", referer)
	if len(cookies) > 0 {
		parts := make([]string, 0, len(cookies))
		for k, v := range cookies {
			parts = append(parts, k+"="+v)
		}
		req.Header.Set("Cookie", strings.Join(parts, "; "))
	}
	resp, err := sess.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	limit := b.cfg.FetchMaxBytes
	if limit <= 0 {
		limit = 52428800
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, limit+1))
	if err != nil {
		return nil, err
	}
	if int64(len(body)) > limit {
		return nil, fmt.Errorf("fetch failed: too large (> %d bytes)", limit)
	}
	body = decodeBody(body, resp.Header.Get("Content-Encoding"))
	ct := resp.Header.Get("Content-Type")
	if ct == "" {
		ct = "application/octet-stream"
	}
	return &downloadResult{StatusCode: resp.StatusCode, ContentType: ct, URL: rawURL, Body: body}, nil
}

// GetOrGenerateCookies returns cached cookies or solves the challenge for rawURL.
func (b *CFBypasser) GetOrGenerateCookies(ctx context.Context, rawURL, proxy string, bypassCache bool) (*BrowserData, error) {
	return b.GetOrGenerateCookiesTimed(ctx, rawURL, proxy, bypassCache, time.Now())
}

// GetOrGenerateCookiesTimed is GetOrGenerateCookies with an explicit arrival timestamp,
// used to decide whether queued bypass_cache waiters may accept newly generated cookies.
func (b *CFBypasser) GetOrGenerateCookiesTimed(ctx context.Context, rawURL, proxy string, bypassCache bool, requestedAt time.Time) (*BrowserData, error) {
	key := cacheKey(rawURL, proxy)
	if !bypassCache {
		if cached := b.readValidCache(key, proxy); cached != nil {
			return &BrowserData{Cookies: cached.Cookies, UserAgent: cached.UserAgent}, nil
		}
	}
	if !b.cfg.CacheEnabled {
		return b.runInBrowser(ctx, rawURL, proxy, key, false, "cookies")
	}
	mu := b.inflightLock(key)
	mu.Lock()
	defer mu.Unlock()
	if cached := b.readValidCache(key, proxy); cached != nil {
		accept := !bypassCache
		if bypassCache {
			if ts, err := parseTime(cached.Timestamp); err == nil && !ts.Before(requestedAt) {
				accept = true
			}
		}
		if accept {
			return &BrowserData{Cookies: cached.Cookies, UserAgent: cached.UserAgent}, nil
		}
	}
	b.logf("Generating fresh cookies for %s...", key)
	return b.runInBrowser(ctx, rawURL, proxy, key, false, "cookies")
}

// GetOrGenerateHTML fetches fresh HTML while restoring cached cookies unless bypassCache is set.
func (b *CFBypasser) GetOrGenerateHTML(ctx context.Context, rawURL, proxy string, bypassCache bool) (*BrowserData, error) {
	return b.runInBrowser(ctx, rawURL, proxy, cacheKey(rawURL, proxy), !bypassCache, "html")
}

// FetchBytes fetches raw bytes in the browser after clearing the challenge.
func (b *CFBypasser) FetchBytes(ctx context.Context, rawURL, proxy string, bypassCache bool) (*BrowserData, error) {
	return b.runInBrowser(ctx, rawURL, proxy, cacheKey(rawURL, proxy), !bypassCache, "fetch")
}

// GetTurnstileToken solves a standalone Turnstile widget in a disposable browser context.
func (b *CFBypasser) GetTurnstileToken(ctx context.Context, req TurnstileRequest, timeout time.Duration) (*TurnstileToken, error) {
	if timeout <= 0 {
		timeout = b.cfg.TurnstileTimeout
	}
	if timeout <= 0 {
		timeout = 30 * time.Second
	}
	total := b.cfg.JobTimeout
	if total < timeout+15*time.Second {
		total = timeout + 15*time.Second
	}
	proxyServer, relayed, err := b.resolveProxy(req.Proxy)
	if err != nil {
		b.logf("Error solving Turnstile: %v", err)
		return nil, nil
	}
	if relayed {
		defer b.Relays.Release(req.Proxy)
	}
	var lease *Lease
	for i := 0; i < 2; i++ {
		l, err := b.Pool.Acquire(ctx)
		if err != nil {
			b.logf("Error solving Turnstile: %v", err)
			return nil, nil
		}
		if l.Alive() {
			lease = l
			break
		}
		l.Release(true)
	}
	if lease == nil {
		return nil, nil
	}
	jobCtx, cancel := context.WithTimeout(ctx, total)
	defer cancel()
	type tsRes struct {
		tok *TurnstileToken
		err error
	}
	ch := make(chan tsRes, 1)
	go func() {
		defer func() {
			if r := recover(); r != nil {
				ch <- tsRes{err: fmt.Errorf("turnstile job panic: %v", r)}
			}
		}()
		session, err := openContext(jobCtx, lease.Browser(), proxyServer)
		if err != nil {
			ch <- tsRes{err: err}
			return
		}
		defer session.Dispose()
		p := session.Page()
		res := InjectAndSolveTurnstile(jobCtx, p, b.cfg, req, timeout)
		if !res.Success || res.Token == "" {
			ch <- tsRes{tok: nil}
			return
		}
		cookies, _ := session.GetCookies()
		if cookies == nil {
			cookies = map[string]string{}
		}
		ch <- tsRes{tok: &TurnstileToken{Token: res.Token, UserAgent: mustGetUA(jobCtx, session, p), ElapsedTime: res.ElapsedSeconds, Cookies: cookies}}
	}()
	var out tsRes
	poison := false
	select {
	case out = <-ch:
		poison = out.err != nil
	case <-jobCtx.Done():
		poison = true
		out.err = fmt.Errorf("turnstile job for %s exceeded %s", req.URL, total)
	}
	cancel()
	lease.Release(poison)
	if out.err != nil {
		b.logf("Error solving Turnstile for %s: %v", req.URL, out.err)
		return nil, nil
	}
	return out.tok, nil
}

func (b *CFBypasser) runInBrowser(ctx context.Context, rawURL, proxy, key string, restore bool, mode string) (*BrowserData, error) {
	b.Cache.ClearExpired()
	var cachedCookies map[string]string
	if restore {
		if cached := b.readValidCache(key, proxy); cached != nil {
			cachedCookies = cached.Cookies
		}
	}
	proxyServer, relayed, err := b.resolveProxy(proxy)
	if err != nil {
		return nil, err
	}
	if relayed {
		defer b.Relays.Release(proxy)
	}
	data, cfDetected, err := b.runJob(ctx, mode, rawURL, proxyServer, cachedCookies)
	if err != nil {
		b.logf("Error running browser for %s: %v", rawURL, err)
		return nil, nil
	}
	if data == nil {
		return nil, nil
	}
	if !b.isTrustworthy(data.Cookies, cfDetected) {
		b.logf("CF detected but no cf_clearance cookie -- not caching")
		return nil, nil
	}
	if b.cfg.CacheEnabled {
		var exitIP *string
		if b.cfg.IPCheckEnabled {
			ip := b.getExitIP(proxy)
			exitIP = &ip
		}
		b.Cache.Set(key, data.Cookies, data.UserAgent, b.cfg.CookieTTL, exitIP)
	}
	return data, nil
}

// noopLogger silences tls-client internals.
type noopLogger struct{}

func (noopLogger) Debug(string, ...any) {}
func (noopLogger) Info(string, ...any)  {}
func (noopLogger) Warn(string, ...any)  {}
func (noopLogger) Error(string, ...any) {}

// newHTTPClient builds a Chrome-impersonating HTTP client for mirroring and downloads.
func newHTTPClient(proxy string, timeout time.Duration, followRedirects bool) (tlsclient.HttpClient, error) {
	opts := []tlsclient.HttpClientOption{
		tlsclient.WithClientProfile(profiles.Chrome_150),
		tlsclient.WithTimeoutMilliseconds(int(timeout / time.Millisecond)),
	}
	if timeout <= 0 {
		opts[1] = tlsclient.WithTimeoutSeconds(30)
	}
	if !followRedirects {
		opts = append(opts, tlsclient.WithNotFollowRedirects())
	}
	if proxy != "" {
		opts = append(opts, tlsclient.WithProxyUrl(proxy))
	}
	return tlsclient.NewHttpClient(noopLogger{}, opts...)
}
