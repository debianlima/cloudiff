"""P2 — backups com retenção (keepLatestCount), restore de primeira classe e
credenciais SOMENTE por referência ao OpenBao.

Diferença deliberada do Dokploy: nenhuma coluna guarda accessKey/secretAccessKey
(ou equivalente); ``backup_destinations.credentials_ref`` é um caminho do OpenBao
e o material é resolvido em memória só na execução (nunca logado/serializado).
"""
from __future__ import annotations

import json
import re
import sqlite3
from typing import Any, Callable

from .common import (
    SECRET_KEY_RE,
    now_utc,
    openbao_get_kv,
    sha256_file,
    transaction,
)
from .schema import ensure_schema

SLUG_RE = re.compile(r"^[a-z0-9][a-z0-9._-]{0,62}$")
PREFIX_RE = re.compile(r"^[A-Za-z0-9][A-Za-z0-9._/-]{0,180}$")
KINDS = ("database", "volume", "app_data", "files")
FORBIDDEN_CRED_FIELDS = {
    "access_key", "access_key_id", "secret_key", "secret_access_key",
    "secretaccesskey", "password", "token", "session_token", "encryption_key",
}


class BackupError(Exception):
    def __init__(self, code: str, message: str, status: int = 400):
        super().__init__(message)
        self.code = code
        self.message = message
        self.status = status

    def as_dict(self) -> dict[str, Any]:
        return {"ok": False, "code": self.code, "message": self.message, "status": self.status}


def _slug(value: str) -> str:
    slug = str(value or "").strip()
    if not SLUG_RE.match(slug):
        raise BackupError("invalid_project_slug", f"project_slug inválido: {value!r}", 400)
    return slug


def _check_no_creds(payload: dict[str, Any], *, allow: tuple[str, ...] = ()) -> None:
    for key in payload:
        name = str(key)
        stripped = name.strip().lower()
        if name in allow or stripped == "credentials_ref":
            continue
        if stripped in FORBIDDEN_CRED_FIELDS or SECRET_KEY_RE.search(name):
            raise BackupError(
                "credentials_inline_forbidden",
                "Credenciais não podem ser gravadas no banco; use credentials_ref (OpenBao).",
                400,
            )


# ---------------------------------------------------------------------------
# Destinos (referência OpenBao)
# ---------------------------------------------------------------------------

def normalize_openbao_ref(ref: str) -> str:
    text = str(ref or "").strip()
    for prefix in ("openbao://", "openbao:", "vault://", "vault:"):
        if text.startswith(prefix):
            text = text[len(prefix):]
            break
    return text.strip("/")


def register_destination(
    con: sqlite3.Connection,
    *,
    name: str,
    kind: str = "s3",
    endpoint: str = "",
    bucket: str = "",
    region: str = "",
    prefix: str = "",
    credentials_ref: str,
    created_by: str = "",
    enabled: bool = True,
) -> dict[str, Any]:
    ensure_schema(con)
    _check_no_creds({
        "name": name, "kind": kind, "endpoint": endpoint, "bucket": bucket,
        "region": region, "prefix": prefix, "credentials_ref": credentials_ref,
    })
    clean_ref = normalize_openbao_ref(credentials_ref)
    if not clean_ref or ".." in clean_ref:
        raise BackupError("invalid_credentials_ref", "credentials_ref deve ser um caminho OpenBao válido", 400)
    if prefix and not PREFIX_RE.match(prefix):
        raise BackupError("invalid_prefix", f"prefix inválido: {prefix!r}", 400)
    with transaction(con):
        con.execute(
            "INSERT INTO backup_destinations(name,kind,endpoint,bucket,region,prefix,"
            "credentials_ref,enabled,created_by,created_at) VALUES(?,?,?,?,?,?,?,?,?,?) "
            "ON CONFLICT(name) DO UPDATE SET kind=excluded.kind, endpoint=excluded.endpoint, "
            "bucket=excluded.bucket, region=excluded.region, prefix=excluded.prefix, "
            "credentials_ref=excluded.credentials_ref, enabled=excluded.enabled",
            (name, kind, endpoint, bucket, region, prefix, clean_ref,
             1 if enabled else 0, created_by, now_utc()),
        )
    row = con.execute("SELECT * FROM backup_destinations WHERE name=?", (name,)).fetchone()
    return {"ok": True, **dict(row)}


def list_destinations(con: sqlite3.Connection) -> list[dict[str, Any]]:
    return [dict(r) for r in con.execute("SELECT * FROM backup_destinations ORDER BY id").fetchall()]


def resolve_destination_credentials(
    destination: dict[str, Any],
    *,
    fetcher: Callable[[str], dict[str, Any]] | None = None,
) -> dict[str, str]:
    """Resolve S3 credentials from OpenBao only (never persisted/logged)."""
    ref = normalize_openbao_ref(destination.get("credentials_ref") or "")
    if not ref:
        raise BackupError("missing_credentials_ref", "destino sem credentials_ref", 409)
    loader = fetcher or openbao_get_kv
    try:
        doc = loader(ref) or {}
    except Exception as exc:
        raise BackupError("openbao_unavailable", f"falha ao ler credencial no OpenBao: {type(exc).__name__}", 503)
    out: dict[str, str] = {}
    mapping = {
        "access_key_id": ("access_key_id", "accessKeyId", "access_key", "accessKey"),
        "secret_access_key": ("secret_access_key", "secretAccessKey", "secret_key", "secretKey"),
        "session_token": ("session_token", "sessionToken"),
    }
    for target, candidates in mapping.items():
        for key in candidates:
            value = doc.get(key)
            if value:
                out[target] = str(value)
                break
    if not (out.get("access_key_id") and out.get("secret_access_key")):
        raise BackupError("incomplete_credentials", "OpenBao não contém access_key_id/secret_access_key", 409)
    return out


# ---------------------------------------------------------------------------
# Política e artefatos
# ---------------------------------------------------------------------------

def set_policy(
    con: sqlite3.Connection,
    project_slug: str,
    *,
    enabled: bool = True,
    cron: str = "0 3 * * *",
    timezone: str = "UTC",
    keep_latest_count: int = 7,
    kinds: list[str] | None = None,
    destination_id: int | None = None,
    prefix: str = "",
    updated_by: str = "",
) -> dict[str, Any]:
    ensure_schema(con)
    slug = _slug(project_slug)
    from . import schedules  # lazy import (cron validation shared)

    schedules.validate_cron(cron)
    try:
        from zoneinfo import ZoneInfo

        ZoneInfo(timezone)
    except Exception:
        raise BackupError("invalid_timezone", f"timezone inválida: {timezone!r}", 400)
    keep = int(keep_latest_count)
    if keep < 1 or keep > 365:
        raise BackupError("invalid_keep_latest_count", "keep_latest_count deve estar entre 1 e 365", 400)
    kinds_list = sorted({str(k).strip() for k in (kinds or ["database"]) if str(k).strip()})
    if not kinds_list or any(k not in KINDS for k in kinds_list):
        raise BackupError("invalid_kind", f"kinds inválidos: {kinds_list} (use {KINDS})", 400)
    if destination_id is not None:
        row = con.execute("SELECT id FROM backup_destinations WHERE id=?", (int(destination_id),)).fetchone()
        if not row:
            raise BackupError("destination_not_found", f"destination_id {destination_id} não existe", 404)
    if prefix and not PREFIX_RE.match(prefix):
        raise BackupError("invalid_prefix", f"prefix inválido: {prefix!r}", 400)
    with transaction(con):
        con.execute(
            "INSERT INTO backup_policies(project_slug,enabled,cron,timezone,keep_latest_count,"
            "kinds_json,destination_id,prefix,updated_by,updated_at) VALUES(?,?,?,?,?,?,?,?,?,?) "
            "ON CONFLICT(project_slug) DO UPDATE SET enabled=excluded.enabled, cron=excluded.cron, "
            "timezone=excluded.timezone, keep_latest_count=excluded.keep_latest_count, "
            "kinds_json=excluded.kinds_json, destination_id=excluded.destination_id, "
            "prefix=excluded.prefix, updated_by=excluded.updated_by, updated_at=excluded.updated_at",
            (slug, 1 if enabled else 0, cron, timezone, keep,
             json.dumps(kinds_list), destination_id, prefix, updated_by, now_utc()),
        )
    return get_policy(con, slug) or {"ok": True}


def get_policy(con: sqlite3.Connection, project_slug: str) -> dict[str, Any] | None:
    row = con.execute("SELECT * FROM backup_policies WHERE project_slug=?", (_slug(project_slug),)).fetchone()
    if not row:
        return None
    item = dict(row)
    item["ok"] = True
    item["kinds"] = json.loads(item.pop("kinds_json") or "[]")
    item["enabled"] = bool(item["enabled"])
    return item


def record_backup(
    con: sqlite3.Connection,
    project_slug: str,
    *,
    kind: str = "database",
    filename: str,
    size_bytes: int = 0,
    sha256: str = "",
    destination_id: int | None = None,
    object_key: str = "",
    created_by: str = "",
    status: str = "ok",
    verified: bool = False,
    meta: dict[str, Any] | None = None,
) -> dict[str, Any]:
    ensure_schema(con)
    slug = _slug(project_slug)
    if kind not in KINDS:
        raise BackupError("invalid_kind", f"kind inválido: {kind}", 400)
    if status not in ("ok", "failed"):
        raise BackupError("invalid_status", f"status inválido: {status}", 400)
    safe_name = str(filename or "").strip()
    if not safe_name or "/" in safe_name or "\\" in safe_name or ".." in safe_name:
        raise BackupError("invalid_filename", "filename deve ser um nome simples sem path", 400)
    _check_no_creds(meta or {})
    with transaction(con):
        cur = con.execute(
            "INSERT INTO backup_artifacts(project_slug,kind,destination_id,filename,object_key,"
            "size_bytes,sha256,status,verified,created_by,created_at,meta_json) "
            "VALUES(?,?,?,?,?,?,?,?,?,?,?,?)",
            (slug, kind, destination_id, safe_name, object_key or "", int(size_bytes),
             str(sha256 or ""), status, 1 if verified else 0, created_by, now_utc(),
             json.dumps(meta or {}, ensure_ascii=False)[:20000]),
        )
        artifact_id = cur.lastrowid
    return {"ok": True, "id": artifact_id, "project_slug": slug, "kind": kind,
            "filename": safe_name, "status": status}


def list_backups(con: sqlite3.Connection, project_slug: str | None = None,
                 include_pruned: bool = False) -> list[dict[str, Any]]:
    sql = "SELECT * FROM backup_artifacts"
    clauses: list[str] = []
    params: list[Any] = []
    if project_slug:
        clauses.append("project_slug=?")
        params.append(_slug(project_slug))
    if not include_pruned:
        clauses.append("status!='pruned'")
    if clauses:
        sql += " WHERE " + " AND ".join(clauses)
    sql += " ORDER BY id DESC"
    return [dict(r) for r in con.execute(sql, params).fetchall()]


def apply_retention(
    con: sqlite3.Connection,
    project_slug: str,
    *,
    kind: str | None = None,
    keep_latest_count: int | None = None,
) -> dict[str, Any]:
    """Keep the newest N successful artifacts per (project, kind); mark older pruned.

    Mirrors Dokploy's ``keepLatestCount`` retention semantics (Apache-2.0
    behavioural reference) — our implementation never deletes restore history and
    only flips artifact status.
    """
    ensure_schema(con)
    slug = _slug(project_slug)
    policy = get_policy(con, slug)
    keep = int(keep_latest_count if keep_latest_count is not None else
               (policy["keep_latest_count"] if policy else 7))
    if keep < 1:
        raise BackupError("invalid_keep_latest_count", "keep_latest_count deve ser >= 1", 400)
    kinds = [kind] if kind else (policy["kinds"] if policy else list(KINDS))
    pruned: list[dict[str, Any]] = []
    kept_counts: dict[str, int] = {}
    with transaction(con):
        for current_kind in kinds:
            rows = con.execute(
                "SELECT id,filename,created_at FROM backup_artifacts "
                "WHERE project_slug=? AND kind=? AND status='ok' ORDER BY id DESC",
                (slug, current_kind),
            ).fetchall()
            kept_counts[current_kind] = min(len(rows), keep)
            for row in rows[keep:]:
                con.execute(
                    "UPDATE backup_artifacts SET status='pruned', pruned_at=? WHERE id=?",
                    (now_utc(), row["id"]),
                )
                pruned.append({"id": row["id"], "kind": current_kind, "filename": row["filename"],
                               "created_at": row["created_at"]})
    return {"ok": True, "project_slug": slug, "keep_latest_count": keep,
            "kept": kept_counts, "pruned": pruned, "pruned_count": len(pruned)}


def apply_all_retentions(con: sqlite3.Connection) -> dict[str, Any]:
    """Apply retention for every project that has a backup policy (timer entry)."""
    ensure_schema(con)
    rows = con.execute("SELECT project_slug FROM backup_policies WHERE enabled=1 ORDER BY project_slug").fetchall()
    results = [apply_retention(con, row["project_slug"]) for row in rows]
    return {"ok": True, "projects": len(results),
            "pruned_count": sum(int(r["pruned_count"]) for r in results), "results": results}


# ---------------------------------------------------------------------------
# Restore (job de primeira classe) + drill
# ---------------------------------------------------------------------------

def plan_restore(
    con: sqlite3.Connection,
    backup_id: int,
    *,
    target: str = "",
    requested_by: str = "",
    destination_fetcher: Callable[[str], dict[str, Any]] | None = None,
    verify_credentials: bool = True,
) -> dict[str, Any]:
    ensure_schema(con)
    row = con.execute(
        "SELECT a.*, d.name AS destination_name, d.credentials_ref AS credentials_ref, "
        "d.endpoint AS endpoint, d.bucket AS bucket, d.region AS region "
        "FROM backup_artifacts a LEFT JOIN backup_destinations d ON d.id=a.destination_id "
        "WHERE a.id=?",
        (int(backup_id),),
    ).fetchone()
    if not row:
        raise BackupError("backup_not_found", f"backup {backup_id} não existe", 404)
    if row["status"] != "ok":
        raise BackupError("backup_not_restorable", f"backup {backup_id} está {row['status']}", 409)
    if verify_credentials and row["credentials_ref"]:
        resolve_destination_credentials(dict(row), fetcher=destination_fetcher)
    detail = {
        "filename": row["filename"], "kind": row["kind"], "object_key": row["object_key"],
        "sha256": row["sha256"], "size_bytes": row["size_bytes"],
        "destination": row["destination_name"] or "", "bucket": row["bucket"] or "",
        "prefix": row["object_key"] or "", "verify_sha256": True,
        "credentials_ref": row["credentials_ref"] or "", "secrets_in_job": False,
    }
    with transaction(con):
        cur = con.execute(
            "INSERT INTO restore_jobs(backup_id,project_slug,target,status,requested_by,created_at,detail_json) "
            "VALUES(?,?,?,?,?,?,?)",
            (int(backup_id), row["project_slug"], target or "", "queued", requested_by,
             now_utc(), json.dumps(detail, ensure_ascii=False)),
        )
        job_id = cur.lastrowid
    return {"ok": True, "restore_job_id": job_id, "status": "queued",
            "backup_id": int(backup_id), "project_slug": row["project_slug"],
            "plan": detail}


def finish_restore(
    con: sqlite3.Connection,
    job_id: int,
    *,
    status: str,
    result: dict[str, Any] | None = None,
) -> dict[str, Any]:
    if status not in ("running", "done", "failed", "verified"):
        raise BackupError("invalid_status", f"status inválido: {status}", 400)
    now = now_utc()
    with transaction(con):
        row = con.execute("SELECT * FROM restore_jobs WHERE id=?", (int(job_id),)).fetchone()
        if not row:
            raise BackupError("restore_job_not_found", f"restore job {job_id} não existe", 404)
        con.execute(
            "UPDATE restore_jobs SET status=?, started_at=COALESCE(started_at, CASE WHEN ?='running' THEN ? ELSE started_at END), "
            "finished_at=CASE WHEN ? IN ('done','failed','verified') THEN ? ELSE finished_at END, "
            "detail_json=? WHERE id=?",
            (status, status, now, status, now,
             json.dumps({**json.loads(row["detail_json"] or "{}"), **(result or {})},
                        ensure_ascii=False)[:20000], int(job_id)),
        )
    return {"ok": True, "restore_job_id": int(job_id), "status": status}


def record_restore_drill(
    con: sqlite3.Connection,
    *,
    backup_id: int | None,
    restore_job_id: int | None,
    project_slug: str,
    status: str,
    result: dict[str, Any] | None = None,
) -> dict[str, Any]:
    ensure_schema(con)
    with transaction(con):
        cur = con.execute(
            "INSERT INTO restore_drills(restore_job_id,backup_id,project_slug,status,result_json,created_at) "
            "VALUES(?,?,?,?,?,?)",
            (restore_job_id, backup_id, _slug(project_slug), status,
             json.dumps(result or {}, ensure_ascii=False)[:20000], now_utc()),
        )
    return {"ok": True, "drill_id": cur.lastrowid, "status": status}


def verify_local_backup(path: str, expected_sha256: str = "") -> dict[str, Any]:
    """Restore-drill helper: verify a local dump's sha256 (and readability)."""
    import os

    try:
        size = os.path.getsize(path)
    except OSError as exc:
        raise BackupError("backup_file_missing", f"arquivo inacessível: {type(exc).__name__}", 404)
    digest = sha256_file(path)
    ok = (not expected_sha256) or digest == expected_sha256
    return {"ok": ok, "path": path, "size_bytes": size, "sha256": digest,
            "expected_sha256": expected_sha256}
