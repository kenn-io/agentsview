#!/usr/bin/env python3
"""Build, capture, and preview twice; retain a receipt only when outputs agree."""

import argparse
from concurrent.futures import FIRST_EXCEPTION, ThreadPoolExecutor, wait
from datetime import datetime
import json
import os
from pathlib import Path
import shutil
import signal
import subprocess
import sys
import tarfile

from capture import run as capture
from container import interrupt, run as run_container, stop_all
from corpus import canonical, digest, verify
from prepare import build, capture_source, inventory, immutable_image
import timing

ROOT = Path(__file__).resolve().parent
MAX_RETAINED_DIFF_IMAGES = 10


def step(text):
    print(f"==> {text}", file=sys.stderr, flush=True)


def preview_source(prepared, source):
    source.mkdir()
    with tarfile.open(prepared / "bundle/docs-source.tar") as archive:
        archive.extractall(source, filter="data")
    # Publication and hydration belong to the capture revision. The retained
    # application supplies the docs content and dependencies, which may be older.
    for name in ("screenshots/expected-assets.txt",
                 "screenshots/update-generated-assets-branch.sh",
                 "assets/hydrate-assets.sh"):
        target = source / "docs" / name
        target.parent.mkdir(parents=True, exist_ok=True)
        shutil.copyfile(ROOT.parent / name, target)


def preview(prepared, assets, output, reference_now, label=""):
    manifest = json.loads((prepared / "prepared.json").read_bytes())
    output.mkdir()
    source = output / "source"
    preview_source(prepared, source)
    command = ["docker", "run", "--rm", "--network=none", "--platform=linux/amd64",
               "--user", f"{os.getuid()}:{os.getgid()}", "-e", "HOME=/tmp/preview-home"]
    for origin, target, readonly in [
        (source, "/src", False), (prepared / "bundle", "/bundle", True),
        (assets, "/screenshots", True), (output, "/out", False), (ROOT, "/capture", True),
    ]:
        if "," in str(origin):
            raise ValueError("preview paths cannot contain commas")
        command += ["--mount", f"type=bind,source={origin},target={target}" +
                    (",readonly" if readonly else "")]
    environment = {
        "REFERENCE_NOW": reference_now,
        "STATIC_ASSETS_REVISION": manifest["static_assets_revision"],
        "SOURCE_DATE_EPOCH": str(int(datetime.fromisoformat(reference_now).timestamp())),
    }
    for key, value in environment.items():
        command += ["-e", f"{key}={value}"]
    command += ["--entrypoint", "/bin/bash", immutable_image(manifest["builder_image"]),
                "/capture/preview.sh"]
    run_container(command, output / "container.id", output / "preview.log", label)
    return {
        "generated_asset_commit": (output / "generated-asset-commit.txt").read_text().strip(),
        "docs_revision": manifest["docs_revision"],
        "static_assets_revision": manifest["static_assets_revision"],
        "site": inventory(output / "site"),
    }


def run_together(task, items):
    """Run task for each item in its own thread and return results in order.

    The first failure, or SIGTERM to the job, stops every other container
    before the error propagates.
    """
    previous = signal.signal(signal.SIGTERM, interrupt)
    pool = None
    try:
        pool = ThreadPoolExecutor(max_workers=len(items))
        futures = [pool.submit(task, item) for item in items]
        done, _ = wait(futures, return_when=FIRST_EXCEPTION)
        for future in done:
            future.result()
        return [future.result() for future in futures]
    except BaseException:
        stop_all()
        raise
    finally:
        if pool is not None:
            pool.shutdown(wait=True)
        signal.signal(signal.SIGTERM, previous)


def is_file_record(value):
    return isinstance(value, dict) and ("sha256" in value or "link" in value)


def differing_keys(first, second, prefix=""):
    """Name the entries of two receipts that differ or exist in only one.

    Nested mappings, such as the frontend file inventory in a build receipt,
    are named by path; a file record counts as a single entry.
    """
    if not isinstance(first, dict) or not isinstance(second, dict):
        return []
    names = []
    for key in sorted(first.keys() | second.keys()):
        a, b = first.get(key), second.get(key)
        if a == b:
            continue
        if (isinstance(a, dict) and isinstance(b, dict)
                and not is_file_record(a) and not is_file_record(b)):
            names += differing_keys(a, b, f"{prefix}{key}/")
        else:
            names.append(f"{prefix}{key}")
    return names


def retain_differing_images(first, second, output, limit=MAX_RETAINED_DIFF_IMAGES):
    """Copy up to `limit` differing run-1/run-2 PNG pairs under `output/logs/diffs/`."""
    names = differing_keys(first.get("images"), second.get("images"))
    if not names or limit <= 0:
        return []
    retained = []
    diffs = output / "logs/diffs"
    for name in names:
        if len(retained) >= limit:
            break
        rel = Path(name)
        if rel.is_absolute() or ".." in rel.parts:
            continue
        copied = False
        for run_number in (1, 2):
            source = output / f"run-{run_number}/capture/assets" / rel
            if source.is_symlink() or not source.is_file():
                continue
            target = diffs / f"run-{run_number}" / rel
            target.parent.mkdir(parents=True, exist_ok=True)
            shutil.copyfile(source, target)
            copied = True
        if copied:
            retained.append(name)
    return retained


def compare(first, second):
    # Report every difference at once: a failed job keeps logs (plus a bounded
    # set of differing PNG pairs) rather than either run's full output tree.
    problems = []
    for field in ("build", "images", "runtime", "capture_files"):
        if first[field] != second[field]:
            names = differing_keys(first[field], second[field])
            problems.append(f"{field} ({', '.join(names)})" if names else field)
    if first["preview"]["generated_asset_commit"] != second["preview"]["generated_asset_commit"]:
        problems.append("generated asset commit")
    if problems:
        raise ValueError("independent captures differ: " + "; ".join(problems))


def run(args):
    corpus = args.corpus.resolve()
    manifest = verify(corpus)
    if digest(corpus.read_bytes()) != args.corpus_sha256:
        raise ValueError("corpus checksum differs from request")
    prepared = args.prepared.resolve()
    prepared_bytes = (prepared / "prepared.json").read_bytes()
    if digest(prepared_bytes) != args.prepared_sha256:
        raise ValueError("preparation checksum differs from sealed execution inputs")
    inputs = json.loads(prepared_bytes)
    if capture_source() != args.capture_revision:
        raise ValueError("capture source differs from sealed execution inputs")
    # Validate all retained inputs before allocating an attempt.
    if inventory(prepared / "bundle") != inputs["files"]:
        raise ValueError("retained dependencies differ from sealed inputs")
    output = args.output.resolve()
    output.mkdir(parents=True)
    spans = args.spans.resolve() if args.spans else output / "spans.tsv"
    try:
        return attempts(args, corpus, manifest, prepared, inputs, output, spans)
    finally:
        timing.export(spans, output / "trace.json")


def attempts(args, corpus, manifest, prepared, inputs, output, spans):
    def attempt(number):
        label = f"run {number}"
        directory = output / f"run-{number}"
        directory.mkdir()
        with timing.span(spans, label):
            step(f"Run {number} of 2: building AgentsView")
            with timing.span(spans, f"{label}/build"):
                build(prepared, directory / "build", label=label)
            step(f"Run {number} of 2: capturing screenshots")
            with timing.span(spans, f"{label}/capture"):
                capture(argparse.Namespace(corpus=corpus, corpus_sha256=args.corpus_sha256,
                                           image=inputs["runtime_image"],
                                           application=directory / "build/application",
                                           output=directory / "capture", label=label,
                                           spans=spans))
            receipt = json.loads((directory / "capture/receipt.json").read_bytes())
            step(f"Run {number} of 2: building the website preview")
            with timing.span(spans, f"{label}/preview"):
                receipt["preview"] = preview(prepared, directory / "capture/assets",
                                             directory / "preview", manifest["reference_now"],
                                             label=label)
        return receipt

    # The runs share no files or containers, so they run at the same time.
    # Each still builds, imports, and captures from the sealed inputs on its own.
    receipts = run_together(attempt, (1, 2))
    step("Checking that both runs match")
    try:
        compare(*receipts)
    except ValueError:
        retain_differing_images(*receipts, output)
        raise
    receipt = {
        "schema": 1, "corpus_sha256": args.corpus_sha256,
        "prepared_sha256": args.prepared_sha256, "runs": receipts,
        "capture_revision": args.capture_revision,
        "publication_assets": "run-1/capture/assets", "preview": "run-1/preview/site",
    }
    (output / "receipt.json").write_bytes(canonical(receipt))
    return receipt


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    for option, variable, kind in [
        ("corpus", "CORPUS_MANIFEST", Path), ("corpus-sha256", "CORPUS_SHA256", str),
        ("prepared", "PREPARED_INPUTS", Path), ("prepared-sha256", "PREPARED_SHA256", str),
        ("capture-revision", "CAPTURE_REVISION", str),
        ("output", "CAPTURE_OUTPUT", Path), ("spans", "DOCS_CAPTURE_SPANS", Path),
    ]:
        parser.add_argument("--" + option, type=kind, default=os.environ.get(variable), help=variable)
    args = parser.parse_args()
    for option, variable in [("corpus", "CORPUS_MANIFEST"), ("corpus_sha256", "CORPUS_SHA256"),
                             ("prepared", "PREPARED_INPUTS"), ("prepared_sha256", "PREPARED_SHA256"),
                             ("capture_revision", "CAPTURE_REVISION"),
                             ("output", "CAPTURE_OUTPUT")]:
        if not getattr(args, option):
            parser.error(f"{variable} or --{option.replace('_', '-')} is required")
    os.umask(0o077)
    try:
        print(digest(canonical(run(args))))
    except (ValueError, OSError, subprocess.CalledProcessError) as error:
        print(f"Capture job failed: {error}", file=sys.stderr)
        return 1
    return 0


if __name__ == "__main__":
    sys.exit(main())
