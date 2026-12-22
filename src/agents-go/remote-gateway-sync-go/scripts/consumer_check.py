#!/usr/bin/env python3
"""Consumer compatibility check: Go-written leases.json vs the SSH gateway
AuthorizedKeysCommand (cloudif-remote-authorized-key.py, path-redirected copy).

Run as root on the edge host. Verifies that the cache produced by the Go sync
daemon authorizes the exact key/targets the portal broker would authorize, and
that negative cases stay fail-closed.
"""
import base64
import hashlib
import json
import os
import random
import re
import shutil
import socket
import subprocess
import sys
import threading
import time
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer
from pathlib import Path

GO_BIN = Path(sys.argv[1] if len(sys.argv) > 1 else '/tmp/rgs/cloudif-remote-gateway-sync')
AK_SRC = Path(sys.argv[2] if len(sys.argv) > 2 else '/usr/local/libexec/cloudif-remote-authorized-key.py')
WORK = Path(sys.argv[3] if len(sys.argv) > 3 else '/tmp/rgs-consumer')


def make_key(seed: int) -> tuple[str, str]:
    rnd = random.Random(seed)
    blob = b'\x00\x00\x00\x0bssh-ed25519' + b'\x00\x00\x00 ' + bytes(rnd.randrange(256) for _ in range(32))
    b64 = base64.b64encode(blob).decode()
    fp = 'SHA256:' + base64.b64encode(hashlib.sha256(blob).digest()).decode().rstrip('=')
    return 'ssh-ed25519 ' + b64 + ' cloudiff-temporary-remote-access', fp


KEY1, FP1 = make_key(11)
KEY2, FP2 = make_key(22)
B64_1 = KEY1.split()[1]
B64_2 = KEY2.split()[1]
TARGETS_A = [{"id": "forgejo_ssh", "gateway_host": "10.62.91.2", "gateway_port": 2222},
             {"id": "postgres", "gateway_host": "127.0.0.1", "gateway_port": 54403}]
TARGETS_B = [{"id": "forgejo_ssh", "gateway_host": "10.62.91.2", "gateway_port": 2222}]

state = {"body": b""}


class Handler(BaseHTTPRequestHandler):
    def log_message(self, *a):
        pass

    def do_GET(self):
        self.send_response(200)
        self.send_header("Content-Type", "application/json")
        self.send_header("Content-Length", str(len(state["body"])))
        self.end_headers()
        self.wfile.write(state["body"])


def patch_authorized_key(src: Path, dst: Path, cache: Path) -> None:
    text = src.read_text()
    old = "CACHE=Path('/run/cloudif-remote/leases.json')"
    assert text.count(old) == 1, "authorized-key reference changed; cannot patch"
    dst.write_text(text.replace(old, f"CACHE=Path({str(cache)!r})"))
    dst.chmod(0o755)


def run_ak(ak: Path, user: str, key_type: str, blob: str) -> str:
    cp = subprocess.run([sys.executable, str(ak), user, key_type, blob],
                        capture_output=True, text=True, timeout=10)
    return cp.stdout.strip()


def main() -> int:
    if WORK.exists():
        shutil.rmtree(WORK)
    WORK.mkdir(parents=True, mode=0o700)

    s = socket.socket()
    s.bind(("127.0.0.1", 0))
    port = s.getsockname()[1]
    s.close()
    srv = ThreadingHTTPServer(("127.0.0.1", port), Handler)
    threading.Thread(target=srv.serve_forever, daemon=True).start()
    env_file = WORK / "env"
    env_file.write_text(f"CLOUDIF_REMOTE_PORTAL_INTERNAL_URL=http://127.0.0.1:{port}\nCLOUDIF_REMOTE_GATEWAY_TOKEN=t\n")
    env_file.chmod(0o600)

    now = int(time.time())
    feed = {"ok": True, "secrets_exposed": False, "leases": [
        {"gateway_user": "cifremote173", "lease_id": "rga_test_a", "project_slug": "cpuhub",
         "ssh_public_key": KEY1, "ssh_fingerprint": FP1, "targets_json": json.dumps(TARGETS_A, separators=(",", ":")),
         "expires_at": now + 600, "actor": "alice", "status": "active"},
        {"gateway_user": "cifremote002", "lease_id": "rga_test_b", "project_slug": "outro",
         "ssh_public_key": KEY2, "ssh_fingerprint": FP2, "targets_json": json.dumps(TARGETS_B, separators=(",", ":")),
         "expires_at": now + 600},
    ]}
    state["body"] = json.dumps(feed).encode()

    cache = WORK / "leases.json"
    group = "cloudif-authz" if os.geteuid() == 0 else ""
    cp = subprocess.run([str(GO_BIN), "-env-file", str(env_file), "-cache-file", str(cache),
                         "-group", group, "-once"], capture_output=True, text=True, timeout=15)
    assert cp.returncode == 0 and not cp.stdout.strip(), (cp.returncode, cp.stdout, cp.stderr)

    st = cache.stat()
    ak = WORK / "authorized_key_ref.py"
    patch_authorized_key(AK_SRC, ak, cache)

    opts_base = "no-agent-forwarding,no-X11-forwarding,no-pty,no-user-rc"
    exp_a = opts_base + ',permitopen="10.62.91.2:2222",permitopen="127.0.0.1:54403" ' + KEY1
    exp_b = opts_base + ',permitopen="10.62.91.2:2222" ' + KEY2

    checks = []
    def check(name, got, want):
        ok = got == want
        checks.append({"case": name, "ok": ok, "got": got if not ok else "", "want": want if not ok else ""})
        print(("PASS " if ok else "FAIL ") + name)

    check("valid user A", run_ak(ak, "cifremote173", "ssh-ed25519", B64_1), exp_a)
    check("valid user B", run_ak(ak, "cifremote002", "ssh-ed25519", B64_2), exp_b)
    check("wrong key for user", run_ak(ak, "cifremote173", "ssh-ed25519", B64_2), "")
    check("wrong user", run_ak(ak, "cifremote999", "ssh-ed25519", B64_1), "")
    check("bad username short", run_ak(ak, "cifremote17", "ssh-ed25519", B64_1), "")
    check("bad username long", run_ak(ak, "cifremote1730", "ssh-ed25519", B64_1), "")
    check("root user", run_ak(ak, "root", "ssh-ed25519", B64_1), "")
    check("unsupported key type", run_ak(ak, "cifremote173", "ssh-dss", B64_1), "")
    check("corrupt base64 blob", run_ak(ak, "cifremote173", "ssh-ed25519", "!!!notbase64"), "")
    check("bad arg count", subprocess.run([sys.executable, str(ak), "cifremote173"], capture_output=True, text=True).stdout.strip(), "")

    # Expired lease must not authorize.
    feed_exp = {"ok": True, "secrets_exposed": False, "leases": [
        {"gateway_user": "cifremote173", "lease_id": "rga_exp", "project_slug": "cpuhub",
         "ssh_public_key": KEY1, "ssh_fingerprint": FP1,
         "targets_json": json.dumps(TARGETS_A, separators=(",", ":")), "expires_at": now - 10}]}
    state["body"] = json.dumps(feed_exp).encode()
    cache_exp = WORK / "leases_exp.json"
    cp = subprocess.run([str(GO_BIN), "-env-file", str(env_file), "-cache-file", str(cache_exp),
                         "-group", "", "-once"], capture_output=True, text=True, timeout=15)
    ak_exp = WORK / "authorized_key_exp.py"
    patch_authorized_key(AK_SRC, ak_exp, cache_exp)
    check("expired lease denied", run_ak(ak_exp, "cifremote173", "ssh-ed25519", B64_1), "")

    # Stale cache (fetched_at older than MAX_CACHE_AGE=30) must fail closed.
    stale = json.loads(cache.read_text())
    stale["fetched_at"] = now - 31
    cache_stale = WORK / "leases_stale.json"
    cache_stale.write_text(json.dumps(stale, separators=(",", ":")) + "\n")
    ak_stale = WORK / "authorized_key_stale.py"
    patch_authorized_key(AK_SRC, ak_stale, cache_stale)
    check("stale cache denied", run_ak(ak_stale, "cifremote173", "ssh-ed25519", B64_1), "")

    failures = sum(1 for c in checks if not c["ok"])
    summary = {
        "work": str(WORK),
        "cache_mode": oct(st.st_mode & 0o777),
        "cache_uid_gid": [st.st_uid, st.st_gid],
        "cache_bytes": st.st_size,
        "failures": failures,
        "total": len(checks),
        "checks": checks,
    }
    (WORK / "results.json").write_text(json.dumps(summary, indent=2))
    print(f"SUMMARY failures={failures}/{len(checks)} mode={summary['cache_mode']} uid_gid={summary['cache_uid_gid']} results={WORK / 'results.json'}")
    srv.shutdown()
    return 1 if failures else 0


if __name__ == "__main__":
    raise SystemExit(main())
