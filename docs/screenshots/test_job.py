import argparse
import copy
import hashlib
import json
import os
from pathlib import Path
import shutil
import subprocess
import tarfile
import tempfile
import unittest
from unittest import mock

import job
from job import ROOT, compare, preview_source, retain_differing_images


class ComparisonTest(unittest.TestCase):
    @unittest.skipUnless(shutil.which("bash") and shutil.which("git"), "requires Bash and Git")
    def test_preview_uses_capture_inventory_with_older_preparation(self):
        with tempfile.TemporaryDirectory() as temp:
            root = Path(temp)
            old = root / "old"
            for name in ("screenshots/update-generated-assets-branch.sh", "assets/hydrate-assets.sh"):
                target = old / "docs" / name
                target.parent.mkdir(parents=True, exist_ok=True)
                shutil.copyfile(ROOT.parent / name, target)
            # This preparation predates the square social preview.
            hydrator = old / "docs/assets/hydrate-assets.sh"
            hydrator.write_text(hydrator.read_text().replace('  "og-image-square.png"\n', ''))
            (old / "docs/screenshots/expected-assets.txt").write_text("screenshots/retired.png\n")
            prepared = root / "prepared"
            (prepared / "bundle").mkdir(parents=True)
            archive_path = prepared / "bundle/docs-source.tar"
            with tarfile.open(archive_path, "w") as archive:
                archive.add(old / "docs", arcname="docs")
            sealed = hashlib.sha256(archive_path.read_bytes()).hexdigest()
            expected = (ROOT / "expected-assets.txt").read_text().splitlines()
            assets = root / "assets"
            for name in expected:
                path = assets / name
                path.parent.mkdir(parents=True, exist_ok=True)
                path.write_bytes(b"reviewed image")
            environment = {key: value for key, value in os.environ.items() if not key.startswith("GIT_")}
            environment.update({
                "GIT_CONFIG_NOSYSTEM": "1", "GIT_CONFIG_GLOBAL": os.devnull,
                "GIT_AUTHOR_NAME": "Capture Fixture", "GIT_AUTHOR_EMAIL": "docs@example.invalid",
                "GIT_COMMITTER_NAME": "Capture Fixture", "GIT_COMMITTER_EMAIL": "docs@example.invalid",
                "GIT_AUTHOR_DATE": "2024-01-01T00:00:00Z", "GIT_COMMITTER_DATE": "2024-01-01T00:00:00Z",
                "AGENTSVIEW_DOCS_USE_LOCAL_ASSET_BRANCHES": "1",
            })

            def run(directory, *command, check=True):
                result = subprocess.run(command, cwd=directory, env=environment, capture_output=True, text=True)
                if check:
                    self.assertEqual(result.returncode, 0, result.stdout + result.stderr)
                return result

            rejected = run(old, "bash", "docs/screenshots/update-generated-assets-branch.sh",
                           "--source", str(assets), check=False)
            self.assertNotEqual(rejected.returncode, 0)
            self.assertIn("retired.png", rejected.stderr)

            source = root / "preview"
            preview_source(prepared, source)
            run(source, "git", "init", "--quiet", "--template=")
            static = root / "static"
            static.mkdir()
            for name in ("architecture.svg", "og-image.png"):
                (static / name).write_bytes(b"static asset")
            run(static, "git", "init", "--quiet", "--template=")
            run(static, "git", "add", ".")
            run(static, "git", "commit", "-m", "fixture")
            run(source, "git", "fetch", str(static), "HEAD:refs/heads/docs-assets")
            run(source, "bash", "docs/screenshots/update-generated-assets-branch.sh", "--source", str(assets))
            published = run(source, "git", "ls-tree", "-r", "--name-only", "docs-generated-assets")
            self.assertEqual(set(published.stdout.splitlines()), set(expected))
            run(source, "bash", "docs/assets/hydrate-assets.sh")
            hydrated = source / "docs/assets/generated"
            self.assertEqual({p.relative_to(hydrated).as_posix() for p in hydrated.rglob("*") if p.is_file()}, set(expected))
            for name in expected:
                self.assertEqual((hydrated / name).read_bytes(), b"reviewed image")
            self.assertEqual(hashlib.sha256(archive_path.read_bytes()).hexdigest(), sealed)

            # The same static branch must still fail for current documentation.
            shutil.copyfile(ROOT.parent / "assets/hydrate-assets.sh", source / "docs/assets/hydrate-assets.sh")
            rejected = run(source, "bash", "docs/assets/hydrate-assets.sh", check=False)
            self.assertNotEqual(rejected.returncode, 0)
            self.assertIn("docs-assets is missing expected assets", rejected.stderr)

    def test_changed_images_or_build_reject_the_job(self):
        first = {
            "build": {"application_sha256": "a" * 64},
            "images": {"screenshots/dashboard.png": "b" * 64},
            "runtime": {"browser": "Chromium 148"},
            "capture_files": {"entrypoint.sh": "c" * 64},
            "preview": {"generated_asset_commit": "d" * 40},
        }
        compare(first, copy.deepcopy(first))
        for field in ("build", "images", "runtime", "capture_files", "preview"):
            with self.subTest(field=field):
                second = copy.deepcopy(first)
                key = next(iter(second[field]))
                second[field][key] = "different"
                expected = ("generated asset commit$" if field == "preview"
                            else rf"{field} \({key}\)$")
                with self.assertRaisesRegex(ValueError, expected):
                    compare(first, second)

    def test_every_difference_is_named(self):
        first = {
            "build": {
                "application_sha256": "a" * 64,
                "frontend": {
                    "assets/app.js": {"sha256": "1" * 64, "executable": False},
                    "assets/old.css": {"sha256": "2" * 64, "executable": False},
                    "index.html": {"sha256": "3" * 64, "executable": False},
                },
            },
            "images": {
                "screenshots/dashboard.png": "b" * 64,
                "screenshots/settings.png": "c" * 64,
                "screenshots/usage.png": "d" * 64,
            },
            "runtime": {"browser": "Chromium 148"},
            "capture_files": {"entrypoint.sh": "e" * 64},
            "preview": {"generated_asset_commit": "f" * 40},
        }
        second = copy.deepcopy(first)
        second["build"]["application_sha256"] = "9" * 64
        second["build"]["frontend"]["assets/app.js"]["sha256"] = "8" * 64
        del second["build"]["frontend"]["assets/old.css"]
        second["build"]["frontend"]["assets/new.css"] = {"sha256": "7" * 64, "executable": False}
        second["images"]["screenshots/usage.png"] = "0" * 64
        del second["images"]["screenshots/settings.png"]
        second["images"]["screenshots/extra.png"] = "1" * 64
        second["preview"]["generated_asset_commit"] = "6" * 40
        with self.assertRaises(ValueError) as raised:
            compare(first, second)
        self.assertEqual(
            str(raised.exception),
            "independent captures differ: "
            "build (application_sha256, frontend/assets/app.js, frontend/assets/new.css, "
            "frontend/assets/old.css); "
            "images (screenshots/extra.png, screenshots/settings.png, screenshots/usage.png); "
            "generated asset commit",
        )

    def test_retain_differing_images_copies_only_differing_pairs_up_to_limit(self):
        with tempfile.TemporaryDirectory() as temp:
            output = Path(temp)
            files = {
                "screenshots/a-same.png": (b"same", b"same"),
                "screenshots/b-diff.png": (b"run1-b", b"run2-b"),
                "screenshots/c-diff.png": (b"run1-c", b"run2-c"),
                "screenshots/d-diff.png": (b"run1-d", b"run2-d"),
            }
            first_images = {}
            second_images = {}
            for name, (data1, data2) in files.items():
                for run_number, data, target_map in (
                    (1, data1, first_images),
                    (2, data2, second_images),
                ):
                    path = output / f"run-{run_number}/capture/assets" / name
                    path.parent.mkdir(parents=True, exist_ok=True)
                    path.write_bytes(data)
                    target_map[name] = hashlib.sha256(data).hexdigest()

            # Traversal keys must be ignored and not count toward the limit.
            first_images["../escape.png"] = "1" * 64
            second_images["../escape.png"] = "2" * 64

            retained = retain_differing_images(
                {"images": first_images},
                {"images": second_images},
                output,
                limit=2,
            )
            self.assertEqual(
                retained,
                ["screenshots/b-diff.png", "screenshots/c-diff.png"],
            )
            diffs = output / "logs/diffs"
            self.assertFalse((diffs / "run-1" / "screenshots/a-same.png").exists())
            self.assertFalse((diffs / "run-1" / "screenshots/d-diff.png").exists())
            self.assertFalse((output / "logs/escape.png").exists())
            self.assertEqual(
                (diffs / "run-1" / "screenshots/b-diff.png").read_bytes(),
                b"run1-b",
            )
            self.assertEqual(
                (diffs / "run-2" / "screenshots/b-diff.png").read_bytes(),
                b"run2-b",
            )
            self.assertEqual(
                (diffs / "run-1" / "screenshots/c-diff.png").read_bytes(),
                b"run1-c",
            )
            self.assertEqual(
                (diffs / "run-2" / "screenshots/c-diff.png").read_bytes(),
                b"run2-c",
            )

    def test_retain_differing_images_skips_matching_and_handles_one_sided(self):
        with tempfile.TemporaryDirectory() as temp:
            output = Path(temp)
            same = {"images": {"screenshots/same.png": "a" * 64}}
            self.assertEqual(retain_differing_images(same, copy.deepcopy(same), output), [])
            self.assertFalse((output / "logs/diffs").exists())

            only_run1 = output / "run-1/capture/assets" / "screenshots/only-one.png"
            only_run1.parent.mkdir(parents=True, exist_ok=True)
            only_run1.write_bytes(b"only-1")
            retained = retain_differing_images(
                {"images": {"screenshots/only-one.png": "1" * 64}},
                {"images": {}},
                output,
            )
            self.assertEqual(retained, ["screenshots/only-one.png"])
            self.assertEqual(
                (output / "logs/diffs/run-1" / "screenshots/only-one.png").read_bytes(),
                b"only-1",
            )
            self.assertFalse((output / "logs/diffs/run-2" / "screenshots/only-one.png").exists())

    def test_attempts_retains_differing_images_on_compare_failure(self):
        with tempfile.TemporaryDirectory() as temp:
            root = Path(temp)
            output = root / "out"
            output.mkdir()
            spans = output / "spans.tsv"

            def fake_build(_prepared, build_dir, label=""):
                (build_dir / "application").mkdir(parents=True, exist_ok=True)

            def fake_capture(capture_args):
                run_number = 1 if capture_args.label == "run 1" else 2
                assets = capture_args.output / "assets/screenshots"
                assets.mkdir(parents=True, exist_ok=True)
                same_bytes = b"\x89PNG\r\n\x1a\nsame"
                diff_bytes = b"\x89PNG\r\n\x1a\nrun-" + str(run_number).encode()
                (assets / "message-viewer.png").write_bytes(same_bytes)
                (assets / "theme-dark.png").write_bytes(diff_bytes)
                receipt = {
                    "build": {"application_sha256": "a" * 64},
                    "images": {
                        "screenshots/message-viewer.png": hashlib.sha256(same_bytes).hexdigest(),
                        "screenshots/theme-dark.png": hashlib.sha256(diff_bytes).hexdigest(),
                    },
                    "runtime": {"browser": "Chromium 148"},
                    "capture_files": {"entrypoint.sh": "c" * 64},
                }
                (capture_args.output / "receipt.json").write_text(json.dumps(receipt))

            def fake_preview(_prepared, _assets, _preview_dir, _reference_now, label=""):
                return {"generated_asset_commit": "d" * 40}

            args = argparse.Namespace(
                corpus_sha256="1" * 64,
                prepared_sha256="2" * 64,
                capture_revision="3" * 40,
            )
            with (
                mock.patch.object(job, "build", side_effect=fake_build),
                mock.patch.object(job, "capture", side_effect=fake_capture),
                mock.patch.object(job, "preview", side_effect=fake_preview),
            ):
                with self.assertRaisesRegex(ValueError, r"images \(screenshots/theme-dark\.png\)"):
                    job.attempts(
                        args,
                        root / "manifest.json",
                        {"reference_now": "2026-10-20T12:00:00Z"},
                        root / "prepared",
                        {"runtime_image": "sha256:" + "0" * 64},
                        output,
                        spans,
                    )

            self.assertFalse((output / "receipt.json").exists())
            diffs = output / "logs/diffs"
            self.assertEqual(
                (diffs / "run-1" / "screenshots/theme-dark.png").read_bytes(),
                b"\x89PNG\r\n\x1a\nrun-1",
            )
            self.assertEqual(
                (diffs / "run-2" / "screenshots/theme-dark.png").read_bytes(),
                b"\x89PNG\r\n\x1a\nrun-2",
            )
            self.assertFalse((diffs / "run-1" / "screenshots/message-viewer.png").exists())


if __name__ == "__main__":
    unittest.main()
