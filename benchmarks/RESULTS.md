# Cloudflare interstitial page-access comparison

Measured 2026-12-20 UTC. [Method and reproduction](README.md). [Numeric source](results/latest.json).

All four tools use the same request workload on sites observed serving Cloudflare interstitials. Other challenge families and standalone CAPTCHA widgets are outside this comparison.

Best times below are observed minima of verified responses. First and repeat statistics are separate.

The default workload measures page delivery after access challenges, not optional form-token completion.

## Per-site timings

| Site                        | Tool                            | Verified | Best first | First median | Best repeat | Repeat median | Best verified CPU |
| --------------------------- | ------------------------------- | -------: | ---------: | -----------: | ----------: | ------------: | ----------------: |
| nopecha.com/demo/cloudflare | GoAndBypassCloudflare           |      6/6 |       7.7s |         7.8s |        37ms |          39ms |               2ms |
| nopecha.com/demo/cloudflare | TRAWL economy                   |      6/6 |      13.6s |        13.7s |       828ms |          1.2s |              82ms |
| nopecha.com/demo/cloudflare | FlareSolverr                    |      6/6 |      14.6s |        14.7s |       13.7s |         13.7s |             21.3s |
| nopecha.com/demo/cloudflare | Byparr                          |      3/6 |      25.8s |        25.8s |       42.1s |         46.9s |             35.8s |
| nopecha.com/demo/cloudflare | GoAndBypassCloudflare + session |      6/6 |       6.9s |         6.9s |        1.1s |          1.3s |              12ms |
| nopecha.com/demo/cloudflare | TRAWL economy + session         |      6/6 |       8.5s |         8.6s |        2.5s |          2.6s |              2.1s |
| nopecha.com/demo/cloudflare | FlareSolverr + session          |      6/6 |      13.9s |        14.0s |        1.3s |          1.6s |              2.5s |
| 1337x.to                    | GoAndBypassCloudflare           |      6/6 |       6.2s |         6.2s |        36ms |          37ms |               2ms |
| 1337x.to                    | TRAWL economy                   |      6/6 |       8.6s |         8.7s |       299ms |         440ms |              21ms |
| 1337x.to                    | FlareSolverr                    |      6/6 |      13.9s |        14.4s |       13.6s |         14.2s |             22.0s |
| 1337x.to                    | Byparr                          |      3/6 |      22.2s |        23.1s |       33.5s |         33.5s |             31.2s |
| 1337x.to                    | GoAndBypassCloudflare + session |      6/6 |       5.8s |         5.9s |       313ms |         408ms |               4ms |
| 1337x.to                    | TRAWL economy + session         |      6/6 |       7.9s |         8.6s |        1.7s |          1.7s |              1.2s |
| 1337x.to                    | FlareSolverr + session          |      6/6 |      13.6s |        13.7s |       540ms |         626ms |             509ms |
| eztvx.to/home               | GoAndBypassCloudflare           |      6/6 |       5.7s |         5.7s |        51ms |          56ms |               6ms |
| eztvx.to/home               | TRAWL economy                   |      6/6 |       7.1s |         7.2s |       622ms |         848ms |              77ms |
| eztvx.to/home               | FlareSolverr                    |      6/6 |      13.1s |        13.1s |       12.7s |         12.9s |             20.0s |
| eztvx.to/home               | Byparr                          |      2/6 |      23.7s |        23.7s |       27.1s |         27.1s |             44.6s |

Named-session rows are supplementary workloads for the respective tools. Session creation is outside request timings; it is included in the numeric source. These rows are not part of the default resource totals below.

## Default workload resources

| Tool                  | Verified | All CPU, including failures | Matched CPU | Peak working RAM | Peak total memory | OOM |
| --------------------- | -------: | --------------------------: | ----------: | ---------------: | ----------------: | --: |
| GoAndBypassCloudflare |    18/18 |                       51.0s |       33.8s |          782 MiB |           825 MiB |   0 |
| TRAWL economy         |    18/18 |                       67.0s |       43.3s |          986 MiB |          1032 MiB |   0 |
| FlareSolverr          |    18/18 |                      398.5s |      180.9s |          883 MiB |           909 MiB |   0 |
| Byparr                |     8/18 |                     1100.0s |      386.3s |         2765 MiB |          2812 MiB |   0 |

Matched CPU covers 8 identical target/round/attempt keys verified by all four tools, not identical challenges. Full CPU totals include failures, which can have different costs.

TRAWL includes Redis. Memory is the maximum sum of per-request application and Redis sampled peaks; peaks may not be simultaneous. Working memory excludes inactive file cache. Best CPU, best latency and memory peaks can come from different requests and must not be described as one simultaneous result.

## Idle resources

Idle windows were sampled for 10s after each fresh application container became ready and its browser pool was warm, before any target traffic. Values aggregate all recorded rounds; TRAWL includes Redis.

| Tool                  |        Idle CPU | Peak idle working RAM | Peak idle total memory | Processes | Threads | FDs | OOM |
| --------------------- | --------------: | --------------------: | ---------------------: | --------: | ------: | --: | --: |
| GoAndBypassCloudflare |     0.01% (2ms) |               381 MiB |                399 MiB |         9 |     185 | 308 |   0 |
| TRAWL economy         |   2.17% (452ms) |               399 MiB |                407 MiB |         7 |     146 | 206 |   0 |
| FlareSolverr          |     0.01% (3ms) |                40 MiB |                 63 MiB |         3 |       7 |  19 |   0 |
| Byparr                | 124.50% (26.2s) |               798 MiB |                822 MiB |         8 |     124 | 212 |   0 |

Idle CPU is total CPU time divided by total idle-window duration, expressed as a percentage of one core; the parenthesized value is total CPU time across idle windows. Process, thread and file descriptor counts are medians across rounds. Peaks are not process RSS.

## Image identities

- GoAndBypassCloudflare: `goandbypasscloudflare:benchmark`; image ID `sha256:a9d6458e95dbbee86bf903e83a8ef30ccfd30668fdc2b5717b0b67993c4c4a4b`.
- TRAWL economy: `ghcr.io/germondai/trawl@sha256:75f2a84f57b366666cfa27b641927308312c8348f7b7531ca17cfe7c20e0f6d9`; image ID `sha256:0fa1b0778091066a0cfa610981db77a245d269ba1000d07de56c41106afdeb78`.
- FlareSolverr: `ghcr.io/flaresolverr/flaresolverr@sha256:4ad0ed7de64622f9823594bf7bc237149158fca881f875aafbdd8456f6467134`; image ID `sha256:cd2872fa4a3e0bb10acee4063771adeba71feb8bf75311dd481a7a1ce3c32d36`.
- Byparr: `ghcr.io/thephaseless/byparr@sha256:01a46a2865d9a6db5eb8ead04ec0dd33b8fbe233e8565ae70b50d4cc0af4cfb0`; image ID `sha256:94f681de80c75b23e2b86715ae781e83e47c5302e4f204284adf8b732c9af7f9`.

Results vary across host load, networks, IPs, fingerprints and challenges. The recorded sample does not establish a universal bypass success rate.
