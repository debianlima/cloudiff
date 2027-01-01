#!/usr/bin/env python3
"""Build the legacy SQLite fixture used by the Go migration tests.

The DDL and the row shapes are copied from
cloudif-production-canary-executor.py, lines 4-6 and 28-53, so the export
script and the Go store are exercised against the real schema.

    python3 scripts/build-legacy-fixture.py \
        --out internal/state/testdata/legacy-state.sqlite3
"""

from __future__ import annotations

import argparse
import json
import os
import sqlite3

DDL = [
    """CREATE TABLE IF NOT EXISTS releases(
        id INTEGER PRIMARY KEY AUTOINCREMENT,
        execution_id TEXT UNIQUE,
        image_id TEXT,
        container_name TEXT,
        status TEXT,
        created_at INTEGER,
        previous_release_id INTEGER,
        body_sha256 TEXT,
        result_json TEXT)""",
    "CREATE TABLE IF NOT EXISTS state(key TEXT PRIMARY KEY,value TEXT)",
]


def build(path: str) -> None:
    if os.path.exists(path):
        os.unlink(path)
    os.makedirs(os.path.dirname(os.path.abspath(path)) or ".", exist_ok=True)
    conn = sqlite3.connect(path)
    try:
        for statement in DDL:
            conn.execute(statement)
        releases = [
            {
                "execution_id": "can_0123456789abcdef01234567",
                "image_id": "sha256:" + "1" * 64,
                "container_name": "cloudif-prod-canary-ef01234567",
                "status": "standby",
                "created_at": 1700000100,
                "previous_release_id": None,
                "body_sha256": "a" * 64,
                "result_json": json.dumps(
                    {
                        "ok": True,
                        "status": "active",
                        "project_slug": "atalhos-cloudif-iff1860746",
                        "artifact_image_id": "sha256:" + "1" * 64,
                        "container_name": "cloudif-prod-canary-ef01234567",
                        "previous_release_id": None,
                        "pre_switch_smoke": {"status": 200, "sha256": "a" * 64, "size": 10},
                        "post_switch_smoke": {"status": 200, "sha256": "a" * 64, "size": 10},
                        "body_sha256": "a" * 64,
                        "atomic_switch": True,
                        "network_internal": True,
                        "published_ports": [],
                        "public_traffic": False,
                        "secrets_exposed": False,
                    },
                    separators=(",", ":"),
                ),
            },
            {
                "execution_id": "can_fedcba987654321001234567",
                "image_id": "sha256:" + "2" * 64,
                "container_name": "cloudif-prod-canary-ef01234567",
                "status": "active",
                "created_at": 1700000200,
                "previous_release_id": 1,
                "body_sha256": "b" * 64,
                "result_json": json.dumps(
                    {"ok": True, "status": "active", "body_sha256": "b" * 64},
                    separators=(",", ":"),
                ),
            },
        ]
        for rel in releases:
            conn.execute(
                "insert into releases(execution_id,image_id,container_name,status,created_at,"
                "previous_release_id,body_sha256,result_json) values(?,?,?,?,?,?,?,?)",
                (
                    rel["execution_id"],
                    rel["image_id"],
                    rel["container_name"],
                    rel["status"],
                    rel["created_at"],
                    rel["previous_release_id"],
                    rel["body_sha256"],
                    rel["result_json"],
                ),
            )
        conn.execute(
            "insert into state(key,value) values('current_release_id',?)",
            (str(2),),
        )
        conn.commit()
    finally:
        conn.close()


def main() -> int:
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--out", required=True)
    args = parser.parse_args()
    build(args.out)
    print(json.dumps({"ok": True, "out": args.out}))
    return 0


if __name__ == "__main__":
    raise SystemExit(main())
