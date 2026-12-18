# Configuration

Every variable is optional and falls back to the default shown. `DefaultConfig()` reads these, and the CLI applies its flags by setting the matching environment variables.

## Authentication

| Variable | Default | Description |
|---|---|---|
| `CF_AUTH_TOKEN` | unset (off) | When set, every request (API routes, mirroring, `/browsers`, `/openapi.json`, `/docs`, `/redoc`) must send `x-auth-token: <value>` or gets `401`. Same as `--auth-token`. Never forwarded to mirrored sites. |

## Caching (off by default)

With caching disabled nothing is read from or written to disk, every request solves the challenge in a fresh browser context, and mirroring opens and closes a fresh HTTP session per request.

| Variable | Default | Description |
|---|---|---|
| `CF_CACHE_ENABLED` | `false` | Cache clearance cookies (memory + `cf_cookie_cache.json`) and reuse mirror sessions per `hostname:proxy`. Same as `--enable-cache`. |
| `CF_COOKIE_TTL_MINUTES` | `29` | Lifetime of cached clearance cookies. Keep under ~30 minutes; Cloudflare clearance is short-lived. |

The cache key is `md5(hostname + "\x00" + proxy)`. A cached result that was solved through a detected Cloudflare challenge is only trusted when it contains a non-empty `cf_clearance` cookie. The cache file is written atomically via a temporary file, `fsync` and rename; write failures are logged and never fail a request.

## Proxy exit-IP check

| Variable | Default | Description |
|---|---|---|
| `CF_IP_CHECK_ENABLED` | `false` | On each cache hit, check the proxy's exit IP and invalidate the cached cookies if it changed. |
| `CF_IP_CHECK_URL` | `https://api.ipify.org` | Plain-text endpoint returning the caller's IP, requested through the active proxy. |
| `CF_IP_CHECK_TIMEOUT` | `10` | Timeout in seconds for the exit-IP request. |

## Concurrency and resources

| Variable | Default | Description |
|---|---|---|
| `CF_BROWSERS` | `3` | Number of Brave processes kept running and reused. Each request borrows one; extra requests queue. Same as `--browsers N`. |
| `CF_BROWSER_MAX_JOBS` | `200` | Recycle a browser after this many jobs. |
| `CF_JOB_TIMEOUT` | `120` | Seconds one request may hold a browser. On timeout the browser is replaced. |
| `CF_CHALLENGE_TIMEOUT` | `30` | Seconds to poll/click a Cloudflare challenge before giving up. |
| `CHALLENGE_POLL_SECONDS` | `0.25` | Seconds between challenge state checks. |
| `CF_TURNSTILE_TIMEOUT` | `30` | Seconds to wait for a Turnstile token. |
| `CF_TURNSTILE_POLL` | `0.2` | Seconds between Turnstile status checks. |
| `CF_MIRROR_MAX_RETRIES` | `2` | Extra attempts after a mirrored request gets a 403 or a network error. |
| `CF_MIRROR_RETRY_DELAY` | `0.5` | Seconds between mirror retries. |
| `CF_MAX_SESSIONS` | `128` | Maximum cached mirror HTTP sessions (LRU, one per `hostname:proxy`). |

## Browser (Brave over CDP)

| Variable | Default | Description |
|---|---|---|
| `CF_BROWSER_PATH` | auto-detect | Path to the Brave/Chromium executable. Auto-detection tries macOS Brave, `/usr/bin/brave-browser`, `/usr/bin/brave-browser-stable`, `/opt/brave.com/brave/brave`. |
| `CF_HEADLESS` | `false` (`true` in Docker) | Run headless. Same as `--headless`. |
| `CF_LOCALE` | `en-US` | Browser `--lang`/`Accept-Language` and the `Accept-Language` used by mirroring. |
| `CF_HTML_SETTLE_POLL` | `0.5` | Seconds between HTML snapshots while `/html` waits for the DOM to stabilise. |
| `CF_HTML_SETTLE_STABLE_ROUNDS` | `2` | Equal-length snapshots in a row required before returning. Set to `0` to disable settling. |
| `CF_HTML_SETTLE_MAX` | `10` | Maximum seconds `/html` waits for the DOM to stabilise. |
| `CF_FETCH_MAX_BYTES` | `52428800` | Largest response `/fetch` returns (50 MB). |
| `CF_BROWSER_NO_SANDBOX` | `false` (`true` in Docker) | Pass `--no-sandbox`; also applied automatically when running as root. |
| `PORT` | `8000` | Port for the server and the CLI default / Docker healthcheck. |

Each browser is launched with a unique temporary profile and its own DevTools port, with WebRTC non-proxied UDP disabled and Brave's own domains (`brave.com`, `bravesoftware.com`, `brave.software` and subdomains) resolved to `~NOTFOUND`. The proxy relay refuses those domains as well. Headless mode replaces `HeadlessChrome` in the browser user agent with `Chrome` and relaunches with that user agent so frames inherit it.

## Proxies and relay

Each request uses its own disposable browser context, so a different proxy can be used per request without restarting the browser. Plain `http://host:port` proxies are passed to the browser directly. Proxies with credentials, HTTPS proxies (`https://`) and SOCKS4/SOCKS5 proxies go through a refcounted loopback relay bound to `127.0.0.1`. The relay never connects directly to a target if the upstream proxy fails; for `https://` proxies, a TLS handshake failure only falls back to plaintext when the peer's response shows it is speaking plaintext HTTP. Proxy passwords are redacted in logs and error messages.

## Example

```bash
export CF_COOKIE_TTL_MINUTES=20
export CF_IP_CHECK_ENABLED=true
export CF_CACHE_ENABLED=true
./goandbypasscloudflare --browsers 8
```
