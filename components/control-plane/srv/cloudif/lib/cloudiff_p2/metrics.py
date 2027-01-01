"""P2 — métricas com rollups 1m→10m→20m→120m→480m e retenção 1h/12h/24h/7d/30d.

Padrão adaptado do Dokploy (Apache-2.0, ver NOTICE): o agente empurra métricas de
host/containers; o painel agrega em degraus e aplica retenção por degrau.
CloudIFF: consome os snapshots já existentes em ``node_metrics_cache`` (agentes
node-metrics atuais) e mantém séries por nó e por projeto.
"""
from __future__ import annotations

import json
import re
import sqlite3
import time
from datetime import datetime
from typing import Any, Iterable

from .common import now_epoch, now_utc, parse_utc
from .schema import ensure_schema

#: (kind, bucket width seconds, retention seconds)
ROLLUP_SPEC: tuple[tuple[str, int, int], ...] = (
    ("1m", 60, 3600),          # 1 h
    ("10m", 600, 12 * 3600),   # 12 h
    ("20m", 1200, 24 * 3600),  # 24 h
    ("120m", 7200, 7 * 86400),  # 7 d
    ("480m", 28800, 30 * 86400),  # 30 d
)
SAMPLE_RETENTION_SECONDS = 3600
ROLLUP_WIDTH = {kind: width for kind, width, _ in ROLLUP_SPEC}
ROLLUP_RETENTION = {kind: retention for kind, _, retention in ROLLUP_SPEC}


def _epoch(value: Any) -> int:
    if isinstance(value, (int, float)):
        return int(value)
    return int(parse_utc(str(value)).timestamp())


def _container_running(status: str) -> bool:
    return str(status or "").strip().lower().startswith("up")


def extract_metrics(
    payload: dict[str, Any],
    node: str,
    *,
    known_projects: Iterable[str] | None = None,
) -> list[dict[str, Any]]:
    """Flatten a node-metrics snapshot into (metric, project, value) tuples."""
    out: list[dict[str, Any]] = []
    if not isinstance(payload, dict):
        return out

    def add(metric: str, value: Any, project: str = "") -> None:
        try:
            out.append({"node": node, "metric": metric, "project": project,
                        "value": float(value)})
        except (TypeError, ValueError):
            pass

    memory = payload.get("memory") or {}
    if isinstance(memory, dict):
        for key in ("used", "available", "total", "free"):
            if key in memory:
                add(f"memory.{key}_bytes", memory[key])
    disk = payload.get("disk_root") or {}
    if isinstance(disk, dict):
        for key in ("used", "avail", "size"):
            if key in disk:
                add(f"disk.root_{key}_bytes", disk[key])
    loadavg = payload.get("loadavg")
    if isinstance(loadavg, str):
        parts = loadavg.split()
        if parts:
            add("load.avg1", parts[0])
        if len(parts) > 1:
            add("load.avg5", parts[1])
    elif isinstance(loadavg, (list, tuple)) and loadavg:
        add("load.avg1", loadavg[0])

    docker = payload.get("docker") or {}
    containers = docker.get("containers") if isinstance(docker, dict) else None
    if isinstance(containers, list):
        running = [c for c in containers if isinstance(c, dict) and _container_running(c.get("status", ""))]
        add("containers.running", len(running))
        add("containers.total", len(containers))
        projects = [str(p) for p in (known_projects or []) if p]
        if projects:
            for slug in projects:
                pattern = re.compile(rf"^cloud(?:i)?ff?[-_]{re.escape(slug)}(?:[-_.]|$)")
                count = sum(1 for c in running if pattern.search(str(c.get("name") or "").lower()))
                add("containers.running", count, project=slug)
    ips = payload.get("ips")
    if isinstance(ips, str) and ips.strip():
        add("network.bridge_count", len([line for line in ips.splitlines() if line.strip()]))
    add("ok", 1 if payload.get("ok", True) else 0)
    return out


def _snapshot_epoch(data: dict[str, Any]) -> int | None:
    raw_time = data.get("time") if isinstance(data, dict) else None
    if not raw_time:
        return None
    try:
        parsed = datetime.strptime(str(raw_time), "%Y-%m-%dT%H:%M:%S%z")
        return int(parsed.timestamp())
    except ValueError:
        try:
            return _epoch(raw_time)
        except Exception:
            return None


def ingest_node_snapshot(
    con: sqlite3.Connection,
    node: str,
    payload: dict[str, Any] | str,
    *,
    ts: int | str | datetime | None = None,
    known_projects: Iterable[str] | None = None,
) -> dict[str, Any]:
    ensure_schema(con)
    data = json.loads(payload) if isinstance(payload, str) else payload
    if ts is None:
        epoch = _snapshot_epoch(data) or now_epoch()
    else:
        epoch = _epoch(ts)
    samples = extract_metrics(data, node, known_projects=known_projects)
    with con:
        con.executemany(
            "INSERT INTO metric_samples(node,metric,project,ts,value) VALUES(?,?,?,?,?) "
            "ON CONFLICT(node,metric,project,ts) DO UPDATE SET value=excluded.value",
            [(s["node"], s["metric"], s["project"], epoch, s["value"]) for s in samples],
        )
    return {"ok": True, "node": node, "ts": epoch, "samples": len(samples),
            "metrics": sorted({s["metric"] for s in samples})}


def ingest_from_cache(
    con: sqlite3.Connection,
    *,
    known_projects: Iterable[str] | None = None,
    now: int | None = None,
    max_age_seconds: int = SAMPLE_RETENTION_SECONDS + 300,
) -> dict[str, Any]:
    """Ingest fresh snapshots from ``node_metrics_cache`` (if table exists).

    Snapshots older than the raw-sample retention window are skipped so a
    stale cache does not churn rows that would be pruned immediately.
    """
    ensure_schema(con)
    try:
        rows = con.execute("SELECT node,payload,updated_at FROM node_metrics_cache").fetchall()
    except sqlite3.Error:
        return {"ok": True, "nodes": 0, "samples": 0, "stale_skipped": 0,
                "note": "node_metrics_cache_absent"}
    reference = int(now if now is not None else now_epoch())
    total = 0
    nodes = 0
    stale = 0
    for row in rows:
        try:
            payload = json.loads(row["payload"] or "{}")
        except Exception:
            continue
        if not isinstance(payload, dict):
            continue
        epoch = _snapshot_epoch(payload)
        if epoch is not None and epoch < reference - max_age_seconds:
            stale += 1
            continue
        result = ingest_node_snapshot(con, row["node"], payload, ts=epoch, known_projects=known_projects)
        total += int(result["samples"])
        nodes += 1
    return {"ok": True, "nodes": nodes, "samples": total, "stale_skipped": stale}


def _upsert_rollup_from_finer(
    con: sqlite3.Connection,
    kind: str,
    source_table: str,
    source_cutoff: int,
    now: int,
) -> int:
    width = ROLLUP_WIDTH[kind]
    if source_table == "metric_samples":
        rows = con.execute(
            "SELECT (ts/?)*? AS bucket, node, metric, project, SUM(value) AS sum_v, "
            "COUNT(*) AS cnt, MIN(value) AS min_v, MAX(value) AS max_v "
            "FROM metric_samples WHERE ts>=? AND ts<=? GROUP BY bucket, node, metric, project",
            (width, width, source_cutoff, now),
        ).fetchall()
    else:
        source_kind = {
            "1m": None, "10m": "1m", "20m": "10m", "120m": "20m", "480m": "120m",
        }[kind]
        rows = con.execute(
            "SELECT (bucket_start/?)*? AS bucket, node, metric, project, "
            "SUM(sum) AS sum_v, SUM(count) AS cnt, MIN(min) AS min_v, MAX(max) AS max_v "
            "FROM metric_rollups WHERE kind=? AND bucket_start>=? AND bucket_start<=? "
            "GROUP BY bucket, node, metric, project",
            (width, width, source_kind, source_cutoff, now),
        ).fetchall()
    changed = 0
    for row in rows:
        count = int(row["cnt"] or 0)
        if count <= 0:
            continue
        sum_v = float(row["sum_v"])
        con.execute(
            "INSERT INTO metric_rollups(kind,bucket_start,node,metric,project,avg,min,max,sum,count) "
            "VALUES(?,?,?,?,?,?,?,?,?,?) ON CONFLICT(kind,bucket_start,node,metric,project) DO UPDATE SET "
            "avg=excluded.avg, min=excluded.min, max=excluded.max, sum=excluded.sum, count=excluded.count",
            (kind, int(row["bucket"]), row["node"], row["metric"], row["project"] or "",
             sum_v / count, float(row["min_v"]), float(row["max_v"]), sum_v, count),
        )
        changed += 1
    return changed


def rollup(con: sqlite3.Connection, *, now: int | None = None) -> dict[str, Any]:
    """Aggregate samples into 1m, then 1m→10m→20m→120m→480m; apply retention."""
    ensure_schema(con)
    now = int(now if now is not None else time.time())
    counts: dict[str, int] = {}
    # finest: samples (keep 1h + small grace so closed buckets are not half-built)
    counts["1m"] = _upsert_rollup_from_finer(
        con, "1m", "metric_samples", now - SAMPLE_RETENTION_SECONDS - 300, now
    )
    for kind, _width, retention in ROLLUP_SPEC[1:]:
        # read the finer level's full retention window (it is pruned on its own schedule)
        finer_kind = {"10m": "1m", "20m": "10m", "120m": "20m", "480m": "120m"}[kind]
        cutoff = now - ROLLUP_RETENTION[finer_kind] - 300
        counts[kind] = _upsert_rollup_from_finer(con, kind, "metric_rollups", cutoff, now)

    pruned: dict[str, int] = {}
    with con:
        cur = con.execute("DELETE FROM metric_samples WHERE ts<?", (now - SAMPLE_RETENTION_SECONDS,))
        pruned["samples"] = cur.rowcount
        for kind, _width, retention in ROLLUP_SPEC:
            cur = con.execute(
                "DELETE FROM metric_rollups WHERE kind=? AND bucket_start<?",
                (kind, now - retention),
            )
            pruned[kind] = cur.rowcount
    return {"ok": True, "now": now, "rolled_up": counts, "pruned": pruned}


def query_series(
    con: sqlite3.Connection,
    *,
    node: str | None = None,
    metric: str,
    project: str = "",
    kind: str = "1m",
    since: int | str | None = None,
    limit: int = 1000,
) -> list[dict[str, Any]]:
    if kind not in ROLLUP_WIDTH:
        raise ValueError(f"kind inválido: {kind} (use {tuple(ROLLUP_WIDTH)})")
    sql = ("SELECT bucket_start,node,metric,project,avg,min,max,sum,count FROM metric_rollups "
           "WHERE kind=? AND metric=? AND project=?")
    params: list[Any] = [kind, metric, project or ""]
    if node:
        sql += " AND node=?"
        params.append(node)
    if since:
        sql += " AND bucket_start>=?"
        params.append(_epoch(since))
    sql += " ORDER BY bucket_start DESC LIMIT ?"
    params.append(int(limit))
    rows = con.execute(sql, params).fetchall()
    return [dict(row) for row in reversed(rows)]


def summary(con: sqlite3.Connection, *, now: int | None = None) -> dict[str, Any]:
    ensure_schema(con)
    now = int(now if now is not None else time.time())
    out: dict[str, Any] = {"ok": True, "now": now, "samples": {}, "rollups": {}}
    row = con.execute("SELECT COUNT(*) AS n, MIN(ts) AS oldest, MAX(ts) AS newest FROM metric_samples").fetchone()
    out["samples"] = {"count": row["n"], "oldest": row["oldest"], "newest": row["newest"]}
    for kind, _width, retention in ROLLUP_SPEC:
        row = con.execute(
            "SELECT COUNT(*) AS n, MIN(bucket_start) AS oldest, MAX(bucket_start) AS newest "
            "FROM metric_rollups WHERE kind=?", (kind,),
        ).fetchone()
        out["rollups"][kind] = {
            "count": row["n"], "oldest": row["oldest"], "newest": row["newest"],
            "retention_seconds": retention,
            "expired_cutoff": now - retention,
        }
    return out


def latest_per_project(con: sqlite3.Connection, metric: str = "containers.running") -> list[dict[str, Any]]:
    rows = con.execute(
        "SELECT project, SUM(avg) AS value, MAX(bucket_start) AS bucket_start "
        "FROM metric_rollups WHERE kind='1m' AND metric=? AND bucket_start>=("
        "SELECT COALESCE(MAX(bucket_start),0) FROM metric_rollups WHERE kind='1m' AND metric=?) "
        "GROUP BY project ORDER BY project",
        (metric, metric),
    ).fetchall()
    return [dict(row) for row in rows]
