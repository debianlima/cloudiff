#!/usr/bin/env python3
"""CloudIFF SGREP v2 — sincroniza a metadata W1 (project_preview_source_links)
com o commit realmente servido no Preview (header X-CloudIFF-Source-Commit).

Idempotente. Rodado por cloudif-sgrep-w1-metadata-sync.timer (5 min).
Nao altera colunas canonicas imutaveis de project_preview_slots; a leitura
viva do W1 no portal ja usa project_preview_source_links (preview_slots._slot_view).
"""
import datetime
import json
import re
import sqlite3
import sys
import urllib.request

URL = "https://1026-w1-preview.cloudiff.duckdns.org/login"
DB = "/var/lib/cloudif/portal/cloudif-portal.db"
SLUG = "sgrep-v2"


def main() -> int:
    req = urllib.request.Request(
        URL, method="HEAD", headers={"User-Agent": "cloudif-sgrep-w1-metadata-sync/1"}
    )
    try:
        with urllib.request.urlopen(req, timeout=20) as resp:
            sha = (resp.headers.get("X-CloudIFF-Source-Commit") or "").strip().lower()
    except Exception as exc:  # noqa: BLE001
        print(json.dumps({"ok": False, "error": "header_unavailable", "detail": str(exc)}))
        return 1
    if not re.fullmatch(r"[0-9a-f]{40}", sha):
        print(json.dumps({"ok": False, "error": "header_invalid", "sha": sha}))
        return 1

    con = sqlite3.connect(DB, timeout=30)
    con.row_factory = sqlite3.Row
    con.execute("PRAGMA busy_timeout=30000")
    try:
        row = con.execute(
            "select source_commit, message from project_preview_source_links "
            "where project_slug=? and coalesce(slot,1)=1",
            (SLUG,),
        ).fetchone()
        if not row:
            print(json.dumps({"ok": False, "error": "source_link_missing"}))
            return 1
        cur = str(row["source_commit"] or "").strip().lower()
        if cur == sha:
            print(json.dumps({"ok": True, "changed": False, "sha": sha}))
            return 0
        ts = datetime.datetime.now(datetime.timezone.utc).strftime("%Y-%m-%dT%H:%M:%SZ")
        msg = (
            "W1 source-link sincronizado automaticamente com o header "
            f"X-CloudIFF-Source-Commit em {ts}: commit {sha} (Preview {URL})."
        )
        con.execute("BEGIN IMMEDIATE")
        con.execute(
            "update project_preview_source_links set source_commit=?, message=? "
            "where project_slug=? and coalesce(slot,1)=1",
            (sha, msg, SLUG),
        )
        con.commit()
        print(
            json.dumps(
                {"ok": True, "changed": True, "from": cur, "to": sha, "at": ts},
                ensure_ascii=False,
            )
        )
        return 0
    except Exception as exc:  # noqa: BLE001
        con.rollback()
        print(json.dumps({"ok": False, "error": "db_error", "detail": str(exc)}))
        return 1
    finally:
        con.close()


if __name__ == "__main__":
    sys.exit(main())
