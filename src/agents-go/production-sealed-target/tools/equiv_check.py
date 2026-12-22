"""Differential harness: the legacy Python service against the Go binary.

It patches only the bind address and the state path of the legacy copy in
``testdata/legacy``, starts both processes, sends literal request targets over
raw sockets (``http.client`` mangles some of them, and one case is exactly a
leading ``//`` normalization), and diffs status, body bytes and the four
headers the contract pins.

Test artifact only. Never touches production paths.

Usage::

    python tools/equiv_check.py                            # builds Go first
    python3 tools/equiv_check.py --go-binary /tmp/sealed   # prebuilt, no go(1)

Exit code 0 means every frozen contract case is byte-identical and every
additive route answered as documented.
"""

import argparse
import os
import pathlib
import socket
import subprocess
import sys
import time

ROOT = pathlib.Path(__file__).resolve().parents[1]
ORACLE = ROOT / "testdata" / "legacy" / "cloudif-production-sealed-target.py"
STATE = ROOT / "testdata" / "state.example.json"
SCRATCH = ROOT / "dist" / "legacy-probe.py"
DEFAULT_GO_BIN = ROOT / "dist" / ("go-probe.exe" if os.name == "nt" else "go-probe")
HOST = "127.0.0.1"
PROBE_PORT_CANDIDATES = (18223, 19223, 20223, 21223)
GO_PORT_CANDIDATES = (18222, 19222, 20222, 21222)
HEADERS = ("content-type", "cache-control", "x-content-type-options", "content-length")


def free_port(candidates) -> int:
    """A bind test, so another service on the box cannot be measured by accident."""
    for port in candidates:
        with socket.socket(socket.AF_INET, socket.SOCK_STREAM) as s:
            try:
                s.bind((HOST, port))
            except OSError:
                continue
            return port
    print(f"no free port among {candidates}", file=sys.stderr)
    raise SystemExit(2)

# Frozen legacy contract. ``full`` compares status, body and headers byte for
# byte; ``code`` is for the methods the Python answered with an HTML body and
# the Go answers with JSON (CONTRACT.md §4, difference 8), where only the
# status code belongs to the contract.
CASES = [
    ("GET", "/health", "full"),
    ("GET", "/v1/status", "full"),
    ("GET", "/nope", "full"),
    ("GET", "/", "full"),
    ("GET", "/v1/deploy", "full"),
    ("GET", "/health/", "full"),
    ("GET", "/v1/status/", "full"),
    ("GET", "/health?probe=1", "full"),
    ("GET", "/v1/status?compact=1", "full"),
    ("GET", "/health#frag", "full"),
    ("GET", "/%68ealth", "full"),
    # RC-1 regression: CPython reduces a leading "//" to one slash before
    # comparing self.path, so every one of these was 200 in production.
    ("GET", "//health", "full"),
    ("GET", "///health", "full"),
    ("GET", "////health", "full"),
    ("GET", "//v1/status", "full"),
    ("GET", "//health?probe=1", "full"),
    ("GET", "//nope", "full"),
    ("GET", "//", "full"),
    ("GET", "//health/", "full"),
    ("GET", "/health//", "full"),
    ("POST", "/v1/status", "full"),
    ("POST", "/health", "full"),
    ("POST", "/", "full"),
    ("POST", "//health", "full"),
    ("PUT", "/health", "code"),
    ("PATCH", "/health", "code"),
    ("DELETE", "/v1/status", "code"),
    ("HEAD", "/health", "code"),
]

# Additive routes (CONTRACT.md §2). They have no legacy counterpart, so the
# Python answer is recorded, not compared. The Go side must stay operational
# with a query string: a Prometheus scrape configured with `params:` must not
# degrade into a sealed 503.
ADDITIVE = [
    ("GET", "/healthz", 200, b'"live":true'),
    ("GET", "/healthz?x=1", 200, b'"live":true'),
    ("GET", "/readyz", 200, b'"ready":true'),
    ("GET", "/readyz?x=1", 200, b'"ready":true'),
    ("GET", "/metrics", 200, b"cloudiff_sealed_target_requests_total"),
    ("GET", "/metrics?x=1", 200, b"cloudiff_sealed_target_requests_total"),
]


def make_probe(port: int) -> None:
    src = ORACLE.read_text(encoding="utf-8")
    src = src.replace("HOST='10.62.91.2';PORT=18218", f"HOST='{HOST}';PORT={port}")
    src = src.replace(
        "STATE='/var/lib/cloudif/production-sealed-target/state.json'",
        "STATE=r'" + STATE.as_posix() + "'",
    )
    SCRATCH.parent.mkdir(parents=True, exist_ok=True)
    SCRATCH.write_text(src, encoding="utf-8")


def build_go() -> None:
    DEFAULT_GO_BIN.parent.mkdir(parents=True, exist_ok=True)
    subprocess.run(
        ["go", "build", "-trimpath", "-ldflags", "-s -w", "-o", str(DEFAULT_GO_BIN),
         "./cmd/cloudif-production-sealed-target"],
        cwd=str(ROOT),
        check=True,
    )


def call(port: int, method: str, target: str):
    """One request/response over a raw socket; returns (status, body, headers)."""
    conn = socket.create_connection((HOST, port), timeout=5)
    try:
        conn.sendall(
            f"{method} {target} HTTP/1.1\r\nHost: {HOST}:{port}\r\n"
            f"Connection: close\r\n\r\n".encode()
        )
        buf = b""
        while True:
            chunk = conn.recv(65536)
            if not chunk:
                break
            buf += chunk
    finally:
        conn.close()
    head, _, body = buf.partition(b"\r\n\r\n")
    lines = head.split(b"\r\n")
    status = int(lines[0].split()[1])
    headers = {}
    for line in lines[1:]:
        key, _, value = line.partition(b":")
        headers[key.strip().lower().decode()] = value.strip().decode()
    return status, body, headers


def main() -> int:
    parser = argparse.ArgumentParser(description="Python x Go differential harness")
    parser.add_argument("--go-binary", default=None,
                        help="use an already built binary instead of go build")
    parser.add_argument("--no-build", action="store_true",
                        help="reuse dist/go-probe (or --go-binary) as is")
    args = parser.parse_args()

    go_bin = pathlib.Path(args.go_binary) if args.go_binary else DEFAULT_GO_BIN
    if args.go_binary is None and not args.no_build:
        build_go()
    probe_port = free_port(PROBE_PORT_CANDIDATES)
    go_port = free_port(GO_PORT_CANDIDATES)
    make_probe(probe_port)

    quiet = {"stdout": subprocess.DEVNULL, "stderr": subprocess.DEVNULL}
    py = subprocess.Popen([sys.executable, str(SCRATCH)], cwd=str(ROOT), **quiet)
    go = subprocess.Popen(
        [str(go_bin), "-addr", f"{HOST}:{go_port}", "-state-file", str(STATE)],
        cwd=str(ROOT),
        **quiet,
    )
    failures = 0
    full_cases = full_agreed = code_cases = code_agreed = 0
    print(f"ports: python {probe_port}, go {go_port}")
    try:
        deadline = time.time() + 10
        while time.time() < deadline:
            try:
                call(probe_port, "GET", "/health")
                call(go_port, "GET", "/health")
                break
            except OSError:
                if py.poll() is not None:
                    print(f"python exited with {py.returncode}", file=sys.stderr)
                    return 2
                if go.poll() is not None:
                    print(f"go exited with {go.returncode}", file=sys.stderr)
                    return 2
                time.sleep(0.1)
        else:
            print("servers did not become ready", file=sys.stderr)
            return 2

        for method, target, mode in CASES:
            a = call(probe_port, method, target)
            b = call(go_port, method, target)
            if mode == "code":
                code_cases += 1
                ok = a[0] == b[0]
                code_agreed += 1 if ok else 0
                note = "code equal; HTML body replaced by JSON (difference 8)"
            else:
                full_cases += 1
                ok = (a[0] == b[0] and a[1] == b[1]
                      and all(a[2].get(k) == b[2].get(k) for k in HEADERS))
                full_agreed += 1 if ok else 0
                note = ""
            failures += 0 if ok else 1
            print(f"{'OK  ' if ok else 'DIFF'} {method:6} {target:22} py={a[0]} go={b[0]} {note}")
            if not ok:
                print(f"     python: {a[0]} {a[1]!r} {a[2]}")
                print(f"     go    : {b[0]} {b[1]!r} {b[2]}")

        additive_agreed = 0
        for method, target, want_status, want_body in ADDITIVE:
            a = call(probe_port, method, target)
            b = call(go_port, method, target)
            ok = b[0] == want_status and want_body in b[1]
            additive_agreed += 1 if ok else 0
            failures += 0 if ok else 1
            print(f"{'OK  ' if ok else 'DIFF'} {method:6} {target:22} py={a[0]} go={b[0]} "
                  f"additive (python had no such route)")
    finally:
        for p in (py, go):
            p.terminate()
            try:
                p.wait(timeout=5)
            except subprocess.TimeoutExpired:
                p.kill()

    print(f"\n{full_agreed}/{full_cases} frozen cases byte-identical")
    print(f"{code_agreed}/{code_cases} 501 bodies agree on the status code")
    print(f"{additive_agreed}/{len(ADDITIVE)} additive routes answered as documented")
    print(f"{failures} failure(s)")
    return 1 if failures else 0


if __name__ == "__main__":
    raise SystemExit(main())
