package goandbypasscloudflare

import (
	"bytes"
	"container/list"
	"context"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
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

// MirrorResponse is the upstream response returned by the mirror.
type MirrorResponse struct {
	StatusCode int
	Headers    http.Header
	Body       []byte
}

type mirrorDoer interface {
	Do(req *fhttp.Request) (*fhttp.Response, error)
	Close()
}

type mirrorSession struct {
	key string
	do  mirrorDoer
}

// RequestMirror replays requests with browser-derived cookies and a Chrome TLS fingerprint.
type RequestMirror struct {
	bypasser BypassService
	cfg      Config
	logger   *log.Logger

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
		logger:   log.Default(),
		order:    list.New(),
		sessions: map[string]*list.Element{},
	}
	timeout := cfg.MirrorTimeout
	if timeout <= 0 {
		timeout = 30 * time.Second
	}
	m.factory = func(proxy string) (mirrorDoer, error) {
		return newMirrorHTTPClient(proxy, timeout)
	}
	return m
}

func newMirrorHTTPClient(proxy string, timeout time.Duration) (mirrorDoer, error) {
	client, err := newHTTPClient(proxy, timeout, false)
	if err != nil {
		return nil, err
	}
	return client, nil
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
	return prepareMirrorHeaders(headers, cfData, "en-US")
}

func prepareMirrorHeaders(headers http.Header, cfData *BrowserData, locale string) http.Header {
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
	for _, pair := range chromeHeaders(locale) {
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
}

func safeClose(s mirrorDoer) {
	defer func() {
		if r := recover(); r != nil {
			log.Printf("goandbypasscloudflare: error closing mirror session: %v", r)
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
	reuse := m.bypasser.CacheEnabled()
	var lastErr error
	for attempt := 0; attempt <= maxRetries; attempt++ {
		targetURL := buildTargetURL(input.Hostname, input.Path, input.QueryString)
		if input.BypassCache {
			m.bypasser.InvalidateCookies(targetURL, input.Proxy)
		}
		cfData, err := m.bypasser.GetOrGenerateCookies(ctx, targetURL, input.Proxy, false)
		if err != nil {
			lastErr = err
			if isDeterministicErr(err) {
				return nil, err
			}
			if attempt < maxRetries && !m.sleep(ctx, delay) {
				return nil, ctx.Err()
			}
			continue
		}
		if cfData == nil {
			lastErr = errors.New("Failed to get Cloudflare clearance cookies")
			if attempt < maxRetries && !m.sleep(ctx, delay) {
				return nil, ctx.Err()
			}
			continue
		}
		prepared := prepareMirrorHeaders(input.Headers, cfData, m.cfg.Locale)
		var session mirrorDoer
		if reuse {
			session, _, err = m.getSession(input.Hostname, input.Proxy)
		} else {
			session, err = m.factory(input.Proxy)
		}
		if err != nil {
			lastErr = err
			if attempt < maxRetries && !m.sleep(ctx, delay) {
				return nil, ctx.Err()
			}
			continue
		}
		req, reqErr := fhttp.NewRequestWithContext(ctx, method, targetURL, bytes.NewReader(input.Body))
		if reqErr != nil {
			if !reuse {
				safeClose(session)
			}
			return nil, &DeterministicError{Err: reqErr}
		}
		req.Header = toFHTTPHeader(prepared)
		resp, doErr := session.Do(req)
		if !reuse {
			safeClose(session)
		}
		if doErr != nil {
			if isDeterministicErr(doErr) {
				return nil, doErr
			}
			lastErr = doErr
			if attempt < maxRetries && !m.sleep(ctx, delay) {
				return nil, ctx.Err()
			}
			continue
		}
		body, readErr := io.ReadAll(resp.Body)
		resp.Body.Close()
		if readErr != nil {
			if isDeterministicErr(readErr) {
				return nil, readErr
			}
			lastErr = readErr
			if attempt < maxRetries && !m.sleep(ctx, delay) {
				return nil, ctx.Err()
			}
			continue
		}
		if resp.StatusCode == http.StatusForbidden && attempt < maxRetries {
			m.bypasser.InvalidateCookies(targetURL, input.Proxy)
			m.logf("Got 403 Forbidden from %s, invalidating cache and retrying...", input.Hostname)
			if !m.sleep(ctx, delay) {
				return nil, ctx.Err()
			}
			continue
		}
		body = decodeBody(body, resp.Header.Get("Content-Encoding"))
		return &MirrorResponse{
			StatusCode: resp.StatusCode,
			Headers:    sanitizeResponseHeaders(resp.Header, len(body)),
			Body:       body,
		}, nil
	}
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

func (m *RequestMirror) logf(format string, args ...any) {
	m.logger.Printf("goandbypasscloudflare: "+format, args...)
}
