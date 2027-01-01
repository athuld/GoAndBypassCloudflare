package goandbypasscloudflare

import (
	"bytes"
	"container/list"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"sort"
	"strings"
	"sync"
	"time"

	fhttp "github.com/bogdanfinn/fhttp"
)

// DeterministicError marks an error that must not be retried by the mirror.
type DeterministicError struct{ Err error }

func (e *DeterministicError) Error() string { return e.Err.Error() }
func (e *DeterministicError) Unwrap() error { return e.Err }

// MirrorInput describes a request to replay against a target hostname.
type MirrorInput struct {
	Method      string
	Hostname    string
	Path        string
	QueryString string
	Headers     http.Header
	Proxy       string
	BypassCache bool
	Body        []byte
	MaxRetries  *int
}

// MirrorBody is the upstream response body returned by the mirror.
type MirrorBody []byte

func (b MirrorBody) String() string { return string(b) }

// MirrorResponse is the upstream response returned by the mirror.
type MirrorResponse struct {
	StatusCode int
	Headers    http.Header
	Body       MirrorBody
}

type mirrorDoer interface {
	Do(req *fhttp.Request) (*fhttp.Response, error)
	Close()
}

type releasingDoer struct {
	mirrorDoer
	release func()
}

func (d *releasingDoer) Close() {
	d.mirrorDoer.Close()
	if d.release != nil {
		d.release()
	}
}

type mirrorSession struct {
	key string
	do  mirrorDoer
}

// RequestMirror replays requests with browser-derived cookies and a browser-matched TLS fingerprint.
type RequestMirror struct {
	bypasser BypassService
	cfg      Config
	preset   string
	logger   *slog.Logger
	relays   *RelayRegistry

	mu       sync.Mutex
	order    *list.List
	sessions map[string]*list.Element
	factory  func(proxy string) (mirrorDoer, error)
}

// NewRequestMirror creates a mirror bound to a bypass service.
func NewRequestMirror(cfg Config, bypasser BypassService) *RequestMirror {
	m := &RequestMirror{
		bypasser: bypasser,
		cfg:      cfg,
		preset:   tlsPresetForConfig(cfg),
		logger:   resolveLogger(cfg),
		relays:   NewRelayRegistry(),
		order:    list.New(),
		sessions: map[string]*list.Element{},
	}
	m.relays.logger = m.logger
	timeout := cfg.MirrorTimeout
	if timeout <= 0 {
		timeout = 30 * time.Second
	}
	m.factory = func(proxy string) (mirrorDoer, error) {
		targetProxy := proxy
		var release func()
		if proxy != "" && needsRelay(proxy) {
			relayURL, err := m.relays.Acquire(proxy)
			if err != nil {
				return nil, err
			}
			targetProxy = relayURL
			release = func() { m.relays.Release(proxy) }
		}
		client, err := newMirrorHTTPClient(targetProxy, timeout, m.cfg.MirrorFollowRedirects, m.preset)
		if err != nil {
			if release != nil {
				release()
			}
			return nil, err
		}
		if release != nil {
			return &releasingDoer{mirrorDoer: client, release: release}, nil
		}
		return client, nil
	}
	return m
}

func newMirrorHTTPClient(proxy string, timeout time.Duration, followRedirects bool, preset string) (mirrorDoer, error) {
	return newHTTPClientWithPreset(proxy, timeout, followRedirects, preset)
}

// MergeCookies merges client cookies with Cloudflare cookies, with CF values taking priority.
func MergeCookies(incoming string, cfCookies map[string]string) string {
	names := make([]string, 0)
	values := make(map[string]string)
	if incoming != "" {
		for _, cookie := range strings.Split(incoming, ";") {
			cookie = strings.TrimSpace(cookie)
			name, value, ok := strings.Cut(cookie, "=")
			if !ok {
				continue
			}
			name = strings.TrimSpace(name)
			if _, seen := values[name]; !seen {
				names = append(names, name)
			}
			values[name] = strings.TrimSpace(value)
		}
	}
	cfNames := make([]string, 0, len(cfCookies))
	for name := range cfCookies {
		cfNames = append(cfNames, name)
	}
	sort.Strings(cfNames)
	for _, name := range cfNames {
		if _, seen := values[name]; !seen {
			names = append(names, name)
		}
		values[name] = cfCookies[name]
	}
	parts := make([]string, 0, len(names))
	for _, name := range names {
		parts = append(parts, name+"="+values[name])
	}
	return strings.Join(parts, "; ")
}

// BuildTargetURL resolves the target host, collapse leading path slashes and append the query.
func BuildTargetURL(hostname, path, query string) string {
	return buildTargetURL(hostname, path, query)
}

func stripMirrorHeaders(headers http.Header) http.Header {
	out := make(http.Header, len(headers))
	for key, values := range headers {
		switch strings.ToLower(key) {
		case "x-hostname", "x-proxy", "x-bypass-cache", "x-auth-token", "host":
			continue
		}
		out[http.CanonicalHeaderKey(key)] = append([]string(nil), values...)
	}
	return out
}

// PrepareMirrorHeaders builds the upstream header set for a mirrored request.
func PrepareMirrorHeaders(headers http.Header, cfData *BrowserData) http.Header {
	return prepareMirrorHeaders(headers, cfData, "en-US", true, "firefox-latest")
}

// prepareMirrorHeaders merges the browser's headers into a mirrored request's.
// secure is whether the target is a secure context (secureContext): Chrome
// sends its client hints only there.
func prepareMirrorHeaders(headers http.Header, cfData *BrowserData, locale string, secure bool, preset ...string) http.Header {
	clean := stripMirrorHeaders(headers)
	clean.Set("User-Agent", cfData.UserAgent)
	clean.Del("Host")
	incoming := ""
	if values := clean.Values("Cookie"); len(values) > 0 {
		incoming = strings.Join(values, "; ")
	}
	clean.Del("Cookie")
	clean.Set("Cookie", MergeCookies(incoming, cfData.Cookies))
	if locale == "" {
		locale = "en-US"
	}
	profile := "firefox-latest"
	if len(preset) > 0 && preset[0] != "" {
		profile = preset[0]
	}
	var hints *ClientHints
	if secure {
		hints = cfData.ClientHints
	}
	headerSet := chromeHeaders(locale, hints)
	if strings.HasPrefix(strings.ToLower(profile), "firefox") {
		headerSet = firefoxHeaders(locale)
	}
	for _, pair := range headerSet {
		if clean.Get(pair[0]) == "" {
			clean.Set(pair[0], pair[1])
		}
	}
	return clean
}

func sanitizeResponseHeaders(header fhttp.Header, bodyLen int) http.Header {
	out := make(http.Header, len(header))
	for key, values := range header {
		lower := strings.ToLower(key)
		switch lower {
		case "content-encoding":
			out[http.CanonicalHeaderKey(key)] = []string{"identity"}
		case "content-length":
			out[http.CanonicalHeaderKey(key)] = []string{fmt.Sprintf("%d", bodyLen)}
		default:
			out[http.CanonicalHeaderKey(key)] = append([]string(nil), values...)
		}
	}
	return out
}

func toFHTTPHeader(headers http.Header) fhttp.Header {
	out := make(fhttp.Header, len(headers))
	for key, values := range headers {
		out[key] = append([]string(nil), values...)
	}
	return out
}

func (m *RequestMirror) maxSessions() int {
	if m.cfg.MaxSessions > 0 {
		return m.cfg.MaxSessions
	}
	return 128
}

func (m *RequestMirror) getSession(hostname, proxy string) (mirrorDoer, bool, error) {
	key := hostname + ":" + proxy
	if key == "" {
		key = hostname + ":no-proxy"
	}
	if proxy == "" {
		key = hostname + ":no-proxy"
	}
	m.mu.Lock()
	if elem, ok := m.sessions[key]; ok {
		m.order.MoveToFront(elem)
		entry := elem.Value.(*mirrorSession)
		m.mu.Unlock()
		return entry.do, true, nil
	}
	m.mu.Unlock()
	session, err := m.factory(proxy)
	if err != nil {
		return nil, false, err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if elem, ok := m.sessions[key]; ok {
		// Another goroutine created it first; discard ours.
		go session.Close()
		m.order.MoveToFront(elem)
		return elem.Value.(*mirrorSession).do, true, nil
	}
	elem := m.order.PushFront(&mirrorSession{key: key, do: session})
	m.sessions[key] = elem
	for m.order.Len() > m.maxSessions() {
		oldest := m.order.Back()
		if oldest == nil {
			break
		}
		m.order.Remove(oldest)
		entry := oldest.Value.(*mirrorSession)
		delete(m.sessions, entry.key)
		go entry.do.Close()
	}
	return session, false, nil
}

// SessionCount returns the number of cached mirror sessions.
func (m *RequestMirror) SessionCount() int {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.order.Len()
}

// Cleanup closes all mirror sessions.
func (m *RequestMirror) Cleanup() {
	m.mu.Lock()
	elems := make([]*mirrorSession, 0, m.order.Len())
	for elem := m.order.Front(); elem != nil; elem = elem.Next() {
		elems = append(elems, elem.Value.(*mirrorSession))
	}
	m.order.Init()
	m.sessions = map[string]*list.Element{}
	m.mu.Unlock()
	for _, entry := range elems {
		safeClose(entry.do)
	}
	if m.relays != nil {
		m.relays.CloseAll()
	}
}

func safeClose(s mirrorDoer) {
	defer func() {
		if r := recover(); r != nil {
			slog.Default().Warn("mirror session close failed", "error", fmt.Sprint(r))
		}
	}()
	s.Close()
}

// MirrorRequest mirrors a request to the target hostname.
func (m *RequestMirror) MirrorRequest(ctx context.Context, input MirrorInput) (*MirrorResponse, error) {
	if input.Hostname == "" {
		return nil, &DeterministicError{Err: errors.New("x-hostname header is required")}
	}
	maxRetries := m.cfg.MirrorMaxRetries
	if input.MaxRetries != nil {
		maxRetries = *input.MaxRetries
	}
	if maxRetries < 0 {
		maxRetries = 0
	}
	delay := m.cfg.MirrorRetryDelay
	if delay <= 0 {
		delay = 500 * time.Millisecond
	}
	method := input.Method
	if method == "" {
		method = http.MethodGet
	}
	start := time.Now()
	proxyLabel := safeProxyForLog(input.Proxy)
	m.log(ctx, slog.LevelDebug, "mirror job started", "method", method, "hostname", input.Hostname, "path", truncateLogValue(input.Path, 1024), "query", sanitizeQuery(input.QueryString), "proxy", proxyLabel, "bypass_cache", input.BypassCache, "max_retries", maxRetries)
	reuse := m.bypasser.CacheEnabled()
	var lastErr error
	logFinalError := func() {
		if lastErr == nil {
			lastErr = errors.New("mirror request failed")
		}
		level := slog.LevelError
		if isDeterministicErr(lastErr) || errors.Is(lastErr, ErrCloudflareBlocked) {
			level = slog.LevelWarn
		}
		m.log(ctx, level, "mirror job failed", "method", method, "hostname", input.Hostname, "path", truncateLogValue(input.Path, 1024), "proxy", proxyLabel, "duration_ms", time.Since(start).Milliseconds(), "error", safeErrorForLog(lastErr))
	}
	for attempt := 0; attempt <= maxRetries; attempt++ {
		attemptStart := time.Now()
		targetURL := buildTargetURL(input.Hostname, input.Path, input.QueryString)
		m.log(ctx, slog.LevelDebug, "mirror attempt started", "attempt", attempt+1, "max_attempts", maxRetries+1, "method", method, "target", sanitizeURLForLog(targetURL), "proxy", proxyLabel)
		if input.BypassCache {
			m.bypasser.InvalidateCookies(targetURL, input.Proxy)
		}
		cfData, err := m.bypasser.GetOrGenerateCookies(ctx, targetURL, input.Proxy, false)
		if err != nil {
			lastErr = err
			if errors.Is(err, ErrCloudflareBlocked) {
				m.bypasser.InvalidateCookies(targetURL, input.Proxy)
				logFinalError()
				return nil, err
			}
			if isDeterministicErr(err) {
				logFinalError()
				return nil, err
			}
			m.log(ctx, slog.LevelWarn, "mirror cookie generation error", "attempt", attempt+1, "hostname", input.Hostname, "error", safeErrorForLog(err), "retry", attempt < maxRetries)
			if attempt < maxRetries && !m.sleep(ctx, delay) {
				lastErr = ctx.Err()
				logFinalError()
				return nil, lastErr
			}
			continue
		}
		if cfData == nil {
			lastErr = errors.New("Failed to get Cloudflare clearance cookies")
			m.log(ctx, slog.LevelWarn, "mirror cookie generation returned no cookies", "attempt", attempt+1, "hostname", input.Hostname, "retry", attempt < maxRetries)
			if attempt < maxRetries && !m.sleep(ctx, delay) {
				lastErr = ctx.Err()
				logFinalError()
				return nil, lastErr
			}
			continue
		}
		target, _ := url.Parse(targetURL)
		prepared := prepareMirrorHeaders(input.Headers, cfData, m.cfg.Locale, secureContext(target), m.preset)
		var session mirrorDoer
		if reuse {
			session, _, err = m.getSession(input.Hostname, input.Proxy)
		} else {
			session, err = m.factory(input.Proxy)
		}
		if err != nil {
			lastErr = err
			m.log(ctx, slog.LevelWarn, "mirror session setup failed", "attempt", attempt+1, "hostname", input.Hostname, "reuse_session", reuse, "error", safeErrorForLog(err), "retry", attempt < maxRetries)
			if attempt < maxRetries && !m.sleep(ctx, delay) {
				lastErr = ctx.Err()
				logFinalError()
				return nil, lastErr
			}
			continue
		}
		req, reqErr := fhttp.NewRequestWithContext(ctx, method, targetURL, bytes.NewReader(input.Body))
		if reqErr != nil {
			if !reuse {
				safeClose(session)
			}
			detErr := &DeterministicError{Err: reqErr}
			lastErr = detErr
			m.log(ctx, slog.LevelWarn, "mirror request construction failed", "attempt", attempt+1, "hostname", input.Hostname, "error", safeErrorForLog(reqErr))
			return nil, detErr
		}
		req.Header = toFHTTPHeader(prepared)
		resp, doErr := session.Do(req)
		if !reuse {
			safeClose(session)
		}
		if doErr != nil {
			if isDeterministicErr(doErr) {
				lastErr = doErr
				logFinalError()
				return nil, doErr
			}
			lastErr = doErr
			m.log(ctx, slog.LevelWarn, "mirror transport error", "attempt", attempt+1, "hostname", input.Hostname, "error", safeErrorForLog(doErr), "retry", attempt < maxRetries)
			if attempt < maxRetries && !m.sleep(ctx, delay) {
				lastErr = ctx.Err()
				logFinalError()
				return nil, lastErr
			}
			continue
		}
		body, readErr := io.ReadAll(resp.Body)
		resp.Body.Close()
		if readErr != nil {
			if isDeterministicErr(readErr) {
				lastErr = readErr
				logFinalError()
				return nil, readErr
			}
			lastErr = readErr
			m.log(ctx, slog.LevelWarn, "mirror response read failed", "attempt", attempt+1, "hostname", input.Hostname, "error", safeErrorForLog(readErr), "retry", attempt < maxRetries)
			if attempt < maxRetries && !m.sleep(ctx, delay) {
				lastErr = ctx.Err()
				logFinalError()
				return nil, lastErr
			}
			continue
		}
		body = decodeBody(body, resp.Header.Get("Content-Encoding"))
		if isHardBlockResponse(resp.Header.Get("Content-Type"), body) {
			lastErr = ErrCloudflareBlocked
			m.bypasser.InvalidateCookies(targetURL, input.Proxy)
			m.log(ctx, slog.LevelWarn, "mirror response hard block detected", "attempt", attempt+1, "hostname", input.Hostname, "path", truncateLogValue(input.Path, 1024), "status_code", resp.StatusCode, "error", safeErrorForLog(lastErr))
			logFinalError()
			return nil, lastErr
		}
		if resp.StatusCode == http.StatusForbidden && attempt < maxRetries {
			m.bypasser.InvalidateCookies(targetURL, input.Proxy)
			m.log(ctx, slog.LevelWarn, "mirror received 403; invalidating cookies and retrying", "attempt", attempt+1, "hostname", input.Hostname, "path", truncateLogValue(input.Path, 1024), "retry_delay_ms", delay.Milliseconds())
			if !m.sleep(ctx, delay) {
				lastErr = ctx.Err()
				logFinalError()
				return nil, lastErr
			}
			continue
		}
		m.log(ctx, slog.LevelDebug, "mirror job completed", "method", method, "hostname", input.Hostname, "path", truncateLogValue(input.Path, 1024), "status_code", resp.StatusCode, "response_bytes", len(body), "attempt", attempt+1, "reuse_session", reuse, "duration_ms", time.Since(start).Milliseconds())
		_ = attemptStart
		return &MirrorResponse{
			StatusCode: resp.StatusCode,
			Headers:    sanitizeResponseHeaders(resp.Header, len(body)),
			Body:       MirrorBody(body),
		}, nil
	}
	logFinalError()
	if lastErr == nil {
		lastErr = errors.New("mirror request failed")
	}
	return nil, lastErr
}

func isDeterministicErr(err error) bool {
	var d *DeterministicError
	return errors.As(err, &d)
}

func (m *RequestMirror) sleep(ctx context.Context, d time.Duration) bool {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-t.C:
		return true
	}
}

func (m *RequestMirror) log(ctx context.Context, level slog.Level, msg string, args ...any) {
	traced(m.logger, ctx).Log(ctx, level, msg, args...)
}
