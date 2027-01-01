package goandbypasscloudflare

import (
	"bytes"
	"compress/gzip"
	"compress/zlib"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/andybalholm/brotli"
	fhttp "github.com/bogdanfinn/fhttp"
	"github.com/klauspost/compress/zstd"
)

// BrowserData is the result of a cookies, HTML or bytes job.
type BrowserData struct {
	Cookies     map[string]string
	UserAgent   string
	ClientHints *ClientHints
	HTML        string
	URL         string
	StatusCode  int
	ContentType string
	Body        []byte
}

// ClientHints are the solving browser's low-entropy User-Agent client hints,
// as header values: what a Chromium browser sends as Sec-CH-UA,
// Sec-CH-UA-Mobile and Sec-CH-UA-Platform on a navigation. Firefox-based
// browsers have none.
type ClientHints struct {
	Brands   string `json:"sec_ch_ua"`
	Mobile   string `json:"sec_ch_ua_mobile"`
	Platform string `json:"sec_ch_ua_platform"`
}

func (h *ClientHints) valid() bool {
	return h != nil && h.Brands != "" && h.Mobile != "" && h.Platform != ""
}

// clone returns a copy of h that shares no memory with it; nil stays nil.
func (h *ClientHints) clone() *ClientHints {
	if h == nil {
		return nil
	}
	cp := *h
	return &cp
}

// secureContext reports whether Chrome treats u as a secure context, the
// only origins it sends client hints to: https, or a loopback host.
func secureContext(u *url.URL) bool {
	if u == nil {
		return false
	}
	if strings.EqualFold(u.Scheme, "https") {
		return true
	}
	host := strings.ToLower(u.Hostname())
	if host == "localhost" || strings.HasSuffix(host, ".localhost") {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

// clientHintsScript renders navigator.userAgentData as the three header
// values. Its brand list is the one the browser serializes into Sec-CH-UA,
// in the same order.
const clientHintsScript = `(() => {
  const d = navigator.userAgentData;
  if (!d || !Array.isArray(d.brands) || d.brands.length === 0) return "";
  return JSON.stringify({
    sec_ch_ua: d.brands.map(b => '"' + b.brand + '";v="' + b.version + '"').join(", "),
    sec_ch_ua_mobile: d.mobile ? "?1" : "?0",
    sec_ch_ua_platform: '"' + d.platform + '"',
  });
})()`

// clientHints reads the page's client hints, or nil when the browser has
// none (Camoufox) or the read fails.
func (b *CFBypasser) clientHints(ctx context.Context, p *Page) *ClientHints {
	if p == nil {
		return nil
	}
	raw, err := p.EvalString(ctx, clientHintsScript)
	if err != nil {
		b.log(ctx, slog.LevelDebug, "client hints unavailable", "error", safeErrorForLog(err))
		return nil
	}
	h := parseClientHints(raw)
	if h == nil && raw != "" {
		b.log(ctx, slog.LevelDebug, "client hints unparseable", "raw", truncateLogValue(raw, 1024))
	}
	return h
}

// parseClientHints decodes clientHintsScript's result: nil when it is empty
// or incomplete.
func parseClientHints(raw string) *ClientHints {
	var h ClientHints
	if raw == "" || json.Unmarshal([]byte(raw), &h) != nil || !h.valid() {
		return nil
	}
	return &h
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
	logger     *slog.Logger
	inflight   sync.Map // key -> *sync.Mutex
	mirror     *RequestMirror
	mirrorOnce sync.Once
	responses  *ResponseCache

	fastMu   sync.Mutex
	fastDoer mirrorDoer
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
	logger := resolveLogger(cfg)
	bf := &CFBypasser{
		cfg:       cfg,
		Cache:     NewCookieCache(cfg.CacheFile, cfg.CacheEnabled, cfg.CookieTTL),
		Pool:      pool,
		Relays:    NewRelayRegistry(),
		logger:    logger,
		responses: NewResponseCache(cfg.CookieTTL, 512, 64<<20),
	}
	bf.Cache.logger = logger
	bf.Pool.logger = logger
	bf.Relays.logger = logger
	return bf, nil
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
	if b.responses != nil {
		b.responses.Clear()
	}
	return n
}

// InvalidateCookies drops the cached cookies and responses for a URL and proxy pair.
func (b *CFBypasser) InvalidateCookies(rawURL, proxy string) {
	b.Cache.Invalidate(cacheKey(rawURL, proxy))
	if b.responses != nil {
		b.responses.Delete(responseCacheKey("html", rawURL, proxy))
		b.responses.Delete(responseCacheKey("fetch", rawURL, proxy))
		b.responses.Delete(responseCacheKey("flare", rawURL, proxy))
	}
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

func (b *CFBypasser) log(ctx context.Context, level slog.Level, msg string, args ...any) {
	traced(b.logger, ctx).Log(ctx, level, msg, args...)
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
	b.fastMu.Lock()
	if b.fastDoer != nil {
		b.fastDoer.Close()
		b.fastDoer = nil
	}
	b.fastMu.Unlock()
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

func (b *CFBypasser) resolveProxy(ctx context.Context, proxy string) (string, bool, error) {
	if proxy == "" {
		return "", false, nil
	}
	u, err := parseProxyURL(proxy)
	if err != nil {
		b.log(ctx, slog.LevelWarn, "invalid proxy configured", "proxy", RedactProxy(proxy))
		return "", false, fmt.Errorf("Invalid proxy, refusing to continue direct: %s", RedactProxy(proxy))
	}
	if needsRelay(proxy) {
		relayURL, err := b.Relays.Acquire(proxy)
		if err != nil {
			b.log(ctx, slog.LevelError, "proxy relay start failed", "proxy", RedactProxy(proxy), "error", safeErrorForLog(err))
			return "", false, err
		}
		b.log(ctx, slog.LevelDebug, "proxy configured", "scheme", u.Scheme, "host", u.Hostname(), "port", u.Port(), "relayed", true, "relay_addr", relayURL)
		return relayURL, true, nil
	}
	b.log(ctx, slog.LevelDebug, "proxy configured", "scheme", u.Scheme, "host", u.Hostname(), "port", u.Port(), "relayed", false)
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
func (b *CFBypasser) getExitIP(ctx context.Context, proxy string) string {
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
	sess, err := newHTTPClientWithPreset(targetProxy, b.cfg.IPCheckTimeout, true, tlsPresetForConfig(b.cfg))
	if err != nil {
		return ""
	}
	defer sess.Close()
	checkCtx, cancel := context.WithTimeout(ctx, b.cfg.IPCheckTimeout)
	defer cancel()
	req, err := fhttp.NewRequestWithContext(checkCtx, "GET", b.cfg.IPCheckURL, nil)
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

func (b *CFBypasser) readValidCache(ctx context.Context, key, proxy string) *CacheEntry {
	if !b.cfg.CacheEnabled {
		return nil
	}
	cached := b.Cache.Get(key)
	if cached == nil {
		b.log(ctx, slog.LevelDebug, "cookie cache miss", "cache_key", key)
		return nil
	}
	if b.cfg.IPCheckEnabled && cached.ExitIP != nil && *cached.ExitIP != "" {
		start := time.Now()
		current := b.getExitIP(ctx, proxy)
		if current != "" && current != *cached.ExitIP {
			b.log(ctx, slog.LevelWarn, "proxy exit IP changed; invalidating cached cookies", "cache_key", key, "cached_exit_ip", *cached.ExitIP, "current_exit_ip", current)
			b.Cache.Invalidate(key)
			return nil
		}
		b.log(ctx, slog.LevelDebug, "proxy exit IP verified", "cache_key", key, "exit_ip", current, "duration_ms", time.Since(start).Milliseconds())
	}
	b.log(ctx, slog.LevelDebug, "cookie cache hit", "cache_key", key, "expires_at", cached.ExpiresAt)
	return cached
}

type jobResult struct {
	data       *BrowserData
	cfDetected bool
	err        error
}

func (b *CFBypasser) runJob(ctx context.Context, mode string, rawURL, proxyServer string, cachedCookies map[string]string) (*BrowserData, bool, error) {
	start := time.Now()
	// Acquire a live browser; a dead idle slot is recycled and skipped.
	var lease *Lease
	acquireStart := time.Now()
	for i := 0; i < 2; i++ {
		l, err := b.Pool.Acquire(ctx)
		if err != nil {
			b.log(ctx, slog.LevelError, "browser acquire failed", "mode", mode, "url", sanitizeURLForLog(rawURL), "error", safeErrorForLog(err), "wait_ms", time.Since(acquireStart).Milliseconds())
			return nil, false, err
		}
		if l.Alive() {
			lease = l
			break
		}
		b.log(ctx, slog.LevelWarn, "discarding dead idle browser", "mode", mode, "attempt", i+1)
		l.Release(true)
	}
	if lease == nil {
		b.log(ctx, slog.LevelError, "no live browser available", "mode", mode, "url", sanitizeURLForLog(rawURL))
		return nil, false, errors.New("no live browser available")
	}
	pid := 0
	if lb := lease.Browser(); lb != nil {
		pid = lb.PID()
	}
	b.log(ctx, slog.LevelDebug, "browser acquired", "mode", mode, "url", sanitizeURLForLog(rawURL), "pid", pid, "wait_ms", time.Since(acquireStart).Milliseconds(), "restored_cookies", len(cachedCookies))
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
			poison = !errors.Is(res.err, ErrCloudflareBlocked)
		}
	case <-jobCtx.Done():
		cancel()
		poison = true
		res.err = fmt.Errorf("browser job for %s exceeded %s", sanitizeURLForLog(rawURL), b.cfg.JobTimeout)
		b.log(ctx, slog.LevelError, "browser job timed out; browser will be restarted", "mode", mode, "url", sanitizeURLForLog(rawURL), "pid", pid, "timeout", b.cfg.JobTimeout.String(), "error", safeErrorForLog(res.err))
	}
	cancel()
	lease.Release(poison)
	if res.err != nil {
		if poison && strings.Contains(res.err.Error(), "exceeded") {
			return nil, false, nil
		}
		level := slog.LevelError
		if errors.Is(res.err, ErrCloudflareBlocked) {
			level = slog.LevelWarn
		}
		b.log(ctx, level, "browser job failed", "mode", mode, "url", sanitizeURLForLog(rawURL), "pid", pid, "duration_ms", time.Since(start).Milliseconds(), "poisoned", poison, "error", safeErrorForLog(res.err))
		return nil, false, res.err
	}
	attrs := []any{"mode", mode, "url", sanitizeURLForLog(rawURL), "pid", pid, "cf_detected", res.cfDetected, "duration_ms", time.Since(start).Milliseconds()}
	if res.data != nil {
		attrs = append(attrs, "status_code", res.data.StatusCode, "cookies_count", len(res.data.Cookies), "bytes", len(res.data.Body)+len(res.data.HTML))
	}
	b.log(ctx, slog.LevelDebug, "browser job completed", attrs...)
	return res.data, res.cfDetected, nil
}

func (b *CFBypasser) job(ctx context.Context, browser *Browser, mode, rawURL, proxyServer string, cachedCookies map[string]string) (*BrowserData, bool, error) {
	if browser == nil {
		return nil, false, errors.New("no browser")
	}
	ctxStart := time.Now()
	session, err := openContext(ctx, browser, proxyServer)
	if err != nil {
		b.log(ctx, slog.LevelError, "browser context open failed", "mode", mode, "url", sanitizeURLForLog(rawURL), "pid", browser.PID(), "error", safeErrorForLog(err))
		return nil, false, err
	}
	defer session.Dispose()
	b.log(ctx, slog.LevelDebug, "browser context opened", "mode", mode, "url", sanitizeURLForLog(rawURL), "pid", browser.PID(), "context_id", session.ID(), "restored_cookies", len(cachedCookies))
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
	logf := func(format string, args ...any) {
		b.log(ctx, slog.LevelDebug, fmt.Sprintf(format, args...), "stage", "challenge")
	}
	result := Solve(ctx, p, b.cfg, target, logf)
	if !result.Success {
		if result.Blocked {
			b.log(ctx, slog.LevelWarn, "cloudflare hard block detected", "mode", mode, "url", sanitizeURLForLog(rawURL), "status_code", result.Status, "duration_ms", time.Since(ctxStart).Milliseconds())
			return nil, false, ErrCloudflareBlocked
		}
		b.log(ctx, slog.LevelWarn, "challenge not solved", "mode", mode, "url", sanitizeURLForLog(rawURL), "cf_detected", result.CFDetected, "status_code", result.Status, "duration_ms", time.Since(ctxStart).Milliseconds())
		return nil, result.CFDetected, nil
	}
	b.log(ctx, slog.LevelDebug, "challenge solved", "mode", mode, "url", sanitizeURLForLog(rawURL), "cf_detected", result.CFDetected, "status_code", result.Status, "duration_ms", time.Since(ctxStart).Milliseconds())
	data := &BrowserData{StatusCode: result.Status}
	switch mode {
	case "html":
		settleStart := time.Now()
		html, err := p.StableHTML(ctx, b.cfg)
		if err != nil {
			return nil, result.CFDetected, err
		}
		data.HTML = html
		data.URL, _ = p.URL(ctx)
		b.log(ctx, slog.LevelDebug, "html captured", "url", sanitizeURLForLog(rawURL), "final_url", sanitizeURLForLog(data.URL), "bytes", len(html), "duration_ms", time.Since(settleStart).Milliseconds())
	case "fetch":
		fetchStart := time.Now()
		status, ct, finalURL, body, err := p.FetchInPage(ctx, rawURL, b.cfg.FetchMaxBytes)
		if err != nil {
			return nil, result.CFDetected, err
		}
		data.StatusCode, data.ContentType, data.URL, data.Body = status, ct, finalURL, body
		b.log(ctx, slog.LevelDebug, "in-page fetch completed", "url", sanitizeURLForLog(rawURL), "final_url", sanitizeURLForLog(finalURL), "status_code", status, "content_type", ct, "bytes", len(body), "duration_ms", time.Since(fetchStart).Milliseconds())
		if isHardBlockResponse(ct, body) {
			b.log(ctx, slog.LevelWarn, "cloudflare hard block detected", "mode", mode, "url", sanitizeURLForLog(rawURL), "status_code", status, "duration_ms", time.Since(ctxStart).Milliseconds())
			return nil, false, ErrCloudflareBlocked
		}
		if strings.HasPrefix(strings.ToLower(ct), "text/html") {
			fileStart := time.Now()
			if fileURL := FindFileURL(ctx, p, b.cfg, rawURL, logf, 6*time.Second, 25*time.Second); fileURL != "" {
				b.log(ctx, slog.LevelDebug, "file redirect detected", "url", sanitizeURLForLog(rawURL), "file_url", sanitizeURLForLog(fileURL), "duration_ms", time.Since(fileStart).Milliseconds())
				dl, err := b.download(ctx, fileURL, mustGetCookies(session, rawURL), mustGetUA(ctx, session, p), proxyServer, rawURL)
				if err != nil {
					return nil, result.CFDetected, err
				}
				data.StatusCode, data.ContentType, data.URL, data.Body = dl.StatusCode, dl.ContentType, dl.URL, dl.Body
				b.log(ctx, slog.LevelDebug, "file downloaded", "file_url", sanitizeURLForLog(fileURL), "status_code", dl.StatusCode, "content_type", dl.ContentType, "bytes", len(dl.Body))
			}
		}
	}
	cookies, err := session.GetCookiesForURL(rawURL)
	if err != nil {
		return nil, result.CFDetected, err
	}
	data.Cookies = cookies
	data.UserAgent = mustGetUA(ctx, session, p)
	data.ClientHints = b.clientHints(ctx, p)
	return data, result.CFDetected, nil
}

func mustGetCookies(c *Context, rawURL string) map[string]string {
	cookies, err := c.GetCookiesForURL(rawURL)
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
	start := time.Now()
	b.log(ctx, slog.LevelDebug, "downloading redirected file", "url", sanitizeURLForLog(rawURL))
	sess, err := newHTTPClientWithPreset(proxyServer, b.cfg.DownloadTimeout, true, tlsPresetForConfig(b.cfg))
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
	var resp *fhttp.Response
	finalURL := rawURL
	if hd, ok := sess.(*httpcloakDoer); ok {
		resp, finalURL, err = hd.doWithFinalURL(req)
	} else {
		resp, err = sess.Do(req)
	}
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
	if finalURL == "" {
		finalURL = rawURL
	}
	if isHardBlockResponse(ct, body) {
		b.log(ctx, slog.LevelWarn, "cloudflare hard block detected", "url", sanitizeURLForLog(rawURL), "status_code", resp.StatusCode, "duration_ms", time.Since(start).Milliseconds())
		return nil, ErrCloudflareBlocked
	}
	b.log(ctx, slog.LevelDebug, "file download completed", "url", sanitizeURLForLog(rawURL), "status_code", resp.StatusCode, "content_type", ct, "bytes", len(body), "duration_ms", time.Since(start).Milliseconds())
	return &downloadResult{StatusCode: resp.StatusCode, ContentType: ct, URL: finalURL, Body: body}, nil
}

// GetOrGenerateCookies returns cached cookies or solves the challenge for rawURL.
func (b *CFBypasser) GetOrGenerateCookies(ctx context.Context, rawURL, proxy string, bypassCache bool) (*BrowserData, error) {
	return b.GetOrGenerateCookiesTimed(ctx, rawURL, proxy, bypassCache, time.Now())
}

// GetOrGenerateCookiesTimed is GetOrGenerateCookies with an explicit arrival timestamp,
// used to decide whether queued bypass_cache waiters may accept newly generated cookies.
func (b *CFBypasser) GetOrGenerateCookiesTimed(ctx context.Context, rawURL, proxy string, bypassCache bool, requestedAt time.Time) (*BrowserData, error) {
	key := cacheKey(rawURL, proxy)
	b.log(ctx, slog.LevelDebug, "cookie lookup started", "url", sanitizeURLForLog(rawURL), "proxy", safeProxyForLog(proxy), "bypass_cache", bypassCache, "cache_enabled", b.cfg.CacheEnabled, "cache_key", key)
	if !bypassCache {
		if cached := b.readValidCache(ctx, key, proxy); cached != nil {
			markDashboardCacheHit(ctx, "cookies")
			b.log(ctx, slog.LevelInfo, "cookies served from cache", "url", sanitizeURLForLog(rawURL), "cache_key", key, "cookies_count", len(cached.Cookies))
			return &BrowserData{Cookies: cached.Cookies, UserAgent: cached.UserAgent, ClientHints: cached.ClientHints}, nil
		}
	}
	if !b.cfg.CacheEnabled {
		markDashboardCacheDisabled(ctx)
		return b.runInBrowser(ctx, rawURL, proxy, key, false, "cookies")
	}
	mu := b.inflightLock(key)
	waitStart := time.Now()
	mu.Lock()
	defer mu.Unlock()
	if waited := time.Since(waitStart); waited > time.Millisecond {
		b.log(ctx, slog.LevelDebug, "waited for in-flight cookie generation", "cache_key", key, "wait_ms", waited.Milliseconds())
	}
	if cached := b.readValidCache(ctx, key, proxy); cached != nil {
		accept := !bypassCache
		if bypassCache {
			if ts, err := parseTime(cached.Timestamp); err == nil && !ts.Before(requestedAt) {
				accept = true
			}
		}
		if accept {
			markDashboardCacheHit(ctx, "cookies")
			b.log(ctx, slog.LevelInfo, "cookies served from cache after wait", "url", sanitizeURLForLog(rawURL), "cache_key", key, "cookies_count", len(cached.Cookies))
			return &BrowserData{Cookies: cached.Cookies, UserAgent: cached.UserAgent, ClientHints: cached.ClientHints}, nil
		}
	}
	b.log(ctx, slog.LevelDebug, "generating fresh cookies", "cache_key", key, "url", sanitizeURLForLog(rawURL))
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
	start := time.Now()
	b.log(ctx, slog.LevelDebug, "turnstile job starting", "url", sanitizeURLForLog(req.URL), "sitekey", req.SiteKey, "proxy", safeProxyForLog(req.Proxy), "timeout", timeout.String())
	proxyServer, relayed, err := b.resolveProxy(ctx, req.Proxy)
	if err != nil {
		b.log(ctx, slog.LevelError, "turnstile proxy setup failed", "url", sanitizeURLForLog(req.URL), "error", safeErrorForLog(err))
		return nil, nil
	}
	if relayed {
		defer b.Relays.Release(req.Proxy)
	}
	var lease *Lease
	acquireStart := time.Now()
	for i := 0; i < 2; i++ {
		l, err := b.Pool.Acquire(ctx)
		if err != nil {
			b.log(ctx, slog.LevelError, "turnstile browser acquire failed", "url", sanitizeURLForLog(req.URL), "error", safeErrorForLog(err), "wait_ms", time.Since(acquireStart).Milliseconds())
			return nil, nil
		}
		if l.Alive() {
			lease = l
			break
		}
		b.log(ctx, slog.LevelWarn, "discarding dead idle browser for turnstile", "attempt", i+1)
		l.Release(true)
	}
	if lease == nil {
		b.log(ctx, slog.LevelWarn, "no live browser available for turnstile", "url", sanitizeURLForLog(req.URL))
		return nil, nil
	}
	pid := 0
	if lb := lease.Browser(); lb != nil {
		pid = lb.PID()
	}
	b.log(ctx, slog.LevelDebug, "turnstile browser acquired", "url", sanitizeURLForLog(req.URL), "pid", pid, "wait_ms", time.Since(acquireStart).Milliseconds())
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
		if res.Blocked {
			ch <- tsRes{err: ErrCloudflareBlocked}
			return
		}
		if !res.Success || res.Token == "" {
			ch <- tsRes{tok: nil}
			return
		}
		cookies, _ := session.GetCookiesForURL(req.URL)
		if cookies == nil {
			cookies = map[string]string{}
		}
		ch <- tsRes{tok: &TurnstileToken{Token: res.Token, UserAgent: mustGetUA(jobCtx, session, p), ElapsedTime: res.ElapsedSeconds, Cookies: cookies}}
	}()
	var out tsRes
	poison := false
	select {
	case out = <-ch:
		poison = out.err != nil && !errors.Is(out.err, ErrCloudflareBlocked)
	case <-jobCtx.Done():
		poison = true
		out.err = fmt.Errorf("turnstile job for %s exceeded %s", sanitizeURLForLog(req.URL), total)
		b.log(ctx, slog.LevelError, "turnstile job timed out; browser will be restarted", "url", sanitizeURLForLog(req.URL), "pid", pid, "timeout", total.String())
	}
	cancel()
	lease.Release(poison)
	if out.err != nil {
		if errors.Is(out.err, ErrCloudflareBlocked) {
			b.log(ctx, slog.LevelWarn, "cloudflare hard block detected", "mode", "turnstile", "url", sanitizeURLForLog(req.URL), "pid", pid, "duration_ms", time.Since(start).Milliseconds())
			return nil, out.err
		}
		b.log(ctx, slog.LevelError, "turnstile job failed", "url", sanitizeURLForLog(req.URL), "pid", pid, "duration_ms", time.Since(start).Milliseconds(), "error", safeErrorForLog(out.err))
		return nil, nil
	}
	if out.tok != nil {
		b.log(ctx, slog.LevelDebug, "turnstile job completed", "url", sanitizeURLForLog(req.URL), "pid", pid, "elapsed_time_s", out.tok.ElapsedTime, "cookies_count", len(out.tok.Cookies))
	} else {
		b.log(ctx, slog.LevelWarn, "turnstile job returned no token", "url", sanitizeURLForLog(req.URL), "pid", pid, "duration_ms", time.Since(start).Milliseconds())
	}
	return out.tok, nil
}

func (b *CFBypasser) runInBrowser(ctx context.Context, rawURL, proxy, key string, restore bool, mode string) (*BrowserData, error) {
	if !b.cfg.CacheEnabled {
		markDashboardCacheDisabled(ctx)
	} else {
		markDashboardCacheMiss(ctx)
	}
	b.Cache.ClearExpired()
	if b.responses != nil {
		b.responses.ClearExpired()
	}
	respKey := responseCacheKey(mode, rawURL, proxy)
	if restore && b.cfg.CacheEnabled && (mode == "html" || mode == "fetch") {
		if cached := b.responses.Get(respKey); cached != nil {
			markDashboardCacheHit(ctx, "response")
			b.log(ctx, slog.LevelInfo, "response served from cache", "mode", mode, "url", sanitizeURLForLog(rawURL), "bytes", len(cached.HTML)+len(cached.Body))
			return cached, nil
		}
	}
	b.log(ctx, slog.LevelDebug, "browser bypass starting", "mode", mode, "url", sanitizeURLForLog(rawURL), "proxy", safeProxyForLog(proxy), "restore_cache", restore, "cache_key", key)
	var cachedID fastPathIdentity
	if restore {
		if cached := b.readValidCache(ctx, key, proxy); cached != nil {
			cachedID = fastPathIdentity{Cookies: cached.Cookies, UserAgent: cached.UserAgent, Hints: cached.ClientHints}
			markDashboardCacheHit(ctx, "cookies")
			b.log(ctx, slog.LevelDebug, "restored cached cookies into browser", "mode", mode, "cache_key", key, "cookies_count", len(cachedID.Cookies))
		}
	}
	if restore && (mode == "html" || mode == "fetch") {
		if data, ok := b.tryHTTPFastPath(ctx, rawURL, proxy, cachedID, mode); ok {
			if !isCacheableStatus(data.StatusCode) {
				b.InvalidateCookies(rawURL, proxy)
				b.log(ctx, slog.LevelDebug, "http fast path response not cached", "mode", mode, "url", sanitizeURLForLog(rawURL), "status_code", data.StatusCode)
			} else if b.cfg.CacheEnabled {
				if b.responses != nil {
					b.responses.Set(respKey, data, b.cfg.CookieTTL)
				}
				if len(data.Cookies) > 0 {
					b.Cache.SetWithHostnameAndHints(dashboardDomainFromURL(rawURL), key, data.Cookies, data.UserAgent, data.ClientHints, b.cfg.CookieTTL, nil)
				}
			}
			b.log(ctx, slog.LevelDebug, "response completed via http fast path", "mode", mode, "url", sanitizeURLForLog(rawURL), "status_code", data.StatusCode, "bytes", len(data.HTML)+len(data.Body), "cookies_count", len(data.Cookies))
			return data, nil
		}
	}
	proxyServer, relayed, err := b.resolveProxy(ctx, proxy)
	if err != nil {
		return nil, err
	}
	if relayed {
		defer b.Relays.Release(proxy)
	}
	data, cfDetected, err := b.runJob(ctx, mode, rawURL, proxyServer, cachedID.Cookies)
	if err != nil {
		if errors.Is(err, ErrCloudflareBlocked) {
			b.InvalidateCookies(rawURL, proxy)
			b.log(ctx, slog.LevelWarn, "browser bypass blocked", "mode", mode, "url", sanitizeURLForLog(rawURL), "error", safeErrorForLog(err))
			return nil, err
		}
		b.log(ctx, slog.LevelError, "browser bypass failed", "mode", mode, "url", sanitizeURLForLog(rawURL), "error", safeErrorForLog(err))
		return nil, nil
	}
	if data == nil {
		b.log(ctx, slog.LevelWarn, "browser bypass returned no data", "mode", mode, "url", sanitizeURLForLog(rawURL), "cf_detected", cfDetected)
		return nil, nil
	}
	if !b.isTrustworthy(data.Cookies, cfDetected) {
		b.log(ctx, slog.LevelWarn, "cloudflare detected but cf_clearance missing; discarding result", "mode", mode, "url", sanitizeURLForLog(rawURL), "cf_detected", cfDetected, "cookies_count", len(data.Cookies))
		return nil, nil
	}
	if !isCacheableStatus(data.StatusCode) {
		b.InvalidateCookies(rawURL, proxy)
		b.log(ctx, slog.LevelDebug, "browser bypass response not cached", "mode", mode, "url", sanitizeURLForLog(rawURL), "status_code", data.StatusCode)
	} else if b.cfg.CacheEnabled {
		var exitIP *string
		if b.cfg.IPCheckEnabled {
			ip := b.getExitIP(ctx, proxy)
			exitIP = &ip
		}
		b.Cache.SetWithHostnameAndHints(dashboardDomainFromURL(rawURL), key, data.Cookies, data.UserAgent, data.ClientHints, b.cfg.CookieTTL, exitIP)
		if b.responses != nil && (mode == "html" || mode == "fetch") {
			b.responses.Set(respKey, data, b.cfg.CookieTTL)
		}
		b.log(ctx, slog.LevelDebug, "cookies cached", "cache_key", key, "cookies_count", len(data.Cookies), "ttl", b.cfg.CookieTTL.String(), "ip_checked", b.cfg.IPCheckEnabled)
	}
	return data, nil
}

func isCacheableStatus(status int) bool {
	return status >= 200 && status < 300
}

func responseCacheKey(mode, rawURL, proxy string) string {
	return md5Hex(mode + "\x00" + rawURL + "\x00" + proxy)
}

// fastPathIdentity is the solved browser identity the HTTP fast path replays:
// its cookies, User-Agent and client hints.
type fastPathIdentity struct {
	Cookies   map[string]string
	UserAgent string
	Hints     *ClientHints
}

func (b *CFBypasser) tryHTTPFastPath(ctx context.Context, rawURL, proxy string, id fastPathIdentity, mode string) (*BrowserData, bool) {
	u, err := url.Parse(rawURL)
	if err != nil || (!strings.EqualFold(u.Scheme, "https") && !strings.EqualFold(u.Scheme, "http")) {
		return nil, false
	}
	start := time.Now()
	proxyServer, relayed, err := b.resolveProxy(ctx, proxy)
	if err != nil {
		return nil, false
	}
	if relayed {
		defer b.Relays.Release(proxy)
	}
	preset := tlsPresetForConfig(b.cfg)
	timeout := 6 * time.Second
	var doer mirrorDoer
	var closeDoer func()
	if proxy == "" {
		b.fastMu.Lock()
		if b.fastDoer == nil {
			created, err := newHTTPClientWithPreset("", timeout, true, preset)
			if err == nil {
				b.fastDoer = created
			}
		}
		doer = b.fastDoer
		b.fastMu.Unlock()
		if doer == nil {
			return nil, false
		}
	} else {
		created, err := newHTTPClientWithPreset(proxyServer, timeout, true, preset)
		if err != nil {
			return nil, false
		}
		doer = created
		closeDoer = created.Close
	}
	if closeDoer != nil {
		defer closeDoer()
	}
	reqCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	req, err := fhttp.NewRequestWithContext(reqCtx, "GET", rawURL, nil)
	if err != nil {
		return nil, false
	}
	chromeStyle := strings.Contains(strings.ToLower(preset), "chrome")
	ua := strings.TrimSpace(id.UserAgent)
	if ua == "" {
		if chromeStyle {
			ua = "Mozilla/5.0 (X11; Linux x86_64) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/159.0.0.0 Safari/537.36"
		} else {
			ua = "Mozilla/5.0 (X11; Linux x86_64; rv:159.0) Gecko/20100101 Firefox/159.0"
		}
	}
	req.Header.Set("User-Agent", ua)
	var headerSet [][2]string
	if chromeStyle {
		var hints *ClientHints
		if secureContext(u) {
			hints = id.Hints
		}
		headerSet = chromeHeaders(b.cfg.Locale, hints)
	} else {
		headerSet = firefoxHeaders(b.cfg.Locale)
	}
	for _, h := range headerSet {
		req.Header.Set(h[0], h[1])
	}
	if len(id.Cookies) > 0 {
		req.Header.Set("Cookie", cookieHeader(id.Cookies))
	}
	var resp *fhttp.Response
	finalURL := rawURL
	if hd, ok := doer.(*httpcloakDoer); ok {
		resp, finalURL, err = hd.doWithFinalURL(req)
	} else {
		resp, err = doer.Do(req)
	}
	if err != nil {
		b.log(ctx, slog.LevelDebug, "http fast path failed", "mode", mode, "url", sanitizeURLForLog(rawURL), "error", safeErrorForLog(err), "duration_ms", time.Since(start).Milliseconds())
		return nil, false
	}
	defer resp.Body.Close()
	limit := b.cfg.FetchMaxBytes
	if limit <= 0 {
		limit = 50 << 20
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, limit+1))
	if err != nil || int64(len(body)) > limit {
		return nil, false
	}
	body = decodeBody(body, resp.Header.Get("Content-Encoding"))
	if resp.StatusCode < 200 || resp.StatusCode >= 300 || len(body) == 0 {
		b.log(ctx, slog.LevelDebug, "http fast path rejected", "mode", mode, "url", sanitizeURLForLog(rawURL), "status_code", resp.StatusCode, "bytes", len(body), "duration_ms", time.Since(start).Milliseconds())
		return nil, false
	}
	ct := resp.Header.Get("Content-Type")
	if ct == "" {
		ct = "application/octet-stream"
	}
	lowerCT := strings.ToLower(ct)
	if isHardBlockResponse(ct, body) {
		b.log(ctx, slog.LevelDebug, "http fast path hit hard block", "mode", mode, "url", sanitizeURLForLog(rawURL), "duration_ms", time.Since(start).Milliseconds())
		return nil, false
	}
	if mode == "html" || strings.HasPrefix(lowerCT, "text/html") || strings.HasPrefix(lowerCT, "application/xhtml") {
		htmlStr := string(body)
		if isChallengeDocument(extractHTMLTitle(htmlStr), htmlStr) {
			b.log(ctx, slog.LevelDebug, "http fast path hit challenge page", "mode", mode, "url", sanitizeURLForLog(rawURL), "duration_ms", time.Since(start).Milliseconds())
			return nil, false
		}
	}
	cookies := make(map[string]string, len(id.Cookies))
	for k, v := range id.Cookies {
		cookies[k] = v
	}
	for k, v := range parseSetCookieMap(resp.Header) {
		cookies[k] = v
	}
	if finalURL == "" {
		finalURL = rawURL
	}
	data := &BrowserData{StatusCode: resp.StatusCode, ContentType: ct, URL: finalURL, UserAgent: ua, ClientHints: id.Hints.clone(), Cookies: cookies}
	if mode == "html" {
		data.HTML = string(body)
	} else {
		data.Body = body
	}
	b.log(ctx, slog.LevelDebug, "http fast path completed", "mode", mode, "url", sanitizeURLForLog(rawURL), "status_code", resp.StatusCode, "bytes", len(body), "duration_ms", time.Since(start).Milliseconds())
	return data, true
}

func cookieHeader(cookies map[string]string) string {
	if len(cookies) == 0 {
		return ""
	}
	names := make([]string, 0, len(cookies))
	for name := range cookies {
		names = append(names, name)
	}
	sort.Strings(names)
	parts := make([]string, 0, len(names))
	for _, name := range names {
		parts = append(parts, name+"="+cookies[name])
	}
	return strings.Join(parts, "; ")
}

func parseSetCookieMap(header fhttp.Header) map[string]string {
	out := map[string]string{}
	for key, values := range header {
		if !strings.EqualFold(key, "Set-Cookie") {
			continue
		}
		for _, line := range values {
			part := strings.TrimSpace(strings.SplitN(line, ";", 2)[0])
			eq := strings.Index(part, "=")
			if eq <= 0 {
				continue
			}
			name := strings.TrimSpace(part[:eq])
			if name != "" {
				out[name] = strings.TrimSpace(part[eq+1:])
			}
		}
	}
	return out
}

func extractHTMLTitle(html string) string {
	low := strings.ToLower(html)
	i := strings.Index(low, "<title")
	if i < 0 {
		return ""
	}
	j := strings.Index(low[i:], ">")
	if j < 0 {
		return ""
	}
	start := i + j + 1
	end := strings.Index(low[start:], "</title>")
	if end < 0 {
		return ""
	}
	return strings.TrimSpace(html[start : start+end])
}
