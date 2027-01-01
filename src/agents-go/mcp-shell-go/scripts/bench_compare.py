#!/usr/bin/env python3
"""Benchmark Go mcp-shell-go against the Python baseline (server.py + oauth_provider.py).

Both servers run locally over plain HTTP (no TLS) on free 127.0.0.1 ports with
the same config: local_jwt_secret enabled (so no OpenBao dependency) and a
dummy unreachable openbao_addr. Requests use keep-alive HTTP connections per
worker thread. The tool payloads are parsed and checked for success so a broken
server cannot post a misleading throughput number.

Example:
  python scripts/bench_compare.py \
    --python-dir ../mcp-shell-bench \
    --go-bin bin/mcp-shell-go.exe \
    --requests 400 --warmup 40 --concurrency 1,8 --json bench.json
"""
from __future__ import annotations

import argparse
import base64
import hashlib
import hmac
import http.client
import json
import os
import platform
import socket
import statistics
import subprocess
import sys
import tempfile
import threading
import time

SECRET = "bench-local-jwt-secret"


def free_port() -> int:
    s = socket.socket()
    s.bind(("127.0.0.1", 0))
    p = s.getsockname()[1]
    s.close()
    return p


def b64(raw: bytes) -> str:
    return base64.urlsafe_b64encode(raw).decode().rstrip("=")


def sign_local_jwt(aud: str, sub: str = "bench-user", exp_delta: int = 3600) -> str:
    header = b64(json.dumps({"alg": "HS256", "typ": "JWT"}, separators=(",", ":")).encode())
    now = int(time.time())
    claims = {
        "iss": aud.rsplit("/mcp", 1)[0],
        "aud": aud,
        "sub": sub,
        "email": sub + "@bench.local",
        "iat": now,
        "exp": now + exp_delta,
        "policies": ["mcp-shell", "mcp-shell-root"],
        "groups": ["admins"],
    }
    body = b64(json.dumps(claims, separators=(",", ":")).encode())
    sig = b64(hmac.new(SECRET.encode(), (header + "." + body).encode(), hashlib.sha256).digest())
    return header + "." + body + "." + sig


def find_bash() -> str:
    if os.name == "nt":
        for c in (r"C:/Program Files/Git/bin/bash.exe", r"C:/Program Files/Git/usr/bin/bash.exe"):
            if os.path.exists(c):
                return c
    for c in ("/bin/bash", "/usr/bin/bash"):
        if os.path.exists(c):
            return c
    return "bash"


def process_rss_mb(pid: int) -> float | None:
    try:
        if os.name == "nt":
            import ctypes

            PROCESS_QUERY_INFORMATION = 0x0400
            PROCESS_VM_READ = 0x0010

            class PROCESS_MEMORY_COUNTERS(ctypes.Structure):
                _fields_ = [
                    ("cb", ctypes.c_ulong),
                    ("PageFaultCount", ctypes.c_ulong),
                    ("PeakWorkingSetSize", ctypes.c_size_t),
                    ("WorkingSetSize", ctypes.c_size_t),
                    ("QuotaPeakPagedPoolUsage", ctypes.c_size_t),
                    ("QuotaPagedPoolUsage", ctypes.c_size_t),
                    ("QuotaPeakNonPagedPoolUsage", ctypes.c_size_t),
                    ("QuotaNonPagedPoolUsage", ctypes.c_size_t),
                    ("PagefileUsage", ctypes.c_size_t),
                    ("PeakPagefileUsage", ctypes.c_size_t),
                ]

            kernel32 = ctypes.windll.kernel32
            psapi = ctypes.windll.psapi
            h = kernel32.OpenProcess(PROCESS_QUERY_INFORMATION | PROCESS_VM_READ, False, pid)
            if not h:
                return None
            pmc = PROCESS_MEMORY_COUNTERS()
            pmc.cb = ctypes.sizeof(PROCESS_MEMORY_COUNTERS)
            ok = psapi.GetProcessMemoryInfo(h, ctypes.byref(pmc), pmc.cb)
            kernel32.CloseHandle(h)
            return round(pmc.WorkingSetSize / 1048576.0, 1) if ok else None
        with open(f"/proc/{pid}/status", encoding="utf-8") as fh:
            for line in fh:
                if line.startswith("VmRSS:"):
                    return round(int(line.split()[1]) / 1024.0, 1)
    except Exception:
        return None
    return None


def wait_health(port: int, timeout: float = 20.0) -> bool:
    deadline = time.time() + timeout
    while time.time() < deadline:
        try:
            conn = http.client.HTTPConnection("127.0.0.1", port, timeout=1)
            conn.request("GET", "/health")
            resp = conn.getresponse()
            resp.read()
            conn.close()
            if resp.status == 200:
                return True
        except Exception:
            time.sleep(0.15)
    return False


def build_requests(port: int, files_dir: str):
    """Return scenario name -> (method, path, body bytes, headers)."""
    token = sign_local_jwt("http://127.0.0.1:%d/mcp" % port)
    json_headers = {
        "Content-Type": "application/json",
        "Accept": "application/json",
        "Authorization": "Bearer " + token,
    }

    def rpc(payload):
        return ("POST", "/mcp", json.dumps(payload).encode(), json_headers)

    return {
        "health": ("GET", "/health", None, {}),
        "initialize": rpc({"jsonrpc": "2.0", "id": 1, "method": "initialize",
                           "params": {"protocolVersion": "2025-03-26", "capabilities": {},
                                      "clientInfo": {"name": "bench", "version": "1"}}}),
        "tools_list": rpc({"jsonrpc": "2.0", "id": 2, "method": "tools/list"}),
        "tools_call_list_files": rpc({"jsonrpc": "2.0", "id": 3, "method": "tools/call",
                                      "params": {"name": "list_files",
                                                 "arguments": {"path": files_dir}}}),
    }


def validate(scenario: str, status: int, body: bytes) -> bool:
    if status != 200:
        return False
    try:
        doc = json.loads(body)
    except Exception:
        return False
    if scenario == "health":
        return doc.get("ok") is True and doc.get("server") == "mcp-shell"
    if scenario == "initialize":
        return doc.get("result", {}).get("serverInfo", {}).get("name") == "mcp-shell-cloudiff"
    if scenario == "tools_list":
        return len(doc.get("result", {}).get("tools", [])) == 3
    if scenario == "tools_call_list_files":
        res = doc.get("result", {})
        if res.get("isError") is not False:
            return False
        inner = json.loads(res["content"][0]["text"])
        return inner.get("path") and "entries" in inner
    return True


def worker(port: int, req: tuple, count: int, latencies: list, errors: list, start_barrier: threading.Barrier):
    method, path, body, headers = req
    conn = None
    start_barrier.wait()
    for _ in range(count):
        t0 = time.perf_counter()
        try:
            for attempt in (0, 1):
                try:
                    if conn is None:
                        conn = http.client.HTTPConnection("127.0.0.1", port, timeout=10)
                    conn.request(method, path, body=body, headers=headers)
                    resp = conn.getresponse()
                    data = resp.read()
                    status = resp.status
                    break
                except Exception:
                    if conn is not None:
                        try:
                            conn.close()
                        except Exception:
                            pass
                    conn = None
                    if attempt == 1:
                        raise
            latencies.append((time.perf_counter() - t0) * 1000.0)
            if not validate(req_scenario[0], status, data):
                errors.append("invalid response %d" % status)
        except Exception as exc:  # noqa: BLE001
            errors.append(str(exc)[:120])
    if conn is not None:
        try:
            conn.close()
        except Exception:
            pass


def percentile(sorted_values: list[float], pct: float) -> float:
    if not sorted_values:
        return float("nan")
    k = max(0, min(len(sorted_values) - 1, int(round((pct / 100.0) * (len(sorted_values) - 1)))))
    return sorted_values[k]


req_scenario = ["health"]


def run_load(port: int, scenario: str, req: tuple, total: int, concurrency: int):
    req_scenario[0] = scenario
    per_worker = [total // concurrency + (1 if i < total % concurrency else 0) for i in range(concurrency)]
    latencies, errors = [], []
    barrier = threading.Barrier(concurrency)
    threads = [threading.Thread(target=worker, args=(port, req, n, latencies, errors, barrier))
               for n, n_ok in zip(per_worker, [1] * concurrency) if n > 0]
    t0 = time.perf_counter()
    for th in threads:
        th.start()
    for th in threads:
        th.join()
    elapsed = time.perf_counter() - t0
    samples = sorted(latencies)
    return {
        "scenario": scenario,
        "concurrency": concurrency,
        "requests": len(samples),
        "errors": len(errors),
        "error_sample": errors[:3],
        "elapsed_s": round(elapsed, 3),
        "rps": round(len(samples) / elapsed, 1) if elapsed > 0 and samples else 0.0,
        "mean_ms": round(statistics.mean(samples), 3) if samples else None,
        "p50_ms": round(percentile(samples, 50), 3) if samples else None,
        "p95_ms": round(percentile(samples, 95), 3) if samples else None,
        "p99_ms": round(percentile(samples, 99), 3) if samples else None,
    }


def start_server(name: str, cmd: list[str], cwd: str, cfg: dict, tmp: str):
    cfg_path = os.path.join(tmp, name + ".json")
    with open(cfg_path, "w", encoding="utf-8") as fh:
        json.dump(cfg, fh)
    log_path = os.path.join(tmp, name + ".log")
    log = open(log_path, "wb")
    proc = subprocess.Popen(cmd + ["--config", cfg_path], cwd=cwd, stdout=log, stderr=subprocess.STDOUT)
    return proc, log, log_path


def main() -> int:
    ap = argparse.ArgumentParser()
    ap.add_argument("--python-dir", required=True, help="directory with server.py + oauth_provider.py")
    ap.add_argument("--go-bin", required=True)
    ap.add_argument("--requests", type=int, default=400)
    ap.add_argument("--warmup", type=int, default=40)
    ap.add_argument("--concurrency", default="1,8")
    ap.add_argument("--json", default="")
    ap.add_argument("--only", default="", help="comma-separated scenario subset")
    args = ap.parse_args()
    args.python_dir = os.path.abspath(args.python_dir)
    args.go_bin = os.path.abspath(args.go_bin)

    concurrency_list = [int(x) for x in args.concurrency.split(",") if x.strip()]
    tmp = tempfile.mkdtemp(prefix="mcp-bench-")
    files_dir = os.path.join(tmp, "files")
    os.makedirs(files_dir)
    for i in range(10):
        with open(os.path.join(files_dir, "file%02d.txt" % i), "wb") as fh:
            fh.write(b"x")

    procs = []
    meta = {}
    try:
        for lang, cmd, cwd in (
            ("python", [sys.executable, os.path.join(args.python_dir, "server.py")], args.python_dir),
            ("go", [args.go_bin], tmp),
        ):
            port = free_port()
            cfg = {
                "bind": "127.0.0.1",
                "port": port,
                "openbao_addr": "http://127.0.0.1:9",
                "local_jwt_secret": SECRET,
                "public_base": "http://127.0.0.1:%d" % port,
                "oauth_scopes": ["openid", "profile", "email", "mcp", "offline_access"],
                "required_policy": "mcp-shell",
                "root_policy": "mcp-shell-root",
                "shell": find_bash(),
                "timeout": 10,
                "max_output": 65536,
                "access_groups": [],
                "root_users": [],
            }
            proc, log, log_path = start_server(lang, cmd, cwd, cfg, tmp)
            procs.append((proc, log))
            if not wait_health(port):
                print("server %s failed to start; log: %s" % (lang, log_path))
                print(open(log_path, "rb").read().decode("utf-8", "replace")[:3000])
                return 1
            meta[lang] = {"port": port, "cmd": cmd, "proc": proc, "files_dir": files_dir}
            time.sleep(0.2)

        scenarios = ["health", "initialize", "tools_list", "tools_call_list_files"]
        if args.only:
            wanted = [s.strip() for s in args.only.split(",") if s.strip()]
            scenarios = [s for s in scenarios if s in wanted]

        results = {"environment": {
            "platform": platform.platform(),
            "python": platform.python_version(),
            "go": subprocess.run([args.go_bin.replace("mcp-shell-go.exe", "nonexistent")] if False else ["go", "version"],
                                 capture_output=True, text=True).stdout.strip(),
            "requests": args.requests, "warmup": args.warmup,
            "concurrency": concurrency_list, "transport": "HTTP/1.1 keep-alive, 127.0.0.1, no TLS",
            "notes": "both servers: local_jwt_secret auth, unreachable openbao, same config",
        }, "runs": []}

        rss_idle = {lang: process_rss_mb(meta[lang]["proc"].pid) for lang in ("python", "go")}

        # Warmup each server/scenario once (sequentially).
        for lang in ("python", "go"):
            port = meta[lang]["port"]
            reqs = build_requests(port, files_dir)
            for sc in scenarios:
                for _ in range(min(args.warmup, 10)):
                    conn = http.client.HTTPConnection("127.0.0.1", port, timeout=10)
                    method, path, body, headers = reqs[sc]
                    conn.request(method, path, body=body, headers=headers)
                    r = conn.getresponse()
                    r.read()
                    conn.close()

        for c in concurrency_list:
            for sc in scenarios:
                for lang in ("python", "go"):
                    port = meta[lang]["port"]
                    reqs = build_requests(port, files_dir)
                    res = run_load(port, sc, reqs[sc], args.requests, c)
                    res["impl"] = lang
                    results["runs"].append(res)

        rss = {lang: process_rss_mb(meta[lang]["proc"].pid) for lang in ("python", "go")}
        results["rss_mb_idle"] = rss_idle
        results["rss_mb_after_runs"] = rss

        header = f"{'scenario':<24}{'conc':>5}{'impl':>8}{'n':>7}{'err':>5}{'rps':>10}{'p50 ms':>10}{'p95 ms':>10}{'p99 ms':>10}"
        print(header)
        print("-" * len(header))
        for r in results["runs"]:
            print(f"{r['scenario']:<24}{r['concurrency']:>5}{r['impl']:>8}{r['requests']:>7}{r['errors']:>5}"
                  f"{r['rps']:>10.1f}{r['p50_ms']:>10.3f}{r['p95_ms']:>10.3f}{r['p99_ms']:>10.3f}")
        print()
        for c in concurrency_list:
            for sc in scenarios:
                py = next(r for r in results["runs"] if r["impl"] == "python" and r["scenario"] == sc and r["concurrency"] == c)
                go = next(r for r in results["runs"] if r["impl"] == "go" and r["scenario"] == sc and r["concurrency"] == c)
                ratio = (go["rps"] / py["rps"]) if py["rps"] else float("inf")
                print(f"speedup {sc:<24} conc={c}: go/python rps = {ratio:.2f}x")
        print("rss_mb_idle:", rss_idle)
        print("rss_mb_after_runs:", rss)
        if args.json:
            with open(args.json, "w", encoding="utf-8") as fh:
                json.dump(results, fh, indent=2)
            print("json:", args.json)
        return 0
    finally:
        for proc, log in procs:
            try:
                proc.terminate()
                proc.wait(timeout=5)
            except Exception:
                try:
                    proc.kill()
                except Exception:
                    pass
            try:
                log.close()
            except Exception:
                pass


if __name__ == "__main__":
    sys.exit(main())
