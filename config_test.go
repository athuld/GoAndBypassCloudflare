package goandbypasscloudflare

import "testing"

func TestDefaultConfigCacheEnabledByDefault(t *testing.T) {
	t.Setenv("CF_CACHE_ENABLED", "")
	if cfg := DefaultConfig(); !cfg.CacheEnabled {
		t.Fatal("cache should be enabled by default")
	}
	t.Setenv("CF_CACHE_ENABLED", "false")
	if cfg := DefaultConfig(); cfg.CacheEnabled {
		t.Fatal("CF_CACHE_ENABLED=false should disable cache")
	}
}
