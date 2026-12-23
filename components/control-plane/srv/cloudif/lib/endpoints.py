#!/usr/bin/env python3
"""Borda HTTP das 7 rotas de slot do release-flow (ADR §5.2).

O Portal não usa framework: `cloudif_portal_v2_coexist.py:961` mantém uma **lista fechada** de
operações por regex e o handler lê JSON + confere CSRF antes de chamar o módulo de publicação
(:962-1000). Este arquivo reproduz esse contrato em forma testável, para que a integração seja
`operation → función` e não uma reescrita do handler.

Responsabilidades da borda (e só elas):
  * operação pertence à lista fechada (`ROUTES`);
  * CSRF de comparação constante, fail-closed;
  * delegação para `preview_slots` (ACL, quota, TTL, auditoria);
  * tradução de erro de domínio para `{status, body}` — com os códigos do ADR §5.2.

Rotas:
  preview/slots/list          { }                     leitura
  preview/slots               {branch, private?}      escrita
  preview/slots/renew         {slot}                  dono/owner/admin
  preview/slots/release       {slot}                  dono/owner/admin
  preview/slots/rotate-secret {slot}                  dono/owner/admin (senha 1 vez)
  preview/status              {slot?}                 leitura (reusa _source_link_preview_status)
  preview/branch              {branch, slot?}         escrita (enfileira; não troca o W1)
"""
from __future__ import annotations

import hmac
import json
from typing import Any, Callable

import preview_slots as ps
import slot_reads

#: operação → (capacidade, handler). A ordem é a mesma da regex em `route_regex.py`.
ROUTES: tuple[dict[str, str], ...] = (
    {"operation": "preview/slots/list", "capability": "read", "handler": "list"},
    {"operation": "preview/slots", "capability": "write", "handler": "allocate"},
    {"operation": "preview/slots/renew", "capability": "manage", "handler": "renew"},
    {"operation": "preview/slots/reactivate", "capability": "write", "handler": "reactivate"},
    {"operation": "preview/slots/release", "capability": "manage", "handler": "release"},
    {"operation": "preview/slots/rotate-secret", "capability": "manage", "handler": "rotate_secret"},
    {"operation": "preview/status", "capability": "read", "handler": "status"},
    {"operation": "preview/branch", "capability": "write", "handler": "branch"},
    {"operation": "preview/jobs/cancel", "capability": "write", "handler": "cancel_job"},
)
OPERATIONS = tuple(route["operation"] for route in ROUTES)
_HANDLERS = {route["operation"]: route["handler"] for route in ROUTES}

#: limite de corpo espelhando o handler real (256 KiB)
MAX_BODY_BYTES = 262144

#: mensagem exata de hoje em `preview_set_branch` (publications:1235-1236) — mantida para
#: que o cliente que já trata 409 continue funcionando; o job só é enfileirado com slot.
LEGACY_ARTIFACT_LINKED_MESSAGE = (
    "Este Preview é vinculado a um código já publicado (source-linked) e a troca de branch exige "
    "rematerialização pelo pipeline de publicação (build + stage); o Portal não altera essa origem. "
    "Nada foi modificado."
)


def _require_csrf(provided: str, *, expected: str | None,
                  check: Callable[[str], bool] | None) -> None:
    """CSRF fail-closed, comparação de tempo constante (equivalente a `_prod_csrf_equal`)."""
    if check is not None:
        if not check(str(provided or "")):
            raise ps.PreviewSlotError("invalid_csrf", "Token CSRF inválido ou ausente.", 403)
        return
    baseline = str(expected or "")
    if not baseline or not hmac.compare_digest(baseline.encode("utf-8"),
                                               str(provided or "").encode("utf-8")):
        raise ps.PreviewSlotError("invalid_csrf", "Token CSRF inválido ou ausente.", 403)


def _payload_dict(payload: Any) -> dict[str, Any]:
    if payload is None:
        return {}
    if not isinstance(payload, dict):
        raise ps.PreviewSlotError("invalid_release_flow_request", "O corpo JSON precisa ser um objeto.", 400)
    return payload


def _slot_arg(payload: dict[str, Any], *, required: bool = True) -> int | None:
    raw = payload.get("slot")
    if raw in (None, ""):
        if required:
            raise ps.PreviewSlotError("preview_slot_not_found",
                                      "Informe o campo `slot` (número do W<n>).", 400)
        return None
    try:
        slot = int(raw)
    except (TypeError, ValueError):
        raise ps.PreviewSlotError("invalid_release_flow_request", f"slot inválido: {raw!r}", 400)
    if slot < 1:
        raise ps.PreviewSlotError("invalid_release_flow_request", f"slot inválido: {slot}", 400)
    return slot


def _recent_jobs(con, slug: str, limit: int = 20) -> list[dict]:
    """Últimos jobs de PREVIEW do projeto — a UI usa para mostrar o andamento do runner."""
    import json as _json
    try:
        rows = con.execute(
            "select id,operation,status,step,message,created_at,started_at,finished_at,detail_json "
            "from publication_jobs where project_slug=? and environment='preview' "
            "order by id desc limit ?", (slug, int(limit)),
        ).fetchall()
    except Exception:
        return []
    jobs: list[dict] = []
    for row in rows:
        data = dict(row)
        try:
            detail = _json.loads(data.get("detail_json") or "{}")
        except Exception:
            detail = {}
        slot = detail.get("slot")
        jobs.append({
            "jobId": int(data["id"]),
            "operation": str(data.get("operation") or ""),
            "status": str(data.get("status") or ""),
            "step": str(data.get("step") or ""),
            "message": str(data.get("message") or ""),
            "slot": int(slot) if str(slot or "").isdigit() else None,
            "branch": str(detail.get("branch") or ""),
            "commit": str(detail.get("commit") or ""),
            "stageCode": str(detail.get("stage_code") or ""),
            "url": str(detail.get("url") or ""),
            "createdAt": str(data.get("created_at") or ""),
            "startedAt": data.get("started_at"),
            "finishedAt": data.get("finished_at"),
        })
    return jobs


def _reopen_released_slot(con, slug: str, user, branch: str, now=None, slot: int | None = None,
                          labels=None):
    """Reabre o slot TERMINAL (ou ativo já vencido pelo TTL) da mesma branch (mantém a URL)."""
    import time
    ps.require_enabled()
    access = ps.project_access(con, slug, user)
    ps._require_write(access)
    canonical = ps.canonical_slot_row(con, slug)
    if canonical is None:
        return None
    branch = ps.validate_branch(branch, canonical_ref=str(canonical.get("source_ref") or ""))
    wanted_labels = None if labels is None else ps.normalize_labels(labels)
    stamp = float(now) if now is not None else time.time()
    ps.begin_immediate(con)
    try:
        if slot:
            # "Recriar (mesma URL)" mira o slot clicado; sem slot, reabre o mais recente da branch.
            rows = con.execute(
                "select * from project_preview_slots where project_slug=? and slot=? and kind='branch' "
                "and source_ref=?", (slug, int(slot), branch),
            ).fetchall()
        else:
            rows = con.execute(
                "select * from project_preview_slots where project_slug=? and kind='branch' "
                "and source_ref=? order by slot desc", (slug, branch),
            ).fetchall()
        row = None
        for item in rows:
            data = dict(item)
            if ps.effective_status(data, stamp) in ps.TERMINAL_STATUSES:
                row = data
                break
        if row is None:
            con.rollback()
            return None
        slot = int(row["slot"])
        if slot < 2:
            raise ps.PreviewSlotError("preview_slot_not_promotable",
                                      "O slot canônico (W1) nunca é reaberto por este caminho.", 409)
        # Reabrir o slot TERMINAL (ou vencido pelo TTL) = reativação: novo ciclo de até 4 h
        # no MESMO slot/URL, `activation_cycle` incrementado, motivo/data limpos, release
        # pendente cancelado, auditoria `preview_slot_reactivate` e job create enfileirado
        # (via preview_queue quando disponível: nó/dedupe/supersede da P1-B).
        out = ps.reactivate_slot(con, slug, user, slot, now=stamp, branch=branch,
                                 labels=wanted_labels)
        out["reused"] = True
        out["previousStatus"] = str(row.get("status") or "")
        out["basicAuth"] = {"user": str(row.get("basic_auth_user") or ""), "password": "",
                            "displayedOnce": False, "unchanged": True}
        return out
    except Exception:
        con.rollback()
        raise


def _reuse_active_slot(con, slug: str, user, branch: str, now=None, labels=None):
    """Reaproveita o slot ATIVO da branch (mesma URL) em vez de alocar outro número.

    `reuseSlot=true` era usado só para reabrir slot TERMINAL; quando a branch já tinha slot
    `online`/`provisioning`/`degraded`, `allocate_slot` recusava com
    `preview_branch_already_allocated` e a UI criava (ou tentava criar) um duplicado. Este
    caminho é o "idempotente" de produto: devolve 200 com o slot existente, sem job novo,
    sem consumir quota e sem mexer em status. Um slot ativo mas vencido pelo TTL 4h não conta
    como ativo (retorna None para o caminho de reabertura dar novo ciclo). Labels informados
    atualizam as labels do slot reutilizado.
    """
    import time
    access = ps.project_access(con, slug, user)
    ps._require_write(access)
    canonical = ps.canonical_slot_row(con, slug)
    branch = ps.validate_branch(branch, canonical_ref=str((canonical or {}).get("source_ref") or ""))
    wanted_labels = None if labels is None else ps.normalize_labels(labels)
    stamp = float(now) if now is not None else time.time()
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
            return None
        slot = int(row["slot"])
        actor = access.get("username") or "portal"
        if wanted_labels is not None:
            chosen_labels = ps.set_slot_labels(con, slug, slot, wanted_labels, actor, now=stamp)
            con.commit()
        else:
            chosen_labels = ps.slot_labels(con, slug, slot)
            con.rollback()
    except Exception:
        con.rollback()
        raise
    jobs = _recent_jobs(con, slug, limit=60)
    row_commit = str(row.get("source_commit") or "")
    candidates = [item for item in jobs if int(item.get("slot") or 0) == slot]
    job = next((item for item in candidates if row_commit and str(item.get("commit") or "") == row_commit), None)
    if job is None:
        job = next((item for item in candidates
                    if str(item.get("operation") or "") in ("preview_slot_create", "preview_slot_materialize")), None)
    dedupe_key = f"{slug}:{branch}:{row_commit}"
    return {
        "ok": True, "project": slug, "slot": slot,
        "stageCode": str(row.get("stage_code") or ps.stage_code(slot)),
        "url": str(row.get("url") or ""), "hostname": str(row.get("hostname") or ""),
        "branch": branch, "commit": row_commit, "labels": chosen_labels,
        "dedupeKey": dedupe_key,
        "status": str(row.get("status") or ""), "reused": True, "alreadyActive": True,
        "jobId": int(job["jobId"]) if job else None,
        "jobStatus": str((job or {}).get("status") or ""),
        "message": (f"A branch {branch} já tem o W{slot} "
                    f"({row.get('status')}); nenhum slot novo foi criado."),
        "quota": {"project": {"used": ps._project_usage(con, slug, stamp),
                              "limit": ps.effective_project_limit(con, slug)},
                  "global": {"used": ps._global_usage(con, stamp), "limit": ps.limits()["global"]},
                  "quotaMode": "count+ttl"},
        "requestedBy": access.get("username") or "portal",
        "effectsExecuted": False, "secretValuesIncluded": False,
    }


def _project_branches_for_validation(slug: str, user: dict[str, Any]) -> list[Any]:
    """Lista de branches do repositório do projeto (Forgejo/mirror) para validar o allocate.

    Chamada quando o handler HTTP não injeta `branches` (o caso real). Falha fechada:
    repositório inacessível, listagem degradada ou fallback sem consulta -> 503 e nada é
    alocado (nunca `branch_validated_by=caller`).
    """
    try:
        import cloudif_portal_publications as _publications
    except Exception as error:  # módulo ausente/quebrado: não valida, não aloca
        raise ps.PreviewSlotError(
            "preview_branch_lookup_unavailable",
            "Não foi possível consultar o repositório do projeto para validar a branch; "
            "nada foi alocado. Tente novamente.",
            503,
        ) from error
    try:
        # Higiene pos-auditoria: validacao ao vivo (live=True) ignora o cache TTL/stale;
        # branch apagada some do listing e o allocate falha fechado com 400 preview_branch_not_in_repo.
        listing = _publications.preview_branches(slug, user, live=True)
    except PermissionError as error:
        raise ps.PreviewSlotError("preview_slot_forbidden", str(error), 403) from error
    except ps.PreviewSlotError:
        raise
    except Exception as error:
        raise ps.PreviewSlotError(
            "preview_branch_lookup_unavailable",
            "Não foi possível consultar o repositório do projeto para validar a branch; "
            "nada foi alocado. Tente novamente.",
            503,
        ) from error
    if not isinstance(listing, dict):
        listing = {}
    source = str(listing.get("source") or "")
    items = listing.get("branches") if isinstance(listing.get("branches"), list) else []
    if listing.get("degraded") or source not in ("forgejo", "git-local", "komodo-agent") or not items:
        raise ps.PreviewSlotError(
            "preview_branch_lookup_unavailable",
            "Não foi possível consultar o repositório do projeto para validar a branch; "
            "nada foi alocado. Tente novamente.",
            503,
        )
    return items


def dispatch(operation: str, payload: Any = None, *, slug: str, user: dict[str, Any],
             con: Any, csrf_token: str = "", csrf_expected: str | None = None,
             csrf_check: Callable[[str], bool] | None = None,
             branches: list[Any] | None = None,
             changed_paths: list[str] | None = None,
             disk: dict[str, float] | None = None,
             now: float | None = None) -> tuple[int, dict[str, Any]]:
    """Executa uma operação do release-flow e devolve `(status_http, corpo)`.

    Espelha o try/except do handler real (:996-1000): erros de domínio têm código estável,
    surpresas viram 503 sem vazar detalhe interno.
    """
    if operation not in _HANDLERS:
        error = ps.PreviewSlotError("invalid_release_flow_request",
                                    f"Operação inválida: {operation!r}", 400)
        return error.status, error.body()
    try:
        _require_csrf(csrf_token, expected=csrf_expected, check=csrf_check)
        data = _payload_dict(payload)
        handler = _HANDLERS[operation]
        if handler == "list":
            reconciled: list[dict] = []
            try:
                # estado preso: job de create falhou mas o slot ficou `provisioning`
                reconciled = ps.reconcile_stuck_provisioning(con, slug, now=now)
            except Exception:
                try:
                    con.rollback()
                except Exception:
                    pass
                reconciled = []
            body = ps.list_slots(con, slug, user, now)
            try:
                body["jobs"] = _recent_jobs(con, slug)
            except Exception:
                body["jobs"] = []
            if reconciled:
                body["reconciled"] = reconciled
            body["operation"] = operation
            return 200, body
        if handler == "allocate":
            branch = str(data.get("branch") or "").strip()
            if not branch:
                raise ps.PreviewSlotError("preview_branch_invalid", "Informe a branch do preview.", 400)
            private = data.get("private")
            private = True if private is None else bool(private)
            if private is False and not bool(user.get("admin")):
                # H4-a: público exige aprovação do responsável; admin é o caminho do MVP
                access = ps.project_access(con, slug, user)
                if not access.get("isOwner"):
                    raise ps.PreviewSlotError(
                        "preview_slot_forbidden",
                        "Preview público (`private=false`) exige o responsável pelo projeto ou administrador (H4-a).",
                        403,
                    )
            reuse_raw = data.get("reuseSlot")
            reuse = False
            if reuse_raw is not None:
                reuse = str(reuse_raw).strip().lower() not in ("", "0", "false", "no", "none")
            raw_labels = data.get("labels")
            if raw_labels is None and "label" in data:
                raw_labels = data.get("label")
            if reuse:
                active = _reuse_active_slot(con, slug, user, branch, now, labels=raw_labels)
                if active is not None:
                    active["operation"] = operation
                    return 200, active
                reopened = _reopen_released_slot(con, slug, user, branch, now,
                                                   _slot_arg(data, required=False), labels=raw_labels)
                if reopened is not None:
                    reopened["operation"] = operation
                    return 200, reopened
            validation_branches = branches
            if validation_branches is None:
                # HTTP real não injeta `branches`: a validação NÃO pode ser "caller". Consulta o
                # repositório (Forgejo/mirror) antes de alocar; falha fechada se não der para ler.
                validation_branches = _project_branches_for_validation(slug, user)
            body = ps.allocate_slot(con, slug, user, branch, commit=str(data.get("commit") or ""),
                                    private=private, branches=validation_branches, disk=disk,
                                    changed_paths=changed_paths or data.get("changedPaths"),
                                    labels=raw_labels, now=now)
            body["operation"] = operation
            return 200, body
        if handler == "reactivate":
            slot = _slot_arg(data)
            raw_labels = data.get("labels")
            body = ps.reactivate_slot(
                con, slug, user, int(slot), now=now,
                ttl_seconds=data.get("ttlSeconds", data.get("ttl_seconds")),
                branch=(str(data.get("branch") or "").strip() or None),
                labels=raw_labels)
            body["operation"] = operation
            return 200, body
        if handler in ("renew", "release", "rotate_secret"):
            slot = _slot_arg(data)
            if handler == "renew":
                body = ps.renew_slot(con, slug, user, int(slot), now=now,
                                     ttl_seconds=data.get("ttlSeconds", data.get("ttl_seconds")))
            elif handler == "release":
                body = ps.free_slot(con, slug, user, int(slot), now=now)
            else:
                body = ps.rotate_secret(con, slug, user, int(slot), now=now)
            body["operation"] = operation
            return 200, body
        if handler == "status":
            slot = _slot_arg(data, required=False)
            body = ps.status_for_slot(con, slug, user, slot, now=now)
            body["operation"] = operation
            return 200, body
        if handler == "branch":
            status, body = _preview_branch(con, slug, user, data, now)
            body["operation"] = operation
            return status, body
        if handler == "cancel_job":
            status, body = _preview_jobs_cancel(con, slug, user, data, now)
            body["operation"] = operation
            return status, body
        raise ps.PreviewSlotError("invalid_release_flow_request", "Handler não implementado.", 400)
    except ps.PreviewSlotError as error:
        if error.code != "invalid_csrf":
            try:
                ps.record_event(con, project=slug, slot=int((_payload_dict(payload) or {}).get("slot") or 0),
                                operation="preview_slot_denied", actor=str(user.get("username") or "portal"),
                                outcome="rejected", detail={"code": error.code, "operation": operation},
                                now=now)
                con.commit()
            except Exception:
                con.rollback()
        return error.status, error.body()
    except slot_reads.SlotReadError as error:
        return error.status, {"ok": False, "error": {"code": error.code, "message": error.message},
                              "effectsExecuted": False, "secretValuesIncluded": False}
    except Exception as error:  # nunca 500 com stack para o cliente
        return 503, {"ok": False,
                     "error": {"code": "release_flow_unavailable",
                               "message": "Não foi possível concluir esta etapa agora.",
                               "detail": type(error).__name__},
                     "effectsExecuted": False, "secretValuesIncluded": False}



def _preview_jobs_cancel(con, slug: str, user: dict[str, Any], data: dict[str, Any],
                         now: float | None) -> tuple[int, dict[str, Any]]:
    """`preview/jobs/cancel` — cancela job de preview (queued) ou pede cancelamento (running)."""
    import preview_queue as _pq

    access = ps.project_access(con, slug, user)
    ps._require_write(access)
    raw = data.get("jobId", data.get("job_id"))
    try:
        job_id = int(raw)
    except (TypeError, ValueError):
        raise ps.PreviewSlotError("invalid_release_flow_request", f"jobId inválido: {raw!r}", 400)
    if job_id <= 0:
        raise ps.PreviewSlotError("invalid_release_flow_request", "Informe jobId > 0.", 400)
    row = con.execute("select project_slug,environment,operation,detail_json from publication_jobs "
                      "where id=?", (job_id,)).fetchone()
    if row is None or str(row["project_slug"]) != slug:
        raise ps.PreviewSlotError("preview_slot_not_found", f"job {job_id} não existe neste projeto.", 404)
    if str(row["environment"]) != "preview":
        raise ps.PreviewSlotError("invalid_release_flow_request",
                                  "Só jobs de preview podem ser cancelados por esta rota.", 409)
    try:
        detail = json.loads(row["detail_json"] or "{}")
    except Exception:
        detail = {}
    slot = int(detail.get("slot") or 0)
    if slot >= 2:
        slot_row = ps._slot_row(con, slug, slot)
        if slot_row:
            ps._require_manage(con, access, slot_row)
    elif not (access.get("isOwner") or access.get("admin")):
        ps._require_write(access)
    outcome = _pq.cancel_preview_job(
        con, job_id, actor=str(user.get("username") or "portal"),
        reason=str(data.get("reason") or "preview/jobs/cancel")[:240], now=now,
    )
    if not outcome.get("ok"):
        raise ps.PreviewSlotError("preview_slot_not_found", f"job {job_id} não encontrado.", 404)
    # auditoria do cancelamento fica no próprio job (detail.cancel + cancel_*) — a tabela
    # project_preview_slot_events tem CHECK de operações e não aceita um novo tipo aqui.
    con.commit()
    return 200, {"ok": True, **outcome, "operation": "preview/jobs/cancel"}

def _preview_branch(con: Any, slug: str, user: dict[str, Any], data: dict[str, Any],
                    now: float | None) -> tuple[int, dict[str, Any]]:
    """`preview/branch` na versão com slots (com lock/dedupe por projeto+branch+commit).

    * com `slot` de branch: enfileira a materialização e devolve 202 (`queued`);
    * sem `slot`: procura slot de branch já alocado para essa branch; se não houver, mantém o
      409 explícito de hoje — o W1 é artifact-linked e continua sem troca de branch pelo Portal;
    * `slot` canônico: 409 `preview_slot_not_promotable` (H5-a);
    * mesmo (projeto, branch, commit) já na fila/rodando → 202 `alreadyQueued` com o mesmo job;
    * novo commit no mesmo slot → novo job (`redeploy = novo build no mesmo slot`).
    """
    import json as _json
    import time
    ps.require_enabled()
    access = ps.project_access(con, slug, user)
    ps._require_write(access)
    canonical = ps.canonical_slot_row(con, slug)
    canonical_ref = str((canonical or {}).get("source_ref") or "")
    branch = ps.validate_branch(str(data.get("branch") or ""), canonical_ref=canonical_ref)
    commit = ps.validate_commit(str(data.get("commit") or ""))
    raw_labels = data.get("labels")
    wanted_labels = None if raw_labels is None else ps.normalize_labels(raw_labels)
    slot = _slot_arg(data, required=False)
    stamp = time.time() if now is None else float(now)
    actor = access.get("username") or "portal"

    ps.begin_immediate(con)
    try:
        row: dict[str, Any] | None = None
        if slot is not None:
            row = ps._slot_row(con, slug, int(slot))
            if row is None:
                raise ps.PreviewSlotError("preview_slot_not_found", f"slot W{slot} não existe.", 404)
            if row.get("kind") == ps.CANONICAL_KIND:
                raise ps.PreviewSlotError("preview_slot_not_promotable",
                                          LEGACY_ARTIFACT_LINKED_MESSAGE, 409)
            if str(row.get("source_ref") or "") != branch:
                raise ps.PreviewSlotError(
                    "preview_slot_source_mismatch",
                    f"O slot W{slot} materializa '{row.get('source_ref')}', não '{branch}'. "
                    "Uso: crie um slot para a branch e reenvie com o slot novo.",
                    409,
                )
        else:
            rows = con.execute(
                "select * from project_preview_slots where project_slug=? and kind='branch' "
                "and source_ref=? order by slot", (slug, branch),
            ).fetchall()
            for item in rows:
                candidate = dict(item)
                if ps.effective_status(candidate, stamp) in ps.ACTIVE_STATUSES:
                    row = candidate
                    break
            if row is None:
                raise ps.PreviewSlotError("preview_canonical_artifact_linked",
                                          LEGACY_ARTIFACT_LINKED_MESSAGE, 409)
        row = dict(row)
        slot_reads.assert_provenance(row)
        ps._require_manage(con, access, row)
        slot = int(row["slot"])
        stage = str(row.get("stage_code") or ps.stage_code(slot))
        url = str(row.get("url") or "")
        hostname = str(row.get("hostname") or "")
        effective = ps.effective_status(row, stamp)
        if effective not in ps.ACTIVE_STATUSES:
            raise ps.PreviewSlotError(
                "preview_slot_expired",
                f"O slot W{slot} está {effective}; reative (novo ciclo de 4 h) antes de rematerializar.",
                409,
            )
        current_commit = str(row.get("source_commit") or "")
        target_commit = commit or current_commit
        dedupe_key = f"{slug}:{branch}:{target_commit}"
        chosen_labels = ps.slot_labels(con, slug, slot)

        queued: list[dict[str, Any]] = []
        for job_row in con.execute(
            "select id,operation,status,detail_json from publication_jobs where project_slug=? "
            "and operation in ('preview_slot_create','preview_slot_materialize') "
            "and status in ('queued','running') order by id desc limit 25", (slug,),
        ):
            try:
                job_detail = _json.loads(job_row["detail_json"] or "{}")
            except (TypeError, ValueError):
                job_detail = {}
            if not isinstance(job_detail, dict):
                continue
            if int(job_detail.get("slot") or 0) != slot:
                continue
            if str(job_detail.get("branch") or "").strip() != branch:
                continue
            queued.append({"id": int(job_row["id"]), "operation": str(job_row["operation"] or ""),
                           "status": str(job_row["status"] or ""),
                           "commit": str(job_detail.get("commit") or "").strip().lower()})
        for item in queued:
            same = (item["commit"] == target_commit) if target_commit else not item["commit"]
            if not same:
                continue
            con.rollback()
            return 202, {
                "ok": True, "queued": True, "deduplicated": True, "alreadyQueued": True,
                "project": slug, "slot": slot, "stageCode": stage, "url": url, "hostname": hostname,
                "branch": branch, "commit": target_commit, "labels": chosen_labels,
                "dedupeKey": dedupe_key, "status": item["status"],
                "jobOperation": item["operation"],
                "jobId": item["id"], "jobStatus": item["status"],
                "message": f"Job #{item['id']} já está na fila/executando para {branch}@{target_commit[:12]}.",
                "effectsExecuted": False, "secretValuesIncluded": False,
            }

        detail = {"slot": slot, "stage_code": stage, "branch": branch, "commit": target_commit,
                  "previous_ref": str(row.get("source_ref") or ""),
                  "previous_commit": current_commit, "requested_by": actor,
                  "url": url, "hostname": hostname, "labels": chosen_labels,
                  "dedupe_key": dedupe_key,
                  "queued_job_ids": [item["id"] for item in queued],
                  "supersedes_job_ids": [item["id"] for item in queued
                                         if item["operation"] == "preview_slot_materialize"]}
        import preview_queue as _pq
        queued = _pq.enqueue_preview_job(con, project=slug, actor=actor,
                                         operation="preview_slot_materialize", step="queued",
                                         message=f"Rematerializar W{slot} na branch {branch}",
                                         detail=detail, branch=branch, commit=target_commit, now=now)
        job = int(queued["jobId"])
        queue_node = str(queued.get("node") or "")
        queue_superseded = sorted(set(detail.get("supersedes_job_ids") or []) |
                                  set(queued.get("superseded") or []))
        queue_cancel_running = list(queued.get("cancelRequestedRunning") or [])
        ps.record_event(con, project=slug, slot=slot, operation="preview_slot_materialize",
                        actor=actor, detail=detail, now=now)
        con.execute(
            "update project_preview_slots set source_ref=?, source_commit=coalesce(nullif(?,''),source_commit), "
            "status='provisioning', message=?, revision=revision+1 "
            "where project_slug=? and slot=? and kind='branch'",
            (branch, commit, f"Rematerializando na branch {branch}", slug, slot),
        )
        if wanted_labels is not None:
            chosen_labels = ps.set_slot_labels(con, slug, slot, wanted_labels, actor, now=stamp)
        con.commit()
    except Exception:
        con.rollback()
        raise
    return 202, {
        "ok": True,
        "queued": True,
        "project": slug,
        "slot": slot,
        "stageCode": stage,
        "url": url,
        "hostname": hostname,
        "branch": branch,
        "commit": target_commit,
        "labels": chosen_labels,
        "dedupeKey": dedupe_key,
        "node": queue_node,
        "supersededJobIds": queue_superseded,
        "cancelRequestedRunningIds": queue_cancel_running,
        "status": "provisioning",
        "jobId": job,
        "message": f"Job enfileirado para o slot W{slot}; acompanhe por jobId.",
        "effectsExecuted": False,
        "secretValuesIncluded": False,
    }
