#!/usr/bin/env python3
"""Coletor node_metrics_cache (portal 225).

O portal 225 chama `systemctl start cloudif-portal-refresh-cache.service`
(botão "Atualizar cache"); a unit não existia mais neste host. Este script
reconstitui o coletor: consulta cada agente cloudif-node-metrics (:18096/:18097),
grava o snapshot JSON em node_metrics_cache (node, url, ok, payload, updated_at)
e marca ok=0 sem apagar o último payload quando um nó não responde.

Fontes: /etc/cloudif/node-metrics-sources.json (lista {"node","url"}) ou,
na falta dele, a variável CLOUDIF_NODES (name=url,...).
"""
import json
import os
import sqlite3
import sys
import urllib.request
from datetime import datetime, timezone
from pathlib import Path

DB = os.environ.get("CLOUDIF_PORTAL_DB", "/var/lib/cloudif/portal/cloudif-portal.db")
SOURCES_FILE = os.environ.get("CLOUDIF_NODE_METRICS_SOURCES", "/etc/cloudif/node-metrics-sources.json")
TIMEOUT = float(os.environ.get("CLOUDIF_NODE_METRICS_TIMEOUT", "6"))
MAX_BYTES = 4_000_000


def now_iso():
    return datetime.now(timezone.utc).strftime("%Y-%m-%dT%H:%M:%S+00:00")


def load_sources():
    p = Path(SOURCES_FILE)
    if p.exists():
        data = json.loads(p.read_text(encoding="utf-8"))
        if isinstance(data, dict):
            data = data.get("nodes", [])
        out = [e for e in data if isinstance(e, dict) and e.get("node") and e.get("url")]
        if out:
            return out
    raw = os.environ.get("CLOUDIF_NODES", "")
    out = []
    for pair in raw.split(","):
        if "=" in pair:
            name, url = pair.split("=", 1)
            if name.strip() and url.strip():
                out.append({"node": name.strip(), "url": url.strip()})
    return out


def fetch(url):
    req = urllib.request.Request(url, headers={
        "Accept": "application/json",
        "User-Agent": "cloudif-portal-refresh-cache/1",
    })
    with urllib.request.urlopen(req, timeout=TIMEOUT) as r:
        raw = r.read(MAX_BYTES)
    data = json.loads(raw.decode("utf-8", "replace"))
    if not isinstance(data, dict):
        raise ValueError("payload_not_object")
    if data.get("ok") is False:
        raise ValueError("payload_ok_false")
    if not any(k in data for k in ("memory", "disk_root", "loadavg", "docker")):
        raise ValueError("payload_not_node_metrics")
    return data


def main():
    sources = load_sources()
    if not sources:
        print(json.dumps({"ok": False, "error": "no_sources"}))
        return 2
    ts = now_iso()
    con = sqlite3.connect(DB, timeout=30)
    con.execute("PRAGMA busy_timeout=15000")
    con.row_factory = sqlite3.Row
    results = []
    ok_count = 0
    try:
        for s in sources:
            node, url = str(s["node"]), str(s["url"])
            try:
                data = fetch(url)
                payload = json.dumps(data, ensure_ascii=False, sort_keys=True, separators=(",", ":"))
                con.execute(
                    "INSERT INTO node_metrics_cache(node,url,ok,payload,updated_at) VALUES(?,?,1,?,?) "
                    "ON CONFLICT(node) DO UPDATE SET url=excluded.url, ok=1, payload=excluded.payload, updated_at=excluded.updated_at",
                    (node, url, payload, ts),
                )
                ok_count += 1
                results.append({"node": node, "ok": True, "bytes": len(payload), "snapshot_time": data.get("time")})
            except Exception as exc:  # noqa: BLE001 - um no fora nao derruba a coleta
                con.execute(
                    "INSERT INTO node_metrics_cache(node,url,ok,payload,updated_at) VALUES(?,?,0,'{}',?) "
                    "ON CONFLICT(node) DO UPDATE SET url=excluded.url, ok=0, updated_at=excluded.updated_at",
                    (node, url, ts),
                )
                results.append({"node": node, "ok": False, "error": str(exc)[:180]})
        con.commit()
    finally:
        con.close()
    print(json.dumps({"ok": ok_count > 0, "ts": ts, "sources": len(sources),
                      "ok_nodes": ok_count, "nodes": results}, ensure_ascii=False))
    return 0 if ok_count else 1


if __name__ == "__main__":
    sys.exit(main())
