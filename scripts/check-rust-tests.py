#!/usr/bin/env python3
"""Check Rust test code for wall-clock Instant::elapsed() assertions."""

from __future__ import annotations

import argparse
from pathlib import Path
import re
import sys

CFG_TEST_RE = re.compile(r"#\[\s*cfg\s*\(\s*test\s*\)\s*\]")
TEST_ATTR_RE = re.compile(r"#\[\s*(?:[A-Za-z0-9_:]+::)?test\b")
ELAPSED_ASSIGN_RE = re.compile(r"\blet\s+(?:mut\s+)?([A-Za-z_][A-Za-z0-9_]*)\s*=[^;]*\.elapsed\s*\(\s*\)")
INLINE_ASSERT_RE = re.compile(r"\bassert!\s*\([^;]*\.elapsed\s*\(\s*\)\s*(?:<=|<|>=|>)")
VAR_ASSERT_RE = re.compile(r"\bassert!\s*\(\s*([A-Za-z_][A-Za-z0-9_]*)\s*(?:<=|<|>=|>)")
IGNORE_MARKER = "kennlint:ignore benchtest:"


def is_suppressed(lines: list[str], index: int) -> bool:
    for idx in (index, index - 1):
        if 0 <= idx < len(lines):
            _, sep, rest = lines[idx].partition(IGNORE_MARKER)
            if sep and rest.strip():
                return True
    return False


def scan_file(path: Path) -> list[str]:
    lines = path.read_text(encoding="utf-8").splitlines()
    in_tests = "/tests/" in f"/{path.as_posix()}"
    elapsed_vars: set[str] = set()
    findings: list[str] = []
    for index, raw in enumerate(lines):
        code = raw.split("//", 1)[0]
        if not in_tests and (CFG_TEST_RE.search(code) or TEST_ATTR_RE.search(code)):
            in_tests = True
        if not in_tests:
            continue
        if match := ELAPSED_ASSIGN_RE.search(code):
            elapsed_vars.add(match.group(1))
        window = code
        if "assert!" in code and index + 1 < len(lines):
            window = f"{code} {lines[index + 1].split('//', 1)[0]}"
        bad = bool(INLINE_ASSERT_RE.search(window))
        if not bad and (match := VAR_ASSERT_RE.search(window)):
            bad = match.group(1) in elapsed_vars
        if bad and not is_suppressed(lines, index):
            findings.append(
                f"{path}:{index + 1}: wall-clock Instant::elapsed() assertion in Rust test; assert deterministic state, markers, or injected deadlines instead"
            )
    return findings


def main() -> int:
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("paths", nargs="+", type=Path)
    args = parser.parse_args()

    findings: list[str] = []
    for raw in args.paths:
        files = [raw] if raw.is_file() else sorted(raw.rglob("*.rs"))
        for file_path in files:
            findings.extend(scan_file(file_path))

    for finding in findings:
        print(finding, file=sys.stderr)
    return 1 if findings else 0


if __name__ == "__main__":
    raise SystemExit(main())
