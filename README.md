# GoAndBypassCloudflare

GoAndBypassCloudflare runs Cloudflare challenges in a reused pool of Brave browsers over raw CDP and exposes them through an HTTP API and an importable Go package. Sessions are isolated in disposable browser contexts, so concurrent requests and per-request proxies work without restarting the browser.

- Clearance cookies, rendered HTML, raw response bytes and Turnstile tokens: `/cookies`, `/html`, `/fetch`, `/turnstile`
- Request mirroring on any path and HTTP method with a Chrome TLS fingerprint
- Pool and cache controls: `/browsers`, `/cache/stats`, `/cache/clear`
- Pure Go server, CDP client, cookie cache, proxy relay and TLS-impersonating mirror client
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

The image installs Brave and runs it headless as a non-root user. The container listens on `PORT` (default `8000`).

```bash
curl "http://localhost:8000/api/data" -H "x-hostname: example.com"
```

## Run locally

Requires Go 1.27+ and Brave (or Chromium) installed.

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
| `GET /browsers` | Browser pool status |
| `GET /cache/stats`, `POST /cache/clear` | Cookie cache inspection and clearing |
| `ANY /{path}` with `x-hostname` | Mirror any request through the cleared browser session and Chrome TLS fingerprint |

Full request/response details are in [docs/USAGE.md](docs/USAGE.md). Environment variables and defaults are in [docs/CONFIGURATION.md](docs/CONFIGURATION.md).

## Tests

```bash
go test ./...
go test -race ./...
docker compose -f docker-compose.test.yml up --build --abort-on-container-exit
```

Browser integration tests use a local Brave/Chromium binary when available and are skipped otherwise. Set `CF_TEST_LIVE=0` or pass `-short` to skip them explicitly. The optional live Turnstile test uses Cloudflare's dummy keys and runs with `CF_TEST_TURNSTILE_LIVE=1 go test -run TestLiveTurnstileDummyKeys ./...`.

## License

MIT License; see [LICENSE](LICENSE).

## Thanks

Thanks to [CloudflareBypassForScraping](https://github.com/athuld/CloudflareBypassForScraping) for the inspiration.
