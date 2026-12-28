# Cloudflare interstitial page-access comparison

Measured 2026-12-28 UTC. [Method and reproduction](README.md). [Numeric source](results/latest.json).

All four tools use the same request workload on sites observed serving Cloudflare interstitials. Other challenge families and standalone CAPTCHA widgets are outside this comparison.

Best times below are observed minima of verified responses. First and repeat statistics are separate.

The default workload measures page delivery after access challenges, not optional form-token completion.

## Per-site timings

| Site                        | Tool                            | Verified | Best first | First median | Best repeat | Repeat median | Best verified CPU |
| --------------------------- | ------------------------------- | -------: | ---------: | -----------: | ----------: | ------------: | ----------------: |
| nopecha.com/demo/cloudflare | GoAndBypassCloudflare           |      6/6 |       6.2s |         6.2s |        28ms |          34ms |               4ms |
| nopecha.com/demo/cloudflare | TRAWL economy                   |      6/6 |       9.0s |        10.6s |       761ms |          1.2s |              67ms |
| nopecha.com/demo/cloudflare | FlareSolverr                    |      6/6 |      12.7s |        13.0s |       12.4s |         12.7s |             14.1s |
| nopecha.com/demo/cloudflare | Byparr                          |      6/6 |       9.5s |        11.7s |       13.4s |         14.1s |             17.2s |
| nopecha.com/demo/cloudflare | GoAndBypassCloudflare + session |      6/6 |       5.8s |         5.9s |       820ms |          1.3s |              68ms |
| nopecha.com/demo/cloudflare | TRAWL economy + session         |      6/6 |       8.3s |         8.6s |        2.4s |          2.5s |              2.4s |
| nopecha.com/demo/cloudflare | FlareSolverr + session          |      6/6 |      12.5s |        12.7s |        1.2s |          1.3s |              1.8s |
| 1337x.to                    | GoAndBypassCloudflare           |      6/6 |       5.1s |         5.5s |        33ms |          34ms |               2ms |
| 1337x.to                    | TRAWL economy                   |      6/6 |       8.7s |         8.8s |       402ms |         494ms |              26ms |
| 1337x.to                    | FlareSolverr                    |      6/6 |      12.4s |        12.4s |       12.6s |         13.8s |             13.4s |
| 1337x.to                    | Byparr                          |      6/6 |       7.8s |         8.4s |        7.6s |          8.0s |             13.3s |
| 1337x.to                    | GoAndBypassCloudflare + session |      6/6 |       5.5s |         6.1s |       283ms |         383ms |              15ms |
| 1337x.to                    | TRAWL economy + session         |      6/6 |       8.0s |         8.8s |        1.4s |          1.5s |             955ms |
| 1337x.to                    | FlareSolverr + session          |      6/6 |      12.5s |        12.6s |       413ms |         526ms |             440ms |
| eztvx.to/home               | GoAndBypassCloudflare           |      6/6 |       4.3s |         4.8s |        42ms |          46ms |               6ms |
| eztvx.to/home               | TRAWL economy                   |      6/6 |       5.6s |         6.3s |       597ms |         946ms |              95ms |
| eztvx.to/home               | FlareSolverr                    |      6/6 |      11.9s |        12.0s |       11.9s |         12.0s |             11.7s |
| eztvx.to/home               | Byparr                          |      6/6 |       7.1s |         7.3s |        6.8s |          7.0s |             14.3s |

Named-session rows are supplementary workloads for the respective tools. Session creation is outside request timings; it is included in the numeric source. These rows are not part of the default resource totals below.

## Default workload resources

| Tool                  | Verified | All CPU, including failures | Matched CPU | Peak working RAM | Peak total memory | OOM |
| --------------------- | -------: | --------------------------: | ----------: | ---------------: | ----------------: | --: |
| GoAndBypassCloudflare |    18/18 |                       38.3s |       38.3s |          756 MiB |           795 MiB |   0 |
| TRAWL economy         |    18/18 |                       59.2s |       59.2s |         1097 MiB |          1143 MiB |   0 |
| FlareSolverr          |    18/18 |                      245.1s |      245.1s |          907 MiB |           933 MiB |   0 |
| Byparr                |    18/18 |                      292.6s |      292.6s |         1231 MiB |          1410 MiB |   0 |

Matched CPU covers 18 identical target/round/attempt keys verified by all four tools, not identical challenges. Full CPU totals include failures, which can have different costs.

TRAWL includes Redis. Memory is the maximum sum of per-request application and Redis sampled peaks; peaks may not be simultaneous. Working memory excludes inactive file cache. Best CPU, best latency and memory peaks can come from different requests and must not be described as one simultaneous result.

## Idle resources

Idle windows were sampled for 10s after each fresh application container became ready and its browser pool was warm, before any target traffic. Values aggregate all recorded rounds; TRAWL includes Redis.

| Tool                  |      Idle CPU | Peak idle working RAM | Peak idle total memory | Processes | Threads | FDs | OOM |
| --------------------- | ------------: | --------------------: | ---------------------: | --------: | ------: | --: | --: |
| GoAndBypassCloudflare |  0.07% (14ms) |               355 MiB |                377 MiB |         9 |     187 | 290 |   0 |
| TRAWL economy         | 2.64% (544ms) |               512 MiB |                520 MiB |         7 |     148 | 206 |   0 |
| FlareSolverr          |   0.01% (3ms) |                40 MiB |                 63 MiB |         3 |       7 |  19 |   0 |
| Byparr                |  0.25% (51ms) |               104 MiB |                224 MiB |         2 |       9 |  17 |   0 |

Idle CPU is total CPU time divided by total idle-window duration, expressed as a percentage of one core; the parenthesized value is total CPU time across idle windows. Process, thread and file descriptor counts are medians across rounds. Peaks are not process RSS.

## Image identities

- GoAndBypassCloudflare: `goandbypasscloudflare:benchmark`; image ID `sha256:942b63baa03fd94ec7cc1c4e47b4029d2fcb3302b7a0b23eec1e58e18b8540a6`.
- TRAWL economy: `ghcr.io/germondai/trawl@sha256:75f2a84f57b366666cfa27b641927308312c8348f7b7531ca17cfe7c20e0f6d9`; image ID `sha256:0fa1b0778091066a0cfa610981db77a245d269ba1000d07de56c41106afdeb78`.
- FlareSolverr: `ghcr.io/flaresolverr/flaresolverr@sha256:c80ae007ce2ccdcd217a12426e4f039ef763ff90738c808d38810c3e59323767`; image ID `sha256:cd2872fa4a3e0bb10acee4063771adeba71feb8bf75311dd481a7a1ce3c32d36`.
- Byparr: `ghcr.io/thephaseless/byparr@sha256:c66fa161187b8fa527bfad7eefa2647ea1c553f77df68cbffd6fe83366d1787b`; image ID `sha256:1ff889de272a90b397b1a3cf629954fe48262442f25a4cbbf3735b1d0b4111ba`.

Results vary across host load, networks, IPs, fingerprints and challenges. The recorded sample does not establish a universal bypass success rate.
