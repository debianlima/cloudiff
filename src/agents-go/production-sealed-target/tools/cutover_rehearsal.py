"""Rehearse the production cutover and the rollback, on one port.

This is the process-level half of the runbook in ``CUTOVER.md``: the two
versions take turns on the *same* port, exactly like the systemd swap, and the
wire contract is re-measured after each step.

  1. Python serves the port (the current production version)  -> snapshot A
  2. Python stops, Go binds the same port (the cutover)       -> snapshot B
  3. Go stops, Python binds the same port again (rollback)    -> snapshot C

A cutover is accepted only when every frozen case in B is byte-identical to A.
A rollback is accepted only when C is byte-identical to A *and* the additive
routes are gone again (the Python never had them).

The port is chosen from a candidate list by a bind test, and the tool checks
before every step that the process it started is the one answering (a stale
listener from another service would otherwise be measured as "the baseline").

Test artifact only: binds 127.0.0.1, reads ``testdata/state.example.json``,
never touches production paths.

Usage::

    python tools/cutover_rehearsal.py
    python3 tools/cutover_rehearsal.py --go-binary /tmp/sealed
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
SCRATCH = ROOT / "dist" / "legacy-rehearsal.py"
DEFAULT_GO_BIN = ROOT / "dist" / ("go-probe.exe" if os.name == "nt" else "go-probe")
HOST = "127.0.0.1"
PORT_CANDIDATES = (18320, 19320, 20320, 21320)

FROZEN = [
    ("GET", "/health"),
    ("GET", "//health"),
    ("GET", "/v1/status"),
    ("GET", "/nope"),
    ("GET", "/health?probe=1"),
    ("GET", "/health/"),
    ("POST", "/v1/status"),
]
ADDITIVE = ["/healthz", "/readyz", "/metrics"]

PORT = 0


def free_port() -> int:
    for port in PORT_CANDIDATES:
        with socket.socket(socket.AF_INET, socket.SOCK_STREAM) as s:
            try:
                s.bind((HOST, port))
            except OSError:
                continue
            return port
    raise SystemExit(f"no free port among {PORT_CANDIDATES}; another service is holding them")


def make_probe() -> None:
    src = ORACLE.read_text(encoding="utf-8")
    src = src.replace("HOST='10.62.91.2';PORT=18218", f"HOST='{HOST}';PORT={PORT}")
    src = src.replace(
        "STATE='/var/lib/cloudif/production-sealed-target/state.json'",
        "STATE=r'" + STATE.as_posix() + "'",
    )
    SCRATCH.parent.mkdir(parents=True, exist_ok=True)
    SCRATCH.write_text(src, encoding="utf-8")


def call(method: str, target: str):
    conn = socket.create_connection((HOST, PORT), timeout=5)
    try:
        conn.sendall(
            f"{method} {target} HTTP/1.1\r\nHost: {HOST}:{PORT}\r\n"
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
    return int(head.split(b"\r\n")[0].split()[1]), body


def port_is_free() -> bool:
    try:
        socket.create_connection((HOST, PORT), timeout=1).close()
        return False
    except OSError:
        return True


def wait_ready(proc: subprocess.Popen, label: str, timeout: float = 10.0) -> None:
    deadline = time.time() + timeout
    while time.time() < deadline:
        if proc.poll() is not None:
            raise SystemExit(
                f"{label} exited with {proc.returncode} before binding {HOST}:{PORT} "
                f"(another process owns the port?)"
            )
        try:
            call("GET", "/health")
            return
        except OSError:
            time.sleep(0.05)
    raise SystemExit(f"{label} did not bind {HOST}:{PORT} within {timeout}s")


def wait_released(timeout: float = 10.0) -> None:
    deadline = time.time() + timeout
    while time.time() < deadline:
        if port_is_free():
            return
        time.sleep(0.05)
    raise SystemExit(f"{HOST}:{PORT} still accepts connections after the process stopped")


def stop(proc: subprocess.Popen) -> None:
    if proc.poll() is None:
        proc.terminate()
        try:
            proc.wait(timeout=10)
        except subprocess.TimeoutExpired:
            proc.kill()
            proc.wait(timeout=5)
    wait_released()


def assert_legacy(proc: subprocess.Popen) -> None:
    """The Python has no /healthz; a 200 here means we are talking to something else."""
    if proc.poll() is not None:
        raise SystemExit(f"python exited with {proc.returncode}; cannot measure the baseline")
    code, _ = call("GET", "/healthz")
    if code != 503:
        raise SystemExit(
            f"GET /healthz on {HOST}:{PORT} answered {code}, not 503: "
            f"the baseline is not the legacy python. Port hijacked?"
        )


def snapshot(label: str):
    out = {}
    for method, target in FROZEN:
        status, body = call(method, target)
        out[(method, target)] = (status, body)
    additive = {}
    for target in ADDITIVE:
        additive[target] = call("GET", target)[0]
    print(f"  {label}: {len(out)} frozen probes, additive "
          + ", ".join(f"{t}={additive[t]}" for t in ADDITIVE))
    return out, additive


def main() -> int:
    global PORT

    parser = argparse.ArgumentParser(description="cutover and rollback rehearsal")
    parser.add_argument("--go-binary", default=None,
                        help="use an already built binary instead of go build")
    parser.add_argument("--no-build", action="store_true")
    args = parser.parse_args()

    go_bin = pathlib.Path(args.go_binary) if args.go_binary else DEFAULT_GO_BIN
    if args.go_binary is None and not args.no_build:
        DEFAULT_GO_BIN.parent.mkdir(parents=True, exist_ok=True)
        subprocess.run(
            ["go", "build", "-trimpath", "-ldflags", "-s -w", "-o", str(DEFAULT_GO_BIN),
             "./cmd/cloudif-production-sealed-target"],
            cwd=str(ROOT), check=True)

    PORT = free_port()
    make_probe()
    print(f"rehearsal port: {HOST}:{PORT}")

    quiet = {"stdout": subprocess.DEVNULL, "stderr": subprocess.DEVNULL}
    cutover_diff = rollback_diff = leaks = 0

    print("1. python serving (baseline)")
    py = subprocess.Popen([sys.executable, str(SCRATCH)], cwd=str(ROOT), **quiet)
    try:
        wait_ready(py, "python")
        assert_legacy(py)
        baseline, py_additive = snapshot("snapshot A")
        if any(code != 503 for code in py_additive.values()):
            print("  ! python answered an additive route: unexpected")
    finally:
        stop(py)

    print("2. cutover -> go on the same port")
    started = time.time()
    go = subprocess.Popen([str(go_bin), "-addr", f"{HOST}:{PORT}", "-state-file", str(STATE)],
                          cwd=str(ROOT), **quiet)
    try:
        wait_ready(go, "go")
        ready_ms = (time.time() - started) * 1000
        after, go_additive = snapshot(f"snapshot B, ready in {ready_ms:.0f} ms")
        if any(code != 200 for code in go_additive.values()):
            print("  ! go did not answer an additive route with 200")
    finally:
        stop(go)

    print("3. rollback -> python on the same port")
    py = subprocess.Popen([sys.executable, str(SCRATCH)], cwd=str(ROOT), **quiet)
    try:
        wait_ready(py, "python")
        assert_legacy(py)
        rolled, rolled_additive = snapshot("snapshot C")
    finally:
        stop(py)

    for (method, target), want in baseline.items():
        got = after.get((method, target))
        if got != want:
            cutover_diff += 1
            print(f"  CUTOVER DIFF {method} {target}: python={want!r} go={got!r}")
        back = rolled.get((method, target))
        if back != want:
            rollback_diff += 1
            print(f"  ROLLBACK DIFF {method} {target}: before={want!r} after={back!r}")

    for target, code in rolled_additive.items():
        if code != 503:
            leaks += 1
            print(f"  ROLLBACK LEAK {target}: python answered {code}, want 503 (route only exists in Go)")

    print(f"\ncutover: {len(baseline) - cutover_diff}/{len(baseline)} frozen probes reproduced by Go")
    print(f"rollback: {len(baseline) - rollback_diff}/{len(baseline)} frozen probes back to the "
          f"baseline, {leaks} additive route(s) leaked")
    print(f"{cutover_diff + rollback_diff + leaks} failure(s)")
    return 1 if cutover_diff + rollback_diff + leaks else 0


if __name__ == "__main__":
    raise SystemExit(main())
