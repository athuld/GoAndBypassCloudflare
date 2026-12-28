import io
import json
import unittest
from pathlib import Path
from tempfile import TemporaryDirectory
from types import SimpleNamespace
from unittest.mock import patch

import report
import tui
from run import (build_ours_image, host_architecture, image_inspect, main,
                 publish_result, request_payload, verify)


def fixture_result():
    products = {
        "goandbypasscloudflare": {"name": "GoAndBypassCloudflare", "imageId": "sha256:ours",
                                  "reference": "ours:test", "imageBytes": 1, "architecture": "amd64"},
        "trawl": {"name": "TRAWL economy", "imageId": "sha256:trawl",
                  "reference": "trawl:test", "imageBytes": 1, "architecture": "amd64"},
    }
    requests = []
    for product in products:
        for round_number in [1, 2]:
            for attempt in [1, 2, 3]:
                requests.append({
                    "product": product, "round": round_number, "mode": "default",
                    "site": "example", "attempt": attempt,
                    "clientMs": 1000 * attempt, "apiStatus": 200, "verified": True,
                    "destinationVerified": True, "cpuSeconds": 0.25,
                    "oomKills": 0, "peak": {"memory": 2 * 1024**2, "working": 1024**2,
                                             "anon": 0, "processes": 2, "threads": 4,
                                             "fds": 8, "pids": 4},
                })
    return {
        "method": {"date": "2026-01-01", "idleSeconds": 10, "platform": "linux/amd64",
                   "rounds": 2, "maxTimeoutMs": 30000},
        "products": products,
        "sites": [{"id": "example", "name": "example.test", "url": "https://example.test/"}],
        "requests": requests,
        "idle": [{
            "product": product, "round": 1, "seconds": 10, "elapsedSeconds": 10,
            "cpuSeconds": 0.01, "oomKills": 0,
            "peak": {"memory": 1024**2, "working": 1024**2},
            "median": {"memory": 1024**2, "working": 1024**2,
                       "processes": 2, "threads": 4, "fds": 8, "pids": 4},
        } for product in products],
    }


class ContentVerification(unittest.TestCase):
    target = {
        "url": "https://example.test/catalog/item",
        "expected": "<title>Catalog item</title>",
        "expectedPaths": ["/catalog/item"],
    }

    def response(self, url="https://example.test/catalog/item", html=None):
        return {"status": "ok", "solution": {
            "status": 200, "url": url,
            "response": html or "<html><title>Catalog item</title><body>Product details</body></html>",
        }}

    def test_content_at_intended_destination(self):
        self.assertTrue(verify(self.target, 200, self.response()))

    def test_unrelated_destination_with_matching_content(self):
        for url in ["https://example.test/landing", "https://other.test/catalog/item", ""]:
            with self.subTest(url=url):
                self.assertFalse(verify(self.target, 200, self.response(url)))

    def test_documented_redirect(self):
        target = {**self.target, "expectedPaths": ["/catalog/item", "/catalog"]}
        self.assertTrue(verify(target, 200, self.response("https://example.test/catalog")))

    def test_matching_brand_on_a_wall_is_not_success(self):
        html = '<title>Catalog item</title><form id="challenge-form">Checking your browser</form>'
        self.assertFalse(verify(self.target, 200, self.response(html=html)))

    def test_head_only_response_is_not_success(self):
        html = "<html><head><title>Catalog item</title></head></html>"
        self.assertFalse(verify(self.target, 200, self.response(html=html)))

    def test_empty_or_script_only_body_is_not_success(self):
        for body in ["   ", "<script>window.loaded = true</script>"]:
            with self.subTest(body=body):
                html = f"<html><head><title>Catalog item</title></head><body>{body}</body></html>"
                self.assertFalse(verify(self.target, 200, self.response(html=html)))

    def test_body_media_without_text_is_success(self):
        html = '<html><head><title>Catalog item</title></head><body><img src="/item.png"></body></html>'
        self.assertTrue(verify(self.target, 200, self.response(html=html)))

    def test_all_products_receive_same_flaresolverr_payload(self):
        expected = {"cmd": "request.get", "url": self.target["url"], "maxTimeout": 30000}
        for product in ["goandbypasscloudflare", "trawl", "flaresolverr", "byparr"]:
            with self.subTest(product=product):
                payload = request_payload(self.target, product, 30000)
                self.assertEqual(payload, expected)
                self.assertNotIn("max_timeout", payload)
        self.assertEqual(
            request_payload(self.target, "byparr", 30000, session="named"),
            {**expected, "session": "named"},
        )

    def test_selected_product_does_not_require_unselected_competitor_images(self):
        inspected = []

        def docker(*args):
            if args[:2] == ("image", "inspect"):
                inspected.append(args[2])
                if args[2] not in ("fixture:trawl", "fixture:ours"):
                    raise AssertionError("Unselected competitor image was inspected")
                return json.dumps([{"Id": "fixture", "Size": 1, "Architecture": host_architecture()}])
            if args[0] == "run":
                raise RuntimeError("Stop before starting Redis")
            return ""

        with TemporaryDirectory() as folder:
            targets = Path(folder) / "targets.json"
            targets.write_text("[]")
            argv = ["run.py", "--ours-image", "fixture:ours", "--trawl-image", "fixture:trawl",
                    "--output", str(Path(folder) / "output"), "--targets", str(targets),
                    "--products", "goandbypasscloudflare", "--session-products"]
            with patch("sys.argv", argv), patch("run.docker", side_effect=docker), \
                    patch("run.subprocess.run") as run, \
                    patch("sys.stdout", io.StringIO()):
                run.return_value.returncode = 1
                with self.assertRaisesRegex(RuntimeError, "Stop before starting Redis"):
                    main()
            self.assertEqual(inspected, ["fixture:trawl", "fixture:ours"])


class ImageHandling(unittest.TestCase):
    def test_missing_image_is_pulled_then_inspected(self):
        calls = []

        def docker(*args):
            calls.append(args)
            if args == ("image", "inspect", "fixture:image") and ("pull", "fixture:image") not in calls:
                raise RuntimeError("docker image inspect fixture:image failed: No such image")
            if args == ("pull", "fixture:image"):
                return "pulled"
            return json.dumps([{"Id": "fixture", "Size": 1, "Architecture": host_architecture()}])

        with patch("run.docker", side_effect=docker):
            info = image_inspect("fixture:image")
        self.assertEqual(info["Architecture"], host_architecture())
        self.assertEqual(calls, [("image", "inspect", "fixture:image"),
                                 ("pull", "fixture:image"),
                                 ("image", "inspect", "fixture:image")])

    def test_build_helper_captures_docker_output_and_reports_failure(self):
        with TemporaryDirectory() as folder:
            log_path = Path(folder) / "build.log"

            def successful(cmd, **kwargs):
                self.assertEqual(cmd[:3], ["docker", "build", "-t"])
                self.assertEqual(cmd[3], "fixture:ours")
                self.assertIn("-f", cmd)
                kwargs["stdout"].write(b"Step 1/1 : FROM scratch\nSuccessfully built fixture\n")
                return SimpleNamespace(returncode=0)

            with patch("run.subprocess.run", side_effect=successful):
                build_ours_image("fixture:ours", log_path)
            self.assertIn("Successfully built fixture", log_path.read_text())

            def failed(cmd, **kwargs):
                kwargs["stdout"].write(b"line one\nstep two failed\n")
                return SimpleNamespace(returncode=7)

            failed_log = Path(folder) / "failed.log"
            with patch("run.subprocess.run", side_effect=failed):
                with self.assertRaisesRegex(RuntimeError, r"docker build failed.*step two failed"):
                    build_ours_image("fixture:ours", failed_log)


class ReportRendering(unittest.TestCase):
    def test_report_contains_timings_resources_and_idle(self):
        rendered = report.render(fixture_result())
        for heading in ["## Per-site timings", "## Default workload resources",
                        "## Idle resources", "## Image identities"]:
            self.assertIn(heading, rendered)
        self.assertIn("Matched CPU covers 6 identical", rendered)
        self.assertIn("GoAndBypassCloudflare", rendered)
        self.assertIn("TRAWL economy", rendered)
        self.assertIn("Idle CPU", rendered)

    def test_terminal_tables_show_summary_without_raw_json(self):
        rendered = tui.render_result_tables(fixture_result(), color=False, max_width=120)
        for text in ["Overview", "Per-site timings", "Idle resources",
                     "GoAndBypassCloudflare", "TRAWL economy", "6/6", "┌", "┘"]:
            self.assertIn(text, rendered)
        self.assertNotIn('"clientMs"', rendered)
        self.assertNotIn('"product"', rendered)

    def test_ansi_clipping_preserves_sequences_and_width(self):
        colored = tui.paint("Inspecting image: " + "x" * 200, "cyan", True)
        clipped = tui.clip_ansi(colored, 40)
        self.assertLessEqual(tui.visible_width(clipped), 40)
        self.assertTrue(clipped.startswith(tui.ANSI["cyan"]))
        self.assertTrue(clipped.endswith(tui.ANSI["reset"]))


class TerminalDashboard(unittest.TestCase):
    def test_tty_progress_shows_service_round_target_and_result_table(self):
        stream = io.StringIO()
        dashboard = tui.Dashboard(stream=stream, tty=True, color=False, width=120, ticker=False)
        fixture = fixture_result()
        dashboard.configure(
            rounds=2,
            products=[("goandbypasscloudflare", "GoAndBypassCloudflare"),
                      ("trawl", "TRAWL economy")],
            sites=fixture["sites"], session_products=["goandbypasscloudflare"], total_requests=12,
        )
        dashboard.start()
        dashboard.set_product("goandbypasscloudflare", 1)
        dashboard.set_target(fixture["sites"][0], 1, 1)
        dashboard.request_started("goandbypasscloudflare", 1, fixture["sites"][0],
                                  "default", 1, 3, 30000)
        live = stream.getvalue()
        for text in ["GoAndBypassCloudflare", "round 1/2",
                     "example.test (1/1)", "default attempt 1/3", "timeout", "█", "░"]:
            self.assertIn(text, live)
        self.assertIn(tui.CLEAR_LINE, live)
        self.assertNotIn('"clientMs"', live)
        # Every rendered live row must fit the configured width so it cannot wrap.
        for frame in live.split(tui.HOME)[1:]:
            for row in frame.split(tui.CLEAR_LINE):
                row = row.rstrip("\n")
                self.assertLessEqual(tui.visible_width(row), 119)
        dashboard.request_finished({
            "product": "goandbypasscloudflare", "site": "example", "mode": "default",
            "attempt": 1, "clientMs": 1234, "verified": True,
        })
        dashboard.finish(fixture, results_path=Path("results.json"),
                         report_path=Path("RESULTS.md"), output_dir=Path("/tmp/private"))
        final = stream.getvalue()
        self.assertIn("Cloudflare interstitial page-access comparison", final)
        self.assertIn("Numeric data: results.json", final)
        self.assertIn("Markdown report: RESULTS.md", final)
        dashboard.close()

    def test_live_results_update_before_finish(self):
        stream = io.StringIO()
        dashboard = tui.Dashboard(stream=stream, tty=True, color=False, width=120, ticker=False)
        fixture = fixture_result()
        dashboard.configure(
            rounds=2,
            products=[("goandbypasscloudflare", "GoAndBypassCloudflare"),
                      ("trawl", "TRAWL economy")],
            sites=fixture["sites"], session_products=["goandbypasscloudflare"], total_requests=12,
        )
        dashboard.start()
        dashboard.set_product("goandbypasscloudflare", 1)
        dashboard.set_target(fixture["sites"][0], 1, 1)
        stream.seek(0)
        stream.truncate(0)
        dashboard.request_finished({
            "product": "goandbypasscloudflare", "round": 1, "site": "example",
            "mode": "default", "attempt": 1, "clientMs": 1234, "verified": True,
            "cpuSeconds": 0.25, "peak": {"working": 1024**2},
        })
        first = stream.getvalue()
        for text in ["Live results", "Overview", "Per-site timings",
                     "GoAndBypassCloudflare", "1/1", "1.2s", "Verified"]:
            self.assertIn(text, first)
        self.assertNotIn("Cloudflare interstitial page-access comparison", first)
        stream.seek(0)
        stream.truncate(0)
        dashboard.request_finished({
            "product": "goandbypasscloudflare", "round": 1, "site": "example",
            "mode": "default", "attempt": 2, "clientMs": 2000, "verified": True,
            "cpuSeconds": 0.25, "peak": {"working": 1024**2},
        })
        second = stream.getvalue()
        self.assertIn("2/2", second)
        self.assertIn("2.0s", second)
        for frame in second.split(tui.HOME)[1:]:
            for row in frame.split(tui.CLEAR_LINE):
                row = row.rstrip("\n")
                self.assertLessEqual(tui.visible_width(row), 119)
        dashboard.close()

    def test_non_tty_dashboard_prints_plain_final_tables_only(self):
        stream = io.StringIO()
        dashboard = tui.Dashboard(stream=stream, tty=False, color=False, ticker=False)
        dashboard.configure(rounds=2, products=[("goandbypasscloudflare", "GoAndBypassCloudflare")],
                            sites=fixture_result()["sites"], session_products=[], total_requests=6)
        dashboard.start()
        self.assertEqual(stream.getvalue(), "")
        dashboard.finish(fixture_result())
        output = stream.getvalue()
        self.assertIn("Overview", output)
        self.assertIn("GoAndBypassCloudflare", output)
        self.assertNotIn("\x1b[", output)
        dashboard.close()

    def test_finish_does_not_raise_when_terminal_write_fails(self):
        class BrokenTerminal(io.StringIO):
            def write(self, value):
                raise OSError("terminal closed")

        dashboard = tui.Dashboard(stream=BrokenTerminal(), tty=True, color=True,
                                  width=120, ticker=False)
        dashboard.configure(rounds=1, products=[("goandbypasscloudflare", "GoAndBypassCloudflare")],
                            sites=fixture_result()["sites"], session_products=[], total_requests=3)
        dashboard.start()
        dashboard.finish(fixture_result(), results_path="latest.json", report_path="RESULTS.md")
        dashboard.close()


class Publishing(unittest.TestCase):
    def test_publish_writes_numeric_dataset_and_markdown_atomically(self):
        with TemporaryDirectory() as folder:
            results_path = Path(folder) / "nested" / "latest.json"
            report_path = Path(folder) / "nested" / "RESULTS.md"
            result = fixture_result()
            publish_result(result, results_path, report_path)
            self.assertEqual(json.loads(results_path.read_text()), result)
            markdown = report_path.read_text()
            self.assertIn("# Cloudflare interstitial page-access comparison", markdown)
            self.assertIn("## Per-site timings", markdown)
            self.assertTrue(markdown.endswith("\n"))
            self.assertEqual(sorted(path.name for path in results_path.parent.iterdir()),
                             ["RESULTS.md", "latest.json"])


if __name__ == "__main__":
    unittest.main()
