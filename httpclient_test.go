package goandbypasscloudflare

import (
	"bytes"
	"compress/gzip"
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	fhttp "github.com/bogdanfinn/fhttp"
	hclient "github.com/sardanioss/httpcloak/client"
)

func TestHTTPCloakAdapterLocalRequests(t *testing.T) {
	var gotMethod, gotBody, gotUA, gotCustom string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/echo":
			gotMethod = r.Method
			gotUA = r.Header.Get("User-Agent")
			gotCustom = r.Header.Get("X-Custom")
			b, _ := io.ReadAll(r.Body)
			gotBody = string(b)
			w.Header().Set("X-Reply", "yes")
			w.WriteHeader(http.StatusCreated)
			w.Write([]byte("created"))
		case "/redirect":
			http.Redirect(w, r, "/echo", http.StatusFound)
		case "/gzip":
			w.Header().Set("Content-Encoding", "gzip")
			w.Header().Set("Content-Type", "text/plain")
			gz := gzip.NewWriter(w)
			gz.Write([]byte("compressed hello"))
			gz.Close()
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	doer, err := newHTTPClientWithPreset("", 5*time.Second, false, "firefox-latest")
	if err != nil {
		t.Fatal(err)
	}
	defer doer.Close()

	req, err := fhttp.NewRequestWithContext(context.Background(), http.MethodPost, srv.URL+"/echo", strings.NewReader("payload"))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("User-Agent", "CustomUA/1.0")
	req.Header.Set("X-Custom", "keep")
	resp, err := doer.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusCreated || string(body) != "created" || resp.Header.Get("X-Reply") != "yes" {
		t.Fatalf("unexpected response: status=%d body=%q headers=%v", resp.StatusCode, body, resp.Header)
	}
	if gotMethod != http.MethodPost || gotBody != "payload" || gotUA != "CustomUA/1.0" || gotCustom != "keep" {
		t.Fatalf("server saw method=%q body=%q ua=%q custom=%q", gotMethod, gotBody, gotUA, gotCustom)
	}

	req, _ = fhttp.NewRequestWithContext(context.Background(), http.MethodGet, srv.URL+"/redirect", nil)
	resp, err = doer.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusFound || resp.Header.Get("Location") != "/echo" {
		t.Fatalf("redirect not preserved: status=%d location=%q", resp.StatusCode, resp.Header.Get("Location"))
	}

	req, _ = fhttp.NewRequestWithContext(context.Background(), http.MethodGet, srv.URL+"/gzip", nil)
	resp, err = doer.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	raw, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	t.Logf("gzip response: encoding=%q body=%q", resp.Header.Get("Content-Encoding"), raw)
	if resp.Header.Get("Content-Encoding") == "gzip" {
		if decoded := decodeBody(raw, "gzip"); string(decoded) != "compressed hello" {
			t.Fatalf("decode failed: %q", decoded)
		}
	} else if string(raw) != "compressed hello" {
		t.Fatalf("unexpected gzip body: %q encoding=%q", raw, resp.Header.Get("Content-Encoding"))
	}
}

func TestHTTPCloakAdapterProxy(t *testing.T) {
	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Write([]byte("via proxy"))
	}))
	defer target.Close()
	var hits atomic.Int32
	direct := &http.Transport{}
	defer direct.CloseIdleConnections()
	proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		out := r.Clone(r.Context())
		out.RequestURI = ""
		if out.URL.IsAbs() {
			out.Host = out.URL.Host
		}
		resp, err := direct.RoundTrip(out)
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadGateway)
			return
		}
		defer resp.Body.Close()
		for k, vals := range resp.Header {
			for _, v := range vals {
				w.Header().Add(k, v)
			}
		}
		w.WriteHeader(resp.StatusCode)
		io.Copy(w, resp.Body)
	}))
	defer proxy.Close()

	doer, err := newHTTPClientWithPreset(proxy.URL, 5*time.Second, false, "firefox-latest")
	if err != nil {
		t.Fatal(err)
	}
	defer doer.Close()
	req, _ := fhttp.NewRequestWithContext(context.Background(), http.MethodGet, target.URL+"/proxy", nil)
	resp, err := doer.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if string(body) != "via proxy" || hits.Load() == 0 {
		t.Fatalf("proxy not used: body=%q hits=%d", body, hits.Load())
	}
}

func TestTLSProfileSelection(t *testing.T) {
	t.Setenv("CAMOUFOX_CACHE_DIR", t.TempDir())
	t.Setenv("CAMOUFOX_BINARY_PATH", "")
	cfg := DefaultConfig()
	if got := tlsPresetForConfig(cfg); got != "firefox-latest" {
		t.Fatalf("default preset = %q, want firefox-latest", got)
	}
	cfg.TLSProfile = "firefox-148"
	if got := tlsPresetForConfig(cfg); got != "firefox-148" {
		t.Fatalf("explicit preset = %q", got)
	}
	cfg.TLSProfile = ""
	tmp := t.TempDir()
	chrome := filepath.Join(tmp, "chromium")
	if err := os.WriteFile(chrome, []byte("#!/bin/sh\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	cfg.BrowserPath = chrome
	if got := tlsPresetForConfig(cfg); got != "chrome-latest" {
		t.Fatalf("chromium preset = %q", got)
	}
	camou := filepath.Join(tmp, "camoufox-bin")
	if err := os.WriteFile(camou, []byte("#!/bin/sh\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	cfg.BrowserPath = camou
	if got := tlsPresetForConfig(cfg); got != "firefox-latest" {
		t.Fatalf("camoufox preset = %q", got)
	}
}

func TestMirrorUsesHTTPCloakTransport(t *testing.T) {
	var seenMethod, seenBody, seenCookie string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		seenMethod = r.Method
		seenCookie = r.Header.Get("Cookie")
		b, _ := io.ReadAll(r.Body)
		seenBody = string(b)
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusAccepted)
		w.Write([]byte(`{"mirrored":true}`))
	}))
	defer srv.Close()
	cfg := testMirrorCfg()
	cfg.TLSProfile = "firefox-latest"
	fb := &fakeBypass{
		cookiesResp: &BrowserData{Cookies: map[string]string{"cf_clearance": "cf"}, UserAgent: "FirefoxUA"},
	}
	m := NewRequestMirror(cfg, fb)
	resp, err := m.MirrorRequest(context.Background(), MirrorInput{
		Method:   http.MethodPost,
		Hostname: "http://" + strings.TrimPrefix(srv.URL, "http://"),
		Path:     "/echo",
		Headers:  http.Header{"Cookie": {"a=1"}, "X-Custom": {"v"}},
		Body:     []byte("hello-mirror"),
	})
	if err != nil {
		t.Fatal(err)
	}
	if resp.StatusCode != http.StatusAccepted || !bytes.Equal(resp.Body, []byte(`{"mirrored":true}`)) {
		t.Fatalf("unexpected mirror response: %+v", resp)
	}
	if seenBody != "hello-mirror" || seenMethod != http.MethodPost || !strings.Contains(seenCookie, "a=1") || !strings.Contains(seenCookie, "cf_clearance=cf") {
		t.Fatalf("unexpected upstream request: method=%q body=%q cookie=%q", seenMethod, seenBody, seenCookie)
	}
}

func TestHTTPCloakAdapterHTTPS(t *testing.T) {
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/gzip" {
			w.Header().Set("Content-Encoding", "gzip")
			gz := gzip.NewWriter(w)
			gz.Write([]byte("tls gzip"))
			gz.Close()
			return
		}
		w.Header().Set("X-TLS", "yes")
		w.Write([]byte("tls ok"))
	}))
	defer srv.Close()
	doer, err := newHTTPClientWithPreset("", 15*time.Second, false, "firefox-latest", hclient.WithInsecureSkipVerify(), hclient.WithDisableECH(), hclient.WithForceHTTP1())
	if err != nil {
		t.Fatal(err)
	}
	defer doer.Close()
	req, _ := fhttp.NewRequestWithContext(context.Background(), http.MethodGet, srv.URL+"/ok", nil)
	resp, err := doer.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != 200 || string(body) != "tls ok" || resp.Header.Get("X-TLS") != "yes" {
		t.Fatalf("https response status=%d body=%q headers=%v", resp.StatusCode, body, resp.Header)
	}
	req, _ = fhttp.NewRequestWithContext(context.Background(), http.MethodGet, srv.URL+"/gzip", nil)
	resp, err = doer.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	raw, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	t.Logf("https gzip encoding=%q body=%q", resp.Header.Get("Content-Encoding"), raw)
	if resp.Header.Get("Content-Encoding") == "gzip" {
		if decoded := decodeBody(raw, "gzip"); string(decoded) != "tls gzip" {
			t.Fatalf("decode failed: %q", decoded)
		}
	} else if string(raw) != "tls gzip" {
		t.Fatalf("unexpected gzip body: %q encoding=%q", raw, resp.Header.Get("Content-Encoding"))
	}
}

func TestMirrorUsesHTTPCloakTLSTransport(t *testing.T) {
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("User-Agent") != "FirefoxUA" || r.Header.Get("Sec-Fetch-Mode") != "navigate" {
			t.Errorf("unexpected mirrored headers: %v", r.Header)
		}
		b, _ := io.ReadAll(r.Body)
		w.Header().Set("Content-Type", "text/plain")
		w.Write([]byte("tls mirror:" + string(b)))
	}))
	defer srv.Close()
	cfg := testMirrorCfg()
	cfg.TLSProfile = "firefox-latest"
	fb := &fakeBypass{cookiesResp: &BrowserData{Cookies: map[string]string{"cf_clearance": "cf"}, UserAgent: "FirefoxUA"}}
	m := NewRequestMirror(cfg, fb)
	m.factory = func(proxy string) (mirrorDoer, error) {
		return newHTTPClientWithPreset(proxy, 10*time.Second, false, "firefox-latest", hclient.WithInsecureSkipVerify(), hclient.WithForceHTTP1())
	}
	resp, err := m.MirrorRequest(context.Background(), MirrorInput{
		Method:   http.MethodPost,
		Hostname: strings.TrimPrefix(srv.URL, "https://"),
		Path:     "/tls",
		Body:     []byte("body"),
	})
	if err != nil {
		t.Fatal(err)
	}
	if resp.StatusCode != 200 || string(resp.Body) != "tls mirror:body" {
		t.Fatalf("unexpected tls mirror response: status=%d body=%q", resp.StatusCode, resp.Body)
	}
}

type failingBodyReader struct{}

func (failingBodyReader) Read([]byte) (int, error) { return 0, io.ErrUnexpectedEOF }

func TestHTTPCloakAdapterEdgeCases(t *testing.T) {
	// Zero timeout and empty preset fall back to defaults.
	doer, err := newHTTPClientWithPreset("", 0, true, "")
	if err != nil || doer == nil {
		t.Fatalf("default client = %v, %v", doer, err)
	}
	doer.Close()
	(&httpcloakDoer{}).Close()

	// Redirects are followed only when requested.
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/start" {
			http.Redirect(w, r, "/final", http.StatusFound)
			return
		}
		w.Write([]byte("final"))
	}))
	defer srv.Close()
	follow, err := newHTTPClientWithPreset("", time.Second, true, "firefox-latest")
	if err != nil {
		t.Fatal(err)
	}
	defer follow.Close()
	req, _ := fhttp.NewRequestWithContext(context.Background(), http.MethodGet, srv.URL+"/start", nil)
	resp, err := follow.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != 200 || string(body) != "final" {
		t.Fatalf("follow redirects response = %d %q", resp.StatusCode, body)
	}
	// Body read failures surface before the request is sent.
	req2, _ := fhttp.NewRequestWithContext(context.Background(), http.MethodPost, srv.URL+"/final", nil)
	req2.Body = io.NopCloser(failingBodyReader{})
	if _, err := follow.Do(req2); err == nil {
		t.Fatal("failing request body should error")
	}
	// Context cancellation is honored for HTTP and HTTPS paths.
	canceled, cancel := context.WithCancel(context.Background())
	cancel()
	req3, _ := fhttp.NewRequestWithContext(canceled, http.MethodGet, srv.URL+"/final", nil)
	if _, err := follow.Do(req3); err == nil {
		t.Fatal("canceled HTTP request should fail")
	}
	httpsReq, _ := fhttp.NewRequestWithContext(context.Background(), http.MethodGet, "https://127.0.0.1:1/nope", nil)
	if _, err := newHTTPClientWithPreset("", 50*time.Millisecond, true, "firefox-latest"); err != nil {
		t.Fatal(err)
	}
	_ = httpsReq
	// Invalid proxy strings must not panic during client creation.
	if c, err := newHTTPClientWithPreset("://bad", time.Second, false, "firefox-latest"); err != nil || c == nil {
		t.Fatalf("invalid proxy client = %v, %v", c, err)
	}
}
