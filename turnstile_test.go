package goandbypasscloudflare

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"
)

func TestTurnstileRenderAndFallbackHelpers(t *testing.T) {
	if turnstileJSValue("") != "null" || turnstileJSValue("a\"b") != `"a\"b"` {
		t.Fatal("turnstileJSValue mismatch")
	}
	html := RenderTurnstileHTML(`site"key`, `act"ion`, "cdata</script>", "")
	for _, want := range []string{`sitekey: "site\"key"`, `const action = "act\"ion"`, `const cdata = "cdata\u003c/script\u003e"`, "const pagedata = null"} {
		if !strings.Contains(html, want) {
			t.Fatalf("rendered HTML missing %q", want)
		}
	}
	js := turnstileFallbackJS("site", "action", "", "page")
	if !strings.Contains(js, `sitekey: "site"`) || !strings.Contains(js, `const action = "action"`) || !strings.Contains(js, "const cdata = null") || !strings.Contains(js, `const pagedata = "page"`) {
		t.Fatalf("fallback JS mismatch: %s", js)
	}
	if !strings.Contains(js, "onload=initTurnstileFallback") {
		t.Fatal("fallback JS missing script loader")
	}
}

func TestInjectAndSolveTurnstileChromiumScenarios(t *testing.T) {
	cfg := DefaultConfig()
	cfg.TurnstilePoll = 2 * time.Millisecond
	cfg.ClickCooldown = 5 * time.Millisecond

	t.Run("fetch fulfilled success", func(t *testing.T) {
		var (
			pendingServer *fakeCDPServer
			pageReady     = make(chan struct{})
		)
		_, _, p, srv := newFakeCDPPage(t, func(req fakeCDPRequest) fakeCDPResult {
			switch req.Method {
			case "Page.navigate":
				<-pageReady
				return fakeCDPResult{Events: []fakeCDPEvent{
					{Method: "Fetch.requestPaused", SessionID: "sess-1"},
					{Method: "Fetch.requestPaused", SessionID: "sess-1", Params: map[string]any{
						"requestId": "image-1", "resourceType": "Image", "request": map[string]any{"url": "https://example.com/a.png"},
					}},
					{Method: "Fetch.requestPaused", SessionID: "sess-1", Params: map[string]any{
						"requestId": "doc-1", "resourceType": "Document", "request": map[string]any{"url": "https://example.com/target"},
					}},
					{Method: "Page.loadEventFired", SessionID: "sess-1"},
				}}
			case "Runtime.evaluate":
				expr, _ := paramsMap(req.Params)["expression"].(string)
				switch {
				case expr == "window.turnstileToken":
					fulfilled := false
					for _, rec := range pendingServer.recorded() {
						if rec.Method == "Fetch.fulfillRequest" {
							fulfilled = true
						}
					}
					if !fulfilled {
						return fakeCDPResult{Result: evalResponse(nil)}
					}
					return fakeCDPResult{Result: evalResponse("token-abc")}
				case expr == "window.turnstileError":
					return fakeCDPResult{Result: evalResponse(nil)}
				case strings.Contains(expr, "String(Boolean"):
					return fakeCDPResult{Result: evalResponse("true")}
				}
			}
			return fakeCDPResult{}
		})
		pendingServer = srv
		close(pageReady)

		res := InjectAndSolveTurnstile(context.Background(), p, cfg, TurnstileRequest{URL: "https://example.com/target", SiteKey: "site-key"}, time.Second)
		if !res.Success || res.Token != "token-abc" || res.Error != "" {
			t.Fatalf("turnstile result = %+v", res)
		}
		var fulfill, continueReq, disable bool
		var body string
		for _, rec := range srv.recorded() {
			switch rec.Method {
			case "Fetch.fulfillRequest":
				fulfill = true
				params := paramsMap(rec.Params)
				body, _ = params["body"].(string)
				if params["requestId"] != "doc-1" {
					t.Fatalf("fulfill requestId = %v", params["requestId"])
				}
			case "Fetch.continueRequest":
				continueReq = true
			case "Fetch.disable":
				disable = true
			}
		}
		if !fulfill || !continueReq || !disable {
			t.Fatalf("fetch calls missing: fulfill=%v continue=%v disable=%v", fulfill, continueReq, disable)
		}
		decoded, err := base64.StdEncoding.DecodeString(body)
		if err != nil || !strings.Contains(string(decoded), `sitekey: "site-key"`) {
			t.Fatalf("fulfilled body invalid: %v %s", err, decoded)
		}
	})

	t.Run("fallback injection and turnstile error", func(t *testing.T) {
		_, _, p, srv := newFakeCDPPage(t, func(req fakeCDPRequest) fakeCDPResult {
			switch req.Method {
			case "Page.navigate":
				return fakeCDPResult{Events: []fakeCDPEvent{{Method: "Page.loadEventFired", SessionID: "sess-1"}}}
			case "Runtime.evaluate":
				expr, _ := paramsMap(req.Params)["expression"].(string)
				switch {
				case strings.Contains(expr, "String(Boolean"):
					return fakeCDPResult{Result: evalResponse("false")}
				case strings.Contains(expr, "window.initTurnstileFallback"):
					return fakeCDPResult{}
				case expr == "window.turnstileToken":
					return fakeCDPResult{Result: evalResponse(nil)}
				case expr == "window.turnstileError":
					return fakeCDPResult{Result: evalResponse("turnstile_denied")}
				}
			}
			return fakeCDPResult{}
		})
		res := InjectAndSolveTurnstile(context.Background(), p, cfg, TurnstileRequest{URL: "https://example.com/target", SiteKey: "key"}, time.Second)
		if res.Success || res.Error != "turnstile_denied" {
			t.Fatalf("fallback error result = %+v", res)
		}
		fallbackSeen := false
		for _, rec := range srv.recorded() {
			if rec.Method == "Runtime.evaluate" {
				if expr, _ := paramsMap(rec.Params)["expression"].(string); strings.Contains(expr, "window.initTurnstileFallback") {
					fallbackSeen = true
				}
			}
		}
		if !fallbackSeen {
			t.Fatal("fallback injection was not evaluated")
		}
	})

	t.Run("timeout and click attempts", func(t *testing.T) {
		_, _, p, _ := newFakeCDPPage(t, func(req fakeCDPRequest) fakeCDPResult {
			switch req.Method {
			case "Page.navigate":
				return fakeCDPResult{Events: []fakeCDPEvent{{Method: "Page.loadEventFired", SessionID: "sess-1"}}}
			case "Runtime.evaluate":
				expr, _ := paramsMap(req.Params)["expression"].(string)
				switch {
				case strings.Contains(expr, "String(Boolean"):
					return fakeCDPResult{Result: evalResponse("true")}
				case expr == "window.turnstileToken", expr == "window.turnstileError":
					return fakeCDPResult{Result: evalResponse(nil)}
				}
			case "DOM.getDocument":
				return fakeCDPResult{Result: map[string]any{"root": map[string]any{"nodeId": 1, "nodeName": "HTML"}}}
			}
			return fakeCDPResult{}
		})
		start := time.Now()
		res := InjectAndSolveTurnstile(context.Background(), p, cfg, TurnstileRequest{URL: "https://example.com/target", SiteKey: "key"}, 30*time.Millisecond)
		if res.Success || res.Error != "timeout" || time.Since(start) < 20*time.Millisecond {
			t.Fatalf("timeout result = %+v duration=%v", res, time.Since(start))
		}
	})

	t.Run("fetch enable error", func(t *testing.T) {
		_, _, p, _ := newFakeCDPPage(t, func(req fakeCDPRequest) fakeCDPResult {
			if req.Method == "Fetch.enable" {
				return fakeCDPResult{Error: &cdpError{Code: -1, Message: "fetch unavailable"}}
			}
			return fakeCDPResult{}
		})
		res := InjectAndSolveTurnstile(context.Background(), p, cfg, TurnstileRequest{URL: "https://example.com/target", SiteKey: "key"}, time.Second)
		if res.Success || !strings.Contains(res.Error, "fetch unavailable") {
			t.Fatalf("fetch enable error result = %+v", res)
		}
	})
}

type turnstileBackend struct {
	seen []string
}

func (b *turnstileBackend) Call(_ string, method string, params json.RawMessage) (json.RawMessage, error) {
	if method != "Runtime.callFunction" {
		return nil, errors.New("unexpected method " + method)
	}
	var p struct {
		Args []struct {
			Value any `json:"value"`
		} `json:"args"`
	}
	if err := json.Unmarshal(params, &p); err != nil || len(p.Args) < 4 {
		return nil, errors.New("bad callFunction params")
	}
	expr, _ := p.Args[3].Value.(string)
	expr = strings.TrimPrefix(expr, "mw:")
	b.seen = append(b.seen, expr)
	switch {
	case strings.Contains(expr, "String(Boolean"):
		return json.RawMessage(`{"result":{"value":"true"}}`), nil
	case expr == "window.turnstileToken":
		return json.RawMessage(`{"result":{"value":"camoufox-token"}}`), nil
	case expr == "window.turnstileError":
		return json.RawMessage(`{"result":{"value":null}}`), nil
	}
	return json.RawMessage(`{"result":{"value":"ok"}}`), nil
}

func (b *turnstileBackend) Subscribe(string, func(string, json.RawMessage)) {}
func (b *turnstileBackend) Close() error                                    { return nil }

func TestInjectAndSolveTurnstileCamoufox(t *testing.T) {
	be := &turnstileBackend{}
	br := &camoufoxBridge{
		backend:       be,
		targetSession: map[string]string{"target-1": "sess-1"},
		mainFrames:    map[string]string{"sess-1": "frame-1"},
		execContexts:  map[string][]camoExecContext{"sess-1": {{id: "ctx-1", frameID: "frame-1"}}},
	}
	b, _, p, srv := newFakeCDPPage(t, func(req fakeCDPRequest) fakeCDPResult {
		if req.Method == "Page.navigate" {
			return fakeCDPResult{
				Result: map[string]any{"loaderId": "L1", "frameId": "F1"},
				Events: []fakeCDPEvent{{Method: "Page.lifecycleEvent", SessionID: "sess-1", Params: map[string]any{"name": "load", "loaderId": "L1", "frameId": "F1"}}},
			}
		}
		return fakeCDPResult{}
	})
	b.kind = browserKindCamoufox
	b.bridge = br
	cfg := DefaultConfig()
	cfg.TurnstilePoll = 2 * time.Millisecond
	res := InjectAndSolveTurnstile(context.Background(), p, cfg, TurnstileRequest{
		URL: "https://example.com/target", SiteKey: "key", Action: "act", CData: "c", PageData: "p",
	}, time.Second)
	if !res.Success || res.Token != "camoufox-token" {
		t.Fatalf("camoufox turnstile result = %+v", res)
	}
	navSeen := false
	for _, rec := range srv.recorded() {
		if rec.Method == "Page.navigate" {
			navSeen = true
			if paramsMap(rec.Params)["url"] != "https://example.com/target" {
				t.Fatalf("navigate URL = %v", paramsMap(rec.Params)["url"])
			}
		}
		if rec.Method == "Fetch.enable" {
			t.Fatal("camoufox path must not enable Fetch interception")
		}
	}
	if !navSeen {
		t.Fatal("navigate was not called")
	}
	if len(be.seen) == 0 {
		t.Fatal("main-world evaluation was not used")
	}
}
