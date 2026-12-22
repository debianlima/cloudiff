#!/usr/bin/env python3
"""Reproducible legacy SQLite fixture for the artifact-executor migration.

The Python executor owns `/var/lib/cloudif/artifact-executor/artifacts.sqlite3`
with this schema:

    CREATE TABLE artifacts(build_id TEXT PRIMARY KEY, project_slug TEXT,
    status TEXT, created_at INTEGER, updated_at INTEGER,
    result_json TEXT, log_text TEXT)

This helper creates that database locally, dumps it in the exact shape of
`sqlite3 -json ... 'select * from artifacts'`, and applies the SQL produced by
`state-migrate -export-sql`. It never touches production paths.

    legacy-sqlite-fixture.py create --db PATH --json PATH
    legacy-sqlite-fixture.py dump   --db PATH --json PATH
    legacy-sqlite-fixture.py apply  --db PATH --sql PATH
"""
import argparse
import json
import sqlite3
import sys

SCHEMA = (
    "CREATE TABLE IF NOT EXISTS artifacts("
    "build_id TEXT PRIMARY KEY, project_slug TEXT, status TEXT, "
    "created_at INTEGER, updated_at INTEGER, result_json TEXT, log_text TEXT)"
)

COLUMNS = ["build_id", "project_slug", "status", "created_at", "updated_at", "result_json", "log_text"]

ROWS = [
    (
        "01234567-89ab-cdef-0123-456789abcdef",
        "validacao-botao-cloudif-iff1860746",
        "succeeded",
        1765000000,
        1765000100,
        json.dumps(
            {
                "ok": True,
                "build_id": "01234567-89ab-cdef-0123-456789abcdef",
                "project_slug": "validacao-botao-cloudif-iff1860746",
                "artifact_tag": "cloudif-static/validacao-botao-cloudif-iff1860746:build-01234567-89a",
                "artifact_image_id": "sha256:" + "a" * 64,
                "scanner_blocked": False,
                "secrets_exposed": False,
                "idempotent": False,
            },
            separators=(",", ":"),
        ),
        "$ docker build --pull=false --network=none ...\nSuccessfully built\n",
    ),
    (
        "fedcba98-7654-3210-fedc-ba9876543210",
        "atalhos-cloudif-iff1860746",
        "blocked",
        1765000200,
        1765000300,
        None,
        "$ docker build --pull=false --network=none ...\nHIGH: 1\n",
    ),
    (
        "11111111-2222-3333-4444-555555555555",
        "primeiros-passos-cloudif-iff1860746",
        "running",
        1765000400,
        1765000400,
        None,
        "reserved\n",
    ),
]


def connect(path):
    connection = sqlite3.connect(path)
    connection.row_factory = sqlite3.Row
    connection.execute("PRAGMA journal_mode=WAL")
    connection.execute(SCHEMA)
    return connection


def command_create(args):
    connection = connect(args.db)
    connection.executemany(
        "INSERT OR REPLACE INTO artifacts VALUES (?,?,?,?,?,?,?)", ROWS
    )
    connection.commit()
    command_dump(args)


def command_dump(args):
    connection = connect(args.db)
    rows = [
        {column: row[column] for column in COLUMNS}
        for row in connection.execute(
            "SELECT %s FROM artifacts ORDER BY created_at, build_id" % ",".join(COLUMNS)
        )
    ]
    with open(args.json, "w", encoding="utf-8") as handle:
        json.dump(rows, handle, indent=2, ensure_ascii=False)
        handle.write("\n")
    print("dumped %d rows from %s to %s" % (len(rows), args.db, args.json))


def command_apply(args):
    connection = connect(args.db)
    with open(args.sql, "r", encoding="utf-8") as handle:
        connection.executescript(handle.read())
    connection.commit()
    print("applied %s to %s" % (args.sql, args.db))


def main():
    parser = argparse.ArgumentParser(description=__doc__.splitlines()[0])
    sub = parser.add_subparsers(dest="command", required=True)
    create = sub.add_parser("create")
    create.add_argument("--db", required=True)
    create.add_argument("--json", required=True)
    create.set_defaults(func=command_create)
    dump = sub.add_parser("dump")
    dump.add_argument("--db", required=True)
    dump.add_argument("--json", required=True)
    dump.set_defaults(func=command_dump)
    apply = sub.add_parser("apply")
    apply.add_argument("--db", required=True)
    apply.add_argument("--sql", required=True)
    apply.set_defaults(func=command_apply)
    args = parser.parse_args()
    args.func(args)
    return 0


if __name__ == "__main__":
    sys.exit(main())
