package goandbypasscloudflare

import (
	"context"
	"path/filepath"
	"reflect"
	"testing"
	"time"
)

func TestDashboardCacheObservationPriority(t *testing.T) {
	missCtx := withDashboardCacheObservation(context.Background())
	markDashboardCacheMiss(missCtx)
	if status, source := dashboardCacheResult(missCtx); status != DashboardCacheMiss || source != "" {
		t.Fatalf("miss result = %q/%q", status, source)
	}

	hitCtx := withDashboardCacheObservation(context.Background())
	markDashboardCacheMiss(hitCtx)
	markDashboardCacheHit(hitCtx, "cookies")
	if status, source := dashboardCacheResult(hitCtx); status != DashboardCacheHit || source != "cookies" {
		t.Fatalf("cookie hit result = %q/%q", status, source)
	}
	markDashboardCacheHit(hitCtx, "session")
	markDashboardCacheHit(hitCtx, "response")
	markDashboardCacheHit(hitCtx, "cookies")
	if status, source := dashboardCacheResult(hitCtx); status != DashboardCacheHit || source != "response" {
		t.Fatalf("priority hit result = %q/%q, want response", status, source)
	}

	disabledCtx := withDashboardCacheObservation(context.Background())
	markDashboardCacheMiss(disabledCtx)
	markDashboardCacheDisabled(disabledCtx)
	if status, source := dashboardCacheResult(disabledCtx); status != DashboardCacheDisabled || source != "" {
		t.Fatalf("disabled result = %q/%q", status, source)
	}
	if status, source := dashboardCacheResult(context.Background()); status != "" || source != "" {
		t.Fatalf("unobserved context = %q/%q", status, source)
	}
}

func TestCookieCacheStatsReportsHostnamesAndPersists(t *testing.T) {
	path := filepath.Join(t.TempDir(), "cache.json")
	cache := NewCookieCache(path, true, time.Minute)
	cache.SetWithHostname("Z.Example", "key-z", map[string]string{"cf_clearance": "z"}, "ua", time.Minute, nil)
	cache.SetDetailedForHostname("a.example", "key-a", map[string]string{"cf_clearance": "a"}, "ua", time.Minute, nil, nil, nil)
	cache.Set("legacy-key", map[string]string{"cf_clearance": "l"}, "ua", time.Minute, nil)
	want := []string{"a.example", "legacy-key", "z.example"}
	if stats := cache.Stats(); stats.TotalHostnames != 3 || stats.CachedEntries != 3 || !reflect.DeepEqual(stats.Hostnames, want) {
		t.Fatalf("hostname stats = %+v, want %v", stats, want)
	}
	reloaded := NewCookieCache(path, true, time.Minute)
	if stats := reloaded.Stats(); !reflect.DeepEqual(stats.Hostnames, want) {
		t.Fatalf("reloaded hostname stats = %+v, want %v", stats, want)
	}
}

func TestBypasserRecordsCacheHitMissAndDisabled(t *testing.T) {
	cfg := DefaultConfig()
	cfg.CacheEnabled = true
	cfg.CacheFile = filepath.Join(t.TempDir(), "cache.json")
	b := newUnitBypasser(t, cfg)
	url := "https://cached.example/page"
	key := cacheKey(url, "")
	b.Cache.SetWithHostname("cached.example", key, map[string]string{"cf_clearance": "v"}, "UA", time.Minute, nil)
	b.responses.Set(responseCacheKey("html", url, ""), &BrowserData{
		HTML: "<html>cached</html>", StatusCode: 200, URL: url, UserAgent: "UA",
	}, time.Minute)

	ctxCookies := withDashboardCacheObservation(context.Background())
	if data, err := b.GetOrGenerateCookies(ctxCookies, url, "", false); err != nil || data == nil {
		t.Fatalf("cached cookies = %+v, %v", data, err)
	}
	if status, source := dashboardCacheResult(ctxCookies); status != DashboardCacheHit || source != "cookies" {
		t.Fatalf("cookie lookup cache observation = %q/%q", status, source)
	}

	ctxHTML := withDashboardCacheObservation(context.Background())
	if data, err := b.GetOrGenerateHTML(ctxHTML, url, "", false); err != nil || data == nil || data.HTML != "<html>cached</html>" {
		t.Fatalf("cached html = %+v, %v", data, err)
	}
	if status, source := dashboardCacheResult(ctxHTML); status != DashboardCacheHit || source != "response" {
		t.Fatalf("html lookup cache observation = %q/%q", status, source)
	}

	ctxMiss := withDashboardCacheObservation(context.Background())
	missURL := "https://miss.example/page"
	_, _ = b.runInBrowser(ctxMiss, missURL, "ftp://bad", cacheKey(missURL, ""), true, "html")
	if status, source := dashboardCacheResult(ctxMiss); status != DashboardCacheMiss || source != "" {
		t.Fatalf("miss cache observation = %q/%q", status, source)
	}

	ctxDisabled := withDashboardCacheObservation(context.Background())
	_, _ = b.runInBrowser(ctxDisabled, missURL, "ftp://bad", cacheKey(missURL, ""), true, "html")
	disabledCfg := cfg
	disabledCfg.CacheEnabled = false
	disabledCfg.CacheFile = filepath.Join(t.TempDir(), "disabled.json")
	disabled := newUnitBypasser(t, disabledCfg)
	_, _ = disabled.runInBrowser(ctxDisabled, missURL, "ftp://bad", cacheKey(missURL, ""), true, "html")
	if status, source := dashboardCacheResult(ctxDisabled); status != DashboardCacheDisabled || source != "" {
		t.Fatalf("disabled cache observation = %q/%q", status, source)
	}

	// Flare fast path cache outcomes.
	flareURL := "https://flare.example/page"
	flareKey := cacheKey(flareURL, "")
	details := []CookieInfo{{Name: "cf_clearance", Value: "v"}}
	b.Cache.SetDetailedForHostname("flare.example", flareKey, map[string]string{"cf_clearance": "v"}, "UA", time.Minute, nil, details, details)
	b.responses.Set(responseCacheKey("flare", flareURL, ""), &BrowserData{
		HTML: "<html>flare</html>", StatusCode: 200, URL: flareURL, UserAgent: "UA",
	}, time.Minute)
	ctxFlareHit := withDashboardCacheObservation(context.Background())
	if result, ok := b.tryFlareFastPath(ctxFlareHit, FlareRequestOptions{URL: flareURL, Method: "GET"}); !ok || result == nil {
		t.Fatalf("flare cached response = %+v, %v", result, ok)
	}
	if status, source := dashboardCacheResult(ctxFlareHit); status != DashboardCacheHit || source != "response" {
		t.Fatalf("flare hit observation = %q/%q", status, source)
	}
	ctxFlareMiss := withDashboardCacheObservation(context.Background())
	if result, ok := b.tryFlareFastPath(ctxFlareMiss, FlareRequestOptions{URL: "https://flare-miss.example/page", Method: "GET"}); ok || result != nil {
		t.Fatalf("flare cache miss unexpectedly hit: %+v", result)
	}
	if status, source := dashboardCacheResult(ctxFlareMiss); status != DashboardCacheMiss || source != "" {
		t.Fatalf("flare miss observation = %q/%q", status, source)
	}
	ctxFlareDisabled := withDashboardCacheObservation(context.Background())
	if result, ok := disabled.tryFlareFastPath(ctxFlareDisabled, FlareRequestOptions{URL: flareURL, Method: "GET"}); ok || result != nil {
		t.Fatalf("disabled flare cache unexpectedly hit: %+v", result)
	}
	if status, source := dashboardCacheResult(ctxFlareDisabled); status != DashboardCacheDisabled || source != "" {
		t.Fatalf("flare disabled observation = %q/%q", status, source)
	}
}
