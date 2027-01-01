"""P2 — repoint real de runtime para versões H/P (usa o mecanismo oficial).

O ``deploy_versions`` é a camada de versionamento do P2; o runtime H/P continua
sendo o do fluxo oficial de publicações:

* **P** — uma linha em ``production_releases`` (com ``project_publications`` e o
  alias público em ``project_publication_aliases``). Repointar = reativar a
  release histórica pelo caminho oficial
  ``cloudif_portal_publications.rollback_publication`` (que sobe o runtime se
  necessário, troca o alias e atualiza os ponteiros oficiais).
* **H** — um candidato em ``publication_candidates`` com status
  ``awaiting_homologation``/``homologated``. H não tem alias compartilhado: o
  endereço é por candidato (``...-h<N>-homologation``) e a H ativa é o candidato
  mais recente nesses status. Só dá para "repointar" para uma H que ainda seja
  a H oficial ativa; H já promovida/removida não tem runtime H para repontar.

Se o runtime não existir/estiver offline, ou o mecanismo oficial não estiver
disponível, levantamos :class:`RepointError` com código/mensagem claros — nunca
devolvemos ``repointed_alias: true`` sem ter executado (ou verificado) o
repoint. Nenhum segredo é lido, copiado ou devolvido aqui; usamos apenas as
funções oficiais, que já carregam suas credenciais internas localmente.
"""
from __future__ import annotations

import json
import os
import re
import sqlite3
from typing import Any

from .common import DEFAULT_DB

ACTIVE_H_STATUSES = ("awaiting_homologation", "homologated")


class RepointError(Exception):
    """Falha clara de repoint de runtime (nunca mascarada como sucesso)."""

    def __init__(self, code: str, message: str, status: int = 409, detail: dict[str, Any] | None = None):
        super().__init__(message)
        self.code = code
        self.message = message
        self.status = status
        self.detail = detail or {}

    def as_dict(self) -> dict[str, Any]:
        return {"ok": False, "code": self.code, "message": self.message, "status": self.status}


def _official(official: Any = None, con: sqlite3.Connection | None = None) -> Any:
    """Import tardio do mecanismo oficial de publicações (evita ciclo).

    Quando o DB do processo é uma cópia (canário/teste), reaponta também o
    ``DB`` global do módulo oficial para a MESMA cópia — nunca deixamos um
    processo de teste do P2 falar com o DB de produção por engano.
    """
    if official is not None:
        return official
    try:
        import cloudif_portal_publications as publication  # type: ignore
    except Exception as exc:  # pragma: no cover - depende do host do portal
        raise RepointError(
            "runtime_repoint_unavailable",
            f"Mecanismo oficial de publicações indisponível neste processo ({type(exc).__name__}).",
            503,
        ) from exc
    if con is not None:
        path = _db_file(con)
        if path and path != ":memory:":
            try:
                from pathlib import Path
                current = str(getattr(publication, "DB", "") or "")
                if os.path.realpath(current) != os.path.realpath(path):
                    publication.DB = Path(path)
            except Exception:
                pass
    return publication


def _db_file(con: sqlite3.Connection) -> str:
    try:
        for row in con.execute("PRAGMA database_list").fetchall():
            if str(row[1]) == "main":
                return str(row[2] or "")
    except sqlite3.Error:
        return ""
    return ""


def repoint_enabled(con: sqlite3.Connection) -> bool:
    """Habilita repoint real só onde é seguro: canário/teste (DB != produção).

    ``CLOUDIFF_P2_RUNTIME_REPOINT``:
      * ``1/on/true`` força habilitado (host de canário/teste, inclusive com DB
        em memória nos testes);
      * ``0/off/false`` desliga;
      * ausente/``auto`` só habilita quando o DB do processo NÃO é o DB padrão
        de produção (``/var/lib/cloudif/portal/cloudif-portal.db``).
    """
    raw = str(os.environ.get("CLOUDIFF_P2_RUNTIME_REPOINT") or "auto").strip().lower()
    if raw in {"1", "on", "true", "yes"}:
        return True
    if raw in {"0", "off", "false", "no"}:
        return False
    path = _db_file(con)
    if not path or path == ":memory:":
        return False
    try:
        return os.path.realpath(path) != os.path.realpath(str(DEFAULT_DB))
    except OSError:
        return path != str(DEFAULT_DB)


def _anchor(snapshot: dict[str, Any]) -> dict[str, Any]:
    release = snapshot.get("production_release") if isinstance(snapshot, dict) else {}
    return release if isinstance(release, dict) else {}


def _p_plan(
    con: sqlite3.Connection,
    slug: str,
    anchor: dict[str, Any],
    official: Any,
) -> dict[str, Any]:
    publication_number = int(anchor.get("publication_number") or 0)
    if publication_number <= 0:
        raise RepointError(
            "runtime_repoint_unavailable",
            "Versão P sem âncora de produção (publication_number ausente); não há runtime P para repontar.",
            409,
        )
    row = con.execute(
        "SELECT * FROM production_releases WHERE project_slug=? AND publication_number=? "
        "AND status IN ('published','archived') ORDER BY id DESC LIMIT 1",
        (slug, publication_number),
    ).fetchone()
    if not row:
        raise RepointError(
            "runtime_repoint_unavailable",
            f"Release P{publication_number} não existe mais em production_releases; runtime P indisponível.",
            409,
        )
    row_d = dict(row)
    anchor_deploy = int(anchor.get("deploy_number") or 0)
    if anchor_deploy and anchor_deploy != int(row_d.get("deploy_number") or 0):
        raise RepointError(
            "runtime_repoint_anchor_mismatch",
            f"Âncora da versão (deploy {anchor_deploy}) diverge da release P{publication_number} "
            f"(deploy {row_d.get('deploy_number')}).",
            409,
        )
    anchor_digest = str(anchor.get("artifact_image_id") or "")
    row_digest = str(row_d.get("artifact_image_id") or "")
    if anchor_digest and row_digest and anchor_digest != row_digest:
        raise RepointError(
            "runtime_repoint_anchor_mismatch",
            f"Artefato da versão diverge da release P{publication_number}; recusando repoint.",
            409,
        )

    dep = int(row_d.get("deploy_number") or 0)
    detail: dict[str, Any] = {}
    pubrow = con.execute(
        "SELECT detail_json FROM project_publications WHERE project_slug=? AND deploy_number=?",
        (slug, dep),
    ).fetchone()
    if pubrow:
        try:
            parsed = json.loads(pubrow["detail_json"] or "{}")
            detail = parsed if isinstance(parsed, dict) else {}
        except Exception:
            detail = {}
    try:
        state = official._historical_release_runtime_state(slug, row_d, detail)
    except Exception as exc:
        raise RepointError(
            "runtime_repoint_unavailable",
            f"Não foi possível consultar o runtime da P{publication_number}: {type(exc).__name__}.",
            503,
        ) from exc
    if not isinstance(state, dict):
        state = {"state": "unknown", "online": False, "healthy": False, "canStart": False}

    already_active = int(row_d.get("is_active") or 0) == 1
    archived = str(row_d.get("status") or "") == "archived"
    kind = str(detail.get("runtimeKind") or "")
    if archived and kind not in {"multiservice", "compose-snapshot"}:
        raise RepointError(
            "runtime_repoint_unavailable",
            f"P{publication_number} arquivada não tem runtime reidratável "
            f"(runtimeKind={kind or 'legado'}); rollback oficial recusaria.",
            409,
            {"publication_number": publication_number, "runtime_state": state},
        )
    if not already_active:
        usable = bool(state.get("online") and state.get("healthy")) or bool(state.get("canStart"))
        if not usable:
            reason = str(state.get("reason") or state.get("state") or "offline")
            raise RepointError(
                "runtime_repoint_unavailable",
                f"Runtime da P{publication_number} não está disponível para repoint ({reason}).",
                409,
                {"publication_number": publication_number, "runtime_state": state},
            )
    return {
        "stage_code": "P",
        "mechanism": "cloudif_portal_publications.rollback_publication",
        "publication_number": publication_number,
        "deploy_number": dep,
        "release_stage_code": str(row_d.get("stage_code") or ""),
        "stable_hostname": str(row_d.get("stable_hostname") or ""),
        "already_active": already_active,
        "would_repoint": not already_active,
        "runtime_state": state,
    }


def _h_plan(
    con: sqlite3.Connection,
    slug: str,
    anchor: dict[str, Any],
    official: Any,
) -> dict[str, Any]:
    candidate_number = int(anchor.get("candidate_number") or 0)
    if candidate_number <= 0:
        raise RepointError(
            "runtime_repoint_unavailable",
            "Versão H sem âncora de homologação (candidate_number ausente); não há runtime H para repontar.",
            409,
        )
    row = con.execute(
        "SELECT * FROM publication_candidates WHERE project_slug=? AND candidate_number=?",
        (slug, candidate_number),
    ).fetchone()
    if not row:
        raise RepointError(
            "runtime_repoint_unavailable",
            f"Candidato H{candidate_number} não existe mais em publication_candidates.",
            409,
        )
    row_d = dict(row)
    anchor_stage = str(anchor.get("stage_code") or "")
    row_stage = str(row_d.get("stage_code") or "")
    if anchor_stage and row_stage and anchor_stage != row_stage:
        raise RepointError(
            "runtime_repoint_anchor_mismatch",
            f"Âncora H ({anchor_stage}) diverge do candidato atual ({row_stage}).",
            409,
        )
    anchor_digest = str(anchor.get("artifact_image_id") or "")
    row_digest = str(row_d.get("artifact_image_id") or "")
    if anchor_digest and row_digest and anchor_digest != row_digest:
        raise RepointError(
            "runtime_repoint_anchor_mismatch",
            f"Artefato da versão diverge do candidato H{candidate_number}; recusando repoint.",
            409,
        )

    status = str(row_d.get("status") or "")
    if status not in ACTIVE_H_STATUSES:
        raise RepointError(
            "runtime_repoint_unavailable",
            f"H{candidate_number} não possui runtime H ativo (status={status or 'desconhecido'}): "
            "a homologação já foi promovida/removida ou rejeitada; não há H para repontar.",
            409,
            {"candidate_number": candidate_number, "candidate_status": status},
        )

    meta: dict[str, Any] = {}
    try:
        parsed = json.loads(row_d.get("runtime_diff_json") or "{}")
        meta = parsed if isinstance(parsed, dict) else {}
    except Exception:
        meta = {}
    deployment_id = str(meta.get("homologationDeploymentId") or "")
    if not re.fullmatch(r"dep_[a-f0-9]{24}", deployment_id):
        raise RepointError(
            "runtime_repoint_unavailable",
            f"H{candidate_number} não possui deployment de homologação válido; runtime H indisponível.",
            409,
        )
    try:
        deployment = official._compose_deployment_status(slug, deployment_id)
    except Exception as exc:
        raise RepointError(
            "runtime_repoint_unavailable",
            f"Runtime H{candidate_number} não pôde ser consultado ({type(exc).__name__}).",
            503,
            {"candidate_number": candidate_number, "deploymentId": deployment_id},
        ) from exc
    runtime_status = str((deployment or {}).get("status") or "")
    online = runtime_status in {"rollback_ready", "running"}
    if not online:
        raise RepointError(
            "runtime_repoint_unavailable",
            f"Deployment H{candidate_number} não está online (status={runtime_status or 'desconhecido'}).",
            409,
            {"candidate_number": candidate_number, "deploymentId": deployment_id,
             "runtime_status": runtime_status},
        )

    active = con.execute(
        "SELECT candidate_number,stage_code FROM publication_candidates "
        "WHERE project_slug=? AND status IN ('awaiting_homologation','homologated') "
        "ORDER BY candidate_number DESC LIMIT 1",
        (slug,),
    ).fetchone()
    current = int(active["candidate_number"]) if active else 0
    already_current = current == candidate_number
    newer = [
        int(r["candidate_number"])
        for r in con.execute(
            "SELECT candidate_number FROM publication_candidates WHERE project_slug=? "
            "AND candidate_number>? AND status IN ('awaiting_homologation','homologated') "
            "ORDER BY candidate_number",
            (slug, candidate_number),
        ).fetchall()
    ]
    if not already_current and newer:
        raise RepointError(
            "runtime_repoint_unavailable",
            f"H{candidate_number} não é a H ativa (H{current} está mais recente); "
            "trocar H ativa não é suportado pelo mecanismo oficial sem nova homologação.",
            409,
            {"candidate_number": candidate_number, "active_candidate_number": current,
             "newer_candidates": newer},
        )
    return {
        "stage_code": "H",
        "mechanism": "cloudif_portal_publications.publisher_stage_domain",
        "candidate_number": candidate_number,
        "deploy_number": int(row_d.get("deploy_number") or 0),
        "public_number": int(row_d.get("public_number") or 0),
        "deployment_id": deployment_id,
        "runtime_status": runtime_status,
        "active_candidate_number": current,
        "already_current": already_current,
        "would_repoint": not already_current,
    }


def build_plan(
    con: sqlite3.Connection,
    slug: str,
    stage: str,
    snapshot: dict[str, Any],
    *,
    user: dict[str, Any] | None = None,
    official: Any = None,
) -> dict[str, Any]:
    """Monta o plano de repoint (somente leitura; útil para dry-run)."""
    stage = str(stage or "").strip().upper()
    anchor = _anchor(snapshot or {})
    if stage == "P":
        return _p_plan(con, slug, anchor, _official(official, con))
    if stage == "H":
        return _h_plan(con, slug, anchor, _official(official, con))
    raise RepointError("runtime_repoint_unavailable", f"Stage {stage!r} não usa repoint de runtime.", 400)


def execute(
    con: sqlite3.Connection,
    slug: str,
    plan: dict[str, Any],
    *,
    user: dict[str, Any] | None = None,
    actor: str = "",
    official: Any = None,
) -> dict[str, Any]:
    """Executa o repoint real conforme o plano; erro claro se não der."""
    stage = str(plan.get("stage_code") or "")
    pub = _official(official, con)
    if stage == "P":
        if plan.get("already_active"):
            return {
                "ok": True,
                "action": "already_active",
                "repointed_alias": False,
                "runtime_verified": True,
                "mechanism": plan["mechanism"],
                "publication_number": int(plan["publication_number"]),
            }
        if not isinstance(user, dict) or not str(user.get("username") or "").strip():
            raise RepointError(
                "runtime_repoint_denied",
                "Repoint P exige usuário autenticado (rollback oficial valida responsável/admin).",
                403,
            )
        # Captura a P ativa anterior para compensação (backup/rollback).
        prev = con.execute(
            "SELECT publication_number FROM production_releases WHERE project_slug=? "
            "AND is_active=1 AND status='published' ORDER BY publication_number DESC LIMIT 1",
            (slug,),
        ).fetchone()
        previous_publication = int(prev["publication_number"]) if prev else 0
        try:
            result = pub.rollback_publication(slug, int(plan["publication_number"]), user)
        except PermissionError as exc:
            raise RepointError(
                "runtime_repoint_denied",
                f"Rollback oficial P{plan['publication_number']} negado: {str(exc)[:300]}",
                403,
            ) from exc
        except Exception as exc:
            raise RepointError(
                "runtime_repoint_failed",
                f"Rollback oficial da P{plan['publication_number']} falhou: {str(exc)[:400]}",
                502,
            ) from exc
        if not isinstance(result, dict) or result.get("ok") is not True:
            raise RepointError(
                "runtime_repoint_failed",
                f"Rollback oficial da P{plan['publication_number']} não confirmou sucesso.",
                502,
            )
        # Confirma no DB que a release virou a ativa (fonte oficial do alias).
        row = con.execute(
            "SELECT is_active,status FROM production_releases WHERE project_slug=? AND publication_number=?",
            (slug, int(plan["publication_number"])),
        ).fetchone()
        if not row or int(row["is_active"] or 0) != 1:
            raise RepointError(
                "runtime_repoint_failed",
                f"P{plan['publication_number']} não ficou ativa após o rollback oficial.",
                502,
            )
        return {
            "ok": True,
            "action": "rollback_publication",
            "repointed_alias": True,
            "runtime_verified": True,
            "mechanism": plan["mechanism"],
            "publication_number": int(plan["publication_number"]),
            "previous_publication_number": previous_publication,
            "official_result": result,
        }
    if stage == "H":
        public_number = int(plan.get("public_number") or 0)
        candidate_number = int(plan.get("candidate_number") or 0)
        if plan.get("already_current"):
            return {
                "ok": True,
                "action": "already_current",
                "repointed_alias": False,
                "runtime_verified": True,
                "mechanism": plan["mechanism"],
                "candidate_number": candidate_number,
            }
        # O plano só chega aqui com H ainda ativa como candidata; para manter o
        # runtime H oficial, garante o domínio do estágio no Publisher.
        try:
            domain = pub.publisher_stage_domain(
                public_number, "homologation", candidate_number, enabled=True,
                reason="p2-version-activate", actor=str(actor or "portal"),
            )
        except Exception as exc:
            raise RepointError(
                "runtime_repoint_failed",
                f"Não foi possível reabilitar o domínio H{candidate_number}: {str(exc)[:400]}",
                502,
            ) from exc
        return {
            "ok": True,
            "action": "publisher_stage_domain",
            "repointed_alias": True,
            "runtime_verified": True,
            "mechanism": plan["mechanism"],
            "candidate_number": candidate_number,
            "domain_result": domain,
        }
    raise RepointError("runtime_repoint_unavailable", f"Stage {stage!r} não usa repoint de runtime.", 400)


def compensate(con: sqlite3.Connection, slug: str, plan: dict[str, Any], execution: dict[str, Any],
               *, user: dict[str, Any] | None = None, official: Any = None) -> dict[str, Any]:
    """Tenta desfazer um repoint P já executado se a gravação de metadados falhar."""
    if not execution or not execution.get("repointed_alias"):
        return {"attempted": False, "ok": True}
    if str(plan.get("stage_code")) != "P":
        return {"attempted": False, "ok": True, "note": "H não tem compensação automática."}
    previous = int(execution.get("previous_publication_number") or 0)
    if not previous or previous == int(execution.get("publication_number") or 0):
        return {"attempted": False, "ok": True, "note": "sem P anterior para restaurar."}
    if not isinstance(user, dict):
        return {"attempted": False, "ok": False, "error": "usuário ausente para compensação"}
    try:
        pub = _official(official, con)
        result = pub.rollback_publication(slug, previous, user)
        return {"attempted": True, "ok": bool(isinstance(result, dict) and result.get("ok")),
                "restored_publication_number": previous}
    except Exception as exc:
        return {"attempted": True, "ok": False, "error": type(exc).__name__,
                "restored_publication_number": previous}
