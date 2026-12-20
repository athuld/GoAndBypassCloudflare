import json
import unittest
from pathlib import Path
from tempfile import TemporaryDirectory
from unittest.mock import patch

import report
from run import host_architecture, image_inspect, main, verify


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
                    patch("run.subprocess.run") as run:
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


class ReportRendering(unittest.TestCase):
    def test_report_contains_timings_resources_and_idle(self):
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
        result = {
            "method": {"date": "2026-01-01", "idleSeconds": 10},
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
        rendered = report.render(result)
        for heading in ["## Per-site timings", "## Default workload resources",
                        "## Idle resources", "## Image identities"]:
            self.assertIn(heading, rendered)
        self.assertIn("Matched CPU covers 6 identical", rendered)
        self.assertIn("GoAndBypassCloudflare", rendered)
        self.assertIn("TRAWL economy", rendered)
        self.assertIn("Idle CPU", rendered)


if __name__ == "__main__":
    unittest.main()
