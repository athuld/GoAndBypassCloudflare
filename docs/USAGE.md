# Usage

GoAndBypassCloudflare provides an HTTP API for solving Cloudflare challenges, collecting clearance cookies and Turnstile tokens, fetching rendered HTML or raw response bytes, and mirroring requests through a cleared browser session. Configuration is described in [CONFIGURATION.md](CONFIGURATION.md).

## Installation

### Docker (prebuilt image)

```bash
docker run -d --name goandbypasscloudflare -p 8191:8191 --shm-size=2g \
  -v goandbypasscloudflare_data:/data \
  ghcr.io/athuld/goandbypasscloudflare:latest
```

The published image targets `linux/amd64` and `linux/arm64`; Docker Desktop runs it on macOS and Windows as a Linux container.

### Docker Compose

`docker compose up -d` builds the local source tree automatically (Compose uses `pull_policy: build`), so the container matches the checked-out code. Rebuild explicitly after changes with:

```bash
docker compose up -d --build
```

### Build from source (Docker)

```bash
docker compose -f docker-compose.yml -f docker-compose.build.yml up -d --build
```

### From source

```bash
go build -o goandbypasscloudflare ./cmd/goandbypasscloudflare
./goandbypasscloudflare --browsers 3
```

Browsers always run headless, so no display server is required (the `--headless` flag and `CF_HEADLESS` are accepted for compatibility); caching (cookies, HTML/body responses, mirror sessions and the HTTP fast path) is enabled by default and can be disabled with `--enable-cache=false` or `CF_CACHE_ENABLED=false`, and `--auth-token` requires the token on every request. Camoufox is the default and auto-detected; set `CAMOUFOX_BINARY_PATH` or `CF_BROWSER_PATH` to pick a specific binary. Chromium is available as an explicit override via `CF_BROWSER_PATH`.

### Docker with Camoufox

The Docker image bundles Camoufox and runs it through the embedded Go Juggler bridge with per-request proxies, cookies and Turnstile support. To use a local Camoufox build instead, mount a directory containing the executable (`camoufox-bin` or `camoucat-bin`) and its resources over `/opt/camoufox`:

```bash
CAMOUFOX_DIR="$HOME/.cache/camoufox" \
  docker compose -f docker-compose.yml -f docker-compose.camoufox.yml up -d
```

Without Docker, point `CAMOUFOX_BINARY_PATH` or `CF_BROWSER_PATH` at the Camoufox executable; if it is in the standard Camoufox cache it is detected automatically.

## Authentication

When `CF_AUTH_TOKEN` (or `--auth-token`) is set, every request must include `x-auth-token: <token>`. This covers API routes, mirroring, `/docs`, `/openapi.json` and `/redoc`. Missing or wrong tokens return `401` with `{"detail":"Missing or invalid x-auth-token header"}`. CORS preflight requests are answered without auth. The header is stripped before a request is mirrored.

```bash
./goandbypasscloudflare --auth-token change-me
curl -H "x-auth-token: change-me" "http://localhost:8191/cookies?url=https://example.com"
```

## Cookies — `GET /cookies`

```bash
curl "http://localhost:8191/cookies?url=https://protected-site.com"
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
curl "http://localhost:8191/html?url=https://protected-site.com"
```

Returns raw HTML as `text/html; charset=utf-8` after the challenge clears, or from the response cache when caching is enabled. The HTTP response uses the actual final page status from the browser (for example `521` for a Cloudflare origin error page), defaulting to `200` when unknown; the HTML body and `x-cf-bypasser-*` headers are still returned. `CF_HTML_SETTLE_*` controls DOM settling. Response headers:

- `x-cf-bypasser-cookies` — number of cookies in the browser context
- `x-cf-bypasser-user-agent` — user agent used
- `x-cf-bypasser-final-url` — final URL after redirects and challenge navigation
- `x-processing-time-ms` — request processing time

## Raw bytes — `GET /fetch`

```bash
curl -o paper.pdf "http://localhost:8191/fetch?url=https://example.com/files/paper.pdf"
```

The browser solves the challenge on the URL's origin, fetches the resource from inside the page, and returns the response bytes with the status and `Content-Type` from the target server. If that fetch returns HTML, the browser waits briefly for a non-HTML document response (JS-gated downloads) and downloads that URL directly. Size is capped by `CF_FETCH_MAX_BYTES` (50 MB). Params: `url`, `proxy`, `bypassCookieCache`. Same `x-cf-bypasser-*` headers as `/html`.

## Turnstile — `GET` or `POST /turnstile`

```bash
curl "http://localhost:8191/turnstile?url=https://example.com/login&sitekey=0x4AAAAAA..."
```

```bash
curl -X POST "http://localhost:8191/turnstile" \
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

## Hard Cloudflare blocks

Explicit Cloudflare WAF block pages (`Sorry, you have been blocked`, `Error 1020`, or `Access Denied`/`Attention Required` pages without an active challenge) fail fast instead of polling, clicking or retrying. `/cookies`, `/html`, `/fetch`, `/turnstile` and mirrored routes return `500` with `{"detail":"Cloudflare has blocked this request. Probably your IP is banned for this site, check in your web browser."}`; FlareSolverr `/v1` returns the same message in its error response. Mirroring stops immediately when cookie generation or an upstream response is a hard block, without retrying or invalidating cookies.

Real Cloudflare challenges are never classified as hard blocks when active challenge signals are present (challenge scripts, `_cf_chl_opt`, solvable challenge IDs, Turnstile widget markup or challenge markers). Go callers can test `errors.Is(err, goandbypasscloudflare.ErrCloudflareBlocked)`.

## Request mirroring — any method on `/{path}`

Point your client at this server and pass the target host in `x-hostname`:

```bash
curl "http://localhost:8191/api/data" -H "x-hostname: example.com"

curl -X POST "http://localhost:8191/api/submit" \
  -H "x-hostname: example.com" \
  -H "Content-Type: application/json" \
  -d '{"key":"value"}'
```

Supported methods: GET, POST, PUT, DELETE, PATCH, HEAD, OPTIONS. Headers:

- `x-hostname` — required target host (`example.com` or `https://example.com`)
- `x-proxy` — optional proxy URL
- `x-bypass-cache` — `true`/`1`/`yes`/`on` to invalidate cached cookies and solve again

On a cookie cache miss or `x-bypass-cache`, the browser first visits the target URL to clear Cloudflare (just like a normal challenge page visit); the mirrored request itself is then sent with its original method, headers and body through the browser-matched TLS client (httpcloak Firefox fingerprint for Camoufox, Chrome for Chromium overrides). Cached cookies skip the browser visit. Redirects are followed by default so the mirrored response contains the final status, headers and body; set `CF_MIRROR_FOLLOW_REDIRECTS=false` to return the upstream 3xx response unchanged.

The server merges fresh Cloudflare cookies with any incoming `Cookie` header (Cloudflare cookies win on name conflicts), forces the cleared user agent, adds browser-matched default headers where missing, strips `x-hostname`, `x-proxy`, `x-bypass-cache`, `x-auth-token` and `Host`, and sends the request with a matching TLS/HTTP2 fingerprint (`CF_TLS_PROFILE` overrides the automatic preset). Responses keep the upstream status and headers (with `content-encoding: identity` and a corrected `content-length`) and add:

- `x-cf-bypasser-version: 3.0.0`
- `x-processing-time-ms`
- `x-cache-bypassed: true|false`

`/cache/*` paths are reserved and cannot be mirrored. Any endpoint that has `x-hostname` on a GET request mirrors instead of running its normal handler (including `/browsers` and `/turnstile`); POST `/turnstile` validates its JSON body first.

## FlareSolverr API — `GET /` and `POST /v1`

`GET /` returns the FlareSolverr index JSON. `POST /v1` accepts a JSON command body and returns the FlareSolverr v1 response shape (`status`, `message`, `session`, `sessions`, `startTimestamp`, `endTimestamp`, `version`, `solution`).

```bash
curl http://localhost:8191/

curl -X POST http://localhost:8191/v1 \
  -H "Content-Type: application/json" \
  -d '{"cmd":"request.get","url":"https://protected-site.com","maxTimeout":60000,"returnOnlyCookies":false}'
```

Supported commands:

- `sessions.create` — creates or returns a persistent session (`session` optional; `proxy` optional)
- `sessions.list` — returns `sessions`
- `sessions.destroy` — removes a session and its cookies
- `request.get` — solves a GET request; supports `session`, `session_ttl_minutes`, `cookies`, `proxy`, `maxTimeout`, `returnOnlyCookies`, `returnScreenshot`, `disableMedia`, `waitInSeconds`
- `request.post` — like `request.get` with `postData` form body

Request fields follow FlareSolverr: `cmd`, `url`, `postData`, `cookies` (list of cookie dicts), `proxy` (`{"url":"...","username":"...","password":"..."}`), `session`, `session_ttl_minutes`, `maxTimeout` (milliseconds, default 60000), `returnOnlyCookies`, `returnScreenshot`, `disableMedia`, `waitInSeconds`, plus deprecated `headers`, `userAgent`, `download`, `returnRawHtml`. Session cookies persist across requests; `solution` contains `url`, `status` (actual final page status, defaulting to 200 when unknown), `headers` (`{}` unless `returnOnlyCookies`), `response` HTML (or `null`), `cookies`, `userAgent`, `screenshot`, `turnstile_token`, with `message` set to `Challenge solved!` or `Challenge not detected!`. Browser-solved `/v1` requests wait for the page to settle using the `CF_HTML_SETTLE_*` DOM-settling logic before capturing `solution.response`, so a head-only page is not returned immediately after the challenge title changes. If that HTML read fails, `/v1` returns an error; if the captured HTML is empty or lacks a `<body>`, it is returned once but not written to the response cache. Errors return `500` with `status:"error"` and `message:"Error: ..."`; validation messages match FlareSolverr (`Request parameter 'cmd' is mandatory.`, etc.). `PROXY_URL`/`PROXY_USERNAME`/`PROXY_PASSWORD` supply a default proxy when a request has none.

Both `/` and `/v1` mirror to a target host when `x-hostname` is present, matching the catch-all mirroring behavior.

For Prowlarr configuration, tags, Docker networking and troubleshooting, see [PROWLARR.md](PROWLARR.md).

## Request dashboard (TUI)

The binary includes a live Go TUI dashboard for analysing solver traffic; there is no web dashboard. Run it against the server history file:

```bash
./goandbypasscloudflare dashboard --history-file dashboard-history.jsonl
# inside Compose (server writes /data/dashboard-history.jsonl):
docker compose exec goandbypasscloudflare goandbypasscloudflare dashboard
# inside a `docker run` container:
docker exec -it goandbypasscloudflare goandbypasscloudflare dashboard
```

The dashboard reads Overview, Runtime, Activity timeline, Sources, Failure causes, Status codes, Domains, Commands, Recent failures and Recent requests. It includes ratio bars in Overview/Runtime, a vertical success/failure timeline chart, and an inline Graph bar column in grouped tables. The Activity timeline uses fixed clock-aligned buckets for each range (15m: 1m, 1h: 5m, 24h: 1h, 7d: 6h, 30d: 1d) and tracks the newest bucket in section mode, so labels, bars and table column widths stay stable between refreshes; only entering row mode on the timeline pauses bucket tracking for manual browsing. The top bar shows server uptime from `/health`. Each section has a distinct accent color on its border, title and labels; failures and 4xx/5xx statuses are red, cache misses and warnings yellow, cache hits and success green, and methods/domains/commands have their own section-aware colors. Set `NO_COLOR=1` or `TERM=dumb` to disable ANSI color output. Runtime stats are fetched from the HTTP server when reachable (`--url`, default `http://127.0.0.1:8191`; pass `--auth-token` or set `CF_AUTH_TOKEN` if authentication is enabled).

Keys: `h`/`l` or `←`/`→` move left/right between sections, and `j`/`k` or `↓`/`↑` move up/down between sections (`Tab`/`Shift+Tab` cycle linearly). `Enter` enters row mode only on panels with row actions: Activity timeline (bucket highlight/detail), Recent failures and Recent requests. Other summary panels ignore `Enter`; Runtime opens its runtime-details popup directly with `Enter` or a mouse click. In row mode `j`/`k` or `↑`/`↓` move rows, `g`/`G` jump to first/last, and `Esc` exits row mode back to section traversal. On Recent failures/Recent requests rows, `Enter` or a mouse click opens a centered request-details popup showing timestamp, request ID, method, source, command, sanitized request URL, domain, status, cache result/source (`HIT`/`MISS`/`OFF`), duration, bytes, outcome and severity; while open `j`/`k` browse requests and `Enter`/`Esc` closes it, then a second `Esc` exits row mode. The Runtime popup shows server online/offline status, URL, live uptime, start time, browser pool totals and per-browser state, cache entry/hostname counts, the cached domain list, history path/events/error and playback state; `j`/`k` scroll and `g`/`G` jump to top/bottom, while `Enter`/`Esc` or a click closes it. `1`–`5` select 15m/1h/24h/7d/30d, `p` or space pause/resume, `r` refresh, `q`/`Ctrl+C` quit. The help menu is always shown at the bottom of the screen. Updates are live as new history events arrive.

The history file stores timestamp, request ID, method, source/command, sanitized request URL (credentials stripped and sensitive query values redacted), target domain hostname, status, cache status/source, duration, response bytes and outcome category/severity. Headers, cookies, request/response bodies and raw errors are never stored. Recording happens on a nonblocking buffered writer so solver requests are unaffected; health, CORS preflight, cache/browser and docs endpoints are excluded. Successful `/health`, `/browsers` and `/cache/stats` polling responses are also omitted from access logs so runtime refreshes do not flood the scraper logs; failed or non-2xx responses still log. In Docker Compose the named volume `dashboard_data` is mounted at `/data`, so history survives container recreation.

## Cache and pool

```bash
curl http://localhost:8191/cache/stats
curl -X POST http://localhost:8191/cache/clear
curl http://localhost:8191/browsers
```

`/cache/stats` returns `{"cached_entries":N,"total_hostnames":M,"hostnames":["example.com",...]}` with sorted cached target hostnames (older entries without a recorded hostname fall back to their cache key) and `/cache/clear` returns `{"status":"success","message":"Cache cleared successfully - N entries removed"}`. Clearing the cache also closes cached mirror sessions but leaves the browser pool running.

`/browsers` returns:

```json
{
  "total": 3, "available": 2, "busy": 1, "restarting": 0,
  "browsers": [{"index": 0, "state": "busy", "jobs": 12, "pid": 4211}]
}
```

## Request tracing and logs

Every request receives a trace ID, echoed in the `X-Request-ID` response header. Send your own `X-Request-ID` header (letters, digits, `-`, `_`, `.`, `:` up to 128 characters) to correlate logs with an upstream service; invalid values are replaced with a generated ID.

```bash
curl -H "X-Request-ID: order-42" "http://localhost:8191/cookies?url=https://example.com"
```

With `CF_LOG_TRACE_ID=true` on the server, log lines include `trace_id=order-42` for correlation.

Default logs are minimal human-readable lines on stderr: one line per request completion, cache hit, warning, error or lifecycle event. They omit timestamps, levels and `trace_id`; successful `/health` checks are not logged. Each line starts with a color-coded tag: red `[ERROR]`, yellow `[WARN]`, cyan `[CACHE HIT]` for response, cookie and FlareSolverr fast-path cache hits, green `[REQUEST]` for normal request logs, blue `[INFO]` and gray `[DEBUG]`. Request lines include the requested URL/target host where applicable and `cmd` for FlareSolverr `/v1` requests (`POST /v1 (cmd=request.get, url=https://example.com/)`). Set `CF_LOG_COLOR=false` or `NO_COLOR=1` to disable colors; plain tags remain. Set `CF_LOG_TRACE_ID=true` to append `trace_id` from `X-Request-ID` to each line (custom `Config.Logger` handlers always receive structured `trace_id`). Increase detail with `--log-level debug` or `CF_LOG_LEVEL=debug` to include request start, cache lookup, browser lifecycle, challenge, Turnstile, proxy/relay, mirror cookies/retries and fast-path phases. Proxy passwords, auth tokens, cookie values and sensitive query parameters such as `token`, `api_key`, `secret` and `password` are redacted.

## Health check

`GET /health` is public (no `x-auth-token` required) and returns:

```json
{"status":"ok","started_at_ms":1798372800000,"uptime_seconds":42}
```

`started_at_ms` is the server start time (Unix milliseconds) and `uptime_seconds` is its uptime at response time; the TUI uses these to render live uptime. The Compose healthcheck and `goandbypasscloudflare healthcheck` subcommand use this route.

## API docs

`/openapi.json`, `/docs` (Swagger UI) and `/redoc` are served by the Go binary and protected by `CF_AUTH_TOKEN` like every other route.

## MCP server — `POST /mcp`

The same server is a Model Context Protocol endpoint (Streamable HTTP, JSON-RPC 2.0, stateless). It is enabled by default and protected by `CF_AUTH_TOKEN` when configured. Disable it with `--mcp=false` or `CF_MCP_ENABLED=false`.

Supported JSON-RPC methods: `initialize`, `ping`, `tools/list`, `tools/call` and the `notifications/initialized` / `notifications/cancelled` notifications. `POST` accepts a single JSON-RPC message or a batch array (notifications are acknowledged with `202` and no body); `GET /mcp` returns `405` with `Allow: POST`; `x-hostname` mirrors like other routes.

Tools: `health`, `get_cookies`, `get_html`, `fetch`, `solve_turnstile`, `mirror_request`, `flare_request`, `cache_stats`, `cache_clear` and `browsers`. Tool failures are returned as MCP tool results with `isError: true` and the same detail messages as the HTTP endpoints (for example `Cloudflare has blocked this request...`). `flare_request` accepts the normal FlareSolverr `/v1` payload fields and returns the `/v1` response shape.

Example MCP client configuration:

```json
{
  "mcpServers": {
    "goandbypasscloudflare": {
      "type": "http",
      "url": "http://localhost:8191/mcp",
      "headers": { "x-auth-token": "your-token" }
    }
  }
}
```

Example tool call:

```bash
curl -X POST http://localhost:8191/mcp \
  -H 'Content-Type: application/json' \
  -d '{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"get_html","arguments":{"url":"https://example.com"}}}'
```

## Using the Go package

```go
import goandbypasscloudflare "github.com/athuld/GoAndBypassCloudflare"

cfg := goandbypasscloudflare.DefaultConfig()
cfg.BrowserCount = 3
cfg.BrowserPath = "/home/user/.cache/camoufox/camoufox-bin"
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
err := goandbypasscloudflare.Start(ctx, cfg, "0.0.0.0:8191")
```

For custom servers use `NewDefaultServer(cfg)` and call `Start`, or mount `server.Handler()` on your own listener. `NewServer(cfg, backend, mirror)` accepts custom `BypassService` and `MirrorService` implementations for tests or embedding.


## Typed HTTP client

`goandbypasscloudflare.Client` calls every HTTP endpoint and decodes into exported request and response structs. `NewClient` defaults an empty base URL to `http://localhost:8191`; set `AuthToken` for `x-auth-token` authentication or replace `HTTPClient` to customise transport.

```go
client := goandbypasscloudflare.NewClient(goandbypasscloudflare.DefaultBaseURL, "")
client.AuthToken = "change-me" // optional

health, err := client.Health(ctx)
index, err := client.Index(ctx)
cookies, err := client.Cookies(ctx, goandbypasscloudflare.CookiesRequest{URL: "https://example.com", Retries: 3})
html, err := client.HTML(ctx, goandbypasscloudflare.HTMLRequest{URL: "https://example.com"})
raw, err := client.Fetch(ctx, goandbypasscloudflare.FetchRequest{URL: "https://example.com/report.pdf"})
token, err := client.Turnstile(ctx, goandbypasscloudflare.TurnstileRequest{URL: "https://example.com", SiteKey: "0x4AAAAAA..."})
token, err = client.TurnstileGet(ctx, goandbypasscloudflare.TurnstileRequest{URL: "https://example.com", SiteKey: "0x4AAAAAA..."})
browsers, err := client.Browsers(ctx)
stats, err := client.CacheStats(ctx)
cleared, err := client.ClearCache(ctx)
spec, err := client.OpenAPI(ctx)
docs, err := client.Docs(ctx)
redoc, err := client.Redoc(ctx)

flared, err := client.RequestGet(ctx, goandbypasscloudflare.FlareRequest{URL: "https://example.com"})
created, err := client.CreateSession(ctx, "my-session", nil, 0)
sessions, err := client.ListSessions(ctx)
postData := "field=value"
posted, err := client.RequestPost(ctx, goandbypasscloudflare.FlareRequest{URL: "https://example.com", Session: "my-session", PostData: &postData})
destroyed, err := client.DestroySession(ctx, "my-session")

mirrored, err := client.Mirror(ctx, goandbypasscloudflare.MirrorInput{
    Method: "POST", Hostname: "example.com", Path: "/api/submit",
    Headers: http.Header{"Content-Type": {"application/json"}},
    Body:    []byte(`{"key":"value"}`),
})
```

Exported types include `HealthResponse`, `ErrorResponse`, `ValidationErrorResponse`, `CookiesRequest`, `CookiesResponse`, `HTMLRequest`, `HTMLResponse`, `FetchRequest`, `FetchResponse`, `TurnstileRequest`, `TurnstileResponse`, `CacheClearResponse`, `CacheStats`, `PoolStats`, `FlareRequest`, `FlareResponse`, `FlareSolution`, `FlareProxy`, `FlareIndexResponse`, `MirrorInput` and `MirrorResponse`. API errors return `*APIError` with `StatusCode`, `Detail`, `Validation`, `Flare`, `Header` and raw `Body`. Direct bypass methods and `MirrorRequest` return `ErrCloudflareBlocked` for explicit WAF blocks. HTML and fetch return upstream non-2xx responses in their typed result instead of an error, except hard-block pages; `Client.HTML` treats an upstream non-2xx response as an `HTMLResponse` when `x-cf-bypasser-final-url` is present, otherwise as an `APIError`. Mirror returns upstream non-2xx responses in its typed result. `MirrorResponse.Body` is a `MirrorBody` (`[]byte` with a `String()` method) for binary-safe zero-copy storage; `FetchResponse.Body` remains `[]byte`.

`Start`, `Server.Start` and the CLI default to `0.0.0.0:8191`, matching FlareSolverr. Use `DefaultHost`, `DefaultPort`, `DefaultListenAddr` and `DefaultBaseURL` for configuration in Go code. Passing an empty address to `Start` or `Server.Start` uses `DefaultListenAddr`.
