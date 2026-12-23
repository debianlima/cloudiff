#!/usr/bin/env python3
"""CloudIFF G3 — GitHub feedback for branch previews.

Closes the GitHub loop started by G1 (credential in OpenBao) and G2 (webhook):

* PR comment (created once per PR and edited in place) + commit status/check
  (`context`, default ``cloudiff/preview``) carrying the preview **URL** and the
  **commit SHA**;
* per-project preview configuration: ``preview_env``, ``preview_build_args``,
  ``preview_labels`` (G2) and ``watch_paths`` (P1-B policy store);
* PR closed -> preview removed (G2 ``release_branch_preview``) and the feedback
  reflects the removal;
* asynchronous delivery: webhook handler only *enqueues* (table
  ``github_feedback_jobs``); the worker resolves the GitHub credential from the
  G1 OpenBao doc (PAT / OAuth token / GitHub App installation token) and calls
  the GitHub API with retry/backoff.  Token never leaves the process, never is
  printed or stored.

No secrets: ``preview_env``/``preview_build_args`` reject secret-looking names
or values; comments/statuses never include env values or build args.
"""
from __future__ import annotations

import argparse
import json
import os
import re
import sqlite3
import sys
import time
from typing import Any

DB_ENV = "CLOUDIF_PORTAL_DB"
DEFAULT_DB = "/var/lib/cloudif/portal/cloudif-portal.db"
ENV_RE = re.compile(r"^[A-Za-z_][A-Za-z0-9_]{0,127}$")
ARG_RE = re.compile(r"^-{0,2}[A-Za-z0-9_][A-Za-z0-9_.-]{0,63}(=.*)?$")
LABEL_RE = re.compile(r"^[a-z0-9][a-z0-9._-]{0,31}$")
CONTEXT_RE = re.compile(r"^[A-Za-z0-9][A-Za-z0-9._/-]{0,63}$")
SHA_RE = re.compile(r"^[0-9a-f]{7,64}$")
MAX_ENV_KEYS = 64
MAX_BUILD_ARGS = 64
MAX_LABELS = 8
MAX_WATCH_PATHS = 64
MAX_VALUE_LEN = 2048
DEFAULT_CONTEXT = "cloudiff/preview"
MAX_ATTEMPTS = 5
RETRY_CODES = ("github_unavailable", "github_rate_limited")
STATUS_STATES = ("pending", "online", "failed", "expired", "removed")

#: nomes reservados da plataforma e palavras que denunciam segredo
RESERVED_PREFIXES = ("CLOUDIF_", "CLOUDIFF_", "CLOUDIF-", "CLOUDIFF-")
SECRET_WORDS = (
    "TOKEN", "SECRET", "PASSWORD", "PASSWD", "PRIVATE_KEY", "PRIVATEKEY",
    "CREDENTIAL", "API_KEY", "APIKEY", "ACCESS_KEY", "SESSION_KEY",
    "SSH_KEY", "CLIENT_KEY", "PEM",
)
SECRET_VALUE_PATTERNS = (
    re.compile(r"^gh[pousr]_[A-Za-z0-9]{20,}$"),
    re.compile(r"^github_pat_[A-Za-z0-9_]{20,}$"),
    re.compile(r"-----BEGIN [A-Z ]+-----"),
    re.compile(r"^sk-[A-Za-z0-9_-]{16,}$"),
    re.compile(r"^AKIA[0-9A-Z]{16}$"),
    re.compile(r"^eyJ[A-Za-z0-9_-]{10,}\.[A-Za-z0-9_-]{10,}"),
)

SCHEMA_SQL = """
CREATE TABLE IF NOT EXISTS github_feedback_jobs (
  id             INTEGER PRIMARY KEY AUTOINCREMENT,
  project_slug   TEXT NOT NULL,
  repo_full_name TEXT NOT NULL,
  pr_number      INTEGER NOT NULL DEFAULT 0,
  branch         TEXT NOT NULL DEFAULT '',
  commit_sha     TEXT NOT NULL DEFAULT '',
  action         TEXT NOT NULL CHECK (action IN ('status','comment')),
  state          TEXT NOT NULL DEFAULT '',
  context        TEXT NOT NULL DEFAULT '',
  target_url     TEXT NOT NULL DEFAULT '',
  description    TEXT NOT NULL DEFAULT '',
  body           TEXT NOT NULL DEFAULT '',
  dedupe_key     TEXT NOT NULL UNIQUE,
  status         TEXT NOT NULL DEFAULT 'queued'
                 CHECK (status IN ('queued','running','done','failed','skipped')),
  attempts       INTEGER NOT NULL DEFAULT 0,
  last_error     TEXT NOT NULL DEFAULT '',
  next_attempt_at REAL NOT NULL DEFAULT 0,
  created_at     TEXT NOT NULL,
  updated_at     TEXT NOT NULL,
  finished_at    TEXT
);
CREATE INDEX IF NOT EXISTS idx_gfj_queue ON github_feedback_jobs (status, next_attempt_at, id);
CREATE INDEX IF NOT EXISTS idx_gfj_project ON github_feedback_jobs (project_slug, created_at DESC);

CREATE TABLE IF NOT EXISTS github_feedback_comments (
  project_slug   TEXT NOT NULL,
  pr_number      INTEGER NOT NULL,
  repo_full_name TEXT NOT NULL DEFAULT '',
  comment_id     INTEGER NOT NULL DEFAULT 0,
  comment_url    TEXT NOT NULL DEFAULT '',
  last_state     TEXT NOT NULL DEFAULT '',
  updated_at     TEXT NOT NULL,
  PRIMARY KEY (project_slug, pr_number)
);

CREATE TABLE IF NOT EXISTS github_feedback_pr_state (
  project_slug   TEXT NOT NULL,
  pr_number      INTEGER NOT NULL,
  repo_full_name TEXT NOT NULL DEFAULT '',
  branch         TEXT NOT NULL DEFAULT '',
  head_sha       TEXT NOT NULL DEFAULT '',
  slot           INTEGER NOT NULL DEFAULT 0,
  stage_code     TEXT NOT NULL DEFAULT '',
  url            TEXT NOT NULL DEFAULT '',
  last_state     TEXT NOT NULL DEFAULT '',
  updated_at     TEXT NOT NULL,
  PRIMARY KEY (project_slug, pr_number)
);

-- colunas aditivas em github_webhook_repos (config por projeto)
-- preview_env_json, preview_build_args_json, feedback_enabled, commit_status_context
"""

REPO_COLUMNS = (
    ("preview_env_json", "TEXT NOT NULL DEFAULT '{}'"),
    ("preview_build_args_json", "TEXT NOT NULL DEFAULT '[]'"),
    ("feedback_enabled", "INTEGER NOT NULL DEFAULT 1"),
    ("commit_status_context", "TEXT NOT NULL DEFAULT 'cloudiff/preview'"),
)

CONFIG_DDL = (
    "CREATE TABLE IF NOT EXISTS project_preview_config ("
    "project_slug TEXT PRIMARY KEY, preview_env_json TEXT NOT NULL DEFAULT '{}', "
    "preview_build_args_json TEXT NOT NULL DEFAULT '[]', "
    "preview_labels_json TEXT NOT NULL DEFAULT '[]', "
    "feedback_enabled INTEGER NOT NULL DEFAULT 1, "
    "commit_status_context TEXT NOT NULL DEFAULT 'cloudiff/preview', "
    "updated_by TEXT NOT NULL DEFAULT '', updated_at TEXT NOT NULL DEFAULT '')"
)


# ---------------------------------------------------------------------------
# utilidades
# ---------------------------------------------------------------------------
def now_ts(now: float | None = None) -> float:
    return time.time() if now is None else float(now)


def now_iso(now: float | None = None) -> str:
    return time.strftime("%Y-%m-%dT%H:%M:%SZ", time.gmtime(now_ts(now)))


def _json_loads(value: Any, default: Any = None) -> Any:
    if isinstance(value, (dict, list)):
        return value
    try:
        return json.loads(value or "")
    except Exception:
        return default


def _json_dumps(value: Any) -> str:
    return json.dumps(value, ensure_ascii=False, sort_keys=True, separators=(",", ":"))


def _row_get(row: Any, key: str, default: Any = None) -> Any:
    if row is None:
        return default
    try:
        if isinstance(row, sqlite3.Row):
            return row[key] if key in row.keys() else default
        data = dict(row)
        return data.get(key, default)
    except Exception:
        return default


def _db_path(db_path: str | None = None) -> str:
    return str(db_path or os.environ.get(DB_ENV) or DEFAULT_DB)


def connect(db_path: str | None = None, *, readonly: bool = False) -> sqlite3.Connection:
    path = _db_path(db_path)
    if readonly:
        con = sqlite3.connect("file:%s?mode=ro" % path, uri=True, timeout=20)
    else:
        con = sqlite3.connect(path, timeout=20)
    con.row_factory = sqlite3.Row
    con.execute("pragma busy_timeout=20000")
    return con


# ---------------------------------------------------------------------------
# schema
# ---------------------------------------------------------------------------
def _table_columns(con: sqlite3.Connection, table: str) -> set[str]:
    try:
        return {str(row[1]) for row in con.execute(f"pragma table_info({table})")}
    except sqlite3.Error:
        return set()


def ensure_schema(con: sqlite3.Connection) -> dict[str, Any]:
    """Migração aditiva e idempotente. Não faz commit (quem chama decide)."""
    created: list[str] = []
    for statement in SCHEMA_SQL.split(";"):
        text = statement.strip()
        if not text:
            continue
        con.execute(text)
        if text.upper().startswith("CREATE TABLE"):
            created.append(text.split()[5] if len(text.split()) > 5 else "")
    cols = _table_columns(con, "github_webhook_repos")
    added: list[str] = []
    if cols:
        for name, ddl in REPO_COLUMNS:
            if name in cols:
                continue
            try:
                con.execute(f"alter table github_webhook_repos add column {name} {ddl}")
                added.append(name)
            except sqlite3.OperationalError as error:
                if "duplicate column name" not in str(error).lower():
                    raise
    con.execute(CONFIG_DDL)
    return {"ok": True, "tables": [t for t in created if t], "columnsAdded": added}


def schema_present(con: sqlite3.Connection) -> bool:
    names = {str(r[0]) for r in con.execute(
        "select name from sqlite_master where type='table' and name in "
        "('github_feedback_jobs','github_feedback_comments','github_feedback_pr_state')")}
    return len(names) == 3


# ---------------------------------------------------------------------------
# validação da configuração por projeto (sem segredos)
# ---------------------------------------------------------------------------
class ConfigError(ValueError):
    def __init__(self, code: str, message: str):
        super().__init__(message)
        self.code = code
        self.message = message


def looks_secret_key(name: Any) -> bool:
    upper = str(name or "").upper()
    return any(word in upper for word in SECRET_WORDS)


def looks_secret_value(value: Any) -> bool:
    text = str(value or "").strip()
    if not text:
        return False
    return any(pattern.search(text) for pattern in SECRET_VALUE_PATTERNS)


def normalize_preview_env(value: Any) -> dict[str, str]:
    """Aceita dict {KEY: VALUE} (ou lista KEY=VALUE). Rejeita segredos."""
    if value is None:
        return {}
    if isinstance(value, str):
        text = value.strip()
        if not text:
            return {}
        if text.startswith("{"):
            loaded = _json_loads(text, None)
            if loaded is None:
                raise ConfigError("preview_env_invalid", "preview_env JSON inválido.")
            value = loaded
        else:
            value = [part for part in re.split(r"[\n,]+", text) if part.strip()]
    if isinstance(value, (list, tuple)):
        pairs: dict[str, Any] = {}
        for item in value:
            text = str(item or "").strip()
            if not text:
                continue
            if "=" not in text:
                raise ConfigError("preview_env_invalid", "Use KEY=VALUE em preview_env.")
            key, val = text.split("=", 1)
            pairs[key.strip()] = val
        value = pairs
    if not isinstance(value, dict):
        raise ConfigError("preview_env_invalid", "preview_env deve ser um objeto KEY: VALUE.")
    if len(value) > MAX_ENV_KEYS:
        raise ConfigError("preview_env_too_large", f"Máximo de {MAX_ENV_KEYS} variáveis em preview_env.")
    out: dict[str, str] = {}
    for key, val in value.items():
        name = str(key or "").strip()
        if not ENV_RE.fullmatch(name):
            raise ConfigError("preview_env_invalid", f"Nome de variável inválido em preview_env: {name[:40]!r}.")
        if name.upper().startswith(RESERVED_PREFIXES):
            raise ConfigError("preview_env_reserved", f"{name} é reservado da plataforma.")
        if looks_secret_key(name):
            raise ConfigError("preview_env_secret_forbidden",
                              f"{name} parece segredo; use o cofre (OpenBao) e não preview_env.")
        text = str(val if val is not None else "")
        if "\n" in text or "\r" in text or len(text) > MAX_VALUE_LEN:
            raise ConfigError("preview_env_invalid", f"Valor de {name} inválido (linha única, até {MAX_VALUE_LEN}).")
        if looks_secret_value(text):
            raise ConfigError("preview_env_secret_forbidden",
                              f"O valor de {name} parece um segredo e não é permitido em preview_env.")
        out[name] = text
    return dict(sorted(out.items()))


def normalize_build_args(value: Any) -> list[str]:
    """Lista de argumentos de build (sem segredos). Aceita lista ou string."""
    if value is None:
        return []
    if isinstance(value, str):
        text = value.strip()
        if not text:
            return []
        if text.startswith("["):
            loaded = _json_loads(text, None)
            if loaded is None:
                raise ConfigError("preview_build_args_invalid", "preview_build_args JSON inválido.")
            value = loaded
        else:
            value = [part for part in re.split(r"[\n,]+", text) if part.strip()]
    if not isinstance(value, (list, tuple)):
        raise ConfigError("preview_build_args_invalid", "preview_build_args deve ser uma lista de textos.")
    if len(value) > MAX_BUILD_ARGS:
        raise ConfigError("preview_build_args_too_large", f"Máximo de {MAX_BUILD_ARGS} build args.")
    out: list[str] = []
    for item in value:
        arg = str(item if item is not None else "").strip()
        if not arg:
            continue
        if len(arg) > MAX_VALUE_LEN or "\n" in arg or "\r" in arg:
            raise ConfigError("preview_build_args_invalid", "Build arg inválido (linha única).")
        if not ARG_RE.fullmatch(arg):
            raise ConfigError("preview_build_args_invalid", f"Build arg inválido: {arg[:60]!r}.")
        key = arg.lstrip("-").split("=", 1)[0]
        if looks_secret_key(key):
            raise ConfigError("preview_build_args_secret_forbidden",
                              f"{key} parece segredo; build args não podem carregar segredos.")
        if "=" in arg and looks_secret_value(arg.split("=", 1)[1]):
            raise ConfigError("preview_build_args_secret_forbidden",
                              f"O valor de {key} parece um segredo e não é permitido em preview_build_args.")
        if arg not in out:
            out.append(arg)
    return out


def normalize_preview_labels(value: Any) -> list[str]:
    if value is None:
        return []
    if isinstance(value, str):
        raw = [part for part in re.split(r"[,\s]+", value) if part]
    elif isinstance(value, (list, tuple, set)):
        raw = list(value)
    else:
        raise ConfigError("preview_labels_invalid", "preview_labels deve ser uma lista.")
    out: list[str] = []
    for item in raw:
        text = str(item or "").strip().lower()
        if not text:
            continue
        if not LABEL_RE.fullmatch(text):
            raise ConfigError("preview_labels_invalid",
                              f"Label inválido: {str(item)[:40]!r} (até 32, [a-z0-9._-]).")
        if text not in out:
            out.append(text)
    if len(out) > MAX_LABELS:
        raise ConfigError("preview_labels_invalid", f"Máximo de {MAX_LABELS} labels.")
    return out


def normalize_watch_paths(value: Any) -> list[str]:
    try:
        import preview_queue as pq

        patterns = pq.normalize_watch_paths(value)
    except Exception:
        if value is None:
            return []
        if isinstance(value, str):
            text = value.strip()
            if not text:
                return []
            patterns = [p.strip() for p in re.split(r"[,\n]+", text) if p.strip()]
        elif isinstance(value, (list, tuple)):
            patterns = [str(p).strip() for p in value if str(p or "").strip()]
        else:
            raise ConfigError("watch_paths_invalid", "watch_paths deve ser uma lista de padrões.")
    if len(patterns) > MAX_WATCH_PATHS:
        raise ConfigError("watch_paths_too_large", f"Máximo de {MAX_WATCH_PATHS} watch paths.")
    for pattern in patterns:
        if len(pattern) > 256 or ".." in pattern.split("/"):
            raise ConfigError("watch_paths_invalid", f"Padrão inválido: {pattern[:60]!r}.")
    return patterns


def normalize_context(value: Any) -> str:
    text = str(value or "").strip() or DEFAULT_CONTEXT
    if not CONTEXT_RE.fullmatch(text):
        raise ConfigError("commit_status_context_invalid",
                          "commit_status_context inválido (até 64, [A-Za-z0-9._/-]).")
    return text


# ---------------------------------------------------------------------------
# configuração por projeto
# ---------------------------------------------------------------------------
def _repo_row(con: sqlite3.Connection, slug: str, repo: str = "") -> sqlite3.Row | None:
    if repo:
        row = con.execute(
            "select * from github_webhook_repos where lower(repo_full_name)=lower(?) and project_slug=?",
            (repo, slug)).fetchone()
        if row is not None:
            return row
    return con.execute(
        "select * from github_webhook_repos where project_slug=? order by active desc, updated_at desc limit 1",
        (slug,)).fetchone()


def _config_row(con: sqlite3.Connection, slug: str) -> sqlite3.Row | None:
    try:
        return con.execute("select * from project_preview_config where project_slug=?", (slug,)).fetchone()
    except sqlite3.Error:
        return None


def effective_config(con: sqlite3.Connection, slug: str, repo: str = "") -> dict[str, Any]:
    """Config efetiva do projeto: github_webhook_repos > project_preview_config > defaults."""
    ensure_schema(con)
    out: dict[str, Any] = {
        "project": slug,
        "repo": "",
        "preview_env": {},
        "preview_build_args": [],
        "preview_labels": [],
        "watch_paths": [],
        "feedback_enabled": True,
        "commit_status_context": DEFAULT_CONTEXT,
    }
    base = _config_row(con, slug)
    if base is not None:
        out["preview_env"] = _json_loads(_row_get(base, "preview_env_json", "{}"), {}) or {}
        out["preview_build_args"] = _json_loads(_row_get(base, "preview_build_args_json", "[]"), []) or []
        out["preview_labels"] = _json_loads(_row_get(base, "preview_labels_json", "[]"), []) or []
        out["feedback_enabled"] = bool(int(_row_get(base, "feedback_enabled", 1) or 0))
        out["commit_status_context"] = str(_row_get(base, "commit_status_context", DEFAULT_CONTEXT) or DEFAULT_CONTEXT)
    row = _repo_row(con, slug, repo)
    if row is not None:
        out["repo"] = str(_row_get(row, "repo_full_name", "") or "")
        env = _json_loads(_row_get(row, "preview_env_json", "{}"), {})
        if isinstance(env, dict) and env:
            out["preview_env"] = env
        args = _json_loads(_row_get(row, "preview_build_args_json", "[]"), [])
        if isinstance(args, list) and args:
            out["preview_build_args"] = args
        labels = _json_loads(_row_get(row, "preview_labels_json", "[]"), [])
        if isinstance(labels, list):
            out["preview_labels"] = [str(item).strip() for item in labels if str(item).strip()]
        out["feedback_enabled"] = bool(int(_row_get(row, "feedback_enabled", 1) if _row_get(row, "feedback_enabled", 1) is not None else 1))
        context = str(_row_get(row, "commit_status_context", DEFAULT_CONTEXT) or DEFAULT_CONTEXT)
        out["commit_status_context"] = context
    try:
        import preview_queue as pq

        out["watch_paths"] = list(pq.project_watch_paths(con, slug) or [])
    except Exception:
        pass
    return out


def set_config(con: sqlite3.Connection, slug: str, *, repo: str = "",
               preview_env: Any = None, preview_build_args: Any = None,
               preview_labels: Any = None, watch_paths: Any = None,
               feedback_enabled: Any = None, commit_status_context: Any = None,
               actor: str = "cli", now: float | None = None,
               have_env: bool = False, have_build_args: bool = False,
               have_labels: bool = False, have_watch: bool = False) -> dict[str, Any]:
    """Grava a configuração por projeto (só os campos fornecidos)."""
    ensure_schema(con)
    slug = str(slug or "").strip()
    if not slug:
        raise ConfigError("invalid_project", "Projeto obrigatório.")
    env = normalize_preview_env(preview_env) if have_env else None
    args = normalize_build_args(preview_build_args) if have_build_args else None
    labels = normalize_preview_labels(preview_labels) if have_labels else None
    paths = normalize_watch_paths(watch_paths) if have_watch else None
    context = normalize_context(commit_status_context) if commit_status_context is not None else None
    enabled = None
    if feedback_enabled is not None:
        enabled = 1 if str(feedback_enabled).strip().lower() in ("1", "on", "true", "yes", "sim") else 0
    stamp = now_iso(now)
    row = _repo_row(con, slug, repo)
    if row is not None and (env is not None or args is not None or labels is not None
                            or enabled is not None or context is not None):
        repo_name = str(_row_get(row, "repo_full_name", "") or "")
        sets: list[str] = []
        vals: list[Any] = []
        if env is not None:
            sets.append("preview_env_json=?"); vals.append(_json_dumps(env))
        if args is not None:
            sets.append("preview_build_args_json=?"); vals.append(_json_dumps(args))
        if labels is not None:
            sets.append("preview_labels_json=?"); vals.append(_json_dumps(labels))
        if enabled is not None:
            sets.append("feedback_enabled=?"); vals.append(enabled)
        if context is not None:
            sets.append("commit_status_context=?"); vals.append(context)
        sets.extend(["updated_at=?", "updated_by=?"]); vals.extend([stamp, str(actor or "cli")])
        con.execute(f"update github_webhook_repos set {', '.join(sets)} where repo_full_name=?",
                    (*vals, repo_name))
    if paths is not None:
        import preview_queue as pq

        pq.set_policy(con, slug, watch_paths=paths, actor=actor, now=now)
    if paths is not None or (row is None and (env is not None or args is not None or labels is not None
                                              or enabled is not None or context is not None)):
        cur = _config_row(con, slug)
        cur_env = _json_loads(_row_get(cur, "preview_env_json", "{}"), {}) or {}
        cur_args = _json_loads(_row_get(cur, "preview_build_args_json", "[]"), []) or []
        cur_labels = _json_loads(_row_get(cur, "preview_labels_json", "[]"), []) or []
        cur_enabled = int(_row_get(cur, "feedback_enabled", 1) or 0) if cur is not None else 1
        cur_context = str(_row_get(cur, "commit_status_context", DEFAULT_CONTEXT) or DEFAULT_CONTEXT)
        con.execute(
            "insert into project_preview_config(project_slug, preview_env_json, preview_build_args_json, "
            "preview_labels_json, feedback_enabled, commit_status_context, updated_by, updated_at) "
            "values(?,?,?,?,?,?,?,?) on conflict(project_slug) do update set "
            "preview_env_json=excluded.preview_env_json, preview_build_args_json=excluded.preview_build_args_json, "
            "preview_labels_json=excluded.preview_labels_json, feedback_enabled=excluded.feedback_enabled, "
            "commit_status_context=excluded.commit_status_context, updated_by=excluded.updated_by, "
            "updated_at=excluded.updated_at",
            (slug, _json_dumps(env if env is not None else cur_env),
             _json_dumps(args if args is not None else cur_args),
             _json_dumps(labels if labels is not None else cur_labels),
             enabled if enabled is not None else cur_enabled,
             context if context is not None else cur_context, str(actor or "cli"), stamp),
        )
    con.commit()
    return effective_config(con, slug, repo)


# ---------------------------------------------------------------------------
# mensagens (Markdown) — nunca incluem segredos/env/build args
# ---------------------------------------------------------------------------
STATE_LABEL = {
    "pending": "⏳ provisionando",
    "online": "✅ online",
    "failed": "❌ falhou",
    "expired": "⌛ expirado",
    "removed": "🗑️ removido",
}


def _short_sha(sha: str) -> str:
    sha = str(sha or "").strip()
    return sha[:12] if len(sha) > 12 else sha


def _md_value(value: Any, limit: int = 200) -> str:
    text = str(value or "").replace("\r", " ").replace("\n", " ").replace("`", "'").strip()
    return text[:limit]


def comment_marker(slug: str, pr_number: int) -> str:
    return f"<!-- cloudiff-preview:{slug}:{pr_number} -->"


def build_comment_body(*, slug: str, pr_number: int, state: str, stage: str, url: str,
                       commit: str, branch: str, reason: str = "") -> str:
    lines = [
        comment_marker(slug, pr_number),
        f"### Preview CloudIFF — {_md_value(stage, 24) or 'preview'} — {STATE_LABEL.get(state, state)}",
        "",
        "| Campo | Valor |",
        "|---|---|",
        f"| Status | {STATE_LABEL.get(state, _md_value(state, 24))} |",
    ]
    if url:
        lines.append(f"| URL | {_md_value(url, 240)} |")
    if commit:
        lines.append(f"| Commit | `{_md_value(_short_sha(commit), 40)}` |")
    if branch:
        lines.append(f"| Branch | `{_md_value(branch, 120)}` |")
    if reason:
        lines.append(f"| Motivo | {_md_value(reason, 120)} |")
    lines.append("")
    if state == "pending":
        lines.append("_Preview provisionando; este comentário e o status do commit serão atualizados automaticamente._")
    elif state == "online":
        lines.append("_Preview pronto. O status do commit foi atualizado com a URL._")
    elif state == "removed":
        lines.append("_Preview removido (slot liberado). Nenhum ambiente ativo para esta branch._")
    elif state == "expired":
        lines.append("_Preview expirado (TTL de 4h sem reativação). Reabra o preview para um novo ciclo._")
    elif state == "failed":
        lines.append("_A materialização do preview falhou; verifique os logs do job no portal._")
    return "\n".join(lines) + "\n"


def build_status_description(*, state: str, stage: str, reason: str = "") -> str:
    stage = _md_value(stage, 24)
    if state == "pending":
        return f"Preview {stage} provisionando"[:140]
    if state == "online":
        return f"Preview {stage} online"[:140]
    if state == "removed":
        return (f"Preview {stage} removido" + (f" ({_md_value(reason, 40)})" if reason else ""))[:140]
    if state == "expired":
        return f"Preview {stage} expirado (TTL)"[:140]
    if state == "failed":
        return f"Preview {stage} falhou"[:140]
    return f"Preview {stage} {state}"[:140]


STATUS_API_STATE = {
    "pending": "pending",
    "online": "success",
    "failed": "failure",
    "expired": "error",
    "removed": "success",
}


# ---------------------------------------------------------------------------
# enqueue
# ---------------------------------------------------------------------------
def _insert_job(con: sqlite3.Connection, *, slug: str, repo: str, pr_number: int, branch: str,
                commit: str, action: str, state: str, context: str, target_url: str,
                description: str, body: str, dedupe_key: str, now: float) -> bool:
    stamp = now_iso(now)
    cur = con.execute(
        "insert or ignore into github_feedback_jobs(project_slug, repo_full_name, pr_number, branch, "
        "commit_sha, action, state, context, target_url, description, body, dedupe_key, status, "
        "next_attempt_at, created_at, updated_at) values(?,?,?,?,?,?,?,?,?,?,?,?,'queued',?,?,?)",
        (slug, repo, int(pr_number), branch[:120], str(commit or "").lower()[:64], action, state,
         context, target_url[:500], description[:200], body, dedupe_key, now, stamp, stamp),
    )
    return bool(cur.rowcount)


def _enqueue_feedback(con: sqlite3.Connection, *, slug: str, repo: str, pr_number: int,
                      branch: str, commit: str, state: str, stage: str, url: str,
                      context: str, reason: str = "", now: float | None = None) -> dict[str, Any]:
    """Enfileira status do commit + comentário no PR (idempotente por estado/SHA)."""
    stamp = now_ts(now)
    sha = str(commit or "").strip().lower()
    out = {"status": 0, "comment": 0, "dedupe": []}
    if sha and SHA_RE.fullmatch(sha):
        dedupe = f"status:{slug}:{sha}:{state}:{context}"
        inserted = _insert_job(
            con, slug=slug, repo=repo, pr_number=pr_number, branch=branch, commit=sha,
            action="status", state=state, context=context,
            target_url=url if state in ("pending", "online") else "",
            description=build_status_description(state=state, stage=stage, reason=reason),
            body="", dedupe_key=dedupe, now=stamp)
        if inserted:
            out["status"] = 1
    if pr_number:
        body = build_comment_body(slug=slug, pr_number=pr_number, state=state, stage=stage,
                                  url=url, commit=sha, branch=branch, reason=reason)
        dedupe = f"comment:{slug}:{pr_number}:{state}:{sha[:12]}"
        inserted = _insert_job(
            con, slug=slug, repo=repo, pr_number=pr_number, branch=branch, commit=sha,
            action="comment", state=state, context=context, target_url=url,
            description=f"comentario PR #{pr_number} {state}", body=body,
            dedupe_key=dedupe, now=stamp)
        if inserted:
            out["comment"] = 1
    return out


def _upsert_pr_state(con: sqlite3.Connection, *, slug: str, pr_number: int, repo: str, branch: str,
                     head_sha: str, slot: int, stage: str, url: str, state: str, now: float) -> None:
    con.execute(
        "insert into github_feedback_pr_state(project_slug, pr_number, repo_full_name, branch, "
        "head_sha, slot, stage_code, url, last_state, updated_at) values(?,?,?,?,?,?,?,?,?,?) "
        "on conflict(project_slug, pr_number) do update set repo_full_name=excluded.repo_full_name, "
        "branch=excluded.branch, head_sha=excluded.head_sha, slot=excluded.slot, "
        "stage_code=excluded.stage_code, url=excluded.url, last_state=excluded.last_state, "
        "updated_at=excluded.updated_at",
        (slug, int(pr_number), repo, branch, str(head_sha or "").lower(), int(slot or 0),
         stage, url, state, now_iso(now)),
    )


def _stage_label(body: dict[str, Any], slot: Any = None) -> str:
    stage = str(body.get("stageCode") or body.get("stage_code") or "")
    if not stage and slot:
        try:
            import preview_slots as ps

            stage = ps.stage_code(int(slot))
        except Exception:
            stage = f"W{int(slot)}" if slot else ""
    return stage


def _slot_from_body(body: dict[str, Any]) -> int:
    try:
        return int(body.get("slot") or 0)
    except (TypeError, ValueError):
        return 0


def on_event(con: sqlite3.Connection, cfg: dict[str, Any], event: str, payload: dict[str, Any],
             status: int, body: dict[str, Any], delivery: str = "",
             now: float | None = None) -> dict[str, Any]:
    """Chamado pelo webhook G2 depois do processamento; só enfileira (nunca chama a API).

    Falhas aqui nunca podem derrubar o webhook: o chamador envolve em try/except.
    """
    if not cfg or not cfg.get("feedback_enabled", True):
        return {"ok": True, "enqueued": 0, "reason": "feedback_disabled"}
    slug = str(cfg.get("project") or "")
    repo = str(cfg.get("repo") or "")
    if not slug or not repo:
        return {"ok": True, "enqueued": 0, "reason": "config_missing"}
    context = str(cfg.get("commit_status_context") or DEFAULT_CONTEXT)
    action = str(body.get("action") or "")
    stamp = now_ts(now)
    ensure_schema(con)
    result = {"ok": True, "action": action, "status": 0, "comment": 0}
    pr_payload = payload.get("pull_request") if isinstance(payload.get("pull_request"), dict) else {}
    head = pr_payload.get("head") if isinstance(pr_payload.get("head"), dict) else {}

    if event == "pull_request":
        try:
            pr_number = int(body.get("pr") or payload.get("number") or pr_payload.get("number") or 0)
        except (TypeError, ValueError):
            pr_number = 0
        branch = str(body.get("branch") or head.get("ref") or "")
        sha = str(body.get("commit") or head.get("sha") or "").strip().lower()
        payload_action = str(payload.get("action") or "").strip().lower()
        merged = bool(pr_payload.get("merged") or body.get("merged"))
        slot = _slot_from_body(body)
        stage = _stage_label(body, slot)
        url = str(body.get("url") or "")
        if action == "create_branch_preview":
            state, reason = "pending", ""
        elif action == "materialize_branch_preview":
            state, reason = ("online" if body.get("status") in ("online", "degraded") else "pending"), ""
        elif action == "already_queued":
            state, reason = "pending", ""
        elif action == "already_at_commit":
            state, reason = "online", ""
        elif action == "release_branch_preview":
            state = "removed"
            reason = ("PR fechado (merge)" if merged else "PR fechado") if payload_action == "closed" \
                else f"label removida ({payload_action})"
        elif action == "no_active_branch_preview" and payload_action == "closed":
            state, reason = "removed", "PR fechado (sem preview ativo)"
            url = ""
        else:
            return {"ok": True, "enqueued": 0, "reason": "no_feedback_for_action",
                    "action": action}
        if not pr_number:
            return {"ok": True, "enqueued": 0, "reason": "missing_pr_number"}
        if state != "removed" and not sha:
            return {"ok": True, "enqueued": 0, "reason": "missing_head_sha"}
        enq = _enqueue_feedback(con, slug=slug, repo=repo, pr_number=pr_number, branch=branch,
                                commit=sha, state=state, stage=stage, url=url,
                                context=context, reason=reason, now=stamp)
        _upsert_pr_state(con, slug=slug, pr_number=pr_number, repo=repo, branch=branch,
                         head_sha=sha, slot=slot, stage=stage, url=url, state=state, now=stamp)
        result.update(enq)
        result["state"] = state
        result["pr"] = pr_number
        return result

    if event == "push":
        branch = str(body.get("branch") or "")
        if not branch:
            ref = str(payload.get("ref") or "")
            branch = ref[len("refs/heads/"):] if ref.startswith("refs/heads/") else ""
        if not branch or branch == str(cfg.get("main_branch") or "main"):
            return {"ok": True, "enqueued": 0, "reason": "main_or_unknown_branch"}
        sha = str(body.get("commit") or payload.get("after") or "").strip().lower()
        if not SHA_RE.fullmatch(sha) or set(sha) == {"0"}:
            return {"ok": True, "enqueued": 0, "reason": "no_commit"}
        slot = _slot_from_body(body)
        stage = _stage_label(body, slot)
        url = str(body.get("url") or "")
        if action in ("create_branch_preview", "materialize_branch_preview", "already_queued"):
            state, reason = "pending", ""
        elif action == "already_at_commit":
            state, reason = "online", ""
        elif action == "release_branch_preview":
            state, reason = "removed", "branch removida"
        else:
            return {"ok": True, "enqueued": 0, "reason": "no_feedback_for_action", "action": action}
        mapping = con.execute(
            "select pr_number, slot from github_webhook_pull_requests where project_slug=? "
            "and head_ref=? and state='open' order by updated_at desc limit 1", (slug, branch)).fetchone()
        pr_number = int(_row_get(mapping, "pr_number", 0) or 0)
        if not slot and mapping is not None:
            slot = int(_row_get(mapping, "slot", 0) or 0)
            stage = _stage_label(body, slot)
        enq = _enqueue_feedback(con, slug=slug, repo=repo, pr_number=pr_number, branch=branch,
                                commit=sha, state=state, stage=stage, url=url,
                                context=context, reason=reason, now=stamp)
        if pr_number:
            _upsert_pr_state(con, slug=slug, pr_number=pr_number, repo=repo, branch=branch,
                             head_sha=sha, slot=slot, stage=stage, url=url, state=state, now=stamp)
        result.update(enq)
        result["state"] = state
        if pr_number:
            result["pr"] = pr_number
        return result

    return {"ok": True, "enqueued": 0, "reason": "ignored_event"}


def attach_preview_config(con: sqlite3.Connection, slug: str, job_id: int, cfg: dict[str, Any]) -> bool:
    """Acrescenta preview_env/preview_build_args ao detail_json do job (aditivo, idempotente)."""
    if not job_id or not cfg:
        return False
    env = cfg.get("preview_env") or {}
    args = cfg.get("preview_build_args") or []
    if not env and not args:
        return False
    row = con.execute("select detail_json, status from publication_jobs where id=? and project_slug=?",
                      (int(job_id), slug)).fetchone()
    if row is None:
        return False
    detail = _json_loads(_row_get(row, "detail_json", "{}"), {})
    if not isinstance(detail, dict):
        detail = {}
    changed = False
    if env and detail.get("preview_env") != env:
        detail["preview_env"] = env
        changed = True
    if args and detail.get("preview_build_args") != args:
        detail["preview_build_args"] = args
        changed = True
    if not changed:
        return False
    con.execute("update publication_jobs set detail_json=? where id=?",
                (_json_dumps(detail), int(job_id)))
    return True


# ---------------------------------------------------------------------------
# reconcile (estado do slot → feedback final)
# ---------------------------------------------------------------------------
def _latest_slot_job(con: sqlite3.Connection, slug: str, slot: int, branch: str) -> dict[str, Any] | None:
    rows = con.execute(
        "select id, operation, status, step, detail_json from publication_jobs where project_slug=? "
        "and environment='preview' and operation in ('preview_slot_create','preview_slot_materialize') "
        "order by id desc limit 30", (slug,)).fetchall()
    for row in rows:
        detail = _json_loads(_row_get(row, "detail_json", "{}"), {})
        if not isinstance(detail, dict):
            continue
        if int(detail.get("slot") or 0) != int(slot):
            continue
        detail_branch = str(detail.get("branch") or "").strip()
        if branch and detail_branch and detail_branch != branch:
            continue
        return dict(row)
    return None


def _slot_level_state(slot_row: dict[str, Any] | None, job: dict[str, Any] | None,
                      now: float) -> tuple[str, str]:
    """Devolve (state, reason) para o feedback a partir do slot/job."""
    if slot_row is None:
        return "removed", "slot_ausente"
    try:
        import preview_slots as ps

        effective = ps.effective_status(slot_row, now)
    except Exception:
        effective = str(slot_row.get("status") or "")
    status = str(slot_row.get("status") or "")
    if effective in ("online", "degraded"):
        return "online", ""
    if effective in ("provisioning",) and status not in ("failed", "disabled"):
        if job is not None and str(job.get("status") or "") in ("failed", "cancelled"):
            if str(job.get("status")) == "failed":
                return "failed", "job_falhou"
        return "pending", ""
    if effective == "expired" or status == "expired":
        reason = str(slot_row.get("expired_reason") or "")
        if reason.startswith("github") or reason in ("manual_release",) or reason.startswith("ttl") or reason.startswith("reaper"):
            return "removed", reason or "liberado"
        return "expired", reason or "TTL 4h"
    if status in ("failed", "disabled"):
        return "failed", str(slot_row.get("expired_reason") or status)
    return "pending", ""


def reconcile(con: sqlite3.Connection, *, now: float | None = None, limit: int = 50) -> dict[str, Any]:
    """Compara o estado real dos slots com o último feedback enviado e enfileira transições."""
    ensure_schema(con)
    stamp = now_ts(now)
    out = {"checked": 0, "enqueued": 0, "transitions": []}
    rows = con.execute(
        "select s.*, p.state as pr_state, p.head_ref as pr_head_ref from github_feedback_pr_state s "
        "left join github_webhook_pull_requests p on p.project_slug=s.project_slug "
        "and p.pr_number=s.pr_number where s.last_state in ('pending','online') "
        "order by s.updated_at limit ?", (int(limit),)).fetchall()
    import preview_slots as ps

    for row in rows:
        data = dict(row)
        if str(data.get("pr_state") or "open") != "open":
            continue
        slug = str(data.get("project_slug") or "")
        pr_number = int(data.get("pr_number") or 0)
        slot = int(data.get("slot") or 0)
        if not slug or not pr_number or not slot:
            continue
        out["checked"] += 1
        slot_row = ps._slot_row(con, slug, slot)
        job = _latest_slot_job(con, slug, slot, str(data.get("branch") or ""))
        state, reason = _slot_level_state(slot_row, job, stamp)
        last = str(data.get("last_state") or "")
        if state in ("pending", "removed") and state == last:
            continue
        if state == "pending":
            continue
        if state == last:
            continue
        url = str((slot_row or {}).get("url") or data.get("url") or "")
        stage = str((slot_row or {}).get("stage_code") or data.get("stage_code") or "")
        repo = str(data.get("repo_full_name") or "")
        branch = str(data.get("branch") or "")
        sha = str(data.get("head_sha") or "")
        cfg_row = _repo_row(con, slug, repo)
        context = str(_row_get(cfg_row, "commit_status_context", DEFAULT_CONTEXT) or DEFAULT_CONTEXT) \
            if cfg_row is not None else DEFAULT_CONTEXT
        enq = _enqueue_feedback(con, slug=slug, repo=repo, pr_number=pr_number, branch=branch,
                                commit=sha, state=state, stage=stage, url=url, context=context,
                                reason=reason, now=stamp)
        con.execute(
            "update github_feedback_pr_state set last_state=?, updated_at=?, url=case when ?<>'' then ? else url end, "
            "stage_code=case when ?<>'' then ? else stage_code end where project_slug=? and pr_number=?",
            (state, now_iso(stamp), url, url, stage, stage, slug, pr_number))
        out["enqueued"] += int(enq.get("status", 0)) + int(enq.get("comment", 0))
        out["transitions"].append({"project": slug, "pr": pr_number, "from": last, "to": state,
                                   "reason": reason[:80]})
    con.commit()
    return out


# ---------------------------------------------------------------------------
# worker: entrega via GitHub API
# ---------------------------------------------------------------------------
def _token_for(con: sqlite3.Connection, slug: str) -> tuple[str, str]:
    """Resolve o token da credencial G1 (OpenBao). Devolve ("", motivo) se ausente."""
    try:
        import cloudif_github_integration as gi
    except Exception as exc:
        return "", "github_integration_unavailable:" + type(exc).__name__
    try:
        if not gi.enabled():
            return "", "github_integration_disabled"
    except Exception:
        pass
    try:
        doc, _version = gi.vault_get_doc(slug)
    except Exception as exc:
        return "", "openbao_unavailable:" + type(exc).__name__
    if not doc:
        return "", "github_credential_missing"
    try:
        token = gi._credential_token(doc)
    except Exception as exc:
        return "", "github_credential_invalid:" + str(getattr(exc, "code", type(exc).__name__))[:60]
    if not token:
        return "", "github_credential_missing"
    return token, ""


def _claim_one(con: sqlite3.Connection, stamp: float) -> dict[str, Any] | None:
    con.execute("begin immediate")
    row = con.execute(
        "select * from github_feedback_jobs where status='queued' and next_attempt_at<=? "
        "order by id limit 1", (stamp,)).fetchone()
    if row is None:
        con.commit()
        return None
    con.execute(
        "update github_feedback_jobs set status='running', attempts=attempts+1, updated_at=? "
        "where id=? and status='queued'", (now_iso(stamp), int(row["id"])))
    con.commit()
    return dict(row)


def _finish(con: sqlite3.Connection, job_id: int, *, status: str, error: str = "",
            attempts: int = 0, retry: bool = False, stamp: float | None = None) -> None:
    stamp = now_ts(stamp)
    if retry:
        delay = min(900.0, 30.0 * (2 ** max(0, attempts - 1)))
        con.execute(
            "update github_feedback_jobs set status='queued', last_error=?, next_attempt_at=?, "
            "updated_at=? where id=?", (error[:240], stamp + delay, now_iso(stamp), job_id))
    else:
        con.execute(
            "update github_feedback_jobs set status=?, last_error=?, updated_at=?, finished_at=? where id=?",
            (status, error[:240], now_iso(stamp), now_iso(stamp), job_id))
    con.commit()


def _deliver(con: sqlite3.Connection, job: dict[str, Any], token: str) -> tuple[str, str]:
    """Executa um job. Devolve (resultado: done|retry|failed|skipped, detalhe)."""
    import cloudif_github_integration as gi

    repo = str(job.get("repo_full_name") or "")
    if "/" not in repo:
        return "failed", "invalid_repo"
    try:
        if job["action"] == "status":
            sha = str(job.get("commit_sha") or "")
            payload: dict[str, Any] = {
                "state": STATUS_API_STATE.get(str(job.get("state") or ""), "pending"),
                "description": str(job.get("description") or "")[:140],
                "context": str(job.get("context") or DEFAULT_CONTEXT),
            }
            if job.get("target_url"):
                payload["target_url"] = str(job["target_url"])[:500]
            data, _headers = gi._gh_request("POST", f"/repos/{repo}/statuses/{sha}", token=token, body=payload)
            return "done", "status:" + str((data or {}).get("id") or "")
        if job["action"] == "comment":
            pr_number = int(job.get("pr_number") or 0)
            if not pr_number:
                return "failed", "missing_pr_number"
            body = str(job.get("body") or "")
            existing = con.execute(
                "select comment_id from github_feedback_comments where project_slug=? and pr_number=?",
                (str(job["project_slug"]), pr_number)).fetchone()
            comment_id = int(_row_get(existing, "comment_id", 0) or 0)
            if comment_id:
                try:
                    data, _headers = gi._gh_request(
                        "PATCH", f"/repos/{repo}/issues/comments/{comment_id}", token=token,
                        body={"body": body})
                    new_id = int((data or {}).get("id") or comment_id)
                    url = str((data or {}).get("html_url") or "")
                    action = "updated"
                except gi.IntegrationError as exc:
                    if str(getattr(exc, "code", "")) != "github_not_found":
                        raise
                    comment_id = 0  # comentário apagado no GitHub → recria
            if not comment_id:
                data, _headers = gi._gh_request(
                    "POST", f"/repos/{repo}/issues/{pr_number}/comments", token=token,
                    body={"body": body})
                new_id = int((data or {}).get("id") or 0)
                url = str((data or {}).get("html_url") or "")
                action = "created"
            if not new_id:
                return "failed", "comment_id_missing"
            con.execute(
                "insert into github_feedback_comments(project_slug, pr_number, repo_full_name, "
                "comment_id, comment_url, last_state, updated_at) values(?,?,?,?,?,?,?) "
                "on conflict(project_slug, pr_number) do update set repo_full_name=excluded.repo_full_name, "
                "comment_id=excluded.comment_id, comment_url=excluded.comment_url, "
                "last_state=excluded.last_state, updated_at=excluded.updated_at",
                (str(job["project_slug"]), pr_number, repo, new_id, url[:300],
                 str(job.get("state") or ""), now_iso()))
            con.commit()
            return "done", f"comment:{action}:{new_id}"
        return "failed", "unknown_action"
    except gi.IntegrationError as exc:
        code = str(getattr(exc, "code", "github_error"))
        if code in RETRY_CODES:
            return "retry", code
        return "failed", code
    except Exception as exc:  # rede/timeout/etc → retry
        return "retry", "exception:" + type(exc).__name__


def process_queue(con: sqlite3.Connection, *, limit: int = 20, now: float | None = None,
                  token_cache: dict[str, tuple[str, str]] | None = None) -> dict[str, Any]:
    """Processa jobs de feedback pendentes (chama a API do GitHub)."""
    ensure_schema(con)
    stamp = now_ts(now)
    cache = token_cache if token_cache is not None else {}
    out = {"processed": 0, "done": 0, "retry": 0, "failed": 0, "skipped": 0, "results": []}
    for _ in range(int(limit)):
        job = _claim_one(con, stamp)
        if job is None:
            break
        out["processed"] += 1
        slug = str(job.get("project_slug") or "")
        if slug not in cache:
            cache[slug] = _token_for(con, slug)
        token, why = cache[slug]
        if not token:
            _finish(con, int(job["id"]), status="skipped", error=why, stamp=stamp)
            out["skipped"] += 1
            out["results"].append({"id": int(job["id"]), "action": job["action"], "result": "skipped",
                                   "reason": why})
            continue
        outcome, detail = _deliver(con, job, token)
        if outcome == "done":
            _finish(con, int(job["id"]), status="done", stamp=stamp)
            out["done"] += 1
        elif outcome == "retry":
            attempts = int(job.get("attempts") or 0)
            if attempts >= MAX_ATTEMPTS:
                _finish(con, int(job["id"]), status="failed", error=detail, stamp=stamp)
                out["failed"] += 1
            else:
                _finish(con, int(job["id"]), status="queued", error=detail, attempts=attempts,
                        retry=True, stamp=stamp)
                out["retry"] += 1
            outcome = "retry" if attempts < MAX_ATTEMPTS else "failed"
        else:
            _finish(con, int(job["id"]), status="failed", error=detail, stamp=stamp)
            out["failed"] += 1
        out["results"].append({"id": int(job["id"]), "action": job["action"], "result": outcome,
                               "detail": detail})
    return out


def status_summary(con: sqlite3.Connection, slug: str = "") -> dict[str, Any]:
    ensure_schema(con)
    where = "where project_slug=?" if slug else ""
    params: tuple[Any, ...] = (slug,) if slug else ()
    counts = {str(r["status"]): int(r["n"]) for r in con.execute(
        f"select status, count(*) n from github_feedback_jobs {where} group by status", params)}
    comments = con.execute(
        f"select count(*) from github_feedback_comments {where}", params).fetchone()[0]
    states = [dict(r) for r in con.execute(
        f"select project_slug, pr_number, branch, head_sha, slot, stage_code, last_state, updated_at "
        f"from github_feedback_pr_state {where} order by updated_at desc limit 20", params)]
    recent = []
    for r in con.execute(
            f"select id, project_slug, pr_number, action, state, status, attempts, last_error, updated_at "
            f"from github_feedback_jobs {where} order by id desc limit 15", params):
        recent.append(dict(r))
    pending = con.execute(
        f"select count(*) from github_feedback_jobs {where + ' and' if where else 'where'} "
        "status in ('queued','running')", params).fetchone()[0]
    return {"ok": True, "jobs": counts, "pending": int(pending), "comments": int(comments),
            "prStates": states, "recent": recent, "secretValuesIncluded": False}


# ---------------------------------------------------------------------------
# CLI
# ---------------------------------------------------------------------------
def _cli() -> int:
    parser = argparse.ArgumentParser(description="CloudIFF G3 — GitHub preview feedback/config")
    parser.add_argument("--db", default=None, help="portal DB (default CLOUDIF_PORTAL_DB)")
    sub = parser.add_subparsers(dest="command", required=True)
    sub.add_parser("ensure-schema")
    cfg = sub.add_parser("config")
    cfg.add_argument("--project", required=True)
    cfg.add_argument("--repo", default="")
    cfg.add_argument("--preview-env", action="append", default=None, metavar="KEY=VALUE", dest="preview_env")
    cfg.add_argument("--preview-build-arg", action="append", default=None, metavar="ARG", dest="preview_build_args")
    cfg.add_argument("--preview-label", action="append", default=None, metavar="LABEL", dest="preview_labels")
    cfg.add_argument("--watch-path", action="append", default=None, metavar="PATTERN", dest="watch_paths")
    cfg.add_argument("--feedback", choices=["on", "off"], default=None)
    cfg.add_argument("--commit-status-context", default=None)
    cfg.add_argument("--clear-env", action="store_true")
    cfg.add_argument("--clear-build-args", action="store_true")
    cfg.add_argument("--clear-labels", action="store_true")
    cfg.add_argument("--clear-watch-paths", action="store_true")
    cfg.add_argument("--show", action="store_true")
    cfg.add_argument("--actor", default="cli")
    rec = sub.add_parser("reconcile")
    rec.add_argument("--now", type=float, default=None)
    proc = sub.add_parser("process")
    proc.add_argument("--limit", type=int, default=20)
    st = sub.add_parser("status")
    st.add_argument("--project", default="")
    args = parser.parse_args()

    if args.command == "ensure-schema":
        con = connect(args.db)
        try:
            result = ensure_schema(con)
            con.commit()
        finally:
            con.close()
        print(json.dumps(result, ensure_ascii=False))
        return 0
    if args.command == "config":
        con = connect(args.db)
        try:
            if args.show and args.preview_env is None and args.preview_build_args is None \
                    and args.preview_labels is None and args.watch_paths is None and args.feedback is None \
                    and args.commit_status_context is None and not any(
                        (args.clear_env, args.clear_build_args, args.clear_labels, args.clear_watch_paths)):
                print(json.dumps(effective_config(con, args.project, args.repo), ensure_ascii=False))
                return 0
            have_env = args.preview_env is not None or args.clear_env
            have_args = args.preview_build_args is not None or args.clear_build_args
            have_labels = args.preview_labels is not None or args.clear_labels
            have_watch = args.watch_paths is not None or args.clear_watch_paths
            result = set_config(
                con, args.project, repo=args.repo,
                preview_env=[] if args.clear_env else (args.preview_env or []),
                preview_build_args=[] if args.clear_build_args else (args.preview_build_args or []),
                preview_labels=[] if args.clear_labels else (args.preview_labels or []),
                watch_paths=[] if args.clear_watch_paths else (args.watch_paths or []),
                feedback_enabled=args.feedback, commit_status_context=args.commit_status_context,
                actor=args.actor, have_env=have_env, have_build_args=have_args,
                have_labels=have_labels, have_watch=have_watch)
            print(json.dumps(result, ensure_ascii=False))
        finally:
            con.close()
        return 0
    if args.command == "reconcile":
        con = connect(args.db)
        try:
            print(json.dumps(reconcile(con, now=args.now), ensure_ascii=False))
        finally:
            con.close()
        return 0
    if args.command == "process":
        con = connect(args.db)
        try:
            print(json.dumps(process_queue(con, limit=args.limit), ensure_ascii=False))
        finally:
            con.close()
        return 0
    if args.command == "status":
        con = connect(args.db)
        try:
            print(json.dumps(status_summary(con, args.project), ensure_ascii=False))
        finally:
            con.close()
        return 0
    return 2


if __name__ == "__main__":
    sys.exit(_cli())
