#!/usr/bin/env python3
"""Capture/compare live API responses around the cutover (run as root).

Usage:
  cutover_check.py capture <file>   # unsandboxed Python oracle on live DB
  cutover_check.py compare <file>   # Go production API vs captured responses

The token is read from /etc/cloudif/access-telemetry.env and never printed.
"""
import base64
import http.client
import json
import os
import subprocess
import sys
import time

ENV_FILE = "/etc/cloudif/access-telemetry.env"
PY_API = "/srv/cloudif/app-pointers/access-telemetry-current/cloudif-access-api.py"
PROD_HOST, PROD_PORT = "10.62.91.25", 18210
ORACLE_PORT = 18214
PATHS = [
    "/health",
    "/v1/summary?days=1",
    "/v1/summary?days=2",
    "/v1/summary?days=7",
    "/v1/summary?days=90",
    "/v1/hosts?days=1",
    "/v1/hosts?days=7",
    "/v1/hosts?days=90",
    "/v1/routes?days=1",
    "/v1/routes?days=7",
    "/v1/routes?days=90",
    "/v1/routes?days=7&host=cloudiff.duckdns.org",
    "/v1/routes?days=1&host=chatapp.cloudiff.duckdns.org",
]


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


def call(host, port, path, token):
    c = http.client.HTTPConnection(host, port, timeout=30)
    headers = {}
    if path.startswith("/v1/"):
        headers["Authorization"] = "Bearer " + token
    try:
        c.request("GET", path, headers=headers)
        r = c.getresponse()
        body = r.read()
        return {"status": r.status, "body": base64.b64encode(body).decode()}
    finally:
        c.close()


def wait_port(port, timeout=10):
    deadline = time.time() + timeout
    while time.time() < deadline:
        try:
            c = http.client.HTTPConnection("127.0.0.1", port, timeout=2)
            c.request("GET", "/health")
            r = c.getresponse()
            r.read()
            c.close()
            if r.status == 200:
                return True
        except Exception:
            pass
        time.sleep(0.1)
    return False


def capture(path):
    env = parse_env_file(ENV_FILE)
    token = env["CLOUDIF_ACCESS_TOKEN"]
    child_env = dict(env, CLOUDIF_ACCESS_HOST="127.0.0.1", CLOUDIF_ACCESS_PORT=str(ORACLE_PORT),
                     CLOUDIF_ACCESS_ALLOWED="127.0.0.1")
    log = open("/var/lib/cloudif/access-telemetry-go-stage/oracle-python.log", "wb")
    proc = subprocess.Popen([sys.executable, PY_API], env=child_env, stdout=log, stderr=log)
    try:
        if not wait_port(ORACLE_PORT):
            raise SystemExit("python oracle did not start")
        data = {p: call("127.0.0.1", ORACLE_PORT, p, token) for p in PATHS}
        out = {"captured_at": time.strftime("%Y-%m-%dT%H:%M:%SZ", time.gmtime()),
               "health": call("127.0.0.1", ORACLE_PORT, "/health", token), "responses": data}
        with open(path, "w", encoding="utf-8") as fh:
            json.dump(out, fh)
        os.chmod(path, 0o600)
        print(json.dumps({"captured": len(data), "file": path, "health_b64_len": len(out["health"]["body"])}))
    finally:
        proc.terminate()
        try:
            proc.wait(timeout=5)
        except Exception:
            proc.kill()
        log.close()


def compare(path):
    env = parse_env_file(ENV_FILE)
    token = env["CLOUDIF_ACCESS_TOKEN"]
    with open(path, "r", encoding="utf-8") as fh:
        saved = json.load(fh)
    matches, diffs = 0, []
    for p in PATHS:
        cur = call(PROD_HOST, PROD_PORT, p, token)
        want = saved["responses"][p]
        if cur == want:
            matches += 1
        else:
            diff = []
            if cur["status"] != want["status"]:
                diff.append(f"status {want['status']} vs {cur['status']}")
            if cur["body"] != want["body"]:
                a = base64.b64decode(want["body"])
                b = base64.b64decode(cur["body"])
                n = min(len(a), len(b))
                idx = next((i for i in range(n) if a[i] != b[i]), n)
                diff.append(f"body len {len(a)} vs {len(b)} first diff {idx}: {a[max(0,idx-40):idx+80]!r} vs {b[max(0,idx-40):idx+80]!r}")
            diffs.append({"path": p, "diff": "; ".join(diff)})
    print(json.dumps({"matches": matches, "total": len(PATHS), "diffs": diffs,
                      "ok": not diffs, "compared_at": time.strftime("%Y-%m-%dT%H:%M:%SZ", time.gmtime())}))
    return 0 if not diffs else 1


if __name__ == "__main__":
    if len(sys.argv) != 3 or sys.argv[1] not in ("capture", "compare"):
        print(__doc__)
        sys.exit(2)
    if os.geteuid() != 0:
        print("run as root", file=sys.stderr)
        sys.exit(2)
    sys.exit(capture(sys.argv[2]) if sys.argv[1] == "capture" else compare(sys.argv[2]))
