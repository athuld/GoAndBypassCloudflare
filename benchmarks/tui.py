"""Terminal dashboard and result tables for the benchmark runner."""

import os
import re
import shutil
import statistics
import sys
import threading
import time

try:
    import report
except ImportError:  # pragma: no cover - package-style import
    from . import report


ANSI = {
    "reset": "\x1b[0m",
    "bold": "\x1b[1m",
    "dim": "\x1b[2m",
    "red": "\x1b[31m",
    "green": "\x1b[32m",
    "yellow": "\x1b[33m",
    "blue": "\x1b[34m",
    "cyan": "\x1b[36m",
    "gray": "\x1b[90m",
}
SPINNER = "⠋⠙⠹⠸⠼⠴⠦⠧⠇⠏"
HIDE_CURSOR = "\x1b[?25l"
SHOW_CURSOR = "\x1b[?25h"
CLEAR_SCREEN = "\x1b[2J\x1b[H"
CLEAR_LINE = "\x1b[2K"
HOME = "\x1b[H"
CLEAR_TO_END = "\x1b[J"
ANSI_RE = re.compile(r"\x1b\[[0-9;?]*[A-Za-z]")


def color_enabled(stream):
    if os.environ.get("NO_COLOR"):
        return False
    if os.environ.get("TERM") == "dumb":
        return False
    return bool(getattr(stream, "isatty", lambda: False)())


def paint(text, code, enabled=True):
    if not enabled or not code:
        return text
    return ANSI[code] + text + ANSI["reset"]


def progress_bar(fraction, width=30):
    fraction = max(0.0, min(1.0, fraction))
    filled = int(round(fraction * width))
    return "█" * filled + "░" * (width - filled)


def truncate(text, width):
    text = str(text)
    if width <= 0:
        return ""
    if len(text) <= width:
        return text
    if width == 1:
        return "…"
    return text[: width - 1] + "…"


def visible_width(text):
    return len(ANSI_RE.sub("", str(text)))


def clip_ansi(text, width):
    """Clip ANSI-styled text to a terminal width without cutting escape sequences."""
    text = str(text)
    if width <= 0:
        return ""
    if visible_width(text) <= width:
        return text
    result = []
    visible = 0
    position = 0
    for match in ANSI_RE.finditer(text):
        chunk = text[position:match.start()]
        remaining = width - visible
        if len(chunk) > remaining:
            result.append(chunk[:remaining])
            visible = width
            break
        result.append(chunk)
        visible += len(chunk)
        if visible >= width:
            break
        result.append(match.group(0))
        position = match.end()
    else:
        chunk = text[position:]
        result.append(chunk[: max(0, width - visible)])
    clipped = "".join(result)
    if ANSI_RE.search(text) and not clipped.endswith(ANSI["reset"]):
        clipped += ANSI["reset"]
    return clipped


def _fit_widths(headers, rows, max_width):
    widths = [len(str(header)) for header in headers]
    for row in rows:
        for index, cell in enumerate(row):
            widths[index] = max(widths[index], len(str(cell)))
    # Box borders and cell padding take three columns per column plus one outer edge.
    available = max_width - (3 * len(headers) + 1)
    while sum(widths) > available:
        candidates = [i for i, width in enumerate(widths) if width > 5]
        if not candidates:
            break
        widest = max(candidates, key=lambda i: widths[i])
        widths[widest] -= 1
    return widths


def render_table(headers, rows, right_columns, *, color=True, max_width=120):
    rows = [[str(cell) for cell in row] for row in rows]
    widths = _fit_widths(headers, rows, max_width)
    top = "┌" + "┬".join("─" * (width + 2) for width in widths) + "┐"
    mid = "├" + "┼".join("─" * (width + 2) for width in widths) + "┤"
    bottom = "└" + "┴".join("─" * (width + 2) for width in widths) + "┘"

    def format_row(cells, is_header=False):
        formatted = []
        for index, cell in enumerate(cells):
            header = str(headers[index]) if is_header else str(cell)
            text = truncate(header, widths[index])
            if index in right_columns:
                padded = text.rjust(widths[index])
            else:
                padded = text.ljust(widths[index])
            if is_header:
                padded = paint(padded, "bold", color)
            formatted.append(" " + padded + " ")
        joiner = paint("│", "gray", color)
        return joiner + joiner.join(formatted) + joiner

    lines = [paint(top, "gray", color)]
    lines.append(format_row(headers, is_header=True))
    lines.append(paint(mid, "gray", color))
    for row in rows:
        cells = []
        for index, cell in enumerate(row):
            raw = str(cell)
            text = truncate(raw, widths[index])
            text = text.rjust(widths[index]) if index in right_columns else text.ljust(widths[index])
            if index == 0:
                text = paint(text, "bold", color)
            elif raw == "—":
                text = paint(text, "dim", color)
            cells.append(text)
        joiner = paint("│", "gray", color)
        lines.append(joiner + joiner.join(" " + cell + " " for cell in cells) + joiner)
    lines.append(paint(bottom, "gray", color))
    return "\n".join(lines)


def summary_rows(result):
    products = list(result["products"].keys())
    default_rows = [row for row in result["requests"] if row.get("mode", "default") == "default"]
    by_key = {}
    for row in default_rows:
        by_key.setdefault((row["site"], row["round"], row["attempt"]), {})[row["product"]] = row
    matched_keys = [
        key for key, values in sorted(by_key.items())
        if len(values) == len(products) and all(values[product]["verified"] for product in products)
    ]
    rows = []
    for product in products:
        product_rows = [row for row in default_rows if row["product"] == product]
        if not product_rows:
            continue
        name = result["products"][product].get("name", product)
        verified = sum(1 for row in product_rows if row["verified"])
        verified_rows = [row for row in product_rows if row["verified"]]
        first = [row["clientMs"] for row in verified_rows if row["attempt"] == 1]
        repeat = [row["clientMs"] for row in verified_rows if row["attempt"] != 1]
        all_cpu = sum(report.total_cpu(row) for row in product_rows)
        matched_cpu = sum(report.total_cpu(by_key[key][product]) for key in matched_keys)
        peak_working = max(report.peak_memory(row, "working") for row in product_rows)
        idle = report.idle_summary(result, product)
        first_text = (
            f"{report.fmt_duration(min(first))} / {report.fmt_duration(statistics.median(first))}"
            if first else "—"
        )
        repeat_text = (
            f"{report.fmt_duration(min(repeat))} / {report.fmt_duration(statistics.median(repeat))}"
            if repeat else "—"
        )
        rows.append([
            name,
            f"{verified}/{len(product_rows)}",
            first_text,
            repeat_text,
            f"{report.fmt_duration(all_cpu * 1000)} / {report.fmt_duration(matched_cpu * 1000)}",
            report.fmt_memory(peak_working),
            idle["cpu"].split(" ", 1)[0] if idle else "—",
        ])
    return rows


def idle_rows(result):
    rows = []
    for product, info in result["products"].items():
        summary = report.idle_summary(result, product)
        if summary is None:
            continue
        rows.append([
            info.get("name", product), summary["cpu"], summary["working"], summary["memory"],
            summary["processes"], summary["threads"], summary["fds"], summary["oom"],
        ])
    return rows


def per_site_compact_rows(result):
    products = list(result["products"].keys())
    headers, rows = report.per_site_rows(result, products)
    compact = []
    for row in rows:
        site, tool, verified, best_first, median_first, best_repeat, median_repeat, best_cpu = row
        tool = str(tool).replace(" + session", "+sess")
        compact.append([
            site, tool, verified,
            f"{best_first} / {median_first}",
            f"{best_repeat} / {median_repeat}",
            best_cpu,
        ])
    return compact


def render_result_tables(result, *, color=True, max_width=120):
    method = result.get("method", {})
    products = result["products"]
    lines = [
        paint("Cloudflare interstitial page-access comparison", "bold", color),
        "Measured {} UTC · {} · {} rounds · timeout {}ms".format(
            method.get("date", "unknown date"),
            method.get("platform", "unknown platform"),
            method.get("rounds", "?"),
            method.get("maxTimeoutMs", "?"),
        ),
        "",
        paint("Overview", "bold", color),
        render_table(
            ["Tool", "Verified", "First best/med", "Repeat best/med",
             "CPU all/matched", "Peak RAM", "Idle CPU"],
            summary_rows(result), {1, 2, 3, 4, 5, 6}, color=color, max_width=max_width,
        ),
        "",
        paint("Per-site timings", "bold", color),
        render_table(
            ["Site", "Tool", "Verified", "First best/med", "Repeat best/med", "Best CPU"],
            per_site_compact_rows(result), {2, 3, 4, 5}, color=color, max_width=max_width,
        ),
        "",
        paint("+sess rows use a named session; session setup is outside request times.", "gray", color),
        "",
    ]
    idle = idle_rows(result)
    if idle:
        lines += [
            paint("Idle resources", "bold", color),
            render_table(
                ["Tool", "Idle CPU", "Idle working RAM", "Idle total RAM",
                 "Processes", "Threads", "FDs", "OOM"],
                idle, {1, 2, 3, 4, 5, 6, 7}, color=color, max_width=max_width,
            ),
            "",
        ]
    lines.append("Image identities:")
    for product, info in products.items():
        lines.append("  {}: {} · {}".format(
            info.get("name", product), info.get("reference", "?"), info.get("imageId", "?"),
        ))
    return "\n".join(lines)


class Dashboard:
    """Single-screen live progress and result display with final table rendering."""

    def __init__(self, stream=None, *, tty=None, color=None, width=None, height=None, ticker=True):
        self.stream = stream or sys.stdout
        self.tty = bool(self.stream.isatty()) if tty is None else tty
        self.color = color_enabled(self.stream) if color is None else color
        if self.color and not self.tty:
            self.color = False
        self.width = width or shutil.get_terminal_size((120, 40)).columns
        self.height = height or shutil.get_terminal_size((self.width, 40)).lines
        self._ticker_enabled = ticker
        self._lock = threading.RLock()
        self._stop = threading.Event()
        self._thread = None
        self._started = False
        self._closed = False
        self._failed = False
        self._start_time = time.monotonic()
        self._stage = "Initializing"
        self._stage_started = self._start_time
        self._rounds = 1
        self._round = 0
        self._products = []
        self._product_meta = {}
        self._sites = []
        self._product = None
        self._product_name = ""
        self._product_index = 0
        self._site_names = {}
        self._target = None
        self._target_name = ""
        self._target_index = 0
        self._target_total = 0
        self._total_requests = 0
        self._completed = 0
        self._verified = 0
        self._failed_requests = 0
        self._request = None
        self._idle = None
        self._rows = []
        self._idle_rows = []

    def configure(self, *, rounds, products, sites, session_products, total_requests):
        self._rounds = rounds
        self._products = list(products)
        self._product_meta = {product_id: {"name": name} for product_id, name in self._products}
        self._sites = [dict(site) for site in sites]
        self._site_names = {site["id"]: site["name"] for site in sites}
        self._session_products = set(session_products)
        self._total_requests = total_requests

    def _safe_write(self, data, *, flush=True):
        try:
            self.stream.write(data)
            if flush:
                self.stream.flush()
            return True
        except (OSError, ValueError, AttributeError):
            self._closed = True
            return False

    def start(self):
        with self._lock:
            if self._started:
                return
            self._started = True
            self._start_time = time.monotonic()
            if self.tty:
                if not self._safe_write(HIDE_CURSOR + CLEAR_SCREEN):
                    return
                self._draw_live_locked()
                if self._ticker_enabled:
                    self._thread = threading.Thread(target=self._ticker_loop, daemon=True)
                    self._thread.start()

    def _ticker_loop(self):
        while not self._stop.wait(0.15):
            with self._lock:
                if self._closed or self._failed:
                    return
                self._draw_live_locked()

    def _refresh(self):
        with self._lock:
            if self.tty and self._started and not self._closed and not self._failed:
                self._draw_live_locked()

    def stage(self, label, *, product=None, round_number=None):
        with self._lock:
            if product is not None:
                self._set_product_locked(product, round_number)
            self._stage = label
            self._stage_started = time.monotonic()
        self._refresh()

    def _set_product_locked(self, product, round_number=None):
        changed = product != self._product or (
            round_number is not None and round_number != self._round
        )
        if round_number is not None:
            self._round = round_number
        if product != self._product:
            self._product = product
            self._product_name = dict(self._products).get(product, product)
            ids = [product_id for product_id, _ in self._products]
            self._product_index = ids.index(product) + 1 if product in ids else 0
        if changed:
            self._target = None
            self._target_name = ""
            self._target_index = 0
            self._target_total = 0

    def set_product(self, product, round_number):
        with self._lock:
            self._set_product_locked(product, round_number)
            self._stage = f"Preparing {self._product_name}"
            self._stage_started = time.monotonic()
        self._refresh()

    def set_target(self, target, index, total):
        with self._lock:
            self._target = target["id"]
            self._target_name = target.get("name", target["id"])
            self._target_index = index
            self._target_total = total
            self._stage = f"Preparing {self._target_name}"
            self._stage_started = time.monotonic()
        self._refresh()

    def idle_started(self, product, round_number, seconds):
        with self._lock:
            self._set_product_locked(product, round_number)
            self._stage = f"Measuring idle resources for {self._product_name}"
            self._stage_started = time.monotonic()
            self._idle = {"started": time.monotonic(), "seconds": seconds}
        self._refresh()

    def idle_finished(self, idle):
        with self._lock:
            self._idle = None
            self._idle_rows.append(dict(idle))
            self._stage = f"{self._product_name} ready"
            self._stage_started = time.monotonic()
        self._refresh()

    def request_started(self, product, round_number, target, mode, attempt, attempts, timeout_ms):
        with self._lock:
            self._set_product_locked(product, round_number)
            if self._target != target["id"]:
                self._target = target["id"]
                self._target_name = target.get("name", target["id"])
            self._stage = f"Testing {self._product_name} · {self._target_name}"
            self._stage_started = time.monotonic()
            self._request = {
                "started": time.monotonic(),
                "timeout": timeout_ms / 1000,
                "mode": mode,
                "attempt": attempt,
                "attempts": attempts,
            }
        self._refresh()

    def request_finished(self, row):
        site_name = self._site_names.get(row["site"], row["site"])
        with self._lock:
            self._request = None
            self._completed += 1
            if row.get("verified"):
                self._verified += 1
            else:
                self._failed_requests += 1
            stored = dict(row)
            stored.setdefault("round", self._round or 1)
            stored.setdefault("mode", "default")
            stored.setdefault("attempt", 1)
            stored.setdefault("clientMs", 0)
            stored.setdefault("verified", False)
            self._rows.append(stored)
            self._stage = f"Recorded {site_name} result"
            self._stage_started = time.monotonic()
        self._refresh()

    def _elapsed(self):
        total = int(max(0, time.monotonic() - self._start_time))
        return f"{total // 60:02d}:{total % 60:02d}"

    def _live_result_snapshot(self):
        return {
            "products": dict(self._product_meta),
            "sites": list(self._sites),
            "requests": list(self._rows),
            "idle": list(self._idle_rows),
        }

    def _live_result_lines(self, *, max_lines=None):
        if max_lines is not None and max_lines <= 0:
            return []
        color = self.color
        table_width = max(24, self.width - 1)
        heading = paint("Live results", "bold", color)
        if not self._rows and not self._idle_rows:
            return [heading, paint("  Waiting for completed results…", "gray", color)]
        snapshot = self._live_result_snapshot()
        lines = [heading]
        overview = summary_rows(snapshot)
        if overview:
            lines.append(paint("Overview", "bold", color))
            lines.extend(render_table(
                ["Tool", "Verified", "First best/med", "Repeat best/med",
                 "CPU all/matched", "Peak RAM", "Idle CPU"],
                overview, {1, 2, 3, 4, 5, 6}, color=color, max_width=table_width,
            ).splitlines())
        else:
            lines.append(paint("  Waiting for completed results…", "gray", color))
        per_site = [row for row in per_site_compact_rows(snapshot) if row[2] != "0/0"]
        if per_site:
            headers = ["Site", "Tool", "Verified", "First best/med", "Repeat best/med", "Best CPU"]
            budget = None if max_lines is None else max_lines - len(lines)
            full = render_table(
                headers, per_site, {2, 3, 4, 5}, color=color, max_width=table_width,
            ).splitlines()
            needed = 1 + len(full)
            if budget is None or budget >= needed:
                lines.append(paint("Per-site timings", "bold", color))
                lines.extend(full)
            elif budget >= 7:
                # Reserve one line for the note when rows do not all fit.
                fit_rows = max(1, min(len(per_site), budget - 6))
                shown = render_table(
                    headers, per_site[:fit_rows], {2, 3, 4, 5}, color=color, max_width=table_width,
                ).splitlines()
                lines.append(paint("Per-site timings", "bold", color))
                lines.extend(shown)
                if fit_rows < len(per_site):
                    lines.append(paint(
                        f"  … {len(per_site) - fit_rows} more rows; full tables after completion",
                        "gray", color,
                    ))
        if max_lines is not None and len(lines) > max_lines:
            lines = lines[:max_lines]
        return lines

    def _live_lines(self, max_height=None):
        color = self.color
        now = time.monotonic()
        spinner = SPINNER[int(now * 10) % len(SPINNER)]
        lines = [
            paint("GoAndBypassCloudflare benchmark comparison", "bold", color),
            paint("─" * min(self.width, 100), "gray", color),
            f"{paint(spinner, 'cyan', color)}  {paint(self._stage, 'bold', color)}  "
            f"{paint(f'[{now - self._stage_started:.1f}s]', 'gray', color)}",
            "",
        ]
        total = max(1, self._total_requests)
        fraction = self._completed / total
        bar_width = max(12, min(36, self.width - 58))
        bar = paint(progress_bar(fraction, bar_width), "green", color)
        lines.append(
            f"Overall   {bar}  {self._completed:>3}/{self._total_requests:<3} "
            f"{int(fraction * 100):>3}%   elapsed {self._elapsed()}"
        )
        lines.append("")
        if self._products:
            product_bar = paint(progress_bar(self._product_index / max(1, len(self._products)), 18), "cyan", color)
            round_text = f"{self._round}/{self._rounds}"
            lines.append(
                f"Service   {product_bar}  {self._product_name or '—'} "
                f"({self._product_index}/{len(self._products)})   ·   round {round_text}"
            )
        if self._target_name:
            target_bar = paint(progress_bar(self._target_index / max(1, self._target_total), 18), "blue", color)
            request_text = ""
            if self._request:
                request_text = (
                    f"   ·   {self._request['mode']} attempt "
                    f"{self._request['attempt']}/{self._request['attempts']}"
                )
            lines.append(
                f"Target    {target_bar}  {self._target_name} "
                f"({self._target_index}/{self._target_total}){request_text}"
            )
        if self._request:
            elapsed = max(0.0, now - self._request["started"])
            timeout = max(0.1, self._request["timeout"])
            request_bar = paint(progress_bar(elapsed / timeout, bar_width), "yellow", color)
            lines.append(
                f"Request   {request_bar}  {elapsed:.1f}s / {timeout:.1f}s timeout"
            )
        elif self._idle:
            elapsed = max(0.0, now - self._idle["started"])
            seconds = max(0.1, self._idle["seconds"])
            idle_bar = paint(progress_bar(elapsed / seconds, bar_width), "yellow", color)
            lines.append(
                f"Idle      {idle_bar}  {min(elapsed, seconds):.1f}s / {seconds:.1f}s"
            )
        lines.append("")
        lines.append(
            f"Requests  {self._completed}/{self._total_requests} completed   ·   "
            f"{paint(str(self._verified) + ' verified', 'green', color)}   ·   "
            f"{paint(str(self._failed_requests) + ' failed', 'red' if self._failed_requests else 'gray', color)}   ·   "
            f"elapsed {self._elapsed()}"
        )
        lines.append("")
        remaining = None if max_height is None else max_height - len(lines)
        if remaining is None or remaining > 0:
            lines.extend(self._live_result_lines(max_lines=remaining))
        return lines

    def _draw_live_locked(self):
        width = max(20, self.width - 1)
        max_lines = max(1, self.height - 1) if self.height > 0 else None
        lines = [clip_ansi(line, width) for line in self._live_lines(max_height=max_lines)]
        if self.height > 0:
            lines = lines[: max(1, self.height - 1)]
        frame = HOME + "".join(CLEAR_LINE + line + "\n" for line in lines) + CLEAR_TO_END
        self._safe_write(frame)

    def _stop_ticker(self):
        self._stop.set()
        thread = self._thread
        if thread and thread.is_alive() and thread is not threading.current_thread():
            thread.join(timeout=1)
        self._thread = None

    def close(self):
        with self._lock:
            try:
                self._stop_ticker()
            except Exception:
                pass
            if self._started and self.tty and not self._closed:
                self._safe_write(SHOW_CURSOR)
            self._closed = True

    def fail(self, error, *, log_hint=None):
        with self._lock:
            try:
                self._stop_ticker()
            except Exception:
                pass
            self._failed = True
            self._closed = True
            if self.tty:
                self._safe_write(SHOW_CURSOR + CLEAR_SCREEN)
            label = paint(f"Benchmark failed: {error}", "red", self.color)
            text = label + "\n"
            if log_hint:
                text += f"Partial results and logs: {log_hint}\n"
            self._safe_write(text)

    def finish(self, result, *, results_path=None, report_path=None, output_dir=None):
        with self._lock:
            try:
                self._stop_ticker()
            except Exception:
                pass
            self._closed = True
            if self.tty:
                self._safe_write(SHOW_CURSOR + CLEAR_SCREEN)
            try:
                text = render_result_tables(result, color=self.color, max_width=self.width)
            except Exception:
                try:
                    text = report.render(result)
                except Exception:
                    text = "Benchmark completed."
            footer = []
            if results_path:
                footer.append(f"Numeric data: {results_path}")
            if report_path:
                footer.append(f"Markdown report: {report_path}")
            if output_dir:
                footer.append(f"Private run logs: {output_dir}")
            output = text + "\n"
            if footer:
                output += "\n" + "\n".join(footer) + "\n"
            self._safe_write(output)
