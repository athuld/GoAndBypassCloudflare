package goandbypasscloudflare

import (
	"bytes"
	"context"
	"crypto/hmac"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/gofiber/fiber/v2"
)

const (
	msgMissingURL        = "url parameter is required when x-hostname header is not present"
	msgUnsafeURL         = "Invalid or unsafe URL - localhost and private IPs are not allowed"
	msgInvalidProxy      = "Proxy must start with http://, https://, socks4://, or socks5://"
	msgBypassFailed      = "Failed to bypass Cloudflare protection"
	msgCloudflareBlocked = "Cloudflare has blocked this request. Probably your IP is banned for this site, check in your web browser."
	msgInternalError     = "Internal server error"
	msgMirrorHostname    = "x-hostname header is required for request mirroring"
	msgMirrorUnsafe      = "Invalid or unsafe hostname - localhost and private IPs are not allowed"
	msgMirrorProxy       = "x-proxy must start with http://, https://, socks4://, or socks5://"
	msgTurnstileFail     = "Failed to solve Cloudflare Turnstile challenge"
)

// BypassService is the browser-backed backend used by the HTTP server.
type BypassService interface {
	GetOrGenerateCookies(ctx context.Context, rawURL, proxy string, bypassCache bool) (*BrowserData, error)
	GetOrGenerateHTML(ctx context.Context, rawURL, proxy string, bypassCache bool) (*BrowserData, error)
	FetchBytes(ctx context.Context, rawURL, proxy string, bypassCache bool) (*BrowserData, error)
	GetTurnstileToken(ctx context.Context, req TurnstileRequest, timeout time.Duration) (*TurnstileToken, error)
	PoolStats() PoolStats
	CacheStats() CacheStats
	ClearCache() int
	CacheEnabled() bool
	InvalidateCookies(rawURL, proxy string)
	Cleanup()
}

// MirrorService is the request mirroring backend used by the HTTP server.
type MirrorService interface {
	MirrorRequest(ctx context.Context, input MirrorInput) (*MirrorResponse, error)
	Cleanup()
}

// Server wraps the Fiber HTTP application and owns an optional browser pool.
type Server struct {
	cfg          Config
	app          *fiber.App
	bypasser     BypassService
	mirror       MirrorService
	ownsBypasser bool
	logger       *slog.Logger
	openapi      []byte
	flares       *flareStore
	ssrfAllow    []netip.Prefix
	dashboard    *DashboardRecorder
	startedAt    time.Time
}

// NewServer creates an HTTP server around the supplied backends.
func NewServer(cfg Config, bypasser BypassService, mirror MirrorService) *Server {
	s := &Server{
		cfg:       cfg,
		bypasser:  bypasser,
		mirror:    mirror,
		logger:    resolveLogger(cfg),
		flares:    newFlareStore(),
		ssrfAllow: parseTrustedCIDRs(cfg.SSRFAllowCIDRs),
		startedAt: time.Now().UTC(),
	}
	if cfg.AuthToken == "" {
		cfg.AuthToken = ""
	}
	s.dashboard = newServerDashboardRecorder(cfg, s.logger)
	s.buildApp()
	return s
}

// NewDefaultServer builds a server with a real browser pool and request mirror.
func NewDefaultServer(cfg Config, opts ...PoolOption) (*Server, error) {
	bypasser, err := NewCFBypasser(cfg, opts...)
	if err != nil {
		return nil, err
	}
	mirror := NewRequestMirror(cfg, bypasser)
	bypasser.mirror = mirror
	s := NewServer(cfg, bypasser, mirror)
	s.ownsBypasser = true
	return s, nil
}

// Handler returns the underlying Fiber app (useful for app.Test and custom listeners).
func (s *Server) Handler() *fiber.App { return s.app }

// Start launches the browser pool, serves HTTP on addr and shuts down when ctx is cancelled.
func (s *Server) Start(ctx context.Context, addr string) error {
	if strings.TrimSpace(addr) == "" {
		addr = DefaultListenAddr
	}
	if s.ownsBypasser {
		if starter, ok := s.bypasser.(interface{ Start(context.Context) error }); ok {
			if err := starter.Start(ctx); err != nil {
				s.cleanup()
				return err
			}
		}
	}
	ln, err := net.Listen("tcp", addr)
	if err != nil {
		s.log(ctx, slog.LevelError, "http server listen failed", "addr", addr, "error", safeErrorForLog(err))
		s.cleanup()
		return err
	}
	s.log(ctx, slog.LevelInfo, "http server listening", "addr", ln.Addr().String(), "browsers", s.cfg.BrowserCount)
	serveErr := make(chan error, 1)
	go func() { serveErr <- s.app.Listener(ln) }()
	select {
	case <-ctx.Done():
		s.log(ctx, slog.LevelInfo, "http server shutting down", "addr", ln.Addr().String())
		shutdownCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		_ = s.app.ShutdownWithContext(shutdownCtx)
		cancel()
		s.cleanup()
		return nil
	case err := <-serveErr:
		s.log(ctx, slog.LevelError, "http server stopped unexpectedly", "error", safeErrorForLog(err))
		s.cleanup()
		return err
	}
}

func (s *Server) cleanup() {
	if s.mirror != nil {
		s.mirror.Cleanup()
	}
	if s.bypasser != nil && s.ownsBypasser {
		s.bypasser.Cleanup()
	}
	if s.dashboard != nil {
		_ = s.dashboard.Close()
	}
}

// Start runs a complete GoAndBypassCloudflare HTTP server until ctx is cancelled.
func Start(ctx context.Context, cfg Config, addr string) error {
	server, err := NewDefaultServer(cfg)
	if err != nil {
		return err
	}
	return server.Start(ctx, addr)
}

func (s *Server) log(ctx context.Context, level slog.Level, msg string, args ...any) {
	traced(s.logger, ctx).Log(ctx, level, msg, args...)
}

const requestLogMetaKey = "request_log_meta"

type requestLogMeta struct {
	cmd string
	url string
}

func setRequestLogMeta(c *fiber.Ctx, cmd, rawURL string) {
	if c == nil {
		return
	}
	meta, _ := c.Locals(requestLogMetaKey).(requestLogMeta)
	if cmd != "" {
		meta.cmd = cmd
	}
	if rawURL != "" {
		meta.url = sanitizeURLForLog(rawURL)
	}
	c.Locals(requestLogMetaKey, meta)
}

func quietAccessStatusLog(path string, status int, err error) bool {
	if status >= http.StatusBadRequest || err != nil {
		return false
	}
	switch path {
	case "/health", "/browsers", "/cache/stats":
		return true
	default:
		return false
	}
}

func (s *Server) traceMiddleware(c *fiber.Ctx) error {
	start := time.Now()
	traceID := normalizeTraceID(string(c.Request().Header.Peek("X-Request-ID")))
	if traceID == "" {
		traceID = newTraceID()
	}
	c.Set("X-Request-ID", traceID)
	ctx := withDashboardCacheObservation(WithTraceID(c.UserContext(), traceID))
	c.SetUserContext(ctx)

	method := c.Method()
	path := truncateLogValue(c.Path(), 1024)
	query := sanitizeQuery(string(c.Request().URI().QueryString()))
	ip := c.IP()
	targetHost := ""
	if rawHost := headerValue(c, "x-hostname"); rawHost != "" {
		targetHost = normalizeHostname(rawHost)
	}
	startAttrs := []any{"method", method, "path", path, "query", query, "ip", ip}
	if targetHost != "" {
		startAttrs = append(startAttrs, "target_host", truncateLogValue(targetHost, 255))
	}
	s.log(ctx, slog.LevelDebug, "request started", startAttrs...)

	err := c.Next()
	elapsed := time.Since(start)
	status := c.Response().StatusCode()
	if err != nil {
		status = http.StatusInternalServerError
		var fe *fiber.Error
		if errors.As(err, &fe) {
			status = fe.Code
		}
	}
	attrs := []any{
		"method", method,
		"path", path,
		"query", query,
		"status", status,
		"duration_ms", elapsed.Milliseconds(),
		"ip", ip,
		"response_bytes", len(c.Response().Body()),
	}
	if targetHost != "" {
		attrs = append(attrs, "target_host", truncateLogValue(targetHost, 255))
	}
	if ua := string(c.Request().Header.UserAgent()); ua != "" {
		attrs = append(attrs, "user_agent", truncateLogValue(ua, 256))
	}
	if meta, ok := c.Locals(requestLogMetaKey).(requestLogMeta); ok {
		if meta.cmd != "" {
			attrs = append(attrs, "cmd", meta.cmd)
		}
		if meta.url != "" {
			attrs = append(attrs, "url", meta.url)
		}
	}
	if err != nil {
		attrs = append(attrs, "error", safeErrorForLog(err))
	}
	level := slog.LevelInfo
	switch {
	case status >= 500:
		level = slog.LevelError
	case status >= 400:
		level = slog.LevelWarn
	}
	if internal := hasHeader(c, mcpInternalHeader); !internal {
		if !quietAccessStatusLog(path, status, err) {
			s.log(ctx, level, "request completed", attrs...)
		}
		s.recordDashboardRequest(c, start, traceID, method, path, targetHost, status, elapsed)
	}
	return err
}

func (s *Server) buildApp() {
	s.app = fiber.New(fiber.Config{
		DisableStartupMessage: true,
		// Avoid fasthttp's once-per-second background date refresh goroutine;
		// reverse proxies can supply a Date header when required.
		DisableDefaultDate: true,
		BodyLimit:          64 * 1024 * 1024,
		ErrorHandler: func(c *fiber.Ctx, err error) error {
			code := fiber.StatusInternalServerError
			var fe *fiber.Error
			if errors.As(err, &fe) {
				code = fe.Code
			}
			s.log(c.UserContext(), slog.LevelError, "unhandled request error", "error", safeErrorForLog(err), "status", code)
			return c.Status(code).JSON(ErrorResponse{Detail: msgInternalError})
		},
	})
	s.app.Use(s.traceMiddleware)
	s.app.Use(s.middleware)
	s.app.Get("/health", s.handleHealth)
	s.app.Get("/", s.handleFlareIndex)
	s.app.Post("/v1", s.handleFlareV1)
	s.app.Get("/cookies", s.handleCookies)
	s.app.Get("/html", s.handleHTML)
	s.app.Get("/fetch", s.handleFetch)
	s.app.Post("/cache/clear", s.handleCacheClear)
	s.app.Get("/cache/stats", s.handleCacheStats)
	s.app.Get("/browsers", s.handleBrowsers)
	s.app.Get("/turnstile", s.handleTurnstileGet)
	s.app.Post("/turnstile", s.handleTurnstilePost)
	if s.cfg.MCPEnabled {
		s.app.Get("/mcp", s.handleMCPGet)
		s.app.Post("/mcp", s.handleMCP)
	}
	s.app.Get("/openapi.json", s.handleOpenAPI)
	s.app.Get("/docs", s.handleDocs)
	s.app.Get("/redoc", s.handleRedoc)
	s.app.All("/*", s.handleMirror)
	s.openapi = buildOpenAPI()
}

func (s *Server) middleware(c *fiber.Ctx) error {
	origin := string(c.Request().Header.Peek("Origin"))
	acrm := string(c.Request().Header.Peek("Access-Control-Request-Method"))
	if c.Method() == http.MethodOptions && origin != "" && acrm != "" {
		allowOrigin := "*"
		if len(c.Request().Header.Peek("Cookie")) > 0 {
			allowOrigin = origin
		}
		c.Set("Access-Control-Allow-Origin", allowOrigin)
		c.Set("Access-Control-Allow-Credentials", "true")
		c.Set("Vary", "Origin")
		reqHeaders := string(c.Request().Header.Peek("Access-Control-Request-Headers"))
		if reqHeaders == "" {
			reqHeaders = "*"
		}
		c.Set("Access-Control-Allow-Methods", acrm)
		c.Set("Access-Control-Allow-Headers", reqHeaders)
		return c.Status(http.StatusOK).SendString("OK")
	}
	if origin != "" {
		allowOrigin := "*"
		if len(c.Request().Header.Peek("Cookie")) > 0 {
			allowOrigin = origin
		}
		c.Set("Access-Control-Allow-Origin", allowOrigin)
		c.Set("Access-Control-Allow-Credentials", "true")
		c.Set("Vary", "Origin")
	}
	// Health checks are public so container orchestrators can probe liveness
	// without credentials.
	if c.Method() == http.MethodGet && c.Path() == "/health" {
		return c.Next()
	}
	if s.cfg.AuthToken != "" {
		given := string(c.Request().Header.Peek("x-auth-token"))
		if !hmac.Equal([]byte(given), []byte(s.cfg.AuthToken)) {
			return c.Status(fiber.StatusUnauthorized).JSON(ErrorResponse{Detail: "Missing or invalid x-auth-token header"})
		}
	}
	return c.Next()
}

func hasHeader(c *fiber.Ctx, name string) bool {
	found := false
	c.Request().Header.VisitAll(func(key, _ []byte) {
		if strings.EqualFold(string(key), name) {
			found = true
		}
	})
	return found
}

func headerValue(c *fiber.Ctx, name string) string {
	return string(c.Request().Header.Peek(name))
}

func detail(c *fiber.Ctx, status int, message string) error {
	if message == msgCloudflareBlocked {
		setDashboardOutcome(c, DashboardCategoryBlocked)
	}
	return c.Status(status).JSON(ErrorResponse{Detail: message})
}

func validationError(c *fiber.Ctx, loc []any, msg, typ string) error {
	return c.Status(fiber.StatusUnprocessableEntity).JSON(ValidationErrorResponse{
		Detail: []ValidationErrorItem{{Loc: loc, Msg: msg, Type: typ}},
	})
}

func parseRetries(raw string) (int, bool) {
	if raw == "" {
		return 5, true
	}
	n, err := strconv.Atoi(raw)
	if err != nil || n < 1 || n > 10 {
		return 0, false
	}
	return n, true
}

func parseBoolQuery(raw string) (bool, bool) {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "":
		return false, true
	case "true", "1", "yes", "on":
		return true, true
	case "false", "0", "no", "off":
		return false, true
	}
	return false, false
}

type commonQuery struct {
	url         string
	proxy       string
	retries     int
	bypassCache bool
}

func (s *Server) isSafeURL(rawURL string) bool {
	return isSafeURL(rawURL, s.ssrfAllow)
}

func (s *Server) parseCommonQuery(c *fiber.Ctx, checkRetries bool) (commonQuery, bool) {
	q := commonQuery{url: c.Query("url"), proxy: c.Query("proxy")}
	if checkRetries {
		retries, ok := parseRetries(c.Query("retries"))
		if !ok {
			_ = validationError(c, []any{"query", "retries"}, "Input should be a valid integer between 1 and 10", "value_error")
			return q, false
		}
		q.retries = retries
	} else {
		q.retries = 5
	}
	bypass, ok := parseBoolQuery(c.Query("bypassCookieCache"))
	if !ok {
		_ = validationError(c, []any{"query", "bypassCookieCache"}, "Input should be a valid boolean", "bool_parsing")
		return q, false
	}
	q.bypassCache = bypass
	if !hasHeader(c, "x-hostname") {
		if q.url == "" {
			_ = detail(c, http.StatusBadRequest, msgMissingURL)
			return q, false
		}
		if !s.isSafeURL(q.url) {
			_ = detail(c, http.StatusBadRequest, msgUnsafeURL)
			return q, false
		}
		if q.proxy != "" && !validProxy(q.proxy) {
			_ = detail(c, http.StatusBadRequest, msgInvalidProxy)
			return q, false
		}
	}
	return q, true
}

func (s *Server) handleHealth(c *fiber.Ctx) error {
	startedAt := s.startedAt
	if startedAt.IsZero() {
		startedAt = time.Now().UTC()
	}
	uptime := int64(time.Since(startedAt).Seconds())
	if uptime < 0 {
		uptime = 0
	}
	return c.Status(http.StatusOK).JSON(HealthResponse{
		Status:          "ok",
		StartedAtUnixMS: startedAt.UnixMilli(),
		UptimeSeconds:   uptime,
	})
}

func (s *Server) handleCookies(c *fiber.Ctx) error {
	q, ok := s.parseCommonQuery(c, true)
	if !ok {
		return nil
	}
	if hasHeader(c, "x-hostname") {
		return s.mirrorFromRoute(c)
	}
	start := time.Now()
	ctx := c.UserContext()
	s.log(ctx, slog.LevelDebug, "cookies request received", "url", sanitizeURLForLog(q.url), "proxy", safeProxyForLog(q.proxy), "bypass_cache", q.bypassCache, "retries", q.retries)
	data, err := s.bypasser.GetOrGenerateCookies(ctx, q.url, q.proxy, q.bypassCache)
	if err != nil {
		if errors.Is(err, ErrCloudflareBlocked) {
			s.log(ctx, slog.LevelWarn, "cookies request blocked", "url", sanitizeURLForLog(q.url), "error", safeErrorForLog(err), "duration_ms", time.Since(start).Milliseconds())
			return detail(c, http.StatusInternalServerError, msgCloudflareBlocked)
		}
		s.log(ctx, slog.LevelError, "cookies request failed", "url", sanitizeURLForLog(q.url), "error", safeErrorForLog(err), "duration_ms", time.Since(start).Milliseconds())
		return detail(c, http.StatusInternalServerError, msgInternalError)
	}
	if data == nil {
		s.log(ctx, slog.LevelWarn, "cookies request unsuccessful", "url", sanitizeURLForLog(q.url), "reason", "bypass_failed", "duration_ms", time.Since(start).Milliseconds())
		return detail(c, http.StatusInternalServerError, msgBypassFailed)
	}
	cookies := data.Cookies
	if cookies == nil {
		cookies = map[string]string{}
	}
	s.log(ctx, slog.LevelDebug, "cookies generated", "url", sanitizeURLForLog(q.url), "proxy", safeProxyForLog(q.proxy), "bypass_cache", q.bypassCache, "cookies_count", len(cookies), "duration_ms", time.Since(start).Milliseconds())
	return c.JSON(CookiesResponse{Cookies: cookies, UserAgent: data.UserAgent})
}

func normalizeHTTPStatus(status int) int {
	if status == 0 {
		return http.StatusOK
	}
	return status
}

func (s *Server) handleHTML(c *fiber.Ctx) error {
	q, ok := s.parseCommonQuery(c, true)
	if !ok {
		return nil
	}
	if hasHeader(c, "x-hostname") {
		return s.mirrorFromRoute(c)
	}
	start := time.Now()
	ctx := c.UserContext()
	s.log(ctx, slog.LevelDebug, "html request received", "url", sanitizeURLForLog(q.url), "proxy", safeProxyForLog(q.proxy), "bypass_cache", q.bypassCache, "retries", q.retries)
	data, err := s.bypasser.GetOrGenerateHTML(ctx, q.url, q.proxy, q.bypassCache)
	if err != nil {
		if errors.Is(err, ErrCloudflareBlocked) {
			s.log(ctx, slog.LevelWarn, "html request blocked", "url", sanitizeURLForLog(q.url), "error", safeErrorForLog(err), "duration_ms", time.Since(start).Milliseconds())
			return detail(c, http.StatusInternalServerError, msgCloudflareBlocked)
		}
		s.log(ctx, slog.LevelError, "html request failed", "url", sanitizeURLForLog(q.url), "error", safeErrorForLog(err), "duration_ms", time.Since(start).Milliseconds())
		return detail(c, http.StatusInternalServerError, msgInternalError)
	}
	if data == nil {
		s.log(ctx, slog.LevelWarn, "html request unsuccessful", "url", sanitizeURLForLog(q.url), "reason", "bypass_failed", "duration_ms", time.Since(start).Milliseconds())
		return detail(c, http.StatusInternalServerError, msgBypassFailed)
	}
	elapsed := time.Since(start).Milliseconds()
	s.log(ctx, slog.LevelDebug, "html generated", "url", sanitizeURLForLog(q.url), "proxy", safeProxyForLog(q.proxy), "bypass_cache", q.bypassCache, "final_url", sanitizeURLForLog(data.URL), "bytes", len(data.HTML), "cookies_count", len(data.Cookies), "duration_ms", elapsed)
	c.Set("Content-Type", "text/html; charset=utf-8")
	c.Set("x-cf-bypasser-cookies", strconv.Itoa(len(data.Cookies)))
	c.Set("x-cf-bypasser-user-agent", data.UserAgent)
	c.Set("x-cf-bypasser-final-url", data.URL)
	c.Set("x-processing-time-ms", strconv.FormatInt(elapsed, 10))
	return c.Status(normalizeHTTPStatus(data.StatusCode)).SendString(data.HTML)
}

func httpContentType(ct string) string {
	ct = strings.TrimSpace(ct)
	if ct == "" {
		return "application/octet-stream"
	}
	lower := strings.ToLower(ct)
	if strings.HasPrefix(lower, "text/") && !strings.Contains(lower, "charset=") {
		return ct + "; charset=utf-8"
	}
	return ct
}

func (s *Server) handleFetch(c *fiber.Ctx) error {
	q, ok := s.parseCommonQuery(c, false)
	if !ok {
		return nil
	}
	if hasHeader(c, "x-hostname") {
		return s.mirrorFromRoute(c)
	}
	start := time.Now()
	ctx := c.UserContext()
	s.log(ctx, slog.LevelDebug, "fetch request received", "url", sanitizeURLForLog(q.url), "proxy", safeProxyForLog(q.proxy), "bypass_cache", q.bypassCache)
	data, err := s.bypasser.FetchBytes(ctx, q.url, q.proxy, q.bypassCache)
	if err != nil {
		if errors.Is(err, ErrCloudflareBlocked) {
			s.log(ctx, slog.LevelWarn, "fetch request blocked", "url", sanitizeURLForLog(q.url), "error", safeErrorForLog(err), "duration_ms", time.Since(start).Milliseconds())
			return detail(c, http.StatusInternalServerError, msgCloudflareBlocked)
		}
		s.log(ctx, slog.LevelError, "fetch request failed", "url", sanitizeURLForLog(q.url), "error", safeErrorForLog(err), "duration_ms", time.Since(start).Milliseconds())
		return detail(c, http.StatusInternalServerError, msgInternalError)
	}
	if data == nil {
		s.log(ctx, slog.LevelWarn, "fetch request unsuccessful", "url", sanitizeURLForLog(q.url), "reason", "bypass_failed", "duration_ms", time.Since(start).Milliseconds())
		return detail(c, http.StatusInternalServerError, msgBypassFailed)
	}
	elapsed := time.Since(start).Milliseconds()
	s.log(ctx, slog.LevelDebug, "fetch completed", "url", sanitizeURLForLog(q.url), "proxy", safeProxyForLog(q.proxy), "bypass_cache", q.bypassCache, "final_url", sanitizeURLForLog(data.URL), "status_code", data.StatusCode, "content_type", data.ContentType, "bytes", len(data.Body), "cookies_count", len(data.Cookies), "duration_ms", elapsed)
	status := data.StatusCode
	if status == 0 {
		status = http.StatusOK
	}
	c.Set("Content-Type", httpContentType(data.ContentType))
	c.Set("x-cf-bypasser-cookies", strconv.Itoa(len(data.Cookies)))
	c.Set("x-cf-bypasser-user-agent", data.UserAgent)
	c.Set("x-cf-bypasser-final-url", data.URL)
	c.Set("x-processing-time-ms", strconv.FormatInt(elapsed, 10))
	return c.Status(status).Send(data.Body)
}

func (s *Server) handleCacheClear(c *fiber.Ctx) error {
	start := time.Now()
	cleared := s.bypasser.ClearCache()
	if s.mirror != nil {
		s.mirror.Cleanup()
	}
	s.log(c.UserContext(), slog.LevelDebug, "cache cleared", "entries_removed", cleared, "duration_ms", time.Since(start).Milliseconds())
	return c.JSON(CacheClearResponse{
		Status:  "success",
		Message: fmt.Sprintf("Cache cleared successfully - %d entries removed", cleared),
	})
}

func (s *Server) handleCacheStats(c *fiber.Ctx) error {
	stats := s.bypasser.CacheStats()
	s.log(c.UserContext(), slog.LevelDebug, "cache stats requested", "cached_entries", stats.CachedEntries, "total_hostnames", stats.TotalHostnames)
	return c.JSON(stats)
}

func (s *Server) handleBrowsers(c *fiber.Ctx) error {
	if hasHeader(c, "x-hostname") {
		return s.mirrorFromRoute(c)
	}
	stats := s.bypasser.PoolStats()
	s.log(c.UserContext(), slog.LevelDebug, "browser pool stats requested", "total", stats.Total, "available", stats.Available, "busy", stats.Busy, "restarting", stats.Restarting)
	return c.JSON(stats)
}

func (s *Server) handleTurnstileGet(c *fiber.Ctx) error {
	if hasHeader(c, "x-hostname") {
		return s.mirrorFromRoute(c)
	}
	urlParam := c.Query("url")
	sitekey := c.Query("sitekey")
	proxy := c.Query("proxy")
	if urlParam == "" {
		return detail(c, http.StatusBadRequest, "url parameter is required")
	}
	if strings.TrimSpace(sitekey) == "" {
		return detail(c, http.StatusBadRequest, "sitekey parameter is required")
	}
	if !s.isSafeURL(urlParam) {
		return detail(c, http.StatusBadRequest, msgUnsafeURL)
	}
	if proxy != "" && !validProxy(proxy) {
		return detail(c, http.StatusBadRequest, msgInvalidProxy)
	}
	req := TurnstileRequest{
		URL:      urlParam,
		SiteKey:  strings.TrimSpace(sitekey),
		Action:   c.Query("action"),
		CData:    c.Query("cdata"),
		PageData: c.Query("pagedata"),
		Proxy:    proxy,
	}
	return s.solveTurnstile(c, req)
}

type turnstilePayload struct {
	URL      string
	SiteKey  string
	Action   string
	CData    string
	PageData string
	Proxy    string
}

func decodeTurnstilePayload(body []byte) (turnstilePayload, []any, string) {
	var out turnstilePayload
	raw := map[string]json.RawMessage{}
	if err := json.Unmarshal(body, &raw); err != nil || raw == nil {
		return out, []any{"body"}, "Input should be a valid dictionary or object"
	}
	readRequired := func(field string) (string, []any, string) {
		val, exists := raw[field]
		if !exists || bytes.Equal(bytes.TrimSpace(val), []byte("null")) {
			return "", []any{"body", field}, "Field required"
		}
		var str string
		if err := json.Unmarshal(val, &str); err != nil {
			return "", []any{"body", field}, "Input should be a valid string"
		}
		if strings.TrimSpace(str) == "" {
			return "", []any{"body", field}, "Value error, " + field + " cannot be empty"
		}
		return strings.TrimSpace(str), nil, ""
	}
	readOptional := func(field string) (string, []any, string) {
		val, exists := raw[field]
		if !exists || bytes.Equal(bytes.TrimSpace(val), []byte("null")) {
			return "", nil, ""
		}
		var str string
		if err := json.Unmarshal(val, &str); err != nil {
			return "", []any{"body", field}, "Input should be a valid string"
		}
		return str, nil, ""
	}
	var loc []any
	var msg string
	if out.URL, loc, msg = readRequired("url"); loc != nil {
		return out, loc, msg
	}
	if out.SiteKey, loc, msg = readRequired("sitekey"); loc != nil {
		return out, loc, msg
	}
	if out.Action, loc, msg = readOptional("action"); loc != nil {
		return out, loc, msg
	}
	if out.CData, loc, msg = readOptional("cdata"); loc != nil {
		return out, loc, msg
	}
	if out.PageData, loc, msg = readOptional("pagedata"); loc != nil {
		return out, loc, msg
	}
	if out.Proxy, loc, msg = readOptional("proxy"); loc != nil {
		return out, loc, msg
	}
	if out.Proxy != "" && !validProxy(out.Proxy) {
		return out, []any{"body", "proxy"}, "Value error, " + msgInvalidProxy
	}
	return out, nil, ""
}

func (s *Server) handleTurnstilePost(c *fiber.Ctx) error {
	p, loc, msg := decodeTurnstilePayload(c.Body())
	if loc != nil {
		return validationError(c, loc, msg, "value_error")
	}
	if hasHeader(c, "x-hostname") {
		return s.mirrorFromRoute(c)
	}
	req := TurnstileRequest{URL: p.URL, SiteKey: p.SiteKey, Action: p.Action, CData: p.CData, PageData: p.PageData, Proxy: p.Proxy}
	if !s.isSafeURL(req.URL) {
		return detail(c, http.StatusBadRequest, msgUnsafeURL)
	}
	return s.solveTurnstile(c, req)
}

func (s *Server) solveTurnstile(c *fiber.Ctx, req TurnstileRequest) error {
	start := time.Now()
	setRequestLogMeta(c, "", req.URL)
	ctx := c.UserContext()
	s.log(ctx, slog.LevelDebug, "turnstile solve started", "url", sanitizeURLForLog(req.URL), "sitekey", req.SiteKey, "proxy", safeProxyForLog(req.Proxy))
	data, err := s.bypasser.GetTurnstileToken(ctx, req, 0)
	if err != nil {
		if errors.Is(err, ErrCloudflareBlocked) {
			s.log(ctx, slog.LevelWarn, "turnstile solve blocked", "url", sanitizeURLForLog(req.URL), "sitekey", req.SiteKey, "error", safeErrorForLog(err), "duration_ms", time.Since(start).Milliseconds())
			return detail(c, http.StatusInternalServerError, msgCloudflareBlocked)
		}
		s.log(ctx, slog.LevelError, "turnstile solve failed", "url", sanitizeURLForLog(req.URL), "sitekey", req.SiteKey, "error", safeErrorForLog(err), "duration_ms", time.Since(start).Milliseconds())
		return detail(c, http.StatusInternalServerError, msgTurnstileFail)
	}
	if data == nil || data.Token == "" {
		s.log(ctx, slog.LevelWarn, "turnstile solve unsuccessful", "url", sanitizeURLForLog(req.URL), "sitekey", req.SiteKey, "duration_ms", time.Since(start).Milliseconds())
		return detail(c, http.StatusInternalServerError, msgTurnstileFail)
	}
	s.log(ctx, slog.LevelDebug, "turnstile solved", "url", sanitizeURLForLog(req.URL), "sitekey", req.SiteKey, "elapsed_time_s", data.ElapsedTime, "duration_ms", time.Since(start).Milliseconds())
	return c.JSON(TurnstileResponse{
		Token:       data.Token,
		UserAgent:   data.UserAgent,
		ElapsedTime: data.ElapsedTime,
		SiteKey:     req.SiteKey,
		URL:         req.URL,
	})
}

func collectHeaders(c *fiber.Ctx) http.Header {
	headers := make(http.Header)
	c.Request().Header.VisitAll(func(key, value []byte) {
		k := http.CanonicalHeaderKey(string(key))
		headers[k] = append(headers[k], string(value))
	})
	return headers
}

func normalizeHostname(hostname string) string {
	if !strings.Contains(hostname, "://") {
		return hostname
	}
	if u, err := url.Parse(hostname); err == nil {
		if u.Host != "" {
			return u.Host
		}
		return strings.TrimPrefix(u.Path, "/")
	}
	return hostname
}

func (s *Server) mirrorFromRoute(c *fiber.Ctx) error {
	path := c.Params("*")
	if strings.HasPrefix(path, "cache/") {
		return detail(c, http.StatusNotFound, "Not found")
	}
	hostname := headerValue(c, "x-hostname")
	proxy := headerValue(c, "x-proxy")
	bypassCache := false
	switch strings.ToLower(headerValue(c, "x-bypass-cache")) {
	case "true", "1", "yes", "on":
		bypassCache = true
	}
	hostname = normalizeHostname(hostname)
	if hostname == "" {
		return detail(c, http.StatusBadRequest, msgMirrorHostname)
	}
	if !s.isSafeURL("https://" + hostname) {
		return detail(c, http.StatusBadRequest, msgMirrorUnsafe)
	}
	if proxy != "" && !validProxy(proxy) {
		return detail(c, http.StatusBadRequest, msgMirrorProxy)
	}
	start := time.Now()
	ctx := c.UserContext()
	requestPath := "/"
	if path != "" {
		requestPath = "/" + path
	}
	query := string(c.Request().URI().QueryString())
	body := c.Body()
	s.log(ctx, slog.LevelDebug, "mirror request received", "method", c.Method(), "hostname", hostname, "path", truncateLogValue(requestPath, 1024), "query", sanitizeQuery(query), "proxy", safeProxyForLog(proxy), "bypass_cache", bypassCache, "request_bytes", len(body))
	input := MirrorInput{
		Method:      c.Method(),
		Hostname:    hostname,
		Path:        requestPath,
		QueryString: query,
		Headers:     collectHeaders(c),
		Proxy:       proxy,
		BypassCache: bypassCache,
		Body:        body,
	}
	resp, err := s.mirror.MirrorRequest(ctx, input)
	if err != nil || resp == nil {
		if errors.Is(err, ErrCloudflareBlocked) {
			s.log(ctx, slog.LevelWarn, "mirror request blocked", "method", input.Method, "hostname", hostname, "path", truncateLogValue(requestPath, 1024), "error", safeErrorForLog(err), "duration_ms", time.Since(start).Milliseconds())
			return detail(c, http.StatusInternalServerError, msgCloudflareBlocked)
		}
		if err != nil {
			s.log(ctx, slog.LevelError, "mirror request failed", "method", input.Method, "hostname", hostname, "path", truncateLogValue(requestPath, 1024), "error", safeErrorForLog(err), "duration_ms", time.Since(start).Milliseconds())
		} else {
			s.log(ctx, slog.LevelError, "mirror request returned no response", "method", input.Method, "hostname", hostname, "path", truncateLogValue(requestPath, 1024), "duration_ms", time.Since(start).Milliseconds())
		}
		return detail(c, http.StatusInternalServerError, msgInternalError)
	}
	s.log(ctx, slog.LevelDebug, "mirror request completed", "method", input.Method, "hostname", hostname, "path", truncateLogValue(requestPath, 1024), "status_code", resp.StatusCode, "response_bytes", len(resp.Body), "bypass_cache", bypassCache, "duration_ms", time.Since(start).Milliseconds())
	for key, values := range resp.Headers {
		lower := strings.ToLower(key)
		if lower == "content-length" {
			continue
		}
		for i, value := range values {
			if i == 0 {
				c.Response().Header.Set(key, value)
			} else {
				c.Response().Header.Add(key, value)
			}
		}
	}
	if len(resp.Headers.Values("Content-Length")) > 0 {
		c.Set("Content-Length", strconv.Itoa(len(resp.Body)))
	}
	c.Set("x-cf-bypasser-version", Version)
	c.Set("x-processing-time-ms", strconv.FormatInt(time.Since(start).Milliseconds(), 10))
	c.Set("x-cache-bypassed", strconv.FormatBool(bypassCache))
	return c.Status(resp.StatusCode).Send(resp.Body)
}

func (s *Server) handleMirror(c *fiber.Ctx) error {
	return s.mirrorFromRoute(c)
}

func (s *Server) handleOpenAPI(c *fiber.Ctx) error {
	c.Set("Content-Type", "application/json")
	return c.Status(http.StatusOK).Send(s.openapi)
}

const docsHTML = `<!DOCTYPE html>
<html>
<head>
  <title>GoAndBypassCloudflare - Swagger UI</title>
  <meta charset="utf-8"/>
  <link rel="stylesheet" href="https://cdn.jsdelivr.net/npm/swagger-ui-dist@5/swagger-ui.css"/>
</head>
<body>
<div id="swagger-ui"></div>
<script src="https://cdn.jsdelivr.net/npm/swagger-ui-dist@5/swagger-ui-bundle.js"></script>
<script>
window.onload = function() {
  window.ui = SwaggerUIBundle({url: "/openapi.json", dom_id: "#swagger-ui"});
};
</script>
</body>
</html>`

const redocHTML = `<!DOCTYPE html>
<html>
<head>
  <title>GoAndBypassCloudflare - ReDoc</title>
  <meta charset="utf-8"/>
  <meta name="viewport" content="width=device-width, initial-scale=1"/>
</head>
<body>
<redoc spec-url="/openapi.json"></redoc>
<script src="https://cdn.jsdelivr.net/npm/redoc@next/bundles/redoc.standalone.js"></script>
</body>
</html>`

func (s *Server) handleDocs(c *fiber.Ctx) error {
	c.Set("Content-Type", "text/html; charset=utf-8")
	return c.Status(http.StatusOK).SendString(docsHTML)
}

func (s *Server) handleRedoc(c *fiber.Ctx) error {
	c.Set("Content-Type", "text/html; charset=utf-8")
	return c.Status(http.StatusOK).SendString(redocHTML)
}

func queryParam(name, typ, description string, required bool, def any) fiber.Map {
	schema := fiber.Map{"type": typ}
	if def != nil {
		schema["default"] = def
	}
	p := fiber.Map{"name": name, "in": "query", "required": required, "schema": schema}
	if description != "" {
		p["description"] = description
	}
	return p
}

func buildOpenAPI() []byte {
	bodyRequest := fiber.Map{
		"required": true,
		"content":  fiber.Map{"application/json": fiber.Map{"schema": fiber.Map{"$ref": "#/components/schemas/TurnstileRequest"}}},
	}
	okJSON := fiber.Map{"200": fiber.Map{"description": "Successful Response", "content": fiber.Map{"application/json": fiber.Map{"schema": fiber.Map{"type": "object"}}}}}
	errResp := func(code string) fiber.Map { return fiber.Map{code: fiber.Map{"description": "Error"}} }
	paths := fiber.Map{}
	paths["/health"] = fiber.Map{"get": fiber.Map{
		"summary": "Health check", "operationId": "health_health_get",
		"responses": fiber.Map{"200": fiber.Map{"description": "Successful Response", "content": fiber.Map{"application/json": fiber.Map{"schema": fiber.Map{"type": "object"}}}}},
	}}
	paths["/"] = fiber.Map{"get": fiber.Map{
		"summary": "FlareSolverr index", "operationId": "index__get",
		"responses": fiber.Map{"200": okJSON["200"], "400": errResp("400")["400"]},
	}}
	paths["/v1"] = fiber.Map{"post": fiber.Map{
		"summary": "FlareSolverr v1 command endpoint", "operationId": "flaresolverr_v1_v1_post",
		"requestBody": fiber.Map{"required": true, "content": fiber.Map{"application/json": fiber.Map{"schema": fiber.Map{"type": "object"}}}},
		"responses":   fiber.Map{"200": okJSON["200"], "500": errResp("500")["500"]},
	}}
	paths["/cookies"] = fiber.Map{"get": fiber.Map{
		"summary": "Get cookies", "operationId": "get_cookies_cookies_get",
		"parameters": []fiber.Map{
			queryParam("url", "string", "Target URL to get cookies for", false, nil),
			queryParam("retries", "integer", "Number of retry attempts", false, 5),
			queryParam("proxy", "string", "Proxy URL (optional)", false, nil),
			queryParam("bypassCookieCache", "boolean", "Force fresh cookie generation", false, false),
		},
		"responses": fiber.Map{"200": okJSON["200"], "400": errResp("400")["400"], "500": errResp("500")["500"], "422": errResp("422")["422"]},
	}}
	paths["/html"] = fiber.Map{"get": fiber.Map{
		"summary": "Get html", "operationId": "get_html_html_get",
		"parameters": []fiber.Map{
			queryParam("url", "string", "Target URL to get HTML content for", false, nil),
			queryParam("retries", "integer", "Number of retry attempts", false, 5),
			queryParam("proxy", "string", "Proxy URL (optional)", false, nil),
			queryParam("bypassCookieCache", "boolean", "Force fresh cookie generation", false, false),
		},
		"responses": fiber.Map{"200": okJSON["200"], "400": errResp("400")["400"], "500": errResp("500")["500"], "422": errResp("422")["422"]},
	}}
	paths["/fetch"] = fiber.Map{"get": fiber.Map{
		"summary": "Fetch", "operationId": "fetch_fetch_get",
		"parameters": []fiber.Map{
			queryParam("url", "string", "URL of the resource (PDF, image, JSON...) to download", false, nil),
			queryParam("proxy", "string", "Proxy URL (optional)", false, nil),
			queryParam("bypassCookieCache", "boolean", "Force fresh cookie generation", false, false),
		},
		"responses": fiber.Map{"200": okJSON["200"], "400": errResp("400")["400"], "500": errResp("500")["500"], "422": errResp("422")["422"]},
	}}
	paths["/turnstile"] = fiber.Map{
		"get": fiber.Map{
			"summary": "Generate a Turnstile clearance token via GET query parameters.", "operationId": "solve_turnstile_get_turnstile_get",
			"parameters": []fiber.Map{
				queryParam("url", "string", "Target webpage URL where Turnstile is verified", false, nil),
				queryParam("sitekey", "string", "Cloudflare Turnstile sitekey", false, nil),
				queryParam("action", "string", "Optional Turnstile action parameter", false, nil),
				queryParam("cdata", "string", "Optional Turnstile cData parameter", false, nil),
				queryParam("pagedata", "string", "Optional Turnstile chlPageData parameter", false, nil),
				queryParam("proxy", "string", "Proxy URL (optional)", false, nil),
			},
			"responses": fiber.Map{"200": okJSON["200"], "400": errResp("400")["400"], "500": errResp("500")["500"], "422": errResp("422")["422"]},
		},
		"post": fiber.Map{
			"summary": "Generate a Turnstile clearance token by injecting a widget-only page into runtime browser.", "operationId": "solve_turnstile_post_turnstile_post",
			"requestBody": bodyRequest,
			"responses":   fiber.Map{"200": okJSON["200"], "400": errResp("400")["400"], "500": errResp("500")["500"], "422": errResp("422")["422"]},
		},
	}
	paths["/cache/clear"] = fiber.Map{"post": fiber.Map{
		"summary": "Clear cache", "operationId": "clear_cache_cache_clear_post",
		"responses": fiber.Map{"200": okJSON["200"], "500": errResp("500")["500"]},
	}}
	paths["/cache/stats"] = fiber.Map{"get": fiber.Map{
		"summary": "Cache stats", "operationId": "cache_stats_cache_stats_get",
		"responses": fiber.Map{"200": okJSON["200"], "500": errResp("500")["500"]},
	}}
	paths["/browsers"] = fiber.Map{"get": fiber.Map{
		"summary": "Browsers", "operationId": "browsers_browsers_get",
		"responses": fiber.Map{"200": okJSON["200"], "500": errResp("500")["500"]},
	}}
	paths["/mcp"] = fiber.Map{
		"get": fiber.Map{
			"summary": "MCP server info", "operationId": "mcp_get_mcp_get",
			"description": "Stateless MCP server; only POST JSON-RPC messages are accepted. GET returns 405 with Allow: POST.",
			"responses":   fiber.Map{"405": errResp("405")["405"]},
		},
		"post": fiber.Map{
			"summary": "MCP JSON-RPC endpoint", "operationId": "mcp_post_mcp_post",
			"description": "Model Context Protocol (Streamable HTTP, JSON-RPC 2.0) endpoint exposing GoAndBypassCloudflare operations as tools.",
			"requestBody": fiber.Map{"required": true, "content": fiber.Map{"application/json": fiber.Map{"schema": fiber.Map{"type": "object"}}}},
			"responses":   fiber.Map{"200": okJSON["200"], "202": fiber.Map{"description": "Notification accepted"}, "400": errResp("400")["400"], "500": errResp("500")["500"]},
		},
	}
	catchAll := fiber.Map{}
	for _, method := range []string{"get", "post", "put", "delete", "patch", "head", "options"} {
		catchAll[method] = fiber.Map{
			"summary": "Mirror request", "operationId": "mirror_request__path__" + method,
			"parameters": []fiber.Map{{
				"name": "path", "in": "path", "required": true,
				"schema": fiber.Map{"type": "string", "title": "Path"},
			}},
			"responses": fiber.Map{"200": okJSON["200"], "400": errResp("400")["400"], "404": errResp("404")["404"], "422": errResp("422")["422"]},
		}
	}
	paths["/{path}"] = catchAll
	spec := fiber.Map{
		"openapi": "3.1.0",
		"info": fiber.Map{
			"title":       "GoAndBypassCloudflare",
			"description": "Go browser-pool Cloudflare bypasser with request mirroring",
			"version":     Version,
		},
		"paths": paths,
		"components": fiber.Map{"schemas": fiber.Map{
			"TurnstileRequest": fiber.Map{
				"type":     "object",
				"required": []string{"url", "sitekey"},
				"properties": fiber.Map{
					"url":      fiber.Map{"type": "string", "title": "Url"},
					"sitekey":  fiber.Map{"type": "string", "title": "Sitekey"},
					"action":   fiber.Map{"type": []string{"string", "null"}, "title": "Action"},
					"cdata":    fiber.Map{"type": []string{"string", "null"}, "title": "Cdata"},
					"pagedata": fiber.Map{"type": []string{"string", "null"}, "title": "Pagedata"},
					"proxy":    fiber.Map{"type": []string{"string", "null"}, "title": "Proxy"},
				},
			},
		}},
	}
	data, _ := json.Marshal(spec)
	return data
}
