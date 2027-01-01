package goandbypasscloudflare

import (
	"log/slog"
	"os"
	"strconv"
	"strings"
	"time"
)

const Version = "3.0.13"

// Config controls the browser pool, cache, relay and mirror behaviour. Zero values
// are not valid; start from DefaultConfig and override what you need.
type Config struct {
	CacheEnabled     bool
	CacheFile        string
	CookieTTL        time.Duration
	IPCheckEnabled   bool
	IPCheckURL       string
	IPCheckTimeout   time.Duration
	ChallengeTimeout time.Duration
	ChallengePoll    time.Duration
	TurnstileTimeout time.Duration
	TurnstilePoll    time.Duration
	ClickCooldown    time.Duration
	HTMLSettlePoll   time.Duration
	HTMLSettleRounds int
	HTMLSettleMax    time.Duration
	JobTimeout       time.Duration
	BrowserCount     int
	// Headless is retained for source compatibility; browsers always run headless.
	Headless              bool
	BrowserPath           string
	BrowserNoSandbox      bool
	BrowserMaxJobs        int
	BrowserStartupTimeout time.Duration
	FetchMaxBytes         int64
	MirrorFollowRedirects bool
	MirrorMaxRetries      int
	MirrorRetryDelay      time.Duration
	MaxSessions           int
	Locale                string
	AuthToken             string
	MirrorTimeout         time.Duration
	DownloadTimeout       time.Duration
	LogLevel              string
	Logger                *slog.Logger
	TLSProfile            string
	SSRFAllowCIDRs        []string
	// DashboardHistoryFile enables the persistent JSONL request history when non-empty.
	DashboardHistoryFile      string
	DashboardHistoryMaxBytes  int64
	DashboardHistoryRetention time.Duration
	DashboardHistoryMaxEvents int
	// MCPEnabled exposes the JSON-RPC MCP endpoint at /mcp when true.
	MCPEnabled bool
}

// DefaultConfig reads CF_* environment variables and applies defaults.
func DefaultConfig() Config {
	return Config{
		CacheEnabled:              envBool("CF_CACHE_ENABLED", true),
		CacheFile:                 DEFAULT_CACHE_FILE,
		CookieTTL:                 time.Duration(envFloat("CF_COOKIE_TTL_MINUTES", 29) * float64(time.Minute)),
		IPCheckEnabled:            envBool("CF_IP_CHECK_ENABLED", false),
		IPCheckURL:                envStr("CF_IP_CHECK_URL", "https://api.ipify.org"),
		IPCheckTimeout:            time.Duration(envFloat("CF_IP_CHECK_TIMEOUT", 10) * float64(time.Second)),
		ChallengeTimeout:          time.Duration(envFloat("CF_CHALLENGE_TIMEOUT", 30) * float64(time.Second)),
		ChallengePoll:             time.Duration(envFloat("CHALLENGE_POLL_SECONDS", 0.1) * float64(time.Second)),
		TurnstileTimeout:          time.Duration(envFloat("CF_TURNSTILE_TIMEOUT", 30) * float64(time.Second)),
		TurnstilePoll:             time.Duration(envFloat("CF_TURNSTILE_POLL", 0.2) * float64(time.Second)),
		ClickCooldown:             time.Duration(CLICK_COOLDOWN_SECONDS * float64(time.Second)),
		HTMLSettlePoll:            time.Duration(envFloat("CF_HTML_SETTLE_POLL", 0.1) * float64(time.Second)),
		HTMLSettleRounds:          envInt("CF_HTML_SETTLE_STABLE_ROUNDS", 2),
		HTMLSettleMax:             time.Duration(envFloat("CF_HTML_SETTLE_MAX", 1.2) * float64(time.Second)),
		JobTimeout:                time.Duration(envFloat("CF_JOB_TIMEOUT", 120) * float64(time.Second)),
		BrowserCount:              envInt("CF_BROWSERS", 3),
		Headless:                  true,
		BrowserPath:               envStr("CF_BROWSER_PATH", ""),
		BrowserNoSandbox:          envBool("CF_BROWSER_NO_SANDBOX", false),
		BrowserMaxJobs:            envInt("CF_BROWSER_MAX_JOBS", 200),
		BrowserStartupTimeout:     time.Duration(envFloat("CF_BROWSER_STARTUP_TIMEOUT", 45) * float64(time.Second)),
		FetchMaxBytes:             int64(envFloat("CF_FETCH_MAX_BYTES", 52428800)),
		MirrorFollowRedirects:     envBool("CF_MIRROR_FOLLOW_REDIRECTS", true),
		MirrorMaxRetries:          envInt("CF_MIRROR_MAX_RETRIES", 2),
		MirrorRetryDelay:          time.Duration(envFloat("CF_MIRROR_RETRY_DELAY", 0.5) * float64(time.Second)),
		MaxSessions:               envInt("CF_MAX_SESSIONS", 128),
		Locale:                    envStr("CF_LOCALE", "en-US"),
		AuthToken:                 os.Getenv("CF_AUTH_TOKEN"),
		MirrorTimeout:             30 * time.Second,
		DownloadTimeout:           60 * time.Second,
		LogLevel:                  envStr("CF_LOG_LEVEL", "info"),
		TLSProfile:                envStr("CF_TLS_PROFILE", ""),
		SSRFAllowCIDRs:            envList("CF_SSRF_ALLOW_CIDRS"),
		DashboardHistoryFile:      envStr("CF_DASHBOARD_HISTORY_FILE", ""),
		DashboardHistoryMaxBytes:  int64(envFloat("CF_DASHBOARD_HISTORY_MAX_BYTES", float64(DefaultDashboardHistoryMaxBytes))),
		DashboardHistoryRetention: time.Duration(envFloat("CF_DASHBOARD_HISTORY_RETENTION_HOURS", DefaultDashboardHistoryRetention.Hours()) * float64(time.Hour)),
		DashboardHistoryMaxEvents: envInt("CF_DASHBOARD_HISTORY_MAX_EVENTS", DefaultDashboardHistoryMaxEvents),
		MCPEnabled:                envBool("CF_MCP_ENABLED", true),
	}
}

func envList(key string) []string {
	raw := strings.TrimSpace(os.Getenv(key))
	var out []string
	for _, part := range strings.Split(raw, ",") {
		if part = strings.TrimSpace(part); part != "" {
			out = append(out, part)
		}
	}
	return out
}

func envStr(key, def string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return def
}

func envBool(key string, def bool) bool {
	v := strings.TrimSpace(strings.ToLower(os.Getenv(key)))
	if v == "" {
		return def
	}
	return v == "1" || v == "true" || v == "yes" || v == "on"
}

func envFloat(key string, def float64) float64 {
	v, err := strconv.ParseFloat(strings.TrimSpace(os.Getenv(key)), 64)
	if err != nil {
		return def
	}
	return v
}

func envInt(key string, def int) int {
	v, err := strconv.Atoi(strings.TrimSpace(os.Getenv(key)))
	if err != nil {
		return def
	}
	return v
}

// AcceptLanguage builds the header value from a locale such as en-US.
func AcceptLanguage(locale string) string {
	if strings.Contains(locale, "-") {
		return locale + "," + strings.SplitN(locale, "-", 2)[0] + ";q=0.9"
	}
	return locale
}

// chromeHeaders is the header set of a Chromium top-level navigation, listed
// in Chrome's order. Callers set no HeaderOrderKey, so fhttp sends them
// sorted by name, not in this order. hints are the solving browser's client
// hints; without them (Camoufox, or a cache entry written before they were
// recorded) the Sec-CH-UA headers are left out rather than guessed, since
// Chrome, Chromium, Edge and Brave send different brands behind the same
// User-Agent.
func chromeHeaders(locale string, hints *ClientHints) [][2]string {
	out := make([][2]string, 0, 12)
	if hints.valid() {
		out = append(out,
			[2]string{"Sec-Ch-Ua", hints.Brands},
			[2]string{"Sec-Ch-Ua-Mobile", hints.Mobile},
			[2]string{"Sec-Ch-Ua-Platform", hints.Platform},
		)
	}
	return append(out,
		[2]string{"Upgrade-Insecure-Requests", "1"},
		[2]string{"Accept", "text/html,application/xhtml+xml,application/xml;q=0.9,image/jxl,image/avif,image/webp,image/apng,*/*;q=0.8,application/signed-exchange;v=b3;q=0.7"},
		[2]string{"Sec-Fetch-Site", "none"},
		[2]string{"Sec-Fetch-Mode", "navigate"},
		[2]string{"Sec-Fetch-User", "?1"},
		[2]string{"Sec-Fetch-Dest", "document"},
		[2]string{"Accept-Encoding", "gzip, deflate, br, zstd"},
		[2]string{"Accept-Language", AcceptLanguage(locale)},
		[2]string{"Priority", "u=0, i"},
	)
}

func firefoxHeaders(locale string) [][2]string {
	return [][2]string{
		{"Accept", "text/html,application/xhtml+xml,application/xml;q=0.9,*/*;q=0.8"},
		{"Accept-Language", AcceptLanguage(locale)},
		{"Accept-Encoding", "gzip, deflate, br, zstd"},
		{"Upgrade-Insecure-Requests", "1"},
		{"Sec-Fetch-Dest", "document"},
		{"Sec-Fetch-Mode", "navigate"},
		{"Sec-Fetch-Site", "none"},
		{"Sec-Fetch-User", "?1"},
		{"Priority", "u=0, i"},
		{"TE", "trailers"},
	}
}
