#!/usr/bin/env python3
"""API benchmark + body parity on the edge: live Python vs Go stage binary.

Run as root. Spawns the Go binary on 127.0.0.1:18211 with the production DB
(read-only), token and allowlist; leaves the Python service on 10.62.91.25:18210
untouched. Every response body is hashed and compared with the Python baseline.
"""
import concurrent.futures
import hashlib
import http.client
import json
import os
import statistics
import subprocess
import sys
import threading
import time

ENV_FILE = "/etc/cloudif/access-telemetry.env"
GO_BIN = "/home/cloudiff/access-go-stage/cloudif-access-telemetry"
PY_HOST, PY_PORT = "10.62.91.25", 18210
GO_PORT = 18211
DOCS = "/var/lib/cloudif/access-telemetry-go-stage"
ENDPOINTS = ["/health", "/v1/summary?days=2", "/v1/hosts?days=1", "/v1/routes?days=1"]


def parse_env_file(path):
    env = {}
    with open(path, "r", encoding="utf-8") as fh:
        for line in fh:
            line = line.strip()
            if not line or line.startswith("#") or "=" not in line:
                continue
            k, v = line.split("=", 1)
            v = v.strip()
            if len(v) >= 2 and v[0] == v[-1] and v[0] in "\"'":
                v = v[1:-1]
            env[k.strip()] = v
    return env


def rss(pid):
    out = {}
    try:
        with open(f"/proc/{pid}/status") as fh:
            for line in fh:
                if line.startswith(("VmRSS:", "VmHWM:")):
                    k, v = line.split(":", 1)
                    out[k] = int(v.split()[0])
    except Exception:
        pass
    return out


def one(host, port, path, token):
    t0 = time.perf_counter()
    c = http.client.HTTPConnection(host, port, timeout=30)
    try:
        headers = {}
        if path != "/health":
            headers["Authorization"] = "Bearer " + token
        c.request("GET", path, headers=headers)
        r = c.getresponse()
        body = r.read()
        dt = (time.perf_counter() - t0) * 1000.0
        return dt, r.status, hashlib.sha256(body).hexdigest(), len(body)
    except Exception as e:
        return (time.perf_counter() - t0) * 1000.0, 0, "ERR:" + type(e).__name__, 0
    finally:
        c.close()


def pct(sorted_vals, p):
    if not sorted_vals:
        return 0.0
    k = min(len(sorted_vals) - 1, max(0, int(round(p / 100.0 * (len(sorted_vals) - 1)))))
    return sorted_vals[k]


def summarize(lat, errors):
    lat = sorted(lat)
    return {
        "n": len(lat),
        "errors": errors,
        "mean_ms": round(statistics.fmean(lat), 3) if lat else 0,
        "p50_ms": round(pct(lat, 50), 3),
        "p95_ms": round(pct(lat, 95), 3),
        "p99_ms": round(pct(lat, 99), 3),
        "max_ms": round(lat[-1], 3) if lat else 0,
    }


def bench_sequential(host, port, token, n=60):
    res = {}
    for path in ENDPOINTS:
        for _ in range(5):
            one(host, port, path, token)
        lat, errors, hashes = [], 0, set()
        t0 = time.perf_counter()
        for _ in range(n):
            dt, status, sha, _ = one(host, port, path, token)
            lat.append(dt)
            if status != 200 or sha.startswith("ERR"):
                errors += 1
            hashes.add(sha)
        wall = time.perf_counter() - t0
        s = summarize(lat, errors)
        s["rps"] = round(n / wall, 1)
        s["body_sha256"] = sorted(hashes)
        res[path] = s
    return res


def bench_mixed(host, port, token, concurrency, total=240):
    lat, errors, mismatches = [], 0, 0
    expected = {}
    # Baseline body hashes from a sequential Python-equivalent probe.
    for path in ENDPOINTS:
        _, status, sha, _ = one(PY_HOST, PY_PORT, path, token)
        expected[path] = sha
    lock = threading.Lock()
    counter = {"i": 0}

    def worker():
        local_lat, local_err, local_mis = [], 0, 0
        while True:
            with lock:
                i = counter["i"]
                if i >= total:
                    break
                counter["i"] = i + 1
            path = ENDPOINTS[i % len(ENDPOINTS)]
            dt, status, sha, _ = one(host, port, path, token)
            local_lat.append(dt)
            if status != 200 or sha.startswith("ERR"):
                local_err += 1
            elif sha != expected[path]:
                local_mis += 1
        with lock:
            lat.extend(local_lat)
            nonlocal errors, mismatches
            errors += local_err
            mismatches += local_mis

    t0 = time.perf_counter()
    with concurrent.futures.ThreadPoolExecutor(max_workers=concurrency) as ex:
        for _ in range(concurrency):
            ex.submit(worker)
    wall = time.perf_counter() - t0
    s = summarize(lat, errors)
    s["rps"] = round(total / wall, 1)
    s["body_mismatches"] = mismatches
    s["concurrency"] = concurrency
    return s


def wait_go():
    deadline = time.time() + 10
    while time.time() < deadline:
        try:
            _, status, _, _ = one("127.0.0.1", GO_PORT, "/health", "")
            if status == 200:
                return True
        except Exception:
            pass
        time.sleep(0.1)
    return False


def main():
    if os.geteuid() != 0:
        print("run as root", file=sys.stderr)
        return 2
    env = parse_env_file(ENV_FILE)
    token = env["CLOUDIF_ACCESS_TOKEN"]
    go_env = dict(env)
    go_env.update(CLOUDIF_ACCESS_HOST="127.0.0.1", CLOUDIF_ACCESS_PORT=str(GO_PORT),
                  CLOUDIF_ACCESS_ALLOWED="127.0.0.1,10.62.91.25")
    log = open(os.path.join(DOCS, "go-stage-bench.log"), "wb")
    go = subprocess.Popen([GO_BIN, "api"], env=go_env, stdout=log, stderr=log)
    try:
        if not wait_go():
            print("go stage did not start")
            return 2
        py_pid = int(subprocess.check_output(
            ["systemctl", "show", "-p", "MainPID", "--value", "cloudif-access-api.service"]).strip())
        py_rss_before, go_rss_before = rss(py_pid), rss(go.pid)

        report = {"python_pid": py_pid, "go_pid": go.pid,
                  "rss_before_kb": {"python": py_rss_before, "go": go_rss_before}}
        report["sequential"] = {
            "python": bench_sequential(PY_HOST, PY_PORT, token),
            "go": bench_sequential("127.0.0.1", GO_PORT, token),
        }
        # Verify Go sequential hashes equal Python's.
        parity = {}
        for path in ENDPOINTS:
            py_sha = report["sequential"]["python"][path]["body_sha256"]
            go_sha = report["sequential"]["go"][path]["body_sha256"]
            parity[path] = py_sha == go_sha
        report["sequential_body_parity"] = parity
        report["mixed"] = {"python": [], "go": []}
        for conc in (1, 8, 32):
            report["mixed"]["python"].append(bench_mixed(PY_HOST, PY_PORT, token, conc))
            report["mixed"]["go"].append(bench_mixed("127.0.0.1", GO_PORT, token, conc))
        report["rss_after_kb"] = {"python": rss(py_pid), "go": rss(go.pid)}
        report["ok"] = all(parity.values()) and all(
            c["errors"] == 0 and c["body_mismatches"] == 0 for c in report["mixed"]["go"])
        print(json.dumps(report, indent=1))
        return 0 if report["ok"] else 1
    finally:
        go.terminate()
        try:
            go.wait(timeout=5)
        except Exception:
            go.kill()
        log.close()


if __name__ == "__main__":
    sys.exit(main())
