import os
from pathlib import Path
import select
import subprocess
import sys
import tempfile
import textwrap
import unittest

HERE = Path(__file__).resolve().parent
RUNNER = textwrap.dedent("""
    import subprocess, sys
    from pathlib import Path
    sys.path.insert(0, sys.argv[1])
    from container import run
    root = Path(sys.argv[2])
    try:
        run(["docker", "run", "image"], root / "container.id", root / "job.log")
    except subprocess.CalledProcessError as error:
        sys.exit(10 + error.returncode)
""")


class ContainerTest(unittest.TestCase):
    def start(self, root, script):
        bin_dir = root / "bin"
        bin_dir.mkdir()
        docker = bin_dir / "docker"
        docker.write_text("#!/bin/sh\n" + script)
        docker.chmod(0o755)
        env = {**os.environ, "PATH": f"{bin_dir}:{os.environ['PATH']}"}
        return subprocess.Popen([sys.executable, "-c", RUNNER, str(HERE), str(root)],
                                stdout=subprocess.DEVNULL, stderr=subprocess.PIPE, env=env)

    def test_output_reaches_stderr_while_the_container_runs(self):
        with tempfile.TemporaryDirectory() as temp:
            root = Path(temp)
            release = root / "release"
            process = self.start(root, textwrap.dedent(f"""\
                [ "$1" = rm ] && exit 0
                echo "Building frontend"
                while [ ! -e {release} ]; do sleep 0.05; done
                echo "Captured 104 screenshots"
            """))
            try:
                ready, _, _ = select.select([process.stderr], [], [], 10)
                self.assertTrue(ready, "no output before the container finished")
                self.assertEqual(process.stderr.readline(), b"Building frontend\n")
                release.touch()
                self.assertEqual(process.stderr.read(), b"Captured 104 screenshots\n")
                self.assertEqual(process.wait(timeout=10), 0)
            finally:
                release.touch()
                process.kill()
                process.wait()
            self.assertEqual((root / "job.log").read_bytes(),
                             b"Building frontend\nCaptured 104 screenshots\n")

    def test_failure_keeps_the_log_and_reports_the_exit_status(self):
        with tempfile.TemporaryDirectory() as temp:
            root = Path(temp)
            process = self.start(root, textwrap.dedent("""\
                [ "$1" = rm ] && exit 0
                echo "2 failed"
                exit 3
            """))
            _, stderr = process.communicate(timeout=10)
            self.assertEqual(process.returncode, 13)
            self.assertEqual(stderr, b"2 failed\n")
            self.assertEqual((root / "job.log").read_bytes(), b"2 failed\n")


if __name__ == "__main__":
    unittest.main()
