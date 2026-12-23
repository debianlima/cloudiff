#!/usr/bin/env python3
"""Janitor dos slots de Preview (ADR §5.6/§5.8) — `--dry-run` por default.

Faz quatro coisas:

1. expira TTL idle/absoluto **do projeto** (coluna `projects.preview_slots_ttl_*_days`, caindo
   para `CLOUDIF_PREVIEW_SLOTS_*_DAYS` e para as constantes 7/30) — nunca `kind='canonical'`;
2. **enfileira `preview_slot_release`** para cada slot recém-expirado (tarefa 3B): é o runner do
   bastião que libera containers/rede/volume pelo caminho normal (`delete-preview.sh`), não este
   processo — mesma fila `publication_jobs`, `environment='preview'`;
3. aponta runtimes de slots `expired` há mais de `retentionDays` para coleta (containers, rede,
   volume) — só evento, sem job;
4. aponta imagens além de `imagesPerSlot` por slot e detecta órfãos: container com label
   `cloudif.stage-number` sem linha, e linha sem container — **apenas reporta**, nunca remove
   (R4: quem remove runtime é o materializador, com lock por slot).

O janitor não fala com o docker: recebe o inventário dele em JSON (`--docker-json`), o que o
torna testável e mantém uma única fonte de verdade para o runtime.

Com o kill switch desligado (`CLOUDIF_PREVIEW_SLOTS` != on), `--apply` é recusado: o ADR manda
o janitor só reportar nesse estado.

Contra o banco de produção o CLI **recusa por default**; a unidade systemd aprovada
(`cloudif-preview-slots-janitor.service`) passa `--allow-production` explicitamente. Para
ensaiar TTL sem tocar em produção use uma cópia do DB (`--db /tmp/copia.db --now <epoch>`).

Uso:
  python janitor.py --db /tmp/copia.db                          # dry-run na cópia
  python janitor.py --db /tmp/copia.db --apply                  # expira + enfileira na cópia
  python janitor.py --db /tmp/copia.db --now 1790000000 --apply # simula o relógio
  python janitor.py --allow-production --apply --json           # produção (via systemd)
  python janitor.py --allow-production --docker-json inv.json --images-json imgs.json
"""
from __future__ import annotations

import argparse
import json
import os
import sys
from pathlib import Path

import preview_slots as ps

#: operações da fila que o runner do bastião conhece (as demais ficariam `queued` para sempre)
RUNNER_OPERATIONS = ("preview_slot_create", "preview_slot_materialize", "preview_slot_release")


def _load_json(path: str | None, default: list | None = None) -> list:
    if not path:
        return list(default or [])
    data = json.loads(Path(path).read_text(encoding="utf-8"))
    if isinstance(data, dict):
        data = data.get("items") or data.get("containers") or data.get("images") or []
    if not isinstance(data, list):
        raise SystemExit(f"{path}: esperado array JSON")
    return data


def _pending_release_slots(con) -> set[tuple[str, int]]:
    """Pares (projeto, slot) que JÁ têm release queued/running (evita duplicar o job)."""
    pending: set[tuple[str, int]] = set()
    try:
        rows = list(con.execute(
            "select project_slug, detail_json from publication_jobs where environment='preview' "
            "and operation='preview_slot_release' and status in ('queued','running')"))
    except Exception:
        return pending
    for row in rows:
        project = str(row[0] or "")
        try:
            detail = json.loads(row[1] or "{}")
        except Exception:
            continue
        try:
            pending.add((project, int(detail.get("slot"))))
        except (TypeError, ValueError):
            continue
    return pending


def _public_number(con, project: str) -> int:
    try:
        row = con.execute("select public_number from project_public_ids where project_slug=?",
                          (project,)).fetchone()
        return int(row[0]) if row else 0
    except Exception:
        return 0


def enqueue_releases(con, expired: list[dict], *, runner_project: str | None = None,
                     now: float | None = None) -> tuple[list, list]:
    """Enfileira `preview_slot_release` por slot expirado — o runner remove o runtime.

    Regras (todas explícitas porque isto escreve na fila viva do Portal):

      * só slots `kind='branch'` com container registrado (sem runtime não há o que liberar);
      * **todos os projetos** (o filtro de um único projeto era o gargalo do piloto
        `CLOUDIF_PREVIEW_PROJECT=sgrep-v2`); `runner_project` fica só como filtro opcional
        explícito de compatibilidade;
      * não duplica se já há release queued/running para o mesmo (projeto, slot);
      * o job carrega `slot`/`branch`/`commit`/`public_number` e os containers registrados,
        que é o contrato do `runner.command_for` e do `delete-preview.sh` multi-projeto.
    """
    enqueued, skipped = [], []
    pending = _pending_release_slots(con)
    for item in expired:
        project = str(item.get("project") or "")
        slot = int(item.get("slot") or 0)
        if slot < 2:
            skipped.append({"slot": slot, "project": project, "reason": "slot_canonico"})
            continue
        if not (item.get("appContainer") or item.get("gatewayContainer")):
            skipped.append({"slot": slot, "project": project,
                            "reason": "sem_container_registrado"})
            continue
        if runner_project and project != runner_project:
            skipped.append({"slot": slot, "project": project,
                            "reason": "filtro_runner_project"})
            continue
        if (project, slot) in pending:
            skipped.append({"slot": slot, "project": project, "reason": "release_ja_na_fila"})
            continue
        detail = {"slot": slot, "branch": str(item.get("branch") or ""),
                  "commit": str(item.get("commit") or ""),
                  "stage_code": str(item.get("stageCode") or ""),
                  "public_number": _public_number(con, project),
                  "appContainer": str(item.get("appContainer") or ""),
                  "gatewayContainer": str(item.get("gatewayContainer") or ""),
                  "reasons": list(item.get("reasons") or []),
                  "expired_reason": str(item.get("expiredReason") or ""),
                  "expires_at": item.get("expiresAt"), "deadline_at": item.get("deadlineAt"),
                  "expired_at": item.get("expiredAt") or ps.now_iso(now),
                  "activation_cycle": item.get("activationCycle"),
                  "release_mode": "ttl_janitor"}
        job_id = ps.enqueue_job(
            con, project=project, actor="janitor", operation="preview_slot_release",
            message="TTL vencido (%s): liberando runtime do W%d" %
                    (",".join(item.get("reasons") or ["ttl"]), slot),
            detail=detail, now=now)
        pending.add((project, slot))
        enqueued.append({"slot": slot, "project": project, "jobId": job_id,
                         "reasons": list(item.get("reasons") or [])})
    return enqueued, skipped


def plan(con, *, now: float | None = None, docker: list | None = None,
         images: list | None = None, projects: list[dict] | None = None) -> dict:
    """Plano completo do ciclo (puro: não escreve nada)."""
    return {
        "now": ps.now_iso(now),
        "enabled": ps.is_enabled(),
        "limits": ps.limits(),
        "ttl": projects if projects is not None else ps.projects_ttl(con),
        "expire": ps.expire_due(con, now=now, apply=False),
        "collect": ps.gc_due(con, now=now, apply=False),
        "images": ps.prune_images(images or []),
        # sem inventário do docker (caso do timer na Hospedagem, que não fala com a Forja)
        # não se pode afirmar que uma linha "não tem container": reporta como não avaliado.
        "orphans": (ps.orphan_report(con, docker) if docker
                    else {"unregistered": [], "missing": [], "source": "sem_inventario"}),
        "invariants": ps.check_invariants(con),
    }


def run(con, *, now: float | None = None, apply: bool = False, docker: list | None = None,
        images: list | None = None, runner_project: str | None = None,
        ttl_projects: list[str] | None = None) -> dict:
    # vazio = todos os projetos; CLOUDIF_PREVIEW_PROJECT/--runner-project só limita se explícito
    runner_project = (runner_project or os.environ.get("CLOUDIF_PREVIEW_PROJECT", "")).strip() or None
    schema = None
    if apply:
        # migração aditiva idempotente ANTES do plano (colunas deadline_at/last_activity_at/
        # expired_at/expired_reason/activation_cycle/gc_at + CHECK do evento de reativação)
        schema = ps.ensure_reaper_schema(con)
        con.commit()
    snapshot = plan(con, now=now, docker=docker, images=images)
    if apply and not ps.is_enabled():
        raise SystemExit(
            f"RECUSADO: {ps.KILL_SWITCH_ENV} != on — o ADR §5.8 manda o janitor só reportar "
            "com o kill switch desligado."
        )
    if ttl_projects:
        # ensaio de TTL curto: explicita no relatório o TTL aplicado a cada projeto
        snapshot["ttlFocus"] = [{"project": slug, "ttl": ps.project_ttl(con, slug)}
                                for slug in ttl_projects]
    if not apply:
        return snapshot
    # UMA transação: expira (motivo/data + auditoria) + enfileira release + gc idempotente.
    # Se o processo cair no meio, nada fica pela metade (antes: expire commitava e o job
    # de release ficava para trás se o janitor morresse entre os dois).
    domain_sync: list = []
    try:
        expired = ps.expire_due(con, now=now, apply=True, job=False, commit=False)
        enqueued, releases_skipped = enqueue_releases(con, expired, runner_project=runner_project,
                                                      now=now)
        collected = ps.gc_due(con, now=now, apply=True, job=False, commit=False)
        con.commit()
        # P1-D × P1-A: depois do commit, desabilita o domínio de cada slot expirado no
        # Publisher (enabled=false, sem apagar). Best-effort: falha nunca desfaz o DB.
        try:
            domain_sync = ps.sync_slot_domains(con, expired, enabled=False,
                                               reason="ttl_expired", actor="janitor")
            by_slot = {(str(d.get("project") or ""), int(d.get("slot") or 0)): d
                       for d in domain_sync}
            for item in expired:
                key = (str(item.get("project") or ""), int(item.get("slot") or 0))
                if key in by_slot:
                    item["domainSync"] = by_slot[key]
            for sync in domain_sync:
                if not sync.get("ok"):
                    print("janitor: publisher domain sync failed project=%s slot=%s error=%s" %
                          (sync.get("project"), sync.get("slot"), sync.get("error")),
                          file=sys.stderr)
        except Exception as sync_error:  # nunca derruba o ciclo já commitado
            print("janitor: publisher domain sync error type=%s" % type(sync_error).__name__,
                  file=sys.stderr)
            domain_sync = []
    except Exception:
        con.rollback()
        raise
    return {**snapshot, "applied": True, "schema": schema,
            "expired": expired, "enqueued": enqueued, "releasesSkipped": releases_skipped,
            "collected": collected, "domainSync": domain_sync,
            "invariantsAfter": ps.check_invariants(con)}


def main(argv: list[str] | None = None) -> int:
    parser = argparse.ArgumentParser(description="Janitor de slots de Preview do CloudIFF")
    parser.add_argument("--db", default=os.environ.get(ps.DB_ENV) or str(ps.PRODUCTION_DB))
    parser.add_argument("--apply", action="store_true", help="efetiva (default: dry-run)")
    parser.add_argument("--dry-run", action="store_true", help="só reporta (default)")
    parser.add_argument("--now", default="", help="epoch para simular o relógio")
    parser.add_argument("--docker-json", default="", help="inventário de containers rotulados")
    parser.add_argument("--images-json", default="", help="inventário de imagens por slot")
    parser.add_argument("--allow-production", action="store_true",
                        help="permite rodar contra o DB de produção (a unidade systemd usa)")
    parser.add_argument("--runner-project", default=os.environ.get("CLOUDIF_PREVIEW_PROJECT", ""),
                        help="filtro opcional de um projeto (default: todos os projetos)")
    parser.add_argument("--ttl-project", action="append", default=[],
                        help="projeto a destacar no relatório de TTL (pode repetir)")
    parser.add_argument("--json", action="store_true")
    parser.add_argument("--compact", action="store_true",
                        help="JSON em uma linha (melhor para o journal do systemd)")
    parser.add_argument("--quiet", action="store_true",
                        help="imprime só o resumo de uma linha do ciclo (usado pelo timer)")
    args = parser.parse_args(argv)
    production = Path(args.db).resolve() == ps.PRODUCTION_DB.resolve()
    if production and not args.allow_production:
        print("RECUSADO: banco de produção; rode em cópia ou pela unidade systemd aprovada "
              "(--allow-production).", file=sys.stderr)
        return 2
    now = float(args.now) if str(args.now).strip() else None
    apply = bool(args.apply and not args.dry_run)
    con = ps.connect(args.db)
    try:
        result = run(con, now=now, apply=apply,
                     docker=_load_json(args.docker_json), images=_load_json(args.images_json),
                     runner_project=(args.runner_project or None),
                     ttl_projects=args.ttl_project)
    finally:
        con.close()
    if args.quiet:
        applied = bool(apply)
        expired_list = result.get("expired") if applied else result.get("expire")
        collected_list = result.get("collected") if applied else result.get("collect")
        invariants = result.get("invariants") if not applied else result.get("invariantsAfter")
        summary = {"ok": not invariants, "applied": applied, "now": result.get("now"),
                   "expired": len(expired_list or []),
                   "enqueued": len(result.get("enqueued") or []),
                   "releasesSkipped": len(result.get("releasesSkipped") or []),
                   "collected": len(collected_list or []),
                   "domainsDisabled": sum(1 for item in (result.get("domainSync") or [])
                                          if item.get("ok") and item.get("enabled") is False),
                   "domainErrors": sum(1 for item in (result.get("domainSync") or [])
                                       if not item.get("ok")),
                   "invariants": invariants or []}
        print(json.dumps(summary, ensure_ascii=False, separators=(",", ":")))
        return 0 if summary["ok"] else 1
    if args.json and args.compact:
        print(json.dumps(result, ensure_ascii=False, separators=(",", ":")))
    elif args.json:
        print(json.dumps(result, ensure_ascii=False, indent=2))
    else:
        mode = "APPLY" if apply else "DRY-RUN"
        print(f"== janitor {mode} {result['now']} (enabled={result['enabled']})")
        for item in result.get("ttlFocus") or []:
            ttl = item["ttl"]
            print(f"  ttl     {item['project']}: idle={ttl['idleDays']}d hard={ttl['hardDays']}d "
                  f"({ttl['source']['idle']}/{ttl['source']['hard']})")
        for item in (result.get("expired") if apply else None) or result["expire"]:
            print(f"  expire  {item['project']} W{item['slot']} {item['reasons']}")
        for item in result.get("enqueued") or []:
            print(f"  release {item['project']} W{item['slot']} → job {item['jobId']}")
        for item in result.get("releasesSkipped") or []:
            print(f"  skip    {item['project']} W{item['slot']} → {item['reason']}")
        for item in (result.get("collected") if apply else None) or result["collect"]:
            print(f"  collect {item['project']} W{item['slot']} containers={item['appContainer']}")
        for item in result["images"]:
            print(f"  image   slot {item.get('slot')} {item.get('image') or item.get('id')}")
        for item in result["orphans"]["unregistered"]:
            print(f"  órfão   container sem linha: {item}")
        for item in result["orphans"]["missing"]:
            print(f"  órfão   linha sem container: {item}")
        if result["invariants"]:
            print("  INVARIANTES: " + "; ".join(result["invariants"]))
            return 1
    return 0 if not result.get("invariants") else 1


if __name__ == "__main__":
    raise SystemExit(main())
