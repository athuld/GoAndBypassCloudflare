<p align="center">
  <img src="docs/assets/goandbypasscloudflare-banner.png" alt="GoAndBypassCloudflare banner" width="100%">
</p>

<h1 align="center">GoAndBypassCloudflare</h1>

GoAndBypassCloudflare is a drop-in replacement for [FlareSolverr](https://github.com/FlareSolverr/FlareSolverr) and includes the mirroring API from [CloudflareBypassForScraping](https://github.com/sarperavci/CloudflareBypassForScraping). It solves Cloudflare challenges in a reused pool of Camoufox browsers (with an optional Chromium override) and exposes everything through an HTTP API and an importable Go package.

**Contents:** [Features](#features) · [Benchmarks](#benchmarks) · [Quick start](#quick-start) · [API compatibility](#api-compatibility) · [Go package](#go-package) · [Configuration](#configuration) · [Docs](#documentation)

## Features

- **FlareSolverr-compatible API** — `GET /` and `POST /v1` with sessions, `request.get`, `request.post`, cookies, proxies, screenshots, media blocking, timeouts and matching response/error shapes.
- **CloudflareBypassForScraping-compatible routes** — `/cookies`, `/html`, `/fetch`, `/turnstile`, `/browsers`, `/cache/stats` and `/cache/clear`.
- **Request mirroring** — forward any path and HTTP method with `x-hostname`; cookies come from the cleared browser session and the request uses a browser-matched TLS/HTTP2/HTTP3 fingerprint via httpcloak.
- **Fast repeats** — cached clearance cookies, bounded response cache and an HTTP fast path; parked browsers are suspended while idle so repeat requests stay in milliseconds and idle CPU stays near zero.
- **Reused browser pool** — Camoufox is the default engine. Each request gets an isolated browser context, so concurrent requests and per-request proxies work without restarting the browser. Chromium is available as an explicit override.
- **Operational controls** — public `/health`, optional `x-auth-token` authentication, minimal human-readable logs with tagged events and secret redaction, OpenAPI/Swagger docs, Docker/Compose and a standalone Go package.
- **Persistent request dashboard** — a built-in Go TUI that tails privacy-safe request history live, with navigable panels, vim/arrow keys, range filters, pause/refresh, and a persistent Docker named volume.
- **MCP server** — a built-in Model Context Protocol endpoint at `/mcp` (Streamable HTTP, JSON-RPC 2.0) that exposes cookies, HTML, fetch, Turnstile, mirroring, FlareSolverr commands and cache/browser state as tools for AI clients.

## Benchmarks

Same `/v1` `request.get` workload against TRAWL, FlareSolverr and Byparr on three Cloudflare-protected pages: two rounds, one first request and two repeats per page per round, warm browser, cleared target cache and a 30s timeout. Measured **2026-12-28**.

| Tool | Verified | Best first | Best repeat | Default CPU (all / matched) | Peak working RAM | Idle CPU | Idle working RAM |
| --- | ---: | ---: | ---: | ---: | ---: | ---: | ---: |
| **GoAndBypassCloudflare** | 18/18 | **4.3–6.2s** | **28–42ms** | **38.3s / 38.3s** | **756 MiB** | 0.07% | 355 MiB |
| TRAWL economy (v2.0.1) | 18/18 | 5.6–9.0s | 402ms–761ms | 59.2s / 59.2s | 1097 MiB | 2.64% | 512 MiB |
| FlareSolverr (v3.5.2) | 18/18 | 11.9–12.7s | 11.9–12.6s | 245.1s / 245.1s | 907 MiB | **0.01%** | 40 MiB* |
| Byparr (v3.1.1) | 18/18 | 7.1–9.5s | 6.8–13.4s | 292.6s / 292.6s | 1231 MiB | 0.25% | 104 MiB* |

Compared images: TRAWL `ghcr.io/germondai/trawl:2.0.1`, FlareSolverr `ghcr.io/flaresolverr/flaresolverr:v3.5.2`, Byparr `ghcr.io/thephaseless/byparr:v3.1.1`, pinned by digest for reproducible runs.

Best values are verified minima from the recorded sample. Idle resources were sampled for 10s after each fresh container became ready and any resident browser pool was warm, before target traffic. GoAndBypassCloudflare parks its browser pool while idle. TRAWL totals include Redis. \*FlareSolverr starts its browser lazily on the first request and Byparr launches one per request, so their idle figures cover only the API process.

[Full results, medians and per-site timings](benchmarks/RESULTS.md) · [Method and reproduction](benchmarks/README.md) · [Numeric data](benchmarks/results/latest.json). Results vary by site, IP, host load and challenge.

## Quick start

### Docker (prebuilt image)

```bash
docker run -d --name goandbypasscloudflare \
  -p 8191:8191 --shm-size=2g \
  -v goandbypasscloudflare_data:/data \
  ghcr.io/athuld/goandbypasscloudflare:latest
curl http://localhost:8191/health
```

### Docker Compose

```bash
git clone https://github.com/athuld/GoAndBypassCloudflare.git
cd GoAndBypassCloudflare
docker compose up -d
curl http://localhost:8191/health
```

Compose builds the local source tree automatically (`pull_policy: build`), so the container includes the matching CLI and `dashboard` subcommand. Use `docker compose up -d --build` to force a rebuild after code changes. Images are also published to GitHub Container Registry for `linux/amd64` and `linux/arm64` from version tags: `:latest`, `:3.0.0`, `:3.0`, `:3` and `:sha-<short-sha>`; `docker run` can use those prebuilt images directly. Docker Desktop on macOS and Windows runs these same Linux images. The image bundles Camoufox, keeps its Linux font groups and only the runtime libraries needed for headless browsing, and runs as a non-root user on port `8191` (`PORT`). The explicit build override remains available:

```bash
docker compose -f docker-compose.yml -f docker-compose.build.yml up -d --build
```

Local builds can override `CAMOUFOX_VERSION` or `CAMOUFOX_URL` to pin a different Camoufox build.

### Try it

FlareSolverr-compatible request:

```bash
curl -X POST http://localhost:8191/v1 \
  -H 'Content-Type: application/json' \
  -d '{"cmd":"request.get","url":"https://protected-site.com"}'
```

Rendered HTML (CloudflareBypassForScraping-compatible):

```bash
curl "http://localhost:8191/html?url=https://protected-site.com"
```

Mirror a request through a cleared browser session:

```bash
curl http://localhost:8191/api/data -H "x-hostname: example.com"
```

### Request dashboard (TUI)

The binary includes a live terminal dashboard (no web UI):

<p align="center">
  <img src="docs/assets/dashboard.gif" alt="GoAndBypassCloudflare request dashboard TUI" width="100%">
</p>

```bash
./goandbypasscloudflare dashboard
# inside the Compose container:
docker compose exec goandbypasscloudflare goandbypasscloudflare dashboard
# inside a `docker run` container (history is at /data/dashboard-history.jsonl):
docker exec -it goandbypasscloudflare goandbypasscloudflare dashboard
```

<details>
<summary><strong>Dashboard details and controls</strong></summary>

The server records request metadata asynchronously to `dashboard-history.jsonl` (CLI default) or `/data/dashboard-history.jsonl` in Docker, persisted by the `dashboard_data` named volume. The TUI tails that file live and shows Overview, Runtime, Activity timeline, Sources, Failure causes, Status codes, Domains, Commands, Recent failures and Recent requests, with bar graphs for success/failure ratios, a timeline chart and inline bars for each grouped table. The Activity timeline uses fixed clock-aligned buckets (15m: 1m, 1h: 5m, 24h: 1h, 7d: 6h, 30d: 1d) and follows the newest bucket in section mode, so labels, bars and table columns stay stable instead of shifting between refreshes. The top bar shows server uptime from `/health`. Every panel has its own accent color, and failures, status codes, methods, cache results and graph bars use semantic colors (green success/hit, yellow warnings/miss, red failures); `NO_COLOR` or `TERM=dumb` disables ANSI colors.

Navigation is two-level: in section mode `h`/`l` or `←`/`→` move left/right and `j`/`k` or `↓`/`↑` move up/down between panels (Tab/Shift+Tab also cycle). `Enter` only enters row mode on panels whose rows have an action: Activity timeline (browse and inspect buckets), Recent failures and Recent requests (browse request rows; `Enter` or a mouse click opens a request-details popup). Other summary panels ignore `Enter`; Runtime opens a runtime-details popup directly (`Enter` or click) showing server status, live uptime, browser pool and per-browser state, cache entry/hostname counts, the cached domain list, history path/error and playback state; `j/k` scrolls it and `Enter`/`Esc` or a click closes it. In row mode `j/k` or `↑`/`↓` move between rows, `g/G` jump to first/last, `Esc` closes the popup first and then exits row mode so section traversal resumes. Request rows and their popup show the sanitized request URL, cache result (`HIT`/`MISS`/`OFF` with source), timestamp, request ID, method, source, command, domain, status, duration, bytes, outcome and severity; `j/k` browse requests while it is open. `1`–`5` switch 15m/1h/24h/7d/30d, `p`/space pause, `r` refreshes and `q`/`Ctrl+C` quits. The help menu stays at the bottom of the screen. History stores timestamp, request ID, method, source/command, sanitized request URL (credentials stripped and sensitive query values redacted), domain hostname, status, cache outcome/source, duration, response bytes and outcome category/severity; headers, cookies, bodies and raw errors are never written. Successful runtime polling of `/health`, `/browsers` and `/cache/stats` is not written to access logs; failures still are.

</details>

### Local binary

Requires Go 1.27+ and Camoufox. If Camoufox is installed in its standard cache directory it is detected automatically; otherwise set `CAMOUFOX_BINARY_PATH` or `CF_BROWSER_PATH`. Chromium is available as an explicit override via `CF_BROWSER_PATH`.

```bash
go build -o goandbypasscloudflare ./cmd/goandbypasscloudflare
./goandbypasscloudflare --browsers 3
```

Browsers always run headless, so no display server is required for the CLI, server or Go package.

To use a locally cached Camoufox build with Compose:

```bash
CAMOUFOX_DIR="$HOME/.cache/camoufox" \
  docker compose -f docker-compose.yml -f docker-compose.camoufox.yml up -d
```

## API compatibility

### FlareSolverr

GoAndBypassCloudflare is a drop-in replacement for FlareSolverr's `/v1` API. Point existing FlareSolverr clients at `http://localhost:8191`.

| Endpoint | Description |
| --- | --- |
| `GET /` | FlareSolverr index response (`msg`, `version`, `userAgent`) |
| `POST /v1` | Commands: `sessions.create`, `sessions.list`, `sessions.destroy`, `request.get`, `request.post` |

Requests accept `session`, `session_ttl_minutes`, `cookies`, `proxy`, `maxTimeout`, `returnOnlyCookies`, `returnScreenshot`, `disableMedia`, `waitInSeconds`, plus the deprecated fields. Session cookies persist across requests. `PROXY_URL`, `PROXY_USERNAME` and `PROXY_PASSWORD` supply a default proxy when a request has none. Responses, validation messages and error formatting follow FlareSolverr. For Prowlarr setup and troubleshooting, see [docs/PROWLARR.md](docs/PROWLARR.md).

### CloudflareBypassForScraping and mirroring

The CloudflareBypassForScraping routes, parameters and response shapes are preserved.

| Endpoint | Purpose |
| --- | --- |
| `GET /cookies?url=&proxy=&bypassCookieCache=` | Clearance cookies and matching User-Agent |
| `GET /html?url=&proxy=&bypassCookieCache=` | Rendered HTML after the challenge settles |
| `GET /fetch?url=&proxy=&bypassCookieCache=` | Raw response bytes with status and content type |
| `GET/POST /turnstile` | Solve a Turnstile widget and return a token |
| `GET /browsers` | Browser pool status |
| `GET /cache/stats`, `POST /cache/clear` | Cache inspection and clearing |
| `GET /health` | Public liveness probe: `{"status":"ok","started_at_ms":...,"uptime_seconds":...}` |
| `GET /openapi.json`, `/docs`, `/redoc` | OpenAPI schema and interactive API docs |
| `POST /mcp` | Model Context Protocol JSON-RPC endpoint exposing solver operations as tools (enabled by default) |
| `ANY /{path}` with `x-hostname` | Mirror a request through the cleared browser session and browser-matched TLS fingerprint |

Mirroring accepts `GET`, `POST`, `PUT`, `DELETE`, `PATCH`, `HEAD` and `OPTIONS`. Optional headers are `x-proxy` and `x-bypass-cache`. Mirror requests follow redirects by default and return the final response; set `CF_MIRROR_FOLLOW_REDIRECTS=false` to return the upstream 3xx response and `Location` header instead. `x-hostname` mirroring also works on `/`, `/v1`, `/cookies`, `/html`, `/fetch`, `/turnstile` and `/browsers`; `/cache/*`, `/health` and the docs endpoints stay local. Explicit Cloudflare WAF blocks fail fast with HTTP `500` and a blocked detail instead of retrying.

Full request and response details are in [docs/USAGE.md](docs/USAGE.md).

### MCP server

The service is also an MCP server at `http://localhost:8191/mcp` (Streamable HTTP, stateless JSON-RPC 2.0). It is enabled by default; disable it with `--mcp=false` or `CF_MCP_ENABLED=false`. Tools: `health`, `get_cookies`, `get_html`, `fetch`, `solve_turnstile`, `mirror_request`, `flare_request`, `cache_stats`, `cache_clear` and `browsers`. `CF_AUTH_TOKEN` protects `/mcp` like every other route (send `x-auth-token`). Point an MCP client at the URL:

```json
{
  "mcpServers": {
    "goandbypasscloudflare": {
      "type": "http",
      "url": "http://localhost:8191/mcp"
    }
  }
}
```

Example JSON-RPC call:

```bash
curl -X POST http://localhost:8191/mcp \
  -H 'Content-Type: application/json' \
  -d '{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"get_html","arguments":{"url":"https://example.com"}}}'
```

## Go package

```bash
go get github.com/athuld/GoAndBypassCloudflare@latest
```

Start the full HTTP server:

```go
package main

import (
	"context"
	"log"

	goandbypasscloudflare "github.com/athuld/GoAndBypassCloudflare"
)

func main() {
	cfg := goandbypasscloudflare.DefaultConfig()
	cfg.BrowserCount = 3
	cfg.CacheEnabled = true

	if err := goandbypasscloudflare.Start(context.Background(), cfg, "0.0.0.0:8191"); err != nil {
		log.Fatal(err)
	}
}
```

Use the bypass methods directly:

```go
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
	URL:     "https://example.com/login",
	SiteKey: "0x4AAAAAA...",
}, 0)
```

`NewDefaultServer(cfg)` returns a `Server` without starting it; call `srv.Start(ctx, addr)` or mount `srv.Handler()`. Passing an empty address to `Start` or `Server.Start` listens on `0.0.0.0:8191` (`DefaultListenAddr`). Complete examples are in [examples/server](examples/server/main.go) and [examples/library](examples/library/main.go).

Every HTTP endpoint also has an exported request/response struct and typed `Client` method:

```go
client := goandbypasscloudflare.NewClient(goandbypasscloudflare.DefaultBaseURL, "")

health, err := client.Health(ctx)
cookies, err := client.Cookies(ctx, goandbypasscloudflare.CookiesRequest{URL: "https://example.com"})
html, err := client.HTML(ctx, goandbypasscloudflare.HTMLRequest{URL: "https://example.com"})
raw, err := client.Fetch(ctx, goandbypasscloudflare.FetchRequest{URL: "https://example.com/file.pdf"})
token, err := client.Turnstile(ctx, goandbypasscloudflare.TurnstileRequest{URL: "https://example.com", SiteKey: "0x4AAAAAA..."})
flare, err := client.RequestGet(ctx, goandbypasscloudflare.FlareRequest{URL: "https://example.com"})
mirrored, err := client.Mirror(ctx, goandbypasscloudflare.MirrorInput{Hostname: "example.com", Path: "/api/data"})
```

Methods cover `Health`, `Index`, `Cookies`, `HTML`, `Fetch`, `Turnstile`, `TurnstileGet`, `Browsers`, `CacheStats`, `ClearCache`, `Flare`, `CreateSession`, `ListSessions`, `DestroySession`, `RequestGet`, `RequestPost`, `Mirror`, `OpenAPI`, `Docs` and `Redoc`. API failures return `*APIError` with validation details or the FlareSolverr response attached; direct bypass methods and `MirrorRequest` return `ErrCloudflareBlocked` for explicit Cloudflare WAF blocks. See [docs/USAGE.md](docs/USAGE.md#typed-http-client).

## Configuration

CLI flags:

| Flag | Default | Description |
| --- | --- | --- |
| `--host` | `0.0.0.0` | Listen address |
| `--port` | `$PORT` / `8191` | Listen port |
| `--browsers` | `$CF_BROWSERS` / `3` | Reused browsers in the pool |
| `--headless` | always on | Browsers always run headless; flag accepted for compatibility |
| `--enable-cache` | `$CF_CACHE_ENABLED` / `true` | Cookie, response and mirror-session cache plus HTTP fast path; set `--enable-cache=false` or `CF_CACHE_ENABLED=false` to disable |
| `--auth-token` | `$CF_AUTH_TOKEN` | Require `x-auth-token` on every request except `/health` |
| `--log-level` | `$CF_LOG_LEVEL` / `info` | `debug`, `info`, `warn` or `error` |
| `--mcp` | `$CF_MCP_ENABLED` / `true` | Expose the MCP JSON-RPC endpoint at `/mcp`; set `--mcp=false` or `CF_MCP_ENABLED=false` to disable |
| `--workers` | `1` | Accepted for multi-worker deployment templates |

Browser selection order: `CF_BROWSER_PATH`, then `CAMOUFOX_BINARY_PATH` / `CAMOUFOX_EXECUTABLE`, then `/opt/camoufox`, `CAMOUFOX_INSTALL_DIR` and the Camoufox cache directory. Camoufox is the default; mirroring automatically uses the matching Firefox TLS profile, or the Chrome profile when Chromium is selected. `CF_TLS_PROFILE` overrides the preset.

Environment variables, caching, proxies, timeouts and other options are documented in [docs/CONFIGURATION.md](docs/CONFIGURATION.md). If your local DNS returns FakeIP/private addresses (for example OpenWrt Podkop/sing-box `198.18.0.0/15`), allow only those trusted CIDRs with `CF_SSRF_ALLOW_CIDRS`; the default remains fail-closed. If Camoufox startup is slow on a loaded host, increase `CF_BROWSER_STARTUP_TIMEOUT` (for example `120`). Mirroring follows redirects by default; disable it with `CF_MIRROR_FOLLOW_REDIRECTS=false`. Browser requests, HTTP fast paths, file downloads and egress-IP checks also follow redirects.

## Logging and tests

Logs are minimal human-readable lines on stderr, one per event, with no timestamp, level or `trace_id` noise by default. Each line starts with a tag: `[ERROR]`, `[WARN]`, `[CACHE HIT]` for response, cookie and FlareSolverr fast-path reuse, `[REQUEST]` for normal request logs, `[INFO]` and `[DEBUG]`. Request lines include the requested URL/target host where applicable and the command (`cmd=request.get` / `request.post`) for FlareSolverr `/v1` requests. Successful `/health` checks are not logged. Set `CF_LOG_TRACE_ID=true` to append the per-request trace ID (also returned in the `X-Request-ID` response header), and use `--log-level debug` or `CF_LOG_LEVEL=debug` for detailed lifecycle logs. Proxy passwords, auth tokens, cookies and sensitive query values are redacted.

Run the per-file test suite (pure Go, no Python dependency):

```bash
go run ./cmd/testsuite                # all tests + coverage, live per-test status
go run ./cmd/testsuite --race         # race detector + atomic coverage
go run ./cmd/testsuite --short        # skip live browser tests
go run ./cmd/testsuite --summary      # final per-file table + failures
go run ./cmd/testsuite --no-live      # buffer results until tests finish
```

`cmd/testsuite` streams `RUN` / `PASS` / `FAIL` / `SKIP` lines as each test finishes (including its `*_test.go` file and line number), then prints the final per-file summary, timings, failure details and statement coverage for every source file. Standard Go commands remain available:

```bash
go test ./...
go test -race ./...
python3 benchmarks/verify_test.py
```

Live browser tests use local Camoufox when available and are skipped otherwise. Set `CF_TEST_LIVE=0` or pass `-short` to skip them explicitly. Optional tests: `CF_TEST_TURNSTILE_LIVE=1` and `CF_TEST_REAL_SITES=1`.

The repository pre-commit hook runs `go run ./cmd/testsuite` and aborts the commit if any test fails. Enable hooks once with `git config core.hooksPath .githooks`.

## Documentation

- [docs/USAGE.md](docs/USAGE.md) — endpoints, request/response examples and API behavior
- [docs/PROWLARR.md](docs/PROWLARR.md) — Prowlarr setup, Docker networking and troubleshooting
- [docs/CONFIGURATION.md](docs/CONFIGURATION.md) — environment variables and defaults
- [benchmarks/README.md](benchmarks/README.md) — benchmark method and reproduction
- [benchmarks/RESULTS.md](benchmarks/RESULTS.md) — per-site timings, CPU, memory and idle resources

## License

MIT License; see [LICENSE](LICENSE).

## Thanks

- [CloudflareBypassForScraping](https://github.com/sarperavci/CloudflareBypassForScraping) — for the mirroring API and route design (`/cookies`, `/html`, `/fetch`, `/turnstile`, cache and browser pool endpoints) that this project keeps compatible.
- [TRAWL](https://github.com/germondai/trawl) — for the benchmarking methodology and performance optimisation inspiration.
