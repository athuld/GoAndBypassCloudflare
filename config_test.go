package goandbypasscloudflare

import (
	"net/url"
	"slices"
	"testing"
	"time"
)

func TestDefaultConfigMCPEnabledByDefault(t *testing.T) {
	t.Setenv("CF_MCP_ENABLED", "")
	if cfg := DefaultConfig(); !cfg.MCPEnabled {
		t.Fatal("MCP should be enabled by default")
	}
	t.Setenv("CF_MCP_ENABLED", "false")
	if cfg := DefaultConfig(); cfg.MCPEnabled {
		t.Fatal("CF_MCP_ENABLED=false should disable MCP")
	}
}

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

func TestDefaultConfigEnvironmentOverrides(t *testing.T) {
	t.Setenv("CF_CACHE_ENABLED", "false")
	t.Setenv("CF_COOKIE_TTL_MINUTES", "12.5")
	t.Setenv("CF_IP_CHECK_ENABLED", "yes")
	t.Setenv("CF_IP_CHECK_URL", "https://ip.example.test")
	t.Setenv("CF_IP_CHECK_TIMEOUT", "3.5")
	t.Setenv("CF_CHALLENGE_TIMEOUT", "7")
	t.Setenv("CHALLENGE_POLL_SECONDS", "0.05")
	t.Setenv("CF_TURNSTILE_TIMEOUT", "15")
	t.Setenv("CF_TURNSTILE_POLL", "0.5")
	t.Setenv("CF_HTML_SETTLE_POLL", "0.2")
	t.Setenv("CF_HTML_SETTLE_STABLE_ROUNDS", "4")
	t.Setenv("CF_HTML_SETTLE_MAX", "2.5")
	t.Setenv("CF_JOB_TIMEOUT", "90")
	t.Setenv("CF_BROWSERS", "5")
	t.Setenv("CF_BROWSER_PATH", "/tmp/fake-browser")
	t.Setenv("CF_BROWSER_NO_SANDBOX", "on")
	t.Setenv("CF_BROWSER_MAX_JOBS", "42")
	t.Setenv("CF_BROWSER_STARTUP_TIMEOUT", "12.5")
	t.Setenv("CF_FETCH_MAX_BYTES", "12345")
	t.Setenv("CF_MIRROR_MAX_RETRIES", "4")
	t.Setenv("CF_MIRROR_RETRY_DELAY", "0.75")
	t.Setenv("CF_MAX_SESSIONS", "64")
	t.Setenv("CF_LOCALE", "de-DE")
	t.Setenv("CF_AUTH_TOKEN", "secret-token")
	t.Setenv("CF_LOG_LEVEL", "debug")
	t.Setenv("CF_TLS_PROFILE", "chrome-latest")
	t.Setenv("CF_DASHBOARD_HISTORY_FILE", "/data/dashboard.jsonl")
	t.Setenv("CF_DASHBOARD_HISTORY_MAX_BYTES", "1048576")
	t.Setenv("CF_DASHBOARD_HISTORY_RETENTION_HOURS", "48")
	t.Setenv("CF_DASHBOARD_HISTORY_MAX_EVENTS", "1234")
	t.Setenv("CF_MCP_ENABLED", "false")
	cfg := DefaultConfig()
	if cfg.CacheEnabled || cfg.CookieTTL != 750*time.Second || !cfg.IPCheckEnabled || cfg.IPCheckURL != "https://ip.example.test" {
		t.Fatalf("cache/ip config overrides not applied: %+v", cfg)
	}
	if cfg.IPCheckTimeout != 3500*time.Millisecond || cfg.ChallengeTimeout != 7*time.Second || cfg.ChallengePoll != 50*time.Millisecond {
		t.Fatalf("timeout overrides not applied: %+v", cfg)
	}
	if cfg.TurnstileTimeout != 15*time.Second || cfg.TurnstilePoll != 500*time.Millisecond || cfg.HTMLSettlePoll != 200*time.Millisecond {
		t.Fatalf("poll overrides not applied: %+v", cfg)
	}
	if cfg.HTMLSettleRounds != 4 || cfg.HTMLSettleMax != 2500*time.Millisecond || cfg.JobTimeout != 90*time.Second || cfg.BrowserCount != 5 {
		t.Fatalf("settle/pool overrides not applied: %+v", cfg)
	}
	if cfg.BrowserPath != "/tmp/fake-browser" || !cfg.BrowserNoSandbox || cfg.BrowserMaxJobs != 42 || cfg.BrowserStartupTimeout != 12500*time.Millisecond || cfg.FetchMaxBytes != 12345 {
		t.Fatalf("browser overrides not applied: %+v", cfg)
	}
	if cfg.MirrorMaxRetries != 4 || cfg.MirrorRetryDelay != 750*time.Millisecond || cfg.MaxSessions != 64 || cfg.Locale != "de-DE" {
		t.Fatalf("mirror/session overrides not applied: %+v", cfg)
	}
	if cfg.AuthToken != "secret-token" || cfg.LogLevel != "debug" || cfg.TLSProfile != "chrome-latest" || !cfg.Headless {
		t.Fatalf("misc overrides not applied: %+v", cfg)
	}
	if cfg.DashboardHistoryFile != "/data/dashboard.jsonl" || cfg.DashboardHistoryMaxBytes != 1048576 ||
		cfg.DashboardHistoryRetention != 48*time.Hour || cfg.DashboardHistoryMaxEvents != 1234 {
		t.Fatalf("dashboard history overrides not applied: %+v", cfg)
	}
	if cfg.MCPEnabled {
		t.Fatalf("MCP env override not applied: %+v", cfg)
	}
}

func TestDefaultConfigDashboardHistoryDefaults(t *testing.T) {
	t.Setenv("CF_DASHBOARD_HISTORY_FILE", "")
	t.Setenv("CF_DASHBOARD_HISTORY_MAX_BYTES", "")
	t.Setenv("CF_DASHBOARD_HISTORY_RETENTION_HOURS", "")
	t.Setenv("CF_DASHBOARD_HISTORY_MAX_EVENTS", "")
	cfg := DefaultConfig()
	if cfg.DashboardHistoryFile != "" || cfg.DashboardHistoryMaxBytes != DefaultDashboardHistoryMaxBytes ||
		cfg.DashboardHistoryRetention != DefaultDashboardHistoryRetention || cfg.DashboardHistoryMaxEvents != DefaultDashboardHistoryMaxEvents {
		t.Fatalf("dashboard history defaults not applied: %+v", cfg)
	}
}

func TestDefaultConfigBrowserStartupTimeout(t *testing.T) {
	t.Setenv("CF_BROWSER_STARTUP_TIMEOUT", "")
	if got := DefaultConfig().BrowserStartupTimeout; got != 45*time.Second {
		t.Fatalf("default browser startup timeout = %s, want 45s", got)
	}
}

func TestDefaultConfigSSRFAllowCIDRList(t *testing.T) {
	t.Setenv("CF_SSRF_ALLOW_CIDRS", "")
	if got := DefaultConfig().SSRFAllowCIDRs; len(got) != 0 {
		t.Fatalf("default SSRF allowlist = %v, want empty", got)
	}
	t.Setenv("CF_SSRF_ALLOW_CIDRS", "198.18.0.0/15, 192.168.31.0/24, ,")
	got := DefaultConfig().SSRFAllowCIDRs
	if len(got) != 2 || got[0] != "198.18.0.0/15" || got[1] != "192.168.31.0/24" {
		t.Fatalf("SSRF allowlist env parsing = %v", got)
	}
}

func TestConfigEnvHelpersAndHeaderProfiles(t *testing.T) {
	t.Setenv("GABCF_TEST_STR", "")
	if got := envStr("GABCF_TEST_STR", "fallback"); got != "fallback" {
		t.Fatalf("envStr empty = %q", got)
	}
	t.Setenv("GABCF_TEST_STR", "value")
	if got := envStr("GABCF_TEST_STR", "fallback"); got != "value" {
		t.Fatalf("envStr set = %q", got)
	}
	for raw, want := range map[string]bool{"": true, "true": true, "1": true, "YES": true, "on": true, "false": false, "0": false, "no": false, "other": false} {
		t.Setenv("GABCF_TEST_BOOL", raw)
		if got := envBool("GABCF_TEST_BOOL", true); got != want {
			t.Errorf("envBool(%q) = %v, want %v", raw, got, want)
		}
	}
	if got := envFloat("GABCF_MISSING_FLOAT", 1.25); got != 1.25 {
		t.Fatalf("envFloat default = %v", got)
	}
	t.Setenv("GABCF_TEST_FLOAT", "not-a-number")
	if got := envFloat("GABCF_TEST_FLOAT", 2.5); got != 2.5 {
		t.Fatalf("envFloat invalid = %v", got)
	}
	t.Setenv("GABCF_TEST_FLOAT", "3.5")
	if got := envFloat("GABCF_TEST_FLOAT", 2.5); got != 3.5 {
		t.Fatalf("envFloat set = %v", got)
	}
	t.Setenv("GABCF_TEST_INT", "bad")
	if got := envInt("GABCF_TEST_INT", 7); got != 7 {
		t.Fatalf("envInt invalid = %v", got)
	}
	t.Setenv("GABCF_TEST_INT", "9")
	if got := envInt("GABCF_TEST_INT", 7); got != 9 {
		t.Fatalf("envInt set = %v", got)
	}
	if AcceptLanguage("en-US") != "en-US,en;q=0.9" || AcceptLanguage("de-DE") != "de-DE,de;q=0.9" || AcceptLanguage("fr") != "fr" || AcceptLanguage("") != "" {
		t.Fatalf("AcceptLanguage mismatch")
	}
	chrome := chromeHeaders("de-DE", nil)
	firefox := firefoxHeaders("de-DE")
	if len(chrome) == 0 || len(firefox) == 0 {
		t.Fatal("empty header profile")
	}
	hasHeader := func(list [][2]string, key, value string) bool {
		for _, pair := range list {
			if pair[0] == key && pair[1] == value {
				return true
			}
		}
		return false
	}
	if !hasHeader(chrome, "Accept-Language", "de-DE,de;q=0.9") || !hasHeader(chrome, "Accept-Encoding", "gzip, deflate, br, zstd") {
		t.Fatalf("chrome headers mismatch: %v", chrome)
	}
	if !hasHeader(firefox, "Sec-Fetch-Dest", "document") || !hasHeader(firefox, "Accept-Language", "de-DE,de;q=0.9") || !hasHeader(firefox, "Priority", "u=0, i") {
		t.Fatalf("firefox headers mismatch: %v", firefox)
	}
	if chromeHeaders("en-US", nil)[0][0] == firefoxHeaders("en-US")[0][0] && chromeHeaders("en-US", nil)[0][1] == firefoxHeaders("en-US")[0][1] {
		t.Fatal("chrome and firefox Accept headers should differ")
	}
}

// Chrome's navigation header set: the solving browser's client hints first
// when known, never guessed when not, and no header a browser sends only on
// a reload (Cache-Control) or never over HTTP/2 (Connection).
func TestBrowserHeaderSets(t *testing.T) {
	hints := &ClientHints{
		Brands:   `"Google Chrome";v="159", "Not/A)Brand";v="8", "Chromium";v="159"`,
		Mobile:   "?0",
		Platform: `"Linux"`,
	}
	names := func(list [][2]string) []string {
		out := make([]string, len(list))
		for i, pair := range list {
			out[i] = pair[0]
		}
		return out
	}
	want := []string{"Sec-Ch-Ua", "Sec-Ch-Ua-Mobile", "Sec-Ch-Ua-Platform", "Upgrade-Insecure-Requests", "Accept", "Sec-Fetch-Site", "Sec-Fetch-Mode", "Sec-Fetch-User", "Sec-Fetch-Dest", "Accept-Encoding", "Accept-Language", "Priority"}
	with := chromeHeaders("en-US", hints)
	if got := names(with); !slices.Equal(got, want) {
		t.Fatalf("chrome headers with hints = %v, want %v", got, want)
	}
	if with[0][1] != hints.Brands || with[1][1] != "?0" || with[2][1] != `"Linux"` {
		t.Fatalf("client hint values = %v", with[:3])
	}
	if got := names(chromeHeaders("en-US", nil)); !slices.Equal(got, want[3:]) {
		t.Fatalf("chrome headers without hints = %v, want %v", got, want[3:])
	}
	if got := names(chromeHeaders("en-US", &ClientHints{Brands: hints.Brands})); !slices.Equal(got, want[3:]) {
		t.Fatalf("incomplete hints should be left out, got %v", got)
	}
	for _, set := range [][][2]string{with, firefoxHeaders("en-US")} {
		for _, pair := range set {
			if pair[0] == "Cache-Control" || pair[0] == "Connection" {
				t.Fatalf("unexpected %s in %v", pair[0], names(set))
			}
		}
	}
}

func TestSecureContext(t *testing.T) {
	for raw, want := range map[string]bool{
		"https://example.com/":   true,
		"http://example.com/":    false,
		"http://localhost:8080/": true,
		"http://app.localhost/":  true,
		"http://127.0.0.1:9000/": true,
		"http://[::1]/":          true,
		"http://10.0.0.1/":       false,
		"http://localhost.evil/": false,
	} {
		u, _ := url.Parse(raw)
		if got := secureContext(u); got != want {
			t.Errorf("secureContext(%s) = %v, want %v", raw, got, want)
		}
	}
}

func TestParseClientHints(t *testing.T) {
	got := parseClientHints(`{"sec_ch_ua":"\"Chromium\";v=\"159\", \"Not/A)Brand\";v=\"8\"","sec_ch_ua_mobile":"?0","sec_ch_ua_platform":"\"Windows\""}`)
	if got == nil || got.Brands != `"Chromium";v="159", "Not/A)Brand";v="8"` || got.Mobile != "?0" || got.Platform != `"Windows"` {
		t.Fatalf("parseClientHints = %+v", got)
	}
	for _, raw := range []string{"", "not json", `{"sec_ch_ua":"x"}`} {
		if h := parseClientHints(raw); h != nil {
			t.Fatalf("parseClientHints(%q) = %+v, want nil", raw, h)
		}
	}
}

func TestDefaultConfigMirrorFollowRedirects(t *testing.T) {
	t.Setenv("CF_MIRROR_FOLLOW_REDIRECTS", "")
	if !DefaultConfig().MirrorFollowRedirects {
		t.Fatal("mirror requests should follow redirects by default")
	}
	t.Setenv("CF_MIRROR_FOLLOW_REDIRECTS", "false")
	if DefaultConfig().MirrorFollowRedirects {
		t.Fatal("CF_MIRROR_FOLLOW_REDIRECTS=false should disable redirect following")
	}
	t.Setenv("CF_MIRROR_FOLLOW_REDIRECTS", "true")
	if !DefaultConfig().MirrorFollowRedirects {
		t.Fatal("CF_MIRROR_FOLLOW_REDIRECTS=true should enable redirect following")
	}
}
