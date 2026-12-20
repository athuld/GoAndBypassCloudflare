# Cloudflare interstitial page-access comparison

Measured 2026-12-20 UTC. [Method and reproduction](README.md). [Numeric source](results/latest.json).

All four tools use the same request workload on sites observed serving Cloudflare interstitials. Other challenge families and standalone CAPTCHA widgets are outside this comparison.

Best times below are observed minima of verified responses. First and repeat statistics are separate.

The default workload measures page delivery after access challenges, not optional form-token completion.

## Per-site timings

| Site                        | Tool                            | Verified | Best first | First median | Best repeat | Repeat median | Best verified CPU |
| --------------------------- | ------------------------------- | -------: | ---------: | -----------: | ----------: | ------------: | ----------------: |
| nopecha.com/demo/cloudflare | GoAndBypassCloudflare           |      6/6 |       5.8s |         6.0s |        39ms |          39ms |               3ms |
| nopecha.com/demo/cloudflare | TRAWL economy                   |      6/6 |       9.3s |         9.8s |       797ms |          1.1s |              75ms |
| nopecha.com/demo/cloudflare | FlareSolverr                    |      6/6 |      13.3s |        13.6s |       12.2s |         12.4s |             14.2s |
| nopecha.com/demo/cloudflare | Byparr                          |      0/6 |          — |            — |           — |             — |                 — |
| nopecha.com/demo/cloudflare | GoAndBypassCloudflare + session |      6/6 |       5.4s |         5.5s |        1.0s |          1.1s |              48ms |
| nopecha.com/demo/cloudflare | TRAWL economy + session         |      6/6 |       7.6s |         8.3s |        2.4s |          2.4s |              1.8s |
| nopecha.com/demo/cloudflare | FlareSolverr + session          |      6/6 |      12.7s |        12.8s |        1.2s |          1.5s |              1.8s |
| 1337x.to                    | GoAndBypassCloudflare           |      6/6 |       4.7s |         5.2s |        36ms |          40ms |               2ms |
| 1337x.to                    | TRAWL economy                   |      6/6 |       8.3s |        10.0s |       255ms |         313ms |              27ms |
| 1337x.to                    | FlareSolverr                    |      6/6 |      12.6s |        13.0s |       12.9s |         13.5s |             14.5s |
| 1337x.to                    | Byparr                          |      2/6 |          — |            — |        6.7s |          9.7s |              9.9s |
| 1337x.to                    | GoAndBypassCloudflare + session |      6/6 |       4.8s |         5.1s |       310ms |         443ms |              10ms |
| 1337x.to                    | TRAWL economy + session         |      6/6 |       8.2s |        10.1s |        1.4s |          1.5s |             885ms |
| 1337x.to                    | FlareSolverr + session          |      6/6 |      12.5s |        12.6s |       434ms |         468ms |             398ms |
| eztvx.to/home               | GoAndBypassCloudflare           |      6/6 |       4.0s |         4.4s |        39ms |          46ms |               4ms |
| eztvx.to/home               | TRAWL economy                   |      6/6 |       6.1s |         6.6s |       909ms |          1.1s |              77ms |
| eztvx.to/home               | FlareSolverr                    |      6/6 |      12.0s |        12.0s |       11.9s |         11.9s |             12.2s |
| eztvx.to/home               | Byparr                          |      2/6 |       7.1s |         7.1s |       21.5s |         21.5s |             12.3s |

Named-session rows are supplementary workloads for the respective tools. Session creation is outside request timings; it is included in the numeric source. These rows are not part of the default resource totals below.

## Default workload resources

| Tool                  | Verified | All CPU, including failures | Matched CPU | Peak working RAM | Peak total memory | OOM |
| --------------------- | -------: | --------------------------: | ----------: | ---------------: | ----------------: | --: |
| GoAndBypassCloudflare |    18/18 |                       35.1s |        5.4s |          786 MiB |           830 MiB |   0 |
| TRAWL economy         |    18/18 |                       55.6s |        9.4s |         1159 MiB |          1201 MiB |   0 |
| FlareSolverr          |    18/18 |                      256.7s |       56.0s |          924 MiB |           969 MiB |   0 |
| Byparr                |     4/18 |                      588.3s |       76.5s |         2857 MiB |          2905 MiB |   0 |

Matched CPU covers 4 identical target/round/attempt keys verified by all four tools, not identical challenges. Full CPU totals include failures, which can have different costs.

TRAWL includes Redis. Memory is the maximum sum of per-request application and Redis sampled peaks; peaks may not be simultaneous. Working memory excludes inactive file cache. Best CPU, best latency and memory peaks can come from different requests and must not be described as one simultaneous result.

## Idle resources

Idle windows were sampled for 10s after each fresh application container became ready and its browser pool was warm, before any target traffic. Values aggregate all recorded rounds; TRAWL includes Redis.

| Tool                  |       Idle CPU | Peak idle working RAM | Peak idle total memory | Processes | Threads | FDs | OOM |
| --------------------- | -------------: | --------------------: | ---------------------: | --------: | ------: | --: | --: |
| GoAndBypassCloudflare |    0.01% (2ms) |               385 MiB |                411 MiB |         9 |     184 | 308 |   0 |
| TRAWL economy         |  2.47% (508ms) |               519 MiB |                527 MiB |         7 |     146 | 206 |   0 |
| FlareSolverr          |    0.01% (2ms) |                70 MiB |                112 MiB |         3 |       7 |  19 |   0 |
| Byparr                | 94.38% (19.4s) |               769 MiB |                803 MiB |         4 |      22 |  53 |   0 |

Idle CPU is total CPU time divided by total idle-window duration, expressed as a percentage of one core; the parenthesized value is total CPU time across idle windows. Process, thread and file descriptor counts are medians across rounds. Peaks are not process RSS.

## Image identities

- GoAndBypassCloudflare: `goandbypasscloudflare:benchmark`; image ID `sha256:bf4705a13b40c91889ffd63fddfe59f80f6e6ccb1ebe5ee75b32e49e75f3f22c`.
- TRAWL economy: `ghcr.io/germondai/trawl@sha256:75f2a84f57b366666cfa27b641927308312c8348f7b7531ca17cfe7c20e0f6d9`; image ID `sha256:0fa1b0778091066a0cfa610981db77a245d269ba1000d07de56c41106afdeb78`.
- FlareSolverr: `ghcr.io/flaresolverr/flaresolverr@sha256:c80ae007ce2ccdcd217a12426e4f039ef763ff90738c808d38810c3e59323767`; image ID `sha256:cd2872fa4a3e0bb10acee4063771adeba71feb8bf75311dd481a7a1ce3c32d36`.
- Byparr: `ghcr.io/thephaseless/byparr@sha256:01a46a2865d9a6db5eb8ead04ec0dd33b8fbe233e8565ae70b50d4cc0af4cfb0`; image ID `sha256:94f681de80c75b23e2b86715ae781e83e47c5302e4f204284adf8b732c9af7f9`.

Results vary across host load, networks, IPs, fingerprints and challenges. The recorded sample does not establish a universal bypass success rate.
