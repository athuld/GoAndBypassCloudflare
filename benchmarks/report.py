#!/usr/bin/env python3
"""Render a benchmark results.json dataset as the Markdown report."""

import argparse
import json
import statistics
from pathlib import Path

HERE = Path(__file__).resolve().parent
COUNT_WORDS = {2: "two", 3: "three", 4: "four", 5: "five", 6: "six"}


def fmt_duration(ms):
    if ms is None:
        return "—"
    if ms < 1000:
        return f"{round(ms)}ms"
    return f"{ms / 1000:.1f}s"


def fmt_memory(value):
    if value is None:
        return "—"
    return f"{value / 1024**2:.0f} MiB"


def total_cpu(row):
    return row.get("cpuSeconds", 0) + row.get("redisCpuSeconds", 0)


def peak_memory(row, field):
    key = "redisPeakMemory" if field == "memory" else "redisPeakWorking"
    return row.get("peak", {}).get(field, 0) + row.get(key, 0)


def markdown_table(headers, rows, right_columns):
    widths = [len(str(header)) for header in headers]
    for row in rows:
        for index, cell in enumerate(row):
            widths[index] = max(widths[index], len(str(cell)))

    def format_cell(index, value):
        text = str(value)
        return text.rjust(widths[index]) if index in right_columns else text.ljust(widths[index])

    lines = ["| " + " | ".join(format_cell(i, value) for i, value in enumerate(headers)) + " |"]
    separators = []
    for index, width in enumerate(widths):
        if index in right_columns:
            separators.append("-" * max(1, width - 1) + ":")
        else:
            separators.append("-" * max(3, width))
    lines.append("| " + " | ".join(separators) + " |")
    for row in rows:
        lines.append("| " + " | ".join(format_cell(i, value) for i, value in enumerate(row)) + " |")
    return "\n".join(lines)


def timing_row(result, product, site_id, mode):
    rows = [row for row in result["requests"]
            if row["product"] == product and row["site"] == site_id and row.get("mode", "default") == mode]
    verified = [row for row in rows if row["verified"]]
    first = [row["clientMs"] for row in verified if row["attempt"] == 1]
    repeats = [row["clientMs"] for row in verified if row["attempt"] != 1]
    cpu = total_cpu(min(verified, key=total_cpu)) if verified else None
    return {
        "verified": f"{len(verified)}/{len(rows)}",
        "best_first": fmt_duration(min(first) if first else None),
        "median_first": fmt_duration(statistics.median(first) if first else None),
        "best_repeat": fmt_duration(min(repeats) if repeats else None),
        "median_repeat": fmt_duration(statistics.median(repeats) if repeats else None),
        "best_cpu": fmt_duration(cpu * 1000) if cpu is not None else "—",
    }


def per_site_rows(result, products):
    headers = ["Site", "Tool", "Verified", "Best first", "First median",
               "Best repeat", "Repeat median", "Best verified CPU"]
    rows = []
    for site in result["sites"]:
        for product in products:
            stats = timing_row(result, product, site["id"], "default")
            rows.append([site["name"], result["products"][product].get("name", product), stats["verified"],
                         stats["best_first"], stats["median_first"], stats["best_repeat"],
                         stats["median_repeat"], stats["best_cpu"]])
        for product in products:
            if not any(row["product"] == product and row["site"] == site["id"] and row.get("mode") == "session"
                       for row in result["requests"]):
                continue
            stats = timing_row(result, product, site["id"], "session")
            rows.append([site["name"], result["products"][product].get("name", product) + " + session",
                         stats["verified"], stats["best_first"], stats["median_first"],
                         stats["best_repeat"], stats["median_repeat"], stats["best_cpu"]])
    return headers, rows


def idle_summary(result, product):
    rows = [row for row in result.get("idle", []) if row["product"] == product]
    if not rows:
        return None
    elapsed = sum(row.get("elapsedSeconds", row["seconds"]) for row in rows)
    cpu = sum(total_cpu(row) for row in rows)
    peak_working = max(peak_memory(row, "working") for row in rows)
    peak_total = max(peak_memory(row, "memory") for row in rows)
    processes = round(statistics.median(row["median"]["processes"] for row in rows))
    threads = round(statistics.median(row["median"]["threads"] for row in rows))
    fds = round(statistics.median(row["median"]["fds"] for row in rows))
    oom = sum(row.get("oomKills", 0) for row in rows)
    percent = cpu / elapsed * 100 if elapsed else 0
    return {
        "rounds": str(len(rows)),
        "cpu": f"{percent:.2f}% ({fmt_duration(cpu * 1000)})",
        "working": fmt_memory(peak_working),
        "memory": fmt_memory(peak_total),
        "processes": str(processes),
        "threads": str(threads),
        "fds": str(fds),
        "oom": str(oom),
    }


def render(result):
    method = result.get("method", {})
    products = list(result["products"].keys())
    names = {product: result["products"][product].get("name", product) for product in products}
    count_word = COUNT_WORDS.get(len(products), str(len(products)))

    lines = [
        "# Cloudflare interstitial page-access comparison",
        "",
        f"Measured {method.get('date', 'unknown date')} UTC. "
        "[Method and reproduction](README.md). [Numeric source](results/latest.json).",
        "",
        f"All {count_word} tools use the same request workload on sites observed serving Cloudflare "
        "interstitials. Other challenge families and standalone CAPTCHA widgets are outside this comparison.",
        "",
        "Best times below are observed minima of verified responses. First and repeat statistics are separate.",
        "",
        "The default workload measures page delivery after access challenges, not optional form-token completion.",
        "",
        "## Per-site timings",
        "",
    ]
    headers, rows = per_site_rows(result, products)
    lines.append(markdown_table(headers, rows, {2, 3, 4, 5, 6, 7}))
    lines.append("")

    session_rows = [row for row in result["requests"] if row.get("mode") == "session"]
    if session_rows:
        lines += [
            "Named-session rows are supplementary workloads for the respective tools. Session creation is "
            "outside request timings; it is included in the numeric source. These rows are not part of the "
            "default resource totals below.",
            "",
        ]

    default_rows = [row for row in result["requests"] if row.get("mode", "default") == "default"]
    by_key = {}
    for row in default_rows:
        by_key.setdefault((row["site"], row["round"], row["attempt"]), {})[row["product"]] = row
    matched_keys = [key for key, values in sorted(by_key.items())
                    if len(values) == len(products) and all(values[product]["verified"] for product in products)]

    resource_headers = ["Tool", "Verified", "All CPU, including failures", "Matched CPU",
                        "Peak working RAM", "Peak total memory", "OOM"]
    resource_rows = []
    for product in products:
        product_rows = [row for row in default_rows if row["product"] == product]
        if not product_rows:
            continue
        verified = sum(1 for row in product_rows if row["verified"])
        all_cpu = sum(total_cpu(row) for row in product_rows)
        matched_cpu = sum(total_cpu(by_key[key][product]) for key in matched_keys)
        peak_working = max(peak_memory(row, "working") for row in product_rows)
        peak_total = max(peak_memory(row, "memory") for row in product_rows)
        oom = sum(row.get("oomKills", 0) for row in product_rows)
        resource_rows.append([
            names[product], f"{verified}/{len(product_rows)}", fmt_duration(all_cpu * 1000),
            fmt_duration(matched_cpu * 1000), fmt_memory(peak_working), fmt_memory(peak_total), str(oom),
        ])

    lines += [
        "## Default workload resources",
        "",
        markdown_table(resource_headers, resource_rows, {1, 2, 3, 4, 5, 6}),
        "",
        f"Matched CPU covers {len(matched_keys)} identical target/round/attempt keys verified by all "
        f"{count_word} tools, not identical challenges. Full CPU totals include failures, which can have "
        "different costs.",
        "",
        "TRAWL includes Redis. Memory is the maximum sum of per-request application and Redis sampled peaks; "
        "peaks may not be simultaneous. Working memory excludes inactive file cache. Best CPU, best latency "
        "and memory peaks can come from different requests and must not be described as one simultaneous result.",
        "",
    ]

    idle_headers = ["Tool", "Idle CPU", "Peak idle working RAM", "Peak idle total memory",
                    "Processes", "Threads", "FDs", "OOM"]
    idle_rows = []
    for product in products:
        summary = idle_summary(result, product)
        if summary is None:
            continue
        idle_rows.append([
            names[product], summary["cpu"], summary["working"], summary["memory"],
            summary["processes"], summary["threads"], summary["fds"], summary["oom"],
        ])
    if idle_rows:
        idle_seconds = method.get("idleSeconds")
        window_text = f" for {idle_seconds}s" if idle_seconds else ""
        lines += [
            "## Idle resources",
            "",
            f"Idle windows were sampled{window_text} after each fresh application container became ready and "
            "its browser pool was warm, before any target traffic. Values aggregate all recorded rounds; "
            "TRAWL includes Redis.",
            "",
            markdown_table(idle_headers, idle_rows, {1, 2, 3, 4, 5, 6, 7}),
            "",
            "Idle CPU is total CPU time divided by total idle-window duration, expressed as a percentage of one "
            "core; the parenthesized value is total CPU time across idle windows. Process, thread and file "
            "descriptor counts are medians across rounds. Peaks are not process RSS.",
            "",
        ]

    lines += ["## Image identities", ""]
    for product in products:
        info = result["products"][product]
        lines.append(f"- {names[product]}: `{info['reference']}`; image ID `{info['imageId']}`.")
    lines += [
        "",
        "Results vary across host load, networks, IPs, fingerprints and challenges. The recorded sample does "
        "not establish a universal bypass success rate.",
        "",
    ]
    return "\n".join(lines)


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("results", nargs="?", type=Path, default=HERE / "results" / "latest.json")
    args = parser.parse_args()
    print(render(json.loads(args.results.read_text())), end="")


if __name__ == "__main__":
    main()
