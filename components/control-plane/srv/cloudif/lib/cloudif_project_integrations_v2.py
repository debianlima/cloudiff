#!/usr/bin/env python3
"""Serviço da aba "Integrações" **v2** do Portal CloudIFF (feature ``integracoes-v2``).

Evolução **aditiva** da v1 (``cloudif_project_integrations``), sem reescrevê-la e sem tocar
nos arquivos da v1. A v2 importa a v1 e reutiliza, por delegação explícita:

* cifra AES-256-GCM e chave (``encrypt_secret`` / ``decrypt_secret``);
* SQLite do Portal (``connect`` / ``ensure_schema``), tabelas ``integration_*`` da v1;
* cliente Forgejo (``ForgejoClient`` / ``_forgejo_client``);
* permissões (``_read_access`` / ``_can_manage`` / ``_permissions``) e validações
  (``validate_owner`` / ``validate_repo`` / ``validate_branches`` / ``parse_go_duration``);
* sanitização (``sanitize_tree``) e ``IntegrationError``.

Direção (decisão do usuário, 2026-12-09 — prevalece sobre o desenho anterior):

* **``mode="existing"``: o repositório GitHub escolhido é a ORIGEM/principal.** O Forgejo é
  a cópia de trabalho/build e recebe um **pull mirror GitHub → Forgejo**. Se já existir um
  pull mirror do mesmo GitHub, ele é **vinculado**; senão é criado via
  ``POST /repos/migrate`` (``mirror:true``, ``remote_address``, credencial de serviço,
  intervalo ≥ 10m, nome seguro/único, **sem** sobrescrever repositório existente).
  Estado: ``direction:"github_origin"``.
* **``mode="new"``: o Forgejo é a fonte.** Cria-se o repositório no GitHub (vazio) e o
  **push mirror Forgejo → GitHub** com ``branch_filter``. Estado:
  ``direction:"github_destination"``.

Credenciais:

* identidade do usuário por **OAuth** (preferido) **ou** por **PAT write-only**
  (``POST …/github/token``, fallback quando não há OAuth App), na mesma linha
  ``integration_github_connections`` distinguida por ``auth_kind``; serve **só** para
  identidade/listar/criar repo/webhooks. OAuth tem TTL de sessão; o PAT expira apenas por
  ``token_expires_at`` (vazio ⇒ não expira) e pode ser desconectado
  (``POST …/github/disconnect``);
* a credencial durável do espelho é um **PAT/token de serviço** em campo write-only
  separado (``serviceToken``), cifrado, com **uma única linha por projeto**
  (``integration_mirror_secrets``). Nem o token OAuth nem o PAT de identidade são usados
  como ``remote_password`` ou copiados para o token de serviço; tokens com prefixo de
  OAuth (``gho_``/``ghu_``/``ghr_``) são recusados nos dois campos.

Contrato de borda (o shim injeta as rotas)::

    handle_get(slug, operation, query, user, *, csrf_token="", request_id="", client_ip="")
    handle_post(slug, operation, payload, user, csrf_ok, *, csrf_token="", idempotency_key="",
                origin="", client_ip="", request_id="")
    handle_oauth_callback(query, user, *, csrf_token="", request_id="", client_ip="")
    handle_webhook(provider, query, headers, raw_body, *, client_ip="", request_id="")

Invariantes:

1. nenhuma resposta contém token, segredo, ciphertext, nonce, prefixo, hash ou fingerprint;
2. nenhum log/print contém payload, ``Authorization``, token ou segredo;
3. o Portal **não** faz push/pull por conta própria: quem move Git é o Forgejo;
4. pull mirror é criado por migração; **nunca** se cria push mirror de/para o mesmo repo
   (laço). Pull mirror existente do mesmo GitHub é vinculado;
5. push mirror exige ``branch_filter`` (sem ele o Forgejo usa ``git push --mirror``);
6. flag desligada => 404 ``flag_disabled`` com ``state:"disabled"`` e nenhum efeito;
7. o receptor de webhooks só aceita HMAC válido (fail-closed), **não** roda DDL e tem
   rate limit por IP + provedor;
8. repo público exige ``acknowledgePublic`` validado no servidor; repo de destino público
   a partir de origem privada é recusado (``destination_must_be_private``).

Dependências: stdlib + a v1 (que por sua vez usa ``cryptography`` para gravar segredo).
"""
from __future__ import annotations

import calendar
import contextlib
import contextvars
import hashlib
import hmac
import json
import os
import re
import secrets
import sqlite3
import sys
import threading
import time
import urllib.parse
import uuid
from pathlib import Path
from typing import Any, Callable, Iterator

# ---------------------------------------------------------------------------
# Import da v1 (mesma pasta em produção; pasta irmã neste workspace) e do cliente
# ---------------------------------------------------------------------------
_HERE = Path(__file__).resolve().parent


def _import_module(name: str, extra_dirs: list[Path]) -> Any | None:
    """Importa por nome e, se falhar, tenta os diretórios candidatos (uma vez)."""
    try:
        return __import__(name)
    except Exception:
        pass
    for directory in extra_dirs:
        try:
            if directory.is_dir() and str(directory) not in sys.path:
                sys.path.insert(0, str(directory))
                return __import__(name)
        except Exception:
            continue
    return None


V1 = _import_module(
    "cloudif_project_integrations",
    [_HERE, _HERE.parents[1] / "integrations" / "backend"]
    + ([Path(str(os.environ.get("CLOUDIF_INTEGRATIONS_V1_DIR")))]
       if str(os.environ.get("CLOUDIF_INTEGRATIONS_V1_DIR") or "").strip() else []),
)
GH = _import_module("cloudif_integrations_github_v2", [_HERE])


if V1 is not None:
    IntegrationError = V1.IntegrationError
else:  # pragma: no cover - só ocorre se a v1 não estiver deployada
    class IntegrationError(Exception):  # type: ignore[no-redef]
        """Fallback local com o mesmo formato de erro da v1."""

        def __init__(self, code: str, message: str, status: int = 400,
                     detail: dict[str, Any] | None = None):
            super().__init__(message)
            self.code = str(code)
            self.message = str(message)
            self.status = int(status)
            self.detail = dict(detail or {})

        def body(self) -> dict[str, Any]:
            error: dict[str, Any] = {"code": self.code, "message": self.message}
            if self.detail:
                error["detail"] = self.detail
            return {
                "ok": False,
                "error": error,
                "effectsExecuted": False,
                "secretValuesIncluded": False,
            }


def _v1() -> Any:
    if V1 is None:
        raise IntegrationError(
            "integrations_v1_unavailable",
            "O módulo base das integrações não está disponível neste ambiente.",
            503,
        )
    return V1


def _gh() -> Any:
    if GH is None:
        raise IntegrationError(
            "integrations_github_unavailable",
            "O cliente GitHub da integração não está disponível neste ambiente.",
            503,
        )
    return GH


# ---------------------------------------------------------------------------
# Constantes de produto / configuração
# ---------------------------------------------------------------------------
ENABLED_ENV = "CLOUDIF_INTEGRATIONS_V2_ENABLED"
V1_ENABLED_ENV = "CLOUDIF_INTEGRATIONS_ENABLED"
PUBLIC_URL_ENV = "CLOUDIF_INTEGRATIONS_PUBLIC_URL"
PORTAL_PREFIX_ENV = "CLOUDIF_INTEGRATIONS_PORTAL_PREFIX"
HOOKS_BASE_ENV = "CLOUDIF_INTEGRATIONS_HOOKS_BASE_URL"
DEFAULT_PUBLIC_URL = "https://cloudiff.duckdns.org"
DEFAULT_PORTAL_PREFIX = "/cloudiff/portal"

SESSION_TTL_ENV = "CLOUDIF_GITHUB_SESSION_TTL"
DEFAULT_SESSION_TTL = 30 * 24 * 3600
OAUTH_STATE_TTL_ENV = "CLOUDIF_GITHUB_OAUTH_STATE_TTL"
DEFAULT_OAUTH_STATE_TTL = 600
IDEMPOTENCY_TTL_ENV = "CLOUDIF_INTEGRATIONS_IDEMPOTENCY_TTL"
DEFAULT_IDEMPOTENCY_TTL = 24 * 3600
WEBHOOK_MAX_BYTES_ENV = "CLOUDIF_INTEGRATIONS_WEBHOOK_MAX_BYTES"
DEFAULT_WEBHOOK_MAX_BYTES = 2 * 1024 * 1024
AUTO_WEBHOOKS_ENV = "CLOUDIF_INTEGRATIONS_AUTO_WEBHOOKS"
ORGS_ALLOWLIST_ENV = "CLOUDIF_GITHUB_ORGS_ALLOWLIST"
RETURN_TO_ALLOWLIST_ENV = "CLOUDIF_INTEGRATIONS_RETURN_TO_ALLOWLIST"
STATE_TIMEOUT_ENV = "CLOUDIF_GITHUB_STATE_TIMEOUT"
MIRROR_OWNER_ENV = "CLOUDIF_INTEGRATIONS_MIRROR_OWNER"
SECRET_CACHE_TTL_ENV = "CLOUDIF_INTEGRATIONS_SECRET_CACHE_TTL"
CREDENTIAL_RATE_LIMIT_ENV = "CLOUDIF_INTEGRATIONS_CREDENTIAL_RATE_LIMIT"
CREDENTIAL_RATE_WINDOW_ENV = "CLOUDIF_INTEGRATIONS_CREDENTIAL_RATE_WINDOW"
WEBHOOK_RATE_LIMIT_ENV = "CLOUDIF_INTEGRATIONS_WEBHOOK_RATE_LIMIT"
WEBHOOK_RATE_WINDOW_ENV = "CLOUDIF_INTEGRATIONS_WEBHOOK_RATE_WINDOW"
ORIGIN_ALLOWLIST_ENV = "CLOUDIF_INTEGRATIONS_ORIGIN_ALLOWLIST"
#: idade máxima (s) da última verificação de um PAT de identidade antes de o estado
#: sugerir reverificação; ``0`` (default) desliga o aviso. Nunca expira o PAT.
PAT_VERIFY_TTL_ENV = "CLOUDIF_GITHUB_PAT_VERIFY_TTL"

DEFAULT_BRANCH_FILTER = "main"
DEFAULT_INTERVAL = "10m0s"
MIN_PULL_INTERVAL_SECONDS = 600
PORTAL_INTEGRATION = "github_push_mirror"
PROVIDERS = ("forgejo", "github")
DIRECTIONS = ("github_origin", "github_destination")

#: eventos criados por padrão nos webhooks automáticos (vocabulário real de cada lado).
FORGEJO_DEFAULT_EVENTS = ("push", "create", "delete", "release")
GITHUB_DEFAULT_EVENTS = ("push", "create", "delete", "release", "repository")
GITHUB_ORIGIN_EVENTS = ("push",)

MAX_PAYLOAD_BYTES = 262144
MAX_IDEMPOTENCY_KEY = 128
MAX_REPOS_IN_STATE = 100

SLUG_RE = re.compile(r"^[a-z0-9][a-z0-9-]{0,62}$")
IDEM_KEY_RE = re.compile(r"^[A-Za-z0-9._:-]{8,128}$")
CONTROL_CHARS_RE = re.compile(r"[\x00-\x1f\x7f]")
OWNER_REPO_RE = re.compile(
    r"^(?P<owner>[A-Za-z0-9](?:[A-Za-z0-9-]{0,37}[A-Za-z0-9])?)/(?P<repo>[A-Za-z0-9._-]{1,100})$"
)
REQUEST_ID_RE = re.compile(r"^[A-Za-z0-9._:-]{1,64}$")
FORGEJO_NAME_RE = re.compile(r"^[a-z0-9][a-z0-9._-]{0,99}$")

FORBIDDEN_KEYS = frozenset({
    "credential", "credentials", "credential_value", "credentialvalue", "secret",
    "secrets", "secret_value", "secretvalue", "ciphertext", "cipher", "nonce", "token",
    "access_token", "refresh_token", "remote_password", "password", "plaintext",
    "authorization", "private_key", "code_verifier", "verifier", "service_token",
    "servicetoken", "mirror_token", "mirrortoken", "github_pat", "pat",
})
FORBIDDEN_KEY_SUBSTRINGS = (
    "password", "ciphertext", "private_key", "authorization", "bearer",
    "servicetoken", "mirrortoken", "accesstoken", "refreshtoken",
)

AUDIT_DETAIL_KEYS = frozenset({
    "destination", "branches", "interval", "syncOnCommit", "httpCode", "code", "hookId",
    "remoteId", "remoteName", "host", "reason", "revision", "deduplicated", "source",
    "pullMirror", "repoId", "events", "provider", "deliveryId", "event", "login", "mode",
    "owner", "repo", "private", "actions", "signature", "connectionId", "scopes", "link",
    "createdRepo", "autoWebhooks", "idempotentReplay", "project", "phase", "requestId",
    "direction", "visibility", "mirrorKind", "forgejoRepo", "githubRepo", "workRepo",
    "credentialSource", "tokenKind", "acknowledgedPublic", "origin", "ip", "userAgent",
    "remoteAddress", "mirrorState", "receiverConfigured",
})


# ---------------------------------------------------------------------------
# Helpers básicos (locais: não dependem da v1 para não falhar no boot)
# ---------------------------------------------------------------------------
def _now() -> str:
    return time.strftime("%Y-%m-%dT%H:%M:%SZ", time.gmtime())


def _epoch(value: Any) -> float | None:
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
    except (TypeError, ValueError):
        return None


def _iso_after(seconds: float) -> str:
    return time.strftime("%Y-%m-%dT%H:%M:%SZ", time.gmtime(time.time() + float(seconds)))


def _log_token(value: Any, limit: int = 80) -> str:
    text = re.sub(r"[^A-Za-z0-9._:@-]+", "_", str(value or ""))
    return text[:limit] or "-"


def _log(action: str, *, slug: str = "", actor: str = "", outcome: str = "",
         code: str = "", status: int = 0, provider: str = "") -> None:
    print(
        "cloudif_integrations_v2 "
        f"action={_log_token(action)} slug={_log_token(slug)} actor={_log_token(actor)} "
        f"provider={_log_token(provider)} outcome={_log_token(outcome)} "
        f"code={_log_token(code)} status={int(status)} "
        f"request_id={_log_token(_REQUEST_ID.get() or '-')}",
        flush=True,
    )


def _scrub(value: Any, limit: int = 300) -> str:
    text = CONTROL_CHARS_RE.sub(" ", str(value or "")).strip()
    text = re.sub(r"(://)[^/@\s]+@", r"\1***@", text)
    return text[:limit]


def scrub_text(value: Any, limit: int = 300) -> str:
    return _scrub(value, limit)


def _json_dumps(value: Any) -> str:
    return json.dumps(value, ensure_ascii=False, separators=(",", ":"), sort_keys=True)


def _json_loads(value: Any, default: Any = None) -> Any:
    if isinstance(value, (dict, list)):
        return value
    try:
        return json.loads(str(value or ""))
    except (TypeError, ValueError):
        return default


def _row_value(row: Any, key: str, default: Any = None) -> Any:
    if row is None:
        return default
    try:
        return row[key]
    except (KeyError, IndexError, TypeError):
        return default


def _as_bool(value: Any, default: bool = False) -> bool:
    if isinstance(value, bool):
        return value
    if isinstance(value, (int, float)):
        return bool(value)
    text = str(value or "").strip().lower()
    if text in {"1", "true", "on", "yes", "sim", "enabled"}:
        return True
    if text in {"0", "false", "off", "no", "nao", "não", "disabled"}:
        return False
    return bool(default)


def _as_list(value: Any) -> list[Any]:
    if value is None:
        return []
    if isinstance(value, list):
        return value
    if isinstance(value, tuple):
        return list(value)
    return [value]


def _is_forbidden_key(key: str) -> bool:
    lowered = str(key or "").strip().lower()
    if not lowered:
        return False
    if lowered in FORBIDDEN_KEYS:
        return True
    return any(part in lowered for part in FORBIDDEN_KEY_SUBSTRINGS)


def sanitize_tree(value: Any) -> Any:
    """Remove recursivamente chaves proibidas (defesa em profundidade, igual à v1)."""
    if isinstance(value, dict):
        clean: dict[str, Any] = {}
        for key, item in value.items():
            if _is_forbidden_key(key):
                continue
            clean[str(key)] = sanitize_tree(item)
        return clean
    if isinstance(value, (list, tuple)):
        return [sanitize_tree(item) for item in value]
    if isinstance(value, bytes):
        return "[bytes]"
    if isinstance(value, (str, int, float, bool)) or value is None:
        return value
    return str(value)


def forbidden_paths(value: Any, prefix: str = "") -> list[str]:
    found: list[str] = []
    if isinstance(value, dict):
        for key, item in value.items():
            path = f"{prefix}.{key}" if prefix else str(key)
            if _is_forbidden_key(key):
                found.append(path)
            found.extend(forbidden_paths(item, path))
    elif isinstance(value, (list, tuple)):
        for index, item in enumerate(value):
            found.extend(forbidden_paths(item, f"{prefix}[{index}]"))
    return found


def _env_int(name: str, default: int) -> int:
    try:
        value = int(str(os.environ.get(name, "")).strip())
        return value if value >= 0 else int(default)
    except (TypeError, ValueError):
        return int(default)


def _env_float(name: str, default: float) -> float:
    try:
        value = float(str(os.environ.get(name, "")).strip())
        return value if value > 0 else float(default)
    except (TypeError, ValueError):
        return float(default)


# ---------------------------------------------------------------------------
# Request id / IP / Origin (contexto por chamada; auditoria correlacionada)
# ---------------------------------------------------------------------------
_REQUEST_ID: contextvars.ContextVar[str] = contextvars.ContextVar(
    "cloudif_integrations_v2_request_id", default=""
)
_CLIENT_IP: contextvars.ContextVar[str] = contextvars.ContextVar(
    "cloudif_integrations_v2_client_ip", default=""
)
_ORIGIN: contextvars.ContextVar[str] = contextvars.ContextVar(
    "cloudif_integrations_v2_origin", default=""
)


def _normalize_request_id(value: Any) -> str:
    text = str(value or "").strip()
    if text and REQUEST_ID_RE.match(text):
        return text
    return "req_" + secrets.token_hex(8)


def _normalize_ip(value: Any) -> str:
    text = str(value or "").strip()
    if not text:
        return ""
    if len(text) > 64 or CONTROL_CHARS_RE.search(text):
        return ""
    return text


@contextlib.contextmanager
def _request_scope(request_id: str = "", client_ip: str = "",
                   origin: str = "") -> Iterator[str]:
    rid = _normalize_request_id(request_id)
    token_rid = _REQUEST_ID.set(rid)
    token_ip = _CLIENT_IP.set(_normalize_ip(client_ip))
    token_origin = _ORIGIN.set(_scrub(origin, 200))
    try:
        yield rid
    finally:
        _REQUEST_ID.reset(token_rid)
        _CLIENT_IP.reset(token_ip)
        _ORIGIN.reset(token_origin)


# ---------------------------------------------------------------------------
# Feature flag / configuração
# ---------------------------------------------------------------------------
ENABLED_VALUES = frozenset({"1", "on", "true", "yes", "sim", "enabled"})


def integration_enabled() -> bool:
    """Feature flag ``CLOUDIF_INTEGRATIONS_V2_ENABLED``; default **desligada**."""
    return str(os.environ.get(ENABLED_ENV, "")).strip().lower() in ENABLED_VALUES


def v1_enabled() -> bool:
    return str(os.environ.get(V1_ENABLED_ENV, "")).strip().lower() in ENABLED_VALUES


def _oauth_settings_safe() -> dict[str, Any]:
    try:
        return dict(_gh().oauth_settings())
    except Exception:
        return {}


def feature_state() -> dict[str, Any]:
    """Estado da flag sem abrir banco e sem falar com o GitHub (smoke de boot)."""
    enabled = integration_enabled()
    oauth = _oauth_settings_safe()
    return {
        "ok": True,
        "state": "enabled" if enabled else "disabled",
        "featureEnabled": enabled,
        "flag": ENABLED_ENV,
        "v1Flag": v1_enabled(),
        "scope": "project",
        "provider": "github",
        "oauthConfigured": bool(oauth.get("configured")),
        "oauthScopes": list(oauth.get("scopes") or []),
        "oauthScopeSource": str(oauth.get("scopesSource") or ""),
        # fallback de identidade por PAT (não substitui o OAuth quando configurado)
        "identityTokenFallback": True,
        "patVerifyTtl": pat_verify_ttl(),
        "autoWebhooks": auto_webhooks(),
        "receiverConfigured": bool(hooks_base_url()),
        "v1Module": V1 is not None,
        "githubModule": GH is not None,
        "secretValuesIncluded": False,
    }


def public_base_url() -> str:
    raw = str(os.environ.get(PUBLIC_URL_ENV) or "").strip() or DEFAULT_PUBLIC_URL
    parsed = urllib.parse.urlsplit(raw)
    allow_http = False
    try:
        allow_http = bool(_gh().insecure_http_allowed())
    except Exception:
        allow_http = False
    if parsed.scheme not in {"https"} and not (allow_http and parsed.scheme == "http"):
        raise IntegrationError(
            "invalid_public_url", "A URL pública do Portal precisa usar https.", 503
        )
    if not parsed.netloc or parsed.username or parsed.password:
        raise IntegrationError(
            "invalid_public_url", "A URL pública do Portal é inválida.", 503
        )
    return urllib.parse.urlunsplit((parsed.scheme, parsed.netloc, parsed.path.rstrip("/"), "", ""))


def portal_prefix() -> str:
    raw = str(os.environ.get(PORTAL_PREFIX_ENV) or "").strip() or DEFAULT_PORTAL_PREFIX
    if not raw.startswith("/"):
        raw = "/" + raw
    return raw.rstrip("/")


def hooks_base_url() -> str:
    """Base **pública** do receptor de webhooks (sem ``auth_request``).

    Separada da URL do Portal: o receptor autenticado por Authentik não serve para
    GitHub/Forgejo. Sem ela, o estado fica ``pending`` e nenhum hook remoto é criado.
    """
    raw = str(os.environ.get(HOOKS_BASE_ENV) or "").strip()
    if not raw:
        return ""
    parsed = urllib.parse.urlsplit(raw)
    allow_http = False
    try:
        allow_http = bool(_gh().insecure_http_allowed())
    except Exception:
        allow_http = False
    if parsed.scheme != "https" and not (allow_http and parsed.scheme == "http"):
        return ""
    if not parsed.netloc or parsed.username or parsed.password or parsed.query or parsed.fragment:
        return ""
    return urllib.parse.urlunsplit(
        (parsed.scheme, parsed.netloc, parsed.path.rstrip("/"), "", "")
    )


def receiver_configured() -> bool:
    return bool(hooks_base_url())


def webhook_url(provider: str, slug: str) -> str:
    """URL do receptor: base pública quando configurada; senão a rota legada do Portal."""
    if provider not in PROVIDERS:
        raise IntegrationError("invalid_provider", "Provedor de webhook inválido.", 400)
    base = hooks_base_url()
    if base:
        return f"{base}/{provider}/{urllib.parse.quote(str(slug), safe='')}"
    return (
        f"{public_base_url()}{portal_prefix()}/api/integrations/webhooks/{provider}"
        f"?project={urllib.parse.quote(str(slug), safe='')}"
    )


def receiver_urls(slug: str) -> dict[str, Any]:
    base = hooks_base_url()
    return {
        "configured": bool(base),
        "baseUrl": base,
        "urls": {provider: webhook_url(provider, slug) for provider in PROVIDERS},
        "expectedEnv": HOOKS_BASE_ENV,
        "legacy": (
            f"{public_base_url()}{portal_prefix()}/api/integrations/webhooks/"
            "{forgejo|github}?project=" + urllib.parse.quote(str(slug), safe="")
        ),
    }


def oauth_redirect_uri() -> str:
    configured = str(os.environ.get("CLOUDIF_GITHUB_OAUTH_REDIRECT_URI") or "").strip()
    if configured:
        return configured
    return f"{public_base_url()}{portal_prefix()}/api/integrations/github/oauth/callback"


def session_ttl() -> int:
    return _env_int(SESSION_TTL_ENV, DEFAULT_SESSION_TTL)


def oauth_state_ttl() -> int:
    return _env_int(OAUTH_STATE_TTL_ENV, DEFAULT_OAUTH_STATE_TTL)


def idempotency_ttl() -> int:
    return _env_int(IDEMPOTENCY_TTL_ENV, DEFAULT_IDEMPOTENCY_TTL)


def webhook_max_bytes() -> int:
    return _env_int(WEBHOOK_MAX_BYTES_ENV, DEFAULT_WEBHOOK_MAX_BYTES)


def auto_webhooks() -> bool:
    return str(os.environ.get(AUTO_WEBHOOKS_ENV, "1")).strip().lower() in ENABLED_VALUES


def orgs_allowlist() -> set[str]:
    raw = str(os.environ.get(ORGS_ALLOWLIST_ENV) or "").strip()
    return {item.strip().lower() for item in raw.split(",") if item.strip()}


def return_to_allowlist() -> list[str]:
    raw = str(os.environ.get(RETURN_TO_ALLOWLIST_ENV) or "").strip()
    return [item.strip() for item in raw.split(",") if item.strip()]


def mirror_owner_default() -> str:
    return str(os.environ.get(MIRROR_OWNER_ENV) or "").strip()


def secret_cache_ttl() -> int:
    return _env_int(SECRET_CACHE_TTL_ENV, 60)


def pat_verify_ttl() -> int:
    """Janela (s) para sugerir reverificação do PAT; ``0`` desliga (não expira)."""
    return _env_int(PAT_VERIFY_TTL_ENV, 0)


def origin_allowlist() -> list[str]:
    raw = str(os.environ.get(ORIGIN_ALLOWLIST_ENV) or "").strip()
    return [item.strip() for item in raw.split(",") if item.strip()]


def _validate_origin(origin: str) -> None:
    """Valida ``Origin`` quando o shim o envia (CSRF continua sendo a barreira primária)."""
    text = str(origin or "").strip()
    if not text:
        return
    parsed = urllib.parse.urlsplit(text)
    if not parsed.scheme or not parsed.netloc:
        raise IntegrationError("invalid_origin", "A origem da requisição é inválida.", 403)
    candidate = f"{parsed.scheme.lower()}://{parsed.netloc.lower()}"
    allowed = {str(item).strip().lower().rstrip("/") for item in origin_allowlist() if item}
    try:
        base = urllib.parse.urlsplit(public_base_url())
        allowed.add(f"{base.scheme.lower()}://{base.netloc.lower()}")
    except IntegrationError:
        pass
    if candidate not in allowed:
        raise IntegrationError(
            "invalid_origin",
            "A origem da requisição não é permitida para esta operação.",
            403,
        )


# ---------------------------------------------------------------------------
# Rate limit básico (em memória, por processo; complementa o limite da borda)
# ---------------------------------------------------------------------------
class _RateLimiter:
    def __init__(self) -> None:
        self._lock = threading.Lock()
        self._hits: dict[str, list[float]] = {}

    def check(self, key: str, limit: int, window: float) -> int:
        """0 = permitido; >0 = segundos para tentar de novo."""
        if limit <= 0 or window <= 0:
            return 0
        now = time.monotonic()
        with self._lock:
            hits = [stamp for stamp in self._hits.get(key, []) if now - stamp < window]
            if len(hits) >= limit:
                retry = max(1, int(window - (now - hits[0])) + 1)
                self._hits[key] = hits
                return retry
            hits.append(now)
            self._hits[key] = hits
            if len(self._hits) > 2048:
                for stale in [name for name, values in self._hits.items()
                              if not values or now - values[-1] > window]:
                    self._hits.pop(stale, None)
            return 0

    def reset(self) -> None:
        with self._lock:
            self._hits.clear()


_CREDENTIAL_LIMITER = _RateLimiter()
_WEBHOOK_LIMITER = _RateLimiter()


def reset_rate_limits() -> None:
    _CREDENTIAL_LIMITER.reset()
    _WEBHOOK_LIMITER.reset()


def _credential_limit() -> tuple[int, float]:
    return (
        _env_int(CREDENTIAL_RATE_LIMIT_ENV, 10),
        float(_env_int(CREDENTIAL_RATE_WINDOW_ENV, 300)),
    )


def _webhook_limit() -> tuple[int, float]:
    return (
        _env_int(WEBHOOK_RATE_LIMIT_ENV, 120),
        float(_env_int(WEBHOOK_RATE_WINDOW_ENV, 60)),
    )


def _rate_limited_body(retry_after: int) -> dict[str, Any]:
    return {
        "ok": False,
        "error": {
            "code": "rate_limited",
            "message": "Muitas requisições em pouco tempo; tente novamente mais tarde.",
            "detail": {"retryAfter": int(retry_after)},
        },
        "retryAfter": int(retry_after),
        "effectsExecuted": False,
        "secretValuesIncluded": False,
    }


# ---------------------------------------------------------------------------
# Banco (DDL v2 idempotente, aditiva às tabelas da v1)
# ---------------------------------------------------------------------------
SCHEMA_V2_SQL = """
CREATE TABLE IF NOT EXISTS integration_github_sessions (
  session_id    TEXT PRIMARY KEY,
  project_slug  TEXT NOT NULL,
  username      TEXT NOT NULL,
  redirect_uri  TEXT NOT NULL,
  return_to     TEXT NOT NULL DEFAULT '',
  cipher        TEXT NOT NULL,
  ciphertext    BLOB NOT NULL,
  nonce         BLOB NOT NULL,
  key_id        TEXT NOT NULL,
  created_at    TEXT NOT NULL,
  expires_at    TEXT NOT NULL,
  consumed_at   TEXT,
  status        TEXT NOT NULL DEFAULT 'pending'
                CHECK (status IN ('pending','consumed','expired','failed'))
);
CREATE INDEX IF NOT EXISTS idx_pigs_exp ON integration_github_sessions (expires_at);

CREATE TABLE IF NOT EXISTS integration_github_connections (
  connection_id    TEXT PRIMARY KEY,
  project_slug     TEXT NOT NULL,
  username         TEXT NOT NULL,
  provider         TEXT NOT NULL DEFAULT 'github',
  state            TEXT NOT NULL
                   CHECK (state IN ('pending','connected','expired','error','revoked')),
  auth_kind        TEXT NOT NULL DEFAULT 'oauth'
                   CHECK (auth_kind IN ('oauth','pat')),
  github_login     TEXT NOT NULL DEFAULT '',
  github_user_id   INTEGER,
  scopes           TEXT NOT NULL DEFAULT '',
  token_secret_id  TEXT,
  token_expires_at TEXT,
  connected_at     TEXT,
  last_verified_at TEXT,
  created_at       TEXT NOT NULL,
  updated_at       TEXT NOT NULL,
  UNIQUE (project_slug, username, provider)
);

CREATE TABLE IF NOT EXISTS integration_destinations (
  project_slug   TEXT NOT NULL,
  provider       TEXT NOT NULL DEFAULT 'github',
  mode           TEXT NOT NULL CHECK (mode IN ('new','existing')),
  direction      TEXT NOT NULL DEFAULT 'github_destination'
                 CHECK (direction IN ('github_origin','github_destination')),
  owner          TEXT NOT NULL,
  repo           TEXT NOT NULL,
  repo_url       TEXT NOT NULL DEFAULT '',
  private        INTEGER NOT NULL DEFAULT 1,
  github_repo_id INTEGER,
  github_full_name TEXT NOT NULL DEFAULT '',
  github_private INTEGER,
  acknowledged_public INTEGER NOT NULL DEFAULT 0,
  created_repo   INTEGER NOT NULL DEFAULT 0,
  work_repo      TEXT NOT NULL DEFAULT '',
  last_error     TEXT NOT NULL DEFAULT '',
  state          TEXT NOT NULL CHECK (state IN ('draft','active','error','disabled')),
  mirror_state   TEXT NOT NULL DEFAULT 'pending',
  webhooks_state TEXT NOT NULL DEFAULT 'pending',
  created_at     TEXT NOT NULL,
  updated_at     TEXT NOT NULL,
  updated_by     TEXT NOT NULL,
  PRIMARY KEY (project_slug, provider)
);

CREATE TABLE IF NOT EXISTS integration_pull_mirrors (
  project_slug    TEXT PRIMARY KEY,
  forgejo_owner   TEXT NOT NULL,
  forgejo_repo    TEXT NOT NULL,
  github_owner    TEXT NOT NULL,
  github_repo     TEXT NOT NULL,
  github_repo_id  INTEGER,
  github_private  INTEGER NOT NULL DEFAULT 1,
  remote_address  TEXT NOT NULL,
  interval        TEXT NOT NULL,
  branch          TEXT NOT NULL DEFAULT '',
  state           TEXT NOT NULL DEFAULT 'pending'
                  CHECK (state IN ('pending','active','error','disabled')),
  last_sync_at    TEXT,
  last_sync_code  INTEGER,
  last_sync_msg   TEXT NOT NULL DEFAULT '',
  created_by      TEXT NOT NULL,
  created_at      TEXT NOT NULL,
  updated_by      TEXT NOT NULL,
  updated_at      TEXT NOT NULL
);

CREATE TABLE IF NOT EXISTS integration_mirror_secrets (
  secret_id    TEXT PRIMARY KEY,
  project_slug TEXT NOT NULL UNIQUE,
  cipher       TEXT NOT NULL,
  ciphertext   BLOB NOT NULL,
  nonce        BLOB NOT NULL,
  key_id       TEXT NOT NULL,
  created_by   TEXT NOT NULL,
  created_at   TEXT NOT NULL,
  rotated_at   TEXT
);
CREATE INDEX IF NOT EXISTS idx_pims_slug ON integration_mirror_secrets (project_slug);

CREATE TABLE IF NOT EXISTS integration_webhook_endpoints (
  project_slug  TEXT NOT NULL,
  provider      TEXT NOT NULL CHECK (provider IN ('forgejo','github')),
  remote_id     TEXT NOT NULL DEFAULT '',
  url           TEXT NOT NULL,
  events_json   TEXT NOT NULL DEFAULT '[]',
  secret_id     TEXT,
  active        INTEGER NOT NULL DEFAULT 1,
  state         TEXT NOT NULL DEFAULT 'pending'
                CHECK (state IN ('pending','active','error','disabled')),
  last_delivery_at   TEXT,
  last_delivery_code INTEGER,
  last_delivery_id   TEXT,
  last_error    TEXT NOT NULL DEFAULT '',
  created_at    TEXT NOT NULL,
  updated_at    TEXT NOT NULL,
  PRIMARY KEY (project_slug, provider)
);

CREATE TABLE IF NOT EXISTS integration_webhook_deliveries (
  id           INTEGER PRIMARY KEY AUTOINCREMENT,
  project_slug TEXT NOT NULL,
  provider     TEXT NOT NULL,
  delivery_id  TEXT NOT NULL,
  event        TEXT NOT NULL DEFAULT '',
  signature_ok INTEGER NOT NULL DEFAULT 0,
  status       TEXT NOT NULL DEFAULT 'accepted',
  received_at  TEXT NOT NULL,
  UNIQUE (project_slug, provider, delivery_id)
);
CREATE INDEX IF NOT EXISTS idx_piwd_slug_at
  ON integration_webhook_deliveries (project_slug, received_at DESC);

CREATE TABLE IF NOT EXISTS integration_idempotency (
  idem_key     TEXT PRIMARY KEY,
  project_slug TEXT NOT NULL,
  username     TEXT NOT NULL,
  operation    TEXT NOT NULL,
  status       INTEGER NOT NULL,
  body_json    TEXT NOT NULL,
  created_at   TEXT NOT NULL,
  expires_at   TEXT NOT NULL
);
CREATE INDEX IF NOT EXISTS idx_pii_exp ON integration_idempotency (expires_at);
"""

#: colunas adicionadas depois do primeiro rascunho da v2 (migração aditiva, idempotente).
_DESTINATION_COLUMNS = {
    "direction": "TEXT NOT NULL DEFAULT 'github_destination'",
    "github_repo_id": "INTEGER",
    "github_full_name": "TEXT NOT NULL DEFAULT ''",
    "github_private": "INTEGER",
    "acknowledged_public": "INTEGER NOT NULL DEFAULT 0",
    "created_repo": "INTEGER NOT NULL DEFAULT 0",
    "work_repo": "TEXT NOT NULL DEFAULT ''",
    "last_error": "TEXT NOT NULL DEFAULT ''",
}
_AUDIT_COLUMNS = {
    "request_id": "TEXT NOT NULL DEFAULT ''",
    "ip": "TEXT NOT NULL DEFAULT ''",
    "user_agent": "TEXT NOT NULL DEFAULT ''",
    "phase": "TEXT NOT NULL DEFAULT ''",
}
#: ``auth_kind`` distingue OAuth (``oauth``) do fallback por PAT (``pat``); linhas
#: antigas nascem ``oauth`` porque era o único caminho antes desta migração.
_CONNECTION_COLUMNS = {
    "auth_kind": "TEXT NOT NULL DEFAULT 'oauth'",
}


def _table_columns(con: sqlite3.Connection, table: str) -> set[str]:
    try:
        rows = con.execute(f"PRAGMA table_info({table})").fetchall()
    except sqlite3.Error:
        return set()
    return {str(_row_value(row, "name", "")) for row in rows}


def _ensure_columns(con: sqlite3.Connection, table: str, columns: dict[str, str]) -> None:
    existing = _table_columns(con, table)
    if not existing:
        return
    for name, ddl in columns.items():
        if name in existing:
            continue
        try:
            con.execute(f"ALTER TABLE {table} ADD COLUMN {name} {ddl}")
        except sqlite3.Error as exc:
            message = str(exc).lower()
            if "duplicate column" not in message:
                raise


def connect(db_path: str | Path | None = None, *, timeout: float = 30.0) -> sqlite3.Connection:
    return _v1().connect(db_path, timeout=timeout)


def ensure_schema(con: sqlite3.Connection) -> sqlite3.Connection:
    """Migração idempotente: tabelas v1 + tabelas/colunas v2 (pode rodar N vezes)."""
    _v1().ensure_schema(con)
    con.executescript(SCHEMA_V2_SQL)
    _ensure_columns(con, "integration_destinations", _DESTINATION_COLUMNS)
    _ensure_columns(con, "integration_audit", _AUDIT_COLUMNS)
    _ensure_columns(con, "integration_github_connections", _CONNECTION_COLUMNS)
    _mark_schema_ready(con)
    return con


_SCHEMA_READY: set[str] = set()
_SCHEMA_LOCK = threading.Lock()


def _db_key(con: sqlite3.Connection) -> str:
    try:
        rows = con.execute("PRAGMA database_list").fetchall()
        file = str(_row_value(rows[0], "file", "") or "") if rows else ""
    except sqlite3.Error:
        file = ""
    return file or str(os.environ.get("CLOUDIF_PORTAL_DB") or "default")


def _mark_schema_ready(con: sqlite3.Connection) -> None:
    key = _db_key(con)
    if not key:
        return
    with _SCHEMA_LOCK:
        _SCHEMA_READY.add(key)


def schema_ready(con: sqlite3.Connection) -> bool:
    key = _db_key(con)
    with _SCHEMA_LOCK:
        if key in _SCHEMA_READY:
            return True
    names = {
        str(_row_value(row, "name", ""))
        for row in con.execute(
            "select name from sqlite_master where type='table' and name in "
            "('integration_github_connections','integration_destinations',"
            "'integration_webhook_endpoints','integration_webhook_deliveries',"
            "'integration_mirror_secrets','integration_pull_mirrors')"
        ).fetchall()
    }
    ok = len(names) >= 6
    if ok:
        audit_cols = _table_columns(con, "integration_audit")
        dest_cols = _table_columns(con, "integration_destinations")
        connection_cols = _table_columns(con, "integration_github_connections")
        ok = (
            {"request_id", "ip", "phase"}.issubset(audit_cols)
            and {"direction", "created_repo", "work_repo"}.issubset(dest_cols)
            and "auth_kind" in connection_cols
        )
    if ok:
        _mark_schema_ready(con)
    return ok


def bootstrap_schema(db_path: str | Path | None = None) -> dict[str, Any]:
    """Boot explícito: aplica o DDL uma vez (usado no deploy e por ``--schema``)."""
    con = connect(db_path)
    try:
        ensure_schema(con)
        return {"ok": True, "db": _db_key(con), "schema": "ready"}
    finally:
        con.close()


def _open_db(*, role: str = "admin") -> sqlite3.Connection:
    if role == "receiver":
        # Receptor: NUNCA roda DDL nem cria banco no caminho público/não autenticado.
        try:
            target = str(_v1().portal_db_path() or "")
        except Exception:
            target = ""
        if target and target != ":memory:" and not Path(target).exists():
            raise IntegrationError(
                "schema_not_ready",
                "O banco da integração ainda não foi inicializado; o receptor não cria schema.",
                503,
            )
    con = connect()
    if role == "admin":
        if _db_key(con) not in _SCHEMA_READY:
            ensure_schema(con)
        return con
    try:
        if schema_ready(con):
            return con
    except sqlite3.Error:
        pass
    con.close()
    raise IntegrationError(
        "schema_not_ready",
        "O banco da integração ainda não foi inicializado; o receptor não cria schema.",
        503,
    )


def _transaction(con: sqlite3.Connection):
    class _Ctx:
        def __enter__(self_inner):  # noqa: N805 - contexto simples
            con.execute("BEGIN IMMEDIATE")
            return con

        def __exit__(self_inner, exc_type, exc, tb):  # noqa: N805
            if exc_type is not None:
                con.execute("ROLLBACK")
                return False
            con.execute("COMMIT")
            return False

    return _Ctx()


# ---------------------------------------------------------------------------
# Auditoria (append-only na tabela da v1, com request_id/ip/user_agent/phase)
# ---------------------------------------------------------------------------
def _sanitize_detail(detail: dict[str, Any] | None) -> dict[str, Any]:
    clean: dict[str, Any] = {}
    for key, value in dict(detail or {}).items():
        if key not in AUDIT_DETAIL_KEYS:
            continue
        if isinstance(value, dict):
            nested: dict[str, Any] = {}
            for nested_key, nested_value in value.items():
                if str(nested_key) not in {
                    "owner", "repo", "forgejoRepo", "githubRepo", "workRepo", "repoId",
                    "pullMirror", "provider", "host", "kind", "linked",
                }:
                    continue
                if isinstance(nested_value, (bool, int)):
                    nested[str(nested_key)] = nested_value
                else:
                    nested[str(nested_key)] = _scrub(nested_value, 120)
            clean[str(key)] = nested
        elif isinstance(value, bool):
            clean[str(key)] = value
        elif isinstance(value, int):
            clean[str(key)] = int(value)
        elif value is None:
            clean[str(key)] = None
        elif isinstance(value, (list, tuple)):
            clean[str(key)] = [_scrub(item, 60) for item in value][:20]
        else:
            clean[str(key)] = _scrub(value, 240)
    return clean


def _audit(con: sqlite3.Connection, *, slug: str, action: str, outcome: str, actor: str,
           detail: dict[str, Any] | None = None) -> None:
    clean = _sanitize_detail(detail)
    phase = str(clean.get("phase") or "")
    con.execute(
        "insert into integration_audit(at, actor, project_slug, integration, action, outcome, "
        "detail_json, request_id, ip, user_agent, phase) values(?,?,?,?,?,?,?,?,?,?,?)",
        (_now(), _scrub(actor, 120) or "unknown", slug, PORTAL_INTEGRATION, action, outcome,
         _json_dumps(clean), _REQUEST_ID.get(), _CLIENT_IP.get(), "", phase),
    )


# ---------------------------------------------------------------------------
# Permissões (delegadas à v1: admin CloudIF / dono / maintainer; editor e viewer leem)
# ---------------------------------------------------------------------------
def _coerce_user(user: Any) -> dict[str, Any]:
    return _v1()._coerce_user(user)


def _coerce_query(query: Any) -> dict[str, str]:
    return _v1()._coerce_query(query)


def _coerce_payload(payload: Any) -> dict[str, Any]:
    return _v1()._coerce_payload(payload)


def _permissions(access: dict[str, Any]) -> dict[str, Any]:
    base = dict(_v1()._permissions(access))
    base["canManage"] = _v1()._can_manage(access)
    base["readOnly"] = not base["canManage"]
    roles = [str(role) for role in (access.get("roles") or [])]
    base["writeRoles"] = [role for role in roles if role in set(_v1().WRITE_ROLES)]
    return base


def _require_manage(access: dict[str, Any]) -> None:
    if not access.get("canRead") or not _v1()._can_manage(access):
        raise IntegrationError(
            "forbidden",
            "Somente o dono do projeto, um administrador CloudIF ou um membro com permissão "
            "de escrita pode gerenciar integrações (editor/viewer têm acesso somente leitura).",
            403,
        )


# ---------------------------------------------------------------------------
# Leitura de estado persistido
# ---------------------------------------------------------------------------
def _load_connection(con: sqlite3.Connection, slug: str, username: str) -> Any:
    who = str(username or "").strip().lower()
    if not who:
        return None
    return con.execute(
        "select * from integration_github_connections "
        "where project_slug=? and username=? and provider='github'",
        (slug, who),
    ).fetchone()


def _load_destination(con: sqlite3.Connection, slug: str) -> Any:
    return con.execute(
        "select * from integration_destinations where project_slug=? and provider='github'",
        (slug,),
    ).fetchone()


def _load_pull(con: sqlite3.Connection, slug: str) -> Any:
    return con.execute(
        "select * from integration_pull_mirrors where project_slug=?", (slug,)
    ).fetchone()


def _load_endpoint(con: sqlite3.Connection, slug: str, provider: str) -> Any:
    return con.execute(
        "select * from integration_webhook_endpoints where project_slug=? and provider=?",
        (slug, provider),
    ).fetchone()


def _load_endpoints(con: sqlite3.Connection, slug: str) -> dict[str, Any]:
    return {provider: _load_endpoint(con, slug, provider) for provider in PROVIDERS}


def _secret_present(con: sqlite3.Connection, secret_id: Any) -> bool:
    if not secret_id:
        return False
    return _v1()._load_secret(con, str(secret_id)) is not None


def _decrypt_secret(con: sqlite3.Connection, secret_id: Any) -> str:
    row = _v1()._load_secret(con, str(secret_id or ""))
    if row is None:
        raise IntegrationError(
            "credential_required",
            "A credencial armazenada não está disponível; reconecte a conta do GitHub.",
            409,
        )
    return _v1().decrypt_secret(
        _row_value(row, "ciphertext"), _row_value(row, "nonce"), _row_value(row, "key_id")
    )


AUTH_OAUTH = "oauth"
AUTH_PAT = "pat"
AUTH_KINDS = (AUTH_OAUTH, AUTH_PAT)


def _connection_auth_kind(row: Any) -> str:
    """``oauth``/``pat``; linhas legadas (coluna vazia/ausente) são OAuth."""
    kind = str(_row_value(row, "auth_kind", "") or "").strip().lower()
    return kind if kind in AUTH_KINDS else AUTH_OAUTH


def _connection_expired(row: Any) -> tuple[bool, str]:
    """(expirado, motivo).

    * OAuth mantém o TTL de sessão por usuário+projeto (``CLOUDIF_GITHUB_SESSION_TTL``).
    * PAT de identidade **não expira** por TTL de sessão: a única expiração possível é
      ``token_expires_at`` (tokens fine-grained com validade). Vazio ⇒ não expira.
      ``last_verified_at`` é informativo (ver ``_connection_freshness``).
    """
    if row is None:
        return True, "missing"
    token_exp = _epoch(_row_value(row, "token_expires_at"))
    if token_exp is not None and token_exp <= time.time():
        return True, "token_expired"
    if _connection_auth_kind(row) == AUTH_PAT:
        return False, ""
    anchor = _epoch(_row_value(row, "connected_at")) or _epoch(_row_value(row, "updated_at"))
    if anchor is not None and (time.time() - anchor) > session_ttl():
        return True, "session_expired"
    return False, ""


def _connection_freshness(row: Any) -> tuple[bool, str]:
    """(verificação vencida, motivo) — só informativo; nunca invalida a conexão.

    Um PAT continua válido até o GitHub revogá-lo; sem chamada remota no GET não há
    como saber. Com ``CLOUDIF_GITHUB_PAT_VERIFY_TTL>0`` o estado sinaliza que a
    última verificação é antiga e a UI sugere reconectar/verificar.
    """
    if row is None or _connection_auth_kind(row) != AUTH_PAT:
        return False, ""
    window = pat_verify_ttl()
    if window <= 0:
        return False, ""
    stamp = _epoch(_row_value(row, "last_verified_at")) or _epoch(
        _row_value(row, "connected_at")
    )
    if stamp is None:
        return True, "not_verified"
    return (time.time() - stamp) > window, "stale_verification"


def _connection_token(con: sqlite3.Connection, slug: str, actor: str) -> tuple[str, Any]:
    """Token de identidade (OAuth **ou** PAT) para listar/criar repo e webhooks."""
    row = _load_connection(con, slug, actor)
    if row is None or not _row_value(row, "token_secret_id"):
        raise IntegrationError(
            "github_token_missing",
            "Conecte sua conta do GitHub neste projeto antes de continuar.",
            409,
        )
    expired, reason = _connection_expired(row)
    if expired:
        # Sem escrita no caminho de leitura: o decurso do TTL é derivado na hora.
        raise IntegrationError(
            "github_token_expired",
            "A sessão do GitHub expirou; reconecte a conta para continuar.",
            401,
            {"reason": reason},
        )
    token = _decrypt_secret(con, _row_value(row, "token_secret_id"))
    return token, row


def _github_client(token: str, *, timeout: float | None = None) -> Any:
    try:
        return _gh().GitHubClient(token, timeout=timeout)
    except Exception as exc:  # configuração inválida
        raise IntegrationError(
            "github_not_configured", "O cliente do GitHub não está configurado.", 503,
            {"exception": type(exc).__name__},
        ) from None


def _state_client(token: str) -> Any:
    """Cliente com timeout curto no GET de estado (não travar a aba)."""
    return _github_client(token, timeout=_env_float(STATE_TIMEOUT_ENV, 4.0))


def _call_github(func: Callable[[], Any]) -> Any:
    """Executa chamada ao cliente convertendo ``GitHubError`` em ``IntegrationError``."""
    try:
        return func()
    except IntegrationError:
        raise
    except Exception as exc:
        code = str(getattr(exc, "code", "") or "")
        if code:
            raise IntegrationError(
                code,
                str(getattr(exc, "message", "") or "O GitHub recusou a operação."),
                int(getattr(exc, "status", 502) or 502),
                dict(getattr(exc, "detail", {}) or {}),
            ) from None
        raise IntegrationError(
            "github_unavailable", "Não foi possível falar com o GitHub.", 503,
            {"exception": type(exc).__name__},
        ) from None


def _forgejo_request(client: Any, method: str, path: str,
                     payload: dict[str, Any] | None = None,
                     expect: tuple[int, ...] = (200,)) -> Any:
    return client._request(method, path, payload, expect=expect)


def _forgejo_quote(value: Any) -> str:
    return urllib.parse.quote(str(value or ""), safe="")


# ---------------------------------------------------------------------------
# Credencial durável do espelho (PAT/token de serviço — uma linha por projeto)
# ---------------------------------------------------------------------------
OAUTH_TOKEN_PREFIXES = ("gho_", "ghu_", "ghr_")
IDENTITY_TOKEN_MIN = 20
IDENTITY_TOKEN_MAX = 512


def validate_service_token(value: Any) -> str:
    """Valida o PAT/token de serviço; recusa token de OAuth por prefixo/conteúdo."""
    text = str(value or "")
    if text.lower().startswith(OAUTH_TOKEN_PREFIXES):
        raise IntegrationError(
            "mirror_credential_must_be_service_token",
            "Use um PAT/token de serviço no campo de credencial do espelho; o token OAuth "
            "da sessão não pode ser usado como credencial durável do mirror.",
            400,
            {"tokenKind": "oauth"},
        )
    if len(text) < 20 or len(text) > 512:
        raise IntegrationError(
            "invalid_mirror_credential",
            "O token de serviço do espelho precisa ter entre 20 e 512 caracteres.",
            400,
        )
    if CONTROL_CHARS_RE.search(text) or any(ch.isspace() for ch in text):
        raise IntegrationError(
            "invalid_mirror_credential",
            "O token de serviço do espelho contém caracteres inválidos.",
            400,
        )
    return text


def validate_identity_token(value: Any) -> str:
    """Formato do PAT/token de **identidade** (fallback do OAuth).

    Regras (validadas antes de qualquer chamada ao GitHub):

    * 20–512 caracteres, sem espaços/controle (pad fora é removido);
    * prefixos de token OAuth (``gho_``/``ghu_``/``ghr_``) são recusados: eles não são
      PAT e não devem ser colados aqui (o OAuth é o caminho próprio dele).

    A validade real (token ativo, dono, escopos) só o GitHub decide — quem chama faz
    ``GET /user`` depois. O valor nunca é logado/auditado.
    """
    text = str(value or "").strip()
    if not text:
        raise IntegrationError(
            "github_token_required",
            "Informe o token de acesso pessoal (PAT) do GitHub.",
            400,
        )
    if text.lower().startswith(OAUTH_TOKEN_PREFIXES):
        raise IntegrationError(
            "github_token_is_oauth",
            "Esse é um token do OAuth App (gho_/ghu_/ghr_) e não serve como PAT de "
            "identidade: use o botão OAuth para autorizar a conta.",
            400,
            {"tokenKind": "oauth"},
        )
    if len(text) < IDENTITY_TOKEN_MIN or len(text) > IDENTITY_TOKEN_MAX:
        raise IntegrationError(
            "invalid_github_token",
            "O token precisa ter entre 20 e 512 caracteres.",
            400,
        )
    if CONTROL_CHARS_RE.search(text) or any(ch.isspace() for ch in text):
        raise IntegrationError(
            "invalid_github_token",
            "O token contém espaços ou caracteres inválidos; cole apenas o valor.",
            400,
        )
    return text


def _payload_identity_token(payload: dict[str, Any]) -> str:
    for key in ("token", "pat", "identityToken", "identity_token", "githubToken"):
        value = payload.get(key)
        if value not in (None, ""):
            return str(value)
    return ""


def _load_mirror_secret(con: sqlite3.Connection, slug: str) -> Any:
    return con.execute(
        "select * from integration_mirror_secrets where project_slug=?", (slug,)
    ).fetchone()


def _store_mirror_secret(con: sqlite3.Connection, slug: str, token: str, actor: str) -> str:
    text = validate_service_token(token)
    sealed = _v1().encrypt_secret(text)
    now = _now()
    row = _load_mirror_secret(con, slug)
    if row is not None:
        con.execute(
            "update integration_mirror_secrets set cipher=?, ciphertext=?, nonce=?, key_id=?, "
            "created_by=?, rotated_at=? where project_slug=?",
            (sealed["cipher"], sqlite3.Binary(sealed["ciphertext"]),
             sqlite3.Binary(sealed["nonce"]), sealed["keyId"], actor, now, slug),
        )
        return str(_row_value(row, "secret_id", ""))
    secret_id = uuid.uuid4().hex
    con.execute(
        "insert into integration_mirror_secrets(secret_id, project_slug, cipher, ciphertext, "
        "nonce, key_id, created_by, created_at, rotated_at) values(?,?,?,?,?,?,?,?,NULL)",
        (secret_id, slug, sealed["cipher"], sqlite3.Binary(sealed["ciphertext"]),
         sqlite3.Binary(sealed["nonce"]), sealed["keyId"], actor, now),
    )
    return secret_id


def _decrypt_mirror_secret(con: sqlite3.Connection, slug: str) -> str:
    row = _load_mirror_secret(con, slug)
    if row is None:
        raise IntegrationError(
            "mirror_credential_required",
            "Informe o PAT/token de serviço que o Forgejo usará no espelho.",
            409,
        )
    return _v1().decrypt_secret(
        _row_value(row, "ciphertext"), _row_value(row, "nonce"), _row_value(row, "key_id")
    )


def _mirror_secret_view(con: sqlite3.Connection, slug: str) -> dict[str, Any]:
    row = _load_mirror_secret(con, slug)
    if row is None:
        return {
            "configured": False,
            "state": "missing",
            "source": "service_token",
            "kind": "pat",
            "createdAt": "",
            "rotatedAt": "",
            "updatedBy": "",
        }
    return {
        "configured": True,
        "state": "active",
        "source": "service_token",
        "kind": "pat",
        "createdAt": str(_row_value(row, "created_at", "") or ""),
        "rotatedAt": str(_row_value(row, "rotated_at", "") or ""),
        "updatedBy": str(_row_value(row, "created_by", "") or ""),
    }


def _payload_service_token(payload: dict[str, Any]) -> str:
    for key in ("serviceToken", "service_token", "mirrorToken", "mirror_token"):
        value = payload.get(key)
        if value not in (None, ""):
            return str(value)
    return ""


def _resolve_service_token(con: sqlite3.Connection, slug: str, payload: dict[str, Any],
                           actor: str) -> tuple[str, str]:
    """Devolve ``(token, origem)``; aceita campo write-only ou a linha já cifrada."""
    provided = _payload_service_token(payload)
    if provided:
        _store_mirror_secret(con, slug, provided, actor)
        return validate_service_token(provided), "payload"
    row = _load_mirror_secret(con, slug)
    if row is None:
        raise IntegrationError(
            "mirror_credential_required",
            "Informe o PAT/token de serviço do espelho (campo write-only ``serviceToken``); "
            "a credencial OAuth da sessão não é usada como credencial durável do mirror.",
            409,
        )
    return _decrypt_mirror_secret(con, slug), "stored"


# ---------------------------------------------------------------------------
# Helpers de destino / URL
# ---------------------------------------------------------------------------
def _github_host() -> str:
    return str(_v1().github_host() or "github.com").strip().lower()


def parse_destination(payload: dict[str, Any]) -> tuple[str, str]:
    """Resolve ``owner``/``repo`` a partir de ``repoUrl`` ou ``owner``+``repo``.

    Aceita somente: ``https://<github host>/<owner>/<repo>[.git]`` (sem userinfo, query ou
    fragmento, porta 443 implícita) e a forma curta ``owner/repo``. Qualquer outro host,
    esquema ou IP literal é recusado com 400 (proteção contra SSRF e contra destino
    arbitrário no ``remote_address`` do Forgejo).
    """
    raw_url = str(payload.get("repoUrl") or payload.get("repo_url") or "").strip()
    if raw_url:
        if len(raw_url) > 512:
            raise IntegrationError("invalid_destination", "A URL do repositório é longa demais.", 400)
        parsed = urllib.parse.urlsplit(raw_url)
        if parsed.scheme.lower() != "https":
            raise IntegrationError(
                "invalid_destination_scheme",
                "A URL do repositório de destino precisa usar https.",
                400,
            )
        if parsed.username or parsed.password:
            raise IntegrationError(
                "userinfo_not_allowed",
                "A URL do repositório não pode conter usuário ou senha.",
                400,
            )
        if parsed.query or parsed.fragment:
            raise IntegrationError(
                "invalid_destination",
                "A URL do repositório não pode conter query ou fragmento.",
                400,
            )
        try:
            port = parsed.port
        except ValueError:
            raise IntegrationError("invalid_destination", "A URL do repositório é inválida.", 400) from None
        host = (parsed.hostname or "").strip(".").lower()
        if not host or port not in (None, 443):
            raise IntegrationError("invalid_destination", "A URL do repositório é inválida.", 400)
        if host != _github_host():
            raise IntegrationError(
                "invalid_destination_host",
                f"O repositório precisa estar em {_github_host()}.",
                400,
            )
        segments = [segment for segment in parsed.path.split("/") if segment]
        if len(segments) != 2:
            raise IntegrationError(
                "invalid_destination",
                "A URL do repositório precisa ter o formato https://github.com/<owner>/<repo>.",
                400,
            )
        owner, repo = segments[0], segments[1]
        if repo.endswith(".git"):
            repo = repo[:-4]
    else:
        owner = str(payload.get("owner") or "").strip()
        repo = str(payload.get("repo") or "").strip()
        full = str(payload.get("repoFullName") or payload.get("fullName") or "").strip()
        if full and (not owner or not repo):
            match = OWNER_REPO_RE.match(full)
            if not match:
                raise IntegrationError(
                    "invalid_destination", "Informe o repositório como <owner>/<repo>.", 400
                )
            owner, repo = match.group("owner"), match.group("repo")
        if not owner or not repo:
            raise IntegrationError(
                "invalid_destination",
                "Informe o repositório como {owner, repo} ou {repoUrl}.",
                400,
            )
    return _v1().validate_owner(owner), _v1().validate_repo(repo)


def validate_return_to(value: Any) -> str:
    """Só caminho relativo absoluto do Portal (evita open redirect no callback)."""
    text = str(value or "").strip()
    if not text:
        return ""
    if len(text) > 512 or CONTROL_CHARS_RE.search(text):
        raise IntegrationError("invalid_return_to", "O destino de retorno é inválido.", 400)
    if "\\" in text or not text.startswith("/") or text.startswith("//"):
        raise IntegrationError("invalid_return_to", "O destino de retorno é inválido.", 400)
    parsed = urllib.parse.urlsplit(text)
    if parsed.scheme or parsed.netloc:
        raise IntegrationError("invalid_return_to", "O destino de retorno é inválido.", 400)
    allowed = return_to_allowlist()
    if allowed and not any(text.startswith(prefix) for prefix in allowed):
        raise IntegrationError(
            "invalid_return_to", "O destino de retorno não está na allowlist deste ambiente.", 400
        )
    return text


def _validate_provider(value: Any, default: str = "both") -> str:
    provider = str(value or default).strip().lower() or default
    if provider == "both":
        return "both"
    if provider not in PROVIDERS:
        raise IntegrationError("invalid_provider", "Provedor inválido: use forgejo, github ou both.", 400)
    return provider


def _validate_direction(mode: str, requested: Any) -> str:
    expected = "github_origin" if mode == "existing" else "github_destination"
    value = str(requested or "").strip().lower()
    if value and value != expected:
        raise IntegrationError(
            "direction_mode_conflict",
            "mode='existing' significa GitHub como origem (pull mirror) e mode='new' significa "
            "GitHub como destino (push mirror); direction não pode contrariar o mode.",
            400,
        )
    return expected


def _org_allowed(owner: str) -> None:
    allowed = orgs_allowlist()
    if allowed and owner.strip().lower() not in allowed:
        raise IntegrationError(
            "destination_owner_not_allowed",
            "Este proprietário não está na allowlist deste ambiente.",
            403,
            {"owner": owner},
        )


# ---------------------------------------------------------------------------
# OAuth: start (state + PKCE) e callback (troca code -> token cifrado)
# ---------------------------------------------------------------------------
def _state_hash(state: str) -> str:
    return hashlib.sha256(("cloudif-integrations-v2|" + str(state)).encode("utf-8")).hexdigest()


def _oauth_config() -> dict[str, Any]:
    settings = _call_github(lambda: _gh().oauth_settings())
    if not settings.get("configured"):
        raise IntegrationError(
            "github_oauth_not_configured",
            "O OAuth do GitHub não está configurado neste ambiente "
            "(CLOUDIF_GITHUB_OAUTH_CLIENT_ID / CLOUDIF_GITHUB_OAUTH_CLIENT_SECRET).",
            503,
        )
    return settings


def oauth_start(con: sqlite3.Connection, slug: str, access: dict[str, Any], actor: str,
                query: dict[str, str], *, csrf_token: str = "") -> tuple[int, dict[str, Any]]:
    """Cria a sessão de OAuth (state one-time + PKCE) e devolve a URL de autorização."""
    settings = _oauth_config()
    _require_manage(access)
    return_to = validate_return_to(query.get("return_to") or query.get("returnTo"))
    redirect_uri = str(settings.get("redirectUri") or "").strip() or oauth_redirect_uri()
    if not redirect_uri:
        raise IntegrationError(
            "github_oauth_not_configured", "O redirect URI do OAuth não está configurado.", 503
        )
    ttl = oauth_state_ttl()
    state = secrets.token_urlsafe(32)
    verifier, challenge = _call_github(lambda: _gh().pkce_pair())
    sealed = _call_github(lambda: _v1().encrypt_secret(verifier))
    now = _now()
    with _transaction(con):
        con.execute(
            "delete from integration_github_sessions where project_slug=? and username=? "
            "and (status<>'pending' or expires_at<?)",
            (slug, actor, now),
        )
        con.execute(
            "insert into integration_github_sessions(session_id, project_slug, username, "
            "redirect_uri, return_to, cipher, ciphertext, nonce, key_id, created_at, expires_at, "
            "consumed_at, status) values(?,?,?,?,?,?,?,?,?,?,?,NULL,'pending')",
            (_state_hash(state), slug, actor, redirect_uri, return_to, sealed["cipher"],
             sqlite3.Binary(sealed["ciphertext"]), sqlite3.Binary(sealed["nonce"]),
             sealed["keyId"], now, _iso_after(ttl)),
        )
        _audit(con, slug=slug, action="oauth_start", outcome="ok", actor=actor,
               detail={"provider": "github", "scopes": settings.get("scopes") or []})
    authorize_url = _call_github(
        lambda: _gh().build_authorize_url(
            state=state, code_challenge=challenge, redirect_uri=redirect_uri,
            scopes=settings.get("scopes") or None,
        )
    )
    _log("oauth_start", slug=slug, actor=actor, outcome="ok", code="state_created", status=200,
         provider="github")
    body: dict[str, Any] = {
        "ok": True,
        "provider": "github",
        "operation": "github/oauth/start",
        "state": state,
        "authorizeUrl": authorize_url,
        "redirectUri": redirect_uri,
        "expiresAt": _iso_after(ttl),
        "scopes": list(settings.get("scopes") or []),
        "scopeSource": str(settings.get("scopesSource") or ""),
        "scopeWarning": str(settings.get("scopeWarning") or ""),
        "pkce": bool(settings.get("pkce")),
        "csrf": {"required": True, "header": "X-CSRF-Token", "value": csrf_token},
        "secretValuesIncluded": False,
    }
    mode = str(query.get("mode") or "").strip().lower()
    if mode == "redirect":
        body["redirect"] = authorize_url
        return 302, sanitize_tree(body)
    return 200, sanitize_tree(body)


def oauth_callback(con: sqlite3.Connection, query: dict[str, str], user: dict[str, Any],
                   *, expected_slug: str = "") -> tuple[int, dict[str, Any]]:
    """Valida ``state``/TTL/usuário, troca ``code`` por token, cifra e cria a sessão."""
    actor = str(_coerce_user(user).get("username") or "").strip().lower()
    state = str(query.get("state") or "").strip()
    error = str(query.get("error") or "").strip()
    if not state:
        raise IntegrationError("invalid_state", "O parâmetro state do OAuth está ausente.", 400)
    row = con.execute(
        "select * from integration_github_sessions where session_id=?", (_state_hash(state),)
    ).fetchone()
    if row is None:
        raise IntegrationError(
            "invalid_state", "A sessão de OAuth não existe ou já foi usada; refaça a conexão.", 400
        )
    slug = str(_row_value(row, "project_slug", "") or "")
    if expected_slug and slug != expected_slug:
        raise IntegrationError("invalid_state", "A sessão de OAuth não pertence a este projeto.", 400)
    if not actor or actor != str(_row_value(row, "username", "") or "").strip().lower():
        # O state é vinculado ao usuário que iniciou o fluxo (não é só um nonce).
        raise IntegrationError("invalid_state_user", "A sessão de OAuth pertence a outro usuário.", 403)
    if str(_row_value(row, "status", "")) == "consumed":
        raise IntegrationError("state_already_used", "Esta autorização já foi usada; refaça a conexão.", 409)
    expires = _epoch(_row_value(row, "expires_at"))
    if expires is not None and expires <= time.time():
        con.execute(
            "update integration_github_sessions set status='expired' where session_id=?",
            (_state_hash(state),),
        )
        raise IntegrationError("state_expired", "A sessão de OAuth expirou; refaça a conexão.", 400)
    if error:
        con.execute(
            "update integration_github_sessions set status='failed', consumed_at=? "
            "where session_id=?",
            (_now(), _state_hash(state)),
        )
        _audit(con, slug=slug, action="oauth_connect", outcome="denied", actor=actor,
               detail={"code": "oauth_denied", "provider": "github"})
        raise IntegrationError(
            "oauth_denied", "A autorização no GitHub foi negada ou cancelada pelo usuário.", 400,
            {"githubError": _scrub(error, 80)},
        )
    code = str(query.get("code") or "").strip()
    if not code:
        raise IntegrationError("oauth_code_missing", "O código de autorização do GitHub está ausente.", 400)

    try:
        verifier = _call_github(
            lambda: _v1().decrypt_secret(
                _row_value(row, "ciphertext"), _row_value(row, "nonce"), _row_value(row, "key_id")
            )
        )
    except IntegrationError:
        raise
    tokens = _call_github(
        lambda: _gh().exchange_code(
            code,
            code_verifier=verifier if _gh().oauth_settings().get("pkce") else None,
            redirect_uri=str(_row_value(row, "redirect_uri", "") or ""),
        )
    )
    access_token = str(tokens.get("accessToken") or "")
    if not access_token:
        raise IntegrationError(
            "github_oauth_exchange_failed", "O GitHub não devolveu um token de acesso.", 401
        )
    login, user_id = actor, None
    try:
        me = _call_github(lambda: _gh().GitHubClient(access_token).get_user())
        login = str(me.get("login") or actor) or actor
        user_id = me.get("id")
    except IntegrationError as exc:
        if exc.code in {"github_token_invalid", "github_forbidden"}:
            con.execute(
                "update integration_github_sessions set status='failed', consumed_at=? "
                "where session_id=?",
                (_now(), _state_hash(state)),
            )
            _audit(con, slug=slug, action="oauth_connect", outcome="error", actor=actor,
                   detail={"code": exc.code, "provider": "github"})
            raise IntegrationError(
                "github_token_invalid",
                "O token devolvido pelo GitHub não permite ler o perfil; refaça a conexão.",
                401,
            ) from None
        login = actor
    scopes = [str(scope) for scope in (tokens.get("scopes") or [])]
    sealed = _call_github(lambda: _v1().encrypt_secret(access_token))
    existing = _load_connection(con, slug, actor)
    previous_secret = str(_row_value(existing, "token_secret_id", "") or "") if existing else ""
    now = _now()
    with _transaction(con):
        secret_id = _v1()._store_secret(
            con, slug=slug, purpose=_v1().PURPOSE_GITHUB, sealed=sealed, actor=actor,
            previous_id=previous_secret or None,
        )
        if existing is None:
            con.execute(
                "insert into integration_github_connections(connection_id, project_slug, username, "
                "provider, state, github_login, github_user_id, scopes, token_secret_id, "
                "token_expires_at, connected_at, last_verified_at, created_at, updated_at) "
                "values(?,?,?,?,?,?,?,?,?,?,?,?,?,?)",
                (uuid.uuid4().hex, slug, actor, "github", "connected", login, user_id,
                 " ".join(scopes), secret_id, str(tokens.get("expiresAt") or ""), now, now,
                 now, now),
            )
        else:
            con.execute(
                "update integration_github_connections set state='connected', github_login=?, "
                "github_user_id=?, scopes=?, token_secret_id=?, token_expires_at=?, connected_at=?, "
                "last_verified_at=?, updated_at=? where project_slug=? and username=?",
                (login, user_id, " ".join(scopes), secret_id, str(tokens.get("expiresAt") or ""),
                 now, now, now, slug, actor),
            )
        con.execute(
            "update integration_github_sessions set status='consumed', consumed_at=? "
            "where session_id=?",
            (now, _state_hash(state)),
        )
        _audit(con, slug=slug, action="oauth_connect", outcome="ok", actor=actor,
               detail={"provider": "github", "login": login, "scopes": scopes})
    _log("oauth_connect", slug=slug, actor=actor, outcome="ok", code="connected", status=200,
         provider="github")

    return_path = str(_row_value(row, "return_to", "") or "")
    access_view = _v1().project_access(con, slug, _coerce_user(user))
    body = _state(con, slug, access_view, actor, with_repos=False)
    body["operation"] = "github/oauth/callback"
    body["connected"] = True
    if return_path:
        separator = "&" if "?" in return_path else "?"
        body["redirect"] = f"{return_path}{separator}github=connected"
        return 303, sanitize_tree(body)
    return 200, sanitize_tree(body)


# ---------------------------------------------------------------------------
# Repositórios disponíveis (owner/org via token do usuário)
# ---------------------------------------------------------------------------
def _repos_snapshot(con: sqlite3.Connection, slug: str, actor: str) -> dict[str, Any]:
    """Lista repositórios do token; erro vira dado de estado (o GET não falha por isso)."""
    try:
        token, _row = _connection_token(con, slug, actor)
    except IntegrationError as exc:
        return {
            "state": "unavailable",
            "available": [],
            "count": 0,
            "error": {"code": exc.code, "message": exc.message},
            "fetchedAt": "",
        }
    try:
        repos = _call_github(lambda: _state_client(token).list_repos())
    except IntegrationError as exc:
        return {
            "state": "error",
            "available": [],
            "count": 0,
            "error": {"code": exc.code, "message": exc.message},
            "fetchedAt": _now(),
        }
    items = []
    for repo in repos[:MAX_REPOS_IN_STATE]:
        entry = {
            "fullName": repo.get("fullName", ""),
            "owner": repo.get("owner", ""),
            "name": repo.get("name", ""),
            "private": bool(repo.get("private")),
            "defaultBranch": repo.get("defaultBranch", ""),
            "archived": bool(repo.get("archived")),
            "permissions": repo.get("permissions", {}),
            "updatedAt": repo.get("updatedAt", ""),
        }
        items.append(entry)
    return {
        "state": "ok",
        "available": items,
        "count": len(items),
        "error": None,
        "fetchedAt": _now(),
    }


def repos_operation(con: sqlite3.Connection, slug: str, access: dict[str, Any],
                    actor: str, query: dict[str, str]) -> tuple[int, dict[str, Any]]:
    if not access.get("canRead"):
        raise IntegrationError("forbidden", "Você não possui acesso a este projeto.", 403)
    snapshot = _repos_snapshot(con, slug, actor)
    status = 200 if snapshot.get("state") == "ok" else int(
        snapshot.get("error", {}).get("code") == "github_token_expired" and 401 or 409
    )
    return status, sanitize_tree({
        "ok": snapshot.get("state") == "ok",
        "operation": "github/repos",
        "provider": "github",
        "repos": snapshot.get("available", []),
        "count": snapshot.get("count", 0),
        "reposState": snapshot.get("state"),
        "error": snapshot.get("error"),
        "fetchedAt": snapshot.get("fetchedAt", ""),
        "secretValuesIncluded": False,
    })


# ---------------------------------------------------------------------------
# Identidade sem OAuth App: PAT de identidade (fallback) e desconectar
# ---------------------------------------------------------------------------
def _oauth_configured_safe() -> bool:
    """O OAuth App está configurado? (só env; nunca rede, nunca ecoa client id/secret)."""
    try:
        return bool(_gh().oauth_settings().get("configured"))
    except Exception:
        return False


def _identity_scopes_text(scopes: list[str]) -> str:
    clean: list[str] = []
    for scope in scopes or []:
        text = str(scope or "").strip()
        if text and text not in clean:
            clean.append(text)
    return " ".join(clean)


def github_token_connect(con: sqlite3.Connection, slug: str, payload: dict[str, Any],
                         access: dict[str, Any], actor: str) -> tuple[int, dict[str, Any]]:
    """Conecta a identidade por PAT: valida no GitHub, cifra e grava a conexão.

    O PAT faz exatamente o que o token OAuth fazia (``GET /user``, listar repos, criar
    repo, criar/atualizar webhooks) — porque o serviço guarda **um** segredo de
    identidade por projeto+usuário. Ele **não** é gravado como credencial do espelho:
    ``integration_mirror_secrets`` continua sendo o único lugar do ``serviceToken``.
    """
    _require_manage(access)
    try:
        token = validate_identity_token(_payload_identity_token(payload))
    except IntegrationError as exc:
        _audit(con, slug=slug, action="github_token_connect", outcome="error", actor=actor,
               detail={"provider": "github", "tokenKind": "pat", "code": exc.code})
        raise
    client = _github_client(token)
    try:
        identity = _call_github(lambda: client.get_identity())
    except IntegrationError as exc:
        if exc.code in {"github_token_invalid", "github_forbidden", "github_not_found",
                        "github_rejected"}:
            failure = IntegrationError(
                "invalid_github_token",
                "O GitHub recusou este token; verifique se ele está ativo, sem expirar e "
                "com acesso à conta.",
                400,
                {"upstream": exc.code},
            )
        else:
            failure = exc
        _audit(con, slug=slug, action="github_token_connect", outcome="error", actor=actor,
               detail={"provider": "github", "tokenKind": "pat", "code": failure.code})
        raise failure from None
    login = str(identity.get("login") or "").strip()
    if not login:
        _audit(con, slug=slug, action="github_token_connect", outcome="error", actor=actor,
               detail={"provider": "github", "tokenKind": "pat", "code": "invalid_github_token"})
        raise IntegrationError(
            "invalid_github_token",
            "O GitHub não devolveu o perfil deste token; confira o valor e as permissões.",
            400,
        )
    scopes = [str(scope) for scope in (identity.get("scopes") or [])]
    user_id = identity.get("id")
    sealed = _call_github(lambda: _v1().encrypt_secret(token))
    existing = _load_connection(con, slug, actor)
    previous_secret = str(_row_value(existing, "token_secret_id", "") or "") if existing else ""
    now = _now()
    with _transaction(con):
        secret_id = _v1()._store_secret(
            con, slug=slug, purpose=_v1().PURPOSE_GITHUB, sealed=sealed, actor=actor,
            previous_id=previous_secret or None,
        )
        if existing is None:
            con.execute(
                "insert into integration_github_connections(connection_id, project_slug, "
                "username, provider, state, auth_kind, github_login, github_user_id, scopes, "
                "token_secret_id, token_expires_at, connected_at, last_verified_at, "
                "created_at, updated_at) values(?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)",
                (uuid.uuid4().hex, slug, actor, "github", "connected", AUTH_PAT, login,
                 user_id, _identity_scopes_text(scopes), secret_id, "", now, now, now, now),
            )
        else:
            con.execute(
                "update integration_github_connections set state='connected', auth_kind=?, "
                "github_login=?, github_user_id=?, scopes=?, token_secret_id=?, "
                "token_expires_at='', connected_at=?, last_verified_at=?, updated_at=? "
                "where project_slug=? and username=? and provider='github'",
                (AUTH_PAT, login, user_id, _identity_scopes_text(scopes), secret_id, now,
                 now, now, slug, actor),
            )
        _audit(con, slug=slug, action="github_token_connect", outcome="ok", actor=actor,
               detail={"provider": "github", "login": login, "tokenKind": "pat",
                       "scopes": scopes})
    _invalidate_secret_cache()
    _log("github_token_connect", slug=slug, actor=actor, outcome="ok", code="connected",
         status=200, provider="github")
    body = _state(con, slug, access, actor, with_repos=False)
    body["operation"] = "github/token"
    body["authKind"] = AUTH_PAT
    body["githubConnection"] = _connection_section(con, slug, actor)
    return 200, sanitize_tree(body)


def github_disconnect(con: sqlite3.Connection, slug: str, payload: dict[str, Any],
                      access: dict[str, Any], actor: str) -> tuple[int, dict[str, Any]]:
    """Remove a conexão de identidade (OAuth **ou** PAT) e o segredo correspondente.

    Não toca em ``integration_mirror_secrets`` (credencial do espelho), no espelho nem
    nos webhooks: a integração continua existindo, só a identidade deixa de estar
    disponível para listar/criar repositório e hooks.
    """
    _require_manage(access)
    if not _as_bool(payload.get("confirm"), False):
        raise IntegrationError(
            "confirm_required",
            "Confirme a desconexão com ``{\"confirm\": true}``; o efeito remove a "
            "identidade do GitHub deste projeto.",
            400,
        )
    row = _load_connection(con, slug, actor)
    removed = row is not None
    secret_id = str(_row_value(row, "token_secret_id", "") or "") if row is not None else ""
    login = str(_row_value(row, "github_login", "") or "") if row is not None else ""
    auth_kind = _connection_auth_kind(row) if row is not None else ""
    with _transaction(con):
        if removed:
            con.execute(
                "delete from integration_github_connections where project_slug=? and "
                "username=? and provider='github'",
                (slug, actor),
            )
            if secret_id:
                con.execute("delete from integration_secrets where secret_id=?", (secret_id,))
        _audit(con, slug=slug, action="github_disconnect",
               outcome="ok" if removed else "noop", actor=actor,
               detail={"provider": "github", "login": login,
                       "tokenKind": "pat" if auth_kind == AUTH_PAT else "oauth"})
    _invalidate_secret_cache()
    _log("github_disconnect", slug=slug, actor=actor, outcome="ok",
         code="disconnected" if removed else "noop", status=200, provider="github")
    body = _state(con, slug, access, actor, with_repos=False)
    body["operation"] = "github/disconnect"
    body["disconnected"] = bool(removed)
    body["githubConnection"] = _connection_section(con, slug, actor)
    return 200, sanitize_tree(body)


# ---------------------------------------------------------------------------
# Forgejo: info de repo, pull mirror existente, migração e push mirror
# ---------------------------------------------------------------------------
def _normalize_forgejo_repo(data: Any) -> dict[str, Any]:
    if not isinstance(data, dict):
        return {}
    owner = data.get("owner") if isinstance(data.get("owner"), dict) else {}
    permissions = data.get("permissions") if isinstance(data.get("permissions"), dict) else {}
    return {
        "id": data.get("id"),
        "fullName": str(data.get("full_name") or ""),
        "name": str(data.get("name") or ""),
        "owner": str(owner.get("login") or ""),
        "private": bool(data.get("private")),
        "mirror": bool(data.get("mirror")),
        "mirrorInterval": str(data.get("mirror_interval") or ""),
        "mirrorUpdated": str(data.get("mirror_updated") or ""),
        "originalUrl": str(data.get("original_url") or ""),
        "empty": bool(data.get("empty")),
        "defaultBranch": str(data.get("default_branch") or ""),
        "htmlUrl": str(data.get("html_url") or ""),
        "permissions": {
            "admin": bool(permissions.get("admin")),
            "push": bool(permissions.get("push")),
            "pull": bool(permissions.get("pull")),
        },
    }


def _forgejo_repo_info(client: Any, owner: str, repo: str) -> dict[str, Any]:
    _, data = _forgejo_request(
        client, "GET", f"/repos/{_forgejo_quote(owner)}/{_forgejo_quote(repo)}", expect=(200,)
    )
    return _normalize_forgejo_repo(data)


def _origin_tuple(value: Any, default_host: str = "") -> tuple[str, str, str] | None:
    text = str(value or "").strip()
    if not text:
        return None
    if text.endswith(".git"):
        text = text[:-4]
    if "://" in text:
        parsed = urllib.parse.urlsplit(text)
        segments = [segment for segment in parsed.path.split("/") if segment]
        host = (parsed.hostname or default_host).lower()
    else:
        segments = [segment for segment in text.strip("/").split("/") if segment]
        host = (default_host or _github_host()).lower()
    if len(segments) < 2:
        return None
    return host, segments[-2].lower(), segments[-1].lower()


def _repo_matches_origin(info: dict[str, Any], owner: str, repo: str) -> bool:
    expected = (_github_host(), str(owner).lower(), str(repo).lower())
    candidates = [info.get("originalUrl"), info.get("fullName")]
    for candidate in candidates:
        parsed = _origin_tuple(candidate)
        if parsed and parsed == expected:
            return True
    return False


def _find_pull_mirror(client: Any, owner: str, repo: str) -> dict[str, Any] | None:
    """Procura um pull mirror do MESMO GitHub (por ``original_url``), sem criar nada."""
    query = f"/repos/search?q={urllib.parse.quote(str(repo), safe='')}&limit=50&mode=mirror"
    try:
        _, data = _forgejo_request(client, "GET", query, expect=(200,))
    except IntegrationError:
        try:
            _, data = _forgejo_request(
                client, "GET",
                f"/repos/search?q={urllib.parse.quote(str(repo), safe='')}&limit=50",
                expect=(200,),
            )
        except IntegrationError:
            return None
    items = data.get("data") if isinstance(data, dict) else data
    for item in _as_list(items):
        if not isinstance(item, dict):
            continue
        info = _normalize_forgejo_repo(item)
        if info.get("mirror") and _repo_matches_origin(info, owner, repo):
            return info
    return None


def _forgejo_name_base(repo: str) -> str:
    text = str(repo or "").strip().lower()
    text = re.sub(r"[^a-z0-9._-]+", "-", text).strip(".-_")
    if not text:
        text = "repo"
    text = text[:80].strip(".-_") or "repo"
    return text + "-github-mirror"


def _candidate_names(repo: str) -> list[str]:
    base = _forgejo_name_base(repo)
    names = [base]
    names.extend(f"{base}-{index}" for index in range(2, 6))
    return [name[:100] for name in names if FORGEJO_NAME_RE.match(name[:100])]


def _choose_work_name(client: Any, work_owner: str, repo: str,
                      github_owner: str, github_repo: str) -> tuple[str, dict[str, Any] | None]:
    """Nome único, sem sobrescrever repo existente; vincula se já for mirror do mesmo GitHub."""
    for candidate in _candidate_names(repo):
        try:
            info = _forgejo_repo_info(client, work_owner, candidate)
        except IntegrationError as exc:
            if exc.code == "forgejo_not_found":
                return candidate, None
            raise
        if info.get("mirror") and _repo_matches_origin(info, github_owner, github_repo):
            return str(info.get("name") or candidate), info
        # nome ocupado por repo nativo/mirror de outra origem: tenta o próximo
        continue
    raise IntegrationError(
        "forgejo_repo_name_conflict",
        "Não há nome livre para a cópia de trabalho no Forgejo; nenhum repositório foi "
        "sobrescrito. Ajuste o nome do repositório de origem ou limpe um nome.",
        409,
    )


def _create_pull_mirror(client: Any, work_owner: str, name: str, *, owner: str, repo: str,
                        interval: str, service_token: str, description: str) -> dict[str, Any]:
    remote_address = _v1()._github_remote_address(owner, repo)
    payload = {
        "clone_addr": remote_address,
        "repo_name": name,
        "repo_owner": work_owner,
        "mirror": True,
        "private": True,
        "mirror_interval": interval,
        "description": _scrub(description, 200),
        # "git" força clone por HTTPS (mirror). "github" usaria a API de importação e
        # exigiria escopos/estratégia diferentes; o pull mirror só precisa de git clone.
        "service": "git",
        "auth_username": str(_v1().github_username() or "x-access-token"),
        "auth_password": service_token,
        "issues": False,
        "labels": False,
        "milestones": False,
        "releases": False,
        "wiki": False,
        "comments": False,
        "pull_requests": False,
        "lfs": False,
    }
    try:
        migrate_status, data = _forgejo_request(
            client, "POST", "/repos/migrate", payload, expect=(200, 201, 202)
        )
    except IntegrationError as exc:
        if exc.code in {"forgejo_conflict", "forgejo_rejected"}:
            raise IntegrationError(
                "forgejo_migrate_rejected",
                "O Forgejo recusou criar o pull mirror (nome em uso ou origem indisponível); "
                "nada foi sobrescrito.",
                409,
                {"upstreamStatus": int(exc.detail.get("upstreamStatus", 0) or 0)},
            ) from None
        raise
    info = _normalize_forgejo_repo(data)
    if not info.get("fullName"):
        # Algumas versões respondem 202 e criam o repo de forma assíncrona: confirma por GET
        # (nunca assume sucesso sem o objeto do repositório).
        try:
            info = _forgejo_repo_info(client, work_owner, name)
        except IntegrationError:
            info = {"owner": work_owner, "name": name,
                    "fullName": f"{work_owner}/{name}", "mirror": False}
    if not info.get("fullName"):
        info.update({"owner": work_owner, "name": name,
                     "fullName": f"{work_owner}/{name}"})
    if not info.get("mirror"):
        raise IntegrationError(
            "forgejo_migrate_not_mirror",
            "O Forgejo criou o repositório mas não o marcou como pull mirror; verifique a "
            "configuração de migração.",
            502,
            {"upstreamStatus": int(migrate_status)},
        )
    return info


def _pull_interval(value: Any) -> str:
    """Pull mirror: intervalo Go ≥ 10m (mínimo do Forgejo)."""
    text = str(value or "").strip() or DEFAULT_INTERVAL
    seconds = _v1().parse_go_duration(text)
    if not float(seconds).is_integer():
        raise IntegrationError("invalid_interval", "O intervalo deve ser um número inteiro de segundos.", 400)
    if seconds < MIN_PULL_INTERVAL_SECONDS:
        raise IntegrationError(
            "pull_mirror_interval_too_short",
            "O pull mirror exige intervalo de no mínimo 10 minutos (600 s).",
            400,
            {"minSeconds": MIN_PULL_INTERVAL_SECONDS},
        )
    if seconds > 24 * 3600:
        raise IntegrationError(
            "interval_out_of_range", "O intervalo precisa ser de no máximo 24h.", 400
        )
    return _v1().format_go_duration(seconds)


def _push_interval(value: Any) -> str:
    """Push mirror: Forgejo também exige intervalo ≥ 10m (MinInterval)."""
    text = str(value or "").strip() or DEFAULT_INTERVAL
    seconds = _v1().parse_go_duration(text)
    if not float(seconds).is_integer():
        raise IntegrationError("invalid_interval", "O intervalo deve ser um número inteiro de segundos.", 400)
    if seconds < MIN_PULL_INTERVAL_SECONDS:
        raise IntegrationError(
            "mirror_interval_too_short",
            "O espelho exige intervalo de no mínimo 10 minutos (600 s).",
            400,
            {"minSeconds": MIN_PULL_INTERVAL_SECONDS},
        )
    if seconds > 24 * 3600:
        raise IntegrationError(
            "interval_out_of_range", "O intervalo precisa ser de no máximo 24h.", 400
        )
    return _v1().format_go_duration(seconds)


def _github_remote_address(owner: str, repo: str) -> str:
    try:
        return str(_v1()._github_remote_address(owner, repo))
    except Exception:
        return f"https://{_github_host()}/{owner}/{repo}.git"


def _push_mirror_conflict(con: sqlite3.Connection, slug: str, source: dict[str, Any],
                          owner: str, repo: str) -> None:
    """409 se um push mirror existente aponta para o mesmo GitHub (laço pull/push)."""
    expected = _github_remote_address(owner, repo).strip().lower()
    mirror = _v1()._load_mirror(con, slug)
    config = _json_loads(_row_value(mirror, "config_json", "{}"), {}) if mirror else {}
    if isinstance(config, dict):
        destination = config.get("destination") if isinstance(config.get("destination"), dict) else {}
        if (str(destination.get("owner") or "").strip().lower() == owner.strip().lower()
                and str(destination.get("repo") or "").strip().lower() == repo.strip().lower()
                and str(_row_value(mirror, "state", "")) != "disabled"):
            raise IntegrationError(
                "origin_matches_push_mirror",
                "Este projeto já tem um push mirror para esse repositório GitHub. Criar um "
                "pull mirror do mesmo repositório fecharia um laço pull/push; desabilite a "
                "integração atual antes de mudar a direção.",
                409,
                {"direction": "github_origin"},
            )
    if not source.get("linked"):
        return
    try:
        client = _v1()._forgejo_client()
        mirrors = client.list_push_mirrors(source["owner"], source["repo"])
    except IntegrationError:
        return
    for item in mirrors:
        address = str(item.get("remoteAddress") or "").strip().lower()
        if address and address.rstrip("/") == expected.rstrip("/"):
            raise IntegrationError(
                "origin_matches_push_mirror",
                "A cópia de trabalho no Forgejo já empurra para esse repositório GitHub "
                "(push mirror); um pull mirror do mesmo repositório criaria um laço.",
                409,
                {"direction": "github_origin"},
            )


def _forgejo_source_check(source: dict[str, Any]) -> dict[str, Any]:
    """Recusa origem pull mirror (laço destrutivo no push) e origem ausente."""
    if not source.get("linked"):
        raise IntegrationError(
            "source_repository_missing",
            "O projeto não tem repositório Forgejo vinculado; a origem do espelho é desconhecida.",
            409,
        )
    client = _v1()._forgejo_client()
    try:
        info = client.get_repo(source["owner"], source["repo"])
    except IntegrationError as exc:
        if exc.code == "forgejo_not_found":
            raise IntegrationError(
                "source_repository_missing",
                "O repositório de origem não existe no Forgejo.",
                409,
            ) from None
        raise
    if bool(info.get("mirror")):
        raise IntegrationError(
            "source_is_pull_mirror",
            "O repositório de origem é um pull mirror (somente leitura): criar push mirror "
            "nele produziria um laço destrutivo.",
            409,
        )
    return info  # type: ignore[return-value]


# ---------------------------------------------------------------------------
# Persistência do destino / pull mirror
# ---------------------------------------------------------------------------
def _repo_url(owner: str, repo: str) -> str:
    try:
        return f"{_gh().web_base()}/{owner}/{repo}"
    except Exception:
        return f"https://{_github_host()}/{owner}/{repo}"


def _save_destination_row(con: sqlite3.Connection, slug: str, *, mode: str, direction: str,
                          owner: str, repo: str, private: bool, state: str,
                          github_repo_id: Any = None, github_full_name: str = "",
                          acknowledged_public: bool = False, created_repo: bool = False,
                          work_repo: str = "", last_error: str = "",
                          mirror_state: str = "pending", webhooks_state: str = "pending",
                          actor: str) -> None:
    now = _now()
    con.execute(
        "insert into integration_destinations(project_slug, provider, mode, direction, owner, "
        "repo, repo_url, private, github_repo_id, github_full_name, github_private, "
        "acknowledged_public, created_repo, work_repo, last_error, state, mirror_state, "
        "webhooks_state, created_at, updated_at, updated_by) "
        "values(?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?) "
        "on conflict(project_slug, provider) do update set mode=excluded.mode, "
        "direction=excluded.direction, owner=excluded.owner, repo=excluded.repo, "
        "repo_url=excluded.repo_url, private=excluded.private, "
        "github_repo_id=excluded.github_repo_id, github_full_name=excluded.github_full_name, "
        "github_private=excluded.github_private, acknowledged_public=excluded.acknowledged_public, "
        "created_repo=excluded.created_repo, work_repo=excluded.work_repo, "
        "last_error=excluded.last_error, state=excluded.state, "
        "mirror_state=excluded.mirror_state, webhooks_state=excluded.webhooks_state, "
        "updated_at=excluded.updated_at, updated_by=excluded.updated_by",
        (slug, "github", mode, direction, owner, repo, _repo_url(owner, repo),
         1 if private else 0, github_repo_id, github_full_name, 1 if private else 0,
         1 if acknowledged_public else 0, 1 if created_repo else 0, work_repo,
         _scrub(last_error, 200), state, mirror_state, webhooks_state, now, now, actor),
    )


def _mark_destination_error(con: sqlite3.Connection, slug: str, code: str,
                            *, actor: str) -> None:
    with _transaction(con):
        con.execute(
            "update integration_destinations set state='error', mirror_state='error', "
            "last_error=?, updated_at=?, updated_by=? where project_slug=? and provider='github'",
            (_scrub(code, 120), _now(), actor, slug),
        )


def _save_pull_row(con: sqlite3.Connection, slug: str, *, info: dict[str, Any], owner: str,
                   repo: str, repo_id: Any, private: bool, interval: str, branch: str,
                   state: str, actor: str, last_error: str = "") -> None:
    now = _now()
    work_owner = str(info.get("owner") or "")
    work_repo = str(info.get("name") or info.get("fullName") or "").split("/")[-1]
    con.execute(
        "insert into integration_pull_mirrors(project_slug, forgejo_owner, forgejo_repo, "
        "github_owner, github_repo, github_repo_id, github_private, remote_address, interval, "
        "branch, state, last_sync_at, last_sync_code, last_sync_msg, created_by, created_at, "
        "updated_by, updated_at) values(?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?) "
        "on conflict(project_slug) do update set forgejo_owner=excluded.forgejo_owner, "
        "forgejo_repo=excluded.forgejo_repo, github_owner=excluded.github_owner, "
        "github_repo=excluded.github_repo, github_repo_id=excluded.github_repo_id, "
        "github_private=excluded.github_private, remote_address=excluded.remote_address, "
        "interval=excluded.interval, branch=excluded.branch, state=excluded.state, "
        "last_sync_msg=excluded.last_sync_msg, updated_by=excluded.updated_by, "
        "updated_at=excluded.updated_at",
        (slug, work_owner, work_repo, owner, repo, repo_id, 1 if private else 0,
         _github_remote_address(owner, repo), interval, branch, state, None, None,
         _scrub(last_error, 200), actor, now, actor, now),
    )


def _mark_pull_error(con: sqlite3.Connection, slug: str, code: str, actor: str) -> None:
    con.execute(
        "update integration_pull_mirrors set state='error', last_sync_at=?, last_sync_code=?, "
        "last_sync_msg=?, updated_at=?, updated_by=? where project_slug=?",
        (_now(), 0, _scrub(code, 120), _now(), actor, slug),
    )


def _ensure_pull_mirror(con: sqlite3.Connection, slug: str, source: dict[str, Any],
                        owner: str, repo: str, repo_id: Any, private: bool,
                        interval: str, branch: str, service_token: str,
                        actor: str) -> tuple[dict[str, Any], str]:
    """Vincula pull mirror existente do mesmo GitHub ou cria um novo via ``/repos/migrate``."""
    client = _v1()._forgejo_client()
    previous = _load_pull(con, slug)
    if previous is not None:
        same_origin = (
            str(_row_value(previous, "github_owner", "")).lower() == owner.lower()
            and str(_row_value(previous, "github_repo", "")).lower() == repo.lower()
        )
        if not same_origin and str(_row_value(previous, "state", "")) != "disabled":
            raise IntegrationError(
                "destination_change_requires_disable",
                "Trocar o repositório de origem exige desabilitar a integração atual primeiro.",
                409,
            )
        if same_origin:
            try:
                info = _forgejo_repo_info(
                    client,
                    str(_row_value(previous, "forgejo_owner", "")),
                    str(_row_value(previous, "forgejo_repo", "")),
                )
                if info.get("mirror") and _repo_matches_origin(info, owner, repo):
                    return info, "reused"
            except IntegrationError:
                pass

    if source.get("linked"):
        info = _forgejo_repo_info(client, source["owner"], source["repo"])
        if info.get("mirror") and _repo_matches_origin(info, owner, repo):
            return info, "linked"

    found = _find_pull_mirror(client, owner, repo)
    if found is not None:
        return found, "linked"

    work_owner = str(source.get("owner") or "").strip() or mirror_owner_default()
    if not work_owner:
        raise IntegrationError(
            "mirror_owner_required",
            "Defina o proprietário Forgejo da cópia de trabalho (vincule um repositório ao "
            "projeto ou configure CLOUDIF_INTEGRATIONS_MIRROR_OWNER).",
            409,
        )
    name, existing = _choose_work_name(client, work_owner, repo, owner, repo)
    if existing is not None:
        return existing, "linked"
    info = _create_pull_mirror(
        client, work_owner, name, owner=owner, repo=repo, interval=interval,
        service_token=service_token,
        description=f"CloudIFF build copy (pull mirror) of {owner}/{repo}",
    )
    return info, "created"


# ---------------------------------------------------------------------------
# Destino: new (push) e existing (pull/origem)
# ---------------------------------------------------------------------------
def _destination_change_guard(con: sqlite3.Connection, slug: str, *, mode: str,
                              direction: str, owner: str, repo: str) -> None:
    existing = _load_destination(con, slug)
    if existing is None:
        return
    # L1: depois de disable a linha permanece com state='disabled'; trocar de repositório/
    # direção nesse estado é permitido (o texto do 409 manda desabilitar primeiro).
    if str(_row_value(existing, "state", "") or "").strip().lower() == "disabled":
        return
    same_repo = (
        str(_row_value(existing, "owner", "")).lower() == owner.lower()
        and str(_row_value(existing, "repo", "")).lower() == repo.lower()
    )
    current_direction = str(_row_value(existing, "direction", "github_destination")
                            or "github_destination")
    if not same_repo or current_direction != direction:
        raise IntegrationError(
            "destination_change_requires_disable",
            "Trocar o repositório ou a direção da integração exige desabilitar a atual primeiro.",
            409,
            {"currentDirection": current_direction},
        )


def _create_push_mirror(con: sqlite3.Connection, slug: str, source: dict[str, Any],
                        source_info: dict[str, Any], owner: str, repo: str,
                        branches: str, interval: str, sync_on_commit: bool,
                        service_token: str, actor: str) -> str:
    """Cria/atualiza o push mirror Forgejo→GitHub gravando a linha compatível da v1.

    A v2 **não** delega a criação a ``save_github_mirror`` para manter uma única linha de
    segredo de espelho (``integration_mirror_secrets``); a linha ``integration_mirrors`` é
    gravada no formato da v1 e ``sync``/``disable`` continuam delegados à v1.
    """
    _forgejo_source_check(source)
    if _v1()._same_repo(owner, repo, source.get("owner", ""), source.get("repo", "")):
        raise IntegrationError(
            "destination_equals_source",
            "O destino não pode ser o mesmo repositório da origem (cria laço pull/push).",
            409,
        )
    existing = _v1()._load_mirror(con, slug)
    config = _json_loads(_row_value(existing, "config_json", "{}"), {}) if existing else {}
    if not isinstance(config, dict):
        config = {}
    current = config.get("destination") if isinstance(config.get("destination"), dict) else {}
    if existing is not None and str(_row_value(existing, "state", "")) != "disabled" and (
        str(current.get("owner") or "").lower() != owner.lower()
        or str(current.get("repo") or "").lower() != repo.lower()
    ):
        raise IntegrationError(
            "destination_change_requires_disable",
            "Trocar o repositório de destino exige desabilitar a integração atual primeiro.",
            409,
        )
    remote_name = str(config.get("remoteName") or "") if existing else ""
    remote_address = _github_remote_address(owner, repo)
    new_config = {
        "destination": {"owner": owner, "repo": repo},
        "branches": branches,
        "interval": interval,
        "syncOnCommit": bool(sync_on_commit),
        "remoteAddress": remote_address,
        "remoteUsername": str(_v1().github_username() or "x-access-token"),
        "remoteName": remote_name,
        "destinationExists": None,
        "source": {
            "forgejoRepo": source.get("forgejoRepo", ""),
            "owner": source.get("owner", ""),
            "repo": source.get("repo", ""),
            "repoId": source_info.get("id"),
            "pullMirror": bool(source_info.get("mirror")),
        },
        "direction": "github_destination",
    }
    revision = int(_row_value(existing, "revision", 0) or 0) + 1 if existing else 1
    now = _now()
    with _transaction(con):
        if existing is None:
            con.execute(
                "insert into integration_mirrors(project_slug, integration, state, config_json, "
                "secret_id, last_sync_at, last_sync_code, last_sync_msg, revision, created_by, "
                "created_at, updated_by, updated_at) values(?,?,?,?,?,?,?,?,?,?,?,?,?)",
                (slug, PORTAL_INTEGRATION, "pending", _json_dumps(new_config), None, None,
                 None, "", revision, actor, now, actor, now),
            )
        else:
            con.execute(
                "update integration_mirrors set state='pending', config_json=?, secret_id=NULL, "
                "last_sync_msg='', revision=?, updated_by=?, updated_at=? "
                "where project_slug=? and integration=?",
                (_json_dumps(new_config), revision, actor, now, slug, PORTAL_INTEGRATION),
            )
    client = _v1()._forgejo_client()
    try:
        if remote_name:
            try:
                client.delete_push_mirror(source["owner"], source["repo"], remote_name)
            except IntegrationError as exc:
                if exc.code != "forgejo_not_found":
                    raise
        created = client.create_push_mirror(
            source["owner"], source["repo"], remote_address=remote_address,
            remote_username=str(_v1().github_username() or "x-access-token"),
            remote_password=service_token, interval=interval,
            sync_on_commit=bool(sync_on_commit), branch_filter=branches,
        )
        remote_name = str(created.get("remoteName") or remote_name or "")
        if not remote_name:
            mirrors = client.list_push_mirrors(source["owner"], source["repo"])
            match = _v1()._match_push_mirror(
                mirrors, remote_name="", remote_address=remote_address
            )
            remote_name = str((match or {}).get("remoteName") or "")
        new_config["remoteName"] = remote_name
    except IntegrationError as exc:
        with _transaction(con):
            con.execute(
                "update integration_mirrors set state='error', last_sync_at=?, last_sync_code=?, "
                "last_sync_msg=?, config_json=?, updated_by=?, updated_at=? "
                "where project_slug=? and integration=?",
                (now, int(exc.status), exc.code, _json_dumps(new_config), actor, _now(),
                 slug, PORTAL_INTEGRATION),
            )
        raise
    with _transaction(con):
        con.execute(
            "update integration_mirrors set state='active', config_json=?, last_sync_at=NULL, "
            "last_sync_code=NULL, last_sync_msg='', revision=?, updated_by=?, updated_at=? "
            "where project_slug=? and integration=?",
            (_json_dumps(new_config), revision, actor, _now(), slug, PORTAL_INTEGRATION),
        )
    return remote_name


def _destination_common_checks(con: sqlite3.Connection, slug: str, client: Any,
                               owner: str, repo: str, *, mode: str, private_pref: bool,
                               acknowledge_public: bool) -> tuple[dict[str, Any], bool]:
    """Devolve ``(repo_info, existe)``; não cria nada aqui."""
    try:
        info = _call_github(lambda: client.get_repo(owner, repo))
        exists = True
    except IntegrationError as exc:
        if exc.code != "github_not_found":
            raise
        info, exists = {}, False
    if mode == "new" and exists:
        existing = _load_destination(con, slug)
        resume = (
            existing is not None
            and bool(_row_value(existing, "created_repo", 0))
            and str(_row_value(existing, "state", "")) in {"draft", "error"}
            and str(_row_value(existing, "owner", "")).lower() == owner.lower()
            and str(_row_value(existing, "repo", "")).lower() == repo.lower()
        )
        if not resume:
            raise IntegrationError(
                "github_repo_already_exists",
                "Esse repositório já existe no GitHub; use mode='existing' para selecioná-lo.",
                409,
                {"owner": owner, "repo": repo},
            )
    if mode == "existing" and not exists:
        raise IntegrationError("github_not_found", "O repositório não existe no GitHub.", 404)
    if exists:
        if info.get("archived"):
            raise IntegrationError(
                "github_repo_archived", "O repositório está arquivado.", 409
            )
        perms = info.get("permissions") if isinstance(info.get("permissions"), dict) else {}
        if not perms.get("pull", True):
            raise IntegrationError(
                "github_repo_not_readable",
                "O token da sessão não tem permissão de leitura nesse repositório.",
                403,
            )
    public = bool(exists and not info.get("private"))
    if mode == "new":
        public = not private_pref
    if public and not acknowledge_public:
        raise IntegrationError(
            "public_repo_requires_acknowledge",
            "O repositório será público; confirme acknowledgePublic:true no servidor para "
            "prosseguir (a visibilidade não é decidida pela UI).",
            409,
            {"visibility": "public", "mode": mode},
        )
    return info, exists


def _create_github_repo(client: Any, owner: str, repo: str, *, private: bool,
                        description: str, login: str) -> dict[str, Any]:
    if str(owner).lower() != str(login or "").strip().lower():
        try:
            _call_github(lambda: client.get_org(owner))
        except IntegrationError as exc:
            if exc.code in {"github_not_found", "github_forbidden"}:
                raise IntegrationError(
                    "github_org_not_accessible",
                    "O token da sessão não tem acesso a essa organização.",
                    403,
                    {"owner": owner},
                ) from None
            raise
    created = _call_github(lambda: client.create_repo(
        owner, repo, private=private, description=description, auto_init=False
    ))
    created["created"] = True
    return created


def set_destination(con: sqlite3.Connection, slug: str, payload: dict[str, Any],
                    access: dict[str, Any], actor: str) -> tuple[int, dict[str, Any]]:
    """Define a direção: ``existing`` = GitHub origem/pull; ``new`` = GitHub destino/push."""
    _require_manage(access)
    mode = str(payload.get("mode") or "").strip().lower()
    if mode not in {"new", "existing"}:
        raise IntegrationError(
            "invalid_destination_mode", "Informe mode='new' ou mode='existing'.", 400
        )
    direction = _validate_direction(mode, payload.get("direction"))
    owner, repo = parse_destination(payload)
    _org_allowed(owner)
    acknowledge_public = _as_bool(
        payload.get("acknowledgePublic") or payload.get("acknowledge_public")
    )
    private_pref = _as_bool(payload.get("private"), True)
    branch_key = next(
        (key for key in ("branchFilter", "branches", "branch_filter") if key in payload), None
    )

    # Filtro de branches: obrigatório **somente** no push (pull mirror espelha tudo).
    if mode == "new":
        branches = _v1().validate_branches(
            payload.get(branch_key) if branch_key else DEFAULT_BRANCH_FILTER
        )
        interval = _push_interval(payload.get("interval") or DEFAULT_INTERVAL)
        sync_on_commit = _as_bool(payload.get("syncOnCommit"), True)
    else:
        branches = ""
        previous_pull = _load_pull(con, slug)
        raw_interval = payload.get("interval")
        if (
            raw_interval in (None, "")
            and previous_pull is not None
            and str(_row_value(previous_pull, "state", "")) != "disabled"
            and str(_row_value(previous_pull, "interval", "") or "").strip()
        ):
            interval = str(_row_value(previous_pull, "interval", "") or "")
        else:
            interval = _pull_interval(raw_interval or DEFAULT_INTERVAL)
        sync_on_commit = False

    source = _v1().read_source_repository(con, slug)
    forgejo_source_info: dict[str, Any] = {}
    if direction == "github_destination":
        forgejo_source_info = _forgejo_source_check(source)
        if _v1()._same_repo(owner, repo, source.get("owner", ""), source.get("repo", "")):
            raise IntegrationError(
                "destination_equals_source",
                "O destino não pode ser o mesmo repositório da origem (cria laço pull/push).",
                409,
            )

    # Troca de repositório/direção é recusada antes de qualquer checagem de existência:
    # assim o usuário vê "desabilite primeiro", não "repo já existe".
    _destination_change_guard(con, slug, mode=mode, direction=direction,
                              owner=owner, repo=repo)

    existing_destination = _load_destination(con, slug)
    if (
        existing_destination is not None
        and direction == "github_origin"
        and str(_row_value(existing_destination, "state", "")) == "active"
    ):
        pull = _load_pull(con, slug)
        if pull is not None and str(_row_value(pull, "interval", "") or "") != interval:
            raise IntegrationError(
                "mirror_settings_change_requires_recreate",
                "O Forgejo não altera o intervalo de um pull mirror existente; desabilite a "
                "integração e configure novamente para aplicar o novo intervalo.",
                409,
            )
        provided = _payload_service_token(payload)
        if provided:
            validate_service_token(provided)
            secret = _load_mirror_secret(con, slug)
            if secret is None:
                raise IntegrationError(
                    "mirror_credential_rotation_requires_recreate",
                    "Não há credencial local para comparar; desabilite a integração e "
                    "configure novamente para trocar a credencial do pull mirror.",
                    409,
                )
            current = _v1().decrypt_secret(
                _row_value(secret, "ciphertext"), _row_value(secret, "nonce"),
                _row_value(secret, "key_id"),
            )
            if not hmac.compare_digest(str(current), provided):
                raise IntegrationError(
                    "mirror_credential_rotation_requires_recreate",
                    "O Forgejo não expõe rotação da credencial do pull mirror; desabilite a "
                    "integração e configure novamente para aplicar o novo token.",
                    409,
                )

    token, connection = _connection_token(con, slug, actor)
    client = _github_client(token)
    login = str(_row_value(connection, "github_login", "") or actor)

    repo_info, exists = _destination_common_checks(
        con, slug, client, owner, repo, mode=mode, private_pref=private_pref,
        acknowledge_public=acknowledge_public,
    )

    if direction == "github_origin":
        _push_mirror_conflict(con, slug, source, owner, repo)
    else:
        public = not private_pref
        if public and forgejo_source_info.get("private"):
            raise IntegrationError(
                "destination_must_be_private",
                "A origem no Forgejo é privada; o destino no GitHub não pode ser público.",
                409,
                {"visibility": "public"},
            )

    # Credencial de serviço: separada do OAuth e obrigatória antes de qualquer efeito.
    service_token, token_source = _resolve_service_token(con, slug, payload, actor)

    existing_destination = _load_destination(con, slug)
    resume_created = bool(
        existing_destination is not None
        and bool(_row_value(existing_destination, "created_repo", 0))
        and str(_row_value(existing_destination, "state", "")) in {"draft", "error"}
        and str(_row_value(existing_destination, "owner", "")).lower() == owner.lower()
        and str(_row_value(existing_destination, "repo", "")).lower() == repo.lower()
    )

    # Intenção antes do efeito externo (V2-M13), sempre com estado "draft".
    with _transaction(con):
        _save_destination_row(
            con, slug, mode=mode, direction=direction, owner=owner, repo=repo,
            private=bool(repo_info.get("private", private_pref)) if exists else private_pref,
            state="draft", github_repo_id=repo_info.get("id"),
            github_full_name=str(repo_info.get("fullName") or f"{owner}/{repo}"),
            acknowledged_public=acknowledge_public,
            created_repo=bool(_row_value(existing_destination, "created_repo", 0)) if resume_created else False,
            actor=actor,
        )
        _audit(con, slug=slug, action="destination", outcome="intent", actor=actor, detail={
            "phase": "intent", "provider": "github", "destination": f"{owner}/{repo}",
            "mode": mode, "direction": direction, "owner": owner, "repo": repo,
            "private": bool(private_pref), "acknowledgedPublic": acknowledge_public,
            "credentialSource": token_source, "branches": branches, "interval": interval,
        })

    created_repo = False
    try:
        if mode == "new":
            if not exists or not resume_created:
                created = _create_github_repo(
                    client, owner, repo, private=private_pref,
                    description=str(payload.get("description") or "")[:200], login=login,
                )
                created_repo = True
                repo_info = created
                # Marca o repo criado ANTES do espelho: retentativa vira "resume".
                with _transaction(con):
                    con.execute(
                        "update integration_destinations set created_repo=1, github_repo_id=?, "
                        "github_full_name=?, updated_at=? where project_slug=? and provider='github'",
                        (repo_info.get("id"), str(repo_info.get("fullName") or f"{owner}/{repo}"),
                         _now(), slug),
                    )
            repo_id = repo_info.get("id")
            _create_push_mirror(
                con, slug, source, forgejo_source_info, owner, repo, branches, interval,
                sync_on_commit, service_token, actor,
            )
            work_repo = ""
        else:
            repo_id = repo_info.get("id")
            work, action = _ensure_pull_mirror(
                con, slug, source, owner, repo, repo_id,
                bool(repo_info.get("private", True)), interval,
                str(repo_info.get("defaultBranch") or ""), service_token, actor,
            )
            work_repo = str(work.get("fullName") or "")
            _save_pull_row(
                con, slug, info=work, owner=owner, repo=repo, repo_id=repo_id,
                private=bool(repo_info.get("private", True)), interval=interval,
                branch=str(repo_info.get("defaultBranch") or ""), state="active",
                actor=actor,
            )
            if action == "created":
                _audit(con, slug=slug, action="mirror_migrate", outcome="ok", actor=actor,
                       detail={"provider": "forgejo", "direction": direction,
                               "forgejoRepo": work_repo, "githubRepo": f"{owner}/{repo}",
                               "interval": interval, "code": action})
            elif action == "linked":
                _audit(con, slug=slug, action="mirror_link", outcome="ok", actor=actor,
                       detail={"provider": "forgejo", "direction": direction,
                               "forgejoRepo": work_repo, "githubRepo": f"{owner}/{repo}",
                               "code": action})

        with _transaction(con):
            _save_destination_row(
                con, slug, mode=mode, direction=direction, owner=owner, repo=repo,
                private=bool(repo_info.get("private", private_pref)),
                state="active", github_repo_id=repo_id,
                github_full_name=str(repo_info.get("fullName") or f"{owner}/{repo}"),
                acknowledged_public=acknowledge_public,
                created_repo=created_repo or resume_created, work_repo=work_repo,
                mirror_state="active",
                webhooks_state="pending" if auto_webhooks() else "disabled",
                actor=actor,
            )
            _audit(con, slug=slug, action="destination", outcome="ok", actor=actor, detail={
                "phase": "result", "provider": "github", "destination": f"{owner}/{repo}",
                "mode": mode, "direction": direction, "owner": owner, "repo": repo,
                "workRepo": work_repo, "createdRepo": created_repo or resume_created,
                "branches": branches, "interval": interval,
                "syncOnCommit": sync_on_commit, "visibility": (
                    "public" if (mode == "new" and not private_pref)
                    or (mode == "existing" and not bool(repo_info.get("private", True)))
                    else "private"
                ),
            })
    except IntegrationError as exc:
        _mark_destination_error(con, slug, exc.code, actor=actor)
        _audit(con, slug=slug, action="destination", outcome="error", actor=actor, detail={
            "phase": "result", "provider": "github", "destination": f"{owner}/{repo}",
            "mode": mode, "direction": direction, "code": exc.code,
            "createdRepo": created_repo,
        })
        raise

    webhooks_summary: dict[str, Any] = {}
    if auto_webhooks():
        work_info = {}
        if direction == "github_origin":
            pull = _load_pull(con, slug)
            work_info = {
                "owner": str(_row_value(pull, "forgejo_owner", "") or ""),
                "repo": str(_row_value(pull, "forgejo_repo", "") or ""),
                "fullName": f"{_row_value(pull, 'forgejo_owner', '')}/{_row_value(pull, 'forgejo_repo', '')}",
            }
        webhooks_summary = _ensure_webhooks(
            con, slug, access, actor, direction=direction, destination=(owner, repo),
            source=source, work=work_info, provider="both",
        )
    body = _state(con, slug, access, actor, with_repos=False)
    body["operation"] = "destination"
    body["createdRepo"] = created_repo or resume_created
    body["webhooksSetup"] = webhooks_summary
    _log("destination", slug=slug, actor=actor, outcome="ok", code="active", status=200,
         provider="github")
    return 200, sanitize_tree(body)


def mirror_credential_operation(con: sqlite3.Connection, slug: str, payload: dict[str, Any],
                                access: dict[str, Any], actor: str) -> tuple[int, dict[str, Any]]:
    """Grava/rotaciona o PAT de serviço **antes** do destino (write-only, cifrado)."""
    _require_manage(access)
    token = ""
    for key in ("serviceToken", "service_token", "mirrorToken", "mirror_token"):
        if payload.get(key) not in (None, ""):
            token = str(payload[key])
            break
    if not token:
        raise IntegrationError(
            "mirror_credential_required",
            "Informe o PAT/token de serviço no corpo (campo write-only ``serviceToken``).",
            400,
        )
    validate_service_token(token)
    destination = _load_destination(con, slug)
    if destination is not None and str(_row_value(destination, "state", "")) == "active":
        raise IntegrationError(
            "mirror_credential_rotation_requires_recreate",
            "A credencial do espelho já está aplicada no Forgejo; para trocá-la, desabilite a "
            "integração e configure novamente (o Forgejo não expõe rotação de credencial do "
            "pull mirror).",
            409,
        )
    with _transaction(con):
        _store_mirror_secret(con, slug, token, actor)
        _audit(con, slug=slug, action="mirror_credential", outcome="ok", actor=actor,
               detail={"provider": "forgejo", "credentialSource": "service_token",
                       "tokenKind": "pat"})
    body = _state(con, slug, access, actor, with_repos=False)
    body["operation"] = "mirror-credential"
    body["mirrorCredential"] = _mirror_secret_view(con, slug)
    _log("mirror_credential", slug=slug, actor=actor, outcome="ok", code="stored", status=200,
         provider="github")
    return 200, sanitize_tree(body)


# ---------------------------------------------------------------------------
# Sync / disable
# ---------------------------------------------------------------------------
_PULL_SYNC_STARTED: dict[str, float] = {}
_PULL_SYNC_LOCK = threading.Lock()


def _pull_sync_dedupe(slug: str) -> bool:
    window = _env_float("CLOUDIF_INTEGRATIONS_SYNC_DEDUPE", 60.0)
    now = time.time()
    with _PULL_SYNC_LOCK:
        started = _PULL_SYNC_STARTED.get(slug) or 0.0
        if started and (now - started) < window:
            return True
        _PULL_SYNC_STARTED[slug] = now
        return False


def _pull_sync_clear(slug: str) -> None:
    """Falha não pode suprimir a retentativa do usuário por causa do dedupe."""
    with _PULL_SYNC_LOCK:
        _PULL_SYNC_STARTED.pop(slug, None)


def _sync_pull(con: sqlite3.Connection, slug: str, actor: str) -> dict[str, Any]:
    row = _load_pull(con, slug)
    if row is None:
        raise IntegrationError("integration_not_found", "Este projeto não tem integração configurada.", 404)
    if str(_row_value(row, "state", "")) == "disabled":
        raise IntegrationError(
            "integration_disabled",
            "A integração está desabilitada; habilite o espelho antes de sincronizar.",
            409,
        )
    if _pull_sync_dedupe(slug):
        return {"deduplicated": True}
    work_owner = str(_row_value(row, "forgejo_owner", "") or "")
    work_repo = str(_row_value(row, "forgejo_repo", "") or "")
    now = _now()
    with _transaction(con):
        con.execute(
            "update integration_pull_mirrors set state='pending', last_sync_at=?, updated_at=?, "
            "updated_by=? where project_slug=?",
            (now, now, actor, slug),
        )
    client = _v1()._forgejo_client()
    try:
        _forgejo_request(client, "POST",
                         f"/repos/{_forgejo_quote(work_owner)}/{_forgejo_quote(work_repo)}/mirror-sync",
                         expect=(200, 204))
        info = _forgejo_repo_info(client, work_owner, work_repo)
        if not info.get("mirror"):
            raise IntegrationError(
                "mirror_not_a_pull_mirror",
                "A cópia de trabalho no Forgejo não está mais configurada como pull mirror.",
                409,
            )
    except IntegrationError as exc:
        _pull_sync_clear(slug)
        with _transaction(con):
            _mark_pull_error(con, slug, exc.code, actor)
            con.execute(
                "update integration_destinations set mirror_state='error', last_error=?, "
                "updated_at=?, updated_by=? where project_slug=? and provider='github'",
                (_scrub(exc.code, 120), _now(), actor, slug),
            )
        _audit(con, slug=slug, action="sync", outcome="error", actor=actor,
               detail={"provider": "forgejo", "code": exc.code, "httpCode": int(exc.status)})
        raise
    with _transaction(con):
        con.execute(
            "update integration_pull_mirrors set state='active', last_sync_at=?, "
            "last_sync_code=200, last_sync_msg='', updated_at=?, updated_by=? "
            "where project_slug=?",
            (now, _now(), actor, slug),
        )
        con.execute(
            "update integration_destinations set mirror_state='active', last_error='', "
            "updated_at=?, updated_by=? where project_slug=? and provider='github'",
            (_now(), actor, slug),
        )
    return {
        "deduplicated": False,
        "remote": {
            "mirror": True,
            "mirrorInterval": info.get("mirrorInterval", ""),
            "mirrorUpdated": info.get("mirrorUpdated", ""),
            "originalUrl": "https://" + _github_host() + "/" + str(_row_value(row, "github_owner", ""))
            + "/" + str(_row_value(row, "github_repo", "")),
        },
    }


def sync_mirror(con: sqlite3.Connection, slug: str, payload: dict[str, Any],
                access: dict[str, Any], actor: str) -> tuple[int, dict[str, Any]]:
    _require_manage(access)
    destination = _load_destination(con, slug)
    direction = str(_row_value(destination, "direction", "github_destination")
                    or "github_destination")
    deduplicated = False
    if direction == "github_origin" and destination is not None:
        result = _sync_pull(con, slug, actor)
        deduplicated = bool(result.get("deduplicated"))
    else:
        v1_body = _v1().sync_github_mirror(con, slug, {}, access, actor)
        deduplicated = bool(v1_body.get("deduplicated")) if isinstance(v1_body, dict) else False
    body = _state(con, slug, access, actor, with_repos=False)
    body["operation"] = "sync"
    body["queued"] = True
    body["deduplicated"] = deduplicated
    _log("sync", slug=slug, actor=actor, outcome="ok",
         code="deduplicated" if deduplicated else "queued", status=200, provider="github")
    return 200, sanitize_tree(body)


def disable_integration(con: sqlite3.Connection, slug: str, payload: dict[str, Any],
                        access: dict[str, Any], actor: str) -> tuple[int, dict[str, Any]]:
    _require_manage(access)
    destination = _load_destination(con, slug)
    v1_mirror = _v1()._load_mirror(con, slug)
    if destination is None and v1_mirror is None:
        raise IntegrationError("integration_not_found", "Este projeto não tem integração configurada.", 404)
    direction = str(_row_value(destination, "direction", "github_destination")
                    or "github_destination")
    owner = str(_row_value(destination, "owner", "") or "")
    repo = str(_row_value(destination, "repo", "") or "")
    if not owner or not repo:
        config = _json_loads(_row_value(v1_mirror, "config_json", "{}"), {}) if v1_mirror else {}
        current = config.get("destination") if isinstance(config, dict) else {}
        owner = str((current or {}).get("owner") or "")
        repo = str((current or {}).get("repo") or "")
    confirm = str(payload.get("confirm") or "").strip()
    if not repo or confirm != repo:
        raise IntegrationError(
            "confirm_mismatch",
            "Para desabilitar, digite exatamente o nome do repositório principal.",
            400,
        )
    # Webhook do GitHub é removido antes de perder a credencial; falha não bloqueia o disable.
    if owner and repo:
        try:
            token, _connection = _connection_token(con, slug, actor)
            remote = _load_endpoint(con, slug, "github")
            remote_id = str(_row_value(remote, "remote_id", "") or "")
            if remote_id:
                _call_github(lambda: _github_client(token).delete_webhook(owner, repo, remote_id))
        except IntegrationError as exc:
            _log("disable", slug=slug, actor=actor, outcome="warn", code=exc.code, status=0,
                 provider="github")
    pull = _load_pull(con, slug)
    if direction == "github_destination" and v1_mirror is not None:
        _v1().disable_github_mirror(
            con, slug,
            {"confirm": payload.get("confirm"), "reason": payload.get("reason")},
            access, actor,
        )
    with _transaction(con):
        if pull is not None:
            con.execute(
                "update integration_pull_mirrors set state='disabled', updated_at=?, "
                "updated_by=? where project_slug=?",
                (_now(), actor, slug),
            )
        con.execute(
            "update integration_destinations set state='disabled', mirror_state='disabled', "
            "webhooks_state='disabled', updated_at=?, updated_by=? "
            "where project_slug=? and provider='github'",
            (_now(), actor, slug),
        )
        for provider in PROVIDERS:
            endpoint = _load_endpoint(con, slug, provider)
            if endpoint is None:
                continue
            secret_id = str(_row_value(endpoint, "secret_id", "") or "")
            con.execute(
                "update integration_webhook_endpoints set state='disabled', active=0, "
                "secret_id=NULL, updated_at=? where project_slug=? and provider=?",
                (_now(), slug, provider),
            )
            if secret_id:
                con.execute("delete from integration_secrets where secret_id=?", (secret_id,))
        mirror_secret = _load_mirror_secret(con, slug)
        if mirror_secret is not None:
            con.execute("delete from integration_mirror_secrets where project_slug=?", (slug,))
        _audit(con, slug=slug, action="disable", outcome="ok", actor=actor,
               detail={"destination": f"{owner}/{repo}", "provider": "github",
                       "direction": direction})
    _invalidate_secret_cache()
    body = _state(con, slug, access, actor, with_repos=False)
    body["operation"] = "disable"
    _log("disable", slug=slug, actor=actor, outcome="ok", code="disabled", status=200,
         provider="github")
    return 200, sanitize_tree(body)


# ---------------------------------------------------------------------------
# Webhooks automáticos (direção decide quais lados) e reconciliação
# ---------------------------------------------------------------------------
_SECRET_CACHE: dict[tuple[str, str], tuple[float, str]] = {}
_SECRET_CACHE_LOCK = threading.Lock()


def _invalidate_secret_cache() -> None:
    with _SECRET_CACHE_LOCK:
        _SECRET_CACHE.clear()


def _decrypt_secret_cached(con: sqlite3.Connection, secret_id: Any) -> str:
    key = (str(_db_key(con)), str(secret_id or ""))
    ttl = secret_cache_ttl()
    now = time.monotonic()
    if ttl > 0:
        with _SECRET_CACHE_LOCK:
            cached = _SECRET_CACHE.get(key)
            if cached and cached[0] > now:
                return cached[1]
    value = _decrypt_secret(con, secret_id)
    if ttl > 0:
        with _SECRET_CACHE_LOCK:
            _SECRET_CACHE[key] = (now + ttl, value)
    return value


def _store_endpoint_secret(con: sqlite3.Connection, slug: str, actor: str,
                           previous_id: str | None) -> tuple[str, str]:
    """Gera/rotaciona o segredo do receptor e devolve ``(secret_id, plaintext)``."""
    plaintext = secrets.token_hex(24)
    _v1().validate_hook_secret(plaintext)
    sealed = _v1().encrypt_secret(plaintext)
    secret_id = _v1()._store_secret(
        con, slug=slug, purpose=_v1().PURPOSE_HOOK, sealed=sealed, actor=actor,
        previous_id=previous_id or None,
    )
    _invalidate_secret_cache()
    return secret_id, plaintext


def _forgejo_hook_events(events: list[str] | None = None) -> list[str]:
    wanted = [str(event) for event in (events or FORGEJO_DEFAULT_EVENTS)]
    valid = set(_v1().VALID_HOOK_EVENTS)
    return [event for event in wanted if event in valid] or list(FORGEJO_DEFAULT_EVENTS)


def _not_configured_summary(provider: str, slug: str, direction: str,
                            events: list[str]) -> dict[str, Any]:
    return {
        "provider": provider,
        "state": "pending",
        "remoteId": "",
        "url": webhook_url(provider, slug),
        "events": events,
        "actions": [],
        "error": {
            "code": "receiver_not_configured",
            "message": "O receptor público de webhooks não está configurado "
                       f"({HOOKS_BASE_ENV}); o hook não foi criado para não apontar para uma "
                       "rota autenticada.",
        },
        "direction": direction,
        "receiverConfigured": False,
    }


def _mark_endpoint_pending(con: sqlite3.Connection, slug: str, provider: str, url: str,
                           events: list[str], actor: str) -> None:
    endpoint = _load_endpoint(con, slug, provider)
    now = _now()
    with _transaction(con):
        if endpoint is None:
            con.execute(
                "insert into integration_webhook_endpoints(project_slug, provider, remote_id, "
                "url, events_json, secret_id, active, state, last_error, created_at, updated_at) "
                "values(?,?,?,?,?,NULL,0,'pending',?,?,?)",
                (slug, provider, "", url, _json_dumps(events), "receiver_not_configured",
                 now, now),
            )
        _audit(con, slug=slug, action="webhook_auto", outcome="pending", actor="system",
               detail={"phase": "result", "provider": provider,
                       "code": "receiver_not_configured", "receiverConfigured": False})


def _ensure_forgejo_hook(con: sqlite3.Connection, slug: str, source: dict[str, Any],
                         actor: str, *, reconcile: bool) -> dict[str, Any]:
    endpoint = _load_endpoint(con, slug, "forgejo")
    previous_secret = str(_row_value(endpoint, "secret_id", "") or "") if endpoint else ""
    url = str(_row_value(endpoint, "url", "") or "") or webhook_url("forgejo", slug)
    events = _forgejo_hook_events(
        _json_loads(_row_value(endpoint, "events_json", "[]"), []) if endpoint else None
    )
    if not receiver_configured():
        _mark_endpoint_pending(con, slug, "forgejo", url, events, actor)
        return _not_configured_summary("forgejo", slug, "github_destination", events)
    actions: list[str] = []
    if not previous_secret or reconcile:
        secret_id, secret = _store_endpoint_secret(con, slug, actor, previous_secret or None)
    else:
        secret_id, secret = previous_secret, _decrypt_secret_cached(con, previous_secret)
    client = _v1()._forgejo_client()
    hooks = client.list_hooks(source["owner"], source["repo"])
    existing = None
    for hook in hooks:
        if str(hook.get("url") or "").strip().rstrip("/") == url.rstrip("/"):
            existing = hook
            break
    if existing is None:
        created = client.create_hook(
            source["owner"], source["repo"], url=url, events=events, secret=secret,
            branch_filter="",
        )
        remote_id = str(created.get("id") or "")
        actions.append("created")
    else:
        remote_id = str(existing.get("id") or "")
        drift = (
            [str(event) for event in existing.get("events") or []] != events
            or not bool(existing.get("active", True))
            or reconcile
        )
        if drift:
            client.edit_hook(
                source["owner"], source["repo"], int(remote_id), url=url, events=events,
                secret=secret, active=True,
            )
            actions.append("updated")
        else:
            actions.append("unchanged")
    now = _now()
    with _transaction(con):
        con.execute(
            "insert into integration_webhook_endpoints(project_slug, provider, remote_id, url, "
            "events_json, secret_id, active, state, last_error, created_at, updated_at) "
            "values(?,?,?,?,?,?,?,?,?,?,?) "
            "on conflict(project_slug, provider) do update set remote_id=excluded.remote_id, "
            "url=excluded.url, events_json=excluded.events_json, secret_id=excluded.secret_id, "
            "active=excluded.active, state=excluded.state, last_error='', "
            "updated_at=excluded.updated_at",
            (slug, "forgejo", remote_id, url, _json_dumps(events), secret_id, 1, "active", "",
             now, now),
        )
    return {
        "provider": "forgejo",
        "state": "active",
        "remoteId": remote_id,
        "url": url,
        "events": events,
        "actions": actions,
        "error": None,
        "direction": "github_destination",
        "receiverConfigured": True,
    }


def _ensure_github_hook(con: sqlite3.Connection, slug: str, owner: str, repo: str,
                        actor: str, *, reconcile: bool, direction: str) -> dict[str, Any]:
    endpoint = _load_endpoint(con, slug, "github")
    previous_secret = str(_row_value(endpoint, "secret_id", "") or "") if endpoint else ""
    url = str(_row_value(endpoint, "url", "") or "") or webhook_url("github", slug)
    events = list(GITHUB_ORIGIN_EVENTS if direction == "github_origin"
                  else GITHUB_DEFAULT_EVENTS)
    if not receiver_configured():
        _mark_endpoint_pending(con, slug, "github", url, events, actor)
        return _not_configured_summary("github", slug, direction, events)
    actions: list[str] = []
    if not previous_secret or reconcile:
        secret_id, secret = _store_endpoint_secret(con, slug, actor, previous_secret or None)
    else:
        secret_id, secret = previous_secret, _decrypt_secret_cached(con, previous_secret)
    token, _connection = _connection_token(con, slug, actor)
    client = _github_client(token)
    hooks = _call_github(lambda: client.list_webhooks(owner, repo))
    existing = None
    for hook in hooks:
        if str(hook.get("url") or "").strip().rstrip("/") == url.rstrip("/"):
            existing = hook
            break
    if existing is None:
        created = _call_github(lambda: client.create_webhook(
            owner, repo, url=url, secret=secret, events=events, active=True
        ))
        remote_id = str(created.get("id") or "")
        actions.append("created")
    else:
        remote_id = str(existing.get("id") or "")
        updated = _call_github(lambda: client.update_webhook(
            owner, repo, remote_id, url=url, secret=secret, events=events, active=True
        ))
        remote_id = str(updated.get("id") or remote_id)
        actions.append("updated")
    now = _now()
    with _transaction(con):
        con.execute(
            "insert into integration_webhook_endpoints(project_slug, provider, remote_id, url, "
            "events_json, secret_id, active, state, last_error, created_at, updated_at) "
            "values(?,?,?,?,?,?,?,?,?,?,?) "
            "on conflict(project_slug, provider) do update set remote_id=excluded.remote_id, "
            "url=excluded.url, events_json=excluded.events_json, secret_id=excluded.secret_id, "
            "active=excluded.active, state=excluded.state, last_error='', "
            "updated_at=excluded.updated_at",
            (slug, "github", remote_id, url, _json_dumps(events), secret_id, 1, "active", "",
             now, now),
        )
    return {
        "provider": "github",
        "state": "active",
        "remoteId": remote_id,
        "url": url,
        "events": events,
        "actions": actions,
        "error": None,
        "direction": direction,
        "receiverConfigured": True,
    }


def _mark_endpoint_error(con: sqlite3.Connection, slug: str, provider: str,
                         exc: IntegrationError, url: str) -> dict[str, Any]:
    now = _now()
    with _transaction(con):
        con.execute(
            "insert into integration_webhook_endpoints(project_slug, provider, remote_id, url, "
            "events_json, secret_id, active, state, last_error, created_at, updated_at) "
            "values(?,?,?,?,?,NULL,0,'error',?,?,?) "
            "on conflict(project_slug, provider) do update set state='error', "
            "last_error=excluded.last_error, updated_at=excluded.updated_at",
            (slug, provider, "", url, "[]", _scrub(exc.code, 60), now, now),
        )
        _audit(con, slug=slug, action="webhook_auto", outcome="error", actor="system",
               detail={"provider": provider, "code": exc.code})
    return {
        "provider": provider,
        "state": "error",
        "remoteId": "",
        "url": url,
        "events": [],
        "actions": [],
        "error": {"code": exc.code, "message": exc.message},
        "receiverConfigured": receiver_configured(),
    }


def _ensure_webhooks(con: sqlite3.Connection, slug: str, access: dict[str, Any], actor: str,
                     *, direction: str = "github_destination",
                     provider: str = "both", destination: tuple[str, str] | None = None,
                     source: dict[str, Any] | None = None,
                     work: dict[str, Any] | None = None,
                     reconcile: bool = False) -> dict[str, Any]:
    """Cria/atualiza webhooks conforme a direção; devolve resumo por provedor."""
    source = source or _v1().read_source_repository(con, slug)
    if destination is None:
        row = _load_destination(con, slug)
        destination = (
            str(_row_value(row, "owner", "") or ""), str(_row_value(row, "repo", "") or "")
        )
    owner, repo = destination
    summary: dict[str, Any] = {}
    for name in PROVIDERS:
        if provider not in ("both", name):
            continue
        if name == "forgejo":
            if direction != "github_destination":
                summary[name] = {
                    "provider": "forgejo", "state": "not_applicable", "remoteId": "",
                    "url": "", "events": [], "actions": [],
                    "error": None,
                    "reason": (
                        "direction_github_origin" if direction == "github_origin"
                        else "destination_missing"
                    ),
                    "receiverConfigured": receiver_configured(),
                }
                continue
            if not source.get("linked"):
                summary[name] = {
                    "provider": "forgejo", "state": "unavailable", "remoteId": "", "url": "",
                    "events": [], "actions": [],
                    "error": {"code": "source_repository_missing",
                              "message": "O projeto não tem repositório Forgejo vinculado."},
                    "receiverConfigured": receiver_configured(),
                }
                continue
            try:
                summary[name] = _ensure_forgejo_hook(con, slug, source, actor,
                                                     reconcile=reconcile)
            except IntegrationError as exc:
                summary[name] = _mark_endpoint_error(
                    con, slug, "forgejo", exc, webhook_url("forgejo", slug)
                )
            continue
        if not owner or not repo:
            summary[name] = {
                "provider": "github", "state": "unavailable", "remoteId": "", "url": "",
                "events": [], "actions": [],
                "error": {"code": "destination_missing",
                          "message": "Defina o repositório principal antes dos webhooks."},
                "receiverConfigured": receiver_configured(),
            }
            continue
        try:
            summary[name] = _ensure_github_hook(
                con, slug, owner, repo, actor, reconcile=reconcile, direction=direction
            )
        except IntegrationError as exc:
            summary[name] = _mark_endpoint_error(
                con, slug, "github", exc, webhook_url("github", slug)
            )
    states = [
        str(item.get("state")) for item in summary.values() if isinstance(item, dict)
    ]
    if not states:
        overall = "disabled"
    elif any(state == "error" for state in states):
        overall = "error"
    elif all(state in {"unavailable", "not_applicable"} for state in states):
        overall = "unavailable"
    elif any(state == "pending" for state in states):
        overall = "pending"
    else:
        overall = "active"
    with _transaction(con):
        con.execute(
            "update integration_destinations set webhooks_state=?, updated_at=? "
            "where project_slug=? and provider='github'",
            (overall, _now(), slug),
        )
    return summary


def _endpoint_view(con: sqlite3.Connection, slug: str, provider: str,
                   *, destination: tuple[str, str], source: dict[str, Any],
                   work: dict[str, Any], direction: str) -> dict[str, Any]:
    endpoint = _load_endpoint(con, slug, provider)
    events = _json_loads(_row_value(endpoint, "events_json", "[]"), []) if endpoint else []
    if not isinstance(events, list):
        events = []
    url = str(_row_value(endpoint, "url", "") or "") or webhook_url(provider, slug)
    secret_id = str(_row_value(endpoint, "secret_id", "") or "") if endpoint else ""
    state = str(_row_value(endpoint, "state", "pending") or "pending") if endpoint else "pending"
    last_at = str(_row_value(endpoint, "last_delivery_at", "") or "") if endpoint else ""
    last_code = _row_value(endpoint, "last_delivery_code", None) if endpoint else None
    last_id = str(_row_value(endpoint, "last_delivery_id", "") or "") if endpoint else ""
    owner, repo = destination
    links: dict[str, Any] = {"receiver": url, "settings": ""}
    if provider == "github":
        if owner and repo:
            try:
                links["settings"] = _gh().repo_hooks_url(owner, repo)
            except Exception:
                links["settings"] = ""
    else:
        target = work if direction == "github_origin" else source
        if target.get("owner") and target.get("repo"):
            try:
                base = str(_v1().forgejo_settings().get("baseUrl") or "")
                if base.endswith("/api/v1"):
                    base = base[: -len("/api/v1")]
                links["settings"] = (
                    f"{base}/{target.get('owner', '')}/{target.get('repo', '')}/settings/hooks"
                )
            except Exception:
                links["settings"] = ""
    if provider == "forgejo" and direction != "github_destination":
        state = "not_applicable"
        events = []
    label = "GitHub → Portal" if provider == "github" else "Forgejo → Portal"
    description = (
        "Avisa o Portal sobre push no repositório de origem no GitHub."
        if provider == "github" and direction == "github_origin"
        else "Avisa o Portal sobre eventos do repositório de destino no GitHub."
        if provider == "github"
        else "Avisa o Portal sobre push, branches e tags no repositório do Forgejo."
    )
    return {
        "provider": provider,
        "side": provider,
        "label": label,
        "description": description,
        "configured": endpoint is not None,
        "state": state,
        "active": bool(_row_value(endpoint, "active", 0)) if endpoint else False,
        "remoteId": str(_row_value(endpoint, "remote_id", "") or "") if endpoint else "",
        "url": url,
        "events": [str(event) for event in events],
        "hasSecret": _secret_present(con, secret_id),
        "signature": "hmac-sha256",
        "lastDelivery": (
            {"at": last_at, "httpCode": int(last_code) if last_code is not None else None,
             "deliveryId": last_id}
            if last_at else None
        ),
        "lastError": str(_row_value(endpoint, "last_error", "") or "") if endpoint else (
            "" if receiver_configured() else "receiver_not_configured"
        ),
        "error": (
            None
            if receiver_configured() or state == "active"
            else {
                "code": "receiver_not_configured",
                "message": "O receptor público de webhooks não está configurado "
                           f"({HOOKS_BASE_ENV}); o hook não foi criado para não apontar "
                           "para uma rota autenticada.",
            }
        ),
        "links": links,
        "direction": direction,
        "receiverConfigured": receiver_configured(),
    }


def _webhook_context(con: sqlite3.Connection, slug: str) -> tuple[str, dict[str, str]]:
    destination = _load_destination(con, slug)
    direction = (
        str(_row_value(destination, "direction", "github_destination") or "github_destination")
        if destination is not None else ""
    )
    source = _v1().read_source_repository(con, slug)
    pull = _load_pull(con, slug)
    work = (
        {
            "owner": str(_row_value(pull, "forgejo_owner", "") or ""),
            "repo": str(_row_value(pull, "forgejo_repo", "") or ""),
            "fullName": f"{_row_value(pull, 'forgejo_owner', '')}/{_row_value(pull, 'forgejo_repo', '')}",
        }
        if pull is not None and direction == "github_origin"
        else source
    )
    return direction, {"source": source, "work": work}


def webhooks_status(con: sqlite3.Connection, slug: str, access: dict[str, Any],
                    actor: str) -> dict[str, Any]:
    direction, context = _webhook_context(con, slug)
    source = context["source"]
    work = context["work"]
    destination_row = _load_destination(con, slug)
    destination = (
        str(_row_value(destination_row, "owner", "") or ""),
        str(_row_value(destination_row, "repo", "") or ""),
    )
    status: dict[str, Any] = {
        provider: _endpoint_view(
            con, slug, provider, destination=destination, source=source,
            work=work, direction=direction,
        )
        for provider in PROVIDERS
    }
    status["reconcileRequired"] = any(
        item.get("configured") and item.get("state") in {"pending", "error"}
        for item in status.values() if isinstance(item, dict)
    )
    status["direction"] = direction
    status["receiverConfigured"] = receiver_configured()
    return status


def webhooks_operation(con: sqlite3.Connection, slug: str, action: str,
                       payload: dict[str, Any], access: dict[str, Any], actor: str,
                       *, query: dict[str, str] | None = None) -> tuple[int, dict[str, Any]]:
    provider = _validate_provider(
        (payload or {}).get("provider") or (query or {}).get("provider")
    )
    if action in {"auto", "reconcile"}:
        _require_manage(access)
        direction, context = _webhook_context(con, slug)
        summary = _ensure_webhooks(
            con, slug, access, actor, direction=direction, provider=provider,
            source=context["source"], work=context["work"], reconcile=(action == "reconcile"),
        )
        with _transaction(con):
            _audit(con, slug=slug, action="webhook_" + action, outcome="ok", actor=actor,
                   detail={"provider": provider,
                           "actions": [item.get("actions") for item in summary.values()],
                           "direction": direction})
        body = _state(con, slug, access, actor, with_repos=False)
        body["operation"] = "webhooks/" + action
        body["setup"] = summary
        _log("webhook_" + action, slug=slug, actor=actor, outcome="ok", code="reconciled",
             status=200, provider=provider)
        return 200, sanitize_tree(body)
    if action != "status":
        raise IntegrationError("operation_not_found", "Ação de webhook desconhecida.", 404)
    if not access.get("canRead"):
        raise IntegrationError("forbidden", "Você não possui acesso a este projeto.", 403)
    status = webhooks_status(con, slug, access, actor)
    body = _state(con, slug, access, actor, with_repos=False)
    body["operation"] = "webhooks"
    body["webhooksStatus"] = status
    return 200, sanitize_tree(body)


# ---------------------------------------------------------------------------
# Receptor de webhooks (HMAC timing-safe, limite, rate limit, idempotência)
# ---------------------------------------------------------------------------
def _header(headers: Any, name: str) -> str:
    if not headers:
        return ""
    lowered = str(name).strip().lower()
    if isinstance(headers, dict):
        for key, value in headers.items():
            if str(key).strip().lower() == lowered:
                return str(value or "").strip()
        return ""
    try:
        value = headers.get(name)
    except Exception:
        return ""
    return str(value or "").strip()


def _expected_github_signature(secret: str, raw: bytes) -> str:
    return "sha256=" + hmac.new(secret.encode("utf-8"), raw or b"", hashlib.sha256).hexdigest()


def _expected_forgejo_signature(secret: str, raw: bytes) -> str:
    return hmac.new(secret.encode("utf-8"), raw or b"", hashlib.sha256).hexdigest()


def _provided_signature(provider: str, headers: Any) -> str:
    if provider == "github":
        return _header(headers, "x-hub-signature-256") or _header(headers, "x-hub-signature")
    return (
        _header(headers, "x-forgejo-signature")
        or _header(headers, "x-gitea-signature")
        or _header(headers, "x-gogs-signature")
        or _header(headers, "x-hub-signature-256")
    )


def _signature_valid(provider: str, secret: str, raw: bytes, provided: str) -> bool:
    provided = str(provided or "").strip()
    if not provided:
        return False
    if provider == "github":
        expected = _expected_github_signature(secret, raw)
        if not hmac.compare_digest(provided, expected):
            # Aceita ``sha256=<hex>`` e também hex puro, sempre em tempo constante.
            digest = expected.split("=", 1)[1]
            return hmac.compare_digest(provided, digest)
        return True
    expected = _expected_forgejo_signature(secret, raw)
    if hmac.compare_digest(provided, expected):
        return True
    if provided.startswith("sha256="):
        return hmac.compare_digest(provided.split("=", 1)[1], expected)
    return False


def _delivery_id(provider: str, headers: Any, raw: bytes) -> str:
    candidates = {
        "github": ("x-github-delivery", "x-github-hook-delivery-id"),
        "forgejo": ("x-forgejo-delivery", "x-gitea-delivery", "x-gogs-delivery"),
    }.get(provider, ())
    for name in candidates:
        value = _header(headers, name)
        if value:
            return _scrub(value, 120)
    # Sem delivery id no header: identificador estável derivado do corpo (idempotência
    # continua valendo para reenvio idêntico; o corpo não é persistido).
    return "sha256:" + hashlib.sha256(raw or b"").hexdigest()[:40]


def _event_name(provider: str, headers: Any) -> str:
    if provider == "github":
        return _scrub(_header(headers, "x-github-event"), 60)
    return _scrub(
        _header(headers, "x-forgejo-event") or _header(headers, "x-gitea-event"), 60
    )


def handle_webhook(provider: str, query: Any, headers: Any,
                   raw_body: bytes, *, client_ip: str = "",
                   request_id: str = "") -> tuple[int, dict[str, Any]]:
    """Receptor público: rate limit, HMAC, limite e dedupe; sem DDL no caminho público."""
    if not integration_enabled():
        return _disabled_response()
    with _request_scope(request_id, client_ip, "") as rid:
        name = str(provider or "").strip().lower()
        if name not in PROVIDERS:
            return 404, _with_request_id(
                IntegrationError("invalid_provider", "Provedor de webhook inválido.", 404).body(), rid
            )
        raw = bytes(raw_body or b"")
        limit = webhook_max_bytes()
        if len(raw) > limit:
            _log("webhook", outcome="error", code="payload_too_large", status=413, provider=name)
            return 413, _with_request_id(
                IntegrationError(
                    "payload_too_large", "O corpo do webhook excede o limite permitido.", 413
                ).body(), rid
            )
        query_map = _coerce_query(query)
        try:
            slug = _v1().validate_slug(query_map.get("project"))
        except IntegrationError:
            _log("webhook", outcome="error", code="project_not_found", status=404, provider=name)
            return 404, _with_request_id(
                IntegrationError("project_not_found", "Projeto não encontrado.", 404).body(), rid
            )
        rate_limit, window = _webhook_limit()
        retry = _WEBHOOK_LIMITER.check(f"webhook:{name}:{_CLIENT_IP.get() or 'noip'}",
                                       rate_limit, window)
        if retry:
            _log("webhook", slug=slug, outcome="denied", code="rate_limited", status=429,
                 provider=name)
            return 429, _with_request_id(_rate_limited_body(retry), rid)
        try:
            con = _open_db(role="receiver")
            try:
                endpoint = _load_endpoint(con, slug, name)
                if endpoint is None or not _row_value(endpoint, "secret_id"):
                    _log("webhook", slug=slug, outcome="denied", code="webhook_not_configured",
                         status=404, provider=name)
                    return 404, _with_request_id(
                        IntegrationError(
                            "webhook_not_configured",
                            "Este projeto não tem receptor de webhook configurado para este provedor.",
                            404,
                        ).body(), rid
                    )
                if not bool(_row_value(endpoint, "active", 1)):
                    return 403, _with_request_id(
                        IntegrationError(
                            "webhook_disabled", "O receptor de webhook está desabilitado.", 403
                        ).body(), rid
                    )
                secret = _decrypt_secret_cached(con, _row_value(endpoint, "secret_id"))
                provided = _provided_signature(name, headers)
                if not _signature_valid(name, secret, raw, provided):
                    with _transaction(con):
                        _audit(con, slug=slug, action="webhook_receive", outcome="denied",
                               actor="webhook", detail={"provider": name,
                                                        "code": "invalid_signature"})
                    _log("webhook", slug=slug, outcome="denied", code="invalid_signature",
                         status=401, provider=name)
                    return 401, _with_request_id(
                        IntegrationError(
                            "invalid_signature", "A assinatura HMAC do webhook é inválida.", 401
                        ).body(), rid
                    )
                delivery = _delivery_id(name, headers, raw)
                event = _event_name(name, headers)
                now = _now()
                duplicate = False
                with _transaction(con):
                    try:
                        con.execute(
                            "insert into integration_webhook_deliveries(project_slug, provider, "
                            "delivery_id, event, signature_ok, status, received_at) "
                            "values(?,?,?,?,1,'accepted',?)",
                            (slug, name, delivery, event, now),
                        )
                    except sqlite3.IntegrityError:
                        duplicate = True
                    con.execute(
                        "update integration_webhook_endpoints set last_delivery_at=?, "
                        "last_delivery_code=?, last_delivery_id=?, state='active', updated_at=? "
                        "where project_slug=? and provider=?",
                        (now, 200, delivery, now, slug, name),
                    )
                    _audit(con, slug=slug, action="webhook_receive",
                           outcome="duplicate" if duplicate else "ok", actor="webhook",
                           detail={"provider": name, "deliveryId": delivery, "event": event,
                                   "httpCode": 200})
            finally:
                con.close()
        except IntegrationError as exc:
            _log("webhook", slug=slug, outcome="error", code=exc.code, status=exc.status,
                 provider=name)
            return exc.status, _with_request_id(sanitize_tree(exc.body()), rid)
        except sqlite3.Error:
            return 503, _with_request_id(
                IntegrationError(
                    "integrations_unavailable",
                    "Não foi possível registrar a entrega agora.", 503
                ).body(), rid
            )
        except Exception as exc:
            _log("webhook", slug=slug, outcome="error", code="integrations_unavailable",
                 status=503, provider=name)
            return 503, _with_request_id(
                IntegrationError(
                    "integrations_unavailable",
                    "A integração está temporariamente indisponível.", 503,
                    {"exception": type(exc).__name__},
                ).body(), rid
            )
        _log("webhook", slug=slug, outcome="ok" if not duplicate else "duplicate",
             code="accepted", status=200, provider=name)
        return 200, _with_request_id(sanitize_tree({
            "ok": True,
            "received": True,
            "duplicate": bool(duplicate),
            "provider": name,
            "project": slug,
            "event": event,
            "deliveryId": delivery,
            "secretValuesIncluded": False,
        }), rid)


# ---------------------------------------------------------------------------
# Estado v2
# ---------------------------------------------------------------------------
def _work_copy(con: sqlite3.Connection, slug: str, destination: Any,
               source: dict[str, Any]) -> dict[str, Any]:
    pull = _load_pull(con, slug)
    if pull is not None and str(_row_value(destination, "direction", "")) == "github_origin":
        return {
            "kind": "forgejo",
            "owner": str(_row_value(pull, "forgejo_owner", "") or ""),
            "repo": str(_row_value(pull, "forgejo_repo", "") or ""),
            "fullName": f"{_row_value(pull, 'forgejo_owner', '')}/{_row_value(pull, 'forgejo_repo', '')}",
            "linked": True,
        }
    return {
        "kind": "forgejo",
        "owner": str(source.get("owner") or ""),
        "repo": str(source.get("repo") or ""),
        "fullName": str(source.get("forgejoRepo") or ""),
        "linked": bool(source.get("linked")),
    }


def _links(con: sqlite3.Connection, slug: str, destination: Any, source: dict[str, Any],
           work: dict[str, Any], endpoints: dict[str, Any],
           direction: str) -> dict[str, Any]:
    owner = str(_row_value(destination, "owner", "") or "")
    repo = str(_row_value(destination, "repo", "") or "")
    receivers = receiver_urls(slug)
    links: dict[str, Any] = {
        "receivers": receivers["urls"],
        "receiverConfigured": receivers["configured"],
        "receiverBaseUrl": receivers["baseUrl"],
        "githubTokens": "",
        "githubRepo": "",
        "githubHooks": "",
        "forgejoRepo": "",
        "forgejoHooks": "",
        "workCopy": "",
        "origin": "",
    }
    if _gh() is not None:
        try:
            links["githubTokens"] = _gh().revoke_hint_url()
            if owner and repo:
                links["githubRepo"] = _gh().repo_web_url(owner, repo)
                links["githubHooks"] = _gh().repo_hooks_url(owner, repo)
                if direction == "github_origin":
                    links["origin"] = _gh().repo_web_url(owner, repo)
        except Exception:
            pass
    target = work if direction == "github_origin" else source
    if target.get("linked") and target.get("owner") and target.get("repo"):
        try:
            base = str(_v1().forgejo_settings().get("baseUrl") or "")
            if base.endswith("/api/v1"):
                base = base[: -len("/api/v1")]
            repo_url = f"{base}/{target.get('owner', '')}/{target.get('repo', '')}"
            hooks_url = repo_url + "/settings/hooks"
            links["forgejoRepo"] = repo_url
            links["forgejoHooks"] = hooks_url
            links["workCopy"] = repo_url
        except Exception:
            pass
    return links


def _pull_section(con: sqlite3.Connection, slug: str) -> dict[str, Any] | None:
    row = _load_pull(con, slug)
    if row is None:
        return None
    return {
        "mirror": True,
        "forgejoRepo": f"{_row_value(row, 'forgejo_owner', '')}/{_row_value(row, 'forgejo_repo', '')}",
        "remoteAddress": str(_row_value(row, "remote_address", "") or ""),
        "interval": str(_row_value(row, "interval", "") or ""),
        "branch": str(_row_value(row, "branch", "") or ""),
        "state": str(_row_value(row, "state", "pending") or "pending"),
        "lastUpdate": str(_row_value(row, "last_sync_at", "") or ""),
        "lastError": str(_row_value(row, "last_sync_msg", "") or ""),
        "createdAt": str(_row_value(row, "created_at", "") or ""),
        "updatedAt": str(_row_value(row, "updated_at", "") or ""),
    }


def _apply_mirror_refresh(con: sqlite3.Connection, slug: str, mirror_state: dict[str, Any],
                          *, remote: bool, destination: Any) -> None:
    if not remote:
        return
    direction = str(_row_value(destination, "direction", "github_destination")
                    or "github_destination")
    if direction == "github_origin":
        pull = _load_pull(con, slug)
        if pull is None:
            return
        try:
            client = _v1()._forgejo_client()
            info = _forgejo_repo_info(
                client,
                str(_row_value(pull, "forgejo_owner", "")),
                str(_row_value(pull, "forgejo_repo", "")),
            )
        except IntegrationError as exc:
            mirror_state["remoteUnavailable"] = True
            mirror_state["remoteErrorCode"] = exc.code
            return
        except Exception:
            mirror_state["remoteUnavailable"] = True
            mirror_state["remoteErrorCode"] = "forgejo_unavailable"
            return
        mirror_state["remoteUnavailable"] = False
        mirror_state["pull"] = dict(mirror_state.get("pull") or {})
        mirror_state["pull"].update({
            "mirror": bool(info.get("mirror")),
            "originalUrl": info.get("originalUrl", ""),
            "mirrorInterval": info.get("mirrorInterval", ""),
            "mirrorUpdated": info.get("mirrorUpdated", ""),
        })
        if info.get("mirrorUpdated"):
            mirror_state["pull"]["lastUpdate"] = info.get("mirrorUpdated", "")
        if not info.get("mirror"):
            mirror_state["state"] = "error"
            mirror_state["remoteErrorCode"] = "not_a_pull_mirror"
        elif not _repo_matches_origin(
            info,
            str(_row_value(pull, "github_owner", "")),
            str(_row_value(pull, "github_repo", "")),
        ):
            mirror_state["state"] = "error"
            mirror_state["remoteErrorCode"] = "mirror_origin_mismatch"
        return
    source = _v1().read_source_repository(con, slug)
    mirror = _v1()._load_mirror(con, slug)
    if not source.get("linked") or mirror is None:
        return
    if str(_row_value(mirror, "state", "")) == "disabled":
        return
    try:
        client = _v1()._forgejo_client()
        mirrors = client.list_push_mirrors(source["owner"], source["repo"])
    except IntegrationError as exc:
        mirror_state["remoteUnavailable"] = True
        mirror_state["remoteErrorCode"] = exc.code
        return
    except Exception:
        mirror_state["remoteUnavailable"] = True
        mirror_state["remoteErrorCode"] = "forgejo_unavailable"
        return
    config = _json_loads(_row_value(mirror, "config_json", "{}"), {})
    if not isinstance(config, dict):
        config = {}
    match = _v1()._match_push_mirror(
        mirrors,
        remote_name=str(config.get("remoteName") or ""),
        remote_address=str(config.get("remoteAddress") or ""),
    )
    mirror_state["remoteUnavailable"] = False
    if match is None:
        mirror_state["remote"] = None
        mirror_state["remoteErrorCode"] = "push_mirror_missing"
        mirror_state["state"] = "error"
        return
    mirror_state["remote"] = match
    if match.get("lastError"):
        mirror_state["state"] = "error"


def _mirror_section(con: sqlite3.Connection, slug: str, *, remote: bool = False,
                    destination: Any = None, actor: str = "") -> dict[str, Any]:
    source = _v1().read_source_repository(con, slug)
    destination = destination if destination is not None else _load_destination(con, slug)
    direction = str(_row_value(destination, "direction", "github_destination")
                    or "github_destination")
    if direction == "github_origin":
        pull_row = _load_pull(con, slug)
        pull = _pull_section(con, slug)
        owner = str(_row_value(pull_row, "github_owner", "") or "")
        repo = str(_row_value(pull_row, "github_repo", "") or "")
        work_owner = str(_row_value(pull_row, "forgejo_owner", "") or "")
        work_repo = str(_row_value(pull_row, "forgejo_repo", "") or "")
        state = str(_row_value(pull_row, "state", "disabled") or "disabled") if pull_row else "disabled"
        section: dict[str, Any] = {
            "state": state if pull_row is not None else "unavailable",
            "provider": "github",
            "direction": direction,
            "kind": "pull",
            "pullMirror": True,
            "branchFilterSupported": False,
            "branchFilter": "",
            "interval": str(_row_value(pull_row, "interval", "") or "") if pull_row else "",
            "syncOnCommit": False,
            "remoteName": "",
            "revision": int(_row_value(destination, "revision", 0) or 0) if destination is not None else 0,
            "source": {
                "kind": "github",
                "owner": owner,
                "repo": repo,
                "url": _repo_url(owner, repo) if owner and repo else "",
                "linked": bool(owner and repo),
                "pullMirror": False,
            },
            "destination": {
                "kind": "forgejo",
                "owner": work_owner,
                "repo": work_repo,
                "remoteAddress": str(_row_value(pull_row, "remote_address", "") or "") if pull_row else "",
                "exists": bool(pull_row),
            },
            "workCopy": {
                "kind": "forgejo",
                "forgejoRepo": f"{work_owner}/{work_repo}" if work_owner and work_repo else "",
                "linked": bool(work_owner and work_repo),
            },
            "pull": pull or {
                "mirror": False, "forgejoRepo": "", "remoteAddress": "", "interval": "",
                "state": "missing", "lastUpdate": "", "lastError": "",
            },
            "lastSync": (
                {
                    "at": str(_row_value(pull_row, "last_sync_at", "") or ""),
                    "result": "ok" if str(_row_value(pull_row, "last_sync_code", "") or "") == "200" else "unknown",
                    "httpCode": 200 if str(_row_value(pull_row, "last_sync_code", "") or "") == "200" else None,
                    "message": str(_row_value(pull_row, "last_sync_msg", "") or ""),
                }
                if pull_row is not None and _row_value(pull_row, "last_sync_at", None) else None
            ),
            "remote": None,
            "sha": {
                "github": "", "forgejo": "", "match": None, "branch": "",
                "checkedAt": "",
            },
        }
        _apply_mirror_refresh(con, slug, section, remote=remote, destination=destination)
        if remote:
            section["sha"] = _mirror_sha(con, slug, section, actor)
        return section

    mirror = _v1()._load_mirror(con, slug)
    config = _json_loads(_row_value(mirror, "config_json", "{}"), {}) if mirror else {}
    if not isinstance(config, dict):
        config = {}
    config_destination = config.get("destination") if isinstance(config.get("destination"), dict) else {}
    state = str(_row_value(mirror, "state", "disabled") or "disabled") if mirror else "disabled"
    last_code = _row_value(mirror, "last_sync_code", None) if mirror else None
    last_at = str(_row_value(mirror, "last_sync_at", "") or "") if mirror else ""
    if state == "error":
        result = "error"
    elif state in {"active", "pending"} and last_code in (200, 204):
        result = "ok"
    else:
        result = "unknown"
    section = {
        "state": state if source.get("linked") else "unavailable",
        "provider": "github",
        "direction": direction,
        "kind": "push",
        "pullMirror": False,
        "branchFilterSupported": True,
        "source": {
            "kind": "forgejo",
            "forgejoRepo": source.get("forgejoRepo", ""),
            "owner": source.get("owner", ""),
            "repo": source.get("repo", ""),
            "linked": bool(source.get("linked")),
            "url": source.get("url", ""),
            "reason": source.get("reason", ""),
            "pullMirror": bool(
                (config.get("source") or {}).get("pullMirror")
                if isinstance(config.get("source"), dict) else False
            ),
        },
        "destination": {
            "kind": "github",
            "owner": str(config_destination.get("owner") or ""),
            "repo": str(config_destination.get("repo") or ""),
            "remoteAddress": str(config.get("remoteAddress") or ""),
            "exists": config.get("destinationExists"),
        },
        "branchFilter": str(config.get("branches") or ""),
        "interval": str(config.get("interval") or ""),
        "syncOnCommit": bool(config.get("syncOnCommit")),
        "remoteName": str(config.get("remoteName") or ""),
        "lastSync": (
            {
                "at": last_at,
                "result": result,
                "httpCode": int(last_code) if last_code is not None else None,
                "message": str(_row_value(mirror, "last_sync_msg", "") or ""),
            }
            if mirror and (last_at or last_code is not None) else None
        ),
        "revision": int(_row_value(mirror, "revision", 0) or 0) if mirror else 0,
        "remote": config.get("remote") if isinstance(config.get("remote"), dict) else None,
        "pull": None,
        "sha": None,
    }
    _apply_mirror_refresh(con, slug, section, remote=remote, destination=destination)
    return section


def _mirror_sha(con: sqlite3.Connection, slug: str, mirror: dict[str, Any],
                actor: str = "") -> dict[str, Any]:
    """SHA do branch principal nas duas pontas (quando há token/Forgejo acessíveis)."""
    empty = {"github": "", "forgejo": "", "match": None, "branch": "", "checkedAt": _now()}
    if not mirror.get("pullMirror"):
        return empty
    pull = _load_pull(con, slug)
    destination = _load_destination(con, slug)
    branch = str(_row_value(pull, "branch", "") or "main")
    owner = str(_row_value(destination, "owner", "") or "")
    repo = str(_row_value(destination, "repo", "") or "")
    if not owner or not repo:
        return empty
    try:
        token, _connection = _connection_token(con, slug, actor)
        github_sha = _call_github(
            lambda: _github_client(token).get_branch(owner, repo, branch).get("sha", "")
        )
    except IntegrationError:
        github_sha = ""
    work_owner = str(_row_value(pull, "forgejo_owner", "") or "")
    work_repo = str(_row_value(pull, "forgejo_repo", "") or "")
    forgejo_sha = ""
    if work_owner and work_repo:
        try:
            _, data = _forgejo_request(
                _v1()._forgejo_client(), "GET",
                f"/repos/{_forgejo_quote(work_owner)}/{_forgejo_quote(work_repo)}"
                f"/branches/{_forgejo_quote(branch)}",
                expect=(200,),
            )
            commit = data.get("commit") if isinstance(data, dict) else {}
            forgejo_sha = str((commit or {}).get("id") or "")
        except Exception:
            forgejo_sha = ""
    match = None
    if github_sha and forgejo_sha:
        match = github_sha.strip().lower() == forgejo_sha.strip().lower()
    return {
        "github": github_sha,
        "forgejo": forgejo_sha,
        "match": match,
        "branch": branch,
        "checkedAt": _now(),
    }


def _connection_section(con: sqlite3.Connection, slug: str, actor: str) -> dict[str, Any]:
    """Identidade do usuário no projeto — **nunca** devolve token, ciphertext ou prefixo.

    ``authKind`` diz qual caminho sustenta a identidade (``oauth`` preferido,
    ``pat`` fallback sem OAuth App); ``oauthConfigured`` permite à UI explicar por que
    o botão OAuth existe ou não. Sem PAT/OAuth, ``status`` é ``missing``.
    """
    oauth_ready = _oauth_configured_safe()
    row = _load_connection(con, slug, actor)
    if row is None:
        return {
            "connected": False,
            "status": "missing",
            "provider": "github",
            "authKind": "",
            "login": "",
            "scopes": [],
            "scopesKnown": False,
            "tokenPresent": False,
            "tokenExpiresAt": "",
            "sessionExpiresAt": "",
            "connectedAt": "",
            "connectedBy": "",
            "lastVerifiedAt": "",
            "verificationStale": False,
            "reason": "not_connected",
            "oauthConfigured": oauth_ready,
        }
    expired, reason = _connection_expired(row)
    stale, stale_reason = _connection_freshness(row)
    state = str(_row_value(row, "state", "pending") or "pending")
    status = "connected"
    if expired:
        status = "expired"
    elif state != "connected":
        status = state
    scopes_raw = str(_row_value(row, "scopes", "") or "")
    scopes = [token for token in re.split(r"[,\s]+", scopes_raw) if token]
    auth_kind = _connection_auth_kind(row)
    connected_at = str(_row_value(row, "connected_at", "") or "")
    connected_epoch = _epoch(connected_at)
    return {
        "connected": not expired and state == "connected",
        "status": status,
        "provider": "github",
        "authKind": auth_kind,
        "login": str(_row_value(row, "github_login", "") or ""),
        "scopes": scopes,
        # PAT fine-grained não declara escopos no header: a UI avisa em vez de mentir.
        "scopesKnown": bool(scopes),
        "tokenPresent": bool(_row_value(row, "token_secret_id", "")),
        "tokenExpiresAt": str(_row_value(row, "token_expires_at", "") or ""),
        # PAT não tem TTL de sessão: o campo fica vazio (a expiração é do GitHub).
        "sessionExpiresAt": (
            time.strftime("%Y-%m-%dT%H:%M:%SZ",
                          time.gmtime((connected_epoch or time.time()) + session_ttl()))
            if connected_epoch and auth_kind == AUTH_OAUTH else ""
        ),
        "connectedAt": connected_at,
        "connectedBy": str(_row_value(row, "username", "") or ""),
        "lastVerifiedAt": str(_row_value(row, "last_verified_at", "") or ""),
        "verificationStale": bool(stale),
        "reason": reason if expired else (stale_reason if stale else ""),
        "oauthConfigured": oauth_ready,
    }


def _destination_section(con: sqlite3.Connection, slug: str) -> dict[str, Any]:
    row = _load_destination(con, slug)
    if row is None:
        return {
            "mode": "",
            "direction": "",
            "owner": "",
            "repo": "",
            "repoUrl": "",
            "private": None,
            "visibility": "",
            "state": "unset",
            "mirrorState": "pending",
            "webhooksState": "pending",
            "workRepo": "",
            "lastError": "",
            "updatedAt": "",
            "updatedBy": "",
        }
    private = bool(_row_value(row, "private", 1))
    return {
        "mode": str(_row_value(row, "mode", "") or ""),
        "direction": str(_row_value(row, "direction", "github_destination")
                          or "github_destination"),
        "owner": str(_row_value(row, "owner", "") or ""),
        "repo": str(_row_value(row, "repo", "") or ""),
        "repoUrl": str(_row_value(row, "repo_url", "") or ""),
        "private": private,
        "visibility": "private" if private else "public",
        "state": str(_row_value(row, "state", "") or ""),
        "mirrorState": str(_row_value(row, "mirror_state", "") or ""),
        "webhooksState": str(_row_value(row, "webhooks_state", "") or ""),
        "workRepo": str(_row_value(row, "work_repo", "") or ""),
        "lastError": str(_row_value(row, "last_error", "") or ""),
        "updatedAt": str(_row_value(row, "updated_at", "") or ""),
        "updatedBy": str(_row_value(row, "updated_by", "") or ""),
    }


def _state(con: sqlite3.Connection, slug: str, access: dict[str, Any], actor: str,
           *, with_repos: bool = True, remote: bool = False,
           csrf_token: str = "") -> dict[str, Any]:
    source = _v1().read_source_repository(con, slug)
    destination_row = _load_destination(con, slug)
    direction = (
        str(_row_value(destination_row, "direction", "github_destination") or "github_destination")
        if destination_row is not None else ""
    )
    mirror = _mirror_section(con, slug, remote=remote, destination=destination_row, actor=actor)
    connection = _connection_section(con, slug, actor)
    destination = _destination_section(con, slug)
    work = _work_copy(con, slug, destination_row, source)
    status = webhooks_status(con, slug, access, actor)
    repos = _repos_snapshot(con, slug, actor) if with_repos else {
        "state": "not_loaded",
        "available": [],
        "count": 0,
        "error": None,
        "fetchedAt": "",
    }
    revision = int(mirror.get("revision") or 0)
    receivers = receiver_urls(slug)
    return sanitize_tree({
        "ok": True,
        "scope": "project",
        "project": slug,
        "provider": "github",
        "featureEnabled": True,
        "state": mirror.get("state", "disabled"),
        "direction": direction,
        "revision": revision,
        "permissions": _permissions(access),
        "csrf": {
            "required": True,
            "header": "X-CSRF-Token",
            "value": str(csrf_token or ""),
        },
        "githubConnection": connection,
        "repos": {
            "state": repos.get("state"),
            "available": repos.get("available", []),
            "count": repos.get("count", 0),
            "error": repos.get("error"),
            "fetchedAt": repos.get("fetchedAt", ""),
        },
        "destination": destination,
        "mirror": mirror,
        "mirrorCredential": _mirror_secret_view(con, slug),
        "webhooksStatus": status,
        "receiver": receivers,
        "links": _links(con, slug, destination_row, source, work, _load_endpoints(con, slug),
                        direction),
        "secretValuesIncluded": False,
    })


# ---------------------------------------------------------------------------
# Idempotência
# ---------------------------------------------------------------------------
def _idempotency_lookup(con: sqlite3.Connection, key: str, slug: str, actor: str,
                        operation: str) -> tuple[int, dict[str, Any]] | None:
    if not key:
        return None
    if not IDEM_KEY_RE.match(str(key)):
        raise IntegrationError(
            "invalid_idempotency_key",
            "O cabeçalho Idempotency-Key é inválido (8 a 128 caracteres [A-Za-z0-9._:-]).",
            400,
        )
    row = con.execute(
        "select status, body_json, operation, username, expires_at from integration_idempotency "
        "where idem_key=?",
        (str(key),),
    ).fetchone()
    if row is None:
        return None
    expires = _epoch(_row_value(row, "expires_at"))
    if expires is not None and expires <= time.time():
        con.execute("delete from integration_idempotency where idem_key=?", (str(key),))
        return None
    if str(_row_value(row, "operation", "")) != operation:
        raise IntegrationError(
            "idempotency_conflict",
            "Essa Idempotency-Key já foi usada com outra operação.",
            409,
        )
    stored = _json_loads(_row_value(row, "body_json", "{}"), {})
    if not isinstance(stored, dict):
        stored = {}
    stored["idempotentReplay"] = True
    return int(_row_value(row, "status", 200) or 200), sanitize_tree(stored)


def _idempotency_store(con: sqlite3.Connection, key: str, slug: str, actor: str,
                       operation: str, status: int, body: dict[str, Any]) -> None:
    if not key:
        return
    now = _now()
    try:
        with _transaction(con):
            con.execute(
                "delete from integration_idempotency where expires_at<?", (now,)
            )
            con.execute(
                "insert or replace into integration_idempotency(idem_key, project_slug, username, "
                "operation, status, body_json, created_at, expires_at) values(?,?,?,?,?,?,?,?)",
                (str(key), slug, actor, operation, int(status), _json_dumps(body), now,
                 _iso_after(idempotency_ttl())),
            )
    except sqlite3.Error:
        # Idempotência é otimização/garantia secundária: não derruba a mutação já feita.
        _log("idempotency", slug=slug, actor=actor, outcome="warn", code="store_failed", status=0)


# ---------------------------------------------------------------------------
# Borda HTTP
# ---------------------------------------------------------------------------
def _payload_too_large(payload: dict[str, Any]) -> bool:
    try:
        encoded = json.dumps(payload, ensure_ascii=False, separators=(",", ":")).encode("utf-8")
    except (TypeError, ValueError):
        raise IntegrationError("invalid_json_object", "O corpo JSON precisa ser um objeto.", 400) from None
    return len(encoded) > MAX_PAYLOAD_BYTES


def _disabled_response() -> tuple[int, dict[str, Any]]:
    return 404, {
        "ok": False,
        "state": "disabled",
        "featureEnabled": False,
        "error": {
            "code": "flag_disabled",
            "message": "A aba de Integrações (v2) não está habilitada neste ambiente.",
        },
        "secretValuesIncluded": False,
    }


def _with_request_id(body: Any, request_id: str) -> Any:
    if isinstance(body, dict):
        body = dict(body)
        body.setdefault("requestId", request_id)
    return body


_GET_OPERATIONS = {
    "",
    "v2",
    "github/oauth/start",
    "github/oauth/callback",
    "github/repos",
    "webhooks",
}
_POST_OPERATIONS = {
    "destination",
    "github/destination",
    "mirror-credential",
    "github/mirror-credential",
    "sync",
    "github/sync",
    "disable",
    "github/disable",
    "webhooks",
    # identidade sem OAuth App (PAT write-only) e desconexão da identidade
    "github/token",
    "github/pat",
    "github/disconnect",
}
_CREDENTIAL_OPERATIONS = {
    "destination",
    "github/destination",
    "mirror-credential",
    "github/mirror-credential",
    # valida/grava credencial de identidade: mesmo limite por ator/projeto
    "github/token",
    "github/pat",
}
#: ``operation`` recebida -> forma canônica usada em idempotência/auditoria.
_POST_ALIASES = {
    "github/sync": "sync",
    "github/disable": "disable",
    "github/destination": "destination",
    "github/mirror-credential": "mirror-credential",
    "github/pat": "github/token",
}


def handle_get(slug: str, operation: str, query: Any, user: Any,
               *, csrf_token: str = "", request_id: str = "",
               client_ip: str = "") -> tuple[int, dict[str, Any]]:
    """GET do contrato v2 (estado, oauth start/callback, repos, webhooks)."""
    if not integration_enabled():
        return _disabled_response()
    with _request_scope(request_id, client_ip, "") as rid:
        actor = str(_coerce_user(user).get("username") or "").strip().lower()
        try:
            _v1()
            slug = _v1().validate_slug(slug)
            op = str(operation or "").strip()
            if op not in _GET_OPERATIONS:
                raise IntegrationError("operation_not_found", "Operação desconhecida.", 404)
            query_map = _coerce_query(query)
            con = _open_db(role="admin")
            try:
                if op == "github/oauth/callback":
                    status, body = oauth_callback(con, query_map, user, expected_slug=slug)
                    return status, _with_request_id(sanitize_tree(body), rid)
                access = _v1()._read_access(con, slug, _coerce_user(user))
                if op == "github/oauth/start":
                    status, body = oauth_start(con, slug, access, actor, query_map,
                                               csrf_token=csrf_token)
                    return status, _with_request_id(sanitize_tree(body), rid)
                if op == "github/repos":
                    status, body = repos_operation(con, slug, access, actor, query_map)
                    return status, _with_request_id(sanitize_tree(body), rid)
                if op == "webhooks":
                    status, body = webhooks_operation(con, slug, "status", {}, access, actor,
                                                      query=query_map)
                    return status, _with_request_id(sanitize_tree(body), rid)
                remote = str(query_map.get("remote") or "").strip().lower() in {
                    "1", "true", "yes", "on",
                }
                with_repos = str(query_map.get("repos") or "1").strip().lower() not in {
                    "0", "false", "no", "off",
                }
                body = _state(con, slug, access, actor, with_repos=with_repos, remote=remote,
                              csrf_token=csrf_token)
                body["operation"] = op
                return 200, _with_request_id(body, rid)
            finally:
                con.close()
        except IntegrationError as exc:
            _log("get", slug=str(slug or ""), actor=actor, outcome="error", code=exc.code,
                 status=exc.status)
            return exc.status, _with_request_id(sanitize_tree(exc.body()), rid)
        except LookupError:
            return 404, _with_request_id(
                IntegrationError("project_not_found", "Projeto não encontrado.", 404).body(), rid
            )
        except PermissionError:
            return 403, _with_request_id(
                IntegrationError("forbidden", "Acesso negado.", 403).body(), rid
            )
        except sqlite3.Error:
            return 503, _with_request_id(
                IntegrationError(
                    "integrations_unavailable",
                    "Não foi possível ler o estado da integração agora.", 503
                ).body(), rid
            )
        except Exception as exc:
            _log("get", slug=str(slug or ""), actor=actor, outcome="error",
                 code="integrations_unavailable", status=503)
            return 503, _with_request_id(
                IntegrationError(
                    "integrations_unavailable",
                    "A integração está temporariamente indisponível.", 503,
                    {"exception": type(exc).__name__},
                ).body(), rid
            )


def handle_oauth_callback(query: Any, user: Any, *, csrf_token: str = "",
                          request_id: str = "", client_ip: str = "") -> tuple[int, dict[str, Any]]:
    """Callback global do OAuth (redirect URI fixo registrado no GitHub)."""
    if not integration_enabled():
        return _disabled_response()
    with _request_scope(request_id, client_ip, "") as rid:
        actor = str(_coerce_user(user).get("username") or "").strip().lower()
        try:
            _v1()
            query_map = _coerce_query(query)
            con = _open_db(role="admin")
            try:
                status, body = oauth_callback(con, query_map, user)
                return status, _with_request_id(sanitize_tree(body), rid)
            finally:
                con.close()
        except IntegrationError as exc:
            _log("oauth_callback", actor=actor, outcome="error", code=exc.code,
                 status=exc.status)
            return exc.status, _with_request_id(sanitize_tree(exc.body()), rid)
        except sqlite3.Error:
            return 503, _with_request_id(
                IntegrationError(
                    "integrations_unavailable", "Não foi possível concluir o OAuth agora.", 503
                ).body(), rid
            )
        except Exception as exc:
            _log("oauth_callback", actor=actor, outcome="error",
                 code="integrations_unavailable", status=503)
            return 503, _with_request_id(
                IntegrationError(
                    "integrations_unavailable",
                    "A integração está temporariamente indisponível.", 503,
                    {"exception": type(exc).__name__},
                ).body(), rid
            )


def handle_post(slug: str, operation: str, payload: Any, user: Any, csrf_ok: bool,
                *, csrf_token: str = "", idempotency_key: str = "",
                origin: str = "", client_ip: str = "",
                request_id: str = "") -> tuple[int, dict[str, Any]]:
    """POST do contrato v2 com CSRF fail-closed, Origin (quando enviado) e rate limit."""
    if not integration_enabled():
        return _disabled_response()
    with _request_scope(request_id, client_ip, origin) as rid:
        actor = str(_coerce_user(user).get("username") or "").strip().lower()
        if not csrf_ok:
            _log("post", slug=str(slug or ""), actor=actor, outcome="denied", code="invalid_csrf",
                 status=403)
            return 403, _with_request_id(
                IntegrationError("invalid_csrf", "Token CSRF inválido ou ausente.", 403).body(), rid
            )
        try:
            _v1()
            slug = _v1().validate_slug(slug)
            op = str(operation or "").strip()
            if op not in _POST_OPERATIONS:
                raise IntegrationError("operation_not_found", "Operação desconhecida.", 404)
            data = _coerce_payload(payload)
            if _payload_too_large(data):
                raise IntegrationError("payload_too_large", "O corpo da requisição excede o limite.", 413)
            _validate_origin(origin)
            normalized = _POST_ALIASES.get(op, op)
            if normalized in _CREDENTIAL_OPERATIONS or op in _CREDENTIAL_OPERATIONS:
                limit, window = _credential_limit()
                retry = _CREDENTIAL_LIMITER.check(f"cred:{slug}:{actor}", limit, window)
                if retry:
                    _log("post", slug=slug, actor=actor, outcome="denied", code="rate_limited",
                         status=429)
                    return 429, _with_request_id(_rate_limited_body(retry), rid)
            con = _open_db(role="admin")
            try:
                access = _v1().project_access(con, slug, _coerce_user(user))
                try:
                    _require_manage(access)
                except IntegrationError:
                    _audit(con, slug=slug, action=op.replace("/", "_"), outcome="denied",
                           actor=actor, detail={"code": "forbidden"})
                    raise
                cached = _idempotency_lookup(con, idempotency_key, slug, actor, normalized)
                if cached is not None:
                    status, body = cached
                    body["operation"] = normalized
                    _log("post", slug=slug, actor=actor, outcome="ok",
                         code="idempotent_replay", status=status)
                    return status, _with_request_id(sanitize_tree(body), rid)
                if normalized == "destination":
                    status, body = set_destination(con, slug, data, access, actor)
                elif normalized == "mirror-credential":
                    status, body = mirror_credential_operation(con, slug, data, access, actor)
                elif normalized == "github/token":
                    status, body = github_token_connect(con, slug, data, access, actor)
                elif normalized == "github/disconnect":
                    status, body = github_disconnect(con, slug, data, access, actor)
                elif normalized == "sync":
                    status, body = sync_mirror(con, slug, data, access, actor)
                elif normalized == "disable":
                    status, body = disable_integration(con, slug, data, access, actor)
                else:
                    status, body = webhooks_operation(
                        con, slug, str(data.get("action") or "status").strip().lower(), data,
                        access, actor,
                    )
                if status < 400:
                    _idempotency_store(con, idempotency_key, slug, actor, normalized, status, body)
                return status, _with_request_id(sanitize_tree(body), rid)
            finally:
                con.close()
        except IntegrationError as exc:
            _log("post", slug=str(slug or ""), actor=actor, outcome="error", code=exc.code,
                 status=exc.status)
            return exc.status, _with_request_id(sanitize_tree(exc.body()), rid)
        except LookupError:
            return 404, _with_request_id(
                IntegrationError("project_not_found", "Projeto não encontrado.", 404).body(), rid
            )
        except PermissionError:
            return 403, _with_request_id(
                IntegrationError("forbidden", "Acesso negado.", 403).body(), rid
            )
        except sqlite3.Error:
            _log("post", slug=str(slug or ""), actor=actor, outcome="error",
                 code="integrations_unavailable", status=503)
            return 503, _with_request_id(
                IntegrationError(
                    "integrations_unavailable",
                    "Não foi possível gravar o estado da integração agora.", 503
                ).body(), rid
            )
        except Exception as exc:
            _log("post", slug=str(slug or ""), actor=actor, outcome="error",
                 code="integrations_unavailable", status=503)
            return 503, _with_request_id(
                IntegrationError(
                    "integrations_unavailable",
                    "A integração está temporariamente indisponível.", 503,
                    {"exception": type(exc).__name__},
                ).body(), rid
            )


__all__ = [
    "AUTH_OAUTH",
    "AUTH_PAT",
    "ENABLED_ENV",
    "IntegrationError",
    "SCHEMA_V2_SQL",
    "V1",
    "bootstrap_schema",
    "connect",
    "ensure_schema",
    "feature_state",
    "forbidden_paths",
    "github_disconnect",
    "github_token_connect",
    "handle_get",
    "handle_oauth_callback",
    "handle_post",
    "handle_webhook",
    "integration_enabled",
    "pat_verify_ttl",
    "reset_rate_limits",
    "sanitize_tree",
    "schema_ready",
    "validate_identity_token",
    "validate_service_token",
    "webhook_url",
]


def main(argv: list[str] | None = None) -> int:
    """Smoke local: ``python cloudif_project_integrations_v2.py --smoke``."""
    import argparse

    parser = argparse.ArgumentParser(description="Smoke da flag do backend Integrações v2.")
    parser.add_argument("--smoke", action="store_true", help="imprime o estado da flag")
    parser.add_argument("--schema", action="store_true",
                        help="aplica o DDL (v1+v2) no banco apontado por CLOUDIF_PORTAL_DB")
    args = parser.parse_args(argv)
    if args.schema:
        report = bootstrap_schema()
        print(f"cloudif_integrations_v2: schema ok ({report.get('db', '')})")
        return 0
    print(_json_dumps(feature_state()))
    return 0


if __name__ == "__main__":
    raise SystemExit(main())
