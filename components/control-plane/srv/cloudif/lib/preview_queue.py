#!/usr/bin/env python3
"""Fila de operações de Preview do CloudIFF — semântica de fila (P1-B / Dokploy item 5).

A fila continua sendo a tabela única `publication_jobs` (environment='preview'), shared
com o Portal e com o runner do bastião. Este módulo concentra o que a fila precisa e
que antes ficava espalhado/ausente:

  * **concorrência por nó** (`node` no job + `CLOUDIF_PREVIEW_NODE_CONCURRENCY`): o
    claim só entrega job a um nó enquanto `running < limite` daquele nó;
  * **dedupe `(projeto, branch, commit)`** (`dedupe_key`): enfileirar de novo o mesmo
    trio devolve o job existente (queued/running) em vez de duplicar;
  * **cancelamento**: pedido de cancelamento em job `queued` fecha na hora; em
    `running` grava `cancel_requested_at` (o runner aborta no próximo checkpoint) e o
    housekeeping fecha após a carência;
  * **watch_paths**: política por projeto (`project_preview_policies.watch_paths_json`);
    push com mudanças fora dos paths não gera job (decisão fica no chamador);
  * **supersede**: commit mais novo no mesmo (projeto, branch) cancela o job `queued`
    anterior e pede cancelamento do `running` anterior — "redeploy = novo build no
    mesmo slot", sem tempestade.

Sem segredos. Todas as funções recebem uma conexão sqlite3 já aberta; o módulo não
fala com docker/portal/forja. CLI para operação e testes:

  python3 preview_queue.py --db /tmp/copia.db status
  python3 preview_queue.py --db /tmp/copia.db set-policy --project sgrep-v2 \
      --watch-paths 'sgrep_v2/**,apps/web/**'
  python3 preview_queue.py --db /tmp/copia.db watch-check --project sgrep-v2 \
      --paths 'docs/x.md' 'sgrep_v2/main.py'
  python3 preview_queue.py --db /tmp/copia.db cancel --job 42 --actor iff1 --reason manual
  python3 preview_queue.py --db /tmp/copia.db housekeeping
"""
from __future__ import annotations

import argparse
import json
import os
import re
import sqlite3
import sys
import time

PREVIEW_ENV = "preview"
PREVIEW_OPS = ("preview_slot_create", "preview_slot_materialize", "preview_slot_release")
REPLACE_FAMILY = ("preview_slot_create", "preview_slot_materialize")
TERMINAL = ("succeeded", "failed", "cancelled")
DEFAULT_NODE_FALLBACK = "forja-20"
DEFAULT_CONCURRENCY_FALLBACK = 1
DEFAULT_CANCEL_GRACE_SECONDS = 900
DB_ENV = "CLOUDIF_PORTAL_DB"
DEFAULT_DB = "/var/lib/cloudif/portal/cloudif-portal.db"

#: colunas aditivas — a fila antiga continua válida (DEFAULT cobre linhas legadas)
JOB_COLUMNS = (
    ("node", "TEXT NOT NULL DEFAULT ''"),
    ("dedupe_key", "TEXT NOT NULL DEFAULT ''"),
    ("priority", "INTEGER NOT NULL DEFAULT 0"),
    ("cancel_requested_at", "TEXT NOT NULL DEFAULT ''"),
    ("cancel_requested_by", "TEXT NOT NULL DEFAULT ''"),
    ("cancel_reason", "TEXT NOT NULL DEFAULT ''"),
)
POLICY_DDL = """
CREATE TABLE IF NOT EXISTS project_preview_policies (
  project_slug     TEXT PRIMARY KEY,
  watch_paths_json TEXT NOT NULL DEFAULT '[]',
  node             TEXT NOT NULL DEFAULT '',
  updated_by       TEXT NOT NULL DEFAULT '',
  updated_at       TEXT NOT NULL DEFAULT ''
)
"""


# ---------------------------------------------------------------------------
# Utilidades
# ---------------------------------------------------------------------------
def now_iso(now: float | None = None) -> str:
    return time.strftime("%Y-%m-%dT%H:%M:%SZ", time.gmtime(time.time() if now is None else now))


def _json_loads(value, default):
    if isinstance(value, (dict, list)):
        return value
    try:
        parsed = json.loads(value or "")
    except Exception:
        return default
    return parsed if isinstance(parsed, type(default)) else default


def _settings_value(con, key: str) -> str:
    try:
        row = con.execute("select value from settings where key=?", (key,)).fetchone()
    except sqlite3.Error:
        return ""
    if row is None:
        return ""
    return str(row[0] if not hasattr(row, "keys") else row["value"] or "").strip()


def ensure_schema(con: sqlite3.Connection) -> None:
    """Migração aditiva e idempotente (ALTER TABLE / CREATE TABLE / INDEX).

    Não faz commit: quem chamou decide a fronteira transacional. Chamar dentro de uma
    transação aberta é seguro em sqlite — o DDL entra na mesma transação.
    """
    cols = {row[1] for row in con.execute("pragma table_info(publication_jobs)")}
    if not cols:
        return
    for name, ddl in JOB_COLUMNS:
        if name in cols:
            continue
        try:
            con.execute(f"alter table publication_jobs add column {name} {ddl}")
        except sqlite3.OperationalError as error:  # corrida com outro processo
            if "duplicate column name" not in str(error).lower():
                raise
    con.execute(
        "create index if not exists idx_publication_jobs_pv_node "
        "on publication_jobs(environment,node,status,id)")
    con.execute(
        "create index if not exists idx_publication_jobs_pv_dedupe "
        "on publication_jobs(environment,dedupe_key,status)")
    con.execute(
        "create index if not exists idx_publication_jobs_pv_cancel "
        "on publication_jobs(environment,cancel_requested_at)")
    con.execute(POLICY_DDL)


def connect(db_path: str | None = None, *, readonly: bool = False) -> sqlite3.Connection:
    path = str(db_path or os.environ.get(DB_ENV) or DEFAULT_DB)
    if readonly:
        con = sqlite3.connect(f"file:{path}?mode=ro", uri=True, timeout=30)
    else:
        con = sqlite3.connect(path, timeout=30)
    con.row_factory = sqlite3.Row
    con.execute("pragma busy_timeout=30000")
    return con


# ---------------------------------------------------------------------------
# Configuração: nó e concorrência por nó
# ---------------------------------------------------------------------------
def default_node(con: sqlite3.Connection | None = None) -> str:
    value = str(os.environ.get("CLOUDIF_PREVIEW_DEFAULT_NODE") or "").strip()
    if not value and con is not None:
        value = _settings_value(con, "CLOUDIF_PREVIEW_DEFAULT_NODE")
    return value or DEFAULT_NODE_FALLBACK


def node_concurrency_map(con: sqlite3.Connection | None = None) -> dict[str, int]:
    """Limite por nó. Fonte (primeira que existir): env, settings, default=1.

    Valor pode ser um inteiro (`'2'` → todos os nós) ou um mapa JSON
    (`{"forja-20": 2, "forja-21": 1}`).
    """
    raw = str(os.environ.get("CLOUDIF_PREVIEW_NODE_CONCURRENCY") or "").strip()
    if not raw and con is not None:
        raw = _settings_value(con, "CLOUDIF_PREVIEW_NODE_CONCURRENCY")
    limits: dict[str, int] = {}
    default = DEFAULT_CONCURRENCY_FALLBACK
    if raw:
        if raw.startswith("{"):
            data = _json_loads(raw, {})
            for key, value in data.items():
                try:
                    limits[str(key)] = max(1, int(value))
                except (TypeError, ValueError):
                    pass
            if "*" in data:
                try:
                    default = max(1, int(data["*"]))
                except (TypeError, ValueError):
                    pass
        else:
            try:
                default = max(1, int(raw))
            except ValueError:
                default = DEFAULT_CONCURRENCY_FALLBACK
    limits.setdefault("*", default)
    return limits


def concurrency_for(con: sqlite3.Connection | None, node: str) -> int:
    limits = node_concurrency_map(con)
    value = limits.get(str(node or ""), None)
    if value is None:
        value = limits.get("*", DEFAULT_CONCURRENCY_FALLBACK)
    return max(1, int(value))


# ---------------------------------------------------------------------------
# watch_paths (micromatch-like suficiente para paths de repositório)
# ---------------------------------------------------------------------------
def _clean_path(value: str) -> str:
    path = str(value or "").strip().replace("\\", "/")
    while path.startswith("./"):
        path = path[2:]
    return path.lstrip("/")


def compile_pattern(pattern: str) -> re.Pattern[str]:
    """Traduz um glob de path (`*`, `**`, `?`, `[abc]`) para regex ancorada."""
    out = ["^"]
    i = 0
    text = _clean_path(pattern)
    while i < len(text):
        char = text[i]
        if char == "*":
            if i + 1 < len(text) and text[i + 1] == "*":
                i += 2
                if i < len(text) and text[i] == "/":
                    out.append("(?:.*/)?")
                    i += 1
                else:
                    out.append(".*")
                continue
            out.append("[^/]*")
        elif char == "?":
            out.append("[^/]")
        elif char == "[":
            end = text.find("]", i + 1)
            if end == -1:
                out.append(r"\[")
            else:
                body = text[i + 1:end]
                if body.startswith("!"):
                    body = "^" + body[1:]
                out.append("[" + body.replace("\\", r"\\") + "]")
                i = end
        else:
            out.append(re.escape(char))
        i += 1
    out.append("$")
    return re.compile("".join(out))


def _pattern_matches(pattern: str, path: str) -> bool:
    pattern = _clean_path(pattern)
    if not pattern:
        return False
    path = _clean_path(path)
    if not path:
        return False
    if re.fullmatch(r"[A-Za-z0-9._-]+(/[A-Za-z0-9._-]+)*/?", pattern):
        # padrão literal: casa o próprio path e tudo abaixo dele (diretório)
        literal = pattern.rstrip("/")
        return path == literal or path.startswith(literal + "/")
    return bool(compile_pattern(pattern).match(path))


def normalize_watch_paths(patterns) -> list[str]:
    if patterns is None:
        return []
    if isinstance(patterns, str):
        raw = patterns.strip()
        if not raw:
            return []
        if raw.startswith("["):
            patterns = _json_loads(raw, [])
        else:
            patterns = [item for item in re.split(r"[,\n]+", raw)]
    result: list[str] = []
    for item in patterns or []:
        text = str(item or "").strip()
        if text:
            result.append(text)
    # preserva ordem, remove duplicados
    seen: set[str] = set()
    unique: list[str] = []
    for item in result:
        if item not in seen:
            seen.add(item)
            unique.append(item)
    return unique


def path_matches(patterns: list[str], path: str) -> bool:
    """Casa um path contra a lista com suporte a negação (`!padrão`)."""
    positives = [p for p in patterns if not p.startswith("!")]
    negatives = [p[1:] for p in patterns if p.startswith("!")]
    if any(_pattern_matches(p, path) for p in negatives):
        return False
    if not positives:
        return True
    return any(_pattern_matches(p, path) for p in positives)


def evaluate_watch_paths(patterns: list[str], changed_paths) -> dict:
    """Decide se um push deve rebuildar.

    * sem padrões configurados → tudo passa (`configured: false`);
    * sem changed_paths (payload antigo/sem arquivos) → passa (fail-open documentado);
    * com paths → só passa se algum path casar (e não cair em negação).
    """
    patterns = normalize_watch_paths(patterns)
    if isinstance(changed_paths, str):
        changed_paths = [item for item in re.split(r"[,\n]+", changed_paths) if item.strip()]
    paths = [_clean_path(item) for item in (changed_paths or []) if str(item or "").strip()]
    if not patterns:
        return {"allowed": True, "reason": "watch_paths_unset", "configured": False,
                "matched": [], "watchPaths": [], "changedPaths": paths[:50]}
    if not paths:
        return {"allowed": True, "reason": "no_changed_paths", "configured": True,
                "matched": [], "watchPaths": patterns, "changedPaths": []}
    matched = [path for path in paths if path_matches(patterns, path)]
    return {
        "allowed": bool(matched),
        "reason": "watch_paths_matched" if matched else "watch_paths_skip",
        "configured": True,
        "matched": matched[:50],
        "watchPaths": patterns,
        "changedPaths": paths[:50],
    }


def project_policy(con: sqlite3.Connection, project: str) -> dict:
    ensure_schema(con)
    row = con.execute(
        "select * from project_preview_policies where project_slug=?", (str(project or ""),)
    ).fetchone()
    if row is None:
        return {"project": str(project or ""), "watch_paths": [], "node": "",
                "updated_by": "", "updated_at": ""}
    data = dict(row)
    return {
        "project": str(data.get("project_slug") or ""),
        "watch_paths": normalize_watch_paths(data.get("watch_paths_json") or "[]"),
        "node": str(data.get("node") or ""),
        "updated_by": str(data.get("updated_by") or ""),
        "updated_at": str(data.get("updated_at") or ""),
    }


def project_watch_paths(con: sqlite3.Connection, project: str) -> list[str]:
    return list(project_policy(con, project).get("watch_paths") or [])


def watch_paths_allows(con: sqlite3.Connection, project: str, changed_paths) -> dict:
    return evaluate_watch_paths(project_watch_paths(con, project), changed_paths)


def resolve_node(con: sqlite3.Connection, project: str) -> str:
    policy = project_policy(con, project)
    if policy.get("node"):
        return str(policy["node"])
    return default_node(con)


def set_policy(con: sqlite3.Connection, project: str, *, watch_paths=None, node: str | None = None,
               actor: str = "", now: float | None = None) -> dict:
    ensure_schema(con)
    project = str(project or "").strip()
    if not project:
        raise ValueError("project obrigatório")
    current = project_policy(con, project)
    patterns = normalize_watch_paths(watch_paths) if watch_paths is not None else current["watch_paths"]
    resolved_node = current["node"] if node is None else str(node or "").strip()
    con.execute(
        "insert into project_preview_policies(project_slug,watch_paths_json,node,updated_by,updated_at) "
        "values(?,?,?,?,?) on conflict(project_slug) do update set "
        "watch_paths_json=excluded.watch_paths_json,node=excluded.node,"
        "updated_by=excluded.updated_by,updated_at=excluded.updated_at",
        (project, json.dumps(patterns, ensure_ascii=False), resolved_node,
         str(actor or "portal"), now_iso(now)),
    )
    return {"ok": True, "project": project, "watchPaths": patterns, "node": resolved_node}


# ---------------------------------------------------------------------------
# Dedupe / enfileiramento / cancelamento
# ---------------------------------------------------------------------------
def _dedupe_key(project: str, branch: str, commit: str) -> str:
    project = str(project or "").strip()
    branch = str(branch or "").strip()
    commit = str(commit or "").strip().lower()
    if not project or not branch or not commit:
        return ""
    return f"{project}|{branch}|{commit}"


def enqueue_preview_job(con: sqlite3.Connection, *, project: str, actor: str, operation: str,
                        detail: dict | None = None, branch: str = "", commit: str = "",
                        node: str = "", now: float | None = None, priority: int = 0,
                        message: str = "", step: str = "queued",
                        supersede: bool = True) -> dict:
    """Enfileira operação de preview com dedupe `(projeto, branch, commit)` e supersede.

    Devolve `{jobId, deduplicated, existing, superseded[], cancelRequestedRunning[], dedupeKey,
    node}`. Quando já existe job queued/running do mesmo trio, devolve o id existente e NÃO
    insere nada (`deduplicated: True`).
    """
    ensure_schema(con)
    project = str(project or "").strip()
    actor = str(actor or "portal").strip()
    if operation not in PREVIEW_OPS:
        raise ValueError(f"operação de preview inválida: {operation!r}")
    detail = dict(detail or {})
    branch = str(branch or detail.get("branch") or detail.get("source_ref") or "").strip()
    commit = str(commit or detail.get("commit") or "").strip().lower()
    stamp = now_iso(now)
    key = _dedupe_key(project, branch, commit)
    job_node = str(node or "").strip() or resolve_node(con, project)
    priority = int(priority or 0)

    if key:
        row = con.execute(
            "select id,status,operation,node from publication_jobs "
            "where environment=? and dedupe_key=? and status in ('queued','running') "
            "order by id limit 1",
            (PREVIEW_ENV, key),
        ).fetchone()
        if row is not None:
            return {
                "jobId": int(row["id"]), "deduplicated": True, "existing": True,
                "status": str(row["status"] or ""), "operation": str(row["operation"] or ""),
                "dedupeKey": key, "node": str(row["node"] or job_node),
                "superseded": [], "cancelRequestedRunning": [],
                "priority": priority, "branch": branch, "commit": commit,
            }

    superseded: list[int] = []
    cancel_running: list[int] = []
    if supersede and project and branch and operation in REPLACE_FAMILY:
        family = ",".join("?" for _ in REPLACE_FAMILY)
        rows = con.execute(
            f"select id,status,dedupe_key,detail_json from publication_jobs "
            f"where environment=? and project_slug=? and operation in ({family}) "
            f"and status in ('queued','running') and coalesce(dedupe_key,'')<>?",
            (PREVIEW_ENV, project, *REPLACE_FAMILY, key),
        ).fetchall()
        for row in rows:
            old_detail = _json_loads(row["detail_json"], {})
            old_branch = str(old_detail.get("branch") or old_detail.get("source_ref") or "").strip()
            if old_branch and old_branch != branch:
                continue
            old_detail["supersede"] = {"by": "newer_commit", "commit": commit, "at": stamp}
            if str(row["status"]) == "queued":
                con.execute(
                    "update publication_jobs set status='cancelled', step='superseded', message=?, "
                    "finished_at=?, detail_json=? where id=? and status='queued'",
                    (f"Substituído por push mais novo ({commit[:12] or 'sem commit'}).",
                     stamp, json.dumps(old_detail, ensure_ascii=False), int(row["id"])),
                )
                superseded.append(int(row["id"]))
            else:
                con.execute(
                    "update publication_jobs set cancel_requested_at=case when cancel_requested_at='' "
                    "then ? else cancel_requested_at end, cancel_requested_by=case when "
                    "cancel_requested_by='' then 'queue:superseded' else cancel_requested_by end, "
                    "cancel_reason=case when cancel_reason='' then ? else cancel_reason end, "
                    "detail_json=? where id=? and status='running'",
                    (stamp, f"superseded_by:{commit[:12]}", json.dumps(old_detail, ensure_ascii=False),
                     int(row["id"])),
                )
                cancel_running.append(int(row["id"]))

    detail["queue"] = {
        "dedupeKey": key, "node": job_node, "priority": priority,
        "supersede": "newer_commit", "enqueued_at": stamp,
    }
    cursor = con.execute(
        "insert into publication_jobs(project_slug,actor,status,step,message,detail_json,created_at,"
        "environment,operation,node,dedupe_key,priority) values(?,?,?,?,?,?,?,?,?,?,?,?)",
        (project, actor, "queued", str(step or "queued"), str(message or ""),
         json.dumps(detail, ensure_ascii=False, sort_keys=True), stamp,
         PREVIEW_ENV, operation, job_node, key, priority),
    )
    return {
        "jobId": int(cursor.lastrowid or 0), "deduplicated": False, "existing": False,
        "status": "queued", "operation": operation, "dedupeKey": key, "node": job_node,
        "superseded": superseded, "cancelRequestedRunning": cancel_running,
        "priority": priority, "branch": branch, "commit": commit,
    }


def cancel_preview_job(con: sqlite3.Connection, job_id: int, actor: str = "", reason: str = "",
                       now: float | None = None) -> dict:
    """Cancela um job de preview (queued fecha já; running fica com pedido cooperativo)."""
    ensure_schema(con)
    row = con.execute("select * from publication_jobs where id=?", (int(job_id),)).fetchone()
    if row is None:
        return {"ok": False, "error": "job_not_found", "jobId": int(job_id)}
    data = dict(row)
    if str(data.get("environment") or "") != PREVIEW_ENV or str(data.get("operation") or "") not in PREVIEW_OPS:
        return {"ok": False, "error": "job_not_preview", "jobId": int(job_id),
                "environment": str(data.get("environment") or ""),
                "operation": str(data.get("operation") or "")}
    status = str(data.get("status") or "")
    stamp = now_iso(now)
    actor = str(actor or "portal").strip()[:120]
    reason = str(reason or "").strip()[:240]
    detail = _json_loads(data.get("detail_json"), {})
    if status in TERMINAL:
        return {"ok": True, "jobId": int(job_id), "status": status, "alreadyTerminal": True,
                "cancelled": status == "cancelled", "cancelRequested": bool(data.get("cancel_requested_at"))}
    if status == "queued":
        detail["cancel"] = {"requested_at": stamp, "requested_by": actor, "reason": reason,
                            "applied_at": stamp}
        con.execute(
            "update publication_jobs set status='cancelled', step='cancelled', message=?, "
            "finished_at=?, cancel_requested_at=?, cancel_requested_by=?, cancel_reason=?, "
            "detail_json=? where id=? and status='queued'",
            (reason or "Cancelado antes de iniciar.", stamp, stamp, actor, reason,
             json.dumps(detail, ensure_ascii=False), int(job_id)),
        )
        return {"ok": True, "jobId": int(job_id), "status": "cancelled", "cancelled": True,
                "cancelRequested": True, "alreadyTerminal": False}
    # running: pedido cooperativo — o runner encerra no próximo checkpoint
    detail["cancel"] = {"requested_at": stamp, "requested_by": actor, "reason": reason}
    if not str(data.get("cancel_requested_at") or ""):
        con.execute(
            "update publication_jobs set cancel_requested_at=?, cancel_requested_by=?, "
            "cancel_reason=?, detail_json=? where id=? and status='running'",
            (stamp, actor, reason, json.dumps(detail, ensure_ascii=False), int(job_id)),
        )
    else:
        con.execute("update publication_jobs set detail_json=? where id=? and status='running'",
                    (json.dumps(detail, ensure_ascii=False), int(job_id)))
    return {"ok": True, "jobId": int(job_id), "status": "cancelling",
            "cancelled": False, "cancelRequested": True, "alreadyTerminal": False}


def cancel_scope(con: sqlite3.Connection, project: str, *, branch: str | None = None,
                 actor: str = "", reason: str = "scope_cancel", operations=PREVIEW_OPS,
                 now: float | None = None) -> list[dict]:
    """Cancela todos os jobs não-terminais do projeto (e branch opcional)."""
    ensure_schema(con)
    marks = ",".join("?" for _ in operations)
    sql = ("select id,detail_json from publication_jobs where environment=? and project_slug=? "
           f"and operation in ({marks}) and status in ('queued','running')")
    params: list = [PREVIEW_ENV, str(project or ""), *operations]
    rows = con.execute(sql, params).fetchall()
    results = []
    for row in rows:
        if branch:
            detail = _json_loads(row["detail_json"], {})
            if str(detail.get("branch") or detail.get("source_ref") or "") != branch:
                continue
        results.append(cancel_preview_job(con, int(row["id"]), actor=actor, reason=reason, now=now))
    return results


# ---------------------------------------------------------------------------
# Claim com concorrência por nó
# ---------------------------------------------------------------------------
def _job_row_view(row) -> dict:
    data = dict(row)
    detail = _json_loads(data.get("detail_json"), {})
    return {
        "id": int(data["id"]), "jobId": int(data["id"]),
        "project_slug": str(data.get("project_slug") or ""),
        "operation": str(data.get("operation") or ""),
        "status": str(data.get("status") or ""),
        "step": str(data.get("step") or ""),
        "message": str(data.get("message") or ""),
        "node": str(data.get("node") or ""),
        "dedupe_key": str(data.get("dedupe_key") or ""),
        "cancel_requested_at": str(data.get("cancel_requested_at") or ""),
        "priority": int(data.get("priority") or 0),
        "created_at": str(data.get("created_at") or ""),
        "started_at": data.get("started_at"),
        "finished_at": data.get("finished_at"),
        "detail": detail,
    }


def running_counts_by_node(con: sqlite3.Connection, fallback_node: str | None = None) -> dict[str, int]:
    fallback = fallback_node or default_node(con)
    rows = con.execute(
        "select case when trim(coalesce(node,''))='' then ? else node end as n, count(*) as c "
        "from publication_jobs where environment=? and status='running' and operation in "
        "('preview_slot_create','preview_slot_materialize','preview_slot_release') group by 1",
        (fallback, PREVIEW_ENV),
    ).fetchall()
    return {str(row[0] or fallback): int(row[1] or 0) for row in rows}


def claim_next_preview_job(con: sqlite3.Connection, *, worker: str = "branch-preview-runner",
                           project: str = "", node: str = "", now: float | None = None,
                           operations=PREVIEW_OPS, runner_meta: dict | None = None) -> dict | None:
    """Claim atômico respeitando a concorrência do nó.

    * `node` (opcional) restringe o claim aos jobs daquele nó (o runner de cada nó chama
      com o seu);
    * conta `status='running'` por nó e para quando `running >= limite(node)`;
    * job `queued` com `cancel_requested_at` é fechado como `cancelled` na hora e não é
      entregue.
    """
    ensure_schema(con)
    owns_tx = not con.in_transaction
    if owns_tx:
        con.execute("begin immediate")
    try:
        stamp = now_iso(now)
        fallback = default_node(con)
        marks = ",".join("?" for _ in operations)
        sql = ("select * from publication_jobs where environment=? and status='queued' "
               f"and operation in ({marks})")
        params: list = [PREVIEW_ENV, *operations]
        if project:
            sql += " and project_slug=?"
            params.append(str(project))
        sql += " order by priority desc, id asc"
        rows = con.execute(sql, params).fetchall()
        counts = running_counts_by_node(con, fallback)
        limits = node_concurrency_map(con)
        claimed = None
        for row in rows:
            data = _job_row_view(row)
            job_node = data["node"] or fallback
            if str(data.get("cancel_requested_at") or ""):
                detail = dict(data.get("detail") or {})
                detail["cancel"] = {**dict(detail.get("cancel") or {}), "applied_at": stamp,
                                    "applied_by": "queue:claim"}
                con.execute(
                    "update publication_jobs set status='cancelled', step='cancelled', message=?, "
                    "finished_at=?, detail_json=? where id=? and status='queued'",
                    ("Cancelado antes de ser assumido pelo runner.", stamp,
                     json.dumps(detail, ensure_ascii=False), int(data["id"])),
                )
                continue
            if node and job_node != str(node):
                continue
            limit = max(1, int(limits.get(job_node, limits.get("*", DEFAULT_CONCURRENCY_FALLBACK))))
            if counts.get(job_node, 0) >= limit:
                continue
            detail = dict(data.get("detail") or {})
            meta = {"worker": worker, "claimed_at": stamp, "node": job_node}
            if runner_meta:
                meta.update(runner_meta)
            detail["runner"] = {**dict(detail.get("runner") or {}), **meta}
            cursor = con.execute(
                "update publication_jobs set status='running', step='claimed', message=?, "
                "started_at=?, node=?, detail_json=? where id=? and status='queued'",
                (f"Runner {worker} assumiu o job (nó {job_node}).", stamp, job_node,
                 json.dumps(detail, ensure_ascii=False), int(data["id"])),
            )
            if cursor.rowcount == 1:
                counts[job_node] = counts.get(job_node, 0) + 1
                claimed = {
                    **data, "status": "running", "step": "claimed", "node": job_node,
                    "detail": detail, "started_at": stamp, "worker": worker,
                    "runningOnNode": counts[job_node], "limitOnNode": limit,
                }
                break
        if owns_tx:
            con.commit()
        return claimed
    except Exception:
        if owns_tx:
            con.rollback()
        raise


def concurrency_state(con: sqlite3.Connection) -> dict:
    ensure_schema(con)
    fallback = default_node(con)
    counts = running_counts_by_node(con, fallback)
    queued_rows = con.execute(
        "select case when trim(coalesce(node,''))='' then ? else node end as n, count(*) as c "
        "from publication_jobs where environment=? and status='queued' group by 1",
        (fallback, PREVIEW_ENV),
    ).fetchall()
    queued = {str(row[0] or fallback): int(row[1] or 0) for row in queued_rows}
    limits = node_concurrency_map(con)
    nodes = sorted(set(counts) | set(queued) | {k for k in limits if k != "*"} | {fallback})
    return {
        "defaultNode": fallback,
        "limits": {node: max(1, int(limits.get(node, limits.get("*", 1)))) for node in nodes},
        "running": {node: int(counts.get(node, 0)) for node in nodes},
        "queued": {node: int(queued.get(node, 0)) for node in nodes},
        "cancellationsPending": int(con.execute(
            "select count(*) from publication_jobs where environment=? and status in ('queued','running') "
            "and cancel_requested_at<>''", (PREVIEW_ENV,)).fetchone()[0]),
    }


# ---------------------------------------------------------------------------
# Housekeeping (publication-worker / cron)
# ---------------------------------------------------------------------------
def housekeeping(con: sqlite3.Connection, *, now: float | None = None,
                 grace_seconds: int | None = None, commit: bool = True) -> dict:
    """Fecha cancelamentos pendentes e duplicatas teimosas da fila de preview.

    * `queued` com cancel_requested_at → `cancelled`;
    * `running` com cancel_requested_at mais antigo que a carência → `cancelled` (o runner
      deve ter morrido ou ignorado o pedido; liberar o slot de concorrência);
    * mais de um `queued` com a mesma `dedupe_key` → mantém o mais antigo, cancela o resto.
    """
    ensure_schema(con)
    stamp = now_iso(now)
    grace = int(grace_seconds if grace_seconds is not None else
                os.environ.get("CLOUDIF_PREVIEW_CANCEL_GRACE", DEFAULT_CANCEL_GRACE_SECONDS))
    now_ts = time.time() if now is None else float(now)
    cutoff = time.strftime("%Y-%m-%dT%H:%M:%SZ", time.gmtime(now_ts - max(0, grace)))

    queued_cancelled: list[int] = []
    for row in con.execute(
            "select id,detail_json from publication_jobs where environment=? and status='queued' "
            "and cancel_requested_at<>''", (PREVIEW_ENV,)).fetchall():
        detail = _json_loads(row["detail_json"], {})
        detail["cancel"] = {**dict(detail.get("cancel") or {}), "applied_at": stamp,
                            "applied_by": "housekeeping"}
        con.execute(
            "update publication_jobs set status='cancelled', step='cancelled', message=?, "
            "finished_at=?, detail_json=? where id=? and status='queued'",
            ("Cancelado pela fila antes de iniciar.", stamp,
             json.dumps(detail, ensure_ascii=False), int(row["id"])),
        )
        queued_cancelled.append(int(row["id"]))

    running_cancelled: list[int] = []
    for row in con.execute(
            "select id,detail_json from publication_jobs where environment=? and status='running' "
            "and cancel_requested_at<>'' and cancel_requested_at<?", (PREVIEW_ENV, cutoff)).fetchall():
        detail = _json_loads(row["detail_json"], {})
        detail["cancel"] = {**dict(detail.get("cancel") or {}), "applied_at": stamp,
                            "applied_by": "housekeeping:grace_expired"}
        con.execute(
            "update publication_jobs set status='cancelled', step='cancelled', message=?, "
            "finished_at=?, detail_json=? where id=? and status='running'",
            (f"Cancelamento aplicado após carência de {grace}s (runner não confirmou).", stamp,
             json.dumps(detail, ensure_ascii=False), int(row["id"])),
        )
        running_cancelled.append(int(row["id"]))

    duplicate_cancelled: list[int] = []
    duplicates = con.execute(
        "select dedupe_key, group_concat(id) as ids from publication_jobs where environment=? "
        "and status='queued' and dedupe_key<>'' group by dedupe_key having count(*)>1",
        (PREVIEW_ENV,)).fetchall()
    for row in duplicates:
        ids = sorted(int(item) for item in str(row["ids"] or "").split(",") if item.strip().isdigit())
        for extra in ids[1:]:
            con.execute(
                "update publication_jobs set status='cancelled', step='dedupe', message=?, "
                "finished_at=? where id=? and status='queued'",
                (f"Duplicado da chave {row['dedupe_key']} (mantido job {ids[0]}).", stamp, extra),
            )
            duplicate_cancelled.append(extra)

    if commit:
        con.commit()
    return {"ok": True, "queuedCancelled": queued_cancelled,
            "runningCancelled": running_cancelled, "duplicateCancelled": duplicate_cancelled,
            "changed": len(queued_cancelled) + len(running_cancelled) + len(duplicate_cancelled)}


# ---------------------------------------------------------------------------
# Status / CLI
# ---------------------------------------------------------------------------
def status(con: sqlite3.Connection, project: str = "") -> dict:
    ensure_schema(con)
    where = "where environment=?"
    params: list = [PREVIEW_ENV]
    if project:
        where += " and project_slug=?"
        params.append(project)
    by_status = {str(row[0]): int(row[1]) for row in con.execute(
        f"select status, count(*) from publication_jobs {where} group by 1", params).fetchall()}
    recent = [ _job_row_view(row) for row in con.execute(
        f"select * from publication_jobs {where} order by id desc limit 15", params).fetchall()]
    return {
        "ok": True, "environment": PREVIEW_ENV, "counts": by_status,
        "concurrency": concurrency_state(con),
        "recent": recent,
    }


def _print(payload) -> None:
    print(json.dumps(payload, ensure_ascii=False, sort_keys=True))


def main(argv: list[str] | None = None) -> int:
    parser = argparse.ArgumentParser(description="Fila de operações de preview (P1-B)")
    parser.add_argument("--db", default=os.environ.get(DB_ENV) or DEFAULT_DB)
    sub = parser.add_subparsers(dest="command", required=True)

    p_status = sub.add_parser("status")
    p_status.add_argument("--project", default="")

    p_policy = sub.add_parser("set-policy")
    p_policy.add_argument("--project", required=True)
    p_policy.add_argument("--watch-paths", default=None, help="lista/CSV/JSON de globs")
    p_policy.add_argument("--node", default=None)
    p_policy.add_argument("--actor", default="cli")

    p_show = sub.add_parser("show-policy")
    p_show.add_argument("--project", required=True)

    p_check = sub.add_parser("watch-check")
    p_check.add_argument("--project", required=True)
    p_check.add_argument("--paths", nargs="*", default=[])

    p_enq = sub.add_parser("enqueue")
    p_enq.add_argument("--project", required=True)
    p_enq.add_argument("--operation", default="preview_slot_materialize", choices=PREVIEW_OPS)
    p_enq.add_argument("--branch", default="")
    p_enq.add_argument("--commit", default="")
    p_enq.add_argument("--actor", default="cli")
    p_enq.add_argument("--detail", default="{}")
    p_enq.add_argument("--node", default="")

    p_claim = sub.add_parser("claim")
    p_claim.add_argument("--worker", default="cli")
    p_claim.add_argument("--project", default="")
    p_claim.add_argument("--node", default="")

    p_cancel = sub.add_parser("cancel")
    p_cancel.add_argument("--job", type=int, required=True)
    p_cancel.add_argument("--actor", default="cli")
    p_cancel.add_argument("--reason", default="")

    sub.add_parser("housekeeping")
    sub.add_parser("concurrency")

    args = parser.parse_args(argv)
    con = connect(args.db)
    try:
        if args.command == "status":
            _print(status(con, args.project))
        elif args.command == "set-policy":
            _print(set_policy(con, args.project, watch_paths=args.watch_paths, node=args.node,
                              actor=args.actor))
            con.commit()
        elif args.command == "show-policy":
            _print(project_policy(con, args.project))
        elif args.command == "watch-check":
            _print(watch_paths_allows(con, args.project, args.paths))
        elif args.command == "enqueue":
            payload = _json_loads(args.detail, {})
            result = enqueue_preview_job(con, project=args.project, actor=args.actor,
                                         operation=args.operation, detail=payload,
                                         branch=args.branch, commit=args.commit, node=args.node)
            con.commit()
            _print(result)
        elif args.command == "claim":
            result = claim_next_preview_job(con, worker=args.worker, project=args.project,
                                            node=args.node)
            _print({"ok": True, "job": result})
        elif args.command == "cancel":
            result = cancel_preview_job(con, args.job, actor=args.actor, reason=args.reason)
            con.commit()
            _print(result)
        elif args.command == "housekeeping":
            _print(housekeeping(con))
        elif args.command == "concurrency":
            _print(concurrency_state(con))
    finally:
        con.close()
    return 0


if __name__ == "__main__":
    raise SystemExit(main())
