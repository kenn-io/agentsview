import json
from pathlib import Path
import tempfile
import unittest

import timing


class TimingTest(unittest.TestCase):
    def test_paths_become_parented_otlp_spans(self):
        with tempfile.TemporaryDirectory() as temp:
            spans = Path(temp) / "spans.tsv"
            timing.record(spans, "run 1", 100, 900)
            timing.record(spans, "run 1/capture", 200, 800, {"status": "ok"})
            # The container's "capture/sync" parent was never recorded itself.
            timing.record(spans, "run 1/capture/container/sync", 300, 500, {"cpus": 4})
            timing.record(spans, "run 1/build", 100, 200, {"status": "failed"})
            document = timing.otlp(spans)
        exported = document["resourceSpans"][0]["scopeSpans"][0]["spans"]
        by_path = {next((a["value"]["stringValue"] for a in span.get("attributes", [])
                         if a["key"] == "capture.path"), span["name"]): span
                   for span in exported}
        root = by_path["capture job"]
        self.assertEqual((root["startTimeUnixNano"], root["endTimeUnixNano"]), ("100", "900"))
        self.assertEqual(by_path["run 1"]["parentSpanId"], root["spanId"])
        self.assertEqual(by_path["run 1/capture"]["parentSpanId"], by_path["run 1"]["spanId"])
        sync = by_path["run 1/capture/container/sync"]
        self.assertEqual(sync["parentSpanId"], by_path["run 1/capture"]["spanId"])
        self.assertEqual(sync["name"], "sync")
        self.assertIn({"key": "cpus", "value": {"intValue": "4"}}, sync["attributes"])
        self.assertEqual(by_path["run 1/build"]["status"], {"code": 2})
        self.assertEqual(len({span["spanId"] for span in exported}), len(exported))

    def test_playwright_report_adds_a_span_per_test(self):
        report = {"suites": [{"title": "screenshots.spec.ts", "specs": [], "suites": [
            {"title": "Dashboard", "specs": [
                {"title": "full dashboard", "file": "screenshots.spec.ts", "line": 165,
                 "tests": [{"results": [{"startTime": "2026-01-01T00:00:00.000Z",
                                         "duration": 1500, "workerIndex": 2,
                                         "status": "passed"}]}]}]}]}]}
        with tempfile.TemporaryDirectory() as temp:
            path = Path(temp) / "report.json"
            path.write_text(json.dumps(report))
            spans = Path(temp) / "spans.tsv"
            timing.playwright_spans(spans, "run 1/capture/playwright", path)
            kind, name, start, end, attributes = spans.read_text().strip().split("\t")
        self.assertEqual(name, "run 1/capture/playwright/Dashboard > full dashboard")
        self.assertEqual(int(end) - int(start), 1_500_000_000)
        self.assertEqual(json.loads(attributes)["worker"], 2)

    def test_playwright_failures_export_as_errors(self):
        with tempfile.TemporaryDirectory() as temp:
            spans = Path(temp) / "spans.tsv"
            for status in ("passed", "failed", "timedOut", "interrupted", "skipped", "ok"):
                timing.record(spans, f"capture/{status}", 1, 2, {"status": status})
            exported = timing.otlp(spans)["resourceSpans"][0]["scopeSpans"][0]["spans"]
        codes = {span["name"]: span["status"] for span in exported if "status" in span}
        self.assertEqual(codes, {"passed": {"code": 1}, "ok": {"code": 1},
                                 "failed": {"code": 2}, "timedOut": {"code": 2},
                                 "interrupted": {"code": 2}, "skipped": {}})


if __name__ == "__main__":
    unittest.main()
