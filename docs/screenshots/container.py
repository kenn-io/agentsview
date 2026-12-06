"""Run one Docker container and remove it when its worker is interrupted."""

import re
import signal
import subprocess
import sys


def run(command, cidfile, log_path):
    def interrupt(_signum, _frame):
        raise KeyboardInterrupt

    previous = signal.signal(signal.SIGTERM, interrupt)
    try:
        # Copy each line to stderr as well as the log, so a worker watching the
        # job sees progress while a long build or capture runs.
        with log_path.open("wb") as log:
            process = subprocess.Popen(
                command[:2] + ["--pull=never", "--cidfile", str(cidfile)] + command[2:],
                stdout=subprocess.PIPE, stderr=subprocess.STDOUT)
            try:
                for line in process.stdout:
                    log.write(line)
                    sys.stderr.write(line.decode("utf-8", "replace"))
                    sys.stderr.flush()
                returncode = process.wait()
            except BaseException:
                process.kill()
                process.wait()
                raise
            finally:
                process.stdout.close()
        if returncode:
            raise subprocess.CalledProcessError(returncode, process.args)
    finally:
        try:
            if cidfile.exists():
                container_id = cidfile.read_text().strip()
                if re.fullmatch(r"[0-9a-f]{64}", container_id):
                    subprocess.run(["docker", "rm", "--force", container_id],
                                   stdout=subprocess.DEVNULL, stderr=subprocess.DEVNULL,
                                   check=False)
        finally:
            signal.signal(signal.SIGTERM, previous)
