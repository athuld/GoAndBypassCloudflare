package goandbypasscloudflare

import (
	"bufio"
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

type testUpstream struct {
	ln       net.Listener
	mu       sync.Mutex
	conns    []net.Conn
	requests []string
	auth     string
	wg       sync.WaitGroup
}

func startTestUpstream(t *testing.T, auth string) *testUpstream {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	u := &testUpstream{ln: ln, auth: auth}
	u.wg.Add(1)
	go func() {
		defer u.wg.Done()
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			u.mu.Lock()
			u.conns = append(u.conns, c)
			u.mu.Unlock()
			u.wg.Add(1)
			go func() {
				defer u.wg.Done()
				defer c.Close()
				u.handle(c)
			}()
		}
	}()
	t.Cleanup(func() {
		ln.Close()
		u.mu.Lock()
		for _, c := range u.conns {
			c.Close()
		}
		u.mu.Unlock()
		u.wg.Wait()
	})
	return u
}

func (u *testUpstream) URL(creds string) string {
	if creds != "" {
		return "http://" + creds + "@" + u.ln.Addr().String()
	}
	return "http://" + u.ln.Addr().String()
}

func (u *testUpstream) handle(c net.Conn) {
	br := bufio.NewReader(c)
	if first, err := br.Peek(1); err != nil {
		return
	} else if first[0] == 0x16 {
		io.WriteString(c, "HTTP/1.1 400 Bad Request\r\nContent-Length: 0\r\nConnection: close\r\n\r\n")
		return
	}
	line, err := br.ReadString('\n')
	if err != nil {
		return
	}
	headers := []string{}
	for {
		h, err := br.ReadString('\n')
		if err != nil {
			return
		}
		if h == "\r\n" {
			break
		}
		headers = append(headers, strings.TrimRight(h, "\r\n"))
	}
	u.mu.Lock()
	u.requests = append(u.requests, line+strings.Join(headers, "\n"))
	u.mu.Unlock()
	if u.auth != "" {
		got := ""
		for _, h := range headers {
			if strings.HasPrefix(strings.ToLower(h), "proxy-authorization:") {
				got = strings.TrimSpace(h[len("proxy-authorization:"):])
			}
		}
		if got != "Basic "+base64.StdEncoding.EncodeToString([]byte(u.auth)) {
			io.WriteString(c, "HTTP/1.1 407 Proxy Authentication Required\r\nContent-Length: 0\r\n\r\n")
			return
		}
	}
	parts := strings.Fields(line)
	if len(parts) < 3 {
		return
	}
	if strings.EqualFold(parts[0], "CONNECT") {
		target, err := net.DialTimeout("tcp", parts[1], time.Second)
		if err != nil {
			io.WriteString(c, "HTTP/1.1 502 Bad Gateway\r\n\r\n")
			return
		}
		defer target.Close()
		io.WriteString(c, "HTTP/1.1 200 Connection Established\r\n\r\n")
		done := make(chan struct{}, 2)
		go func() { io.Copy(target, br); done <- struct{}{} }()
		go func() { io.Copy(c, target); done <- struct{}{} }()
		<-done
		return
	}
	// Plain HTTP proxy: parts[1] is an absolute URL. Echo received request info as body.
	body := "echo:" + line
	if bodyLen := headerContentLength(headers); bodyLen > 0 {
		buf := make([]byte, bodyLen)
		if _, err := io.ReadFull(br, buf); err == nil {
			body += "|" + string(buf)
		}
	}
	fmt.Fprintf(c, "HTTP/1.1 200 OK\r\nContent-Length: %d\r\nContent-Type: text/plain\r\n\r\n%s", len(body), body)
}

func dialRelay(t *testing.T, addr string) net.Conn {
	t.Helper()
	c, err := net.DialTimeout("tcp", addr, time.Second)
	if err != nil {
		t.Fatal(err)
	}
	c.SetDeadline(time.Now().Add(3 * time.Second))
	return c
}

func readResponse(t *testing.T, c net.Conn) (string, string) {
	t.Helper()
	data, err := io.ReadAll(c)
	if err != nil {
		t.Fatalf("read relay response: %v", err)
	}
	head, body, _ := strings.Cut(string(data), "\r\n\r\n")
	return head, body
}

func TestRelayConnectWithAuthAndPercentEncodedCreds(t *testing.T) {
	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		io.WriteString(w, "hello-through-tunnel")
	}))
	defer target.Close()
	targetURL, _ := url.Parse(target.URL)

	up := startTestUpstream(t, "us er:p@ss")
	relay, err := NewProxyRelay(up.URL("us%20er:p%40ss"))
	if err != nil {
		t.Fatal(err)
	}
	if host, _, _ := net.SplitHostPort(relay.Addr()); host != "127.0.0.1" {
		t.Fatalf("relay bound to %s, want loopback", host)
	}
	relay.Start()
	defer relay.Stop()
	if !strings.HasPrefix(relay.URL(), "http://127.0.0.1:") {
		t.Fatalf("unexpected relay URL %s", relay.URL())
	}

	c := dialRelay(t, relay.Addr())
	fmt.Fprintf(c, "CONNECT %s HTTP/1.1\r\nHost: %s\r\n\r\n", targetURL.Host, targetURL.Host)
	br := bufio.NewReader(c)
	status, _ := br.ReadString('\n')
	if !strings.Contains(status, "200") {
		t.Fatalf("expected 200 CONNECT, got %q", status)
	}
	// drain blank line
	br.ReadString('\n')
	fmt.Fprintf(c, "GET / HTTP/1.1\r\nHost: %s\r\nConnection: close\r\n\r\n", targetURL.Host)
	resp, err := http.ReadResponse(br, nil)
	if err != nil {
		t.Fatal(err)
	}
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if string(body) != "hello-through-tunnel" {
		t.Fatalf("tunnel body = %q", body)
	}
	c.Close()

	up.mu.Lock()
	reqs := append([]string(nil), up.requests...)
	up.mu.Unlock()
	if len(reqs) == 0 || !strings.HasPrefix(reqs[0], "CONNECT "+targetURL.Host+" HTTP/1.1") {
		t.Fatalf("upstream did not receive CONNECT: %v", reqs)
	}
}

func TestRelayConnectErrors(t *testing.T) {
	up := startTestUpstream(t, "user:secret")
	relay, _ := NewProxyRelay(up.URL("user:wrong"))
	relay.Start()
	defer relay.Stop()
	c := dialRelay(t, relay.Addr())
	io.WriteString(c, "CONNECT example.com:80 HTTP/1.1\r\nHost: example.com:80\r\n\r\n")
	head, _ := readResponse(t, c)
	c.Close()
	if !strings.Contains(head, "502") {
		t.Fatalf("wrong credentials should give 502, got %q", head)
	}

	// Unreachable upstream.
	ln, _ := net.Listen("tcp", "127.0.0.1:0")
	deadAddr := ln.Addr().String()
	ln.Close()
	relay2, _ := NewProxyRelay("http://" + deadAddr)
	relay2.Start()
	defer relay2.Stop()
	c = dialRelay(t, relay2.Addr())
	io.WriteString(c, "CONNECT example.com:80 HTTP/1.1\r\nHost: example.com:80\r\n\r\n")
	head, _ = readResponse(t, c)
	c.Close()
	if !strings.Contains(head, "502") {
		t.Fatalf("unreachable upstream should give 502, got %q", head)
	}

	// Malformed request.
	c = dialRelay(t, relay.Addr())
	io.WriteString(c, "GARBAGE\r\n\r\n")
	head, _ = readResponse(t, c)
	c.Close()
	if !strings.Contains(head, "400") {
		t.Fatalf("malformed request should give 400, got %q", head)
	}
}

func TestRelayPlainHTTPFilteringAndNoCrossOriginReuse(t *testing.T) {
	var mu sync.Mutex
	var gotMethod, gotURI, gotBody, gotHeaders string
	origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		data, _ := io.ReadAll(r.Body)
		mu.Lock()
		gotMethod, gotURI, gotBody = r.Method, r.RequestURI, string(data)
		gotHeaders = fmt.Sprintf("%v", r.Header)
		mu.Unlock()
		io.WriteString(w, "origin-ok")
	}))
	defer origin.Close()
	originURL, _ := url.Parse(origin.URL)

	up := startTestUpstream(t, "")
	relay, _ := NewProxyRelay(up.URL(""))
	relay.Start()
	defer relay.Stop()

	c := dialRelay(t, relay.Addr())
	fmt.Fprintf(c, "POST %s/echo?x=1 HTTP/1.1\r\nHost: 127.0.0.1\r\n"+
		"Proxy-Connection: keep-alive\r\nProxy-Authorization: Basic abc\r\nKeep-Alive: timeout=5\r\nConnection: keep-alive\r\n"+
		"X-Custom: yes\r\nContent-Length: 5\r\n\r\nhello", origin.URL)
	head, body := readResponse(t, c)
	if !strings.Contains(head, "200 OK") || body != "origin-ok" {
		t.Fatalf("unexpected proxy response: %q %q", head, body)
	}
	c.Close()

	mu.Lock()
	method, uri, reqBody, headers := gotMethod, gotURI, gotBody, gotHeaders
	mu.Unlock()
	if method != "POST" || uri != "/echo?x=1" || reqBody != "hello" {
		t.Fatalf("origin got %s %s %q", method, uri, reqBody)
	}
	lower := strings.ToLower(headers)
	if strings.Contains(lower, "proxy-connection") || strings.Contains(lower, "proxy-authorization") || strings.Contains(lower, "keep-alive") {
		t.Fatalf("hop headers leaked upstream: %s", headers)
	}
	if !strings.Contains(headers, "X-Custom") {
		t.Fatalf("custom header missing: %s", headers)
	}
	up.mu.Lock()
	reqs := append([]string(nil), up.requests...)
	up.mu.Unlock()
	if len(reqs) == 0 || !strings.HasPrefix(reqs[0], "CONNECT "+originURL.Host+" HTTP/1.1") {
		t.Fatalf("upstream did not receive CONNECT to origin: %v", reqs)
	}

	// A second request on the same client connection must not reuse the tunnel.
	io.WriteString(c, "GET http://example.invalid/ HTTP/1.1\r\nHost: example.invalid\r\n\r\n")
	// Connection was already closed by the relay after the first request.
	c.Close()
}

func TestRelayHTTPSUpstreamBadCertFailsClosed(t *testing.T) {
	var hits atomic.Int32
	tlsSrv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		w.WriteHeader(200)
	}))
	tlsSrv.StartTLS()
	defer tlsSrv.Close()
	upURL := "https://user:secret@" + strings.TrimPrefix(tlsSrv.URL, "https://")

	relay, err := NewProxyRelay(upURL)
	if err != nil {
		t.Fatal(err)
	}
	relay.Start()
	defer relay.Stop()
	c := dialRelay(t, relay.Addr())
	io.WriteString(c, "CONNECT example.com:443 HTTP/1.1\r\nHost: example.com:443\r\n\r\n")
	head, _ := readResponse(t, c)
	c.Close()
	if !strings.Contains(head, "502") {
		t.Fatalf("TLS cert failure must give 502, got %q", head)
	}
	if hits.Load() != 0 {
		t.Fatal("TLS upstream handler should not have received plaintext fallback")
	}
}

func TestRelayHTTPSUpstreamFallsBackOnlyOnPlaintextPeer(t *testing.T) {
	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		io.WriteString(w, "ok")
	}))
	defer target.Close()
	targetURL, _ := url.Parse(target.URL)
	up := startTestUpstream(t, "user:pw")
	// Point an https:// proxy URL at a plaintext HTTP proxy.
	relay, _ := NewProxyRelay("https://" + "user:pw@" + up.ln.Addr().String())
	relay.Start()
	defer relay.Stop()

	c := dialRelay(t, relay.Addr())
	fmt.Fprintf(c, "CONNECT %s HTTP/1.1\r\nHost: %s\r\n\r\n", targetURL.Host, targetURL.Host)
	br := bufio.NewReader(c)
	status, _ := br.ReadString('\n')
	if !strings.Contains(status, "200") {
		t.Fatalf("expected fallback CONNECT 200, got %q", status)
	}
	br.ReadString('\n')
	fmt.Fprintf(c, "GET / HTTP/1.1\r\nHost: %s\r\nConnection: close\r\n\r\n", targetURL.Host)
	data, _ := io.ReadAll(br)
	c.Close()
	if !strings.Contains(string(data), "ok") {
		t.Fatalf("expected tunneled body, got %q", data)
	}
}

func TestRelayHTTPSilentProxyNeverReceivesCleartextCreds(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	received := make(chan []byte, 1)
	go func() {
		c, err := ln.Accept()
		if err != nil {
			return
		}
		buf := make([]byte, 512)
		n, _ := c.Read(buf)
		received <- append([]byte(nil), buf[:n]...)
		c.Close()
		ln.Close()
	}()
	relay, _ := NewProxyRelay("https://" + "user:supersecret@" + ln.Addr().String())
	relay.Start()
	defer relay.Stop()
	c := dialRelay(t, relay.Addr())
	io.WriteString(c, "CONNECT example.com:443 HTTP/1.1\r\nHost: example.com:443\r\n\r\n")
	head, _ := readResponse(t, c)
	c.Close()
	if !strings.Contains(head, "502") {
		t.Fatalf("silent proxy should yield 502, got %q", head)
	}
	select {
	case data := <-received:
		if strings.Contains(string(data), "CONNECT") || strings.Contains(string(data), "supersecret") || strings.Contains(string(data), "Authorization") {
			t.Fatalf("cleartext credentials or request sent to https proxy: %q", data)
		}
		if len(data) == 0 || data[0] != 0x16 {
			t.Fatalf("expected TLS ClientHello first byte 0x16, got %q", data)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("silent proxy did not receive data")
	}
}

func TestRelayRegistryRefcount(t *testing.T) {
	rg := NewRelayRegistry()
	up := "socks5://user:pass@127.0.0.1:1080"
	u1, err := rg.Acquire(up)
	if err != nil {
		t.Fatal(err)
	}
	if rg.RefCount(up) != 1 {
		t.Fatalf("refcount = %d", rg.RefCount(up))
	}
	u2, err := rg.Acquire(up)
	if err != nil {
		t.Fatal(err)
	}
	if u1 != u2 || rg.RefCount(up) != 2 {
		t.Fatalf("relay not reused: %s %s refs=%d", u1, u2, rg.RefCount(up))
	}
	host, _, _ := net.SplitHostPort(strings.TrimPrefix(u1, "http://"))
	if host != "127.0.0.1" {
		t.Fatalf("relay not loopback: %s", u1)
	}
	rg.Release(up)
	if rg.RefCount(up) != 1 {
		t.Fatal("relay should still be referenced once")
	}
	conn, err := net.DialTimeout("tcp", strings.TrimPrefix(u1, "http://"), time.Second)
	if err != nil {
		t.Fatalf("relay stopped while still referenced: %v", err)
	}
	conn.Close()
	rg.Release(up)
	if rg.RefCount(up) != 0 {
		t.Fatal("relay should be removed at zero refs")
	}
	if conn, err := net.DialTimeout("tcp", strings.TrimPrefix(u1, "http://"), 100*time.Millisecond); err == nil {
		conn.Close()
		t.Fatal("relay listener still open after final release")
	}
	// Re-acquiring starts a fresh relay.
	u3, err := rg.Acquire(up)
	if err != nil || rg.RefCount(up) != 1 {
		t.Fatalf("re-acquire failed: %v", err)
	}
	rg.CloseAll()
	if rg.RefCount(up) != 0 {
		t.Fatal("CloseAll left entries")
	}
	if conn, err := net.DialTimeout("tcp", strings.TrimPrefix(u3, "http://"), 100*time.Millisecond); err == nil {
		conn.Close()
		t.Fatal("CloseAll did not stop relay")
	}
}

func TestParseRelayTargetAndBlockedHost(t *testing.T) {
	method, host, port, origin, err := parseRelayTarget("CONNECT [::1]:8443 HTTP/1.1")
	if err != nil || method != "CONNECT" || host != "::1" || port != 8443 {
		t.Fatalf("ipv6 CONNECT parsed: %s %s %d %v", method, host, port, err)
	}
	method, host, port, origin, err = parseRelayTarget("GET http://example.com:8080/a/b?q=1 HTTP/1.1")
	if err != nil || method != "GET" || host != "example.com" || port != 8080 || origin != "GET /a/b?q=1 HTTP/1.1" {
		t.Fatalf("absolute-form parsed: %s %s %d %q %v", method, host, port, origin, err)
	}
	if _, _, _, _, err := parseRelayTarget("GET /relative HTTP/1.1"); err == nil {
		t.Fatal("relative proxy request should fail")
	}
	for _, p := range []string{"https://x", "socks4://x", "socks5://x", "http://user:pw@x"} {
		if !needsRelay(p) {
			t.Errorf("needsRelay(%q) = false", p)
		}
	}
	for _, p := range []string{"", "http://x:8080", "http://:pw@x"} {
		if needsRelay(p) {
			t.Errorf("needsRelay(%q) = true", p)
		}
	}
}

func withOneShotTCPServer(t *testing.T, serve func(net.Conn) error) (string, <-chan error) {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() {
		c, err := ln.Accept()
		if err != nil {
			done <- err
			return
		}
		defer c.Close()
		done <- serve(c)
	}()
	t.Cleanup(func() { ln.Close() })
	return ln.Addr().String(), done
}

func waitServer(t *testing.T, done <-chan error) {
	t.Helper()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("fake proxy server error: %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("fake proxy server did not finish")
	}
}

func readCString(r *bufio.Reader) (string, error) {
	s, err := r.ReadString(0)
	if err != nil {
		return "", err
	}
	return strings.TrimSuffix(s, "\x00"), nil
}

func TestRelaySocks4Connect(t *testing.T) {
	ctx := context.Background()
	t.Run("hostname with username", func(t *testing.T) {
		addr, done := withOneShotTCPServer(t, func(c net.Conn) error {
			br := bufio.NewReader(c)
			head := make([]byte, 8)
			if _, err := io.ReadFull(br, head); err != nil {
				return err
			}
			if head[0] != 4 || head[1] != 1 || head[2] != 0x1f || head[3] != 0x90 || head[4] != 0 || head[5] != 0 || head[6] != 0 || head[7] != 1 {
				return fmt.Errorf("unexpected header %v", head)
			}
			user, err := readCString(br)
			if err != nil || user != "alice" {
				return fmt.Errorf("user = %q err=%v", user, err)
			}
			host, err := readCString(br)
			if err != nil || host != "example.com" {
				return fmt.Errorf("host = %q err=%v", host, err)
			}
			_, err = c.Write([]byte{0, 0x5a, 0, 0, 0, 0, 0, 0})
			return err
		})
		u, _ := url.Parse("socks4://alice@" + addr)
		conn, err := socks4Connect(ctx, u, "example.com", 8080)
		if err != nil {
			t.Fatalf("socks4Connect: %v", err)
		}
		conn.Close()
		waitServer(t, done)
	})
	t.Run("ipv4 target", func(t *testing.T) {
		addr, done := withOneShotTCPServer(t, func(c net.Conn) error {
			br := bufio.NewReader(c)
			head := make([]byte, 8)
			if _, err := io.ReadFull(br, head); err != nil {
				return err
			}
			if string(head[4:8]) != string([]byte{1, 2, 3, 4}) {
				return fmt.Errorf("unexpected ip %v", head[4:8])
			}
			user, err := readCString(br)
			if err != nil || user != "" {
				return fmt.Errorf("user = %q err=%v", user, err)
			}
			_, err = c.Write([]byte{0, 0x5a, 0, 0, 0, 0, 0, 0})
			return err
		})
		u, _ := url.Parse("socks4://" + addr)
		conn, err := socks4Connect(ctx, u, "1.2.3.4", 80)
		if err != nil {
			t.Fatalf("socks4Connect ipv4: %v", err)
		}
		conn.Close()
		waitServer(t, done)
	})
	t.Run("rejected", func(t *testing.T) {
		addr, done := withOneShotTCPServer(t, func(c net.Conn) error {
			br := bufio.NewReader(c)
			head := make([]byte, 8)
			if _, err := io.ReadFull(br, head); err != nil {
				return err
			}
			_, _ = readCString(br)
			_, _ = readCString(br)
			_, err := c.Write([]byte{0, 0x5b, 0, 0, 0, 0, 0, 0})
			return err
		})
		u, _ := url.Parse("socks4://" + addr)
		if _, err := socks4Connect(ctx, u, "example.com", 80); err == nil || !strings.Contains(err.Error(), "rejected") {
			t.Fatalf("rejected socks4 err = %v", err)
		}
		waitServer(t, done)
	})
	t.Run("dial failure", func(t *testing.T) {
		ln, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		addr := ln.Addr().String()
		ln.Close()
		u, _ := url.Parse("socks4://" + addr)
		if _, err := socks4Connect(ctx, u, "example.com", 80); err == nil {
			t.Fatal("closed socks4 proxy should fail")
		}
	})
}

func readSocks5Greeting(c net.Conn) ([]byte, error) {
	head := make([]byte, 2)
	if _, err := io.ReadFull(c, head); err != nil {
		return nil, err
	}
	methods := make([]byte, int(head[1]))
	if _, err := io.ReadFull(c, methods); err != nil {
		return nil, err
	}
	if head[0] != 5 {
		return nil, fmt.Errorf("bad version %d", head[0])
	}
	return methods, nil
}

func readSocks5Request(c net.Conn) (string, int, error) {
	head := make([]byte, 4)
	if _, err := io.ReadFull(c, head); err != nil {
		return "", 0, err
	}
	var host string
	switch head[3] {
	case 1:
		ip := make([]byte, 4)
		if _, err := io.ReadFull(c, ip); err != nil {
			return "", 0, err
		}
		host = net.IP(ip).String()
	case 4:
		ip := make([]byte, 16)
		if _, err := io.ReadFull(c, ip); err != nil {
			return "", 0, err
		}
		host = net.IP(ip).String()
	case 3:
		lb := make([]byte, 1)
		if _, err := io.ReadFull(c, lb); err != nil {
			return "", 0, err
		}
		name := make([]byte, int(lb[0]))
		if _, err := io.ReadFull(c, name); err != nil {
			return "", 0, err
		}
		host = string(name)
	default:
		return "", 0, fmt.Errorf("bad atyp %d", head[3])
	}
	port := make([]byte, 2)
	if _, err := io.ReadFull(c, port); err != nil {
		return "", 0, err
	}
	if head[0] != 5 || head[1] != 1 {
		return "", 0, fmt.Errorf("bad request head %v", head)
	}
	return host, int(port[0])<<8 | int(port[1]), nil
}

func socks5SuccessReply() []byte {
	return []byte{5, 0, 0, 1, 127, 0, 0, 1, 0, 80}
}

func TestRelaySocks5Connect(t *testing.T) {
	ctx := context.Background()
	t.Run("no auth domain", func(t *testing.T) {
		addr, done := withOneShotTCPServer(t, func(c net.Conn) error {
			methods, err := readSocks5Greeting(c)
			if err != nil || len(methods) != 1 || methods[0] != 0 {
				return fmt.Errorf("methods=%v err=%v", methods, err)
			}
			if _, err := c.Write([]byte{5, 0}); err != nil {
				return err
			}
			host, port, err := readSocks5Request(c)
			if err != nil || host != "example.com" || port != 443 {
				return fmt.Errorf("request host=%q port=%d err=%v", host, port, err)
			}
			_, err = c.Write(socks5SuccessReply())
			return err
		})
		u, _ := url.Parse("socks5://" + addr)
		conn, err := socks5Connect(ctx, u, "example.com", 443)
		if err != nil {
			t.Fatalf("socks5Connect domain: %v", err)
		}
		conn.Close()
		waitServer(t, done)
	})
	t.Run("ipv4 and ipv6 targets", func(t *testing.T) {
		for _, host := range []string{"1.2.3.4", "2001:db8::1"} {
			addr, done := withOneShotTCPServer(t, func(c net.Conn) error {
				if _, err := readSocks5Greeting(c); err != nil {
					return err
				}
				if _, err := c.Write([]byte{5, 0}); err != nil {
					return err
				}
				gotHost, port, err := readSocks5Request(c)
				if err != nil || gotHost != host || port != 8080 {
					return fmt.Errorf("host=%q port=%d err=%v", gotHost, port, err)
				}
				_, err = c.Write(socks5SuccessReply())
				return err
			})
			u, _ := url.Parse("socks5://" + addr)
			conn, err := socks5Connect(ctx, u, host, 8080)
			if err != nil {
				t.Fatalf("socks5Connect %s: %v", host, err)
			}
			conn.Close()
			waitServer(t, done)
		}
	})
	t.Run("username password auth", func(t *testing.T) {
		addr, done := withOneShotTCPServer(t, func(c net.Conn) error {
			methods, err := readSocks5Greeting(c)
			if err != nil || len(methods) != 2 || methods[0] != 0 || methods[1] != 2 {
				return fmt.Errorf("methods=%v err=%v", methods, err)
			}
			if _, err := c.Write([]byte{5, 2}); err != nil {
				return err
			}
			ver := make([]byte, 1)
			if _, err := io.ReadFull(c, ver); err != nil || ver[0] != 1 {
				return fmt.Errorf("auth version %v err=%v", ver, err)
			}
			ulen := make([]byte, 1)
			_, _ = io.ReadFull(c, ulen)
			user := make([]byte, int(ulen[0]))
			_, _ = io.ReadFull(c, user)
			plen := make([]byte, 1)
			_, _ = io.ReadFull(c, plen)
			pass := make([]byte, int(plen[0]))
			_, _ = io.ReadFull(c, pass)
			if string(user) != "alice" || string(pass) != "secret" {
				return fmt.Errorf("creds = %q/%q", user, pass)
			}
			if _, err := c.Write([]byte{1, 0}); err != nil {
				return err
			}
			host, port, err := readSocks5Request(c)
			if err != nil || host != "example.com" || port != 443 {
				return fmt.Errorf("request host=%q port=%d err=%v", host, port, err)
			}
			_, err = c.Write(socks5SuccessReply())
			return err
		})
		u, _ := url.Parse("socks5://alice:secret@" + addr)
		conn, err := socks5Connect(ctx, u, "example.com", 443)
		if err != nil {
			t.Fatalf("socks5Connect auth: %v", err)
		}
		conn.Close()
		waitServer(t, done)
	})
	t.Run("protocol errors", func(t *testing.T) {
		cases := []struct {
			name  string
			url   string
			host  string
			serve func(net.Conn) error
			want  string
		}{
			{
				name: "bad greeting version", url: "socks5://", host: "example.com",
				serve: func(c net.Conn) error {
					buf := make([]byte, 3)
					_, _ = io.ReadFull(c, buf)
					_, err := c.Write([]byte{4, 0})
					return err
				},
				want: "invalid version",
			},
			{
				name: "no acceptable auth", url: "socks5://", host: "example.com",
				serve: func(c net.Conn) error {
					_, _ = readSocks5Greeting(c)
					_, err := c.Write([]byte{5, 0xff})
					return err
				},
				want: "no acceptable auth method",
			},
			{
				name: "auth rejected", url: "socks5://alice:secret@", host: "example.com",
				serve: func(c net.Conn) error {
					_, _ = readSocks5Greeting(c)
					if _, err := c.Write([]byte{5, 2}); err != nil {
						return err
					}
					head := make([]byte, 2)
					_, _ = io.ReadFull(c, head)
					user := make([]byte, int(head[1]))
					_, _ = io.ReadFull(c, user)
					plen := make([]byte, 1)
					_, _ = io.ReadFull(c, plen)
					pass := make([]byte, int(plen[0]))
					_, _ = io.ReadFull(c, pass)
					_, err := c.Write([]byte{1, 1})
					return err
				},
				want: "authentication failed",
			},
			{
				name: "authentication required without creds", url: "socks5://", host: "example.com",
				serve: func(c net.Conn) error {
					_, _ = readSocks5Greeting(c)
					_, err := c.Write([]byte{5, 2})
					return err
				},
				want: "requires authentication",
			},
			{
				name: "connect rejected", url: "socks5://", host: "example.com",
				serve: func(c net.Conn) error {
					_, _ = readSocks5Greeting(c)
					if _, err := c.Write([]byte{5, 0}); err != nil {
						return err
					}
					_, _, _ = readSocks5Request(c)
					_, err := c.Write([]byte{5, 1, 0, 1, 0, 0, 0, 0, 0, 0})
					return err
				},
				want: "connect failed with code 1",
			},
			{
				name: "invalid address type", url: "socks5://", host: "example.com",
				serve: func(c net.Conn) error {
					_, _ = readSocks5Greeting(c)
					if _, err := c.Write([]byte{5, 0}); err != nil {
						return err
					}
					head := make([]byte, 4)
					_, _ = io.ReadFull(c, head)
					tail := make([]byte, len("example.com")+2)
					_, _ = io.ReadFull(c, tail)
					_, err := c.Write([]byte{5, 0, 0, 9})
					return err
				},
				want: "invalid address type",
			},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				addr, done := withOneShotTCPServer(t, tc.serve)
				u, _ := url.Parse(tc.url + addr)
				_, err := socks5Connect(ctx, u, tc.host, 443)
				if err == nil || !strings.Contains(err.Error(), tc.want) {
					t.Fatalf("socks5Connect error = %v, want %q", err, tc.want)
				}
				waitServer(t, done)
			})
		}
	})
	t.Run("hostname too long and dial failure", func(t *testing.T) {
		ln, _ := net.Listen("tcp", "127.0.0.1:0")
		closedAddr := ln.Addr().String()
		ln.Close()
		u, _ := url.Parse("socks5://" + closedAddr)
		if _, err := socks5Connect(ctx, u, "example.com", 80); err == nil {
			t.Fatal("closed socks5 proxy should fail")
		}
		addr, done := withOneShotTCPServer(t, func(c net.Conn) error {
			_, _ = readSocks5Greeting(c)
			if _, err := c.Write([]byte{5, 0}); err != nil {
				return err
			}
			head := make([]byte, 3)
			_, _ = io.ReadFull(c, head)
			return nil
		})
		u, _ = url.Parse("socks5://" + addr)
		if _, err := socks5Connect(ctx, u, strings.Repeat("a", 300), 80); err == nil || !strings.Contains(err.Error(), "hostname too long") {
			t.Fatalf("long hostname err = %v", err)
		}
		waitServer(t, done)
	})
}

func TestRelayMiscHelpers(t *testing.T) {
	if got := (&plaintextPeerError{err: errors.New("plain")}).Error(); got != "plain" {
		t.Fatalf("plaintextPeerError = %q", got)
	}
	if !peerSpokePlaintext(errors.New("first record does not look like a tls handshake")) || peerSpokePlaintext(nil) {
		t.Fatal("peerSpokePlaintext mismatch")
	}
	for scheme, want := range map[string]string{"https": "443", "socks4": "1080", "socks5": "1080", "http": "80", "": "80"} {
		if got := defaultPortForScheme(scheme); got != want {
			t.Errorf("defaultPortForScheme(%q) = %q, want %q", scheme, got, want)
		}
	}
	u, _ := url.Parse("http://example.com")
	if got := proxyAddr(u, "8080"); got != "example.com:8080" {
		t.Fatalf("proxyAddr default = %q", got)
	}
	if got := headerContentLength([]string{"Content-Length: 12", "X: 1"}); got != 12 {
		t.Fatalf("headerContentLength = %d", got)
	}
	if got := headerContentLength([]string{"Content-Length: -1", "Content-Length: bad"}); got != -1 && got != 0 {
		t.Fatalf("unexpected headerContentLength = %d", got)
	}
	if got := headerContentLength([]string{"Content-Length: bad"}); got != 0 {
		t.Fatalf("invalid headerContentLength = %d", got)
	}
	if got := headerContentLength([]string{"Content-Length: -2"}); got != 0 {
		t.Fatalf("negative headerContentLength = %d", got)
	}
	br := bufio.NewReader(strings.NewReader(strings.Repeat("a", relayHeadLimit+10) + "\n"))
	if _, err := readHTTPHead(br); err == nil || !strings.Contains(err.Error(), "too large") {
		t.Fatalf("readHTTPHead too large = %v", err)
	}
	if _, err := readHTTPHead(bufio.NewReader(strings.NewReader(""))); err == nil {
		t.Fatal("readHTTPHead EOF should fail")
	}
	if _, _, _, _, err := parseRelayTarget("malformed"); err == nil {
		t.Fatal("malformed proxy line should fail")
	}
	for _, line := range []string{"CONNECT example.com HTTP/1.1", "CONNECT :443 HTTP/1.1", "CONNECT example.com:0 HTTP/1.1", "GET http://example.com:bad/ HTTP/1.1", "GET ftp://example.com/ HTTP/1.1"} {
		if _, _, _, _, err := parseRelayTarget(line); err == nil {
			t.Errorf("parseRelayTarget(%q) should fail", line)
		}
	}
	_, host, port, origin, err := parseRelayTarget("GET http://example.com HTTP/1.1")
	if err != nil || host != "example.com" || port != 80 || origin != "GET / HTTP/1.1" {
		t.Fatalf("parseRelayTarget default = %q %d %q %v", host, port, origin, err)
	}
	if _, err := openUpstream(context.Background(), "ftp://proxy", "example.com", 80); err == nil {
		t.Fatal("unsupported openUpstream scheme should fail")
	}
	rg := NewRelayRegistry()
	rg.Release("missing")
	rg.CloseAll()
	if rg.RefCount("missing") != 0 {
		t.Fatal("missing refcount should be 0")
	}
}
