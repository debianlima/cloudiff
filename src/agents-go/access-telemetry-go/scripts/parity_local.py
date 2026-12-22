#!/usr/bin/env python3
"""Local byte-for-byte API parity: Python implementation vs Go binary.

Starts both servers on 127.0.0.1 with the same SQLite snapshot, the same token
and the same allowlist, sends identical requests and compares status, selected
headers and body bytes. Exit code 0 only when every case matches (except the
explicitly documented invalid-days deviation).
"""
import argparse
import hashlib
import http.client
import json
import os
import subprocess
import sys
import tempfile
import time

TOKEN = "parity-local-token"
ALLOWED = "127.0.0.1"


def wait_port(port, timeout=15.0):
    deadline = time.time() + timeout
    while time.time() < deadline:
        try:
            c = http.client.HTTPConnection("127.0.0.1", port, timeout=1)
            c.request("GET", "/health")
            c.getresponse().read()
            c.close()
            return True
        except Exception:
            time.sleep(0.15)
    return False


def request(port, method, path, auth=None):
    c = http.client.HTTPConnection("127.0.0.1", port, timeout=20)
    headers = {}
    if auth is not None:
        headers["Authorization"] = auth
    try:
        c.request(method, path, headers=headers)
        r = c.getresponse()
        body = r.read()
        hdrs = {
            k.lower(): v
            for k, v in r.getheaders()
            if k.lower() in ("content-type", "cache-control", "x-content-type-options", "content-length")
        }
        return {"status": r.status, "reason": r.reason, "headers": hdrs, "body": body}
    except Exception as e:  # Python drops the connection on invalid days
        return {"error": f"{type(e).__name__}: {e}"}
    finally:
        c.close()


def diff(a, b):
    if "error" in a or "error" in b:
        if a.get("error") == b.get("error"):
            return None
        return f"error python={a.get('error')} go={b.get('error')}"
    out = []
    for k in ("status", "headers"):
        if a[k] != b[k]:
            out.append(f"{k}: python={a[k]} go={b[k]}")
    if a["body"] != b["body"]:
        n = min(len(a["body"]), len(b["body"]))
        idx = next((i for i in range(n) if a["body"][i] != b["body"][i]), n)
        out.append(
            f"body: len {len(a['body'])} vs {len(b['body'])}, first diff at {idx}: "
            f"python={a['body'][max(0, idx-60):idx+120]!r} go={b['body'][max(0, idx-60):idx+120]!r}"
        )
    return "; ".join(out) if out else None


def main():
    ap = argparse.ArgumentParser()
    ap.add_argument("--python-src", required=True)
    ap.add_argument("--go-bin", required=True)
    ap.add_argument("--db", required=True)
    ap.add_argument("--python-bin", default=sys.executable)
    args = ap.parse_args()

    tmpdir = tempfile.mkdtemp(prefix="access-parity-")
    pypy = os.path.join(os.path.abspath(args.python_src), "cloudif-access-api.py")
    go_bin = os.path.abspath(args.go_bin)
    py_port, go_port = 18310, 18311
    base_env = os.environ.copy()
    base_env.update(
        CLOUDIF_ACCESS_TOKEN=TOKEN,
        CLOUDIF_ACCESS_ALLOWED=ALLOWED,
        CLOUDIF_ACCESS_DB=os.path.abspath(args.db),
        CLOUDIF_ACCESS_HOST="127.0.0.1",
    )
    env_py = dict(base_env, CLOUDIF_ACCESS_PORT=str(py_port))
    env_go = dict(base_env, CLOUDIF_ACCESS_PORT=str(go_port))
    py_log = open(os.path.join(tmpdir, "python.log"), "wb")
    go_log = open(os.path.join(tmpdir, "go.log"), "wb")
    py = subprocess.Popen([args.python_bin, pypy], env=env_py, stdout=py_log, stderr=py_log)
    go = subprocess.Popen([go_bin, "api"], env=env_go, stdout=go_log, stderr=go_log)
    try:
        if not wait_port(py_port):
            print("python server did not start; see", py_log.name)
            print(open(py_log.name, "r", errors="replace").read()[-2000:])
            return 2
        if not wait_port(go_port):
            print("go server did not start; see", go_log.name)
            print(open(go_log.name, "r", errors="replace").read()[-2000:])
            return 2

        cases = [
            ("GET", "/health", None),
            ("GET", "/health?x=1", None),
            ("GET", "/health", "Bearer wrong"),
            ("POST", "/health", None),
            ("HEAD", "/health", None),
            ("GET", "/v1/summary", None),
            ("GET", "/v1/summary", "Bearer wrong"),
            ("GET", "/v1/summary", "Bearer " + TOKEN),
            ("GET", "/v1/summary?days=1", "Bearer " + TOKEN),
            ("GET", "/v1/summary?days=2", "Bearer " + TOKEN),
            ("GET", "/v1/summary?days=7", "Bearer " + TOKEN),
            ("GET", "/v1/summary?days=30", "Bearer " + TOKEN),
            ("GET", "/v1/summary?days=90", "Bearer " + TOKEN),
            ("GET", "/v1/summary?days=0", "Bearer " + TOKEN),
            ("GET", "/v1/summary?days=-5", "Bearer " + TOKEN),
            ("GET", "/v1/summary?days=100", "Bearer " + TOKEN),
            ("GET", "/v1/summary?days=", "Bearer " + TOKEN),
            ("GET", "/v1/summary?days=2&days=9", "Bearer " + TOKEN),
            ("GET", "/v1/summary?days=abc", "Bearer " + TOKEN),
            ("GET", "/v1/hosts?days=1", "Bearer " + TOKEN),
            ("GET", "/v1/hosts?days=7", "Bearer " + TOKEN),
            ("GET", "/v1/hosts?days=90", "Bearer " + TOKEN),
            ("GET", "/v1/routes?days=1", "Bearer " + TOKEN),
            ("GET", "/v1/routes?days=7", "Bearer " + TOKEN),
            ("GET", "/v1/routes?days=7&host=cloudiff.duckdns.org", "Bearer " + TOKEN),
            ("GET", "/v1/routes?days=7&host=doesnotexist", "Bearer " + TOKEN),
            ("GET", "/v1/routes?days=90&host=&host=chatapp.cloudiff.duckdns.org", "Bearer " + TOKEN),
            ("GET", "/v1/routes?days=1&host=cloudiff.duckdns.org", "Bearer " + TOKEN),
            ("GET", "/nope", None),
            ("GET", "/nope", "Bearer " + TOKEN),
            ("GET", "/health/", None),
            ("GET", "/health/", "Bearer " + TOKEN),
            ("GET", "/", "Bearer " + TOKEN),
            ("GET", "/v1/summary?days=abc&host=x", "Bearer " + TOKEN),
        ]
        unexpected = 0
        expected_diffs = 0
        matches = 0
        for method, path, auth in cases:
            a = request(py_port, method, path, auth)
            b = request(go_port, method, path, auth)
            d = diff(a, b)
            label = f"{method} {path} auth={'yes' if auth else 'no'}"
            if d is None:
                matches += 1
                print(f"MATCH  {label} status={a.get('status')} len={len(a.get('body', b''))}")
            elif path == "/v1/summary?days=abc" or path == "/v1/summary?days=abc&host=x":
                expected_diffs += 1
                print(f"EXPECTED_DIFF {label}: {d[:200]}")
            else:
                unexpected += 1
                print(f"DIFF   {label}: {d[:800]}")
        print(json.dumps({"matches": matches, "expected_diffs": expected_diffs, "unexpected": unexpected}))
        return 0 if unexpected == 0 else 1
    finally:
        for p in (py, go):
            p.terminate()
        for p in (py, go):
            try:
                p.wait(timeout=5)
            except Exception:
                p.kill()
        py_log.close()
        go_log.close()


if __name__ == "__main__":
    sys.exit(main())
