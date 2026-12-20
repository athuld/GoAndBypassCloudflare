package goandbypasscloudflare

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"io"
	"log/slog"
	"net/url"
	"os"
	"regexp"
	"strconv"
	"strings"
	"sync"
)

const (
	ansiReset     = "\x1b[0m"
	ansiRed       = "\x1b[1;31m"
	ansiGreen     = "\x1b[1;32m"
	ansiYellow    = "\x1b[1;33m"
	ansiBlue      = "\x1b[1;34m"
	ansiCyan      = "\x1b[1;36m"
	ansiDimGray   = "\x1b[2;90m"
	logTagError   = "ERROR"
	logTagWarn    = "WARN"
	logTagCache   = "CACHE HIT"
	logTagRequest = "REQUEST"
	logTagInfo    = "INFO"
	logTagDebug   = "DEBUG"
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

// NewLogger creates the default minimal human-readable logger with color-coded
// tags for errors, warnings, cache hits, normal requests, info and debug
// entries. Trace IDs are omitted unless CF_LOG_TRACE_ID=true. Set
// CF_LOG_COLOR=false (or NO_COLOR) to disable ANSI colors.
func NewLogger(w io.Writer, level slog.Level) *slog.Logger {
	if w == nil {
		w = os.Stderr
	}
	return slog.New(&humanLogHandler{
		w:        w,
		mu:       &sync.Mutex{},
		level:    level,
		color:    logColorEnabled(),
		traceIDs: logTraceIDEnabled(),
	})
}

func resolveLogger(cfg Config) *slog.Logger {
	if cfg.Logger != nil {
		return cfg.Logger
	}
	levelName := cfg.LogLevel
	if strings.TrimSpace(levelName) == "" {
		levelName = os.Getenv("CF_LOG_LEVEL")
	}
	return NewLogger(os.Stderr, parseLogLevel(levelName))
}

func logColorEnabled() bool {
	if raw := strings.TrimSpace(strings.ToLower(os.Getenv("CF_LOG_COLOR"))); raw != "" {
		return raw != "0" && raw != "false" && raw != "no" && raw != "off"
	}
	if raw, ok := os.LookupEnv("NO_COLOR"); ok && strings.TrimSpace(raw) != "" {
		return false
	}
	return true
}

func logTraceIDEnabled() bool {
	switch strings.ToLower(strings.TrimSpace(os.Getenv("CF_LOG_TRACE_ID"))) {
	case "1", "true", "yes", "on":
		return true
	default:
		return false
	}
}

type logField struct {
	key   string
	value string
}

type humanLogHandler struct {
	w        io.Writer
	mu       *sync.Mutex
	level    slog.Level
	color    bool
	traceIDs bool
	attrs    []logField
	groups   []string
}

func (h *humanLogHandler) Enabled(_ context.Context, level slog.Level) bool {
	return level >= h.level
}

func (h *humanLogHandler) WithAttrs(attrs []slog.Attr) slog.Handler {
	nh := *h
	nh.attrs = append(append([]logField(nil), h.attrs...), h.collectAttrs(h.groups, attrs)...)
	return &nh
}

func (h *humanLogHandler) WithGroup(name string) slog.Handler {
	if name == "" {
		return h
	}
	nh := *h
	nh.groups = append(append([]string(nil), h.groups...), name)
	return &nh
}

func (h *humanLogHandler) collectAttrs(groups []string, attrs []slog.Attr) []logField {
	var fields []logField
	var walk func(prefix []string, attr slog.Attr)
	walk = func(prefix []string, attr slog.Attr) {
		attr.Value = attr.Value.Resolve()
		if attr.Value.Kind() == slog.KindGroup {
			next := prefix
			if attr.Key != "" {
				next = append(append([]string(nil), prefix...), attr.Key)
			}
			for _, child := range attr.Value.Group() {
				walk(next, child)
			}
			return
		}
		key := attr.Key
		if key == "" {
			return
		}
		if key == "trace_id" && !h.traceIDs {
			return
		}
		if len(prefix) > 0 {
			key = strings.Join(prefix, ".") + "." + key
		}
		fields = appendOrReplaceField(fields, logField{key: key, value: formatLogValue(attr.Value)})
	}
	for _, attr := range attrs {
		walk(groups, attr)
	}
	return fields
}

func appendOrReplaceField(fields []logField, field logField) []logField {
	for i := range fields {
		if fields[i].key == field.key {
			fields[i].value = field.value
			return fields
		}
	}
	return append(fields, field)
}

func (h *humanLogHandler) Handle(_ context.Context, r slog.Record) error {
	fields := append([]logField(nil), h.attrs...)
	recordAttrs := make([]slog.Attr, 0, r.NumAttrs())
	r.Attrs(func(attr slog.Attr) bool {
		recordAttrs = append(recordAttrs, attr)
		return true
	})
	fields = append(fields, h.collectAttrs(h.groups, recordAttrs)...)

	msg := singleLineLogText(r.Message)
	body := formatHumanLog(r.Level, msg, fields)
	if traceID := logFieldValue(fields, "trace_id"); traceID != "" {
		body += " trace_id=" + traceID
	}
	tag := classifyLogTag(r.Level, msg)
	line := "[" + tag + "] " + body
	if h.color {
		line = logTagColor(tag) + "[" + tag + "]" + ansiReset + " " + body
	}
	line = singleLineLogText(line) + "\n"

	h.mu.Lock()
	defer h.mu.Unlock()
	_, err := io.WriteString(h.w, line)
	return err
}

func singleLineLogText(s string) string {
	return strings.NewReplacer("\r\n", " ", "\n", " ", "\r", " ").Replace(s)
}

func formatLogValue(v slog.Value) string {
	v = v.Resolve()
	switch v.Kind() {
	case slog.KindString:
		return v.String()
	case slog.KindBool:
		return strconv.FormatBool(v.Bool())
	case slog.KindInt64:
		return strconv.FormatInt(v.Int64(), 10)
	case slog.KindUint64:
		return strconv.FormatUint(v.Uint64(), 10)
	case slog.KindFloat64:
		return strconv.FormatFloat(v.Float64(), 'g', -1, 64)
	case slog.KindDuration:
		return v.Duration().String()
	case slog.KindTime:
		return v.Time().Format("2006-01-02T15:04:05Z07:00")
	default:
		return fmt.Sprint(v.Any())
	}
}

func logFieldValue(fields []logField, key string) string {
	for _, f := range fields {
		if f.key == key {
			return f.value
		}
	}
	return ""
}

func classifyLogTag(level slog.Level, msg string) string {
	switch {
	case level >= slog.LevelError:
		return logTagError
	case level >= slog.LevelWarn:
		return logTagWarn
	}
	if isCacheHitMessage(msg) {
		return logTagCache
	}
	if isNormalRequestMessage(msg) {
		return logTagRequest
	}
	if level <= slog.LevelDebug {
		return logTagDebug
	}
	return logTagInfo
}

func isCacheHitMessage(msg string) bool {
	return msg == "cookie cache hit" ||
		msg == "cookies served from cache" ||
		msg == "cookies served from cache after wait" ||
		msg == "response served from cache" ||
		msg == "flare request served from response cache" ||
		msg == "flare request served from cache" ||
		msg == "flare session request served from cache"
}

func isNormalRequestMessage(msg string) bool {
	return msg == "request started" ||
		msg == "request completed" ||
		msg == "mirror request completed"
}

func logTagColor(tag string) string {
	switch tag {
	case logTagError:
		return ansiRed
	case logTagWarn:
		return ansiYellow
	case logTagCache:
		return ansiCyan
	case logTagRequest:
		return ansiGreen
	case logTagDebug:
		return ansiDimGray
	default:
		return ansiBlue
	}
}

func formatHumanLog(level slog.Level, msg string, fields []logField) string {
	switch msg {
	case "request started", "request completed":
		return formatRequestLog(msg, fields)
	case "mirror request completed":
		return formatMirrorRequestLog(fields)
	case "cookies served from cache", "cookies served from cache after wait":
		text := msg
		if u := logFieldValue(fields, "url"); u != "" {
			text += ": " + u
		}
		if n := logFieldValue(fields, "cookies_count"); n != "" {
			text += " (" + n + " cookies)"
		}
		return text
	case "cookie cache hit":
		return "cookie cache hit"
	case "response served from cache":
		text := msg
		if mode := logFieldValue(fields, "mode"); mode != "" {
			text += " (" + mode + ")"
		}
		if u := logFieldValue(fields, "url"); u != "" {
			text += ": " + u
		}
		if n := logFieldValue(fields, "bytes"); n != "" {
			text += " (" + n + " bytes)"
		}
		return text
	case "flare request served from response cache":
		text := msg
		if u := logFieldValue(fields, "url"); u != "" {
			text += ": " + u
		}
		if n := logFieldValue(fields, "bytes"); n != "" {
			text += " (" + n + " bytes)"
		}
		return text
	case "flare request served from cache", "flare session request served from cache":
		text := msg
		if u := logFieldValue(fields, "url"); u != "" {
			text += ": " + u
		}
		if finalURL := logFieldValue(fields, "final_url"); finalURL != "" && finalURL != logFieldValue(fields, "url") {
			text += " -> " + finalURL
		}
		var details []string
		if n := logFieldValue(fields, "cookies_count"); n != "" {
			details = append(details, n+" cookies")
		}
		if n := logFieldValue(fields, "bytes"); n != "" {
			details = append(details, n+" bytes")
		}
		if ms := logFieldValue(fields, "duration_ms"); ms != "" {
			details = append(details, ms+"ms")
		}
		if len(details) > 0 {
			text += " (" + strings.Join(details, ", ") + ")"
		}
		return text
	case "starting GoAndBypassCloudflare":
		text := "starting GoAndBypassCloudflare"
		if addr := logFieldValue(fields, "addr"); addr != "" {
			text += " on " + addr
		}
		var details []string
		if n := logFieldValue(fields, "browsers"); n != "" {
			details = append(details, n+" browsers")
		}
		if n := logFieldValue(fields, "workers"); n != "" {
			details = append(details, n+" workers")
		}
		if len(details) > 0 {
			text += " (" + strings.Join(details, ", ") + ")"
		}
		return text
	case "browser pool started":
		text := "browser pool started"
		n, kind := logFieldValue(fields, "browsers"), logFieldValue(fields, "browser_kind")
		if n != "" && kind != "" {
			text += " (" + n + " " + kind + ")"
		} else if n != "" {
			text += " (" + n + " browsers)"
		}
		return text
	case "http server listening", "http server shutting down":
		if addr := logFieldValue(fields, "addr"); addr != "" {
			return msg + " on " + addr
		}
		return msg
	}
	return formatGenericLog(level, msg, fields)
}

func formatRequestLog(msg string, fields []logField) string {
	method := logFieldValue(fields, "method")
	if method == "" {
		method = "REQUEST"
	}
	target := logFieldValue(fields, "path")
	if target == "" {
		target = "/"
	}
	if query := logFieldValue(fields, "query"); query != "" {
		target += "?" + query
	}
	text := method + " " + target
	if host := logFieldValue(fields, "target_host"); host != "" {
		text += " (" + host + ")"
	}
	var requestDetails []string
	if cmd := logFieldValue(fields, "cmd"); cmd != "" {
		requestDetails = append(requestDetails, "cmd="+cmd)
	}
	if requestedURL := logFieldValue(fields, "url"); requestedURL != "" {
		requestDetails = append(requestDetails, "url="+requestedURL)
	}
	if len(requestDetails) > 0 {
		text += " (" + strings.Join(requestDetails, ", ") + ")"
	}
	if msg == "request completed" {
		status := logFieldValue(fields, "status")
		if status == "" {
			status = logFieldValue(fields, "status_code")
		}
		text += " -> " + status
		if ms := logFieldValue(fields, "duration_ms"); ms != "" {
			text += " in " + ms + "ms"
		}
		if errText := logFieldValue(fields, "error"); errText != "" {
			text += ": " + errText
		}
	}
	return text
}

func formatMirrorRequestLog(fields []logField) string {
	method := logFieldValue(fields, "method")
	if method == "" {
		method = "REQUEST"
	}
	target := logFieldValue(fields, "hostname") + logFieldValue(fields, "path")
	if target == "" {
		target = "/"
	}
	text := method + " " + target + " -> " + logFieldValue(fields, "status_code")
	if ms := logFieldValue(fields, "duration_ms"); ms != "" {
		text += " in " + ms + "ms"
	}
	if errText := logFieldValue(fields, "error"); errText != "" {
		text += ": " + errText
	}
	return text
}

var quietInfoLogFields = map[string]bool{
	"ip": true, "user_agent": true, "pid": true, "cache_key": true,
	"browser_path": true, "slot": true, "context_id": true, "stage": true,
	"log_level": true, "restore_cache": true, "ip_checked": true, "ttl": true,
	"wait_ms": true, "attempt": true, "max_attempts": true, "retry_delay_ms": true,
	"poisoned": true, "duration_ms": true, "response_bytes": true, "request_bytes": true,
	"bypass_cache": true, "cache_enabled": true, "relayed": true, "relay_addr": true,
	"bytes": true, "all_cookies_count": true,
}

func formatGenericLog(level slog.Level, msg string, fields []logField) string {
	var parts []string
	for _, f := range fields {
		if f.key == "trace_id" || f.key == "msg" {
			continue
		}
		if level >= slog.LevelInfo && quietInfoLogFields[f.key] {
			continue
		}
		value := f.value
		if value == "" || strings.ContainsAny(value, " \t\"") {
			value = strconv.Quote(value)
		}
		parts = append(parts, f.key+"="+value)
	}
	if len(parts) == 0 {
		return msg
	}
	return msg + ": " + strings.Join(parts, " ")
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
