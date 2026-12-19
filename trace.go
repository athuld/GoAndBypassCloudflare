package goandbypasscloudflare

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"log/slog"
	"net/url"
	"os"
	"regexp"
	"strings"
)

type traceIDKey struct{}

// WithTraceID attaches a request trace ID to ctx so downstream logs carry it.
func WithTraceID(ctx context.Context, id string) context.Context {
	if ctx == nil {
		ctx = context.Background()
	}
	id = normalizeTraceID(id)
	if id == "" {
		return ctx
	}
	return context.WithValue(ctx, traceIDKey{}, id)
}

// TraceIDFromContext returns the request trace ID stored in ctx, if any.
func TraceIDFromContext(ctx context.Context) string {
	if ctx == nil {
		return ""
	}
	id, _ := ctx.Value(traceIDKey{}).(string)
	return id
}

func normalizeTraceID(id string) string {
	id = strings.TrimSpace(id)
	if id == "" || len(id) > 128 {
		return ""
	}
	for i := 0; i < len(id); i++ {
		c := id[i]
		if (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') || c == '-' || c == '_' || c == '.' || c == ':' {
			continue
		}
		return ""
	}
	return id
}

func newTraceID() string {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "trace-unavailable"
	}
	return hex.EncodeToString(b[:])
}

func parseLogLevel(raw string) slog.Level {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "debug":
		return slog.LevelDebug
	case "warn", "warning":
		return slog.LevelWarn
	case "error":
		return slog.LevelError
	default:
		return slog.LevelInfo
	}
}

func resolveLogger(cfg Config) *slog.Logger {
	if cfg.Logger != nil {
		return cfg.Logger
	}
	levelName := cfg.LogLevel
	if strings.TrimSpace(levelName) == "" {
		levelName = os.Getenv("CF_LOG_LEVEL")
	}
	handler := slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: parseLogLevel(levelName)})
	return slog.New(handler)
}

func traced(logger *slog.Logger, ctx context.Context) *slog.Logger {
	if logger == nil {
		logger = slog.Default()
	}
	if id := TraceIDFromContext(ctx); id != "" {
		return logger.With("trace_id", id)
	}
	return logger
}

func truncateLogValue(s string, max int) string {
	if max > 0 && len(s) > max {
		return s[:max] + "..."
	}
	return s
}

func sensitiveQueryKey(key string) bool {
	switch strings.ToLower(key) {
	case "token", "access_token", "refresh_token", "id_token", "api_key", "apikey", "key",
		"secret", "client_secret", "password", "passwd", "pwd", "auth", "authorization",
		"signature", "sig", "session", "sessionid", "cookie", "cf_clearance":
		return true
	default:
		return false
	}
}

func sanitizeQuery(rawQuery string) string {
	if rawQuery == "" {
		return ""
	}
	pairs := strings.Split(rawQuery, "&")
	for i, pair := range pairs {
		rawKey, rawVal, hasValue := strings.Cut(pair, "=")
		key, err := url.QueryUnescape(rawKey)
		if err != nil {
			key = rawKey
		}
		val := rawVal
		if hasValue {
			if decoded, err := url.QueryUnescape(rawVal); err == nil {
				val = decoded
			}
			switch {
			case strings.EqualFold(key, "proxy"):
				val = RedactProxy(val)
			case sensitiveQueryKey(key):
				val = "***"
			}
			pairs[i] = quotePlus(key) + "=" + quotePlus(val)
		} else {
			pairs[i] = quotePlus(key)
		}
	}
	return truncateLogValue(strings.Join(pairs, "&"), 2048)
}

var urlCredentialsPattern = regexp.MustCompile(`([a-zA-Z][a-zA-Z0-9+.-]*://[^/\s:@]+):([^/\s@]+)@`)

func safeErrorForLog(err error) string {
	if err == nil {
		return ""
	}
	return urlCredentialsPattern.ReplaceAllString(err.Error(), "${1}:***@")
}

func sanitizeURLForLog(rawURL string) string {
	if rawURL == "" {
		return ""
	}
	u, err := url.Parse(rawURL)
	if err != nil {
		return truncateLogValue(rawURL, 512)
	}
	u.User = nil
	if u.RawQuery != "" {
		u.RawQuery = sanitizeQuery(u.RawQuery)
	}
	if u.Fragment != "" {
		u.Fragment = ""
	}
	return truncateLogValue(u.String(), 1024)
}

func safeProxyForLog(proxy string) string {
	if proxy == "" {
		return ""
	}
	return RedactProxy(proxy)
}
