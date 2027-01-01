#!/usr/bin/env python3
"""GitHub webhook receiver for CloudIFF previews (G2).

Public receiver: ``POST /cloudiff/internal/github-webhook`` (aliases documented
in ``ROUTES``).  It is intentionally self-contained and additive to the
existing preview lifecycle:

* verifies ``X-Hub-Signature-256`` (HMAC SHA-256, timing safe) with the secret
  stored per repository (AES-256-GCM via ``integration_secrets``);
* deduplicates deliveries by ``X-GitHub-Delivery`` and serialises operations
  with a short lock per ``(project, branch)``;
* maps ``repository.full_name`` -> project (local registry
  ``github_webhook_repos`` and, when present, the v2 GitHub-origin
  integration tables);
* ``push`` on the main branch -> canonical W main preview (``ensure_preview``,
  ``artifact_linked_skip`` or ``main_preview_not_configured``, exactly like the
  Forgejo preview trigger);
* ``push`` on another branch -> materialises the active branch slot, or creates
  one according to the repository's ``push_preview_mode``;
* ``pull_request`` (opened/synchronize/reopened/labeled/unlabeled) -> creates
  or updates the branch preview for the PR head branch, subject to optional
  labels and write-permission admission;
* ``pull_request`` closed -> releases the branch preview (never the canonical
  W1 slot).

The module never prints secrets, never echoes the Basic Auth password returned
by ``allocate_slot`` and records only sanitized delivery summaries.
"""
from __future__ import annotations

import argparse
import hashlib
import hmac
import inspect
import json
import os
import re
import sqlite3
import sys
import time
import urllib.parse
import uuid
from datetime import datetime, timezone
from pathlib import Path
from typing import Any

DB_ENV = "CLOUDIF_PORTAL_DB"
DEFAULT_DB = "/var/lib/cloudif/portal/cloudif-portal.db"
ROUTES = (
    "/cloudiff/internal/github-webhook",
    "/cloudif/internal/github-webhook",
    "/cloudiff/hooks/github",
)
ROUTE_PREFIXES = ROUTES
MAX_BODY_ENV = "CLOUDIF_GITHUB_WEBHOOK_MAX_BYTES"
DEFAULT_MAX_BODY = 2 * 1024 * 1024
LOCK_TTL_ENV = "CLOUDIF_GITHUB_WEBHOOK_LOCK_TTL"
DEFAULT_LOCK_TTL = 20.0
LOCK_WAIT_ENV = "CLOUDIF_GITHUB_WEBHOOK_LOCK_WAIT"
DEFAULT_LOCK_WAIT = 2.0
WEBHOOK_INTEGRATION = "github_webhook"

REPO_RE = re.compile(r"^[A-Za-z0-9][A-Za-z0-9._-]{0,99}/[A-Za-z0-9._-]{1,100}$")
SLUG_RE = re.compile(r"^[a-z0-9][a-z0-9-]{0,62}$")
SHA_RE = re.compile(r"^[0-9a-f]{7,64}$")
BRANCH_RE = re.compile(r"^[A-Za-z0-9][A-Za-z0-9._/-]{0,119}$")
DELIVERY_RE = re.compile(r"^[A-Za-z0-9._:-]{1,128}$")
ALLOWED_ASSOCIATIONS = frozenset({"OWNER", "MEMBER", "COLLABORATOR"})
PR_ACTIONS = frozenset({"opened", "synchronize", "reopened", "labeled", "unlabeled", "closed"})
PUSH_MODES = ("create", "existing_only", "off")

SERVICE_USER = {
    "username": "github-webhook",
    "email": "",
    "groups": ["cloudif-tenants-admin"],
    "admin": True,
    "professor": False,
}

SCHEMA_SQL = """
CREATE TABLE IF NOT EXISTS integration_secrets (
  secret_id    TEXT PRIMARY KEY,
  project_slug TEXT NOT NULL,
  integration  TEXT NOT NULL,
  purpose      TEXT NOT NULL CHECK (purpose IN ('github_token','hook_secret')),
  cipher       TEXT NOT NULL,
  ciphertext   BLOB NOT NULL,
  nonce        BLOB NOT NULL,
  key_id       TEXT NOT NULL,
  created_by   TEXT NOT NULL,
  created_at   TEXT NOT NULL,
  rotated_at   TEXT
);

CREATE TABLE IF NOT EXISTS github_webhook_repos (
  repo_full_name       TEXT PRIMARY KEY,
  project_slug         TEXT NOT NULL,
  secret_id            TEXT NOT NULL,
  main_branch          TEXT NOT NULL DEFAULT 'main',
  require_write_access INTEGER NOT NULL DEFAULT 1,
  preview_labels_json  TEXT NOT NULL DEFAULT '[]',
  push_preview_mode    TEXT NOT NULL DEFAULT 'create'
                       CHECK (push_preview_mode IN ('create','existing_only','off')),
  pr_preview_enabled   INTEGER NOT NULL DEFAULT 1,
  preview_private      INTEGER NOT NULL DEFAULT 1,
  preview_env_json       TEXT NOT NULL DEFAULT '{}',
  preview_build_args_json TEXT NOT NULL DEFAULT '[]',
  feedback_enabled       INTEGER NOT NULL DEFAULT 1,
  commit_status_context  TEXT NOT NULL DEFAULT 'cloudiff/preview',
  active               INTEGER NOT NULL DEFAULT 1,
  created_at           TEXT NOT NULL,
  updated_at           TEXT NOT NULL,
  updated_by           TEXT NOT NULL DEFAULT ''
);
CREATE INDEX IF NOT EXISTS idx_gwr_project ON github_webhook_repos (project_slug);

CREATE TABLE IF NOT EXISTS github_webhook_deliveries (
  delivery_id   TEXT PRIMARY KEY,
  repo_full_name TEXT NOT NULL DEFAULT '',
  project_slug  TEXT NOT NULL DEFAULT '',
  event         TEXT NOT NULL DEFAULT '',
  action        TEXT NOT NULL DEFAULT '',
  status        TEXT NOT NULL DEFAULT 'processing',
  http_code     INTEGER NOT NULL DEFAULT 0,
  result_json   TEXT NOT NULL DEFAULT '{}',
  received_at   TEXT NOT NULL,
  processed_at  TEXT
);
CREATE INDEX IF NOT EXISTS idx_gwd_repo_at ON github_webhook_deliveries (repo_full_name, received_at DESC);
CREATE INDEX IF NOT EXISTS idx_gwd_project_at ON github_webhook_deliveries (project_slug, received_at DESC);

CREATE TABLE IF NOT EXISTS github_webhook_locks (
  lock_key    TEXT PRIMARY KEY,
  holder      TEXT NOT NULL,
  acquired_at TEXT NOT NULL,
  expires_at  REAL NOT NULL,
  detail_json TEXT NOT NULL DEFAULT '{}'
);

CREATE TABLE IF NOT EXISTS github_webhook_pull_requests (
  project_slug     TEXT NOT NULL,
  pr_number        INTEGER NOT NULL,
  repo_full_name   TEXT NOT NULL,
  head_ref         TEXT NOT NULL DEFAULT '',
  head_sha         TEXT NOT NULL DEFAULT '',
  slot             INTEGER,
  state            TEXT NOT NULL DEFAULT 'open' CHECK (state IN ('open','closed')),
  last_action      TEXT NOT NULL DEFAULT '',
  last_delivery_id TEXT NOT NULL DEFAULT '',
  preview_url      TEXT NOT NULL DEFAULT '',
  created_at       TEXT NOT NULL,
  updated_at       TEXT NOT NULL,
  PRIMARY KEY (project_slug, pr_number)
);
"""


class SecretUnavailable(RuntimeError):
    """Raised when the stored webhook secret cannot be decrypted."""


class RepoMismatch(RuntimeError):
    """Raised when the slug-addressed integration is bound to another repository."""


# ---------------------------------------------------------------------------
# Basic helpers
# ---------------------------------------------------------------------------
def _now(now: float | None = None) -> float:
    return time.time() if now is None else float(now)


def _iso(now: float | None = None) -> str:
    return time.strftime("%Y-%m-%dT%H:%M:%SZ", time.gmtime(_now(now)))


def _db_path(db_path: str | None = None) -> str:
    return str(db_path or os.environ.get(DB_ENV) or DEFAULT_DB)


def _connect(db_path: str | None = None) -> sqlite3.Connection:
    con = sqlite3.connect(_db_path(db_path), timeout=20)
    con.row_factory = sqlite3.Row
    return con


def _env_float(name: str, default: float) -> float:
    try:
        value = float(str(os.environ.get(name, "")).strip())
        return value if value > 0 else float(default)
    except (TypeError, ValueError):
        return float(default)


def max_body() -> int:
    return int(_env_float(MAX_BODY_ENV, DEFAULT_MAX_BODY))


def _json_loads(value: Any, default: Any) -> Any:
    if isinstance(value, (dict, list)):
        return value
    try:
        return json.loads(value or "")
    except Exception:
        return default


def _json_dumps(value: Any) -> str:
    return json.dumps(value, ensure_ascii=False, sort_keys=True, separators=(",", ":"))


def _header(headers: Any, name: str) -> str:
    if not headers:
        return ""
    wanted = str(name).strip().lower()
    if isinstance(headers, dict):
        for key, value in headers.items():
            if str(key).strip().lower() == wanted:
                return str(value or "").strip()
        return ""
    try:
        value = headers.get(name)
    except Exception:
        value = None
    if value is None:
        try:
            for key in headers.keys():
                if str(key).strip().lower() == wanted:
                    value = headers.get(key)
                    break
        except Exception:
            value = None
    return str(value or "").strip()


def _normalize_repo(value: Any) -> str:
    text = str(value or "").strip()
    if not REPO_RE.fullmatch(text):
        raise ValueError("invalid_repository")
    return text


def _action_of(payload: dict[str, Any]) -> str:
    return str(payload.get("action") or "").strip().lower()


# ---------------------------------------------------------------------------
# Schema / registry
# ---------------------------------------------------------------------------
def schema_present(con: sqlite3.Connection) -> bool:
    try:
        names = {
            str(row[0])
            for row in con.execute(
                "select name from sqlite_master where type='table' and name in "
                "('github_webhook_repos','github_webhook_deliveries',"
                "'github_webhook_locks','github_webhook_pull_requests',"
                "'integration_secrets')"
            ).fetchall()
        }
    except sqlite3.Error:
        return False
    return len(names) >= 5


def ensure_schema(con: sqlite3.Connection) -> sqlite3.Connection:
    con.executescript(SCHEMA_SQL)
    try:  # G3: colunas de config + tabelas de feedback (aditivo/idempotente)
        import cloudif_github_feedback as _fb_schema
        _fb_schema.ensure_schema(con)
    except Exception as _fb_exc:
        print("cloudif_github_feedback_schema_failed type=" + type(_fb_exc).__name__, flush=True)
    return con


def _v1() -> Any:
    import cloudif_project_integrations as v1

    return v1


def _store_webhook_secret(con: sqlite3.Connection, slug: str, secret: str, actor: str,
                          previous_id: str | None = None, now: float | None = None) -> str:
    sealed = _v1().encrypt_secret(secret)
    stamp = _iso(now)
    if previous_id:
        updated = con.execute(
            "update integration_secrets set cipher=?, ciphertext=?, nonce=?, key_id=?, "
            "created_by=?, rotated_at=? where secret_id=? and project_slug=? and integration=?",
            (sealed["cipher"], sqlite3.Binary(sealed["ciphertext"]),
             sqlite3.Binary(sealed["nonce"]), sealed["keyId"], actor, stamp,
             previous_id, slug, WEBHOOK_INTEGRATION),
        ).rowcount
        if updated:
            return str(previous_id)
    secret_id = uuid.uuid4().hex
    con.execute(
        "insert into integration_secrets(secret_id, project_slug, integration, purpose, cipher, "
        "ciphertext, nonce, key_id, created_by, created_at, rotated_at) "
        "values(?,?,?,?,?,?,?,?,?,?,NULL)",
        (secret_id, slug, WEBHOOK_INTEGRATION, "hook_secret", sealed["cipher"],
         sqlite3.Binary(sealed["ciphertext"]), sqlite3.Binary(sealed["nonce"]),
         sealed["keyId"], actor, stamp),
    )
    return secret_id


def _decrypt_secret_id(con: sqlite3.Connection, secret_id: Any) -> str:
    if not secret_id:
        raise SecretUnavailable("missing_secret_id")
    row = con.execute(
        "select ciphertext, nonce, key_id from integration_secrets where secret_id=?",
        (str(secret_id),),
    ).fetchone()
    if row is None:
        raise SecretUnavailable("secret_not_found")
    try:
        return _v1().decrypt_secret(bytes(row["ciphertext"]), bytes(row["nonce"]), row["key_id"])
    except Exception as exc:  # pragma: no cover - depends on host key
        raise SecretUnavailable(type(exc).__name__) from None


def _row_config(row: Any, secret: str, *, source: str) -> dict[str, Any]:
    labels = _json_loads(row["preview_labels_json"], [])
    if not isinstance(labels, list):
        labels = []
    keys = set(row.keys()) if hasattr(row, "keys") else set()
    pv_env = _json_loads(row["preview_env_json"], {}) if "preview_env_json" in keys else {}
    pv_args = _json_loads(row["preview_build_args_json"], []) if "preview_build_args_json" in keys else []
    fb_enabled = bool(int(row["feedback_enabled"] if row["feedback_enabled"] is not None else 1)) if "feedback_enabled" in keys else True
    fb_context = str((row["commit_status_context"] if "commit_status_context" in keys else "") or "cloudiff/preview")
    return {
        "repo": str(row["repo_full_name"]),
        "project": str(row["project_slug"]),
        "secret": secret,
        "main_branch": str(row["main_branch"] or "main"),
        "require_write_access": bool(int(row["require_write_access"] or 0)),
        "preview_labels": [str(item).strip() for item in labels if str(item).strip()],
        "push_preview_mode": str(row["push_preview_mode"] or "existing_only"),
        "pr_preview_enabled": bool(int(row["pr_preview_enabled"] if row["pr_preview_enabled"] is not None else 1)),
        "preview_private": bool(int(row["preview_private"] if row["preview_private"] is not None else 1)),
        "preview_env": dict(pv_env) if isinstance(pv_env, dict) else {},
        "preview_build_args": [str(item) for item in pv_args if str(item or "").strip()] if isinstance(pv_args, list) else [],
        "feedback_enabled": fb_enabled,
        "commit_status_context": fb_context,
        "source": source,
    }


def _lookup_v2(con: sqlite3.Connection, full_name: str) -> dict[str, Any] | None:
    """Fallback: GitHub-origin rows written by the v2 integrations wizard."""
    try:
        tables = {
            str(row[0])
            for row in con.execute(
                "select name from sqlite_master where type='table' and name in "
                "('integration_destinations','integration_webhook_endpoints',"
                "'integration_secrets','integration_pull_mirrors')"
            ).fetchall()
        }
    except sqlite3.Error:
        return None
    if not {"integration_destinations", "integration_webhook_endpoints", "integration_secrets"} <= tables:
        return None
    if "/" not in full_name:
        return None
    owner, repo = full_name.split("/", 1)
    try:
        rows = con.execute(
            "select project_slug, owner, repo from integration_destinations "
            "where provider='github' and direction='github_origin' and state='active'"
        ).fetchall()
    except sqlite3.Error:
        return None
    match = None
    for row in rows:
        if str(row["owner"]).lower() == owner.lower() and str(row["repo"]).lower() == repo.lower():
            match = row
            break
    if match is None:
        return None
    slug = str(match["project_slug"])
    try:
        endpoint = con.execute(
            "select secret_id, active from integration_webhook_endpoints "
            "where project_slug=? and provider='github'",
            (slug,),
        ).fetchone()
    except sqlite3.Error:
        endpoint = None
    if endpoint is None or not int(endpoint["active"] or 0) or not endpoint["secret_id"]:
        return None
    try:
        secret = _decrypt_secret_id(con, endpoint["secret_id"])
    except SecretUnavailable:
        raise
    main_branch = "main"
    if "integration_pull_mirrors" in tables:
        try:
            pull = con.execute(
                "select branch from integration_pull_mirrors where project_slug=?",
                (slug,),
            ).fetchone()
            if pull is not None and str(pull["branch"] or "").strip():
                main_branch = str(pull["branch"]).strip()
        except sqlite3.Error:
            pass
    return {
        "repo": str(match["owner"]) + "/" + str(match["repo"]),
        "project": slug,
        "secret": secret,
        "main_branch": main_branch,
        "require_write_access": True,
        "preview_labels": [],
        "push_preview_mode": "existing_only",
        "pr_preview_enabled": True,
        "preview_private": True,
        "preview_env": {},
        "preview_build_args": [],
        "feedback_enabled": True,
        "commit_status_context": "cloudiff/preview",
        "source": "integration_v2",
    }


def load_repo_config(con: sqlite3.Connection, full_name: str) -> dict[str, Any] | None:
    row = con.execute(
        "select * from github_webhook_repos where lower(repo_full_name)=lower(?)",
        (full_name,),
    ).fetchone()
    if row is not None:
        if not int(row["active"] or 0):
            return None
        secret = _decrypt_secret_id(con, row["secret_id"])
        return _row_config(row, secret, source="registry")
    return _lookup_v2(con, full_name)


def _vault_webhook_secret(slug: str) -> str:
    """Read ``webhook_secret`` from the G1 OpenBao document for the project."""
    try:
        import cloudif_github_integration as github_integration

        doc, _version = github_integration.vault_get_doc(slug)
    except Exception as exc:
        raise SecretUnavailable(type(exc).__name__) from None
    if not isinstance(doc, dict) or not doc:
        raise SecretUnavailable("openbao_doc_missing")
    secret = str(doc.get("webhook_secret") or "").strip()
    if not secret:
        raise SecretUnavailable("webhook_secret_not_configured")
    return secret


def load_slug_config(con: sqlite3.Connection, slug: str,
                     full_name: str) -> dict[str, Any] | None:
    """Resolve the project from the G1 ``project_integrations`` row and OpenBao."""
    row = con.execute(
        "select * from project_integrations where project=?", (slug,)
    ).fetchone()
    if row is None:
        return None
    data = dict(row)
    state = str(data.get("github_state") or "").strip().lower()
    if state not in ("configured", "active"):
        return None
    owner = str(data.get("github_owner") or "").strip()
    repo = str(data.get("github_repo") or "").strip()
    if not owner or not repo:
        return None
    expected = owner + "/" + repo
    if expected.lower() != full_name.lower():
        raise RepoMismatch(expected)
    if not str(data.get("github_webhook_secret_ref") or "").strip():
        raise SecretUnavailable("webhook_secret_not_configured")
    secret = _vault_webhook_secret(slug)
    main_branch = str(data.get("github_branch") or "").strip() or "main"
    config = _json_loads(data.get("github_config_json"), {})
    if not isinstance(config, dict):
        config = {}
    cfg: dict[str, Any] = {
        "repo": expected,
        "project": slug,
        "secret": secret,
        "main_branch": main_branch,
        "require_write_access": True,
        "preview_labels": [],
        "push_preview_mode": "create",
        "pr_preview_enabled": True,
        "preview_private": True,
        "preview_env": {},
        "preview_build_args": [],
        "feedback_enabled": True,
        "commit_status_context": "cloudiff/preview",
        "source": "github_integration",
    }
    for key in ("push_preview_mode", "preview_push_mode"):
        value = str(config.get(key) or "").strip().lower()
        if value in PUSH_MODES:
            cfg["push_preview_mode"] = value
            break
    labels = config.get("preview_labels")
    if isinstance(labels, list):
        cfg["preview_labels"] = [str(item).strip() for item in labels if str(item).strip()]
    for key in ("require_write_access", "pr_preview_enabled"):
        if isinstance(config.get(key), bool):
            cfg[key] = bool(config[key])
    preference = con.execute(
        "select * from github_webhook_repos where project_slug=? and lower(repo_full_name)=lower(?)",
        (slug, full_name),
    ).fetchone()
    if preference is not None:
        pref = _row_config(preference, secret, source="github_integration")
        cfg["require_write_access"] = pref["require_write_access"]
        cfg["preview_labels"] = pref["preview_labels"]
        cfg["push_preview_mode"] = pref["push_preview_mode"]
        cfg["pr_preview_enabled"] = pref["pr_preview_enabled"]
        cfg["preview_private"] = pref["preview_private"]
        cfg["feedback_enabled"] = pref.get("feedback_enabled", True)
        cfg["commit_status_context"] = pref.get("commit_status_context") or "cloudiff/preview"
        if pref.get("preview_env"):
            cfg["preview_env"] = pref["preview_env"]
        if pref.get("preview_build_args"):
            cfg["preview_build_args"] = pref["preview_build_args"]
    return cfg


def _route_slug(path: str) -> tuple[bool, str]:
    """Match ``ROUTES`` exactly or ``<route>/<project-slug>``."""
    for prefix in ROUTE_PREFIXES:
        if path == prefix:
            return True, ""
        if path.startswith(prefix + "/"):
            return True, urllib.parse.unquote(path[len(prefix) + 1:].strip("/"))
    return False, ""


def register_repo(repo_full_name: Any, project_slug: Any, secret: Any, *,
                  main_branch: str = "main", require_write_access: bool = True,
                  preview_labels: list[str] | None = None,
                  push_preview_mode: str = "create",
                  pr_preview_enabled: bool = True, preview_private: bool = True,
                  active: bool = True, actor: str = "cli",
                  db_path: str | None = None, now: float | None = None) -> dict[str, Any]:
    repo = _normalize_repo(repo_full_name)
    slug = str(project_slug or "").strip()
    if not SLUG_RE.fullmatch(slug):
        raise ValueError("invalid_project_slug")
    secret_text = str(secret or "").strip()
    if len(secret_text) < 16:
        raise ValueError("webhook_secret_too_short")
    main = str(main_branch or "main").strip()
    if not BRANCH_RE.fullmatch(main) or main in ("HEAD",):
        raise ValueError("invalid_main_branch")
    mode = str(push_preview_mode or "create").strip().lower()
    if mode not in PUSH_MODES:
        raise ValueError("invalid_push_preview_mode")
    labels = [str(item).strip() for item in (preview_labels or []) if str(item).strip()]
    con = _connect(db_path)
    try:
        ensure_schema(con)
        project = con.execute("select slug from projects where slug=?", (slug,)).fetchone()
        if project is None:
            raise ValueError("project_not_found")
        existing = con.execute(
            "select * from github_webhook_repos where lower(repo_full_name)=lower(?)",
            (repo,),
        ).fetchone()
        previous_secret = None
        if existing is not None:
            if str(existing["project_slug"]) != slug:
                raise ValueError("repo_registered_to_other_project")
            previous_secret = str(existing["secret_id"]) if existing["secret_id"] else None
        con.execute("begin immediate")
        secret_id = _store_webhook_secret(con, slug, secret_text, actor, previous_secret, now=now)
        stamp = _iso(now)
        if existing is None:
            con.execute(
                "insert into github_webhook_repos(repo_full_name, project_slug, secret_id, "
                "main_branch, require_write_access, preview_labels_json, push_preview_mode, "
                "pr_preview_enabled, preview_private, active, created_at, updated_at, updated_by) "
                "values(?,?,?,?,?,?,?,?,?,?,?,?,?)",
                (repo, slug, secret_id, main, 1 if require_write_access else 0,
                 _json_dumps(labels), mode, 1 if pr_preview_enabled else 0,
                 1 if preview_private else 0, 1 if active else 0, stamp, stamp, actor),
            )
        else:
            con.execute(
                "update github_webhook_repos set repo_full_name=?, project_slug=?, secret_id=?, "
                "main_branch=?, require_write_access=?, preview_labels_json=?, push_preview_mode=?, "
                "pr_preview_enabled=?, preview_private=?, active=?, updated_at=?, updated_by=? "
                "where lower(repo_full_name)=lower(?)",
                (repo, slug, secret_id, main, 1 if require_write_access else 0,
                 _json_dumps(labels), mode, 1 if pr_preview_enabled else 0,
                 1 if preview_private else 0, 1 if active else 0, stamp, actor, repo),
            )
        con.commit()
    except Exception:
        try:
            con.rollback()
        except Exception:
            pass
        raise
    finally:
        con.close()
    return {
        "ok": True,
        "repo": repo,
        "project": slug,
        "mainBranch": main,
        "requireWriteAccess": bool(require_write_access),
        "previewLabels": labels,
        "pushPreviewMode": mode,
        "prPreviewEnabled": bool(pr_preview_enabled),
        "previewPrivate": bool(preview_private),
        "active": bool(active),
        "secretPresent": True,
        "secretValuesIncluded": False,
    }


def unregister_repo(repo_full_name: Any, *, actor: str = "cli", db_path: str | None = None) -> dict[str, Any]:
    repo = _normalize_repo(repo_full_name)
    con = _connect(db_path)
    try:
        ensure_schema(con)
        row = con.execute(
            "select * from github_webhook_repos where lower(repo_full_name)=lower(?)",
            (repo,),
        ).fetchone()
        if row is None:
            return {"ok": True, "repo": repo, "removed": False}
        con.execute("begin immediate")
        con.execute("delete from github_webhook_repos where lower(repo_full_name)=lower(?)", (repo,))
        con.execute(
            "delete from integration_secrets where secret_id=? and integration=?",
            (row["secret_id"], WEBHOOK_INTEGRATION),
        )
        con.commit()
    finally:
        con.close()
    return {"ok": True, "repo": repo, "removed": True, "actor": actor}


def list_repos(db_path: str | None = None) -> list[dict[str, Any]]:
    con = _connect(db_path)
    try:
        ensure_schema(con)
        rows = con.execute("select * from github_webhook_repos order by repo_full_name").fetchall()
        out = []
        for row in rows:
            cfg = _row_config(row, "", source="registry")
            out.append({
                "repo": cfg["repo"],
                "project": cfg["project"],
                "mainBranch": cfg["main_branch"],
                "requireWriteAccess": cfg["require_write_access"],
                "previewLabels": cfg["preview_labels"],
                "pushPreviewMode": cfg["push_preview_mode"],
                "prPreviewEnabled": cfg["pr_preview_enabled"],
                "previewPrivate": cfg["preview_private"],
                "active": bool(int(row["active"] or 0)),
                "secretPresent": bool(row["secret_id"]),
                "updatedAt": str(row["updated_at"] or ""),
            })
        return out
    finally:
        con.close()


# ---------------------------------------------------------------------------
# HMAC + delivery dedupe + lock
# ---------------------------------------------------------------------------
def signature_valid(secret: str, raw: bytes, provided: str) -> bool:
    secret_text = str(secret or "")
    header = str(provided or "").strip().lower()
    if not secret_text or not header:
        return False
    digest = hmac.new(secret_text.encode("utf-8"), bytes(raw or b""), hashlib.sha256).hexdigest()
    expected = "sha256=" + digest
    if header.startswith("sha256="):
        return hmac.compare_digest(header, expected)
    return hmac.compare_digest(header, digest)


def _delivery_id(headers: Any, raw: bytes) -> str:
    value = _header(headers, "X-GitHub-Delivery")
    if value and DELIVERY_RE.fullmatch(value):
        return value
    if value:
        value = "sha256:" + hashlib.sha256(value.encode("utf-8")).hexdigest()[:40]
        return value
    return "sha256:" + hashlib.sha256(bytes(raw or b"")).hexdigest()[:40]


def _claim_delivery(con: sqlite3.Connection, delivery: str, repo: str, slug: str,
                    event: str, action: str, now: float | None = None) -> str:
    stamp = _iso(now)
    con.execute("begin immediate")
    try:
        row = con.execute(
            "select status, received_at from github_webhook_deliveries where delivery_id=?",
            (delivery,),
        ).fetchone()
        if row is not None:
            status = str(row["status"] or "")
            con.rollback()
            if status in ("processed", "ignored", "denied"):
                return "duplicate"
            if status == "processing":
                # A crashed worker must not block the delivery forever.
                try:
                    parsed = datetime.strptime(str(row["received_at"] or ""),
                                               "%Y-%m-%dT%H:%M:%SZ").replace(tzinfo=timezone.utc)
                    age = _now(now) - parsed.timestamp()
                except (TypeError, ValueError):
                    age = 0.0
                if age < 120.0:
                    return "in_progress"
            con.execute("begin immediate")
            con.execute(
                "update github_webhook_deliveries set repo_full_name=?, project_slug=?, event=?, "
                "action=?, status='processing', http_code=0, result_json='{}', received_at=?, "
                "processed_at=NULL where delivery_id=?",
                (repo, slug, event, action, stamp, delivery),
            )
            con.commit()
            return "claimed"
        con.execute(
            "insert into github_webhook_deliveries(delivery_id, repo_full_name, project_slug, "
            "event, action, status, http_code, result_json, received_at, processed_at) "
            "values(?,?,?,?,?,'processing',0,'{}',?,NULL)",
            (delivery, repo, slug, event, action, stamp),
        )
        con.commit()
        return "claimed"
    except Exception:
        try:
            con.rollback()
        except Exception:
            pass
        raise


def _delivery_snapshot(con: sqlite3.Connection, delivery: str) -> dict[str, Any]:
    row = con.execute(
        "select status, http_code, action, event, result_json, processed_at "
        "from github_webhook_deliveries where delivery_id=?",
        (delivery,),
    ).fetchone()
    if row is None:
        return {}
    return {
        "status": str(row["status"] or ""),
        "httpCode": int(row["http_code"] or 0),
        "action": str(row["action"] or ""),
        "event": str(row["event"] or ""),
        "result": _json_loads(row["result_json"], {}),
        "processedAt": row["processed_at"],
    }


def _finish_delivery(con: sqlite3.Connection, delivery: str, status: str, http_code: int,
                     summary: dict[str, Any], now: float | None = None) -> None:
    con.execute(
        "update github_webhook_deliveries set status=?, http_code=?, result_json=?, processed_at=? "
        "where delivery_id=?",
        (status, int(http_code), _json_dumps(summary), _iso(now), delivery),
    )
    con.commit()


def _acquire_lock(con: sqlite3.Connection, key: str, holder: str, *,
                  ttl: float | None = None, wait: float | None = None,
                  now: float | None = None) -> bool:
    ttl = _env_float(LOCK_TTL_ENV, DEFAULT_LOCK_TTL) if ttl is None else float(ttl)
    wait = _env_float(LOCK_WAIT_ENV, DEFAULT_LOCK_WAIT) if wait is None else float(wait)
    deadline = _now(now) + max(0.0, wait)
    while True:
        current = time.time()
        con.execute("begin immediate")
        try:
            con.execute("delete from github_webhook_locks where expires_at <= ?", (current,))
            con.execute(
                "insert into github_webhook_locks(lock_key, holder, acquired_at, expires_at, detail_json) "
                "values(?,?,?,?,'{}')",
                (key, holder, _iso(current), current + ttl),
            )
            con.commit()
            return True
        except sqlite3.IntegrityError:
            con.rollback()
            if time.time() >= deadline:
                return False
            time.sleep(0.15)


def _release_lock(con: sqlite3.Connection, key: str, holder: str) -> None:
    try:
        con.execute("delete from github_webhook_locks where lock_key=? and holder=?", (key, holder))
        con.commit()
    except sqlite3.Error:
        try:
            con.rollback()
        except Exception:
            pass


# ---------------------------------------------------------------------------
# Preview lifecycle helpers
# ---------------------------------------------------------------------------
def _find_active_branch_slot(con: sqlite3.Connection, slug: str, branch: str,
                             now: float | None = None) -> dict[str, Any] | None:
    """Active branch slot for the branch, honouring TTL-aware effective status."""
    rows = con.execute(
        "select * from project_preview_slots where project_slug=? and kind='branch' "
        "and source_ref=? order by slot",
        (slug, branch),
    ).fetchall()
    for item in rows:
        data = dict(item)
        status = str(data.get("status") or "")
        try:
            import preview_slots as ps

            status = ps.effective_status(data, now)
            active = ps.ACTIVE_STATUSES
        except Exception:
            active = ("provisioning", "online", "degraded")
        if status in active:
            return data
    return None


def _canonical_ref(con: sqlite3.Connection, slug: str) -> str:
    try:
        import preview_slots as ps

        canonical = ps.canonical_slot_row(con, slug)
        return str((canonical or {}).get("source_ref") or "")
    except Exception:
        return ""


def _load_pr(con: sqlite3.Connection, slug: str, number: int) -> dict[str, Any] | None:
    row = con.execute(
        "select * from github_webhook_pull_requests where project_slug=? and pr_number=?",
        (slug, int(number)),
    ).fetchone()
    return dict(row) if row is not None else None


def _upsert_pr(con: sqlite3.Connection, slug: str, number: int, repo: str, head_ref: str,
               head_sha: str, slot: int | None, state: str, action: str, delivery: str,
               url: str, now: float | None = None) -> None:
    stamp = _iso(now)
    con.execute(
        "insert into github_webhook_pull_requests(project_slug, pr_number, repo_full_name, "
        "head_ref, head_sha, slot, state, last_action, last_delivery_id, preview_url, "
        "created_at, updated_at) values(?,?,?,?,?,?,?,?,?,?,?,?) "
        "on conflict(project_slug, pr_number) do update set repo_full_name=excluded.repo_full_name, "
        "head_ref=excluded.head_ref, head_sha=excluded.head_sha, "
        "slot=coalesce(excluded.slot, github_webhook_pull_requests.slot), "
        "state=excluded.state, last_action=excluded.last_action, "
        "last_delivery_id=excluded.last_delivery_id, "
        "preview_url=case when excluded.preview_url<>'' then excluded.preview_url "
        "else github_webhook_pull_requests.preview_url end, updated_at=excluded.updated_at",
        (slug, int(number), repo, head_ref, head_sha, slot, state, action, delivery, url,
         stamp, stamp),
    )
    con.commit()


def _preview_error_action(error: Any) -> str:
    return str(getattr(error, "code", "") or "preview_slot_error")


def _create_branch_preview(con: sqlite3.Connection, cfg: dict[str, Any], branch: str,
                           commit: str, *, delivery: str, now: float | None,
                           pr_number: int | None = None,
                           labels: list[str] | None = None) -> tuple[int, dict[str, Any]]:
    import preview_slots as ps

    slug = cfg["project"]
    try:
        allocate_kwargs: dict[str, Any] = {
            "commit": commit or "", "private": bool(cfg.get("preview_private", True)),
            "branches": None, "now": now,
        }
        try:
            if "labels" in inspect.signature(ps.allocate_slot).parameters:
                allocate_kwargs["labels"] = list(labels or [])
        except (TypeError, ValueError):
            pass
        result = ps.allocate_slot(con, slug, SERVICE_USER, branch, **allocate_kwargs)
    except ps.PreviewSlotError as error:
        body: dict[str, Any] = {
            "ok": error.status < 500,
            "queued": False,
            "action": _preview_error_action(error),
            "error": {"code": _preview_error_action(error), "message": error.message},
            "branch": branch,
            "commit": commit,
            "source": "github-webhook",
            "delivery": delivery,
        }
        if pr_number is not None:
            body["pr"] = int(pr_number)
        if error.status >= 500:
            body["ok"] = False
        return (error.status if error.status >= 500 else 200), body
    try:  # G3: preview_env/preview_build_args no detail do job (aditivo)
        import cloudif_github_feedback as _fb_create
        _fb_create.ensure_schema(con)
        if _fb_create.attach_preview_config(con, slug, int(result.get("jobId") or 0), cfg):
            con.commit()
    except Exception as _fb_exc:
        print("cloudif_github_feedback_attach_failed type=" + type(_fb_exc).__name__, flush=True)
    keys = ("slot", "stageCode", "url", "hostname", "status", "branch", "commit",
            "expiresAt", "hardExpiresAt", "jobId", "quota", "private", "labels",
            "dedupeKey")
    summary = {key: result.get(key) for key in keys if key in result}
    body = {
        "ok": True,
        "queued": True,
        "action": "create_branch_preview",
        "source": "github-webhook",
        "delivery": delivery,
        **summary,
    }
    if pr_number is not None:
        body["pr"] = int(pr_number)
    if pr_number is not None:
        _upsert_pr(con, slug, int(pr_number), cfg["repo"], branch, commit,
                   int(result.get("slot") or 0) or None, "open", "create_branch_preview",
                   delivery, str(result.get("url") or ""), now=now)
    return 202, body


def _trigger_branch_compat(pt: Any, con: sqlite3.Connection, slug: str, branch: str,
                           commit: str, *, delivery: str, repository: str,
                           now: float | None) -> tuple[int, dict[str, Any]]:
    """Call the shared materialiser, tolerating older/newer signatures.

    The Forgejo trigger module is owned by the preview workstream and may or may
    not expose an ``actor`` keyword.  ``source`` carries the GitHub provenance
    either way and this module keeps its own delivery/PR audit.
    """
    kwargs: dict[str, Any] = {
        "source": "github-webhook", "delivery": delivery,
        "repository": repository, "now": now,
    }
    try:
        parameters = inspect.signature(pt._trigger_branch).parameters
    except (TypeError, ValueError):
        parameters = {}
    if "actor" in parameters:
        kwargs["actor"] = "github-webhook"
    return pt._trigger_branch(con, slug, branch, commit, **kwargs)


def _materialize_branch(con: sqlite3.Connection, cfg: dict[str, Any], branch: str,
                        commit: str, *, delivery: str, now: float | None,
                        pr_number: int | None = None) -> tuple[int, dict[str, Any]]:
    import cloudif_preview_triggers as pt

    status, body = _trigger_branch_compat(
        pt, con, cfg["project"], branch, commit,
        delivery=delivery, repository=cfg["repo"], now=now,
    )
    body = dict(body or {})
    if body.get("jobId"):
        try:  # G3: preview_env/preview_build_args no detail do job (aditivo)
            import cloudif_github_feedback as _fb_mat
            _fb_mat.ensure_schema(con)
            if _fb_mat.attach_preview_config(con, cfg["project"], int(body.get("jobId") or 0), cfg):
                con.commit()
        except Exception as _fb_exc:
            print("cloudif_github_feedback_attach_failed type=" + type(_fb_exc).__name__, flush=True)
    if pr_number is not None:
        body["pr"] = int(pr_number)
        slot = body.get("slot")
        if slot is None:
            active = _find_active_branch_slot(con, cfg["project"], branch, now)
            slot = int(active["slot"]) if active else None
        _upsert_pr(con, cfg["project"], int(pr_number), cfg["repo"], branch, commit,
                   int(slot) if slot else None, "open", str(body.get("action") or ""),
                   delivery, str(body.get("url") or ""), now=now)
    return status, body


def _release_branch(con: sqlite3.Connection, cfg: dict[str, Any], branch: str, *,
                    reason: str, delivery: str, now: float | None,
                    pr_number: int | None = None, pr_head_sha: str = "",
                    pr_merged: bool = False) -> tuple[int, dict[str, Any]]:
    import preview_slots as ps

    slug = cfg["project"]
    slot_row = _find_active_branch_slot(con, slug, branch, now) if branch else None
    if slot_row is None and pr_number is not None:
        mapping = _load_pr(con, slug, int(pr_number))
        if mapping is not None and mapping.get("slot"):
            candidate = ps._slot_row(con, slug, int(mapping["slot"]))
            if (candidate is not None and candidate.get("kind") == ps.BRANCH_KIND
                    and str(candidate.get("status") or "") in ps.ACTIVE_STATUSES):
                slot_row = dict(candidate)
    if slot_row is None:
        body: dict[str, Any] = {
            "ok": True,
            "queued": False,
            "action": "no_active_branch_preview",
            "branch": branch,
            "reason": reason,
            "source": "github-webhook",
            "delivery": delivery,
        }
        if pr_number is not None:
            body["pr"] = int(pr_number)
            body["merged"] = bool(pr_merged)
            _upsert_pr(con, slug, int(pr_number), cfg["repo"], branch, pr_head_sha, None,
                       "closed", "no_active_branch_preview", delivery, "", now=now)
        return 200, body
    slot = int(slot_row["slot"])
    try:
        result = ps.free_slot(con, slug, SERVICE_USER, slot, reason=reason, now=now)
    except ps.PreviewSlotError as error:
        body = {
            "ok": error.status < 500,
            "queued": False,
            "action": _preview_error_action(error),
            "error": {"code": _preview_error_action(error), "message": error.message},
            "branch": branch,
            "slot": slot,
            "source": "github-webhook",
            "delivery": delivery,
        }
        if pr_number is not None:
            body["pr"] = int(pr_number)
        return (error.status if error.status >= 500 else 200), body
    keys = ("slot", "stageCode", "status", "releasedAt", "jobId")
    summary = {key: result.get(key) for key in keys if key in result}
    body = {
        "ok": True,
        "queued": True,
        "action": "release_branch_preview",
        "branch": branch,
        "reason": reason,
        "source": "github-webhook",
        "delivery": delivery,
        **summary,
    }
    if pr_number is not None:
        body["pr"] = int(pr_number)
        body["merged"] = bool(pr_merged)
        _upsert_pr(con, slug, int(pr_number), cfg["repo"], branch, pr_head_sha, slot,
                   "closed", "release_branch_preview", delivery,
                   str(slot_row.get("url") or ""), now=now)
    return 202, body


# ---------------------------------------------------------------------------
# Event handlers
# ---------------------------------------------------------------------------
def _push_changed_paths(payload: dict[str, Any]) -> list[str]:
    """Paths alterados num payload de push do GitHub (added/modified/removed)."""
    paths: list[str] = []
    commits = payload.get("commits") if isinstance(payload.get("commits"), list) else []
    items = list(commits)
    if isinstance(payload.get("head_commit"), dict):
        items.append(payload["head_commit"])
    for commit in items:
        if not isinstance(commit, dict):
            continue
        for field in ("added", "modified", "removed"):
            values = commit.get(field)
            if isinstance(values, list):
                paths.extend(str(v) for v in values if str(v or "").strip())
    try:
        import preview_queue as _pq
        return _pq.normalize_watch_paths(paths)[:500]
    except Exception:
        return paths[:500]


def _watch_paths_decision(con: sqlite3.Connection, cfg: dict[str, Any],
                          payload: dict[str, Any]) -> dict[str, Any]:
    try:
        import preview_queue as _pq
        return _pq.watch_paths_allows(con, cfg["project"], _push_changed_paths(payload))
    except Exception as exc:  # política nunca derruba o webhook
        return {"allowed": True, "reason": "watch_paths_unavailable", "configured": False,
                "error": type(exc).__name__}


def _handle_push(con: sqlite3.Connection, cfg: dict[str, Any], payload: dict[str, Any],
                 delivery: str, now: float | None,
                 ensure_fn: Any = None) -> tuple[int, dict[str, Any]]:
    import cloudif_preview_triggers as pt

    ref = str(payload.get("ref") or "")
    if not ref.startswith("refs/heads/"):
        return 200, {"ok": True, "queued": False, "action": "ignored_ref", "ref": ref[:200],
                     "source": "github-webhook", "delivery": delivery}
    branch = ref[len("refs/heads/"):].strip()
    if not branch or not BRANCH_RE.fullmatch(branch):
        return 200, {"ok": True, "queued": False, "action": "ignored_ref", "ref": ref[:200],
                     "source": "github-webhook", "delivery": delivery}
    if bool(payload.get("deleted")):
        if branch == cfg["main_branch"]:
            return 200, {"ok": True, "queued": False, "action": "main_branch_deleted_ignored",
                         "branch": branch, "source": "github-webhook", "delivery": delivery}
        return _release_branch(con, cfg, branch, reason="github_branch_deleted",
                               delivery=delivery, now=now)
    commit = str(payload.get("after") or "").strip().lower()
    if commit and set(commit) == {"0"}:
        commit = ""
    if branch == cfg["main_branch"]:
        status, body = pt._trigger_main(con, cfg["project"], ensure_fn)
        body = dict(body or {})
        body["branch"] = branch
        if commit:
            body["commit"] = commit
        body["source"] = "github-webhook"
        body["delivery"] = delivery
        return status, body
    decision = _watch_paths_decision(con, cfg, payload)
    if not decision.get("allowed"):
        return 200, {"ok": True, "queued": False, "action": "watch_paths_skip",
                     "branch": branch, "commit": commit,
                     "reason": str(decision.get("reason") or "watch_paths_skip"),
                     "watchPaths": list(decision.get("watchPaths") or []),
                     "changedPaths": list(decision.get("changedPaths") or []),
                     "matched": list(decision.get("matched") or []),
                     "source": "github-webhook", "delivery": delivery}
    if cfg.get("push_preview_mode") == "off":
        return 200, {"ok": True, "queued": False, "action": "push_preview_disabled",
                     "branch": branch, "commit": commit, "source": "github-webhook",
                     "delivery": delivery}
    active = _find_active_branch_slot(con, cfg["project"], branch, now)
    if active is None:
        if cfg.get("push_preview_mode") != "create":
            return 200, {"ok": True, "queued": False, "action": "no_active_branch_preview",
                         "branch": branch, "commit": commit, "source": "github-webhook",
                         "delivery": delivery,
                         "message": "Nenhum preview ativo para a branch; nada a materializar."}
        return _create_branch_preview(con, cfg, branch, commit, delivery=delivery, now=now)
    return _materialize_branch(con, cfg, branch, commit, delivery=delivery, now=now)


def _handle_pull_request(con: sqlite3.Connection, cfg: dict[str, Any], payload: dict[str, Any],
                         delivery: str, now: float | None) -> tuple[int, dict[str, Any]]:
    action = _action_of(payload)
    if action not in PR_ACTIONS:
        return 200, {"ok": True, "queued": False, "action": "ignored_event",
                     "source": "github-webhook", "delivery": delivery}
    pr = payload.get("pull_request") if isinstance(payload.get("pull_request"), dict) else {}
    try:
        number = int(payload.get("number") or pr.get("number") or 0)
    except (TypeError, ValueError):
        number = 0
    head = pr.get("head") if isinstance(pr.get("head"), dict) else {}
    base = pr.get("base") if isinstance(pr.get("base"), dict) else {}
    head_ref = str(head.get("ref") or "").strip()
    head_sha = str(head.get("sha") or "").strip().lower()
    base_ref = str(base.get("ref") or "").strip()
    if not number or not head_ref:
        return 200, {"ok": True, "queued": False, "action": "ignored_event",
                     "reason": "missing_pull_request_fields",
                     "source": "github-webhook", "delivery": delivery}
    if action == "closed":
        merged = bool(pr.get("merged"))
        reason = "github_pr_merged" if merged else "github_pr_closed"
        return _release_branch(con, cfg, head_ref, reason=reason, delivery=delivery, now=now,
                               pr_number=number, pr_head_sha=head_sha, pr_merged=merged)
    if base_ref != cfg["main_branch"]:
        return 200, {"ok": True, "queued": False, "action": "pr_base_not_main",
                     "pr": number, "branch": head_ref, "base": base_ref,
                     "source": "github-webhook", "delivery": delivery}
    head_repo = head.get("repo") if isinstance(head.get("repo"), dict) else {}
    head_repo_full = str(head_repo.get("full_name") or "").strip()
    if head_repo_full and head_repo_full.lower() != cfg["repo"].lower():
        return 200, {"ok": True, "queued": False, "action": "fork_pr_not_supported",
                     "pr": number, "branch": head_ref,
                     "source": "github-webhook", "delivery": delivery}
    if not cfg.get("pr_preview_enabled", True):
        return 200, {"ok": True, "queued": False, "action": "pr_preview_disabled",
                     "pr": number, "branch": head_ref,
                     "source": "github-webhook", "delivery": delivery}
    labels = [
        str((label or {}).get("name") or "").strip()
        for label in (pr.get("labels") or [])
        if isinstance(label, dict)
    ]
    labels = [label for label in labels if label]
    required = list(cfg.get("preview_labels") or [])
    label_ok = (not required) or any(label in required for label in labels)
    if not label_ok:
        if action == "unlabeled":
            return _release_branch(con, cfg, head_ref,
                                   reason=f"github_preview_label_removed:{number}",
                                   delivery=delivery, now=now, pr_number=number,
                                   pr_head_sha=head_sha)
        return 200, {"ok": True, "queued": False, "action": "label_required",
                     "pr": number, "branch": head_ref, "labels": labels[:20],
                     "requiredLabels": required[:20],
                     "source": "github-webhook", "delivery": delivery}
    if cfg.get("require_write_access", True):
        association = str(pr.get("author_association") or "").strip().upper()
        if association not in ALLOWED_ASSOCIATIONS:
            return 200, {"ok": True, "queued": False, "action": "author_not_authorized",
                         "pr": number, "branch": head_ref,
                         "authorAssociation": association[:40] or "NONE",
                         "source": "github-webhook", "delivery": delivery}
    if head_sha and not SHA_RE.fullmatch(head_sha):
        return 200, {"ok": True, "queued": False, "action": "invalid_head_sha",
                     "pr": number, "branch": head_ref,
                     "source": "github-webhook", "delivery": delivery}
    import preview_slots as ps

    try:
        branch = ps.validate_branch(head_ref, canonical_ref=_canonical_ref(con, cfg["project"]))
    except ps.PreviewSlotError as error:
        return 200, {"ok": True, "queued": False, "action": _preview_error_action(error),
                     "error": {"code": _preview_error_action(error), "message": error.message},
                     "pr": number, "branch": head_ref,
                     "source": "github-webhook", "delivery": delivery}
    active = _find_active_branch_slot(con, cfg["project"], branch, now)
    if active is None:
        return _create_branch_preview(con, cfg, branch, head_sha, delivery=delivery,
                                      now=now, pr_number=number, labels=labels)
    return _materialize_branch(con, cfg, branch, head_sha, delivery=delivery, now=now,
                               pr_number=number)


def _lock_key(event: str, payload: dict[str, Any], cfg: dict[str, Any]) -> str:
    slug = cfg["project"]
    if event == "push":
        ref = str(payload.get("ref") or "")
        branch = ref[len("refs/heads/"):] if ref.startswith("refs/heads/") else ref
        if branch and branch == cfg["main_branch"]:
            return f"{slug}:main"
        return f"{slug}:branch:{branch or 'unknown'}"
    if event == "pull_request":
        pr = payload.get("pull_request") if isinstance(payload.get("pull_request"), dict) else {}
        head = pr.get("head") if isinstance(pr.get("head"), dict) else {}
        ref = str(head.get("ref") or "")
        if not ref:
            ref = f"pr-{payload.get('number') or 'unknown'}"
        return f"{slug}:branch:{ref}"
    return f"{slug}:event:{event or 'unknown'}"


def _dispatch(con: sqlite3.Connection, cfg: dict[str, Any], event: str,
              payload: dict[str, Any], delivery: str, now: float | None,
              ensure_fn: Any = None) -> tuple[int, dict[str, Any]]:
    if event == "ping":
        return 200, {"ok": True, "queued": False, "action": "pong",
                     "zen": str(payload.get("zen") or "")[:120],
                     "hookId": payload.get("hook_id"),
                     "source": "github-webhook", "delivery": delivery}
    if event == "push":
        return _handle_push(con, cfg, payload, delivery, now, ensure_fn)
    if event == "pull_request":
        return _handle_pull_request(con, cfg, payload, delivery, now)
    return 200, {"ok": True, "queued": False, "action": "ignored_event",
                 "source": "github-webhook", "delivery": delivery}


IGNORED_ACTIONS = frozenset({
    "ignored_event", "ignored_ref", "label_required", "author_not_authorized",
    "pr_base_not_main", "fork_pr_not_supported", "pr_preview_disabled",
    "no_active_branch_preview", "main_preview_not_configured", "artifact_linked_skip",
    "already_at_commit", "already_queued", "unlabeled_ignored",
    "main_branch_deleted_ignored", "push_preview_disabled", "invalid_head_sha",
    "preview_branch_invalid", "preview_branch_reserved", "preview_branch_is_canonical",
    "preview_commit_invalid", "preview_slot_canonical_missing",
})


def _outcome(status: int, body: dict[str, Any]) -> str:
    if status >= 500:
        return "error"
    if status >= 400:
        return "denied"
    action = str(body.get("action") or "")
    if action in IGNORED_ACTIONS or bool(body.get("ignored")):
        return "ignored"
    if body.get("ok") is False:
        return "denied"
    return "processed"


def _summary_for_store(body: dict[str, Any]) -> dict[str, Any]:
    keys = ("ok", "queued", "action", "status", "slot", "jobId", "branch", "commit", "pr",
            "merged", "url", "stageCode", "reason", "error", "message", "feedback")
    summary: dict[str, Any] = {}
    for key in keys:
        if key not in body:
            continue
        value = body.get(key)
        if key == "error" and isinstance(value, dict):
            value = {"code": str(value.get("code") or "")[:80],
                     "message": str(value.get("message") or "")[:200]}
        elif isinstance(value, str):
            value = value[:240]
        summary[key] = value
    return summary


def _envelope(body: dict[str, Any], cfg: dict[str, Any], event: str, delivery: str) -> dict[str, Any]:
    out = dict(body or {})
    out.setdefault("ok", True)
    out["received"] = True
    out["provider"] = "github"
    out["event"] = event
    out["repo"] = cfg["repo"]
    out["project"] = cfg["project"]
    out["deliveryId"] = delivery
    out.setdefault("duplicate", False)
    out["secretValuesIncluded"] = False
    return out


# ---------------------------------------------------------------------------
# HTTP entry point
# ---------------------------------------------------------------------------
def handle_http(raw: bytes, headers: Any, *, client_ip: str = "", request_id: str = "",
                now: float | None = None, db_path: str | None = None,
                ensure_fn: Any = None, slug: str = "") -> tuple[int, dict[str, Any]]:
    payload_raw = bytes(raw or b"")
    if len(payload_raw) > max_body():
        return 413, {"ok": False, "error": "payload_too_large", "secretValuesIncluded": False}
    event = _header(headers, "X-GitHub-Event").strip().lower()
    delivery = _delivery_id(headers, payload_raw)
    signature = _header(headers, "X-Hub-Signature-256")
    try:
        payload = json.loads(payload_raw.decode("utf-8") or "{}")
    except Exception:
        return 400, {"ok": False, "error": "invalid_json", "secretValuesIncluded": False}
    if not isinstance(payload, dict):
        return 400, {"ok": False, "error": "invalid_json_object", "secretValuesIncluded": False}
    repository = payload.get("repository") if isinstance(payload.get("repository"), dict) else {}
    full_name = str(repository.get("full_name") or "").strip()
    if not full_name or not REPO_RE.fullmatch(full_name):
        return 400, {"ok": False, "error": "missing_repository", "secretValuesIncluded": False}
    if slug and not SLUG_RE.fullmatch(slug):
        return 400, {"ok": False, "error": "invalid_project_slug", "secretValuesIncluded": False}
    con = _connect(db_path)
    try:
        if not schema_present(con):
            return 503, {"ok": False, "error": "schema_not_ready", "secretValuesIncluded": False}
        try:
            cfg = (load_slug_config(con, slug, full_name) if slug
                   else load_repo_config(con, full_name))
        except RepoMismatch as exc:
            return 403, {"ok": False, "error": "repository_mismatch", "project": slug,
                         "expectedRepository": str(exc), "repository": full_name,
                         "secretValuesIncluded": False}
        except SecretUnavailable:
            return 503, {"ok": False, "error": "webhook_secret_unavailable",
                         "repo": full_name, "project": slug or None,
                         "secretValuesIncluded": False}
        if cfg is None:
            return 404, {"ok": False,
                         "error": "github_integration_not_configured" if slug else "repo_not_configured",
                         "repo": full_name, "project": slug or None,
                         "secretValuesIncluded": False}
        if not signature_valid(cfg["secret"], payload_raw, signature):
            return 401, {"ok": False, "error": "invalid_signature", "repo": full_name,
                         "secretValuesIncluded": False}
        action_hint = _action_of(payload)
        claim = _claim_delivery(con, delivery, cfg["repo"], cfg["project"], event, action_hint, now)
        if claim in ("duplicate", "in_progress"):
            return 200, {
                "ok": True,
                "received": True,
                "duplicate": True,
                "inProgress": claim == "in_progress",
                "provider": "github",
                "event": event,
                "repo": cfg["repo"],
                "project": cfg["project"],
                "deliveryId": delivery,
                "original": _delivery_snapshot(con, delivery),
                "secretValuesIncluded": False,
            }
        lock_key = _lock_key(event, payload, cfg)
        if not _acquire_lock(con, lock_key, delivery):
            summary = {"ok": True, "queued": False, "action": "locked", "lockKey": lock_key}
            _finish_delivery(con, delivery, "locked", 202, summary, now)
            return 202, {
                "ok": True, "queued": False, "action": "locked", "retry": True,
                "provider": "github", "event": event, "repo": cfg["repo"],
                "project": cfg["project"], "deliveryId": delivery,
                "secretValuesIncluded": False,
            }
        try:
            try:
                status, body = _dispatch(con, cfg, event, payload, delivery, now, ensure_fn)
            except Exception as exc:
                try:
                    con.rollback()
                except Exception:
                    pass
                _finish_delivery(con, delivery, "error", 500,
                                 {"ok": False, "error": "internal_error",
                                  "exception": type(exc).__name__}, now)
                raise
        finally:
            _release_lock(con, lock_key, delivery)
        body = _envelope(body, cfg, event, delivery)
        try:  # G3: feedback GitHub (comentário no PR + status do commit) — só enfileira
            import cloudif_github_feedback as _cloudif_feedback
            _cloudif_feedback.ensure_schema(con)
            _fb_out = _cloudif_feedback.on_event(con, cfg, event, payload, status, body,
                                                 delivery, now)
            con.commit()
            if _fb_out.get("status") or _fb_out.get("comment"):
                body["feedback"] = {"queued": True,
                                     "status": int(_fb_out.get("status") or 0),
                                     "comment": int(_fb_out.get("comment") or 0),
                                     "state": str(_fb_out.get("state") or "")}
        except Exception as _fb_exc:
            try:
                con.rollback()
            except Exception:
                pass
            print("cloudif_github_feedback_failed type=" + type(_fb_exc).__name__, flush=True)
        _finish_delivery(con, delivery, _outcome(status, body), status,
                         _summary_for_store(body), now)
        return status, body
    except sqlite3.Error as exc:
        try:
            con.rollback()
        except Exception:
            pass
        print(f"cloudif_github_webhook_db_error type={type(exc).__name__}", flush=True)
        return 503, {"ok": False, "error": "github_webhook_unavailable",
                     "secretValuesIncluded": False}
    finally:
        con.close()


def install(handler_class: Any) -> None:
    """Install the public GitHub webhook route on the Portal handler class."""
    if getattr(handler_class, "_github_webhook_wrapped", False):
        return
    try:
        con = _connect()
        try:
            ensure_schema(con)
        finally:
            con.close()
    except Exception as exc:  # pragma: no cover - startup best effort
        print(f"cloudif_github_webhook_schema_failed type={type(exc).__name__}", flush=True)
    previous_post = handler_class.do_POST

    def _send_json(handler: Any, code: int, payload: dict[str, Any]) -> None:
        raw = json.dumps(payload, ensure_ascii=False, separators=(",", ":")).encode("utf-8")
        handler.send_response(int(code))
        handler.send_header("Content-Type", "application/json; charset=utf-8")
        handler.send_header("Cache-Control", "no-store")
        handler.send_header("X-Content-Type-Options", "nosniff")
        handler.send_header("Content-Length", str(len(raw)))
        handler.end_headers()
        try:
            handler.wfile.write(raw)
        except Exception:
            pass

    def _do_post(handler: Any) -> None:
        path = urllib.parse.urlparse(getattr(handler, "path", "") or "").path.rstrip("/")
        matched, slug = _route_slug(path)
        if not matched:
            return previous_post(handler)
        try:
            client_ip = ""
            try:
                client_ip = str(handler.client_address[0])
            except Exception:
                pass
            try:
                length = int(handler.headers.get("Content-Length", "0") or 0)
            except Exception:
                length = -1
            if length < 0 or length > max_body():
                return _send_json(handler, 413, {"ok": False, "error": "payload_too_large",
                                                 "secretValuesIncluded": False})
            raw = handler.rfile.read(length) if length else b"{}"
            status, body = handle_http(raw, handler.headers, client_ip=client_ip, slug=slug)
            return _send_json(handler, status, body)
        except Exception as exc:
            print(f"cloudif_github_webhook_failed type={type(exc).__name__}", flush=True)
            return _send_json(handler, 503, {"ok": False, "error": "github_webhook_unavailable",
                                             "secretValuesIncluded": False})

    handler_class.do_POST = _do_post
    handler_class._github_webhook_wrapped = True


# ---------------------------------------------------------------------------
# CLI
# ---------------------------------------------------------------------------
def _cli() -> int:
    parser = argparse.ArgumentParser(description="CloudIFF GitHub webhook registry")
    parser.add_argument("--db", default=None, help="portal DB path (default CLOUDIF_PORTAL_DB)")
    sub = parser.add_subparsers(dest="command", required=True)
    sub.add_parser("ensure-schema")
    reg = sub.add_parser("register")
    reg.add_argument("--repo", required=True)
    reg.add_argument("--project", required=True)
    reg.add_argument("--secret-file", required=True)
    reg.add_argument("--main-branch", default="main")
    reg.add_argument("--labels", default="")
    reg.add_argument("--push-mode", default="create", choices=list(PUSH_MODES))
    reg.add_argument("--no-require-write", action="store_true")
    reg.add_argument("--no-pr-preview", action="store_true")
    reg.add_argument("--public-preview", action="store_true")
    reg.add_argument("--inactive", action="store_true")
    reg.add_argument("--actor", default="cli")
    unreg = sub.add_parser("unregister")
    unreg.add_argument("--repo", required=True)
    unreg.add_argument("--actor", default="cli")
    sub.add_parser("list")
    dlv = sub.add_parser("deliveries")
    dlv.add_argument("--repo", default="")
    dlv.add_argument("--limit", type=int, default=20)
    args = parser.parse_args()
    if args.command == "ensure-schema":
        con = _connect(args.db)
        try:
            ensure_schema(con)
        finally:
            con.close()
        print(json.dumps({"ok": True, "schema": "ready", "db": _db_path(args.db)}))
        return 0
    if args.command == "register":
        secret = Path(args.secret_file).read_text(encoding="utf-8").strip()
        labels = [item.strip() for item in args.labels.split(",") if item.strip()]
        result = register_repo(
            args.repo, args.project, secret, main_branch=args.main_branch,
            require_write_access=not args.no_require_write, preview_labels=labels,
            push_preview_mode=args.push_mode, pr_preview_enabled=not args.no_pr_preview,
            preview_private=not args.public_preview, active=not args.inactive,
            actor=args.actor, db_path=args.db,
        )
        print(json.dumps(result, ensure_ascii=False))
        return 0
    if args.command == "unregister":
        print(json.dumps(unregister_repo(args.repo, actor=args.actor, db_path=args.db),
                         ensure_ascii=False))
        return 0
    if args.command == "list":
        print(json.dumps({"ok": True, "repos": list_repos(args.db)}, ensure_ascii=False))
        return 0
    if args.command == "deliveries":
        con = _connect(args.db)
        try:
            ensure_schema(con)
            if args.repo:
                rows = con.execute(
                    "select delivery_id, repo_full_name, project_slug, event, action, status, "
                    "http_code, received_at, processed_at, result_json from github_webhook_deliveries "
                    "where lower(repo_full_name)=lower(?) order by received_at desc limit ?",
                    (args.repo, int(args.limit)),
                ).fetchall()
            else:
                rows = con.execute(
                    "select delivery_id, repo_full_name, project_slug, event, action, status, "
                    "http_code, received_at, processed_at, result_json from github_webhook_deliveries "
                    "order by received_at desc limit ?",
                    (int(args.limit),),
                ).fetchall()
            out = []
            for row in rows:
                item = dict(row)
                item["result"] = _json_loads(item.pop("result_json", "{}"), {})
                out.append(item)
        finally:
            con.close()
        print(json.dumps({"ok": True, "deliveries": out}, ensure_ascii=False))
        return 0
    return 2


if __name__ == "__main__":
    sys.exit(_cli())
