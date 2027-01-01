#!/usr/bin/env python3
"""Export the legacy SQLite deployments.db to the Go executor state document.

Read-only on the source database; writes the output atomically with mode 0600.
The field mapping is the one documented in MIGRATION.md section 5 and mirrors
the Go `state` structs (internal/state/state.go).

Run during the approved maintenance window, from the module root:

  python3 tools/export_state.py \
    --database /var/lib/cloudif/multiservice-deployment-executor/deployments.db \
    --output /root/state-export.json

Compare the printed per-table counts with `select count(*)` on the source
before installing the file as state.json.
"""
from __future__ import annotations

import argparse
import json
import os
import sqlite3
import sys
import tempfile
from urllib.parse import quote

REQUIRED_TABLES = (
    "deployments",
    "runtime_states",
    "compose_snapshots",
    "deployment_promotions",
)


def _json_or(raw: str, fallback: str):
    if raw is None or raw == "":
        raw = fallback
    return json.loads(raw)


def export(database_path: str, output_path: str) -> dict[str, int]:
    if not os.path.isfile(database_path):
        raise SystemExit(f"source database not found: {database_path}")

    # URI form with mode=ro guarantees SQLite never creates or writes the
    # legacy database during the cutover.
    uri = "file:" + quote(os.path.abspath(database_path)) + "?mode=ro"
    source = sqlite3.connect(uri, uri=True)
    try:
        source.row_factory = sqlite3.Row
        # One read transaction for every SELECT below.  In WAL mode each
        # statement would otherwise take its own snapshot while the legacy
        # service is still writing, producing a torn state document.
        source.execute("BEGIN")
        tables = {
            row[0]
            for row in source.execute(
                "select name from sqlite_master where type='table'"
            )
        }
        missing = [name for name in REQUIRED_TABLES if name not in tables]
        if missing:
            raise SystemExit(
                "legacy database is missing tables: " + ", ".join(missing)
            )
        deployment_columns = {
            row[1] for row in source.execute("pragma table_info(deployments)")
        }
        has_snapshot_id = "snapshot_id" in deployment_columns

        doc = {
            "version": 1,
            "deployments": {},
            "runtime_states": {},
            "snapshots": {},
            "promotions": [],
        }

        for row in source.execute("select * from deployments order by deployment_id"):
            item = dict(row)
            doc["deployments"][item["deployment_id"]] = {
                "deployment_id": item["deployment_id"],
                "project_slug": item["project_slug"],
                "environment": item["environment"],
                "build_job_id": item["build_job_id"],
                "plan_digest": item["plan_digest"],
                "build_plan_digest": item["build_plan_digest"],
                "config_revision": item["config_revision"],
                "config_digest": item["config_digest"],
                "toolchain_digest": item["toolchain_digest"],
                "archive_sha256": item["archive_sha256"],
                "variables_digest": item["variables_digest"],
                "status": item["status"],
                "services": _json_or(item["services_json"], "[]"),
                "routes": _json_or(item["routes_json"], "[]"),
                "error": _json_or(item["error_json"], "{}"),
                "snapshot_id": item.get("snapshot_id", "") if has_snapshot_id else "",
                "created_at": item["created_at"],
                "updated_at": item["updated_at"],
            }

        for row in source.execute(
            "select * from runtime_states order by project_slug, environment"
        ):
            item = dict(row)
            key = item["project_slug"] + "\x00" + item["environment"]
            doc["runtime_states"][key] = {
                "project_slug": item["project_slug"],
                "environment": item["environment"],
                "deployment_id": item["deployment_id"],
                "status": item["status"],
                "config_revision": item["config_revision"],
                "config_digest": item["config_digest"],
                "toolchain_digest": item["toolchain_digest"],
                "build_environment_digest": item["build_environment_digest"],
                "runtime_environment_digest": item["runtime_environment_digest"],
                "environment_digest": item["environment_digest"],
                "build_job_id": item["build_job_id"],
                "variable_names_json": item["variable_names_json"],
                "updated_at": item["updated_at"],
            }

        for row in source.execute("select * from compose_snapshots order by snapshot_id"):
            item = dict(row)
            doc["snapshots"][item["snapshot_id"]] = {
                "snapshot_id": item["snapshot_id"],
                "project_slug": item["project_slug"],
                "source_digest": item["source_digest"],
                "snapshot_digest": item["snapshot_digest"],
                "source_commit": item["source_commit"],
                "edge_service": item["edge_service"],
                "edge_port": item["edge_port"],
                "manifest_json": item["manifest_json"],
                "status": item["status"],
                "created_at": item["created_at"],
            }

        for row in source.execute(
            "select deployment_id, project_slug, from_environment, to_environment, "
            "snapshot_id, container_identity_digest, promoted_at "
            "from deployment_promotions order by id"
        ):
            item = dict(row)
            doc["promotions"].append(
                {
                    "deployment_id": item["deployment_id"],
                    "project_slug": item["project_slug"],
                    "from_environment": item["from_environment"],
                    "to_environment": item["to_environment"],
                    "snapshot_id": item["snapshot_id"],
                    "container_identity_digest": item["container_identity_digest"],
                    "promoted_at": item["promoted_at"],
                }
            )
    finally:
        source.close()

    output_path = os.path.abspath(output_path)
    output_dir = os.path.dirname(output_path) or "."
    if not os.path.isdir(output_dir):
        raise SystemExit(f"output directory does not exist: {output_dir}")
    handle, temporary = tempfile.mkstemp(prefix=".state-export-", dir=output_dir)
    try:
        os.fchmod(handle, 0o600) if hasattr(os, "fchmod") else None
        with os.fdopen(handle, "w", encoding="utf-8") as stream:
            json.dump(doc, stream, separators=(",", ":"), ensure_ascii=False)
            stream.flush()
            os.fsync(stream.fileno())
        os.chmod(temporary, 0o600)
        os.replace(temporary, output_path)
    except BaseException:
        try:
            os.unlink(temporary)
        except OSError:
            pass
        raise

    return {
        "deployments": len(doc["deployments"]),
        "runtime_states": len(doc["runtime_states"]),
        "compose_snapshots": len(doc["snapshots"]),
        "deployment_promotions": len(doc["promotions"]),
    }


def main(argv: list[str] | None = None) -> int:
    parser = argparse.ArgumentParser(
        description="Export legacy deployments.db to the Go executor state document."
    )
    parser.add_argument("--database", required=True, help="path to legacy deployments.db")
    parser.add_argument("--output", required=True, help="path to write state-export.json")
    args = parser.parse_args(argv)
    counts = export(args.database, args.output)
    print(json.dumps(counts, sort_keys=True))
    return 0


if __name__ == "__main__":
    sys.exit(main())
