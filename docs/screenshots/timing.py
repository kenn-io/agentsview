"""Record capture timings as spans and write them as an OpenTelemetry trace.

Each component appends tab-separated lines to one spans file:

    span <TAB> path <TAB> start_ns <TAB> end_ns <TAB> attributes JSON

A path such as ``run 1/capture/sync`` names a span and its parent
(``run 1/capture``), so shell scripts and containers can record spans without
sharing span IDs. Spans are diagnostics; they are not capture outputs.
"""

from contextlib import contextmanager
import hashlib
import json
import os
from pathlib import Path
import sys
import threading
import time
import urllib.request

_lock = threading.Lock()


def record(spans, path, start_ns, end_ns, attributes=None):
    line = "\t".join(["span", path, str(start_ns), str(end_ns),
                      json.dumps(attributes or {}, sort_keys=True)])
    with _lock, open(spans, "a", encoding="utf-8") as stream:
        stream.write(line + "\n")


@contextmanager
def span(spans, path, attributes=None):
    """Record a span around a block and print its duration to stderr."""
    start = time.time_ns()
    status = "failed"
    try:
        yield
        status = "ok"
    finally:
        end = time.time_ns()
        record(spans, path, start, end, {**(attributes or {}), "status": status})
        print(f"<== {path}: {status} in {(end - start) / 1e9:.1f}s", file=sys.stderr, flush=True)


def playwright_spans(spans, parent, report):
    """Add one span per test from a Playwright JSON report."""
    data = json.loads(Path(report).read_text())

    def suites(items):
        for suite in items:
            yield suite
            yield from suites(suite.get("suites", []))

    for suite in suites(data.get("suites", [])):
        for spec in suite.get("specs", []):
            for test in spec.get("tests", []):
                for result in test.get("results", []):
                    start = _parse_time(result["startTime"])
                    name = " > ".join(filter(None, [suite.get("title", ""), spec["title"]]))
                    record(spans, f"{parent}/{name}", start,
                           start + int(result["duration"] * 1e6),
                           {"worker": result.get("workerIndex", -1),
                            "status": result.get("status", ""),
                            "file": spec.get("file", ""), "line": spec.get("line", 0)})


def _parse_time(value):
    from datetime import datetime
    moment = datetime.fromisoformat(value.replace("Z", "+00:00"))
    return int(moment.timestamp() * 1e9)


def _status(value):
    # Container steps report ok or failed; Playwright reports its own result names.
    if value in ("failed", "timedOut", "interrupted"):
        return {"code": 2}
    if value in ("ok", "passed"):
        return {"code": 1}
    return {}


def _identifier(trace, path, size):
    return hashlib.sha256(f"{trace}\0{path}".encode()).hexdigest()[:size * 2]


def _value(value):
    if isinstance(value, bool):
        return {"boolValue": value}
    if isinstance(value, int):
        return {"intValue": str(value)}
    if isinstance(value, float):
        return {"doubleValue": value}
    return {"stringValue": str(value)}


def otlp(spans, service="docs-screenshots"):
    """Convert a spans file to an OTLP/JSON trace with one synthetic root span."""
    if not Path(spans).exists():
        return None
    rows = []
    for line in Path(spans).read_text(encoding="utf-8").splitlines():
        kind, path, start, end, attributes = line.split("\t", 4)
        if kind == "span":
            rows.append((path, int(start), int(end), json.loads(attributes)))
    if not rows:
        return None
    trace = hashlib.sha256(Path(spans).read_bytes()).hexdigest()[:32]
    root = "capture job"
    paths = {path for path, *_ in rows}
    output = [{
        "traceId": trace, "spanId": _identifier(trace, root, 8), "name": root, "kind": 1,
        "startTimeUnixNano": str(min(row[1] for row in rows)),
        "endTimeUnixNano": str(max(row[2] for row in rows)),
    }]
    for path, start, end, attributes in rows:
        parent = path.rsplit("/", 1)[0] if "/" in path else root
        while parent != root and parent not in paths:
            parent = parent.rsplit("/", 1)[0] if "/" in parent else root
        output.append({
            "traceId": trace, "spanId": _identifier(trace, path, 8),
            "parentSpanId": _identifier(trace, parent, 8),
            "name": path.rsplit("/", 1)[-1], "kind": 1,
            "startTimeUnixNano": str(start), "endTimeUnixNano": str(end),
            "attributes": [{"key": "capture.path", "value": _value(path)}] +
                          [{"key": key, "value": _value(value)} for key, value in sorted(attributes.items())],
            "status": _status(attributes.get("status")),
        })
    return {"resourceSpans": [{
        "resource": {"attributes": [{"key": "service.name", "value": _value(service)}]},
        "scopeSpans": [{"scope": {"name": "docs/screenshots"}, "spans": output}],
    }]}


def export(spans, destination):
    """Write trace.json and, when OTEL_EXPORTER_OTLP_ENDPOINT is set, send it there."""
    document = otlp(spans)
    if document is None:
        return
    Path(destination).write_text(json.dumps(document, indent=1) + "\n", encoding="utf-8")
    endpoint = os.environ.get("OTEL_EXPORTER_OTLP_ENDPOINT")
    if not endpoint:
        return
    request = urllib.request.Request(endpoint.rstrip("/") + "/v1/traces",
                                     data=json.dumps(document).encode(),
                                     headers={"Content-Type": "application/json"})
    try:
        with urllib.request.urlopen(request, timeout=10):
            pass
    except OSError as error:
        print(f"Trace export failed: {error}", file=sys.stderr)


if __name__ == "__main__":
    export(sys.argv[1], sys.argv[2])
