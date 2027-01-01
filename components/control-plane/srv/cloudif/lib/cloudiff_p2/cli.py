"""CLI do pacote P2/P3 (JSON no stdout; sem imprimir segredos)."""
from __future__ import annotations

import argparse
import json
import os
import sys
from pathlib import Path
from typing import Any

from . import acl, backups, capacity, export_import, metrics, schedules, versions
from .common import connect, now_epoch, openbao_configured, transaction
from .schema import ensure_schema


def _out(payload: Any) -> int:
    print(json.dumps(payload, ensure_ascii=False, default=str))
    return 0 if not isinstance(payload, dict) or payload.get("ok", True) else 1


def _load_json_arg(path: str | None, inline: str | None) -> Any:
    if path:
        return json.loads(Path(path).read_text(encoding="utf-8"))
    if inline:
        return json.loads(inline)
    return {}


def _passphrase(args: argparse.Namespace) -> str:
    if getattr(args, "passphrase_file", None):
        return Path(args.passphrase_file).read_text(encoding="utf-8").strip()
    env_name = getattr(args, "passphrase_env", None) or "CLOUDIFF_BUNDLE_PASSPHRASE"
    value = os.environ.get(env_name, "")
    if not value:
        raise export_import.ExportError(
            "passphrase_missing", f"defina a passphrase em env {env_name} ou --passphrase-file", 400
        )
    return value


def _subject(args: argparse.Namespace) -> Any:
    if getattr(args, "subject_json", None):
        return json.loads(args.subject_json)
    return args.subject


def build_parser() -> argparse.ArgumentParser:
    parser = argparse.ArgumentParser(prog="cloudiff-p2", description="CloudIFF P2/P3 toolkit")
    parser.add_argument("--db", default=os.environ.get("CLOUDIF_PORTAL_DB", ""))
    sub = parser.add_subparsers(dest="command", required=True)

    sub.add_parser("migrate", help="cria schema aditivo P2/P3 (idempotente)")
    sub.add_parser("status", help="resumo do pacote/schema")

    # versions ---------------------------------------------------------------
    ver = sub.add_parser("version", help="versionamento/rollback")
    ver_sub = ver.add_subparsers(dest="subaction", required=True)
    snap = ver_sub.add_parser("snapshot")
    snap.add_argument("--project", required=True)
    snap.add_argument("--stage", required=True, choices=["W", "H", "P"])
    snap.add_argument("--commit", default="")
    snap.add_argument("--image", default="")
    snap.add_argument("--digest", default="")
    snap.add_argument("--config-file")
    snap.add_argument("--config-json")
    snap.add_argument("--openbao-ref", default="")
    snap.add_argument("--actor", default="")
    snap.add_argument("--notes", default="")
    snap.add_argument("--activate", action="store_true")
    snap.add_argument("--amr", default="")
    lst = ver_sub.add_parser("list")
    lst.add_argument("--project", required=True)
    lst.add_argument("--stage", choices=["W", "H", "P"])
    get = ver_sub.add_parser("get")
    get.add_argument("--project", required=True)
    get.add_argument("--serial", type=int, required=True)
    get.add_argument("--stage", choices=["W", "H", "P"])
    act = ver_sub.add_parser("activate")
    act.add_argument("--project", required=True)
    act.add_argument("--stage", required=True, choices=["W", "H", "P"])
    act.add_argument("--serial", type=int, required=True)
    act.add_argument("--actor", required=True)
    act.add_argument("--amr", default="")
    act.add_argument("--dry-run", action="store_true",
                     help="só planeja o repoint real (não altera DB/runtime)")
    act.add_argument("--repoint", action="store_true",
                     help="executa o repoint real H/P pelo mecanismo oficial (canário/teste)")
    rb = ver_sub.add_parser("rollback")
    rb.add_argument("--project", required=True)
    rb.add_argument("--stage", required=True, choices=["W", "H", "P"])
    rb.add_argument("--actor", required=True)
    rb.add_argument("--to", type=int)
    rb.add_argument("--amr", default="")
    rb.add_argument("--dry-run", action="store_true",
                    help="só planeja o repoint real (não altera DB/runtime)")
    rb.add_argument("--repoint", action="store_true",
                    help="executa o repoint real H/P pelo mecanismo oficial (canário/teste)")
    ev = ver_sub.add_parser("events")
    ev.add_argument("--project", required=True)
    ev.add_argument("--limit", type=int, default=50)

    # backups ----------------------------------------------------------------
    bak = sub.add_parser("backup", help="backups/restore")
    bak_sub = bak.add_subparsers(dest="subaction", required=True)
    dst = bak_sub.add_parser("destination-add")
    dst.add_argument("--name", required=True)
    dst.add_argument("--kind", default="s3")
    dst.add_argument("--endpoint", default="")
    dst.add_argument("--bucket", default="")
    dst.add_argument("--region", default="")
    dst.add_argument("--prefix", default="")
    dst.add_argument("--credentials-ref", required=True)
    dst.add_argument("--created-by", default="")
    dstl = bak_sub.add_parser("destinations")
    pol = bak_sub.add_parser("policy-set")
    pol.add_argument("--project", required=True)
    pol.add_argument("--enabled", action="store_true")
    pol.add_argument("--disabled", action="store_true")
    pol.add_argument("--cron", default="0 3 * * *")
    pol.add_argument("--timezone", default="UTC")
    pol.add_argument("--keep", type=int, default=7)
    pol.add_argument("--kinds", default="database")
    pol.add_argument("--destination-id", type=int)
    pol.add_argument("--prefix", default="")
    pol.add_argument("--updated-by", default="")
    polg = bak_sub.add_parser("policy-get")
    polg.add_argument("--project", required=True)
    rec = bak_sub.add_parser("record")
    rec.add_argument("--project", required=True)
    rec.add_argument("--kind", default="database")
    rec.add_argument("--filename", required=True)
    rec.add_argument("--size", type=int, default=0)
    rec.add_argument("--sha256", default="")
    rec.add_argument("--destination-id", type=int)
    rec.add_argument("--object-key", default="")
    rec.add_argument("--created-by", default="")
    rec.add_argument("--status", default="ok")
    rec.add_argument("--verified", action="store_true")
    recl = bak_sub.add_parser("list")
    recl.add_argument("--project")
    recl.add_argument("--all", action="store_true")
    prune = bak_sub.add_parser("prune")
    prune.add_argument("--project")
    prune.add_argument("--kind")
    prune.add_argument("--keep", type=int)
    rp = bak_sub.add_parser("restore-plan")
    rp.add_argument("--id", type=int, required=True)
    rp.add_argument("--target", default="")
    rp.add_argument("--requested-by", default="")
    rp.add_argument("--skip-cred-check", action="store_true")
    rf = bak_sub.add_parser("restore-finish")
    rf.add_argument("--job", type=int, required=True)
    rf.add_argument("--status", required=True)
    drill = bak_sub.add_parser("drill")
    drill.add_argument("--project", required=True)
    drill.add_argument("--backup-id", type=int)
    drill.add_argument("--restore-job-id", type=int)
    drill.add_argument("--status", required=True)

    # metrics ----------------------------------------------------------------
    met = sub.add_parser("metrics", help="rollups/retenção")
    met_sub = met.add_subparsers(dest="subaction", required=True)
    ing = met_sub.add_parser("ingest")
    ing.add_argument("--from-cache", action="store_true")
    ing.add_argument("--node")
    ing.add_argument("--payload-file")
    ing.add_argument("--ts")
    ing.add_argument("--known-projects", default="")
    roll = met_sub.add_parser("rollup")
    roll.add_argument("--now", type=int)
    q = met_sub.add_parser("query")
    q.add_argument("--metric", required=True)
    q.add_argument("--node")
    q.add_argument("--project", default="")
    q.add_argument("--kind", default="1m")
    q.add_argument("--since")
    q.add_argument("--limit", type=int, default=200)
    met_sub.add_parser("summary")
    lp = met_sub.add_parser("latest-projects")
    lp.add_argument("--metric", default="containers.running")

    # capacity ---------------------------------------------------------------
    cap = sub.add_parser("capacity", help="capacity check")
    cap_sub = cap.add_subparsers(dest="subaction", required=True)
    cc = cap_sub.add_parser("check")
    cc.add_argument("--node", required=True)
    cc.add_argument("--project", default="")
    cc.add_argument("--stage", default="W")
    cc.add_argument("--services", type=int, default=1)
    cc.add_argument("--ram-mb", type=float)
    cc.add_argument("--disk-gb", type=float)
    cc.add_argument("--subnet-ips", type=int)

    # acl --------------------------------------------------------------------
    aclp = sub.add_parser("acl", help="ACL ação×recurso")
    acl_sub = aclp.add_subparsers(dest="subaction", required=True)
    chk = acl_sub.add_parser("check")
    chk.add_argument("--subject")
    chk.add_argument("--subject-json")
    chk.add_argument("--action", dest="acl_action", required=True)
    chk.add_argument("--resource-type", required=True)
    chk.add_argument("--resource-id", default="*")
    chk.add_argument("--project", default="")
    chk.add_argument("--amr", default="")
    chk.add_argument("--no-record", action="store_true")
    gr = acl_sub.add_parser("grant")
    gr.add_argument("--subject-type", required=True, choices=["user", "group", "api_key"])
    gr.add_argument("--subject", required=True)
    gr.add_argument("--resource-type", required=True)
    gr.add_argument("--resource-id", default="*")
    gr.add_argument("--actions", required=True)
    gr.add_argument("--role", default="")
    gr.add_argument("--created-by", default="")
    rv = acl_sub.add_parser("revoke-grant")
    rv.add_argument("--subject-type", required=True)
    rv.add_argument("--subject", required=True)
    rv.add_argument("--resource-type", required=True)
    rv.add_argument("--resource-id", default="*")
    at = acl_sub.add_parser("audit")
    at.add_argument("--limit", type=int, default=50)

    # apikeys ----------------------------------------------------------------
    key = sub.add_parser("apikey", help="API keys escopadas")
    key_sub = key.add_subparsers(dest="subaction", required=True)
    kc = key_sub.add_parser("create")
    kc.add_argument("--name", required=True)
    kc.add_argument("--owner", required=True)
    kc.add_argument("--scopes", required=True)
    kc.add_argument("--project-scope", default="*")
    kc.add_argument("--ttl-days", type=int)
    kc.add_argument("--expires-at")
    kc.add_argument("--two-factor-attested", action="store_true")
    kc.add_argument("--actor", default="")
    kv = key_sub.add_parser("verify")
    kv.add_argument("--secret", default="")
    kv.add_argument("--secret-env", default="CLOUDIFF_API_KEY")
    kv.add_argument("--action", dest="key_action")
    kv.add_argument("--resource-type", default="project")
    kv.add_argument("--resource-id", default="*")
    kv.add_argument("--project", default="")
    kr = key_sub.add_parser("revoke")
    kr.add_argument("--key-id", required=True)
    kr.add_argument("--actor", default="")
    key_sub.add_parser("list")
    sec = sub.add_parser("security", help="2FA por usuário")
    sec_sub = sec.add_subparsers(dest="subaction", required=True)
    ss = sec_sub.add_parser("set")
    ss.add_argument("--username", required=True)
    ss.add_argument("--totp", action="store_true")
    ss.add_argument("--webauthn-count", type=int, default=0)
    ss.add_argument("--require-2fa", action="store_true", default=True)

    # schedules --------------------------------------------------------------
    sch = sub.add_parser("schedule", help="schedules declarativos")
    sch_sub = sch.add_subparsers(dest="subaction", required=True)
    su = sch_sub.add_parser("upsert")
    su.add_argument("--spec-file")
    su.add_argument("--spec-json")
    su.add_argument("--actor", default="")
    su.add_argument("--is-admin", action="store_true")
    sl = sch_sub.add_parser("list")
    sl.add_argument("--project")
    sd = sch_sub.add_parser("due")
    sd.add_argument("--now")
    sr = sch_sub.add_parser("run")
    sr.add_argument("--now")
    sr.add_argument("--apply", action="store_true")
    sr.add_argument("--executor", choices=["none", "sandbox"], default="sandbox",
                    help="executor real quando --apply (default sandbox; none mantém sem_executor)")
    sr.add_argument("--actor", default="")
    sr.add_argument("--is-admin", action="store_true")
    sr1 = sch_sub.add_parser("run-one")
    sr1.add_argument("--project", required=True)
    sr1.add_argument("--name", required=True)
    sr1.add_argument("--now")
    sr1.add_argument("--apply", action="store_true")
    sr1.add_argument("--executor", choices=["none", "sandbox"], default="sandbox")
    sr1.add_argument("--actor", default="")
    sr1.add_argument("--is-admin", action="store_true")
    sd2 = sch_sub.add_parser("delete")
    sd2.add_argument("--project", required=True)
    sd2.add_argument("--name", required=True)
    sh = sch_sub.add_parser("history")
    sh.add_argument("--schedule-id", type=int)
    sh.add_argument("--limit", type=int, default=50)
    nxt = sch_sub.add_parser("next")
    nxt.add_argument("--cron", required=True)
    nxt.add_argument("--timezone", default="UTC")
    nxt.add_argument("--after")

    # export/import ----------------------------------------------------------
    exp = sub.add_parser("export", help="exporta bundle .dokploy (sem segredos)")
    exp.add_argument("--project", required=True)
    exp.add_argument("--out", required=True)
    exp.add_argument("--actor", default="")
    exp.add_argument("--passphrase-env", default="CLOUDIFF_BUNDLE_PASSPHRASE")
    exp.add_argument("--passphrase-file")
    exp.add_argument("--format", default=export_import.EXPORT_FORMAT, dest="format_name")
    imp = sub.add_parser("import", help="importa bundle .dokploy")
    imp.add_argument("--in", dest="in_path", required=True)
    imp.add_argument("--actor", default="")
    imp.add_argument("--apply", action="store_true")
    imp.add_argument("--passphrase-env", default="CLOUDIFF_BUNDLE_PASSPHRASE")
    imp.add_argument("--passphrase-file")
    return parser


def main(argv: list[str] | None = None) -> int:
    parser = build_parser()
    args = parser.parse_args(argv)
    db = args.db or None
    try:
        con = connect(db)
        if args.command == "migrate":
            result = ensure_schema(con)
            return _out(result)
        if args.command == "status":
            version = con.execute("SELECT value FROM p2_meta WHERE key='schema_version'").fetchone()
            tables = [r[0] for r in con.execute(
                "SELECT name FROM sqlite_master WHERE type='table' AND (name LIKE 'p2_%' OR name IN "
                "('deploy_versions','deploy_version_events','backup_destinations','backup_policies',"
                "'backup_artifacts','restore_jobs','restore_drills','metric_samples','metric_rollups',"
                "'capacity_checks','acl_grants','acl_audit','api_keys','user_security','schedules',"
                "'schedule_runs','bundle_imports')) ORDER BY name").fetchall()]
            return _out({"ok": True, "schema_version": version[0] if version else "",
                         "openbao_configured": openbao_configured(), "tables": tables})

        if args.command == "version":
            amr = [x for x in (args.amr or "").replace("|", ",").split(",") if x] if hasattr(args, "amr") else []
            if args.subaction == "snapshot":
                config = _load_json_arg(args.config_file, args.config_json)
                return _out(versions.create_version(
                    con, args.project, args.stage, commit_sha=args.commit, image=args.image,
                    image_digest=args.digest, raw_config=config, actor=args.actor,
                    notes=args.notes, openbao_ref=args.openbao_ref,
                    activate=args.activate, amr=amr))
            if args.subaction == "list":
                return _out({"ok": True, "versions": versions.list_versions(con, args.project, args.stage)})
            if args.subaction == "get":
                item = versions.get_version(con, args.project, args.serial, args.stage)
                return _out({"ok": bool(item), "version": item} if item else {"ok": False, "code": "version_not_found"})
            if args.subaction == "activate":
                return _out(versions.activate_version(con, args.project, args.stage, args.serial,
                                                       args.actor, amr=amr,
                                                       dry_run=bool(getattr(args, "dry_run", False)),
                                                       repoint=True if getattr(args, "repoint", False) else False))
            if args.subaction == "rollback":
                return _out(versions.rollback(con, args.project, args.stage, args.actor,
                                               to_serial=args.to, amr=amr,
                                               dry_run=bool(getattr(args, "dry_run", False)),
                                               repoint=True if getattr(args, "repoint", False) else False))
            if args.subaction == "events":
                return _out({"ok": True, "events": versions.version_events(con, args.project, args.limit)})

        if args.command == "backup":
            if args.subaction == "destination-add":
                return _out(backups.register_destination(
                    con, name=args.name, kind=args.kind, endpoint=args.endpoint, bucket=args.bucket,
                    region=args.region, prefix=args.prefix, credentials_ref=args.credentials_ref,
                    created_by=args.created_by))
            if args.subaction == "destinations":
                return _out({"ok": True, "destinations": backups.list_destinations(con)})
            if args.subaction == "policy-set":
                return _out(backups.set_policy(
                    con, args.project, enabled=not args.disabled, cron=args.cron,
                    timezone=args.timezone, keep_latest_count=args.keep,
                    kinds=[k.strip() for k in args.kinds.split(",") if k.strip()],
                    destination_id=args.destination_id, prefix=args.prefix, updated_by=args.updated_by))
            if args.subaction == "policy-get":
                return _out({"ok": True, "policy": backups.get_policy(con, args.project)})
            if args.subaction == "record":
                return _out(backups.record_backup(
                    con, args.project, kind=args.kind, filename=args.filename, size_bytes=args.size,
                    sha256=args.sha256, destination_id=args.destination_id, object_key=args.object_key,
                    created_by=args.created_by, status=args.status, verified=args.verified))
            if args.subaction == "list":
                return _out({"ok": True, "backups": backups.list_backups(con, args.project, args.all)})
            if args.subaction == "prune":
                if args.project:
                    return _out(backups.apply_retention(con, args.project, kind=args.kind,
                                                        keep_latest_count=args.keep))
                return _out(backups.apply_all_retentions(con))
            if args.subaction == "restore-plan":
                return _out(backups.plan_restore(
                    con, args.id, target=args.target, requested_by=args.requested_by,
                    verify_credentials=not args.skip_cred_check))
            if args.subaction == "restore-finish":
                return _out(backups.finish_restore(con, args.job, status=args.status))
            if args.subaction == "drill":
                return _out(backups.record_restore_drill(
                    con, backup_id=args.backup_id, restore_job_id=args.restore_job_id,
                    project_slug=args.project, status=args.status))

        if args.command == "metrics":
            projects = [p.strip() for p in (getattr(args, "known_projects", "") or "").split(",") if p.strip()]
            if args.subaction == "ingest":
                if args.from_cache:
                    return _out(metrics.ingest_from_cache(con, known_projects=projects or None))
                payload = json.loads(Path(args.payload_file).read_text(encoding="utf-8")) if args.payload_file else {}
                return _out(metrics.ingest_node_snapshot(con, args.node, payload, ts=args.ts,
                                                          known_projects=projects or None))
            if args.subaction == "rollup":
                return _out(metrics.rollup(con, now=args.now))
            if args.subaction == "query":
                return _out({"ok": True, "series": metrics.query_series(
                    con, node=args.node, metric=args.metric, project=args.project,
                    kind=args.kind, since=args.since, limit=args.limit)})
            if args.subaction == "summary":
                return _out(metrics.summary(con))
            if args.subaction == "latest-projects":
                return _out({"ok": True, "projects": metrics.latest_per_project(con, args.metric)})

        if args.command == "capacity":
            need = {}
            if args.ram_mb is not None:
                need["ram_mb"] = args.ram_mb
            if args.disk_gb is not None:
                need["disk_gb"] = args.disk_gb
            if args.subnet_ips is not None:
                need["subnet_ips"] = args.subnet_ips
            if need:
                return _out(capacity.check_node(con, args.node, need, project_slug=args.project,
                                                stage_code=args.stage))
            return _out(capacity.check_slot(con, args.node, project_slug=args.project,
                                            stage_code=args.stage, services=args.services))

        if args.command == "acl":
            if args.subaction == "check":
                amr = [x for x in (args.amr or "").replace("|", ",").split(",") if x]
                return _out(acl.authorize(con, _subject(args), args.acl_action,
                                          args.resource_type, args.resource_id,
                                          project_slug=args.project, amr=amr, record=not args.no_record))
            if args.subaction == "grant":
                return _out(acl.grant(con, subject_type=args.subject_type, subject=args.subject,
                                      resource_type=args.resource_type, resource_id=args.resource_id,
                                      actions=[a.strip() for a in args.actions.split(",") if a.strip()],
                                      role=args.role, created_by=args.created_by))
            if args.subaction == "revoke-grant":
                return _out(acl.revoke_grant(con, subject_type=args.subject_type, subject=args.subject,
                                              resource_type=args.resource_type, resource_id=args.resource_id))
            if args.subaction == "audit":
                return _out({"ok": True, "audit": acl.audit_tail(con, args.limit)})

        if args.command == "apikey":
            if args.subaction == "create":
                expires_at = args.expires_at
                if args.ttl_days:
                    from datetime import datetime, timedelta, timezone

                    expires_at = (datetime.now(timezone.utc) + timedelta(days=args.ttl_days)).replace(
                        microsecond=0).isoformat().replace("+00:00", "Z")
                return _out(acl.create_api_key(
                    con, name=args.name, owner=args.owner,
                    scopes=[s.strip() for s in args.scopes.split(",") if s.strip()],
                    project_scope=args.project_scope, expires_at=expires_at,
                    two_factor_attested=args.two_factor_attested, actor=args.actor))
            if args.subaction == "verify":
                secret = args.secret or os.environ.get(args.secret_env, "")
                if args.key_action:
                    return _out(acl.authorize_api_key(
                        con, secret, args.key_action, args.resource_type, args.resource_id,
                        project_slug=args.project))
                return _out({"ok": True, "key": acl.verify_api_key(con, secret)})
            if args.subaction == "revoke":
                return _out(acl.revoke_api_key(con, args.key_id, args.actor))
            if args.subaction == "list":
                return _out({"ok": True, "keys": acl.list_api_keys(con)})

        if args.command == "security":
            if args.subaction == "set":
                return _out(acl.set_user_security(con, args.username, totp_enrolled=args.totp,
                                                   webauthn_count=args.webauthn_count,
                                                   require_2fa=args.require_2fa))

        if args.command == "schedule":
            if args.subaction == "upsert":
                spec = _load_json_arg(args.spec_file, args.spec_json)
                return _out(schedules.upsert_schedule(con, spec, actor=args.actor, is_admin=args.is_admin))
            if args.subaction == "list":
                return _out({"ok": True, "schedules": schedules.list_schedules(con, args.project)})
            if args.subaction == "due":
                return _out({"ok": True, "due": schedules.due_schedules(con, args.now)})
            if args.subaction == "run":
                from .executor import build_executor
                return _out(schedules.run_due(con, now=args.now, apply=args.apply, actor=args.actor,
                                               is_admin=args.is_admin,
                                               executor=build_executor(args.executor)))
            if args.subaction == "run-one":
                from .executor import build_executor
                return _out(schedules.run_schedule_now(
                    con, args.project, args.name, now=args.now, apply=args.apply,
                    actor=args.actor, is_admin=args.is_admin,
                    executor=build_executor(args.executor)))
            if args.subaction == "delete":
                return _out(schedules.delete_schedule(con, args.project, args.name))
            if args.subaction == "history":
                return _out({"ok": True, "runs": schedules.run_history(con, args.schedule_id, args.limit)})
            if args.subaction == "next":
                return _out({"ok": True, "next_run_at": schedules.next_run_iso(args.cron, args.after, args.timezone)})

        if args.command == "export":
            passphrase = _passphrase(args)
            result = export_import.export_bundle(con, args.project, passphrase,
                                                 exported_by=args.actor, format_name=args.format_name)
            Path(args.out).write_text(json.dumps(result["envelope"], separators=(",", ":")), encoding="utf-8")
            return _out({k: v for k, v in result.items() if k != "envelope"} | {"out": args.out})

        if args.command == "import":
            passphrase = _passphrase(args)
            envelope = json.loads(Path(args.in_path).read_text(encoding="utf-8"))
            return _out(export_import.import_bundle(con, envelope, passphrase, actor=args.actor,
                                                     dry_run=not args.apply))
    except Exception as exc:  # JSON error, no traceback (avoid leaking secrets)
        if hasattr(exc, "as_dict"):
            return _out(exc.as_dict())
        return _out({"ok": False, "code": "error", "message": f"{type(exc).__name__}: {str(exc)[:300]}"})
    finally:
        try:
            con.close()
        except Exception:
            pass
    return _out({"ok": False, "code": "unknown_command"})


if __name__ == "__main__":
    sys.exit(main())
