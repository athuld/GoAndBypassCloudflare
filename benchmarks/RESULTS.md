# Cloudflare interstitial page-access comparison

Measured 2026-12-22 UTC. [Method and reproduction](README.md). [Numeric source](results/latest.json).

All four tools use the same request workload on sites observed serving Cloudflare interstitials. Other challenge families and standalone CAPTCHA widgets are outside this comparison.

Best times below are observed minima of verified responses. First and repeat statistics are separate.

The default workload measures page delivery after access challenges, not optional form-token completion.

## Per-site timings

| Site                        | Tool                            | Verified | Best first | First median | Best repeat | Repeat median | Best verified CPU |
| --------------------------- | ------------------------------- | -------: | ---------: | -----------: | ----------: | ------------: | ----------------: |
| nopecha.com/demo/cloudflare | GoAndBypassCloudflare           |      6/6 |       7.9s |         9.3s |        34ms |          38ms |               2ms |
| nopecha.com/demo/cloudflare | TRAWL economy                   |      6/6 |      13.7s |        14.0s |        1.1s |          1.5s |              78ms |
| nopecha.com/demo/cloudflare | FlareSolverr                    |      6/6 |      14.2s |        14.3s |       13.2s |         13.6s |             21.5s |
| nopecha.com/demo/cloudflare | Byparr                          |      6/6 |      15.3s |        16.6s |       16.2s |         17.2s |             27.5s |
| nopecha.com/demo/cloudflare | GoAndBypassCloudflare + session |      6/6 |       6.3s |         6.4s |       916ms |          1.2s |              59ms |
| nopecha.com/demo/cloudflare | TRAWL economy + session         |      6/6 |      10.5s |        11.6s |        2.8s |          2.8s |              2.6s |
| nopecha.com/demo/cloudflare | FlareSolverr + session          |      6/6 |      13.3s |        13.4s |        1.3s |          1.5s |              2.3s |
| 1337x.to                    | GoAndBypassCloudflare           |      6/6 |       6.0s |         6.1s |        34ms |          36ms |               2ms |
| 1337x.to                    | TRAWL economy                   |      6/6 |      10.7s |        11.7s |       369ms |         547ms |              26ms |
| 1337x.to                    | FlareSolverr                    |      6/6 |      14.2s |        14.3s |       12.8s |         13.9s |             13.8s |
| 1337x.to                    | Byparr                          |      6/6 |      10.1s |        10.6s |       10.7s |         11.2s |             23.2s |
| 1337x.to                    | GoAndBypassCloudflare + session |      6/6 |       5.5s |         5.6s |       291ms |         382ms |               8ms |
| 1337x.to                    | TRAWL economy + session         |      6/6 |      10.0s |        11.5s |        1.7s |          1.8s |              1.4s |
| 1337x.to                    | FlareSolverr + session          |      6/6 |      13.6s |        13.9s |       477ms |         514ms |             461ms |
| eztvx.to/home               | GoAndBypassCloudflare           |      6/6 |       4.9s |         5.0s |        39ms |          42ms |               2ms |
| eztvx.to/home               | TRAWL economy                   |      6/6 |       8.5s |         8.9s |       649ms |         944ms |              69ms |
| eztvx.to/home               | FlareSolverr                    |      6/6 |      12.6s |        12.9s |       12.6s |         12.8s |             11.9s |
| eztvx.to/home               | Byparr                          |      6/6 |      10.4s |        10.4s |        9.8s |         10.0s |             23.5s |

Named-session rows are supplementary workloads for the respective tools. Session creation is outside request timings; it is included in the numeric source. These rows are not part of the default resource totals below.

## Default workload resources

| Tool                  | Verified | All CPU, including failures | Matched CPU | Peak working RAM | Peak total memory | OOM |
| --------------------- | -------: | --------------------------: | ----------: | ---------------: | ----------------: | --: |
| GoAndBypassCloudflare |    18/18 |                       51.3s |       51.3s |          800 MiB |           839 MiB |   0 |
| TRAWL economy         |    18/18 |                       88.4s |       88.4s |         1215 MiB |          1403 MiB |   0 |
| FlareSolverr          |    18/18 |                      367.0s |      367.0s |          929 MiB |           955 MiB |   0 |
| Byparr                |    18/18 |                      475.1s |      475.1s |         1170 MiB |          1350 MiB |   0 |

Matched CPU covers 18 identical target/round/attempt keys verified by all four tools, not identical challenges. Full CPU totals include failures, which can have different costs.

TRAWL includes Redis. Memory is the maximum sum of per-request application and Redis sampled peaks; peaks may not be simultaneous. Working memory excludes inactive file cache. Best CPU, best latency and memory peaks can come from different requests and must not be described as one simultaneous result.

## Idle resources

Idle windows were sampled for 10s after each fresh application container became ready and its browser pool was warm, before any target traffic. Values aggregate all recorded rounds; TRAWL includes Redis.

| Tool                  |      Idle CPU | Peak idle working RAM | Peak idle total memory | Processes | Threads | FDs | OOM |
| --------------------- | ------------: | --------------------: | ---------------------: | --------: | ------: | --: | --: |
| GoAndBypassCloudflare |   0.01% (2ms) |               364 MiB |                378 MiB |         9 |     184 | 288 |   0 |
| TRAWL economy         | 2.65% (552ms) |               660 MiB |                823 MiB |         7 |     147 | 206 |   0 |
| FlareSolverr          |   0.01% (3ms) |                59 MiB |                 82 MiB |         3 |       7 |  19 |   0 |
| Byparr                |  0.23% (49ms) |               117 MiB |                249 MiB |         2 |       9 |  17 |   0 |

Idle CPU is total CPU time divided by total idle-window duration, expressed as a percentage of one core; the parenthesized value is total CPU time across idle windows. Process, thread and file descriptor counts are medians across rounds. Peaks are not process RSS.

## Image identities

- GoAndBypassCloudflare: `goandbypasscloudflare:benchmark`; image ID `sha256:445107b17ab329eabbbd8456334e34efb2b69a90b66ee44b38c5b7ba60fc9b31`.
- TRAWL economy: `ghcr.io/germondai/trawl@sha256:75f2a84f57b366666cfa27b641927308312c8348f7b7531ca17cfe7c20e0f6d9`; image ID `sha256:0fa1b0778091066a0cfa610981db77a245d269ba1000d07de56c41106afdeb78`.
- FlareSolverr: `ghcr.io/flaresolverr/flaresolverr@sha256:c80ae007ce2ccdcd217a12426e4f039ef763ff90738c808d38810c3e59323767`; image ID `sha256:cd2872fa4a3e0bb10acee4063771adeba71feb8bf75311dd481a7a1ce3c32d36`.
- Byparr: `ghcr.io/thephaseless/byparr@sha256:c66fa161187b8fa527bfad7eefa2647ea1c553f77df68cbffd6fe83366d1787b`; image ID `sha256:1ff889de272a90b397b1a3cf629954fe48262442f25a4cbbf3735b1d0b4111ba`.

Results vary across host load, networks, IPs, fingerprints and challenges. The recorded sample does not establish a universal bypass success rate.
