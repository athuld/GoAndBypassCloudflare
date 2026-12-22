package goandbypasscloudflare

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"strings"
	"sync"
	"time"
)

type domNode struct {
	NodeID          int        `json:"nodeId"`
	BackendNodeID   int        `json:"backendNodeId"`
	NodeType        int        `json:"nodeType"`
	NodeName        string     `json:"nodeName"`
	LocalName       string     `json:"localName"`
	Attributes      []string   `json:"attributes"`
	Children        []*domNode `json:"children"`
	ShadowRoots     []*domNode `json:"shadowRoots"`
	ShadowRootType  string     `json:"shadowRootType"`
	ContentDocument *domNode   `json:"contentDocument"`
	FrameID         string     `json:"frameId"`
}

func attrValue(n *domNode, name string) (string, bool) {
	for i := 0; i+1 < len(n.Attributes); i += 2 {
		if strings.EqualFold(n.Attributes[i], name) {
			return n.Attributes[i+1], true
		}
	}
	return "", false
}

type checkboxCandidate struct {
	node      *domNode
	sessionID string
	offsetX   float64
	offsetY   float64
	checked   bool
	disabled  bool
}

// Context is an isolated, disposable browser context with its own cookie jar.
type Context struct {
	browser *Browser
	id      string
	page    *Page
	closed  sync.Once
}

// OpenContext creates a browser context and an attached page inside it.
func OpenContext(b *Browser, proxyServer string) (*Context, error) {
	return openContext(context.Background(), b, proxyServer)
}

func openContext(parent context.Context, b *Browser, proxyServer string) (*Context, error) {
	ctx, cancel := context.WithTimeout(parent, 20*time.Second)
	defer cancel()
	params := map[string]any{"disposeOnDetach": true}
	if proxyServer != "" {
		params["proxyServer"] = proxyServer
	}
	var created struct {
		BrowserContextID string `json:"browserContextId"`
	}
	if err := b.conn.CallCtx(ctx, "", "Target.createBrowserContext", params, &created); err != nil {
		return nil, err
	}
	c := &Context{browser: b, id: created.BrowserContextID}
	var target struct {
		TargetID string `json:"targetId"`
	}
	if err := b.conn.CallCtx(ctx, "", "Target.createTarget", map[string]any{"url": "about:blank", "browserContextId": c.id}, &target); err != nil {
		c.disposeBestEffort()
		return nil, err
	}
	var attached struct {
		SessionID string `json:"sessionId"`
	}
	if err := b.conn.CallCtx(ctx, "", "Target.attachToTarget", map[string]any{"targetId": target.TargetID, "flatten": true}, &attached); err != nil {
		c.disposeBestEffort()
		return nil, err
	}
	p := &Page{browser: b, ctx: c, sessionID: attached.SessionID, targetID: target.TargetID}
	if err := p.init(ctx); err != nil {
		b.MarkDirty()
		c.disposeBestEffort()
		return nil, err
	}
	c.page = p
	return c, nil
}

func (c *Context) disposeBestEffort() {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	_ = c.browser.conn.CallCtx(ctx, "", "Target.disposeBrowserContext", map[string]any{"browserContextId": c.id}, nil)
}

// ID returns the CDP browser context id.
func (c *Context) ID() string { return c.id }

// Page returns the page attached to this context.
func (c *Context) Page() *Page { return c.page }

// SetCookies installs cookies for the given URL inside this context.
func (c *Context) SetCookies(cookies map[string]string, rawURL string) error {
	if len(cookies) == 0 {
		return nil
	}
	list := make([]map[string]any, 0, len(cookies))
	for name, value := range cookies {
		list = append(list, map[string]any{"name": name, "value": value, "url": rawURL})
	}
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	return c.browser.conn.CallCtx(ctx, "", "Storage.setCookies", map[string]any{"cookies": list, "browserContextId": c.id}, nil)
}

type contextCookie struct {
	Name     string  `json:"name"`
	Value    string  `json:"value"`
	Domain   string  `json:"domain"`
	Path     string  `json:"path"`
	Secure   bool    `json:"secure,omitempty"`
	HTTPOnly bool    `json:"httpOnly,omitempty"`
	SameSite string  `json:"sameSite,omitempty"`
	Expires  float64 `json:"expires,omitempty"`
}

// CookieInfo carries browser cookie metadata for FlareSolverr-compatible responses.
type CookieInfo struct {
	Name     string `json:"name"`
	Value    string `json:"value"`
	Domain   string `json:"domain"`
	Path     string `json:"path"`
	Secure   bool   `json:"secure"`
	HTTPOnly bool   `json:"httpOnly"`
	SameSite string `json:"sameSite,omitempty"`
	Expiry   int64  `json:"expiry,omitempty"`
}

func (c *Context) rawCookies() ([]contextCookie, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	var res struct {
		Cookies []contextCookie `json:"cookies"`
	}
	if err := c.browser.conn.CallCtx(ctx, "", "Storage.getCookies", map[string]any{"browserContextId": c.id}, &res); err != nil {
		return nil, err
	}
	return res.Cookies, nil
}

// GetCookies returns all cookies in this context as a name->value map.
func (c *Context) GetCookies() (map[string]string, error) {
	raw, err := c.rawCookies()
	if err != nil {
		return nil, err
	}
	out := make(map[string]string, len(raw))
	for _, ck := range raw {
		out[ck.Name] = ck.Value
	}
	return out, nil
}

// GetCookiesForURL returns cookies that apply to rawURL, choosing the most
// specific domain/path when the context holds same-named cookies for several
// origins (for example a Turnstile iframe's own cf_clearance).
func (c *Context) GetCookiesForURL(rawURL string) (map[string]string, error) {
	raw, err := c.rawCookies()
	if err != nil {
		return nil, err
	}
	parsed, err := url.Parse(rawURL)
	if err != nil || parsed.Hostname() == "" {
		out := make(map[string]string, len(raw))
		for _, ck := range raw {
			out[ck.Name] = ck.Value
		}
		return out, nil
	}
	host := strings.ToLower(parsed.Hostname())
	reqPath := parsed.EscapedPath()
	if reqPath == "" {
		reqPath = "/"
	}
	type best struct {
		value string
		score int
	}
	chosen := make(map[string]best, len(raw))
	for _, ck := range raw {
		domain := strings.ToLower(ck.Domain)
		hostOnly := !strings.HasPrefix(domain, ".")
		base := strings.TrimPrefix(domain, ".")
		if hostOnly {
			if host != base {
				continue
			}
		} else if host != base && !strings.HasSuffix(host, "."+base) {
			continue
		}
		ckPath := ck.Path
		if ckPath == "" {
			ckPath = "/"
		}
		if reqPath != ckPath && !strings.HasPrefix(reqPath, strings.TrimSuffix(ckPath, "/")+"/") {
			continue
		}
		score := len(base)*2 + len(ckPath)
		if hostOnly {
			score += 1000
		}
		if prev, ok := chosen[ck.Name]; !ok || score > prev.score {
			chosen[ck.Name] = best{value: ck.Value, score: score}
		}
	}
	out := make(map[string]string, len(chosen))
	for name, ck := range chosen {
		out[name] = ck.value
	}
	return out, nil
}

// Dispose clears cookies, destroys the context and verifies it is gone. Any
// failure marks the underlying browser dirty so the pool replaces it.
func (c *Context) Dispose() {
	if c == nil {
		return
	}
	c.closed.Do(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		conn := c.browser.conn
		clean := true
		if err := conn.CallCtx(ctx, "", "Storage.clearCookies", map[string]any{"browserContextId": c.id}, nil); err != nil {
			clean = false
		}
		if err := conn.CallCtx(ctx, "", "Target.disposeBrowserContext", map[string]any{"browserContextId": c.id}, nil); err != nil {
			clean = false
		}
		var res struct {
			BrowserContextIDs []string `json:"browserContextIds"`
		}
		if err := conn.CallCtx(ctx, "", "Target.getBrowserContexts", nil, &res); err != nil {
			clean = false
		} else {
			for _, id := range res.BrowserContextIDs {
				if id == c.id {
					clean = false
				}
			}
		}
		if !clean {
			c.browser.MarkDirty()
		}
	})
}

// Page is a single tab driven over CDP.
type Page struct {
	browser   *Browser
	ctx       *Context
	sessionID string
	targetID  string
	fetchMu   sync.Mutex
}

func (p *Page) init(ctx context.Context) error {
	if err := p.browser.conn.CallCtx(ctx, p.sessionID, "Page.enable", nil, nil); err != nil {
		return err
	}
	if err := p.browser.conn.CallCtx(ctx, p.sessionID, "Runtime.enable", nil, nil); err != nil {
		return err
	}
	return nil
}

func (p *Page) call(ctx context.Context, method string, params any, out any) error {
	return p.browser.conn.CallCtx(ctx, p.sessionID, method, params, out)
}

// Eval evaluates JS in the page and returns the raw value.
func (p *Page) Eval(ctx context.Context, expression string) (json.RawMessage, error) {
	if p.browser.kind == browserKindCamoufox && p.browser.bridge != nil {
		return p.browser.bridge.evalIsolated(ctx, p.targetID, expression)
	}
	var res struct {
		Result struct {
			Value json.RawMessage `json:"value"`
			Type  string          `json:"type"`
		} `json:"result"`
		ExceptionDetails *struct {
			Text string `json:"text"`
		} `json:"exceptionDetails"`
	}
	err := p.call(ctx, "Runtime.evaluate", map[string]any{
		"expression": expression, "returnByValue": true, "awaitPromise": true, "userGesture": true,
	}, &res)
	if err != nil {
		return nil, err
	}
	if res.ExceptionDetails != nil {
		return nil, fmt.Errorf("JS exception: %s", res.ExceptionDetails.Text)
	}
	return res.Result.Value, nil
}

func rawJSONString(raw json.RawMessage) (string, error) {
	var s string
	if len(raw) == 0 || string(raw) == "null" {
		return "", nil
	}
	if err := json.Unmarshal(raw, &s); err != nil {
		return "", err
	}
	return s, nil
}

// EvalString returns the string value of a JS expression.
func (p *Page) EvalString(ctx context.Context, expression string) (string, error) {
	raw, err := p.Eval(ctx, expression)
	if err != nil {
		return "", err
	}
	return rawJSONString(raw)
}

// EvalMainWorld evaluates an expression in the page's real global for Camoufox;
// Chromium uses its regular evaluation path.
func (p *Page) EvalMainWorld(ctx context.Context, expression string) (json.RawMessage, error) {
	if p.browser.kind == browserKindCamoufox && p.browser.bridge != nil {
		return p.browser.bridge.evalMainWorld(ctx, p.targetID, expression)
	}
	return p.Eval(ctx, expression)
}

// SetUserAgent overrides the page user agent (used when a context has none).
func (p *Page) SetUserAgent(ctx context.Context, ua string) error {
	return p.call(ctx, "Emulation.setUserAgentOverride", map[string]any{"userAgent": ua}, nil)
}

// WaitDocLoaded waits until document.readyState is complete (or interactive for frames).
func (p *Page) WaitDocLoaded(ctx context.Context) {
	for {
		state, err := p.EvalString(ctx, "document.readyState")
		if err == nil && (state == "complete" || state == "interactive") {
			return
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(100 * time.Millisecond):
		}
	}
}

// Navigate performs a full-load navigation and waits for the page to settle.
func (p *Page) Navigate(ctx context.Context, rawURL string, timeout time.Duration) error {
	navCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	load, unsub := p.browser.conn.subscribe(p.sessionID, "Page.loadEventFired")
	defer unsub()
	lifecycle, unsubLifecycle := p.browser.conn.subscribe(p.sessionID, "Page.lifecycleEvent")
	defer unsubLifecycle()
	var res struct {
		ErrorText string `json:"errorText"`
		LoaderID  string `json:"loaderId"`
		FrameID   string `json:"frameId"`
	}
	if err := p.call(navCtx, "Page.navigate", map[string]any{"url": rawURL}, &res); err != nil {
		return err
	}
	if res.ErrorText != "" {
		return fmt.Errorf("navigation failed: %s", res.ErrorText)
	}
	if strings.HasPrefix(strings.ToLower(strings.TrimSpace(rawURL)), "data:") {
		// Inline data documents can finish without a matching network loader ID
		// or lifecycle load event (for example the auto-submitting POST form).
		return nil
	}
	if p.browser.kind == browserKindCamoufox && res.LoaderID != "" {
		// Camoufox can emit the initial about:blank load after this
		// subscription. Wait for a load/DOMContentLoaded event for this
		// navigation, but do not block on slow subresources forever: after a
		// short grace period the caller (challenge solver) can inspect the DOM.
		grace := time.NewTimer(5 * time.Second)
		defer grace.Stop()
		for {
			select {
			case raw := <-lifecycle.ch:
				var ev struct {
					Name     string `json:"name"`
					LoaderID string `json:"loaderId"`
					FrameID  string `json:"frameId"`
				}
				if json.Unmarshal(raw, &ev) != nil {
					continue
				}
				if ev.LoaderID == res.LoaderID && (ev.Name == "load" || ev.Name == "DOMContentLoaded") {
					return nil
				}
				if ev.Name == "load" && res.FrameID != "" && ev.FrameID == res.FrameID {
					return nil
				}
			case <-grace.C:
				return nil
			case <-lifecycle.done:
				return errors.New("CDP connection closed during navigation")
			case <-navCtx.Done():
				return fmt.Errorf("navigation timed out after %s", timeout)
			}
		}
	}
	if p.browser.kind == browserKindCamoufox {
		grace := time.NewTimer(5 * time.Second)
		defer grace.Stop()
		select {
		case <-load.ch:
		case <-grace.C:
		case <-load.done:
			return errors.New("CDP connection closed during navigation")
		case <-navCtx.Done():
			return fmt.Errorf("navigation timed out after %s", timeout)
		}
		return nil
	}
	select {
	case <-load.ch:
	case <-load.done:
		return errors.New("CDP connection closed during navigation")
	case <-navCtx.Done():
		return fmt.Errorf("navigation timed out after %s", timeout)
	}
	return nil
}

// URL returns the current page URL.
func (p *Page) URL(ctx context.Context) (string, error) {
	return p.EvalString(ctx, "location.href")
}

// ContentState returns the title, document markup and navigation status in a
// single evaluation. Challenge polling uses it to avoid three round-trips per
// poll while a page is actively solving.
func (p *Page) ContentState(ctx context.Context) (title, html string, status int, err error) {
	raw, err := p.Eval(ctx, `(()=>{const e=performance.getEntriesByType('navigation')[0];return {title:document.title,html:document.documentElement?document.documentElement.outerHTML:'',status:e&&e.responseStatus?e.responseStatus:0}})()`)
	if err != nil {
		return "", "", 0, err
	}
	var state struct {
		Title  string `json:"title"`
		HTML   string `json:"html"`
		Status int    `json:"status"`
	}
	if err := json.Unmarshal(raw, &state); err != nil {
		return "", "", 0, err
	}
	return state.Title, state.HTML, state.Status, nil
}

// Title returns the current document title.
func (p *Page) Title(ctx context.Context) (string, error) {
	return p.EvalString(ctx, "document.title")
}

// HTML returns the current document markup.
func (p *Page) HTML(ctx context.Context) (string, error) {
	return p.EvalString(ctx, "document.documentElement ? document.documentElement.outerHTML : ''")
}

// NavigationStatus returns the HTTP status of the current navigation (0 if unknown).
func (p *Page) NavigationStatus(ctx context.Context) int {
	raw, err := p.Eval(ctx, "(()=>{const e=performance.getEntriesByType('navigation')[0];return e&&e.responseStatus?e.responseStatus:0})()")
	if err != nil {
		return 0
	}
	var n int
	if json.Unmarshal(raw, &n) != nil {
		return 0
	}
	return n
}

// StableHTML waits for the DOM to stop changing length for cfg.HTMLSettleRounds polls.
func (p *Page) StableHTML(ctx context.Context, cfg Config) (string, error) {
	waitCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
	p.WaitDocLoaded(waitCtx)
	cancel()
	html, err := p.HTML(ctx)
	if err != nil {
		return "", err
	}
	if cfg.HTMLSettleRounds <= 0 || cfg.HTMLSettlePoll <= 0 || cfg.HTMLSettleMax <= 0 {
		return html, nil
	}
	deadline := time.Now().Add(cfg.HTMLSettleMax)
	stable := 0
	for stable < cfg.HTMLSettleRounds && time.Now().Before(deadline) {
		select {
		case <-ctx.Done():
			return html, nil
		case <-time.After(cfg.HTMLSettlePoll):
		}
		cur, err := p.HTML(ctx)
		if err != nil {
			break
		}
		if len(cur) == len(html) {
			stable++
		} else {
			stable = 0
		}
		html = cur
	}
	return html, nil
}

// findCheckboxInTree walks pierced documents, shadow roots and nested frames.
func findCheckboxInTree(root *domNode) *domNode {
	if root == nil {
		return nil
	}
	stack := []*domNode{root}
	for len(stack) > 0 {
		n := stack[len(stack)-1]
		stack = stack[:len(stack)-1]
		if n == nil {
			continue
		}
		name := strings.ToUpper(n.NodeName)
		if name == "" && n.LocalName != "" {
			name = strings.ToUpper(n.LocalName)
		}
		if name == "INPUT" {
			if t, ok := attrValue(n, "type"); ok && strings.EqualFold(t, "checkbox") {
				return n
			}
		}
		if n.ContentDocument != nil {
			stack = append(stack, n.ContentDocument)
		}
		for i := len(n.ShadowRoots) - 1; i >= 0; i-- {
			sr := n.ShadowRoots[i]
			if sr == nil || strings.EqualFold(sr.ShadowRootType, "user-agent") {
				continue
			}
			stack = append(stack, sr)
		}
		for i := len(n.Children) - 1; i >= 0; i-- {
			stack = append(stack, n.Children[i])
		}
	}
	return nil
}

func findFrameCandidates(root *domNode) []*domNode {
	if root == nil {
		return nil
	}
	var out []*domNode
	stack := []*domNode{root}
	for len(stack) > 0 {
		n := stack[len(stack)-1]
		stack = stack[:len(stack)-1]
		if n == nil {
			continue
		}
		name := strings.ToUpper(n.NodeName)
		if name == "" {
			name = strings.ToUpper(n.LocalName)
		}
		if name == "IFRAME" {
			out = append(out, n)
		}
		if n.ContentDocument != nil {
			stack = append(stack, n.ContentDocument)
		}
		for i := len(n.ShadowRoots) - 1; i >= 0; i-- {
			sr := n.ShadowRoots[i]
			if sr != nil && !strings.EqualFold(sr.ShadowRootType, "user-agent") {
				stack = append(stack, sr)
			}
		}
		for i := len(n.Children) - 1; i >= 0; i-- {
			stack = append(stack, n.Children[i])
		}
	}
	return out
}

// attachFrame attaches to an out-of-process iframe and returns its flattened session.
func (p *Page) attachFrame(ctx context.Context, frameID string) (string, error) {
	if frameID == "" {
		return "", errors.New("empty frame id")
	}
	// Attaching to an out-of-process iframe only works after Chromium refreshes
	// its target list for the browser process (notably for incognito contexts).
	_ = p.browser.conn.CallCtx(ctx, "", "Target.getTargets", nil, nil)
	var res struct {
		SessionID string `json:"sessionId"`
	}
	if err := p.browser.conn.CallCtx(ctx, "", "Target.attachToTarget", map[string]any{"targetId": frameID, "flatten": true}, &res); err != nil {
		return "", err
	}
	if res.SessionID == "" {
		return "", errors.New("no frame session")
	}
	return res.SessionID, nil
}

func (p *Page) detachFrame(session string) {
	if session == "" || session == p.sessionID {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	_ = p.browser.conn.CallCtx(ctx, "", "Target.detachFromTarget", map[string]any{"sessionId": session}, nil)
}

func (p *Page) getDocument(ctx context.Context, session string) (*domNode, error) {
	var res struct {
		Root *domNode `json:"root"`
	}
	if err := p.browser.conn.CallCtx(ctx, session, "DOM.getDocument", map[string]any{"depth": -1, "pierce": true}, &res); err != nil {
		return nil, err
	}
	return res.Root, nil
}

func toCandidate(n *domNode, session string, offsetX, offsetY float64) *checkboxCandidate {
	c := &checkboxCandidate{node: n, sessionID: session, offsetX: offsetX, offsetY: offsetY}
	if v, ok := attrValue(n, "aria-checked"); ok && strings.EqualFold(v, "true") {
		c.checked = true
	}
	if _, ok := attrValue(n, "disabled"); ok {
		c.disabled = true
	}
	if v, ok := attrValue(n, "checked"); ok && strings.EqualFold(v, "checked") {
		c.checked = true
	}
	return c
}

func (p *Page) nodeContentOrigin(ctx context.Context, session string, backendNodeID int) (float64, float64, bool) {
	if backendNodeID == 0 {
		return 0, 0, false
	}
	var box struct {
		Model struct {
			Content []float64 `json:"content"`
		} `json:"model"`
	}
	if err := p.browser.conn.CallCtx(ctx, session, "DOM.getBoxModel", map[string]any{"backendNodeId": backendNodeID}, &box); err != nil || len(box.Model.Content) != 8 {
		return 0, 0, false
	}
	return box.Model.Content[0], box.Model.Content[1], true
}

func (p *Page) findCheckboxAt(ctx context.Context, session string, root *domNode, depth int, attached *[]string, offsetX, offsetY float64) *checkboxCandidate {
	if n := findCheckboxInTree(root); n != nil {
		return toCandidate(n, session, offsetX, offsetY)
	}
	if depth >= 5 {
		return nil
	}
	for _, frame := range findFrameCandidates(root) {
		if frame.ContentDocument != nil {
			continue
		}
		frameID := frame.FrameID
		if frameID == "" && frame.BackendNodeID != 0 {
			var desc struct {
				Node struct {
					FrameID string `json:"frameId"`
				} `json:"node"`
			}
			if err := p.browser.conn.CallCtx(ctx, session, "DOM.describeNode", map[string]any{"backendNodeId": frame.BackendNodeID, "depth": 1}, &desc); err == nil {
				frameID = desc.Node.FrameID
			}
		}
		if frameID == "" {
			continue
		}
		fx, fy, ok := p.nodeContentOrigin(ctx, session, frame.BackendNodeID)
		if !ok {
			continue
		}
		frameSession, err := p.attachFrame(ctx, frameID)
		if err != nil {
			continue
		}
		*attached = append(*attached, frameSession)
		doc, err := p.getDocument(ctx, frameSession)
		if err != nil {
			continue
		}
		if c := p.findCheckboxAt(ctx, frameSession, doc, depth+1, attached, offsetX+fx, offsetY+fy); c != nil {
			return c
		}
	}
	return nil
}

// FindTurnstileCheckbox walks the main document, shadow roots and same-origin
// iframes, then crosses into out-of-process iframes up to five levels deep.
func (p *Page) FindTurnstileCheckbox(ctx context.Context, session string, depth int, attached *[]string) *checkboxCandidate {
	if session == "" {
		session = p.sessionID
	}
	doc, err := p.getDocument(ctx, session)
	if err != nil {
		return nil
	}
	return p.findCheckboxAt(ctx, session, doc, depth, attached, 0, 0)
}

func (p *Page) clickCandidate(ctx context.Context, c *checkboxCandidate) bool {
	if c == nil {
		return false
	}
	if c.checked || c.disabled {
		return true
	}
	var box struct {
		Model struct {
			Content []float64 `json:"content"`
		} `json:"model"`
	}
	if err := p.browser.conn.CallCtx(ctx, c.sessionID, "DOM.getBoxModel", map[string]any{"backendNodeId": c.node.BackendNodeID}, &box); err == nil && len(box.Model.Content) == 8 {
		x := c.offsetX + (box.Model.Content[0]+box.Model.Content[4])/2
		y := c.offsetY + (box.Model.Content[1]+box.Model.Content[5])/2
		_ = p.call(ctx, "Input.dispatchMouseEvent", map[string]any{"type": "mouseMoved", "x": x, "y": y}, nil)
		_ = p.call(ctx, "Input.dispatchMouseEvent", map[string]any{"type": "mousePressed", "x": x, "y": y, "button": "left", "clickCount": 1}, nil)
		_ = p.call(ctx, "Input.dispatchMouseEvent", map[string]any{"type": "mouseReleased", "x": x, "y": y, "button": "left", "clickCount": 1}, nil)
		return true
	}
	conn := p.browser.conn
	var resolved struct {
		Object struct {
			ObjectID string `json:"objectId"`
		} `json:"object"`
	}
	if err := conn.CallCtx(ctx, c.sessionID, "DOM.resolveNode", map[string]any{"nodeId": c.node.NodeID}, &resolved); err == nil && resolved.Object.ObjectID != "" {
		var out struct {
			ExceptionDetails *struct{} `json:"exceptionDetails"`
		}
		callParams := map[string]any{
			"objectId":            resolved.Object.ObjectID,
			"functionDeclaration": "function(){this.click();}",
			"returnByValue":       true,
			"userGesture":         true,
		}
		if err := conn.CallCtx(ctx, c.sessionID, "Runtime.callFunctionOn", callParams, &out); err == nil && out.ExceptionDetails == nil {
			return true
		}
	}
	return false
}

func (p *Page) ClickTurnstile(ctx context.Context) bool {
	if p.browser.kind == browserKindCamoufox && p.browser.bridge != nil {
		return p.browser.bridge.clickTurnstile(ctx, p.targetID)
	}
	attached := []string{}
	defer func() {
		for _, s := range attached {
			p.detachFrame(s)
		}
	}()
	cand := p.FindTurnstileCheckbox(ctx, p.sessionID, 0, &attached)
	if cand == nil {
		return false
	}
	return p.clickCandidate(ctx, cand)
}

// FetchInPage fetches a URL with the page's cookies and returns status, content type, final URL and body.
func (p *Page) FetchInPage(ctx context.Context, rawURL string, maxBytes int64) (int, string, string, []byte, error) {
	u, _ := json.Marshal(rawURL)
	expr := fmt.Sprintf(`(async()=>{
		try {
			const r = await fetch(%s, {credentials:'include', redirect:'follow'});
			const blob = await r.blob();
			if (blob.size > %d) return JSON.stringify({error:'too large', size:blob.size});
			const dataUrl = await new Promise((res, rej) => {
				const fr = new FileReader();
				fr.onload = () => res(String(fr.result));
				fr.onerror = () => rej(fr.error || new Error('file reader failed'));
				fr.readAsDataURL(blob);
			});
			const comma = dataUrl.indexOf(',');
			const body = comma >= 0 ? dataUrl.slice(comma + 1) : '';
			return JSON.stringify({status:r.status, type:r.headers.get('content-type') || '', url:r.url, body});
		} catch (e) { return JSON.stringify({error:String(e)}); }
	})()`, u, maxBytes)
	raw, err := p.Eval(ctx, expr)
	if err != nil {
		return 0, "", "", nil, err
	}
	var s string
	if err := json.Unmarshal(raw, &s); err != nil {
		return 0, "", "", nil, fmt.Errorf("fetch result: %w", err)
	}
	var res struct {
		Status int    `json:"status"`
		Type   string `json:"type"`
		URL    string `json:"url"`
		Body   string `json:"body"`
		Error  string `json:"error"`
		Size   int64  `json:"size"`
	}
	if err := json.Unmarshal([]byte(s), &res); err != nil {
		return 0, "", "", nil, fmt.Errorf("fetch result: %w", err)
	}
	if res.Error != "" {
		if res.Error == "too large" {
			return 0, "", "", nil, fmt.Errorf("fetch failed: too large (%d bytes)", res.Size)
		}
		return 0, "", "", nil, fmt.Errorf("fetch failed: %s", res.Error)
	}
	body, err := base64.StdEncoding.DecodeString(res.Body)
	if err != nil {
		return 0, "", "", nil, fmt.Errorf("fetch body: %w", err)
	}
	ct := res.Type
	if ct == "" {
		ct = "application/octet-stream"
	}
	return res.Status, ct, res.URL, body, nil
}

func cookieMatchesTarget(c contextCookie, host, reqPath string) (bool, int) {
	domain := strings.ToLower(c.Domain)
	if domain == "" {
		return false, 0
	}
	hostOnly := !strings.HasPrefix(domain, ".")
	base := strings.TrimPrefix(domain, ".")
	if hostOnly {
		if host != base {
			return false, 0
		}
	} else if host != base && !strings.HasSuffix(host, "."+base) {
		return false, 0
	}
	cp := c.Path
	if cp == "" {
		cp = "/"
	}
	if cp != "/" && !strings.HasPrefix(reqPath, cp) {
		return false, 0
	}
	score := len(base)*2 + len(cp)
	if hostOnly {
		score += 1000
	}
	return true, score
}

func cookieInfoFromContext(c contextCookie) CookieInfo {
	var expiry int64
	if c.Expires > 0 {
		expiry = int64(c.Expires)
	}
	return CookieInfo{
		Name: c.Name, Value: c.Value, Domain: c.Domain, Path: c.Path,
		Secure: c.Secure, HTTPOnly: c.HTTPOnly, SameSite: c.SameSite, Expiry: expiry,
	}
}

// CookieDetails returns browser cookies matching rawURL with full metadata.
func (c *Context) CookieDetails(rawURL string) ([]CookieInfo, error) {
	raw, err := c.rawCookies()
	if err != nil {
		return nil, err
	}
	u, err := url.Parse(rawURL)
	if err != nil {
		return []CookieInfo{}, nil
	}
	host := strings.ToLower(u.Hostname())
	reqPath := u.EscapedPath()
	if reqPath == "" {
		reqPath = "/"
	}
	best := map[string]int{}
	chosen := map[string]contextCookie{}
	for _, ck := range raw {
		ok, score := cookieMatchesTarget(ck, host, reqPath)
		if !ok {
			continue
		}
		if cur, exists := best[ck.Name]; !exists || score > cur {
			best[ck.Name] = score
			chosen[ck.Name] = ck
		}
	}
	out := make([]CookieInfo, 0, len(chosen))
	for _, ck := range chosen {
		out = append(out, cookieInfoFromContext(ck))
	}
	return out, nil
}

// AllCookieDetails returns every cookie currently stored in the context.
func (c *Context) AllCookieDetails() ([]CookieInfo, error) {
	raw, err := c.rawCookies()
	if err != nil {
		return nil, err
	}
	out := make([]CookieInfo, 0, len(raw))
	for _, ck := range raw {
		out = append(out, cookieInfoFromContext(ck))
	}
	return out, nil
}

// SetCookieDetails installs cookies with full browser metadata.
func (c *Context) SetCookieDetails(rawURL string, cookies []CookieInfo) error {
	if len(cookies) == 0 {
		return nil
	}
	list := make([]map[string]any, 0, len(cookies))
	for _, ck := range cookies {
		if ck.Name == "" {
			continue
		}
		item := map[string]any{"name": ck.Name, "value": ck.Value}
		if ck.Domain != "" {
			item["domain"] = ck.Domain
			path := ck.Path
			if path == "" {
				path = "/"
			}
			item["path"] = path
		} else {
			item["url"] = rawURL
		}
		if ck.Secure {
			item["secure"] = true
		}
		if ck.HTTPOnly {
			item["httpOnly"] = true
		}
		if ck.SameSite != "" {
			item["sameSite"] = ck.SameSite
		}
		if ck.Expiry > 0 {
			item["expires"] = float64(ck.Expiry)
		}
		list = append(list, item)
	}
	if len(list) == 0 {
		return nil
	}
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	return c.browser.conn.CallCtx(ctx, "", "Storage.setCookies", map[string]any{
		"cookies":          list,
		"browserContextId": c.id,
	}, nil)
}

// Screenshot captures a PNG screenshot of the current page as base64.
func (p *Page) Screenshot(ctx context.Context) (string, error) {
	var out struct {
		Data string `json:"data"`
	}
	if err := p.call(ctx, "Page.captureScreenshot", map[string]any{"format": "png"}, &out); err != nil {
		return "", err
	}
	return out.Data, nil
}
