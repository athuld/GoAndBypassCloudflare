package goandbypasscloudflare

import (
	"context"
	"io"
	"net"
	"net/http"
	"strings"
	"testing"
	"time"
)

func TestServerStartAndShutdown(t *testing.T) {
	cfg := DefaultConfig()
	bypass := &fakeBypass{pool: PoolStats{Total: 1, Available: 1, Browsers: []BrowserStats{{Index: 0, State: "idle", Jobs: 0}}}}
	mirror := &fakeMirror{}
	server := NewServer(cfg, bypass, mirror)

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := ln.Addr().String()
	ln.Close()

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- server.Start(ctx, addr) }()

	var resp *http.Response
	deadline := time.Now().Add(3 * time.Second)
	for {
		resp, err = http.Get("http://" + addr + "/browsers")
		if err == nil {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("server did not start: %v", err)
		}
		time.Sleep(20 * time.Millisecond)
	}
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != 200 || !strings.Contains(string(body), `"available":1`) {
		t.Fatalf("unexpected /browsers response: %d %s", resp.StatusCode, body)
	}

	cancel()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("Start returned error on shutdown: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("server did not shut down")
	}
	if mirror.cleaned == 0 {
		t.Fatal("mirror cleanup not called on shutdown")
	}
	if bypass.cleanups != 0 {
		t.Fatal("externally supplied bypasser must not be cleaned up by server")
	}
}

func TestServerStartFailsOnBusyPort(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	server := NewServer(DefaultConfig(), &fakeBypass{}, &fakeMirror{})
	if err := server.Start(context.Background(), ln.Addr().String()); err == nil {
		t.Fatal("expected listen error for busy port")
	}
}

func TestRenderTurnstileHTML(t *testing.T) {
	html := RenderTurnstileHTML(`0x"</script><script>alert(1)</script>`, `act"ion`, "cd<ata>", "page'data")
	if strings.Contains(html, `0x"</script>`) || strings.Contains(html, `act"ion`) || strings.Contains(html, "cd<ata>") {
		t.Fatalf("unsafe values interpolated unescaped: %s", html)
	}
	for _, want := range []string{
		"challenges.cloudflare.com/turnstile/v0/api.js?render=explicit",
		`id="turnstile-container"`,
		"window.turnstileToken",
		"window.turnstileError",
		"window.turnstileRendered",
		"turnstile.render('#turnstile-container'",
		"sitekey: ",
		`const action = "act\"ion"`,
		`const cdata = "cd\u003cata\u003e"`,
		"window.cfbParams.chlPageData = pagedata",
		`const pagedata = "page'data"`,
	} {
		if !strings.Contains(html, want) {
			t.Errorf("turnstile HTML missing %q", want)
		}
	}
	plain := RenderTurnstileHTML("key", "", "", "")
	if !strings.Contains(plain, `sitekey: "key"`) || !strings.Contains(plain, "const action = null") ||
		!strings.Contains(plain, "const cdata = null") || !strings.Contains(plain, "const pagedata = null") {
		t.Fatalf("unexpected empty optional fields rendering: %s", plain)
	}
	if !strings.Contains(plain, "window.onload") && !strings.Contains(plain, "DOMContentLoaded") {
		t.Fatal("turnstile bootstrap missing")
	}
}

func TestBrowserDataAndCacheKeyMisc(t *testing.T) {
	if got := originOf("https://example.com:8443/a/b?x=1"); got != "https://example.com:8443/" {
		t.Fatalf("originOf = %q", got)
	}
	if got := buildTargetURL("example.com", "//evil.com/x", "a=1"); got != "https://example.com/evil.com/x?a=1" {
		t.Fatalf("buildTargetURL = %q", got)
	}
	if got := buildTargetURL("http://example.com", "", ""); got != "http://example.com/" {
		t.Fatalf("buildTargetURL empty path = %q", got)
	}
}
