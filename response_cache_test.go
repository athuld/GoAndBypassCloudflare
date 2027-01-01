package goandbypasscloudflare

import (
	"testing"
	"time"
)

func TestResponseCacheLRUAndClone(t *testing.T) {
	c := NewResponseCache(time.Minute, 2, 1<<20)
	d1 := &BrowserData{HTML: "<html>one</html>", Cookies: map[string]string{"a": "1"}, Body: []byte("one"), ClientHints: &ClientHints{Brands: "b", Mobile: "?0", Platform: `"Linux"`}}
	d2 := &BrowserData{HTML: "<html>two</html>"}
	d3 := &BrowserData{HTML: "<html>three</html>"}
	c.Set("k1", d1, 0)
	c.Set("k2", d2, 0)
	// Mutating caller data or returned data must not affect cache entries.
	d1.HTML = "mutated"
	d1.Cookies["a"] = "mutated"
	d1.ClientHints.Brands = "mutated"
	got := c.Get("k1")
	if got == nil || got.HTML != "<html>one</html>" || got.Cookies["a"] != "1" || got.ClientHints.Brands != "b" {
		t.Fatalf("cache did not preserve cloned value: %+v", got)
	}
	got.HTML = "changed"
	got.Cookies["a"] = "changed"
	got.ClientHints.Brands = "changed"
	again := c.Get("k1")
	if again.HTML != "<html>one</html>" || again.Cookies["a"] != "1" || again.ClientHints.Brands != "b" {
		t.Fatalf("returned value aliases cache entry: %+v", again)
	}
	// k2 is least recently used after Get(k1).
	c.Set("k3", d3, 0)
	if c.Len() != 2 {
		t.Fatalf("expected 2 entries, got %d", c.Len())
	}
	if c.Get("k2") != nil {
		t.Fatal("expected least recently used entry to be evicted")
	}
	if c.Get("k1") == nil || c.Get("k3") == nil {
		t.Fatal("expected recent entries to remain")
	}
	c.Clear()
	if c.Len() != 0 {
		t.Fatalf("expected empty cache after Clear, got %d", c.Len())
	}
}

func TestResponseCacheTTLAndMaxBytes(t *testing.T) {
	c := NewResponseCache(20*time.Millisecond, 10, 128)
	c.Set("k", &BrowserData{HTML: "small"}, 0)
	if c.Get("k") == nil {
		t.Fatal("expected fresh entry")
	}
	time.Sleep(35 * time.Millisecond)
	if c.Get("k") != nil {
		t.Fatal("expected expired entry to be evicted")
	}
	c.ClearExpired()
	if c.Len() != 0 {
		t.Fatalf("expected no entries after expiry, got %d", c.Len())
	}
	c.Set("too-big", &BrowserData{HTML: string(make([]byte, 256))}, 0)
	if c.Len() != 0 {
		t.Fatal("expected oversized entry to be skipped")
	}
}

func TestResponseCacheMethodsAndDefaults(t *testing.T) {
	var nilCache *ResponseCache
	if nilCache.Get("k") != nil || nilCache.Len() != 0 {
		t.Fatal("nil cache get/len failed")
	}
	nilCache.Set("k", &BrowserData{HTML: "x"}, 0)
	nilCache.Delete("k")
	nilCache.ClearExpired()
	nilCache.Clear()

	c := NewResponseCache(0, 0, 0)
	if c.ttl != 29*time.Minute || c.maxEntries != 512 || c.maxBytes != 64<<20 {
		t.Fatalf("defaults = ttl:%v entries:%d bytes:%d", c.ttl, c.maxEntries, c.maxBytes)
	}
	if responseDataSize(nil) != 0 {
		t.Fatal("nil data size should be 0")
	}
	if responseDataSize(&BrowserData{Cookies: map[string]string{"a": "b"}}) == 0 {
		t.Fatal("cookie data size should be nonzero")
	}
	if cloneBrowserData(nil) != nil {
		t.Fatal("nil clone should be nil")
	}
	orig := &BrowserData{HTML: "h", Body: []byte("body"), Cookies: map[string]string{"a": "1"}}
	clone := cloneBrowserData(orig)
	clone.Body[0] = 'X'
	clone.Cookies["a"] = "2"
	if string(orig.Body) != "body" || orig.Cookies["a"] != "1" {
		t.Fatal("clone aliases original")
	}

	c.Set("nil-value", nil, 0)
	c.Set("k", &BrowserData{HTML: "one"}, time.Minute)
	c.Set("k", &BrowserData{HTML: "two"}, time.Minute) // overwrite existing key
	if got := c.Get("k"); got == nil || got.HTML != "two" || c.Len() != 1 {
		t.Fatalf("overwrite failed: %+v len=%d", got, c.Len())
	}
	c.Set("short", &BrowserData{HTML: "s"}, time.Millisecond)
	time.Sleep(5 * time.Millisecond)
	c.ClearExpired()
	if c.Len() != 1 || c.Get("short") != nil || c.Get("k") == nil {
		t.Fatalf("ClearExpired mismatch: len=%d", c.Len())
	}
	c.Delete("missing")
	c.Delete("k")
	if c.Len() != 0 {
		t.Fatalf("Delete failed: len=%d", c.Len())
	}
	c.Set("a", &BrowserData{HTML: "a"}, time.Minute)
	c.Clear()
	if c.Len() != 0 {
		t.Fatalf("Clear failed: len=%d", c.Len())
	}
}
