#!/usr/bin/env python3
"""Minimal Forja /project/archive stub used by the Linux smoke test.

It serves one pre-built tar.gz and verifies the executor's bearer token and
query parameters. It exists only for lab evidence: the real endpoint belongs to
forja-agent and is never replaced by this script.
"""
import hashlib
import os
import sys
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer
from urllib.parse import parse_qs, urlparse


def main() -> int:
    archive = os.environ.get("SMOKE_ARCHIVE", "")
    token = os.environ.get("SMOKE_FORJA_TOKEN", "")
    slug = os.environ.get("SMOKE_SLUG", "")
    ref = os.environ.get("SMOKE_REF", "main")
    port = int(os.environ.get("SMOKE_FORJA_PORT", "18095"))
    if not (archive and token and slug):
        print("SMOKE_ARCHIVE, SMOKE_FORJA_TOKEN and SMOKE_SLUG are required", file=sys.stderr)
        return 2
    with open(archive, "rb") as handle:
        body = handle.read()
    digest = hashlib.sha256(body).hexdigest()

    class Handler(BaseHTTPRequestHandler):
        def log_message(self, *args):  # keep the smoke output clean
            pass

        def do_GET(self):
            parsed = urlparse(self.path)
            if parsed.path != "/project/archive":
                self.send_error(404)
                return
            if self.headers.get("Authorization") != f"Bearer {token}":
                self.send_error(401)
                return
            query = parse_qs(parsed.query)
            if query.get("project_slug", [""])[0] != slug or query.get("ref", [""])[0] != ref:
                self.send_error(400, "unexpected project_slug/ref")
                return
            self.send_response(200)
            self.send_header("Content-Type", "application/x-tar")
            self.send_header("X-Archive-SHA256", digest)
            self.send_header("Content-Length", str(len(body)))
            self.end_headers()
            self.wfile.write(body)

    print("forja-stub ready", flush=True)
    ThreadingHTTPServer(("127.0.0.1", port), Handler).serve_forever()
    return 0


if __name__ == "__main__":
    raise SystemExit(main())
