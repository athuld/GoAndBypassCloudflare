package goandbypasscloudflare

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/VulpineOS/foxbridge/pkg/backend"
	"github.com/VulpineOS/foxbridge/pkg/bridge"
	"github.com/VulpineOS/foxbridge/pkg/cdp"
	"github.com/VulpineOS/foxbridge/pkg/firefox"
)

// camoufoxBridge owns one Camoufox process and exposes an embedded CDP endpoint
// backed by Firefox's Juggler protocol.
type camoufoxBridge struct {
	proc     *firefox.Process
	backend  backend.Backend
	server   *cdp.Server
	sessions *cdp.SessionManager
	bridge   *bridge.Bridge
	port     int
	profile  string

	mu       sync.Mutex
	contexts map[string]struct{}

	eventMu       sync.Mutex
	targetSession map[string]string
	mainFrames    map[string]string
	execContexts  map[string][]camoExecContext

	stopOnce sync.Once
}

type camoExecContext struct {
	id      string
	frameID string
}

var camouEnvMu sync.Mutex

type foxbridgeLogFilter struct {
	prev io.Writer
}

func (w *foxbridgeLogFilter) Write(p []byte) (int, error) {
	line := string(p)
	for _, marker := range []string{
		"[event]", "[broadcast]", "[cdp-in]", "[target]", "[page]", "[runtime]",
		"[juggler]", "[record]", "foxbridge CDP server listening", "failed to send CDP response",
		"events: ", "failed to parse",
	} {
		if strings.Contains(line, marker) {
			return len(p), nil
		}
	}
	return w.prev.Write(p)
}

var foxbridgeLogOnce sync.Once

// foxbridge logs protocol traffic through the standard logger; filter those
// lines so the service keeps structured slog output.
func silenceFoxbridgeLogs() {
	foxbridgeLogOnce.Do(func() {
		log.SetOutput(&foxbridgeLogFilter{prev: log.Writer()})
	})
}

// ensureCamouMainWorld enables Camoufox's opt-in main-world evaluation so the
// Turnstile widget page and its callbacks run in the page's real global, and
// pins a consistent screen/window geometry so headless challenges can render.
func ensureCamouMainWorld() {
	camouEnvMu.Lock()
	defer camouEnvMu.Unlock()
	base := defaultCamoufoxConfig()
	if raw := strings.TrimSpace(os.Getenv("CAMOU_CONFIG")); raw != "" {
		override := map[string]any{}
		if json.Unmarshal([]byte(raw), &override) == nil {
			for k, v := range override {
				base[k] = v
			}
		}
	}
	if raw := strings.TrimSpace(os.Getenv("CAMOU_CONFIG_1")); raw != "" {
		override := map[string]any{}
		if json.Unmarshal([]byte(raw), &override) == nil {
			for k, v := range override {
				base[k] = v
			}
		}
	}
	base["allowMainWorld"] = true
	base["forceScopeAccess"] = true
	defaults := map[string]any{
		"screen.width":       1920,
		"screen.height":      1080,
		"screen.availWidth":  1920,
		"screen.availHeight": 1080,
		"screen.colorDepth":  24,
		"screen.pixelDepth":  24,
		"window.outerWidth":  1920,
		"window.outerHeight": 1080,
		"window.screenX":     0,
		"window.screenY":     0,
	}
	for k, v := range defaults {
		if _, ok := base[k]; !ok {
			base[k] = v
		}
	}
	if raw, err := json.Marshal(base); err == nil {
		_ = os.Setenv("CAMOU_CONFIG", string(raw))
		_ = os.Setenv("CAMOU_CONFIG_1", string(raw))
	}
}

func freeTCPPort() (int, error) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return 0, err
	}
	defer ln.Close()
	return ln.Addr().(*net.TCPAddr).Port, nil
}

// writeCamoufoxStartupPrefs applies prefs that Gecko reads during startup
// before Juggler's Browser.enable can take effect. The cross-origin opener
// pref keeps challenge iframes accessible to the page-level checkbox finder.
// CAMOU_PREFS / CAMOU_PREFS_1 JSON objects, as produced by the Camoufox
// launcher, are applied first so custom fingerprint prefs are preserved.
func writeCamoufoxStartupPrefs(profile string) error {
	if profile == "" {
		return nil
	}
	prefs := defaultCamoufoxPrefs()
	for _, name := range []string{"CAMOU_PREFS", "CAMOU_PREFS_1"} {
		raw := strings.TrimSpace(os.Getenv(name))
		if raw == "" {
			continue
		}
		parsed := map[string]any{}
		if json.Unmarshal([]byte(raw), &parsed) != nil {
			continue
		}
		for k, v := range parsed {
			prefs[k] = v
		}
	}
	prefs["browser.tabs.remote.useCrossOriginOpenerPolicy"] = false
	prefs["dom.ipc.processCount"] = 1
	prefs["dom.ipc.contentProcessCount"] = 1
	prefs["dom.ipc.processPrelaunch"] = false
	prefs["media.peerconnection.enabled"] = false
	prefs["permissions.default.geo"] = 1
	prefs["permissions.default.image"] = 1
	prefs["webgl.force-enabled"] = true
	prefs["webgl.enable-webgl2"] = true
	names := make([]string, 0, len(prefs))
	for k := range prefs {
		names = append(names, k)
	}
	sort.Strings(names)
	var b strings.Builder
	for _, k := range names {
		raw, err := json.Marshal(prefs[k])
		if err != nil {
			continue
		}
		fmt.Fprintf(&b, "user_pref(%q, %s);\n", k, raw)
	}
	// Camoufox's camoufox.cfg applies CAMOU_PREFS_* at startup, before Gecko's
	// profile/user.js handling. Pass the same merged prefs through both paths
	// so startup-sensitive prefs (process counts, telemetry, proxy) take effect
	// early instead of racing browser initialization.
	if encoded, err := json.Marshal(prefs); err == nil {
		camouEnvMu.Lock()
		for i := 2; i <= 16; i++ {
			key := fmt.Sprintf("CAMOU_PREFS_%d", i)
			if os.Getenv(key) == "" {
				break
			}
			_ = os.Unsetenv(key)
		}
		chunkSize := 32767
		for i, chunk := range chunkString(string(encoded), chunkSize) {
			_ = os.Setenv(fmt.Sprintf("CAMOU_PREFS_%d", i+1), chunk)
		}
		camouEnvMu.Unlock()
	}
	return os.WriteFile(filepath.Join(profile, "user.js"), []byte(b.String()), 0o600)
}

// chunkString splits ASCII JSON across environment variables without splitting
// multi-byte UTF-8 sequences. Pref JSON is ASCII-escaped or small enough for one chunk.
func chunkString(value string, size int) []string {
	if size <= 0 || len(value) <= size {
		return []string{value}
	}
	var out []string
	for len(value) > size {
		cut := size
		for cut > 0 && value[cut]&0xc0 == 0x80 {
			cut--
		}
		if cut == 0 {
			cut = size
		}
		out = append(out, value[:cut])
		value = value[cut:]
	}
	if value != "" {
		out = append(out, value)
	}
	return out
}

func startCamoufoxBridge(ctx context.Context, bin, profile string, cfg Config) (*camoufoxBridge, string, error) {
	if err := ctx.Err(); err != nil {
		return nil, "", err
	}
	port, err := freeTCPPort()
	if err != nil {
		return nil, "", fmt.Errorf("allocate camoufox bridge port: %w", err)
	}
	ensureCamouMainWorld()
	ensureCamoufoxFontConfig(bin)
	if err := writeCamoufoxStartupPrefs(profile); err != nil {
		return nil, "", fmt.Errorf("write camoufox startup prefs: %w", err)
	}
	silenceFoxbridgeLogs()
	proc := firefox.New()
	if err := proc.Start(firefox.Config{
		BinaryPath: bin,
		Headless:   true,
		ProfileDir: profile,
	}); err != nil {
		return nil, "", fmt.Errorf("start camoufox: %w", err)
	}
	be := proc.Client()
	if be == nil {
		_ = proc.Stop()
		return nil, "", errors.New("camoufox juggler client unavailable")
	}

	state := &camoufoxBridge{
		proc:          proc,
		backend:       be,
		port:          port,
		profile:       profile,
		contexts:      map[string]struct{}{},
		targetSession: map[string]string{},
		mainFrames:    map[string]string{},
		execContexts:  map[string][]camoExecContext{},
	}
	state.installEventTracking(be)
	sessions := cdp.NewSessionManager()
	var br *bridge.Bridge
	server := cdp.NewServer(port, func(conn *cdp.Connection, msg *cdp.Message) {
		if state.handleExtension(conn, msg) {
			return
		}
		br.HandleMessage(conn, msg)
	}, sessions)
	state.sessions = sessions
	state.server = server
	br = bridge.New(be, sessions, server, false)
	state.bridge = br
	br.SetupEventSubscriptions()

	locale := cfg.Locale
	if locale == "" {
		locale = "en-US"
	}
	enableParams, _ := json.Marshal(map[string]any{
		"attachToDefaultContext": true,
		"userPrefs": []map[string]any{
			{"name": "intl.accept_languages", "value": strings.Replace(AcceptLanguage(locale), ";q=0.9", "", 1)},
			{"name": "network.proxy.no_proxies_on", "value": ""},
			{"name": "network.proxy.allow_hijacking_localhost", "value": true},
			{"name": "network.proxy.failover_direct", "value": false},
			{"name": "network.proxy.socks_remote_dns", "value": true},
			{"name": "media.peerconnection.ice.proxy_only_if_behind_proxy", "value": true},
		},
	})
	if _, err := callCamoufoxEnable(ctx, be, browserStartupTimeout(cfg), enableParams); err != nil {
		abortCamoufoxStart(proc, be)
		return nil, "", fmt.Errorf("enable camoufox browser domain: %w", err)
	}

	serveErr := make(chan error, 1)
	go func() { serveErr <- server.Start() }()
	addr := fmt.Sprintf("127.0.0.1:%d", port)
	if err := waitTCP(addr, 10*time.Second); err != nil {
		// If the listener failed immediately, Surface that error instead of a generic timeout.
		select {
		case serr := <-serveErr:
			if serr != nil {
				err = serr
			}
		default:
		}
		state.Stop()
		return nil, "", fmt.Errorf("camoufox bridge did not start: %w", err)
	}
	return state, server.BrowserWSURL(), nil
}

type contextBackend interface {
	CallWithContext(ctx context.Context, sessionID, method string, params json.RawMessage) (json.RawMessage, error)
}

func callCamoufoxEnable(ctx context.Context, be backend.Backend, timeout time.Duration, params json.RawMessage) (json.RawMessage, error) {
	callCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	if caller, ok := be.(contextBackend); ok {
		return caller.CallWithContext(callCtx, "", "Browser.enable", params)
	}
	return be.Call("", "Browser.enable", params)
}

func abortCamoufoxStart(proc *firefox.Process, be backend.Backend) {
	_ = be.Close()
	if proc == nil {
		return
	}
	if pid := proc.PID(); pid > 0 {
		terminateProcessTree(pid)
	}
	_ = proc.Stop()
}

func terminateProcessTree(pid int) {
	if pid <= 1 {
		return
	}
	children := processChildren()
	stack := []int{pid}
	var order []int
	for len(stack) > 0 {
		cur := stack[len(stack)-1]
		stack = stack[:len(stack)-1]
		order = append(order, cur)
		stack = append(stack, children[cur]...)
	}
	for i := len(order) - 1; i >= 0; i-- {
		_ = terminateProcess(order[i])
	}
}

func (c *camoufoxBridge) installEventTracking(be backend.Backend) {
	be.Subscribe("Browser.attachedToTarget", func(_ string, params json.RawMessage) {
		var ev struct {
			SessionID  string `json:"sessionId"`
			TargetInfo struct {
				TargetID string `json:"targetId"`
			} `json:"targetInfo"`
		}
		if json.Unmarshal(params, &ev) != nil || ev.TargetInfo.TargetID == "" {
			return
		}
		c.eventMu.Lock()
		c.targetSession[ev.TargetInfo.TargetID] = ev.SessionID
		c.eventMu.Unlock()
	})
	be.Subscribe("Page.frameAttached", func(session string, params json.RawMessage) {
		var ev struct {
			FrameID       string `json:"frameId"`
			ParentFrameID string `json:"parentFrameId"`
		}
		if json.Unmarshal(params, &ev) != nil || ev.FrameID == "" || ev.ParentFrameID != "" {
			return
		}
		c.eventMu.Lock()
		c.mainFrames[session] = ev.FrameID
		c.eventMu.Unlock()
	})
	be.Subscribe("Runtime.executionContextCreated", func(session string, params json.RawMessage) {
		var ev struct {
			ID      string `json:"executionContextId"`
			AuxData struct {
				FrameID string `json:"frameId"`
			} `json:"auxData"`
		}
		if json.Unmarshal(params, &ev) != nil || ev.ID == "" {
			return
		}
		c.eventMu.Lock()
		list := c.execContexts[session]
		replaced := false
		for i := range list {
			if list[i].id == ev.ID {
				list[i].frameID = ev.AuxData.FrameID
				replaced = true
				break
			}
		}
		if !replaced {
			list = append(list, camoExecContext{id: ev.ID, frameID: ev.AuxData.FrameID})
		}
		c.execContexts[session] = list
		c.eventMu.Unlock()
	})
	be.Subscribe("Runtime.executionContextDestroyed", func(session string, params json.RawMessage) {
		var ev struct {
			ID string `json:"executionContextId"`
		}
		if json.Unmarshal(params, &ev) != nil || ev.ID == "" {
			return
		}
		c.eventMu.Lock()
		list := c.execContexts[session]
		out := list[:0]
		for _, ctx := range list {
			if ctx.id != ev.ID {
				out = append(out, ctx)
			}
		}
		c.execContexts[session] = out
		c.eventMu.Unlock()
	})
	be.Subscribe("Runtime.executionContextsCleared", func(session string, _ json.RawMessage) {
		c.eventMu.Lock()
		delete(c.execContexts, session)
		c.eventMu.Unlock()
	})
}

const camoCheckboxBoxJS = `(function(){try{
	const walk=function(root,ox,oy,depth){
		if(!root||!root.querySelectorAll||depth>6) return null;
		let nodes=[];
		try{nodes=root.querySelectorAll('*');}catch(e){return null;}
		for(const el of nodes){
			const tag=(el.tagName||'').toUpperCase();
			if(tag==='INPUT' && (el.type||'').toLowerCase()==='checkbox'){
				const r=el.getBoundingClientRect();
				if(r.width>0 && r.height>0){
					const done=el.getAttribute('aria-checked')==='true'||el.disabled;
					return {status:done?'done':'clicked',x:ox+r.x+r.width/2,y:oy+r.y+r.height/2};
				}
			}
			let sr=null;
			try{sr=el.openOrClosedShadowRoot||el.shadowRoot;}catch(e){}
			if(sr){
				const found=walk(sr,ox,oy,depth+1);
				if(found) return found;
			}
			if(tag==='IFRAME'){
				try{
					const doc=el.contentDocument;
					if(doc){
						const r=el.getBoundingClientRect();
						const found=walk(doc,ox+r.x+(el.clientLeft||0),oy+r.y+(el.clientTop||0),depth+1);
						if(found) return found;
					}
				}catch(e){}
			}
		}
		return null;
	};
	return JSON.stringify(walk(document,0,0,0)||{status:'none'});
}catch(e){return JSON.stringify({status:'err:'+String(e)})}})()`

func (c *camoufoxBridge) mainFrameContext(targetID string) (session, executionContextID string) {
	if c == nil || targetID == "" {
		return "", ""
	}
	c.eventMu.Lock()
	defer c.eventMu.Unlock()
	session = c.targetSession[targetID]
	mainFrame := c.mainFrames[session]
	for _, ec := range c.execContexts[session] {
		if ec.frameID == mainFrame {
			executionContextID = ec.id
		}
	}
	if executionContextID == "" {
		for _, ec := range c.execContexts[session] {
			executionContextID = ec.id
		}
	}
	return session, executionContextID
}

func (c *camoufoxBridge) evalIsolated(ctx context.Context, targetID, expression string) (json.RawMessage, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	session, ctxID := c.mainFrameContext(targetID)
	if session == "" || ctxID == "" {
		return nil, errors.New("camoufox main frame context unavailable")
	}
	raw, err := c.backend.Call(session, "Runtime.evaluate", encodeParams(map[string]any{
		"executionContextId": ctxID,
		"expression":         expression,
		"returnByValue":      true,
	}))
	if err != nil {
		return nil, err
	}
	var outer struct {
		Result struct {
			Value json.RawMessage `json:"value"`
		} `json:"result"`
		ExceptionDetails *struct {
			Text string `json:"text"`
		} `json:"exceptionDetails"`
	}
	if err := json.Unmarshal(raw, &outer); err != nil {
		return nil, err
	}
	if outer.ExceptionDetails != nil && outer.ExceptionDetails.Text != "" {
		return nil, fmt.Errorf("JS exception: %s", outer.ExceptionDetails.Text)
	}
	if len(outer.Result.Value) == 0 {
		return json.RawMessage("null"), nil
	}
	return outer.Result.Value, nil
}

func (c *camoufoxBridge) evalMainWorld(ctx context.Context, targetID, expression string) (json.RawMessage, error) {
	if c == nil || targetID == "" {
		return nil, errors.New("camoufox bridge unavailable")
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	session, chosen := c.mainFrameContext(targetID)
	if session == "" || chosen == "" {
		return nil, errors.New("camoufox main world context unavailable")
	}
	return c.callMainWorldInContext(session, chosen, expression)
}

func (c *camoufoxBridge) callMainWorldInContext(session, executionContextID, expression string) (json.RawMessage, error) {
	params := map[string]any{
		"executionContextId":  executionContextID,
		"functionDeclaration": "(utilityScript, ...args) => utilityScript.evaluate(...args)",
		"args": []map[string]any{
			{"value": nil},
			{"value": false},
			{"value": true},
			{"value": "mw:" + expression},
			{"value": 0},
		},
		"returnByValue": true,
	}
	raw, err := c.backend.Call(session, "Runtime.callFunction", encodeParams(params))
	if err != nil {
		return nil, err
	}
	var outer struct {
		Result struct {
			Value json.RawMessage `json:"value"`
		} `json:"result"`
		ExceptionDetails *struct {
			Text string `json:"text"`
		} `json:"exceptionDetails"`
	}
	if err := json.Unmarshal(raw, &outer); err != nil {
		return nil, err
	}
	if outer.ExceptionDetails != nil && outer.ExceptionDetails.Text != "" {
		return nil, fmt.Errorf("main world JS exception: %s", outer.ExceptionDetails.Text)
	}
	val := outer.Result.Value
	if len(val) == 0 {
		var nested struct {
			Result struct {
				Value json.RawMessage `json:"value"`
			} `json:"result"`
		}
		if json.Unmarshal(raw, &nested) == nil && len(nested.Result.Value) > 0 {
			val = nested.Result.Value
		} else {
			val = json.RawMessage("null")
		}
	}
	return val, nil
}

func (c *camoufoxBridge) clickTurnstile(ctx context.Context, targetID string) bool {
	if c == nil || targetID == "" || ctx.Err() != nil {
		return false
	}
	session, ctxID := c.mainFrameContext(targetID)
	if session == "" || ctxID == "" {
		return false
	}
	raw, err := c.backend.Call(session, "Runtime.evaluate", encodeParams(map[string]any{
		"executionContextId": ctxID,
		"expression":         camoCheckboxBoxJS,
		"returnByValue":      true,
	}))
	if err != nil {
		return false
	}
	var outer struct {
		Result struct {
			Value string `json:"value"`
		} `json:"result"`
	}
	if json.Unmarshal(raw, &outer) != nil || outer.Result.Value == "" {
		return false
	}
	var box struct {
		Status string  `json:"status"`
		X      float64 `json:"x"`
		Y      float64 `json:"y"`
	}
	if json.Unmarshal([]byte(outer.Result.Value), &box) != nil {
		return false
	}
	if box.Status == "done" {
		return true
	}
	if box.Status != "clicked" {
		return false
	}
	events := []struct {
		typ        string
		buttons    int
		clickCount int
	}{
		{"mousemove", 0, 0},
		{"mousedown", 1, 1},
		{"mouseup", 0, 1},
	}
	for _, ev := range events {
		if ctx.Err() != nil {
			return false
		}
		if _, err := c.backend.Call(session, "Page.dispatchMouseEvent", encodeParams(map[string]any{
			"type":       ev.typ,
			"x":          box.X,
			"y":          box.Y,
			"button":     0,
			"buttons":    ev.buttons,
			"clickCount": ev.clickCount,
			"modifiers":  0,
		})); err != nil {
			return false
		}
	}
	return true
}
func waitTCP(addr string, timeout time.Duration) error {
	deadline := time.Now().Add(timeout)
	for {
		conn, err := net.DialTimeout("tcp", addr, 250*time.Millisecond)
		if err == nil {
			conn.Close()
			return nil
		}
		if time.Now().After(deadline) {
			return err
		}
		time.Sleep(25 * time.Millisecond)
	}
}

func (c *camoufoxBridge) Stop() {
	if c == nil {
		return
	}
	c.stopOnce.Do(func() {
		if c.proc != nil {
			pid := c.proc.PID()
			if pid > 0 {
				_ = terminateProcess(pid)
			}
			_ = c.proc.Stop()
		}
		if c.server != nil {
			_ = c.server.Close()
		}
	})
}

func (c *camoufoxBridge) PID() int {
	if c == nil || c.proc == nil {
		return 0
	}
	return c.proc.PID()
}

func (c *camoufoxBridge) Alive() bool {
	if c == nil || c.proc == nil {
		return false
	}
	pid := c.proc.PID()
	if pid <= 0 {
		return false
	}
	return processAlive(pid)
}

func (c *camoufoxBridge) respond(conn *cdp.Connection, msg *cdp.Message, result any) {
	raw, err := json.Marshal(result)
	if err != nil {
		c.respondError(conn, msg, -32000, err.Error())
		return
	}
	_ = conn.Send(&cdp.Message{ID: msg.ID, SessionID: msg.SessionID, Result: raw})
}

func (c *camoufoxBridge) respondError(conn *cdp.Connection, msg *cdp.Message, code int, message string) {
	_ = conn.Send(&cdp.Message{ID: msg.ID, SessionID: msg.SessionID, Error: &cdp.Error{Code: code, Message: message}})
}

func encodeParams(v any) json.RawMessage {
	if v == nil {
		return nil
	}
	raw, _ := json.Marshal(v)
	return raw
}

func proxyToJuggler(proxyServer string) (map[string]any, error) {
	u, err := url.Parse(proxyServer)
	if err != nil || u.Hostname() == "" {
		return nil, fmt.Errorf("invalid proxy server: %s", RedactProxy(proxyServer))
	}
	scheme := strings.ToLower(u.Scheme)
	proxyType := scheme
	switch scheme {
	case "http", "https":
	case "socks4":
	case "socks5":
		proxyType = "socks"
	default:
		return nil, fmt.Errorf("unsupported proxy scheme: %s", scheme)
	}
	port := u.Port()
	if port == "" {
		switch scheme {
		case "https":
			port = "443"
		case "socks4", "socks5":
			port = "1080"
		default:
			port = "80"
		}
	}
	portNum, err := strconv.Atoi(port)
	if err != nil || portNum < 1 || portNum > 65535 {
		return nil, errors.New("invalid proxy port")
	}
	params := map[string]any{
		"type":   proxyType,
		"host":   u.Hostname(),
		"port":   portNum,
		"bypass": []string{},
	}
	if u.User != nil {
		username := u.User.Username()
		password, _ := u.User.Password()
		if username != "" || password != "" {
			params["username"] = username
			params["password"] = password
		}
	}
	return params, nil
}

func (c *camoufoxBridge) setContextProxy(browserContextID, proxyServer string) error {
	params, err := proxyToJuggler(proxyServer)
	if err != nil {
		return err
	}
	params["browserContextId"] = browserContextID
	if _, err := c.backend.Call("", "Browser.setContextProxy", encodeParams(params)); err != nil {
		return err
	}
	return nil
}

// handleExtension implements CDP methods foxbridge omits or treats too loosely
// for per-request contexts (context registry, proxy binding and cookies).
func (c *camoufoxBridge) handleExtension(conn *cdp.Connection, msg *cdp.Message) bool {
	switch msg.Method {
	case "Target.createBrowserContext":
		var params struct {
			DisposeOnDetach bool   `json:"disposeOnDetach"`
			ProxyServer     string `json:"proxyServer"`
		}
		if len(msg.Params) > 0 {
			_ = json.Unmarshal(msg.Params, &params)
		}
		req := map[string]any{}
		if params.DisposeOnDetach {
			req["removeOnDetach"] = true
		}
		raw, err := c.backend.Call("", "Browser.createBrowserContext", encodeParams(req))
		if err != nil {
			c.respondError(conn, msg, -32000, err.Error())
			return true
		}
		var created struct {
			BrowserContextID string `json:"browserContextId"`
		}
		if err := json.Unmarshal(raw, &created); err != nil || created.BrowserContextID == "" {
			c.respondError(conn, msg, -32000, "camoufox did not return a browser context id")
			return true
		}
		if params.ProxyServer != "" {
			if err := c.setContextProxy(created.BrowserContextID, params.ProxyServer); err != nil {
				_, _ = c.backend.Call("", "Browser.removeBrowserContext", encodeParams(map[string]any{"browserContextId": created.BrowserContextID}))
				c.respondError(conn, msg, -32000, fmt.Sprintf("set context proxy: %v", err))
				return true
			}
		}
		c.mu.Lock()
		c.contexts[created.BrowserContextID] = struct{}{}
		c.mu.Unlock()
		c.respond(conn, msg, map[string]string{"browserContextId": created.BrowserContextID})
		return true

	case "Target.disposeBrowserContext":
		var params struct {
			BrowserContextID string `json:"browserContextId"`
		}
		_ = json.Unmarshal(msg.Params, &params)
		if params.BrowserContextID == "" {
			c.respondError(conn, msg, -32602, "browserContextId is required")
			return true
		}
		if _, err := c.backend.Call("", "Browser.removeBrowserContext", encodeParams(map[string]any{"browserContextId": params.BrowserContextID})); err != nil {
			c.respondError(conn, msg, -32000, err.Error())
			return true
		}
		c.mu.Lock()
		delete(c.contexts, params.BrowserContextID)
		c.mu.Unlock()
		c.respond(conn, msg, map[string]any{})
		return true

	case "Target.getBrowserContexts":
		c.mu.Lock()
		ids := make([]string, 0, len(c.contexts))
		for id := range c.contexts {
			ids = append(ids, id)
		}
		c.mu.Unlock()
		sort.Strings(ids)
		c.respond(conn, msg, map[string]any{"browserContextIds": ids, "defaultBrowserContextId": ""})
		return true

	case "Storage.setCookies":
		var params struct {
			BrowserContextID string            `json:"browserContextId"`
			Cookies          []json.RawMessage `json:"cookies"`
		}
		if err := json.Unmarshal(msg.Params, &params); err != nil {
			c.respondError(conn, msg, -32602, "invalid params")
			return true
		}
		req := map[string]any{"cookies": params.Cookies}
		if params.BrowserContextID != "" {
			req["browserContextId"] = params.BrowserContextID
		}
		if _, err := c.backend.Call("", "Browser.setCookies", encodeParams(req)); err != nil {
			c.respondError(conn, msg, -32000, err.Error())
			return true
		}
		c.respond(conn, msg, map[string]any{})
		return true

	case "Storage.getCookies":
		var params struct {
			BrowserContextID string `json:"browserContextId"`
		}
		if len(msg.Params) > 0 {
			_ = json.Unmarshal(msg.Params, &params)
		}
		req := map[string]any{}
		if params.BrowserContextID != "" {
			req["browserContextId"] = params.BrowserContextID
		}
		raw, err := c.backend.Call("", "Browser.getCookies", encodeParams(req))
		if err != nil {
			c.respondError(conn, msg, -32000, err.Error())
			return true
		}
		if raw == nil {
			raw = json.RawMessage(`{"cookies":[]}`)
		}
		_ = conn.Send(&cdp.Message{ID: msg.ID, SessionID: msg.SessionID, Result: raw})
		return true

	case "Storage.clearCookies":
		var params struct {
			BrowserContextID string `json:"browserContextId"`
		}
		if len(msg.Params) > 0 {
			_ = json.Unmarshal(msg.Params, &params)
		}
		req := map[string]any{}
		if params.BrowserContextID != "" {
			req["browserContextId"] = params.BrowserContextID
		}
		if _, err := c.backend.Call("", "Browser.clearCookies", encodeParams(req)); err != nil {
			c.respondError(conn, msg, -32000, err.Error())
			return true
		}
		c.respond(conn, msg, map[string]any{})
		return true

	case "Runtime.enable":
		// Foxbridge's Runtime.enable spawns a goroutine that races on session
		// metadata; this client only needs Runtime.evaluate, so treat it as a no-op.
		c.respond(conn, msg, map[string]any{})
		return true

	case "Page.navigate":
		var params struct {
			URL string `json:"url"`
		}
		if err := json.Unmarshal(msg.Params, &params); err != nil || params.URL == "" {
			c.respondError(conn, msg, -32602, "url is required")
			return true
		}
		info, ok := c.sessions.Get(msg.SessionID)
		if !ok {
			c.respondError(conn, msg, -32000, "unknown page session")
			return true
		}
		c.eventMu.Lock()
		session := c.targetSession[info.TargetID]
		if session == "" {
			session = info.JugglerSessionID
		}
		deadline := time.Now().Add(3 * time.Second)
		mainFrame := c.mainFrames[session]
		for mainFrame == "" && time.Now().Before(deadline) {
			c.eventMu.Unlock()
			time.Sleep(5 * time.Millisecond)
			c.eventMu.Lock()
			mainFrame = c.mainFrames[session]
		}
		c.eventMu.Unlock()
		if mainFrame == "" {
			c.respondError(conn, msg, -32000, "camoufox main frame is not ready")
			return true
		}
		raw, err := c.backend.Call(session, "Page.navigate", encodeParams(map[string]any{
			"frameId": mainFrame,
			"url":     params.URL,
		}))
		if err != nil {
			c.respondError(conn, msg, -32000, err.Error())
			return true
		}
		var nav struct {
			NavigationID string `json:"navigationId"`
		}
		_ = json.Unmarshal(raw, &nav)
		c.respond(conn, msg, map[string]any{"frameId": mainFrame, "loaderId": nav.NavigationID})
		return true

	case "Browser.setContextProxy":
		raw, err := c.backend.Call("", "Browser.setContextProxy", msg.Params)
		if err != nil {
			c.respondError(conn, msg, -32000, err.Error())
			return true
		}
		if raw == nil {
			raw = json.RawMessage(`{}`)
		}
		_ = conn.Send(&cdp.Message{ID: msg.ID, SessionID: msg.SessionID, Result: raw})
		return true
	}
	return false
}

// camoufoxCandidates returns likely Camoufox executable paths in priority order.
func camoufoxCandidates() []string {
	var out []string
	add := func(p string) {
		if p != "" {
			out = append(out, p)
		}
	}
	for _, envName := range []string{"CAMOUFOX_BINARY_PATH", "CAMOUFOX_EXECUTABLE", "CAMOUCAT_BINARY_PATH"} {
		if p := strings.TrimSpace(os.Getenv(envName)); p != "" {
			add(p)
		}
	}
	installDir := strings.TrimSpace(os.Getenv("CAMOUFOX_INSTALL_DIR"))
	if installDir != "" {
		out = append(out, camoufoxExecutablesIn(installDir)...)
	}
	out = append(out, camoufoxExecutablesIn("/opt/camoufox")...)
	cacheDirs := []string{}
	if custom := strings.TrimSpace(os.Getenv("CAMOUFOX_CACHE_DIR")); custom != "" {
		cacheDirs = append(cacheDirs, custom)
	} else if home, err := os.UserHomeDir(); err == nil && home != "" {
		switch runtime.GOOS {
		case "darwin":
			cacheDirs = append(cacheDirs, filepath.Join(home, "Library", "Caches", "camoufox"), filepath.Join(home, "Library", "Caches", "camoucat"))
		case "windows":
			if local := os.Getenv("LOCALAPPDATA"); local != "" {
				cacheDirs = append(cacheDirs, filepath.Join(local, "camoufox"), filepath.Join(local, "camoucat"))
			}
		default:
			cacheDirs = append(cacheDirs, filepath.Join(home, ".cache", "camoufox"), filepath.Join(home, ".cache", "camoucat"))
		}
	}
	for _, dir := range cacheDirs {
		out = append(out, camoufoxExecutablesIn(dir)...)
	}
	return out
}

func camoufoxExecutablesIn(dir string) []string {
	var out []string
	var names []string
	switch runtime.GOOS {
	case "darwin":
		names = []string{
			filepath.Join("Camoufox.app", "Contents", "MacOS", "camoufox"),
			filepath.Join("Camoucat.app", "Contents", "MacOS", "camoucat"),
			"camoufox",
			"camoufox-bin",
		}
	case "windows":
		names = []string{"camoufox.exe", "camoucat.exe"}
	default:
		names = []string{"camoufox-bin", "camoufox", "camoucat-bin", "camoucat"}
	}
	for _, name := range names {
		p := filepath.Join(dir, name)
		if info, err := os.Stat(p); err == nil && !info.IsDir() {
			out = append(out, p)
		}
	}
	return out
}

func findCamoufoxInCache() string {
	for _, p := range camoufoxCandidates() {
		if info, err := os.Stat(p); err == nil && !info.IsDir() {
			return p
		}
	}
	return ""
}

func isCamoufoxKind(path string) bool {
	lower := strings.ToLower(strings.ReplaceAll(filepath.Clean(path), "\\", "/"))
	base := filepath.Base(lower)
	if strings.Contains(base, "camoufox") || strings.Contains(base, "camoucat") {
		return true
	}
	for _, part := range strings.Split(lower, "/") {
		if part == "camoufox" || part == "camoucat" || strings.HasPrefix(part, "camoufox-") || strings.HasPrefix(part, "camoucat-") {
			return true
		}
	}
	return false
}
