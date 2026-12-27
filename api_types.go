package goandbypasscloudflare

import "net/http"

// Default networking values mirror FlareSolverr so existing clients work
// without configuration.
const (
	DefaultHost       = "0.0.0.0"
	DefaultPort       = 8191
	DefaultListenAddr = "0.0.0.0:8191"
	DefaultBaseURL    = "http://localhost:8191"
)

// FlareSolverr command names accepted by POST /v1.
const (
	FlareCmdSessionsCreate  = "sessions.create"
	FlareCmdSessionsList    = "sessions.list"
	FlareCmdSessionsDestroy = "sessions.destroy"
	FlareCmdRequestGet      = "request.get"
	FlareCmdRequestPost     = "request.post"
)

// Response headers returned by the HTML, fetch and mirror endpoints.
const (
	HeaderCookiesCount   = "x-cf-bypasser-cookies"
	HeaderUserAgent      = "x-cf-bypasser-user-agent"
	HeaderFinalURL       = "x-cf-bypasser-final-url"
	HeaderProcessingTime = "x-processing-time-ms"
	HeaderVersion        = "x-cf-bypasser-version"
	HeaderCacheBypassed  = "x-cache-bypassed"
	HeaderAuthToken      = "x-auth-token"
	HeaderHostname       = "x-hostname"
	HeaderProxy          = "x-proxy"
	HeaderBypassCache    = "x-bypass-cache"
	HeaderRequestID      = "X-Request-ID"
)

// HealthResponse is returned by GET /health. StartedAtUnixMS and UptimeSeconds
// are optional, omitted when zero for backwards-compatible manual responses.
type HealthResponse struct {
	Status          string `json:"status"`
	StartedAtUnixMS int64  `json:"started_at_ms"`
	UptimeSeconds   int64  `json:"uptime_seconds"`
}

// ErrorResponse is returned for API errors that carry a single detail string.
type ErrorResponse struct {
	Detail string `json:"detail"`
}

// ValidationErrorItem describes one request validation failure.
type ValidationErrorItem struct {
	Loc  []any  `json:"loc"`
	Msg  string `json:"msg"`
	Type string `json:"type"`
}

// ValidationErrorResponse is returned for HTTP 422 validation errors.
type ValidationErrorResponse struct {
	Detail []ValidationErrorItem `json:"detail"`
}

// CookiesRequest contains the parameters accepted by GET /cookies.
type CookiesRequest struct {
	URL               string `json:"url"`
	Proxy             string `json:"proxy,omitempty"`
	Retries           int    `json:"retries,omitempty"`
	BypassCookieCache bool   `json:"bypassCookieCache,omitempty"`
}

// CookiesResponse is returned by GET /cookies.
type CookiesResponse struct {
	Cookies   map[string]string `json:"cookies"`
	UserAgent string            `json:"user_agent"`
}

// HTMLRequest contains the parameters accepted by GET /html.
type HTMLRequest struct {
	URL               string `json:"url"`
	Proxy             string `json:"proxy,omitempty"`
	Retries           int    `json:"retries,omitempty"`
	BypassCookieCache bool   `json:"bypassCookieCache,omitempty"`
}

// HTMLResponse is the typed result of GET /html.
type HTMLResponse struct {
	HTML             string      `json:"html"`
	StatusCode       int         `json:"status_code"`
	FinalURL         string      `json:"final_url"`
	UserAgent        string      `json:"user_agent"`
	CookieCount      int         `json:"cookie_count"`
	ProcessingTimeMS int64       `json:"processing_time_ms"`
	Headers          http.Header `json:"-"`
}

// FetchRequest contains the parameters accepted by GET /fetch.
type FetchRequest struct {
	URL               string `json:"url"`
	Proxy             string `json:"proxy,omitempty"`
	BypassCookieCache bool   `json:"bypassCookieCache,omitempty"`
}

// FetchResponse is the typed result of GET /fetch.
type FetchResponse struct {
	Body             []byte      `json:"body"`
	StatusCode       int         `json:"status_code"`
	ContentType      string      `json:"content_type"`
	FinalURL         string      `json:"final_url"`
	UserAgent        string      `json:"user_agent"`
	CookieCount      int         `json:"cookie_count"`
	ProcessingTimeMS int64       `json:"processing_time_ms"`
	Headers          http.Header `json:"-"`
}

// TurnstileResponse is returned by GET or POST /turnstile.
type TurnstileResponse struct {
	Token       string  `json:"token"`
	UserAgent   string  `json:"user_agent"`
	ElapsedTime float64 `json:"elapsed_time"`
	SiteKey     string  `json:"sitekey"`
	URL         string  `json:"url"`
}

// CacheClearResponse is returned by POST /cache/clear.
type CacheClearResponse struct {
	Status  string `json:"status"`
	Message string `json:"message"`
}

// FlareProxy is the proxy object accepted by FlareSolverr commands.
type FlareProxy struct {
	URL      string `json:"url"`
	Username string `json:"username,omitempty"`
	Password string `json:"password,omitempty"`
}

// FlareRequest is the JSON body accepted by POST /v1. Cmd selects the command.
// PostData is a pointer so callers can distinguish an absent field from an empty
// submitted form body.
type FlareRequest struct {
	Cmd               string           `json:"cmd"`
	URL               string           `json:"url,omitempty"`
	PostData          *string          `json:"postData,omitempty"`
	Cookies           []CookieInfo     `json:"cookies,omitempty"`
	MaxTimeout        int              `json:"maxTimeout,omitempty"`
	Proxy             *FlareProxy      `json:"proxy,omitempty"`
	Session           string           `json:"session,omitempty"`
	SessionTTLMinutes int              `json:"session_ttl_minutes,omitempty"`
	Headers           []map[string]any `json:"headers,omitempty"`
	UserAgent         string           `json:"userAgent,omitempty"`
	ReturnOnlyCookies bool             `json:"returnOnlyCookies,omitempty"`
	ReturnScreenshot  bool             `json:"returnScreenshot,omitempty"`
	Download          bool             `json:"download,omitempty"`
	ReturnRawHTML     bool             `json:"returnRawHtml,omitempty"`
	WaitInSeconds     int              `json:"waitInSeconds,omitempty"`
	DisableMedia      *bool            `json:"disableMedia,omitempty"`
	TabsTillVerify    *int             `json:"tabs_till_verify,omitempty"`
}

// FlareSolution is the solved page payload in a FlareSolverr response.
type FlareSolution struct {
	URL            string         `json:"url"`
	Status         int            `json:"status"`
	Headers        map[string]any `json:"headers"`
	Response       *string        `json:"response"`
	Cookies        []CookieInfo   `json:"cookies"`
	UserAgent      string         `json:"userAgent"`
	Screenshot     *string        `json:"screenshot"`
	TurnstileToken *string        `json:"turnstile_token"`
}

// FlareResponse is the JSON response returned by POST /v1.
type FlareResponse struct {
	Status         string         `json:"status"`
	Message        string         `json:"message"`
	Session        *string        `json:"session"`
	Sessions       []string       `json:"sessions"`
	StartTimestamp int64          `json:"startTimestamp"`
	EndTimestamp   int64          `json:"endTimestamp"`
	Version        string         `json:"version"`
	Solution       *FlareSolution `json:"solution"`
}

// IsError reports whether the FlareSolverr response has error status.
func (r *FlareResponse) IsError() bool {
	return r != nil && r.Status == "error"
}

// FlareIndexResponse is returned by GET /.
type FlareIndexResponse struct {
	Msg       string `json:"msg"`
	Version   string `json:"version"`
	UserAgent string `json:"userAgent"`
}
