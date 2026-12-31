#!/usr/bin/env python3
"""Print this machine's CPUs, memory, and fsync latency per directory as JSON."""

import json
import os
import statistics
import sys
import tempfile
import time


def fsync_ms(directory, rounds=50):
    samples = []
    with tempfile.NamedTemporaryFile(dir=directory) as stream:
        for _ in range(rounds):
            stream.write(b"\0" * 4096)
            stream.flush()
            start = time.perf_counter()
            os.fsync(stream.fileno())
            samples.append((time.perf_counter() - start) * 1000)
    samples.sort()
    return round(statistics.median(samples), 3), round(samples[int(len(samples) * 0.95) - 1], 3)


result = {"cpus": os.cpu_count(), "affinity_cpus": len(os.sched_getaffinity(0))}
with open("/proc/meminfo") as meminfo:
    result["mem_total_kb"] = int(meminfo.readline().split()[1])
for directory in sys.argv[1:]:
    median, p95 = fsync_ms(directory)
    result[f"fsync_median_ms {directory}"] = median
    result[f"fsync_p95_ms {directory}"] = p95
print(json.dumps(result, sort_keys=True))
