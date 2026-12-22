#!/usr/bin/env python3
"""Full collector parity + benchmark on the edge host (run as root).

Copies the live NPM access-log directory to a frozen snapshot, runs the Python
collector and the Go collector against identical fresh databases, compares the
resulting SQLite contents row by row, then appends new lines and repeats for the
incremental/offset path. No secret is printed.
"""
import glob
import hashlib
import json
import os
import shutil
import sqlite3
import subprocess
import sys
import threading
import time

ENV_FILE = "/etc/cloudif/access-telemetry.env"
STAGE = "/var/lib/cloudif/access-telemetry-go-stage"
LOGS = os.path.join(STAGE, "logs")
GO_BIN = "/home/cloudiff/access-go-stage/cloudif-access-telemetry"
PY_COLLECTOR = "/srv/cloudif/app-pointers/access-telemetry-current/cloudif-access-collector.py"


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


def rss_kb(pid):
    try:
        with open(f"/proc/{pid}/status") as fh:
            for line in fh:
                if line.startswith("VmHWM:"):
                    return int(line.split()[1])
    except Exception:
        return 0
    return 0


def run_timed(cmd, env):
    t0 = time.perf_counter()
    p = subprocess.Popen(cmd, env=env, stdout=subprocess.PIPE, stderr=subprocess.PIPE)
    peak = rss_kb(p.pid)
    while p.poll() is None:
        peak = max(peak, rss_kb(p.pid))
        time.sleep(0.02)
    out, err = p.communicate()
    dt = time.perf_counter() - t0
    return {
        "seconds": round(dt, 3),
        "maxrss_kb": peak,
        "exit": p.returncode,
        "stdout": out.decode("utf-8", "replace").strip(),
        "stderr": err.decode("utf-8", "replace").strip()[-1000:],
    }


def db_fingerprint(path):
    c = sqlite3.connect(f"file:{path}?mode=ro", uri=True)
    try:
        data = {}
        data["schema"] = c.execute(
            "select type,name,sql from sqlite_master order by type,name"
        ).fetchall()
        data["daily_count"] = c.execute("select count(*) from access_daily").fetchone()[0]
        data["daily_sum"] = c.execute(
            "select coalesce(sum(requests),0),coalesce(sum(bytes),0),count(distinct host) from access_daily"
        ).fetchone()
        data["rows"] = c.execute(
            "select day,host,route,status_class,source,client_class,visitor_hash,requests,bytes,last_seen "
            "from access_daily order by day,host,route,status_class,source,client_class,visitor_hash"
        ).fetchall()
        data["offsets"] = c.execute(
            "select path,inode,offset from offsets order by path"
        ).fetchall()
        data["meta"] = dict(c.execute("select key,value from collector_meta").fetchall())
        data["journal"] = c.execute("pragma journal_mode").fetchone()[0]
        data["integrity"] = c.execute("pragma integrity_check").fetchone()[0]
        return data
    finally:
        c.close()


def row_hash(rows):
    h = hashlib.sha256()
    for r in rows:
        h.update(repr(r).encode())
    return h.hexdigest()


def compare_dbs(py_path, go_path):
    a = db_fingerprint(py_path)
    b = db_fingerprint(go_path)
    diffs = []
    if a["schema"] != b["schema"]:
        diffs.append(("schema", a["schema"], b["schema"]))
    if a["daily_count"] != b["daily_count"]:
        diffs.append(("daily_count", a["daily_count"], b["daily_count"]))
    if a["daily_sum"] != b["daily_sum"]:
        diffs.append(("daily_sum", a["daily_sum"], b["daily_sum"]))
    if a["rows"] != b["rows"]:
        sa, sb = set(a["rows"]), set(b["rows"])
        only_a = list(sa - sb)[:5]
        only_b = list(sb - sa)[:5]
        diffs.append(("rows", f"count {len(a['rows'])} vs {len(b['rows'])}, py_only={only_a}, go_only={only_b}",
                      f"hash {row_hash(a['rows'])} vs {row_hash(b['rows'])}"))
    if a["offsets"] != b["offsets"]:
        diffs.append(("offsets", a["offsets"][:3], b["offsets"][:3]))
    meta_a = {k: v for k, v in a["meta"].items() if k != "last_run"}
    meta_b = {k: v for k, v in b["meta"].items() if k != "last_run"}
    if meta_a != meta_b:
        diffs.append(("meta", meta_a, meta_b))
    for label, key in (("journal", "journal"), ("integrity", "integrity")):
        if a[key] != b[key]:
            diffs.append((label, a[key], b[key]))
    return {
        "match": not diffs,
        "diffs": diffs,
        "py": {"daily_count": a["daily_count"], "daily_sum": a["daily_sum"], "rows_sha256": row_hash(a["rows"]),
               "offsets": len(a["offsets"]), "meta": a["meta"]},
        "go": {"daily_count": b["daily_count"], "daily_sum": b["daily_sum"], "rows_sha256": row_hash(b["rows"]),
               "offsets": len(b["offsets"]), "meta": b["meta"]},
    }


def main():
    if os.geteuid() != 0:
        print("run as root", file=sys.stderr)
        return 2
    env = parse_env_file(ENV_FILE)
    salt = env["CLOUDIF_ACCESS_SALT"]
    logdir = env.get("CLOUDIF_ACCESS_LOGDIR", "/srv/cloudif/proxy/npm/data/logs")
    os.makedirs(STAGE, exist_ok=True)
    # 1. Freeze log snapshot.
    if os.path.isdir(LOGS):
        shutil.rmtree(LOGS)
    os.makedirs(LOGS)
    src_files = sorted(glob.glob(os.path.join(logdir, "*access.log")))
    copied = 0
    total_bytes = 0
    for src in src_files:
        if os.path.isfile(src):
            dst = os.path.join(LOGS, os.path.basename(src))
            shutil.copy2(src, dst)
            copied += 1
            total_bytes += os.path.getsize(dst)
    lines = 0
    for name in os.listdir(LOGS):
        with open(os.path.join(LOGS, name), "rb") as fh:
            lines += sum(1 for _ in fh)
    report = {"snapshot": {"files": copied, "bytes": total_bytes, "lines": lines, "dir": LOGS}}

    for name in ("python-full.db", "go-full.db"):
        p = os.path.join(STAGE, name)
        if os.path.exists(p):
            os.remove(p)

    base_env = dict(env)
    base_env["CLOUDIF_ACCESS_LOGDIR"] = LOGS
    py_env = dict(base_env, CLOUDIF_ACCESS_DB=os.path.join(STAGE, "python-full.db"))
    go_env = dict(base_env, CLOUDIF_ACCESS_DB=os.path.join(STAGE, "go-full.db"))

    # Round 1: Python then Go. Round 2: Go then Python (warm cache, fresh DBs).
    py1 = run_timed([sys.executable, PY_COLLECTOR], py_env)
    go1 = run_timed([GO_BIN, "collector"], go_env)
    r1 = compare_dbs(py_env["CLOUDIF_ACCESS_DB"], go_env["CLOUDIF_ACCESS_DB"])
    report["round1"] = {"python": py1, "go": go1, "compare": r1}

    for name in ("python-full2.db", "go-full2.db"):
        p = os.path.join(STAGE, name)
        if os.path.exists(p):
            os.remove(p)
    go_env2 = dict(base_env, CLOUDIF_ACCESS_DB=os.path.join(STAGE, "go-full2.db"))
    py_env2 = dict(base_env, CLOUDIF_ACCESS_DB=os.path.join(STAGE, "python-full2.db"))
    go2 = run_timed([GO_BIN, "collector"], go_env2)
    py2 = run_timed([sys.executable, PY_COLLECTOR], py_env2)
    r2 = compare_dbs(py_env2["CLOUDIF_ACCESS_DB"], go_env2["CLOUDIF_ACCESS_DB"])
    report["round2"] = {"go": go2, "python": py2, "compare": r2}

    # Incremental: append 2 real lines + 1 garbage line to a snapshot file, rerun both.
    target = os.path.join(LOGS, "proxy-host-8_access.log")
    if not os.path.exists(target):
        candidates = [n for n in sorted(os.listdir(LOGS)) if os.path.getsize(os.path.join(LOGS, n)) > 1000]
        target = os.path.join(LOGS, candidates[0])
    with open(target, "rb") as fh:
        fh.seek(0, 2)
        size = fh.tell()
        fh.seek(max(0, size - 4096))
        tail = fh.read().splitlines()
    last_line = tail[-1] if tail else b""
    if not last_line.endswith(b"\n"):
        last_line += b"\n"
    with open(target, "ab") as fh:
        fh.write(last_line)
        fh.write(last_line)
        fh.write(b"this-is-not-a-log-line\n")
    py_inc = run_timed([sys.executable, PY_COLLECTOR], py_env)
    go_inc = run_timed([GO_BIN, "collector"], go_env)
    inc_cmp = compare_dbs(py_env["CLOUDIF_ACCESS_DB"], go_env["CLOUDIF_ACCESS_DB"])
    report["incremental"] = {
        "file": os.path.basename(target),
        "python": py_inc,
        "go": go_inc,
        "compare": inc_cmp,
    }

    ok = r1["match"] and r2["match"] and inc_cmp["match"] and py1["exit"] == 0 and go1["exit"] == 0 \
        and py2["exit"] == 0 and go2["exit"] == 0 and py_inc["exit"] == 0 and go_inc["exit"] == 0
    report["ok"] = ok
    print(json.dumps(report, indent=1, ensure_ascii=False))
    return 0 if ok else 1


if __name__ == "__main__":
    sys.exit(main())
