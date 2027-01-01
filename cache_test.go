package goandbypasscloudflare

import (
	"errors"
	"log/slog"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestCacheEntryExpiryAndTimeParsing(t *testing.T) {
	expired := &CacheEntry{expires: time.Now().Add(-time.Second)}
	if !expired.IsExpired() {
		t.Fatal("past entry should be expired")
	}
	live := &CacheEntry{expires: time.Now().Add(time.Hour)}
	if live.IsExpired() {
		t.Fatal("future entry should not be expired")
	}
	for _, raw := range []string{"2026-12-22T10:11:12.123456", "2026-12-22T10:11:12Z", "2026-12-22T10:11:12.5+02:00", "2026-12-22T10:11:12"} {
		if _, err := parseTime(raw); err != nil {
			t.Errorf("parseTime(%q) = %v", raw, err)
		}
	}
	for _, raw := range []string{"", "not-a-time", "2026-13-40T99:00:00"} {
		if _, err := parseTime(raw); err == nil {
			t.Errorf("parseTime(%q) unexpectedly succeeded", raw)
		}
	}
}

func TestCookieCacheEnabledAndNilReceivers(t *testing.T) {
	var nilCache *CookieCache
	if nilCache.Enabled() || nilCache.Get("k") != nil || nilCache.Len() != 0 {
		t.Fatal("nil cache behavior failed")
	}
	if stats := nilCache.Stats(); stats.CachedEntries != 0 || stats.TotalHostnames != 0 || stats.Hostnames == nil {
		t.Fatalf("nil cache stats = %+v", stats)
	}
	nilCache.Set("k", map[string]string{"a": "b"}, "ua", time.Minute, nil)
	nilCache.SetDetailed("k", map[string]string{"a": "b"}, "ua", time.Minute, nil, nil, nil)
	nilCache.Invalidate("k")
	nilCache.ClearExpired()
	nilCache.ClearAll()

	disabled := NewCookieCache("", false)
	if disabled.Enabled() || disabled.file != DEFAULT_CACHE_FILE || disabled.ttl != 29*time.Minute {
		t.Fatalf("disabled defaults = %+v", disabled)
	}
	enabled := NewCookieCache("", true, 0)
	if !enabled.Enabled() || enabled.ttl != 29*time.Minute {
		t.Fatalf("enabled defaults = %+v", enabled)
	}
	custom := NewCookieCache("", true, time.Minute)
	if custom.ttl != time.Minute {
		t.Fatalf("custom ttl = %v", custom.ttl)
	}
	_ = os.Remove(DEFAULT_CACHE_FILE)
}

func TestCookieCacheLoadHandlesMalformedAndPartialEntries(t *testing.T) {
	dir := t.TempDir()
	file := filepath.Join(dir, "cache.json")
	// Malformed JSON should be ignored without panicking.
	if err := os.WriteFile(file, []byte("{bad json"), 0o644); err != nil {
		t.Fatal(err)
	}
	c := NewCookieCache(file, true)
	if c.Len() != 0 {
		t.Fatal("malformed cache loaded entries")
	}
	// Mixed valid, invalid-timestamp, null, and keyless entries.
	content := `{
		"valid": {"cookies":{"a":"b"},"user_agent":"ua","timestamp":"2026-12-22T00:00:00","expires_at":"2099-01-01T00:00:00"},
		"nullentry": null,
		"baddate": {"timestamp":"bad","expires_at":"2099-01-01T00:00:00"},
		"expired": {"key":"expired","cookies":{},"timestamp":"2020-01-01T00:00:00","expires_at":"2020-01-02T00:00:00"}
	}`
	if err := os.WriteFile(file, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
	c2 := NewCookieCache(file, true)
	if c2.Len() != 2 {
		t.Fatalf("expected valid + expired entries, got %d", c2.Len())
	}
	got := c2.Get("valid")
	if got == nil || got.Key != "valid" || got.Cookies["a"] != "b" || got.UserAgent != "ua" {
		t.Fatalf("loaded valid entry = %+v", got)
	}
	if c2.Get("expired") != nil || c2.Len() != 1 {
		t.Fatal("expired loaded entry should be removed on Get")
	}
	// Unreadable directory paths are logged but do not break in-memory operation.
	dirAsFile := filepath.Join(dir, "as-dir")
	if err := os.Mkdir(dirAsFile, 0o755); err != nil {
		t.Fatal(err)
	}
	c3 := NewCookieCache(dirAsFile, true)
	if c3.Len() != 0 {
		t.Fatal("cache opened a directory as a file")
	}
	c3.logger = nil
	c3.logError("test", errors.New("boom"))
	// nil slog logger fallback should not panic.
	c4 := NewCookieCache(filepath.Join(dir, "nil-logger.json"), true)
	c4.logger = nil
	c4.Set("k", map[string]string{"a": "b"}, "ua", time.Minute, nil)
	if c4.Get("k") == nil {
		t.Fatal("cache with nil logger failed")
	}
}

// The solving browser's client hints are stored with its cookies, survive a
// restart, and are absent from entries written without them.
func TestCookieCacheClientHints(t *testing.T) {
	file := filepath.Join(t.TempDir(), "cache.json")
	hints := &ClientHints{Brands: `"Chromium";v="159", "Not/A)Brand";v="8"`, Mobile: "?0", Platform: `"Linux"`}
	c := NewCookieCache(file, true, time.Minute)
	c.SetWithHostnameAndHints("example.com", "with", map[string]string{"cf_clearance": "v"}, "ua", hints, time.Minute, nil)
	c.SetDetailedForHostnameAndHints("example.com", "detailed", map[string]string{"cf_clearance": "v"}, "ua", hints, time.Minute, nil, nil, nil)
	c.SetWithHostname("example.com", "without", map[string]string{"cf_clearance": "v"}, "ua", time.Minute, nil)

	reopened := NewCookieCache(file, true, time.Minute)
	for _, key := range []string{"with", "detailed"} {
		got := reopened.Get(key)
		if got == nil || got.ClientHints == nil || *got.ClientHints != *hints {
			t.Fatalf("%s: client hints after reload = %+v", key, got)
		}
		got.ClientHints.Brands = "changed"
		if again := reopened.Get(key); again.ClientHints.Brands != hints.Brands {
			t.Fatalf("%s: Get aliases the cached client hints", key)
		}
	}
	if got := reopened.Get("without"); got == nil || got.ClientHints != nil {
		t.Fatalf("entry without hints = %+v", got)
	}
}

func TestCookieCacheSetDetailedCloneAndInvalidate(t *testing.T) {
	file := filepath.Join(t.TempDir(), "cache.json")
	c := NewCookieCache(file, true, time.Minute)
	ip := "198.51.100.9"
	details := []CookieInfo{{Name: "cf_clearance", Value: "v", Domain: ".example.com", Path: "/"}}
	all := []CookieInfo{{Name: "a", Value: "1"}, {Name: "b", Value: "2"}}
	c.SetDetailed("k", map[string]string{"x": "y"}, "ua", 10*time.Second, &ip, details, all)
	got := c.Get("k")
	if got == nil || got.ExitIP == nil || *got.ExitIP != ip || len(got.CookieDetails) != 1 || len(got.AllCookies) != 2 {
		t.Fatalf("SetDetailed entry = %+v", got)
	}
	// Cloned slices and pointer are independent.
	*got.ExitIP = "changed"
	got.CookieDetails[0].Value = "changed"
	got.AllCookies[0].Value = "changed"
	again := c.Get("k")
	if *again.ExitIP != ip || again.CookieDetails[0].Value != "v" || again.AllCookies[0].Value != "1" {
		t.Fatalf("clone aliases cache data: %+v", again)
	}
	// Zero/negative TTL uses the cache default.
	c.Set("default-ttl", map[string]string{}, "ua", 0, nil)
	if entry := c.Get("default-ttl"); entry == nil || entry.ExpiresAt == "" {
		t.Fatalf("default ttl entry = %+v", entry)
	}
	// Invalidate missing key and nil cache are safe; stats include expired entries.
	c.Set("exp", map[string]string{}, "ua", 1*time.Nanosecond, nil)
	time.Sleep(time.Millisecond)
	before := c.Stats()
	if before.TotalHostnames < 3 || before.CachedEntries != 2 {
		t.Fatalf("stats before cleanup = %+v", before)
	}
	c.Invalidate("does-not-exist")
	c.ClearExpired()
	if c.Get("exp") != nil {
		t.Fatal("expired entry remained after ClearExpired")
	}
	c.ClearAll()
	if c.Len() != 0 {
		t.Fatal("ClearAll failed")
	}
	var _ = slog.LevelInfo
}
