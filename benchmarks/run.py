"""Compare default /v1 request.get workflows using isolated Docker containers."""

import argparse
import hashlib
import json
import os
import platform
import re
import statistics
import subprocess
import sys
import tempfile
import time
import urllib.error
import urllib.request
from datetime import datetime, timezone
from html.parser import HTMLParser
from pathlib import Path
from urllib.parse import urlparse

try:
    import report
    import tui
except ImportError:  # pragma: no cover - package-style import
    from . import report, tui

HERE = Path(__file__).resolve().parent
# Multi-architecture OCI index digests: Docker resolves the native platform on amd64/arm64.
TRAWL_REFERENCE = "ghcr.io/germondai/trawl@sha256:75f2a84f57b366666cfa27b641927308312c8348f7b7531ca17cfe7c20e0f6d9"
FLARESOLVERR_REFERENCE = "ghcr.io/flaresolverr/flaresolverr@sha256:c80ae007ce2ccdcd217a12426e4f039ef763ff90738c808d38810c3e59323767"
BYPARR_REFERENCE = "ghcr.io/thephaseless/byparr@sha256:c66fa161187b8fa527bfad7eefa2647ea1c553f77df68cbffd6fe83366d1787b"
PRODUCT_ORDER = ["goandbypasscloudflare", "trawl", "flaresolverr", "byparr"]
PRODUCT_NAMES = {
    "goandbypasscloudflare": "GoAndBypassCloudflare",
    "trawl": "TRAWL economy",
    "flaresolverr": "FlareSolverr",
    "byparr": "Byparr",
}
WALL_TITLE = re.compile(
    r"<title>\s*(?:Just a moment|Attention Required|Access Denied|"
    r"Making sure you.{0,16}not a bot|Checking your browser|Security Check|Security \||DDoS-Guard)", re.I
)
OBSERVER_FIELDS = ["memory", "working", "anon", "processes", "threads", "fds", "pids"]


def docker(*args):
    try:
        return subprocess.check_output(["docker", *args], stderr=subprocess.STDOUT).decode().strip()
    except subprocess.CalledProcessError as error:
        output = (error.output or b"").decode(errors="replace").strip()
        detail = f": {output}" if output else ""
        raise RuntimeError(f"docker {' '.join(args)} failed{detail}") from error


def image_inspect(reference, dashboard=None):
    try:
        raw = docker("image", "inspect", reference)
    except RuntimeError:
        if dashboard:
            dashboard.stage(f"Pulling image: {reference}")
        docker("pull", reference)
        raw = docker("image", "inspect", reference)
    return json.loads(raw)[0]


def save(path, value):
    path.write_text(json.dumps(value, indent=2) + "\n")


def build_ours_image(reference, log_path):
    """Build the repository image without printing Docker's log to the terminal."""
    root = HERE.parent
    dockerfile = root / "Dockerfile"
    if not dockerfile.exists():
        raise RuntimeError(f"Dockerfile not found at {dockerfile}")
    with log_path.open("wb") as log:
        completed = subprocess.run(
            ["docker", "build", "-t", reference, "-f", str(dockerfile), str(root)],
            stdout=log, stderr=subprocess.STDOUT,
        )
    if completed.returncode != 0:
        tail = ""
        try:
            lines = log_path.read_text(errors="replace").splitlines()
            tail = "; last output: " + " | ".join(lines[-3:]) if lines else ""
        except OSError:
            pass
        raise RuntimeError(
            f"docker build failed (exit {completed.returncode}); see {log_path}{tail}"
        )


def publish_result(result, results_path, report_path):
    """Atomically publish the numeric dataset and regenerated Markdown report."""
    results_path.parent.mkdir(parents=True, exist_ok=True)
    temp_results = results_path.with_name(results_path.name + ".tmp")
    save(temp_results, result)
    temp_results.replace(results_path)
    report_path.parent.mkdir(parents=True, exist_ok=True)
    temp_report = report_path.with_name(report_path.name + ".tmp")
    temp_report.write_text(report.render(result))
    temp_report.replace(report_path)


def journal(path):
    if not path.exists():
        return []
    rows = []
    for line in path.read_text().splitlines():
        if not line.strip():
            continue
        try:
            rows.append(json.loads(line))
        except json.JSONDecodeError:
            # The observer appends while the collector reads; skip a partial tail.
            continue
    return rows


def request(base, payload=None, timeout=85):
    req = urllib.request.Request(
        base + ("/v1" if payload else "/"),
        json.dumps(payload).encode() if payload else None,
        {"Content-Type": "application/json"},
    )
    start = time.monotonic()
    try:
        with urllib.request.urlopen(req, timeout=timeout) as response:
            status, body = response.status, response.read()
    except urllib.error.HTTPError as error:
        status, body = error.code, error.read()
    try:
        data = json.loads(body)
    except (json.JSONDecodeError, UnicodeDecodeError):
        data = {}
    return status, data, round((time.monotonic() - start) * 1000)


def state(name):
    data = json.loads(docker("inspect", name))[0]
    return {"id": data["Id"], "startedAt": data["State"]["StartedAt"], "restarts": data["RestartCount"]}


def destination_matches(target, data):
    try:
        expected = urlparse(target["url"])
        actual = urlparse((data.get("solution") or {}).get("url", ""))
        paths = target.get("expectedPaths", [expected.path])
        return (actual.scheme == expected.scheme
                and actual.hostname == expected.hostname
                and actual.port == expected.port
                and actual.path.rstrip("/") in [path.rstrip("/") for path in paths])
    except ValueError:
        return False


def body_has_content(html):
    """Require a non-empty rendered body so head-only partial pages cannot pass."""
    match = re.search(r"<body\b[^>]*>([\s\S]*?)(?:</body>|$)", html, re.I)
    if not match:
        return False
    body = re.sub(r"<(?:script|style)\b[^>]*>[\s\S]*?</(?:script|style)>", "", match.group(1), flags=re.I)
    if re.search(r"<(?:img|svg|video|canvas|iframe|object|embed)\b", body, re.I):
        return True
    text = re.sub(r"<[^>]+>", " ", body)
    return bool(re.sub(r"\s+", "", text))


def verify(target, status, data):
    html = (data.get("solution") or {}).get("response") or ""
    visible = re.sub(r"<(?:script|style)\b[^>]*>[\s\S]*?</(?:script|style)>", "", html, flags=re.I)
    marker = bool(re.search(target["expected"], visible, re.I | re.S))
    wall = bool(WALL_TITLE.search(visible) or re.search(r'id=["\']challenge-form["\']|_cf_chl_opt', html, re.I))
    return (status == 200 and data.get("status") == "ok"
            and (data.get("solution") or {}).get("status") == 200
            and marker and not wall and body_has_content(html) and destination_matches(target, data))


class WidgetEvidence(HTMLParser):
    def __init__(self):
        super().__init__()
        self.fields = 0
        self.tokens = 0

    def handle_starttag(self, tag, attrs):
        attrs = dict(attrs)
        if tag == "input" and attrs.get("name") == "cf-turnstile-response":
            self.fields += 1
            self.tokens += len(attrs.get("value") or "") > 10


def widget_evidence(html):
    evidence = WidgetEvidence()
    evidence.feed(html)
    return {"turnstileFields": evidence.fields, "turnstileTokens": evidence.tokens}


def host_architecture():
    return {"x86_64": "amd64", "amd64": "amd64", "aarch64": "arm64", "arm64": "arm64"}.get(
        platform.machine(), platform.machine()
    )


def peak(samples, fields=OBSERVER_FIELDS):
    return {key: max(sample[key] for sample in samples) for key in fields}


def median_counts(samples):
    return {
        key: int(round(statistics.median(sample[key] for sample in samples)))
        for key in ["memory", "working", "processes", "threads", "fds", "pids"]
    }


def request_payload(target, product, timeout_ms, session=None):
    payload = {"cmd": "request.get", "url": target["url"], "maxTimeout": timeout_ms}
    if session:
        payload["session"] = session
    return payload


def measure(folder, base, target, product, round_number, mode, attempt, redis_folder,
            session=None, timeout_ms=60000, dashboard=None):
    before = journal(folder / "samples.jsonl")[-1]
    redis_before = journal(redis_folder / "samples.jsonl")[-1] if product == "trawl" else None
    if time.time() * 1000 - before["t"] > 1500:
        raise RuntimeError("Resource observer stopped")
    payload = request_payload(target, product, timeout_ms, session)
    if dashboard:
        dashboard.request_started(product, round_number, target, mode, attempt, 3, timeout_ms)
    start = time.time() * 1000
    host_load = list(os.getloadavg())
    transport = None
    try:
        status, data, elapsed = request(base, payload)
    except (OSError, TimeoutError) as error:
        status, data, elapsed = 0, {}, round(time.time() * 1000 - start)
        transport = type(error).__name__
    end = time.time() * 1000
    time.sleep(0.3)
    samples = journal(folder / "samples.jsonl")
    after = samples[-1]
    if end - after["t"] > 1500:
        raise RuntimeError("Resource observer stopped")
    window = [s for s in samples if start - 250 <= s["t"] <= end + 300]
    row = {
        "product": product, "round": round_number, "mode": mode,
        "site": target["id"], "attempt": attempt, "clientMs": elapsed,
        "apiStatus": status, "verified": verify(target, status, data),
        "destinationVerified": destination_matches(target, data),
        "widgets": widget_evidence((data.get("solution") or {}).get("response") or ""),
        "cpuSeconds": round(after["cpu"] - before["cpu"], 6),
        "oomKills": after["oomKills"] - before["oomKills"],
        "peak": peak(window),
        "transportError": transport,
        "hostLoadBefore": host_load,
        "hostLoadAfter": list(os.getloadavg()),
    }
    if product == "trawl":
        redis_samples = journal(redis_folder / "samples.jsonl")
        redis_after = redis_samples[-1]
        redis_window = [s for s in redis_samples if start - 250 <= s["t"] <= end + 300]
        row["redisCpuSeconds"] = round(redis_after["cpu"] - redis_before["cpu"], 6)
        row["redisPeakMemory"] = max(s["memory"] for s in redis_window)
        row["redisPeakWorking"] = max(s["working"] for s in redis_window)
    # Never export response bodies, cookies, tokens or provider error messages.
    if dashboard:
        dashboard.request_finished(row)
    if row["oomKills"] or row["peak"]["memory"] > 4 * 1024**3:
        raise RuntimeError("Stopping the benchmark after OOM or excessive memory usage")
    return row


def measure_idle(folder, redis_folder, product, round_number, seconds, dashboard=None):
    samples = journal(folder / "samples.jsonl")
    if not samples:
        raise RuntimeError("Observer has no samples before idle measurement")
    if time.time() * 1000 - samples[-1]["t"] > 1500:
        raise RuntimeError("Resource observer stopped before idle measurement")
    if dashboard:
        dashboard.stage(f"Warming idle observer for {PRODUCT_NAMES.get(product, product)}",
                        product=product, round_number=round_number)
    time.sleep(2)
    before = journal(folder / "samples.jsonl")[-1]
    if time.time() * 1000 - before["t"] > 1500:
        raise RuntimeError("Resource observer stopped before idle measurement")
    redis_before = None
    if product == "trawl":
        redis_samples = journal(redis_folder / "samples.jsonl")
        redis_before = redis_samples[-1]
        if time.time() * 1000 - redis_before["t"] > 1500:
            raise RuntimeError("Redis observer stopped before idle measurement")
    host_load = list(os.getloadavg())
    if dashboard:
        dashboard.idle_started(product, round_number, seconds)
    start = time.time() * 1000
    time.sleep(seconds)
    end = time.time() * 1000
    time.sleep(0.3)
    samples = journal(folder / "samples.jsonl")
    after = samples[-1]
    if end - after["t"] > 1500:
        raise RuntimeError("Resource observer stopped during idle measurement")
    window = [s for s in samples if start - 250 <= s["t"] <= end + 300]
    if len(window) < 2:
        raise RuntimeError("Not enough idle samples")
    first, last = window[0], window[-1]
    elapsed = (last["t"] - first["t"]) / 1000
    if elapsed <= 0:
        raise RuntimeError("Invalid idle sampling window")
    cpu_seconds = last["cpu"] - first["cpu"]
    idle = {
        "product": product, "round": round_number,
        "seconds": round((end - start) / 1000, 3),
        "elapsedSeconds": round(elapsed, 3),
        "samples": len(window),
        "cpuSeconds": round(cpu_seconds, 6),
        "cpuPercent": round(cpu_seconds / elapsed * 100, 3),
        "oomKills": last["oomKills"] - first["oomKills"],
        "peak": peak(window),
        "median": median_counts(window),
        "hostLoadBefore": host_load,
        "hostLoadAfter": list(os.getloadavg()),
    }
    if product == "trawl":
        redis_samples = journal(redis_folder / "samples.jsonl")
        redis_after = redis_samples[-1]
        redis_window = [s for s in redis_samples if start - 250 <= s["t"] <= end + 300]
        if len(redis_window) < 2:
            raise RuntimeError("Not enough Redis idle samples")
        rfirst, rlast = redis_window[0], redis_window[-1]
        relapsed = (rlast["t"] - rfirst["t"]) / 1000
        rcpu = rlast["cpu"] - rfirst["cpu"]
        idle["redisCpuSeconds"] = round(rcpu, 6)
        idle["redisCpuPercent"] = round(rcpu / relapsed * 100, 3)
        idle["redisPeakMemory"] = max(s["memory"] for s in redis_window)
        idle["redisPeakWorking"] = max(s["working"] for s in redis_window)
        idle["redisMedianMemory"] = int(round(statistics.median(s["memory"] for s in redis_window)))
    if dashboard:
        dashboard.idle_finished(idle)
    if idle["oomKills"] or idle["peak"]["memory"] > 4 * 1024**3:
        raise RuntimeError("Stopping the benchmark after OOM or excessive memory usage")
    return idle


def container_env(product, redis):
    env = {"LOG_LEVEL": "info"}
    if product == "goandbypasscloudflare":
        env.update({
            "PORT": "8191",
            "CF_BROWSERS": "1",
            "CF_CACHE_ENABLED": "true",
            "CF_HEADLESS": "true",
            "CF_LOG_LEVEL": "info",
        })
    elif product == "trawl":
        env.update({
            "SESSION_CACHE_DRIVER": "redis",
            "REDIS_URL": f"redis://{redis}:6379",
            "BROWSER_POOL_SIZE": "1",
            "BROWSER_HEADFUL_POOL_SIZE": "0",
            "BROWSER_BLOCK_ADS": "false",
            "BROWSER_MAX_CONTENT_PROCESSES": "1",
            "BROWSER_HARDWARE_CONCURRENCY": "4",
            "MCP_ENABLED": "true",
            "METRICS_DASHBOARD_ENABLED": "true",
            "METRICS_DB_PATH": "/tmp/benchmark.sqlite",
        })
    return env


def clear_cache(product, base, redis):
    if product == "goandbypasscloudflare":
        req = urllib.request.Request(base + "/cache/clear", b"", method="POST")
        try:
            with urllib.request.urlopen(req, timeout=15) as response:
                if response.status != 200:
                    raise RuntimeError("GoAndBypassCloudflare cache clear failed")
        except urllib.error.HTTPError as error:
            raise RuntimeError(f"GoAndBypassCloudflare cache clear failed: {error.code}") from error
    elif product == "trawl":
        docker("exec", redis, "redis-cli", "FLUSHDB")


def wait_for_product(product, base):
    for _ in range(180):
        try:
            status, _, _ = request(base, timeout=2)
            if status == 200:
                break
        except (OSError, TimeoutError):
            pass
        time.sleep(0.5)
    else:
        raise RuntimeError(product + " did not become ready")
    if product == "goandbypasscloudflare":
        for _ in range(180):
            try:
                with urllib.request.urlopen(base + "/browsers", timeout=5) as response:
                    pool = json.load(response)
                    if pool.get("available", 0) >= 1 and pool.get("busy", 0) == 0:
                        break
            except (OSError, TimeoutError, json.JSONDecodeError):
                pass
            time.sleep(0.5)
        else:
            raise RuntimeError("GoAndBypassCloudflare browser did not become ready")
    elif product == "trawl":
        for _ in range(180):
            try:
                with urllib.request.urlopen(base + "/health", timeout=5) as response:
                    if json.load(response).get("pool", {}).get("available") == 1:
                        break
            except (OSError, TimeoutError, json.JSONDecodeError):
                pass
            time.sleep(0.5)
        else:
            raise RuntimeError("TRAWL browser did not become ready")


def start_observer(name, target_name, folder, image):
    observer = name + "-obs"
    docker("run", "-d", "--name", observer, "--pid", "container:" + target_name,
           "--cap-add", "SYS_PTRACE", "--memory", "256m", "--entrypoint", "bun",
           "-v", str(folder) + ":/bench", "-v", str(HERE / "observer.ts") + ":/observer.ts:ro",
           image, "/observer.ts")
    for _ in range(20):
        if journal(folder / "samples.jsonl"):
            return observer
        time.sleep(0.25)
    raise RuntimeError("Observer did not start")


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--ours-image", default=None,
                        help="GoAndBypassCloudflare image (default: build goandbypasscloudflare:benchmark)")
    parser.add_argument("--trawl-image", default=TRAWL_REFERENCE,
                        help="TRAWL image (also used as the Bun observer carrier)")
    parser.add_argument("--flaresolverr-image", default=FLARESOLVERR_REFERENCE)
    parser.add_argument("--byparr-image", default=BYPARR_REFERENCE)
    build_group = parser.add_mutually_exclusive_group()
    build_group.add_argument("--build", dest="build", action="store_true", default=None,
                             help="Build the local GoAndBypassCloudflare image before running")
    build_group.add_argument("--no-build", dest="build", action="store_false",
                             help="Use --ours-image as-is without building it")
    parser.add_argument("--output", type=Path, default=None,
                        help="New private output directory (default: timestamped temp directory)")
    parser.add_argument("--results", type=Path, default=HERE / "results" / "latest.json",
                        help="Published numeric dataset path")
    parser.add_argument("--report", type=Path, default=HERE / "RESULTS.md",
                        help="Published Markdown report path")
    parser.add_argument("--no-publish", action="store_true",
                        help="Keep dataset and report only in the private output directory")
    parser.add_argument("--rounds", type=int, default=2)
    parser.add_argument("--targets", type=Path, default=HERE / "targets.json")
    parser.add_argument("--products", nargs="+", choices=PRODUCT_ORDER, default=PRODUCT_ORDER)
    parser.add_argument("--session-products", nargs="*", choices=PRODUCT_ORDER,
                        default=["goandbypasscloudflare", "trawl", "flaresolverr"])
    parser.add_argument("--timeout-ms", type=int, default=30000)
    parser.add_argument("--idle-seconds", type=int, default=10)
    parser.add_argument("--dns", default="1.1.1.1",
                        help="DNS server for benchmark application containers; empty uses Docker default")
    args = parser.parse_args()
    if args.rounds < 1:
        parser.error("--rounds must be positive")
    if args.timeout_ms < 1000 or args.timeout_ms > 60000:
        parser.error("--timeout-ms must be between 1000 and 60000")
    if args.idle_seconds < 1:
        parser.error("--idle-seconds must be positive")
    selected_products = [product for product in PRODUCT_ORDER if product in args.products]
    session_products = [product for product in selected_products if product in args.session_products]
    ours_image = args.ours_image or "goandbypasscloudflare:benchmark"
    build_ours = args.build if args.build is not None else args.ours_image is None
    if args.output is None:
        root = Path(tempfile.mkdtemp(prefix="gabcf-benchmark-"))
    else:
        root = args.output.resolve()
        root.mkdir(parents=True, exist_ok=False)
    targets = json.loads(args.targets.read_text())
    total_requests = 0
    for _ in range(args.rounds):
        for product in selected_products:
            total_requests += len(targets) * 3
            if product in session_products:
                total_requests += len(targets[:2]) * 3
    dashboard = tui.Dashboard()
    dashboard.configure(
        rounds=args.rounds,
        products=[(product, PRODUCT_NAMES[product]) for product in selected_products],
        sites=targets,
        session_products=session_products,
        total_requests=total_requests,
    )
    dashboard.start()
    stamp = datetime.now(timezone.utc).strftime("%Y%m%d%H%M%S")
    prefix = "cfb-bench-" + stamp
    redis = prefix + "-redis"
    owned = []
    rows = []
    idle_rows = []
    live = {}
    native_arch = host_architecture()
    result = {
        "method": {
            "date": datetime.now(timezone.utc).strftime("%Y-%m-%d"),
            "host": f"{platform.system()} {platform.machine()} / Docker",
            "platform": f"linux/{native_arch}",
            "endpoint": "/v1", "maxTimeoutMs": args.timeout_ms, "rounds": args.rounds,
            "requestsPerSitePerRound": 3, "memoryLimit": None, "shmMiB": 1024,
            "cpuQuota": None, "samplingMs": 250, "idleSeconds": args.idle_seconds,
            "dns": args.dns or None,
            "goandbypasscloudflareProfile": {
                "pool": 1, "headless": True, "cache": True, "browser": "bundled Camoufox",
                "idleSuspend": True,
            },
            "trawlProfile": {"pool": 1, "headful": 0, "blockAds": False,
                             "contentProcesses": 1, "hardwareConcurrency": 4, "cache": "Redis"},
            "flaresolverrProfile": "published defaults",
            "byparrProfile": "published defaults",
            "cache": "GoAndBypassCloudflare POST /cache/clear and TRAWL Redis FLUSHDB before each site; "
                     "FlareSolverr and Byparr reuse a fresh container per round",
            "cpuAndMemoryScope": "Application container; TRAWL Redis costs are also recorded separately "
                                 "and included in TRAWL totals",
            "idle": "Sampled after container readiness and browser pool warm-up, before target traffic",
            "sessions": {"products": session_products, "sites": [site["id"] for site in targets[:2]]},
            "sources": {name: hashlib.sha256((HERE / name).read_bytes()).hexdigest()
                        for name in ["run.py", "observer.ts", "report.py", "tui.py"]},
            "targetFileSha256": hashlib.sha256(args.targets.read_bytes()).hexdigest(),
        },
        "products": {}, "sites": targets, "requests": rows, "idle": idle_rows,
    }
    try:
        if build_ours:
            dashboard.stage(f"Building {ours_image} image")
            build_ours_image(ours_image, root / "build.log")
        live = {identifier: state(identifier) for identifier in docker("ps", "-q").split()}
        image_refs = {
            "goandbypasscloudflare": ours_image,
            "trawl": args.trawl_image,
            "flaresolverr": args.flaresolverr_image,
            "byparr": args.byparr_image,
        }
        # The TRAWL image carries Bun for the observer sidecar even if TRAWL is not selected.
        inspect_refs = [args.trawl_image]
        for product in selected_products:
            if image_refs[product] not in inspect_refs:
                inspect_refs.append(image_refs[product])
        inspected = {}
        for reference in inspect_refs:
            dashboard.stage(f"Inspecting image: {reference}")
            info = image_inspect(reference, dashboard=dashboard)
            inspected[reference] = info
            if info["Architecture"] != native_arch:
                raise RuntimeError(
                    f"Native {native_arch} images are required; {reference} is {info['Architecture']}. "
                    "Use a multi-architecture image reference/digest or pass a native image override."
                )
        for product in selected_products:
            reference = image_refs[product]
            info = inspected[reference]
            result["products"][product] = {
                "name": PRODUCT_NAMES[product],
                "imageId": info["Id"], "reference": reference,
                "imageBytes": info["Size"], "architecture": info["Architecture"],
            }
        dashboard.stage("Starting isolated Docker network and Redis")
        docker("network", "create", prefix)
        owned.append(("network", prefix))
        docker("run", "-d", "--name", redis, "--network", prefix, "redis:8")
        owned.append(("container", redis))
        for _ in range(30):
            try:
                if docker("exec", redis, "redis-cli", "ping") == "PONG":
                    break
            except RuntimeError:
                pass
            time.sleep(0.2)
        else:
            raise RuntimeError("Redis did not become ready")
        redis_folder = root / "redis"
        redis_folder.mkdir()
        dashboard.stage("Starting Redis resource observer")
        redis_observer = start_observer(redis + "-sidecar", redis, redis_folder, args.trawl_image)
        # start_observer names the sidecar "<name>-obs"; record and clean the actual container.
        owned.append(("container", redis_observer))
        for round_number in range(1, args.rounds + 1):
            order = selected_products if round_number % 2 else list(reversed(selected_products))
            for product in order:
                name_display = PRODUCT_NAMES[product]
                dashboard.set_product(product, round_number)
                dashboard.stage(f"Starting {name_display} container")
                folder = root / f"{round_number}-{product}"
                folder.mkdir()
                name = f"{prefix}-{round_number}-{product}"
                env = container_env(product, redis)
                command = ["run", "-d", "--name", name, "--network", prefix,
                           "--shm-size", "1g", "-p", "127.0.0.1::8191"]
                if args.dns:
                    command += ["--dns", args.dns]
                for key, value in env.items():
                    command += ["-e", key + "=" + value]
                command += [image_refs[product]]
                docker(*command)
                owned.append(("container", name))
                info = json.loads(docker("inspect", name))[0]
                if info["HostConfig"]["Memory"] != 0 or info["HostConfig"]["ShmSize"] != 1024**3:
                    raise RuntimeError("Container resource settings differ from the benchmark plan")
                base = "http://127.0.0.1:" + info["NetworkSettings"]["Ports"]["8191/tcp"][0]["HostPort"]
                dashboard.stage(f"Waiting for {name_display} browser pool to become ready")
                wait_for_product(product, base)
                dashboard.stage(f"Starting {name_display} resource observer")
                observer = start_observer(name, name, folder, args.trawl_image)
                owned.append(("container", observer))
                idle_rows.append(measure_idle(folder, redis_folder, product, round_number,
                                              args.idle_seconds, dashboard=dashboard))
                save(root / "results.json", result)
                for target_index, target in enumerate(targets, 1):
                    dashboard.set_target(target, target_index, len(targets))
                    dashboard.stage(f"Clearing cache before {target.get('name', target['id'])}")
                    clear_cache(product, base, redis)
                    for attempt in [1, 2, 3]:
                        rows.append(measure(folder, base, target, product, round_number, "default", attempt,
                                            redis_folder, timeout_ms=args.timeout_ms, dashboard=dashboard))
                        save(root / "results.json", result)
                if product in session_products:
                    session_targets = targets[:2]
                    for target_index, target in enumerate(session_targets, 1):
                        dashboard.set_target(target, target_index, len(session_targets))
                        session = "benchmark-" + target["id"]
                        dashboard.stage(f"Creating session on {target.get('name', target['id'])}")
                        status, data, setup = request(base, {"cmd": "sessions.create", "session": session})
                        if status != 200 or data.get("status") != "ok":
                            raise RuntimeError(product + " session creation failed")
                        result.setdefault("sessionSetupMs", []).append({
                            "product": product, "round": round_number,
                            "site": target["id"], "ms": setup,
                        })
                        try:
                            for attempt in [1, 2, 3]:
                                rows.append(measure(folder, base, target, product, round_number, "session", attempt,
                                                    redis_folder, session, args.timeout_ms, dashboard=dashboard))
                                save(root / "results.json", result)
                        finally:
                            dashboard.stage(f"Destroying session on {target.get('name', target['id'])}")
                            request(base, {"cmd": "sessions.destroy", "session": session})
                dashboard.stage(f"Stopping {name_display} container")
                (folder / "runtime.log").write_text(docker("logs", name))
                docker("rm", "-f", observer)
                owned.remove(("container", observer))
                docker("rm", "-f", name)
                owned.remove(("container", name))
        dashboard.stage("Finalizing benchmark results")
        result["completed"] = True
    except Exception as error:
        dashboard.fail(error, log_hint=f"{root / 'results.json'} (private run logs: {root})")
        raise
    finally:
        for kind, name in reversed(owned):
            subprocess.run(["docker", "rm", "-f", name] if kind == "container" else
                           ["docker", "network", "rm", name], capture_output=True)
        result["liveServicesUnchanged"] = all(state(name) == previous for name, previous in live.items())
        save(root / "results.json", result)
        dashboard.close()
    if not args.no_publish:
        try:
            publish_result(result, args.results, args.report)
        except Exception as error:
            dashboard.fail(error, log_hint=f"{root / 'results.json'} (private run logs: {root})")
            raise
        results_path, report_path = args.results, args.report
    else:
        report_path = root / "RESULTS.md"
        report_path.write_text(report.render(result))
        results_path = root / "results.json"
    try:
        dashboard.finish(
            result,
            results_path=results_path,
            report_path=report_path,
            output_dir=root,
        )
    except Exception as error:  # Results and report are already written; display failures must not fail the run.
        try:
            print(
                f"Benchmark completed. Report: {report_path}. "
                f"Private run logs: {root}. Terminal display failed: {error}",
                file=sys.stderr,
            )
        except Exception:
            pass


if __name__ == "__main__":
    main()
