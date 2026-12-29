package goandbypasscloudflare

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/gofiber/fiber/v2"
)

func mcpPost(t *testing.T, app *fiber.App, payload any, headers map[string]string) (int, map[string]any) {
	t.Helper()
	var body []byte
	switch v := payload.(type) {
	case string:
		body = []byte(v)
	case []byte:
		body = v
	default:
		var err error
		body, err = json.Marshal(payload)
		if err != nil {
			t.Fatal(err)
		}
	}
	if headers == nil {
		headers = map[string]string{}
	}
	if headers["Content-Type"] == "" {
		headers["Content-Type"] = "application/json"
	}
	resp := doReq(app, http.MethodPost, "/mcp", body, headers)
	defer resp.Body.Close()
	data, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatal(err)
	}
	if len(strings.TrimSpace(string(data))) == 0 {
		return resp.StatusCode, nil
	}
	var out map[string]any
	if err := json.Unmarshal(data, &out); err != nil {
		t.Fatalf("invalid MCP JSON %q: %v", data, err)
	}
	return resp.StatusCode, out
}

func mcpToolCallPayload(id int, name string, args any) map[string]any {
	return map[string]any{
		"jsonrpc": "2.0",
		"id":      id,
		"method":  "tools/call",
		"params":  map[string]any{"name": name, "arguments": args},
	}
}

func mcpToolResultText(t *testing.T, body map[string]any) (string, bool) {
	t.Helper()
	result, ok := body["result"].(map[string]any)
	if !ok {
		t.Fatalf("missing result: %v", body)
	}
	isError, _ := result["isError"].(bool)
	content, _ := result["content"].([]any)
	if len(content) == 0 {
		t.Fatalf("missing content: %v", result)
	}
	text, _ := content[0].(map[string]any)["text"].(string)
	return text, isError
}

func TestMCPInitializeListAndPing(t *testing.T) {
	app := NewServer(DefaultConfig(), &fakeBypass{}, &fakeMirror{}).Handler()

	status, body := mcpPost(t, app, map[string]any{
		"jsonrpc": "2.0", "id": 1, "method": "initialize",
		"params": map[string]any{"protocolVersion": "2024-11-05", "capabilities": map[string]any{}, "clientInfo": map[string]any{"name": "test", "version": "1"}},
	}, nil)
	if status != 200 || body["jsonrpc"] != "2.0" || body["id"].(float64) != 1 {
		t.Fatalf("initialize response = %d %v", status, body)
	}
	result := body["result"].(map[string]any)
	if result["protocolVersion"] != "2024-11-05" || result["instructions"] == "" {
		t.Fatalf("unexpected initialize result: %v", result)
	}
	info := result["serverInfo"].(map[string]any)
	if info["name"] != "goandbypasscloudflare" || info["version"] != Version {
		t.Fatalf("unexpected serverInfo: %v", info)
	}
	if result["capabilities"].(map[string]any)["tools"] == nil {
		t.Fatalf("missing tools capability: %v", result)
	}

	// Default protocol version when the client does not send one.
	_, body = mcpPost(t, app, map[string]any{"jsonrpc": "2.0", "id": "init", "method": "initialize"}, nil)
	if body["result"].(map[string]any)["protocolVersion"] != mcpProtocolVersion {
		t.Fatalf("default protocol version = %v", body)
	}

	status, body = mcpPost(t, app, map[string]any{"jsonrpc": "2.0", "id": 2, "method": "tools/list"}, nil)
	if status != 200 {
		t.Fatalf("tools/list status = %d", status)
	}
	tools := body["result"].(map[string]any)["tools"].([]any)
	if len(tools) != len(mcpTools()) {
		t.Fatalf("tools/list returned %d tools", len(tools))
	}
	names := map[string]bool{}
	for _, raw := range tools {
		tool := raw.(map[string]any)
		names[tool["name"].(string)] = true
		if tool["description"] == "" || tool["inputSchema"] == nil {
			t.Fatalf("incomplete tool: %v", tool)
		}
	}
	for _, want := range []string{"health", "get_cookies", "get_html", "fetch", "solve_turnstile", "mirror_request", "flare_request", "cache_stats", "cache_clear", "browsers"} {
		if !names[want] {
			t.Errorf("tools/list missing %s", want)
		}
	}

	_, body = mcpPost(t, app, map[string]any{"jsonrpc": "2.0", "id": 3, "method": "ping"}, nil)
	if len(body["result"].(map[string]any)) != 0 {
		t.Fatalf("ping result = %v", body)
	}

	// Notifications return 202 with no body.
	status, body = mcpPost(t, app, map[string]any{"jsonrpc": "2.0", "method": "notifications/initialized"}, nil)
	if status != 202 || body != nil {
		t.Fatalf("notification = %d %v", status, body)
	}
	status, body = mcpPost(t, app, map[string]any{"jsonrpc": "2.0", "method": "notifications/cancelled", "params": map[string]any{"requestId": 1}}, nil)
	if status != 202 || body != nil {
		t.Fatalf("cancelled notification = %d %v", status, body)
	}

	// JSON-RPC batches skip notifications and return only responses.
	resp := doReq(app, http.MethodPost, "/mcp", []byte(`[{"jsonrpc":"2.0","id":4,"method":"ping"},{"jsonrpc":"2.0","method":"notifications/initialized"}]`), map[string]string{"Content-Type": "application/json"})
	data, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	var batch []map[string]any
	if resp.StatusCode != 200 || json.Unmarshal(data, &batch) != nil || len(batch) != 1 || batch[0]["id"].(float64) != 4 {
		t.Fatalf("batch = %d %q", resp.StatusCode, data)
	}
}

func TestMCPBatchAndErrors(t *testing.T) {
	app := NewServer(DefaultConfig(), &fakeBypass{}, &fakeMirror{}).Handler()

	resp := doReq(app, http.MethodPost, "/mcp", []byte(`[{"jsonrpc":"2.0","id":1,"method":"ping"},{"jsonrpc":"2.0","method":"notifications/initialized"}]`), map[string]string{"Content-Type": "application/json"})
	data, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	var batch []map[string]any
	if err := json.Unmarshal(data, &batch); err != nil || len(batch) != 1 || batch[0]["id"].(float64) != 1 {
		t.Fatalf("batch = %q err=%v", data, err)
	}
	resp = doReq(app, http.MethodPost, "/mcp", []byte(`[{"jsonrpc":"2.0","method":"notifications/initialized"}]`), map[string]string{"Content-Type": "application/json"})
	resp.Body.Close()
	if resp.StatusCode != 202 {
		t.Fatalf("notification-only batch status = %d", resp.StatusCode)
	}

	cases := []struct {
		name   string
		body   any
		status int
		code   float64
	}{
		{"empty", "", 400, -32700},
		{"malformed", "{", 400, -32700},
		{"malformed batch", "[", 400, -32700},
		{"bad version", map[string]any{"jsonrpc": "1.0", "id": 1, "method": "ping"}, 200, -32600},
		{"missing method", map[string]any{"jsonrpc": "2.0", "id": 1}, 200, -32600},
		{"unknown method", map[string]any{"jsonrpc": "2.0", "id": 1, "method": "resources/list"}, 200, -32601},
		{"unknown tool", mcpToolCallPayload(1, "nope", map[string]any{}), 200, -32602},
		{"missing tool name", map[string]any{"jsonrpc": "2.0", "id": 1, "method": "tools/call", "params": map[string]any{}}, 200, -32602},
		{"bad params", map[string]any{"jsonrpc": "2.0", "id": 1, "method": "tools/call", "params": "bad"}, 200, -32602},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			status, body := mcpPost(t, app, tc.body, nil)
			if status != tc.status {
				t.Fatalf("status = %d, want %d (%v)", status, tc.status, body)
			}
			if body["error"] == nil || body["error"].(map[string]any)["code"].(float64) != tc.code {
				t.Fatalf("error = %v, want code %v", body["error"], tc.code)
			}
		})
	}

	// GET /mcp is a stateless server that only accepts POST.
	resp = doReq(app, http.MethodGet, "/mcp", nil, nil)
	body := jsonBody(t, resp)
	if resp.StatusCode != http.StatusMethodNotAllowed || resp.Header.Get("Allow") != http.MethodPost || body["error"] == nil {
		t.Fatalf("GET /mcp = %d %v", resp.StatusCode, body)
	}

	// x-hostname keeps the mirroring behavior on /mcp.
	fm := &fakeMirror{resp: &MirrorResponse{StatusCode: 200, Headers: http.Header{}, Body: MirrorBody("mirrored")}}
	app = NewServer(DefaultConfig(), &fakeBypass{}, fm).Handler()
	resp = doReq(app, http.MethodPost, "/mcp", []byte(`{}`), map[string]string{"x-hostname": "example.com"})
	data, _ = io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != 200 || string(data) != "mirrored" || len(fm.inputs) != 1 || fm.inputs[0].Hostname != "example.com" {
		t.Fatalf("MCP mirror = %d %q %+v", resp.StatusCode, data, fm.inputs)
	}
}

func TestMCPToolsWithFakes(t *testing.T) {
	bypass := &fakeFlareBypass{fakeBypass: &fakeBypass{
		cookiesResp: &BrowserData{Cookies: map[string]string{"cf_clearance": "abc"}, UserAgent: "UA"},
		htmlResp:    &BrowserData{HTML: "<html>ok</html>", StatusCode: 201, URL: "https://example.com/final", UserAgent: "UA", Cookies: map[string]string{"a": "b"}},
		fetchResp:   &BrowserData{Body: []byte(`{"ok":true}`), StatusCode: 200, ContentType: "application/json", URL: "https://example.com/final", UserAgent: "UA", Cookies: map[string]string{"a": "b"}},
		tsResp:      &TurnstileToken{Token: "ts-token", UserAgent: "UA", ElapsedTime: 1.5},
		pool:        PoolStats{Total: 1, Available: 1},
		cache:       CacheStats{CachedEntries: 2, TotalHostnames: 1, Hostnames: []string{"example.com"}},
		clearCount:  3,
	}}
	mirror := &fakeMirror{resp: &MirrorResponse{StatusCode: 201, Headers: http.Header{"X-Upstream": []string{"yes"}}, Body: MirrorBody("mirrored")}}
	app := NewServer(DefaultConfig(), bypass, mirror).Handler()

	status, body := mcpPost(t, app, mcpToolCallPayload(1, "health", map[string]any{}), nil)
	text, isErr := mcpToolResultText(t, body)
	if status != 200 || isErr || !strings.Contains(text, `"status": "ok"`) || !strings.Contains(text, "started_at_ms") {
		t.Fatalf("health tool = %d %s err=%v", status, text, isErr)
	}

	_, body = mcpPost(t, app, mcpToolCallPayload(2, "get_cookies", map[string]any{"url": "https://example.com", "retries": 2, "bypassCookieCache": true}), nil)
	text, isErr = mcpToolResultText(t, body)
	if isErr || !strings.Contains(text, `"cf_clearance": "abc"`) {
		t.Fatalf("get_cookies = %s err=%v", text, isErr)
	}

	_, body = mcpPost(t, app, mcpToolCallPayload(3, "get_html", map[string]any{"url": "https://example.com"}), nil)
	text, isErr = mcpToolResultText(t, body)
	if isErr || !strings.Contains(text, `"html": "\u003chtml\u003eok\u003c/html\u003e"`) || !strings.Contains(text, `"status_code": 201`) || !strings.Contains(text, `"final_url": "https://example.com/final"`) {
		t.Fatalf("get_html = %s err=%v", text, isErr)
	}

	_, body = mcpPost(t, app, mcpToolCallPayload(4, "fetch", map[string]any{"url": "https://example.com/api"}), nil)
	text, isErr = mcpToolResultText(t, body)
	if isErr || text != `{"ok":true}` {
		t.Fatalf("fetch = %s err=%v", text, isErr)
	}
	structured := body["result"].(map[string]any)["structuredContent"].(map[string]any)
	if structured["status_code"].(float64) != 200 || structured["body_base64"] != base64.StdEncoding.EncodeToString([]byte(`{"ok":true}`)) {
		t.Fatalf("fetch structured = %v", structured)
	}

	_, body = mcpPost(t, app, mcpToolCallPayload(5, "solve_turnstile", map[string]any{"url": "https://example.com", "sitekey": "site"}), nil)
	text, isErr = mcpToolResultText(t, body)
	if isErr || !strings.Contains(text, `"token": "ts-token"`) {
		t.Fatalf("solve_turnstile = %s err=%v", text, isErr)
	}

	_, body = mcpPost(t, app, mcpToolCallPayload(6, "mirror_request", map[string]any{
		"method": "POST", "hostname": "example.com", "path": "/api", "query": "a=1",
		"headers": map[string]any{"X-Test": "one", "X-List": []string{"a", "b"}},
		"body":    "hello",
	}), nil)
	text, isErr = mcpToolResultText(t, body)
	if isErr || !strings.Contains(text, `"status_code": 201`) || !strings.Contains(text, `"body": "mirrored"`) {
		t.Fatalf("mirror_request = %s err=%v", text, isErr)
	}
	if len(mirror.inputs) != 1 || mirror.inputs[0].Method != "POST" || mirror.inputs[0].Hostname != "example.com" || mirror.inputs[0].Path != "/api" ||
		mirror.inputs[0].QueryString != "a=1" || string(mirror.inputs[0].Body) != "hello" ||
		mirror.inputs[0].Headers.Get("X-Test") != "one" || len(mirror.inputs[0].Headers.Values("X-List")) != 2 {
		t.Fatalf("mirror input = %+v", mirror.inputs[0])
	}

	_, body = mcpPost(t, app, mcpToolCallPayload(7, "mirror_request", map[string]any{
		"hostname": "example.com", "body_base64": base64.StdEncoding.EncodeToString([]byte("raw")),
	}), nil)
	_, isErr = mcpToolResultText(t, body)
	if isErr || string(mirror.inputs[1].Body) != "raw" {
		t.Fatalf("mirror base64 body = %q err=%v", mirror.inputs[1].Body, isErr)
	}

	_, body = mcpPost(t, app, mcpToolCallPayload(8, "flare_request", map[string]any{"cmd": "request.get", "url": "https://example.com"}), nil)
	text, isErr = mcpToolResultText(t, body)
	if isErr || !strings.Contains(text, `"status": "ok"`) || !strings.Contains(text, `"cf_clearance"`) || len(bypass.opts) != 1 {
		t.Fatalf("flare_request = %s err=%v opts=%d", text, isErr, len(bypass.opts))
	}

	_, body = mcpPost(t, app, mcpToolCallPayload(9, "flare_request", map[string]any{"cmd": "sessions.list"}), nil)
	text, isErr = mcpToolResultText(t, body)
	if isErr || !strings.Contains(text, `"sessions": []`) {
		t.Fatalf("flare sessions.list = %s err=%v", text, isErr)
	}

	_, body = mcpPost(t, app, mcpToolCallPayload(10, "cache_stats", map[string]any{}), nil)
	text, isErr = mcpToolResultText(t, body)
	if isErr || !strings.Contains(text, `"cached_entries": 2`) {
		t.Fatalf("cache_stats = %s err=%v", text, isErr)
	}

	_, body = mcpPost(t, app, mcpToolCallPayload(11, "cache_clear", map[string]any{}), nil)
	text, isErr = mcpToolResultText(t, body)
	if isErr || !strings.Contains(text, "3 entries removed") || mirror.cleaned != 1 {
		t.Fatalf("cache_clear = %s err=%v cleaned=%d", text, isErr, mirror.cleaned)
	}

	_, body = mcpPost(t, app, mcpToolCallPayload(12, "browsers", map[string]any{}), nil)
	text, isErr = mcpToolResultText(t, body)
	if isErr || !strings.Contains(text, `"total": 1`) {
		t.Fatalf("browsers = %s err=%v", text, isErr)
	}
}

func TestMCPToolErrorsAndValidation(t *testing.T) {
	blocked := &fakeBypass{err: ErrCloudflareBlocked}
	app := NewServer(DefaultConfig(), blocked, &fakeMirror{}).Handler()
	_, body := mcpPost(t, app, mcpToolCallPayload(1, "get_cookies", map[string]any{"url": "https://example.com"}), nil)
	text, isErr := mcpToolResultText(t, body)
	if !isErr || text != msgCloudflareBlocked {
		t.Fatalf("blocked cookies tool = %q err=%v", text, isErr)
	}

	// Missing URL, unsafe URL, invalid proxy and retry validation.
	for _, args := range []map[string]any{
		{},
		{"url": "http://127.0.0.1/"},
		{"url": "https://example.com", "proxy": "bad-proxy"},
		{"url": "https://example.com", "retries": 11},
	} {
		_, body = mcpPost(t, app, mcpToolCallPayload(2, "get_html", args), nil)
		if text, isErr := mcpToolResultText(t, body); !isErr || text == "" {
			t.Fatalf("get_html args %v = %q err=%v", args, text, isErr)
		}
	}

	// Nil backend results map to the existing API messages.
	nilBypass := &fakeBypass{}
	app = NewServer(DefaultConfig(), nilBypass, &fakeMirror{}).Handler()
	for _, tool := range []string{"get_cookies", "get_html", "fetch"} {
		_, body = mcpPost(t, app, mcpToolCallPayload(3, tool, map[string]any{"url": "https://example.com"}), nil)
		if text, isErr := mcpToolResultText(t, body); !isErr || text != msgBypassFailed {
			t.Fatalf("%s nil result = %q err=%v", tool, text, isErr)
		}
	}
	_, body = mcpPost(t, app, mcpToolCallPayload(4, "solve_turnstile", map[string]any{"url": "https://example.com", "sitekey": "k"}), nil)
	if text, isErr := mcpToolResultText(t, body); !isErr || text != msgTurnstileFail {
		t.Fatalf("turnstile nil result = %q err=%v", text, isErr)
	}

	// Turnstile validation, generic errors, blocked errors and unknown tool.
	failing := &fakeBypass{err: errors.New("boom")}
	app = NewServer(DefaultConfig(), failing, &fakeMirror{}).Handler()
	_, body = mcpPost(t, app, mcpToolCallPayload(5, "solve_turnstile", map[string]any{"url": "https://example.com"}), nil)
	if text, isErr := mcpToolResultText(t, body); !isErr || !strings.Contains(text, "sitekey") {
		t.Fatalf("turnstile missing sitekey = %q err=%v", text, isErr)
	}
	_, body = mcpPost(t, app, mcpToolCallPayload(6, "fetch", map[string]any{"url": "https://example.com"}), nil)
	if text, isErr := mcpToolResultText(t, body); !isErr || text != "boom" {
		t.Fatalf("fetch error = %q err=%v", text, isErr)
	}

	// Mirror validation and error paths.
	app = NewServer(DefaultConfig(), &fakeBypass{}, &fakeMirror{err: errors.New("upstream down")}).Handler()
	for _, args := range []map[string]any{
		{},
		{"hostname": "example.com", "proxy": "bad"},
		{"hostname": "example.com", "headers": map[string]any{"X": 3}},
		{"hostname": "example.com", "body_base64": "!!!"},
		{"hostname": "example.com"},
	} {
		_, body = mcpPost(t, app, mcpToolCallPayload(7, "mirror_request", args), nil)
		if text, isErr := mcpToolResultText(t, body); !isErr || text == "" {
			t.Fatalf("mirror args %v = %q err=%v", args, text, isErr)
		}
	}
	app = NewServer(DefaultConfig(), &fakeBypass{}, nil).Handler()
	_, body = mcpPost(t, app, mcpToolCallPayload(8, "mirror_request", map[string]any{"hostname": "example.com"}), nil)
	if text, isErr := mcpToolResultText(t, body); !isErr || !strings.Contains(text, "not configured") {
		t.Fatalf("mirror not configured = %q err=%v", text, isErr)
	}
	app = NewServer(DefaultConfig(), &fakeBypass{}, &fakeMirror{}).Handler()
	_, body = mcpPost(t, app, mcpToolCallPayload(9, "mirror_request", map[string]any{"hostname": "example.com"}), nil)
	if text, isErr := mcpToolResultText(t, body); !isErr {
		t.Fatalf("mirror nil response = %q err=%v", text, isErr)
	}

	// Flare validation errors surface through the /v1 handler.
	_, body = mcpPost(t, app, mcpToolCallPayload(10, "flare_request", map[string]any{"cmd": "request.get"}), nil)
	if text, isErr := mcpToolResultText(t, body); !isErr || !strings.Contains(text, "url") {
		t.Fatalf("flare missing url = %q err=%v", text, isErr)
	}
	_, body = mcpPost(t, app, mcpToolCallPayload(11, "flare_request", map[string]any{"cmd": "bogus"}), nil)
	if text, isErr := mcpToolResultText(t, body); !isErr || !strings.Contains(text, "invalid") {
		t.Fatalf("flare invalid cmd = %q err=%v", text, isErr)
	}
	_, body = mcpPost(t, app, mcpToolCallPayload(12, "flare_request", map[string]any{}), nil)
	if text, isErr := mcpToolResultText(t, body); !isErr || !strings.Contains(text, "url") {
		t.Fatalf("flare default request.get = %q err=%v", text, isErr)
	}
	_, body = mcpPost(t, app, mcpToolCallPayload(13, "get_cookies", "bad-args"), nil)
	if text, isErr := mcpToolResultText(t, body); !isErr || !strings.Contains(text, "invalid arguments") {
		t.Fatalf("bad tool args = %q err=%v", text, isErr)
	}
}

func TestMCPFetchContentTypesAndHeaders(t *testing.T) {
	cases := []struct {
		name        string
		contentType string
		body        []byte
		wantType    string
	}{
		{"image", "image/png", []byte{0x89, 'P', 'N', 'G'}, "image"},
		{"text", "text/plain", []byte("hello"), "text"},
		{"json", "application/json", []byte(`{"ok":true}`), "text"},
		{"xml", "application/xml", []byte("<a/>"), "text"},
		{"binary", "application/pdf", []byte("%PDF"), "text"},
		{"unknown", "", []byte("raw"), "text"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f := &fakeBypass{fetchResp: &BrowserData{Body: tc.body, ContentType: tc.contentType, StatusCode: 200}}
			app := NewServer(DefaultConfig(), f, &fakeMirror{}).Handler()
			_, body := mcpPost(t, app, mcpToolCallPayload(1, "fetch", map[string]any{"url": "https://example.com"}), nil)
			content := body["result"].(map[string]any)["content"].([]any)
			first := content[0].(map[string]any)
			if first["type"] != tc.wantType {
				t.Fatalf("content type = %v, want %s", first["type"], tc.wantType)
			}
			if tc.wantType == "image" {
				if first["data"] != base64.StdEncoding.EncodeToString(tc.body) || first["mimeType"] != tc.contentType {
					t.Fatalf("image content = %v", first)
				}
			}
			if tc.name == "binary" && first["text"] != base64.StdEncoding.EncodeToString(tc.body) {
				t.Fatalf("binary content should be base64: %v", first)
			}
		})
	}

	// decodeMCPHeaders accepts null and string/array forms.
	for _, raw := range []string{"", "null", `{"X":"one","Y":["a","b"]}`} {
		headers, err := decodeMCPHeaders(json.RawMessage(raw))
		if err != nil {
			t.Fatalf("decodeMCPHeaders(%q) err = %v", raw, err)
		}
		if raw == `{"X":"one","Y":["a","b"]}` && (headers.Get("X") != "one" || len(headers.Values("Y")) != 2) {
			t.Fatalf("decoded headers = %v", headers)
		}
	}
	if _, err := decodeMCPHeaders(json.RawMessage(`[]`)); err == nil {
		t.Fatal("array headers should fail")
	}
}

func TestMCPAuthAndDisabled(t *testing.T) {
	cfg := DefaultConfig()
	cfg.AuthToken = "s3cret"
	app := NewServer(cfg, &fakeBypass{}, &fakeMirror{}).Handler()
	resp := doReq(app, http.MethodPost, "/mcp", []byte(`{"jsonrpc":"2.0","id":1,"method":"ping"}`), map[string]string{"Content-Type": "application/json"})
	if resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("unauthenticated /mcp = %d", resp.StatusCode)
	}
	resp.Body.Close()
	status, body := mcpPost(t, app, map[string]any{"jsonrpc": "2.0", "id": 1, "method": "ping"}, map[string]string{"x-auth-token": "s3cret"})
	if status != 200 || body["result"] == nil {
		t.Fatalf("authenticated /mcp = %d %v", status, body)
	}

	// Disabling MCP removes both routes, so the catch-all mirror handles /mcp.
	cfg = DefaultConfig()
	cfg.MCPEnabled = false
	fm := &fakeMirror{resp: &MirrorResponse{StatusCode: 200, Headers: http.Header{}, Body: MirrorBody("mirrored")}}
	app = NewServer(cfg, &fakeBypass{}, fm).Handler()
	resp = doReq(app, http.MethodPost, "/mcp", []byte(`{}`), map[string]string{"x-hostname": "example.com"})
	data, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != 200 || string(data) != "mirrored" || len(fm.inputs) != 1 {
		t.Fatalf("disabled MCP mirror = %d %q", resp.StatusCode, data)
	}
	resp = doReq(app, http.MethodPost, "/mcp", []byte(`{}`), nil)
	resp.Body.Close()
	if resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("disabled MCP without hostname = %d", resp.StatusCode)
	}

	// The MCP Flare path uses the configured auth token internally.
	cfg = DefaultConfig()
	cfg.AuthToken = "tok"
	fb := &fakeFlareBypass{fakeBypass: &fakeBypass{}}
	app = NewServer(cfg, fb, &fakeMirror{}).Handler()
	_, body = mcpPost(t, app, mcpToolCallPayload(1, "flare_request", map[string]any{"cmd": "request.get", "url": "https://example.com"}), map[string]string{"x-auth-token": "tok"})
	if text, isErr := mcpToolResultText(t, body); isErr || !strings.Contains(text, `"status": "ok"`) {
		t.Fatalf("authenticated flare tool = %s err=%v", text, isErr)
	}
}

func TestMCPFlareFallbackAndDeadline(t *testing.T) {
	// A bypasser without FlareService falls back to GetOrGenerateHTML for GET.
	f := &fakeBypass{htmlResp: &BrowserData{HTML: "<html>fallback</html>", URL: "https://example.com", StatusCode: 200, Cookies: map[string]string{"cf_clearance": "x"}, UserAgent: "UA"}}
	app := NewServer(DefaultConfig(), f, &fakeMirror{}).Handler()
	_, body := mcpPost(t, app, mcpToolCallPayload(1, "flare_request", map[string]any{"cmd": "request.get", "url": "https://example.com"}), nil)
	if text, isErr := mcpToolResultText(t, body); isErr || !strings.Contains(text, "fallback") {
		t.Fatalf("flare fallback = %s err=%v", text, isErr)
	}

	// POST without a FlareService reports the backend error.
	_, body = mcpPost(t, app, mcpToolCallPayload(2, "flare_request", map[string]any{"cmd": "request.post", "url": "https://example.com", "postData": "a=1"}), nil)
	if text, isErr := mcpToolResultText(t, body); !isErr || !strings.Contains(text, "backend unavailable") {
		t.Fatalf("flare post fallback = %q err=%v", text, isErr)
	}

	// FlareService errors become MCP tool errors.
	blocked := &fakeFlareBypass{fakeBypass: &fakeBypass{}, fn: func(context.Context, FlareRequestOptions) (*FlareRequestResult, error) {
		return nil, ErrCloudflareBlocked
	}}
	app = NewServer(DefaultConfig(), blocked, &fakeMirror{}).Handler()
	_, body = mcpPost(t, app, mcpToolCallPayload(3, "flare_request", map[string]any{"cmd": "request.get", "url": "https://example.com"}), nil)
	if text, isErr := mcpToolResultText(t, body); !isErr || !strings.Contains(text, "Cloudflare has blocked") {
		t.Fatalf("flare blocked = %q err=%v", text, isErr)
	}

	// The Flare path accepts a real context deadline from the HTTP request.
	slow := &fakeFlareBypass{fakeBypass: &fakeBypass{}, fn: func(ctx context.Context, _ FlareRequestOptions) (*FlareRequestResult, error) {
		<-ctx.Done()
		return nil, ctx.Err()
	}}
	app = NewServer(DefaultConfig(), slow, &fakeMirror{}).Handler()
	start := time.Now()
	_, body = mcpPost(t, app, mcpToolCallPayload(4, "flare_request", map[string]any{"cmd": "request.get", "url": "https://example.com", "maxTimeout": 10}), nil)
	if text, isErr := mcpToolResultText(t, body); !isErr || !strings.Contains(text, "Timeout") || time.Since(start) > 2*time.Second {
		t.Fatalf("flare timeout = %q err=%v", text, isErr)
	}
}

func TestMCPFlareRequestDoesNotDuplicateDashboardHistory(t *testing.T) {
	cfg := DefaultConfig()
	cfg.CacheEnabled = false
	cfg.DashboardHistoryFile = filepath.Join(t.TempDir(), "dashboard.jsonl")
	fb := &fakeFlareBypass{fakeBypass: &fakeBypass{cookiesResp: &BrowserData{Cookies: map[string]string{"a": "b"}, UserAgent: "UA"}}}
	server := NewServer(cfg, fb, &fakeMirror{})
	app := server.Handler()

	_, body := mcpPost(t, app, mcpToolCallPayload(1, "flare_request", map[string]any{"cmd": "request.get", "url": "https://example.com"}), nil)
	if text, isErr := mcpToolResultText(t, body); isErr || !strings.Contains(text, `"status": "ok"`) {
		t.Fatalf("flare_request = %s err=%v", text, isErr)
	}
	_, body = mcpPost(t, app, mcpToolCallPayload(2, "get_cookies", map[string]any{"url": "https://example.com"}), nil)
	if _, isErr := mcpToolResultText(t, body); isErr {
		t.Fatal("get_cookies failed")
	}
	server.cleanup()

	raw, err := os.ReadFile(cfg.DashboardHistoryFile)
	if err != nil {
		t.Fatalf("dashboard history: %v", err)
	}
	lines := strings.Split(strings.TrimSpace(string(raw)), "\n")
	if len(lines) != 2 {
		t.Fatalf("expected 2 dashboard events (mcp flare + mcp cookies), got %d: %s", len(lines), raw)
	}
	for _, line := range lines {
		if !strings.Contains(line, `"source":"mcp"`) {
			t.Fatalf("event source should be mcp: %s", line)
		}
	}
}
