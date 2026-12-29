package goandbypasscloudflare

import (
	"log/slog"
	"net/url"
	"strings"
	"time"

	"github.com/gofiber/fiber/v2"
)

const dashboardOutcomeKey = "dashboard_outcome"

func setDashboardOutcome(c *fiber.Ctx, category string) {
	if c == nil || category == "" {
		return
	}
	c.Locals(dashboardOutcomeKey, category)
}

func dashboardOutcomeOverride(c *fiber.Ctx) string {
	if c == nil {
		return ""
	}
	value, _ := c.Locals(dashboardOutcomeKey).(string)
	return value
}

// dashboardRequestSource classifies solver traffic and excludes internal and metadata endpoints.
func dashboardRequestSource(method, path, targetHost string) (string, bool) {
	if method == "" || method == "OPTIONS" {
		return "", false
	}
	switch {
	case path == "/health", strings.HasPrefix(path, "/cache/"), path == "/browsers",
		path == "/openapi.json", path == "/docs", path == "/redoc":
		return "", false
	}
	if targetHost != "" {
		return "mirror", true
	}
	switch path {
	case "/":
		return "", false
	case "/v1":
		return "flaresolverr", true
	case "/cookies":
		return "cookies", true
	case "/html":
		return "html", true
	case "/fetch":
		return "fetch", true
	case "/turnstile":
		return "turnstile", true
	case "/mcp":
		return "mcp", true
	default:
		return "mirror", true
	}
}

func dashboardDomainFromURL(raw string) string {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return ""
	}
	parsed, err := url.Parse(raw)
	if err != nil {
		return ""
	}
	if parsed.Hostname() == "" {
		parsed, err = url.Parse("https://" + raw)
		if err != nil {
			return ""
		}
	}
	return strings.ToLower(parsed.Hostname())
}

func (s *Server) recordDashboardRequest(c *fiber.Ctx, start time.Time, traceID, method, path, targetHost string, status int, elapsed time.Duration) {
	if s == nil || s.dashboard == nil || c == nil {
		return
	}
	source, include := dashboardRequestSource(method, path, targetHost)
	if !include {
		return
	}
	meta, _ := c.Locals(requestLogMetaKey).(requestLogMeta)
	rawURL := meta.url
	domain := ""
	if source == "mirror" {
		domain = dashboardDomainFromURL(targetHost)
		requestPath := string(c.Request().URI().Path())
		if requestPath == "" {
			requestPath = "/"
		}
		rawURL = "https://" + strings.TrimSpace(targetHost) + requestPath
		if query := string(c.Request().URI().QueryString()); query != "" {
			rawURL += "?" + query
		}
	} else {
		if rawURL == "" {
			rawURL = string(c.Request().URI().QueryArgs().Peek("url"))
		}
		domain = dashboardDomainFromURL(rawURL)
	}
	command := meta.cmd
	if source == "mirror" {
		command = ""
	}
	cacheStatus, cacheSource := dashboardCacheResult(c.UserContext())
	category, severity, success := classifyDashboardOutcome(status, dashboardOutcomeOverride(c))
	event := DashboardEvent{
		TimestampUnixMS: start.UnixMilli(),
		RequestID:       strings.Clone(traceID),
		Method:          strings.Clone(method),
		Source:          strings.Clone(source),
		Command:         strings.Clone(command),
		URL:             strings.Clone(sanitizeURLForLog(rawURL)),
		Domain:          strings.Clone(domain),
		Status:          status,
		CacheStatus:     strings.Clone(cacheStatus),
		CacheSource:     strings.Clone(cacheSource),
		DurationMS:      roundDashboardMS(float64(elapsed.Microseconds()) / 1000),
		Bytes:           len(c.Response().Body()),
		Success:         success,
		Category:        category,
		Severity:        severity,
	}
	s.dashboard.Record(event)
}

func newServerDashboardRecorder(cfg Config, logger *slog.Logger) *DashboardRecorder {
	if strings.TrimSpace(cfg.DashboardHistoryFile) == "" {
		return nil
	}
	recorder, err := NewDashboardRecorder(DashboardRecorderOptions{
		Path:      cfg.DashboardHistoryFile,
		MaxBytes:  cfg.DashboardHistoryMaxBytes,
		Retention: cfg.DashboardHistoryRetention,
		MaxEvents: cfg.DashboardHistoryMaxEvents,
	})
	if err != nil {
		if logger != nil {
			logger.Warn("dashboard history disabled", "path", cfg.DashboardHistoryFile, "error", safeErrorForLog(err))
		}
		return nil
	}
	return recorder
}
