#!/usr/bin/env python3
"""API parity on the edge: Python code vs Go stage binary (run as root).

Two comparisons:
  1. Go stage (127.0.0.1:18211, spawned here) vs a fresh unsandboxed Python
     process (127.0.0.1:18212) reading the same DB/token: the code-level oracle.
  2. Live Python service (10.62.91.25:18210, systemd sandbox) vs Go stage:
     records pre-existing sandbox failures (`disk I/O error` on large GROUP BY
     because the Python unit has ProtectSystem=strict without PrivateTmp) as
     `live_python_errors`, not as parity mismatches.

No secret is printed.
"""
import http.client
import json
import os
import subprocess
import sys
import time

ENV_FILE = "/etc/cloudif/access-telemetry.env"
GO_BIN = "/home/cloudiff/access-go-stage/cloudif-access-telemetry"
PY_API = "/srv/cloudif/app-pointers/access-telemetry-current/cloudif-access-api.py"
PY_HOST, PY_PORT = "10.62.91.25", 18210
GO_PORT, PY2_PORT = 18211, 18212
DOCS = "/var/lib/cloudif/access-telemetry-go-stage"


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


def request(host, port, method, path, auth=None):
    c = http.client.HTTPConnection(host, port, timeout=25)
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
        return {"status": r.status, "headers": hdrs, "body": body}
    except Exception as e:
        return {"error": f"{type(e).__name__}: {e}"}
    finally:
        c.close()


def diff(a, b):
    if "error" in a or "error" in b:
        if a.get("error") == b.get("error"):
            return None
        return f"error python={a.get('error')} go={b.get('error')}"
    out = []
    if a["status"] != b["status"]:
        out.append(f"status python={a['status']} go={b['status']}")
    if a["headers"] != b["headers"]:
        out.append(f"headers python={a['headers']} go={b['headers']}")
    if a["body"] != b["body"]:
        n = min(len(a["body"]), len(b["body"]))
        idx = next((i for i in range(n) if a["body"][i] != b["body"][i]), n)
        out.append(
            f"body len {len(a['body'])} vs {len(b['body'])} first diff {idx}: "
            f"py={a['body'][max(0,idx-50):idx+100]!r} go={b['body'][max(0,idx-50):idx+100]!r}"
        )
    return "; ".join(out) if out else None


def wait_port(host, port, token, timeout=12.0):
    deadline = time.time() + timeout
    while time.time() < deadline:
        r = request(host, port, "GET", "/health")
        if r.get("status") == 200:
            return True
        time.sleep(0.1)
    return False


def main():
    if os.geteuid() != 0:
        print("run as root", file=sys.stderr)
        return 2
    env = parse_env_file(ENV_FILE)
    token = env["CLOUDIF_ACCESS_TOKEN"]
    db = env["CLOUDIF_ACCESS_DB"]
    go_env = dict(env, CLOUDIF_ACCESS_HOST="127.0.0.1", CLOUDIF_ACCESS_PORT=str(GO_PORT),
                  CLOUDIF_ACCESS_DB=db, CLOUDIF_ACCESS_ALLOWED="127.0.0.1,10.62.91.25")
    py2_env = dict(env, CLOUDIF_ACCESS_HOST="127.0.0.1", CLOUDIF_ACCESS_PORT=str(PY2_PORT),
                   CLOUDIF_ACCESS_DB=db, CLOUDIF_ACCESS_ALLOWED="127.0.0.1")
    go_log = open(os.path.join(DOCS, "go-stage-api.log"), "wb")
    py2_log = open(os.path.join(DOCS, "python-stage-api.log"), "wb")
    go = subprocess.Popen([GO_BIN, "api"], env=go_env, stdout=go_log, stderr=go_log)
    py2 = subprocess.Popen([sys.executable, PY_API], env=py2_env, stdout=py2_log, stderr=py2_log)
    try:
        if not wait_port("127.0.0.1", GO_PORT, token):
            print("go stage did not start")
            print(open(os.path.join(DOCS, "go-stage-api.log"), errors="replace").read()[-1000:])
            return 2
        if not wait_port("127.0.0.1", PY2_PORT, token):
            print("python oracle did not start")
            print(open(os.path.join(DOCS, "python-stage-api.log"), errors="replace").read()[-1000:])
            return 2

        def call(host, port, method, path, auth):
            headers_auth = None
            if auth == "token":
                headers_auth = "Bearer " + token
            elif auth != "none":
                headers_auth = auth
            return request(host, port, method, path, auth=headers_auth)

        real_hosts = []
        a = request("127.0.0.1", PY2_PORT, "GET", "/v1/hosts?days=7", auth="Bearer " + token)
        if a.get("status") == 200:
            try:
                real_hosts = [h["host"] for h in json.loads(a["body"])["hosts"][:2]]
            except Exception:
                pass

        cases = [
            ("GET", "/health", "none"),
            ("GET", "/health?x=1", "none"),
            ("GET", "/health", "Bearer wrong"),
            ("POST", "/health", "none"),
            ("HEAD", "/health", "none"),
            ("GET", "/v1/summary", "none"),
            ("GET", "/v1/summary", "Bearer wrong"),
            ("GET", "/v1/summary", "token"),
            ("GET", "/v1/summary?days=1", "token"),
            ("GET", "/v1/summary?days=2", "token"),
            ("GET", "/v1/summary?days=7", "token"),
            ("GET", "/v1/summary?days=30", "token"),
            ("GET", "/v1/summary?days=90", "token"),
            ("GET", "/v1/summary?days=0", "token"),
            ("GET", "/v1/summary?days=-5", "token"),
            ("GET", "/v1/summary?days=100", "token"),
            ("GET", "/v1/summary?days=", "token"),
            ("GET", "/v1/summary?days=2&days=9", "token"),
            ("GET", "/v1/summary?days=abc", "token"),
            ("GET", "/v1/hosts?days=1", "token"),
            ("GET", "/v1/hosts?days=7", "token"),
            ("GET", "/v1/hosts?days=90", "token"),
            ("GET", "/v1/routes?days=1", "token"),
            ("GET", "/v1/routes?days=7", "token"),
            ("GET", "/v1/routes?days=90", "token"),
            ("GET", "/v1/routes?days=1&host=doesnotexist", "token"),
            ("GET", "/nope", "none"),
            ("GET", "/nope", "token"),
            ("GET", "/health/", "none"),
            ("GET", "/health/", "token"),
            ("GET", "/", "token"),
            ("GET", "/v1/summary?days=abc&host=x", "token"),
        ]
        for h in real_hosts:
            cases.append(("GET", "/v1/routes?days=7&host=" + h, "token"))
            cases.append(("GET", "/v1/routes?days=1&host=" + h + "&days=3", "token"))

        before = request(PY_HOST, PY_PORT, "GET", "/health")["body"]

        matches = expected_diffs = unexpected = live_python_errors = live_same = 0
        lines = []
        live_lines = []
        for method, path, auth in cases:
            oracle = call("127.0.0.1", PY2_PORT, method, path, auth)
            goresp = call("127.0.0.1", GO_PORT, method, path, auth)
            d = diff(oracle, goresp)
            label = f"{method} {path} auth={auth}"
            if d is None:
                matches += 1
                lines.append(f"MATCH  {label} status={oracle.get('status')} len={len(oracle.get('body', b''))}")
            elif path.startswith("/v1/summary?days=abc"):
                expected_diffs += 1
                lines.append(f"EXPECTED_DIFF {label}: {d[:220]}")
            else:
                unexpected += 1
                lines.append(f"DIFF   {label}: {d[:800]}")
            # Informational: live sandboxed Python vs Go.
            live = call(PY_HOST, PY_PORT, method, path, auth)
            if "error" in live or (isinstance(live.get("body"), bytes) and live.get("status") in (None, 0)):
                live_python_errors += 1
                live_lines.append(f"LIVE_PY_ERROR {label}: {live.get('error')}")
            elif diff(live, goresp) is None:
                live_same += 1
            else:
                live_lines.append(f"LIVE_DIFF {label}: {(diff(live, goresp) or '')[:300]}")

        after = request(PY_HOST, PY_PORT, "GET", "/health")["body"]
        db_stable = before == after
        for line in lines:
            print(line)
        print("--- live sandboxed Python vs Go (informational) ---")
        for line in live_lines:
            print(line[:300])
        summary = {
            "code_parity": {"matches": matches, "expected_diffs": expected_diffs, "unexpected": unexpected},
            "live_sandbox_check": {"same": live_same, "live_python_errors": live_python_errors,
                                   "db_stable_during_test": db_stable},
            "real_hosts_tested": real_hosts,
            "ok": unexpected == 0 and db_stable,
        }
        print(json.dumps(summary))
        return 0 if summary["ok"] else 1
    finally:
        for p in (go, py2):
            p.terminate()
        for p in (go, py2):
            try:
                p.wait(timeout=5)
            except Exception:
                p.kill()
        go_log.close()
        py2_log.close()


if __name__ == "__main__":
    sys.exit(main())
