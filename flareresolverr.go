package goandbypasscloudflare

import (
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"html"
	"log/slog"
	"math"
	"net/url"
	"os"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/gofiber/fiber/v2"
)

// FlareRequestOptions describes one FlareSolverr request command.
type FlareRequestOptions struct {
	URL               string
	Method            string
	PostData          string
	Proxy             string
	Cookies           []CookieInfo
	SessionCookies    []CookieInfo
	MaxTimeout        time.Duration
	DisableMedia      bool
	WaitInSeconds     int
	ReturnOnlyCookies bool
	ReturnScreenshot  bool
	Session           bool
	SessionUserAgent  string
	// SessionClientHints are the named session's client hints, replayed on
	// its HTTP fast path.
	SessionClientHints *ClientHints
}

// FlareRequestResult is the backend result for a FlareSolverr command.
type FlareRequestResult struct {
	URL             string
	StatusCode      int
	HTML            string
	Cookies         []CookieInfo
	AllCookies      []CookieInfo
	UserAgent       string
	ClientHints     *ClientHints
	Screenshot      string
	ChallengeSolved bool
}

// FlareService is implemented by bypassers that support FlareSolverr requests.
type FlareService interface {
	FlareRequest(ctx context.Context, opts FlareRequestOptions) (*FlareRequestResult, error)
}

type flareSession struct {
	ID          string
	Proxy       string
	Cookies     []CookieInfo
	UserAgent   string
	ClientHints *ClientHints
	CreatedAt   time.Time
}

type flareStore struct {
	mu       sync.Mutex
	sessions map[string]*flareSession
}

func newFlareStore() *flareStore {
	return &flareStore{sessions: map[string]*flareSession{}}
}

func cloneFlareSession(s *flareSession) *flareSession {
	cp := *s
	cp.Cookies = append([]CookieInfo(nil), s.Cookies...)
	cp.ClientHints = s.ClientHints.clone()
	return &cp
}

func newFlareSessionID() string {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		return fmt.Sprintf("session-%d", time.Now().UnixNano())
	}
	b[6] = (b[6] & 0x0f) | 0x10
	b[8] = (b[8] & 0x3f) | 0x80
	h := hex.EncodeToString(b[:])
	return h[0:8] + "-" + h[8:12] + "-" + h[12:16] + "-" + h[16:20] + "-" + h[20:32]
}

func (s *flareStore) create(id, proxy string, forceNew bool) (*flareSession, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if id == "" {
		id = newFlareSessionID()
	}
	if forceNew {
		delete(s.sessions, id)
	}
	if existing, ok := s.sessions[id]; ok {
		return cloneFlareSession(existing), false
	}
	sess := &flareSession{ID: id, Proxy: proxy, Cookies: []CookieInfo{}, CreatedAt: time.Now()}
	s.sessions[id] = sess
	return cloneFlareSession(sess), true
}

func (s *flareStore) destroy(id string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, ok := s.sessions[id]; !ok {
		return false
	}
	delete(s.sessions, id)
	return true
}

func (s *flareStore) list() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	ids := make([]string, 0, len(s.sessions))
	for id := range s.sessions {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	return ids
}

func (s *flareStore) get(id string, ttl time.Duration) (*flareSession, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if existing, ok := s.sessions[id]; ok {
		if ttl > 0 && time.Since(existing.CreatedAt) > ttl {
			delete(s.sessions, id)
		} else {
			return cloneFlareSession(existing), false
		}
	}
	sess := &flareSession{ID: id, Cookies: []CookieInfo{}, CreatedAt: time.Now()}
	s.sessions[id] = sess
	return cloneFlareSession(sess), true
}

// updateCookies stores a request's cookies on the session. The User-Agent
// and client hints are one browser identity: valid hints replace the
// session's, a result without hints keeps them only while the User-Agent is
// unchanged, and a new User-Agent without hints (a Firefox solve) drops them.
func (s *flareStore) updateCookies(id string, cookies []CookieInfo, userAgent string, hints *ClientHints) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if sess, ok := s.sessions[id]; ok {
		sess.Cookies = append([]CookieInfo(nil), cookies...)
		switch {
		case hints.valid():
			sess.ClientHints = hints.clone()
		case userAgent != "" && userAgent != sess.UserAgent:
			sess.ClientHints = nil
		}
		if userAgent != "" {
			sess.UserAgent = userAgent
		}
	}
}

func flareProxyURL(proxy *FlareProxy) (string, error) {
	if proxy == nil || (strings.TrimSpace(proxy.URL) == "" && proxy.Username == "" && proxy.Password == "") {
		return "", nil
	}
	raw := strings.TrimSpace(proxy.URL)
	if raw == "" {
		return "", errors.New("proxy url is required")
	}
	if !validProxy(raw) {
		return "", errors.New(msgInvalidProxy)
	}
	u, err := url.Parse(raw)
	if err != nil {
		return "", err
	}
	user := proxy.Username
	pass := proxy.Password
	if user != "" || pass != "" {
		if user == "" {
			u.User = url.User(pass)
		} else {
			u.User = url.UserPassword(user, pass)
		}
	}
	return u.String(), nil
}

func flareFormatSeconds(ms int) string {
	secs := float64(ms) / 1000
	if secs == math.Trunc(secs) {
		return strconv.FormatFloat(secs, 'f', 1, 64)
	}
	return strconv.FormatFloat(secs, 'f', -1, 64)
}

func writeFlareSuccess(c *fiber.Ctx, start time.Time, message string, session *string, sessions []string, solution *FlareSolution) error {
	return c.Status(fiber.StatusOK).JSON(FlareResponse{
		Status:         "ok",
		Message:        message,
		Session:        session,
		Sessions:       sessions,
		StartTimestamp: start.UnixMilli(),
		EndTimestamp:   time.Now().UnixMilli(),
		Version:        Version,
		Solution:       solution,
	})
}

func writeFlareError(c *fiber.Ctx, start time.Time, message string) error {
	switch {
	case strings.Contains(message, "Cloudflare has blocked this request"):
		setDashboardOutcome(c, DashboardCategoryBlocked)
	case strings.Contains(message, "Timeout after"):
		setDashboardOutcome(c, DashboardCategoryTimeout)
	}
	return c.Status(fiber.StatusInternalServerError).JSON(FlareResponse{
		Status:         "error",
		Message:        "Error: " + message,
		StartTimestamp: start.UnixMilli(),
		EndTimestamp:   time.Now().UnixMilli(),
		Version:        Version,
	})
}

func (s *Server) flareUserAgent() string {
	preset := tlsPresetForConfig(s.cfg)
	if strings.Contains(preset, "chrome") {
		return "Mozilla/5.0 (X11; Linux x86_64) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/159.0.0.0 Safari/537.36"
	}
	return "Mozilla/5.0 (X11; Linux x86_64; rv:159.0) Gecko/20100101 Firefox/159.0"
}

func (s *Server) handleFlareIndex(c *fiber.Ctx) error {
	if hasHeader(c, "x-hostname") {
		return s.mirrorFromRoute(c)
	}
	return c.JSON(FlareIndexResponse{
		Msg:       "FlareSolverr is ready!",
		Version:   Version,
		UserAgent: s.flareUserAgent(),
	})
}

func (s *Server) handleFlareV1(c *fiber.Ctx) error {
	if hasHeader(c, "x-hostname") {
		return s.mirrorFromRoute(c)
	}
	start := time.Now()
	if s.flares == nil {
		s.flares = newFlareStore()
	}
	var req FlareRequest
	if body := strings.TrimSpace(string(c.Body())); body != "" {
		if err := json.Unmarshal([]byte(body), &req); err != nil {
			return writeFlareError(c, start, err.Error())
		}
	}
	if req.Proxy == nil && os.Getenv("PROXY_URL") != "" {
		req.Proxy = &FlareProxy{
			URL:      os.Getenv("PROXY_URL"),
			Username: os.Getenv("PROXY_USERNAME"),
			Password: os.Getenv("PROXY_PASSWORD"),
		}
	}
	if req.Cmd == "" {
		return writeFlareError(c, start, "Request parameter 'cmd' is mandatory.")
	}
	cmd := req.Cmd
	setRequestLogMeta(c, cmd, req.URL)
	switch cmd {
	case FlareCmdSessionsCreate:
		proxy, err := flareProxyURL(req.Proxy)
		if err != nil {
			return writeFlareError(c, start, err.Error())
		}
		sess, fresh := s.flares.create(req.Session, proxy, false)
		msg := "Session already exists."
		if fresh {
			msg = "Session created successfully."
		}
		id := sess.ID
		return writeFlareSuccess(c, start, msg, &id, nil, nil)
	case FlareCmdSessionsList:
		return writeFlareSuccess(c, start, "", nil, s.flares.list(), nil)
	case FlareCmdSessionsDestroy:
		if req.Session == "" || !s.flares.destroy(req.Session) {
			return writeFlareError(c, start, "The session doesn't exist.")
		}
		return writeFlareSuccess(c, start, "The session has been removed.", nil, nil, nil)
	case FlareCmdRequestGet, FlareCmdRequestPost:
	default:
		return writeFlareError(c, start, fmt.Sprintf("Request parameter 'cmd' = '%s' is invalid.", cmd))
	}
	if req.MaxTimeout < 1 {
		req.MaxTimeout = 60000
	}
	if cmd == "request.get" {
		if req.URL == "" {
			return writeFlareError(c, start, "Request parameter 'url' is mandatory in 'request.get' command.")
		}
		if req.PostData != nil {
			return writeFlareError(c, start, "Cannot use 'postBody' when sending a GET request.")
		}
	} else {
		if req.PostData == nil {
			return writeFlareError(c, start, "Request parameter 'postData' is mandatory in 'request.post' command.")
		}
		if req.URL == "" {
			return writeFlareError(c, start, "Request parameter 'url' is mandatory in 'request.post' command.")
		}
	}
	if !s.isSafeURL(req.URL) {
		return writeFlareError(c, start, msgUnsafeURL)
	}
	method := "GET"
	postData := ""
	if cmd == "request.post" {
		method = "POST"
		postData = *req.PostData
	}
	var proxy string
	var sessionCookies []CookieInfo
	sessionUA := ""
	var sessionHints *ClientHints
	if req.Session != "" {
		var ttl time.Duration
		if req.SessionTTLMinutes > 0 {
			ttl = time.Duration(req.SessionTTLMinutes) * time.Minute
		}
		sess, _ := s.flares.get(req.Session, ttl)
		proxy = sess.Proxy
		sessionCookies = sess.Cookies
		sessionUA = sess.UserAgent
		sessionHints = sess.ClientHints
	} else {
		var err error
		proxy, err = flareProxyURL(req.Proxy)
		if err != nil {
			return writeFlareError(c, start, err.Error())
		}
	}
	requestCookies := req.Cookies
	timeout := time.Duration(req.MaxTimeout) * time.Millisecond
	ctx, cancel := context.WithTimeout(c.UserContext(), timeout)
	defer cancel()
	opts := FlareRequestOptions{
		URL:                req.URL,
		Method:             method,
		PostData:           postData,
		Proxy:              proxy,
		Cookies:            requestCookies,
		SessionCookies:     sessionCookies,
		MaxTimeout:         timeout,
		DisableMedia:       req.DisableMedia != nil && *req.DisableMedia,
		WaitInSeconds:      req.WaitInSeconds,
		ReturnOnlyCookies:  req.ReturnOnlyCookies,
		ReturnScreenshot:   req.ReturnScreenshot,
		Session:            req.Session != "",
		SessionUserAgent:   sessionUA,
		SessionClientHints: sessionHints,
	}
	var result *FlareRequestResult
	var err error
	if fs, ok := s.bypasser.(FlareService); ok {
		result, err = fs.FlareRequest(ctx, opts)
	} else if method == "GET" {
		data, fallbackErr := s.bypasser.GetOrGenerateHTML(ctx, req.URL, proxy, true)
		if fallbackErr == nil && data != nil {
			result = &FlareRequestResult{URL: data.URL, StatusCode: normalizeHTTPStatus(data.StatusCode), HTML: data.HTML, UserAgent: data.UserAgent, ClientHints: data.ClientHints, Cookies: []CookieInfo{}, AllCookies: []CookieInfo{}}
			for name, value := range data.Cookies {
				result.Cookies = append(result.Cookies, CookieInfo{Name: name, Value: value})
			}
			result.AllCookies = append(result.AllCookies, result.Cookies...)
		} else if errors.Is(fallbackErr, ErrCloudflareBlocked) {
			err = fallbackErr
		}
	} else {
		err = errors.New("FlareSolverr backend unavailable")
	}
	if err != nil {
		if ctx.Err() != nil || errors.Is(err, context.DeadlineExceeded) {
			return writeFlareError(c, start, "Error solving the challenge. Timeout after "+flareFormatSeconds(req.MaxTimeout)+" seconds.")
		}
		msg := err.Error()
		if !strings.HasPrefix(msg, "Error solving the challenge.") {
			msg = "Error solving the challenge. " + msg
		}
		return writeFlareError(c, start, msg)
	}
	if result == nil {
		return writeFlareError(c, start, "Error solving the challenge.")
	}
	if req.Session != "" {
		s.flares.updateCookies(req.Session, result.AllCookies, result.UserAgent, result.ClientHints)
	}
	cookies := result.Cookies
	if cookies == nil {
		cookies = []CookieInfo{}
	}
	html := result.HTML
	solution := &FlareSolution{
		URL:            result.URL,
		Status:         normalizeHTTPStatus(result.StatusCode),
		Headers:        map[string]any{},
		Response:       &html,
		Cookies:        cookies,
		UserAgent:      result.UserAgent,
		Screenshot:     nil,
		TurnstileToken: nil,
	}
	if result.Screenshot != "" {
		screenshot := result.Screenshot
		solution.Screenshot = &screenshot
	}
	if req.ReturnOnlyCookies {
		solution.Headers = nil
		solution.Response = nil
	}
	message := "Challenge not detected!"
	if result.ChallengeSolved {
		message = "Challenge solved!"
	}
	var sessionVal *string
	if req.Session != "" {
		id := req.Session
		sessionVal = &id
	}
	return writeFlareSuccess(c, start, message, sessionVal, nil, solution)
}

var errFlareBlocked = ErrCloudflareBlocked

func flarePageBlocked(ctx context.Context, p *Page) bool {
	title, html, _, err := p.ContentState(ctx)
	if err != nil {
		return false
	}
	return isHardBlockDocument(title, html)
}

func flareNavigationError(err error) error {
	if err == nil {
		return nil
	}
	msg := err.Error()
	if idx := strings.Index(msg, "net::ERR_"); idx >= 0 {
		detail := msg[idx:]
		if end := strings.IndexAny(detail, " \n\t"); end >= 0 {
			detail = detail[:end]
		}
		return fmt.Errorf("Message: unknown error: %s", detail)
	}
	if strings.Contains(msg, "chrome-error://") {
		return errors.New("Message: unknown error: net::ERR_FAILED")
	}
	return err
}

func flarePostFormURL(target, postData string) string {
	pd := strings.TrimPrefix(postData, "?")
	var b strings.Builder
	b.WriteString(`<form id="hackForm" action="`)
	b.WriteString(html.EscapeString(target))
	b.WriteString(`" method="POST">`)
	if pd != "" {
		for _, pair := range strings.Split(pd, "&") {
			if pair == "" {
				continue
			}
			parts := strings.SplitN(pair, "=", 2)
			name, _ := url.QueryUnescape(parts[0])
			if name == "submit" {
				continue
			}
			value := ""
			if len(parts) > 1 {
				value, _ = url.QueryUnescape(parts[1])
			}
			b.WriteString(`<input type="text" name="`)
			b.WriteString(html.EscapeString(name))
			b.WriteString(`" value="`)
			b.WriteString(html.EscapeString(value))
			b.WriteString(`">`)
		}
	}
	b.WriteString(`<script>document.getElementById('hackForm').submit();</script></form>`)
	return "data:text/html;charset=utf-8;base64," + base64.StdEncoding.EncodeToString([]byte(b.String()))
}

func waitForFlareTarget(ctx context.Context, p *Page) error {
	deadline := time.Now().Add(10 * time.Second)
	for {
		cur, err := p.URL(ctx)
		if err == nil && cur != "" && cur != "about:blank" && !strings.HasPrefix(cur, "data:") {
			if strings.HasPrefix(cur, "chrome-error://") {
				return errors.New("chrome-error://chromewebdata/")
			}
			return nil
		}
		if time.Now().After(deadline) {
			return errors.New("navigation timed out waiting for form submission")
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(50 * time.Millisecond):
		}
	}
}

func blockFlareMedia(ctx context.Context, p *Page) {
	exts := []string{"png", "jpg", "jpeg", "gif", "webp", "bmp", "svg", "ico", "tiff", "tif", "jpe", "apng", "avif", "heic", "heif", "css", "woff", "woff2", "ttf", "otf", "eot"}
	urls := make([]string, 0, len(exts)*2)
	for _, ext := range exts {
		urls = append(urls, "*."+ext, "*."+strings.ToUpper(ext))
	}
	_ = p.call(ctx, "Network.enable", nil, nil)
	_ = p.call(ctx, "Network.setBlockedURLs", map[string]any{"urls": urls}, nil)
}

// FlareRequest runs a FlareSolverr-compatible browser request.
func flareWait(ctx context.Context, seconds int) error {
	if seconds <= 0 {
		return nil
	}
	timer := time.NewTimer(time.Duration(seconds) * time.Second)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		if errors.Is(ctx.Err(), context.DeadlineExceeded) {
			return context.DeadlineExceeded
		}
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}

func flareCookieMap(cookies []CookieInfo) map[string]string {
	out := make(map[string]string, len(cookies))
	for _, cookie := range cookies {
		if cookie.Name != "" {
			out[cookie.Name] = cookie.Value
		}
	}
	return out
}

// mergeCookieDetails preserves metadata from a prior browser solve and fills in
// cookies added or changed by a fast-path HTTP response.
func mergeCookieDetails(previous []CookieInfo, cookies map[string]string, rawURL string) []CookieInfo {
	out := make([]CookieInfo, 0, len(cookies))
	seen := make(map[string]bool, len(cookies))
	for _, cookie := range previous {
		value, ok := cookies[cookie.Name]
		if !ok || seen[cookie.Name] {
			continue
		}
		cookie.Value = value
		out = append(out, cookie)
		seen[cookie.Name] = true
	}
	if len(seen) == len(cookies) {
		return out
	}
	host := ""
	if parsed, err := url.Parse(rawURL); err == nil {
		host = parsed.Hostname()
	}
	names := make([]string, 0, len(cookies)-len(seen))
	for name := range cookies {
		if !seen[name] {
			names = append(names, name)
		}
	}
	sort.Strings(names)
	for _, name := range names {
		out = append(out, CookieInfo{Name: name, Value: cookies[name], Domain: host, Path: "/"})
	}
	return out
}

func sameCookieMap(a, b map[string]string) bool {
	if len(a) != len(b) {
		return false
	}
	for k, v := range a {
		if b[k] != v {
			return false
		}
	}
	return true
}

func appendMissingCookieDetails(out []CookieInfo, seen map[string]bool, cookies map[string]string, rawURL string) []CookieInfo {
	host := ""
	if parsed, err := url.Parse(rawURL); err == nil {
		host = parsed.Hostname()
	}
	names := make([]string, 0, len(cookies)-len(seen))
	for name := range cookies {
		if !seen[name] {
			names = append(names, name)
		}
	}
	sort.Strings(names)
	for _, name := range names {
		out = append(out, CookieInfo{Name: name, Value: cookies[name], Domain: host, Path: "/"})
	}
	return out
}

// preserveCookieDetails keeps existing cookies while updating values present in
// cookies and appending newly observed ones.
func preserveCookieDetails(previous []CookieInfo, cookies map[string]string, rawURL string) []CookieInfo {
	out := make([]CookieInfo, 0, len(previous)+len(cookies))
	seen := make(map[string]bool, len(cookies))
	for _, cookie := range previous {
		if seen[cookie.Name] {
			continue
		}
		if value, ok := cookies[cookie.Name]; ok {
			cookie.Value = value
			seen[cookie.Name] = true
		}
		out = append(out, cookie)
	}
	return appendMissingCookieDetails(out, seen, cookies, rawURL)
}

func flareSessionCookiesForURL(cookies []CookieInfo, rawURL string) []CookieInfo {
	parsed, err := url.Parse(rawURL)
	if err != nil {
		return nil
	}
	host := strings.ToLower(parsed.Hostname())
	path := parsed.EscapedPath()
	if path == "" {
		path = "/"
	}
	out := make([]CookieInfo, 0, len(cookies))
	for _, cookie := range cookies {
		domain := strings.ToLower(strings.TrimPrefix(cookie.Domain, "."))
		if domain != "" && host != domain && !strings.HasSuffix(host, "."+domain) {
			continue
		}
		if cookie.Path != "" && !strings.HasPrefix(path, cookie.Path) {
			continue
		}
		if cookie.Secure && !strings.EqualFold(parsed.Scheme, "https") {
			continue
		}
		out = append(out, cookie)
	}
	return out
}

func (b *CFBypasser) tryFlareFastPath(ctx context.Context, opts FlareRequestOptions) (*FlareRequestResult, bool) {
	if !b.cfg.CacheEnabled {
		markDashboardCacheDisabled(ctx)
		return nil, false
	}
	if opts.ReturnScreenshot {
		markDashboardCacheMiss(ctx)
		return nil, false
	}
	if opts.Method != "" && !strings.EqualFold(opts.Method, "GET") {
		markDashboardCacheMiss(ctx)
		return nil, false
	}
	if opts.Session {
		if strings.TrimSpace(opts.SessionUserAgent) == "" {
			markDashboardCacheMiss(ctx)
			return nil, false
		}
		filtered := flareSessionCookiesForURL(opts.SessionCookies, opts.URL)
		filtered = append(filtered, opts.Cookies...)
		cookies := flareCookieMap(filtered)
		start := time.Now()
		data, ok := b.tryHTTPFastPath(ctx, opts.URL, opts.Proxy, fastPathIdentity{Cookies: cookies, UserAgent: opts.SessionUserAgent, Hints: opts.SessionClientHints}, "html")
		if !ok || data == nil {
			markDashboardCacheMiss(ctx)
			return nil, false
		}
		markDashboardCacheHit(ctx, "session")
		details := mergeCookieDetails(filtered, data.Cookies, opts.URL)
		all := preserveCookieDetails(append(append([]CookieInfo(nil), opts.SessionCookies...), opts.Cookies...), data.Cookies, opts.URL)
		html := ""
		if !opts.ReturnOnlyCookies {
			html = data.HTML
		}
		b.log(ctx, slog.LevelInfo, "flare session request served from cache", "url", sanitizeURLForLog(opts.URL), "final_url", sanitizeURLForLog(data.URL), "status_code", data.StatusCode, "bytes", len(data.HTML), "cookies_count", len(details), "duration_ms", time.Since(start).Milliseconds())
		return &FlareRequestResult{
			URL:         data.URL,
			StatusCode:  normalizeHTTPStatus(data.StatusCode),
			HTML:        html,
			Cookies:     details,
			AllCookies:  all,
			UserAgent:   data.UserAgent,
			ClientHints: data.ClientHints,
		}, true
	}
	if len(opts.Cookies) > 0 {
		markDashboardCacheMiss(ctx)
		return nil, false
	}
	key := cacheKey(opts.URL, opts.Proxy)
	respKey := responseCacheKey("flare", opts.URL, opts.Proxy)
	cached := b.readValidCache(ctx, key, opts.Proxy)
	if cached == nil || strings.TrimSpace(cached.UserAgent) == "" {
		if b.responses != nil {
			b.responses.Delete(respKey)
		}
		markDashboardCacheMiss(ctx)
		return nil, false
	}
	if opts.WaitInSeconds == 0 && b.responses != nil {
		if cachedResp := b.responses.Get(respKey); cachedResp != nil {
			markDashboardCacheHit(ctx, "response")
			details := mergeCookieDetails(cached.CookieDetails, cached.Cookies, opts.URL)
			all := mergeCookieDetails(cached.AllCookies, cached.Cookies, opts.URL)
			if len(all) == 0 {
				all = details
			}
			html := cachedResp.HTML
			if opts.ReturnOnlyCookies {
				html = ""
			}
			finalURL := cachedResp.URL
			if finalURL == "" {
				finalURL = opts.URL
			}
			ua, hints := cachedResp.UserAgent, cachedResp.ClientHints
			if ua == "" {
				ua, hints = cached.UserAgent, cached.ClientHints
			}
			b.log(ctx, slog.LevelInfo, "flare request served from response cache", "url", sanitizeURLForLog(opts.URL), "final_url", sanitizeURLForLog(finalURL), "bytes", len(html))
			return &FlareRequestResult{
				URL:         finalURL,
				StatusCode:  normalizeHTTPStatus(cachedResp.StatusCode),
				HTML:        html,
				Cookies:     details,
				AllCookies:  all,
				UserAgent:   ua,
				ClientHints: hints,
			}, true
		}
	}
	cookies := make(map[string]string, len(cached.Cookies))
	for name, value := range cached.Cookies {
		cookies[name] = value
	}
	start := time.Now()
	data, ok := b.tryHTTPFastPath(ctx, opts.URL, opts.Proxy, fastPathIdentity{Cookies: cookies, UserAgent: cached.UserAgent, Hints: cached.ClientHints}, "html")
	if !ok || data == nil {
		markDashboardCacheMiss(ctx)
		return nil, false
	}
	details := mergeCookieDetails(cached.CookieDetails, data.Cookies, opts.URL)
	all := mergeCookieDetails(cached.AllCookies, data.Cookies, opts.URL)
	if len(all) == 0 {
		all = details
	}
	if !sameCookieMap(cached.Cookies, data.Cookies) || len(cached.CookieDetails) == 0 {
		var exitIP *string
		if cached.ExitIP != nil {
			ip := *cached.ExitIP
			exitIP = &ip
		}
		b.Cache.SetDetailedForHostnameAndHints(dashboardDomainFromURL(opts.URL), key, data.Cookies, data.UserAgent, data.ClientHints, b.cfg.CookieTTL, exitIP, details, all)
	}
	html := ""
	if !opts.ReturnOnlyCookies {
		html = data.HTML
	}
	if !opts.ReturnOnlyCookies && b.responses != nil {
		b.responses.Set(respKey, &BrowserData{
			HTML: data.HTML, URL: data.URL, StatusCode: data.StatusCode,
			ContentType: data.ContentType, UserAgent: data.UserAgent, ClientHints: data.ClientHints, Cookies: data.Cookies,
		}, b.cfg.CookieTTL)
	}
	markDashboardCacheHit(ctx, "cookies")
	b.log(ctx, slog.LevelInfo, "flare request served from cache", "url", sanitizeURLForLog(opts.URL), "final_url", sanitizeURLForLog(data.URL), "status_code", data.StatusCode, "bytes", len(data.HTML), "cookies_count", len(details), "duration_ms", time.Since(start).Milliseconds())
	return &FlareRequestResult{
		URL:         data.URL,
		StatusCode:  200,
		HTML:        html,
		Cookies:     details,
		AllCookies:  all,
		UserAgent:   data.UserAgent,
		ClientHints: data.ClientHints,
	}, true
}

// flareHTMLHasBody reports whether captured HTML contains a body element.
// Head-only snapshots can occur briefly while a solved challenge is committing;
// they are returned to the caller but must not poison the response cache.
func flareHTMLHasBody(html string) bool {
	trimmed := strings.TrimSpace(html)
	if trimmed == "" {
		return false
	}
	return strings.Contains(strings.ToLower(trimmed), "<body")
}

func (b *CFBypasser) FlareRequest(ctx context.Context, opts FlareRequestOptions) (*FlareRequestResult, error) {
	timeout := opts.MaxTimeout
	if timeout <= 0 {
		timeout = 60 * time.Second
	}
	jobCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	proxyServer, relayed, err := b.resolveProxy(jobCtx, opts.Proxy)
	if err != nil {
		return nil, err
	}
	if relayed {
		defer b.Relays.Release(opts.Proxy)
	}
	if result, ok := b.tryFlareFastPath(jobCtx, opts); ok {
		if err := flareWait(jobCtx, opts.WaitInSeconds); err != nil {
			return nil, err
		}
		return result, nil
	}
	var lease *Lease
	for i := 0; i < 2; i++ {
		l, err := b.Pool.Acquire(jobCtx)
		if err != nil {
			return nil, err
		}
		if l.Alive() {
			lease = l
			break
		}
		l.Release(true)
	}
	if lease == nil {
		return nil, errors.New("no live browser available")
	}
	poison := true
	defer func() { lease.Release(poison) }()
	session, err := openContext(jobCtx, lease.Browser(), proxyServer)
	if err != nil {
		return nil, err
	}
	defer session.Dispose()
	p := session.Page()
	if len(opts.SessionCookies) > 0 {
		_ = session.SetCookieDetails(opts.URL, opts.SessionCookies)
	}
	if len(opts.Cookies) > 0 {
		_ = session.SetCookieDetails(opts.URL, opts.Cookies)
	}
	if opts.DisableMedia {
		blockFlareMedia(jobCtx, p)
	}
	logf := func(format string, args ...any) {
		b.log(jobCtx, slog.LevelDebug, fmt.Sprintf(format, args...))
	}
	navigate := func(navCtx context.Context) error {
		if opts.Method == "POST" {
			dataURL := flarePostFormURL(opts.URL, opts.PostData)
			if err := p.Navigate(navCtx, dataURL, 30*time.Second); err != nil {
				return err
			}
			return waitForFlareTarget(navCtx, p)
		}
		return p.Navigate(navCtx, opts.URL, 30*time.Second)
	}
	if err := navigate(jobCtx); err != nil {
		return nil, flareNavigationError(err)
	}
	var reload func(context.Context) error
	if opts.Method == "POST" {
		reload = func(navCtx context.Context) error { return navigate(navCtx) }
	}
	if flarePageBlocked(jobCtx, p) {
		b.InvalidateCookies(opts.URL, opts.Proxy)
		poison = false
		return nil, errFlareBlocked
	}
	cfg := b.cfg
	if dl, ok := jobCtx.Deadline(); ok {
		remaining := time.Until(dl)
		if remaining <= 0 {
			return nil, context.DeadlineExceeded
		}
		cfg.ChallengeTimeout = remaining
	}
	res := solveLoadedPage(jobCtx, p, cfg, opts.URL, reload, logf)
	if !res.Success {
		if res.Blocked {
			b.InvalidateCookies(opts.URL, opts.Proxy)
			poison = false
			return nil, errFlareBlocked
		}
		if jobCtx.Err() != nil {
			if errors.Is(jobCtx.Err(), context.DeadlineExceeded) {
				return nil, context.DeadlineExceeded
			}
			return nil, jobCtx.Err()
		}
		if deadline, ok := jobCtx.Deadline(); ok && !time.Now().Before(deadline) {
			return nil, context.DeadlineExceeded
		}
		return nil, errors.New("Failed to solve Cloudflare challenge")
	}
	if opts.WaitInSeconds > 0 {
		if err := flareWait(jobCtx, opts.WaitInSeconds); err != nil {
			return nil, err
		}
	}
	finalURL := opts.URL
	if cur, err := p.URL(jobCtx); err == nil && cur != "" {
		finalURL = cur
	}
	cookies, _ := session.CookieDetails(finalURL)
	if cookies == nil {
		cookies = []CookieInfo{}
	}
	allCookies, _ := session.AllCookieDetails()
	if allCookies == nil {
		allCookies = []CookieInfo{}
	}
	pageHTML := ""
	if !opts.ReturnOnlyCookies {
		html, err := p.StableHTML(jobCtx, b.cfg)
		if err != nil {
			b.log(jobCtx, slog.LevelWarn, "flare request HTML capture failed", "url", sanitizeURLForLog(opts.URL), "error", safeErrorForLog(err))
			return nil, err
		}
		pageHTML = html
	}
	screenshot := ""
	if opts.ReturnScreenshot {
		if shot, err := p.Screenshot(jobCtx); err == nil {
			screenshot = shot
		}
	}
	ua := mustGetUA(jobCtx, session, p)
	hints := b.clientHints(jobCtx, p)
	finalStatus := normalizeHTTPStatus(res.Status)
	if !isCacheableStatus(finalStatus) {
		b.InvalidateCookies(opts.URL, opts.Proxy)
		b.log(jobCtx, slog.LevelDebug, "flare request response not cached", "url", sanitizeURLForLog(opts.URL), "status_code", finalStatus)
	} else if !opts.Session && b.cfg.CacheEnabled && (opts.Method == "" || strings.EqualFold(opts.Method, "GET")) {
		cookieMap := flareCookieMap(cookies)
		if len(cookieMap) == 0 {
			cookieMap = flareCookieMap(allCookies)
		}
		var exitIP *string
		if b.cfg.IPCheckEnabled {
			ip := b.getExitIP(jobCtx, opts.Proxy)
			exitIP = &ip
		}
		b.Cache.SetDetailedForHostnameAndHints(dashboardDomainFromURL(opts.URL), cacheKey(opts.URL, opts.Proxy), cookieMap, ua, hints, b.cfg.CookieTTL, exitIP, cookies, allCookies)
		if !opts.ReturnOnlyCookies && b.responses != nil {
			if flareHTMLHasBody(pageHTML) {
				b.responses.Set(responseCacheKey("flare", opts.URL, opts.Proxy), &BrowserData{
					HTML: pageHTML, URL: finalURL, StatusCode: finalStatus, UserAgent: ua, ClientHints: hints, Cookies: cookieMap,
				}, b.cfg.CookieTTL)
			} else {
				b.log(jobCtx, slog.LevelWarn, "flare request response HTML incomplete; not caching", "url", sanitizeURLForLog(opts.URL), "bytes", len(pageHTML))
			}
		}
		b.log(jobCtx, slog.LevelDebug, "flare request cookies cached", "cache_key", cacheKey(opts.URL, opts.Proxy), "cookies_count", len(cookieMap), "all_cookies_count", len(allCookies))
	}
	poison = false
	return &FlareRequestResult{
		URL:             finalURL,
		StatusCode:      finalStatus,
		HTML:            pageHTML,
		Cookies:         cookies,
		AllCookies:      allCookies,
		UserAgent:       ua,
		ClientHints:     hints,
		Screenshot:      screenshot,
		ChallengeSolved: res.CFDetected,
	}, nil
}
