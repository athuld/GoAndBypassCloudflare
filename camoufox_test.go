package goandbypasscloudflare

import (
	"context"
	"encoding/json"
	"errors"
	"log"
	"net"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

type camoCall struct {
	session string
	method  string
	params  json.RawMessage
}

type camoTestBackend struct {
	mu          sync.Mutex
	calls       []camoCall
	subscribers map[string]func(string, json.RawMessage)
	callFn      func(session, method string, params json.RawMessage) (json.RawMessage, error)
}

func (b *camoTestBackend) Call(session, method string, params json.RawMessage) (json.RawMessage, error) {
	b.mu.Lock()
	b.calls = append(b.calls, camoCall{session: session, method: method, params: append(json.RawMessage(nil), params...)})
	fn := b.callFn
	b.mu.Unlock()
	if fn != nil {
		return fn(session, method, params)
	}
	return json.RawMessage(`{"result":{"value":"ok"}}`), nil
}

func (b *camoTestBackend) Subscribe(method string, fn func(string, json.RawMessage)) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.subscribers == nil {
		b.subscribers = map[string]func(string, json.RawMessage){}
	}
	b.subscribers[method] = fn
}

func (b *camoTestBackend) Close() error { return nil }

func (b *camoTestBackend) recorded() []camoCall {
	b.mu.Lock()
	defer b.mu.Unlock()
	return append([]camoCall(nil), b.calls...)
}

func newCamoTestBridge(be *camoTestBackend) *camoufoxBridge {
	return &camoufoxBridge{
		backend:       be,
		contexts:      map[string]struct{}{},
		targetSession: map[string]string{"target-1": "sess-1"},
		mainFrames:    map[string]string{"sess-1": "frame-1"},
		execContexts:  map[string][]camoExecContext{"sess-1": {{id: "ctx-1", frameID: "frame-1"}}},
	}
}

func TestCamoufoxChunkingAndProxyHelpers(t *testing.T) {
	if got := chunkString("abc", 0); len(got) != 1 || got[0] != "abc" {
		t.Fatalf("chunkString size 0 = %v", got)
	}
	if got := chunkString("abc", 10); len(got) != 1 || got[0] != "abc" {
		t.Fatalf("chunkString small = %v", got)
	}
	if got := chunkString("abcdef", 2); strings.Join(got, "|") != "ab|cd|ef" {
		t.Fatalf("chunkString chunks = %v", got)
	}
	// Do not split a multi-byte UTF-8 sequence.
	utf8 := "aébc"
	parts := chunkString(utf8, 2)
	if strings.Join(parts, "") != utf8 {
		t.Fatalf("chunkString UTF-8 lost data: %v", parts)
	}
	for _, part := range parts {
		if !utf8Valid(part) {
			t.Fatalf("chunkString split UTF-8 rune: %q in %v", part, parts)
		}
	}
	if encodeParams(nil) != nil {
		t.Fatal("encodeParams(nil) should be nil")
	}
	if string(encodeParams(map[string]string{"a": "b"})) != `{"a":"b"}` {
		t.Fatalf("encodeParams = %s", encodeParams(map[string]string{"a": "b"}))
	}

	proxyCases := []struct {
		raw  string
		want map[string]any
	}{
		{"http://proxy.example", map[string]any{"type": "http", "host": "proxy.example", "port": 80}},
		{"https://proxy.example", map[string]any{"type": "https", "host": "proxy.example", "port": 443}},
		{"socks4://proxy.example:1081", map[string]any{"type": "socks4", "host": "proxy.example", "port": 1081}},
		{"socks5://user:pass@proxy.example", map[string]any{"type": "socks", "host": "proxy.example", "port": 1080, "username": "user", "password": "pass"}},
	}
	for _, tc := range proxyCases {
		got, err := proxyToJuggler(tc.raw)
		if err != nil {
			t.Fatalf("proxyToJuggler(%q): %v", tc.raw, err)
		}
		for k, want := range tc.want {
			if got[k] != want {
				t.Errorf("proxyToJuggler(%q)[%s] = %#v, want %#v", tc.raw, k, got[k], want)
			}
		}
		if got["bypass"] == nil {
			t.Errorf("proxyToJuggler(%q) missing bypass", tc.raw)
		}
	}
	for _, raw := range []string{"", "://bad", "ftp://host:21", "http://host:99999", "http://host:abc"} {
		if _, err := proxyToJuggler(raw); err == nil {
			t.Errorf("proxyToJuggler(%q) should fail", raw)
		}
	}
	// Invalid proxy errors redact credentials.
	if _, err := proxyToJuggler("ftp://user:secret@host:21"); err == nil || strings.Contains(err.Error(), "secret") {
		t.Fatalf("proxy error leaked credentials or succeeded: %v", err)
	}

	if port, err := freeTCPPort(); err != nil || port < 1 || port > 65535 {
		t.Fatalf("freeTCPPort = %d, %v", port, err)
	}
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := ln.Addr().String()
	if err := waitTCP(addr, 100*time.Millisecond); err != nil {
		t.Fatalf("waitTCP listener: %v", err)
	}
	_ = ln.Close()
	if err := waitTCP(addr, 25*time.Millisecond); err == nil {
		t.Fatal("waitTCP closed listener should time out")
	}
}

func utf8Valid(s string) bool {
	for i := 0; i < len(s); {
		r := rune(s[i])
		width := 1
		if s[i]&0xe0 == 0xc0 {
			width = 2
		} else if s[i]&0xf0 == 0xe0 {
			width = 3
		} else if s[i]&0xf8 == 0xf0 {
			width = 4
		}
		if i+width > len(s) {
			return false
		}
		_ = r
		i += width
	}
	return true
}

func TestCamoufoxCandidatesAndExecutables(t *testing.T) {
	dir := t.TempDir()
	for _, name := range []string{"camoufox-bin", "camoufox", "camoucat"} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte("x"), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Mkdir(filepath.Join(dir, "dir-entry"), 0o755); err != nil {
		t.Fatal(err)
	}
	found := camoufoxExecutablesIn(dir)
	if len(found) != 3 {
		t.Fatalf("camoufoxExecutablesIn = %v", found)
	}
	if got := camoufoxExecutablesIn(filepath.Join(dir, "missing")); len(got) != 0 {
		t.Fatalf("missing dir return = %v", got)
	}
	t.Setenv("CAMOUFOX_BINARY_PATH", filepath.Join(dir, "camoufox-bin"))
	t.Setenv("CAMOUFOX_EXECUTABLE", filepath.Join(dir, "camoufox"))
	t.Setenv("CAMOUCAT_BINARY_PATH", filepath.Join(dir, "camoucat"))
	t.Setenv("CAMOUFOX_INSTALL_DIR", dir)
	t.Setenv("CAMOUFOX_CACHE_DIR", dir)
	candidates := camoufoxCandidates()
	if len(candidates) < 6 {
		t.Fatalf("candidates too short: %v", candidates)
	}
	if got := findCamoufoxInCache(); got != filepath.Join(dir, "camoufox-bin") {
		t.Fatalf("findCamoufoxInCache = %q", got)
	}
	if !isCamoufoxKind(filepath.Join(dir, "camoufox-bin")) || !isCamoufoxKind(filepath.Join(dir, "camoucat")) || isCamoufoxKind(filepath.Join(dir, "chrome")) {
		t.Fatal("isCamoufoxKind mismatch")
	}
	// No matching files anywhere returns empty.
	empty := t.TempDir()
	t.Setenv("CAMOUFOX_BINARY_PATH", "")
	t.Setenv("CAMOUFOX_EXECUTABLE", "")
	t.Setenv("CAMOUCAT_BINARY_PATH", "")
	t.Setenv("CAMOUFOX_INSTALL_DIR", empty)
	t.Setenv("CAMOUFOX_CACHE_DIR", empty)
	if got := findCamoufoxInCache(); got != "" {
		t.Fatalf("findCamoufoxInCache empty = %q", got)
	}
}

func TestCamoufoxEventTrackingAndMainFrameContext(t *testing.T) {
	var nilBridge *camoufoxBridge
	if s, id := nilBridge.mainFrameContext("x"); s != "" || id != "" {
		t.Fatal("nil bridge context should be empty")
	}
	br := newCamoTestBridge(nil)
	if s, id := br.mainFrameContext(""); s != "" || id != "" {
		t.Fatal("empty target should have no context")
	}
	if s, id := br.mainFrameContext("target-1"); s != "sess-1" || id != "ctx-1" {
		t.Fatalf("mainFrameContext = %q %q", s, id)
	}
	// Falls back to any execution context when the main frame has none.
	br.execContexts["sess-1"] = []camoExecContext{{id: "ctx-2", frameID: "other"}}
	if s, id := br.mainFrameContext("target-1"); s != "sess-1" || id != "ctx-2" {
		t.Fatalf("fallback context = %q %q", s, id)
	}

	be := &camoTestBackend{}
	tracked := &camoufoxBridge{
		backend:       be,
		contexts:      map[string]struct{}{},
		targetSession: map[string]string{},
		mainFrames:    map[string]string{},
		execContexts:  map[string][]camoExecContext{},
	}
	tracked.installEventTracking(be)
	fire := func(method, session, payload string) {
		fn := be.subscribers[method]
		if fn == nil {
			t.Fatalf("no subscriber for %s", method)
		}
		fn(session, json.RawMessage(payload))
	}
	fire("Browser.attachedToTarget", "", `{"sessionId":"s1","targetInfo":{"targetId":"t1"}}`)
	fire("Browser.attachedToTarget", "", `{"sessionId":"s2"}`)
	fire("Browser.attachedToTarget", "", `not json`)
	fire("Page.frameAttached", "s1", `{"frameId":"f1","parentFrameId":""}`)
	fire("Page.frameAttached", "s1", `{"frameId":"f2","parentFrameId":"f1"}`)
	fire("Page.frameAttached", "s1", `not json`)
	fire("Runtime.executionContextCreated", "s1", `{"executionContextId":"c1","auxData":{"frameId":"f1"}}`)
	fire("Runtime.executionContextCreated", "s1", `{"executionContextId":"c2","auxData":{"frameId":"f2"}}`)
	fire("Runtime.executionContextCreated", "s1", `{"executionContextId":"c1","auxData":{"frameId":"f1b"}}`)
	fire("Runtime.executionContextCreated", "s1", `{"executionContextId":""}`)
	fire("Runtime.executionContextCreated", "s1", `not json`)
	br.mu.Lock()
	_ = br
	br.mu.Unlock()
	tracked.eventMu.Lock()
	if tracked.targetSession["t1"] != "s1" {
		t.Errorf("targetSession = %v", tracked.targetSession)
	}
	if tracked.mainFrames["s1"] != "f1" {
		t.Errorf("mainFrames = %v", tracked.mainFrames)
	}
	contexts := tracked.execContexts["s1"]
	if len(contexts) != 2 || contexts[0].id != "c1" || contexts[0].frameID != "f1b" || contexts[1].id != "c2" {
		t.Errorf("execContexts = %+v", contexts)
	}
	tracked.eventMu.Unlock()
	fire("Runtime.executionContextDestroyed", "s1", `{"executionContextId":"c1"}`)
	fire("Runtime.executionContextDestroyed", "s1", `not json`)
	fire("Runtime.executionContextsCleared", "s1", `{}`)
	tracked.eventMu.Lock()
	if len(tracked.execContexts["s1"]) != 0 {
		t.Errorf("cleared contexts remain: %+v", tracked.execContexts["s1"])
	}
	tracked.eventMu.Unlock()
}

func TestCamoufoxEvaluationMethodsAndErrors(t *testing.T) {
	ctx := context.Background()

	t.Run("evalIsolated success and edge cases", func(t *testing.T) {
		be := &camoTestBackend{callFn: func(session, method string, params json.RawMessage) (json.RawMessage, error) {
			if method != "Runtime.evaluate" {
				return nil, errors.New("unexpected method")
			}
			var p map[string]any
			_ = json.Unmarshal(params, &p)
			if p["executionContextId"] != "ctx-1" {
				return nil, errors.New("missing execution context")
			}
			return json.RawMessage(`{"result":{"value":123}}`), nil
		}}
		br := newCamoTestBridge(be)
		got, err := br.evalIsolated(ctx, "target-1", "1+2")
		if err != nil || string(got) != "123" {
			t.Fatalf("evalIsolated = %s, %v", got, err)
		}
		// Empty value maps to null.
		be.callFn = func(string, string, json.RawMessage) (json.RawMessage, error) {
			return json.RawMessage(`{"result":{}}`), nil
		}
		if got, err := br.evalIsolated(ctx, "target-1", "undefined"); err != nil || string(got) != "null" {
			t.Fatalf("evalIsolated empty = %s, %v", got, err)
		}
		// Exception details surface as JS exceptions.
		be.callFn = func(string, string, json.RawMessage) (json.RawMessage, error) {
			return json.RawMessage(`{"result":{},"exceptionDetails":{"text":"boom"}}`), nil
		}
		if _, err := br.evalIsolated(ctx, "target-1", "throw"); err == nil || !strings.Contains(err.Error(), "JS exception: boom") {
			t.Fatalf("evalIsolated exception = %v", err)
		}
		// Backend errors and malformed JSON propagate.
		be.callFn = func(string, string, json.RawMessage) (json.RawMessage, error) { return nil, errors.New("backend down") }
		if _, err := br.evalIsolated(ctx, "target-1", "1"); err == nil || !strings.Contains(err.Error(), "backend down") {
			t.Fatalf("evalIsolated backend error = %v", err)
		}
		be.callFn = func(string, string, json.RawMessage) (json.RawMessage, error) { return json.RawMessage(`{bad`), nil }
		if _, err := br.evalIsolated(ctx, "target-1", "1"); err == nil {
			t.Fatal("evalIsolated malformed JSON should fail")
		}
		if _, err := br.evalIsolated(ctx, "", "1"); err == nil {
			t.Fatal("evalIsolated empty target should fail")
		}
		if _, err := br.evalIsolated(ctx, "unknown-target", "1"); err == nil {
			t.Fatal("evalIsolated unknown target should fail")
		}
		canceled, cancel := context.WithCancel(ctx)
		cancel()
		if _, err := br.evalIsolated(canceled, "target-1", "1"); !errors.Is(err, context.Canceled) {
			t.Fatalf("evalIsolated canceled = %v", err)
		}
	})

	t.Run("evalMainWorld and callMainWorld errors", func(t *testing.T) {
		var nilBridge *camoufoxBridge
		if _, err := nilBridge.evalMainWorld(ctx, "t", "1"); err == nil {
			t.Fatal("nil bridge evalMainWorld should fail")
		}
		be := &camoTestBackend{callFn: func(string, string, json.RawMessage) (json.RawMessage, error) {
			return json.RawMessage(`{"result":{"value":"main"}}`), nil
		}}
		br := newCamoTestBridge(be)
		if _, err := br.evalMainWorld(ctx, "", "1"); err == nil {
			t.Fatal("empty target should fail")
		}
		if got, err := br.evalMainWorld(ctx, "target-1", "window.x"); err != nil || string(got) != `"main"` {
			t.Fatalf("evalMainWorld = %s, %v", got, err)
		}
		be.callFn = func(string, string, json.RawMessage) (json.RawMessage, error) {
			return json.RawMessage(`{"result":{},"exceptionDetails":{"text":"mw boom"}}`), nil
		}
		if _, err := br.evalMainWorld(ctx, "target-1", "throw"); err == nil || !strings.Contains(err.Error(), "main world JS exception: mw boom") {
			t.Fatalf("callMainWorld exception = %v", err)
		}
		be.callFn = func(string, string, json.RawMessage) (json.RawMessage, error) {
			return json.RawMessage(`{}`), nil
		}
		if got, err := br.evalMainWorld(ctx, "target-1", "undefined"); err != nil || string(got) != "null" {
			t.Fatalf("callMainWorld fallback = %s, %v", got, err)
		}
		be.callFn = func(string, string, json.RawMessage) (json.RawMessage, error) { return nil, errors.New("mw fail") }
		if _, err := br.evalMainWorld(ctx, "target-1", "1"); err == nil || !strings.Contains(err.Error(), "mw fail") {
			t.Fatal("evalMainWorld backend error not propagated")
		}
		if _, err := br.evalMainWorld(ctx, "unknown", "1"); err == nil {
			t.Fatal("evalMainWorld unknown target should fail")
		}
		canceled, cancel := context.WithCancel(ctx)
		cancel()
		if _, err := br.evalMainWorld(canceled, "target-1", "1"); !errors.Is(err, context.Canceled) {
			t.Fatalf("evalMainWorld canceled = %v", err)
		}
	})

	t.Run("clickTurnstile variants", func(t *testing.T) {
		var nilBridge *camoufoxBridge
		if nilBridge.clickTurnstile(ctx, "t") {
			t.Fatal("nil bridge click should fail")
		}
		be := &camoTestBackend{}
		br := newCamoTestBridge(be)
		if br.clickTurnstile(ctx, "") {
			t.Fatal("empty target click should fail")
		}
		canceled, cancel := context.WithCancel(ctx)
		cancel()
		if br.clickTurnstile(canceled, "target-1") {
			t.Fatal("canceled click should fail")
		}
		if (&camoufoxBridge{}).clickTurnstile(ctx, "target-1") {
			t.Fatal("missing context click should fail")
		}
		// done -> true with only evaluate call
		be.callFn = func(_ string, method string, params json.RawMessage) (json.RawMessage, error) {
			return json.RawMessage(`{"result":{"value":"{\"status\":\"done\",\"x\":1,\"y\":2}"}}`), nil
		}
		if !br.clickTurnstile(ctx, "target-1") {
			t.Fatal("done checkbox should return true")
		}
		// clicked -> evaluate + 3 dispatchMouseEvent calls
		be2 := &camoTestBackend{callFn: func(_ string, method string, params json.RawMessage) (json.RawMessage, error) {
			if method == "Runtime.evaluate" {
				return json.RawMessage(`{"result":{"value":"{\"status\":\"clicked\",\"x\":12,\"y\":34}"}}`), nil
			}
			return json.RawMessage(`{}`), nil
		}}
		br2 := newCamoTestBridge(be2)
		if !br2.clickTurnstile(ctx, "target-1") {
			t.Fatal("clicked checkbox should return true")
		}
		calls := be2.recorded()
		if len(calls) != 4 || calls[1].method != "Page.dispatchMouseEvent" || calls[2].method != "Page.dispatchMouseEvent" || calls[3].method != "Page.dispatchMouseEvent" {
			t.Fatalf("click call sequence = %+v", calls)
		}
		var lastParams map[string]any
		_ = json.Unmarshal(calls[3].params, &lastParams)
		if lastParams["type"] != "mouseup" || lastParams["x"] != float64(12) || lastParams["y"] != float64(34) {
			t.Fatalf("last mouse params = %v", lastParams)
		}
		// Dispatch failure stops and returns false.
		be3 := &camoTestBackend{callFn: func(_ string, method string, params json.RawMessage) (json.RawMessage, error) {
			if method == "Runtime.evaluate" {
				return json.RawMessage(`{"result":{"value":"{\"status\":\"clicked\",\"x\":1,\"y\":2}"}}`), nil
			}
			return nil, errors.New("dispatch failed")
		}}
		if newCamoTestBridge(be3).clickTurnstile(ctx, "target-1") {
			t.Fatal("dispatch failure should return false")
		}
		// Invalid status, backend error, invalid JSON.
		for _, resp := range []string{`{"result":{"value":"{\"status\":\"none\"}"}}`, `{"result":{"value":"not json"}}`, `{"result":{}}`} {
			be.callFn = func(string, string, json.RawMessage) (json.RawMessage, error) { return json.RawMessage(resp), nil }
			if br.clickTurnstile(ctx, "target-1") {
				t.Fatalf("unexpected click success for %s", resp)
			}
		}
		be.callFn = func(string, string, json.RawMessage) (json.RawMessage, error) { return nil, errors.New("eval failed") }
		if br.clickTurnstile(ctx, "target-1") {
			t.Fatal("evaluation error should return false")
		}
	})

	t.Run("setContextProxy", func(t *testing.T) {
		be := &camoTestBackend{callFn: func(session, method string, params json.RawMessage) (json.RawMessage, error) {
			return json.RawMessage(`{}`), nil
		}}
		br := newCamoTestBridge(be)
		if err := br.setContextProxy("ctx-1", "socks5://u:p@proxy:1080"); err != nil {
			t.Fatal(err)
		}
		calls := be.recorded()
		if len(calls) != 1 || calls[0].method != "Browser.setContextProxy" {
			t.Fatalf("setContextProxy calls = %+v", calls)
		}
		var params map[string]any
		_ = json.Unmarshal(calls[0].params, &params)
		if params["browserContextId"] != "ctx-1" || params["host"] != "proxy" || params["type"] != "socks" {
			t.Fatalf("setContextProxy params = %v", params)
		}
		if err := br.setContextProxy("ctx-1", "ftp://bad"); err == nil {
			t.Fatal("invalid proxy should fail")
		}
		be.callFn = func(string, string, json.RawMessage) (json.RawMessage, error) { return nil, errors.New("proxy error") }
		if err := br.setContextProxy("ctx-1", "http://proxy:80"); err == nil || !strings.Contains(err.Error(), "proxy error") {
			t.Fatalf("backend error = %v", err)
		}
	})
}

func TestCamoufoxBridgeLifecycleAndLogFilter(t *testing.T) {
	var nilBridge *camoufoxBridge
	nilBridge.Stop()
	if nilBridge.PID() != 0 || nilBridge.Alive() {
		t.Fatal("nil bridge state should be zero")
	}
	empty := &camoufoxBridge{}
	empty.Stop()
	empty.Stop()
	if empty.PID() != 0 || empty.Alive() {
		t.Fatal("bridge without process should not be alive")
	}

	var passed strings.Builder
	filter := &foxbridgeLogFilter{prev: &passed}
	for _, filtered := range []string{"[event] noisy", "[target] info", "failed to parse xyz", "events: []"} {
		if n, err := filter.Write([]byte(filtered)); err != nil || n != len(filtered) {
			t.Fatalf("filter dropped write incorrectly: n=%d err=%v", n, err)
		}
	}
	if passed.Len() != 0 {
		t.Fatalf("filtered logs leaked: %q", passed.String())
	}
	if _, err := filter.Write([]byte("important log\n")); err != nil {
		t.Fatal(err)
	}
	if passed.String() != "important log\n" {
		t.Fatalf("passthrough log = %q", passed.String())
	}
	// silenceFoxbridgeLogs redirects the std logger once without panicking.
	original := log.Writer()
	defer log.SetOutput(original)
	silenceFoxbridgeLogs()
}

type camoContextBackend struct {
	*camoTestBackend
	used        bool
	method      string
	hasDeadline bool
}

func (b *camoContextBackend) CallWithContext(ctx context.Context, sessionID, method string, params json.RawMessage) (json.RawMessage, error) {
	b.used = true
	b.method = method
	_, b.hasDeadline = ctx.Deadline()
	return json.RawMessage(`{"enabled":true}`), nil
}

func TestCallCamoufoxEnableContextAndFallback(t *testing.T) {
	be := &camoTestBackend{}
	if _, err := callCamoufoxEnable(context.Background(), be, time.Second, json.RawMessage(`{"x":1}`)); err != nil {
		t.Fatal(err)
	}
	calls := be.recorded()
	if len(calls) != 1 || calls[0].method != "Browser.enable" {
		t.Fatalf("fallback enable calls = %+v", calls)
	}
	ctxBe := &camoContextBackend{camoTestBackend: &camoTestBackend{}}
	raw, err := callCamoufoxEnable(context.Background(), ctxBe, time.Second, json.RawMessage(`{}`))
	if err != nil || string(raw) != `{"enabled":true}` || !ctxBe.used || !ctxBe.hasDeadline || ctxBe.method != "Browser.enable" {
		t.Fatalf("CallWithContext backend = %s err=%v used=%v deadline=%v method=%q", raw, err, ctxBe.used, ctxBe.hasDeadline, ctxBe.method)
	}
}

func TestCamoufoxTimeoutContextsPreserved(t *testing.T) {
	// Verify context errors are returned before any backend call.
	be := &camoTestBackend{}
	br := newCamoTestBridge(be)
	ctx, cancel := context.WithTimeout(context.Background(), time.Nanosecond)
	defer cancel()
	time.Sleep(time.Millisecond)
	if _, err := br.evalIsolated(ctx, "target-1", "1"); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("expected deadline exceeded, got %v", err)
	}
	if len(be.recorded()) != 0 {
		t.Fatal("canceled evaluation should not call backend")
	}
}
