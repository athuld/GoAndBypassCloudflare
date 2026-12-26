package goandbypasscloudflare

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
)

// APIError is returned when the service answers with a non-success status.
// Validation errors populate Validation, FlareSolverr errors populate Flare,
// and all errors retain the raw response body and headers.
type APIError struct {
	StatusCode int
	Detail     string
	Validation []ValidationErrorItem
	Flare      *FlareResponse
	Body       []byte
	Header     http.Header
}

func (e *APIError) Error() string {
	if e == nil {
		return "<nil>"
	}
	if e.Detail != "" {
		return fmt.Sprintf("GoAndBypassCloudflare API error %d: %s", e.StatusCode, e.Detail)
	}
	return fmt.Sprintf("GoAndBypassCloudflare API error %d: %s", e.StatusCode, http.StatusText(e.StatusCode))
}

// Client is a typed HTTP client for every GoAndBypassCloudflare endpoint.
// BaseURL, AuthToken and HTTPClient may be adjusted after construction.
type Client struct {
	BaseURL    string
	AuthToken  string
	HTTPClient *http.Client
}

// NewClient creates a client. Empty baseURL defaults to DefaultBaseURL.
func NewClient(baseURL, authToken string) *Client {
	if strings.TrimSpace(baseURL) == "" {
		baseURL = DefaultBaseURL
	}
	return &Client{
		BaseURL:    strings.TrimRight(baseURL, "/"),
		AuthToken:  authToken,
		HTTPClient: &http.Client{Timeout: 2 * time.Minute},
	}
}

func (c *Client) httpClient() *http.Client {
	if c.HTTPClient != nil {
		return c.HTTPClient
	}
	return http.DefaultClient
}

func (c *Client) endpoint(path, rawQuery string) (string, error) {
	base := strings.TrimSpace(c.BaseURL)
	if base == "" {
		base = DefaultBaseURL
	}
	u, err := url.Parse(base)
	if err != nil {
		return "", fmt.Errorf("invalid base URL: %w", err)
	}
	if u.Scheme == "" || u.Host == "" {
		return "", fmt.Errorf("invalid base URL %q", base)
	}
	if path == "" {
		path = "/"
	}
	if !strings.HasPrefix(path, "/") {
		path = "/" + path
	}
	u.Path = strings.TrimRight(u.Path, "/") + path
	u.RawQuery = rawQuery
	return u.String(), nil
}

func (c *Client) doRaw(ctx context.Context, method, path, rawQuery string, headers http.Header, body []byte, contentType string) (int, http.Header, []byte, error) {
	endpoint, err := c.endpoint(path, rawQuery)
	if err != nil {
		return 0, nil, nil, err
	}
	var reader io.Reader
	if body != nil {
		reader = bytes.NewReader(body)
	}
	req, err := http.NewRequestWithContext(ctx, method, endpoint, reader)
	if err != nil {
		return 0, nil, nil, err
	}
	for key, values := range headers {
		for _, value := range values {
			req.Header.Add(key, value)
		}
	}
	if contentType != "" {
		req.Header.Set("Content-Type", contentType)
	}
	if req.Header.Get(HeaderAuthToken) == "" && c.AuthToken != "" {
		req.Header.Set(HeaderAuthToken, c.AuthToken)
	}
	resp, err := c.httpClient().Do(req)
	if err != nil {
		return 0, nil, nil, err
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(resp.Body)
	if err != nil {
		return resp.StatusCode, resp.Header.Clone(), nil, err
	}
	return resp.StatusCode, resp.Header.Clone(), data, nil
}

func apiError(status int, header http.Header, body []byte) *APIError {
	apiErr := &APIError{StatusCode: status, Header: header.Clone(), Body: append([]byte(nil), body...)}
	var single ErrorResponse
	if json.Unmarshal(body, &single) == nil && single.Detail != "" {
		apiErr.Detail = single.Detail
		return apiErr
	}
	var validation ValidationErrorResponse
	if json.Unmarshal(body, &validation) == nil && len(validation.Detail) > 0 {
		apiErr.Validation = validation.Detail
		apiErr.Detail = validation.Detail[0].Msg
		return apiErr
	}
	var flare FlareResponse
	if json.Unmarshal(body, &flare) == nil && flare.Status != "" {
		apiErr.Flare = &flare
		apiErr.Detail = strings.TrimPrefix(flare.Message, "Error: ")
		return apiErr
	}
	if text := strings.TrimSpace(string(body)); text != "" {
		apiErr.Detail = text
	}
	return apiErr
}

func decodeJSON[T any](status int, header http.Header, body []byte, out *T) error {
	if status < 200 || status >= 300 {
		return apiError(status, header, body)
	}
	if err := json.Unmarshal(body, out); err != nil {
		return fmt.Errorf("decode response: %w", err)
	}
	return nil
}

func intHeader(header http.Header, name string) int {
	value, _ := strconv.Atoi(strings.TrimSpace(header.Get(name)))
	return value
}

func addQuery(values url.Values, key, value string) {
	if value != "" {
		values.Set(key, value)
	}
}

// Health calls GET /health. It never requires authentication.
func (c *Client) Health(ctx context.Context) (*HealthResponse, error) {
	status, header, body, err := c.doRaw(ctx, http.MethodGet, "/health", "", nil, nil, "")
	if err != nil {
		return nil, err
	}
	var out HealthResponse
	if err := decodeJSON(status, header, body, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

// Index calls GET / and returns the FlareSolverr-compatible readiness payload.
func (c *Client) Index(ctx context.Context) (*FlareIndexResponse, error) {
	status, header, body, err := c.doRaw(ctx, http.MethodGet, "/", "", nil, nil, "")
	if err != nil {
		return nil, err
	}
	var out FlareIndexResponse
	if err := decodeJSON(status, header, body, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

// Cookies calls GET /cookies.
func (c *Client) Cookies(ctx context.Context, req CookiesRequest) (*CookiesResponse, error) {
	values := url.Values{}
	addQuery(values, "url", req.URL)
	addQuery(values, "proxy", req.Proxy)
	if req.Retries > 0 {
		values.Set("retries", strconv.Itoa(req.Retries))
	}
	if req.BypassCookieCache {
		values.Set("bypassCookieCache", "true")
	}
	status, header, body, err := c.doRaw(ctx, http.MethodGet, "/cookies", values.Encode(), nil, nil, "")
	if err != nil {
		return nil, err
	}
	var out CookiesResponse
	if err := decodeJSON(status, header, body, &out); err != nil {
		return nil, err
	}
	if out.Cookies == nil {
		out.Cookies = map[string]string{}
	}
	return &out, nil
}

// HTML calls GET /html.
func (c *Client) HTML(ctx context.Context, req HTMLRequest) (*HTMLResponse, error) {
	values := url.Values{}
	addQuery(values, "url", req.URL)
	addQuery(values, "proxy", req.Proxy)
	if req.Retries > 0 {
		values.Set("retries", strconv.Itoa(req.Retries))
	}
	if req.BypassCookieCache {
		values.Set("bypassCookieCache", "true")
	}
	status, header, body, err := c.doRaw(ctx, http.MethodGet, "/html", values.Encode(), nil, nil, "")
	if err != nil {
		return nil, err
	}
	if status < 200 || status >= 300 {
		if header.Get(HeaderFinalURL) == "" {
			return nil, apiError(status, header, body)
		}
	}
	return &HTMLResponse{
		HTML:             string(body),
		StatusCode:       status,
		FinalURL:         header.Get(HeaderFinalURL),
		UserAgent:        header.Get(HeaderUserAgent),
		CookieCount:      intHeader(header, HeaderCookiesCount),
		ProcessingTimeMS: int64(intHeader(header, HeaderProcessingTime)),
		Headers:          header,
	}, nil
}

// Fetch calls GET /fetch. Upstream HTTP error statuses are returned as a
// FetchResponse without an error; API failures return APIError.
func (c *Client) Fetch(ctx context.Context, req FetchRequest) (*FetchResponse, error) {
	values := url.Values{}
	addQuery(values, "url", req.URL)
	addQuery(values, "proxy", req.Proxy)
	if req.BypassCookieCache {
		values.Set("bypassCookieCache", "true")
	}
	status, header, body, err := c.doRaw(ctx, http.MethodGet, "/fetch", values.Encode(), nil, nil, "")
	if err != nil {
		return nil, err
	}
	if status < 200 || status >= 300 {
		if header.Get(HeaderFinalURL) == "" {
			return nil, apiError(status, header, body)
		}
	}
	return &FetchResponse{
		Body:             body,
		StatusCode:       status,
		ContentType:      header.Get("Content-Type"),
		FinalURL:         header.Get(HeaderFinalURL),
		UserAgent:        header.Get(HeaderUserAgent),
		CookieCount:      intHeader(header, HeaderCookiesCount),
		ProcessingTimeMS: int64(intHeader(header, HeaderProcessingTime)),
		Headers:          header,
	}, nil
}

// Turnstile calls POST /turnstile.
func (c *Client) Turnstile(ctx context.Context, req TurnstileRequest) (*TurnstileResponse, error) {
	payload, err := json.Marshal(req)
	if err != nil {
		return nil, err
	}
	status, header, body, err := c.doRaw(ctx, http.MethodPost, "/turnstile", "", nil, payload, "application/json")
	if err != nil {
		return nil, err
	}
	var out TurnstileResponse
	if err := decodeJSON(status, header, body, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

// TurnstileGet calls GET /turnstile with query parameters.
func (c *Client) TurnstileGet(ctx context.Context, req TurnstileRequest) (*TurnstileResponse, error) {
	values := url.Values{}
	addQuery(values, "url", req.URL)
	addQuery(values, "sitekey", req.SiteKey)
	addQuery(values, "action", req.Action)
	addQuery(values, "cdata", req.CData)
	addQuery(values, "pagedata", req.PageData)
	addQuery(values, "proxy", req.Proxy)
	status, header, body, err := c.doRaw(ctx, http.MethodGet, "/turnstile", values.Encode(), nil, nil, "")
	if err != nil {
		return nil, err
	}
	var out TurnstileResponse
	if err := decodeJSON(status, header, body, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

// Browsers calls GET /browsers.
func (c *Client) Browsers(ctx context.Context) (*PoolStats, error) {
	status, header, body, err := c.doRaw(ctx, http.MethodGet, "/browsers", "", nil, nil, "")
	if err != nil {
		return nil, err
	}
	var out PoolStats
	if err := decodeJSON(status, header, body, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

// CacheStats calls GET /cache/stats.
func (c *Client) CacheStats(ctx context.Context) (*CacheStats, error) {
	status, header, body, err := c.doRaw(ctx, http.MethodGet, "/cache/stats", "", nil, nil, "")
	if err != nil {
		return nil, err
	}
	var out CacheStats
	if err := decodeJSON(status, header, body, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

// ClearCache calls POST /cache/clear.
func (c *Client) ClearCache(ctx context.Context) (*CacheClearResponse, error) {
	status, header, body, err := c.doRaw(ctx, http.MethodPost, "/cache/clear", "", nil, nil, "")
	if err != nil {
		return nil, err
	}
	var out CacheClearResponse
	if err := decodeJSON(status, header, body, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

// Flare calls POST /v1 with an arbitrary FlareSolverr command. On an error
// response the decoded FlareResponse is returned alongside APIError.
func (c *Client) Flare(ctx context.Context, req FlareRequest) (*FlareResponse, error) {
	payload, err := json.Marshal(req)
	if err != nil {
		return nil, err
	}
	status, header, body, err := c.doRaw(ctx, http.MethodPost, "/v1", "", nil, payload, "application/json")
	if err != nil {
		return nil, err
	}
	var out FlareResponse
	decoded := json.Unmarshal(body, &out) == nil
	if status < 200 || status >= 300 {
		apiErr := apiError(status, header, body)
		if decoded && out.Status != "" {
			apiErr.Flare = &out
			apiErr.Detail = strings.TrimPrefix(out.Message, "Error: ")
			return &out, apiErr
		}
		return nil, apiErr
	}
	if !decoded {
		return nil, fmt.Errorf("decode FlareSolverr response: %w", json.Unmarshal(body, &out))
	}
	if out.IsError() {
		return &out, &APIError{StatusCode: status, Detail: strings.TrimPrefix(out.Message, "Error: "), Flare: &out, Header: header, Body: body}
	}
	return &out, nil
}

// CreateSession calls sessions.create.
func (c *Client) CreateSession(ctx context.Context, session string, proxy *FlareProxy, ttlMinutes int) (*FlareResponse, error) {
	return c.Flare(ctx, FlareRequest{Cmd: FlareCmdSessionsCreate, Session: session, Proxy: proxy, SessionTTLMinutes: ttlMinutes})
}

// ListSessions calls sessions.list.
func (c *Client) ListSessions(ctx context.Context) (*FlareResponse, error) {
	return c.Flare(ctx, FlareRequest{Cmd: FlareCmdSessionsList})
}

// DestroySession calls sessions.destroy.
func (c *Client) DestroySession(ctx context.Context, session string) (*FlareResponse, error) {
	return c.Flare(ctx, FlareRequest{Cmd: FlareCmdSessionsDestroy, Session: session})
}

// RequestGet calls request.get. req.Cmd is set automatically.
func (c *Client) RequestGet(ctx context.Context, req FlareRequest) (*FlareResponse, error) {
	req.Cmd = FlareCmdRequestGet
	return c.Flare(ctx, req)
}

// RequestPost calls request.post. req.Cmd is set automatically.
func (c *Client) RequestPost(ctx context.Context, req FlareRequest) (*FlareResponse, error) {
	req.Cmd = FlareCmdRequestPost
	return c.Flare(ctx, req)
}

// Mirror calls the catch-all mirror route using x-hostname, x-proxy and
// x-bypass-cache. Upstream HTTP error statuses are returned as a MirrorResponse
// without an error; API failures return APIError.
func (c *Client) Mirror(ctx context.Context, input MirrorInput) (*MirrorResponse, error) {
	headers := input.Headers.Clone()
	if headers == nil {
		headers = http.Header{}
	}
	headers.Set(HeaderHostname, input.Hostname)
	if input.Proxy != "" {
		headers.Set(HeaderProxy, input.Proxy)
	}
	if input.BypassCache {
		headers.Set(HeaderBypassCache, "true")
	}
	method := input.Method
	if method == "" {
		method = http.MethodGet
	}
	path := input.Path
	if path == "" {
		path = "/"
	}
	status, header, body, err := c.doRaw(ctx, method, path, input.QueryString, headers, input.Body, "")
	if err != nil {
		return nil, err
	}
	if status < 200 || status >= 300 {
		if header.Get(HeaderVersion) == "" {
			return nil, apiError(status, header, body)
		}
	}
	return &MirrorResponse{StatusCode: status, Headers: header, Body: MirrorBody(body)}, nil
}

// OpenAPI calls GET /openapi.json.
func (c *Client) OpenAPI(ctx context.Context) ([]byte, error) {
	status, header, body, err := c.doRaw(ctx, http.MethodGet, "/openapi.json", "", nil, nil, "")
	if err != nil {
		return nil, err
	}
	if status < 200 || status >= 300 {
		return nil, apiError(status, header, body)
	}
	return body, nil
}

// Docs calls GET /docs and returns the HTML documentation page.
func (c *Client) Docs(ctx context.Context) ([]byte, error) {
	status, header, body, err := c.doRaw(ctx, http.MethodGet, "/docs", "", nil, nil, "")
	if err != nil {
		return nil, err
	}
	if status < 200 || status >= 300 {
		return nil, apiError(status, header, body)
	}
	return body, nil
}

// Redoc calls GET /redoc and returns the ReDoc HTML page.
func (c *Client) Redoc(ctx context.Context) ([]byte, error) {
	status, header, body, err := c.doRaw(ctx, http.MethodGet, "/redoc", "", nil, nil, "")
	if err != nil {
		return nil, err
	}
	if status < 200 || status >= 300 {
		return nil, apiError(status, header, body)
	}
	return body, nil
}

// IsAPIError reports whether err is or wraps an APIError.
func IsAPIError(err error) bool {
	var target *APIError
	return errors.As(err, &target)
}
