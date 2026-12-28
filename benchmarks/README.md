# Cloudflare interstitial benchmarks

[Results](RESULTS.md) · [Numeric data](results/latest.json)

This benchmark compares GoAndBypassCloudflare with TRAWL, FlareSolverr and Byparr on the same
Cloudflare-protected pages. It records response latency, verified page delivery, CPU, memory,
process counts and idle resource usage. Image identities and source hashes identify the build
at measurement time.

Best values are the fastest verified responses in the sample. The report also includes
medians, failures, matched CPU and idle resource costs. Failed requests never count as fast
successful responses. A tool with no verified response has no timing.

## Workload

- Three URLs: NopeCHA's Cloudflare demo, 1337x and EZTV.
- Two rounds in reverse tool order. Each round sends one first request and two repeats per URL.
- The default workload uses the same `/v1` `request.get` payload without a named session,
  with `maxTimeout: 30000`, for every product. Byparr 3.1.1 accepts the FlareSolverr
  `maxTimeout` field directly; it launches a browser per request, so its wall time includes
  browser startup outside its request timer.
- GoAndBypassCloudflare's cache is cleared with `POST /cache/clear` before each target. Its
  browser pool is already warm, so a first request measures an empty clearance cache, not
  container or browser startup. TRAWL's Redis domain cache is cleared with `FLUSHDB`.
- Fresh containers are used for each product and round. FlareSolverr and Byparr use a fresh
  container per round without an explicit cache clear.
- Supplementary named-session runs use named sessions on the first two targets. Session
  creation is measured separately and is outside the default resource totals.

These are page-access tests on protected sites. A browser visit or repeat HTTP request may be
accepted directly, so every recorded request is not necessarily a fresh challenge solve.
Standalone CAPTCHA widgets and other protection providers are outside this comparison.

## Verification

The collector checks expected content, a non-empty rendered `<body>` (visible text or media;
script/style-only and head-only pages fail), final hostname/path, API and document status, and
the absence of recognized challenge walls. Status 200 alone is insufficient: FlareSolverr and
GoAndBypassCloudflare synthesize document status 200. NopeCHA can redirect
`/demo/cloudflare` to `/demo`; both paths are accepted explicitly. Other targets must match
their requested path.

The workload requires page content after access challenges clear. It does not require an
optional embedded form token.

## Configuration and session reuse

GoAndBypassCloudflare uses one warm browser, the bundled Camoufox engine, headless mode,
enabled cookie/response cache, info logging and suspends its parked browser process tree while
idle. FlareSolverr and Byparr use their published defaults. TRAWL uses one warm browser, no headful pool, ad blocking disabled, content-process
preference 1 and reported hardware concurrency 4, with Redis caching, MCP and the dashboard
enabled. These are the selected economy settings, not untouched application defaults. Full
settings are recorded in the dataset and runner.

Named sessions retain browser state for the selected products. Session creation is measured
separately; these requests are outside the default timings and resource totals.

## Resources and timing

Applications run sequentially on the same machine and egress, without an application memory
cap or CPU quota, with 1 GiB shared-memory capacity. Client timing includes API overhead,
browser work performed during the request, solving and response transfer. Application startup
is outside the measurements. A tool's own timeout can exclude setup or cleanup that still
contributes to client time.

A separate observer samples cgroup CPU, memory and process counts every 250 ms. Observer costs
are outside the application. TRAWL's Redis is sampled separately and included in its CPU and
memory summaries. The memory sum combines application and Redis peaks within each request
window; peaks need not be simultaneous. Working memory subtracts inactive file cache. Total
memory includes it. Neither is process RSS.

Matched CPU comparisons use only target/round/attempt keys verified by all tools. Full-workload
CPU includes failed work; memory peaks cover the entire default workload. Best CPU, fastest
response and memory peaks can belong to different requests.

Idle windows are sampled for 10 seconds after each fresh application container is ready and
any resident browser pool is warm, before any target traffic. Idle reports include CPU percentage of one
core, total CPU time, peak idle working and total memory, median process/thread/FD counts and
OOM kills. TRAWL's idle totals include Redis. FlareSolverr starts its browser lazily on the
first request and Byparr launches one per request, so their idle windows normally measure
only their API processes; TRAWL and GoAndBypassCloudflare keep their browsers resident.

Challenge difficulty, fingerprints, IP reputation, network and host load vary. Best times are
not typical latency or guarantees. Zero observed OOM kills does not establish memory safety
for arbitrary pages.

## Reproduce

Use native-architecture Docker on amd64 or arm64. Run the complete comparison from the
repository root with one command:

```bash
python3 benchmarks/run.py
```

The runner builds `goandbypasscloudflare:benchmark` from the local `Dockerfile`, pulls any
missing reference images automatically using pinned multi-architecture OCI index digests, and
runs two rounds of the three-site workload with named sessions for GoAndBypassCloudflare, TRAWL
and FlareSolverr. While it runs it shows a live single-screen terminal dashboard with the
current service, round, target, request attempt, elapsed time and progress bars for the overall
campaign, service and target, plus live Overview and Per-site timings result tables that update
as each request finishes. Raw JSON records are no longer printed to the screen.

After completion the runner clears the live dashboard, prints the full formatted terminal tables
(Overview, Per-site timings, Idle resources and image identities), and publishes:

- `benchmarks/results/latest.json` — numeric dataset, verification results and image metadata
- `benchmarks/RESULTS.md` — regenerated Markdown report

Private container logs and observer samples go to a new timestamped temporary directory whose
path is printed at the end. Pass `--output PATH` to use a specific new private directory
instead. The explicit output directory must not already exist.

Useful options:

- `--no-build` uses the existing `--ours-image` without rebuilding; `--build` forces a local
  build when an explicit image name is also given.
- `--no-publish` keeps `results.json` and `RESULTS.md` only in the private output directory and
  leaves the tracked benchmark artifacts untouched.
- `--results PATH` and `--report PATH` override the two published paths.
- `--products`, `--session-products`, `--rounds`, `--timeout-ms`, `--idle-seconds`,
  `--targets` and `--dns` select the workload. `--dns` defaults to `1.1.1.1`; pass `--dns ""`
  to use Docker's default resolver. This matters on networks whose resolver filters target
  domains.
- `NO_COLOR=1` disables terminal colors; non-interactive output prints the final tables without
  live animation.

For example, a focused local check can skip rebuilding and publishing:

```bash
python3 benchmarks/run.py --no-build --products goandbypasscloudflare --rounds 1 --no-publish
```

Check the collector's content and destination gates with:

```bash
python3 benchmarks/verify_test.py
```

Provider HTML, cookies and tokens must not be published. The numeric dataset contains public
URLs, measurements, verification results and image metadata only.

`report.py` remains available to regenerate the Markdown report from a saved dataset:

```bash
python3 benchmarks/report.py [path/to/results.json]
```

The runner removes only its own containers and network. It snapshots pre-existing
running containers before the campaign and verifies their state afterward.
