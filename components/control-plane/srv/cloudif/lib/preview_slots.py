#!/usr/bin/env python3
"""Serviço de slots de Preview do CloudIFF — esqueleto do MVP do ADR-001 v2.

Responsabilidades (e o que NÃO é responsabilidade daqui):

  * alocar / liberar / renovar / listar / consultar slots (`project_preview_slots`);
  * validar branch e commit contra o contrato de execução (espelho Forgejo, sha fixado);
  * quotas: 2 por projeto (coluna `projects.preview_slots_limit`) e 6 globais;
  * TTL de preview de branch: 4 horas ativas (contrato 2026-12-21), com reativação/exclusão;
    o W1 canônico não tem TTL; pós-expiração retém volume/imagem por 7 dias;
  * auditoria em `project_preview_slot_events` (append-only) + `publication_jobs` (UI do Portal);
  * guarda de disco (> 90% bloqueia criação) e kill switch (`CLOUDIF_PREVIEW_SLOTS` off).

O que este módulo NÃO faz: falar com docker ou com o Forgejo. O materializador
(`cloudif-sgrep-v2-preview-deploy.py --slot N`) é quem cria containers, imagem, rede e gateway.
O Publisher NPM é sincronizado de forma opcional e best-effort (P1-D × P1-A): `sync_slot_domains`
delega a `preview_domains.py` (disable sem delete na expiração/liberação, enable na
reativação/online); falha do Publisher nunca derruba a transação do reaper.

O canônico (W1) é somente leitura para este serviço: `free_slot`/`rotate_secret`/quota nunca
o tocam, e o schema ainda tem trigger de imutabilidade (R7 do ADR).

Sem produção, sem segredos: todas as funções recebem `con` e `now`; o CLI só abre o banco que
você apontar e recusa o caminho de produção.
"""
from __future__ import annotations

import argparse
import base64
import calendar
import hashlib
import hmac
import json
import os
import re
import secrets as _secrets
import shutil
import sqlite3
import subprocess
import sys
import time
from pathlib import Path
from typing import Any

try:
    from cloudif_roles import WRITE_RANK, role_rank
except ModuleNotFoundError:  # carregamento por caminho absoluto, sem /srv/cloudif/lib no sys.path
    sys.path.insert(0, str(Path(__file__).resolve().parent))
    from cloudif_roles import WRITE_RANK, role_rank

# ---------------------------------------------------------------------------
# Constantes de produto (ADR §5.6) — todas sobrescrevíveis por ambiente
# ---------------------------------------------------------------------------
MAX_SLOTS_PER_PROJECT = 2
MAX_SLOTS_GLOBAL = 6
#: Contrato CONTRATO-PREVIEWS-20261221: preview de branch fica ativo no máximo 4 h; depois
#: precisa ser reativado (novo ciclo de até 4 h) ou excluído. O W1 canônico não tem TTL.
BRANCH_TTL_SECONDS = 14400
BRANCH_TTL_MIN_SECONDS = 300
#: Legado (slots anteriores ao contrato): mantidos só para leitura/compatibilidade de limites.
IDLE_TTL_DAYS = 7
HARD_TTL_DAYS = 30
RETENTION_AFTER_EXPIRE_DAYS = 7
DISK_USED_BLOCK_PERCENT = 90
IMAGES_PER_SLOT = 2
ADMIN_GROUP = "cloudif-tenants-admin"
PUBLIC_DOMAIN = "cloudiff.duckdns.org"

KILL_SWITCH_ENV = "CLOUDIF_PREVIEW_SLOTS"
DB_ENV = "CLOUDIF_PORTAL_DB"
PRODUCTION_DB = Path("/var/lib/cloudif/portal/cloudif-portal.db")

ACTIVE_STATUSES = ("provisioning", "online", "degraded")
TERMINAL_STATUSES = ("expired", "failed", "disabled")
WRITE_ROLES = ("owner", "developer", "editor", "maintainer", "admin", "write", "manager")  # legado; gate real usa role_rank
CANONICAL_KIND = "canonical"
BRANCH_KIND = "branch"

#: F18 do ADR: branch que mexe em dependências não é suportada (limitação declarada)
BLOCKED_CHANGE_PATTERNS = (
    re.compile(r"^pnpm-lock\.yaml$"),
    re.compile(r"^pnpm-workspace\.yaml$"),
    re.compile(r"^package-lock\.json$"),
    re.compile(r"^yarn\.lock$"),
    re.compile(r"^package\.json$"),
    re.compile(r"^(apps|packages)/[^/]+/(package\.json|pnpm-lock\.yaml)$"),
    re.compile(r"^(apps|packages)/[^/]+/.*\.patch$"),
)

_BRANCH_RE = re.compile(r"[A-Za-z0-9][A-Za-z0-9._/-]{0,119}")
_SHA_RE = re.compile(r"^[a-f0-9]{7,64}$")
_RESERVED_BRANCHES = ("main", "master", "HEAD")
_USER_RE = re.compile(r"[^A-Za-z0-9._-]+")
_LABEL_RE = re.compile(r"^[a-z0-9][a-z0-9._-]{0,31}$")
LABELS_MAX = 8
LABELS_SCHEMA_SQL = (
    "create table if not exists project_preview_slot_labels("
    "project_slug text not null, slot integer not null, label text not null, "
    "created_by text not null default '', created_at text not null, "
    "primary key(project_slug, slot, label))"
)


# ---------------------------------------------------------------------------
# Erros com código estável (contrato da API §5.2)
# ---------------------------------------------------------------------------
ERROR_STATUS: dict[str, int] = {
    "project_not_found": 404,
    "preview_slots_disabled": 409,
    "preview_slot_forbidden": 403,
    "preview_slot_owned_by_other": 403,
    "preview_slot_not_found": 404,
    "preview_slot_not_promotable": 409,
    "preview_slot_canonical_protected": 409,
    "preview_slot_canonical_missing": 409,
    "preview_slot_expired": 409,
    "preview_not_expired": 409,
    "preview_not_reactivatable": 409,
    "preview_reactivation_invalid": 400,
    "preview_slot_not_private": 409,
    "preview_slot_source_mismatch": 409,
    "preview_branch_invalid": 400,
    "preview_branch_reserved": 400,
    "preview_branch_is_canonical": 409,
    "preview_branch_not_in_repo": 400,
    "preview_branch_already_allocated": 409,
    "preview_labels_invalid": 400,
    "preview_slot_locked": 409,
    "preview_commit_invalid": 400,
    "preview_blocked_change": 400,
    "preview_quota_exceeded": 409,
    "preview_quota_disk": 409,
    "preview_stage_code_invalid": 400,
    "preview_public_number_invalid": 400,
    "slot_column_missing": 503,
    "invalid_csrf": 403,
    "invalid_release_flow_request": 400,
}


class PreviewSlotError(Exception):
    """Erro de domínio; vira `{ok:false,error:{code,message,detail}}` na borda HTTP."""

    def __init__(self, code: str, message: str, status: int | None = None,
                 detail: dict[str, Any] | None = None):
        super().__init__(message)
        self.code = code
        self.message = message
        self.status = int(status if status is not None else ERROR_STATUS.get(code, 409))
        self.detail = dict(detail or {})

    def body(self) -> dict[str, Any]:
        error: dict[str, Any] = {"code": self.code, "message": self.message}
        if self.detail:
            error["detail"] = self.detail
        return {"ok": False, "error": error, "effectsExecuted": False,
                "secretValuesIncluded": False}


# ---------------------------------------------------------------------------
# Tempo e configuração
# ---------------------------------------------------------------------------
def now_iso(now: float | None = None) -> str:
    """Mesmo formato de `_now()` do Portal (`publications:1863`)."""
    stamp = time.gmtime(time.time() if now is None else float(now))
    return time.strftime("%Y-%m-%dT%H:%M:%SZ", stamp)


def parse_iso(value: str | None) -> float | None:
    text = str(value or "").strip()
    if not text:
        return None
    for fmt in ("%Y-%m-%dT%H:%M:%SZ", "%Y-%m-%dT%H:%M:%S", "%Y-%m-%d %H:%M:%S"):
        try:
            return float(calendar.timegm(time.strptime(text, fmt)))
        except ValueError:
            continue
    try:
        return float(text)
    except ValueError:
        return None


def _days(days: float) -> int:
    return int(round(float(days) * 86400))


def normalize_labels(labels: Any) -> list[str]:
    """Labels opcionais do preview de branch (até 8, minúsculas, `[a-z0-9._-]`).

    Aceita lista/tupla, string separada por vírgula/espaço ou dict (chaves). `None`/vazio → [].
    """
    if labels is None:
        return []
    if isinstance(labels, str):
        raw = [part for part in re.split(r"[,\s]+", labels) if part]
    elif isinstance(labels, dict):
        raw = list(labels.keys())
    elif isinstance(labels, (list, tuple, set)):
        raw = list(labels)
    else:
        raise PreviewSlotError(
            "preview_labels_invalid",
            "Labels devem ser uma lista de textos ou string separada por vírgulas.", 400)
    out: list[str] = []
    for item in raw:
        text = str(item or "").strip().lower()
        if not text:
            continue
        if not _LABEL_RE.fullmatch(text):
            raise PreviewSlotError(
                "preview_labels_invalid",
                f"Label inválido: {item!r}. Use até 32 caracteres [a-z0-9._-], começando por letra/número.",
                400, detail={"label": str(item)[:40]})
        if text not in out:
            out.append(text)
    if len(out) > LABELS_MAX:
        raise PreviewSlotError(
            "preview_labels_invalid", f"Máximo de {LABELS_MAX} labels por preview.", 400,
            detail={"count": len(out), "max": LABELS_MAX})
    return out


def effective_status(row: dict[str, Any], now: float | None = None) -> str:
    """Status efetivo: slot ativo com `expires_at`/`hard_expires_at` vencido já é `expired`.

    Quota por contagem somada ao TTL 4h, reutilização/reabertura e dedupe usam este status
    mesmo antes de o reaper varrer a linha, para não bloquear/quota-duplicar um slot vencido.
    """
    status = str(row.get("status") or "").strip().lower()
    if status in ACTIVE_STATUSES:
        stamp = time.time() if now is None else float(now)
        expires = parse_iso(row.get("expires_at"))
        hard = parse_iso(row.get("hard_expires_at"))
        deadline = parse_iso(row.get("deadline_at")) or hard
        if ((expires is not None and expires <= stamp)
                or (hard is not None and hard <= stamp)
                or (deadline is not None and deadline <= stamp)):
            return "expired"
    return status


def begin_immediate(con: sqlite3.Connection) -> None:
    """Serializa admissão/quota/dedupe: uma transação de escrita por vez (cross-thread/process)."""
    try:
        if con.in_transaction:
            return
        con.execute("begin immediate")
    except sqlite3.OperationalError:
        # já dentro de transação de escrita (chamada encadeada): segue no mesmo lock
        pass


def env_int(name: str, default: int) -> int:
    try:
        return int(str(os.environ.get(name, "")).strip())
    except ValueError:
        return int(default)


def is_enabled() -> bool:
    """Kill switch. Default OFF: só liga com valor explícito (`on`/`1`/`true`).

    ADR §5.8: `CLOUDIF_PREVIEW_SLOTS=off` → API 409, UI esconde ações, janitor só reporta.
    Default off é a postura segura antes das decisões humanas H1–H6.
    """
    value = str(os.environ.get(KILL_SWITCH_ENV, "")).strip().lower()
    return value in {"1", "on", "true", "yes", "sim", "enabled"}


def require_enabled() -> None:
    if not is_enabled():
        raise PreviewSlotError(
            "preview_slots_disabled",
            f"Previews múltiplos estão desligados ({KILL_SWITCH_ENV} != on). "
            "O W1 canônico segue intacto.",
        )


def limits() -> dict[str, int]:
    return {
        "perProject": max(1, env_int("CLOUDIF_PREVIEW_SLOTS_MAX_PER_PROJECT", MAX_SLOTS_PER_PROJECT)),
        "global": max(1, env_int("CLOUDIF_PREVIEW_SLOTS_MAX_GLOBAL", MAX_SLOTS_GLOBAL)),
        "idleTtlDays": env_int("CLOUDIF_PREVIEW_SLOTS_IDLE_DAYS", IDLE_TTL_DAYS),
        "hardTtlDays": env_int("CLOUDIF_PREVIEW_SLOTS_HARD_DAYS", HARD_TTL_DAYS),
        "branchTtlSeconds": branch_ttl_seconds(),
        "retentionDays": env_int("CLOUDIF_PREVIEW_SLOTS_RETENTION_DAYS", RETENTION_AFTER_EXPIRE_DAYS),
        "diskBlockPercent": env_int("CLOUDIF_PREVIEW_SLOTS_DISK_PERCENT", DISK_USED_BLOCK_PERCENT),
        "imagesPerSlot": env_int("CLOUDIF_PREVIEW_SLOTS_IMAGES_PER_SLOT", IMAGES_PER_SLOT),
    }


def branch_ttl_seconds() -> int:
    """Janela ativa de um preview de branch: 4 h (300..14400 s), nunca acima do contrato."""
    value = env_int("CLOUDIF_PREVIEW_BRANCH_TTL_SECONDS", BRANCH_TTL_SECONDS)
    return max(BRANCH_TTL_MIN_SECONDS, min(BRANCH_TTL_SECONDS, value))


#: TTL por projeto (tarefa 3B): colunas ADITIVAS em `projects`. NULL = herda env/constante,
#: o que mantém o override global (`CLOUDIF_PREVIEW_SLOTS_IDLE_DAYS`) funcionando para quem
#: não definiu nada — e deixa o valor explícito do projeto vencer quando existir.
PROJECT_TTL_IDLE_COLUMN = "preview_slots_ttl_idle_days"
PROJECT_TTL_HARD_COLUMN = "preview_slots_ttl_hard_days"


def project_ttl(con: sqlite3.Connection, slug: str) -> dict[str, Any]:
    """TTL efetivo de um preview de branch: janela ativa de 4 h do contrato 2026-12-21.

    As colunas de projeto em dias (`preview_slots_ttl_idle_days`/`_hard_days`) continuam no
    schema para leitura, mas não podem mais alongar um preview de branch além de 4 h; o W1
    canônico não tem TTL (`expire_due` só varre `kind='branch'`). Devolve `idleSeconds`/
    `hardSeconds` (4 h) e os campos em dias por compatibilidade com a UI/CLI.
    """
    caps = limits()
    seconds = int(caps["branchTtlSeconds"])
    return {"idleDays": round(seconds / 86400, 4), "hardDays": round(seconds / 86400, 4),
            "idleSeconds": seconds, "hardSeconds": seconds,
            "retentionDays": int(caps["retentionDays"]),
            "source": {"idle": "contract-4h", "hard": "contract-4h"}}


def projects_ttl(con: sqlite3.Connection) -> list[dict[str, Any]]:
    """TTL efetivo de todos os projetos (para ops/UI; não escreve nada)."""
    out = []
    try:
        slugs = [str(row[0]) for row in con.execute("select slug from projects order by slug")]
    except sqlite3.Error:
        return out
    for slug in slugs:
        ttl = project_ttl(con, slug)
        out.append({"project": slug, "idleDays": ttl["idleDays"], "hardDays": ttl["hardDays"],
                    "idleSeconds": ttl.get("idleSeconds"), "hardSeconds": ttl.get("hardSeconds"),
                    "retentionDays": ttl["retentionDays"], "source": ttl["source"]})
    return out


# ---------------------------------------------------------------------------
# Reaper TTL 4h — schema ADITIVO: deadline_at/last_activity_at + motivo/data
# ---------------------------------------------------------------------------
#: Contrato do reaper (estudo Dokploy §3, achado 3): cada ciclo ativo de preview de branch
#: tem `expires_at` (janela ociosa) e `deadline_at` (limite absoluto do ciclo); atividade
#: atualiza `last_activity_at`, mas NÃO estende o deadline; vencido, o reaper transita para
#: `expired` gravando `expired_at` + `expired_reason` e auditando; reativar = novo ciclo
#: (até 4 h) no mesmo slot, incrementando `activation_cycle` e limpando motivo/data.
REAPER_COLUMNS: tuple[tuple[str, str], ...] = (
    ("deadline_at", "TEXT"),
    ("last_activity_at", "TEXT"),
    ("expired_at", "TEXT"),
    ("expired_reason", "TEXT NOT NULL DEFAULT ''"),
    ("activation_cycle", "INTEGER NOT NULL DEFAULT 1"),
    ("gc_at", "TEXT"),
)

_EVENTS_DDL = """CREATE TABLE __NAME__(
  id           INTEGER PRIMARY KEY AUTOINCREMENT,
  project_slug TEXT NOT NULL,
  slot         INTEGER NOT NULL DEFAULT 0,
  operation    TEXT NOT NULL,
  actor        TEXT NOT NULL,
  outcome      TEXT NOT NULL DEFAULT 'accepted',
  detail_json  TEXT NOT NULL DEFAULT '{}',
  created_at   TEXT NOT NULL,
  CHECK(operation IN ('preview_slot_create','preview_slot_materialize','preview_slot_renew',
                      'preview_slot_reactivate','preview_slot_release','preview_slot_expire',
                      'preview_slot_gc','preview_slot_rotate_secret','preview_slot_denied')),
  CHECK(outcome IN ('accepted','rejected','dry_run'))
)"""

_EVENTS_INDEX_DDL = ("CREATE INDEX idx_pps_events ON "
                     "project_preview_slot_events(project_slug, slot, id DESC)")
_EVENTS_TRIGGERS_DDL = (
    "CREATE TRIGGER trg_pps_events_no_update BEFORE UPDATE ON project_preview_slot_events "
    "BEGIN SELECT RAISE(ABORT,'preview_slot_events_append_only'); END",
    "CREATE TRIGGER trg_pps_events_no_delete BEFORE DELETE ON project_preview_slot_events "
    "BEGIN SELECT RAISE(ABORT,'preview_slot_events_append_only'); END",
)


def table_columns(con: sqlite3.Connection, table: str) -> set[str]:
    try:
        return {str(row[1]) for row in con.execute(f"pragma table_info({table})")}
    except sqlite3.Error:
        return set()


def has_column(con: sqlite3.Connection, table: str, column: str) -> bool:
    return column in table_columns(con, table)


def _migrate_events_reactivate(con: sqlite3.Connection) -> bool:
    """Amplia o CHECK de `project_preview_slot_events` para aceitar `preview_slot_reactivate`.

    SQLite não altera CHECK in-place: rebuild transacional preservando ids, índice e os
    triggers append-only (o DROP da tabela antiga leva triggers/índice; recriados aqui).
    Idempotente: não faz nada quando a operação já está no schema.
    """
    row = con.execute(
        "select sql from sqlite_master where type='table' and name='project_preview_slot_events'"
    ).fetchone()
    if row is None or "preview_slot_reactivate" in str(row[0] or ""):
        return False
    con.execute("savepoint reaper_events")
    try:
        con.execute(_EVENTS_DDL.replace("__NAME__", "project_preview_slot_events_reaper"))
        con.execute(
            "insert into project_preview_slot_events_reaper"
            "(id,project_slug,slot,operation,actor,outcome,detail_json,created_at) "
            "select id,project_slug,slot,operation,actor,outcome,detail_json,created_at "
            "from project_preview_slot_events")
        con.execute("drop table project_preview_slot_events")
        con.execute("alter table project_preview_slot_events_reaper "
                    "rename to project_preview_slot_events")
        con.execute(_EVENTS_INDEX_DDL)
        for ddl in _EVENTS_TRIGGERS_DDL:
            con.execute(ddl)
    except Exception:
        con.execute("rollback to reaper_events")
        con.execute("release reaper_events")
        raise
    con.execute("release reaper_events")
    return True


def ensure_reaper_schema(con: sqlite3.Connection) -> dict[str, Any]:
    """Migração aditiva e idempotente do reaper (colunas + CHECK de evento + backfill).

    Não abre transação própria: junta-se à transação do chamador (allocate/expire/reap) e é
    seguro repetir — só adiciona coluna ausente e só preenche o que está NULL/vazio.
    """
    cols = table_columns(con, "project_preview_slots")
    if not cols:
        return {"applied": False, "missingTable": True}
    added: list[str] = []
    for name, ddl in REAPER_COLUMNS:
        if name not in cols:
            con.execute(f"alter table project_preview_slots add column {name} {ddl}")
            added.append(name)
    con.execute(
        "update project_preview_slots set deadline_at=coalesce(nullif(deadline_at,''),"
        "expires_at,hard_expires_at) where kind='branch' and deadline_at is null")
    con.execute(
        "update project_preview_slots set last_activity_at=coalesce(nullif(last_activity_at,''),"
        "last_used_at,created_at) where last_activity_at is null")
    con.execute(
        "update project_preview_slots set expired_at=coalesce(nullif(expired_at,''),"
        "released_at,expires_at) where status in ('expired','failed','disabled') "
        "and expired_at is null")
    con.execute(
        "update project_preview_slots set expired_reason=case "
        "when message like 'TTL vencido%' then 'ttl_vencido' "
        "when message like 'Liberado por %' then 'manual_release' "
        "when message like 'Criação do W%falhou%' then 'create_failed' "
        "when message like 'Reativado%' then '' else 'legacy' end "
        "where status in ('expired','failed','disabled') and coalesce(expired_reason,'')=''")
    # slots já auditados como gc no passado (eventos antigos em massa) não geram evento novo
    con.execute(
        "update project_preview_slots set gc_at=coalesce(expired_at,released_at,expires_at,created_at) "
        "where status='expired' and gc_at is null and exists ("
        "select 1 from project_preview_slot_events e where e.project_slug=project_preview_slots.project_slug "
        "and e.slot=project_preview_slots.slot and e.operation='preview_slot_gc')")
    events = _migrate_events_reactivate(con)
    return {"applied": True, "addedColumns": added, "eventsReactivate": events}


# ---------------------------------------------------------------------------
# Banco
# ---------------------------------------------------------------------------
def connect(db_path: str | Path | None = None, *, readonly: bool = False) -> sqlite3.Connection:
    path = Path(db_path or os.environ.get(DB_ENV) or PRODUCTION_DB)
    if readonly:
        con = sqlite3.connect(f"file:{path}?mode=ro", uri=True, timeout=30)
    else:
        con = sqlite3.connect(str(path), timeout=30)
    con.row_factory = sqlite3.Row
    con.execute("pragma busy_timeout=30000")
    return con


def ensure_labels_schema(con: sqlite3.Connection) -> bool:
    try:
        con.execute(LABELS_SCHEMA_SQL)
        return True
    except sqlite3.Error:
        return False


def slot_labels(con: sqlite3.Connection, slug: str, slot: int) -> list[str]:
    sql = ("select label from project_preview_slot_labels where project_slug=? and slot=? "
           "order by label")
    try:
        rows = con.execute(sql, (slug, int(slot))).fetchall()
    except sqlite3.Error:
        ensure_labels_schema(con)
        try:
            rows = con.execute(sql, (slug, int(slot))).fetchall()
        except sqlite3.Error:
            return []
    return [str(row[0]) for row in rows if str(row[0] or "")]


def slot_labels_map(con: sqlite3.Connection, slug: str) -> dict[int, list[str]]:
    out: dict[int, list[str]] = {}
    try:
        rows = con.execute(
            "select slot,label from project_preview_slot_labels where project_slug=? order by slot,label",
            (slug,)).fetchall()
    except sqlite3.Error:
        return out
    for row in rows:
        out.setdefault(int(row[0]), []).append(str(row[1]))
    return out


def set_slot_labels(con: sqlite3.Connection, slug: str, slot: int, labels: Any,
                    actor: str = "", now: float | None = None) -> list[str]:
    normalized = normalize_labels(labels)
    ensure_labels_schema(con)
    con.execute("delete from project_preview_slot_labels where project_slug=? and slot=?",
                (slug, int(slot)))
    stamp = now_iso(now)
    for label in normalized:
        con.execute(
            "insert or ignore into project_preview_slot_labels(project_slug,slot,label,created_by,created_at) "
            "values(?,?,?,?,?)", (slug, int(slot), label, str(actor or ""), stamp))
    return normalized


# ---------------------------------------------------------------------------
# Identidade / endereço
# ---------------------------------------------------------------------------
def stage_code(slot: int) -> str:
    return "W" + str(int(slot))


def stage_identity(public_number: int, slot: int) -> dict[str, str]:
    """Idêntico a `_stage_identity(num,'preview',n)` (publications:821-825)."""
    number = int(public_number)
    if number < 1 or number > 999999:
        raise PreviewSlotError("preview_public_number_invalid", f"public_number inválido: {public_number}")
    name = f"{number}-w{int(slot)}-preview"
    hostname = name + "." + PUBLIC_DOMAIN
    return {"code": stage_code(slot), "name": name, "hostname": hostname,
            "url": "https://" + hostname + "/"}


def public_number(con: sqlite3.Connection, slug: str) -> int:
    row = con.execute("select public_number from project_public_ids where project_slug=?", (slug,)).fetchone()
    if row is None:
        raise PreviewSlotError("project_not_found", f"projeto {slug} não possui número público", 404)
    return int(row[0])


def sync_slot_domains(con: sqlite3.Connection, entries: list[dict[str, Any]], *,
                      enabled: bool, reason: str = "", actor: str = "janitor") -> list[dict[str, Any]]:
    """Sincroniza a intenção de domínio no Publisher NPM para slots de branch (P1-D × P1-A).

    Best-effort: nunca levanta exceção e nunca age em cópia/ensaio do DB (só quando a
    conexão é o DB de produção configurado). O slot canônico (W1) é sempre ignorado.
    Devolve um resultado por slot processado (não inclui os ignorados) para ser anexado
    ao resumo do reaper/às respostas de liberação/reativação.
    """
    results: list[dict[str, Any]] = []
    if not entries:
        return results
    try:
        import preview_domains
    except Exception as exc:
        return [{"project": str(item.get("project") or ""), "slot": int(item.get("slot") or 0),
                 "ok": False, "error": "preview_domains_unavailable", "detail": type(exc).__name__}
                for item in entries]
    if not preview_domains.sync_enabled() or not preview_domains.is_production_db(con):
        return results
    for item in entries:
        project = str(item.get("project") or "")
        slot = int(item.get("slot") or 0)
        if slot < 2:
            continue
        number = 0
        try:
            number = int(item.get("public_number") or 0)
        except (TypeError, ValueError):
            number = 0
        if number < 1:
            try:
                number = public_number(con, project)
            except Exception:
                number = 0
        if number < 1:
            results.append({"project": project, "slot": slot, "ok": False,
                            "error": "public_number_missing"})
            continue
        try:
            outcome = preview_domains.sync_slot_domain(
                number, slot, enabled=enabled, reason=reason, actor=actor)
        except Exception as exc:  # defesa extra: o helper já é best-effort
            outcome = {"ok": False, "error": "publisher_sync_exception",
                       "detail": type(exc).__name__}
        results.append({"project": project, "slot": slot, **outcome})
    return results


# ---------------------------------------------------------------------------
# Autorização (ACL do projeto + grants do slot)
# ---------------------------------------------------------------------------
def _subject_groups(user: dict[str, Any]) -> set[str]:
    return {str(g).strip().lower() for g in (user.get("groups") or []) if str(g).strip()}


def _username(user: dict[str, Any]) -> str:
    return str(user.get("username") or "").strip().lower()


def is_admin(user: dict[str, Any]) -> bool:
    if user.get("admin") is True:
        return True
    return ADMIN_GROUP in _subject_groups(user)


def project_access(con: sqlite3.Connection, slug: str, user: dict[str, Any]) -> dict[str, Any]:
    """Espelha `_project_allowed` (publications:630-645) + `project_acl.role`."""
    row = con.execute("select slug,owner,created_by from projects where slug=?", (slug,)).fetchone()
    if row is None:
        raise PreviewSlotError("project_not_found", "Projeto não encontrado.", 404)
    keys = set(row.keys())
    owner = str((row["owner"] if "owner" in keys else "") or
                (row["created_by"] if "created_by" in keys else "") or "").strip().lower()
    who = _username(user)
    groups = _subject_groups(user)
    roles: list[str] = []
    if is_admin(user):
        roles.append("admin")
    if who and who == owner:
        roles.append("owner")
    try:
        acl_rows = con.execute(
            "select subject_type,subject,role from project_acl where slug=?", (slug,)
        ).fetchall()
    except sqlite3.Error:
        acl_rows = []
    for acl in acl_rows:
        subject_type = str(acl[0] or "").strip().lower()
        subject = str(acl[1] or "").strip().lower()
        role = str(acl[2] or "viewer").strip().lower() or "viewer"
        if subject_type == "user" and subject and subject == who:
            roles.append(role)
        elif subject_type == "group" and subject and subject in groups:
            roles.append(role)
    return {
        "project": slug,
        "owner": owner,
        "username": who,
        "groups": sorted(groups),
        "roles": sorted(set(roles)),
        "canRead": bool(roles),
        "canWrite": any(role_rank(role) >= WRITE_RANK for role in roles),
        "isOwner": "owner" in roles,
        "admin": "admin" in roles,
    }


def _require_read(access: dict[str, Any]) -> None:
    if not access.get("canRead"):
        raise PreviewSlotError("preview_slot_forbidden", "Você não possui acesso a este projeto.", 403)


def _require_write(access: dict[str, Any]) -> None:
    if not access.get("canWrite"):
        raise PreviewSlotError(
            "preview_slot_forbidden",
            "Criar ou alterar slot exige permissão de escrita no projeto (H2-a).",
            403,
        )


def slot_grants(con: sqlite3.Connection, slug: str, slot: int | None = None) -> list[dict[str, Any]]:
    sql = ("select project_slug,slot,subject_type,subject,permission,created_by,created_at "
           "from project_preview_slot_grants where project_slug=?")
    params: list[Any] = [slug]
    if slot is not None:
        sql += " and slot=?"
        params.append(int(slot))
    return [dict(row) for row in con.execute(sql + " order by slot,subject_type,subject", params)]


def can_manage_slot(con: sqlite3.Connection, access: dict[str, Any], row: dict[str, Any]) -> bool:
    if access.get("admin") or access.get("isOwner"):
        return True
    # Membro com escrita no projeto (rank>=60) tambem gerencia slots, alem do dono do slot.
    if access.get("canWrite"):
        return True
    who = str(access.get("username") or "").strip().lower()
    if who and who in {str(row.get("owner") or "").strip().lower(),
                       str(row.get("created_by") or "").strip().lower()}:
        return True
    groups = {str(group).strip().lower() for group in (access.get("groups") or [])}
    for grant in slot_grants(con, str(row.get("project_slug")), int(row.get("slot"))):
        if str(grant.get("permission")) != "manage":
            continue
        subject = str(grant.get("subject") or "").strip().lower()
        if grant["subject_type"] == "user" and subject and subject == who:
            return True
        if grant["subject_type"] == "group" and subject in groups:
            return True
    return False


def _require_manage(con: sqlite3.Connection, access: dict[str, Any], row: dict[str, Any]) -> None:
    if not can_manage_slot(con, access, row):
        raise PreviewSlotError(
            "preview_slot_owned_by_other",
            f"O slot W{int(row['slot'])} pertence a {row.get('owner') or row.get('created_by') or 'outro usuário'}; "
            "só o dono, o responsável pelo projeto ou um administrador pode alterá-lo.",
            403,
        )


# ---------------------------------------------------------------------------
# Segredos do Basic Auth (hash no banco; senha devolvida uma única vez)
# ---------------------------------------------------------------------------
def hash_basic_auth(password: str, user: str = "") -> str:
    """Gera hash aceito por `auth_basic_user_file` do nginx.

    Prefere `htpasswd -nbB` (bcrypt) ou `-nbm` (apr1) quando o binário existe; sem ele, usa
    `{SHA}` (SHA-1 + base64, esquema nativo do nginx). `{SHA}` é aceitável aqui porque a senha
    é aleatória de 24+ caracteres e o transporte é TLS — o ADR pede htpasswd, não pbkdf2.
    """
    binary = shutil.which("htpasswd")
    if binary:
        for flag in ("-nbB", "-nbm"):
            try:
                proc = subprocess.run(
                    [binary, flag, user or "preview", password],
                    stdout=subprocess.PIPE, stderr=subprocess.DEVNULL, timeout=5,
                )
                if proc.returncode == 0 and b":" in proc.stdout:
                    hashed = proc.stdout.decode("utf-8", "ignore").split(":", 1)[1].strip()
                    if hashed.startswith(("{SHA}", "$apr1$", "$2")):
                        return hashed
            except (OSError, subprocess.SubprocessError):
                continue
    digest = hashlib.sha1(password.encode("utf-8")).digest()
    return "{SHA}" + base64.b64encode(digest).decode("ascii")


def verify_basic_auth(password: str, stored: str) -> bool:
    """Verificação usada em teste; os esquemas fortes ficam com o nginx/crypt."""
    stored = str(stored or "")
    if stored.startswith("{SHA}"):
        digest = hashlib.sha1(str(password).encode("utf-8")).digest()
        return hmac.compare_digest(stored[5:], base64.b64encode(digest).decode("ascii"))
    return False


def new_basic_auth(slug: str, slot: int) -> dict[str, str]:
    user = _USER_RE.sub("-", f"{slug[:20]}-w{int(slot)}").strip("-") or f"preview-w{int(slot)}"
    password = _secrets.token_urlsafe(24)
    return {"user": user, "password": password, "hash": hash_basic_auth(password, user)}


# ---------------------------------------------------------------------------
# Auditoria
# ---------------------------------------------------------------------------
def record_event(con: sqlite3.Connection, *, project: str, slot: int, operation: str,
                 actor: str, outcome: str = "accepted",
                 detail: dict[str, Any] | None = None, now: float | None = None) -> int:
    cursor = con.execute(
        "insert into project_preview_slot_events(project_slug,slot,operation,actor,outcome,detail_json,created_at) "
        "values(?,?,?,?,?,?,?)",
        (project, int(slot), operation, str(actor or "portal"), outcome,
         json.dumps(detail or {}, ensure_ascii=False, sort_keys=True), now_iso(now)),
    )
    return int(cursor.lastrowid or 0)


def enqueue_job(con: sqlite3.Connection, *, project: str, actor: str, operation: str,
                step: str = "queued", message: str = "",
                detail: dict[str, Any] | None = None, now: float | None = None) -> int:
    """Grava em `publication_jobs` ANTES de efetivar (ADR §5.7) e devolve o id do job."""
    cursor = con.execute(
        "insert into publication_jobs(project_slug,actor,status,step,message,detail_json,"
        "created_at,environment,operation) values(?,?,?,?,?,?,?,?,?)",
        (project, str(actor or "portal"), "queued", step, str(message or ""),
         json.dumps(detail or {}, ensure_ascii=False, sort_keys=True), now_iso(now),
         "preview", operation),
    )
    return int(cursor.lastrowid or 0)


def _audit(con: sqlite3.Connection, *, row: dict[str, Any] | None, project: str, slot: int,
           operation: str, actor: str, detail: dict[str, Any], job: bool = True,
           message: str = "", now: float | None = None) -> int | None:
    record_event(con, project=project, slot=slot, operation=operation, actor=actor,
                 detail=detail, now=now)
    if not job:
        return None
    return enqueue_job(con, project=project, actor=actor, operation=operation,
                       message=message or operation, detail=detail, now=now)


# ---------------------------------------------------------------------------
# Leituras
# ---------------------------------------------------------------------------
def _slot_row(con: sqlite3.Connection, slug: str, slot: int) -> dict[str, Any] | None:
    row = con.execute(
        "select * from project_preview_slots where project_slug=? and slot=?",
        (slug, int(slot)),
    ).fetchone()
    return dict(row) if row else None


def get_slot(con: sqlite3.Connection, slug: str, slot: int,
             user: dict[str, Any] | None = None) -> dict[str, Any]:
    access = project_access(con, slug, user or {})
    _require_read(access)
    row = _slot_row(con, slug, slot)
    if row is None:
        raise PreviewSlotError("preview_slot_not_found", f"slot W{int(slot)} não existe neste projeto.", 404)
    return row


def canonical_slot_row(con: sqlite3.Connection, slug: str) -> dict[str, Any] | None:
    row = con.execute(
        "select * from project_preview_slots where project_slug=? and kind='canonical'", (slug,)
    ).fetchone()
    return dict(row) if row else None


def _slot_view(con: sqlite3.Connection, row: dict[str, Any], access: dict[str, Any],
               now: float | None = None) -> dict[str, Any]:
    stamp = time.time() if now is None else float(now)
    expires = parse_iso(row.get("expires_at"))
    hard = parse_iso(row.get("hard_expires_at"))
    deadline = parse_iso(row.get("deadline_at")) or hard or expires
    status = effective_status(row, stamp)
    commit = str(row.get("source_commit") or "")
    branch = str(row.get("source_ref") or "")
    source_mode = str(row.get("source_mode") or "")
    source_repo = str(row.get("source_repo") or "")
    image = str(row.get("image") or "")
    image_id = str(row.get("image_id") or "")
    if str(row.get("kind") or "") == CANONICAL_KIND:
        # colunas de origem do slot canônico são imutáveis (trigger);
        # a proveniência viva do W1 fica em project_preview_source_links.
        try:
            link = con.execute(
                "select source_branch, source_commit, source_repo, image_id "
                "from project_preview_source_links "
                "where project_slug=? and coalesce(slot,1)=1",
                (str(row.get("project_slug") or ""),),
            ).fetchone()
        except sqlite3.Error:
            link = None
        if link:
            branch = str(link["source_branch"] or branch)
            commit = str(link["source_commit"] or commit)
            source_repo = str(link["source_repo"] or source_repo)
            source_mode = "source-linked" if link["source_commit"] else source_mode
            image_id = str(link["image_id"] or image_id)
    return {
        "slot": int(row["slot"]),
        "stageCode": str(row.get("stage_code") or stage_code(row["slot"])),
        "kind": str(row.get("kind") or ""),
        "canonical": str(row.get("kind")) == CANONICAL_KIND,
        "promotable": False,
        "status": status,
        "url": str(row.get("url") or ""),
        "hostname": str(row.get("hostname") or ""),
        "branch": branch,
        "commit": commit[:12],
        "fullCommit": commit,
        "sourceMode": source_mode,
        "sourceRepo": source_repo,
        "labels": slot_labels(con, str(row.get("project_slug") or ""), int(row["slot"])),
        "dedupeKey": f"{row.get('project_slug')}:{branch}:{commit}",
        "image": image,
        "imageId": image_id,
        "githubRef": branch if str(row.get("kind") or "") == CANONICAL_KIND else "",
        "githubSha": commit if str(row.get("kind") or "") == CANONICAL_KIND else "",
        "private": bool(row.get("private")),
        "owner": str(row.get("owner") or ""),
        "createdBy": str(row.get("created_by") or ""),
        "createdAt": str(row.get("created_at") or ""),
        "lastUsedAt": row.get("last_used_at"),
        "lastActivityAt": row.get("last_activity_at") or row.get("last_used_at") or row.get("created_at"),
        "expiresAt": row.get("expires_at"),
        "hardExpiresAt": row.get("hard_expires_at"),
        "deadlineAt": row.get("deadline_at") or row.get("hard_expires_at"),
        "expiredAt": row.get("expired_at") or (row.get("released_at") if status == "expired" else None),
        "expiredReason": str(row.get("expired_reason") or ""),
        "activationCycle": int(row.get("activation_cycle") or 1),
        "expiresInDays": (round((expires - stamp) / 86400, 1) if expires else None),
        "hardExpiresInDays": (round((hard - stamp) / 86400, 1) if hard else None),
        "expiresInHours": (round((expires - stamp) / 3600, 2) if expires else None),
        "hardExpiresInHours": (round((hard - stamp) / 3600, 2) if hard else None),
        "deadlineInHours": (round((deadline - stamp) / 3600, 2) if deadline else None),
        "message": str(row.get("message") or ""),
        "mine": bool(access.get("username")) and access["username"] in {
            str(row.get("owner") or "").lower(), str(row.get("created_by") or "").lower()
        },
    }


def list_slots(con: sqlite3.Connection, slug: str, user: dict[str, Any],
               now: float | None = None) -> dict[str, Any]:
    """Payload de `preview/slots/list` — cache 30 s, zero chamada a agente (F16/R5)."""
    access = project_access(con, slug, user or {})
    _require_read(access)
    rows = [dict(row) for row in con.execute(
        "select * from project_preview_slots where project_slug=? order by slot", (slug,)
    )]
    canonical = next((row for row in rows if row.get("kind") == CANONICAL_KIND), None)
    views = [_slot_view(con, row, access, now) for row in rows]
    return {
        "ok": True,
        "project": slug,
        "canonicalSlot": int(canonical["slot"]) if canonical else None,
        "slots": views,
        "limits": limits(),
        "policy": {"quotaMode": "count+ttl", "branchTtlSeconds": branch_ttl_seconds()},
        "access": {
            "username": str(access.get("username") or ""),
            "roles": list(access.get("roles") or []),
            "canRead": bool(access.get("canRead")),
            "canWrite": bool(access.get("canWrite")),
            "isOwner": bool(access.get("isOwner")),
            "admin": bool(access.get("admin")),
        },
        "usage": {
            "project": _project_usage(con, slug, now),
            "global": _global_usage(con, now),
        },
        "disabled": not is_enabled(),
        "cacheSeconds": 30,
        "effectsExecuted": False,
        "secretValuesIncluded": False,
    }


def reconcile_stuck_provisioning(con: sqlite3.Connection, slug: str, *,
                                 now: float | None = None,
                                 limit: int = 60) -> list[dict[str, Any]]:
    """Fecha slots `provisioning` cujo último job de criação FALHOU (estado preso).

    O runner marca o job como `failed`, mas até esta correção deixava a linha do slot em
    `provisioning` — a UI ficava "preparando…" para sempre e a quota seguia consumida. Aqui a
    reconciliação é idempotente e conservadora:

    * só slot de branch em `provisioning`;
    * só quando o job de criação/materialização MAIS RECENTE daquele slot está `failed`;
    * nunca toca o canônico (W1) nem um slot sem job (recém-alocado, fila ainda vazia).

    Devolve a lista dos slots reconciliados (para o corpo de `preview/slots/list`).
    """
    rows = [dict(row) for row in con.execute(
        "select * from project_preview_slots where project_slug=? and kind='branch' "
        "and status='provisioning' order by slot", (slug,)
    )]
    if not rows:
        return []
    try:
        jobs = [dict(row) for row in con.execute(
            "select id,status,operation,message,detail_json from publication_jobs "
            "where project_slug=? and environment='preview' "
            "and operation in ('preview_slot_create','preview_slot_materialize') "
            "order by id desc limit ?", (slug, int(limit)),
        )]
    except sqlite3.Error:
        return []
    latest: dict[int, dict[str, Any]] = {}
    for job in jobs:
        try:
            detail = json.loads(job.get("detail_json") or "{}")
        except (TypeError, ValueError):
            detail = {}
        slot = detail.get("slot")
        if str(slot or "").isdigit():
            latest.setdefault(int(slot), job)
    changed: list[dict[str, Any]] = []
    stamp = now_iso(now)
    for row in rows:
        slot = int(row["slot"])
        job = latest.get(slot)
        if job is None or str(job.get("status") or "") != "failed":
            continue
        job_id = int(job["id"])
        reason = str(job.get("message") or "sem detalhe").strip()[:240]
        message = (f"Criação do W{slot} falhou (job #{job_id}): {reason}. "
                   "Slot liberado para exclusão/recriação; o runtime é limpo pelo runner.")
        cols = table_columns(con, "project_preview_slots")
        if {"expired_at", "expired_reason"} <= cols:
            con.execute(
                "update project_preview_slots set status='failed', message=?, "
                "expired_at=coalesce(expired_at,?), expired_reason=coalesce(nullif(expired_reason,''),'create_failed'), "
                "revision=revision+1 "
                "where project_slug=? and slot=? and kind='branch' and status='provisioning'",
                (message, stamp, slug, slot),
            )
        else:
            con.execute(
                "update project_preview_slots set status='failed', message=?, revision=revision+1 "
                "where project_slug=? and slot=? and kind='branch' and status='provisioning'",
                (message, slug, slot),
            )
        detail = {"slot": slot, "jobId": job_id, "jobStatus": "failed", "jobMessage": reason,
                  "reason": "create_failed", "reconciledAt": stamp,
                  "previousStatus": "provisioning"}
        try:
            # O CHECK de `project_preview_slot_events.operation` é fechado e não tem
            # 'preview_slot_fail'; o evento mais próximo do ocorrido é `preview_slot_expire`
            # com o motivo estruturado em detail (`reason=create_failed`).
            record_event(con, project=slug, slot=slot, operation="preview_slot_expire",
                         actor="portal:reconciler", outcome="accepted", detail=detail, now=now)
        except sqlite3.Error:
            pass
        changed.append({"slot": slot, "stageCode": str(row.get("stage_code") or stage_code(slot)),
                        "jobId": job_id, "status": "failed", "message": message})
    if changed:
        con.commit()
    return changed


def unconfigured_status(con: sqlite3.Connection, slug: str) -> dict[str, Any]:
    """Status somente-leitura de projeto sem W canônico (sem imagem/source).

    Não cria linha em `project_preview_slots`, não enfileira job, não grava
    evento e não fala com runtime: a ausência de imagem/origem nunca materializa
    um W falso.  Slot explicitamente inexistente (W<n>) continua 404.
    """
    try:
        number = public_number(con, slug)
    except PreviewSlotError:
        number = 0
    return {
        "ok": True,
        "configured": False,
        "materialized": False,
        "project": slug,
        "public_number": number,
        "generation": 0,
        "stageCode": "",
        "url": "",
        "hostname": "",
        "healthy": False,
        "status": "sem imagem/source",
        "reason": "sem imagem/source",
        "container": "",
        "containers": [],
        "bridge": "",
        "runtimeKind": "",
        "sourceMode": "",
        "sourceCommit": "",
        "sourceRepo": "",
        "labels": [],
        "sourceBranch": "",
        "branch": "",
        "slot": 0,
        "canonical": False,
        "private": True,
        "git": {
            "ok": False,
            "remoteAvailable": False,
            "status": "linked",
            "branch": "",
            "message": "Preview sem imagem/source; nenhum W foi materializado.",
            "head": "",
        },
        "dataIsolated": True,
        "sourceBindReadonly": True,
        "httpsVerified": False,
        "expiresAt": None,
        "hardExpiresAt": None,
        "effectsExecuted": False,
        "secretValuesIncluded": False,
        "secretReferencesIncluded": False,
    }


def status_for_slot(con: sqlite3.Connection, slug: str, user: dict[str, Any],
                    slot: int | None = None, *, external_ok: bool | None = None,
                    now: float | None = None) -> dict[str, Any]:
    """Status por slot com AS MESMAS CHAVES de `_source_link_preview_status` (publications:896-907).

    É o teste de contrato do ADR §9-P1: o canônico precisa devolver as chaves de hoje.
    """
    access = project_access(con, slug, user or {})
    _require_read(access)
    number = public_number(con, slug)
    row = _slot_row(con, slug, slot) if slot is not None else canonical_slot_row(con, slug)
    if row is None:
        if slot is None:
            return unconfigured_status(con, slug)
        raise PreviewSlotError("preview_slot_not_found",
                               f"slot {'W' + str(slot) if slot else 'canônico'} não existe.", 404)
    state = str(row.get("status") or "").strip().lower()
    commit = str(row.get("source_commit") or "")
    branch = str(row.get("source_ref") or "")
    source_mode = str(row.get("source_mode") or "")
    source_repo = str(row.get("source_repo") or "")
    app_container = str(row.get("app_container") or "")
    gateway_container = str(row.get("gateway_container") or "")
    message = str(row.get("message") or "")
    source_linked = row.get("kind") == BRANCH_KIND
    if row.get("kind") == CANONICAL_KIND:
        # `project_preview_slots` canônico tem colunas de origem imutáveis (trigger);
        # a proveniência viva do W1 fica em `project_preview_source_links` (mesmo
        # overlay de `_slot_view`): sem isto o status devolve o commit antigo.
        try:
            link = con.execute(
                "select source_branch, source_commit, source_repo, app_container, "
                "gateway_container, status, message from project_preview_source_links "
                "where project_slug=? and coalesce(slot,1)=1",
                (slug,),
            ).fetchone()
        except sqlite3.Error:
            link = None
        if link:
            branch = str(link[0] or branch)
            commit = str(link[1] or commit)
            source_repo = str(link[2] or source_repo)
            app_container = str(link[3] or app_container)
            gateway_container = str(link[4] or gateway_container)
            link_status = str(link[5] or "").strip().lower()
            if link_status:
                state = link_status
                if external_ok is None:
                    healthy = state in {"online", "ready", "healthy"}
            message = str(link[6] or message)
            if str(link[1] or ""):
                source_mode = "source-linked"
                source_linked = True
    state = str(state or "").strip().lower()
    healthy = bool(external_ok) if external_ok is not None else state in {"online", "ready", "healthy"}
    containers = [x for x in (app_container, gateway_container) if x]
    return {
        "ok": True,
        "configured": True,
        "project": slug,
        "public_number": number,
        "generation": int(row["slot"]),
        "stageCode": str(row.get("stage_code") or stage_code(row["slot"])),
        "url": str(row.get("url") or ""),
        "hostname": str(row.get("hostname") or ""),
        "healthy": healthy,
        "status": state or "unknown",
        "container": gateway_container,
        "containers": containers,
        "bridge": gateway_container,
        "runtimeKind": "source-linked-preview" if source_linked else "artifact-linked-preview",
        "sourceMode": source_mode,
        "sourceCommit": commit,
        "sourceRepo": source_repo,
        "labels": slot_labels(con, slug, int(row["slot"])),
        "sourceBranch": branch,
        "branch": branch,
        "slot": int(row["slot"]),
        "canonical": row.get("kind") == CANONICAL_KIND,
        "private": bool(row.get("private")),
        "git": {
            "ok": bool(commit),
            "remoteAvailable": True,
            "status": "linked",
            "branch": branch,
            "message": message or "Preview vinculado por infraestrutura.",
            "head": commit,
        },
        "dataIsolated": True,
        "sourceBindReadonly": True,
        "httpsVerified": healthy,
        "expiresAt": row.get("expires_at"),
        "hardExpiresAt": row.get("hard_expires_at"),
        "secretValuesIncluded": False,
        "secretReferencesIncluded": False,
    }


# ---------------------------------------------------------------------------
# Quotas
# ---------------------------------------------------------------------------
def _project_usage(con: sqlite3.Connection, slug: str, now: float | None = None) -> int:
    """Cota por contagem: slots de branch ativos no instante `now` (TTL 4h já aplicado)."""
    placeholders = ",".join("?" * len(ACTIVE_STATUSES))
    stamp = now_iso(now)
    row = con.execute(
        f"select count(*) from project_preview_slots where project_slug=? and kind='branch' "
        f"and status in ({placeholders}) "
        "and (coalesce(expires_at,'')='' or expires_at > ?) "
        "and (coalesce(hard_expires_at,'')='' or hard_expires_at > ?)",
        (slug, *ACTIVE_STATUSES, stamp, stamp),
    ).fetchone()
    return int(row[0] if row else 0)


def _global_usage(con: sqlite3.Connection, now: float | None = None) -> int:
    placeholders = ",".join("?" * len(ACTIVE_STATUSES))
    stamp = now_iso(now)
    row = con.execute(
        f"select count(*) from project_preview_slots where kind='branch' "
        f"and status in ({placeholders}) "
        "and (coalesce(expires_at,'')='' or expires_at > ?) "
        "and (coalesce(hard_expires_at,'')='' or hard_expires_at > ?)",
        (*ACTIVE_STATUSES, stamp, stamp),
    ).fetchone()
    return int(row[0] if row else 0)


def project_limit(con: sqlite3.Connection, slug: str) -> int:
    """Teto do projeto = usuarios do projeto + 1 (a preview padrao), com piso 2.

    A coluna `projects.preview_slots_limit`, quando maior, vale como override explicito.
    """
    column = None
    owner = ""
    try:
        row = con.execute("select preview_slots_limit, owner from projects where slug=?", (slug,)).fetchone()
        if row is not None:
            column = int(row[0]) if row[0] is not None else None
            owner = str(row[1] or "").strip().lower()
    except sqlite3.Error:
        row = None
    users = set()
    if owner:
        users.add(owner)
    try:
        for entry in con.execute("select distinct subject from project_acl where slug=? and subject_type='user'", (slug,)):
            subject = str(entry[0] or "").strip().lower()
            if subject:
                users.add(subject)
    except sqlite3.Error:
        pass
    dynamic = (len(users) + 1) if users else None
    if dynamic is None:
        return column if column is not None else MAX_SLOTS_PER_PROJECT
    if column is not None and column > dynamic:
        return column
    return max(2, dynamic)

def effective_project_limit(con: sqlite3.Connection, slug: str) -> int:
    """Coluna por projeto; `CLOUDIF_PREVIEW_SLOTS_MAX_PER_PROJECT`, se definida, atua como teto."""
    base = project_limit(con, slug)
    override = str(os.environ.get("CLOUDIF_PREVIEW_SLOTS_MAX_PER_PROJECT", "")).strip()
    if override:
        try:
            base = min(base, int(override))
        except ValueError:
            pass
    return max(1, base)


def check_quota(con: sqlite3.Connection, slug: str,
                disk: dict[str, float] | None = None, *, now: float | None = None) -> dict[str, Any]:
    """Cota por contagem somada ao TTL 4h: vencidos por relógio não consomem cota."""
    caps = limits()
    per_project = effective_project_limit(con, slug)
    usage_project = _project_usage(con, slug, now)
    usage_global = _global_usage(con, now)
    if usage_project >= per_project:
        raise PreviewSlotError(
            "preview_quota_exceeded",
            f"Projeto já usa {usage_project} de {per_project} slots de branch (H1-a). "
            "Libere um slot antes de criar outro.",
            detail={"scope": "project", "used": usage_project, "limit": per_project},
        )
    if usage_global >= caps["global"]:
        raise PreviewSlotError(
            "preview_quota_exceeded",
            f"O parque já usa {usage_global} de {caps['global']} slots globais (H1-a).",
            detail={"scope": "global", "used": usage_global, "limit": caps["global"]},
        )
    if disk:
        total = float(disk.get("total") or 0)
        free = float(disk.get("free") or 0)
        if total > 0:
            used_percent = 100.0 * (1.0 - max(0.0, min(1.0, free / total)))
            if used_percent >= float(caps["diskBlockPercent"]):
                raise PreviewSlotError(
                    "preview_quota_disk",
                    f"Disco do host de runtime em {used_percent:.0f}% (limite {caps['diskBlockPercent']}%). "
                    "Criação de slot bloqueada até o GC liberar espaço (R1).",
                    detail={"usedPercent": round(used_percent, 1),
                            "limitPercent": caps["diskBlockPercent"]},
                )
    return {"project": {"used": usage_project, "limit": per_project},
            "global": {"used": usage_global, "limit": caps["global"]},
            "quotaMode": "count+ttl", "ttlSeconds": caps["branchTtlSeconds"]}


# ---------------------------------------------------------------------------
# Validação de branch / commit / mudanças bloqueadas
# ---------------------------------------------------------------------------
def validate_branch(branch: str, *, canonical_ref: str = "") -> str:
    name = str(branch or "").strip()
    if not name or not _BRANCH_RE.fullmatch(name):
        raise PreviewSlotError("preview_branch_invalid", "Nome de branch inválido.", 400)
    if ".." in name or name.startswith("-") or name.endswith("/") or name.endswith(".lock") or "//" in name:
        raise PreviewSlotError("preview_branch_invalid", "Nome de branch inválido.", 400)
    if re.search(r"[\s~^:?*\[\\]", name):
        raise PreviewSlotError("preview_branch_invalid", "Nome de branch inválido.", 400)
    if name in _RESERVED_BRANCHES:
        raise PreviewSlotError(
            "preview_branch_reserved",
            f"'{name}' é branch reservada: o canônico continua artifact-linked em "
            f"{canonical_ref or 'cloudiff/preview'} (ADR §5.3).",
            400,
        )
    if canonical_ref and name == canonical_ref:
        raise PreviewSlotError(
            "preview_branch_is_canonical",
            f"'{name}' é a branch do Preview canônico (W1). Para iterar nela, use o W1; "
            "slots de branch existem para outras branches.",
        )
    return name


def validate_commit(commit: str) -> str:
    value = str(commit or "").strip().lower()
    if value and not _SHA_RE.fullmatch(value):
        raise PreviewSlotError("preview_commit_invalid",
                               "Commit precisa ser hexadecimal de 7 a 64 caracteres.", 400)
    return value


def validate_blocked_changes(changed_paths: list[str] | None) -> list[str]:
    """F18: branch que altera dependências falha com erro acionável, não com bug obscuro."""
    if not changed_paths:
        return []
    matched: list[str] = []
    for path in changed_paths:
        text = str(path or "").strip().lstrip("./")
        if not text:
            continue
        if any(pattern.match(text) for pattern in BLOCKED_CHANGE_PATTERNS):
            matched.append(text)
    if matched:
        raise PreviewSlotError(
            "preview_blocked_change",
            "A branch altera dependências/workspace, o que o materializador de slot recusa (F18): "
            + ", ".join(sorted(matched)[:6]),
            detail={"paths": sorted(matched)[:20]},
        )
    return matched


def _assert_branch_known(branch: str, branches: list[Any] | None) -> str:
    if branches is None:
        return "caller"
    names = set()
    for entry in branches:
        if isinstance(entry, dict):
            name = str(entry.get("name") or "").strip()
        else:
            name = str(entry or "").strip()
        if name:
            names.add(name)
    if branch not in names:
        raise PreviewSlotError(
            "preview_branch_not_in_repo",
            f"A branch '{branch}' não existe no repositório deste projeto.",
            400,
        )
    return "forgejo"


# ---------------------------------------------------------------------------
# Alocação / ciclo de vida
# ---------------------------------------------------------------------------
def allocate_slot(con: sqlite3.Connection, slug: str, user: dict[str, Any], branch: str, *,
                  commit: str = "", private: bool = True, branches: list[Any] | None = None,
                  disk: dict[str, float] | None = None, changed_paths: list[str] | None = None,
                  labels: Any = None, now: float | None = None) -> dict[str, Any]:
    """Cria o slot em `provisioning` e enfileira a materialização. Não cria runtime.

    Admissão: exige escrita no projeto (`_require_write`) e labels opcionais válidos. A decisão
    (dedupe por branch/commit, cota por contagem + TTL 4h, número do slot e job) roda sob
    `begin immediate`, então requisições concorrentes não alocam dois slots/jobs para a mesma
    branch. A resposta devolve URL/commit/stageCode/jobId/labels para feedback imediato.
    """
    require_enabled()
    ensure_reaper_schema(con)
    access = project_access(con, slug, user or {})
    _require_write(access)
    validate_blocked_changes(changed_paths)
    labels = normalize_labels(labels)
    actor = access.get("username") or "portal"

    canonical = canonical_slot_row(con, slug)
    if canonical is None:
        raise PreviewSlotError(
            "preview_slot_canonical_missing",
            "O projeto não possui Preview canônico registrado; rode a migração/backfill antes de criar slots.",
        )
    branch = validate_branch(branch, canonical_ref=str(canonical.get("source_ref") or ""))
    source = _assert_branch_known(branch, branches)
    commit = validate_commit(commit)
    stamp = time.time() if now is None else float(now)
    dedupe_key = f"{slug}:{branch}:{commit}"

    begin_immediate(con)
    try:
        for row in con.execute(
            "select * from project_preview_slots where project_slug=? and kind='branch'", (slug,)
        ):
            existing = dict(row)
            if str(existing.get("source_ref") or "") != branch:
                continue
            if effective_status(existing, stamp) not in ACTIVE_STATUSES:
                continue
            raise PreviewSlotError(
                "preview_branch_already_allocated",
                f"A branch '{branch}' já possui o slot W{int(existing['slot'])} "
                f"({existing.get('status')}). Renove, libere ou use esse slot.",
                detail={"slot": int(existing["slot"]), "status": str(existing.get("status") or ""),
                        "url": str(existing.get("url") or ""),
                        "commit": str(existing.get("source_commit") or commit),
                        "dedupeKey": f"{slug}:{branch}:{commit or existing.get('source_commit') or ''}"},
            )

        quota = check_quota(con, slug, disk, now=stamp)
        ttl = project_ttl(con, slug)          # 4 h do contrato de previews (branch)
        created = now_iso(stamp)
        expires = now_iso(stamp + int(ttl.get("idleSeconds") or _days(ttl["idleDays"])))
        hard = now_iso(stamp + int(ttl.get("hardSeconds") or _days(ttl["hardDays"])))
        deadline = hard          # limite absoluto do ciclo de 4 h (atividade não estende)
        slot = int(_allocate_number(con, slug))
        ident = stage_identity(public_number(con, slug), slot)
        secret = new_basic_auth(slug, slot) if private else {"user": "", "password": "", "hash": ""}

        try:
            con.execute(
                "insert into project_preview_slots(project_slug,slot,kind,stage_code,status,url,hostname,"
                "source_mode,source_repo,source_ref,source_commit,deploy_repo,deploy_branch,"
                "artifact_image_id,image,image_id,app_container,gateway_container,data_volume,network,"
                "private,basic_auth_user,basic_auth_hash,owner,created_by,created_at,last_used_at,"
                "expires_at,hard_expires_at,deadline_at,last_activity_at,expired_at,expired_reason,"
                "activation_cycle,released_at,message,revision) "
                "values(?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)",
                (slug, slot, BRANCH_KIND, ident["code"], "provisioning", ident["url"], ident["hostname"],
                 "source-linked", _mirror_repo(con, slug, canonical), branch, commit, "", "",
                 "", "", "", "", "", "", "", 1 if private else 0,
                 secret["user"], secret["hash"], actor, actor, created, created, expires, hard,
                 deadline, created, None, "", 1, None,
                 "Aguardando materialização do espelho", 1),
            )
        except sqlite3.IntegrityError as error:
            # CHECK/UNIQUE do schema é a última linha de defesa (R7, bug 3, R9): traduz para a API
            raise PreviewSlotError(
                "preview_slot_source_mismatch",
                "O banco recusou o slot por invariante de schema: " + str(error),
                409,
            ) from error
        set_slot_labels(con, slug, slot, labels, actor, now=stamp)
        detail = {"slot": slot, "stage_code": ident["code"], "branch": branch, "commit": commit,
                  "private": bool(private), "requested_by": actor, "branch_validated_by": source,
                  "quota": quota, "labels": labels, "url": ident["url"],
                  "hostname": ident["hostname"], "dedupe_key": dedupe_key}
        job = _audit(con, row=None, project=slug, slot=slot, operation="preview_slot_create",
                     actor=actor, detail=detail, message=f"Slot W{slot} alocado para {branch}")
        con.commit()
    except Exception:
        con.rollback()
        raise

    # a quota reportada é a de DEPOIS da alocação (é o número que o dev vê na tela)
    quota_after = {
        "project": {"used": _project_usage(con, slug, stamp), "limit": quota["project"]["limit"]},
        "global": {"used": _global_usage(con, stamp), "limit": quota["global"]["limit"]},
        "quotaMode": "count+ttl", "ttlSeconds": int(ttl.get("idleSeconds") or 0),
    }
    payload = {
        "ok": True,
        "project": slug,
        "slot": slot,
        "stageCode": ident["code"],
        "url": ident["url"],
        "hostname": ident["hostname"],
        "status": "provisioning",
        "branch": branch,
        "commit": commit,
        "labels": labels,
        "dedupeKey": dedupe_key,
        "expiresAt": expires,
        "hardExpiresAt": hard,
        "deadlineAt": deadline,
        "lastActivityAt": created,
        "activationCycle": 1,
        "ttl": ttl,
        "private": bool(private),
        "jobId": job,
        "quota": quota_after,
        "requestedBy": actor,
        "effectsExecuted": False,
        "secretValuesIncluded": bool(private),
    }
    if private:
        payload["basicAuth"] = {"user": secret["user"], "password": secret["password"],
                                "displayedOnce": True}
    return payload


def _mirror_repo(con: sqlite3.Connection, slug: str, canonical: dict[str, Any]) -> str:
    """Repositório de espelho do slot de branch (sem o sufixo `-deploy` do canônico).

    Derivação (mesma família de nomes usada por `_preview_branch_repos`): se o canônico lê
    `owner/nome-deploy`, o espelho é `owner/nome-github-mirror`; depois disso, `projects.repo_name`.
    """
    try:
        row = con.execute("select repo_name from projects where slug=?", (slug,)).fetchone()
        repo_name = str(row[0] or "").strip().strip("/") if row else ""
    except sqlite3.Error:
        repo_name = ""
    canonical_repo = str(canonical.get("source_repo") or "").strip().strip("/")
    options: list[str] = []
    if canonical_repo.endswith("-deploy"):
        options.append(canonical_repo[: -len("-deploy")] + "-github-mirror")
    if repo_name:
        options.append(repo_name)
    if canonical_repo and not canonical_repo.endswith("-deploy"):
        options.append(canonical_repo)
    for option in options:
        if option and not option.endswith("-deploy"):
            return option
    raise PreviewSlotError(
        "preview_branch_not_in_repo",
        "Não foi possível determinar o repositório de espelho do projeto; "
        "o slot de branch exige fonte source-linked (bug 3 do ADR).",
        400,
    )


def _allocate_number(con: sqlite3.Connection, slug: str) -> int:
    """Próximo inteiro acima do histórico, com prova de não-colisão (R6)."""
    candidates = con.execute(
        "select coalesce(max(preview_generation),0) from publication_candidates where project_slug=?",
        (slug,),
    ).fetchone()
    slots = con.execute(
        "select coalesce(max(slot),0) from project_preview_slots where project_slug=?", (slug,)
    ).fetchone()
    number = max(int(candidates[0] or 0) if candidates else 0,
                 int(slots[0] or 0) if slots else 0) + 1
    while con.execute(
        "select 1 from project_preview_slots where project_slug=? and slot=?", (slug, number)
    ).fetchone():
        number += 1
    return number


def _load_for_change(con: sqlite3.Connection, slug: str, slot: int,
                     user: dict[str, Any]) -> tuple[dict[str, Any], dict[str, Any]]:
    access = project_access(con, slug, user or {})
    row = _slot_row(con, slug, slot)
    if row is None:
        raise PreviewSlotError("preview_slot_not_found", f"slot W{int(slot)} não existe.", 404)
    if row.get("kind") == CANONICAL_KIND:
        raise PreviewSlotError(
            "preview_slot_canonical_protected",
            "O slot canônico (W1) não é alterado por este serviço: H e P continuam lendo só ele (ADR §5.9).",
        )
    _require_manage(con, access, row)
    return access, row


def free_slot(con: sqlite3.Connection, slug: str, user: dict[str, Any], slot: int, *,
              reason: str = "release", now: float | None = None) -> dict[str, Any]:
    require_enabled()
    ensure_reaper_schema(con)
    access, row = _load_for_change(con, slug, slot, user)
    stamp = now_iso(now)
    con.execute(
        "update project_preview_slots set status='expired', released_at=?, expires_at=coalesce(expires_at,?),"
        "deadline_at=coalesce(nullif(deadline_at,''),expires_at,?), expired_at=?, "
        "expired_reason='manual_release', last_activity_at=?, last_used_at=coalesce(last_used_at,?), "
        "message=?, revision=revision+1 where project_slug=? and slot=? and kind='branch'",
        (stamp, stamp, stamp, stamp, stamp, stamp,
         f"Liberado por {access.get('username') or 'portal'}", slug, int(slot)),
    )
    detail = {"slot": int(slot), "stage_code": str(row.get("stage_code") or ""),
              "branch": str(row.get("source_ref") or ""), "commit": str(row.get("source_commit") or ""),
              "reason": str(reason or "release"), "released_by": access.get("username") or "portal",
              "expired_reason": "manual_release", "expired_at": stamp}
    job = _audit(con, row=row, project=slug, slot=int(slot), operation="preview_slot_release",
                 actor=access.get("username") or "portal", detail=detail,
                 message=f"Slot W{int(slot)} liberado", now=now)
    con.commit()
    # P1-D × P1-A: domínio desabilitado sem apagar (best-effort, fora da transação).
    domain_sync = sync_slot_domains(con, [{"project": slug, "slot": int(slot)}],
                                    enabled=False, reason="manual_release",
                                    actor=access.get("username") or "portal")
    return {"ok": True, "project": slug, "slot": int(slot), "status": "expired",
            "stageCode": str(row.get("stage_code") or stage_code(int(slot))),
            "releasedAt": stamp, "jobId": job, "effectsExecuted": False,
            "domainSync": domain_sync,
            "secretValuesIncluded": False}


def _cancel_pending_releases(con: sqlite3.Connection, slug: str, slot: int, *,
                             now: float | None = None) -> list[int]:
    """Cancela jobs `preview_slot_release` ainda `queued` do slot que está sendo reativado.

    Sem isto o release enfileirado pelo reaper (TTL vencido) poderia rodar depois da
    reativação e derrubar o runtime recém-materializado. Jobs `running` não são tocados
    (o runner já os assumiu); o create enfileirado na sequência recria o slot.
    """
    stamp = now_iso(now)
    cancelled: list[int] = []
    try:
        rows = [dict(r) for r in con.execute(
            "select id, detail_json from publication_jobs where project_slug=? "
            "and environment='preview' and operation='preview_slot_release' "
            "and status='queued'", (slug,))]
    except sqlite3.Error:
        return cancelled
    for job in rows:
        try:
            detail = json.loads(job.get("detail_json") or "{}")
        except (TypeError, ValueError):
            continue
        try:
            if int(detail.get("slot")) != int(slot):
                continue
        except (TypeError, ValueError):
            continue
        changed = con.execute(
            "update publication_jobs set status='cancelled', step='cancelled', message=?, "
            "finished_at=? where id=? and status='queued'",
            (f"Cancelado: W{int(slot)} reativado (novo ciclo de 4 h)", stamp, int(job["id"])),
        ).rowcount
        if changed:
            cancelled.append(int(job["id"]))
    return cancelled


def reactivate_slot(con: sqlite3.Connection, slug: str, user: dict[str, Any], slot: int, *,
                    now: float | None = None, ttl_seconds: Any = None,
                    branch: str | None = None, labels: Any = None) -> dict[str, Any]:
    """Reativa um preview de branch vencido/terminal no MESMO slot/URL: novo ciclo de até 4 h.

    Contrato CONTRATO-PREVIEWS-20261221: preview de branch tem no máximo 4 h ativas; depois
    disso precisa ser reativado (novo ciclo de até 4 h) ou excluído. Aqui:
      * só slot de branch; nunca o W1 canônico;
      * exige vencimento (status terminal ou expires_at/deadline_at no passado) — ativo e
        dentro da janela devolve 409 `preview_not_expired`;
      * grava novo `expires_at`/`deadline_at`/`last_activity_at`, incrementa
        `activation_cycle`, limpa `expired_at`/`expired_reason` e volta a `provisioning`;
      * cancela release `queued` do slot (anti-corrida) e enfileira `preview_slot_create`
        (o runner rematerializa a mesma URL);
      * audita `preview_slot_reactivate` com motivo/data anteriores e o novo ciclo.
    """
    require_enabled()
    ensure_reaper_schema(con)
    access = project_access(con, slug, user or {})
    _require_write(access)
    row = _slot_row(con, slug, slot)
    if row is None:
        raise PreviewSlotError("preview_slot_not_found", f"slot W{int(slot)} não existe.", 404)
    if row.get("kind") == CANONICAL_KIND:
        raise PreviewSlotError(
            "preview_slot_canonical_protected",
            "O slot canônico (W1) não tem TTL e não é reativado por este serviço.", 409)
    if branch and str(row.get("source_ref") or "") != str(branch):
        raise PreviewSlotError(
            "preview_slot_source_mismatch",
            f"O slot W{int(slot)} materializa '{row.get('source_ref')}', não '{branch}'.", 409)
    stamp = time.time() if now is None else float(now)
    state = str(row.get("status") or "").strip().lower()
    expires = parse_iso(row.get("expires_at"))
    deadline = (parse_iso(row.get("deadline_at")) or parse_iso(row.get("hard_expires_at"))
                or expires)
    due = (state in TERMINAL_STATUSES
           or (expires is not None and expires <= stamp)
           or (deadline is not None and deadline <= stamp))
    if state in ACTIVE_STATUSES and not due:
        raise PreviewSlotError(
            "preview_not_expired",
            f"O slot W{int(slot)} ainda está ativo; reative somente após o vencimento do ciclo de 4 h.",
            409, detail={"expiresAt": row.get("expires_at"),
                         "deadlineAt": row.get("deadline_at") or row.get("hard_expires_at")})
    if state not in TERMINAL_STATUSES and state not in ACTIVE_STATUSES:
        raise PreviewSlotError("preview_not_reactivatable",
                               f"O slot W{int(slot)} está em estado '{state}' e não pode ser reativado.", 409)
    max_ttl = branch_ttl_seconds()
    ttl = max_ttl
    if ttl_seconds not in (None, ""):
        try:
            ttl = int(ttl_seconds)
        except (TypeError, ValueError):
            raise PreviewSlotError("preview_reactivation_invalid", "ttlSeconds inválido.", 400)
        if ttl < BRANCH_TTL_MIN_SECONDS or ttl > max_ttl:
            raise PreviewSlotError(
                "preview_reactivation_invalid",
                f"ttlSeconds fora da janela {BRANCH_TTL_MIN_SECONDS}..{max_ttl} do contrato de 4 h.", 400)
    stamp_iso = now_iso(stamp)
    expires_iso = now_iso(stamp + ttl)
    deadline_iso = expires_iso
    cycle = int(row.get("activation_cycle") or 1) + 1
    actor = access.get("username") or "portal"
    con.execute(
        "update project_preview_slots set status='provisioning', released_at=null, "
        "expires_at=?, hard_expires_at=?, deadline_at=?, last_used_at=?, last_activity_at=?, "
        "expired_at=null, expired_reason='', activation_cycle=?, message=?, revision=revision+1 "
        "where project_slug=? and slot=? and kind='branch'",
        (expires_iso, expires_iso, deadline_iso, stamp_iso, stamp_iso, cycle,
         (f"Reativado: novo ciclo de {ttl // 3600} h" if ttl % 3600 == 0
          else f"Reativado: novo ciclo de {ttl} s"), slug, int(slot)),
    )
    cancelled = _cancel_pending_releases(con, slug, int(slot), now=stamp)
    wanted_labels = None if labels is None else normalize_labels(labels)
    if wanted_labels is not None:
        chosen_labels = set_slot_labels(con, slug, int(slot), wanted_labels, actor, now=stamp)
    else:
        chosen_labels = slot_labels(con, slug, int(slot))
    detail = {"slot": int(slot), "stage_code": str(row.get("stage_code") or stage_code(int(slot))),
              "branch": str(row.get("source_ref") or ""), "commit": str(row.get("source_commit") or ""),
              "reactivated": True, "cycle": cycle, "ttl_seconds": ttl,
              "expires_at": expires_iso, "deadline_at": deadline_iso,
              "last_activity_at": stamp_iso, "previous_status": state,
              "previous_expired_at": row.get("expired_at") or row.get("released_at"),
              "previous_expired_reason": str(row.get("expired_reason") or ""),
              "labels": chosen_labels, "url": str(row.get("url") or ""),
              "hostname": str(row.get("hostname") or ""),
              "dedupe_key": f"{slug}:{str(row.get('source_ref') or '')}:{str(row.get('source_commit') or '')}",
              "cancelled_release_jobs": cancelled, "requested_by": actor}
    event_id = record_event(con, project=slug, slot=int(slot), operation="preview_slot_reactivate",
                            actor=actor, detail=detail, now=stamp)
    job_node = ""
    try:
        import preview_queue as _pq  # P1-B: fila com nó/dedupe/supersede (quando disponível)
    except Exception:
        _pq = None
    if _pq is not None:
        queued = _pq.enqueue_preview_job(
            con, project=slug, actor=actor, operation="preview_slot_create",
            message=f"Slot W{int(slot)} reativado para {detail['branch']} (ciclo {cycle})",
            detail=detail, branch=detail["branch"], commit=detail["commit"], now=stamp)
        job = int(queued["jobId"])
        job_node = str(queued.get("node") or "")
    else:
        job = enqueue_job(con, project=slug, actor=actor, operation="preview_slot_create",
                          message=f"Slot W{int(slot)} reativado para {detail['branch']} (ciclo {cycle})",
                          detail=detail, now=stamp)
    con.commit()
    # P1-D × P1-A: reativação reabilita o mesmo domínio (novo ciclo no mesmo host/URL).
    domain_sync = sync_slot_domains(con, [{"project": slug, "slot": int(slot)}],
                                    enabled=True, reason="reactivated", actor=actor)
    quota = {"project": {"used": _project_usage(con, slug),
                         "limit": effective_project_limit(con, slug)},
             "global": {"used": _global_usage(con), "limit": limits()["global"]}}
    return {
        "ok": True, "project": slug, "slot": int(slot),
        "stageCode": str(row.get("stage_code") or stage_code(int(slot))),
        "url": str(row.get("url") or ""), "hostname": str(row.get("hostname") or ""),
        "branch": detail["branch"], "commit": detail["commit"],
        "status": "provisioning", "reactivated": True, "reused": True, "cycle": cycle,
        "expiresAt": expires_iso, "hardExpiresAt": expires_iso, "deadlineAt": deadline_iso,
        "lastActivityAt": stamp_iso, "ttlSeconds": ttl,
        "labels": chosen_labels, "dedupeKey": detail["dedupe_key"],
        "ttl": {"idleSeconds": ttl, "hardSeconds": ttl, "idleDays": round(ttl / 86400, 4),
                "hardDays": round(ttl / 86400, 4), "retentionDays": limits()["retentionDays"],
                "source": {"idle": "reactivation-4h", "hard": "reactivation-4h"}},
        "jobId": job, "eventId": event_id, "cancelledReleaseJobs": cancelled,
        "node": job_node,
        "domainSync": domain_sync,
        "private": bool(row.get("private")), "quota": quota,
        "requestedBy": actor, "effectsExecuted": False, "secretValuesIncluded": False,
    }


def renew_slot(con: sqlite3.Connection, slug: str, user: dict[str, Any], slot: int, *,
               now: float | None = None, ttl_seconds: Any = None) -> dict[str, Any]:
    """Renova/reativação pelo mesmo contrato de 4 h.

    * slot vencido/terminal → `reactivate_slot`: novo ciclo de até 4 h no mesmo slot;
    * slot ativo dentro da janela → registra atividade (`last_activity_at`/`last_used_at`)
      SEM estender o `deadline_at`: o ciclo ativo tem limite absoluto de 4 h.
    """
    require_enabled()
    ensure_reaper_schema(con)
    access = project_access(con, slug, user or {})
    row = _slot_row(con, slug, slot)
    if row is None:
        raise PreviewSlotError("preview_slot_not_found", f"slot W{int(slot)} não existe.", 404)
    _require_manage(con, access, row)
    if row.get("kind") == CANONICAL_KIND:
        raise PreviewSlotError(
            "preview_slot_canonical_protected",
            "O slot canônico (W1) não é alterado por este serviço: H e P continuam lendo só ele (ADR §5.9).",
        )
    stamp = time.time() if now is None else float(now)
    state = str(row.get("status") or "").strip().lower()
    expires = parse_iso(row.get("expires_at"))
    deadline = parse_iso(row.get("deadline_at")) or parse_iso(row.get("hard_expires_at")) or expires
    due = (state in TERMINAL_STATUSES
           or (expires is not None and expires <= stamp)
           or (deadline is not None and deadline <= stamp))
    if due:
        return reactivate_slot(con, slug, user, slot, now=now, ttl_seconds=ttl_seconds)
    stamp_iso = now_iso(stamp)
    con.execute(
        "update project_preview_slots set last_used_at=?, last_activity_at=?, "
        "deadline_at=coalesce(nullif(deadline_at,''), hard_expires_at, expires_at, ?), "
        "revision=revision+1 where project_slug=? and slot=? and kind='branch'",
        (stamp_iso, stamp_iso, stamp_iso, slug, int(slot)),
    )
    detail = {"slot": int(slot), "expires_at": row.get("expires_at"),
              "deadline_at": row.get("deadline_at") or row.get("hard_expires_at"),
              "last_activity_at": stamp_iso, "extended": False,
              "note": "atividade registrada; deadline do ciclo de 4 h não é estendido"}
    job = _audit(con, row=row, project=slug, slot=int(slot), operation="preview_slot_renew",
                 actor=access.get("username") or "portal", detail=detail,
                 message=f"Slot W{int(slot)} com atividade registrada", now=now)
    con.commit()
    return {"ok": True, "project": slug, "slot": int(slot), "status": row.get("status"),
            "expiresAt": row.get("expires_at"),
            "hardExpiresAt": row.get("hard_expires_at"),
            "deadlineAt": row.get("deadline_at") or row.get("hard_expires_at"),
            "lastActivityAt": stamp_iso, "extended": False, "reactivated": False,
            "ttl": project_ttl(con, slug), "jobId": job,
            "effectsExecuted": False, "secretValuesIncluded": False}


def rotate_secret(con: sqlite3.Connection, slug: str, user: dict[str, Any], slot: int, *,
                  now: float | None = None) -> dict[str, Any]:
    """Nova senha, exibida UMA vez; o banco guarda só o hash (R9)."""
    require_enabled()
    access, row = _load_for_change(con, slug, slot, user)
    if not int(row.get("private") or 0):
        raise PreviewSlotError(
            "preview_slot_not_private",
            "Este slot não usa Basic Auth; rotação de segredo exige `private=1` (H4-a).",
        )
    secret = new_basic_auth(slug, int(slot))
    con.execute(
        "update project_preview_slots set basic_auth_user=?, basic_auth_hash=?, revision=revision+1 "
        "where project_slug=? and slot=? and kind='branch'",
        (secret["user"], secret["hash"], slug, int(slot)),
    )
    detail = {"slot": int(slot), "user": secret["user"], "rotated_by": access.get("username") or "portal"}
    job = _audit(con, row=row, project=slug, slot=int(slot), operation="preview_slot_rotate_secret",
                 actor=access.get("username") or "portal", detail=detail,
                 message=f"Segredo do W{int(slot)} rotacionado", now=now)
    con.commit()
    return {"ok": True, "project": slug, "slot": int(slot), "user": secret["user"],
            "password": secret["password"], "displayedOnce": True, "jobId": job,
            "effectsExecuted": False, "secretValuesIncluded": True}


def touch_slot(con: sqlite3.Connection, slug: str, slot: int, *, now: float | None = None) -> None:
    stamp = now_iso(now)
    if has_column(con, "project_preview_slots", "last_activity_at"):
        con.execute(
            "update project_preview_slots set last_used_at=?, last_activity_at=? "
            "where project_slug=? and slot=?",
            (stamp, stamp, slug, int(slot)),
        )
    else:
        con.execute(
            "update project_preview_slots set last_used_at=? "
            "where project_slug=? and slot=?",
            (stamp, slug, int(slot)),
        )


# ---------------------------------------------------------------------------
# TTL / janitor (núcleo puro; docker fica com o materializador)
# ---------------------------------------------------------------------------
def expire_due(con: sqlite3.Connection, *, now: float | None = None,
               apply: bool = False, job: bool = False, commit: bool = True) -> list[dict[str, Any]]:
    """Reaper TTL 4h: expira slots de branch vencidos. NUNCA toca `kind='canonical'`.

    Regra do contrato (2026-12-21): preview de branch fica ativo no máximo 4 h. O vencimento
    é `expires_at <= now` (janela) OU `deadline_at <= now` (limite absoluto do ciclo); os
    dois são gravados no mesmo instante na criação/reativação (4 h). Slots legados sem as
    datas derivam o vencimento de `created_at + TTL do projeto` sem sobrescrever quem já tem.

    Com `apply=True` transita `status='expired'` gravando `expired_at` + `expired_reason`
    (motivo/data), atualiza `released_at` e audita `preview_slot_expire` (uma vez; a linha
    sai do filtro de estados ativos, então repetir o reaper é idempotente). `job=False`
    continua default: o job útil é o `preview_slot_release` que o janitor enfileira na
    MESMA transação (`commit=False` + `enqueue_releases` + commit único).
    """
    stamp = time.time() if now is None else float(now)
    if apply:
        ensure_reaper_schema(con)
    cols = table_columns(con, "project_preview_slots")
    has_deadline = "deadline_at" in cols
    rows = [dict(row) for row in con.execute(
        "select * from project_preview_slots where kind='branch' "
        "and status in ('provisioning','online','degraded')"
    )]
    due: list[dict[str, Any]] = []
    ttl_cache: dict[str, dict[str, Any]] = {}
    for row in rows:
        project = str(row["project_slug"])
        expires = parse_iso(row.get("expires_at"))
        deadline = parse_iso(row.get("deadline_at")) if has_deadline else None
        hard = parse_iso(row.get("hard_expires_at"))
        if deadline is None:
            deadline = hard
        if expires is None or deadline is None:
            ttl = ttl_cache.get(project)
            if ttl is None:
                ttl = project_ttl(con, project)
                ttl_cache[project] = ttl
            created = parse_iso(row.get("created_at")) or stamp
            if expires is None:
                expires = created + int(ttl.get("idleSeconds") or _days(ttl["idleDays"]))
            if deadline is None:
                deadline = created + int(ttl.get("hardSeconds") or _days(ttl["hardDays"]))
        reasons = []
        if expires is not None and expires <= stamp:
            reasons.append("idle_ttl")
        if deadline is not None and deadline <= stamp:
            reasons.append("deadline_ttl")
        if hard is not None and hard <= stamp and hard != deadline:
            reasons.append("hard_ttl")
        if not reasons:
            continue
        reason_code = "ttl_4h" if ("idle_ttl" in reasons or "deadline_ttl" in reasons) else "legacy_hard_ttl"
        cycle = int(row.get("activation_cycle") or 1) if "activation_cycle" in cols else 1
        item = {"slot": int(row["slot"]), "stageCode": str(row.get("stage_code") or ""),
                "project": project, "reasons": reasons, "expiredReason": reason_code,
                "expiresAt": row.get("expires_at"), "deadlineAt": row.get("deadline_at") or row.get("hard_expires_at"),
                "hardExpiresAt": row.get("hard_expires_at"),
                "lastActivityAt": row.get("last_activity_at") or row.get("last_used_at") or row.get("created_at"),
                "activationCycle": cycle,
                "branch": str(row.get("source_ref") or ""),
                "commit": str(row.get("source_commit") or ""),
                "appContainer": str(row.get("app_container") or ""),
                "gatewayContainer": str(row.get("gateway_container") or "")}
        due.append(item)
        if apply:
            con.execute(
                "update project_preview_slots set status='expired', released_at=coalesce(released_at,?), "
                "expires_at=coalesce(expires_at,?), deadline_at=coalesce(nullif(deadline_at,''), hard_expires_at, expires_at, ?), "
                "expired_at=?, expired_reason=?, message=?, revision=revision+1 "
                "where project_slug=? and slot=? and kind='branch' and status in ('provisioning','online','degraded')",
                (now_iso(stamp), now_iso(stamp), now_iso(stamp), now_iso(stamp), reason_code,
                 "TTL vencido (4 h): " + ",".join(reasons),
                 row["project_slug"], int(row["slot"])),
            )
            _audit(con, row=row, project=project, slot=int(row["slot"]),
                   operation="preview_slot_expire", actor="janitor", job=job,
                   detail={"reasons": reasons, "expired_reason": reason_code,
                           "expired_at": now_iso(stamp), "expires_at": row.get("expires_at"),
                           "deadline_at": item["deadlineAt"], "last_activity_at": item["lastActivityAt"],
                           "activation_cycle": cycle, "ttl_seconds": branch_ttl_seconds(),
                           "stage_code": row.get("stage_code"), "branch": item["branch"],
                           "commit": item["commit"], "source": "reaper"},
                   message=f"Slot W{row['slot']} expirado (TTL 4 h)", now=stamp)
    if apply and due and commit:
        con.commit()
        # P1-D × P1-A: reaper desabilita o domínio (enabled=false, sem apagar o registro)
        # fora da transação; falha do Publisher fica registrada no retorno, nunca no DB.
        sync = sync_slot_domains(con, due, enabled=False, reason="ttl_expired", actor="janitor")
        by_slot = {(str(item.get("project") or ""), int(item.get("slot") or 0)): item
                   for item in sync}
        for item in due:
            key = (str(item.get("project") or ""), int(item.get("slot") or 0))
            if key in by_slot:
                item["domainSync"] = by_slot[key]
    return due


def gc_due(con: sqlite3.Connection, *, now: float | None = None,
           apply: bool = False, job: bool = False, commit: bool = True) -> list[dict[str, Any]]:
    """Slots `expired` há mais de `RETENTION_AFTER_EXPIRE_DAYS`: runtime/volume/imagem podem sair.

    Idempotente por `gc_at`: o slot é auditado/coletado UMA vez (antes, cada ciclo do
    janitor re-auditava todos os expirados antigos — 3.2k eventos repetidos no DB).
    """
    stamp = time.time() if now is None else float(now)
    if apply:
        ensure_reaper_schema(con)
    has_gc = has_column(con, "project_preview_slots", "gc_at")
    retention = _days(limits()["retentionDays"])
    where = "kind='branch' and status='expired'" + (" and gc_at is null" if has_gc else "")
    rows = [dict(row) for row in con.execute(
        f"select * from project_preview_slots where {where}"
    )]
    due: list[dict[str, Any]] = []
    for row in rows:
        since = (parse_iso(row.get("expired_at")) or parse_iso(row.get("released_at"))
                 or parse_iso(row.get("expires_at")))
        if since is None or (stamp - since) < retention:
            continue
        due.append({"slot": int(row["slot"]), "stageCode": str(row.get("stage_code") or ""),
                    "project": str(row["project_slug"]),
                    "appContainer": str(row.get("app_container") or ""),
                    "gatewayContainer": str(row.get("gateway_container") or ""),
                    "dataVolume": str(row.get("data_volume") or ""),
                    "network": str(row.get("network") or ""),
                    "image": str(row.get("image") or ""),
                    "expiredAt": row.get("expired_at") or row.get("released_at") or row.get("expires_at"),
                    "expiredReason": str(row.get("expired_reason") or ""),
                    "expiredSince": row.get("expired_at") or row.get("released_at") or row.get("expires_at")})
        if apply:
            if has_gc:
                con.execute(
                    "update project_preview_slots set gc_at=? where project_slug=? and slot=? "
                    "and kind='branch' and gc_at is null",
                    (now_iso(stamp), row["project_slug"], int(row["slot"])),
                )
            _audit(con, row=row, project=str(row["project_slug"]), slot=int(row["slot"]),
                   operation="preview_slot_gc", actor="janitor", job=job,
                   detail={"stage_code": row.get("stage_code"),
                           "expired_at": row.get("expired_at") or row.get("released_at"),
                           "expired_reason": str(row.get("expired_reason") or ""),
                           "imagesKept": limits()["imagesPerSlot"]},
                   message=f"Runtime do W{row['slot']} coletado", now=stamp)
    if apply and due and commit:
        con.commit()
    return due


def prune_images(images: list[dict[str, Any]], *, keep: int | None = None) -> list[dict[str, Any]]:
    """Mantém as `keep` imagens mais novas por slot (atual + rollback)."""
    limit = int(keep if keep is not None else limits()["imagesPerSlot"])
    by_slot: dict[int, list[dict[str, Any]]] = {}
    for image in images:
        try:
            slot = int(image.get("slot") or 0)
        except (TypeError, ValueError):
            continue
        by_slot.setdefault(slot, []).append(image)
    removable: list[dict[str, Any]] = []
    for slot, entries in sorted(by_slot.items()):
        ordered = sorted(entries, key=lambda item: str(item.get("created") or ""), reverse=True)
        removable.extend(ordered[limit:])
    return removable


def orphan_report(con: sqlite3.Connection, runtime_slots: list[dict[str, Any]]) -> dict[str, Any]:
    """Compara o que existe no host (labels `cloudif.stage-number`) com o que existe no banco."""
    known = {(str(row[0]), int(row[1])) for row in con.execute(
        "select project_slug, slot from project_preview_slots"
    )}
    seen = set()
    unregistered, missing = [], []
    for entry in runtime_slots:
        project = str(entry.get("project") or entry.get("project_slug") or "")
        try:
            slot = int(entry.get("slot") or entry.get("stage_number") or 0)
        except (TypeError, ValueError):
            continue
        if not project or slot < 1:
            continue
        seen.add((project, slot))
        if (project, slot) not in known:
            unregistered.append({"project": project, "slot": slot,
                                 "container": str(entry.get("container") or "")})
    for project, slot in sorted(known - seen):
        kind_row = con.execute(
            "select kind from project_preview_slots where project_slug=? and slot=?", (project, slot)
        ).fetchone()
        if kind_row and str(kind_row[0]) == CANONICAL_KIND:
            continue  # canônico fora do inventário de slots é assunto do reconcile, não do janitor
        missing.append({"project": project, "slot": slot})
    return {"unregistered": unregistered, "missing": missing}


def check_invariants(con: sqlite3.Connection) -> list[str]:
    """Mesmas invariantes de `migrate.py --verify`, para rodar no janitor."""
    problems: list[str] = []
    for slug, count in con.execute(
        "select project_slug,count(*) from project_preview_slots where kind='canonical' "
        "group by project_slug having count(*)>1"
    ):
        problems.append(f"múltiplos canônicos em {slug}")
    for slug, slot, repo, mode, commit in con.execute(
        "select project_slug,slot,source_repo,source_mode,source_commit from project_preview_slots "
        "where kind='branch'"
    ):
        if str(mode) != "source-linked" or str(repo).endswith("-deploy"):
            problems.append(f"W{slot} de {slug}: proveniência inválida ({repo}/{mode})")
        if commit and not _SHA_RE.fullmatch(str(commit)):
            problems.append(f"W{slot} de {slug}: commit inválido")
    for slug, slot, stage in con.execute(
        "select project_slug,slot,stage_code from project_preview_slots"
    ):
        if str(stage) != stage_code(int(slot)):
            problems.append(f"{slug}/W{slot}: stage_code {stage} diverge do slot")
    cols = table_columns(con, "project_preview_slots")
    if {"deadline_at", "last_activity_at", "expires_at"} <= cols:
        for slug, slot, exp, dl, last in con.execute(
            "select project_slug,slot,expires_at,deadline_at,last_activity_at from project_preview_slots "
            "where kind='branch' and status in ('provisioning','online','degraded')"
        ):
            if not exp or not dl:
                problems.append(f"{slug}/W{slot}: branch ativo sem expires_at/deadline_at")
            else:
                exp_ts, dl_ts = parse_iso(exp), parse_iso(dl)
                if exp_ts is not None and dl_ts is not None and dl_ts > exp_ts + 1:
                    problems.append(f"{slug}/W{slot}: deadline_at posterior a expires_at (fora do contrato de 4 h)")
            if not last:
                problems.append(f"{slug}/W{slot}: branch ativo sem last_activity_at")
    return problems


# ---------------------------------------------------------------------------
# CLI (para copiar/ensaiar fora de produção)
# ---------------------------------------------------------------------------
def _print(payload: Any) -> None:
    print(json.dumps(payload, ensure_ascii=False, indent=2, sort_keys=False))


def main(argv: list[str] | None = None) -> int:
    parser = argparse.ArgumentParser(description="Slots de Preview do CloudIFF (esqueleto do MVP)")
    parser.add_argument("--db", default=os.environ.get(DB_ENV) or str(PRODUCTION_DB))
    parser.add_argument("--project", default="sgrep-v2")
    parser.add_argument("--actor", default="cli")
    parser.add_argument("--admin", action="store_true")
    parser.add_argument("--now", default="", help="epoch para simular TTL")
    parser.add_argument("--json", action="store_true")
    sub = parser.add_subparsers(dest="command", required=True)
    sub.add_parser("migrate", help="migração aditiva idempotente do reaper (deadline/last_activity/expired_reason + CHECK evento)")
    sub.add_parser("list")
    sub.add_parser("check")
    alloc = sub.add_parser("allocate")
    alloc.add_argument("--branch", required=True)
    alloc.add_argument("--commit", default="")
    alloc.add_argument("--label", action="append", default=[],
                       help="label opcional do preview (repetível; até 8)")
    alloc.add_argument("--public", dest="public", action="store_true")
    alloc.add_argument("--branches", default="",
                       help="lista separada por vírgula; se informada, a branch precisa existir nela")
    for name in ("release", "renew", "reactivate", "rotate", "status", "get"):
        item = sub.add_parser(name)
        item.add_argument("--slot", type=int, required=True)
    expire = sub.add_parser("expire")
    expire.add_argument("--apply", action="store_true")
    gc = sub.add_parser("gc")
    gc.add_argument("--apply", action="store_true")
    ttl_parser = sub.add_parser("ttl", help="TTL efetivo por projeto (coluna → env → constante)")
    ttl_parser.add_argument("--all", action="store_true")

    args = parser.parse_args(argv)
    now = float(args.now) if str(args.now).strip() else None
    user = {"username": args.actor, "groups": [ADMIN_GROUP] if args.admin else [], "admin": args.admin}
    if Path(args.db).resolve() == PRODUCTION_DB.resolve():
        print("RECUSADO: banco de produção; este CLI é para cópia/ensaio.", file=sys.stderr)
        return 2
    con = connect(args.db)
    try:
        if args.command == "list":
            _print(list_slots(con, args.project, user, now))
        elif args.command == "migrate":
            ensure_reaper_schema(con)
            con.commit()
            cols = sorted(table_columns(con, "project_preview_slots"))
            events_sql = ""
            try:
                row = con.execute("select sql from sqlite_master where type='table' and name='project_preview_slot_events'").fetchone()
                events_sql = str(row[0] or "") if row else ""
            except Exception:
                pass
            _print({"ok": True, "applied": True, "columns": cols,
                    "reactivateEvent": "preview_slot_reactivate" in events_sql,
                    "reaperColumnsPresent": [name for name, _ in REAPER_COLUMNS if name in cols]})
        elif args.command == "check":
            problems = check_invariants(con)
            _print({"ok": not problems, "problems": problems})
            return 0 if not problems else 1
        elif args.command == "allocate":
            known = [name.strip() for name in args.branches.split(",") if name.strip()]
            _print(allocate_slot(con, args.project, user, args.branch, commit=args.commit,
                                 private=not args.public, labels=args.label,
                                 branches=[{"name": name} for name in known] if known else None,
                                 now=now))
        elif args.command == "release":
            _print(free_slot(con, args.project, user, args.slot, now=now))
        elif args.command == "renew":
            _print(renew_slot(con, args.project, user, args.slot, now=now))
        elif args.command == "reactivate":
            _print(reactivate_slot(con, args.project, user, args.slot, now=now))
        elif args.command == "rotate":
            _print(rotate_secret(con, args.project, user, args.slot, now=now))
        elif args.command in ("status", "get"):
            _print(status_for_slot(con, args.project, user, args.slot, now=now))
        elif args.command == "expire":
            _print({"expired": expire_due(con, now=now, apply=args.apply), "applied": args.apply})
        elif args.command == "gc":
            _print({"collected": gc_due(con, now=now, apply=args.apply), "applied": args.apply})
        elif args.command == "ttl":
            if args.all:
                _print({"projects": projects_ttl(con)})
            else:
                _print({"project": args.project, "ttl": project_ttl(con, args.project)})
        return 0
    except PreviewSlotError as error:
        _print(error.body())
        return 0
    finally:
        con.close()


if __name__ == "__main__":
    raise SystemExit(main())
