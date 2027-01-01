#!/usr/bin/env python3
"""Best-effort publisher domain sync for Preview slots (P1-D × P1-A).

Fala com o reconciliador declarativo do Publisher NPM (edge `10.62.91.25:18160`,
`POST /domains/reconcile`) para:

* **desabilitar sem apagar** o domínio de um preview de branch quando o slot expira
  (TTL 4 h do reaper, liberação manual ou falha de criação);
* reabilitar o mesmo domínio quando o slot é reativado (novo ciclo de 4 h);
* declarar o domínio quando o slot fica `online` (evita que um `/stage` posterior
  veja um vhost fora da intenção declarativa e caia na guarda 422).

Regras de segurança:
* nunca toca o slot canônico W1 (`slot < 2` é ignorado);
* só age quando a conexão aponta para o DB de produção (cópias/ensaios não
  chamam o Publisher por acidente) e quando `CLOUDIF_PREVIEW_DOMAIN_SYNC` não
  está desligado (`off|0|false|no`);
* qualquer erro (Publisher fora, rota ausente, 4xx/5xx) é devolvido como
  `{"ok": False, ...}` e **nunca** propaga exceção para o reaper/portal;
* nenhum token/segredo é lido, impresso ou devolvido (a autenticação fica em
  `cloudif_portal_publications`, que lê `/etc/cloudif/npm-publisher-client.env`).
"""
from __future__ import annotations

import os
from typing import Any

PUBLIC_DOMAIN = "cloudiff.duckdns.org"
DEFAULT_PRODUCTION_DB = "/var/lib/cloudif/portal/cloudif-portal.db"
SYNC_FLAG_ENV = "CLOUDIF_PREVIEW_DOMAIN_SYNC"


def sync_enabled() -> bool:
    value = os.environ.get(SYNC_FLAG_ENV)
    if value is None or not str(value).strip():
        return True
    return str(value).strip().lower() in {"1", "true", "yes", "on"}


def is_production_db(con: Any) -> bool:
    """True apenas quando a conexão aberta é o DB de produção configurado."""
    expected = os.path.realpath(os.environ.get("CLOUDIF_PORTAL_DB") or DEFAULT_PRODUCTION_DB)
    try:
        rows = list(con.execute("pragma database_list"))
    except Exception:
        return False
    for row in rows:
        try:
            path = str(row[2] or "")
        except Exception:
            continue
        if path and os.path.realpath(path) == expected:
            return True
    return False


def _host(public_number: int, slot: int) -> str:
    return f"{int(public_number)}-w{int(slot)}-preview.{PUBLIC_DOMAIN}"


def sync_slot_domain(public_number: int, slot: int, *, enabled: bool,
                     reason: str = "", actor: str = "janitor") -> dict[str, Any]:
    """Declara/desabilita o domínio do slot no Publisher (idempotente, best-effort).

    Caminho normal: `cloudif_portal_publications.publisher_preview_domain`.
    Desabilitar um host que o materializador antigo adicionou direto no `http.conf`
    (fora de `state.domains`) responde 422 `unknown_domain_requires_template`; nesse
    caso o fallback envia a intenção completa (`template=stage`, `role=W`,
    `cert=cloudiff-wildcard`, `enabled=false`), que registra o domínio desabilitado
    e permite ao reconciliador remover o bloco — sem apagar o registro.
    """
    slot = int(slot)
    if slot < 2:
        return {"ok": True, "skipped": "canonical_slot"}
    if not sync_enabled():
        return {"ok": True, "skipped": "disabled_by_env"}
    try:
        public_number = int(public_number)
    except (TypeError, ValueError):
        return {"ok": False, "error": "public_number_invalid"}
    if public_number < 1:
        return {"ok": False, "error": "public_number_invalid"}
    reason = str(reason or ("preview_enabled" if enabled else "preview_disabled"))[:160]
    try:
        import cloudif_portal_publications as publications
    except Exception as exc:  # import pesado/opcional: nunca derruba o chamador
        return {"ok": False, "error": "publisher_module_unavailable",
                "detail": type(exc).__name__}
    try:
        result = publications.publisher_preview_domain(
            public_number, slot, enabled=bool(enabled), reason=reason, actor=str(actor or "portal"))
        return {"ok": True, "enabled": bool(enabled), "host": _host(public_number, slot),
                "changed": bool((result or {}).get("changed")),
                "hosts": (result or {}).get("hosts"),
                "touched": (result or {}).get("touched") or []}
    except Exception as exc:
        message = str(exc)[:260]
        if (not enabled) and "unknown_domain_requires_template" in message:
            host = _host(public_number, slot)
            try:
                result = publications.publisher_domain_reconcile(
                    intent={host: {"enabled": False, "template": "stage", "role": "W",
                                   "cert": "cloudiff-wildcard"}},
                    reason=reason, actor=str(actor or "portal"))
                return {"ok": True, "enabled": False, "host": host,
                        "changed": bool((result or {}).get("changed")),
                        "hosts": (result or {}).get("hosts"),
                        "touched": (result or {}).get("touched") or [],
                        "fallback": "intent_disable"}
            except Exception as exc2:
                return {"ok": False, "enabled": False, "host": host,
                        "error": "publisher_intent_failed", "detail": str(exc2)[:200]}
        return {"ok": False, "enabled": bool(enabled), "host": _host(public_number, slot),
                "error": "publisher_reconcile_failed", "detail": message[:200]}
