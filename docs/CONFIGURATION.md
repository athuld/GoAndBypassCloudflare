# Configuration

Every variable is optional and falls back to the default shown. `DefaultConfig()` reads these, and the CLI applies its flags by setting the matching environment variables.

## SSRF / trusted local CIDRs

URL validation runs on every request target and mirror hostname. It blocks loopback, private, link-local, documentation, multicast and other reserved ranges, including `198.18.0.0/15` (used by sing-box/OpenWrt Podkop FakeIP DNS). If your local resolver intentionally returns synthetic or private addresses for real public hosts, allow only the exact trusted ranges:

| Variable | Default | Description |
|---|---|---|
| `CF_SSRF_ALLOW_CIDRS` | unset (fail-closed) | Comma-separated CIDRs that override the default SSRF blocklist. Invalid entries are ignored. The `file:` scheme stays blocked even if all addresses are allowed. |

For example, with OpenWrt Podkop/sing-box FakeIP DNS:

```bash
export CF_SSRF_ALLOW_CIDRS=198.18.0.0/15,192.168.31.0/24
```

All DNS addresses returned for a hostname must be inside trusted CIDRs (or outside blocked ranges). Only add ranges controlled by your own router/network: allowing private ranges weakens SSRF protection, so keep the HTTP API on a trusted network and configure `CF_AUTH_TOKEN` if it is reachable by others. This setting does not change proxy or browser behavior; it only permits the target validation to pass.

## Authentication

| Variable | Default | Description |
|---|---|---|
| `CF_AUTH_TOKEN` | unset (off) | When set, every request (API routes, `/`, `/v1`, mirroring, `/browsers`, `/openapi.json`, `/docs`, `/redoc`) must send `x-auth-token: <value>` or gets `401`. `GET /health` stays public for liveness probes. Same as `--auth-token`. Never forwarded to mirrored sites. Leave unset for direct Prowlarr access because its FlareSolverr client does not send custom headers; see [PROWLARR.md](PROWLARR.md). |

## Caching (on by default)

Caching is enabled by default. Set `CF_CACHE_ENABLED=false` (or `--enable-cache=false`) to disable it. With caching disabled nothing is read from or written to disk, every request solves the challenge in a fresh browser context, and mirroring opens and closes a fresh HTTP session per request.

| Variable | Default | Description |
|---|---|---|
| `CF_CACHE_ENABLED` | `true` | Cache clearance cookies (memory + `cf_cookie_cache.json`), bounded HTML/body responses, and mirror sessions per `hostname:proxy`; enables the HTTP fast path before launching a browser and reuses cached clearance for repeated `/v1` GET requests. Set `false` to disable. Same as `--enable-cache`. |
| `CF_COOKIE_TTL_MINUTES` | `29` | Lifetime of cached clearance cookies. Keep under ~30 minutes; Cloudflare clearance is short-lived. |

The cache key is `md5(hostname + "\x00" + proxy)`. A cached result that was solved through a detected Cloudflare challenge is only trusted when it contains a non-empty `cf_clearance` cookie. Only 2xx responses are cached: Cloudflare 521/origin error pages, other non-2xx responses and hard-block pages are not stored, and detecting one clears stale cookie/response cache entries for that URL. The cache file is written atomically via a temporary file, `fsync` and rename; write failures are logged and never fail a request.

## MCP server

The MCP endpoint at `/mcp` is a stateless Model Context Protocol (Streamable HTTP, JSON-RPC 2.0) server exposing the solver operations as tools: `health`, `get_cookies`, `get_html`, `fetch`, `solve_turnstile`, `mirror_request`, `flare_request`, `cache_stats`, `cache_clear` and `browsers`. It is protected by `CF_AUTH_TOKEN` like every other route except `/health`; MCP clients should send `x-auth-token`. Internal `/v1` calls made by `flare_request` reuse the normal validation/session/response path without producing duplicate access logs or dashboard history events.

| Variable | Default | Description |
|---|---|---|
| `CF_MCP_ENABLED` | `true` | Expose the MCP JSON-RPC endpoint at `/mcp`. Same as `--mcp`; set `false` to disable. |

## Dashboard history

The built-in Go TUI dashboard reads an append-only JSONL request history. Recording is asynchronous and nonblocking on the request path. Stored metadata is timestamp, request ID, method, source/command, sanitized request URL (credentials stripped and sensitive query values redacted), target domain hostname, status, cache status/source (`hit`, `miss`, `disabled`), duration, response bytes, outcome category and severity; headers, cookies, request/response bodies and raw error strings are never written. Health checks, CORS preflight and internal cache/browser/docs endpoints are excluded. Recorder buffers drop events when full instead of slowing requests; history is compacted on shutdown and when the byte limit is exceeded. Activity timeline buckets are fixed and clock-aligned (15m→1m buckets, 1h→5m, 24h→1h, 7d→6h, 30d→1d) and table column widths/nice-axis graphs stay deterministic so live refreshes do not jitter.

| Variable | Default | Description |
|---|---|---|
| `CF_DASHBOARD_HISTORY_FILE` | unset for library; `dashboard-history.jsonl` for the CLI server; `/data/dashboard-history.jsonl` in Docker | JSONL history path. Empty disables history for library-created servers. |
| `CF_DASHBOARD_HISTORY_MAX_BYTES` | `52428800` (50 MiB) | Size threshold for compaction/rotation. |
| `CF_DASHBOARD_HISTORY_RETENTION_HOURS` | `720` (30 days) | Drop older events during compaction. |
| `CF_DASHBOARD_HISTORY_MAX_EVENTS` | `50000` | Keep at most this many newest events. |
| `CF_DASHBOARD_URL` | `http://127.0.0.1:8191` | Server URL used by the TUI for optional live runtime stats. |
| `CF_DASHBOARD_RANGE` | `1h` | Initial dashboard range: `15m`, `1h`, `24h`, `7d` or `30d`. |
| `CF_AUTH_TOKEN` | unset | Optional token used by the TUI when querying runtime stats. |

Run the dashboard with `./goandbypasscloudflare dashboard` or inside Compose with `docker compose exec goandbypasscloudflare goandbypasscloudflare dashboard`. Compose builds the local source tree by default (`pull_policy: build`), so the container binary includes the dashboard subcommand; use `docker compose up -d --build` after code changes. Flags: `--history-file`, `--url`, `--auth-token`, `--range`, `--refresh` (default `1s`, minimum `50ms`). Keys: section mode uses `h`/`l` or `←`/`→` left/right and `j`/`k` or `↑`/`↓` up/down (Tab/Shift+Tab cycle); `Enter` enters row mode only on actionable panels (Activity timeline buckets, and Recent failures/Recent requests rows) while non-Runtime summary panels ignore it. Runtime opens its details popup directly with `Enter` or a click; `j`/`k` scroll and `g`/`G` jump top/bottom, and `Enter`/`Esc` or a click closes it. The Runtime popup includes server status/URL, live uptime, browser pool and per-browser state, cache counts, cached domain list, history state and playback state. In row mode `j`/`k` or `↑`/`↓` move rows and `g`/`G` jump first/last; `Esc` returns to section traversal. On Recent failures/Recent requests, `Enter` or a mouse click opens a request-details popup with timestamp, request ID, method, source, command, sanitized URL, domain, status, cache result/source (`HIT`/`MISS`/`OFF`), duration, bytes, outcome and severity; `j`/`k` browse requests in the popup, and `Enter`/`Esc` closes it before a second `Esc` returns to section mode. Both request tables also have a Cache column. The top bar shows live server uptime from `/health` (`started_at_ms`, `uptime_seconds`). `1`–`5` switch range, `p`/space pause, `r` refresh, `q`/`Ctrl+C` quit; the help menu is always visible at the bottom. Panels include ratio bars, a stable clock-aligned timeline chart and nice-axis inline table graph bars; each section has a distinct accent color, with semantic red/yellow/green styling for failures, status codes, cache results, methods and graphs. `NO_COLOR` or `TERM=dumb` disables ANSI colors.

Docker Compose mounts the named volume `dashboard_data` at `/data`, so history survives container recreation.

## FlareSolverr proxy defaults

These environment variables apply to FlareSolverr `POST /v1` requests that do not include a `proxy` object (session proxies still take precedence).

| Variable | Default | Description |
|---|---|---|
| `PROXY_URL` | unset | Default proxy URL (for example `http://host:port` or `socks5://host:port`). |
| `PROXY_USERNAME` | unset | Optional username embedded into `PROXY_URL` when the payload has no proxy username. |
| `PROXY_PASSWORD` | unset | Optional password embedded into `PROXY_URL` when the payload has no proxy password. |

## Proxy exit-IP check

| Variable | Default | Description |
|---|---|---|
| `CF_IP_CHECK_ENABLED` | `false` | On each cache hit, check the proxy's exit IP and invalidate the cached cookies if it changed. |
| `CF_IP_CHECK_URL` | `https://api.ipify.org` | Plain-text endpoint returning the caller's IP, requested through the active proxy. |
| `CF_IP_CHECK_TIMEOUT` | `10` | Timeout in seconds for the exit-IP request. |

## Concurrency and resources

| Variable | Default | Description |
|---|---|---|
| `CF_BROWSERS` | `3` | Number of browser processes kept running and reused. Each request borrows one; extra requests queue. Same as `--browsers N`. |
| `CF_BROWSER_MAX_JOBS` | `200` | Recycle a browser after this many jobs. |
| `CF_JOB_TIMEOUT` | `120` | Seconds one request may hold a browser. On timeout the browser is replaced. |
| `CF_CHALLENGE_TIMEOUT` | `30` | Seconds to poll/click a Cloudflare challenge before giving up. |
| `CHALLENGE_POLL_SECONDS` | `0.1` | Seconds between challenge title checks and click attempts during an active challenge. DOM verification runs once the challenge title clears. |
| `CF_TURNSTILE_TIMEOUT` | `30` | Seconds to wait for a Turnstile token. |
| `CF_TURNSTILE_POLL` | `0.2` | Seconds between Turnstile status checks. |
| `CF_MIRROR_FOLLOW_REDIRECTS` | `true` | Follow 3xx redirects during mirroring and return the final response. Set `false` to return the upstream 3xx response and its `Location` header unchanged. |
| `CF_MIRROR_MAX_RETRIES` | `2` | Extra attempts after a mirrored request gets a 403 or a network error. |
| `CF_MIRROR_RETRY_DELAY` | `0.5` | Seconds between mirror retries. |
| `CF_MAX_SESSIONS` | `128` | Maximum cached mirror HTTP sessions (LRU, one per `hostname:proxy`). |

Browser navigation, HTTP fast paths, file downloads and egress-IP checks follow redirects automatically. `CF_MIRROR_FOLLOW_REDIRECTS` controls redirect handling for mirroring only.

## Logging

| Variable | Default | Description |
|---|---|---|
| `CF_LOG_LEVEL` | `info` | Log verbosity: `debug`, `info`, `warn` or `error`. Same as `--log-level`. Debug adds request start, cache lookup, browser lifecycle, challenge, Turnstile and mirror detail. |
| `CF_LOG_COLOR` | `true` | ANSI color tags: `[ERROR]` red, `[WARN]` yellow, `[CACHE HIT]` cyan, `[REQUEST]` green, `[INFO]` blue, `[DEBUG]` gray. Set `false` (or set `NO_COLOR=1`) to disable colors; readable tags remain. |
| `CF_LOG_TRACE_ID` | `false` | Append `trace_id=<id>` to log lines for request correlation. The ID is always returned in the `X-Request-ID` header and passed to a custom `Config.Logger`. |

Default logs are minimal human-readable lines on stderr, one per event (for example `[REQUEST] POST /v1 (cmd=request.get, url=https://example.com/) -> 200 in 12ms` or `[CACHE HIT] cookies served from cache: https://example.com/ (3 cookies)`). Request lines include the requested URL/target host where applicable and `cmd` for FlareSolverr `/v1` requests; response, cookie and FlareSolverr fast-path cache hits are tagged `[CACHE HIT]`. They omit timestamps, levels and `trace_id` unless `CF_LOG_TRACE_ID=true`; successful `/health`, `/browsers` and `/cache/stats` polling responses are skipped so dashboard runtime refreshes do not flood logs (errors and non-2xx responses still log). Each line is prefixed with a color-coded tag so errors, cache hits and normal requests stand out. Proxy credentials, auth tokens and sensitive query parameters are redacted.

## Browser (Camoufox default; Chromium optional)

| Variable | Default | Description |
|---|---|---|
| `CF_BROWSER_PATH` | auto-detect | Explicit browser executable. Takes precedence over everything else. |
| `CF_BROWSER_STARTUP_TIMEOUT` | `45` | Seconds to wait for browser startup (Camoufox `Browser.enable` or Chromium DevTools). A timed-out Camoufox launch is killed and retried once. Increase on slow or loaded hosts, for example `CF_BROWSER_STARTUP_TIMEOUT=120`. |
| `CAMOUFOX_BINARY_PATH` / `CAMOUFOX_EXECUTABLE` | unset | Camoufox executable override. Selected before cache auto-detection. |
| `CAMOUFOX_CACHE_DIR` | platform cache (`~/.cache/camoufox` on Linux) | Camoufox build directory. When set, only this directory is checked for Camoufox builds. |
| `CAMOUFOX_INSTALL_DIR` | unset | Additional directory checked for Camoufox executables. `/opt/camoufox` is always checked. |
| `CAMOU_CONFIG` / `CAMOU_CONFIG_1` | embedded Linux profile | JSON overrides merged over the embedded Camoufox fingerprint profile (navigator, screen, fonts, voices, WebGL). Set either variable to override individual fields. |
| `CAMOU_PREFS` / `CAMOU_PREFS_1` | embedded profile | JSON Firefox prefs merged into the generated `user.js`; defaults cover privacy, proxy and WebGL settings. |
| `FONTCONFIG_FILE` | bundled fonts config | Override the fontconfig file. Otherwise one is generated from Camoufox's bundled Linux fonts (`L`, `LM`, `LMW`, `LW`) when available. |
| `CF_HEADLESS` | always on | Ignored; browsers always run headless (kept for compatibility). |
| `CF_LOCALE` | `en-US` | Browser `--lang`/`Accept-Language` and the `Accept-Language` used by mirroring. |
| `CF_HTML_SETTLE_POLL` | `0.1` | Seconds between HTML snapshots while browser-rendered responses wait for the DOM to stabilise. |
| `CF_HTML_SETTLE_STABLE_ROUNDS` | `2` | Equal-length snapshots in a row required before returning. Set to `0` to disable settling. |
| `CF_HTML_SETTLE_MAX` | `1.2` | Maximum seconds browser-rendered responses wait for the DOM to stabilise. |
| `CF_FETCH_MAX_BYTES` | `52428800` | Largest response `/fetch` returns (50 MB). |
| `CF_BROWSER_NO_SANDBOX` | `false` (`true` in Docker) | Pass `--no-sandbox`; also applied automatically when running as root. |
| `PORT` | `8191` | Port for the server and the CLI default / Compose healthcheck. |

If Camoufox takes longer than the default startup window (for example on a busy or low-resource host, or after resuming a VM/container), raise `CF_BROWSER_STARTUP_TIMEOUT` (for example `CF_BROWSER_STARTUP_TIMEOUT=120`). A timed-out launch is cleaned up and retried once with the same timeout.

Browser-solved `POST /v1` requests wait for the DOM to settle using the `CF_HTML_SETTLE_*` settings before capturing `solution.response`, avoiding head-only HTML returned immediately after a challenge clears. If the HTML read fails, `/v1` returns an error; if the captured snapshot is empty or has no `<body`, it is returned once but skipped for response-cache storage so a partial page cannot poison subsequent requests.

Auto-detection order without `CF_BROWSER_PATH` is `CAMOUFOX_BINARY_PATH` / `CAMOUFOX_EXECUTABLE` / `CAMOUCAT_BINARY_PATH`, `/opt/camoufox`, `CAMOUFOX_INSTALL_DIR`, and the Camoufox cache. Camoufox is the default engine.

Each browser is launched with a unique temporary profile, with WebRTC non-proxied UDP disabled. Chromium uses a DevTools port; Camoufox is launched through an embedded Go Juggler bridge and gets fail-closed Firefox proxy preferences (`network.proxy.failover_direct=false`, `network.proxy.no_proxies_on=""`, `network.proxy.allow_hijacking_localhost=true`, `network.proxy.socks_remote_dns=true`). Headless mode replaces `HeadlessChrome` in Chromium user agents with `Chrome` and relaunches so frames inherit it. Parked browsers are suspended with `SIGSTOP` while idle and resumed on Acquire, keeping idle CPU near zero without tearing down the warm pool.

## TLS and HTTP fingerprinting

Mirroring, downloads and exit-IP checks use [httpcloak](https://github.com/sardanioss/httpcloak) for browser-matched TLS, HTTP/2, HTTP/3 and header-order fingerprints instead of a fixed Chrome client.

| Variable | Default | Description |
|---|---|---|
| `CF_TLS_PROFILE` | auto | httpcloak preset name. Auto selects `firefox-latest` for Camoufox and `chrome-latest` for Chromium. Examples: `firefox-148`, `firefox-latest-linux`, `chrome-latest`. |

The selected profile is paired with headers and User-Agent from the cleared browser session; httpcloak runs in TLS-only header mode so the browser's fetched headers are preserved while its TLS/HTTP2 fingerprint is applied.

## Proxies and relay

Each request uses its own disposable browser context, so a different proxy can be used per request without restarting the browser. Chromium-family browsers receive `proxyServer` on context creation; Camoufox receives the context proxy through Juggler's `Browser.setContextProxy`. Plain `http://host:port` proxies are passed to the browser directly. Proxies with credentials, HTTPS proxies (`https://`) and SOCKS4/SOCKS5 proxies go through a refcounted loopback relay bound to `127.0.0.1`. The relay never connects directly to a target if the upstream proxy fails; for `https://` proxies, a TLS handshake failure only falls back to plaintext when the peer's response shows it is speaking plaintext HTTP. Proxy passwords are redacted in logs and error messages.

## Example

```bash
export CF_COOKIE_TTL_MINUTES=20
export CF_IP_CHECK_ENABLED=true
export CF_CACHE_ENABLED=false
./goandbypasscloudflare --browsers 8
```
