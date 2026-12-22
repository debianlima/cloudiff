#!/usr/bin/env python3
"""Parity + benchmark harness for cloudif-remote-gateway-sync (Python vs Go).

Runs on the Linux edge host as root. Never touches production paths: the
reference Python script is copied with only its ENV/CACHE constants rewritten
to a private work dir, and both implementations talk to a local fixture HTTP
server.
"""
import base64
import hashlib
import importlib.util
import json
import os
import random
import re
import shutil
import signal
import socket
import subprocess
import sys
import threading
import time
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer
from pathlib import Path

GO_BIN = Path(sys.argv[1] if len(sys.argv) > 1 else '/tmp/rgs/cloudif-remote-gateway-sync')
PY_SRC = Path(sys.argv[2] if len(sys.argv) > 2 else '/usr/local/libexec/cloudif-remote-gateway-sync.py')
WORK = Path(sys.argv[3] if len(sys.argv) > 3 else '/tmp/rgs-parity')
GROUP = 'cloudif-authz'


def make_key(seed: int = 1) -> tuple[str, str]:
    rnd = random.Random(seed)
    blob = b'\x00\x00\x00\x0bssh-ed25519' + b'\x00\x00\x00 ' + bytes(rnd.randrange(256) for _ in range(32))
    b64 = base64.b64encode(blob).decode()
    fp = 'SHA256:' + base64.b64encode(hashlib.sha256(blob).digest()).decode().rstrip('=')
    return 'ssh-ed25519 ' + b64 + ' cloudiff-temporary-remote-access', fp


TARGETS_FULL = json.dumps([
    {"id": "forgejo_ssh", "label": "Forgejo · Git por SSH", "connector": "direct",
     "gateway_host": "10.62.91.2", "gateway_port": 2222, "upstream_host": "10.62.91.2",
     "upstream_port": 2222, "local_port": 12222, "auth": "Chave SSH cadastrada no Forgejo"},
    {"id": "postgres", "label": "PostgreSQL / Supabase", "connector": "hospedagem",
     "gateway_host": "127.0.0.1", "gateway_port": 54403, "upstream_host": "127.0.0.1",
     "upstream_port": 54403, "local_port": 15432, "auth": "Credencial PostgreSQL do projeto"},
], separators=(',', ':'))

KEY1, FP1 = make_key(1)
KEY2, FP2 = make_key(2)
KEY3, FP3 = make_key(3)

ROW_FULL = {"gateway_user": "cifremote173", "lease_id": "rga_9ad17a45a775475993450afd",
            "project_slug": "cpuhub", "ssh_public_key": KEY1, "ssh_fingerprint": FP1,
            "targets_json": TARGETS_FULL, "expires_at": 1797820174,
            "actor": "alice", "status": "active", "created_at": 1797819374, "updated_at": 1797819374}
ROW_MIN = {"gateway_user": "cifremote002", "ssh_public_key": KEY2, "targets_json": "[]"}
ROW_EXTRA = {"gateway_user": "cifremote080", "lease_id": "rga_b", "project_slug": "laboratorio-de-hardware",
             "ssh_public_key": KEY3, "ssh_fingerprint": FP3,
             "targets_json": json.dumps([{"id": "forgejo_ssh", "label": "Forgejo · Git por SSH", "gateway_host": "10.62.91.2", "gateway_port": 2222}], separators=(',', ':')),
             "expires_at": 1788824888, "status": "active", "extra": {"nested": [1, 2, 3]}}
ROW_SKIP_NO_KEY = {"gateway_user": "cifremote003", "targets_json": "[]"}
ROW_SKIP_EMPTY_KEY = {"gateway_user": "cifremote004", "ssh_public_key": "", "targets_json": "[]"}
ROW_SKIP_NO_TARGETS = {"gateway_user": "cifremote005", "ssh_public_key": KEY2}

# Scenario table: (name, http_status, body_bytes or None, expect_ok)
SCENARIOS = [
    ("ok_empty", 200, json.dumps({"ok": True, "leases": [], "secrets_exposed": False}), True),
    ("ok_rows", 200, json.dumps({"ok": True, "secrets_exposed": False,
                                 "leases": [ROW_FULL, ROW_MIN, ROW_EXTRA, ROW_SKIP_NO_KEY, ROW_SKIP_EMPTY_KEY, ROW_SKIP_NO_TARGETS]}), True),
    ("ok_truthy_ok", 200, json.dumps({"ok": 1, "secrets_exposed": False, "leases": [ROW_MIN]}), True),
    ("ok_extra_top_keys", 200, json.dumps({"ok": True, "secrets_exposed": False, "warning": "x", "leases": [ROW_FULL], "gateway": {"enabled": True}}), True),
    ("ok_leases_missing", 200, json.dumps({"ok": True, "secrets_exposed": False}), True),
    ("ok_leases_null", 200, json.dumps({"ok": True, "secrets_exposed": False, "leases": None}), True),
    ("ok_leases_empty_dict", 200, json.dumps({"ok": True, "secrets_exposed": False, "leases": {}}), True),
    ("err_ok_false", 200, json.dumps({"ok": False, "secrets_exposed": False, "leases": []}), False),
    ("err_ok_missing", 200, json.dumps({"secrets_exposed": False, "leases": []}), False),
    ("err_ok_zero", 200, json.dumps({"ok": 0, "secrets_exposed": False, "leases": []}), False),
    ("err_secrets_true", 200, json.dumps({"ok": True, "secrets_exposed": True, "leases": []}), False),
    ("err_secrets_missing", 200, json.dumps({"ok": True, "leases": []}), False),
    ("err_secrets_zero", 200, json.dumps({"ok": True, "secrets_exposed": 0, "leases": []}), False),
    ("err_top_array", 200, json.dumps([]), False),
    ("err_top_string", 200, json.dumps("hello"), False),
    ("err_bad_json", 200, "<html>not json</html>", False),
    ("err_empty_body", 200, "", False),
    ("err_http_403", 403, json.dumps({"ok": False, "error": "internal_denied"}), False),
    ("err_http_500", 500, "boom", False),
    ("err_http_503", 503, json.dumps({"ok": False, "error": "gateway_state_unavailable"}), False),
    ("err_leases_dict", 200, json.dumps({"ok": True, "secrets_exposed": False, "leases": {"a": 1}}), False),
    ("err_leases_string", 200, json.dumps({"ok": True, "secrets_exposed": False, "leases": "abc"}), False),
    ("err_row_not_object", 200, json.dumps({"ok": True, "secrets_exposed": False, "leases": ["x"]}), False),
    ("err_row_number", 200, json.dumps({"ok": True, "secrets_exposed": False, "leases": [7]}), False),
    ("err_redirect_loop", 302, None, False),  # handled specially below
]

current = {"status": 200, "body": b"", "location": None}


class Handler(BaseHTTPRequestHandler):
    def log_message(self, *a):
        pass

    def do_GET(self):
        if self.path == "/__scenario":
            return
        body = current["body"]
        if current["status"] in (301, 302, 303, 307, 308) and current.get("location"):
            self.send_response(current["status"])
            self.send_header("Location", current["location"])
            self.send_header("Content-Length", "0")
            self.end_headers()
            return
        self.send_response(current["status"])
        self.send_header("Content-Type", "application/json")
        self.send_header("Content-Length", str(len(body)))
        self.end_headers()
        self.wfile.write(body)


def free_port() -> int:
    s = socket.socket()
    s.bind(("127.0.0.1", 0))
    p = s.getsockname()[1]
    s.close()
    return p


def patch_python(src: Path, dst: Path, env_path: Path, cache_path: Path) -> str:
    text = src.read_text()
    old = "ENV=Path('/etc/cloudif/remote-gateway.env');CACHE=Path('/run/cloudif-remote/leases.json')"
    new = f"ENV=Path({str(env_path)!r});CACHE=Path({str(cache_path)!r})"
    assert text.count(old) == 1, "python reference header changed; cannot patch"
    dst.write_text(text.replace(old, new))
    dst.chmod(0o755)
    return new


def run_go(env_file: Path, cache: Path, status: int, body: bytes, expect_ok: bool, timeout_s: float = 4.0):
    group = GROUP if os.geteuid() == 0 else ""
    cmd = [str(GO_BIN), "-env-file", str(env_file), "-cache-file", str(cache),
           "-group", group, "-once", "-timeout", f"{timeout_s}s"]
    cp = subprocess.run(cmd, capture_output=True, text=True, timeout=timeout_s + 5)
    return cp.returncode, cp.stdout, cp.stderr


def run_py(sync_ref: Path, cache: Path, timeout_s: float = 1.5):
    env = dict(os.environ, PYTHONDONTWRITEBYTECODE="1")
    p = subprocess.Popen([sys.executable, str(sync_ref)], stdout=subprocess.PIPE, stderr=subprocess.PIPE,
                         text=True, env=env)
    deadline = time.time() + timeout_s
    out = ""
    try:
        # wait for either a stdout line (error) or the cache file (success)
        while time.time() < deadline:
            if cache.exists() and cache.stat().st_size > 0:
                time.sleep(0.05)
                break
            if p.poll() is not None:
                break
            time.sleep(0.02)
    finally:
        p.send_signal(signal.SIGTERM)
        try:
            out, _ = p.communicate(timeout=2)
        except subprocess.TimeoutExpired:
            p.kill()
            out, _ = p.communicate()
    lines = [ln for ln in out.splitlines() if ln.strip()]
    return (lines[0] if lines else ""), lines


def class_from_line(line: str) -> str:
    return line.split("=", 1)[1] if "=" in line else ""


def canonical(doc) -> bytes:
    return json.dumps(doc, sort_keys=True, separators=(",", ":"), ensure_ascii=True).encode()


def main() -> int:
    if WORK.exists():
        shutil.rmtree(WORK)
    WORK.mkdir(parents=True, mode=0o700)
    env_file = WORK / "remote-gateway.env"
    port = free_port()
    env_file.write_text(f"CLOUDIF_REMOTE_PORTAL_INTERNAL_URL=http://127.0.0.1:{port}\nCLOUDIF_REMOTE_GATEWAY_TOKEN=parity-token\n")
    env_file.chmod(0o600)

    srv = ThreadingHTTPServer(("127.0.0.1", port), Handler)
    threading.Thread(target=srv.serve_forever, daemon=True).start()

    results = []
    failures = 0
    for i, (name, status, body, expect_ok) in enumerate(SCENARIOS):
        if isinstance(body, str):
            body_b = body.encode()
        else:
            body_b = body
        current.update(status=status, body=body_b)
        if name == "err_redirect_loop":
            current.update(status=302, location="/cloudiff/portal/internal/remote-ssh/active-users")
        else:
            current.update(location=None)

        go_cache = WORK / f"go_{i}" / "leases.json"
        py_cache = WORK / f"py_{i}" / "leases.json"
        sync_ref = WORK / "sync_ref.py"
        patch_python(PY_SRC, sync_ref, env_file, py_cache)

        t0 = time.perf_counter()
        go_rc, go_out, go_err = run_go(env_file, go_cache, status, body_b, expect_ok)
        go_ms = (time.perf_counter() - t0) * 1000
        go_line = next((ln for ln in go_out.splitlines() if ln.strip()), "")

        t0 = time.perf_counter()
        py_line, py_lines = run_py(sync_ref, py_cache)
        py_ms = (time.perf_counter() - t0) * 1000

        go_doc = json.loads(go_cache.read_text()) if go_cache.exists() else None
        py_doc = json.loads(py_cache.read_text()) if py_cache.exists() else None
        go_cls, py_cls = class_from_line(go_line), class_from_line(py_line)

        raw_equal = None
        checks = {
            "cache_presence": (go_doc is None) == (py_doc is None),
            "leases_equal": (go_doc or {}).get("leases") == (py_doc or {}).get("leases"),
            "fetched_ok": True,
            "stdout_class": True,
            "stderr_empty": go_err == "",
        }
        if go_doc and py_doc:
            checks["fetched_ok"] = abs(go_doc["fetched_at"] - py_doc["fetched_at"]) <= 2
            checks["row_keysets"] = all(set(a.keys()) == set(b.keys()) for a, b in zip(go_doc["leases"], py_doc["leases"]))
            checks["canonical_bytes_without_ts"] = canonical(go_doc["leases"]) == canonical(py_doc["leases"])
            checks["raw_compact_go_parses"] = json.loads(go_cache.read_text()) == go_doc
            raw_equal = (re.sub(r'"fetched_at":\d+', '"fetched_at":0', go_cache.read_text()) ==
                         re.sub(r'"fetched_at":\d+', '"fetched_at":0', py_cache.read_text()))
        if expect_ok:
            checks["stdout_class"] = go_line == "" and py_line == ""
        else:
            # Allow the known timeout-phase class difference; none of these are timeouts.
            checks["stdout_class"] = (go_cls == py_cls) and go_cls != ""
        if go_rc != (0 if expect_ok else 1):
            checks["exit_code"] = False
        else:
            checks["exit_code"] = True
        file_checks = {}
        if go_cache.exists():
            st = go_cache.stat()
            file_checks = {"mode": oct(st.st_mode & 0o777), "mode_ok": (st.st_mode & 0o777) == 0o640,
                           "bytes": st.st_size}
            if os.geteuid() == 0:
                std = os.stat(py_cache) if py_cache.exists() else None
                file_checks["go_uid_gid"] = [st.st_uid, st.st_gid]
                file_checks["py_uid_gid"] = [std.st_uid, std.st_gid] if std else None
                file_checks["owner_parity"] = std is not None and (st.st_uid, st.st_gid) == (std.st_uid, std.st_gid)
                checks["owner_parity"] = file_checks["owner_parity"]
        ok = all(checks.values())
        failures += 0 if ok else 1
        row = {"scenario": name, "ok": ok, "go_rc": go_rc, "go_class": go_cls, "py_class": py_cls,
               "raw_bytes_equal_mod_ts": raw_equal,
               "go_stdout": go_out.strip(), "py_stdout": "\n".join(py_lines[:3]),
               "go_ms": round(go_ms, 2), "py_ms": round(py_ms, 2), "checks": checks,
               "files": file_checks, "go_bytes": go_cache.read_text() if go_cache.exists() else None}
        results.append(row)
        print(("PASS " if ok else "FAIL ") + name +
              ("" if ok else "  " + json.dumps({k: v for k, v in checks.items() if not v}) +
               f" go={go_out.strip()!r} py={row['py_stdout']!r}"))

    srv.shutdown()

    # --- benchmark: 300 full cycles each, local fixture ---
    bench_env = WORK / "bench.env"
    bench_env.write_text(env_file.read_text())
    bench_env.chmod(0o600)
    ok_body = json.dumps({"ok": True, "secrets_exposed": False, "leases": [ROW_FULL, ROW_MIN, ROW_EXTRA]})
    srv2 = ThreadingHTTPServer(("127.0.0.1", 0), Handler)
    port2 = srv2.server_address[1]
    bench_env.write_text(f"CLOUDIF_REMOTE_PORTAL_INTERNAL_URL=http://127.0.0.1:{port2}\nCLOUDIF_REMOTE_GATEWAY_TOKEN=parity-token\n")
    threading.Thread(target=srv2.serve_forever, daemon=True).start()
    current.update(status=200, body=ok_body.encode(), location=None)
    N = 300
    go_bench_cache = WORK / "bench_go" / "leases.json"

    t0 = time.perf_counter()
    cp = subprocess.run([str(GO_BIN), "-env-file", str(bench_env), "-cache-file", str(go_bench_cache),
                         "-group", "", "-iterations", str(N), "-interval", "0s", "-timeout", "4s"],
                        capture_output=True, text=True, timeout=120)
    go_bench_s = time.perf_counter() - t0
    assert cp.returncode == 0, cp.stderr

    py_bench_cache = WORK / "bench_py" / "leases.json"
    sync_ref_bench = WORK / "sync_ref_bench.py"
    patch_python(PY_SRC, sync_ref_bench, bench_env, py_bench_cache)
    spec = importlib.util.spec_from_file_location("sync_ref_bench", sync_ref_bench)
    mod = importlib.util.module_from_spec(spec)
    spec.loader.exec_module(mod)
    c = mod.cfg()
    # warm up
    mod.write_cache(mod.fetch(c))
    py_times = []
    for _ in range(N):
        t0 = time.perf_counter_ns()
        mod.write_cache(mod.fetch(c))
        py_times.append(time.perf_counter_ns() - t0)
    py_bench_s = sum(py_times) / 1e9
    py_times.sort()

    def pct(xs, p):
        return xs[min(len(xs) - 1, int(len(xs) * p))]

    bench = {
        "n": N,
        "go_total_s": round(go_bench_s, 4),
        "go_us_per_cycle": round(go_bench_s / N * 1e6, 1),
        "go_bytes_output": go_bench_cache.stat().st_size,
        "py_total_s": round(py_bench_s, 4),
        "py_us_per_cycle": round(py_bench_s / N * 1e6, 1),
        "py_p50_us": round(pct(py_times, 0.50) / 1e3, 1),
        "py_p95_us": round(pct(py_times, 0.95) / 1e3, 1),
        "py_bytes_output": py_bench_cache.stat().st_size,
        "outputs_equal": canonical(json.loads(go_bench_cache.read_text())["leases"]) == canonical(json.loads(py_bench_cache.read_text())["leases"]),
        "go_binary_bytes": GO_BIN.stat().st_size,
    }
    print("BENCH", json.dumps(bench))

    summary = {"work": str(WORK), "failures": failures, "total": len(SCENARIOS),
               "results": results, "bench": bench}
    (WORK / "results.json").write_text(json.dumps(summary, indent=2))
    print(f"SUMMARY failures={failures}/{len(SCENARIOS)} results={WORK / 'results.json'}")
    srv2.shutdown()
    return 1 if failures else 0


if __name__ == "__main__":
    raise SystemExit(main())
