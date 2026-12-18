package goandbypasscloudflare

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sync"
	"sync/atomic"
	"time"

	"github.com/gorilla/websocket"
)

type cdpError struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
}

func (e *cdpError) Error() string { return fmt.Sprintf("CDP error %d: %s", e.Code, e.Message) }

type cdpMessage struct {
	ID        int             `json:"id,omitempty"`
	Method    string          `json:"method,omitempty"`
	Params    json.RawMessage `json:"params,omitempty"`
	SessionID string          `json:"sessionId,omitempty"`
	Result    json.RawMessage `json:"result,omitempty"`
	Error     *cdpError       `json:"error,omitempty"`
}

type eventKey struct {
	session string
	method  string
}

// eventStream lets callers wait for one or more CDP events without worrying
// about dropped notifications: events are queued until read or cancelled.
type eventStream struct {
	ch   chan json.RawMessage
	done chan struct{}
	once sync.Once
}

func (s *eventStream) close() { s.once.Do(func() { close(s.done) }) }

// cdpConn is a flattened-mode CDP connection multiplexed over one websocket.
type cdpConn struct {
	ws      *websocket.Conn
	writeMu sync.Mutex
	nextID  atomic.Int64
	mu      sync.Mutex
	pending map[int]chan cdpMessage
	streams map[eventKey]map[*eventStream]struct{}
	closed  chan struct{}
	once    sync.Once
	err     error
}

func dialCDP(wsURL string, timeout time.Duration) (*cdpConn, error) {
	d := websocket.Dialer{HandshakeTimeout: timeout, ReadBufferSize: 1 << 20, WriteBufferSize: 1 << 20}
	ws, _, err := d.Dial(wsURL, nil)
	if err != nil {
		return nil, err
	}
	ws.SetReadLimit(64 << 20)
	c := &cdpConn{
		ws:      ws,
		pending: map[int]chan cdpMessage{},
		streams: map[eventKey]map[*eventStream]struct{}{},
		closed:  make(chan struct{}),
	}
	go c.readLoop()
	return c, nil
}

func (c *cdpConn) readLoop() {
	for {
		_, data, err := c.ws.ReadMessage()
		if err != nil {
			c.shutdown(err)
			return
		}
		var msg cdpMessage
		if err := json.Unmarshal(data, &msg); err != nil {
			continue
		}
		if msg.ID != 0 {
			c.mu.Lock()
			ch := c.pending[msg.ID]
			delete(c.pending, msg.ID)
			c.mu.Unlock()
			if ch != nil {
				ch <- msg
			}
			continue
		}
		c.dispatch(msg)
	}
}

func (c *cdpConn) dispatch(msg cdpMessage) {
	c.mu.Lock()
	defer c.mu.Unlock()
	for s := range c.streams[eventKey{msg.SessionID, msg.Method}] {
		select {
		case s.ch <- msg.Params:
		default: // slow consumer; queue full is better than blocking all CDP traffic
		}
	}
}

func (c *cdpConn) shutdown(err error) {
	c.once.Do(func() {
		c.mu.Lock()
		c.err = err
		for id, ch := range c.pending {
			close(ch)
			delete(c.pending, id)
		}
		for k, set := range c.streams {
			for s := range set {
				s.close()
			}
			delete(c.streams, k)
		}
		c.mu.Unlock()
		close(c.closed)
		if c.ws != nil {
			c.ws.Close()
		}
	})
}

// subscribe queues events for session/method. Call the returned cancel func when done.
func (c *cdpConn) subscribe(session, method string) (*eventStream, func()) {
	key := eventKey{session, method}
	s := &eventStream{ch: make(chan json.RawMessage, 32), done: make(chan struct{})}
	c.mu.Lock()
	if c.streams[key] == nil {
		c.streams[key] = map[*eventStream]struct{}{}
	}
	c.streams[key][s] = struct{}{}
	c.mu.Unlock()
	return s, func() {
		c.mu.Lock()
		delete(c.streams[key], s)
		if len(c.streams[key]) == 0 {
			delete(c.streams, key)
		}
		c.mu.Unlock()
		s.close()
	}
}

func (c *cdpConn) call(ctx context.Context, session, method string, params any) (json.RawMessage, error) {
	id := int(c.nextID.Add(1))
	payload := map[string]any{"id": id, "method": method}
	if params != nil {
		payload["params"] = params
	}
	if session != "" {
		payload["sessionId"] = session
	}
	data, err := json.Marshal(payload)
	if err != nil {
		return nil, err
	}
	ch := make(chan cdpMessage, 1)
	c.mu.Lock()
	select {
	case <-c.closed:
		err := c.err
		c.mu.Unlock()
		if err == nil {
			err = errors.New("CDP connection closed")
		}
		return nil, err
	default:
	}
	c.pending[id] = ch
	c.mu.Unlock()
	c.writeMu.Lock()
	err = c.ws.WriteMessage(websocket.TextMessage, data)
	c.writeMu.Unlock()
	if err != nil {
		c.mu.Lock()
		delete(c.pending, id)
		c.mu.Unlock()
		return nil, err
	}
	select {
	case msg, ok := <-ch:
		if !ok {
			return nil, errors.New("CDP connection closed")
		}
		if msg.Error != nil {
			return nil, msg.Error
		}
		return msg.Result, nil
	case <-ctx.Done():
		c.mu.Lock()
		delete(c.pending, id)
		c.mu.Unlock()
		return nil, ctx.Err()
	case <-c.closed:
		return nil, errors.New("CDP connection closed")
	}
}

func (c *cdpConn) Call(session, method string, params any, out any) error {
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	return c.CallCtx(ctx, session, method, params, out)
}

func (c *cdpConn) CallCtx(ctx context.Context, session, method string, params any, out any) error {
	raw, err := c.call(ctx, session, method, params)
	if err != nil {
		return err
	}
	if out != nil && len(raw) > 0 {
		return json.Unmarshal(raw, out)
	}
	return nil
}

func (c *cdpConn) Close() error {
	c.shutdown(errors.New("closed by client"))
	return nil
}
