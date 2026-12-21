package goandbypasscloudflare

import "testing"

func TestDefaultConfigAlwaysHeadless(t *testing.T) {
	t.Setenv("CF_HEADLESS", "")
	if cfg := DefaultConfig(); !cfg.Headless {
		t.Fatal("browsers should run headless by default")
	}
	t.Setenv("CF_HEADLESS", "false")
	if cfg := DefaultConfig(); !cfg.Headless {
		t.Fatal("CF_HEADLESS=false must not enable a browser window")
	}
}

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
