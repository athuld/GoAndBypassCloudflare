package goandbypasscloudflare

import (
	"testing"
	"time"
)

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

func TestDefaultConfigChallengePoll(t *testing.T) {
	t.Setenv("CHALLENGE_POLL_SECONDS", "")
	if got := DefaultConfig().ChallengePoll; got != 100*time.Millisecond {
		t.Fatalf("default challenge poll = %s, want 100ms", got)
	}
	t.Setenv("CHALLENGE_POLL_SECONDS", "0.05")
	if got := DefaultConfig().ChallengePoll; got != 50*time.Millisecond {
		t.Fatalf("CHALLENGE_POLL_SECONDS override = %s, want 50ms", got)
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
