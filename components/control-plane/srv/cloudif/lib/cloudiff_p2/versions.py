"""P2 — versionamento monotônico + rollback por repoint (sem rebuild, sem segredos).

Padrão comportamental adaptado do Dokploy (Apache-2.0, ver NOTICE): versão serial
por projeto, digest imutável, snapshot de configuração. Diferença deliberada:
o snapshot NUNCA carrega env/segredos por valor — apenas referências
(``$ref: env:NAME`` / ``openbao://...``). Rollback de H/P só repinta o alias
ativo e restaura a configuração por referência; não faz rebuild.
"""
from __future__ import annotations

import json
import re
import sqlite3
import sys
from typing import Any

from . import repoint as runtime_repoint
from .common import (
    assert_no_secrets,
    canonical_json,
    now_utc,
    sanitize_config,
    sha256_text,
    transaction,
)
from .schema import ensure_schema

SLUG_RE = re.compile(r"^[a-z0-9][a-z0-9._-]{0,62}$")
COMMIT_RE = re.compile(r"^(?:[0-9a-fA-F]{7,64})?$")
DIGEST_RE = re.compile(r"^(?:sha256:[0-9a-f]{64})?$")
STAGES = ("W", "H", "P")


class VersionError(Exception):
    def __init__(self, code: str, message: str, status: int = 400):
        super().__init__(message)
        self.code = code
        self.message = message
        self.status = status

    def as_dict(self) -> dict[str, Any]:
        return {"ok": False, "code": self.code, "message": self.message, "status": self.status}


def _validate_slug(project_slug: str) -> str:
    slug = str(project_slug or "").strip()
    if not SLUG_RE.match(slug):
        raise VersionError("invalid_project_slug", f"project_slug inválido: {project_slug!r}", 400)
    return slug


def _validate_stage(stage_code: str) -> str:
    stage = str(stage_code or "").strip().upper()
    if stage not in STAGES:
        raise VersionError("invalid_stage", f"stage inválido: {stage_code!r} (use W, H ou P)", 400)
    return stage


def _collect_env_names(value: Any, sink: set[str]) -> None:
    if isinstance(value, dict):
        for key, item in value.items():
            if str(key) in {"env", "environment", "env_vars", "envvars", "variables", "preview_env"}:
                if isinstance(item, dict):
                    sink.update(str(k) for k in item.keys())
                elif isinstance(item, list):
                    for entry in item:
                        name = str(entry).split("=", 1)[0].strip()
                        if name:
                            sink.add(name)
            else:
                _collect_env_names(item, sink)
    elif isinstance(value, list):
        for item in value:
            _collect_env_names(item, sink)


def build_snapshot(
    con: sqlite3.Connection,
    project_slug: str,
    stage_code: str,
    raw_config: dict[str, Any] | None = None,
    *,
    openbao_ref: str = "",
) -> dict[str, Any]:
    """Build a secret-free snapshot (references only) + metadata anchors."""
    slug = _validate_slug(project_slug)
    stage = _validate_stage(stage_code)
    env_names: set[str] = set()
    _collect_env_names(raw_config or {}, env_names)

    project: dict[str, Any] = {}
    try:
        row = con.execute(
            "SELECT slug,name,tenant,stack_name,status,repo_name FROM projects WHERE slug=?",
            (slug,),
        ).fetchone()
        if row:
            project = {key: row[key] for key in row.keys()}
    except sqlite3.Error:
        project = {}

    release: dict[str, Any] = {}
    anchor_kind = ""
    try:
        if stage == "H":
            # Homologação: candidato H<n> mais recente já homologado (fonte real do
            # release-flow); fallback para production_releases com stage_code 'H'
            # (linhas legadas/importadas).
            try:
                row = con.execute(
                    "SELECT candidate_number,deploy_number,stage_code,hostname,commit_sha,"
                    "artifact_image_id,artifact_image,environment_revision,environment_digest,"
                    "status,homologated_by,homologated_at,published_publication_number "
                    "FROM publication_candidates WHERE project_slug=? AND stage_code LIKE 'H%' "
                    "AND COALESCE(homologated_at,'')<>'' ORDER BY candidate_number DESC LIMIT 1",
                    (slug,),
                ).fetchone()
            except sqlite3.Error:
                row = None
            if row:
                release = {key: row[key] for key in row.keys()}
                anchor_kind = "homologation_candidate"
        if not release and stage == "H":
            row = con.execute(
                "SELECT public_number,publication_number,stage_code,hostname,stable_hostname,"
                "artifact_image_id,environment_revision,environment_digest,published_at "
                "FROM production_releases WHERE project_slug=? AND stage_code='H' "
                "ORDER BY id DESC LIMIT 1",
                (slug,),
            ).fetchone()
            if row:
                release = {key: row[key] for key in row.keys()}
                anchor_kind = "release_legacy_h"
        if stage == "P":
            row = con.execute(
                "SELECT public_number,publication_number,stage_code,hostname,stable_hostname,"
                "artifact_image_id,environment_revision,environment_digest,status,is_active,published_at "
                "FROM production_releases WHERE project_slug=? AND stage_code LIKE 'P%' "
                "AND is_active=1 AND status IN ('published','active') ORDER BY id DESC LIMIT 1",
                (slug,),
            ).fetchone()
            if not row:
                # fallback: release P mais recente (arquivada) ainda fornece âncora real
                row = con.execute(
                    "SELECT public_number,publication_number,stage_code,hostname,stable_hostname,"
                    "artifact_image_id,environment_revision,environment_digest,status,is_active,published_at "
                    "FROM production_releases WHERE project_slug=? AND stage_code LIKE 'P%' "
                    "ORDER BY id DESC LIMIT 1",
                    (slug,),
                ).fetchone()
            if row:
                release = {key: row[key] for key in row.keys()}
                anchor_kind = "production_release"
        if stage == "W":
            try:
                row = con.execute(
                    "SELECT slot,stage_code,status,url,hostname,source_mode,source_repo,source_commit,"
                    "image,image_id,app_container,gateway_container "
                    "FROM project_preview_slots WHERE project_slug=? AND kind='canonical' "
                    "ORDER BY slot LIMIT 1",
                    (slug,),
                ).fetchone()
            except sqlite3.Error:
                row = None
            if row:
                release = {key: row[key] for key in row.keys()}
                anchor_kind = "preview_slot_w"
    except sqlite3.Error:
        release = {}

    snapshot = {
        "schema": "cloudiff.deploy.snapshot/1",
        "project": project,
        "stage": stage,
        "config": sanitize_config(raw_config or {}),
        "env_refs": sorted(env_names),
        "openbao_ref": str(openbao_ref or "").strip(),
        "anchor_kind": anchor_kind,
        "production_release": release,
        "secrets_policy": "refs-only",
    }
    leaks = assert_no_secrets(snapshot)
    if leaks:
        raise VersionError("snapshot_secret_leak", f"segredo detectado no snapshot: {leaks[:5]}", 500)
    return snapshot


def config_hash(snapshot: dict[str, Any]) -> str:
    return sha256_text(canonical_json(snapshot))


def _event(
    con: sqlite3.Connection,
    project_slug: str,
    serial: int | None,
    label: str,
    event: str,
    actor: str,
    detail: dict[str, Any] | None = None,
) -> None:
    con.execute(
        "INSERT INTO deploy_version_events"
        "(created_at,project_slug,version_serial,version_label,event,actor,detail_json) "
        "VALUES(?,?,?,?,?,?,?)",
        (now_utc(), project_slug, serial, label, event, str(actor or "")[:120],
         json.dumps(detail or {}, ensure_ascii=False)[:100000]),
    )


def _require_two_factor(con: sqlite3.Connection, actor: str, amr: tuple[str, ...] | list[str] | None) -> None:
    from . import acl  # local import to avoid cycle

    if not acl.two_factor_satisfied(con, actor, amr):
        raise VersionError(
            "two_factor_required",
            "Ação sensível (promoção/rollback) exige 2FA (TOTP/WebAuthn) na sessão.",
            403,
        )


def create_version(
    con: sqlite3.Connection,
    project_slug: str,
    stage_code: str,
    *,
    commit_sha: str = "",
    image: str = "",
    image_digest: str = "",
    raw_config: dict[str, Any] | None = None,
    actor: str = "",
    notes: str = "",
    openbao_ref: str = "",
    activate: bool = False,
    amr: tuple[str, ...] | list[str] | None = None,
    runtime_user: dict[str, Any] | None = None,
    repoint: bool | None = None,
    official: Any = None,
) -> dict[str, Any]:
    ensure_schema(con)
    slug = _validate_slug(project_slug)
    stage = _validate_stage(stage_code)
    if commit_sha and not COMMIT_RE.match(commit_sha):
        raise VersionError("invalid_commit", f"commit_sha inválido: {commit_sha!r}", 400)
    if not DIGEST_RE.match(image_digest or ""):
        raise VersionError("invalid_digest", "image_digest deve ser sha256:<64 hex> ou vazio", 400)
    if activate:
        _require_two_factor(con, actor, amr)

    snapshot = build_snapshot(con, slug, stage, raw_config, openbao_ref=openbao_ref)
    digest = config_hash(snapshot)
    ts = now_utc()

    with transaction(con):
        row = con.execute(
            "SELECT COALESCE(MAX(version_serial),0) FROM deploy_versions WHERE project_slug=?",
            (slug,),
        ).fetchone()
        serial = int(row[0]) + 1
        label = f"v{serial}"
        con.execute(
            "INSERT INTO deploy_versions(project_slug,version_serial,version_label,stage_code,"
            "commit_sha,image,image_digest,config_hash,config_snapshot,status,is_active,notes,"
            "created_by,created_at) VALUES(?,?,?,?,?,?,?,?,?,?,?,?,?,?)",
            (slug, serial, label, stage, commit_sha or "", image or "", image_digest or "",
             digest, json.dumps(snapshot, ensure_ascii=False), "created", 0, notes or "",
             str(actor or "")[:120], ts),
        )
        _event(con, slug, serial, label, "version_created", actor, {
            "stage": stage, "config_hash": digest, "commit_sha": commit_sha or "",
            "image": image or "", "image_digest": image_digest or "",
            "env_refs": snapshot.get("env_refs", []),
        })

    payload = {
        "ok": True,
        "version_serial": serial,
        "version_label": label,
        "project_slug": slug,
        "stage_code": stage,
        "config_hash": digest,
        "config_snapshot": snapshot,
        "active": False,
    }
    if activate:
        # Ativação real (repoint H/P) só depois de persistir a versão; se o
        # runtime não puder ser repontado a chamada falha com erro claro e a
        # versão fica registrada como não ativa.
        activation = activate_version(
            con, slug, stage, serial, actor, amr=amr,
            runtime_user=runtime_user, repoint=repoint, official=official,
        )
        payload["activation"] = activation
        payload["active"] = bool(activation.get("ok") and not activation.get("dry_run"))
    return payload


def _target_or_error(con: sqlite3.Connection, slug: str, stage: str, serial: int):
    target = con.execute(
        "SELECT * FROM deploy_versions WHERE project_slug=? AND version_serial=? AND stage_code=?",
        (slug, serial, stage),
    ).fetchone()
    if not target:
        raise VersionError("version_not_found", f"{slug} {stage} v{serial} não existe", 404)
    if target["status"] == "revoked":
        raise VersionError("version_revoked", f"{slug} {stage} v{serial} está revogada", 409)
    return target


def _runtime_summary(plan: dict[str, Any], execution: dict[str, Any]) -> dict[str, Any]:
    out: dict[str, Any] = {
        "stage_code": execution.get("stage_code") or plan.get("stage_code") or "",
        "mechanism": execution.get("mechanism") or plan.get("mechanism") or "",
        "action": execution.get("action") or "",
        "repointed_alias": bool(execution.get("repointed_alias")),
        "runtime_verified": bool(execution.get("runtime_verified")),
    }
    for key in ("publication_number", "candidate_number", "deployment_id",
                "previous_publication_number", "already_active", "already_current",
                "would_repoint", "runtime_status", "skipped_reason"):
        if key in plan:
            out[key] = plan[key]
        elif key in execution:
            out[key] = execution[key]
    return out


def _activate_in_tx(
    con: sqlite3.Connection,
    slug: str,
    stage: str,
    serial: int,
    target,
    previous,
    actor: str,
    event_name: str,
    *,
    runtime_detail: dict[str, Any] | None = None,
    force_event: bool = False,
) -> dict[str, Any]:
    runtime_detail = runtime_detail or {}
    snapshot = json.loads(target["config_snapshot"] or "{}")
    from_serial = int(previous["version_serial"]) if previous else None
    same = bool(previous and from_serial == serial)
    if same and not force_event:
        return {
            "ok": True,
            "noop": True,
            "action": "activate",
            "stage_code": stage,
            "from_version": serial,
            "to_version": serial,
            "version_label": target["version_label"],
            "rebuild_required": False,
            "repointed_alias": False,
            "runtime_repoint": _runtime_summary({}, runtime_detail),
        }

    ts = now_utc()
    if not same:
        if previous:
            con.execute(
                "UPDATE deploy_versions SET is_active=0, status='superseded' WHERE id=?",
                (previous["id"],),
            )
        con.execute(
            "UPDATE deploy_versions SET is_active=1, status='active', activated_at=? WHERE id=?",
            (ts, target["id"]),
        )

    action = "rollback" if (from_serial is not None and serial < from_serial) else "activate"
    summary = _runtime_summary({}, runtime_detail)
    detail = {
        "stage": stage,
        "from_version": from_serial,
        "from_label": previous["version_label"] if previous else "",
        "to_version": serial,
        "to_label": target["version_label"],
        "config_hash": target["config_hash"],
        "image": target["image"],
        "image_digest": target["image_digest"],
        "rebuild_required": stage == "W",
        # só é true quando o repoint foi realmente executado/verificado agora
        "repointed_alias": bool(runtime_detail.get("repointed_alias")),
        "runtime_repoint": summary,
    }
    _event(con, slug, serial, target["version_label"], event_name, actor, detail)
    return {
        "ok": True,
        "action": action,
        "stage_code": stage,
        "from_version": from_serial,
        "to_version": serial,
        "version_label": target["version_label"],
        "image": target["image"],
        "image_digest": target["image_digest"],
        "config_hash": target["config_hash"],
        "config_snapshot": snapshot,
        "config_refs_only": True,
        "rebuild_required": stage == "W",
        "repointed_alias": bool(runtime_detail.get("repointed_alias")),
        "runtime_repoint": summary,
    }


def _change_active(
    con: sqlite3.Connection,
    slug: str,
    stage: str,
    serial: int,
    target,
    actor: str,
    event_name: str,
    *,
    dry_run: bool = False,
    runtime_user: dict[str, Any] | None = None,
    repoint: bool | None = None,
    official: Any = None,
) -> dict[str, Any]:
    previous = con.execute(
        "SELECT * FROM deploy_versions WHERE project_slug=? AND stage_code=? AND is_active=1",
        (slug, stage),
    ).fetchone()
    snapshot = json.loads(target["config_snapshot"] or "{}")
    from_serial = int(previous["version_serial"]) if previous else None
    action = "rollback" if (from_serial is not None and serial < from_serial) else "activate"
    same = bool(previous and from_serial == serial)
    enabled = runtime_repoint.repoint_enabled(con) if repoint is None else bool(repoint)

    if stage == "W":
        runtime_result = {
            "stage_code": "W", "mechanism": "not_applicable", "action": "not_applicable",
            "repointed_alias": False, "runtime_verified": True, "would_repoint": False,
        }
        if dry_run:
            return {
                "ok": True, "dry_run": True, "action": action, "stage_code": stage,
                "from_version": from_serial, "to_version": serial,
                "version_label": target["version_label"], "image": target["image"],
                "image_digest": target["image_digest"], "config_hash": target["config_hash"],
                "config_snapshot": snapshot, "config_refs_only": True,
                "rebuild_required": True, "repointed_alias": False,
                "runtime_repoint_enabled": enabled, "runtime_repoint": runtime_result,
                "would_repoint": False,
            }
    else:
        if repoint is False and not dry_run:
            runtime_result = {
                "ok": True, "action": "skipped", "repointed_alias": False,
                "runtime_verified": False, "mechanism": "skipped",
                "skipped_reason": "metadata_only", "stage_code": stage,
            }
            plan = {}
        else:
            try:
                plan = runtime_repoint.build_plan(con, slug, stage, snapshot, user=runtime_user, official=official)
            except runtime_repoint.RepointError as exc:
                raise VersionError(exc.code, exc.message, exc.status) from exc
            if dry_run:
                return {
                    "ok": True, "dry_run": True, "action": action, "stage_code": stage,
                    "from_version": from_serial, "to_version": serial,
                    "version_label": target["version_label"], "image": target["image"],
                    "image_digest": target["image_digest"], "config_hash": target["config_hash"],
                    "config_snapshot": snapshot, "config_refs_only": True,
                    "rebuild_required": False, "repointed_alias": False,
                    "runtime_repoint_enabled": enabled, "runtime_repoint": plan,
                    "would_repoint": bool(plan.get("would_repoint")),
                }
            already = bool(plan.get("already_active") or plan.get("already_current"))
            if not enabled:
                raise VersionError(
                    "runtime_repoint_disabled",
                    "Repoint real de H/P está desabilitado neste DB (produção). "
                    "Execute em canário/teste (DB cópia) ou habilite CLOUDIFF_P2_RUNTIME_REPOINT=1.",
                    503,
                )
            elif already:
                runtime_result = {
                    "ok": True,
                    "action": "already_active" if stage == "P" else "already_current",
                    "repointed_alias": False, "runtime_verified": True,
                    "mechanism": plan.get("mechanism") or "",
                    "stage_code": stage,
                }
                if stage == "P":
                    runtime_result["publication_number"] = plan.get("publication_number")
                else:
                    runtime_result["candidate_number"] = plan.get("candidate_number")
            else:
                try:
                    runtime_result = runtime_repoint.execute(
                        con, slug, plan, user=runtime_user, actor=actor, official=official,
                    )
                except runtime_repoint.RepointError as exc:
                    raise VersionError(exc.code, exc.message, exc.status) from exc

    try:
        with transaction(con):
            result = _activate_in_tx(
                con, slug, stage, serial, target, previous, actor, event_name,
                runtime_detail=runtime_result,
                force_event=bool(same and runtime_result.get("repointed_alias")),
            )
    except Exception:
        # Backup/rollback: se o runtime já tinha sido trocado (P) e a gravação
        # de metadados falhou, tenta voltar a P ativa anterior.
        try:
            comp = runtime_repoint.compensate(
                con, slug, plan if stage != "W" else {}, runtime_result,
                user=runtime_user, official=official,
            )
        except Exception as comp_exc:  # pragma: no cover
            comp = {"attempted": True, "ok": False, "error": type(comp_exc).__name__}
        if comp.get("attempted"):
            print(
                f"cloudiff_p2_repoint_compensate ok={comp.get('ok')} "
                f"restored={comp.get('restored_publication_number','')} "
                f"error={comp.get('error','')}",
                file=sys.stderr,
                flush=True,
            )
        raise
    result["runtime_repoint"] = _runtime_summary(plan if stage != "W" else {}, runtime_result)
    result["repointed_alias"] = bool(runtime_result.get("repointed_alias"))
    return result


def activate_version(
    con: sqlite3.Connection,
    project_slug: str,
    stage_code: str,
    version_serial: int,
    actor: str,
    *,
    amr: tuple[str, ...] | list[str] | None = None,
    event_name: str = "version_promote",
    dry_run: bool = False,
    runtime_user: dict[str, Any] | None = None,
    repoint: bool | None = None,
    official: Any = None,
) -> dict[str, Any]:
    """Ativa H/P/W; H/P fazem repoint real pelo mecanismo oficial (ou dry-run)."""
    ensure_schema(con)
    slug = _validate_slug(project_slug)
    stage = _validate_stage(stage_code)
    if not dry_run:
        _require_two_factor(con, actor, amr)
    serial = int(version_serial)
    target = _target_or_error(con, slug, stage, serial)
    return _change_active(
        con, slug, stage, serial, target, actor, event_name,
        dry_run=dry_run, runtime_user=runtime_user, repoint=repoint, official=official,
    )


def rollback(
    con: sqlite3.Connection,
    project_slug: str,
    stage_code: str,
    actor: str,
    *,
    to_serial: int | None = None,
    amr: tuple[str, ...] | list[str] | None = None,
    dry_run: bool = False,
    runtime_user: dict[str, Any] | None = None,
    repoint: bool | None = None,
    official: Any = None,
) -> dict[str, Any]:
    """Rollback H/P para a versão anterior (ou dada), com repoint real."""
    ensure_schema(con)
    slug = _validate_slug(project_slug)
    stage = _validate_stage(stage_code)
    if not dry_run:
        _require_two_factor(con, actor, amr)

    active = con.execute(
        "SELECT * FROM deploy_versions WHERE project_slug=? AND stage_code=? AND is_active=1",
        (slug, stage),
    ).fetchone()
    if not active:
        raise VersionError("no_active_version", f"{slug} {stage} não tem versão ativa", 409)

    if to_serial is None:
        candidate = con.execute(
            "SELECT version_serial FROM deploy_versions WHERE project_slug=? AND stage_code=? "
            "AND is_active=0 AND status!='revoked' AND version_serial<? "
            "ORDER BY version_serial DESC LIMIT 1",
            (slug, stage, int(active["version_serial"])),
        ).fetchone()
        if not candidate:
            raise VersionError("no_previous_version", f"{slug} {stage} não tem versão anterior", 409)
        to_serial = int(candidate["version_serial"])

    target_serial = int(to_serial)
    target = _target_or_error(con, slug, stage, target_serial)
    result = _change_active(
        con, slug, stage, target_serial, target, actor, "version_rollback",
        dry_run=dry_run, runtime_user=runtime_user, repoint=repoint, official=official,
    )
    result["ok"] = True
    return result


def list_versions(
    con: sqlite3.Connection,
    project_slug: str,
    stage_code: str | None = None,
) -> list[dict[str, Any]]:
    slug = _validate_slug(project_slug)
    sql = (
        "SELECT id,project_slug,version_serial,version_label,stage_code,commit_sha,image,"
        "image_digest,config_hash,status,is_active,notes,created_by,created_at,activated_at,"
        "length(config_snapshot) AS snapshot_bytes "
        "FROM deploy_versions WHERE project_slug=?"
    )
    params: list[Any] = [slug]
    if stage_code:
        sql += " AND stage_code=?"
        params.append(_validate_stage(stage_code))
    sql += " ORDER BY version_serial DESC"
    return [dict(row) for row in con.execute(sql, params).fetchall()]


def get_version(con: sqlite3.Connection, project_slug: str, version_serial: int,
                stage_code: str | None = None) -> dict[str, Any] | None:
    slug = _validate_slug(project_slug)
    sql = "SELECT * FROM deploy_versions WHERE project_slug=? AND version_serial=?"
    params: list[Any] = [slug, int(version_serial)]
    if stage_code:
        sql += " AND stage_code=?"
        params.append(_validate_stage(stage_code))
    row = con.execute(sql, params).fetchone()
    if not row:
        return None
    item = dict(row)
    item["config_snapshot"] = json.loads(item.get("config_snapshot") or "{}")
    return item


def version_events(con: sqlite3.Connection, project_slug: str, limit: int = 50) -> list[dict[str, Any]]:
    rows = con.execute(
        "SELECT created_at,version_serial,version_label,event,actor,detail_json "
        "FROM deploy_version_events WHERE project_slug=? ORDER BY id DESC LIMIT ?",
        (_validate_slug(project_slug), int(limit)),
    ).fetchall()
    out = []
    for row in rows:
        item = dict(row)
        try:
            item["detail"] = json.loads(item.pop("detail_json") or "{}")
        except Exception:
            item["detail"] = {}
        out.append(item)
    return out
