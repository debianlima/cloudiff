#!/usr/bin/env python3
"""Lab-only stand-in for the legacy Python preview executor.

It exists solely to rehearse the unit swap and rollback: it owns the legacy
SQLite file, serves the exact /health body and records its startup. It is not
a replacement for the real legacy service and must never run on Forja.
"""
import http.server
import json
import os
import sqlite3
import sys

PORT = int(os.environ.get("PORT", "18215"))
DB = os.environ.get("DB", "/var/lib/cloudif/preview-executor/previews.sqlite3")
MARKER = os.environ.get("MARKER", "/run/cloudif-legacy-stub.started")

os.makedirs(os.path.dirname(DB), exist_ok=True)
conn = sqlite3.connect(DB)
conn.execute(
    """
    create table if not exists previews (
        id text primary key,
        project_slug text,
        container_name text,
        url text,
        created_at integer,
        expires_at integer,
        status text,
        site_digest text,
        artifact_image_id text,
        immutable_source_digest text
    )
    """
)
if conn.execute("select count(*) from previews").fetchone()[0] == 0:
    conn.execute(
        "insert into previews values (?,?,?,?,?,?,?,?,?,?)",
        (
            "prv_0123456789abcdef0123",
            "atalhos-cloudif-iff1860746",
            "cloudif-prv-0123456789abcdef0123",
            "https://cloudiff.duckdns.org/preview/prv_0123456789abcdef0123/",
            1700000000,
            1700003600,
            "active",
            "b" * 64,
            "sha256:" + "a" * 64,
            "b" * 64,
        ),
    )
conn.commit()
conn.close()

with open(MARKER, "w", encoding="utf-8") as fh:
    fh.write("started\n")

HEALTH = (
    '{"ok":true,"service":"preview-executor","mode":"immutable-artifact",'
    '"listen_port":8080,"secrets_exposed":false}'
)


class Handler(http.server.BaseHTTPRequestHandler):
    def do_GET(self):  # noqa: N802 - stdlib callback name
        if self.path == "/health":
            body = HEALTH
            status = 200
        elif self.path == "/healthz":
            body = '{"ok":true,"service":"preview-executor","version":"legacy-stub"}'
            status = 200
        else:
            body = '{"ok":false,"error":"not_found"}'
            status = 404
        encoded = body.encode()
        self.send_response(status)
        self.send_header("Content-Type", "application/json")
        self.send_header("Cache-Control", "no-store")
        self.send_header("X-Content-Type-Options", "nosniff")
        self.send_header("Content-Length", str(len(encoded)))
        self.end_headers()
        self.wfile.write(encoded)

    def log_message(self, fmt, *args):  # noqa: A003 - stdlib signature
        print("[legacy-stub] " + fmt % args, file=sys.stderr, flush=True)


if __name__ == "__main__":
    server = http.server.ThreadingHTTPServer(("127.0.0.1", PORT), Handler)
    print(f"[legacy-stub] listening on 127.0.0.1:{PORT} db={DB}", file=sys.stderr, flush=True)
    server.serve_forever()
