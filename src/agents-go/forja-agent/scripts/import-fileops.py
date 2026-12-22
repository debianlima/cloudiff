#!/usr/bin/env python3
"""Import the legacy FileOps SQLite ledger into the Go JSONL ledger.

Read-only on the source, additive on the target. The Go agent keeps one
append-only JSONL file per project (internal/fileops): this script copies
every row of the legacy `file_events` table preserving the `id`, so that
`target_event_id` values already handed out by the Python agent keep pointing
at the same events after the cutover.

Run it on the host with the Go agent stopped, before starting the Go unit:

    python3 scripts/import-fileops.py \
        --source /var/lib/cloudif/forja-agent/fileops.db \
        --target-dir /var/lib/cloudif/forja-agent/fileops

The script never prints row contents (only counts) and never opens the source
in write mode. It refuses to overwrite an existing target file unless
--force is given; --force replaces the file atomically after a backup copy
named <slug>.jsonl.bak-<unix>.
"""
from __future__ import annotations

import argparse
import base64
import json
import os
import sqlite3
import sys
import tempfile
import time

COLUMNS = (
    "id", "ts", "project_slug", "repo", "branch", "path", "action", "status",
    "commit_sha", "before_sha256", "after_sha256", "before_content",
    "after_content", "message", "source", "raw_response",
)


def _text(value):
    if value is None:
        return ""
    if isinstance(value, bytes):
        return value.decode("utf-8", "replace")
    return str(value)


def _content(value):
    """Return (present, base64) for a TEXT/NULL column."""
    if value is None:
        return False, ""
    raw = value.encode("utf-8", "surrogatepass") if isinstance(value, str) else bytes(value)
    return True, base64.b64encode(raw).decode("ascii")


def rows(source):
    uri = "file:" + os.path.abspath(source) + "?mode=ro"
    connection = sqlite3.connect(uri, uri=True)
    connection.row_factory = sqlite3.Row
    try:
        exists = connection.execute(
            "select name from sqlite_master where type='table' and name='file_events'"
        ).fetchone()
        if not exists:
            raise SystemExit("file_events table not found in source database")
        for row in connection.execute(
            "select " + ",".join(COLUMNS) + " from file_events order by id"
        ):
            yield row
    finally:
        connection.close()


def convert(row):
    before_present, before64 = _content(row["before_content"])
    after_present, after64 = _content(row["after_content"])
    event = {
        "id": int(row["id"]),
        "ts": _text(row["ts"]),
        "project_slug": _text(row["project_slug"]),
        "repo": _text(row["repo"]),
        "branch": _text(row["branch"]),
        "path": _text(row["path"]),
        "action": _text(row["action"]),
        "status": _text(row["status"]),
        "commit_sha": _text(row["commit_sha"]),
        "before_sha256": _text(row["before_sha256"]),
        "after_sha256": _text(row["after_sha256"]),
        "message": _text(row["message"]),
        "source": _text(row["source"]),
        "before_present": before_present,
        "before_content_b64": before64,
        "after_present": after_present,
        "after_content_b64": after64,
        "raw_response": _text(row["raw_response"])[:4000],
    }
    return event


def main():
    parser = argparse.ArgumentParser(description=__doc__, formatter_class=argparse.RawDescriptionHelpFormatter)
    parser.add_argument("--source", default="/var/lib/cloudif/forja-agent/fileops.db")
    parser.add_argument("--target-dir", default="/var/lib/cloudif/forja-agent/fileops")
    parser.add_argument("--force", action="store_true", help="replace an existing target ledger (keeps a .bak copy)")
    parser.add_argument("--dry-run", action="store_true", help="report counts without writing")
    args = parser.parse_args()

    if not os.path.exists(args.source):
        raise SystemExit("source database not found: " + args.source)

    per_project = {}
    total = 0
    for row in rows(args.source):
        slug = _text(row["project_slug"]).strip()
        if not slug:
            continue
        per_project.setdefault(slug, []).append(convert(row))
        total += 1

    print("file_events rows: %d across %d projects" % (total, len(per_project)))
    if args.dry_run:
        for slug in sorted(per_project):
            print("  %s: %d" % (slug, len(per_project[slug])))
        return 0

    os.makedirs(args.target_dir, exist_ok=True)
    for slug, events in sorted(per_project.items()):
        if "/" in slug or "\\" in slug or slug in (".", ".."):
            print("skipping unsafe project slug", file=sys.stderr)
            continue
        target = os.path.join(args.target_dir, slug + ".jsonl")
        if os.path.exists(target) and not args.force:
            print("target exists, skipping %s (use --force to replace)" % slug, file=sys.stderr)
            continue
        if os.path.exists(target):
            backup = target + ".bak-" + str(int(time.time()))
            os.replace(target, backup)
        handle, temporary = tempfile.mkstemp(prefix=".import-", dir=args.target_dir)
        try:
            with os.fdopen(handle, "w", encoding="utf-8") as stream:
                for event in events:
                    stream.write(json.dumps(event, ensure_ascii=False, separators=(",", ":")))
                    stream.write("\n")
                stream.flush()
                os.fsync(stream.fileno())
            os.chmod(temporary, 0o600)
            os.replace(temporary, target)
        finally:
            if os.path.exists(temporary):
                os.unlink(temporary)
        print("imported %s: %d events" % (slug, len(events)))
    return 0


if __name__ == "__main__":
    sys.exit(main())
