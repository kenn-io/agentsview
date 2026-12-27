"""Run one Docker container and remove it when its worker is interrupted."""

import os
import re
import signal
import subprocess
import sys
import threading

_lock = threading.Lock()
_active = set()
_stopping = False


def stop_all():
    """Kill every container client and refuse new ones; each run() removes its container."""
    global _stopping
    with _lock:
        _stopping = True
        for process in _active:
            process.kill()


def caller():
    """The user and group that own the caller's mounted files inside a container.

    Rootless Docker shows the caller as root, and no other user there owns them.
    """
    options = subprocess.check_output(["docker", "info", "--format", "{{.SecurityOptions}}"], text=True)
    return (0, 0) if "name=rootless" in options else (os.getuid(), os.getgid())


def interrupt(_signum, _frame):
    raise KeyboardInterrupt


def run(command, cidfile, log_path, label=""):
    # Only the main thread can install signal handlers. Threads that run
    # containers rely on the main thread calling stop_all() when interrupted.
    main = threading.current_thread() is threading.main_thread()
    previous = signal.signal(signal.SIGTERM, interrupt) if main else None
    prefix = f"[{label}] " if label else ""
    try:
        # Copy each line to stderr as well as the log, so a worker watching the
        # job sees progress while a long build or capture runs.
        with log_path.open("wb") as log:
            process = subprocess.Popen(
                command[:2] + ["--pull=never", "--cidfile", str(cidfile)] + command[2:],
                stdout=subprocess.PIPE, stderr=subprocess.STDOUT)
            with _lock:
                _active.add(process)
                if _stopping:
                    process.kill()
            try:
                for line in process.stdout:
                    log.write(line)
                    with _lock:
                        sys.stderr.write(prefix + line.decode("utf-8", "replace"))
                        sys.stderr.flush()
                returncode = process.wait()
            except BaseException:
                process.kill()
                process.wait()
                raise
            finally:
                with _lock:
                    _active.discard(process)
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
            if main:
                signal.signal(signal.SIGTERM, previous)
