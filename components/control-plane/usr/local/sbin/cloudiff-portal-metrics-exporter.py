#!/usr/bin/env python3
"""Exporta metricas do portal CloudIFF (225) para o node_exporter (textfile).

Le o SQLite do portal em modo somente-leitura e grava um arquivo .prom atomico
em /var/lib/prometheus/node-exporter/cloudiff_portal.prom (lido pelo
prometheus-node-exporter do host, target fleet-node cloudiff-hospedagem-19).

Familias:
  cloudiff_node_metrics_*      node_metrics_cache (RAM/disco/load/containers/ok/idade)
  cloudiff_p2_*                metric_samples / metric_rollups (P2) e ultimo rollup 1m
  cloudiff_whp_* / preview_*   W (W1/branches/fila claim), H (candidatos), P (ativas)
  cloudiff_project_*           containers em execucao por projeto (label project)
  cloudiff_tenant_*            inventario de tenants (dirs, always_alive, projetos)
"""
from __future__ import annotations

import json
import os
import re
import sqlite3
import sys
import time
from datetime import datetime, timezone
from pathlib import Path

DB = os.environ.get("CLOUDIF_PORTAL_DB", "/var/lib/cloudif/portal/cloudif-portal.db")
OUT = Path(os.environ.get("CLOUDIFF_PORTAL_METRICS_OUT", "/var/lib/prometheus/node-exporter/cloudiff_portal.prom"))
TENANTS_DIR = Path(os.environ.get("CLOUDIFF_TENANTS_DIR", "/srv/cloudif/tenants"))

PUBLIC_NUMBER_FALLBACK = {"1027": "msha", "1028": "pghd-contexto"}
DEFAULT_NODE = "forja-20"


def esc(value) -> str:
    return str(value).replace("\\", "\\\\").replace("\n", "\\n").replace('"', '\\"')


def fmt(value) -> str:
    try:
        f = float(value)
    except (TypeError, ValueError):
        return ""
    if f != f or f in (float("inf"), float("-inf")):
        return ""
    return repr(f) if f != int(f) else str(int(f))


class Text:
    def __init__(self):
        self.lines: list[str] = []
        self.types: set[str] = set()

    def add(self, name: str, value, **labels):
        v = fmt(value)
        if v == "":
            return
        if name not in self.types:
            self.types.add(name)
            self.lines.append(f"# TYPE {name} gauge")
        if labels:
            lbl = ",".join(f'{k}="{esc(vv)}"' for k, vv in labels.items() if vv is not None)
            self.lines.append(f"{name}{{{lbl}}} {v}")
        else:
            self.lines.append(f"{name} {v}")

    def render(self) -> str:
        return "\n".join(self.lines) + "\n"


def parse_epoch(raw) -> int:
    if raw in (None, ""):
        return 0
    if isinstance(raw, (int, float)):
        return int(raw)
    s = str(raw).strip()
    try:
        return int(datetime.fromisoformat(s.replace("Z", "+00:00")).timestamp())
    except Exception:
        pass
    try:
        return int(datetime.strptime(s, "%Y-%m-%dT%H:%M:%S%z").timestamp())
    except Exception:
        pass
    try:
        return int(float(s))
    except Exception:
        return 0


def connect() -> sqlite3.Connection:
    con = sqlite3.connect(f"file:{DB}?mode=ro", uri=True, timeout=30)
    con.row_factory = sqlite3.Row
    con.execute("PRAGMA busy_timeout=15000")
    return con


def table_exists(con, name: str) -> bool:
    return con.execute("SELECT 1 FROM sqlite_master WHERE type='table' AND name=?", (name,)).fetchone() is not None


def has_column(con, table: str, column: str) -> bool:
    try:
        return any(r[1] == column for r in con.execute(f"PRAGMA table_info({table})"))
    except sqlite3.Error:
        return False


def containers_running(payload: dict) -> tuple[int, int]:
    docker = payload.get("docker") or {}
    items = docker.get("containers") if isinstance(docker, dict) else None
    if not isinstance(items, list):
        return 0, 0
    running = sum(1 for c in items if isinstance(c, dict) and str(c.get("status", "")).strip().lower().startswith("up"))
    return running, len(items)


def emit_node_metrics(t: Text, con, now: int) -> dict[str, dict]:
    cache: dict[str, dict] = {}
    if not table_exists(con, "node_metrics_cache"):
        return cache
    rows = con.execute("SELECT node,url,ok,payload,updated_at FROM node_metrics_cache ORDER BY node").fetchall()
    for row in rows:
        node = str(row["node"])
        try:
            payload = json.loads(row["payload"] or "{}")
            if not isinstance(payload, dict):
                payload = {}
        except Exception:
            payload = {}
        # idade = timestamp do snapshot no payload (o updated_at e a hora da coleta);
        # num no que falha o payload antigo permanece e a idade continua crescendo.
        epoch = parse_epoch(payload.get("time")) or parse_epoch(row["updated_at"])
        cache[node] = {"ok": int(row["ok"] or 0), "payload": payload, "epoch": epoch}
        t.add("cloudiff_node_metrics_ok", int(row["ok"] or 0), node=node)
        if epoch:
            t.add("cloudiff_node_metrics_updated_timestamp_seconds", epoch, node=node)
            t.add("cloudiff_node_metrics_age_seconds", max(0, now - epoch), node=node)
        if payload.get("host"):
            t.add("cloudiff_node_metrics_host_info", 1, node=node, hostname=str(payload.get("host")))
        mem = payload.get("memory") or {}
        if isinstance(mem, dict):
            for key, mname in (("used", "used_bytes"), ("available", "available_bytes"),
                               ("total", "total_bytes"), ("free", "free_bytes")):
                if mem.get(key) is not None:
                    t.add(f"cloudiff_node_memory_{mname}", mem[key], node=node)
        disk = payload.get("disk_root") or {}
        if isinstance(disk, dict):
            for key in ("used", "avail", "size"):
                if disk.get(key) is not None:
                    t.add(f"cloudiff_node_disk_root_{key}_bytes", disk[key], node=node)
        loadavg = payload.get("loadavg")
        if isinstance(loadavg, str) and loadavg.split():
            try:
                t.add("cloudiff_node_load1", float(loadavg.split()[0]), node=node)
            except ValueError:
                pass
        elif isinstance(loadavg, (list, tuple)) and loadavg:
            t.add("cloudiff_node_load1", loadavg[0], node=node)
        running, total = containers_running(payload)
        docker = payload.get("docker") or {}
        if isinstance(docker, dict):
            t.add("cloudiff_node_docker_available", 1 if docker.get("available") else 0, node=node)
            t.add("cloudiff_node_containers_running", running, node=node)
            t.add("cloudiff_node_containers_total", total, node=node)
        t.add("cloudiff_node_metrics_ok_value", 1 if payload.get("ok", True) else 0, node=node)
    return cache


def emit_p2(t: Text, con) -> None:
    if not table_exists(con, "metric_samples") or not table_exists(con, "metric_rollups"):
        return
    row = con.execute("SELECT COUNT(*) AS n, MAX(ts) AS newest FROM metric_samples").fetchone()
    t.add("cloudiff_p2_metric_samples", int(row["n"] or 0))
    if row["newest"]:
        t.add("cloudiff_p2_metric_samples_latest_timestamp_seconds", row["newest"])
    for r in con.execute("SELECT kind, COUNT(*) AS n, MAX(bucket_start) AS newest "
                         "FROM metric_rollups GROUP BY kind").fetchall():
        kind = str(r["kind"])
        t.add("cloudiff_p2_metric_rollups", int(r["n"] or 0), kind=kind)
        if r["newest"]:
            t.add("cloudiff_p2_metric_rollup_latest_timestamp_seconds", r["newest"], kind=kind)
    # Ultimo bucket 1m por (node,metric,project): exposto como avg/sum/count.
    try:
        rows = con.execute(
            "SELECT node,metric,project,avg,sum,count,bucket_start FROM metric_rollups "
            "WHERE kind='1m' AND bucket_start >= (SELECT COALESCE(MAX(bucket_start),0)-60 "
            "FROM metric_rollups WHERE kind='1m') ORDER BY bucket_start DESC"
        ).fetchall()
    except sqlite3.Error:
        rows = []
    seen = set()
    for r in rows:
        key = (r["node"], r["metric"], r["project"] or "")
        if key in seen:
            continue
        seen.add(key)
        labels = {"node": r["node"], "metric": r["metric"], "project": r["project"] or "", "kind": "1m"}
        t.add("cloudiff_p2_rollup_avg", r["avg"], **labels)
        t.add("cloudiff_p2_rollup_sum", r["sum"], **labels)
        t.add("cloudiff_p2_rollup_count", r["count"], **labels)


def _projects(con) -> list[dict]:
    try:
        return [dict(r) for r in con.execute("SELECT slug,name,tenant,status FROM projects ORDER BY slug")]
    except sqlite3.Error:
        return []


def emit_whp(t: Text, con) -> None:
    projects = _projects(con)
    for p in projects:
        t.add("cloudiff_projects_total", 1, project=p["slug"], status=p.get("status") or "")
    # --- W: slots / W1 / fila preview
    slots = {}
    if table_exists(con, "project_preview_slots"):
        for r in con.execute("SELECT project_slug,kind,status,COUNT(*) AS n FROM project_preview_slots "
                             "GROUP BY project_slug,kind,status"):
            slots[(r["project_slug"], r["kind"], r["status"])] = int(r["n"])
            t.add("cloudiff_preview_slots", int(r["n"]), project=r["project_slug"],
                  kind=r["kind"], status=r["status"])
        w1_online = 0
        for p in projects:
            slug = p["slug"]
            canonical_online = sum(n for (pg, kind, status), n in slots.items()
                                   if pg == slug and kind == "canonical" and status == "online")
            on = 1 if canonical_online else 0
            w1_online += on
            t.add("cloudiff_w1_slot_online", on, project=slug)
        t.add("cloudiff_whp_active", w1_online, stage="W")
    # --- H: candidatos
    h_active = 0
    if table_exists(con, "publication_candidates"):
        for r in con.execute("SELECT project_slug,status,COUNT(*) AS n FROM publication_candidates "
                             "GROUP BY project_slug,status"):
            t.add("cloudiff_homologation_candidates", int(r["n"]), project=r["project_slug"],
                  status=r["status"])
            if r["status"] in ("awaiting_homologation", "homologated"):
                h_active += int(r["n"])
    t.add("cloudiff_whp_active", h_active, stage="H")
    # --- P: produção (production_releases + project_publications legado)
    p_active = pp_active = 0
    if table_exists(con, "production_releases"):
        for r in con.execute("SELECT project_slug,status,COUNT(*) AS n FROM production_releases "
                             "GROUP BY project_slug,status"):
            t.add("cloudiff_production_releases", int(r["n"]), project=r["project_slug"], status=r["status"])
        for p in projects:
            n = con.execute("SELECT COUNT(*) FROM production_releases WHERE project_slug=? AND is_active=1",
                            (p["slug"],)).fetchone()[0]
            p_active += int(n)
            t.add("cloudiff_production_active", 1 if n else 0, project=p["slug"])
    if table_exists(con, "project_publications"):
        for p in projects:
            n = con.execute("SELECT COUNT(*) FROM project_publications WHERE project_slug=? AND is_active=1",
                            (p["slug"],)).fetchone()[0]
            pp_active += int(n)
            t.add("cloudiff_publication_active", 1 if n else 0, project=p["slug"])
    t.add("cloudiff_whp_active", p_active, stage="P")
    t.add("cloudiff_production_active_total", p_active)
    t.add("cloudiff_publication_active_total", pp_active)
    # --- fila / claim (P1-B): publication_jobs environment='preview'
    if table_exists(con, "publication_jobs"):
        has_node = has_column(con, "publication_jobs", "node")
        node_expr = "COALESCE(NULLIF(node,''), ?)" if has_node else "?"
        params = (DEFAULT_NODE,) if has_node else ()
        rows = con.execute(
            f"SELECT {node_expr} AS node, status, COUNT(*) AS n, MIN(created_at) AS oldest "
            "FROM publication_jobs WHERE environment='preview' GROUP BY 1,2", params).fetchall()
        nodes = set()
        seen_status = set()
        for r in rows:
            node = str(r["node"] or DEFAULT_NODE)
            nodes.add(node)
            seen_status.add((node, r["status"]))
            t.add("cloudiff_preview_queue_jobs", int(r["n"]), node=node, status=r["status"])
            if r["status"] == "queued" and r["oldest"]:
                t.add("cloudiff_preview_queue_oldest_queued_timestamp_seconds",
                      parse_epoch(r["oldest"]), node=node)
        # series 0 para queued/running existirem sempre (painel sem "No data" com fila vazia)
        for node in sorted(nodes | {DEFAULT_NODE}):
            for st in ("queued", "running"):
                if (node, st) not in seen_status:
                    t.add("cloudiff_preview_queue_jobs", 0, node=node, status=st)
        # concorrencia por no (preview_queue: env ou settings, default 1)
        limits = {}
        raw = os.environ.get("CLOUDIF_PREVIEW_NODE_CONCURRENCY", "")
        if not raw and table_exists(con, "settings"):
            row = con.execute("SELECT value FROM settings WHERE key='CLOUDIF_PREVIEW_NODE_CONCURRENCY'").fetchone()
            raw = row[0] if row else ""
        if raw:
            try:
                parsed = json.loads(raw)
                if isinstance(parsed, dict):
                    limits = {str(k): v for k, v in parsed.items()}
                else:
                    limits = {"*": parsed}
            except Exception:
                try:
                    limits = {"*": int(str(raw).strip())}
                except ValueError:
                    limits = {}
        for node in sorted(nodes or {DEFAULT_NODE}):
            limit = limits.get(node, limits.get("*", 1))
            try:
                t.add("cloudiff_preview_node_concurrency", int(limit), node=node)
            except (TypeError, ValueError):
                t.add("cloudiff_preview_node_concurrency", 1, node=node)
        # jobs de homologacao/producao por status (informativo)
        for r in con.execute("SELECT environment,status,COUNT(*) AS n FROM publication_jobs "
                             "WHERE environment!='preview' GROUP BY 1,2"):
            t.add("cloudiff_publication_jobs", int(r["n"]), environment=r["environment"], status=r["status"])


def _container_project_map(con):
    pnum: dict[str, str] = dict(PUBLIC_NUMBER_FALLBACK)
    dep: dict[str, str] = {}
    slugs = []
    try:
        for r in con.execute("SELECT slug FROM projects"):
            slugs.append(str(r["slug"]))
    except sqlite3.Error:
        pass
    if table_exists(con, "project_preview_slots"):
        for r in con.execute("SELECT project_slug,hostname FROM project_preview_slots"):
            m = re.match(r"^(\d+)-w\d+-preview", str(r["hostname"] or ""))
            if m:
                pnum[m.group(1)] = str(r["project_slug"])
    if table_exists(con, "project_publications"):
        for r in con.execute("SELECT project_slug,public_number,detail_json FROM project_publications"):
            if r["public_number"] is not None:
                pnum[str(r["public_number"])] = str(r["project_slug"])
            try:
                detail = json.loads(r["detail_json"] or "{}")
            except Exception:
                detail = {}
            if isinstance(detail, dict):
                for key in ("productionDeploymentId", "homologationDeploymentId"):
                    val = str(detail.get(key) or "")
                    m = re.match(r"^dep_([0-9a-f]{24})$", val)
                    if m:
                        dep[m.group(1)] = str(r["project_slug"])
    return pnum, dep, slugs


def emit_project_containers(t: Text, con, cache: dict[str, dict]) -> None:
    pnum, dep, slugs = _container_project_map(con)
    slugs_sorted = sorted(slugs, key=len, reverse=True)
    by_project: dict[str, int] = {s: 0 for s in slugs}
    per_node_project: dict[tuple[str, str], int] = {}
    for node, info in cache.items():
        payload = info["payload"]
        docker = payload.get("docker") or {}
        items = docker.get("containers") if isinstance(docker, dict) else None
        if not isinstance(items, list):
            continue
        for c in items:
            if not isinstance(c, dict) or not str(c.get("status", "")).strip().lower().startswith("up"):
                continue
            name = str(c.get("name") or "").lower()
            project = ""
            m = re.match(r"^cloud(?:i)?ff?-p(\d+)-", name)
            if m:
                project = pnum.get(m.group(1), "")
            if not project:
                m = re.match(r"^cloud(?:i)?ff?-dep-([0-9a-f]{24})-", name)
                if m:
                    project = dep.get(m.group(1), "")
            if not project:
                for slug in slugs_sorted:
                    if name.startswith("cloudif-" + slug.lower() + "-") or name.startswith("cloudiff-" + slug.lower() + "-"):
                        project = slug
                        break
            if project:
                by_project[project] = by_project.get(project, 0) + 1
                key = (node, project)
                per_node_project[key] = per_node_project.get(key, 0) + 1
    for slug, n in sorted(by_project.items()):
        t.add("cloudiff_project_containers_running", n, project=slug)
    for (node, project), n in sorted(per_node_project.items()):
        if n:
            t.add("cloudiff_project_containers_running_by_node", n, node=node, project=project)


def emit_tenants(t: Text, con, projects: list[dict]) -> None:
    policy: dict[str, dict] = {}
    if table_exists(con, "tenant_policy"):
        try:
            for r in con.execute("SELECT tenant,always_alive,max_hours FROM tenant_policy"):
                policy[str(r["tenant"])] = {"always_alive": int(r["always_alive"] or 0),
                                            "max_hours": r["max_hours"]}
        except sqlite3.Error:
            policy = {}
    dirs = set()
    try:
        if TENANTS_DIR.exists():
            dirs = {p.name for p in TENANTS_DIR.iterdir() if p.is_dir()}
    except OSError:
        dirs = set()
    names = sorted(set(policy) | dirs)
    # tenants_total = ambientes encontrados (dirs, mesma contagem da UI Bancos/Tenants);
    # tenant_policy_total = linhas de tenant_policy (pode incluir tenants so-planejados).
    t.add("cloudiff_tenants_total", len(dirs))
    t.add("cloudiff_tenant_policy_total", len(policy))
    linked: dict[str, int] = {}
    for p in projects:
        ten = str(p.get("tenant") or "").strip()
        if ten:
            linked[ten] = linked.get(ten, 0) + 1
    for name in names:
        t.add("cloudiff_tenant_present", 1 if name in dirs else 0, tenant=name)
        t.add("cloudiff_tenant_always_alive", policy.get(name, {}).get("always_alive", 0), tenant=name)
        if policy.get(name, {}).get("max_hours") is not None:
            t.add("cloudiff_tenant_max_hours", policy[name]["max_hours"], tenant=name)
        t.add("cloudiff_tenant_projects", linked.get(name, 0), tenant=name)
    t.add("cloudiff_projects_with_tenant_total", sum(1 for p in projects if str(p.get("tenant") or "").strip()))


def build(now: int | None = None) -> str:
    now = int(now if now is not None else time.time())
    t = Text()
    con = connect()
    try:
        cache = emit_node_metrics(t, con, now)
        emit_p2(t, con)
        emit_whp(t, con)
        emit_project_containers(t, con, cache)
        emit_tenants(t, con, _projects(con))
    finally:
        con.close()
    t.add("cloudiff_portal_metrics_exporter_ok", 1)
    t.add("cloudiff_portal_metrics_exporter_last_run_timestamp_seconds", now)
    return t.render()


def main() -> int:
    out = build()
    if "--stdout" in sys.argv:
        sys.stdout.write(out)
        return 0
    OUT.parent.mkdir(parents=True, exist_ok=True)
    tmp = OUT.with_name(OUT.name + ".tmp")
    tmp.write_text(out, encoding="utf-8")
    os.chmod(tmp, 0o644)
    os.replace(tmp, OUT)
    print(json.dumps({"ok": True, "lines": out.count("\n"), "out": str(OUT)}))
    return 0


if __name__ == "__main__":
    sys.exit(main())
