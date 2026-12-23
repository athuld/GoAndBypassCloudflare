package goandbypasscloudflare

import (
	"bufio"
	"context"
	"crypto/tls"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"
)

const (
	relayConnectTimeout = 20 * time.Second
	relayTLSHandshake   = 5 * time.Second
	relayHeadLimit      = 64 * 1024
)

var relayHopHeaders = map[string]bool{
	"connection": true, "keep-alive": true, "proxy-connection": true, "proxy-authorization": true,
	"proxy-authenticate": true, "te": true, "upgrade": true,
}

type bufferedConn struct {
	net.Conn
	r *bufio.Reader
}

func (b *bufferedConn) Read(p []byte) (int, error) { return b.r.Read(p) }

// relayError lets callers distinguish plaintext proxy responses from TLS failures.
type plaintextPeerError struct{ err error }

func (e *plaintextPeerError) Error() string { return e.err.Error() }

func proxyTLSConfig(serverName string) *tls.Config {
	return &tls.Config{ServerName: serverName, MinVersion: tls.VersionTLS12}
}

func peerSpokePlaintext(err error) bool {
	if err == nil {
		return false
	}
	var certErr *tls.CertificateVerificationError
	if errors.As(err, &certErr) {
		return false
	}
	msg := strings.ToLower(err.Error())
	for _, sig := range []string{"first record does not look like a tls handshake", "http request", "record layer failure", "packet length too long", "wrong version number", "oversized record"} {
		if strings.Contains(msg, sig) {
			return true
		}
	}
	return false
}

// openUpstream establishes a tunnel to host:port through upstream. It never dials the target directly.
func openUpstream(ctx context.Context, upstream, host string, port int) (net.Conn, error) {
	u, err := url.Parse(upstream)
	if err != nil {
		return nil, err
	}
	scheme := strings.ToLower(u.Scheme)
	switch scheme {
	case "http":
		return httpConnect(ctx, u, upstream, host, port, false)
	case "https":
		conn, err := httpConnect(ctx, u, upstream, host, port, true)
		if err == nil {
			return conn, nil
		}
		if !peerSpokePlaintext(err) {
			return nil, err
		}
		return httpConnect(ctx, u, upstream, host, port, false)
	case "socks4":
		return socks4Connect(ctx, u, host, port)
	case "socks5":
		return socks5Connect(ctx, u, host, port)
	default:
		return nil, fmt.Errorf("unsupported proxy scheme: %s", scheme)
	}
}

func proxyAddr(u *url.URL, defaultPort string) string {
	port := u.Port()
	if port == "" {
		port = defaultPort
	}
	return net.JoinHostPort(u.Hostname(), port)
}

func basicProxyAuth(u *url.URL) string {
	if u.User == nil {
		return ""
	}
	user := u.User.Username()
	pass, _ := u.User.Password()
	return "Basic " + base64.StdEncoding.EncodeToString([]byte(user+":"+pass))
}

func readHTTPHead(r *bufio.Reader) (string, error) {
	var b strings.Builder
	for {
		line, err := r.ReadString('\n')
		if err != nil {
			return "", err
		}
		b.WriteString(line)
		if b.Len() > relayHeadLimit {
			return "", errors.New("relay: proxy response head too large")
		}
		if strings.HasSuffix(b.String(), "\r\n\r\n") {
			return b.String(), nil
		}
	}
}

func httpConnect(ctx context.Context, u *url.URL, upstream, host string, port int, useTLS bool) (net.Conn, error) {
	deadline := time.Now().Add(relayConnectTimeout)
	if d, ok := ctx.Deadline(); ok && d.Before(deadline) {
		deadline = d
	}
	dialer := net.Dialer{Deadline: deadline}
	raw, err := dialer.DialContext(ctx, "tcp", proxyAddr(u, defaultHTTPPort(useTLS)))
	if err != nil {
		return nil, err
	}
	var conn net.Conn = raw
	if useTLS {
		raw.SetDeadline(time.Now().Add(relayTLSHandshake))
		tc := tls.Client(raw, proxyTLSConfig(u.Hostname()))
		if err := tc.HandshakeContext(ctx); err != nil {
			raw.Close()
			return nil, fmt.Errorf("upstream TLS handshake: %w", err)
		}
		conn = tc
	}
	conn.SetDeadline(deadline)
	target := net.JoinHostPort(host, strconv.Itoa(port))
	var req strings.Builder
	req.WriteString("CONNECT " + target + " HTTP/1.1\r\nHost: " + target + "\r\n")
	if auth := basicProxyAuth(u); auth != "" {
		req.WriteString("Proxy-Authorization: " + auth + "\r\n")
	}
	req.WriteString("\r\n")
	if _, err := conn.Write([]byte(req.String())); err != nil {
		conn.Close()
		return nil, err
	}
	br := bufio.NewReader(conn)
	head, err := readHTTPHead(br)
	if err != nil {
		conn.Close()
		return nil, err
	}
	first := strings.SplitN(head, "\r\n", 2)[0]
	parts := strings.Fields(first)
	if len(parts) < 2 || parts[1] != "200" {
		conn.Close()
		return nil, fmt.Errorf("upstream CONNECT failed: %s", first)
	}
	conn.SetDeadline(time.Time{})
	return &bufferedConn{Conn: conn, r: br}, nil
}

func defaultHTTPPort(tls bool) string {
	if tls {
		return "443"
	}
	return "80"
}

func defaultPortForScheme(scheme string) string {
	switch strings.ToLower(scheme) {
	case "https":
		return "443"
	case "socks4", "socks5":
		return "1080"
	default:
		return "80"
	}
}

func dialProxyRaw(ctx context.Context, u *url.URL, deadline time.Time) (net.Conn, error) {
	dialer := net.Dialer{Deadline: deadline}
	return dialer.DialContext(ctx, "tcp", proxyAddr(u, defaultPortForScheme(u.Scheme)))
}

func socks4Connect(ctx context.Context, u *url.URL, host string, port int) (net.Conn, error) {
	deadline := time.Now().Add(relayConnectTimeout)
	if d, ok := ctx.Deadline(); ok && d.Before(deadline) {
		deadline = d
	}
	conn, err := dialProxyRaw(ctx, u, deadline)
	if err != nil {
		return nil, err
	}
	conn.SetDeadline(deadline)
	user := ""
	if u.User != nil {
		user = u.User.Username()
	}
	req := []byte{4, 1, byte(port >> 8), byte(port), 0, 0, 0, 0}
	useHostname := false
	if ip := net.ParseIP(host); ip != nil && ip.To4() != nil {
		copy(req[4:8], ip.To4())
	} else {
		req[7] = 1 // SOCKS4a: 0.0.0.x marks a hostname for proxy-side resolution.
		useHostname = true
	}
	req = append(req, []byte(user)...)
	req = append(req, 0)
	if useHostname {
		req = append(req, []byte(host)...)
		req = append(req, 0)
	}
	if _, err := conn.Write(req); err != nil {
		conn.Close()
		return nil, err
	}
	resp := make([]byte, 8)
	if _, err := io.ReadFull(conn, resp); err != nil {
		conn.Close()
		return nil, err
	}
	if resp[1] != 0x5a {
		conn.Close()
		return nil, fmt.Errorf("socks4 connect rejected: code %d", resp[1])
	}
	conn.SetDeadline(time.Time{})
	return conn, nil
}

func socks5Connect(ctx context.Context, u *url.URL, host string, port int) (net.Conn, error) {
	deadline := time.Now().Add(relayConnectTimeout)
	if d, ok := ctx.Deadline(); ok && d.Before(deadline) {
		deadline = d
	}
	conn, err := dialProxyRaw(ctx, u, deadline)
	if err != nil {
		return nil, err
	}
	fail := func(err error) (net.Conn, error) {
		conn.Close()
		return nil, err
	}
	conn.SetDeadline(deadline)
	methods := []byte{0x00}
	if u.User != nil {
		methods = []byte{0x00, 0x02}
	}
	if _, err := conn.Write(append([]byte{5, byte(len(methods))}, methods...)); err != nil {
		return fail(err)
	}
	sel := make([]byte, 2)
	if _, err := io.ReadFull(conn, sel); err != nil {
		return fail(err)
	}
	if sel[0] != 5 {
		return fail(errors.New("socks5: invalid version"))
	}
	switch sel[1] {
	case 0x00:
	case 0x02:
		if u.User == nil {
			return fail(errors.New("socks5: proxy requires authentication"))
		}
		user := u.User.Username()
		pass, _ := u.User.Password()
		if len(user) > 255 || len(pass) > 255 {
			return fail(errors.New("socks5: credentials too long"))
		}
		auth := []byte{1, byte(len(user))}
		auth = append(auth, []byte(user)...)
		auth = append(auth, byte(len(pass)))
		auth = append(auth, []byte(pass)...)
		if _, err := conn.Write(auth); err != nil {
			return fail(err)
		}
		ar := make([]byte, 2)
		if _, err := io.ReadFull(conn, ar); err != nil {
			return fail(err)
		}
		if ar[1] != 0 {
			return fail(errors.New("socks5: authentication failed"))
		}
	default:
		return fail(errors.New("socks5: no acceptable auth method"))
	}
	req := []byte{5, 1, 0}
	if ip := net.ParseIP(host); ip != nil {
		if ip4 := ip.To4(); ip4 != nil {
			req = append(req, 1)
			req = append(req, ip4...)
		} else {
			req = append(req, 4)
			req = append(req, ip.To16()...)
		}
	} else {
		if len(host) > 255 {
			return fail(errors.New("socks5: hostname too long"))
		}
		req = append(req, 3, byte(len(host)))
		req = append(req, []byte(host)...)
	}
	req = append(req, byte(port>>8), byte(port))
	if _, err := conn.Write(req); err != nil {
		return fail(err)
	}
	head := make([]byte, 4)
	if _, err := io.ReadFull(conn, head); err != nil {
		return fail(err)
	}
	if head[0] != 5 || head[1] != 0 {
		return fail(fmt.Errorf("socks5: connect failed with code %d", head[1]))
	}
	var skip int
	switch head[3] {
	case 1:
		skip = 4
	case 4:
		skip = 16
	case 3:
		l := make([]byte, 1)
		if _, err := io.ReadFull(conn, l); err != nil {
			return fail(err)
		}
		skip = int(l[0])
	default:
		return fail(errors.New("socks5: invalid address type"))
	}
	tail := make([]byte, skip+2)
	if _, err := io.ReadFull(conn, tail); err != nil {
		return fail(err)
	}
	conn.SetDeadline(time.Time{})
	return conn, nil
}

// needsRelay reports whether a proxy URL must be reached through the local relay.
func needsRelay(proxy string) bool {
	u, err := url.Parse(proxy)
	if err != nil {
		return false
	}
	if u.User != nil && u.User.Username() != "" {
		return true
	}
	switch strings.ToLower(u.Scheme) {
	case "https", "socks4", "socks5":
		return true
	}
	return false
}

func parseRelayTarget(line string) (method, host string, port int, originLine string, err error) {
	parts := strings.SplitN(line, " ", 3)
	if len(parts) != 3 {
		return "", "", 0, "", fmt.Errorf("malformed request line")
	}
	method, target, version := parts[0], parts[1], parts[2]
	if strings.EqualFold(method, "CONNECT") {
		i := strings.LastIndex(target, ":")
		if i < 0 {
			return "", "", 0, "", fmt.Errorf("bad CONNECT target")
		}
		h := strings.Trim(target[:i], "[]")
		p, e := strconv.Atoi(target[i+1:])
		if e != nil || h == "" || p < 1 || p > 65535 {
			return "", "", 0, "", fmt.Errorf("bad CONNECT target")
		}
		return method, h, p, "", nil
	}
	u, e := url.Parse(target)
	if e != nil || strings.ToLower(u.Scheme) != "http" || u.Hostname() == "" {
		return "", "", 0, "", fmt.Errorf("unsupported request target: %s", target)
	}
	p := 80
	if u.Port() != "" {
		p, e = strconv.Atoi(u.Port())
		if e != nil || p < 1 || p > 65535 {
			return "", "", 0, "", fmt.Errorf("bad port")
		}
	}
	path := u.EscapedPath()
	if path == "" {
		path = "/"
	}
	if u.RawQuery != "" {
		path += "?" + u.RawQuery
	}
	return method, u.Hostname(), p, method + " " + path + " " + version, nil
}

func headerContentLength(headers []string) int {
	for _, h := range headers {
		name, val, ok := strings.Cut(h, ":")
		if ok && strings.EqualFold(strings.TrimSpace(name), "content-length") {
			n, err := strconv.Atoi(strings.TrimSpace(val))
			if err != nil || n < 0 {
				return 0
			}
			return n
		}
	}
	return 0
}

// ProxyRelay is a loopback HTTP proxy that sends every tunnel through one upstream proxy.
type ProxyRelay struct {
	upstream string
	ln       net.Listener
	mu       sync.Mutex
	conns    map[net.Conn]struct{}
	closed   bool
	wg       sync.WaitGroup
	stopOnce sync.Once
}

// NewProxyRelay binds a loopback listener; Start serves in the background.
func NewProxyRelay(upstream string) (*ProxyRelay, error) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return nil, err
	}
	return &ProxyRelay{upstream: upstream, ln: ln, conns: map[net.Conn]struct{}{}}, nil
}

// URL returns the loopback URL to hand to a browser.
func (r *ProxyRelay) URL() string {
	return "http://" + r.ln.Addr().String()
}

// Addr returns the listener address (always loopback).
func (r *ProxyRelay) Addr() string { return r.ln.Addr().String() }

// Start begins accepting connections.
func (r *ProxyRelay) Start() {
	r.wg.Add(1)
	go func() {
		defer r.wg.Done()
		for {
			conn, err := r.ln.Accept()
			if err != nil {
				return
			}
			r.mu.Lock()
			if r.closed {
				r.mu.Unlock()
				conn.Close()
				continue
			}
			r.conns[conn] = struct{}{}
			r.mu.Unlock()
			r.wg.Add(1)
			go func() {
				defer r.wg.Done()
				defer func() {
					r.mu.Lock()
					delete(r.conns, conn)
					r.mu.Unlock()
					conn.Close()
				}()
				r.handle(conn)
			}()
		}
	}()
}

// Stop closes the listener and every active connection.
func (r *ProxyRelay) Stop() {
	r.stopOnce.Do(func() {
		r.mu.Lock()
		r.closed = true
		for c := range r.conns {
			c.Close()
		}
		r.mu.Unlock()
		r.ln.Close()
		r.wg.Wait()
	})
}

func (r *ProxyRelay) handle(client net.Conn) {
	br := bufio.NewReaderSize(client, 32*1024)
	var headBuf strings.Builder
	for {
		line, err := br.ReadString('\n')
		if err != nil {
			return
		}
		headBuf.WriteString(line)
		if headBuf.Len() > relayHeadLimit {
			return
		}
		if strings.HasSuffix(headBuf.String(), "\r\n\r\n") {
			break
		}
	}
	lines := strings.Split(strings.TrimSuffix(headBuf.String(), "\r\n\r\n"), "\r\n")
	method, host, port, originLine, err := parseRelayTarget(lines[0])
	if err != nil {
		io.WriteString(client, "HTTP/1.1 400 Bad Request\r\nContent-Length: 0\r\n\r\n")
		return
	}
	up, err := openUpstream(context.Background(), r.upstream, host, port)
	if err != nil {
		io.WriteString(client, "HTTP/1.1 502 Bad Gateway\r\nContent-Length: 0\r\nConnection: close\r\n\r\n")
		return
	}
	r.mu.Lock()
	if r.closed {
		r.mu.Unlock()
		up.Close()
		return
	}
	r.conns[up] = struct{}{}
	r.mu.Unlock()
	defer func() {
		r.mu.Lock()
		delete(r.conns, up)
		r.mu.Unlock()
		up.Close()
	}()
	if strings.EqualFold(method, "CONNECT") {
		if _, err := io.WriteString(client, "HTTP/1.1 200 Connection Established\r\n\r\n"); err != nil {
			return
		}
		done := make(chan struct{}, 2)
		go func() { io.Copy(up, br); halfClose(up); done <- struct{}{} }()
		go func() { io.Copy(client, up); halfClose(client); done <- struct{}{} }()
		<-done
		<-done
		return
	}
	headers := make([]string, 0, len(lines))
	for _, h := range lines[1:] {
		if h == "" {
			continue
		}
		name, _, _ := strings.Cut(h, ":")
		if relayHopHeaders[strings.ToLower(strings.TrimSpace(name))] {
			continue
		}
		headers = append(headers, h)
	}
	bodyLen := headerContentLength(headers)
	var req strings.Builder
	req.WriteString(originLine + "\r\n")
	for _, h := range headers {
		req.WriteString(h + "\r\n")
	}
	req.WriteString("Connection: close\r\n\r\n")
	if _, err := io.WriteString(up, req.String()); err != nil {
		return
	}
	if bodyLen > 0 {
		if _, err := io.CopyN(up, br, int64(bodyLen)); err != nil {
			return
		}
	}
	io.Copy(client, up)
}

func halfClose(c net.Conn) {
	if cw, ok := c.(interface{ CloseWrite() error }); ok {
		_ = cw.CloseWrite()
	}
}

// RelayRegistry keeps one refcounted relay per upstream proxy URL.
type RelayRegistry struct {
	mu     sync.Mutex
	relays map[string]*relayEntry
	logger *slog.Logger
}

type relayEntry struct {
	relay *ProxyRelay
	refs  int
}

// NewRelayRegistry creates an empty registry.
func NewRelayRegistry() *RelayRegistry {
	return &RelayRegistry{relays: map[string]*relayEntry{}, logger: slog.Default()}
}

// Acquire starts (or reuses) the relay for upstream and increments its refcount.
func (rg *RelayRegistry) Acquire(upstream string) (string, error) {
	rg.mu.Lock()
	defer rg.mu.Unlock()
	e, ok := rg.relays[upstream]
	if !ok {
		relay, err := NewProxyRelay(upstream)
		if err != nil {
			return "", err
		}
		relay.Start()
		e = &relayEntry{relay: relay}
		rg.relays[upstream] = e
	}
	e.refs++
	addr := e.relay.URL()
	if rg.logger != nil {
		rg.logger.Debug("proxy relay acquired", "proxy", RedactProxy(upstream), "relay_addr", addr, "refs", e.refs)
	}
	return addr, nil
}

// Release decrements the refcount and stops the relay when it reaches zero.
func (rg *RelayRegistry) Release(upstream string) {
	rg.mu.Lock()
	e, ok := rg.relays[upstream]
	if !ok {
		rg.mu.Unlock()
		return
	}
	e.refs--
	if e.refs > 0 {
		rg.mu.Unlock()
		return
	}
	delete(rg.relays, upstream)
	rg.mu.Unlock()
	if rg.logger != nil {
		rg.logger.Debug("proxy relay released", "proxy", RedactProxy(upstream))
	}
	e.relay.Stop()
}

// CloseAll stops every relay immediately.
func (rg *RelayRegistry) CloseAll() {
	rg.mu.Lock()
	relays := make([]*ProxyRelay, 0, len(rg.relays))
	for k, e := range rg.relays {
		relays = append(relays, e.relay)
		delete(rg.relays, k)
	}
	rg.mu.Unlock()
	if rg.logger != nil && len(relays) > 0 {
		rg.logger.Debug("closing all proxy relays", "count", len(relays))
	}
	for _, r := range relays {
		r.Stop()
	}
}

// RefCount is exposed for tests and diagnostics.
func (rg *RelayRegistry) RefCount(upstream string) int {
	rg.mu.Lock()
	defer rg.mu.Unlock()
	if e, ok := rg.relays[upstream]; ok {
		return e.refs
	}
	return 0
}
