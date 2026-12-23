#!/usr/bin/env python3
"""Event-driven preview triggers for CloudIFF.

Receives a validated Forgejo/GitHub push event (normally forwarded by
forja-agent after HMAC verification on `/webhook/forgejo/<slug>`) and maps it
to the official preview lifecycle:

* ``refs/heads/main`` -> ``ensure_preview`` for the canonical W main preview,
  but only for projects whose preview is managed by the Portal/Komodo agent.
  Artifact-linked canonical previews (e.g. sgrep-v2) are skipped so they keep
  their own artifact pipeline; source-incomplete projects are skipped too.
* any other branch -> ``preview_slot_materialize`` for the active branch slot
  of that branch. It never creates a new slot (branch previews are created by
  users as needed), never revives expired slots and never touches W1.

Fila (P1-B): todo enfileiramento passa por ``preview_queue.enqueue_preview_job``
(dedupe ``(projeto, branch, commit)`` em coluna própria, supersede/cancelamento do
commit antigo no mesmo slot, nó de execução) e ``watch_paths`` por projeto pode
bloquear o rebuild quando o push não toca os paths configurados
(``action=watch_paths_skip``).

The module is intentionally small and dependency-free; the HTTP route lives in
`cloudif-admin-portal-base.py` (internal token protected) and the preview
lifecycle remains in `cloudif_portal_publications.py` / `preview_slots.py`.
"""
from __future__ import annotations

import hmac
import json
import os
import re
import sqlite3
import time
from pathlib import Path
from typing import Any, Callable

DB = "/var/lib/cloudif/portal/cloudif-portal.db"
SLUG_RE = re.compile(r"^[a-z0-9][a-z0-9-]{0,62}$")
TRIGGER_TOKEN_ENV = "CLOUDIF_PREVIEW_TRIGGER_TOKEN"
TRIGGER_TOKEN_FILE = "/etc/cloudif/portal.env"
SERVICE_USER = {
    "username": "forgejo-webhook",
    "email": "",
    "groups": ["cloudif-tenants-admin"],
    "admin": True,
    "professor": False,
}


def _env_file(path: str = TRIGGER_TOKEN_FILE) -> dict[str, str]:
    values: dict[str, str] = {}
    try:
        for line in Path(path).read_text(errors="ignore").splitlines():
            text = line.strip()
            if text and not text.startswith("#") and "=" in text:
                key, value = text.split("=", 1)
                values[key.strip()] = value.strip().strip("\"'")
    except OSError:
        pass
    return values


def expected_token() -> str:
    token = str(os.environ.get(TRIGGER_TOKEN_ENV) or "").strip()
    if token:
        return token
    return str(_env_file().get(TRIGGER_TOKEN_ENV) or "").strip()


def request_authorized(headers: Any, client_ip: str = "", *, token: str | None = None) -> bool:
    """Fail-closed bearer token check for the internal trigger endpoint."""
    expected = str(token if token is not None else expected_token()).strip()
    if not expected:
        return False
    provided = ""
    authorization = str(headers.get("Authorization") or "").strip()
    if authorization.lower().startswith("bearer "):
        provided = authorization[7:].strip()
    if not provided:
        provided = str(headers.get("X-CloudIF-Token") or "").strip()
    return bool(provided) and hmac.compare_digest(provided, expected)


def _db_path(db_path: str | None = None) -> str:
    return str(db_path or os.environ.get("CLOUDIF_PORTAL_DB") or DB)


def _connect(db_path: str | None = None) -> sqlite3.Connection:
    con = sqlite3.connect(_db_path(db_path), timeout=15)
    con.row_factory = sqlite3.Row
    con.execute("pragma busy_timeout=15000")
    return con


def _json_loads(value: Any, default: Any = None) -> Any:
    if isinstance(value, (dict, list)):
        return value
    try:
        return json.loads(value or "")
    except Exception:
        return default


def _payload_dict(payload: Any) -> dict[str, Any]:
    if not isinstance(payload, dict):
        raise ValueError("invalid_json_object")
    return payload


def _normalize_branch(value: Any) -> str:
    branch = str(value or "").strip()
    if branch.startswith("refs/heads/"):
        branch = branch[len("refs/heads/"):]
    return branch


def _preview_view(result: Any) -> dict[str, Any]:
    if not isinstance(result, dict):
        return {"ok": bool(result)}
    keys = (
        "ok", "configured", "healthy", "generation", "stageCode", "url",
        "runtimeKind", "sourceMode", "sourceCommit", "message", "deduplicated",
        "branch", "status", "container", "bridge",
    )
    view = {key: result.get(key) for key in keys if key in result}
    publisher = result.get("publisher")
    if isinstance(publisher, dict):
        view["publisher"] = {"ok": bool(publisher.get("ok"))}
    view.setdefault("secretValuesIncluded", False)
    return view


def _trigger_main(con: sqlite3.Connection, slug: str,
                  ensure_fn: Callable[[str, dict[str, Any]], Any] | None = None) -> tuple[int, dict[str, Any]]:
    import preview_slots as ps
    import cloudif_portal_publications as publications

    canonical = ps.canonical_slot_row(con, slug)
    if canonical and str(canonical.get("source_mode") or "") == "artifact-linked":
        return 200, {
            "ok": True, "queued": False, "action": "artifact_linked_skip",
            "project": slug, "branch": "main",
            "message": "W1 artifact-linked é atualizado pelo pipeline de artefato; ensure genérico ignorado.",
            "secretValuesIncluded": False,
        }
    try:
        current = publications.preview_status(slug, SERVICE_USER)
    except Exception as exc:
        current = {"configured": False, "error": type(exc).__name__}
    if not current.get("configured"):
        return 200, {
            "ok": True, "queued": False, "action": "main_preview_not_configured",
            "project": slug, "branch": "main",
            "previewStatus": _preview_view(current),
            "secretValuesIncluded": False,
        }
    runner = ensure_fn or publications.ensure_preview
    try:
        result = runner(slug, SERVICE_USER)
    except Exception as exc:
        return 502, {
            "ok": False, "queued": False, "action": "ensure_preview_failed",
            "project": slug, "branch": "main",
            "error": type(exc).__name__, "message": str(exc)[:240],
            "secretValuesIncluded": False,
        }
    view = _preview_view(result)
    if not view.get("ok", True):
        return 502, {
            "ok": False, "queued": False, "action": "ensure_preview_failed",
            "project": slug, "branch": "main", "preview": view,
            "secretValuesIncluded": False,
        }
    return 200, {
        "ok": True, "queued": True, "action": "ensure_preview",
        "project": slug, "branch": "main", "preview": view,
        "secretValuesIncluded": False,
    }


def _trigger_branch(con: sqlite3.Connection, slug: str, branch: str, commit: str,
                    *, source: str = "", delivery: str = "", repository: str = "",
                    now: float | None = None) -> tuple[int, dict[str, Any]]:
    """Push em branch: materializa o slot ATIVO da branch com lock/dedupe (projeto, branch, commit).

    Feedback sempre com URL/commit/stageCode/labels. Nunca cria slot, nunca revive expirado
    (inclusive o que já venceu pelo relógio mas ainda não foi varrido pelo reaper).
    """
    import preview_slots as ps
    import slot_reads

    try:
        ps.require_enabled()
    except ps.PreviewSlotError as error:
        return error.status, error.body()

    canonical = ps.canonical_slot_row(con, slug)
    canonical_ref = str((canonical or {}).get("source_ref") or "")
    try:
        branch = ps.validate_branch(branch, canonical_ref=canonical_ref)
        commit = ps.validate_commit(commit)
    except ps.PreviewSlotError as error:
        return error.status, error.body()

    stamp = time.time() if now is None else float(now)
    ps.begin_immediate(con)
    try:
        rows = con.execute(
            "select * from project_preview_slots where project_slug=? and kind='branch' "
            "and source_ref=? order by slot", (slug, branch),
        ).fetchall()
        row = None
        for item in rows:
            data = dict(item)
            if ps.effective_status(data, stamp) in ps.ACTIVE_STATUSES:
                row = data
                break
        if row is None:
            con.rollback()
            return 200, {
                "ok": True, "queued": False, "action": "no_active_branch_preview",
                "project": slug, "branch": branch,
                "message": "Nenhum preview ativo para a branch; nada a materializar.",
                "secretValuesIncluded": False,
            }
        slot = int(row["slot"])
        stage = str(row.get("stage_code") or ps.stage_code(slot))
        url = str(row.get("url") or "")
        hostname = str(row.get("hostname") or "")
        labels = ps.slot_labels(con, slug, slot)
        status = str(row.get("status") or "")
        current_commit = str(row.get("source_commit") or "")
        target_commit = commit or current_commit
        dedupe_key = f"{slug}:{branch}:{target_commit}"

        if commit and current_commit == commit and status in ("online", "degraded"):
            con.rollback()
            return 200, {
                "ok": True, "queued": False, "action": "already_at_commit",
                "project": slug, "branch": branch, "slot": slot, "stageCode": stage,
                "commit": commit, "status": status, "url": url, "hostname": hostname,
                "labels": labels, "dedupeKey": dedupe_key, "deduplicated": True,
                "secretValuesIncluded": False,
            }

        queued_jobs: list[tuple[dict[str, Any], dict[str, Any]]] = []
        for job in con.execute(
            "select id,operation,status,detail_json from publication_jobs where project_slug=? "
            "and operation in ('preview_slot_create','preview_slot_materialize') "
            "and status in ('queued','running') order by id desc limit 25",
            (slug,),
        ):
            detail = _json_loads(job["detail_json"], {})
            if not isinstance(detail, dict):
                continue
            if int(detail.get("slot") or 0) != slot:
                continue
            detail_branch = str(detail.get("branch") or "").strip()
            if detail_branch and detail_branch != branch:
                continue
            queued_jobs.append((dict(job), detail))
        for job, detail in queued_jobs:
            job_commit = str(detail.get("commit") or "").strip().lower()
            same = (job_commit == target_commit) if target_commit else not job_commit
            if not same:
                continue
            con.rollback()
            return 200, {
                "ok": True, "queued": True, "action": "already_queued",
                "deduplicated": True, "project": slug, "branch": branch, "slot": slot,
                "stageCode": stage, "commit": target_commit, "url": url, "hostname": hostname,
                "labels": labels, "dedupeKey": dedupe_key,
                "jobOperation": str(job.get("operation") or ""),
                "jobId": int(job["id"]), "jobStatus": str(job["status"] or ""),
                "secretValuesIncluded": False,
            }

        try:
            access = ps.project_access(con, slug, SERVICE_USER)
            ps._require_write(access)
            slot_reads.assert_provenance(row)
            ps._require_manage(con, access, row)
        except ps.PreviewSlotError as error:
            con.rollback()
            return error.status, error.body()
        except slot_reads.SlotReadError as error:
            con.rollback()
            return error.status, {
                "ok": False, "error": {"code": error.code, "message": error.message},
                "effectsExecuted": False, "secretValuesIncluded": False,
            }

        superseded = [int(job["id"]) for job, _ in queued_jobs
                      if str(job.get("operation") or "") == "preview_slot_materialize"]
        detail = {
            "slot": slot, "stage_code": stage, "branch": branch,
            "commit": target_commit, "previous_ref": str(row.get("source_ref") or ""),
            "previous_commit": current_commit,
            "requested_by": "forgejo-webhook", "source": source or "forgejo-webhook",
            "delivery": delivery, "repository": repository,
            "url": url, "hostname": hostname, "labels": labels,
            "dedupe_key": dedupe_key, "supersedes_job_ids": superseded,
        }
        actor = "forgejo-webhook"
        import preview_queue as _pq
        queued = _pq.enqueue_preview_job(
            con, project=slug, actor=actor, operation="preview_slot_materialize",
            step="queued", message=f"Rematerializar W{slot} na branch {branch} (push)",
            detail=detail, branch=branch, commit=target_commit, now=now,
        )
        job = int(queued["jobId"])
        superseded = sorted(set(superseded) | set(queued.get("superseded") or []))
        cancel_running = list(queued.get("cancelRequestedRunning") or [])
        queue_node = str(queued.get("node") or "")
        ps.record_event(con, project=slug, slot=slot, operation="preview_slot_materialize",
                        actor=actor, detail=detail, now=now)
        con.execute(
            "update project_preview_slots set source_ref=?, "
            "source_commit=coalesce(nullif(?,''),source_commit), "
            "status='provisioning', message=?, revision=revision+1 "
            "where project_slug=? and slot=? and kind='branch'",
            (branch, commit, f"Rematerializando na branch {branch} (push)", slug, slot),
        )
        con.commit()
    except Exception:
        con.rollback()
        raise
    return 202, {
        "ok": True, "queued": True, "action": "materialize_branch_preview",
        "project": slug, "slot": slot, "stageCode": stage,
        "branch": branch, "commit": target_commit, "status": "provisioning",
        "url": url, "hostname": hostname, "labels": labels, "dedupeKey": dedupe_key,
        "jobId": job, "supersededJobIds": superseded,
        "cancelRequestedRunningIds": cancel_running, "node": queue_node,
        "message": f"Job enfileirado para o slot W{slot}; acompanhe por jobId.",
        "source": source or "forgejo-webhook", "delivery": delivery,
        "repository": repository, "effectsExecuted": False,
        "secretValuesIncluded": False,
    }


def _changed_paths_from(payload: dict[str, Any]) -> list[str]:
    """Aceita as chaves usadas pelos chamadores (snake_case, camelCase, `paths`)."""
    import preview_queue as _pq

    for key in ("changed_paths", "changedPaths", "paths", "files"):
        value = payload.get(key)
        if value:
            return _pq.normalize_watch_paths(value)
    commits = payload.get("commits")
    paths: list[str] = []
    if isinstance(commits, list):
        for item in commits:
            if not isinstance(item, dict):
                continue
            for field in ("added", "modified", "removed"):
                values = item.get(field)
                if isinstance(values, list):
                    paths.extend(str(v) for v in values if str(v or "").strip())
    return _pq.normalize_watch_paths(paths)


def trigger_preview(slug: str, branch: str, commit: str = "", *,
                    source: str = "", delivery: str = "", repository: str = "",
                    changed_paths: list[str] | str | None = None,
                    db_path: str | None = None,
                    ensure_fn: Callable[[str, dict[str, Any]], Any] | None = None,
                    now: float | None = None) -> tuple[int, dict[str, Any]]:
    """Map one push event to the official preview action for a project."""
    slug = str(slug or "").strip()
    if not SLUG_RE.fullmatch(slug):
        return 400, {"ok": False, "error": "invalid_project_slug", "secretValuesIncluded": False}
    branch = _normalize_branch(branch)
    if not branch:
        return 400, {"ok": False, "error": "invalid_branch", "secretValuesIncluded": False}
    con = _connect(db_path)
    try:
        project = con.execute("select slug from projects where slug=?", (slug,)).fetchone()
        if project is None:
            return 404, {"ok": False, "error": "project_not_found", "project": slug,
                         "secretValuesIncluded": False}
        # watch_paths (P1-B): push fora dos paths do projeto não rebuilda nada.
        try:
            import preview_queue as _pq
            decision = _pq.watch_paths_allows(con, slug, changed_paths or [])
            con.commit()
        except Exception as _wp_exc:  # política nunca pode derrubar o gatilho
            decision = {"allowed": True, "reason": "watch_paths_unavailable",
                        "configured": False, "matched": [], "watchPaths": [],
                        "error": type(_wp_exc).__name__}
        if not decision.get("allowed"):
            return 200, {
                "ok": True, "queued": False, "action": "watch_paths_skip",
                "project": slug, "branch": branch, "commit": commit,
                "reason": str(decision.get("reason") or "watch_paths_skip"),
                "watchPaths": list(decision.get("watchPaths") or []),
                "changedPaths": list(decision.get("changedPaths") or []),
                "matched": list(decision.get("matched") or []),
                "secretValuesIncluded": False,
            }
        if branch == "main":
            status, body = _trigger_main(con, slug, ensure_fn)
        else:
            status, body = _trigger_branch(con, slug, branch, commit, source=source,
                                           delivery=delivery, repository=repository, now=now)
        if decision.get("configured"):
            body["watchPaths"] = {"configured": True, "matched": list(decision.get("matched") or [])}
        return status, body
    except sqlite3.Error:
        return 503, {"ok": False, "error": "preview_trigger_unavailable",
                     "project": slug, "secretValuesIncluded": False}
    finally:
        con.close()


def handle_http(raw: bytes) -> tuple[int, dict[str, Any]]:
    try:
        payload = _payload_dict(json.loads((raw or b"{}").decode("utf-8")))
    except Exception:
        return 400, {"ok": False, "error": "invalid_json_object", "secretValuesIncluded": False}
    return trigger_preview(
        str(payload.get("project") or payload.get("slug") or payload.get("project_slug") or ""),
        str(payload.get("branch") or payload.get("ref") or ""),
        str(payload.get("commit") or payload.get("after") or ""),
        source=str(payload.get("source") or "internal-trigger"),
        delivery=str(payload.get("delivery") or ""),
        repository=str(payload.get("repository") or ""),
        changed_paths=_changed_paths_from(payload),
    )


def install(handler_class: Any) -> None:
    """Install the token-protected internal route on the Portal handler class."""
    if getattr(handler_class, "_preview_trigger_wrapped", False):
        return
    import urllib.parse as _urlparse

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
        path = _urlparse.urlparse(getattr(handler, "path", "") or "").path.rstrip("/")
        if path not in ("/cloudiff/internal/preview-trigger", "/cloudif/internal/preview-trigger"):
            return previous_post(handler)
        try:
            client_ip = ""
            try:
                client_ip = str(handler.client_address[0])
            except Exception:
                pass
            if not request_authorized(handler.headers, client_ip):
                return _send_json(handler, 403, {"ok": False, "error": "invalid_preview_trigger_token",
                                                 "secretValuesIncluded": False})
            try:
                length = int(handler.headers.get("Content-Length", "0") or 0)
            except Exception:
                length = -1
            if length < 0 or length > 65536:
                return _send_json(handler, 413, {"ok": False, "error": "payload_too_large",
                                                 "secretValuesIncluded": False})
            raw = handler.rfile.read(length) if length else b"{}"
            status, body = handle_http(raw)
            return _send_json(handler, status, body)
        except Exception as exc:
            print(f"cloudif_preview_trigger_failed type={type(exc).__name__}", flush=True)
            return _send_json(handler, 503, {"ok": False, "error": "preview_trigger_unavailable",
                                             "secretValuesIncluded": False})

    handler_class.do_POST = _do_post
    handler_class._preview_trigger_wrapped = True

