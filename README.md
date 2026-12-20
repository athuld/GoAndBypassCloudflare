# GoAndBypassCloudflare

GoAndBypassCloudflare runs Cloudflare challenges in a reused pool of Camoufox browsers (with optional Chromium override) and exposes them through an HTTP API and an importable Go package. Sessions are isolated in disposable browser contexts, so concurrent requests and per-request proxies work without restarting the browser.

- Clearance cookies, rendered HTML, raw response bytes and Turnstile tokens: `/cookies`, `/html`, `/fetch`, `/turnstile`
- Request mirroring on any path and HTTP method with browser-matched TLS/HTTP2/HTTP3 fingerprints via httpcloak (Firefox profile for Camoufox, Chrome for Chromium-family fallbacks)
- Pool and cache controls: `/browsers`, `/cache/stats`, `/cache/clear` (cookies, HTML/body responses, mirror sessions)
- Pure Go server, CDP client, embedded Juggler bridge for Camoufox, cookie and response caches, HTTP fast path, proxy relay and TLS-impersonating mirror client
- Structured request tracing with `X-Request-ID` propagation and secret redaction
- Runs as a standalone server, a Docker container, or an importable Go package

## Docker

```bash
docker compose up -d --build
```

or

```bash
docker build -t goandbypasscloudflare .
docker run --rm -p 8000:8000 --shm-size=2g goandbypasscloudflare
```

The image bundles Camoufox and runs it headless as a non-root user. Override `CAMOUFOX_VERSION` or `CAMOUFOX_URL` at build time to pin a different Camoufox build. The container listens on `PORT` (default `8000`).

```bash
curl "http://localhost:8000/api/data" -H "x-hostname: example.com"
```

## Run locally

Requires Go 1.27+ and Camoufox installed. Chromium can be selected explicitly via `CF_BROWSER_PATH` if needed.

```bash
go build ./cmd/goandbypasscloudflare
./goandbypasscloudflare --browsers 3
# or: go run ./cmd/goandbypasscloudflare --headless --browsers 2
```

CLI flags:

```
--host 0.0.0.0   --port $PORT/8000   --workers 1   --log-level info
--browsers $CF_BROWSERS/3   --headless   --enable-cache   --auth-token TOKEN
```

The server runs in a single process; concurrency comes from the browser pool. `--workers` is accepted for multi-worker deployment templates.

## Browser engines

The browser is selected automatically in this order:

1. `CF_BROWSER_PATH` (explicit executable)
2. `CAMOUFOX_BINARY_PATH` / `CAMOUFOX_EXECUTABLE` / `CAMOUCAT_BINARY_PATH`
3. `/opt/camoufox`, `CAMOUFOX_INSTALL_DIR`, and the newest Camoufox build in `CAMOUFOX_CACHE_DIR` / `~/.cache/camoufox` (or the platform cache directory)

Camoufox is the default engine. Mirroring automatically uses httpcloak's Firefox TLS/HTTP2 fingerprint to match the browser session; Chromium overrides use the Chrome profile. Set `CF_TLS_PROFILE` to override the httpcloak preset.

### Camoufox

Camoufox is a Firefox-based anti-detect browser that speaks Firefox's Juggler protocol rather than CDP. GoAndBypassCloudflare embeds a pure-Go Juggler-to-CDP bridge (based on `github.com/VulpineOS/foxbridge`) and extends it for per-context proxies, context cookies, main-world evaluation and Turnstile clicking. Cloudflare challenges, `/cookies`, `/html`, `/fetch`, mirroring and `/turnstile` all work with Camoufox.

```bash
export CAMOUFOX_BINARY_PATH="$HOME/.cache/camoufox/camoufox-bin"
./goandbypasscloudflare --browsers 3
```

If Camoufox is already in its standard cache directory it is detected without setting any variable. Firefox is configured with fail-closed proxy preferences (no direct fallback, no proxy bypass for localhost, SOCKS remote DNS) and each request receives its own proxy via the Juggler per-context proxy API.

The Docker image bundles Camoufox by default (Debian bookworm-compatible build). To use a locally cached Camoufox build instead, mount it over `/opt/camoufox` with the override file:

```bash
CAMOUFOX_DIR="$HOME/.cache/camoufox" \
  docker compose -f docker-compose.yml -f docker-compose.camoufox.yml up -d --build
```

The Docker image runs headless; leave `--headless` off when running locally with a display for the best stealth.

## Go package

```bash
go get github.com/athuld/GoAndBypassCloudflare@latest
```

Start the full HTTP server with one call:

```go
import goandbypasscloudflare "github.com/athuld/GoAndBypassCloudflare"

cfg := goandbypasscloudflare.DefaultConfig()
cfg.BrowserCount = 3
err := goandbypasscloudflare.Start(ctx, cfg, "0.0.0.0:8000")
```

Or use the bypass methods directly in your own code:

```go
import goandbypasscloudflare "github.com/athuld/GoAndBypassCloudflare"

b, err := goandbypasscloudflare.NewCFBypasser(cfg)
if err != nil {
    return err
}
if err := b.Start(ctx); err != nil {
    return err
}
defer b.Cleanup()

res, err := b.GetOrGenerateCookies(ctx, "https://example.com", "", false)
html, err := b.GetOrGenerateHTML(ctx, "https://example.com", "", false)
raw, err := b.FetchBytes(ctx, "https://example.com/file.pdf", "", false)
tok, err := b.GetTurnstileToken(ctx, goandbypasscloudflare.TurnstileRequest{
    URL: "https://example.com/login", SiteKey: "0x4AAAAAA...",
}, 0)
```

`NewDefaultServer(cfg)` builds a `Server` without starting it; call `server.Start(ctx, addr)` or `server.Handler()` to mount the Fiber app yourself. Complete examples are in [examples/server](examples/server/main.go) and [examples/library](examples/library/main.go).

## Endpoints at a glance

| Endpoint | Purpose |
|---|---|
| `GET /cookies?url=&proxy=&bypassCookieCache=` | Clearance cookies and matching user agent |
| `GET /html?url=&proxy=&bypassCookieCache=` | Rendered HTML after the challenge settles |
| `GET /fetch?url=&proxy=&bypassCookieCache=` | Raw bytes with response status and content type |
| `GET/POST /turnstile` | Solve a Turnstile widget and return a token |
| `GET /` | FlareSolverr index: `{"msg":"FlareSolverr is ready!","version":...,"userAgent":...}` |
| `POST /v1` | FlareSolverr v1 API: `sessions.create/list/destroy`, `request.get`, `request.post` |
| `GET /health` | Public liveness probe: `{"status":"ok"}` |
| `GET /browsers` | Browser pool status |
| `GET /cache/stats`, `POST /cache/clear` | Cache inspection and clearing (cookies, HTML/body responses, mirror sessions) |
| `ANY /{path}` with `x-hostname` | Mirror any request through the cleared browser session and browser-matched TLS fingerprint |

The FlareSolverr v1 endpoint accepts sessions, `request.get`, `request.post`, proxies, cookies, `maxTimeout`, `returnOnlyCookies`, `returnScreenshot`, `disableMedia`, `waitInSeconds` and the other standard fields. The CloudflareBypassForScraping routes and response shapes above are preserved; `GET /`, `/v1` and the regular routes mirror when `x-hostname` is supplied.

Full request/response details are in [docs/USAGE.md](docs/USAGE.md). Environment variables and defaults are in [docs/CONFIGURATION.md](docs/CONFIGURATION.md).

## Performance

Benchmarked **2026-12-20** against TRAWL, FlareSolverr and Byparr with the same `/v1` `request.get` workload on three Cloudflare-protected pages: two rounds, one first request and two repeats per page per round, warm browser, cleared target cache and 30s timeout.

| Tool | Verified | Best first | Best repeat | Default CPU (all / matched) | Peak working RAM | Idle CPU | Idle working RAM |
| --- | ---: | ---: | ---: | ---: | ---: | ---: | ---: |
| GoAndBypassCloudflare | 18/18 | 4.5–5.9s | 23–38ms | 41.9s / 18.0s | 787 MiB | 0.01% | 346 MiB |
| TRAWL economy | 18/18 | 5.6–9.3s | 0.3–0.8s | 56.1s / 22.9s | 1013 MiB | 2.33% | 407 MiB |
| FlareSolverr | 18/18 | 11.9–13.3s | 11.9–12.3s | 314.8s / 117.8s | 911 MiB | 0.02% | 40 MiB |
| Byparr | 6/18 | 16.8–20.6s | 6.8–51.1s | 741.4s / 141.2s | 2605 MiB | 75.18% | 813 MiB |

Idle resources were sampled for 10s after each fresh container became ready and its browser pool was warm, before any target traffic. GoAndBypassCloudflare parks its browser pool while idle; FlareSolverr starts its browser lazily on the first request, so its idle figures cover only the API process. TRAWL totals include Redis. Named-session and per-site numbers are supplementary; see [full results](benchmarks/RESULTS.md), [method and reproduction](benchmarks/README.md) and [numeric data](benchmarks/results/latest.json). Results vary by site, IP, host load and challenge.

## Logging

The server writes structured key=value logs to stderr. Each request gets a trace ID (taken from `X-Request-ID` when valid, otherwise generated) that is returned in the `X-Request-ID` response header and included as `trace_id` in every log line for that request.

```text
time=... level=INFO msg="request completed" trace_id=... method=GET path=/cookies query="url=https%3A%2F%2Fexample.com" status=200 duration_ms=842 ip=127.0.0.1 response_bytes=58
```

Logs cover request start/completion, cache hits and stores, proxy/relay setup, browser acquire and job phases, challenge and Turnstile progress, mirror cookies, retries and responses. Set `--log-level debug` or `CF_LOG_LEVEL=debug` to include request start, cache lookups, browser context and mirror attempt details. Proxy passwords, auth tokens, cookies and sensitive query parameters are redacted.

## Tests

```bash
go test ./...
go test -race ./...
docker compose -f docker-compose.test.yml up --build --abort-on-container-exit
```

A pre-commit hook runs `go test -count=1 ./...` and blocks the commit if any test fails. Enable it after cloning with `git config core.hooksPath .githooks`.

Browser integration tests use the local Camoufox (or explicitly configured Chromium) binary when available and are skipped otherwise. Set `CF_TEST_LIVE=0` or pass `-short` to skip them explicitly. The optional live Turnstile test uses Cloudflare's dummy keys and runs with `CF_TEST_TURNSTILE_LIVE=1 go test -run TestLiveTurnstileDummyKeys ./...`. Live tests against real Cloudflare-protected sites (`radar.cloudflare.com` and `nowsecure.nl`) run with `CF_TEST_REAL_SITES=1 go test -run TestLiveRealCloudflareSites ./...`.

## License

MIT License; see [LICENSE](LICENSE).

## Thanks

Thanks to [CloudflareBypassForScraping](https://github.com/athuld/CloudflareBypassForScraping) for the inspiration.
