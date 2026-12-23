package goandbypasscloudflare

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/gorilla/websocket"
)

// fakeCDPRequest is one JSON-RPC call received by the fake CDP endpoint.
type fakeCDPRequest struct {
	ID        int             `json:"id"`
	Method    string          `json:"method"`
	SessionID string          `json:"sessionId"`
	Params    json.RawMessage `json:"params"`
}

// fakeCDPEvent is an event sent by the fake endpoint after the response.
type fakeCDPEvent struct {
	Method    string
	SessionID string
	Params    any
}

// fakeCDPResult controls one fake CDP response.
type fakeCDPResult struct {
	Result any
	Error  *cdpError
	Events []fakeCDPEvent
	Delay  time.Duration
	Block  <-chan struct{}
}

// fakeCDPHandler handles a CDP request. Returning an empty result sends {}.
type fakeCDPHandler func(req fakeCDPRequest) fakeCDPResult

// fakeCDPServer is an in-process WebSocket CDP endpoint used by unit tests.
type fakeCDPServer struct {
	t        *testing.T
	server   *httptest.Server
	wsURL    string
	handler  fakeCDPHandler
	mu       sync.Mutex
	writeMu  sync.Mutex
	conns    map[*websocket.Conn]struct{}
	requests []fakeCDPRequest
}

func newFakeCDPServer(t *testing.T, handler fakeCDPHandler) *fakeCDPServer {
	t.Helper()
	f := &fakeCDPServer{
		t:       t,
		handler: handler,
		conns:   map[*websocket.Conn]struct{}{},
	}
	upgrader := websocket.Upgrader{CheckOrigin: func(*http.Request) bool { return true }}
	f.server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := upgrader.Upgrade(w, r, nil)
		if err != nil {
			return
		}
		f.mu.Lock()
		f.conns[conn] = struct{}{}
		f.mu.Unlock()
		defer func() {
			f.mu.Lock()
			delete(f.conns, conn)
			f.mu.Unlock()
			_ = conn.Close()
		}()
		for {
			_, data, err := conn.ReadMessage()
			if err != nil {
				return
			}
			var req fakeCDPRequest
			if err := json.Unmarshal(data, &req); err != nil {
				continue
			}
			f.mu.Lock()
			f.requests = append(f.requests, req)
			f.mu.Unlock()
			if req.ID == 0 {
				continue
			}
			var res fakeCDPResult
			if f.handler != nil {
				res = f.handler(req)
			}
			if res.Block != nil {
				<-res.Block
			}
			if res.Delay > 0 {
				time.Sleep(res.Delay)
			}
			reply := map[string]any{"id": req.ID, "sessionId": req.SessionID}
			if res.Error != nil {
				reply["error"] = res.Error
			} else if res.Result != nil {
				reply["result"] = res.Result
			} else {
				reply["result"] = map[string]any{}
			}
			if err := f.write(conn, reply); err != nil {
				return
			}
			for _, ev := range res.Events {
				msg := map[string]any{"method": ev.Method}
				if ev.SessionID != "" {
					msg["sessionId"] = ev.SessionID
				}
				if ev.Params != nil {
					msg["params"] = ev.Params
				}
				if err := f.write(conn, msg); err != nil {
					return
				}
			}
		}
	}))
	f.wsURL = "ws" + strings.TrimPrefix(f.server.URL, "http")
	t.Cleanup(f.Close)
	return f
}

func (f *fakeCDPServer) write(conn *websocket.Conn, value any) error {
	f.writeMu.Lock()
	defer f.writeMu.Unlock()
	return conn.WriteJSON(value)
}

// emit sends an unsolicited CDP event to every connected client.
func (f *fakeCDPServer) emit(method, session string, params any) {
	f.mu.Lock()
	conns := make([]*websocket.Conn, 0, len(f.conns))
	for conn := range f.conns {
		conns = append(conns, conn)
	}
	f.mu.Unlock()
	msg := map[string]any{"method": method}
	if session != "" {
		msg["sessionId"] = session
	}
	if params != nil {
		msg["params"] = params
	}
	for _, conn := range conns {
		_ = f.write(conn, msg)
	}
}

func (f *fakeCDPServer) recorded() []fakeCDPRequest {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]fakeCDPRequest(nil), f.requests...)
}

func (f *fakeCDPServer) Close() {
	f.server.Close()
}

func newFakeCDPConn(t *testing.T, handler fakeCDPHandler) (*cdpConn, *fakeCDPServer) {
	t.Helper()
	srv := newFakeCDPServer(t, handler)
	conn, err := dialCDP(srv.wsURL, 2*time.Second)
	if err != nil {
		t.Fatalf("dial fake CDP: %v", err)
	}
	t.Cleanup(func() { _ = conn.Close() })
	return conn, srv
}

func newFakeCDPBrowser(t *testing.T, handler fakeCDPHandler) (*Browser, *fakeCDPServer) {
	t.Helper()
	conn, srv := newFakeCDPConn(t, handler)
	b := &Browser{
		bin:    "/fake/chrome",
		kind:   browserKindChromium,
		conn:   conn,
		pid:    os.Getpid(),
		UA:     "FakeBrowser/1.0",
		exitCh: make(chan struct{}),
	}
	return b, srv
}

func newFakeCDPPage(t *testing.T, handler fakeCDPHandler) (*Browser, *Context, *Page, *fakeCDPServer) {
	t.Helper()
	b, srv := newFakeCDPBrowser(t, handler)
	c := &Context{browser: b, id: "ctx-1"}
	p := &Page{browser: b, ctx: c, sessionID: "sess-1", targetID: "target-1"}
	c.page = p
	return b, c, p, srv
}

func TestCDPErrorFormatting(t *testing.T) {
	err := (&cdpError{Code: -32000, Message: "bad things"}).Error()
	if err != "CDP error -32000: bad things" {
		t.Fatalf("cdpError.Error() = %q", err)
	}
}

func TestCDPCallAndTypedResult(t *testing.T) {
	conn, srv := newFakeCDPConn(t, func(req fakeCDPRequest) fakeCDPResult {
		switch req.Method {
		case "Echo":
			var params map[string]any
			_ = json.Unmarshal(req.Params, &params)
			return fakeCDPResult{Result: map[string]any{"echo": params["value"], "session": req.SessionID}}
		case "NoResult":
			return fakeCDPResult{Result: map[string]any{"ignored": true}}
		case "Fail":
			return fakeCDPResult{Error: &cdpError{Code: -32601, Message: "not found"}}
		}
		return fakeCDPResult{}
	})
	var out struct {
		Echo    string `json:"echo"`
		Session string `json:"session"`
	}
	if err := conn.Call("sess", "Echo", map[string]any{"value": "hello"}, &out); err != nil {
		t.Fatalf("Call failed: %v", err)
	}
	if out.Echo != "hello" || out.Session != "sess" {
		t.Fatalf("unexpected echo result: %+v", out)
	}
	if err := conn.Call("", "NoResult", nil, nil); err != nil {
		t.Fatalf("nil out Call failed: %v", err)
	}
	err := conn.Call("", "Fail", nil, nil)
	var cdpErr *cdpError
	if !errors.As(err, &cdpErr) || cdpErr.Code != -32601 || cdpErr.Message != "not found" {
		t.Fatalf("expected CDP error, got %v", err)
	}
	// Context cancellation removes the pending request and returns ctx.Err.
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer cancel()
	block := make(chan struct{})
	conn2, _ := newFakeCDPConn(t, func(req fakeCDPRequest) fakeCDPResult {
		return fakeCDPResult{Block: block}
	})
	if err := conn2.CallCtx(ctx, "", "Hang", nil, nil); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("expected deadline exceeded, got %v", err)
	}
	close(block)
	// Params that cannot be marshaled fail before touching the socket.
	if err := conn.Call("", "BadParams", func() {}, nil); err == nil {
		t.Fatal("expected JSON marshal error")
	}
	if len(srv.recorded()) == 0 {
		t.Fatal("fake server saw no requests")
	}
}

func TestCDPSubscribeAndEvents(t *testing.T) {
	conn, srv := newFakeCDPConn(t, func(req fakeCDPRequest) fakeCDPResult {
		if req.Method == "Trigger" {
			return fakeCDPResult{Events: []fakeCDPEvent{
				{Method: "Page.loadEventFired", SessionID: "sess", Params: map[string]any{"n": 1}},
				{Method: "Other", SessionID: "sess", Params: map[string]any{"ignored": true}},
			}}
		}
		return fakeCDPResult{}
	})
	stream, cancel := conn.subscribe("sess", "Page.loadEventFired")
	defer cancel()
	if err := conn.Call("sess", "Trigger", nil, nil); err != nil {
		t.Fatal(err)
	}
	select {
	case raw := <-stream.ch:
		var got map[string]int
		if err := json.Unmarshal(raw, &got); err != nil || got["n"] != 1 {
			t.Fatalf("unexpected event: %s %v", raw, err)
		}
	case <-time.After(time.Second):
		t.Fatal("timed out waiting for subscribed event")
	}
	// An event emitted by the server independently also reaches the stream.
	stream2, cancel2 := conn.subscribe("s2", "Page.frameNavigated")
	srv.emit("Page.frameNavigated", "s2", map[string]any{"ok": true})
	select {
	case raw := <-stream2.ch:
		if !strings.Contains(string(raw), "true") {
			t.Fatalf("unexpected emitted event: %s", raw)
		}
	case <-time.After(time.Second):
		t.Fatal("timed out waiting for emitted event")
	}
	cancel2()
	cancel()
	// Calls on a closed connection fail quickly.
	_ = conn.Close()
	if err := conn.Call("", "AfterClose", nil, nil); err == nil || !strings.Contains(err.Error(), "closed") {
		t.Fatalf("expected closed error, got %v", err)
	}
}

func TestCDPShutdownUnblocksPendingCalls(t *testing.T) {
	conn, _ := newFakeCDPConn(t, func(req fakeCDPRequest) fakeCDPResult {
		return fakeCDPResult{Block: make(chan struct{})}
	})
	done := make(chan error, 1)
	go func() {
		done <- conn.Call("", "Hang", nil, nil)
	}()
	time.Sleep(20 * time.Millisecond)
	_ = conn.Close()
	select {
	case err := <-done:
		if err == nil {
			t.Fatal("pending call should fail after shutdown")
		}
	case <-time.After(time.Second):
		t.Fatal("pending call did not unblock on shutdown")
	}
	if conn.err == nil {
		// Close uses a sentinel error internally; it is stored on closed connections.
		t.Fatal("shutdown error not recorded")
	}
}

func TestDialCDPError(t *testing.T) {
	if _, err := dialCDP("ws://127.0.0.1:1/does-not-exist", 50*time.Millisecond); err == nil {
		t.Fatal("expected dial error")
	}
}

func TestCDPEventStreamCloseOnce(t *testing.T) {
	s := &eventStream{ch: make(chan json.RawMessage), done: make(chan struct{})}
	s.close()
	s.close()
	select {
	case <-s.done:
	default:
		t.Fatal("event stream done channel should be closed")
	}
}

func TestCDPSubscribeSlowConsumerDoesNotBlockDispatch(t *testing.T) {
	conn := &cdpConn{
		pending: map[int]chan cdpMessage{},
		streams: map[eventKey]map[*eventStream]struct{}{},
		closed:  make(chan struct{}),
	}
	stream, cancel := conn.subscribe("s", "Tick")
	defer cancel()
	for i := 0; i < cap(stream.ch)+10; i++ {
		conn.dispatch(cdpMessage{SessionID: "s", Method: "Tick", Params: json.RawMessage(fmt.Sprintf(`{"i":%d}`, i))})
	}
	if got := len(stream.ch); got != cap(stream.ch) {
		t.Fatalf("queue length = %d, want capacity %d", got, cap(stream.ch))
	}
}
