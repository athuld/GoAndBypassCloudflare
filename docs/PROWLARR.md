# Prowlarr integration

GoAndBypassCloudflare works as a drop-in FlareSolverr replacement for Prowlarr. It listens on port `8191` by default, the same port as FlareSolverr, so existing Prowlarr setups only need the FlareSolverr host changed.

Prowlarr detects Cloudflare responses itself and calls `POST /v1` with `request.get` or `request.post`. It then retries the indexer request using the returned cookies and User-Agent. GoAndBypassCloudflare supports these commands, per-request proxies, timeouts and the FlareSolverr response shape.

## Before you start

- Start GoAndBypassCloudflare with the prebuilt image or Compose. On first start, wait until `GET /browsers` shows available browsers.
- Leave `CF_AUTH_TOKEN` unset for direct Prowlarr access. Prowlarr's FlareSolverr client has no field for extra headers and does not send `x-auth-token`. Keep port `8191` on a trusted network, or place an authenticating reverse proxy in front of it if it must be exposed.
- Keep caching enabled (the default). Prowlarr handles cookie reuse for its own requests, and the service cache speeds up repeated solves.

## Configure Prowlarr

1. Open **Settings → Indexer Proxies** and click **+**.
2. Select **FlareSolverr**.
3. Set **Name** to a label such as `GoAndBypassCloudflare`.
4. Set **Host** to the API address:
   - Prowlarr on the same host: `http://localhost:8191`
   - Prowlarr and GoAndBypassCloudflare in the same Docker network: `http://goandbypasscloudflare:8191`
5. Set **Tags** to a tag you will also assign to the protected indexers, for example `cloudflare`. A FlareSolverr proxy with no tags, or with no indexers sharing its tags, is disabled.
6. Optional: under **Show Advanced**, set **Request Timeout (seconds)**. The default is `60`; Prowlarr sends it as `maxTimeout` in milliseconds. Raise it (up to `180`) if a first solve is slow.
7. Click **Test**. A green tick means Prowlarr reached `/v1` and parsed its JSON response. The test calls the public Prowlarr ping URL and does not require cookies.
8. Click **Save**.
9. Edit each Cloudflare-protected indexer, add the same tag, and save. Prowlarr calls FlareSolverr only when it detects Cloudflare on a request, so untagged or unprotected indexers continue to go direct.

## Docker networking

When Prowlarr and GoAndBypassCloudflare share a Docker network, use the service name as the host: `http://goandbypasscloudflare:8191`.

If both are in the same Compose project:

```yaml
services:
  goandbypasscloudflare:
    image: ghcr.io/athuld/goandbypasscloudflare:latest
    ports:
      - "8191:8191"
    environment:
      CF_BROWSERS: 3
    shm_size: 2g
    networks:
      - arr

  prowlarr:
    image: lscr.io/linuxserver/prowlarr:latest
    networks:
      - arr

networks:
  arr:
```

If they are separate Compose projects, attach Prowlarr to the network created by the GoAndBypassCloudflare project. Find the network with `docker network ls` (usually `<project>_default`), then either add it to Prowlarr as an external network or connect the running container:

```bash
docker network connect goandbypasscloudflare_default prowlarr
```

```yaml
# Prowlarr Compose stack
services:
  prowlarr:
    image: lscr.io/linuxserver/prowlarr:latest
    networks:
      - bypass

networks:
  bypass:
    external: true
    name: goandbypasscloudflare_default  # use the name from docker network ls
```

To reach the published port on the host instead:

- Docker Desktop on macOS or Windows: `http://host.docker.internal:8191`
- Linux: use the host's LAN IP, or add `extra_hosts: ["host.docker.internal:host-gateway"]` to the Prowlarr service and use `http://host.docker.internal:8191`.

Do not use `http://localhost:8191` from inside the Prowlarr container unless Prowlarr uses host networking; `localhost` would refer to the Prowlarr container itself.

Verify connectivity from inside Prowlarr:

```bash
docker exec prowlarr curl -fsS http://goandbypasscloudflare:8191/health
```

## Verify the integration

Clicking **Test** in Prowlarr produces a ping request in the GoAndBypassCloudflare logs:

```text
[REQUEST] POST /v1 (cmd=request.get, url=https://prowlarr.servarr.com/...) -> 200 in 4.2s
```

When you trigger a search on a tagged, Cloudflare-protected indexer, logs show a request for the indexer URL instead. The first solve takes several seconds; repeat requests can use cached clearance or the Prowlarr-side cookie and User-Agent reuse.

You can also test the API directly:

```bash
curl -sS -X POST http://localhost:8191/v1 \
  -H 'Content-Type: application/json' \
  -d '{"cmd":"request.get","url":"https://indexer.example/","maxTimeout":60000}'
```

Check that the response has `"status":"ok"` and a non-empty `solution.cookies` array.

## Timeout, proxy and cache behavior

- **Timeouts:** Prowlarr's **Request Timeout** is sent as `maxTimeout`. Keep it above the service challenge timeout (`CF_CHALLENGE_TIMEOUT`, default `30` seconds). Increase `CF_BROWSERS` if Prowlarr runs several searches concurrently; extra requests queue for a browser. Each browser uses roughly 350–500 MB.
- **Proxy:** If Prowlarr has a global HTTP or SOCKS proxy configured, it forwards that proxy in the `proxy` object of each FlareSolverr request. GoAndBypassCloudflare applies it per request, including credentials.
- **Cache:** Clearance cookies, responses and mirror sessions are cached by target host. To force a fresh solve, run `curl -X POST http://localhost:8191/cache/clear` or restart the service with `CF_CACHE_ENABLED=false` while debugging. Do not leave caching disabled long-term.

## Troubleshooting

**Test is green but searches still fail**

The Test button only checks connectivity to `/v1`; it does not check indexer tags. Confirm that the FlareSolverr proxy entry and the failing indexer share the same tag. Then trigger a search and check whether GoAndBypassCloudflare logs a request for that indexer.

**Prowlarr reports `Unable to connect to indexer` with an SSL error, and GoAndBypassCloudflare logs no request**

Prowlarr is sending the indexer request directly instead of routing it through FlareSolverr. Check the shared tag, confirm the proxy entry is enabled, and verify the Prowlarr FlareSolverr **Host** address from inside the Prowlarr container.

**Connection refused or timeout during Test**

GoAndBypassCloudflare is not reachable from Prowlarr. Check `docker ps` for the port mapping, use the service name on a shared Docker network instead of `localhost`, and run the `/health` check from the Prowlarr container.

**HTTP 401 or "Missing or invalid x-auth-token header"**

`CF_AUTH_TOKEN` is set, but Prowlarr does not send `x-auth-token`. Unset the token for direct Prowlarr access, or authenticate at a reverse proxy in front of the service.

**Prowlarr reports `Empty cookies returned by FlareSolverr`**

For real indexer requests, Prowlarr requires a non-empty `solution.cookies` array before it retries the indexer; the Test button does not require cookies. Run the manual `/v1` request above and inspect `solution.cookies`. This usually means the target returned a successful page without setting any cookies (for example, the page was not actually challenged or the challenge cleared without a persistent clearance cookie), so Prowlarr has nothing to reuse. Clear the service cache and retry, or check the indexer directly and compare the cookies set in a browser.

**First request times out, later requests succeed**

Wait for the browser pool to finish starting (`GET /browsers`), raise Prowlarr's **Request Timeout**, and check host CPU and memory. If several indexers search at once, increase `CF_BROWSERS` and the container memory limit.

**Indexer returns old or challenge content after a site change**

Clear the cache with `POST /cache/clear` and retry. If the site changed domains, the first request to the new hostname performs a fresh solve.
