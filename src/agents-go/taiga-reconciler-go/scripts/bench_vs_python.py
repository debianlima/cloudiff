#!/usr/bin/env python3
"""Benchmark the Go port against the Python baseline over real HTTP.

Both servers run on 127.0.0.1 with distinct ports and use the same
tools/dockerstub binary as `docker` (no Docker daemon, no Taiga database).
Every request opens a fresh connection with `Connection: close` (the Python
server is HTTP/1.0), so the comparison measures HTTP handling + validation +
subprocess spawn + response serialisation under the same conditions.

Usage:
  python scripts/bench_vs_python.py --source <taiga-reconciler.py> \\
      [--requests 200] [--concurrency 8] [--output bench/results.json]
"""
import argparse
import http.client
import json
import math
import os
import shutil
import socket
import statistics
import subprocess
import sys
import tempfile
import threading
import time
from datetime import datetime, timezone

ROOT = os.path.dirname(os.path.dirname(os.path.abspath(__file__)))
TOKEN = "bench-token"
CONTAINER = "taiga-bench-back"


def free_port():
    s = socket.socket()
    s.bind(("127.0.0.1", 0))
    port = s.getsockname()[1]
    s.close()
    return port


def build_stub(tmpdir):
    exe = "docker.exe" if os.name == "nt" else "docker"
    out = os.path.join(tmpdir, exe)
    subprocess.run(
        ["go", "build", "-o", out, "./tools/dockerstub"], cwd=ROOT, check=True
    )
    return out


def build_go(tmpdir):
    exe = "taiga-reconciler.exe" if os.name == "nt" else "taiga-reconciler"
    out = os.path.join(tmpdir, exe)
    subprocess.run(["go", "build", "-o", out, "."], cwd=ROOT, check=True)
    return out


def wait_health(port, proc, log_path, timeout=15.0, name="server"):
    deadline = time.time() + timeout
    while time.time() < deadline:
        if proc.poll() is not None:
            try:
                err = open(log_path, "rb").read().decode("utf-8", "replace")
            except OSError:
                err = ""
            raise RuntimeError(f"{name} exited early:\n{err}")
        try:
            conn = http.client.HTTPConnection("127.0.0.1", port, timeout=1)
            conn.request("GET", "/health")
            resp = conn.getresponse()
            resp.read()
            conn.close()
            if resp.status == 200:
                return
        except Exception:
            time.sleep(0.05)
    raise RuntimeError(f"{name} did not become healthy")


SCENARIOS = [
    {
        "name": "health",
        "method": "GET",
        "path": "/health",
        "auth": False,
        "body": None,
        "expect": 200,
    },
    {
        "name": "unauthorized",
        "method": "GET",
        "path": "/v1/projects/demo/summary",
        "auth": False,
        "body": None,
        "expect": 401,
    },
    {
        "name": "summary",
        "method": "GET",
        "path": "/v1/projects/demo/summary?subject=alice&include_members=1",
        "auth": True,
        "body": None,
        "expect": 200,
    },
    {
        "name": "grant",
        "method": "POST",
        "path": "/v1/projects/demo/access/grant",
        "auth": True,
        "body": '{"username":"alice","email":"alice@example.com","full_name":"Alice"}',
        "expect": 200,
    },
    {
        "name": "delete",
        "method": "POST",
        "path": "/v1/projects/demo/delete",
        "auth": True,
        "body": '{"confirm_slug":"demo"}',
        "expect": 200,
    },
    {
        "name": "reconcile",
        "method": "POST",
        "path": "/v1/projects/demo/reconcile",
        "auth": True,
        "body": json.dumps(
            {
                "name": "Projeto Bench",
                "description": "benchmark",
                "owner": "Alice",
                "desired_members": [
                    {
                        "username": "alice",
                        "email": "alice@example.com",
                        "full_name": "Alice",
                        "is_owner": True,
                    },
                    {"username": "bob", "email": "", "is_owner": False},
                ],
            }
        ),
        "expect": 200,
    },
]


def once(port, scenario):
    headers = {"Connection": "close"}
    if scenario["auth"]:
        headers["Authorization"] = "Bearer " + TOKEN
    conn = http.client.HTTPConnection("127.0.0.1", port, timeout=60)
    try:
        body = scenario["body"]
        if body is not None:
            body = body.encode("utf-8")
        conn.request(scenario["method"], scenario["path"], body=body, headers=headers)
        resp = conn.getresponse()
        resp.read()
        return resp.status
    finally:
        conn.close()


def percentile(sorted_vals, p):
    if not sorted_vals:
        return 0.0
    k = (len(sorted_vals) - 1) * p
    f = math.floor(k)
    c = math.ceil(k)
    if f == c:
        return sorted_vals[int(k)]
    return sorted_vals[f] + (sorted_vals[c] - sorted_vals[f]) * (k - f)


def run_scenario(port, scenario, requests, concurrency, warmup=10):
    for _ in range(warmup):
        once(port, scenario)

    latencies = []
    errors = []
    lock = threading.Lock()

    def worker(count):
        local = []
        local_errors = []
        for _ in range(count):
            t0 = time.perf_counter()
            try:
                status = once(port, scenario)
                if status != scenario["expect"]:
                    local_errors.append(f"status {status} != {scenario['expect']}")
                    continue
                local.append((time.perf_counter() - t0) * 1000.0)
            except Exception as exc:  # pragma: no cover - benchmark diagnostics
                local_errors.append(repr(exc))
        with lock:
            latencies.extend(local)
            errors.extend(local_errors)

    threads = []
    base, extra = divmod(requests, concurrency)
    start = time.perf_counter()
    for i in range(concurrency):
        count = base + (1 if i < extra else 0)
        t = threading.Thread(target=worker, args=(count,))
        threads.append(t)
        t.start()
    for t in threads:
        t.join()
    wall = time.perf_counter() - start

    latencies.sort()
    return {
        "n": requests,
        "ok": len(latencies),
        "errors": len(errors),
        "error_samples": errors[:5],
        "wall_s": round(wall, 4),
        "rps": round(len(latencies) / wall, 1) if wall > 0 else 0.0,
        "mean_ms": round(statistics.fmean(latencies), 2) if latencies else 0.0,
        "p50_ms": round(percentile(latencies, 0.50), 2),
        "p95_ms": round(percentile(latencies, 0.95), 2),
        "p99_ms": round(percentile(latencies, 0.99), 2),
        "max_ms": round(latencies[-1], 2) if latencies else 0.0,
    }


def main():
    ap = argparse.ArgumentParser()
    ap.add_argument(
        "--source",
        default=os.environ.get("TAIGA_RECONCILER_PY_SOURCE", ""),
        help="path to the Python taiga-reconciler.py source",
    )
    ap.add_argument("--go-binary", default="", help="prebuilt Go binary (optional)")
    ap.add_argument("--stub", default="", help="prebuilt dockerstub binary (optional)")
    ap.add_argument("--requests", type=int, default=200)
    ap.add_argument("--concurrency", type=int, default=8)
    ap.add_argument("--warmup", type=int, default=10)
    ap.add_argument(
        "--output",
        default=os.path.join(ROOT, "bench", "results.json"),
        help="JSON results path",
    )
    ap.add_argument(
        "--scenarios",
        default="",
        help="comma-separated subset (default: all)",
    )
    args = ap.parse_args()
    if not args.source or not os.path.isfile(args.source):
        ap.error("--source must point to the Python taiga-reconciler.py")

    scenarios = SCENARIOS
    if args.scenarios:
        wanted = set(args.scenarios.split(","))
        scenarios = [s for s in SCENARIOS if s["name"] in wanted]
        if not scenarios:
            ap.error("--scenarios matched nothing")

    tmpdir = tempfile.mkdtemp(prefix="taiga-bench-")
    procs = []
    logs = []
    try:
        stub = args.stub or build_stub(tmpdir)
        stub_dir = os.path.dirname(os.path.abspath(stub))
        go_binary = args.go_binary or build_go(tmpdir)

        py_port = free_port()
        go_port = free_port()

        base_env = dict(os.environ)
        base_env.update(
            {
                "TAIGA_RECONCILER_HOST": "127.0.0.1",
                "TAIGA_RECONCILER_TOKEN": TOKEN,
                "TAIGA_BACK_CONTAINER": CONTAINER,
                "DOCKER_STUB_MODE": "ok",
                "PYTHONUTF8": "1",
                "PYTHONIOENCODING": "utf-8",
            }
        )
        py_env = dict(base_env)
        py_env["TAIGA_RECONCILER_PORT"] = str(py_port)
        py_env["PATH"] = stub_dir + os.pathsep + py_env.get("PATH", "")

        go_env = dict(base_env)
        go_env["TAIGA_RECONCILER_PORT"] = str(go_port)
        go_env["TAIGA_RECONCILER_DOCKER"] = stub

        py_log = open(os.path.join(tmpdir, "python.log"), "wb")
        go_log = open(os.path.join(tmpdir, "go.log"), "wb")
        logs.extend([py_log, go_log])
        py_proc = subprocess.Popen(
            [sys.executable, args.source],
            env=py_env,
            stdout=subprocess.DEVNULL,
            stderr=py_log,
        )
        procs.append(py_proc)
        go_proc = subprocess.Popen(
            [go_binary],
            env=go_env,
            stdout=subprocess.DEVNULL,
            stderr=go_log,
        )
        procs.append(go_proc)
        py_log.flush()
        go_log.flush()

        wait_health(py_port, py_proc, py_log.name, name="python")
        wait_health(go_port, go_proc, go_log.name, name="go")

        results = []
        for scenario in scenarios:
            for server_name, port in (("python", py_port), ("go", go_port)):
                r = run_scenario(
                    port, scenario, args.requests, args.concurrency, args.warmup
                )
                entry = {
                    "scenario": scenario["name"],
                    "server": server_name,
                    **r,
                }
                results.append(entry)
                print(
                    f"{scenario['name']:13} {server_name:6} n={r['n']:4} "
                    f"rps={r['rps']:8.1f} mean={r['mean_ms']:7.2f}ms "
                    f"p50={r['p50_ms']:7.2f}ms p95={r['p95_ms']:7.2f}ms "
                    f"p99={r['p99_ms']:7.2f}ms errors={r['errors']}",
                    flush=True,
                )

        by_key = {(r["scenario"], r["server"]): r for r in results}
        comparison = {}
        for scenario in scenarios:
            py = by_key[(scenario["name"], "python")]
            go = by_key[(scenario["name"], "go")]
            comparison[scenario["name"]] = {
                "rps_go_over_python": round(go["rps"] / py["rps"], 2)
                if py["rps"]
                else None,
                "p50_ms_python": py["p50_ms"],
                "p50_ms_go": go["p50_ms"],
                "p95_ms_python": py["p95_ms"],
                "p95_ms_go": go["p95_ms"],
                "p95_speedup_go_over_python": round(py["p95_ms"] / go["p95_ms"], 2)
                if go["p95_ms"]
                else None,
            }

        doc = {
            "generated_at": datetime.now(timezone.utc).isoformat(),
            "platform": sys.platform,
            "python": sys.version.split()[0],
            "requests_per_scenario": args.requests,
            "concurrency": args.concurrency,
            "warmup": args.warmup,
            "connection": "new TCP connection per request, Connection: close",
            "stub": "tools/dockerstub (no Docker daemon, no Taiga)",
            "results": results,
            "comparison": comparison,
        }
        os.makedirs(os.path.dirname(args.output), exist_ok=True)
        with open(args.output, "w", encoding="utf-8", newline="\n") as f:
            json.dump(doc, f, indent=2)
            f.write("\n")
        print("wrote", args.output)
        print(json.dumps(comparison, indent=2))
    finally:
        for p in procs:
            if p.poll() is None:
                p.terminate()
                try:
                    p.wait(timeout=5)
                except subprocess.TimeoutExpired:
                    p.kill()
                    p.wait(timeout=5)
        for f in logs:
            try:
                f.close()
            except OSError:
                pass
        shutil.rmtree(tmpdir, ignore_errors=True)


if __name__ == "__main__":
    main()
