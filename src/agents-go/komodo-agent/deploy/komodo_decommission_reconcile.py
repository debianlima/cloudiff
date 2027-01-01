#!/usr/bin/env python3
"""Read-only backfill reconciliation for the komodo-agent decommission gate.

Compares the legacy SQLite tables that were backfilled into PostgreSQL
(schema cloudiff_executor) before the sidecar is stopped. It never writes to
either database:

  * SQLite is opened with ``mode=ro`` (URI) and only SELECTs are issued.
  * PostgreSQL is queried through ``psql`` (possibly ``docker exec ... psql``)
    with SELECT / \\copy ... TO STDOUT only.

Exit codes: 0 = reconciled, 1 = mismatch, 2 = operational error.

Canonicalisation (must match the backfill contract):
  * NULL and empty text are equivalent ("" on both sides);
  * integer columns normalise NULL to 0 (the Go importer writes Go zero values);
  * rows are compared in primary-key order;
  * per-table digest = sha256 over per-row md5(unit-separator-joined fields).

Deployments are append-only: the target may contain rows created after the
backfill (ids above the legacy max id). Those are reported as target_extra and
must not overlap legacy ids; every legacy row must exist with identical
content. All other tables are expected to match exactly.
"""
from __future__ import annotations

import argparse
import csv
import hashlib
import io
import json
import os
import re
import shlex
import shutil
import sqlite3
import subprocess
import sys
import time
from pathlib import Path

SCHEMA = "cloudiff_executor"

# Columns are ordered and typed. "txt" values are hashed verbatim; "int"
# values are normalised to int (NULL -> 0). Lists must stay aligned with the
# PostgreSQL and legacy SQLite schemas in sql/0001..0003 and the Python agent.
TABLES = {
    "deployments": {
        "key": ["id"],
        "columns": [
            ("id", "int"), ("created_at", "txt"), ("project", "txt"),
            ("tenant", "txt"), ("actor", "txt"), ("action", "txt"),
            ("status", "txt"), ("stack_id", "txt"), ("stack_name", "txt"),
            ("repo_id", "txt"), ("repo_name", "txt"), ("message", "txt"),
            ("request_json", "txt"), ("response_json", "txt"),
        ],
        "allow_target_extras": True,   # append-only audit: new Go rows have higher ids
        "scope_by_source_max_key": True,
        "legacy_defaults": {},
    },
    "integrations": {
        "key": ["project"],
        "columns": [
            ("project", "txt"), ("tenant", "txt"), ("repo_name", "txt"),
            ("repo_url", "txt"), ("stack_name", "txt"), ("stack_id", "txt"),
            ("repo_id", "txt"), ("server_id", "txt"), ("server_name", "txt"),
            ("status", "txt"), ("message", "txt"), ("updated_at", "txt"),
            ("public_number", "int"), ("active_deploy", "int"),
            ("runtime_template", "txt"), ("php_version", "txt"),
        ],
        "allow_target_extras": False,
        "scope_by_source_max_key": False,
        # Legacy rows created before v143 lack the extension columns; the Go
        # importer fills the same defaults.
        "legacy_defaults": {
            "public_number": 0, "active_deploy": 0,
            "runtime_template": "node22", "php_version": "8.3",
        },
    },
    "project_base_state": {
        "key": ["project"],
        "columns": [
            ("project", "txt"), ("public_number", "int"),
            ("workspace_container", "txt"), ("current_revision", "int"),
            ("current_image", "txt"), ("current_image_id", "txt"),
            ("runtime_template", "txt"), ("php_version", "txt"),
            ("updated_at", "txt"), ("updated_by", "txt"),
        ],
        "allow_target_extras": False,
        "scope_by_source_max_key": False,
        "legacy_defaults": {},
    },
    "project_base_revisions": {
        "key": ["project", "revision"],
        "columns": [
            ("project", "txt"), ("revision", "int"), ("image", "txt"),
            ("image_id", "txt"), ("runtime_template", "txt"),
            ("php_version", "txt"), ("created_at", "txt"), ("created_by", "txt"),
        ],
        "allow_target_extras": False,
        "scope_by_source_max_key": False,
        "legacy_defaults": {},
    },
    "project_preview_state": {
        "key": ["project"],
        "columns": [
            ("project", "txt"), ("public_number", "int"), ("generation", "int"),
            ("container", "txt"), ("source_image", "txt"),
            ("source_image_id", "txt"), ("startup_json", "txt"),
            ("workspace_path", "txt"), ("status", "txt"),
            ("git_sync_status", "txt"), ("git_sync_message", "txt"),
            ("git_head", "txt"), ("environment_revision", "int"),
            ("environment_digest", "txt"), ("updated_at", "txt"),
            ("updated_by", "txt"),
        ],
        "allow_target_extras": False,
        "scope_by_source_max_key": False,
        "legacy_defaults": {},
    },
    "publication_runtimes": {
        "key": ["project", "public_number", "deploy_number"],
        "columns": [
            ("project", "txt"), ("public_number", "int"),
            ("deploy_number", "int"), ("stack_id", "txt"),
            ("stack_name", "txt"), ("container", "txt"), ("status", "txt"),
            ("is_active", "int"), ("updated_at", "txt"),
        ],
        "allow_target_extras": False,
        "scope_by_source_max_key": False,
        "legacy_defaults": {},
    },
    "stage_production_releases": {
        "key": ["project", "public_number", "publication_number"],
        "columns": [
            ("project", "txt"), ("public_number", "int"),
            ("publication_number", "int"), ("candidate_number", "int"),
            ("deploy_number", "int"), ("image", "txt"), ("image_id", "txt"),
            ("container", "txt"), ("status", "txt"), ("is_active", "int"),
            ("updated_at", "txt"),
        ],
        "allow_target_extras": False,
        "scope_by_source_max_key": False,
        "legacy_defaults": {"candidate_number": 0, "deploy_number": 0},
    },
}

DEFAULT_TABLES = ["deployments", "integrations"]


class ReconcileError(Exception):
    pass


def utc_now() -> str:
    return time.strftime("%Y-%m-%dT%H:%M:%SZ", time.gmtime())


def resolve_psql() -> list[str]:
    raw = os.environ.get("KOMODO_PG_PSQL", "").strip()
    if raw:
        return shlex.split(raw)
    dsn = os.environ.get("KOMODO_PG_DSN", "").strip()
    if dsn and shutil.which("psql"):
        return ["psql", dsn]
    if shutil.which("docker"):
        return [
            "docker", "exec", "-i", "cloudiff-executor-pg", "psql",
            "-U", "cloudiff_executor", "-d", "cloudiff_executor",
        ]
    if shutil.which("psql"):
        return ["psql"]
    raise ReconcileError(
        "psql not found: install the PostgreSQL client, set KOMODO_PG_DSN "
        "or KOMODO_PG_PSQL, or make the cloudiff-executor-pg container reachable"
    )


def run_psql(base: list[str], sql: str, timeout: int) -> str:
    cmd = list(base) + ["-X", "-q", "-A", "-t", "-v", "ON_ERROR_STOP=1", "-c", sql]
    try:
        proc = subprocess.run(
            cmd, input="", capture_output=True, text=True, timeout=timeout,
        )
    except subprocess.TimeoutExpired as exc:
        raise ReconcileError(f"psql timeout after {timeout}s") from exc
    if proc.returncode != 0:
        err = (proc.stderr or proc.stdout or "").strip().splitlines()
        detail = err[-1] if err else f"exit {proc.returncode}"
        raise ReconcileError(f"psql failed: {detail}")
    return proc.stdout


def pg_count(base: list[str], table: str, where: str, timeout: int) -> int:
    sql = f"select count(*) from {SCHEMA}.{table}"
    if where:
        sql += f" where {where}"
    out = run_psql(base, sql, timeout)
    m = re.search(r"\d+", out)
    if not m:
        raise ReconcileError(f"unexpected count output for {table}: {out!r}")
    return int(m.group(0))


def pg_csv_rows(base: list[str], table: str, cols: list[str], key: list[str],
                where: str, timeout: int):
    select = ", ".join(cols)
    order = ", ".join(key)
    sql = (
        f"\\copy (select {select} from {SCHEMA}.{table}"
        + (f" where {where}" if where else "")
        + f" order by {order}) to stdout with (format csv)"
    )
    out = run_psql(base, sql, timeout)
    reader = csv.reader(io.StringIO(out, newline=""))
    for row in reader:
        if len(row) != len(cols):
            raise ReconcileError(
                f"psql row for {table} has {len(row)} fields, want {len(cols)}"
            )
        yield row


def open_sqlite_readonly(path: Path) -> sqlite3.Connection:
    if not path.is_file():
        raise ReconcileError(f"legacy SQLite not found: {path}")
    uri = path.resolve().as_uri() + "?mode=ro"
    con = sqlite3.connect(uri, uri=True, timeout=30.0)
    con.execute("pragma query_only=on")
    return con


def legacy_table_columns(con: sqlite3.Connection, table: str) -> list[str] | None:
    rows = con.execute(
        "select name from sqlite_master where type='table' and name=?", (table,)
    ).fetchall()
    if not rows:
        return None
    return [r[1] for r in con.execute(f"pragma table_info({table})")]


def normalize_value(value, kind: str) -> str:
    if kind == "int":
        if value is None or value == "":
            return "0"
        try:
            return str(int(value))
        except (TypeError, ValueError):
            return str(value)
    if value is None:
        return ""
    if isinstance(value, bytes):
        return value.decode("utf-8", "replace")
    return str(value)


def row_md5(fields: list[str]) -> str:
    # 0x1f cannot appear in the hex/plain domain of these columns; still, use a
    # length prefix so no value can shift the boundary.
    buf = "".join(f"{len(f)}:{f}" for f in fields).encode("utf-8")
    return hashlib.md5(buf).hexdigest()


def source_signature(con: sqlite3.Connection, table: str, key: list[str]):
    count = con.execute(f"select count(*) from {table}").fetchone()[0]
    cols = ", ".join(key)
    last = con.execute(
        f"select {cols} from {table} order by {cols} desc limit 1"
    ).fetchone()
    return (count, tuple(last) if last is not None else None)


def source_rows(con: sqlite3.Connection, table: str, spec: dict):
    cols = [c for c, _ in spec["columns"]]
    types = [t for _, t in spec["columns"]]
    existing = legacy_table_columns(con, table)
    if existing is None:
        return None
    selected = []
    defaults = spec["legacy_defaults"]
    for col in cols:
        if col in existing:
            selected.append(col)
        elif col in defaults:
            selected.append(None)
        else:
            raise ReconcileError(
                f"legacy table {table} lacks column {col}; cannot reconcile"
            )
    present = [c for c in selected if c is not None]
    order = ", ".join(spec["key"])
    sql = f"select {', '.join(present)} from {table} order by {order}"
    cursor = con.execute(sql)
    for raw in cursor:
        it = iter(raw)
        row = []
        for col, kind in zip(cols, types):
            if col in present:
                value = next(it)
            else:
                value = defaults[col]
            row.append(normalize_value(value, kind))
        yield row


def reconcile_table(base: list[str], con: sqlite3.Connection, table: str,
                    mode: str, timeout: int) -> dict:
    spec = TABLES[table]
    cols = [c for c, _ in spec["columns"]]
    types = [t for _, t in spec["columns"]]
    key = spec["key"]
    result = {
        "table": table, "ok": False, "status": "error",
        "source_count": 0, "target_count": 0, "target_total": 0,
        "target_extra": 0, "source_digest": "", "target_digest": "",
        "error": "",
    }
    existing = legacy_table_columns(con, table)
    if existing is None:
        target_total = pg_count(base, table, "", timeout)
        result["target_total"] = target_total
        if target_total == 0 or spec["allow_target_extras"]:
            result["ok"] = True
            result["status"] = "legacy_table_absent" if target_total == 0 else "legacy_absent_target_has_rows"
            return result
        result["error"] = f"legacy table {table} absent but target has {target_total} rows"
        return result

    before = source_signature(con, table, key)

    if spec.get("scope_by_source_max_key"):
        max_key = before[1][0] if before[1] is not None else None
        where = f"{key[0]} <= {int(max_key)}" if max_key is not None else f"{key[0]} <= 0"
    else:
        where = ""

    target_total = pg_count(base, table, "", timeout)
    target_count = pg_count(base, table, where, timeout) if where else target_total

    source_count = 0
    source_hash = hashlib.sha256()
    for row in source_rows(con, table, spec):
        source_count += 1
        if mode == "full":
            source_hash.update(row_md5(row).encode("ascii"))

    target_hash = hashlib.sha256()
    target_rows = 0
    for raw in pg_csv_rows(base, table, cols, key, where, timeout):
        target_rows += 1
        if mode == "full":
            row = [normalize_value(v, t) for v, t in zip(raw, types)]
            target_hash.update(row_md5(row).encode("ascii"))

    after = source_signature(con, table, key)
    result.update({
        "source_count": source_count,
        "target_count": target_count,
        "target_total": target_total,
        "target_extra": max(0, target_total - target_count),
    })
    if mode == "full":
        result["source_digest"] = source_hash.hexdigest()
        result["target_digest"] = target_hash.hexdigest()

    problems = []
    if before != after:
        problems.append("source_changed_during_reconciliation")
    if source_count != target_count or target_rows != target_count:
        problems.append(f"count_mismatch source={source_count} target={target_count} streamed={target_rows}")
    if spec.get("scope_by_source_max_key") and not spec["allow_target_extras"] and result["target_extra"]:
        problems.append(f"target_extra={result['target_extra']}")
    if not spec["allow_target_extras"] and target_total != target_count:
        problems.append(f"target_extra={target_total - target_count}")
    if mode == "full" and result["source_digest"] != result["target_digest"]:
        problems.append("digest_mismatch")

    if problems:
        result["status"] = "mismatch"
        result["error"] = "; ".join(problems)
        return result
    result["ok"] = True
    result["status"] = "match"
    return result


def main(argv: list[str] | None = None) -> int:
    parser = argparse.ArgumentParser(description=__doc__.splitlines()[0])
    parser.add_argument("--db", required=True, help="legacy SQLite path (read-only)")
    parser.add_argument("--tables", default=",".join(DEFAULT_TABLES),
                        help="comma list: " + ",".join(TABLES))
    parser.add_argument("--mode", choices=["full", "counts"], default="full")
    parser.add_argument("--report", help="write JSON report to this path")
    parser.add_argument("--timeout", type=int, default=1800,
                        help="per-query timeout in seconds")
    args = parser.parse_args(argv)

    tables = [t.strip() for t in args.tables.split(",") if t.strip()]
    unknown = [t for t in tables if t not in TABLES]
    if unknown:
        print(f"reconcile: unknown table(s): {', '.join(unknown)}", file=sys.stderr)
        return 2
    if not tables:
        print("reconcile: --tables is empty", file=sys.stderr)
        return 2

    report = {
        "ok": False,
        "status": "error",
        "mode": args.mode,
        "generated_at": utc_now(),
        "source": {"path": str(Path(args.db)), "readonly": True},
        "tables": [],
        "problems": [],
    }
    try:
        base = resolve_psql()
        db_path = Path(args.db)
        con = open_sqlite_readonly(db_path)
        try:
            checks = [r[0] for r in con.execute("pragma quick_check")]
            if checks != ["ok"]:
                raise ReconcileError("sqlite quick_check failed: " + "; ".join(map(str, checks[:5])))
            st = db_path.stat()
            report["source"].update({"size": st.st_size, "mtime": int(st.st_mtime)})
            for table in tables:
                try:
                    res = reconcile_table(base, con, table, args.mode, args.timeout)
                except ReconcileError as exc:
                    res = {"table": table, "ok": False, "status": "error", "error": str(exc)}
                report["tables"].append(res)
                print(
                    f"{table}: {res['status']} source={res.get('source_count', '-')}"
                    f" target={res.get('target_count', '-')} extra={res.get('target_extra', '-')}"
                    + (f" error={res.get('error')}" if res.get("error") else "")
                )
        finally:
            con.close()
        failed = [t["table"] for t in report["tables"] if not t.get("ok")]
        if failed:
            report["problems"].append("reconcile_failed:" + ",".join(failed))
            all_operational = bool(report["tables"]) and all(
                t.get("status") == "error" for t in report["tables"]
            )
            report["status"] = "error" if all_operational else "mismatch"
        else:
            report["ok"] = True
            report["status"] = "reconciled"
    except ReconcileError as exc:
        report["problems"].append(str(exc))
        print(f"reconcile: {exc}", file=sys.stderr)

    if args.report:
        Path(args.report).parent.mkdir(parents=True, exist_ok=True)
        Path(args.report).write_text(
            json.dumps(report, ensure_ascii=False, indent=2, sort_keys=True) + "\n",
            encoding="utf-8",
        )
    print(json.dumps({"ok": report["ok"], "status": report["status"],
                      "problems": report["problems"]}, ensure_ascii=False))
    if report["status"] == "error":
        return 2
    return 0 if report["ok"] else 1


if __name__ == "__main__":
    sys.exit(main())
