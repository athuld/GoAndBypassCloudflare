package goandbypasscloudflare

import (
	"bufio"
	"encoding/base64"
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

func TestRelayBlocksBraveHosts(t *testing.T) {
	up := startTestUpstream(t, "")
	relay, _ := NewProxyRelay(up.URL(""))
	relay.Start()
	defer relay.Stop()

	for _, host := range []string{"brave.com:443", "sub.brave.com:443", "bravesoftware.com:80", "x.brave.software:443"} {
		c := dialRelay(t, relay.Addr())
		fmt.Fprintf(c, "CONNECT %s HTTP/1.1\r\nHost: %s\r\n\r\n", host, host)
		head, _ := readResponse(t, c)
		c.Close()
		if !strings.Contains(head, "403 Forbidden") {
			t.Fatalf("%s expected 403, got %q", host, head)
		}
	}
	c := dialRelay(t, relay.Addr())
	io.WriteString(c, "GET http://brave.com/ HTTP/1.1\r\nHost: brave.com\r\n\r\n")
	head, _ := readResponse(t, c)
	c.Close()
	if !strings.Contains(head, "403 Forbidden") {
		t.Fatalf("plain request to brave.com expected 403, got %q", head)
	}
	up.mu.Lock()
	n := len(up.requests)
	up.mu.Unlock()
	if n != 0 {
		t.Fatalf("blocked hosts reached upstream: %v", up.requests)
	}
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
	if !isBlockedHost("Brave.COM.", braveDomains) || !isBlockedHost("a.b.brave.com", braveDomains) {
		t.Fatal("brave domains not blocked case-insensitively")
	}
	if isBlockedHost("notbrave.com", braveDomains) || isBlockedHost("brave.company", braveDomains) {
		t.Fatal("unrelated domains incorrectly blocked")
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
