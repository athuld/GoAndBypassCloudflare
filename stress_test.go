package goandbypasscloudflare

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

type stressBackend struct {
	calls    atomic.Int64
	cleanups atomic.Int64
}

func (s *stressBackend) GetOrGenerateCookies(context.Context, string, string, bool) (*BrowserData, error) {
	s.calls.Add(1)
	return &BrowserData{UserAgent: "StressUA", Cookies: map[string]string{"cf_clearance": "stress"}}, nil
}

func (s *stressBackend) GetOrGenerateHTML(_ context.Context, rawURL, _ string, _ bool) (*BrowserData, error) {
	s.calls.Add(1)
	return &BrowserData{
		HTML:      "<html><title>Stress</title></html>",
		URL:       rawURL,
		UserAgent: "StressUA",
		Cookies:   map[string]string{"cf_clearance": "stress"},
	}, nil
}

func (s *stressBackend) FetchBytes(_ context.Context, rawURL, _ string, _ bool) (*BrowserData, error) {
	s.calls.Add(1)
	return &BrowserData{
		Body:        []byte(`{"stress":true}`),
		StatusCode:  http.StatusOK,
		ContentType: "application/json",
		URL:         rawURL,
		UserAgent:   "StressUA",
		Cookies:     map[string]string{"cf_clearance": "stress"},
	}, nil
}

func (s *stressBackend) GetTurnstileToken(context.Context, TurnstileRequest, time.Duration) (*TurnstileToken, error) {
	s.calls.Add(1)
	return &TurnstileToken{Token: "stress-token", UserAgent: "StressUA", ElapsedTime: 0.1}, nil
}

func (s *stressBackend) PoolStats() PoolStats {
	return PoolStats{Total: 1, Available: 1, Browsers: []BrowserStats{{Index: 0, State: "idle"}}}
}

func (s *stressBackend) CacheStats() CacheStats {
	return CacheStats{CachedEntries: 1, TotalHostnames: 1, Hostnames: []string{"example.com"}}
}

func (s *stressBackend) ClearCache() int {
	s.calls.Add(1)
	return 1
}

func (s *stressBackend) CacheEnabled() bool               { return true }
func (s *stressBackend) InvalidateCookies(string, string) {}
func (s *stressBackend) Cleanup()                         { s.cleanups.Add(1) }

func (s *stressBackend) FlareRequest(_ context.Context, opts FlareRequestOptions) (*FlareRequestResult, error) {
	s.calls.Add(1)
	cookies := []CookieInfo{{Name: "cf_clearance", Value: "stress", Domain: ".example.com", Path: "/"}}
	return &FlareRequestResult{
		URL:             opts.URL,
		HTML:            "<html><title>Example Domain</title></html>",
		UserAgent:       "StressUA",
		Cookies:         cookies,
		AllCookies:      cookies,
		ChallengeSolved: true,
	}, nil
}

type stressMirror struct {
	calls    atomic.Int64
	cleanups atomic.Int64
}

func (m *stressMirror) MirrorRequest(_ context.Context, input MirrorInput) (*MirrorResponse, error) {
	m.calls.Add(1)
	status := http.StatusOK
	if input.Path == "/missing" {
		status = http.StatusNotFound
	}
	return &MirrorResponse{
		StatusCode: status,
		Headers:    http.Header{"X-Upstream": []string{"stress"}, "Content-Type": []string{"text/plain"}},
		Body:       MirrorBody("mirrored:" + input.Method + ":" + input.Path),
	}, nil
}

func (m *stressMirror) Cleanup() { m.cleanups.Add(1) }

func stressEnvInt(key string, fallback int) int {
	value, err := strconv.Atoi(os.Getenv(key))
	if err != nil || value < 1 {
		return fallback
	}
	return value
}

func TestStressAllEndpoints(t *testing.T) {
	iterations := stressEnvInt("CF_STRESS_ITERATIONS", 8)
	concurrency := stressEnvInt("CF_STRESS_CONCURRENCY", 8)
	backend := &stressBackend{}
	mirror := &stressMirror{}

	cfg := DefaultConfig()
	cfg.LogLevel = "error"
	baseURL := startClientTestServer(t, NewServer(cfg, backend, mirror))

	authCfg := DefaultConfig()
	authCfg.LogLevel = "error"
	authCfg.AuthToken = "stress-secret"
	authBaseURL := startClientTestServer(t, NewServer(authCfg, backend, mirror))

	client := NewClient(baseURL, "")
	authed := NewClient(authBaseURL, "stress-secret")
	unauthed := NewClient(authBaseURL, "")

	var mu sync.Mutex
	failures := make([]string, 0, 32)
	fail := func(worker, iteration int, format string, args ...any) {
		mu.Lock()
		defer mu.Unlock()
		if len(failures) < 50 {
			failures = append(failures, fmt.Sprintf("worker=%d iteration=%d: %s", worker, iteration, fmt.Sprintf(format, args...)))
		}
	}

	var wg sync.WaitGroup
	for worker := 0; worker < concurrency; worker++ {
		wg.Add(1)
		go func(worker int) {
			defer wg.Done()
			for iteration := 0; iteration < iterations; iteration++ {
				ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
				session := fmt.Sprintf("stress-%d-%d", worker, iteration)

				if health, err := client.Health(ctx); err != nil || health.Status != "ok" {
					fail(worker, iteration, "health: %#v, %v", health, err)
				}
				if index, err := client.Index(ctx); err != nil || index.Msg != "FlareSolverr is ready!" {
					fail(worker, iteration, "index: %#v, %v", index, err)
				}
				if cookies, err := client.Cookies(ctx, CookiesRequest{URL: "https://example.com", Retries: 2, BypassCookieCache: iteration%2 == 0}); err != nil || cookies.Cookies["cf_clearance"] != "stress" {
					fail(worker, iteration, "cookies: %#v, %v", cookies, err)
				}
				if html, err := client.HTML(ctx, HTMLRequest{URL: "https://example.com"}); err != nil || html.HTML == "" || html.CookieCount != 1 || html.UserAgent != "StressUA" {
					fail(worker, iteration, "html: %#v, %v", html, err)
				}
				if fetched, err := client.Fetch(ctx, FetchRequest{URL: "https://example.com/data.json"}); err != nil || fetched.StatusCode != http.StatusOK || string(fetched.Body) != `{"stress":true}` {
					fail(worker, iteration, "fetch: %#v, %v", fetched, err)
				}
				if token, err := client.Turnstile(ctx, TurnstileRequest{URL: "https://example.com", SiteKey: "site"}); err != nil || token.Token != "stress-token" {
					fail(worker, iteration, "turnstile post: %#v, %v", token, err)
				}
				if token, err := client.TurnstileGet(ctx, TurnstileRequest{URL: "https://example.com", SiteKey: "site"}); err != nil || token.Token != "stress-token" {
					fail(worker, iteration, "turnstile get: %#v, %v", token, err)
				}
				if browsers, err := client.Browsers(ctx); err != nil || browsers.Total != 1 {
					fail(worker, iteration, "browsers: %#v, %v", browsers, err)
				}
				if stats, err := client.CacheStats(ctx); err != nil || stats.CachedEntries != 1 {
					fail(worker, iteration, "cache stats: %#v, %v", stats, err)
				}
				if cleared, err := client.ClearCache(ctx); err != nil || cleared.Status != "success" {
					fail(worker, iteration, "cache clear: %#v, %v", cleared, err)
				}
				if spec, err := client.OpenAPI(ctx); err != nil || !strings.Contains(string(spec), "/v1") {
					fail(worker, iteration, "openapi: err=%v", err)
				}
				if docs, err := client.Docs(ctx); err != nil || len(docs) == 0 {
					fail(worker, iteration, "docs: err=%v", err)
				}
				if redoc, err := client.Redoc(ctx); err != nil || len(redoc) == 0 {
					fail(worker, iteration, "redoc: err=%v", err)
				}
				if mirrored, err := client.Mirror(ctx, MirrorInput{
					Method:      http.MethodGet,
					Hostname:    "example.com",
					Path:        "/api/data",
					QueryString: "q=stress",
				}); err != nil || mirrored.StatusCode != http.StatusOK || mirrored.Body.String() != "mirrored:GET:/api/data" {
					fail(worker, iteration, "mirror get: %#v, %v", mirrored, err)
				}
				if mirrored, err := client.Mirror(ctx, MirrorInput{
					Method:      http.MethodPost,
					Hostname:    "example.com",
					Path:        "/api/submit",
					Headers:     http.Header{"X-Stress": []string{"yes"}},
					Body:        []byte("payload"),
					BypassCache: true,
				}); err != nil || mirrored.StatusCode != http.StatusOK {
					fail(worker, iteration, "mirror post: %#v, %v", mirrored, err)
				}
				if mirrored, err := client.Mirror(ctx, MirrorInput{Hostname: "example.com", Path: "/missing"}); err != nil || mirrored.StatusCode != http.StatusNotFound {
					fail(worker, iteration, "mirror upstream 404: %#v, %v", mirrored, err)
				}

				if created, err := client.CreateSession(ctx, session, nil, 0); err != nil || created.Session == nil || *created.Session != session {
					fail(worker, iteration, "session create: %#v, %v", created, err)
				}
				if listed, err := client.ListSessions(ctx); err != nil || listed.Sessions == nil {
					fail(worker, iteration, "session list: %#v, %v", listed, err)
				}
				if got, err := client.RequestGet(ctx, FlareRequest{URL: "https://example.com", Session: session}); err != nil || got.Solution == nil || got.Solution.URL != "https://example.com" || got.Solution.Response == nil {
					fail(worker, iteration, "request get: %#v, %v", got, err)
				}
				postData := "field=value"
				if posted, err := client.RequestPost(ctx, FlareRequest{URL: "https://example.com", Session: session, PostData: &postData}); err != nil || posted.Solution == nil || len(posted.Solution.Cookies) == 0 {
					fail(worker, iteration, "request post: %#v, %v", posted, err)
				}
				if destroyed, err := client.DestroySession(ctx, session); err != nil || destroyed.Status != "ok" {
					fail(worker, iteration, "session destroy: %#v, %v", destroyed, err)
				}

				var apiErr *APIError
				if _, err := client.Cookies(ctx, CookiesRequest{}); !errors.As(err, &apiErr) || apiErr.StatusCode != http.StatusBadRequest {
					fail(worker, iteration, "cookies validation: %v", err)
				}
				apiErr = nil
				if _, err := client.Turnstile(ctx, TurnstileRequest{URL: "https://example.com", SiteKey: " "}); !errors.As(err, &apiErr) || apiErr.StatusCode != http.StatusUnprocessableEntity || len(apiErr.Validation) != 1 {
					fail(worker, iteration, "turnstile validation: %#v, %v", apiErr, err)
				}
				apiErr = nil
				if _, err := client.Mirror(ctx, MirrorInput{}); !errors.As(err, &apiErr) || apiErr.StatusCode != http.StatusBadRequest {
					fail(worker, iteration, "mirror validation: %v", err)
				}
				apiErr = nil
				if resp, err := client.Flare(ctx, FlareRequest{Cmd: "invalid.command"}); err == nil || resp == nil || !resp.IsError() || !errors.As(err, &apiErr) || apiErr.Flare == nil {
					fail(worker, iteration, "flare error: resp=%#v err=%v", resp, err)
				}
				apiErr = nil
				if health, err := unauthed.Health(ctx); err != nil || health.Status != "ok" {
					fail(worker, iteration, "auth public health: %#v, %v", health, err)
				}
				apiErr = nil
				if _, err := unauthed.Index(ctx); !errors.As(err, &apiErr) || apiErr.StatusCode != http.StatusUnauthorized {
					fail(worker, iteration, "auth rejection: %v", err)
				}
				if index, err := authed.Index(ctx); err != nil || index.Msg != "FlareSolverr is ready!" {
					fail(worker, iteration, "auth success: %#v, %v", index, err)
				}

				req, err := http.NewRequestWithContext(ctx, http.MethodPost, baseURL+"/turnstile", strings.NewReader("{"))
				if err == nil {
					req.Header.Set("Content-Type", "application/json")
					var resp *http.Response
					resp, err = http.DefaultClient.Do(req)
					if err == nil {
						body, _ := io.ReadAll(resp.Body)
						resp.Body.Close()
						if resp.StatusCode != http.StatusUnprocessableEntity || !strings.Contains(string(body), "valid dictionary") {
							fail(worker, iteration, "raw invalid JSON: status=%d body=%s", resp.StatusCode, body)
						}
					}
				}
				if err != nil {
					fail(worker, iteration, "raw invalid JSON request: %v", err)
				}

				corsReq, err := http.NewRequestWithContext(ctx, http.MethodOptions, baseURL+"/cookies", nil)
				if err == nil {
					corsReq.Header.Set("Origin", "https://app.example")
					corsReq.Header.Set("Access-Control-Request-Method", http.MethodGet)
					var resp *http.Response
					resp, err = http.DefaultClient.Do(corsReq)
					if err == nil {
						io.Copy(io.Discard, resp.Body)
						resp.Body.Close()
						if resp.StatusCode != http.StatusOK || resp.Header.Get("Access-Control-Allow-Origin") == "" {
							fail(worker, iteration, "cors preflight: status=%d headers=%v", resp.StatusCode, resp.Header)
						}
					}
				}
				if err != nil {
					fail(worker, iteration, "cors request: %v", err)
				}
				cancel()
			}
		}(worker)
	}
	wg.Wait()

	for _, failure := range failures {
		t.Error(failure)
	}
	if backend.calls.Load() == 0 || mirror.calls.Load() == 0 || mirror.cleanups.Load() == 0 {
		t.Fatalf("stress traffic did not reach all backends: backend=%d mirror=%d cleanups=%d", backend.calls.Load(), mirror.calls.Load(), mirror.cleanups.Load())
	}
}
