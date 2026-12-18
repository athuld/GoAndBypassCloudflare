package goandbypasscloudflare

import (
	"encoding/json"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestIsSafeURL(t *testing.T) {
	unsafe := []string{
		"", "not a url", "file:///etc/passwd", "http://localhost/", "http://localhost:8080/",
		"http://127.0.0.1/", "http://127.0.0.2/", "http://2130706433/", "http://0x7f000001/",
		"http://0177.0.0.1/", "http://0x7f.0.0.1/", "http://[::1]/", "http://[::ffff:127.0.0.1]/",
		"http://10.0.0.1/", "http://172.16.0.1/", "http://172.31.255.255/", "http://192.168.1.1/",
		"http://169.254.169.254/latest/meta-data", "http://224.0.0.1/", "http://0.0.0.0/",
		"http://100.64.0.1/", "http://192.0.2.1/", "http://198.18.0.1/", "http://203.0.113.5/",
		"http://[fc00::1]/", "http://[fe80::1]/", "http://[ff02::1]/", "http://[2001:db8::1]/",
		"http:///nohost", "http://does-not-exist.invalid/",
	}
	for _, raw := range unsafe {
		if IsSafeURL(raw) {
			t.Errorf("IsSafeURL(%q) = true, want false", raw)
		}
	}
	for _, raw := range []string{
		"https://example.com/", "http://example.com:8080/path?q=1", "https://8.8.8.8/",
		"https://[2606:4700:4700::1111]/", "https://1.1.1.1/",
	} {
		if !IsSafeURL(raw) {
			t.Errorf("IsSafeURL(%q) = false, want true", raw)
		}
	}
	if !IsSafeURL("https://example.com") {
		t.Log("DNS resolution failed for example.com in this environment")
	}
}

func TestProxyValidationAndRedaction(t *testing.T) {
	for _, p := range []string{"", "http://p:1", "https://p:1", "socks4://p:1", "socks5://p:1"} {
		if !validProxy(p) {
			t.Errorf("validProxy(%q) = false", p)
		}
	}
	for _, p := range []string{"ftp://p", "socks3://p", "p:8080", "HTTP://p"} {
		if validProxy(p) {
			t.Errorf("validProxy(%q) = true", p)
		}
	}

	cases := map[string]string{
		"":                                    "",
		"http://user:p@ss@gw.example.com:823": "http://user:***@gw.example.com:823",
		"socks5://user:pw@h:1080":             "socks5://user:***@h:1080",
		"user:pw@h:1":                         "user:***@h:1",
		"http://gw.example.com:823":           "http://gw.example.com:823",
		"https://user@host:443":               "https://user@host:443",
		"http://user:pa%40ss@host:1":          "http://user:***@host:1",
	}
	for in, want := range cases {
		if got := RedactProxy(in); got != want {
			t.Errorf("RedactProxy(%q) = %q, want %q", in, got, want)
		}
	}

	proxy := "http://user:pa/ss?w#rd@gw.example.com:823"
	path := "/cookies?url=" + url.QueryEscape("https://example.com/") + "&proxy=" + url.QueryEscape(proxy)
	redacted := RedactQuery(path)
	if strings.Contains(redacted, "pa/ss") || strings.Contains(redacted, "w#rd") {
		t.Fatalf("password leaked: %s", redacted)
	}
	if !strings.Contains(redacted, "user%3A%2A%2A%2A%40gw.example.com%3A823") {
		t.Fatalf("unexpected redacted query: %s", redacted)
	}
	if !strings.HasPrefix(redacted, "/cookies?url=https%3A%2F%2Fexample.com%2F&proxy=http") {
		t.Fatalf("unexpected prefix: %s", redacted)
	}
	plain := "/cache/stats?x=1"
	if RedactQuery(plain) != plain {
		t.Fatal("query without proxy changed")
	}

	err := ErrInvalidProxy(proxy)
	if strings.Contains(err.Error(), "pa/ss") || !strings.Contains(err.Error(), "user:***@gw.example.com") {
		t.Fatalf("invalid proxy error leaked credentials: %v", err)
	}
}

func TestCacheKey(t *testing.T) {
	a := cacheKey("https://example.com/a", "")
	b := cacheKey("https://example.com/b", "")
	if a != b {
		t.Fatal("same hostname/proxy should share a cache key")
	}
	if cacheKey("https://example.com/a", "") == cacheKey("https://example.com/a", "http://proxy") {
		t.Fatal("proxy must be part of the cache key")
	}
	if cacheKey("https://example.com/a", "") == cacheKey("https://example.com:8443/a", "") {
		t.Fatal("host ports must not collide")
	}
	if a != md5Hex("example.com\x00") {
		t.Fatalf("unexpected cache key %s", a)
	}
}

func TestCookieCacheDisabledNeverTouchesDisk(t *testing.T) {
	dir := t.TempDir()
	file := filepath.Join(dir, "cache.json")
	c := NewCookieCache(file, false)
	c.Set("k", map[string]string{"a": "b"}, "ua", time.Minute, nil)
	if c.Get("k") != nil || c.Len() != 0 {
		t.Fatal("disabled cache must not retain entries")
	}
	c.Invalidate("k")
	c.ClearExpired()
	c.ClearAll()
	if data := c.Stats(); data.CachedEntries != 0 || data.Hostnames == nil {
		t.Fatalf("unexpected disabled stats: %+v", data)
	}
	if _, err := os.Stat(file); !os.IsNotExist(err) {
		t.Fatal("disabled cache created a file")
	}
	entries, _ := os.ReadDir(dir)
	if len(entries) != 0 {
		t.Fatalf("disabled cache touched directory: %v", entries)
	}
	// A disabled cache must not read an existing file either.
	if err := os.WriteFile(file, []byte(`{"k":{"key":"k","cookies":{"a":"b"},"timestamp":"2020-01-01T00:00:00","expires_at":"2099-01-01T00:00:00"}}`), 0o644); err != nil {
		t.Fatal(err)
	}
	c2 := NewCookieCache(file, false)
	if c2.Get("k") != nil {
		t.Fatal("disabled cache loaded disk contents")
	}
}

func TestCookieCacheRoundtripPersistence(t *testing.T) {
	dir := t.TempDir()
	file := filepath.Join(dir, "cache.json")
	c := NewCookieCache(file, true)
	ip := "203.0.113.7"
	c.Set("key1", map[string]string{"cf_clearance": "v"}, "UA", 0, &ip)
	c.Set("key2", map[string]string{"cf_clearance": "v2"}, "UA2", time.Minute, nil)

	raw, err := os.ReadFile(file)
	if err != nil {
		t.Fatal(err)
	}
	var disk map[string]map[string]any
	if err := json.Unmarshal(raw, &disk); err != nil {
		t.Fatal(err)
	}
	entry := disk["key1"]
	for _, field := range []string{"key", "cookies", "user_agent", "timestamp", "expires_at", "exit_ip"} {
		if _, ok := entry[field]; !ok {
			t.Fatalf("serialized entry missing %s: %v", field, entry)
		}
	}
	if entry["key"] != "key1" || entry["user_agent"] != "UA" || entry["exit_ip"] != ip {
		t.Fatalf("unexpected serialized entry: %v", entry)
	}
	ts, _ := parseTime(entry["timestamp"].(string))
	exp, _ := parseTime(entry["expires_at"].(string))
	if d := exp.Sub(ts); d < 28*time.Minute || d > 30*time.Minute {
		t.Fatalf("default ttl = %v, want ~29m", d)
	}
	if strings.Contains(entry["timestamp"].(string), "Z") {
		t.Fatalf("expected naive timestamp, got %v", entry["timestamp"])
	}
	if matches, _ := filepath.Glob(filepath.Join(dir, ".cf_cache.*.tmp")); len(matches) != 0 {
		t.Fatalf("temp files left behind: %v", matches)
	}

	reloaded := NewCookieCache(file, true)
	got := reloaded.Get("key1")
	if got == nil || got.Cookies["cf_clearance"] != "v" || got.UserAgent != "UA" || got.ExitIP == nil || *got.ExitIP != ip {
		t.Fatalf("reloaded entry = %+v", got)
	}
	stats := reloaded.Stats()
	if stats.CachedEntries != 2 || stats.TotalHostnames != 2 || len(stats.Hostnames) != 2 {
		t.Fatalf("unexpected stats: %+v", stats)
	}
	// Returned cookies are copies.
	got.Cookies["cf_clearance"] = "mutated"
	if reloaded.Get("key1").Cookies["cf_clearance"] != "v" {
		t.Fatal("cache returned internal map")
	}
	reloaded.Invalidate("key1")
	if reloaded.Get("key1") != nil || reloaded.Len() != 1 {
		t.Fatal("invalidate failed")
	}
	reloaded.ClearAll()
	if reloaded.Len() != 0 {
		t.Fatal("clear all failed")
	}
	reloaded = NewCookieCache(file, true)
	if reloaded.Len() != 0 {
		t.Fatal("clear all was not persisted")
	}
}

func TestCookieCacheExpiryAndStats(t *testing.T) {
	dir := t.TempDir()
	file := filepath.Join(dir, "cache.json")
	c := NewCookieCache(file, true)
	c.Set("short", map[string]string{"a": "b"}, "ua", 20*time.Millisecond, nil)
	c.Set("long", map[string]string{"a": "b"}, "ua", time.Hour, nil)
	time.Sleep(40 * time.Millisecond)
	stats := c.Stats()
	if stats.CachedEntries != 1 || stats.TotalHostnames != 2 || len(stats.Hostnames) != 2 {
		t.Fatalf("stats before cleanup: %+v", stats)
	}
	if c.Get("short") != nil || c.Len() != 1 {
		t.Fatal("expired entry should be removed on Get")
	}
	reloaded := NewCookieCache(file, true)
	if reloaded.Get("short") != nil || reloaded.Get("long") == nil {
		t.Fatal("expiry state not persisted on removal")
	}
	c.Set("short2", map[string]string{"a": "b"}, "ua", 20*time.Millisecond, nil)
	time.Sleep(40 * time.Millisecond)
	c.ClearExpired()
	if c.Len() != 1 || c.Get("long") == nil {
		t.Fatal("ClearExpired did not remove only expired entries")
	}
}

func TestCookieCacheUnwritableAndAtomicFailure(t *testing.T) {
	dir := t.TempDir()
	missing := filepath.Join(dir, "no-such-dir", "cache.json")
	c := NewCookieCache(missing, true)
	c.Set("k", map[string]string{"a": "b"}, "ua", time.Minute, nil)
	if c.Get("k") == nil {
		t.Fatal("cache should still work in memory when disk save fails")
	}
	if _, err := os.Stat(missing); !os.IsNotExist(err) {
		t.Fatal("unexpected cache file created in missing dir")
	}

	// Rename onto a directory fails; the previous path must remain untouched and temp files cleaned up.
	target := filepath.Join(dir, "target")
	if err := os.Mkdir(target, 0o755); err != nil {
		t.Fatal(err)
	}
	sentinel := filepath.Join(target, "sentinel")
	if err := os.WriteFile(sentinel, []byte("old"), 0o644); err != nil {
		t.Fatal(err)
	}
	c2 := NewCookieCache(target, true)
	c2.Set("k", map[string]string{"a": "b"}, "ua", time.Minute, nil)
	if data, err := os.ReadFile(sentinel); err != nil || string(data) != "old" {
		t.Fatal("failed atomic save damaged existing path")
	}
	if matches, _ := filepath.Glob(filepath.Join(dir, ".cf_cache.*.tmp")); len(matches) != 0 {
		t.Fatalf("temp files left behind after failed save: %v", matches)
	}
}

func TestCookieCacheConcurrent(t *testing.T) {
	c := NewCookieCache(filepath.Join(t.TempDir(), "cache.json"), true)
	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			for j := 0; j < 20; j++ {
				c.Set("k", map[string]string{"i": "v"}, "ua", time.Minute, nil)
				c.Get("k")
				c.Stats()
				c.Invalidate("k")
			}
		}(i)
	}
	wg.Wait()
}
