"""P2/P3 — borda HTTP/UI do portal para versões, backups, ACL, schedules e bundles .dokploy.

Rotas (lista fechada, todas sob ``/cloudiff/portal/api/p2``; ``/cloudif/`` também):

  GET  overview                              projetos visíveis + resumo
  GET  backup-destinations                   destinos S3 (sem credenciais)
  GET  projects/<slug>                       bundle do projeto (versões, backups, schedules, ACL)
  GET  projects/<slug>/versions
  GET  projects/<slug>/versions/events
  GET  projects/<slug>/backups
  GET  projects/<slug>/schedules
  GET  projects/<slug>/history               histórico de execuções de schedule
  GET  projects/<slug>/acl                   grants, API keys (sem segredo), auditoria
  POST projects/<slug>/versions              cria snapshot (metadados + âncora real H/P/W)
  POST projects/<slug>/versions/activate     ativa H/P/W (2FA em ação sensível)
  POST projects/<slug>/versions/rollback     rollback por repoint (2FA)
  POST projects/<slug>/backups/policy        política keepLatestCount/cron
  POST projects/<slug>/backups/retention     aplica retenção idempotente
  POST projects/<slug>/backups/register      registra artefato de backup real (sem credencial)
  POST projects/<slug>/backups/restore-plan  cria restore job (2FA)
  POST projects/<slug>/backups/restore-finish conclui restore job (2FA)
  POST projects/<slug>/backups/drill         registra drill de restore (2FA)
  POST projects/<slug>/schedules             upsert de schedule (host: 2FA + admin)
  POST projects/<slug>/schedules/delete
  POST projects/<slug>/schedules/run         execução dry-run ou real (sandbox systemd; 2FA)
  POST projects/<slug>/acl/grant | revoke    ACL ação×recurso (2FA)
  POST projects/<slug>/apikeys | revoke      API keys escopadas (2FA; segredo mostrado 1×)
  POST projects/<slug>/export                bundle .dokploy cifrado (sem segredos)
  POST projects/<slug>/import                import dry-run/apply (valida path traversal)
  POST backup-destinations                   registra destino (credentials_ref OpenBao)

A UI fica na aba ``?tab=versoes-backup``. Nenhum segredo é logado ou devolvido:
API key só aparece uma vez na resposta de criação; passphrase de bundle nunca é
ecoada nem persistida; ``credentials_ref`` é caminho OpenBao, não credencial.
"""
from __future__ import annotations

import base64
import html as html_mod
import json
import re
import sqlite3
import sys
import urllib.parse
from typing import Any

from cloudiff_p2 import acl, backups, export_import, schedules, versions
from cloudiff_p2.common import connect, now_utc, openbao_configured

PORTAL_TAB = "versoes-backup"
MAX_JSON_BODY = 8 * 1024 * 1024  # bundles .dokploy cifrados podem ser grandes
API_PREFIX_RE = re.compile(
    r"^/cloudiff?/portal/api/p2(?:/projects/([a-z0-9][a-z0-9-]{0,62})(?:/([a-z0-9/_\-]+))?"
    r"|/(overview|backup-destinations|schedules/run-due))$"
)
PORTAL_PATH_RE = re.compile(r"^/(?:cloudiff|cloudif)/portal/?$")
TWO_FACTOR_HINT = (
    "Ação sensível exige 2FA (TOTP/WebAuthn) na sessão. O proxy Authentik precisa "
    "encaminhar o claim amr (X-authentik-jwt) ou o cabeçalho X-authentik-amr."
)
CAPABILITIES: tuple[tuple[str, str, str], ...] = (
    ("version.read", "version.read", "version"),
    ("version.create", "project.write", "version"),
    ("version.promote", "version.promote", "version"),
    ("version.rollback", "version.rollback", "version"),
    ("backup.manage", "backup.manage", "backup"),
    ("backup.create", "backup.create", "backup"),
    ("backup.restore", "backup.restore", "backup"),
    ("schedule.manage", "schedule.manage", "schedule"),
    ("schedule.host", "schedule.host", "schedule"),
    ("acl.read", "acl.read", "acl"),
    ("acl.manage", "acl.manage", "acl"),
    ("apikey.read", "apikey.read", "apikey"),
    ("apikey.create", "apikey.create", "apikey"),
    ("apikey.revoke", "apikey.revoke", "apikey"),
    ("export", "project.read", "project"),
    ("import.apply", "project.manage", "project"),
)


class PortalP2Error(Exception):
    def __init__(self, code: str, message: str, status: int = 400):
        super().__init__(message)
        self.code = code
        self.message = message
        self.status = status


# ---------------------------------------------------------------------------
# HTTP helpers
# ---------------------------------------------------------------------------

def _owner(handler_class):
    return sys.modules.get(handler_class.__module__)


def _send_json(handler, status: int, payload: Any) -> None:
    body = json.dumps(payload, ensure_ascii=False, separators=(",", ":")).encode("utf-8")
    handler.send_response(int(status))
    handler.send_header("Content-Type", "application/json; charset=utf-8")
    handler.send_header("Cache-Control", "no-store")
    handler.send_header("X-Content-Type-Options", "nosniff")
    handler.send_header("Content-Length", str(len(body)))
    handler.end_headers()
    handler.wfile.write(body)


def _send_html(handler, status: int, body: str) -> None:
    data = body.encode("utf-8")
    handler.send_response(int(status))
    handler.send_header("Content-Type", "text/html; charset=utf-8")
    handler.send_header("Cache-Control", "no-store")
    handler.send_header("Content-Length", str(len(data)))
    handler.end_headers()
    handler.wfile.write(data)


def _amr_from_handler(handler) -> list[str]:
    """2FA evidence only from trusted proxy headers (never body/query)."""
    headers = handler.headers
    values: set[str] = set()
    for name in ("X-authentik-amr", "X-Authentik-Amr", "X-CloudIF-AMR", "X-Cloudif-Amr"):
        raw = headers.get(name) or ""
        for token in re.split(r"[,\s|]+", raw):
            if token.strip():
                values.add(token.strip().lower())
    jwt = headers.get("X-authentik-jwt") or headers.get("X-Authentik-Jwt") or ""
    if jwt.count(".") >= 2:
        try:
            part = jwt.split(".")[1]
            part += "=" * (-len(part) % 4)
            claims = json.loads(base64.urlsafe_b64decode(part.encode("ascii")).decode("utf-8", "ignore"))
            amr = claims.get("amr")
            if isinstance(amr, str):
                amr = re.split(r"[,\s|]+", amr)
            if isinstance(amr, (list, tuple)):
                values.update(str(v).strip().lower() for v in amr if str(v).strip())
            acr = claims.get("acr")
            if isinstance(acr, str) and acr.strip():
                values.add(acr.strip().lower())
        except Exception:
            pass
    return sorted(values)


def _runtime_user(acl_module, user) -> dict[str, Any]:
    """Usuário para o mecanismo oficial (inclui flag admin calculada pela ACL)."""
    base = dict(user or {})
    try:
        base["admin"] = bool(base.get("admin") or acl_module.is_global_admin(user))
    except Exception:
        base["admin"] = bool(base.get("admin"))
    return base


def _csrf(owner, user) -> str:
    make = getattr(owner, "_prod_csrf_token", None) if owner else None
    try:
        return str(make(user) or "") if callable(make) else ""
    except Exception:
        return ""


def _csrf_ok(owner, user, provided: str) -> bool:
    equal = getattr(owner, "_prod_csrf_equal", None) if owner else None
    if not callable(equal):
        return False
    return bool(equal(str(provided or ""), _csrf(owner, user)))


def _visible_projects(con, user) -> list[dict[str, Any]]:
    rows = con.execute("SELECT slug,name,owner,tenant,status FROM projects ORDER BY name, slug").fetchall()
    out = []
    for row in rows:
        item = dict(row)
        if acl.is_global_admin(user) or acl.authorize(
            con, user, "project.read", "project", item["slug"],
            project_slug=item["slug"], record=False,
        ).get("allowed"):
            out.append(item)
    return out


def _caps(con, user, slug: str, amr: list[str]) -> dict[str, bool]:
    caps: dict[str, bool] = {}
    for key, action, rtype in CAPABILITIES:
        caps[key] = bool(acl.authorize(
            con, user, action, rtype, slug, project_slug=slug, amr=amr, record=False,
        ).get("allowed"))
    return caps


# ---------------------------------------------------------------------------
# Serialisers (never include config_snapshot blob in lists)
# ---------------------------------------------------------------------------

def _version_row(row) -> dict[str, Any]:
    item = {k: row[k] for k in (
        "id", "project_slug", "version_serial", "version_label", "stage_code", "commit_sha",
        "image", "image_digest", "config_hash", "status", "is_active", "notes", "created_by",
        "created_at", "activated_at",
    ) if k in row.keys()}
    item["is_active"] = bool(item.get("is_active"))
    return item


def _schedule_row(row) -> dict[str, Any]:
    item = dict(row)
    item["enabled"] = bool(item.get("enabled"))
    return item


def _project_bundle(con, user, slug: str, amr: list[str]) -> dict[str, Any]:
    acl.require(con, user, "project.read", "project", slug, project_slug=slug)
    row = con.execute("SELECT slug,name,owner,tenant,status,updated_at FROM projects WHERE slug=?", (slug,)).fetchone()
    if not row:
        raise PortalP2Error("project_not_found", "Projeto não encontrado.", 404)
    caps = _caps(con, user, slug, amr)
    versions_list = [_version_row(r) for r in con.execute(
        "SELECT id,project_slug,version_serial,version_label,stage_code,commit_sha,image,"
        "image_digest,config_hash,status,is_active,notes,created_by,created_at,activated_at "
        "FROM deploy_versions WHERE project_slug=? ORDER BY version_serial DESC LIMIT 200", (slug,),
    ).fetchall()]
    events = []
    for r in con.execute(
        "SELECT created_at,version_serial,version_label,event,actor FROM deploy_version_events "
        "WHERE project_slug=? ORDER BY id DESC LIMIT 30", (slug,),
    ).fetchall():
        events.append(dict(r))

    policy = None
    prow = con.execute("SELECT * FROM backup_policies WHERE project_slug=?", (slug,)).fetchone()
    if prow:
        policy = dict(prow)
        try:
            policy["kinds"] = json.loads(policy.pop("kinds_json") or "[]")
        except Exception:
            policy["kinds"] = []
        policy["enabled"] = bool(policy.get("enabled"))
    artifacts = [dict(r) for r in con.execute(
        "SELECT id,project_slug,kind,destination_id,filename,object_key,size_bytes,sha256,status,"
        "verified,created_by,created_at,pruned_at FROM backup_artifacts WHERE project_slug=? "
        "ORDER BY id DESC LIMIT 100", (slug,),
    ).fetchall()]
    restore_jobs = [dict(r) for r in con.execute(
        "SELECT id,backup_id,project_slug,target,status,requested_by,created_at,started_at,finished_at "
        "FROM restore_jobs WHERE project_slug=? ORDER BY id DESC LIMIT 30", (slug,),
    ).fetchall()]
    drills = [dict(r) for r in con.execute(
        "SELECT id,restore_job_id,backup_id,project_slug,status,result_json,created_at "
        "FROM restore_drills WHERE project_slug=? ORDER BY id DESC LIMIT 20", (slug,),
    ).fetchall()]
    for d in drills:
        try:
            d["result"] = json.loads(d.pop("result_json") or "{}")
        except Exception:
            d["result"] = {}

    schedules_list = [_schedule_row(r) for r in con.execute(
        "SELECT id,project_slug,name,scope,target,cron,timezone,shell,command,enabled,created_by,"
        "created_at,updated_at,last_run_at,next_run_at FROM schedules WHERE project_slug=? "
        "ORDER BY name", (slug,),
    ).fetchall()]
    runs = [dict(r) for r in con.execute(
        "SELECT r.id,r.schedule_id,s.name,r.started_at,r.finished_at,r.status,r.exit_code,"
        "r.output_excerpt,r.triggered_by FROM schedule_runs r JOIN schedules s ON s.id=r.schedule_id "
        "WHERE s.project_slug=? ORDER BY r.id DESC LIMIT 40", (slug,),
    ).fetchall()]

    grants = []
    api_keys = []
    audit = []
    if caps.get("acl.read"):
        for g in con.execute("SELECT * FROM acl_grants ORDER BY id DESC LIMIT 200").fetchall():
            item = dict(g)
            try:
                item["actions"] = json.loads(item.pop("actions_json") or "[]")
            except Exception:
                item["actions"] = []
            grants.append(item)
        audit = [dict(r) for r in con.execute(
            "SELECT ts,subject,action,resource_type,resource_id,allowed,reason FROM acl_audit "
            "ORDER BY id DESC LIMIT 40",
        ).fetchall()]
    if caps.get("apikey.read"):
        api_keys = acl.list_api_keys(con)
        if not acl.is_global_admin(user):
            # metadados (sem segredo) só das chaves do próprio projeto
            api_keys = [k for k in api_keys if str(k.get("project_scope") or "") in ("*", slug)]

    return {
        "ok": True,
        "project": dict(row),
        "csrfToken": "",
        "capabilities": caps,
        "twoFactor": bool(amr),
        "twoFactorHint": "" if amr else TWO_FACTOR_HINT,
        "versions": versions_list,
        "versionEvents": events,
        "backups": {
            "destinations": backups.list_destinations(con),
            "policy": policy,
            "artifacts": artifacts,
            "restoreJobs": restore_jobs,
            "drills": drills,
        },
        "schedules": schedules_list,
        "scheduleRuns": runs,
        "acl": {"grants": grants, "apiKeys": api_keys, "audit": audit},
        "secretValuesIncluded": False,
    }


# ---------------------------------------------------------------------------
# GET handlers
# ---------------------------------------------------------------------------

def _handle_get(con, handler, owner, user, amr, slug: str | None, op: str) -> tuple[int, Any]:
    if slug is None:
        if op == "overview":
            projects = _visible_projects(con, user)
            summary = []
            for p in projects:
                s = p["slug"]
                summary.append({
                    **p,
                    "versions": con.execute("SELECT COUNT(*) FROM deploy_versions WHERE project_slug=?", (s,)).fetchone()[0],
                    "activeVersions": con.execute("SELECT COUNT(*) FROM deploy_versions WHERE project_slug=? AND is_active=1", (s,)).fetchone()[0],
                    "artifacts": con.execute("SELECT COUNT(*) FROM backup_artifacts WHERE project_slug=? AND status='ok'", (s,)).fetchone()[0],
                    "schedules": con.execute("SELECT COUNT(*) FROM schedules WHERE project_slug=? AND enabled=1", (s,)).fetchone()[0],
                    "pendingRestores": con.execute("SELECT COUNT(*) FROM restore_jobs WHERE project_slug=? AND status IN ('queued','running')", (s,)).fetchone()[0],
                })
            return 200, {
                "ok": True, "projects": summary, "csrfToken": _csrf(owner, user),
                "isAdmin": acl.is_global_admin(user),
                "capabilities": {
                    "destination.manage": bool(acl.authorize(con, user, "backup.manage", "backup", "*", record=False).get("allowed")),
                },
                "openbaoConfigured": openbao_configured(),
                "twoFactor": bool(amr),
                "secretValuesIncluded": False,
            }
        if op == "backup-destinations":
            acl.require(con, user, "backup.manage", "backup", "*")
            return 200, {"ok": True, "destinations": backups.list_destinations(con), "secretValuesIncluded": False}
        if op == "schedules/run-due":
            acl.require(con, user, "schedule.manage", "schedule", "*")
            return 200, {"ok": True, "due": schedules.due_schedules(con), "secretValuesIncluded": False}
        raise PortalP2Error("unknown_route", "Rota P2 desconhecida.", 404)

    if op in ("", "overview"):
        return 200, _project_bundle(con, user, slug, amr)
    if op == "versions":
        acl.require(con, user, "version.read", "version", slug, project_slug=slug)
        return 200, {"ok": True, "versions": [_version_row(r) for r in con.execute(
            "SELECT id,project_slug,version_serial,version_label,stage_code,commit_sha,image,"
            "image_digest,config_hash,status,is_active,notes,created_by,created_at,activated_at "
            "FROM deploy_versions WHERE project_slug=? ORDER BY version_serial DESC LIMIT 200", (slug,),
        ).fetchall()], "secretValuesIncluded": False}
    if op == "versions/events":
        acl.require(con, user, "version.read", "version", slug, project_slug=slug)
        events = []
        for r in con.execute(
            "SELECT created_at,version_serial,version_label,event,actor,detail_json "
            "FROM deploy_version_events WHERE project_slug=? ORDER BY id DESC LIMIT 100", (slug,),
        ).fetchall():
            item = dict(r)
            try:
                item["detail"] = json.loads(item.pop("detail_json") or "{}")
            except Exception:
                item["detail"] = {}
            events.append(item)
        return 200, {"ok": True, "events": events, "secretValuesIncluded": False}
    if op == "backups":
        acl.require(con, user, "backup.read", "backup", slug, project_slug=slug)
        return 200, {"ok": True, "backups": {
            "destinations": backups.list_destinations(con),
            "policy": backups.get_policy(con, slug),
            "artifacts": backups.list_backups(con, slug, include_pruned=True),
        }, "secretValuesIncluded": False}
    if op == "schedules":
        acl.require(con, user, "schedule.read", "schedule", slug, project_slug=slug)
        return 200, {"ok": True, "schedules": [_schedule_row(r) for r in con.execute(
            "SELECT * FROM schedules WHERE project_slug=? ORDER BY name", (slug,),
        ).fetchall()], "secretValuesIncluded": False}
    if op == "history":
        acl.require(con, user, "schedule.read", "schedule", slug, project_slug=slug)
        return 200, {"ok": True, "runs": [dict(r) for r in con.execute(
            "SELECT r.*, s.name FROM schedule_runs r JOIN schedules s ON s.id=r.schedule_id "
            "WHERE s.project_slug=? ORDER BY r.id DESC LIMIT 100", (slug,),
        ).fetchall()], "secretValuesIncluded": False}
    if op == "acl":
        acl.require(con, user, "acl.read", "acl", slug, project_slug=slug)
        grants = []
        for g in con.execute("SELECT * FROM acl_grants ORDER BY id DESC LIMIT 200").fetchall():
            item = dict(g)
            try:
                item["actions"] = json.loads(item.pop("actions_json") or "[]")
            except Exception:
                item["actions"] = []
            grants.append(item)
        audit = [dict(r) for r in con.execute(
            "SELECT ts,subject,action,resource_type,resource_id,allowed,reason FROM acl_audit "
            "ORDER BY id DESC LIMIT 100",
        ).fetchall()]
        return 200, {"ok": True, "grants": grants,
                     "apiKeys": acl.list_api_keys(con), "audit": audit,
                     "secretValuesIncluded": False}
    raise PortalP2Error("unknown_route", f"Operação GET desconhecida: {op}", 404)


# ---------------------------------------------------------------------------
# POST handlers
# ---------------------------------------------------------------------------

def _decode_bundle(envelope: Any) -> dict[str, Any]:
    if isinstance(envelope, str):
        try:
            return json.loads(envelope)
        except json.JSONDecodeError:
            raise PortalP2Error("invalid_envelope", "Envelope .dokploy não é JSON válido.", 400)
    if isinstance(envelope, dict):
        return envelope
    raise PortalP2Error("invalid_envelope", "Envelope .dokploy inválido.", 400)


def _handle_post(con, handler, owner, user, amr, slug: str | None, op: str, payload: dict[str, Any]) -> tuple[int, Any]:
    username = str(user.get("username") or "")[:120]

    if slug is None:
        if op == "backup-destinations":
            acl.require(con, user, "backup.manage", "backup", "*", amr=amr)
            from cloudiff_p2.common import SECRET_KEY_RE
            for key in payload:
                name = str(key).strip().lower()
                if name == "credentials_ref":
                    continue
                if name in backups.FORBIDDEN_CRED_FIELDS or SECRET_KEY_RE.search(str(key)):
                    raise PortalP2Error(
                        "credentials_inline_forbidden",
                        "Credenciais não podem ser gravadas no banco; use credentials_ref (OpenBao).", 400,
                    )
            ref = str(payload.get("credentials_ref") or "")
            if not ref:
                raise PortalP2Error("invalid_credentials_ref", "credentials_ref (caminho OpenBao) é obrigatório.", 400)
            result = backups.register_destination(
                con, name=str(payload.get("name") or "").strip(),
                kind=str(payload.get("kind") or "s3").strip() or "s3",
                endpoint=str(payload.get("endpoint") or ""), bucket=str(payload.get("bucket") or ""),
                region=str(payload.get("region") or ""), prefix=str(payload.get("prefix") or ""),
                credentials_ref=ref, created_by=username,
                enabled=bool(payload.get("enabled", True)),
            )
            return 200, {**result, "secretValuesIncluded": False}
        raise PortalP2Error("unknown_route", "Rota P2 POST desconhecida.", 404)

    # ---- versions ---------------------------------------------------------
    if op == "versions":
        acl.require(con, user, "project.write", "project", slug, project_slug=slug)
        activate = bool(payload.get("activate"))
        if activate:
            acl.require(con, user, "version.promote", "version", slug, project_slug=slug, amr=amr)
        raw_config = payload.get("config") if isinstance(payload.get("config"), dict) else {}
        if len(json.dumps(raw_config, ensure_ascii=False)) > 262144:
            raise PortalP2Error("config_too_large", "config excede 256 KiB.", 413)
        result = versions.create_version(
            con, slug, str(payload.get("stage") or ""),
            commit_sha=str(payload.get("commit_sha") or payload.get("commit") or ""),
            image=str(payload.get("image") or ""), image_digest=str(payload.get("image_digest") or payload.get("digest") or ""),
            raw_config=raw_config, actor=username, notes=str(payload.get("notes") or "")[:500],
            openbao_ref=str(payload.get("openbao_ref") or payload.get("openbaoRef") or ""),
            activate=activate, amr=amr, runtime_user=_runtime_user(acl, user),
        )
        return 200, {**result, "secretValuesIncluded": False}
    if op == "versions/activate":
        dry_run = bool(payload.get("dry_run") is True or payload.get("dry_run") in (1, "1", "true", "True"))
        if dry_run:
            # dry-run é somente leitura; não exige 2FA, mas exige ver a versão
            acl.require(con, user, "version.read", "version", slug, project_slug=slug)
        else:
            acl.require(con, user, "version.promote", "version", slug, project_slug=slug, amr=amr)
        result = versions.activate_version(
            con, slug, str(payload.get("stage") or ""), int(payload.get("serial") or 0),
            username, amr=amr, dry_run=dry_run, runtime_user=_runtime_user(acl, user),
        )
        return 200, {**result, "secretValuesIncluded": False}
    if op == "versions/rollback":
        dry_run = bool(payload.get("dry_run") is True or payload.get("dry_run") in (1, "1", "true", "True"))
        if dry_run:
            acl.require(con, user, "version.read", "version", slug, project_slug=slug)
        else:
            acl.require(con, user, "version.rollback", "version", slug, project_slug=slug, amr=amr)
        to_serial = payload.get("to")
        result = versions.rollback(
            con, slug, str(payload.get("stage") or ""), username,
            to_serial=int(to_serial) if str(to_serial or "").strip() else None, amr=amr,
            dry_run=dry_run, runtime_user=_runtime_user(acl, user),
        )
        return 200, {**result, "secretValuesIncluded": False}

    # ---- backups ----------------------------------------------------------
    if op == "backups/policy":
        acl.require(con, user, "backup.manage", "backup", slug, project_slug=slug)
        kinds = payload.get("kinds")
        if isinstance(kinds, str):
            kinds = [k.strip() for k in kinds.split(",") if k.strip()]
        dest = payload.get("destination_id")
        result = backups.set_policy(
            con, slug, enabled=bool(payload.get("enabled", True)),
            cron=str(payload.get("cron") or "0 3 * * *"), timezone=str(payload.get("timezone") or "UTC"),
            keep_latest_count=int(payload.get("keep_latest_count") or payload.get("keep") or 7),
            kinds=kinds if isinstance(kinds, list) and kinds else ["database"],
            destination_id=int(dest) if str(dest or "").strip() else None,
            prefix=str(payload.get("prefix") or ""), updated_by=username,
        )
        return 200, {**result, "secretValuesIncluded": False}
    if op == "backups/retention":
        acl.require(con, user, "backup.manage", "backup", slug, project_slug=slug)
        keep = payload.get("keep_latest_count")
        result = backups.apply_retention(
            con, slug, kind=str(payload.get("kind") or "") or None,
            keep_latest_count=int(keep) if str(keep or "").strip() else None,
        )
        return 200, {**result, "secretValuesIncluded": False}
    if op == "backups/register":
        acl.require(con, user, "backup.create", "backup", slug, project_slug=slug)
        dest = payload.get("destination_id")
        result = backups.record_backup(
            con, slug, kind=str(payload.get("kind") or "database"),
            filename=str(payload.get("filename") or ""), size_bytes=int(payload.get("size_bytes") or 0),
            sha256=str(payload.get("sha256") or ""),
            destination_id=int(dest) if str(dest or "").strip() else None,
            object_key=str(payload.get("object_key") or ""), created_by=username,
            meta=payload.get("meta") if isinstance(payload.get("meta"), dict) else None,
        )
        return 200, {**result, "secretValuesIncluded": False}
    if op == "backups/restore-plan":
        acl.require(con, user, "backup.restore", "backup", slug, project_slug=slug, amr=amr)
        result = backups.plan_restore(
            con, int(payload.get("backup_id") or 0), target=str(payload.get("target") or ""),
            requested_by=username, verify_credentials=openbao_configured(),
        )
        return 200, {**result, "secretValuesIncluded": False}
    if op == "backups/restore-finish":
        acl.require(con, user, "backup.restore", "backup", slug, project_slug=slug, amr=amr)
        job_id = int(payload.get("job_id") or payload.get("restore_job_id") or 0)
        row = con.execute("SELECT project_slug FROM restore_jobs WHERE id=?", (job_id,)).fetchone()
        if not row or row[0] != slug:
            raise PortalP2Error("restore_job_not_found", "restore job não pertence ao projeto.", 404)
        result = backups.finish_restore(
            con, job_id, status=str(payload.get("status") or ""),
            result=payload.get("result") if isinstance(payload.get("result"), dict) else None,
        )
        return 200, {**result, "secretValuesIncluded": False}
    if op == "backups/drill":
        acl.require(con, user, "backup.restore", "backup", slug, project_slug=slug, amr=amr)
        result = backups.record_restore_drill(
            con, backup_id=int(payload.get("backup_id") or 0) or None,
            restore_job_id=int(payload.get("restore_job_id") or 0) or None,
            project_slug=slug, status=str(payload.get("status") or "verified"),
            result=payload.get("result") if isinstance(payload.get("result"), dict) else None,
        )
        return 200, {**result, "secretValuesIncluded": False}

    # ---- schedules --------------------------------------------------------
    if op == "schedules":
        acl.require(con, user, "schedule.manage", "schedule", slug, project_slug=slug)
        scope = str(payload.get("scope") or "project").strip().lower()
        if scope == "host":
            acl.require(con, user, "schedule.host", "schedule", slug, project_slug=slug, amr=amr)
        spec = {
            "project_slug": slug, "name": str(payload.get("name") or "").strip(),
            "scope": scope, "target": str(payload.get("target") or ""),
            "cron": str(payload.get("cron") or ""), "timezone": str(payload.get("timezone") or "UTC"),
            "shell": str(payload.get("shell") or "sh"), "command": str(payload.get("command") or ""),
            "enabled": bool(payload.get("enabled", True)),
        }
        result = schedules.upsert_schedule(con, spec, actor=username, is_admin=acl.is_global_admin(user))
        return 200, {**result, "secretValuesIncluded": False}
    if op == "schedules/delete":
        acl.require(con, user, "schedule.manage", "schedule", slug, project_slug=slug)
        result = schedules.delete_schedule(con, slug, str(payload.get("name") or ""))
        return 200, {**result, "secretValuesIncluded": False}
    if op == "schedules/run":
        acl.require(con, user, "schedule.manage", "schedule", slug, project_slug=slug)
        apply = bool(payload.get("apply"))
        name = str(payload.get("name") or "").strip()
        executor = None
        if apply:
            if not acl.two_factor_satisfied(con, username, amr):
                raise PortalP2Error("two_factor_required", TWO_FACTOR_HINT, 403)
            from cloudiff_p2.executor import sandbox_executor
            executor = sandbox_executor
        result = schedules.run_schedule_now(
            con, slug, name, executor=executor, apply=apply, actor=username,
            is_admin=acl.is_global_admin(user),
        )
        return 200, {**result, "secretValuesIncluded": False}

    # ---- ACL / API keys ---------------------------------------------------
    if op == "acl/grant":
        acl.require(con, user, "acl.manage", "acl", slug, project_slug=slug, amr=amr)
        actions = payload.get("actions")
        if isinstance(actions, str):
            actions = [a.strip() for a in actions.split(",") if a.strip()]
        if not isinstance(actions, list) or not actions:
            raise PortalP2Error("invalid_actions", "Informe ações (lista ou separadas por vírgula).", 400)
        result = acl.grant(
            con, subject_type=str(payload.get("subject_type") or "user"),
            subject=str(payload.get("subject") or "").strip(),
            resource_type=str(payload.get("resource_type") or "project"),
            resource_id=str(payload.get("resource_id") or slug),
            actions=actions, role=str(payload.get("role") or ""), created_by=username,
        )
        return 200, {**result, "secretValuesIncluded": False}
    if op == "acl/revoke":
        acl.require(con, user, "acl.manage", "acl", slug, project_slug=slug, amr=amr)
        result = acl.revoke_grant(
            con, subject_type=str(payload.get("subject_type") or "user"),
            subject=str(payload.get("subject") or "").strip(),
            resource_type=str(payload.get("resource_type") or "project"),
            resource_id=str(payload.get("resource_id") or slug),
        )
        return 200, {**result, "secretValuesIncluded": False}
    if op == "apikeys":
        acl.require(con, user, "apikey.create", "apikey", slug, project_slug=slug, amr=amr)
        scopes = payload.get("scopes")
        if isinstance(scopes, str):
            scopes = [s.strip() for s in scopes.split(",") if s.strip()]
        if not isinstance(scopes, list) or not scopes:
            raise PortalP2Error("invalid_scopes", "Informe ao menos um escopo.", 400)
        ps = str(payload.get("project_scope") or slug).strip()
        if ps not in (slug, "*") or (ps == "*" and not acl.is_global_admin(user)):
            ps = slug
        ttl = payload.get("ttl_days")
        expires_at = None
        if str(ttl or "").strip():
            days = max(1, min(365, int(ttl)))
            import datetime as _dt
            expires_at = (_dt.datetime.now(_dt.timezone.utc) + _dt.timedelta(days=days)).replace(
                microsecond=0).isoformat().replace("+00:00", "Z")
        result = acl.create_api_key(
            con, name=str(payload.get("name") or "").strip(), owner=username, scopes=scopes,
            project_scope=ps, expires_at=expires_at,
            two_factor_attested=bool(payload.get("two_factor_attested", True)), actor=username,
        )
        return 200, {**result, "secretValuesIncluded": False,
                     "warning": "guarde o secret agora; só o sha256 fica no banco"}
    if op == "apikeys/revoke":
        acl.require(con, user, "apikey.revoke", "apikey", slug, project_slug=slug, amr=amr)
        key_id = str(payload.get("key_id") or "").strip()
        row = con.execute("SELECT * FROM api_keys WHERE key_id=?", (key_id,)).fetchone()
        if not row:
            raise PortalP2Error("api_key_not_found", "API key não encontrada.", 404)
        if not acl.is_global_admin(user) and str(row["project_scope"]) not in ("*", slug):
            raise PortalP2Error("forbidden", "API key pertence a outro projeto.", 403)
        result = acl.revoke_api_key(con, key_id, actor=username)
        return 200, {**result, "secretValuesIncluded": False}

    # ---- export / import --------------------------------------------------
    if op == "export":
        acl.require(con, user, "project.read", "project", slug, project_slug=slug)
        passphrase = str(payload.get("passphrase") or "")
        if len(passphrase) < export_import.MIN_PASSPHRASE:
            raise PortalP2Error("passphrase_too_short",
                                f"Passphrase deve ter ao menos {export_import.MIN_PASSPHRASE} caracteres.", 400)
        fmt = str(payload.get("format") or export_import.EXPORT_FORMAT)
        if fmt not in export_import.ACCEPTED_FORMATS:
            raise PortalP2Error("invalid_format", "Formato de bundle não suportado.", 400)
        result = export_import.export_bundle(
            con, slug, passphrase, exported_by=username, format_name=fmt,
        )
        return 200, {**result, "secretValuesIncluded": False}
    if op == "import":
        acl.require(con, user, "project.write", "project", slug, project_slug=slug)
        apply = bool(payload.get("apply"))
        if apply:
            acl.require(con, user, "project.manage", "project", slug, project_slug=slug)
            exists = con.execute("SELECT 1 FROM projects WHERE slug=?", (slug,)).fetchone()
            if not exists and not acl.is_global_admin(user):
                raise PortalP2Error("forbidden", "Importar projeto novo exige administrador global.", 403)
        envelope = _decode_bundle(payload.get("envelope"))
        passphrase = str(payload.get("passphrase") or "")
        if len(passphrase) < export_import.MIN_PASSPHRASE:
            raise PortalP2Error("passphrase_too_short",
                                f"Passphrase deve ter ao menos {export_import.MIN_PASSPHRASE} caracteres.", 400)
        try:
            bundle, _meta = export_import.decrypt_bundle(envelope, passphrase)
        except export_import.ExportError as exc:
            raise PortalP2Error(exc.code, exc.message, exc.status if getattr(exc, "status", 0) else 400)
        bundle_slug = str((bundle.get("project") or {}).get("slug") or "").strip()
        if bundle_slug != slug:
            raise PortalP2Error("bundle_project_mismatch",
                                "O bundle pertence a outro projeto; importe pela rota do projeto correto.", 400)
        export_import.validate_bundle(bundle)
        if apply and not acl.is_global_admin(user):
            for sch in (bundle.get("artifacts") or {}).get("schedules") or []:
                if str(sch.get("scope") or "project").strip().lower() == "host":
                    raise PortalP2Error("host_schedule_forbidden",
                                        "Schedule de nível host em bundle exige administrador global.", 403)
        result = export_import.import_bundle(
            con, envelope, passphrase, actor=username, dry_run=not apply,
        )
        return 200, {**result, "secretValuesIncluded": False}

    raise PortalP2Error("unknown_route", f"Operação POST desconhecida: {op}", 404)


# ---------------------------------------------------------------------------
# Request entry point
# ---------------------------------------------------------------------------

def _read_json(handler, owner, user):
    length_raw = handler.headers.get("Content-Length", "0") or "0"
    try:
        length = int(length_raw)
    except ValueError:
        raise PortalP2Error("invalid_length", "Content-Length inválido.", 400)
    if length < 0 or length > MAX_JSON_BODY:
        raise PortalP2Error("payload_too_large", "Corpo da requisição excede o limite.", 413)
    if "application/json" not in (handler.headers.get("Content-Type") or "").lower():
        raise PortalP2Error("json_required", "Use Content-Type application/json.", 415)
    try:
        payload = json.loads(handler.rfile.read(length) or b"{}")
    except json.JSONDecodeError:
        raise PortalP2Error("invalid_json", "O corpo JSON é inválido.", 400)
    if not isinstance(payload, dict):
        raise PortalP2Error("invalid_json_object", "O corpo JSON precisa ser um objeto.", 400)
    provided = str(handler.headers.get("X-CSRF-Token") or payload.pop("csrfToken", payload.pop("csrf_token", "")))
    if not _csrf_ok(owner, user, provided):
        raise PortalP2Error("invalid_csrf", "Token CSRF inválido ou ausente.", 403)
    return payload


def handle_request(handler, method: str, handler_class) -> bool:
    parsed = urllib.parse.urlparse(handler.path)
    path = parsed.path.rstrip("/") or "/"
    query = urllib.parse.parse_qs(parsed.query)
    owner = _owner(handler_class)
    if owner is None:
        return False

    # UI tab (HTML)
    if method == "GET" and PORTAL_PATH_RE.match(path) and (query.get("tab") or [""])[0].strip() == PORTAL_TAB:
        user = handler.user()
        try:
            con = connect()
            try:
                projects = _visible_projects(con, user)
            finally:
                con.close()
            body = render_page(user, _csrf(owner, user), projects)
            page = getattr(owner, "page", None)
            doc = page(user, PORTAL_TAB, body) if callable(page) else body
            _send_html(handler, 200, doc)
        except Exception as exc:
            print(f"cloudif_p2_portal_page_failed type={type(exc).__name__}", flush=True)
            _send_html(handler, 503, "<!doctype html><meta charset=utf-8><h1>Área P2 temporariamente indisponível</h1>")
        return True

    match = API_PREFIX_RE.match(path)
    if not match:
        return False
    slug, op, global_op = match.group(1), match.group(2) or "", match.group(3) or ""
    if slug is None:
        slug, op = None, global_op
    user = handler.user()
    amr = _amr_from_handler(handler)
    con = None
    try:
        con = connect()
        from cloudiff_p2.schema import SCHEMA_VERSION, ensure_schema
        try:
            row = con.execute("SELECT value FROM p2_meta WHERE key='schema_version'").fetchone()
        except sqlite3.Error:
            row = None
        if not row or str(row[0]) != SCHEMA_VERSION:
            ensure_schema(con)
        if method == "GET":
            status, payload = _handle_get(con, handler, owner, user, amr, slug, op)
        elif method == "POST":
            payload_in = _read_json(handler, owner, user)
            status, payload = _handle_post(con, handler, owner, user, amr, slug, op, payload_in)
        else:
            return False
        if isinstance(payload, dict) and payload.get("ok") is not False:
            payload = {**payload, "secretValuesIncluded": False}
        _send_json(handler, status, payload)
        return True
    except PortalP2Error as exc:
        _send_json(handler, exc.status, {"ok": False, "error": {"code": exc.code, "message": exc.message},
                                        "secretValuesIncluded": False})
        return True
    except acl.AclError as exc:
        _send_json(handler, exc.status, {"ok": False, "error": {"code": exc.code, "message": exc.message},
                                        "secretValuesIncluded": False})
        return True
    except (versions.VersionError, backups.BackupError, schedules.ScheduleError, export_import.ExportError) as exc:
        status = getattr(exc, "status", 400) or 400
        _send_json(handler, status, {"ok": False, "error": {"code": getattr(exc, "code", "error"),
                                                            "message": str(exc)[:400]},
                                    "secretValuesIncluded": False})
        return True
    except sqlite3.IntegrityError as exc:
        _send_json(handler, 409, {"ok": False, "error": {"code": "conflict", "message": "Registro conflitante."},
                                  "secretValuesIncluded": False})
        return True
    except Exception as exc:
        print(f"cloudif_p2_portal_api_failed method={method} op={op} type={type(exc).__name__}", flush=True)
        _send_json(handler, 503, {"ok": False, "error": {"code": "p2_api_unavailable",
                                                        "message": "A API P2 está temporariamente indisponível.",
                                                        "detail": type(exc).__name__},
                                  "secretValuesIncluded": False})
        return True
    finally:
        try:
            if con is not None:
                con.close()
        except Exception:
            pass


# ---------------------------------------------------------------------------
# UI (server-rendered shell + JS client)
# ---------------------------------------------------------------------------

def render_page(user, csrf_token: str, projects: list[dict[str, Any]]) -> str:
    esc = html_mod.escape
    csrf = esc(str(csrf_token or ""), quote=True)
    opts = "".join(
        f'<option value="{esc(p["slug"], quote=True)}">{esc(p["name"] or p["slug"])} · {esc(p["slug"])}</option>'
        for p in projects
    )
    tabs = (
        '<div class="project-tabs" role="tablist">'
        '<button type="button" class="btn p2-tab active" data-p2-tab="versions">Versões</button>'
        '<button type="button" class="btn light p2-tab" data-p2-tab="backups">Backups</button>'
        '<button type="button" class="btn light p2-tab" data-p2-tab="schedules">Schedules</button>'
        '<button type="button" class="btn light p2-tab" data-p2-tab="acl">ACL e API keys</button>'
        '<button type="button" class="btn light p2-tab" data-p2-tab="bundle">Export / Import</button>'
        '</div>'
    )
    empty = "" if projects else (
        '<div class="card"><h2>Versões, backups e schedules</h2>'
        '<p class="pill muted">Nenhum projeto visível para este usuário.</p></div>'
    )
    return f"""
<section class="card" id="cloudif-p2-app" data-csrf="{csrf}">
  <div class="section-title"><div><h2>Versões, backups, schedules e ACL</h2>
  <p class="small">P2/P3 da plataforma: snapshots sem segredos, rollback H/P por repoint, retenção de backups, restore/drill, schedules em sandbox systemd, API keys escopadas e bundle <code>.dokploy</code>. Ações sensíveis exigem 2FA na sessão.</p></div>
  <span class="pill">P2/P3</span></div>
  {empty}
  <div id="p2-project-bar" class="project-toolbar" {'hidden' if not projects else ''}>
    <label class="project-filter"><span>Projeto</span>
      <select id="p2-project" name="p2-project"><option value="">Selecione…</option>{opts}</select>
    </label>
    <button class="btn light" type="button" id="p2-reload">Atualizar</button>
    <span id="p2-status" class="small"></span>
  </div>
  {tabs if projects else ''}
  <div id="p2-twofactor" class="pill warn" hidden></div>
  <pre id="p2-secret" class="box" hidden style="white-space:pre-wrap"></pre>
  <div id="p2-panel-versions" class="p2-panel"></div>
  <div id="p2-panel-backups" class="p2-panel" hidden></div>
  <div id="p2-panel-schedules" class="p2-panel" hidden></div>
  <div id="p2-panel-acl" class="p2-panel" hidden></div>
  <div id="p2-panel-bundle" class="p2-panel" hidden></div>
</section>
<style>
#cloudif-p2-app .p2-grid{{display:grid;gap:14px}}
#cloudif-p2-app .p2-row{{display:flex;flex-wrap:wrap;gap:8px;align-items:center;margin:8px 0}}
#cloudif-p2-app table{{width:100%;border-collapse:collapse}}
#cloudif-p2-app th,#cloudif-p2-app td{{padding:6px 8px;border-bottom:1px solid var(--c-border,#dce3ed);text-align:left;font-size:.86rem}}
#cloudif-p2-app input,#cloudif-p2-app select,#cloudif-p2-app textarea{{padding:7px 9px;border:1px solid var(--c-border,#c7d2e0);border-radius:8px;font:inherit}}
#cloudif-p2-app textarea{{width:100%;min-height:110px;font-family:monospace}}
#cloudif-p2-app .p2-code{{font-family:monospace;font-size:.8rem;background:#f1f5f9;padding:2px 5px;border-radius:5px}}
#cloudif-p2-app .p2-section{{margin-top:14px;padding-top:12px;border-top:1px solid var(--c-border,#dce3ed)}}
</style>
<script>
(() => {{
  const app=document.getElementById('cloudif-p2-app'); if(!app) return;
  const esc=v=>String(v??'').replace(/[&<>"']/g,c=>({{'&':'&amp;','<':'&lt;','>':'&gt;','"':'&quot;',"'":'&#39;'}}[c]));
  const base='/cloudiff/portal/api/p2';
  const state={{slug:'',data:null,csrf:app.dataset.csrf||'',tab:'versions'}};
  const $=id=>document.getElementById(id);
  const status=(msg,bad)=>{{const el=$('p2-status');el.textContent=msg||'';el.className='small '+(bad?'bad':'ok');}};
  async function api(method,path,body){{
    const headers={{'Accept':'application/json'}};
    if(body!==undefined){{headers['Content-Type']='application/json';headers['X-CSRF-Token']=state.csrf;}}
    const r=await fetch(base+path,{{method,credentials:'same-origin',headers,body:body!==undefined?JSON.stringify(body):undefined}});
    const text=await r.text(); let d={{}};
    try{{d=JSON.parse(text)}}catch(_e){{throw new Error('Resposta inválida do servidor (HTTP '+r.status+')');}}
    if(!r.ok||!d.ok){{const e=d.error||{{}};throw new Error(e.message||e.code||d.message||('HTTP '+r.status));}}
    return d;
  }}
  function showSecret(text){{
    const el=$('p2-secret'); if(!text){{el.hidden=true;el.textContent='';return;}}
    el.hidden=false; el.textContent=text;
  }}
  function pill(v,ok){{return `<span class="pill ${{ok?'ok':'muted'}}">${{esc(v)}}</span>`;}}
  function opts(list,cur){{return list.map(x=>`<option value="${{esc(x)}}" ${{String(x)===String(cur)?'selected':''}}>${{esc(x)}}</option>`).join('');}}

  async function load(){{
    const slug=$('p2-project').value; if(!slug){{status('Selecione um projeto.',true);return;}}
    status('Carregando…');
    try{{
      const d=await api('GET','/projects/'+encodeURIComponent(slug));
      state.slug=slug; state.data=d;
      if(d.csrfToken) state.csrf=d.csrfToken;
      const tf=$('p2-twofactor');
      if(d.twoFactor){{tf.hidden=true;}}else{{tf.hidden=false;tf.className='pill warn';tf.textContent=d.twoFactorHint||'2FA ausente na sessão.';}}
      renderAll(); status('Atualizado.');
    }}catch(e){{status('Falha: '+e.message,true);}}
  }}

  function renderAll(){{renderVersions();renderBackups();renderSchedules();renderAcl();renderBundle();}}
  function section(title,body){{return `<div class="p2-section"><h3>${{esc(title)}}</h3>${{body}}</div>`;}}

  function renderVersions(){{
    const d=state.data, caps=d.capabilities||{{}}, rows=d.versions||[];
    const stages=['H','P','W'];
    let html=`<div class="p2-grid">`;
    html+=section('Versões registradas', `<div class="table-scroll"><table>
      <tr><th>#</th><th>Estágio</th><th>Commit</th><th>Imagem</th><th>Hash</th><th>Status</th><th>Ativo</th><th>Criada</th><th></th></tr>
      ${{rows.map(v=>`<tr><td><b>${{esc(v.version_label)}}</b></td><td>${{esc(v.stage_code)}}</td><td><code>${{esc((v.commit_sha||'').slice(0,12))}}</code></td>
      <td>${{esc(v.image||'—')}}</td><td><code>${{esc((v.config_hash||'').slice(0,12))}}</code></td><td>${{esc(v.status)}}</td>
      <td>${{v.is_active?'<span class="pill ok">ativa</span>':'<span class="pill muted">—</span>'}}</td><td>${{esc(v.created_at||'')}} · ${{esc(v.created_by||'')}}</td>
      <td>${{v.is_active?'':`<button class="btn light" data-p2-activate="${{esc(v.stage_code)}}:${{esc(v.version_serial)}}" ${{caps['version.promote']?'':'disabled title="sem permissão"'}}>Ativar</button>`}}</td></tr>`).join('')||'<tr><td colspan="9">Nenhuma versão registrada ainda.</td></tr>'}}
    </table></div>
    <div class="p2-row"><select id="p2-rb-stage">${{opts(stages,'H')}}</select>
      <button class="btn" id="p2-rollback" ${{caps['version.rollback']?'':'disabled'}}>Rollback para versão anterior</button>
      <span class="small">H/P: repoint sem rebuild; W marca rebuild_required. Exige 2FA.</span></div>`);
    if(caps['version.create']){{
      html+=section('Nova versão (snapshot sem segredos)',
      `<div class="p2-row"><select id="p2-v-stage">${{opts(stages,'H')}}</select>
        <input id="p2-v-commit" placeholder="commit sha (7-64 hex)" size="24">
        <input id="p2-v-image" placeholder="imagem (registry/...:tag)" size="30">
        <input id="p2-v-digest" placeholder="sha256:... (opcional)" size="40"></div>
       <div class="p2-row"><input id="p2-v-notes" placeholder="notas" size="50">
        <label><input type="checkbox" id="p2-v-activate"> ativar após criar (2FA)</label></div>
       <textarea id="p2-v-config" placeholder="configuração JSON opcional (segredos viram $ref/env)">{{}}</textarea>
       <div class="p2-row"><button class="btn" id="p2-v-create">Registrar versão</button></div>`);
    }}
    html+=section('Eventos recentes', (d.versionEvents||[]).map(e=>`<div class="small"><code>${{esc(e.created_at)}}</code> · <b>${{esc(e.event)}}</b> · v${{esc(e.version_serial)}} · ${{esc(e.actor)}}</div>`).join('')||'<div class="small">Sem eventos.</div>');
    html+=`</div>`; $('p2-panel-versions').innerHTML=html;
    const create=$('p2-v-create'); if(create)create.onclick=async()=>{{
      try{{
        let cfg={{}}; const t=$('p2-v-config').value.trim(); if(t){{try{{cfg=JSON.parse(t)}}catch(_e){{throw new Error('config JSON inválido');}}}}
        const body={{stage:$('p2-v-stage').value,commit_sha:$('p2-v-commit').value.trim(),image:$('p2-v-image').value.trim(),image_digest:$('p2-v-digest').value.trim(),notes:$('p2-v-notes').value.trim(),config:cfg,activate:$('p2-v-activate').checked}};
        await api('POST','/projects/'+encodeURIComponent(state.slug)+'/versions',body); status('Versão registrada.'); await load();
      }}catch(e){{status(e.message,true);}}
    }};
    document.querySelectorAll('[data-p2-activate]').forEach(b=>b.onclick=async()=>{{
      const [stage,serial]=b.dataset.p2Activate.split(':'); if(!confirm('Ativar v'+serial+' no estágio '+stage+'?'))return;
      try{{await api('POST','/projects/'+encodeURIComponent(state.slug)+'/versions/activate',{{stage,serial:Number(serial)}});status('Versão ativada.');await load();}}catch(e){{status(e.message,true);}}
    }});
    const rb=$('p2-rollback'); if(rb)rb.onclick=async()=>{{
      const stage=$('p2-rb-stage').value; if(!confirm('Rollback do estágio '+stage+' para a versão anterior?'))return;
      try{{await api('POST','/projects/'+encodeURIComponent(state.slug)+'/versions/rollback',{{stage}});status('Rollback aplicado.');await load();}}catch(e){{status(e.message,true);}}
    }};
  }}

  function renderBackups(){{
    const d=state.data, caps=d.capabilities||{{}}, b=d.backups||{{}}, pol=b.policy||{{}};
    const dst=b.destinations||[], arts=b.artifacts||[], jobs=b.restoreJobs||[], drills=b.drills||[];
    let html=`<div class="p2-grid">`;
    html+=section('Política de backup',
    `<div class="p2-row"><label>keepLatestCount <input id="p2-b-keep" type="number" min="1" max="365" value="${{esc(pol.keep_latest_count||7)}}" style="width:90px"></label>
      <label>cron <input id="p2-b-cron" value="${{esc(pol.cron||'0 3 * * *')}}" size="16"></label>
      <label>timezone <input id="p2-b-tz" value="${{esc(pol.timezone||'UTC')}}" size="10"></label>
      <label>kinds <input id="p2-b-kinds" value="${{esc((pol.kinds||['database']).join(','))}}" size="18"></label>
      <label>destino <select id="p2-b-dest"><option value="">—</option>${{dst.map(x=>`<option value="${{esc(x.id)}}" ${{String(x.id)===String(pol.destination_id)?'selected':''}}>${{esc(x.name)}}</option>`).join('')}}</select></label>
      <label><input type="checkbox" id="p2-b-enabled" ${{pol.enabled!==false?'checked':''}}> habilitada</label>
      <button class="btn" id="p2-b-save" ${{caps['backup.manage']?'':'disabled'}}>Salvar política</button>
      <button class="btn light" id="p2-b-prune" ${{caps['backup.manage']?'':'disabled'}}>Aplicar retenção agora</button></div>
      <div class="small">destinos: ${{dst.map(x=>esc(x.name)+' → '+esc(x.credentials_ref)).join(' · ')||'nenhum'}}</div>`);
    html+=section('Artefatos registrados', `<div class="table-scroll"><table>
      <tr><th>#</th><th>Kind</th><th>Arquivo</th><th>Bytes</th><th>SHA-256</th><th>Status</th><th>Autor</th><th></th></tr>
      ${{arts.map(a=>`<tr><td>${{esc(a.id)}}</td><td>${{esc(a.kind)}}</td><td>${{esc(a.filename)}}</td><td>${{esc(a.size_bytes)}}</td>
      <td><code>${{esc((a.sha256||'').slice(0,16))}}</code></td><td>${{pill(a.status,a.status==='ok')}}</td><td>${{esc(a.created_by||'')}}</td>
      <td>${{a.status==='ok'?`<button class="btn light" data-p2-restore="${{esc(a.id)}}" ${{caps['backup.restore']?'':'disabled'}}>Plano de restore</button>`:''}}</td></tr>`).join('')||'<tr><td colspan="8">Nenhum artefato.</td></tr>'}}
    </table></div>`);
    if(caps['backup.create']){{
      html+=section('Registrar artefato de backup real',
      `<div class="p2-row"><select id="p2-a-kind">${{opts(['database','volume','app_data','files'],'database')}}</select>
       <input id="p2-a-file" placeholder="arquivo.dump" size="28"><input id="p2-a-size" type="number" placeholder="bytes" style="width:110px">
       <input id="p2-a-sha" placeholder="sha256 (opcional)" size="40">
       <button class="btn" id="p2-a-add">Registrar</button></div>
       <div class="small">Registra o artefato produzido pelo runner real; credenciais ficam só como <code>credentials_ref</code> no destino.</div>`);
    }}
    html+=section('Restore jobs e drills',
      `<div class="table-scroll"><table><tr><th>job</th><th>backup</th><th>status</th><th>solicitado</th><th>criado</th><th></th></tr>
      ${{jobs.map(j=>`<tr><td>${{esc(j.id)}}</td><td>${{esc(j.backup_id)}}</td><td>${{pill(j.status,['done','verified'].includes(j.status))}}</td><td>${{esc(j.requested_by||'')}}</td><td>${{esc(j.created_at||'')}}</td>
      <td>${{['queued','running'].includes(j.status)&&caps['backup.restore']?`<button class="btn light" data-p2-finish="${{esc(j.id)}}" data-p2-status="done">Concluir</button>`:''}}</td></tr>`).join('')||'<tr><td colspan="6">Nenhum restore job.</td></tr>'}}
      </table></div>
      <div class="small">drills: ${{drills.map(x=>`#${{esc(x.id)}} ${{esc(x.status)}}`).join(' · ')||'nenhum'}}</div>`);
    html+=`</div>`; $('p2-panel-backups').innerHTML=html;
    const save=$('p2-b-save'); if(save)save.onclick=async()=>{{
      try{{await api('POST','/projects/'+encodeURIComponent(state.slug)+'/backups/policy',{{enabled:$('p2-b-enabled').checked,keep_latest_count:Number($('p2-b-keep').value)||7,cron:$('p2-b-cron').value.trim(),timezone:$('p2-b-tz').value.trim()||'UTC',kinds:$('p2-b-kinds').value,destination_id:$('p2-b-dest').value?Number($('p2-b-dest').value):null}});status('Política salva.');await load();}}catch(e){{status(e.message,true);}}
    }};
    const prune=$('p2-b-prune'); if(prune)prune.onclick=async()=>{{try{{const r=await api('POST','/projects/'+encodeURIComponent(state.slug)+'/backups/retention',{{}});status('Retenção: '+r.pruned_count+' podado(s).');await load();}}catch(e){{status(e.message,true);}}}};
    const add=$('p2-a-add'); if(add)add.onclick=async()=>{{
      try{{await api('POST','/projects/'+encodeURIComponent(state.slug)+'/backups/register',{{kind:$('p2-a-kind').value,filename:$('p2-a-file').value.trim(),size_bytes:Number($('p2-a-size').value)||0,sha256:$('p2-a-sha').value.trim()}});status('Artefato registrado.');await load();}}catch(e){{status(e.message,true);}}
    }};
    document.querySelectorAll('[data-p2-restore]').forEach(b=>b.onclick=async()=>{{
      if(!confirm('Criar plano de restore para o backup #'+b.dataset.p2Restore+'?'))return;
      try{{const r=await api('POST','/projects/'+encodeURIComponent(state.slug)+'/backups/restore-plan',{{backup_id:Number(b.dataset.p2Restore)}});status('Restore job #'+r.restore_job_id+' criado.');await load();}}catch(e){{status(e.message,true);}}
    }});
    document.querySelectorAll('[data-p2-finish]').forEach(b=>b.onclick=async()=>{{
      try{{await api('POST','/projects/'+encodeURIComponent(state.slug)+'/backups/restore-finish',{{job_id:Number(b.dataset.p2Finish),status:b.dataset.p2Status||'done'}});
        if(b.dataset.p2Status==='done'){{await api('POST','/projects/'+encodeURIComponent(state.slug)+'/backups/drill',{{restore_job_id:Number(b.dataset.p2Finish),status:'verified',result:{{ok:true}}}});}}
        status('Restore/drill atualizado.');await load();}}catch(e){{status(e.message,true);}}
    }});
  }}

  function renderSchedules(){{
    const d=state.data, caps=d.capabilities||{{}}, rows=d.schedules||[], runs=d.scheduleRuns||[];
    let html=`<div class="p2-grid">`;
    html+=section('Schedules declarativos', `<div class="table-scroll"><table>
      <tr><th>Nome</th><th>Escopo</th><th>Cron</th><th>TZ</th><th>Comando</th><th>Ativo</th><th>Próximo</th><th>Ações</th></tr>
      ${{rows.map(s=>`<tr><td><b>${{esc(s.name)}}</b></td><td>${{esc(s.scope)}}${{s.target?' · '+esc(s.target):''}}</td><td><code>${{esc(s.cron)}}</code></td><td>${{esc(s.timezone)}}</td>
      <td><code>${{esc((s.shell||'sh')+' -c '+String(s.command||'').slice(0,60))}}</code></td><td>${{s.enabled?'<span class="pill ok">on</span>':'<span class="pill muted">off</span>'}}</td>
      <td>${{esc(s.next_run_at||'—')}}</td><td><button class="btn light" data-p2-srun="${{esc(s.name)}}:0" ${{caps['schedule.manage']?'':'disabled'}}>dry-run</button>
      <button class="btn" data-p2-srun="${{esc(s.name)}}:1" ${{caps['schedule.manage']?'':'disabled'}}>executar</button>
      <button class="btn red" data-p2-sdel="${{esc(s.name)}}" ${{caps['schedule.manage']?'':'disabled'}}>excluir</button></td></tr>`).join('')||'<tr><td colspan="8">Nenhum schedule.</td></tr>'}}
    </table></div>`);
    if(caps['schedule.manage']){{
      html+=section('Novo / atualizar schedule',
      `<div class="p2-row"><input id="p2-s-name" placeholder="nome (a-z0-9._-)"><select id="p2-s-scope">${{opts(['project','environment','app','host'],'project')}}</select>
       <input id="p2-s-target" placeholder="alvo (opcional)" size="18"><input id="p2-s-cron" placeholder="0 3 * * *" size="16">
       <input id="p2-s-tz" placeholder="UTC" size="8" value="UTC"><select id="p2-s-shell">${{opts(['sh','bash'],'sh')}}</select>
       <label><input type="checkbox" id="p2-s-enabled" checked> ativo</label></div>
       <div class="p2-row"><input id="p2-s-cmd" placeholder="comando (executa em sandbox systemd sem rede)" size="80"></div>
       <div class="p2-row"><button class="btn" id="p2-s-save">Salvar schedule</button><span class="small">host exige admin + 2FA; execução real exige 2FA e roda como nobody sem rede.</span></div>`);
    }}
    html+=section('Execuções recentes', `<div class="table-scroll"><table><tr><th>#</th><th>schedule</th><th>status</th><th>exit</th><th>início</th><th>saída</th></tr>
      ${{runs.map(r=>`<tr><td>${{esc(r.id)}}</td><td>${{esc(r.name)}}</td><td>${{pill(r.status,['done','dry_run'].includes(r.status))}}</td><td>${{esc(r.exit_code??'')}}</td><td>${{esc(r.started_at||'')}}</td><td><code>${{esc(String(r.output_excerpt||'').slice(0,120))}}</code></td></tr>`).join('')||'<tr><td colspan="6">Sem execuções.</td></tr>'}}
    </table></div>`);
    html+=`</div>`; $('p2-panel-schedules').innerHTML=html;
    const save=$('p2-s-save'); if(save)save.onclick=async()=>{{
      try{{await api('POST','/projects/'+encodeURIComponent(state.slug)+'/schedules',{{name:$('p2-s-name').value.trim(),scope:$('p2-s-scope').value,target:$('p2-s-target').value.trim(),cron:$('p2-s-cron').value.trim(),timezone:$('p2-s-tz').value.trim()||'UTC',shell:$('p2-s-shell').value,command:$('p2-s-cmd').value.trim(),enabled:$('p2-s-enabled').checked}});status('Schedule salvo.');await load();}}catch(e){{status(e.message,true);}}
    }};
    document.querySelectorAll('[data-p2-srun]').forEach(b=>b.onclick=async()=>{{
      const [name,apply]=b.dataset.p2Srun.split(':'); if(apply==='1'&&!confirm('Executar '+name+' agora em sandbox?'))return;
      try{{const r=await api('POST','/projects/'+encodeURIComponent(state.slug)+'/schedules/run',{{name,apply:apply==='1'}});const res=(r.results||[])[0]||{{}};
        status('Execução '+(res.status||'?')+' (exit '+(res.exit_code??'—')+')');await load();}}catch(e){{status(e.message,true);}}
    }};
    document.querySelectorAll('[data-p2-sdel]').forEach(b=>b.onclick=async()=>{{
      if(!confirm('Excluir schedule '+b.dataset.p2Sdel+'?'))return;
      try{{await api('POST','/projects/'+encodeURIComponent(state.slug)+'/schedules/delete',{{name:b.dataset.p2Sdel}});status('Schedule excluído.');await load();}}catch(e){{status(e.message,true);}}
    }});
  }}

  function renderAcl(){{
    const d=state.data, caps=d.capabilities||{{}}, a=d.acl||{{}}, grants=a.grants||[], keys=a.apiKeys||[], audit=a.audit||[];
    let html=`<div class="p2-grid">`;
    html+=section('Grants ação×recurso (acl_grants)', `<div class="table-scroll"><table><tr><th>sujeito</th><th>recurso</th><th>id</th><th>ações</th><th></th></tr>
      ${{grants.map(g=>`<tr><td>${{esc(g.subject_type)}}:<b>${{esc(g.subject)}}</b></td><td>${{esc(g.resource_type)}}</td><td>${{esc(g.resource_id)}}</td><td><code>${{esc((g.actions||[]).join(', '))}}</code></td>
      <td>${{caps['acl.manage']?`<button class="btn light" data-p2-gdel="${{esc(g.subject_type)}}:${{esc(g.subject)}}:${{esc(g.resource_type)}}:${{esc(g.resource_id)}}">remover</button>`:''}}</td></tr>`).join('')||'<tr><td colspan="5">Nenhum grant explícito.</td></tr>'}}
      </table></div>
      ${{caps['acl.manage']?`<div class="p2-row"><select id="p2-g-st">${{opts(['user','group','api_key'],'user')}}</select><input id="p2-g-subject" placeholder="usuário/grupo" size="22">
       <select id="p2-g-rt">${{opts(['project','version','backup','schedule','acl','apikey','api','service','environment','deployment','env','domain','logs','monitoring'],'project')}}</select>
       <input id="p2-g-rid" placeholder="resource_id (slug ou *)" size="16" value="${{esc(state.slug)}}"><input id="p2-g-actions" placeholder="project.read,version.rollback" size="36">
       <button class="btn" id="p2-g-add">Adicionar grant</button></div>`:''}}`);
    html+=section('API keys escopadas', `<div class="table-scroll"><table><tr><th>key_id</th><th>nome</th><th>owner</th><th>escopos</th><th>projeto</th><th>2FA</th><th>revogada</th><th></th></tr>
      ${{keys.map(k=>`<tr><td><code>${{esc(k.key_id)}}</code></td><td>${{esc(k.name)}}</td><td>${{esc(k.owner)}}</td><td><code>${{esc((k.scopes||[]).join(', '))}}</code></td><td>${{esc(k.project_scope)}}</td><td>${{k.two_factor_attested?'<span class="pill ok">sim</span>':'<span class="pill warn">não</span>'}}</td><td>${{esc(k.revoked_at||'—')}}</td>
      <td>${{!k.revoked_at&&caps['apikey.revoke']?`<button class="btn light" data-p2-krev="${{esc(k.key_id)}}">revogar</button>`:''}}</td></tr>`).join('')||'<tr><td colspan="8">Nenhuma API key.</td></tr>'}}
      </table></div>
      ${{caps['apikey.create']?`<div class="p2-row"><input id="p2-k-name" placeholder="nome da key"><input id="p2-k-scopes" placeholder="project.read,version.rollback" size="38">
       <input id="p2-k-ttl" type="number" min="1" max="365" placeholder="ttl dias" style="width:100px">
       <label><input type="checkbox" id="p2-k-2fa" checked> 2FA atestado</label>
       <button class="btn" id="p2-k-create">Criar API key</button></div>`:''}}`);
    html+=section('Auditoria recente', `<div class="table-scroll"><table><tr><th>quando</th><th>sujeito</th><th>ação</th><th>recurso</th><th>decisão</th><th>motivo</th></tr>
      ${{audit.map(x=>`<tr><td>${{esc(x.ts)}}</td><td>${{esc(x.subject)}}</td><td>${{esc(x.action)}}</td><td>${{esc(x.resource_type)}}:${{esc(x.resource_id)}}</td><td>${{x.allowed?'<span class="pill ok">allow</span>':'<span class="pill bad">deny</span>'}}</td><td>${{esc(x.reason)}}</td></tr>`).join('')||'<tr><td colspan="6">Sem auditoria.</td></tr>'}}
      </table></div>`);
    html+=`</div>`; $('p2-panel-acl').innerHTML=html;
    const add=$('p2-g-add'); if(add)add.onclick=async()=>{{
      try{{await api('POST','/projects/'+encodeURIComponent(state.slug)+'/acl/grant',{{subject_type:$('p2-g-st').value,subject:$('p2-g-subject').value.trim(),resource_type:$('p2-g-rt').value,resource_id:$('p2-g-rid').value.trim()||state.slug,actions:$('p2-g-actions').value.trim()}});status('Grant salvo.');await load();}}catch(e){{status(e.message,true);}}
    }};
    document.querySelectorAll('[data-p2-gdel]').forEach(b=>b.onclick=async()=>{{
      const [st,subject,rt,rid]=b.dataset.p2Gdel.split(':');
      if(!confirm('Remover grant '+subject+'?'))return;
      try{{await api('POST','/projects/'+encodeURIComponent(state.slug)+'/acl/revoke',{{subject_type:st,subject,resource_type:rt,resource_id:rid}});status('Grant removido.');await load();}}catch(e){{status(e.message,true);}}
    }});
    const create=$('p2-k-create'); if(create)create.onclick=async()=>{{
      try{{const r=await api('POST','/projects/'+encodeURIComponent(state.slug)+'/apikeys',{{name:$('p2-k-name').value.trim(),scopes:$('p2-k-scopes').value.trim(),ttl_days:$('p2-k-ttl').value||undefined,two_factor_attested:$('p2-k-2fa').checked}});
        showSecret('API key criada — copie agora (não será mostrada novamente):\\n'+r.secret);status('API key criada.');await load();}}catch(e){{status(e.message,true);}}
    }};
    document.querySelectorAll('[data-p2-krev]').forEach(b=>b.onclick=async()=>{{
      if(!confirm('Revogar key '+b.dataset.p2Krev+'?'))return;
      try{{await api('POST','/projects/'+encodeURIComponent(state.slug)+'/apikeys/revoke',{{key_id:b.dataset.p2Krev}});status('API key revogada.');await load();}}catch(e){{status(e.message,true);}}
    }});
  }}

  function renderBundle(){{
    const d=state.data, caps=d.capabilities||{{}};
    let html=`<div class="p2-grid">`;
    html+=section('Exportar bundle .dokploy (sem segredos)',
      `<div class="p2-row"><input id="p2-x-pass" type="password" placeholder="passphrase (mín. 12)" size="30">
       <button class="btn" id="p2-x-go" ${{caps['export']?'':'disabled'}}>Exportar e baixar</button>
       <span class="small">Envelope scrypt/AES-256-GCM/gzip; refs externas viram warnings; nenhum segredo é incluído.</span></div>`);
    html+=section('Importar bundle .dokploy',
      `<div class="p2-row"><input id="p2-i-pass" type="password" placeholder="passphrase do bundle" size="30">
        <label><input type="file" id="p2-i-file" accept=".dokploy,.json,application/json"></label>
        <button class="btn light" id="p2-i-dry" ${{caps['version.create']?'':'disabled'}}>Validar (dry-run)</button>
        <button class="btn" id="p2-i-apply" ${{caps['import.apply']?'':'disabled'}}>Aplicar import</button></div>
       <textarea id="p2-i-text" placeholder="ou cole o envelope JSON aqui"></textarea>
       <pre id="p2-i-result" class="small" hidden></pre>`);
    html+=`</div>`; $('p2-panel-bundle').innerHTML=html;
    async function envelope(){{const f=$('p2-i-file').files[0];if(f)return JSON.parse(await f.text());const t=$('p2-i-text').value.trim();if(!t)throw new Error('informe arquivo ou JSON do bundle');return JSON.parse(t);}}
    const xgo=$('p2-x-go'); if(xgo)xgo.onclick=async()=>{{
      try{{const r=await api('POST','/projects/'+encodeURIComponent(state.slug)+'/export',{{passphrase:$('p2-x-pass').value}});
        const blob=new Blob([JSON.stringify(r.envelope)],{{type:'application/json'}});const a=document.createElement('a');a.href=URL.createObjectURL(blob);a.download=state.slug+'.dokploy.json';a.click();setTimeout(()=>URL.revokeObjectURL(a.href),2000);
        showSecret('Export OK ('+r.format+' v'+r.version+') · warnings: '+((r.warnings||[]).join(', ')||'nenhum'));status('Bundle exportado.');
      }}catch(e){{status(e.message,true);}}
    }};
    const ires=$('p2-i-result'); async function doImport(apply){{
      try{{const env=await envelope(); const r=await api('POST','/projects/'+encodeURIComponent(state.slug)+'/import',{{envelope:env,passphrase:$('p2-i-pass').value,apply}});
        ires.hidden=false; ires.textContent=JSON.stringify({{dry_run:r.dry_run,applied:r.applied||false,actions:r.actions,warnings:r.warnings,secrets_included:r.secrets_included}},null,2);status(apply?'Import aplicado.':'Dry-run validado.');
      }}catch(e){{status(e.message,true);}}
    }}
    const idry=$('p2-i-dry'); if(idry)idry.onclick=()=>doImport(false);
    const iapp=$('p2-i-apply'); if(iapp)iapp.onclick=()=>{{if(confirm('Aplicar import no projeto '+state.slug+'?'))doImport(true);}};
  }}

  document.querySelectorAll('.p2-tab').forEach(b=>b.onclick=()=>{{
    state.tab=b.dataset.p2Tab; document.querySelectorAll('.p2-tab').forEach(x=>{{x.classList.toggle('active',x===b);x.classList.toggle('light',x!==b);}});
    ['versions','backups','schedules','acl','bundle'].forEach(t=>{{const el=$('p2-panel-'+t);if(el)el.hidden=(t!==state.tab);}});
  }});
  const sel=$('p2-project'); if(sel){{sel.onchange=load; $('p2-reload').onclick=load; if(sel.options.length>1){{sel.selectedIndex=1;load();}}}}
}})();
</script>
"""
