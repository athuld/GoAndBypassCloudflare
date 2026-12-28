package goandbypasscloudflare

import (
	"context"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

func isFlareOuterHTMLRequest(req fakeCDPRequest) bool {
	if req.Method != "Runtime.evaluate" {
		return false
	}
	expr, _ := paramsMap(req.Params)["expression"].(string)
	return strings.Contains(expr, "outerHTML")
}

func TestFlareRequestWaitsForFullBodyBeforeReturningAndCaching(t *testing.T) {
	fullHTML := "<html><head><title>Example Domain</title></head><body>full body</body></html>"
	headOnly := "<html><head><title>Example Domain</title></head></html>"
	challengeHTML := `<html><head><title>Just a moment...</title><script>window._cf_chl_opt={}</script></head><body></body></html>`
	cfg := DefaultConfig()
	cfg.CacheEnabled = true
	cfg.CacheFile = filepath.Join(t.TempDir(), "cache.json")
	cfg.CookieTTL = time.Minute
	cfg.ChallengePoll = 5 * time.Millisecond
	cfg.ClickCooldown = 5 * time.Millisecond
	cfg.HTMLSettlePoll = 2 * time.Millisecond
	cfg.HTMLSettleRounds = 2
	cfg.HTMLSettleMax = 200 * time.Millisecond

	var mu sync.Mutex
	outerCalls := 0
	base := flareSuccessHandler("Example Domain", fullHTML, "https://example.com/final")
	handler := func(req fakeCDPRequest) fakeCDPResult {
		if isFlareOuterHTMLRequest(req) {
			expr, _ := paramsMap(req.Params)["expression"].(string)
			isContentState := strings.Contains(expr, "performance.getEntriesByType")
			mu.Lock()
			outerCalls++
			call := outerCalls
			mu.Unlock()
			switch {
			case call <= 2 && isContentState:
				// The first read checks for a hard block; the second enters the
				// challenge solver, which sees the challenge document.
				return fakeCDPResult{Result: evalResponse(map[string]any{"title": "Just a moment...", "html": challengeHTML, "status": 200})}
			case call == 3 && isContentState:
				// Challenge title changed, but the new body has not arrived yet.
				return fakeCDPResult{Result: evalResponse(map[string]any{"title": "Example Domain", "html": headOnly, "status": 200})}
			case call == 4 && !isContentState:
				return fakeCDPResult{Result: evalResponse(headOnly)}
			case !isContentState:
				return fakeCDPResult{Result: evalResponse(fullHTML)}
			}
		}
		return base(req)
	}
	b := startFlareFakeBypasser(t, cfg, handler)
	ctx := context.Background()
	rawURL := "https://example.com/page"
	res, err := b.FlareRequest(ctx, FlareRequestOptions{URL: rawURL, Method: "GET", MaxTimeout: 5 * time.Second})
	if err != nil || res == nil {
		t.Fatalf("FlareRequest = %+v, %v", res, err)
	}
	if res.HTML != fullHTML {
		t.Fatalf("FlareRequest returned incomplete HTML (%d bytes): %q", len(res.HTML), res.HTML)
	}
	cached := b.responses.Get(responseCacheKey("flare", rawURL, ""))
	if cached == nil || cached.HTML != fullHTML {
		t.Fatalf("response cache stored incomplete HTML: %+v", cached)
	}
	res2, err := b.FlareRequest(ctx, FlareRequestOptions{URL: rawURL, Method: "GET", MaxTimeout: 5 * time.Second})
	if err != nil || res2 == nil || res2.HTML != fullHTML {
		t.Fatalf("cached FlareRequest = %+v, %v", res2, err)
	}
}

func TestFlareRequestReturnsStableHTMLReadErrorWithoutCaching(t *testing.T) {
	fullHTML := "<html><head><title>Example Domain</title></head><body>full body</body></html>"
	cfg := DefaultConfig()
	cfg.CacheEnabled = true
	cfg.CacheFile = filepath.Join(t.TempDir(), "cache.json")
	cfg.CookieTTL = time.Minute
	cfg.HTMLSettleRounds = 0

	var mu sync.Mutex
	outerCalls := 0
	base := flareSuccessHandler("Example Domain", fullHTML, "https://example.com/final")
	handler := func(req fakeCDPRequest) fakeCDPResult {
		if isFlareOuterHTMLRequest(req) {
			mu.Lock()
			outerCalls++
			call := outerCalls
			mu.Unlock()
			if call <= 2 {
				return fakeCDPResult{Result: evalResponse(map[string]any{"title": "Example Domain", "html": fullHTML, "status": 200})}
			}
			return fakeCDPResult{Error: &cdpError{Code: -32000, Message: "html read failed"}}
		}
		return base(req)
	}
	b := startFlareFakeBypasser(t, cfg, handler)
	rawURL := "https://example.com/page"
	res, err := b.FlareRequest(context.Background(), FlareRequestOptions{URL: rawURL, Method: "GET", MaxTimeout: 5 * time.Second})
	if err == nil || !strings.Contains(err.Error(), "html read failed") {
		t.Fatalf("FlareRequest error = %v, result = %+v; want html read failure", err, res)
	}
	if res != nil {
		t.Fatalf("FlareRequest returned result alongside HTML read error: %+v", res)
	}
	if b.responses != nil && b.responses.Get(responseCacheKey("flare", rawURL, "")) != nil {
		t.Fatal("FlareRequest cached a response after HTML read error")
	}
	if b.Cache.Len() != 0 {
		t.Fatalf("FlareRequest cached cookies after HTML read error: %d", b.Cache.Len())
	}
}

func TestFlareRequestDoesNotCacheBodylessHTML(t *testing.T) {
	headOnly := "<html><head><title>Example Domain</title></head></html>"
	cfg := DefaultConfig()
	cfg.CacheEnabled = true
	cfg.CacheFile = filepath.Join(t.TempDir(), "cache.json")
	cfg.CookieTTL = time.Minute
	cfg.HTMLSettleRounds = 0 // Disable settle polling so the bodyless snapshot is returned immediately.
	cfg.ChallengePoll = 5 * time.Millisecond
	cfg.ClickCooldown = 5 * time.Millisecond
	base := flareSuccessHandler("Example Domain", headOnly, "https://example.com/final")
	handler := func(req fakeCDPRequest) fakeCDPResult {
		if isFlareOuterHTMLRequest(req) {
			expr, _ := paramsMap(req.Params)["expression"].(string)
			if strings.Contains(expr, "performance.getEntriesByType") {
				return fakeCDPResult{Result: evalResponse(map[string]any{"title": "Example Domain", "html": headOnly, "status": 200})}
			}
			return fakeCDPResult{Result: evalResponse(headOnly)}
		}
		return base(req)
	}
	b := startFlareFakeBypasser(t, cfg, handler)
	rawURL := "https://example.com/page"
	res, err := b.FlareRequest(context.Background(), FlareRequestOptions{URL: rawURL, Method: "GET", MaxTimeout: 5 * time.Second})
	if err != nil || res == nil {
		t.Fatalf("FlareRequest = %+v, %v", res, err)
	}
	if res.HTML != headOnly || res.StatusCode != 200 {
		t.Fatalf("unexpected bodyless result: %+v", res)
	}
	if b.responses != nil {
		if cached := b.responses.Get(responseCacheKey("flare", rawURL, "")); cached != nil {
			t.Fatalf("FlareRequest cached bodyless HTML: %+v", cached)
		}
	}
}
