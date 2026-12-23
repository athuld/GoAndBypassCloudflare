package goandbypasscloudflare

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"
)

func evalResponse(value any) map[string]any {
	return map[string]any{
		"result": map[string]any{
			"value": value,
			"type":  "string",
		},
	}
}

func paramsMap(raw json.RawMessage) map[string]any {
	out := map[string]any{}
	_ = json.Unmarshal(raw, &out)
	return out
}

func TestPageEvalAndContentMethods(t *testing.T) {
	var mu sync.Mutex
	methods := []string{}
	_, _, p, _ := newFakeCDPPage(t, func(req fakeCDPRequest) fakeCDPResult {
		mu.Lock()
		methods = append(methods, req.Method+":"+string(req.Params))
		mu.Unlock()
		switch req.Method {
		case "Runtime.evaluate":
			params := paramsMap(req.Params)
			expr, _ := params["expression"].(string)
			switch {
			case expr == "throw":
				return fakeCDPResult{Result: map[string]any{
					"result":           map[string]any{},
					"exceptionDetails": map[string]any{"text": "boom"},
				}}
			case expr == "number":
				return fakeCDPResult{Result: evalResponse(42)}
			case expr == "null":
				return fakeCDPResult{Result: evalResponse(nil)}
			case expr == "document.title":
				return fakeCDPResult{Result: evalResponse("Example Title")}
			case strings.Contains(expr, "performance.getEntriesByType"):
				if strings.Contains(expr, "outerHTML") {
					return fakeCDPResult{Result: evalResponse(map[string]any{
						"title": "State Title", "html": "<html>state</html>", "status": 204,
					})}
				}
				return fakeCDPResult{Result: evalResponse(201)}
			case strings.Contains(expr, "outerHTML"):
				return fakeCDPResult{Result: evalResponse("<html><body>hi</body></html>")}
			case expr == "location.href":
				return fakeCDPResult{Result: evalResponse("https://example.com/page")}
			case expr == "navigator.userAgent":
				return fakeCDPResult{Result: evalResponse("FakeUA")}
			default:
				return fakeCDPResult{Result: evalResponse("ok")}
			}
		case "Emulation.setUserAgentOverride":
			return fakeCDPResult{}
		case "Page.captureScreenshot":
			return fakeCDPResult{Result: map[string]any{"data": "iVBORw0KGgo="}}
		}
		return fakeCDPResult{}
	})

	ctx := context.Background()
	raw, err := p.Eval(ctx, "window.answer")
	if err != nil || string(raw) != `"ok"` {
		t.Fatalf("Eval = %s, %v", raw, err)
	}
	got, err := p.EvalString(ctx, "window.answer")
	if err != nil || got != "ok" {
		t.Fatalf("EvalString = %q, %v", got, err)
	}
	if got, err := p.EvalString(ctx, "null"); err != nil || got != "" {
		t.Fatalf("EvalString(null) = %q, %v", got, err)
	}
	if _, err := p.EvalString(ctx, "number"); err == nil {
		t.Fatal("expected error converting number to string")
	}
	if _, err := p.Eval(ctx, "throw"); err == nil || !strings.Contains(err.Error(), "boom") {
		t.Fatalf("expected JS exception, got %v", err)
	}
	if raw, err := p.EvalMainWorld(ctx, "window.answer"); err != nil || string(raw) != `"ok"` {
		t.Fatalf("Chromium EvalMainWorld = %s, %v", raw, err)
	}
	if title, err := p.Title(ctx); err != nil || title != "Example Title" {
		t.Fatalf("Title = %q, %v", title, err)
	}
	if html, err := p.HTML(ctx); err != nil || !strings.Contains(html, "hi") {
		t.Fatalf("HTML = %q, %v", html, err)
	}
	if u, err := p.URL(ctx); err != nil || u != "https://example.com/page" {
		t.Fatalf("URL = %q, %v", u, err)
	}
	title, html, status, err := p.ContentState(ctx)
	if err != nil || title != "State Title" || html != "<html>state</html>" || status != 204 {
		t.Fatalf("ContentState = %q %q %d %v", title, html, status, err)
	}
	if st := p.NavigationStatus(ctx); st != 201 {
		t.Fatalf("NavigationStatus = %d", st)
	}
	if err := p.SetUserAgent(ctx, "CustomUA"); err != nil {
		t.Fatal(err)
	}
	shot, err := p.Screenshot(ctx)
	if err != nil || shot != "iVBORw0KGgo=" {
		t.Fatalf("Screenshot = %q, %v", shot, err)
	}
	mu.Lock()
	callCount := len(methods)
	mu.Unlock()
	if callCount < 10 {
		t.Fatalf("expected CDP calls, got %d", callCount)
	}
}

func TestPageEvalFailuresAndBounds(t *testing.T) {
	_, _, p, _ := newFakeCDPPage(t, func(req fakeCDPRequest) fakeCDPResult {
		if req.Method == "Runtime.evaluate" {
			params := paramsMap(req.Params)
			expr, _ := params["expression"].(string)
			if expr == "x" || strings.Contains(expr, "performance") {
				return fakeCDPResult{Error: &cdpError{Code: -32000, Message: "eval failed"}}
			}
			return fakeCDPResult{Result: evalResponse("not-a-navigation-int")}
		}
		return fakeCDPResult{}
	})
	if p.NavigationStatus(context.Background()) != 0 {
		t.Fatal("invalid navigation status should return 0")
	}
	if _, err := p.Eval(context.Background(), "x"); err == nil {
		t.Fatal("expected eval error")
	}
	// bad rawJSONString values
	if s, err := rawJSONString(nil); err != nil || s != "" {
		t.Fatalf("rawJSONString(nil) = %q, %v", s, err)
	}
	if s, err := rawJSONString(json.RawMessage("null")); err != nil || s != "" {
		t.Fatalf("rawJSONString(null) = %q, %v", s, err)
	}
	if _, err := rawJSONString(json.RawMessage(`{"a":1}`)); err == nil {
		t.Fatal("expected object conversion error")
	}
}

func TestPageWaitDocLoadedAndStableHTML(t *testing.T) {
	var mu sync.Mutex
	readyCalls := 0
	htmlCalls := 0
	htmlValue := "<html>a</html>"
	_, _, p, _ := newFakeCDPPage(t, func(req fakeCDPRequest) fakeCDPResult {
		if req.Method != "Runtime.evaluate" {
			return fakeCDPResult{}
		}
		params := paramsMap(req.Params)
		expr, _ := params["expression"].(string)
		mu.Lock()
		defer mu.Unlock()
		switch {
		case expr == "document.readyState":
			readyCalls++
			if readyCalls < 2 {
				return fakeCDPResult{Result: evalResponse("loading")}
			}
			return fakeCDPResult{Result: evalResponse("complete")}
		case strings.Contains(expr, "outerHTML"):
			htmlCalls++
			if htmlCalls == 1 {
				return fakeCDPResult{Result: evalResponse("<html>a</html>")}
			}
			if htmlCalls == 2 {
				return fakeCDPResult{Result: evalResponse("<html>a+b</html>")}
			}
		}
		return fakeCDPResult{Result: evalResponse(htmlValue)}
	})
	ctx := context.Background()
	p.WaitDocLoaded(ctx)
	mu.Lock()
	ready := readyCalls
	mu.Unlock()
	if ready < 2 {
		t.Fatalf("WaitDocLoaded did not poll until complete: %d", ready)
	}
	cfg := Config{HTMLSettleRounds: 2, HTMLSettlePoll: time.Millisecond, HTMLSettleMax: 50 * time.Millisecond}
	html, err := p.StableHTML(ctx, cfg)
	if err != nil || !strings.Contains(html, "a") {
		t.Fatalf("StableHTML = %q, %v", html, err)
	}
	// Disabled settle settings return immediately after one read.
	mu.Lock()
	before := htmlCalls
	mu.Unlock()
	cfg.HTMLSettleRounds = 0
	if _, err := p.StableHTML(ctx, cfg); err != nil {
		t.Fatal(err)
	}
	mu.Lock()
	after := htmlCalls
	mu.Unlock()
	if after <= before {
		t.Fatal("StableHTML did not read HTML")
	}
	// A cancelled context returns promptly from WaitDocLoaded.
	cancelCtx, cancel := context.WithCancel(ctx)
	cancel()
	p.WaitDocLoaded(cancelCtx)
}

func TestOpenContextAndContextLifecycle(t *testing.T) {
	var mu sync.Mutex
	var calls []string
	var createdParams map[string]any
	var setCookiesParams map[string]any
	b, _ := newFakeCDPBrowser(t, func(req fakeCDPRequest) fakeCDPResult {
		mu.Lock()
		calls = append(calls, req.Method)
		switch req.Method {
		case "Target.createBrowserContext":
			createdParams = paramsMap(req.Params)
			mu.Unlock()
			return fakeCDPResult{Result: map[string]any{"browserContextId": "ctx-9"}}
		case "Target.createTarget":
			mu.Unlock()
			return fakeCDPResult{Result: map[string]any{"targetId": "target-9"}}
		case "Target.attachToTarget":
			mu.Unlock()
			return fakeCDPResult{Result: map[string]any{"sessionId": "sess-9"}}
		case "Storage.setCookies":
			setCookiesParams = paramsMap(req.Params)
		case "Target.getBrowserContexts":
			mu.Unlock()
			return fakeCDPResult{Result: map[string]any{"browserContextIds": []string{}}}
		}
		mu.Unlock()
		return fakeCDPResult{}
	})
	ctx, err := openContext(context.Background(), b, "http://proxy.example:8080")
	if err != nil {
		t.Fatalf("openContext: %v", err)
	}
	if ctx.ID() != "ctx-9" || ctx.Page() == nil || ctx.Page().sessionID != "sess-9" || ctx.Page().targetID != "target-9" {
		t.Fatalf("unexpected context/page: %+v %+v", ctx, ctx.Page())
	}
	mu.Lock()
	gotCreated := createdParams
	mu.Unlock()
	if gotCreated["proxyServer"] != "http://proxy.example:8080" {
		t.Fatalf("proxyServer not passed: %v", gotCreated)
	}
	if err := ctx.SetCookies(nil, "https://example.com"); err != nil {
		t.Fatal(err)
	}
	mu.Lock()
	if setCookiesParams != nil {
		mu.Unlock()
		t.Fatal("empty SetCookies should not call CDP")
	}
	mu.Unlock()
	if err := ctx.SetCookies(map[string]string{"a": "b"}, "https://example.com"); err != nil {
		t.Fatal(err)
	}
	mu.Lock()
	gotSet := setCookiesParams
	mu.Unlock()
	if gotSet["browserContextId"] != "ctx-9" {
		t.Fatalf("SetCookies params = %v", gotSet)
	}
	ctx.Dispose()
	ctx.Dispose()
	if b.Dirty() {
		t.Fatal("clean dispose should not mark browser dirty")
	}
	mu.Lock()
	recordedCalls := append([]string(nil), calls...)
	mu.Unlock()
	if !containsString(recordedCalls, "Storage.clearCookies") || !containsString(recordedCalls, "Target.disposeBrowserContext") {
		t.Fatalf("missing dispose calls: %v", recordedCalls)
	}

	// Failures during context creation return the CDP error and mark dirty on page init failures.
	failMethods := []string{"Target.createBrowserContext", "Target.createTarget", "Target.attachToTarget", "Page.enable", "Runtime.enable"}
	for _, failMethod := range failMethods {
		t.Run("fail_"+failMethod, func(t *testing.T) {
			fail := failMethod
			bad, _ := newFakeCDPBrowser(t, func(req fakeCDPRequest) fakeCDPResult {
				switch req.Method {
				case "Target.createBrowserContext":
					if fail == req.Method {
						return fakeCDPResult{Error: &cdpError{Code: -1, Message: "nope"}}
					}
					return fakeCDPResult{Result: map[string]any{"browserContextId": "ctx"}}
				case "Target.createTarget":
					if fail == req.Method {
						return fakeCDPResult{Error: &cdpError{Code: -1, Message: "nope"}}
					}
					return fakeCDPResult{Result: map[string]any{"targetId": "target"}}
				case "Target.attachToTarget":
					if fail == req.Method {
						return fakeCDPResult{Error: &cdpError{Code: -1, Message: "nope"}}
					}
					return fakeCDPResult{Result: map[string]any{"sessionId": "s"}}
				case "Page.enable", "Runtime.enable":
					if fail == req.Method {
						return fakeCDPResult{Error: &cdpError{Code: -1, Message: "nope"}}
					}
				}
				return fakeCDPResult{}
			})
			if _, err := openContext(context.Background(), bad, ""); err == nil {
				t.Fatalf("expected openContext failure at %s", fail)
			}
			if (fail == "Page.enable" || fail == "Runtime.enable") && !bad.Dirty() {
				t.Fatalf("page init failure should mark browser dirty")
			}
		})
	}

	// A stale context still present in getBrowserContexts marks the browser dirty.
	dirty, _ := newFakeCDPBrowser(t, func(req fakeCDPRequest) fakeCDPResult {
		if req.Method == "Target.getBrowserContexts" {
			return fakeCDPResult{Result: map[string]any{"browserContextIds": []string{"ctx-stale"}}}
		}
		return fakeCDPResult{}
	})
	stale := &Context{browser: dirty, id: "ctx-stale"}
	stale.Dispose()
	if !dirty.Dirty() {
		t.Fatal("stale context dispose should mark browser dirty")
	}
	var zeroContext Context
	if zeroContext.ID() != "" {
		t.Fatal("unexpected zero context id")
	}
}

func containsString(values []string, want string) bool {
	for _, v := range values {
		if v == want {
			return true
		}
	}
	return false
}

func TestPageNavigateScenarios(t *testing.T) {
	t.Run("errorText", func(t *testing.T) {
		_, _, p, _ := newFakeCDPPage(t, func(req fakeCDPRequest) fakeCDPResult {
			if req.Method == "Page.navigate" {
				return fakeCDPResult{Result: map[string]any{"errorText": "net::ERR_NAME_NOT_RESOLVED"}}
			}
			return fakeCDPResult{}
		})
		err := p.Navigate(context.Background(), "https://example.com", time.Second)
		if err == nil || !strings.Contains(err.Error(), "net::ERR_NAME_NOT_RESOLVED") {
			t.Fatalf("expected navigation error, got %v", err)
		}
	})

	t.Run("dataURL", func(t *testing.T) {
		_, _, p, _ := newFakeCDPPage(t, func(req fakeCDPRequest) fakeCDPResult {
			return fakeCDPResult{}
		})
		if err := p.Navigate(context.Background(), "data:text/html,<p>hi</p>", time.Second); err != nil {
			t.Fatalf("data URL navigation: %v", err)
		}
	})

	t.Run("chromiumLoadEvent", func(t *testing.T) {
		_, _, p, _ := newFakeCDPPage(t, func(req fakeCDPRequest) fakeCDPResult {
			if req.Method == "Page.navigate" {
				return fakeCDPResult{Events: []fakeCDPEvent{{Method: "Page.loadEventFired", SessionID: "sess-1"}}}
			}
			return fakeCDPResult{}
		})
		if err := p.Navigate(context.Background(), "https://example.com", time.Second); err != nil {
			t.Fatalf("navigate: %v", err)
		}
	})

	t.Run("chromiumTimeout", func(t *testing.T) {
		_, _, p, _ := newFakeCDPPage(t, func(req fakeCDPRequest) fakeCDPResult { return fakeCDPResult{} })
		err := p.Navigate(context.Background(), "https://example.com", 25*time.Millisecond)
		if err == nil || !strings.Contains(err.Error(), "timed out") {
			t.Fatalf("expected timeout, got %v", err)
		}
	})

	t.Run("camoufoxLifecycleEvent", func(t *testing.T) {
		b, _, p, _ := newFakeCDPPage(t, func(req fakeCDPRequest) fakeCDPResult {
			if req.Method == "Page.navigate" {
				return fakeCDPResult{
					Result: map[string]any{"loaderId": "loader-1", "frameId": "frame-1"},
					Events: []fakeCDPEvent{{Method: "Page.lifecycleEvent", SessionID: "sess-1", Params: map[string]any{
						"name": "DOMContentLoaded", "loaderId": "loader-1", "frameId": "frame-1",
					}}},
				}
			}
			return fakeCDPResult{}
		})
		b.kind = browserKindCamoufox
		if err := p.Navigate(context.Background(), "https://example.com", time.Second); err != nil {
			t.Fatalf("camoufox navigate: %v", err)
		}
	})

	t.Run("camoufoxNoLoaderAndLoadEvent", func(t *testing.T) {
		b, _, p, _ := newFakeCDPPage(t, func(req fakeCDPRequest) fakeCDPResult {
			if req.Method == "Page.navigate" {
				return fakeCDPResult{Events: []fakeCDPEvent{{Method: "Page.loadEventFired", SessionID: "sess-1"}}}
			}
			return fakeCDPResult{}
		})
		b.kind = browserKindCamoufox
		if err := p.Navigate(context.Background(), "https://example.com", time.Second); err != nil {
			t.Fatalf("camoufox load event: %v", err)
		}
	})
}

func TestContextCookieMethods(t *testing.T) {
	cookies := []map[string]any{
		{"name": "cf_clearance", "value": "domain-old", "domain": ".example.com", "path": "/", "expires": 2000000000.9},
		{"name": "cf_clearance", "value": "host-only", "domain": "www.example.com", "path": "/private", "secure": true, "httpOnly": true, "sameSite": "Strict"},
		{"name": "session", "value": "abc", "domain": "example.com", "path": "/private"},
		{"name": "other", "value": "x", "domain": "other.test", "path": "/"},
		{"name": "root", "value": "r", "domain": ".example.com", "path": "/"},
	}
	_, c, _, srv := newFakeCDPPage(t, func(req fakeCDPRequest) fakeCDPResult {
		if req.Method == "Storage.getCookies" {
			return fakeCDPResult{Result: map[string]any{"cookies": cookies}}
		}
		if req.Method == "Storage.setCookies" {
			return fakeCDPResult{}
		}
		return fakeCDPResult{}
	})
	all, err := c.GetCookies()
	if err != nil || all["cf_clearance"] != "host-only" || all["session"] != "abc" || len(all) != 4 {
		t.Fatalf("GetCookies = %v, %v", all, err)
	}
	specific, err := c.GetCookiesForURL("https://www.example.com/private/page")
	if err != nil || specific["cf_clearance"] != "host-only" || specific["root"] != "r" || specific["session"] != "" {
		t.Fatalf("GetCookiesForURL specificity = %v, %v", specific, err)
	}
	hostSpecific, err := c.GetCookiesForURL("https://example.com/private/page")
	if err != nil || hostSpecific["session"] != "abc" || hostSpecific["cf_clearance"] != "domain-old" {
		t.Fatalf("GetCookiesForURL host-only = %v, %v", hostSpecific, err)
	}
	// Invalid URL returns all cookies without filtering.
	if got, err := c.GetCookiesForURL("://bad"); err != nil || len(got) < 2 {
		t.Fatalf("GetCookiesForURL invalid url = %v, %v", got, err)
	}
	// Domain cookie applies to subdomains and path filter excludes /other.
	sub, err := c.GetCookiesForURL("https://sub.example.com/public")
	if err != nil || sub["cf_clearance"] != "domain-old" || sub["other"] != "" {
		t.Fatalf("subdomain cookies = %v, %v", sub, err)
	}

	details, err := c.CookieDetails("https://www.example.com/private/page")
	if err != nil {
		t.Fatal(err)
	}
	byName := map[string]CookieInfo{}
	for _, d := range details {
		byName[d.Name] = d
	}
	if byName["cf_clearance"].Value != "host-only" || byName["cf_clearance"].Expiry != 0 {
		t.Fatalf("CookieDetails specificity = %+v", byName["cf_clearance"])
	}
	if _, exists := byName["session"]; exists {
		t.Fatalf("host-only cookie should not match subdomain: %+v", byName)
	}
	hostDetails, err := c.CookieDetails("https://example.com/private/page")
	if err != nil {
		t.Fatal(err)
	}
	for _, d := range hostDetails {
		if d.Name == "session" && d.Value != "abc" {
			t.Fatalf("host-only session detail = %+v", d)
		}
	}
	// Details for a domain cookie include metadata and expiry.
	domainDetails, err := c.CookieDetails("https://sub.example.com/")
	if err != nil {
		t.Fatal(err)
	}
	for _, d := range domainDetails {
		if d.Name == "cf_clearance" && (d.Value != "domain-old" || d.Expiry != 2000000000) {
			t.Fatalf("domain detail = %+v", d)
		}
	}
	if empty, err := c.CookieDetails("://bad"); err != nil || len(empty) != 0 {
		t.Fatalf("CookieDetails invalid URL = %v, %v", empty, err)
	}
	allDetails, err := c.AllCookieDetails()
	if err != nil || len(allDetails) != len(cookies) {
		t.Fatalf("AllCookieDetails = %v, %v", allDetails, err)
	}
	if err := c.SetCookieDetails("https://www.example.com/", nil); err != nil {
		t.Fatal(err)
	}
	if err := c.SetCookieDetails("https://www.example.com/", []CookieInfo{{Name: ""}}); err != nil {
		t.Fatal(err)
	}
	if err := c.SetCookieDetails("https://www.example.com/", []CookieInfo{
		{Name: "full", Value: "1", Domain: ".example.com", Secure: true, HTTPOnly: true, SameSite: "Lax", Expiry: 42},
		{Name: "urlonly", Value: "2"},
	}); err != nil {
		t.Fatal(err)
	}
	found := false
	for _, req := range srv.recorded() {
		if req.Method != "Storage.setCookies" {
			continue
		}
		found = true
		list, _ := paramsMap(req.Params)["cookies"].([]any)
		if len(list) != 2 {
			t.Fatalf("SetCookieDetails list = %v", list)
		}
		first := list[0].(map[string]any)
		if first["domain"] != ".example.com" || first["path"] != "/" || first["secure"] != true || first["httpOnly"] != true || first["sameSite"] != "Lax" || first["expires"] != float64(42) {
			t.Fatalf("full cookie params = %v", first)
		}
		second := list[1].(map[string]any)
		if second["url"] != "https://www.example.com/" {
			t.Fatalf("url cookie params = %v", second)
		}
	}
	if !found {
		t.Fatal("SetCookieDetails did not call Storage.setCookies")
	}

	// cookieMatchesTarget and cookieInfoFromContext edge cases.
	if ok, _ := cookieMatchesTarget(contextCookie{Domain: ""}, "example.com", "/"); ok {
		t.Fatal("empty domain must not match")
	}
	if ok, score := cookieMatchesTarget(contextCookie{Domain: "example.com", Path: "/a"}, "example.com", "/abc"); !ok || score == 0 {
		t.Fatalf("prefix path should match: ok=%v score=%d", ok, score)
	}
	if ok, _ := cookieMatchesTarget(contextCookie{Domain: ".example.com", Path: "/x"}, "example.com", "/y"); ok {
		t.Fatal("wrong path must not match")
	}
	info := cookieInfoFromContext(contextCookie{Name: "n", Value: "v", Domain: ".x", Path: "/", Expires: 12.9, Secure: true})
	if info.Name != "n" || info.Expiry != 12 || !info.Secure {
		t.Fatalf("cookieInfoFromContext = %+v", info)
	}

	// CDP errors propagate from all cookie reads/writes.
	_, bad, _, _ := newFakeCDPPage(t, func(req fakeCDPRequest) fakeCDPResult {
		return fakeCDPResult{Error: &cdpError{Code: -1, Message: "cache unavailable"}}
	})
	if _, err := bad.GetCookies(); err == nil {
		t.Fatal("GetCookies should propagate error")
	}
	if _, err := bad.GetCookiesForURL("https://example.com"); err == nil {
		t.Fatal("GetCookiesForURL should propagate error")
	}
	if _, err := bad.CookieDetails("https://example.com"); err == nil {
		t.Fatal("CookieDetails should propagate error")
	}
	if _, err := bad.AllCookieDetails(); err == nil {
		t.Fatal("AllCookieDetails should propagate error")
	}
	if err := bad.SetCookies(map[string]string{"a": "b"}, "https://example.com"); err == nil {
		t.Fatal("SetCookies should propagate error")
	}
	if err := bad.SetCookieDetails("https://example.com", []CookieInfo{{Name: "a", Value: "b"}}); err == nil {
		t.Fatal("SetCookieDetails should propagate error")
	}
}

func TestPageDOMTurnstileHelpers(t *testing.T) {
	// attrValue and DOM tree traversal helpers.
	node := &domNode{NodeName: "INPUT", Attributes: []string{"TYPE", "checkbox", "checked", "checked", "disabled", ""}}
	if v, ok := attrValue(node, "type"); !ok || v != "checkbox" {
		t.Fatalf("attrValue = %q, %v", v, ok)
	}
	if _, ok := attrValue(node, "missing"); ok {
		t.Fatal("missing attr should not be found")
	}
	candidate := toCandidate(node, "s", 1, 2)
	if !candidate.checked || !candidate.disabled || candidate.offsetX != 1 {
		t.Fatalf("toCandidate = %+v", candidate)
	}
	aria := toCandidate(&domNode{NodeName: "input", Attributes: []string{"aria-checked", "true"}}, "s", 0, 0)
	if !aria.checked {
		t.Fatal("aria-checked=true should mark checked")
	}
	if toCandidate(&domNode{NodeName: "input", Attributes: []string{"type", "text"}}, "s", 0, 0).checked {
		t.Fatal("plain node should not be checked")
	}

	leaf := &domNode{NodeName: "INPUT", Attributes: []string{"type", "checkbox"}}
	uaShadow := &domNode{NodeName: "DIV", ShadowRootType: "user-agent", Children: []*domNode{leaf}}
	if got := findCheckboxInTree(&domNode{NodeName: "DIV", ShadowRoots: []*domNode{uaShadow}}); got != nil {
		t.Fatal("user-agent shadow roots must be skipped")
	}
	nested := &domNode{
		NodeName: "IFRAME",
		FrameID:  "frame-1",
		ShadowRoots: []*domNode{{NodeName: "DIV", Children: []*domNode{
			{LocalName: "iframe", FrameID: "frame-2"},
		}}},
		ContentDocument: &domNode{NodeName: "BODY", Children: []*domNode{leaf}},
	}
	if got := findCheckboxInTree(nested); got != leaf {
		t.Fatalf("findCheckboxInTree through contentDocument = %+v", got)
	}
	if got := findCheckboxInTree(nil); got != nil {
		t.Fatal("nil tree should return nil")
	}
	if got := findCheckboxInTree(&domNode{NodeName: "INPUT", Attributes: []string{"type", "text"}}); got != nil {
		t.Fatal("non-checkbox input should not match")
	}
	frames := findFrameCandidates(nested)
	if len(frames) != 2 {
		t.Fatalf("findFrameCandidates = %d, want 2", len(frames))
	}
	if findFrameCandidates(nil) != nil {
		t.Fatal("nil tree should have no frames")
	}

	// Full Chromium checkbox discovery and click flow including out-of-process iframe.
	var mu sync.Mutex
	var clicked []string
	var detached []string
	_, _, p, _ := newFakeCDPPage(t, func(req fakeCDPRequest) fakeCDPResult {
		switch req.Method {
		case "DOM.getDocument":
			if req.SessionID == "sess-1" {
				return fakeCDPResult{Result: map[string]any{"root": map[string]any{
					"nodeId": 1, "nodeName": "HTML", "children": []any{
						map[string]any{"nodeId": 2, "backendNodeId": 22, "nodeName": "IFRAME", "frameId": "frame-child"},
					},
				}}}
			}
			return fakeCDPResult{Result: map[string]any{"root": map[string]any{
				"nodeId": 10, "nodeName": "HTML", "children": []any{
					map[string]any{"nodeId": 11, "backendNodeId": 111, "nodeName": "INPUT", "attributes": []string{"type", "checkbox"}},
				},
			}}}
		case "Target.attachToTarget":
			return fakeCDPResult{Result: map[string]any{"sessionId": "frame-session"}}
		case "DOM.getBoxModel":
			if req.SessionID == "frame-session" {
				return fakeCDPResult{Result: map[string]any{"model": map[string]any{
					"content": []float64{10, 10, 30, 10, 30, 30, 10, 30},
				}}}
			}
			return fakeCDPResult{Result: map[string]any{"model": map[string]any{
				"content": []float64{100, 50, 150, 50, 150, 70, 100, 70},
			}}}
		case "Input.dispatchMouseEvent":
			params := paramsMap(req.Params)
			mu.Lock()
			clicked = append(clicked, params["type"].(string))
			mu.Unlock()
		case "Target.detachFromTarget":
			mu.Lock()
			detached = append(detached, req.SessionID)
			mu.Unlock()
		}
		return fakeCDPResult{}
	})
	attached := []string{}
	cand := p.FindTurnstileCheckbox(context.Background(), "sess-1", 0, &attached)
	if cand == nil || cand.sessionID != "frame-session" || cand.offsetX != 100 || cand.offsetY != 50 {
		t.Fatalf("FindTurnstileCheckbox = %+v attached=%v", cand, attached)
	}
	if !p.clickCandidate(context.Background(), cand) {
		t.Fatal("clickCandidate should succeed")
	}
	mu.Lock()
	gotClicked := append([]string(nil), clicked...)
	mu.Unlock()
	if len(gotClicked) != 3 || gotClicked[0] != "mouseMoved" || gotClicked[1] != "mousePressed" || gotClicked[2] != "mouseReleased" {
		t.Fatalf("mouse events = %v", gotClicked)
	}
	if p.clickCandidate(context.Background(), nil) || !p.clickCandidate(context.Background(), &checkboxCandidate{checked: true}) || !p.clickCandidate(context.Background(), &checkboxCandidate{disabled: true}) {
		t.Fatal("clickCandidate edge cases failed")
	}
	if !p.ClickTurnstile(context.Background()) {
		t.Fatal("ClickTurnstile should find and click checkbox")
	}
	mu.Lock()
	gotDetached := len(detached)
	mu.Unlock()
	if gotDetached == 0 {
		t.Fatal("ClickTurnstile should detach frame sessions")
	}
	if len(attached) != 1 {
		t.Fatalf("attached = %v", attached)
	}

	// Fallback click via DOM.resolveNode/callFunctionOn.
	var clickedViaJS bool
	_, _, jsPage, _ := newFakeCDPPage(t, func(req fakeCDPRequest) fakeCDPResult {
		switch req.Method {
		case "DOM.getBoxModel":
			return fakeCDPResult{Error: &cdpError{Code: -1, Message: "no box"}}
		case "DOM.resolveNode":
			return fakeCDPResult{Result: map[string]any{"object": map[string]any{"objectId": "obj-1"}}}
		case "Runtime.callFunctionOn":
			mu.Lock()
			clickedViaJS = true
			mu.Unlock()
			return fakeCDPResult{}
		}
		return fakeCDPResult{}
	})
	if !jsPage.clickCandidate(context.Background(), &checkboxCandidate{node: &domNode{NodeID: 5, BackendNodeID: 6}, sessionID: "sess-1"}) {
		t.Fatal("fallback click path failed")
	}
	mu.Lock()
	jsClicked := clickedViaJS
	mu.Unlock()
	if !jsClicked {
		t.Fatal("fallback click path did not run")
	}
	_, _, failPage, _ := newFakeCDPPage(t, func(req fakeCDPRequest) fakeCDPResult {
		return fakeCDPResult{Error: &cdpError{Code: -1, Message: "fail"}}
	})
	if failPage.FindTurnstileCheckbox(context.Background(), "", 0, &attached) != nil {
		t.Fatal("FindTurnstileCheckbox should return nil on getDocument failure")
	}
	if failPage.clickCandidate(context.Background(), &checkboxCandidate{node: &domNode{NodeID: 1}, sessionID: "sess-1"}) {
		t.Fatal("clickCandidate should fail when both click paths fail")
	}
}

func TestPageFetchInPageScenarios(t *testing.T) {
	var mu sync.Mutex
	var payload string
	var handlerErr *cdpError
	_, _, p, _ := newFakeCDPPage(t, func(req fakeCDPRequest) fakeCDPResult {
		if req.Method != "Runtime.evaluate" {
			return fakeCDPResult{}
		}
		mu.Lock()
		defer mu.Unlock()
		if handlerErr != nil {
			return fakeCDPResult{Error: handlerErr}
		}
		return fakeCDPResult{Result: evalResponse(payload)}
	})
	setState := func(p string, e *cdpError) {
		mu.Lock()
		payload, handlerErr = p, e
		mu.Unlock()
	}
	ctx := context.Background()
	encoded := base64.StdEncoding.EncodeToString([]byte("file-body"))
	raw, _ := json.Marshal(map[string]any{"status": 200, "type": "application/pdf", "url": "https://example.com/file.pdf", "body": encoded})
	setState(string(raw), nil)
	status, ct, finalURL, body, err := p.FetchInPage(ctx, "https://example.com/file.pdf", 1024)
	if err != nil || status != 200 || ct != "application/pdf" || finalURL != "https://example.com/file.pdf" || string(body) != "file-body" {
		t.Fatalf("FetchInPage = %d %q %q %q %v", status, ct, finalURL, body, err)
	}
	raw, _ = json.Marshal(map[string]any{"status": 204, "url": "https://example.com/x", "body": encoded})
	setState(string(raw), nil)
	if _, ct, _, _, err := p.FetchInPage(ctx, "https://example.com/x", 1024); err != nil || ct != "application/octet-stream" {
		t.Fatalf("default content type = %q, %v", ct, err)
	}
	raw, _ = json.Marshal(map[string]any{"error": "too large", "size": 5000})
	setState(string(raw), nil)
	if _, _, _, _, err := p.FetchInPage(ctx, "https://example.com/x", 10); err == nil || !strings.Contains(err.Error(), "too large") {
		t.Fatalf("too large error = %v", err)
	}
	raw, _ = json.Marshal(map[string]any{"error": "network down"})
	setState(string(raw), nil)
	if _, _, _, _, err := p.FetchInPage(ctx, "https://example.com/x", 10); err == nil || !strings.Contains(err.Error(), "network down") {
		t.Fatalf("fetch error = %v", err)
	}
	setState("not json", nil)
	if _, _, _, _, err := p.FetchInPage(ctx, "https://example.com/x", 10); err == nil {
		t.Fatal("expected invalid fetch payload error")
	}
	raw, _ = json.Marshal(map[string]any{"status": 200, "body": "%%%bad"})
	setState(string(raw), nil)
	if _, _, _, _, err := p.FetchInPage(ctx, "https://example.com/x", 10); err == nil || !strings.Contains(err.Error(), "fetch body") {
		t.Fatal("expected base64 error")
	}
	setState("", &cdpError{Code: -1, Message: "eval down"})
	if _, _, _, _, err := p.FetchInPage(ctx, "https://example.com/x", 10); err == nil {
		t.Fatal("expected eval error")
	}
}

func TestPageEvalFailuresWithBrokenPage(t *testing.T) {
	_, _, p, _ := newFakeCDPPage(t, func(req fakeCDPRequest) fakeCDPResult { return fakeCDPResult{} })
	// A response whose value is not an object breaks ContentState decoding.
	if _, _, _, err := p.ContentState(context.Background()); err == nil {
		t.Fatal("expected ContentState decode error for empty result")
	}
	// ID/CSS helper behavior should stay deterministic on malicious trees.
	if findCheckboxInTree(&domNode{NodeName: "DIV", Children: []*domNode{nil}}) != nil {
		t.Fatal("nil children should be ignored")
	}
	if got := findFrameCandidates(&domNode{NodeName: "DIV", ShadowRoots: []*domNode{nil}}); len(got) != 0 {
		t.Fatalf("nil shadow root should be ignored: %v", got)
	}
	// Screenshot error propagation and SetUserAgent error propagation.
	_, _, errPage, _ := newFakeCDPPage(t, func(req fakeCDPRequest) fakeCDPResult {
		return fakeCDPResult{Error: &cdpError{Code: -1, Message: "no page"}}
	})
	if _, err := errPage.Screenshot(context.Background()); err == nil {
		t.Fatal("expected screenshot error")
	}
	if err := errPage.SetUserAgent(context.Background(), "ua"); err == nil {
		t.Fatal("expected SetUserAgent error")
	}
	var _ = errors.New
}
