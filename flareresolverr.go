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
}

// FlareRequestResult is the backend result for a FlareSolverr command.
type FlareRequestResult struct {
	URL             string
	StatusCode      int
	HTML            string
	Cookies         []CookieInfo
	AllCookies      []CookieInfo
	UserAgent       string
	Screenshot      string
	ChallengeSolved bool
}

// FlareService is implemented by bypassers that support FlareSolverr requests.
type FlareService interface {
	FlareRequest(ctx context.Context, opts FlareRequestOptions) (*FlareRequestResult, error)
}

type flareSession struct {
	ID        string
	Proxy     string
	Cookies   []CookieInfo
	CreatedAt time.Time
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

func (s *flareStore) updateCookies(id string, cookies []CookieInfo) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if sess, ok := s.sessions[id]; ok {
		sess.Cookies = append([]CookieInfo(nil), cookies...)
	}
}

type flareV1Request struct {
	Cmd               *string          `json:"cmd"`
	URL               string           `json:"url"`
	PostData          *string          `json:"postData"`
	Cookies           []map[string]any `json:"cookies"`
	MaxTimeout        int              `json:"maxTimeout"`
	Proxy             map[string]any   `json:"proxy"`
	Session           string           `json:"session"`
	SessionTTLMinutes int              `json:"session_ttl_minutes"`
	Headers           []map[string]any `json:"headers"`
	UserAgent         string           `json:"userAgent"`
	ReturnOnlyCookies bool             `json:"returnOnlyCookies"`
	ReturnScreenshot  bool             `json:"returnScreenshot"`
	Download          bool             `json:"download"`
	ReturnRawHTML     bool             `json:"returnRawHtml"`
	WaitInSeconds     int              `json:"waitInSeconds"`
	DisableMedia      *bool            `json:"disableMedia"`
	TabsTillVerify    *int             `json:"tabs_till_verify"`
}

func anyString(v any) string {
	if v == nil {
		return ""
	}
	if s, ok := v.(string); ok {
		return s
	}
	return fmt.Sprint(v)
}

func anyBool(v any) bool {
	switch x := v.(type) {
	case bool:
		return x
	case string:
		x = strings.TrimSpace(strings.ToLower(x))
		return x == "1" || x == "true" || x == "yes" || x == "on"
	case float64:
		return x != 0
	default:
		return false
	}
}

func anyInt64(v any) int64 {
	switch x := v.(type) {
	case float64:
		return int64(x)
	case json.Number:
		n, _ := x.Int64()
		return n
	case int:
		return int64(x)
	case int64:
		return x
	case string:
		n, _ := strconv.ParseInt(strings.TrimSpace(x), 10, 64)
		return n
	default:
		return 0
	}
}

func flareCookiesFromRaw(raw []map[string]any) []CookieInfo {
	out := make([]CookieInfo, 0, len(raw))
	for _, m := range raw {
		ci := CookieInfo{
			Name:     anyString(m["name"]),
			Value:    anyString(m["value"]),
			Domain:   anyString(m["domain"]),
			Path:     anyString(m["path"]),
			Secure:   anyBool(m["secure"]),
			HTTPOnly: anyBool(m["httpOnly"]),
			SameSite: anyString(m["sameSite"]),
		}
		if exp := anyInt64(m["expiry"]); exp > 0 {
			ci.Expiry = exp
		} else if exp := anyInt64(m["expires"]); exp > 0 {
			ci.Expiry = exp
		}
		if ci.Name == "" {
			continue
		}
		out = append(out, ci)
	}
	return out
}

func flareProxyURL(proxy map[string]any) (string, error) {
	if len(proxy) == 0 {
		return "", nil
	}
	raw := strings.TrimSpace(anyString(proxy["url"]))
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
	user := anyString(proxy["username"])
	pass := anyString(proxy["password"])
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

func writeFlareSuccess(c *fiber.Ctx, start time.Time, message string, session any, sessions any, solution any) error {
	return c.Status(fiber.StatusOK).JSON(fiber.Map{
		"status":         "ok",
		"message":        message,
		"session":        session,
		"sessions":       sessions,
		"startTimestamp": start.UnixMilli(),
		"endTimestamp":   time.Now().UnixMilli(),
		"version":        Version,
		"solution":       solution,
	})
}

func writeFlareError(c *fiber.Ctx, start time.Time, message string) error {
	return c.Status(fiber.StatusInternalServerError).JSON(fiber.Map{
		"status":         "error",
		"message":        "Error: " + message,
		"session":        nil,
		"sessions":       nil,
		"startTimestamp": start.UnixMilli(),
		"endTimestamp":   time.Now().UnixMilli(),
		"version":        Version,
		"solution":       nil,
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
	return c.JSON(fiber.Map{
		"msg":       "FlareSolverr is ready!",
		"version":   Version,
		"userAgent": s.flareUserAgent(),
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
	var req flareV1Request
	if body := strings.TrimSpace(string(c.Body())); body != "" {
		if err := json.Unmarshal([]byte(body), &req); err != nil {
			return writeFlareError(c, start, err.Error())
		}
	}
	if len(req.Proxy) == 0 && os.Getenv("PROXY_URL") != "" {
		proxy := map[string]any{"url": os.Getenv("PROXY_URL")}
		user := os.Getenv("PROXY_USERNAME")
		pass := os.Getenv("PROXY_PASSWORD")
		if user != "" || pass != "" {
			proxy["username"] = user
			proxy["password"] = pass
		}
		req.Proxy = proxy
	}
	if req.Cmd == nil {
		return writeFlareError(c, start, "Request parameter 'cmd' is mandatory.")
	}
	cmd := *req.Cmd
	switch cmd {
	case "sessions.create":
		proxy, err := flareProxyURL(req.Proxy)
		if err != nil {
			return writeFlareError(c, start, err.Error())
		}
		sess, fresh := s.flares.create(req.Session, proxy, false)
		msg := "Session already exists."
		if fresh {
			msg = "Session created successfully."
		}
		return writeFlareSuccess(c, start, msg, sess.ID, nil, nil)
	case "sessions.list":
		return writeFlareSuccess(c, start, "", nil, s.flares.list(), nil)
	case "sessions.destroy":
		if req.Session == "" || !s.flares.destroy(req.Session) {
			return writeFlareError(c, start, "The session doesn't exist.")
		}
		return writeFlareSuccess(c, start, "The session has been removed.", nil, nil, nil)
	case "request.get", "request.post":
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
	if !IsSafeURL(req.URL) {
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
	if req.Session != "" {
		var ttl time.Duration
		if req.SessionTTLMinutes > 0 {
			ttl = time.Duration(req.SessionTTLMinutes) * time.Minute
		}
		sess, _ := s.flares.get(req.Session, ttl)
		proxy = sess.Proxy
		sessionCookies = sess.Cookies
	} else {
		var err error
		proxy, err = flareProxyURL(req.Proxy)
		if err != nil {
			return writeFlareError(c, start, err.Error())
		}
	}
	requestCookies := flareCookiesFromRaw(req.Cookies)
	timeout := time.Duration(req.MaxTimeout) * time.Millisecond
	ctx, cancel := context.WithTimeout(c.UserContext(), timeout)
	defer cancel()
	opts := FlareRequestOptions{
		URL:               req.URL,
		Method:            method,
		PostData:          postData,
		Proxy:             proxy,
		Cookies:           requestCookies,
		SessionCookies:    sessionCookies,
		MaxTimeout:        timeout,
		DisableMedia:      req.DisableMedia != nil && *req.DisableMedia,
		WaitInSeconds:     req.WaitInSeconds,
		ReturnOnlyCookies: req.ReturnOnlyCookies,
		ReturnScreenshot:  req.ReturnScreenshot,
	}
	var result *FlareRequestResult
	var err error
	if fs, ok := s.bypasser.(FlareService); ok {
		result, err = fs.FlareRequest(ctx, opts)
	} else if method == "GET" {
		data, fallbackErr := s.bypasser.GetOrGenerateHTML(ctx, req.URL, proxy, true)
		if fallbackErr == nil && data != nil {
			result = &FlareRequestResult{URL: data.URL, StatusCode: 200, HTML: data.HTML, UserAgent: data.UserAgent, Cookies: []CookieInfo{}, AllCookies: []CookieInfo{}}
			for name, value := range data.Cookies {
				result.Cookies = append(result.Cookies, CookieInfo{Name: name, Value: value})
			}
			result.AllCookies = append(result.AllCookies, result.Cookies...)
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
		s.flares.updateCookies(req.Session, result.AllCookies)
	}
	cookies := result.Cookies
	if cookies == nil {
		cookies = []CookieInfo{}
	}
	solution := map[string]any{
		"url":             result.URL,
		"status":          200,
		"headers":         map[string]any{},
		"response":        result.HTML,
		"cookies":         cookies,
		"userAgent":       result.UserAgent,
		"screenshot":      nil,
		"turnstile_token": nil,
	}
	if result.Screenshot != "" {
		solution["screenshot"] = result.Screenshot
	}
	if req.ReturnOnlyCookies {
		solution["headers"] = nil
		solution["response"] = nil
	}
	message := "Challenge not detected!"
	if result.ChallengeSolved {
		message = "Challenge solved!"
	}
	var sessionVal any
	if req.Session != "" {
		sessionVal = req.Session
	}
	return writeFlareSuccess(c, start, message, sessionVal, nil, solution)
}

var errFlareBlocked = errors.New("Cloudflare has blocked this request. Probably your IP is banned for this site, check in your web browser.")

func flarePageBlocked(ctx context.Context, p *Page) bool {
	title, _ := p.Title(ctx)
	lowerTitle := strings.ToLower(strings.TrimSpace(title))
	return strings.HasPrefix(lowerTitle, "access denied") || strings.HasPrefix(lowerTitle, "attention required")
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
		if jobCtx.Err() != nil {
			if errors.Is(jobCtx.Err(), context.DeadlineExceeded) {
				return nil, context.DeadlineExceeded
			}
			return nil, jobCtx.Err()
		}
		return nil, errors.New("Failed to solve Cloudflare challenge")
	}
	if opts.WaitInSeconds > 0 {
		timer := time.NewTimer(time.Duration(opts.WaitInSeconds) * time.Second)
		select {
		case <-jobCtx.Done():
			timer.Stop()
			if errors.Is(jobCtx.Err(), context.DeadlineExceeded) {
				return nil, context.DeadlineExceeded
			}
			return nil, jobCtx.Err()
		case <-timer.C:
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
		pageHTML, _ = p.HTML(jobCtx)
	}
	screenshot := ""
	if opts.ReturnScreenshot {
		if shot, err := p.Screenshot(jobCtx); err == nil {
			screenshot = shot
		}
	}
	ua := mustGetUA(jobCtx, session, p)
	poison = false
	return &FlareRequestResult{
		URL:             finalURL,
		StatusCode:      200,
		HTML:            pageHTML,
		Cookies:         cookies,
		AllCookies:      allCookies,
		UserAgent:       ua,
		Screenshot:      screenshot,
		ChallengeSolved: res.CFDetected,
	}, nil
}
