"""Compare default /v1 request.get workflows using isolated Docker containers."""

import argparse
import hashlib
import json
import os
import platform
import re
import statistics
import subprocess
import time
import urllib.error
import urllib.request
from datetime import datetime, timezone
from html.parser import HTMLParser
from pathlib import Path
from urllib.parse import urlparse

HERE = Path(__file__).resolve().parent
# Multi-architecture OCI index digests: Docker resolves the native platform on amd64/arm64.
TRAWL_REFERENCE = "ghcr.io/germondai/trawl@sha256:75f2a84f57b366666cfa27b641927308312c8348f7b7531ca17cfe7c20e0f6d9"
FLARESOLVERR_REFERENCE = "ghcr.io/flaresolverr/flaresolverr@sha256:c80ae007ce2ccdcd217a12426e4f039ef763ff90738c808d38810c3e59323767"
BYPARR_REFERENCE = "ghcr.io/thephaseless/byparr@sha256:01a46a2865d9a6db5eb8ead04ec0dd33b8fbe233e8565ae70b50d4cc0af4cfb0"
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


def image_inspect(reference):
    try:
        raw = docker("image", "inspect", reference)
    except RuntimeError:
        print(json.dumps({"pulling": reference}), flush=True)
        docker("pull", reference)
        raw = docker("image", "inspect", reference)
    return json.loads(raw)[0]


def save(path, value):
    path.write_text(json.dumps(value, indent=2) + "\n")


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


def verify(target, status, data):
    html = (data.get("solution") or {}).get("response") or ""
    visible = re.sub(r"<(?:script|style)\b[^>]*>[\s\S]*?</(?:script|style)>", "", html, flags=re.I)
    marker = bool(re.search(target["expected"], visible, re.I | re.S))
    wall = bool(WALL_TITLE.search(visible) or re.search(r'id=["\']challenge-form["\']|_cf_chl_opt', html, re.I))
    return (status == 200 and data.get("status") == "ok"
            and (data.get("solution") or {}).get("status") == 200
            and marker and not wall and destination_matches(target, data))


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


def measure(folder, base, target, product, round_number, mode, attempt, redis_folder,
            session=None, timeout_ms=60000):
    before = journal(folder / "samples.jsonl")[-1]
    redis_before = journal(redis_folder / "samples.jsonl")[-1] if product == "trawl" else None
    if time.time() * 1000 - before["t"] > 1500:
        raise RuntimeError("Resource observer stopped")
    payload = {"cmd": "request.get", "url": target["url"], "maxTimeout": timeout_ms}
    if session:
        payload["session"] = session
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
    print(json.dumps(row), flush=True)
    if row["oomKills"] or row["peak"]["memory"] > 4 * 1024**3:
        raise RuntimeError("Stopping the benchmark after OOM or excessive memory usage")
    return row


def measure_idle(folder, redis_folder, product, round_number, seconds):
    samples = journal(folder / "samples.jsonl")
    if not samples:
        raise RuntimeError("Observer has no samples before idle measurement")
    if time.time() * 1000 - samples[-1]["t"] > 1500:
        raise RuntimeError("Resource observer stopped before idle measurement")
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
    print(json.dumps(idle), flush=True)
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
    parser.add_argument("--ours-image", default="goandbypasscloudflare:benchmark",
                        help="Locally built GoAndBypassCloudflare image")
    parser.add_argument("--trawl-image", default=TRAWL_REFERENCE,
                        help="TRAWL image (also used as the Bun observer carrier)")
    parser.add_argument("--flaresolverr-image", default=FLARESOLVERR_REFERENCE)
    parser.add_argument("--byparr-image", default=BYPARR_REFERENCE)
    parser.add_argument("--output", required=True, type=Path, help="New private output directory")
    parser.add_argument("--rounds", type=int, default=2)
    parser.add_argument("--targets", type=Path, default=HERE / "targets.json")
    parser.add_argument("--products", nargs="+", choices=PRODUCT_ORDER, default=PRODUCT_ORDER)
    parser.add_argument("--session-products", nargs="*", choices=PRODUCT_ORDER, default=["flaresolverr"])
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
    root = args.output.resolve()
    root.mkdir(parents=True, exist_ok=False)
    targets = json.loads(args.targets.read_text())
    stamp = datetime.now(timezone.utc).strftime("%Y%m%d%H%M%S")
    prefix = "cfb-bench-" + stamp
    redis = prefix + "-redis"
    owned = []
    rows = []
    idle_rows = []
    live = {identifier: state(identifier) for identifier in docker("ps", "-q").split()}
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
                        for name in ["run.py", "observer.ts", "report.py"]},
            "targetFileSha256": hashlib.sha256(args.targets.read_bytes()).hexdigest(),
        },
        "products": {}, "sites": targets, "requests": rows, "idle": idle_rows,
    }
    try:
        image_refs = {
            "goandbypasscloudflare": args.ours_image,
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
            info = image_inspect(reference)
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
        redis_observer = start_observer(redis + "-sidecar", redis, redis_folder, args.trawl_image)
        # start_observer names the sidecar "<name>-obs"; record and clean the actual container.
        owned.append(("container", redis_observer))
        for round_number in range(1, args.rounds + 1):
            order = selected_products if round_number % 2 else list(reversed(selected_products))
            for product in order:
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
                wait_for_product(product, base)
                observer = start_observer(name, name, folder, args.trawl_image)
                owned.append(("container", observer))
                print(json.dumps({"started": product, "round": round_number,
                                  "loadAverage": os.getloadavg()}), flush=True)
                idle_rows.append(measure_idle(folder, redis_folder, product, round_number, args.idle_seconds))
                save(root / "results.json", result)
                for target in targets:
                    clear_cache(product, base, redis)
                    for attempt in [1, 2, 3]:
                        rows.append(measure(folder, base, target, product, round_number, "default", attempt,
                                            redis_folder, timeout_ms=args.timeout_ms))
                        save(root / "results.json", result)
                if product in session_products:
                    for target in targets[:2]:
                        session = "benchmark-" + target["id"]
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
                                                    redis_folder, session, args.timeout_ms))
                                save(root / "results.json", result)
                        finally:
                            request(base, {"cmd": "sessions.destroy", "session": session})
                (folder / "runtime.log").write_text(docker("logs", name))
                docker("rm", "-f", observer)
                owned.remove(("container", observer))
                docker("rm", "-f", name)
                owned.remove(("container", name))
        result["completed"] = True
    finally:
        for kind, name in reversed(owned):
            subprocess.run(["docker", "rm", "-f", name] if kind == "container" else
                           ["docker", "network", "rm", name], capture_output=True)
        result["liveServicesUnchanged"] = all(state(name) == previous for name, previous in live.items())
        save(root / "results.json", result)


if __name__ == "__main__":
    main()
