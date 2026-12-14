#!/usr/bin/env python3
"""Run an explicit finite stress manifest sequentially; never hide failed cases.

Usage: python3 scripts/run_stress_suite.py manifest.json output_directory
Manifest: {"cases": [{"name": "case", "command": ["/absolute/binary", "flags"],
                       "timeout_seconds": 900, "rss_limit_mib": 8192}]}
The program records process-only Linux RSS/CPU/threads every second. Child
workloads must run in-process (as the supplied Go harnesses do). RSS is not heap
and does not prove a leak. Commands are deliberately sequential for fair timing.
"""
import argparse
import datetime as dt
import json
import os
from pathlib import Path
import signal
import subprocess
import sys
import time


def utc():
    return dt.datetime.now(dt.timezone.utc).isoformat()


def sample(pid):
    stat = Path(f"/proc/{pid}/stat").read_text()
    fields = stat[stat.rfind(")") + 2:].split()
    status = Path(f"/proc/{pid}/status").read_text()
    values = {}
    for line in status.splitlines():
        if line.startswith(("VmRSS:", "VmHWM:", "Threads:")):
            k, v = line.split(":", 1)
            values[k] = int(v.strip().split()[0])
    ticks = os.sysconf("SC_CLK_TCK")
    return {"rss_kib": values.get("VmRSS", 0),
            "rss_high_water_kib": values.get("VmHWM", 0),
            "threads": values.get("Threads", 0),
            "cpu_seconds": (int(fields[11]) + int(fields[12])) / ticks}


def terminate_group(proc):
    try:
        os.killpg(proc.pid, signal.SIGTERM)
        proc.wait(timeout=10)
    except subprocess.TimeoutExpired:
        os.killpg(proc.pid, signal.SIGKILL)
        proc.wait()
    except ProcessLookupError:
        proc.wait()


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("manifest", type=Path)
    parser.add_argument("output", type=Path)
    args = parser.parse_args()
    manifest = json.loads(args.manifest.read_text())
    args.output.mkdir(parents=True, exist_ok=True)
    (args.output / "executed-manifest.json").write_text(json.dumps(manifest, indent=2) + "\n")
    results = []
    for case in manifest["cases"]:
        name = case["name"]
        if not name or Path(name).name != name:
            raise ValueError("case name must be one path component")
        target = args.output / name
        target.mkdir(exist_ok=True)
        if (target / "execution.json").exists():
            raise FileExistsError(f"refusing to overwrite completed evidence: {target}")
        command = [str(x) for x in case["command"]]
        result = {"name": name, "command": command, "started_at": utc(),
                  "timeout_seconds": case.get("timeout_seconds", 900),
                  "rss_limit_mib": case.get("rss_limit_mib", 8192),
                  "termination_reason": "exited"}
        (target / "command.json").write_text(json.dumps(result, indent=2) + "\n")
        print(f"[{utc()}] START {name}: {' '.join(command)}", flush=True)
        start = time.monotonic()
        peak = cpu = threads = 0
        last_notice = start
        with (target / "stdout.log").open("w") as output, (target / "resources.jsonl").open("w") as resources:
            proc = subprocess.Popen(command, cwd=manifest.get("cwd"), stdout=output,
                                    stderr=subprocess.STDOUT, start_new_session=True)
            try:
                while proc.poll() is None:
                    elapsed = time.monotonic() - start
                    try:
                        row = sample(proc.pid)
                        row.update({"elapsed_seconds": elapsed, "timestamp": utc()})
                        resources.write(json.dumps(row) + "\n")
                        resources.flush()
                        peak = max(peak, row["rss_high_water_kib"], row["rss_kib"])
                        cpu = max(cpu, row["cpu_seconds"])
                        threads = max(threads, row["threads"])
                    except (FileNotFoundError, ProcessLookupError):
                        row = {}
                    if elapsed > result["timeout_seconds"]:
                        result["termination_reason"] = "external_timeout"
                        terminate_group(proc)
                        break
                    if row.get("rss_kib", 0) > result["rss_limit_mib"] * 1024:
                        result["termination_reason"] = "external_rss_guard"
                        terminate_group(proc)
                        break
                    if time.monotonic() - last_notice >= 15:
                        print(f"[{utc()}] RUN {name} elapsed={elapsed:.1f}s rss={row.get('rss_kib',0)/1024:.1f}MiB cpu={row.get('cpu_seconds',0):.1f}s", flush=True)
                        last_notice = time.monotonic()
                    time.sleep(1)
                returncode = proc.wait()
            except BaseException:
                terminate_group(proc)
                raise
        result.update({"ended_at": utc(), "wall_seconds": time.monotonic()-start,
                       "returncode": returncode, "sampled_peak_rss_kib": peak,
                       "sampled_cpu_seconds": cpu, "sampled_peak_threads": threads})
        (target / "execution.json").write_text(json.dumps(result, indent=2) + "\n")
        results.append(result)
        (args.output / "executions.json").write_text(json.dumps(results, indent=2) + "\n")
        print(f"[{utc()}] END {name} rc={returncode} reason={result['termination_reason']} wall={result['wall_seconds']:.1f}s peakRSS={peak/1024:.1f}MiB", flush=True)
    print(json.dumps({"cases": len(results), "nonzero_exit_cases": sum(x["returncode"] != 0 for x in results), "output": str(args.output)}, ensure_ascii=False), flush=True)


if __name__ == "__main__":
    main()
