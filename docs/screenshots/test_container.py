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

    def test_failed_run_stops_the_other_runs_container(self):
        # Runs a real job.run_together with a fake docker: run 1 fails at once,
        # run 2's container would wait forever unless it is stopped.
        script = textwrap.dedent("""
            import os, subprocess, sys, time
            from pathlib import Path
            sys.path.insert(0, sys.argv[1])
            from job import run_together
            from container import run
            root = Path(sys.argv[2])
            def task(number):
                directory = root / str(number)
                directory.mkdir()
                run(["docker", "run", str(number)], directory / "container.id",
                    directory / "job.log", f"run {number}")
            start = time.monotonic()
            try:
                run_together(task, (1, 2))
            except subprocess.CalledProcessError as error:
                print(error.cmd[-1], round(time.monotonic() - start))
        """)
        with tempfile.TemporaryDirectory() as temp:
            root = Path(temp)
            bin_dir = root / "bin"
            bin_dir.mkdir()
            docker = bin_dir / "docker"
            docker.write_text(textwrap.dedent("""\
                #!/bin/sh
                [ "$1" = rm ] && exit 0
                [ "$5" = 1 ] && { echo "run 1 failed"; exit 4; }
                echo "run 2 waiting"
                exec sleep 60
            """))
            docker.chmod(0o755)
            env = {**os.environ, "PATH": f"{bin_dir}:{os.environ['PATH']}"}
            result = subprocess.run([sys.executable, "-c", script, str(HERE), str(root)],
                                    capture_output=True, text=True, env=env, timeout=30)
        self.assertEqual(result.stdout.split(), ["1", "0"])
        self.assertIn("[run 1] run 1 failed\n", result.stderr)


if __name__ == "__main__":
    unittest.main()
