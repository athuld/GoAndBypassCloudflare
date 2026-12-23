package goandbypasscloudflare

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"strings"
	"testing"
	"time"
)

func TestTraceIDsAndLevelParsing(t *testing.T) {
	if TraceIDFromContext(nil) != "" || TraceIDFromContext(context.Background()) != "" {
		t.Fatal("empty context should have no trace id")
	}
	base := context.Background()
	if got := WithTraceID(nil, "  abc-123  "); TraceIDFromContext(got) != "abc-123" {
		t.Fatalf("WithTraceID nil context = %q", TraceIDFromContext(got))
	}
	if got := WithTraceID(base, ""); got != base {
		t.Fatal("empty trace id should leave context unchanged")
	}
	if got := WithTraceID(base, strings.Repeat("a", 129)); TraceIDFromContext(got) != "" {
		t.Fatal("oversized trace id should be ignored")
	}
	for _, valid := range []string{"abc_123", "a.b:c", "AZ09"} {
		if got := WithTraceID(base, valid); TraceIDFromContext(got) != valid {
			t.Errorf("valid trace id %q rejected", valid)
		}
	}
	for _, invalid := range []string{"bad id", "bad/id", "bad@id", "a\nb"} {
		if got := WithTraceID(base, invalid); got != base {
			t.Errorf("invalid trace id %q accepted", invalid)
		}
	}
	if id := newTraceID(); len(id) != 32 || strings.ContainsAny(id, " \n") {
		t.Fatalf("newTraceID = %q", id)
	}
	for raw, want := range map[string]slog.Level{
		"debug": slog.LevelDebug, "DEBUG": slog.LevelDebug, " warn ": slog.LevelWarn,
		"warning": slog.LevelWarn, "error": slog.LevelError, "info": slog.LevelInfo, "": slog.LevelInfo, "other": slog.LevelInfo,
	} {
		if got := parseLogLevel(raw); got != want {
			t.Errorf("parseLogLevel(%q) = %v, want %v", raw, got, want)
		}
	}
}

func TestLogEnvironmentSwitches(t *testing.T) {
	t.Setenv("NO_COLOR", "")
	for raw, want := range map[string]bool{"": true, "false": false, "0": false, "no": false, "off": false, "true": true, "1": true, "yes": true} {
		t.Setenv("CF_LOG_COLOR", raw)
		if got := logColorEnabled(); got != want {
			t.Errorf("logColorEnabled(CF_LOG_COLOR=%q) = %v, want %v", raw, got, want)
		}
	}
	t.Setenv("CF_LOG_COLOR", "")
	t.Setenv("NO_COLOR", "1")
	if logColorEnabled() {
		t.Fatal("NO_COLOR should disable colors")
	}
	t.Setenv("NO_COLOR", "   ")
	if !logColorEnabled() {
		t.Fatal("blank NO_COLOR should not disable colors")
	}
	for raw, want := range map[string]bool{"": false, "1": true, "true": true, "yes": true, "on": true, "0": false, "false": false} {
		t.Setenv("CF_LOG_TRACE_ID", raw)
		if got := logTraceIDEnabled(); got != want {
			t.Errorf("logTraceIDEnabled(%q) = %v, want %v", raw, got, want)
		}
	}
}

func TestFormatLogValueAndCollectAttrs(t *testing.T) {
	now := time.Date(2026, 12, 22, 10, 11, 12, 0, time.UTC)
	cases := []struct {
		value slog.Value
		want  string
	}{
		{slog.StringValue("s"), "s"},
		{slog.BoolValue(true), "true"},
		{slog.Int64Value(-12), "-12"},
		{slog.Uint64Value(7), "7"},
		{slog.Float64Value(1.5), "1.5"},
		{slog.DurationValue(time.Second), "1s"},
		{slog.TimeValue(now), "2026-12-22T10:11:12Z"},
		{slog.AnyValue([]int{1, 2}), "[1 2]"},
	}
	for _, tc := range cases {
		if got := formatLogValue(tc.value); got != tc.want {
			t.Errorf("formatLogValue(%v) = %q, want %q", tc.value, got, tc.want)
		}
	}
	fields := appendOrReplaceField([]logField{{key: "a", value: "1"}}, logField{key: "a", value: "2"})
	if len(fields) != 1 || fields[0].value != "2" {
		t.Fatalf("appendOrReplaceField = %+v", fields)
	}
	h := &humanLogHandler{groups: []string{"outer"}}
	var collected []logField
	collected = h.collectAttrs(h.groups, []slog.Attr{
		slog.String("a", "1"),
		slog.Group("inner", slog.String("b", "2"), slog.Group("", slog.String("c", "3"))),
		slog.String("trace_id", "hidden"),
		slog.String("", "ignored"),
	})
	joined := []string{}
	for _, f := range collected {
		joined = append(joined, f.key+"="+f.value)
	}
	if strings.Join(joined, ",") != "outer.a=1,outer.inner.b=2,outer.inner.c=3" {
		t.Fatalf("collectAttrs = %v", joined)
	}
	withTrace := &humanLogHandler{traceIDs: true}
	collected = withTrace.collectAttrs(nil, []slog.Attr{slog.String("trace_id", "shown")})
	if len(collected) != 1 || collected[0].value != "shown" {
		t.Fatalf("trace_id opt-in = %v", collected)
	}
	if got := logFieldValue([]logField{{key: "x", value: "y"}}, "x"); got != "y" {
		t.Fatalf("logFieldValue = %q", got)
	}
	if logFieldValue(nil, "x") != "" {
		t.Fatal("missing log field should be empty")
	}
	if singleLineLogText("a\r\nb\nc\rd") != "a b c d" {
		t.Fatal("singleLineLogText mismatch")
	}
	if truncateLogValue("abcdef", 3) != "abc..." || truncateLogValue("abc", 0) != "abc" || truncateLogValue("abc", 10) != "abc" {
		t.Fatal("truncateLogValue mismatch")
	}
}

func TestLoggerGroupsAndAllHumanFormats(t *testing.T) {
	t.Setenv("CF_LOG_COLOR", "false")
	t.Setenv("CF_LOG_TRACE_ID", "")
	var buf bytes.Buffer
	logger := NewLogger(&buf, slog.LevelDebug)
	grouped := logger.With("base", "1").WithGroup("grp").With("inner", "value with space")
	grouped.Info("generic message", "count", 2, "quoted", "a b", "empty", "")
	logger.Debug("debug generic", "ip", "visible-at-debug")
	logger.Info("generic message", "count", 2, "quoted", "a b", "empty", "", "ip", "hidden-at-info")
	logger.Info("cookies served from cache after wait", "url", "https://example.com", "cookies_count", 2)
	logger.Info("response served from cache", "mode", "html", "url", "https://example.com", "bytes", 12)
	logger.Info("flare request served from cache", "url", "https://example.com/a", "final_url", "https://example.com/b", "cookies_count", 2, "bytes", 3, "duration_ms", 4)
	logger.Info("starting GoAndBypassCloudflare")
	logger.Info("starting GoAndBypassCloudflare", "addr", "127.0.0.1:1")
	logger.Info("starting GoAndBypassCloudflare", "browsers", 2)
	logger.Info("browser pool started", "browsers", 2, "browser_kind", "camoufox")
	logger.Info("browser pool started", "browsers", 2)
	logger.Info("http server listening", "addr", "127.0.0.1:8191")
	logger.Info("http server shutting down")
	logger.Info("mirror request completed", "method", "POST", "hostname", "example.com", "path", "/p", "status_code", 201, "duration_ms", 5)
	logger.Info("mirror request completed")
	logger.Info("request started")
	logger.Info("request completed", "status_code", 204, "error", "oops", "target_host", "example.com", "cmd", "request.get", "url", "https://example.com")
	logger.Warn("warning generic", "k", "v")
	logger.Error("error generic", "k", "v")
	out := buf.String()
	for _, want := range []string{
		`generic message: base=1 grp.inner="value with space" grp.count=2 grp.quoted="a b" grp.empty=""`,
		"debug generic: ip=visible-at-debug",
		`generic message: count=2 quoted="a b" empty=""`,
		"cookies served from cache after wait: https://example.com (2 cookies)",
		"response served from cache (html): https://example.com (12 bytes)",
		"flare request served from cache: https://example.com/a -> https://example.com/b (2 cookies, 3 bytes, 4ms)",
		"starting GoAndBypassCloudflare",
		"starting GoAndBypassCloudflare on 127.0.0.1:1",
		"starting GoAndBypassCloudflare (2 browsers)",
		"browser pool started (2 camoufox)",
		"browser pool started (2 browsers)",
		"http server listening on 127.0.0.1:8191",
		"http server shutting down",
		"POST example.com/p -> 201 in 5ms",
		"REQUEST / -> ",
		"REQUEST / (example.com) (cmd=request.get, url=https://example.com) -> 204: oops",
		"warning generic",
		"error generic",
	} {
		found := false
		for _, line := range strings.Split(out, "\n") {
			if strings.Contains(line, want) {
				found = true
				break
			}
		}
		if !found {
			t.Errorf("log output missing %q:\n%s", want, out)
		}
	}
	if !strings.Contains(out, "[WARN]") || !strings.Contains(out, "[ERROR]") || !strings.Contains(out, "[DEBUG]") {
		t.Fatalf("missing expected tags:\n%s", out)
	}
	if strings.Contains(out, "hidden-at-info") {
		t.Fatal("quiet info field ip leaked at info level")
	}
	if !strings.Contains(out, "generic message") || !strings.Contains(out, "[INFO]") {
		t.Fatal("missing info generic log")
	}

	// Handler level filtering and group edge cases.
	var small bytes.Buffer
	handlerLogger := NewLogger(&small, slog.LevelError)
	handlerLogger.Info("ignored")
	handlerLogger.Error("kept")
	if strings.Contains(small.String(), "ignored") || !strings.Contains(small.String(), "kept") {
		t.Fatalf("level filtering mismatch: %q", small.String())
	}
	if NewLogger(nil, slog.LevelInfo) == nil {
		t.Fatal("NewLogger(nil) returned nil")
	}
	h := &humanLogHandler{}
	if h.WithGroup("") != h {
		t.Fatal("empty WithGroup should return same handler")
	}
}

func TestLoggingSanitizersAndResolvers(t *testing.T) {
	if sensitiveQueryKey("token") != true || sensitiveQueryKey("api_key") != true || sensitiveQueryKey("keep") != false {
		t.Fatal("sensitiveQueryKey mismatch")
	}
	if got := sanitizeQuery(""); got != "" {
		t.Fatalf("sanitizeQuery empty = %q", got)
	}
	if got := sanitizeQuery("a=1&flag&token=secret&password=pw&proxy=http://u:p@h:1"); strings.Contains(got, "secret") || strings.Contains(got, "pw") || strings.Contains(got, "p@h") || !strings.Contains(got, "flag") || !strings.Contains(got, "a=1") {
		t.Fatalf("sanitizeQuery = %q", got)
	}
	// Invalid percent escapes are preserved rather than crashing.
	if got := sanitizeQuery("%zz=1&keep"); got == "" {
		t.Fatal("invalid query encoding lost content")
	}
	long := sanitizeQuery("a=" + strings.Repeat("x", 2500))
	if len(long) > 2051 || !strings.HasSuffix(long, "...") {
		t.Fatalf("long query not truncated: len=%d", len(long))
	}
	if safeErrorForLog(nil) != "" {
		t.Fatal("nil error should be empty")
	}
	if got := safeErrorForLog(errors.New("http://user:pass@host/x")); strings.Contains(got, "pass") || !strings.Contains(got, "user:***@") {
		t.Fatalf("safeErrorForLog = %q", got)
	}
	if got := safeErrorForLog(errors.New("plain error")); got != "plain error" {
		t.Fatalf("plain error changed: %q", got)
	}
	if sanitizeURLForLog("") != "" {
		t.Fatal("empty URL should stay empty")
	}
	if got := sanitizeURLForLog("https://user:pass@example.com/p?token=abc&keep=1#frag"); strings.Contains(got, "pass") || strings.Contains(got, "abc") || strings.Contains(got, "frag") || !strings.Contains(got, "example.com/p") {
		t.Fatalf("sanitizeURLForLog = %q", got)
	}
	if got := sanitizeURLForLog("http://%zz"); got != "http://%zz" {
		t.Fatalf("invalid URL should truncate original: %q", got)
	}
	if got := safeProxyForLog("http://u:p@h:1"); strings.Contains(got, "p@") || !strings.Contains(got, "***") {
		t.Fatalf("safeProxyForLog = %q", got)
	}
	if safeProxyForLog("") != "" {
		t.Fatal("empty proxy should stay empty")
	}
	custom := slog.New(slog.NewTextHandler(&bytes.Buffer{}, nil))
	cfg := Config{Logger: custom}
	if resolveLogger(cfg) != custom {
		t.Fatal("custom logger not returned")
	}
	t.Setenv("CF_LOG_LEVEL", "error")
	if resolveLogger(Config{}).Enabled(context.Background(), slog.LevelInfo) {
		t.Fatal("CF_LOG_LEVEL error did not raise logger level")
	}
	if !resolveLogger(Config{LogLevel: "debug"}).Enabled(context.Background(), slog.LevelDebug) {
		t.Fatal("explicit debug log level not applied")
	}
	if traced(nil, context.Background()) == nil {
		t.Fatal("traced(nil) returned nil")
	}
}
