#!/usr/bin/env python3
"""Export the legacy production-canary SQLite ledger to the Go JSON document.

Read-only by construction: the database is opened with ``mode=ro`` and the only
write is the output file (temp file + atomic rename, mode 0600).

The Go executor never opens SQLite. During cutover, run this once on the host:

    sudo -u root python3 scripts/export-sqlite-state.py \
        --db /var/lib/cloudif/production-canary/state.sqlite3 \
        --out /var/lib/cloudif/production-canary/state.json

Then start the Go binary. Keep the SQLite file untouched as the rollback copy.

Exit codes: 0 success, 2 invalid input/state, 1 unexpected error.
"""

from __future__ import annotations

import argparse
import json
import os
import sqlite3
import sys
import tempfile
from typing import Any

SCHEMA = "cloudiff.production-canary.state/v1"
RELEASE_COLUMNS = (
    "id",
    "execution_id",
    "image_id",
    "container_name",
    "status",
    "created_at",
    "previous_release_id",
    "body_sha256",
    "result_json",
)


class InvalidState(Exception):
    pass


def connect_readonly(path: str) -> sqlite3.Connection:
    if not os.path.exists(path):
        raise InvalidState(f"database not found: {path}")
    uri = "file:" + os.path.abspath(path) + "?mode=ro"
    conn = sqlite3.connect(uri, uri=True)
    conn.row_factory = sqlite3.Row
    return conn


def read_releases(conn: sqlite3.Connection) -> list[dict[str, Any]]:
    tables = {
        row["name"]
        for row in conn.execute("select name from sqlite_master where type='table'")
    }
    if "releases" not in tables:
        raise InvalidState("table 'releases' is missing")
    columns = {row["name"] for row in conn.execute("pragma table_info(releases)")}
    missing = [c for c in RELEASE_COLUMNS if c not in columns]
    if missing:
        raise InvalidState("table 'releases' lacks columns: " + ", ".join(missing))

    rows = conn.execute(
        "select id, execution_id, image_id, container_name, status, created_at, "
        "previous_release_id, body_sha256, result_json from releases order by id"
    ).fetchall()

    releases: list[dict[str, Any]] = []
    for row in rows:
        result_json = row["result_json"]
        if result_json is None:
            result_json = ""
        elif not isinstance(result_json, str):
            raise InvalidState(f"release {row['id']}: result_json is not text")
        elif result_json:
            try:
                json.loads(result_json)
            except ValueError as exc:
                raise InvalidState(f"release {row['id']}: result_json is not JSON: {exc}") from exc
        releases.append(
            {
                "id": int(row["id"]),
                "execution_id": str(row["execution_id"]),
                "image_id": str(row["image_id"] or ""),
                "container_name": str(row["container_name"] or ""),
                "status": str(row["status"] or ""),
                "created_at": int(row["created_at"] or 0),
                "previous_release_id": (
                    None if row["previous_release_id"] is None else int(row["previous_release_id"])
                ),
                "body_sha256": str(row["body_sha256"] or ""),
                "result_json": result_json,
            }
        )
    return releases


def read_current(conn: sqlite3.Connection) -> int | None:
    try:
        row = conn.execute("select value from state where key='current_release_id'").fetchone()
    except sqlite3.DatabaseError:
        return None
    if row is None:
        return None
    try:
        return int(row["value"])
    except (TypeError, ValueError):
        return None


def validate(releases: list[dict[str, Any]], current: int | None) -> None:
    ids: set[int] = set()
    execs: set[str] = set()
    for rel in releases:
        if rel["id"] < 1:
            raise InvalidState(f"invalid release id {rel['id']}")
        if rel["id"] in ids:
            raise InvalidState(f"duplicate release id {rel['id']}")
        ids.add(rel["id"])
        if not rel["execution_id"]:
            raise InvalidState(f"release {rel['id']}: empty execution_id")
        if rel["execution_id"] in execs:
            raise InvalidState(f"duplicate execution_id {rel['execution_id']!r}")
        execs.add(rel["execution_id"])
    for rel in releases:
        prev = rel["previous_release_id"]
        if prev is not None and prev not in ids:
            raise InvalidState(f"release {rel['id']}: previous_release_id {prev} does not exist")
    if current is not None and current not in ids:
        raise InvalidState(f"current_release_id {current} does not exist")


def build_document(releases: list[dict[str, Any]], current: int | None) -> dict[str, Any]:
    max_id = max((rel["id"] for rel in releases), default=0)
    return {
        "schema": SCHEMA,
        "next_release_id": max_id + 1,
        "current_release_id": current,
        "releases": releases,
    }


def write_atomic(path: str, document: dict[str, Any]) -> None:
    directory = os.path.dirname(os.path.abspath(path)) or "."
    os.makedirs(directory, exist_ok=True)
    payload = json.dumps(document, indent=2, ensure_ascii=False) + "\n"
    fd, tmp = tempfile.mkstemp(prefix=".export-", suffix=".tmp", dir=directory)
    try:
        with os.fdopen(fd, "w", encoding="utf-8") as handle:
            handle.write(payload)
            handle.flush()
            os.fsync(handle.fileno())
        os.chmod(tmp, 0o600)
        os.replace(tmp, path)
        tmp = ""
        try:
            dir_fd = os.open(directory, os.O_RDONLY)
            try:
                os.fsync(dir_fd)
            finally:
                os.close(dir_fd)
        except OSError:
            pass
    finally:
        if tmp:
            try:
                os.unlink(tmp)
            except FileNotFoundError:
                pass


def main(argv: list[str] | None = None) -> int:
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--db", required=True, help="legacy state.sqlite3 (read-only)")
    parser.add_argument("--out", required=True, help="destination state.json")
    parser.add_argument(
        "--force",
        action="store_true",
        help="overwrite an existing output file",
    )
    args = parser.parse_args(argv)

    if os.path.exists(args.out) and not args.force:
        print(f"refusing to overwrite {args.out} (use --force)", file=sys.stderr)
        return 2
    if os.path.exists(args.out) and os.path.samefile(args.db, args.out):
        print("--out must not be the database path", file=sys.stderr)
        return 2

    try:
        conn = connect_readonly(args.db)
    except (InvalidState, sqlite3.DatabaseError) as exc:
        print(f"cannot open database: {exc}", file=sys.stderr)
        return 2
    try:
        releases = read_releases(conn)
        current = read_current(conn)
    except (InvalidState, sqlite3.DatabaseError) as exc:
        print(f"invalid state: {exc}", file=sys.stderr)
        return 2
    finally:
        conn.close()

    # The Python agent leaves the previous release's status untouched on
    # rollback except for the two rows it updates, so no status synthesis here.
    try:
        validate(releases, current)
    except InvalidState as exc:
        print(f"invalid state: {exc}", file=sys.stderr)
        return 2

    document = build_document(releases, current)
    write_atomic(args.out, document)
    print(
        json.dumps(
            {
                "ok": True,
                "out": args.out,
                "releases": len(releases),
                "current_release_id": current,
                "next_release_id": document["next_release_id"],
            },
            separators=(",", ":"),
        )
    )
    return 0


if __name__ == "__main__":
    try:
        sys.exit(main())
    except Exception as exc:  # pragma: no cover - unexpected failure path
        print(f"export failed: {exc}", file=sys.stderr)
        sys.exit(1)
