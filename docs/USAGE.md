# Usage

GoAndBypassCloudflare provides an HTTP API for solving Cloudflare challenges, collecting clearance cookies and Turnstile tokens, fetching rendered HTML or raw response bytes, and mirroring requests through a cleared browser session. Configuration is described in [CONFIGURATION.md](CONFIGURATION.md).

## Installation

### Docker Compose

```bash
docker compose up -d --build
```

### Docker

```bash
docker build -t goandbypasscloudflare .
docker run --rm -p 8000:8000 --shm-size=2g goandbypasscloudflare --browsers 3
```

### From source

```bash
go build -o goandbypasscloudflare ./cmd/goandbypasscloudflare
./goandbypasscloudflare --browsers 3
```

`--headless` runs Brave without a window (Cloudflare may detect it), `--enable-cache` turns on cookie and mirror-session caching, and `--auth-token` requires the token on every request. Brave is auto-detected from standard Linux/macOS locations; set `CF_BROWSER_PATH` to use a different binary.

## Authentication

When `CF_AUTH_TOKEN` (or `--auth-token`) is set, every request must include `x-auth-token: <token>`. This covers API routes, mirroring, `/docs`, `/openapi.json` and `/redoc`. Missing or wrong tokens return `401` with `{"detail":"Missing or invalid x-auth-token header"}`. CORS preflight requests are answered without auth. The header is stripped before a request is mirrored.

```bash
./goandbypasscloudflare --auth-token change-me
curl -H "x-auth-token: change-me" "http://localhost:8000/cookies?url=https://example.com"
```

## Cookies — `GET /cookies`

```bash
curl "http://localhost:8000/cookies?url=https://protected-site.com"
```

```json
{
  "cookies": {"cf_clearance": "..."},
  "user_agent": "Mozilla/5.0 ..."
}
```

Query parameters: `url` (required unless `x-hostname` is present), `retries` (1–10, default 5), `proxy` (`http://`, `https://`, `socks4://`, `socks5://`), `bypassCookieCache` (boolean, default false). Only public http(s) URLs are accepted.

Send both `cookies` and `user_agent` back when using the cookies in your own HTTP client; Cloudflare binds the clearance cookie to the user agent that earned it.

## Rendered HTML — `GET /html`

```bash
curl "http://localhost:8000/html?url=https://protected-site.com"
```

Returns raw HTML as `text/html; charset=utf-8` after the challenge clears and the DOM stops changing (`CF_HTML_SETTLE_*`). Response headers:

- `x-cf-bypasser-cookies` — number of cookies in the browser context
- `x-cf-bypasser-user-agent` — user agent used
- `x-cf-bypasser-final-url` — final URL after redirects and challenge navigation
- `x-processing-time-ms` — request processing time

## Raw bytes — `GET /fetch`

```bash
curl -o paper.pdf "http://localhost:8000/fetch?url=https://example.com/files/paper.pdf"
```

The browser solves the challenge on the URL's origin, fetches the resource from inside the page, and returns the response bytes with the status and `Content-Type` from the target server. If that fetch returns HTML, the browser waits briefly for a non-HTML document response (JS-gated downloads) and downloads that URL directly. Size is capped by `CF_FETCH_MAX_BYTES` (50 MB). Params: `url`, `proxy`, `bypassCookieCache`. Same `x-cf-bypasser-*` headers as `/html`.

## Turnstile — `GET` or `POST /turnstile`

```bash
curl "http://localhost:8000/turnstile?url=https://example.com/login&sitekey=0x4AAAAAA..."
```

```bash
curl -X POST "http://localhost:8000/turnstile" \
  -H "Content-Type: application/json" \
  -d '{"url":"https://example.com/login","sitekey":"0x4AAAAAA...","action":"login","proxy":"http://user:pass@host:port"}'
```

```json
{
  "token": "0.csb....",
  "user_agent": "Mozilla/5.0 ...",
  "elapsed_time": 1.45,
  "sitekey": "0x4AAAAAA...",
  "url": "https://example.com/login"
}
```

Fields: `url` and `sitekey` are required; `action`, `cdata`, `pagedata` and `proxy` are optional. The browser navigates to the target origin while CDP intercepts the document request and injects a minimal widget page. Interactive checkboxes are found through open/closed shadow roots and same/cross-origin iframes and clicked natively. POST validation failures return `422`; GET validation failures return `400`; solving failures return `500` with `{"detail":"Failed to solve Cloudflare Turnstile challenge"}`.

## Request mirroring — any method on `/{path}`

Point your client at this server and pass the target host in `x-hostname`:

```bash
curl "http://localhost:8000/api/data" -H "x-hostname: example.com"

curl -X POST "http://localhost:8000/api/submit" \
  -H "x-hostname: example.com" \
  -H "Content-Type: application/json" \
  -d '{"key":"value"}'
```

Supported methods: GET, POST, PUT, DELETE, PATCH, HEAD, OPTIONS. Headers:

- `x-hostname` — required target host (`example.com` or `https://example.com`)
- `x-proxy` — optional proxy URL
- `x-bypass-cache` — `true`/`1`/`yes`/`on` to invalidate cached cookies and solve again

The server merges fresh Cloudflare cookies with any incoming `Cookie` header (Cloudflare cookies win on name conflicts), forces the cleared user agent, adds Chrome default headers where missing, strips `x-hostname`, `x-proxy`, `x-bypass-cache`, `x-auth-token` and `Host`, and sends the request with a Chrome TLS fingerprint. Redirects are not followed. Responses keep the upstream status and headers (with `content-encoding: identity` and a corrected `content-length`) and add:

- `x-cf-bypasser-version: 3.0.0`
- `x-processing-time-ms`
- `x-cache-bypassed: true|false`

`/cache/*` paths are reserved and cannot be mirrored. Any endpoint that has `x-hostname` on a GET request mirrors instead of running its normal handler (including `/browsers` and `/turnstile`); POST `/turnstile` validates its JSON body first.

## Cache and pool

```bash
curl http://localhost:8000/cache/stats
curl -X POST http://localhost:8000/cache/clear
curl http://localhost:8000/browsers
```

`/cache/stats` returns `{"cached_entries":N,"total_hostnames":M,"hostnames":[...]}` and `/cache/clear` returns `{"status":"success","message":"Cache cleared successfully - N entries removed"}`. Clearing the cache also closes cached mirror sessions but leaves the browser pool running.

`/browsers` returns:

```json
{
  "total": 3, "available": 2, "busy": 1, "restarting": 0,
  "browsers": [{"index": 0, "state": "busy", "jobs": 12, "pid": 4211}]
}
```

## API docs

`/openapi.json`, `/docs` (Swagger UI) and `/redoc` are served by the Go binary and protected by `CF_AUTH_TOKEN` like every other route.

## Using the Go package

```go
import goandbypasscloudflare "github.com/athuld/GoAndBypassCloudflare"

cfg := goandbypasscloudflare.DefaultConfig()
cfg.BrowserCount = 3
cfg.BrowserPath = "/usr/bin/brave-browser"
cfg.CacheEnabled = true

b, err := goandbypasscloudflare.NewCFBypasser(cfg)
if err != nil {
    return err
}
if err := b.Start(ctx); err != nil {
    return err
}
defer b.Cleanup()

cookies, err := b.GetOrGenerateCookies(ctx, "https://example.com", "", false)
if err != nil || cookies == nil {
    return fmt.Errorf("bypass failed: %w", err)
}
fmt.Println(cookies.UserAgent, cookies.Cookies["cf_clearance"])

raw, err := b.FetchBytes(ctx, "https://example.com/report.pdf", "", false)
fmt.Println(raw.StatusCode, raw.ContentType, len(raw.Body))

mirrored, err := b.MirrorRequest(ctx, goandbypasscloudflare.MirrorInput{
    Method: "POST", Hostname: "example.com", Path: "/api/submit",
    Headers: http.Header{"Content-Type": {"application/json"}},
    Body:    []byte(`{"key":"value"}`),
})
```

Direct methods:

- `GetOrGenerateCookies(ctx, url, proxy, bypassCache) (*BrowserData, error)`
- `GetOrGenerateHTML(ctx, url, proxy, bypassCache) (*BrowserData, error)`
- `FetchBytes(ctx, url, proxy, bypassCache) (*BrowserData, error)`
- `GetTurnstileToken(ctx, TurnstileRequest, timeout) (*TurnstileToken, error)`
- `MirrorRequest(ctx, MirrorInput) (*MirrorResponse, error)`
- `PoolStats()`, `CacheStats()`, `ClearCache()`, `InvalidateCookies(url, proxy)`

To run the HTTP API from Go without the CLI:

```go
cfg := goandbypasscloudflare.DefaultConfig()
err := goandbypasscloudflare.Start(ctx, cfg, "0.0.0.0:8000")
```

For custom servers use `NewDefaultServer(cfg)` and call `Start`, or mount `server.Handler()` on your own listener. `NewServer(cfg, backend, mirror)` accepts custom `BypassService` and `MirrorService` implementations for tests or embedding.
