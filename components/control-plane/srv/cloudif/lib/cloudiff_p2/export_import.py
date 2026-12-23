"""P3 — export/import de projeto no formato de bundle ``.dokploy`` SEM segredos.

Envelope no mesmo desenho do Dokploy (Apache-2.0, referência comportamental):
``format``/``version`` + ``salt``/``iv``/``tag``/``data``; scrypt N=32768,r=8,p=1 →
chave de 32 bytes; AES-256-GCM; payload gzip; AAD ``"<format>:<version>"``;
passphrase >= 12; limite 64 MB. Formatos aceitos no import:
``dokploy-project-export`` (v1, compatibilidade de handoff) e
``cloudiff-dokploy-export`` (v1, nosso). Segredos nunca entram no bundle.
"""
from __future__ import annotations

import base64
import gzip
import json
import os
import re
import sqlite3
from typing import Any

from .common import (
    assert_no_secrets,
    canonical_json,
    now_utc,
    parse_utc,
    sanitize_config,
    transaction,
)
from .schema import ensure_schema

ACCEPTED_FORMATS = ("cloudiff-dokploy-export", "dokploy-project-export")
EXPORT_FORMAT = "cloudiff-dokploy-export"
EXPORT_VERSION = 1
MIN_PASSPHRASE = 12
MAX_BUNDLE_BYTES = 64 * 1024 * 1024
MAX_PLAIN_BYTES = 128 * 1024 * 1024
SCRYPT_N, SCRYPT_R, SCRYPT_P = 32768, 8, 1
SLUG_RE = re.compile(r"^[a-z0-9][a-z0-9._-]{0,62}$")
NAME_RE = re.compile(r"^[a-z0-9][a-z0-9._-]{1,62}$")

EXTERNAL_FIELDS = (
    "serverId", "buildServerId", "gitProvider", "registryId", "organizationId",
    "assignedTo", "destinationId", "dockerImage", "sourceType",
)
EXTERNAL_WARNINGS = (
    "external:dokploy_server_ids_removed",
    "external:git_provider_reconnect",
    "external:registry_credentials_reconnect",
    "external:organization_membership_reconnect",
    "external:backup_destination_reconnect",
)


class ExportError(Exception):
    def __init__(self, code: str, message: str, status: int = 400):
        super().__init__(message)
        self.code = code
        self.message = message
        self.status = status

    def as_dict(self) -> dict[str, Any]:
        return {"ok": False, "code": self.code, "message": self.message, "status": self.status}


def _b64(data: bytes) -> str:
    return base64.b64encode(data).decode("ascii")


def _unb64(text: str) -> bytes:
    try:
        return base64.b64decode(str(text), validate=True)
    except Exception as exc:
        raise ExportError("invalid_envelope", "campo base64 inválido no envelope", 400) from exc


def _derive_key(passphrase: str, salt: bytes) -> bytes:
    import hashlib

    return hashlib.scrypt(passphrase.encode("utf-8"), salt=salt, n=SCRYPT_N,
                          r=SCRYPT_R, p=SCRYPT_P, dklen=32,
                          maxmem=128 * 1024 * 1024)


def _aes():
    try:
        from cryptography.hazmat.primitives.ciphers.aead import AESGCM
    except Exception as exc:  # pragma: no cover - env guard
        raise ExportError("cryptography_unavailable", "biblioteca cryptography ausente", 500) from exc
    return AESGCM


def encrypt_bundle(
    bundle: dict[str, Any],
    passphrase: str,
    *,
    format_name: str = EXPORT_FORMAT,
    version: int = EXPORT_VERSION,
) -> dict[str, Any]:
    if format_name not in ACCEPTED_FORMATS:
        raise ExportError("invalid_format", f"format inválido: {format_name!r}", 400)
    if version != 1:
        raise ExportError("unsupported_version", "apenas versão 1 é suportada", 400)
    if len(str(passphrase or "")) < MIN_PASSPHRASE:
        raise ExportError("weak_passphrase", f"passphrase exige >= {MIN_PASSPHRASE} caracteres", 400)
    leaks = assert_no_secrets(bundle)
    if leaks:
        raise ExportError("bundle_contains_secrets", f"segredo detectado no bundle: {leaks[:5]}", 500)
    plain = gzip.compress(canonical_json(bundle).encode("utf-8"), mtime=0)
    if len(plain) > MAX_PLAIN_BYTES:
        raise ExportError("bundle_too_large", "bundle excede o limite", 413)
    salt = os.urandom(16)
    iv = os.urandom(12)
    key = _derive_key(passphrase, salt)
    aes = _aes()
    sealed = aes(key).encrypt(iv, plain, f"{format_name}:{version}".encode("utf-8"))
    tag, ciphertext = sealed[-16:], sealed[:-16]
    envelope = {
        "format": format_name,
        "version": version,
        "salt": _b64(salt),
        "iv": _b64(iv),
        "tag": _b64(tag),
        "data": _b64(ciphertext),
    }
    encoded = json.dumps(envelope, separators=(",", ":"))
    if len(encoded) > MAX_BUNDLE_BYTES:
        raise ExportError("bundle_too_large", "envelope excede 64 MB", 413)
    return envelope


def decrypt_bundle(envelope: dict[str, Any] | str, passphrase: str) -> tuple[dict[str, Any], dict[str, Any]]:
    data = json.loads(envelope) if isinstance(envelope, str) else envelope
    if not isinstance(data, dict):
        raise ExportError("invalid_envelope", "envelope deve ser objeto JSON", 400)
    format_name = str(data.get("format") or "")
    if format_name not in ACCEPTED_FORMATS:
        raise ExportError("invalid_format", f"format não suportado: {format_name!r}", 400)
    try:
        version = int(data.get("version"))
    except (TypeError, ValueError):
        raise ExportError("unsupported_version", "version inválida", 400)
    if version != 1:
        raise ExportError("unsupported_version", f"versão não suportada: {version}", 400)
    if len(str(passphrase or "")) < MIN_PASSPHRASE:
        raise ExportError("weak_passphrase", f"passphrase exige >= {MIN_PASSPHRASE} caracteres", 400)
    salt = _unb64(data.get("salt") or "")
    iv = _unb64(data.get("iv") or "")
    tag = _unb64(data.get("tag") or "")
    ciphertext = _unb64(data.get("data") or "")
    if len(salt) < 8 or len(iv) != 12 or len(tag) != 16:
        raise ExportError("invalid_envelope", "salt/iv/tag inválidos", 400)
    if len(ciphertext) + len(tag) > MAX_BUNDLE_BYTES:
        raise ExportError("bundle_too_large", "envelope excede 64 MB", 413)
    key = _derive_key(passphrase, salt)
    aes = _aes()
    try:
        plain = aes(key).decrypt(iv, ciphertext + tag, f"{format_name}:{version}".encode("utf-8"))
    except Exception as exc:
        raise ExportError("decrypt_failed", "falha ao decriptar (passphrase/format incorretos)", 400) from exc
    if len(plain) > MAX_PLAIN_BYTES:
        raise ExportError("bundle_too_large", "payload excede o limite", 413)
    try:
        bundle = json.loads(gzip.decompress(plain).decode("utf-8"))
    except Exception as exc:
        raise ExportError("invalid_payload", "payload não é gzip/JSON válido", 400) from exc
    if not isinstance(bundle, dict):
        raise ExportError("invalid_payload", "bundle deve ser objeto", 400)
    meta = {"format": format_name, "version": version}
    return bundle, meta


# ---------------------------------------------------------------------------
# Build/apply project bundle
# ---------------------------------------------------------------------------

def _strip_external(value: Any, removed: set[str]) -> Any:
    if isinstance(value, dict):
        out = {}
        for key, item in value.items():
            if key in EXTERNAL_FIELDS:
                removed.add(key)
                continue
            out[key] = _strip_external(item, removed)
        return out
    if isinstance(value, list):
        return [_strip_external(item, removed) for item in value]
    return value


def build_project_bundle(con: sqlite3.Connection, project_slug: str, *, exported_by: str = "") -> dict[str, Any]:
    slug = str(project_slug or "").strip()
    if not SLUG_RE.match(slug):
        raise ExportError("invalid_project_slug", f"project_slug inválido: {project_slug!r}", 400)
    ensure_schema(con)
    removed: set[str] = set()
    warnings = list(EXTERNAL_WARNINGS)

    project_row = con.execute(
        "SELECT slug,name,tenant,description,repo_url,repo_name,stack_name,status,created_at "
        "FROM projects WHERE slug=?", (slug,),
    ).fetchone()
    project = {k: project_row[k] for k in project_row.keys()} if project_row else {"slug": slug}
    project = sanitize_config(project)

    versions = []
    for row in con.execute(
        "SELECT version_serial,version_label,stage_code,commit_sha,image,image_digest,"
        "config_hash,config_snapshot,notes,created_at FROM deploy_versions "
        "WHERE project_slug=? ORDER BY version_serial", (slug,),
    ).fetchall():
        item = dict(row)
        try:
            item["config_snapshot"] = json.loads(item["config_snapshot"] or "{}")
        except Exception:
            item["config_snapshot"] = {}
        item["config_snapshot"] = sanitize_config(item["config_snapshot"])
        versions.append(item)

    schedules = []
    for row in con.execute(
        "SELECT name,scope,target,cron,timezone,shell,command,enabled FROM schedules WHERE project_slug=?",
        (slug,),
    ).fetchall():
        schedules.append({**dict(row), "enabled": bool(row["enabled"])})

    backup_policy = None
    row = con.execute("SELECT * FROM backup_policies WHERE project_slug=?", (slug,)).fetchone()
    if row:
        backup_policy = {
            "enabled": bool(row["enabled"]), "cron": row["cron"], "timezone": row["timezone"],
            "keep_latest_count": row["keep_latest_count"],
            "kinds": json.loads(row["kinds_json"] or "[]"), "prefix": row["prefix"],
        }
        if row["destination_id"] is not None:
            warnings.append("external:backup_destination_reconnect")
            removed.add("destinationId")

    domains: list[dict[str, Any]] = []
    try:
        for row in con.execute(
            "SELECT DISTINCT stage_code,hostname,stable_hostname FROM production_releases "
            "WHERE project_slug=? ORDER BY stage_code, id", (slug,),
        ).fetchall():
            domains.append({"stage_code": row["stage_code"], "hostname": row["hostname"],
                            "stable_hostname": row["stable_hostname"]})
    except sqlite3.Error:
        pass

    release_settings = None
    try:
        row = con.execute(
            "SELECT project,tenant,repo_full_name,repo_url,enabled,default_channel,version_policy "
            "FROM release_settings WHERE project=?", (slug,),
        ).fetchone()
        if row:
            release_settings = {k: row[k] for k in row.keys()}
    except sqlite3.Error:
        pass

    bundle = {
        "format": EXPORT_FORMAT,
        "version": EXPORT_VERSION,
        "exported_at": now_utc(),
        "exported_by": str(exported_by or ""),
        "source": "cloudiff-portal",
        "secrets_included": False,
        "project": project,
        "artifacts": {
            "versions": versions,
            "schedules": schedules,
            "backup_policy": backup_policy,
            "domains": domains,
            "release_settings": release_settings,
        },
        "external_refs_removed": sorted(removed) or [field for field in EXTERNAL_FIELDS],
        "warnings": sorted(set(warnings)),
    }
    bundle = _strip_external(sanitize_config(bundle), removed)
    leaks = assert_no_secrets(bundle)
    if leaks:
        raise ExportError("bundle_contains_secrets", f"segredo detectado no bundle: {leaks[:5]}", 500)
    return bundle


def export_bundle(
    con: sqlite3.Connection,
    project_slug: str,
    passphrase: str,
    *,
    exported_by: str = "",
    format_name: str = EXPORT_FORMAT,
) -> dict[str, Any]:
    bundle = build_project_bundle(con, project_slug, exported_by=exported_by)
    envelope = encrypt_bundle(bundle, passphrase, format_name=format_name)
    return {
        "ok": True,
        "format": envelope["format"],
        "version": envelope["version"],
        "project_slug": project_slug,
        "secrets_included": False,
        "warnings": bundle["warnings"],
        "envelope": envelope,
    }


def _validate_name(value: str, label: str) -> str:
    text = str(value or "").strip()
    if not text or ".." in text or "/" in text or "\\" in text or not NAME_RE.match(text):
        raise ExportError("invalid_name", f"{label} inválido (path traversal?): {value!r}", 400)
    return text


def validate_bundle(bundle: dict[str, Any]) -> dict[str, Any]:
    if not isinstance(bundle, dict):
        raise ExportError("invalid_payload", "bundle deve ser objeto", 400)
    project = bundle.get("project")
    if not isinstance(project, dict):
        raise ExportError("invalid_payload", "bundle.project ausente", 400)
    slug = str(project.get("slug") or "").strip()
    if not SLUG_RE.match(slug):
        raise ExportError("invalid_project_slug", f"project.slug inválido: {slug!r}", 400)
    artifacts = bundle.get("artifacts") or {}
    if not isinstance(artifacts, dict):
        raise ExportError("invalid_payload", "bundle.artifacts deve ser objeto", 400)
    for schedule in artifacts.get("schedules") or []:
        if not isinstance(schedule, dict):
            raise ExportError("invalid_payload", "schedule inválido", 400)
        _validate_name(schedule.get("name", ""), "schedule.name")
        command = str(schedule.get("command") or "")
        if not command or len(command) > 4000:
            raise ExportError("invalid_payload", "schedule.command inválido", 400)
    for version in artifacts.get("versions") or []:
        if not isinstance(version, dict):
            raise ExportError("invalid_payload", "version inválido", 400)
    leaks = assert_no_secrets(bundle)
    warnings = list(bundle.get("warnings") or [])
    if leaks:
        warnings.append("secrets_stripped_on_import")
    return {"ok": True, "project_slug": slug, "warnings": sorted(set(warnings))}


def import_bundle(
    con: sqlite3.Connection,
    envelope: dict[str, Any] | str,
    passphrase: str,
    *,
    actor: str = "",
    dry_run: bool = True,
) -> dict[str, Any]:
    ensure_schema(con)
    bundle, meta = decrypt_bundle(envelope, passphrase)
    checked = validate_bundle(bundle)
    slug = checked["project_slug"]
    project = sanitize_config(bundle.get("project") or {})
    artifacts = bundle.get("artifacts") or {}
    actions: list[dict[str, Any]] = []
    warnings = set(checked["warnings"])

    existing = con.execute("SELECT slug FROM projects WHERE slug=?", (slug,)).fetchone()
    actions.append({"type": "project", "action": "update" if existing else "create", "slug": slug})
    for schedule in artifacts.get("schedules") or []:
        actions.append({"type": "schedule", "action": "upsert", "name": schedule.get("name"),
                        "scope": schedule.get("scope") or "project"})
    if artifacts.get("backup_policy"):
        actions.append({"type": "backup_policy", "action": "upsert", "project_slug": slug})
    for version in artifacts.get("versions") or []:
        actions.append({"type": "version", "action": "import", "label": version.get("version_label")})
    for domain in artifacts.get("domains") or []:
        actions.append({"type": "domain", "action": "reference_only", "hostname": domain.get("hostname")})

    result: dict[str, Any] = {
        "ok": True, "dry_run": bool(dry_run), "format": meta["format"], "version": meta["version"],
        "project_slug": slug, "actions": actions, "warnings": sorted(warnings),
        "secrets_included": bool(bundle.get("secrets_included")),
    }
    if dry_run:
        with transaction(con):
            con.execute(
                "INSERT INTO bundle_imports(created_at,format,version,actor,dry_run,project_slug,result_json) "
                "VALUES(?,?,?,?,?,?,?)",
                (now_utc(), meta["format"], meta["version"], actor, 1, slug,
                 json.dumps({"actions": len(actions), "warnings": sorted(warnings)})[:10000]),
            )
        return result

    from . import backups, schedules  # lazy imports

    with transaction(con):
        if not existing:
            cols = ["slug", "name", "tenant", "description", "repo_url", "repo_name",
                    "stack_name", "status", "created_at", "updated_at"]
            values = {
                "slug": slug, "name": str(project.get("name") or slug),
                "tenant": str(project.get("tenant") or ""),
                "description": str(project.get("description") or ""),
                "repo_url": str(project.get("repo_url") or ""),
                "repo_name": str(project.get("repo_name") or ""),
                "stack_name": str(project.get("stack_name") or ""),
                "status": str(project.get("status") or "imported"),
                "created_at": now_utc(), "updated_at": now_utc(),
            }
            con.execute(
                f"INSERT INTO projects({','.join(cols)}) VALUES({','.join('?' for _ in cols)})",
                [values[c] for c in cols],
            )

    for version in artifacts.get("versions") or []:
        try:
            serial = int(version.get("version_serial") or 0)
            label = str(version.get("version_label") or f"v{serial}")
            snapshot = sanitize_config(version.get("config_snapshot") or {})
            if serial <= 0:
                continue
            row = con.execute(
                "SELECT 1 FROM deploy_versions WHERE project_slug=? AND version_label=?", (slug, label)
            ).fetchone()
            if row:
                continue
            with transaction(con):
                con.execute(
                    "INSERT INTO deploy_versions(project_slug,version_serial,version_label,stage_code,"
                    "commit_sha,image,image_digest,config_hash,config_snapshot,status,is_active,notes,"
                    "created_by,created_at) VALUES(?,?,?,?,?,?,?,?,?,?,?,?,?,?)",
                    (slug, serial, label, str(version.get("stage_code") or "H"),
                     str(version.get("commit_sha") or ""), str(version.get("image") or ""),
                     str(version.get("image_digest") or ""), str(version.get("config_hash") or ""),
                     canonical_json(snapshot), "imported", 0, "imported bundle", actor,
                     now_utc()),
                )
        except sqlite3.IntegrityError:
            warnings.add("version_conflict_skipped")

    for schedule in artifacts.get("schedules") or []:
        schedules.upsert_schedule(con, {
            "project_slug": slug, "name": schedule.get("name"),
            "scope": schedule.get("scope") or "project",
            "target": schedule.get("target") or "", "cron": schedule.get("cron"),
            "timezone": schedule.get("timezone") or "UTC",
            "shell": schedule.get("shell") or "sh", "command": schedule.get("command"),
            "enabled": bool(schedule.get("enabled", True)),
        }, actor=actor, is_admin=False)

    policy = artifacts.get("backup_policy")
    if policy:
        backups.set_policy(
            con, slug, enabled=bool(policy.get("enabled", True)),
            cron=policy.get("cron") or "0 3 * * *",
            timezone=policy.get("timezone") or "UTC",
            keep_latest_count=int(policy.get("keep_latest_count") or 7),
            kinds=policy.get("kinds") or ["database"], destination_id=None,
            prefix=policy.get("prefix") or "", updated_by=actor,
        )
        warnings.add("backup_destination_unset")

    with transaction(con):
        con.execute(
            "INSERT INTO bundle_imports(created_at,format,version,actor,dry_run,project_slug,result_json) "
            "VALUES(?,?,?,?,?,?,?)",
            (now_utc(), meta["format"], meta["version"], actor, 0, slug,
             json.dumps({"actions": len(actions), "warnings": sorted(warnings)})[:10000]),
        )
    result["warnings"] = sorted(warnings)
    result["applied"] = True
    return result
