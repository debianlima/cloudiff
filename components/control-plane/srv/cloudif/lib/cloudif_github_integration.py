#!/usr/bin/env python3
"""CloudIFF portal — integração GitHub opcional por projeto (G1 + G4 OAuth direto).

Wizard "Integrar com GitHub" da aba Integrações do portal:

* **OAuth direto (fluxo principal, G4)**: botão "Conectar com GitHub" →
  ``/login/oauth/authorize`` com ``state`` de uso único (hash no pending do
  OpenBao) + PKCE S256 → callback troca ``code`` + ``code_verifier`` por
  ``access_token`` (e ``refresh_token``/``expires_in`` quando o OAuth app
  expira tokens) → token guardado somente no OpenBao → vínculo persistido em
  ``project_integrations``. Tokens com expiração são renovados
  automaticamente (``refresh_token``) antes de vencer;
* alternativas: PAT ou GitHub App (app_id + installation_id + chave PEM);
* o **valor** da credencial e o segredo do webhook ficam somente no OpenBao
  (KV v2, ``homolog/data/credentials/portal/github/<slug>``); o portal guarda
  apenas a referência, o final (4 chars) e metadados no SQLite;
* escolha de repositório (repo picker pela API do GitHub), branch padrão e
  segredo de webhook; tudo persistido em ``project_integrations``;
* pausar/desvincular é reversível e nunca apaga o repositório Forgejo nem o
  histórico do projeto.

Regras de segurança:

1. nenhum segredo aparece em resposta, log, auditoria, banco ou HTML;
2. o token só viaja em header ``Authorization`` para a API do GitHub;
3. o portal só acessa o subtree ``portal/github/*`` do OpenBao, com token de
   serviço de política restrita (``cloudif-portal-github-integrations``);
4. todas as operações de escrita exigem CSRF válido (``csrf_ok``) e permissão
   de gerência no projeto (dono, admin ou ACL developer+);
5. state OAuth é aleatório (256 bits), de uso único, com TTL de 15 min, ligado
   a projeto + usuário + client id; o ``code_verifier`` PKCE fica apenas no
   pending do OpenBao (nunca no SQLite) e é apagado no callback.
"""
from __future__ import annotations

import base64
import datetime as dt
import hashlib
import hmac
import html
import json
import os
import re
import secrets
import sqlite3
import threading
import time
import urllib.error
import urllib.parse
import urllib.request
from typing import Any

# ---------------------------------------------------------------------------
# Configuração (lida a cada chamada; testes sobrescrevem por ambiente)
# ---------------------------------------------------------------------------
DB_ENV = "CLOUDIF_PORTAL_DB"
DEFAULT_DB = "/var/lib/cloudif/portal/cloudif-portal.db"

FLAG_ENV = "CLOUDIF_GITHUB_INTEGRATION_ENABLED"
VAULT_URL_ENV = "CLOUDIF_OPENBAO_URL"
VAULT_TOKEN_ENV = "CLOUDIF_OPENBAO_TOKEN"
VAULT_PREFIX_ENV = "CLOUDIF_OPENBAO_GITHUB_PREFIX"
DEFAULT_VAULT_PREFIX = "homolog/data/credentials/portal/github"

GH_API_ENV = "CLOUDIF_GITHUB_API_BASE"
DEFAULT_GH_API = "https://api.github.com"
GH_WEB_ENV = "CLOUDIF_GITHUB_WEB_BASE"
DEFAULT_GH_WEB = "https://github.com"
GH_INSECURE_ENV = "CLOUDIF_GITHUB_ALLOW_INSECURE_HTTP"

OAUTH_CLIENT_ID_ENV = "CLOUDIF_GITHUB_OAUTH_CLIENT_ID"
OAUTH_CLIENT_SECRET_ENV = "CLOUDIF_GITHUB_OAUTH_CLIENT_SECRET"
OAUTH_CLIENT_ID_FILE_ENV = "CLOUDIF_GITHUB_OAUTH_CLIENT_ID_FILE"
OAUTH_CLIENT_SECRET_FILE_ENV = "CLOUDIF_GITHUB_OAUTH_CLIENT_SECRET_FILE"
OAUTH_REDIRECT_ENV = "CLOUDIF_GITHUB_OAUTH_REDIRECT_URI"
OAUTH_SCOPES_ENV = "CLOUDIF_GITHUB_OAUTH_SCOPES"
OAUTH_TOKEN_URL_ENV = "CLOUDIF_GITHUB_OAUTH_TOKEN_URL"
OAUTH_AUTHORIZE_URL_ENV = "CLOUDIF_GITHUB_OAUTH_AUTHORIZE_URL"
OAUTH_PKCE_ENV = "CLOUDIF_GITHUB_OAUTH_PKCE"
OAUTH_VAULT_APP_SLUG = "_oauth-app"
OAUTH_VAULT_CACHE_TTL = 60.0
OAUTH_VAULT_NEGATIVE_TTL = 10.0
OAUTH_REFRESH_SKEW = 120
DEFAULT_OAUTH_TOKEN_URL = "https://github.com/login/oauth/access_token"
DEFAULT_OAUTH_AUTHORIZE_URL = "https://github.com/login/oauth/authorize"
DEFAULT_OAUTH_SCOPES = "repo read:user"
OAUTH_STATE_TTL = 900
OAUTH_SCOPE_RE = re.compile(r"^[A-Za-z0-9_:.-]{1,64}$")
OAUTH_CLIENT_ID_RE = re.compile(r"^[A-Za-z0-9._-]{4,96}$")

WEBHOOK_BASE_ENV = "CLOUDIF_GITHUB_WEBHOOK_BASE_URL"
DEFAULT_WEBHOOK_BASE = "https://cloudiff.duckdns.org"
WEBHOOK_EVENTS = ("push", "pull_request")

TRUTHY = frozenset({"1", "on", "true", "yes", "sim", "enabled"})
MANAGE_ROLES = frozenset({"owner", "admin", "developer", "maintainer", "write"})

OWNER_RE = re.compile(r"^[A-Za-z0-9](?:[A-Za-z0-9-]{0,38})$")
REPO_RE = re.compile(r"^[A-Za-z0-9._-]{1,100}$")
BRANCH_FORBIDDEN_RE = re.compile(r"[\x00-\x20~^:?*\[\\]|\.\.|@\{|//")
NUMERIC_RE = re.compile(r"^[0-9]{1,20}$")
SLUG_RE = re.compile(r"^[a-z0-9][a-z0-9-]{0,62}$")
TOKEN_RE = re.compile(r"^[A-Za-z0-9_./+-]{16,512}$")

CONFIG_ALLOW = (
    "repo_id", "full_name", "private", "default_branch", "scopes",
    "login", "verified_at", "webhook_events", "auth_mode", "oauth_client_id",
)
SECRET_KEYWORDS = ("token", "secret", "private_key", "password", "pem", "credential")

DEFAULT_TIMEOUT = 8.0

# ---------------------------------------------------------------------------
# Erros
# ---------------------------------------------------------------------------
class IntegrationError(Exception):
    """Erro de negócio da integração, com código estável e sem segredos."""

    def __init__(self, code: str, message: str, status: int = 400, detail: dict[str, Any] | None = None):
        super().__init__(message)
        self.code = str(code)
        self.message = str(message)
        self.status = int(status)
        self.detail = dict(detail or {})


class GitHubError(IntegrationError):
    """Erro normalizado da API do GitHub."""


# ---------------------------------------------------------------------------
# Utilidades gerais
# ---------------------------------------------------------------------------
def _truthy(value: Any) -> bool:
    return str(value or "").strip().lower() in TRUTHY


def _now() -> str:
    return dt.datetime.now(dt.timezone.utc).strftime("%Y-%m-%dT%H:%M:%SZ")


def _json_loads(raw: Any, default: Any = None) -> Any:
    if isinstance(raw, (dict, list)):
        return raw
    try:
        value = json.loads(str(raw or ""))
        return value if isinstance(value, (dict, list)) else (default if default is not None else {})
    except (TypeError, ValueError):
        return default if default is not None else {}


def _json_dumps(value: Any) -> str:
    return json.dumps(value, ensure_ascii=False, sort_keys=True, separators=(",", ":"))


def _sanitize_text(value: Any, limit: int = 240) -> str:
    text = str(value or "")
    text = re.sub(r"github_pat_[A-Za-z0-9_]+", "[credencial omitida]", text)
    text = re.sub(r"gh[pousr]_[A-Za-z0-9]+", "[credencial omitida]", text)
    text = re.sub(r"-----BEGIN [^-]+-----.*?-----END [^-]+-----", "[chave omitida]", text, flags=re.S)
    text = re.sub(r"[\x00-\x1f\x7f]+", " ", text).strip()
    return text[:limit]


def sanitize_config(config: Any) -> dict[str, Any]:
    """Mantém somente chaves públicas conhecidas (nunca segredo) no config_json."""
    src = config if isinstance(config, dict) else {}
    clean: dict[str, Any] = {}
    for key in CONFIG_ALLOW:
        if key not in src:
            continue
        value = src[key]
        if isinstance(value, (str, int, float, bool)) or isinstance(value, list):
            if isinstance(value, str):
                value = _sanitize_text(value, 300)
            clean[key] = value
    return clean


def _merge_config(con: sqlite3.Connection, slug: str, patch: dict[str, Any]) -> dict[str, Any]:
    row = _load_row(con, slug)
    current = sanitize_config(_json_loads(row.get("github_config_json"), {}))
    current.update({k: v for k, v in patch.items() if k in CONFIG_ALLOW})
    current = sanitize_config(current)
    return current


# ---------------------------------------------------------------------------
# Feature flag / configuração
# ---------------------------------------------------------------------------
def enabled() -> bool:
    return _truthy(os.environ.get(FLAG_ENV, ""))


def _vault_config() -> tuple[str, str, str]:
    url = str(os.environ.get(VAULT_URL_ENV) or "").strip().rstrip("/")
    token = str(os.environ.get(VAULT_TOKEN_ENV) or "").strip()
    prefix = str(os.environ.get(VAULT_PREFIX_ENV) or DEFAULT_VAULT_PREFIX).strip().strip("/")
    return url, token, prefix


def secret_store_configured() -> bool:
    url, token, _prefix = _vault_config()
    return bool(url and token)


def _read_secret_env(name: str, file_env: str) -> str:
    """Valor de env ou, se ausente, conteúdo de arquivo 0600 apontado por *_FILE."""
    value = str(os.environ.get(name) or "").strip()
    if value:
        return value
    path = str(os.environ.get(file_env) or "").strip()
    if not path:
        return ""
    try:
        with open(path, "r", encoding="utf-8") as handle:
            return handle.read().strip()
    except OSError:
        return ""


_OAUTH_VAULT_CACHE: dict[str, tuple[float, dict[str, str]]] = {}
_OAUTH_VAULT_LOCK = threading.Lock()


def _oauth_vault_app() -> dict[str, str]:
    """OAuth App cadastrado no OpenBao (fallback opcional quando não há env).

    Doc ``portal/github/_oauth-app`` (mesmo subtree da policy do portal) com
    ``client_id``/``client_secret``. Leitura com cache curto; falha do cofre
    não derruba o portal (retorna vazio e o fluxo fica "não configurado").
    """
    url, token, prefix = _vault_config()
    if not (url and token):
        return {}
    key = url + "|" + prefix
    now = time.time()
    with _OAUTH_VAULT_LOCK:
        hit = _OAUTH_VAULT_CACHE.get(key)
        if hit and hit[0] > now:
            return dict(hit[1])
    result: dict[str, str] = {}
    ttl = OAUTH_VAULT_NEGATIVE_TTL
    try:
        path = "%s/v1/%s/%s" % (url, prefix, OAUTH_VAULT_APP_SLUG)
        status, body = _vault_request("GET", path, token)
        data = body.get("data") if isinstance(body, dict) else None
        doc = data.get("data") if isinstance(data, dict) else None
        if status == 200 and isinstance(doc, dict):
            result = {
                "client_id": str(doc.get("client_id") or "").strip(),
                "client_secret": str(doc.get("client_secret") or "").strip(),
            }
            ttl = OAUTH_VAULT_CACHE_TTL
    except IntegrationError:
        ttl = OAUTH_VAULT_NEGATIVE_TTL
    with _OAUTH_VAULT_LOCK:
        _OAUTH_VAULT_CACHE[key] = (time.time() + ttl, dict(result))
    return result


def _oauth_clear_cache() -> None:
    with _OAUTH_VAULT_LOCK:
        _OAUTH_VAULT_CACHE.clear()


def _parse_oauth_scopes(raw: Any) -> list[str]:
    scopes: list[str] = []
    for item in re.split(r"[,\s]+", str(raw or "")):
        if item and OAUTH_SCOPE_RE.match(item) and item not in scopes:
            scopes.append(item)
    return scopes[:12]


def _oauth_config() -> dict[str, Any]:
    base = str(os.environ.get("CLOUDIF_PORTAL_PUBLIC_BASE_URL") or "").strip().rstrip("/")
    if not base:
        host = str(os.environ.get("CLOUDIF_PUBLIC_HOST") or "").strip()
        base = ("https://" + host) if host else "https://cloudiff.duckdns.org"
    client_id = _read_secret_env(OAUTH_CLIENT_ID_ENV, OAUTH_CLIENT_ID_FILE_ENV)
    client_secret = _read_secret_env(OAUTH_CLIENT_SECRET_ENV, OAUTH_CLIENT_SECRET_FILE_ENV)
    source = "env" if (client_id and client_secret) else "none"
    if not (client_id and client_secret):
        vault_app = _oauth_vault_app()
        if vault_app.get("client_id") and vault_app.get("client_secret"):
            client_id = vault_app["client_id"]
            client_secret = vault_app["client_secret"]
            source = "vault"
    scopes = _parse_oauth_scopes(str(os.environ.get(OAUTH_SCOPES_ENV) or "").strip() or DEFAULT_OAUTH_SCOPES)
    pkce_raw = str(os.environ.get(OAUTH_PKCE_ENV, "1")).strip().lower()
    return {
        "client_id": client_id,
        "client_secret": client_secret,
        "configured": bool(client_id and client_secret),
        "source": source,
        "redirect_uri": str(os.environ.get(OAUTH_REDIRECT_ENV) or "").strip(),
        "scopes": scopes or _parse_oauth_scopes(DEFAULT_OAUTH_SCOPES),
        "pkce": pkce_raw not in ("0", "off", "false", "no", "nao"),
        "token_url": str(os.environ.get(OAUTH_TOKEN_URL_ENV) or "").strip() or DEFAULT_OAUTH_TOKEN_URL,
        "authorize_url": str(os.environ.get(OAUTH_AUTHORIZE_URL_ENV) or "").strip() or DEFAULT_OAUTH_AUTHORIZE_URL,
        "base": base,
    }


def oauth_configured() -> bool:
    return bool(_oauth_config()["configured"])


def _oauth_endpoint_url(raw: str) -> str:
    if raw.startswith("https://"):
        return raw
    if _insecure_allowed() and raw.startswith("http://"):
        return raw
    raise IntegrationError("oauth_not_configured", "A URL do OAuth do GitHub é inválida.", 503)


def _oauth_redirect_uri(cfg: dict[str, Any], slug: str) -> str:
    """Redirect por projeto; ``{slug}`` é aceito num override de ambiente."""
    template = str(cfg.get("redirect_uri") or "").strip()
    quoted = urllib.parse.quote(slug, safe="")
    if template:
        return template.replace("{slug}", quoted)
    return (str(cfg["base"]).rstrip("/") + "/cloudiff/portal/api/projects/" + quoted
            + "/integrations/github/oauth/callback")


def _github_web_base() -> str:
    raw = str(os.environ.get(GH_WEB_ENV) or DEFAULT_GH_WEB).strip().rstrip("/")
    if not raw.startswith("https://") and not (_insecure_allowed() and raw.startswith("http://")):
        raise IntegrationError("github_not_configured", "A base web do GitHub é inválida.", 503)
    return raw


def _github_api_base() -> str:
    raw = str(os.environ.get(GH_API_ENV) or DEFAULT_GH_API).strip().rstrip("/")
    if raw.startswith("https://"):
        return raw
    if _insecure_allowed() and raw.startswith("http://"):
        return raw
    raise IntegrationError("github_not_configured", "A base da API do GitHub é inválida.", 503)


def _insecure_allowed() -> bool:
    return _truthy(os.environ.get(GH_INSECURE_ENV, ""))


def webhook_url(slug: str) -> str:
    base = str(os.environ.get(WEBHOOK_BASE_ENV) or DEFAULT_WEBHOOK_BASE).strip().rstrip("/")
    return base + "/cloudiff/internal/github-webhook/" + urllib.parse.quote(_slug(slug), safe="")


def _slug(value: Any) -> str:
    slug = str(value or "").strip()
    if not SLUG_RE.match(slug):
        raise IntegrationError("invalid_project", "Projeto inválido.", 400)
    return slug


# ---------------------------------------------------------------------------
# Banco (SQLite do portal) — colunas aditivas em project_integrations
# ---------------------------------------------------------------------------
PROJECT_INTEGRATION_COLUMNS: dict[str, str] = {
    "github_state": "TEXT NOT NULL DEFAULT ''",
    "github_mode": "TEXT NOT NULL DEFAULT ''",
    "github_owner": "TEXT NOT NULL DEFAULT ''",
    "github_repo": "TEXT NOT NULL DEFAULT ''",
    "github_branch": "TEXT NOT NULL DEFAULT ''",
    "github_app_id": "TEXT NOT NULL DEFAULT ''",
    "github_installation_id": "TEXT NOT NULL DEFAULT ''",
    "github_credential_ref": "TEXT NOT NULL DEFAULT ''",
    "github_webhook_secret_ref": "TEXT NOT NULL DEFAULT ''",
    "github_webhook_url": "TEXT NOT NULL DEFAULT ''",
    "github_credential_last4": "TEXT NOT NULL DEFAULT ''",
    "github_webhook_secret_last4": "TEXT NOT NULL DEFAULT ''",
    "github_login": "TEXT NOT NULL DEFAULT ''",
    "github_status": "TEXT NOT NULL DEFAULT ''",
    "github_message": "TEXT NOT NULL DEFAULT ''",
    "github_config_json": "TEXT NOT NULL DEFAULT '{}'",
    "github_updated_at": "TEXT NOT NULL DEFAULT ''",
    "github_updated_by": "TEXT NOT NULL DEFAULT ''",
    "github_oauth_token_type": "TEXT NOT NULL DEFAULT ''",
    "github_oauth_scopes": "TEXT NOT NULL DEFAULT ''",
    "github_oauth_connected_at": "TEXT NOT NULL DEFAULT ''",
    "github_oauth_expires_at": "TEXT NOT NULL DEFAULT ''",
    "github_oauth_refresh_expires_at": "TEXT NOT NULL DEFAULT ''",
    "github_oauth_has_refresh": "TEXT NOT NULL DEFAULT ''",
    "github_oauth_last_refresh_at": "TEXT NOT NULL DEFAULT ''",
}

_SCHEMA_READY: set[str] = set()
_SCHEMA_LOCK = threading.Lock()


def _db_path() -> str:
    return str(os.environ.get(DB_ENV) or DEFAULT_DB)


def _connect() -> sqlite3.Connection:
    con = sqlite3.connect(_db_path(), timeout=30.0)
    con.row_factory = sqlite3.Row
    con.execute("PRAGMA busy_timeout=8000")
    return con


def _columns(con: sqlite3.Connection, table: str) -> set[str]:
    try:
        rows = con.execute("PRAGMA table_info(%s)" % table).fetchall()
    except sqlite3.Error:
        return set()
    return {str(row[1]) for row in rows}


def _mark_ready() -> None:
    with _SCHEMA_LOCK:
        _SCHEMA_READY.add(_db_path())


def ensure_schema(con: sqlite3.Connection) -> None:
    """Migração idempotente: adiciona as colunas github_* em project_integrations."""
    existing = _columns(con, "project_integrations")
    if not existing:
        raise IntegrationError("schema_unavailable", "A tabela project_integrations não existe.", 503)
    added = False
    for name, ddl in PROJECT_INTEGRATION_COLUMNS.items():
        if name in existing:
            continue
        try:
            con.execute("ALTER TABLE project_integrations ADD COLUMN %s %s" % (name, ddl))
            added = True
        except sqlite3.Error as exc:
            if "duplicate column" not in str(exc).lower():
                raise
    if added:
        con.commit()


def _ensure_schema(con: sqlite3.Connection) -> None:
    key = _db_path()
    with _SCHEMA_LOCK:
        ready = key in _SCHEMA_READY
    if ready:
        return
    ensure_schema(con)
    _mark_ready()


def _load_row(con: sqlite3.Connection, slug: str) -> dict[str, Any]:
    try:
        row = con.execute("SELECT * FROM project_integrations WHERE project=?", (slug,)).fetchone()
    except sqlite3.Error:
        return {}
    return dict(row) if row else {}


def _load_project(con: sqlite3.Connection, slug: str, user: dict[str, Any]) -> dict[str, Any]:
    row = con.execute("SELECT slug, owner, tenant, repo_url FROM projects WHERE slug=?", (slug,)).fetchone()
    if not row:
        raise LookupError(slug)
    username = str(user.get("username") or "").strip().lower()
    groups = {str(g) for g in (user.get("groups") or [])}
    admin = bool(user.get("admin"))
    owner = str(row["owner"] or "").strip().lower()
    allowed = admin or (username and username == owner)
    manage = admin or (username and username == owner)
    for item in con.execute("SELECT subject_type, subject, role FROM project_acl WHERE slug=?", (slug,)).fetchall():
        kind = str(item["subject_type"] or "").strip().lower()
        subject = str(item["subject"] or "").strip()
        role = str(item["role"] or "").strip().lower()
        match = (kind == "user" and subject.lower() == username) or (kind == "group" and subject in groups)
        if match:
            allowed = True
            if role in MANAGE_ROLES:
                manage = True
    return {
        "slug": slug,
        "tenant": str(row["tenant"] or ""),
        "owner": owner,
        "allowed": bool(allowed),
        "manage": bool(manage),
    }


def _upsert_row(con: sqlite3.Connection, slug: str, tenant: str, fields: dict[str, Any]) -> None:
    clean = {k: v for k, v in fields.items() if k in PROJECT_INTEGRATION_COLUMNS}
    if not clean:
        return
    stamp = _now()
    row = _load_row(con, slug)
    if row:
        sets = ", ".join("%s=?" % key for key in clean)
        params = list(clean.values()) + [stamp, slug]
        con.execute("UPDATE project_integrations SET %s, updated_at=? WHERE project=?" % sets, params)
    else:
        base = {"project": slug, "tenant": tenant or "", "updated_at": stamp}
        base.update(clean)
        cols = ", ".join(base.keys())
        marks = ", ".join("?" for _ in base)
        con.execute("INSERT INTO project_integrations (%s) VALUES (%s)" % (cols, marks), list(base.values()))
    con.commit()


def _sanitize_obj(value: Any, depth: int = 0) -> Any:
    """Remove chaves sensíveis e sanitiza strings (para auditoria/logs)."""
    if depth > 6:
        return None
    if isinstance(value, dict):
        out: dict[str, Any] = {}
        for key, item in value.items():
            lowered = str(key).lower()
            if any(word in lowered for word in SECRET_KEYWORDS):
                continue
            if lowered in ("last4", "webhooksecretlast4", "credentiallast4"):
                out[str(key)] = _sanitize_text(item, 8)
                continue
            out[str(key)] = _sanitize_obj(item, depth + 1)
        return out
    if isinstance(value, (list, tuple)):
        return [_sanitize_obj(item, depth + 1) for item in list(value)[:50]]
    if isinstance(value, str):
        return _sanitize_text(value, 300)
    if isinstance(value, (int, float, bool)) or value is None:
        return value
    return _sanitize_text(value, 300)


def _audit(con: sqlite3.Connection, slug: str, actor: str, action: str, outcome: str,
           message: str = "", request: dict[str, Any] | None = None,
           response: dict[str, Any] | None = None) -> None:
    try:
        con.execute(
            "INSERT INTO project_audit(actor, project, action, status, message, request_json, response_json) "
            "VALUES (?,?,?,?,?,?,?)",
            (actor or "", slug, "github_integration." + action, outcome, _sanitize_text(message, 300),
             _json_dumps(_sanitize_obj(request or {}) or {}), _json_dumps(_sanitize_obj(response or {}) or {})),
        )
        con.commit()
    except sqlite3.Error:
        pass


# ---------------------------------------------------------------------------
# OpenBao KV v2 (somente o subtree portal/github/<slug>)
# ---------------------------------------------------------------------------
def _secret_ref(slug: str) -> str:
    return "secret://credentials/portal/github/" + slug


def _vault_request(method: str, url: str, token: str, payload: dict[str, Any] | None = None,
                   timeout: float = DEFAULT_TIMEOUT) -> tuple[int, dict[str, Any]]:
    data = _json_dumps(payload).encode("utf-8") if payload is not None else None
    headers = {"X-Vault-Token": token, "Accept": "application/json"}
    if data is not None:
        headers["Content-Type"] = "application/json"
    req = urllib.request.Request(url, data=data, method=method, headers=headers)
    try:
        with urllib.request.urlopen(req, timeout=timeout) as resp:
            raw = resp.read().decode("utf-8", "replace")
            return resp.status, (_json_loads(raw, {}) if raw.strip() else {})
    except urllib.error.HTTPError as exc:
        raw = exc.read().decode("utf-8", "replace")
        if exc.code == 404:
            return 404, {}
        if exc.code in (400, 422):
            raise IntegrationError("secret_store_rejected",
                                   "O OpenBao recusou a gravação do segredo.", 502)
        if exc.code == 403:
            raise IntegrationError("secret_store_denied",
                                   "O OpenBao recusou a credencial de serviço do portal.", 503)
        raise IntegrationError("secret_store_unavailable",
                               "Não foi possível falar com o OpenBao agora.", 503)
    except (urllib.error.URLError, TimeoutError, OSError):
        raise IntegrationError("secret_store_unavailable",
                               "Não foi possível falar com o OpenBao agora.", 503)


def _vault_ready() -> tuple[str, str, str]:
    url, token, prefix = _vault_config()
    if not url or not token:
        raise IntegrationError("secret_store_unconfigured",
                               "O cofre OpenBao não está configurado no servidor.", 503)
    return url, token, prefix


def vault_get_doc(slug: str) -> tuple[dict[str, Any] | None, int]:
    url, token, prefix = _vault_ready()
    path = "%s/v1/%s/%s" % (url, prefix, urllib.parse.quote(slug, safe=""))
    status, body = _vault_request("GET", path, token)
    if status == 404:
        return None, 0
    data = body.get("data") if isinstance(body, dict) else None
    doc = data.get("data") if isinstance(data, dict) else None
    meta = data.get("metadata") if isinstance(data, dict) else None
    version = int((meta or {}).get("version") or 0)
    return (dict(doc) if isinstance(doc, dict) else {}), version


def vault_put_doc(slug: str, data: dict[str, Any], cas: int | None = None) -> int:
    url, token, prefix = _vault_ready()
    path = "%s/v1/%s/%s" % (url, prefix, urllib.parse.quote(slug, safe=""))
    payload: dict[str, Any] = {"data": data}
    if cas is not None:
        payload["options"] = {"cas": int(cas)}
    _status, body = _vault_request("POST", path, token, payload)
    try:
        return int(((body.get("data") or {}).get("version")) or 0)
    except (TypeError, ValueError):
        return 0


def vault_delete_doc(slug: str) -> None:
    url, token, prefix = _vault_ready()
    qslug = urllib.parse.quote(slug, safe="")
    for path in ("%s/v1/%s/%s" % (url, prefix, qslug),
                 "%s/v1/%s/%s" % (url, prefix.replace("/data/", "/metadata/", 1), qslug)):
        status, _body = _vault_request("DELETE", path, token)
        if status not in (200, 204, 404):
            raise IntegrationError("secret_store_unavailable",
                                   "Não foi possível remover o segredo do OpenBao.", 503)


def vault_update_doc(slug: str, updates: dict[str, Any], remove: tuple[str, ...] = ()) -> int:
    """Read-modify-write com CAS; nunca devolve valores ao chamador."""
    last_error: IntegrationError | None = None
    for _attempt in range(2):
        doc, version = vault_get_doc(slug)
        current = dict(doc or {})
        current.update(updates)
        for key in remove:
            current.pop(key, None)
        if not current:
            vault_delete_doc(slug)
            return 0
        try:
            return vault_put_doc(slug, current, cas=version if doc else 0)
        except IntegrationError as exc:
            last_error = exc
            if exc.code == "secret_store_rejected":
                continue
            raise
    raise last_error or IntegrationError("secret_store_unavailable",
                                         "Não foi possível gravar o segredo no OpenBao.", 503)


# ---------------------------------------------------------------------------
# GitHub API (stdlib; token somente no header)
# ---------------------------------------------------------------------------
class _NoRedirect(urllib.request.HTTPRedirectHandler):
    def redirect_request(self, req, fp, code, msg, headers, newurl):  # noqa: D401
        return None


def _gh_request(method: str, path: str, token: str | None = None,
                body: dict[str, Any] | None = None, *,
                auth: str | None = None, timeout: float = DEFAULT_TIMEOUT) -> tuple[Any, dict[str, str]]:
    base = _github_api_base()
    url = base + path
    data = _json_dumps(body).encode("utf-8") if body is not None else None
    headers = {
        "Accept": "application/vnd.github+json",
        "X-GitHub-Api-Version": "2022-11-28",
        "User-Agent": "cloudif-portal-github/1",
    }
    if token:
        headers["Authorization"] = "Bearer " + token
    if data is not None:
        headers["Content-Type"] = "application/json"
    req = urllib.request.Request(url, data=data, method=method, headers=headers)
    opener = urllib.request.build_opener(_NoRedirect) if auth == "none" else urllib.request.build_opener()
    try:
        with opener.open(req, timeout=timeout) as resp:
            raw = resp.read(8 * 1024 * 1024)
            payload = _json_loads(raw.decode("utf-8", "replace"), {}) if raw else {}
            lower = {str(k).lower(): str(v) for k, v in resp.headers.items()}
            return payload, lower
    except urllib.error.HTTPError as exc:
        try:
            err_body = _json_loads(exc.read().decode("utf-8", "replace"), {})
        except Exception:
            err_body = {}
        message = ""
        if isinstance(err_body, dict):
            message = str(err_body.get("message") or "")
        message = _sanitize_text(message, 180)
        if exc.code == 401:
            raise GitHubError("github_auth_failed", "O GitHub recusou a credencial (401).", 422)
        if exc.code == 403:
            if "rate limit" in message.lower():
                raise GitHubError("github_rate_limited", "Limite de requisições do GitHub atingido.", 429)
            raise GitHubError("github_forbidden", "O GitHub negou acesso ao recurso (403).", 422)
        if exc.code == 404:
            raise GitHubError("github_not_found", "Repositório ou recurso não encontrado no GitHub (404).", 422)
        if exc.code == 422:
            raise GitHubError("github_unprocessable", "O GitHub rejeitou a requisição (422).", 422)
        raise GitHubError("github_unavailable", "O GitHub respondeu HTTP %s." % exc.code, 502)
    except (urllib.error.URLError, TimeoutError, OSError):
        raise GitHubError("github_unavailable", "Não foi possível falar com a API do GitHub agora.", 502)


def _b64url(raw: bytes) -> str:
    return base64.urlsafe_b64encode(raw).rstrip(b"=").decode("ascii")


def _app_jwt(app_id: str, private_key_pem: str) -> str:
    try:
        from cryptography.hazmat.primitives import hashes, serialization
        from cryptography.hazmat.primitives.asymmetric import padding
    except Exception as exc:  # pragma: no cover - ambiente sem cryptography
        raise IntegrationError("github_app_unavailable",
                               "O suporte a GitHub App não está disponível neste servidor.", 503) from exc
    try:
        key = serialization.load_pem_private_key(str(private_key_pem or "").encode("utf-8"), password=None)
    except Exception as exc:
        raise IntegrationError("invalid_credential", "A chave privada do GitHub App é inválida.", 422) from exc
    now = int(time.time())
    header = _b64url(json.dumps({"alg": "RS256", "typ": "JWT"}, separators=(",", ":")).encode("utf-8"))
    payload = _b64url(json.dumps({"iat": now - 60, "exp": now + 540, "iss": str(app_id)},
                                 separators=(",", ":")).encode("utf-8"))
    signing_input = header + "." + payload
    try:
        signature = key.sign(signing_input.encode("ascii"), padding.PKCS1v15(), hashes.SHA256())
    except Exception as exc:
        raise IntegrationError("invalid_credential", "A chave privada do GitHub App é inválida.", 422) from exc
    return signing_input + "." + _b64url(signature)


def _installation_token(doc: dict[str, Any]) -> str:
    app_id = str(doc.get("app_id") or "").strip()
    installation_id = str(doc.get("installation_id") or "").strip()
    pem = str(doc.get("private_key_pem") or "")
    if not (NUMERIC_RE.match(app_id) and NUMERIC_RE.match(installation_id) and pem):
        raise IntegrationError("credential_missing",
                               "A credencial GitHub App está incompleta (App ID, Installation ID e chave).", 409)
    jwt = _app_jwt(app_id, pem)
    data, _headers = _gh_request("POST", "/app/installations/%s/access_tokens" % installation_id, token=jwt, body={})
    token = str((data or {}).get("token") or "")
    if not token:
        raise GitHubError("github_auth_failed", "O GitHub não emitiu token para a instalação informada.", 422)
    return token


def _parse_iso_epoch(raw: Any) -> float:
    text = str(raw or "").strip()
    if not text:
        return 0.0
    try:
        return dt.datetime.strptime(text, "%Y-%m-%dT%H:%M:%SZ").replace(tzinfo=dt.timezone.utc).timestamp()
    except ValueError:
        return 0.0


def _credential_token(slug: str, doc: dict[str, Any] | None, con: sqlite3.Connection | None = None,
                      actor: str = "", *, force_refresh: bool = False) -> str:
    """Token utilizável da credencial.

    Para ``mode=oauth`` com expiração: renova via ``refresh_token`` quando o
    token venceu ou está perto de vencer (``OAUTH_REFRESH_SKEW``). Sem
    ``refresh_token`` (ou com refresh vencido) levanta ``oauth_token_expired``
    para o usuário clicar em "Conectar com GitHub" novamente.
    """
    if not doc:
        raise IntegrationError("credential_missing", "Salve primeiro uma credencial válida.", 409)
    mode = str(doc.get("mode") or "").strip().lower()
    if mode == "app":
        return _installation_token(doc)
    token = str(doc.get("token") or "").strip()
    if not token:
        raise IntegrationError("credential_missing", "Salve primeiro uma credencial válida.", 409)
    if mode == "oauth":
        now = time.time()
        expires = _parse_iso_epoch(doc.get("token_expires_at"))
        refresh_expires = _parse_iso_epoch(doc.get("refresh_expires_at"))
        expired = bool(expires and now >= expires)
        expiring = bool(expires and now >= expires - OAUTH_REFRESH_SKEW)
        if force_refresh or expired or expiring:
            has_refresh = bool(str(doc.get("refresh_token") or "").strip())
            if not has_refresh or (refresh_expires and now >= refresh_expires):
                if expired or force_refresh:
                    raise IntegrationError(
                        "oauth_token_expired",
                        "A autorização OAuth expirou; clique em Conectar com GitHub novamente.", 409)
                return token
            if con is None:
                con = _connect()
                try:
                    return _credential_token(slug, doc, con, actor, force_refresh=force_refresh)
                finally:
                    con.close()
            try:
                token, _meta = _oauth_refresh(slug, doc, con, actor)
            except IntegrationError:
                if expired or force_refresh:
                    raise
                return token
            return token
    return token


def _github_user(token: str) -> dict[str, Any]:
    data, headers = _gh_request("GET", "/user", token=token)
    if not isinstance(data, dict) or not data.get("login"):
        raise GitHubError("github_auth_failed", "O GitHub não devolveu o usuário da credencial.", 422)
    scopes = [s for s in re.split(r"[,\s]+", headers.get("x-oauth-scopes", "")) if s]
    return {"login": str(data.get("login") or ""), "id": data.get("id"), "scopes": scopes}


def _normalize_repo(item: dict[str, Any]) -> dict[str, Any]:
    owner = item.get("owner") if isinstance(item.get("owner"), dict) else {}
    return {
        "fullName": str(item.get("full_name") or ""),
        "owner": str(owner.get("login") or str(item.get("full_name") or "").split("/")[0]),
        "name": str(item.get("name") or ""),
        "private": bool(item.get("private")),
        "defaultBranch": str(item.get("default_branch") or "main"),
        "updatedAt": str(item.get("updated_at") or ""),
    }


def _list_repos(token: str, *, installation: bool) -> list[dict[str, Any]]:
    path = "/installation/repositories?per_page=100" if installation else "/user/repos?per_page=100&sort=updated&affiliation=owner,collaborator,organization_member"
    data, _headers = _gh_request("GET", path, token=token)
    items = data.get("repositories") if isinstance(data, dict) and installation else data
    if not isinstance(items, list):
        items = []
    out = []
    for item in items[:200]:
        if isinstance(item, dict) and item.get("full_name"):
            out.append(_normalize_repo(item))
    return out


def _repo_info(token: str, owner: str, repo: str) -> dict[str, Any]:
    data, _headers = _gh_request("GET", "/repos/%s/%s" % (owner, repo), token=token)
    if not isinstance(data, dict) or not data.get("full_name"):
        raise GitHubError("github_not_found", "Repositório não encontrado no GitHub.", 422)
    info = _normalize_repo(data)
    info["repoId"] = data.get("id")
    perms = data.get("permissions") if isinstance(data.get("permissions"), dict) else {}
    info["permissions"] = {k: bool(v) for k, v in perms.items() if k in ("admin", "push", "pull", "maintain", "triage")}
    return info


def _branch_exists(token: str, owner: str, repo: str, branch: str) -> bool:
    try:
        data, _headers = _gh_request("GET", "/repos/%s/%s/branches/%s" % (owner, repo, urllib.parse.quote(branch, safe="")), token=token)
    except GitHubError as exc:
        if exc.code == "github_not_found":
            return False
        raise
    return bool(isinstance(data, dict) and data.get("name"))


def _list_branches(token: str, owner: str, repo: str, default_branch: str) -> list[dict[str, Any]]:
    data, _headers = _gh_request("GET", "/repos/%s/%s/branches?per_page=100" % (owner, repo), token=token)
    items = data if isinstance(data, list) else []
    return [{"name": str(item.get("name") or ""), "default": str(item.get("name") or "") == default_branch}
            for item in items[:200] if isinstance(item, dict) and item.get("name")]


def _validate_owner(value: Any) -> str:
    owner = str(value or "").strip()
    if not OWNER_RE.match(owner):
        raise IntegrationError("invalid_owner", "O owner do repositório é inválido.", 422)
    return owner


def _validate_repo(value: Any) -> str:
    repo = str(value or "").strip()
    if not REPO_RE.match(repo) or repo in (".", ".."):
        raise IntegrationError("invalid_repo", "O nome do repositório é inválido.", 422)
    return repo


def _validate_branch(value: Any) -> str:
    branch = str(value or "").strip()
    if not branch:
        return ""
    if (len(branch) > 120 or branch.startswith("/") or branch.endswith("/") or branch.endswith(".lock")
            or BRANCH_FORBIDDEN_RE.search(branch)):
        raise IntegrationError("invalid_branch", "O nome da branch é inválido.", 422)
    return branch


# ---------------------------------------------------------------------------
# OAuth direto do GitHub (G4): state de uso único + PKCE S256 + refresh
# ---------------------------------------------------------------------------
def _oauth_state_hash(state: str) -> str:
    return hashlib.sha256(str(state).encode("ascii", "ignore")).hexdigest()


def pkce_pair() -> tuple[str, str]:
    """(code_verifier, code_challenge S256): verifier 64 chars base64url."""
    verifier = secrets.token_urlsafe(48)
    challenge = _b64url(hashlib.sha256(verifier.encode("ascii")).digest())
    return verifier, challenge


def _oauth_start(con: sqlite3.Connection, slug: str, access: dict[str, Any],
                 user: dict[str, Any]) -> dict[str, Any]:
    actor = str(user.get("username") or "")
    cfg = _oauth_config()
    if not cfg["configured"]:
        raise IntegrationError("oauth_not_configured",
                               "OAuth app do GitHub não está configurado neste servidor; use PAT ou GitHub App.", 409)
    if not secret_store_configured():
        raise IntegrationError("secret_store_unconfigured",
                               "O cofre OpenBao não está configurado no servidor.", 503)
    authorize_base = _oauth_endpoint_url(str(cfg["authorize_url"]))
    token_base = _oauth_endpoint_url(str(cfg["token_url"]))
    _ = token_base  # valida cedo a URL de troca (mesma checagem de esquema)
    redirect_uri = _oauth_redirect_uri(cfg, slug)
    state = secrets.token_urlsafe(32)
    verifier, challenge = pkce_pair() if cfg["pkce"] else ("", "")
    now = time.time()
    expires_at = dt.datetime.fromtimestamp(now + OAUTH_STATE_TTL, dt.timezone.utc).strftime("%Y-%m-%dT%H:%M:%SZ")
    pending: dict[str, Any] = {
        "state_hash": _oauth_state_hash(state),
        "project": slug,
        "username": actor.lower(),
        "redirect_uri": redirect_uri,
        "client_id": cfg["client_id"],
        "created_at": _now(),
        "expires_at": expires_at,
    }
    if verifier:
        pending["code_verifier"] = verifier
        pending["pkce"] = "S256"
    version = vault_update_doc(slug, {"oauth_pending": pending, "updated_at": _now(), "updated_by": actor})
    _audit(con, slug, actor, "oauth_start", "ok", "fluxo OAuth iniciado (%s)" % ("PKCE S256" if verifier else "state"),
           {"flow": "pkce-s256" if verifier else "state", "clientId": cfg["client_id"]},
           {"secretRef": _secret_ref(slug), "version": version})
    params = {
        "client_id": cfg["client_id"],
        "redirect_uri": redirect_uri,
        "scope": " ".join(cfg["scopes"]),
        "state": state,
        "allow_signup": "false",
    }
    if challenge:
        params["code_challenge"] = challenge
        params["code_challenge_method"] = "S256"
    query = urllib.parse.urlencode(params, quote_via=urllib.parse.quote)
    return {
        "ok": True,
        "authorizeUrl": authorize_base + "?" + query,
        "redirectUri": redirect_uri,
        "flow": "pkce-s256" if challenge else "state",
        "oauthClientId": cfg["client_id"],
        "scopes": cfg["scopes"],
        "secretValuesIncluded": False,
    }


def _parse_oauth_token_body(raw: bytes) -> dict[str, Any]:
    text = (raw or b"").decode("utf-8", "replace").strip()
    if not text:
        return {}
    if text.startswith("{"):
        loaded = _json_loads(text, {})
        return loaded if isinstance(loaded, dict) else {}
    if "=" in text:
        return {key: (values or [""])[0] for key, values in urllib.parse.parse_qs(text, keep_blank_values=True).items()}
    return {}


def _oauth_token_request(cfg: dict[str, Any], payload: dict[str, str], *, flow: str = "exchange") -> dict[str, Any]:
    """POST form-encoded no endpoint de token do GitHub (troca ou refresh)."""
    url = _oauth_endpoint_url(str(cfg["token_url"]))
    request = urllib.request.Request(
        url,
        data=urllib.parse.urlencode(payload).encode("ascii"),
        method="POST",
        headers={
            "Accept": "application/json",
            "Content-Type": "application/x-www-form-urlencoded",
            "User-Agent": "cloudif-portal-github/1",
        },
    )
    error_code = "oauth_refresh_failed" if flow == "refresh" else "oauth_exchange_failed"
    error_status = 409 if flow == "refresh" else 422
    try:
        with urllib.request.urlopen(request, timeout=DEFAULT_TIMEOUT) as resp:
            raw = resp.read(65536)
    except urllib.error.HTTPError as exc:
        try:
            raw = exc.read(65536) or b""
        except Exception:
            raw = b""
        if int(exc.code) in (400, 401):
            parsed = _parse_oauth_token_body(raw)
            github_error = _sanitize_text(parsed.get("error") or "", 60)
            message = ("A autorização OAuth expirou ou foi revogada; clique em Conectar com GitHub novamente."
                       if flow == "refresh" else "O GitHub recusou o código de autorização; refaça a conexão.")
            raise GitHubError(error_code, message, error_status,
                              {"githubError": github_error} if github_error else None)
        raise GitHubError("github_unavailable", "O GitHub respondeu HTTP %s na troca do token." % int(exc.code), 502)
    except (urllib.error.URLError, TimeoutError, OSError):
        raise GitHubError("github_unavailable", "Não foi possível falar com o GitHub agora.", 502)
    parsed = _parse_oauth_token_body(raw)
    if parsed.get("error") and not parsed.get("access_token"):
        github_error = _sanitize_text(parsed.get("error") or "", 60)
        message = ("A autorização OAuth expirou ou foi revogada; clique em Conectar com GitHub novamente."
                   if flow == "refresh" else "O GitHub recusou o código de autorização; refaça a conexão.")
        raise GitHubError(error_code, message, error_status,
                          {"githubError": github_error} if github_error else None)
    if not str(parsed.get("access_token") or "").strip():
        message = ("O GitHub não devolveu um token ao renovar; clique em Conectar com GitHub novamente."
                   if flow == "refresh" else "O GitHub não devolveu um token de acesso; refaça a conexão.")
        raise GitHubError(error_code, message, error_status)
    return parsed


def _oauth_exchange(cfg: dict[str, Any], code: str, redirect_uri: str, code_verifier: str = "") -> dict[str, Any]:
    payload = {
        "client_id": cfg["client_id"],
        "client_secret": cfg["client_secret"],
        "code": str(code or ""),
    }
    if redirect_uri:
        payload["redirect_uri"] = redirect_uri
    if code_verifier and cfg.get("pkce"):
        payload["code_verifier"] = code_verifier
    return _oauth_token_request(cfg, payload, flow="exchange")


def _oauth_token_meta(parsed: dict[str, Any], *, now: float | None = None) -> dict[str, Any]:
    """Normaliza a resposta de token (expiração/refresh) sem expor valores."""
    import math
    stamp_now = time.time() if now is None else float(now)

    def _stamp(seconds: Any) -> str:
        try:
            value = float(seconds)
        except (TypeError, ValueError):
            return ""
        if not math.isfinite(value) or value <= 0:
            return ""
        return dt.datetime.fromtimestamp(stamp_now + min(value, 366 * 86400), dt.timezone.utc).strftime("%Y-%m-%dT%H:%M:%SZ")

    scopes = [s for s in re.split(r"[,\s]+", str(parsed.get("scope") or "")) if s and OAUTH_SCOPE_RE.match(s)]
    return {
        "token": str(parsed.get("access_token") or "").strip(),
        "token_type": str(parsed.get("token_type") or "bearer").strip()[:32] or "bearer",
        "scopes": scopes[:12],
        "token_expires_at": _stamp(parsed.get("expires_in")),
        "refresh_token": str(parsed.get("refresh_token") or "").strip(),
        "refresh_expires_at": _stamp(parsed.get("refresh_token_expires_in")),
    }


def _oauth_refresh(slug: str, doc: dict[str, Any], con: sqlite3.Connection, actor: str) -> tuple[str, dict[str, Any]]:
    """Renova o access token OAuth com grant_type=refresh_token.

    Atualiza OpenBao + colunas github_oauth_* em project_integrations e audita.
    Devolve (novo_token, meta). Nunca devolve valores ao chamador além do token.
    """
    cfg = _oauth_config()
    if not cfg["configured"]:
        raise IntegrationError("oauth_not_configured",
                               "OAuth app do GitHub não está configurado neste servidor; reconecte ou use PAT/App.", 409)
    refresh_token = str(doc.get("refresh_token") or "").strip()
    if not refresh_token:
        raise IntegrationError("oauth_token_expired",
                               "A autorização OAuth expirou; clique em Conectar com GitHub novamente.", 409)
    refresh_expires = _parse_iso_epoch(doc.get("refresh_expires_at"))
    if refresh_expires and time.time() >= refresh_expires:
        raise IntegrationError("oauth_token_expired",
                               "A autorização OAuth expirou; clique em Conectar com GitHub novamente.", 409)
    parsed = _oauth_token_request(cfg, {
        "client_id": cfg["client_id"],
        "client_secret": cfg["client_secret"],
        "grant_type": "refresh_token",
        "refresh_token": refresh_token,
    }, flow="refresh")
    meta = _oauth_token_meta(parsed)
    if not meta["refresh_token"]:
        meta["refresh_token"] = refresh_token
        meta["refresh_expires_at"] = str(doc.get("refresh_expires_at") or "")
    if not meta["scopes"]:
        meta["scopes"] = [str(s) for s in (doc.get("scopes") or []) if isinstance(s, str)][:12]
    now = _now()
    updates = {
        "mode": "oauth",
        "token": meta["token"],
        "token_type": meta["token_type"] or "bearer",
        "scopes": meta["scopes"],
        "token_expires_at": meta["token_expires_at"],
        "refresh_token": meta["refresh_token"],
        "refresh_expires_at": meta["refresh_expires_at"],
        "oauth_client_id": cfg["client_id"],
        "oauth_refreshed_at": now,
        "updated_at": now,
        "updated_by": actor,
    }
    version = vault_update_doc(slug, updates)
    row = _load_row(con, slug)
    login = str(row.get("github_login") or doc.get("github_login") or "")
    cfg_json = _merge_config(con, slug, {"auth_mode": "oauth", "scopes": meta["scopes"],
                                          "login": login, "verified_at": now,
                                          "oauth_client_id": cfg["client_id"]})
    _upsert_row(con, slug, str(row.get("tenant") or ""), {
        "github_login": login,
        "github_credential_ref": _secret_ref(slug),
        "github_credential_last4": meta["token"][-4:],
        "github_oauth_token_type": meta["token_type"] or "bearer",
        "github_oauth_scopes": " ".join(meta["scopes"]),
        "github_oauth_expires_at": meta["token_expires_at"],
        "github_oauth_refresh_expires_at": meta["refresh_expires_at"],
        "github_oauth_has_refresh": "1" if meta["refresh_token"] else "",
        "github_oauth_last_refresh_at": now,
        "github_config_json": _json_dumps(cfg_json),
        "github_status": "token_refreshed",
        "github_message": "Token OAuth renovado e guardado no OpenBao (v%s)." % version,
        "github_updated_at": now,
        "github_updated_by": actor,
    })
    _audit(con, slug, actor, "oauth_refresh", "ok", "token OAuth renovado no OpenBao",
           {"mode": "oauth"}, {"secretRef": _secret_ref(slug), "version": version,
                               "expiresAt": meta["token_expires_at"], "hasRefresh": bool(meta["refresh_token"])})
    return meta["token"], meta


def _oauth_portal_target(slug: str, status: str, reason: str = "", login: str = "") -> str:
    cfg = _oauth_config()
    params = {"tab": "publicacao", "project": slug, "open": "integrations", "ghoauth": status}
    if reason:
        params["ghreason"] = reason
    if login:
        params["ghlogin"] = login[:39]
    return str(cfg["base"]).rstrip("/") + "/cloudiff/portal/?" + urllib.parse.urlencode(params)


# ---------------------------------------------------------------------------
# Visão pública / estado (nunca lê o valor do segredo)
# ---------------------------------------------------------------------------
def _state_from_row(row: dict[str, Any], access: dict[str, Any], slug: str) -> dict[str, Any]:
    state = str(row.get("github_state") or "").strip() or "not_configured"
    cfg = sanitize_config(_json_loads(row.get("github_config_json"), {}))
    ocfg = _oauth_config()
    mode = str(row.get("github_mode") or "")
    credential_configured = bool(row.get("github_credential_ref"))
    oauth_connected = bool(mode == "oauth" and credential_configured)
    expires_at = str(row.get("github_oauth_expires_at") or "")
    refresh_expires_at = str(row.get("github_oauth_refresh_expires_at") or "")
    now = time.time()
    expires_epoch = _parse_iso_epoch(expires_at)
    refresh_epoch = _parse_iso_epoch(refresh_expires_at)
    expired = bool(expires_epoch and now >= expires_epoch)
    expires_soon = bool(expires_epoch and not expired and now >= expires_epoch - OAUTH_REFRESH_SKEW)
    has_refresh = str(row.get("github_oauth_has_refresh") or "") == "1"
    refresh_expired = bool(refresh_epoch and now >= refresh_epoch)
    try:
        revoke_url = _github_web_base() + "/settings/applications"
    except IntegrationError:
        revoke_url = "https://github.com/settings/applications"
    return {
        "ok": True,
        "project": slug,
        "canManage": bool(access.get("manage")),
        "canView": True,
        "enabled": enabled(),
        "oauthConfigured": bool(ocfg["configured"]),
        "oauthClientId": str(ocfg["client_id"] or ""),
        "oauthSource": str(ocfg["source"] or "none"),
        "oauthFlow": "pkce-s256" if ocfg["pkce"] else "state",
        "secretStoreConfigured": secret_store_configured(),
        "integration": {
            "state": state,
            "mode": mode,
            "owner": str(row.get("github_owner") or ""),
            "repo": str(row.get("github_repo") or ""),
            "branch": str(row.get("github_branch") or ""),
            "appId": str(row.get("github_app_id") or ""),
            "installationId": str(row.get("github_installation_id") or ""),
            "login": str(row.get("github_login") or ""),
            "credentialConfigured": credential_configured,
            "credentialRef": str(row.get("github_credential_ref") or ""),
            "credentialLast4": str(row.get("github_credential_last4") or ""),
            "webhookSecretConfigured": bool(row.get("github_webhook_secret_ref")),
            "webhookSecretLast4": str(row.get("github_webhook_secret_last4") or ""),
            "webhookUrl": str(row.get("github_webhook_url") or webhook_url(slug)),
            "status": str(row.get("github_status") or ""),
            "message": str(row.get("github_message") or ""),
            "updatedAt": str(row.get("github_updated_at") or row.get("updated_at") or ""),
            "updatedBy": str(row.get("github_updated_by") or ""),
            "config": cfg,
        },
        "oauth": {
            "configured": bool(ocfg["configured"]),
            "clientId": str(ocfg["client_id"] or ""),
            "source": str(ocfg["source"] or "none"),
            "pkce": bool(ocfg["pkce"]),
            "scopesRequested": list(ocfg["scopes"]),
            "connected": oauth_connected,
            "login": str(row.get("github_login") or "") if oauth_connected else "",
            "scopes": [s for s in str(row.get("github_oauth_scopes") or "").split() if s],
            "tokenType": str(row.get("github_oauth_token_type") or ""),
            "connectedAt": str(row.get("github_oauth_connected_at") or ""),
            "expiresAt": expires_at,
            "refreshExpiresAt": refresh_expires_at,
            "hasRefresh": has_refresh,
            "expired": bool(oauth_connected and expired),
            "expiresSoon": bool(oauth_connected and expires_soon),
            "refreshExpired": bool(has_refresh and refresh_expired),
            "lastRefreshAt": str(row.get("github_oauth_last_refresh_at") or ""),
            "reauthorizeRequired": bool(oauth_connected and expired and (not has_refresh or refresh_expired)),
            "revokeUrl": revoke_url,
        },
        "webhookEvents": list(WEBHOOK_EVENTS),
        "secretValuesIncluded": False,
    }


def _state(con: sqlite3.Connection, slug: str, access: dict[str, Any]) -> dict[str, Any]:
    return _state_from_row(_load_row(con, slug), access, slug)


# ---------------------------------------------------------------------------
# Operações de escrita
# ---------------------------------------------------------------------------
def _op_connect(con: sqlite3.Connection, slug: str, access: dict[str, Any], actor: str,
                payload: dict[str, Any]) -> dict[str, Any]:
    mode = str(payload.get("mode") or "").strip().lower()
    if mode not in ("pat", "oauth", "app"):
        raise IntegrationError("invalid_mode", "Escolha um modo de credencial válido (PAT, OAuth ou GitHub App).", 422)
    if not secret_store_configured():
        raise IntegrationError("secret_store_unconfigured", "O cofre OpenBao não está configurado no servidor.", 503)
    doc, _version = vault_get_doc(slug)
    base_doc = dict(doc or {})
    updates: dict[str, Any] = {"mode": mode, "updated_at": _now(), "updated_by": actor}
    remove: tuple[str, ...] = ()
    fields: dict[str, Any] = {"github_mode": mode}
    if mode == "app":
        app_id = str(payload.get("appId") or payload.get("app_id") or "").strip()
        installation_id = str(payload.get("installationId") or payload.get("installation_id") or "").strip()
        pem = str(payload.get("privateKey") or payload.get("private_key") or "")
        if not NUMERIC_RE.match(app_id) or not NUMERIC_RE.match(installation_id) or "BEGIN" not in pem or "PRIVATE KEY" not in pem:
            raise IntegrationError("invalid_credential",
                                   "Informe App ID, Installation ID e a chave privada PEM do GitHub App.", 422)
        probe = {"mode": "app", "app_id": app_id, "installation_id": installation_id, "private_key_pem": pem}
        token = _installation_token(probe)
        info = _github_user_via_installation(token)
        updates.update({"app_id": app_id, "installation_id": installation_id,
                        "private_key_pem": pem, "github_login": info["login"]})
        remove = ("token",)
        fields.update({"github_app_id": app_id, "github_installation_id": installation_id,
                       "github_login": info["login"], "github_credential_last4": ""})
        last4 = ""
        login = info["login"]
    else:
        token = str(payload.get("token") or "").strip()
        if not TOKEN_RE.match(token):
            raise IntegrationError("invalid_credential", "O token do GitHub é inválido.", 422)
        info = _github_user(token)
        login = info["login"]
        last4 = token[-4:]
        updates.update({"token": token, "github_login": login})
        remove = ("private_key_pem",)
        fields.update({"github_login": login, "github_credential_last4": last4,
                       "github_app_id": "", "github_installation_id": ""})
    version = vault_update_doc(slug, updates, remove=tuple(sorted(set(remove) | {
        "refresh_token", "token_expires_at", "refresh_expires_at", "oauth_pending"})))
    cfg = _merge_config(con, slug, {"auth_mode": mode, "login": login})
    if mode != "oauth":
        cfg.pop("oauth_client_id", None)
    fields.update({
        "github_credential_ref": _secret_ref(slug),
        "github_credential_last4": last4,
        "github_webhook_url": webhook_url(slug),
        "github_config_json": _json_dumps(cfg),
        "github_oauth_token_type": "",
        "github_oauth_scopes": "",
        "github_oauth_connected_at": "",
        "github_oauth_expires_at": "",
        "github_oauth_refresh_expires_at": "",
        "github_oauth_has_refresh": "",
        "github_oauth_last_refresh_at": "",
        "github_status": "credential_saved",
        "github_message": "Credencial validada e guardada no OpenBao (v%s)." % version,
        "github_updated_at": _now(),
        "github_updated_by": actor,
    })
    row = _load_row(con, slug)
    if str(row.get("github_state") or "") in ("", "not_configured", "disconnected"):
        fields["github_state"] = "credential_saved"
    _upsert_row(con, slug, access.get("tenant") or "", fields)
    _audit(con, slug, actor, "connect", "ok", "credencial %s guardada no OpenBao" % mode,
           {"mode": mode, "login": login}, {"secretRef": _secret_ref(slug), "version": version})
    return _state(con, slug, access)


def _github_user_via_installation(token: str) -> dict[str, Any]:
    """Usuário/instalação dona do token de instalação (GET /user funciona para instalação? não).

    A API de instalação não expõe /user; usamos /installation/repositories e o
    login do owner do primeiro repositório como identificação estável.
    """
    try:
        data, _headers = _gh_request("GET", "/installation/repositories?per_page=1", token=token)
        items = data.get("repositories") if isinstance(data, dict) else None
        if isinstance(items, list) and items:
            owner = (items[0].get("owner") or {}).get("login") if isinstance(items[0], dict) else ""
            if owner:
                return {"login": str(owner), "id": None, "scopes": []}
    except GitHubError:
        pass
    return {"login": "", "id": None, "scopes": []}


def _op_repo(con: sqlite3.Connection, slug: str, access: dict[str, Any], actor: str,
             payload: dict[str, Any]) -> dict[str, Any]:
    owner = _validate_owner(payload.get("owner"))
    repo = _validate_repo(payload.get("repo"))
    branch = _validate_branch(payload.get("branch"))
    doc, _version = vault_get_doc(slug)
    if not doc:
        raise IntegrationError("credential_missing", "Salve primeiro uma credencial válida.", 409)
    token = _credential_token(slug, doc, con, actor)
    info = _repo_info(token, owner, repo)
    if not branch:
        branch = str(info.get("defaultBranch") or "main")
    if branch != info.get("defaultBranch") and not _branch_exists(token, owner, repo, branch):
        raise IntegrationError("branch_not_found", "A branch informada não existe no repositório.", 422)
    cfg = _merge_config(con, slug, {
        "repo_id": info.get("repoId"),
        "full_name": info.get("fullName") or (owner + "/" + repo),
        "private": bool(info.get("private")),
        "default_branch": str(info.get("defaultBranch") or branch),
    })
    fields = {
        "github_owner": owner,
        "github_repo": repo,
        "github_branch": branch,
        "github_webhook_url": webhook_url(slug),
        "github_config_json": _json_dumps(cfg),
        "github_status": "repo_saved",
        "github_message": "Repositório %s/%s e branch %s validados." % (owner, repo, branch),
        "github_updated_at": _now(),
        "github_updated_by": actor,
    }
    row = _load_row(con, slug)
    if str(row.get("github_state") or "") in ("", "not_configured", "disconnected", "credential_saved"):
        fields["github_state"] = "configured"
    _upsert_row(con, slug, access.get("tenant") or "", fields)
    _audit(con, slug, actor, "repo", "ok", "repositório %s/%s branch %s validados" % (owner, repo, branch),
           {"owner": owner, "repo": repo, "branch": branch},
           {"fullName": info.get("fullName"), "defaultBranch": info.get("defaultBranch")})
    return _state(con, slug, access)


def _op_webhook(con: sqlite3.Connection, slug: str, access: dict[str, Any], actor: str,
                payload: dict[str, Any]) -> dict[str, Any]:
    action = str(payload.get("action") or "generate").strip().lower()
    if action == "set":
        secret = str(payload.get("secret") or "")
        if not 16 <= len(secret) <= 128 or re.search(r"[\x00-\x20\x7f]", secret):
            raise IntegrationError("invalid_webhook_secret",
                                   "O segredo do webhook precisa ter entre 16 e 128 caracteres.", 422)
    elif action == "generate":
        secret = secrets.token_urlsafe(32)
    else:
        raise IntegrationError("invalid_action", "Ação de webhook inválida.", 400)
    if not secret_store_configured():
        raise IntegrationError("secret_store_unconfigured", "O cofre OpenBao não está configurado no servidor.", 503)
    version = vault_update_doc(slug, {
        "webhook_secret": secret,
        "webhook_secret_sha256": hashlib.sha256(secret.encode("utf-8")).hexdigest(),
        "webhook_updated_at": _now(),
        "webhook_updated_by": actor,
        "updated_at": _now(),
        "updated_by": actor,
    })
    cfg = _merge_config(con, slug, {"webhook_events": list(WEBHOOK_EVENTS)})
    fields = {
        "github_webhook_secret_ref": _secret_ref(slug) + "#webhook_secret",
        "github_webhook_secret_last4": secret[-4:],
        "github_webhook_url": webhook_url(slug),
        "github_config_json": _json_dumps(cfg),
        "github_status": "webhook_saved",
        "github_message": "Segredo do webhook guardado no OpenBao (v%s)." % version,
        "github_updated_at": _now(),
        "github_updated_by": actor,
    }
    _upsert_row(con, slug, access.get("tenant") or "", fields)
    _audit(con, slug, actor, "webhook", "ok", "segredo do webhook atualizado (%s)" % action,
           {"action": action}, {"version": version, "last4": secret[-4:]})
    return _state(con, slug, access)


def _op_test(con: sqlite3.Connection, slug: str, access: dict[str, Any], actor: str) -> dict[str, Any]:
    doc, _version = vault_get_doc(slug)
    if not doc:
        raise IntegrationError("credential_missing", "Salve primeiro uma credencial válida.", 409)
    token = _credential_token(slug, doc, con, actor)
    info = _github_user(token) if str(doc.get("mode") or "") != "app" else _github_user_via_installation(token)
    row = _load_row(con, slug)
    owner = str(row.get("github_owner") or "")
    repo = str(row.get("github_repo") or "")
    branch = str(row.get("github_branch") or "")
    repo_info = None
    branch_ok = False
    if owner and repo:
        repo_info = _repo_info(token, owner, repo)
        if not branch:
            branch = str(repo_info.get("defaultBranch") or "main")
        branch_ok = bool(branch == repo_info.get("defaultBranch") or _branch_exists(token, owner, repo, branch))
    cfg = _merge_config(con, slug, {
        "scopes": info.get("scopes") or [],
        "login": info.get("login") or str(row.get("github_login") or ""),
        "verified_at": _now(),
        "full_name": (repo_info or {}).get("fullName") or str((_json_loads(row.get("github_config_json"), {}) or {}).get("full_name") or ""),
        "private": bool((repo_info or {}).get("private")),
        "default_branch": str((repo_info or {}).get("defaultBranch") or branch or ""),
    })
    ok = bool(info.get("login") and (not owner or not repo or branch_ok))
    message = ("Conexão validada: GitHub %s · %s/%s · branch %s." % (
        info.get("login") or "-", owner or "-", repo or "-", branch or "-")) if ok else "Conexão sem repositório ou branch validada."
    _upsert_row(con, slug, access.get("tenant") or "", {
        "github_login": info.get("login") or str(row.get("github_login") or ""),
        "github_branch": branch or str(row.get("github_branch") or ""),
        "github_config_json": _json_dumps(cfg),
        "github_status": "verified" if ok else "error",
        "github_message": message,
        "github_updated_at": _now(),
        "github_updated_by": actor,
    })
    _audit(con, slug, actor, "test", "ok" if ok else "error", message,
           {"owner": owner, "repo": repo, "branch": branch}, {"login": info.get("login"), "branchExists": branch_ok})
    return {
        "ok": ok,
        **(_state(con, slug, access) if ok else {}),
        "login": info.get("login") or "",
        "scopes": info.get("scopes") or [],
        "repo": {"fullName": (repo_info or {}).get("fullName") or "", "private": bool((repo_info or {}).get("private")),
                 "defaultBranch": (repo_info or {}).get("defaultBranch") or ""} if repo_info else None,
        "branch": {"name": branch, "exists": bool(branch_ok)} if owner and repo else None,
        "secretValuesIncluded": False,
    }


def _op_activate(con: sqlite3.Connection, slug: str, access: dict[str, Any], actor: str) -> dict[str, Any]:
    row = _load_row(con, slug)
    missing = []
    if not row.get("github_credential_ref"):
        missing.append("credencial")
    if not (row.get("github_owner") and row.get("github_repo") and row.get("github_branch")):
        missing.append("repositório/branch")
    if missing:
        raise IntegrationError("not_ready", "Complete antes de ativar: " + ", ".join(missing) + ".", 409)
    if not row.get("github_webhook_secret_ref"):
        message = "Integração ativa; webhook sem segredo (configure na etapa 3 antes do G2)."
    else:
        message = "Integração GitHub ativa (fonte opcional)."
    _upsert_row(con, slug, access.get("tenant") or "", {
        "github_state": "active",
        "github_status": "active",
        "github_message": message,
        "github_updated_at": _now(),
        "github_updated_by": actor,
    })
    _audit(con, slug, actor, "activate", "ok", message, {}, {"state": "active"})
    return _state(con, slug, access)


def _github_configured(row: dict[str, Any]) -> bool:
    return bool(
        row.get("github_credential_ref") or row.get("github_webhook_secret_ref")
        or row.get("github_owner") or row.get("github_repo") or row.get("github_mode")
        or str(row.get("github_state") or "") in ("credential_saved", "configured", "active", "paused", "error")
    )


def _op_pause(con: sqlite3.Connection, slug: str, access: dict[str, Any], actor: str) -> dict[str, Any]:
    row = _load_row(con, slug)
    if not row or not _github_configured(row):
        raise IntegrationError("not_configured", "Não há integração GitHub configurada neste projeto.", 409)
    _upsert_row(con, slug, access.get("tenant") or "", {
        "github_state": "paused",
        "github_status": "paused",
        "github_message": "Integração pausada; credencial e repositório Forgejo preservados.",
        "github_updated_at": _now(),
        "github_updated_by": actor,
    })
    _audit(con, slug, actor, "pause", "ok", "integração pausada", {}, {"state": "paused"})
    return _state(con, slug, access)


def _op_disconnect(con: sqlite3.Connection, slug: str, access: dict[str, Any], actor: str) -> dict[str, Any]:
    row = _load_row(con, slug)
    if not row or not _github_configured(row):
        raise IntegrationError("not_configured", "Não há integração GitHub configurada neste projeto.", 409)
    vault_delete_doc(slug)
    _upsert_row(con, slug, access.get("tenant") or "", {
        "github_state": "disconnected",
        "github_mode": "",
        "github_owner": "",
        "github_repo": "",
        "github_branch": "",
        "github_app_id": "",
        "github_installation_id": "",
        "github_credential_ref": "",
        "github_webhook_secret_ref": "",
        "github_webhook_url": "",
        "github_credential_last4": "",
        "github_webhook_secret_last4": "",
        "github_login": "",
        "github_config_json": "{}",
        "github_oauth_token_type": "",
        "github_oauth_scopes": "",
        "github_oauth_connected_at": "",
        "github_oauth_expires_at": "",
        "github_oauth_refresh_expires_at": "",
        "github_oauth_has_refresh": "",
        "github_oauth_last_refresh_at": "",
        "github_status": "disconnected",
        "github_message": "Integração GitHub desvinculada; repositório Forgejo e histórico preservados.",
        "github_updated_at": _now(),
        "github_updated_by": actor,
    })
    _audit(con, slug, actor, "disconnect", "ok", "integração desvinculada e segredo removido do OpenBao", {}, {"state": "disconnected"})
    return _state(con, slug, access)


# ---------------------------------------------------------------------------
# Handlers HTTP (chamados pelo coexist com user/CSRF já resolvidos)
# ---------------------------------------------------------------------------
def _err(code: str, message: str, status: int) -> tuple[int, dict[str, Any]]:
    return status, {"ok": False, "error": {"code": code, "message": message}, "secretValuesIncluded": False}


def _with_request(body: dict[str, Any], user: dict[str, Any]) -> dict[str, Any]:
    body["secretValuesIncluded"] = False
    return body


def handle_get(slug: str, operation: str, query: Any, user: Any, csrf_token: str = "") -> tuple[int, dict[str, Any]]:
    try:
        slug = _slug(slug)
        user = user if isinstance(user, dict) else {"username": str(user or "")}
        query = query if isinstance(query, dict) else {}
        if not enabled():
            return _err("github_integration_disabled", "A integração GitHub está desligada neste servidor.", 503)
        con = _connect()
        try:
            _ensure_schema(con)
            access = _load_project(con, slug, user)
            if not access["allowed"]:
                raise PermissionError(slug)
            op = str(operation or "").strip().lower()
            if op in ("", "state"):
                return 200, _with_request(_state(con, slug, access), user)
            if op == "repos":
                if not access["manage"]:
                    raise PermissionError(slug)
                doc, _version = vault_get_doc(slug)
                token = _credential_token(slug, doc, con, str(user.get("username") or ""))
                mode = str((doc or {}).get("mode") or "")
                repos = _list_repos(token, installation=(mode == "app"))
                return 200, _with_request({
                    "ok": True, "project": slug, "repos": repos,
                    "source": "installation" if mode == "app" else "user",
                }, user)
            if op == "branches":
                if not access["manage"]:
                    raise PermissionError(slug)
                owner = _validate_owner(query.get("owner"))
                repo = _validate_repo(query.get("repo"))
                doc, _version = vault_get_doc(slug)
                token = _credential_token(slug, doc, con, str(user.get("username") or ""))
                info = _repo_info(token, owner, repo)
                branches = _list_branches(token, owner, repo, str(info.get("defaultBranch") or "main"))
                return 200, _with_request({"ok": True, "project": slug, "branches": branches,
                                           "defaultBranch": info.get("defaultBranch") or ""}, user)
            if op == "oauth/start":
                if not access["manage"]:
                    raise PermissionError(slug)
                return 200, _with_request(_oauth_start(con, slug, access, user), user)
            if op == "oauth/callback":
                return _handle_oauth_callback(con, slug, access, query, user)
            raise IntegrationError("unknown_operation", "Operação desconhecida.", 404)
        finally:
            con.close()
    except IntegrationError as exc:
        return _err(exc.code, exc.message, exc.status)
    except PermissionError:
        return _err("forbidden", "Acesso negado.", 403)
    except LookupError:
        return _err("project_not_found", "Projeto não encontrado.", 404)
    except Exception as exc:
        print("cloudif_github_integration_failed method=GET type=%s" % type(exc).__name__, flush=True)
        return _err("github_integration_unavailable", "A integração GitHub está temporariamente indisponível.", 503)


def handle_post(slug: str, operation: str, payload: Any, user: Any, csrf_ok: bool,
                csrf_token: str = "", client_ip: str = "", request_id: str = "") -> tuple[int, dict[str, Any]]:
    try:
        slug = _slug(slug)
        user = user if isinstance(user, dict) else {"username": str(user or "")}
        payload = payload if isinstance(payload, dict) else {}
        if not csrf_ok:
            return _err("invalid_csrf", "Token CSRF inválido ou ausente.", 403)
        if not enabled():
            return _err("github_integration_disabled", "A integração GitHub está desligada neste servidor.", 503)
        op = str(operation or "").strip().lower()
        actor = str(user.get("username") or "")
        con = _connect()
        try:
            _ensure_schema(con)
            access = _load_project(con, slug, user)
            if not access["allowed"]:
                raise PermissionError(slug)
            if op == "card":
                return 200, _with_request({"ok": True, "html": card(slug, actor, csrf_token, bool(access["manage"]))}, user)
            if not access["manage"]:
                raise PermissionError(slug)
            if op == "connect":
                return 200, _with_request(_op_connect(con, slug, access, actor, payload), user)
            if op == "repo":
                return 200, _with_request(_op_repo(con, slug, access, actor, payload), user)
            if op == "webhook":
                return 200, _with_request(_op_webhook(con, slug, access, actor, payload), user)
            if op == "test":
                return 200, _with_request(_op_test(con, slug, access, actor), user)
            if op == "activate":
                return 200, _with_request(_op_activate(con, slug, access, actor), user)
            if op == "pause":
                return 200, _with_request(_op_pause(con, slug, access, actor), user)
            if op == "disconnect":
                return 200, _with_request(_op_disconnect(con, slug, access, actor), user)
            if op == "oauth/refresh":
                return 200, _with_request(_op_oauth_refresh(con, slug, access, actor), user)
            raise IntegrationError("unknown_operation", "Operação desconhecida.", 404)
        finally:
            con.close()
    except IntegrationError as exc:
        return _err(exc.code, exc.message, exc.status)
    except PermissionError:
        return _err("forbidden", "Acesso negado.", 403)
    except LookupError:
        return _err("project_not_found", "Projeto não encontrado.", 404)
    except Exception as exc:
        print("cloudif_github_integration_failed method=POST type=%s" % type(exc).__name__, flush=True)
        return _err("github_integration_unavailable", "A integração GitHub está temporariamente indisponível.", 503)


def _op_oauth_refresh(con: sqlite3.Connection, slug: str, access: dict[str, Any], actor: str) -> dict[str, Any]:
    """POST /oauth/refresh — renova o token OAuth sob demanda (com CSRF)."""
    doc, _version = vault_get_doc(slug)
    if not doc or str(doc.get("mode") or "").strip().lower() != "oauth":
        raise IntegrationError("credential_missing",
                               "Não há credencial OAuth conectada neste projeto.", 409)
    if not str(doc.get("refresh_token") or "").strip():
        raise IntegrationError("oauth_refresh_unavailable",
                               "A autorização atual não tem refresh token; use Conectar com GitHub para renovar.", 409)
    try:
        _token, _meta = _oauth_refresh(slug, doc, con, actor)
    except IntegrationError as exc:
        _audit(con, slug, actor, "oauth_refresh", "error", exc.message,
               {"mode": "oauth"}, {"code": exc.code})
        raise
    return _state(con, slug, access)


def _handle_oauth_callback(con: sqlite3.Connection, slug: str, access: dict[str, Any],
                           query: dict[str, Any], user: dict[str, Any]) -> tuple[int, dict[str, Any]]:
    """Callback OAuth: valida state (uso único, projeto+usuário+client), troca code+PKCE e vincula.

    Erros de negócio redirecionam o navegador de volta ao portal com
    ``ghoauth=error&ghreason=<code>`` (a UI mostra a mensagem); nunca devolve
    token/código/verifier na resposta, no banco ou na auditoria.
    """
    actor = str(user.get("username") or "")
    state = str(query.get("state") or "").strip()
    code = str(query.get("code") or "").strip()
    error = str(query.get("error") or "").strip()

    def _redirect_fail(code_name: str, message: str, status: int = 422) -> tuple[int, dict[str, Any]]:
        _audit(con, slug, actor, "oauth_callback", "error", message, {"reason": code_name}, {"status": status})
        return 302, {"ok": False, "redirect": _oauth_portal_target(slug, "error", code_name),
                     "error": {"code": code_name, "message": message}, "secretValuesIncluded": False}

    if not access["manage"]:
        return _redirect_fail("forbidden", "Acesso negado.", 403)
    if error:
        name = "oauth_denied" if error in ("access_denied", "user_cancelled_authorize") else "oauth_exchange_failed"
        message = ("A autorização OAuth foi cancelada no GitHub." if name == "oauth_denied"
                   else "O GitHub devolveu um erro na autorização; tente novamente.")
        return _redirect_fail(name, message)
    if not state or not code:
        return _redirect_fail("oauth_state_invalid",
                              "A sessão OAuth expirou. Clique em Conectar com GitHub novamente.")
    doc, _version = vault_get_doc(slug)
    pending = (doc or {}).get("oauth_pending") if isinstance(doc, dict) else None
    if not isinstance(pending, dict) or not pending.get("state_hash"):
        return _redirect_fail("oauth_state_invalid",
                              "A sessão OAuth expirou ou já foi usada. Clique em Conectar com GitHub novamente.")
    if not hmac.compare_digest(_oauth_state_hash(state), str(pending.get("state_hash") or "")):
        return _redirect_fail("oauth_state_invalid",
                              "A sessão OAuth não corresponde a este pedido. Clique em Conectar com GitHub novamente.")
    if str(pending.get("project") or "") != slug or str(pending.get("username") or "").lower() != actor.lower():
        return _redirect_fail("oauth_state_invalid",
                              "A sessão OAuth não pertence a este projeto/usuário.")
    expires_epoch = _parse_iso_epoch(pending.get("expires_at"))
    if expires_epoch and time.time() > expires_epoch:
        try:
            vault_update_doc(slug, {}, remove=("oauth_pending",))
        except IntegrationError:
            pass
        return _redirect_fail("oauth_state_invalid",
                              "A sessão OAuth expirou. Clique em Conectar com GitHub novamente.")
    cfg = _oauth_config()
    if not cfg["configured"]:
        return _redirect_fail("oauth_not_configured",
                              "OAuth app do GitHub não está configurado neste servidor.", 409)
    if str(pending.get("client_id") or "") != str(cfg["client_id"] or ""):
        return _redirect_fail("oauth_not_configured",
                              "O OAuth app mudou desde o início do fluxo; clique em Conectar com GitHub novamente.", 409)
    # Consome o state antes da troca: replay do mesmo state/código falha.
    try:
        vault_update_doc(slug, {}, remove=("oauth_pending",))
    except IntegrationError as exc:
        return _redirect_fail(exc.code, exc.message, exc.status)
    try:
        parsed = _oauth_exchange(cfg, code, str(pending.get("redirect_uri") or ""),
                                 str(pending.get("code_verifier") or ""))
        meta = _oauth_token_meta(parsed)
        info = _github_user(meta["token"])
    except GitHubError as exc:
        return _redirect_fail(exc.code, exc.message, exc.status)
    token = meta["token"]
    login = str(info.get("login") or "")
    scopes = meta["scopes"] or list(info.get("scopes") or [])
    now = _now()
    updates: dict[str, Any] = {
        "mode": "oauth",
        "token": token,
        "token_type": meta["token_type"] or "bearer",
        "scopes": scopes,
        "token_expires_at": meta["token_expires_at"],
        "refresh_expires_at": meta["refresh_expires_at"],
        "github_login": login,
        "oauth_client_id": cfg["client_id"],
        "oauth_connected_at": now,
        "oauth_refreshed_at": "",
        "updated_at": now,
        "updated_by": actor,
    }
    remove = ["oauth_pending", "private_key_pem", "app_id", "installation_id"]
    if meta["refresh_token"]:
        updates["refresh_token"] = meta["refresh_token"]
    else:
        remove.append("refresh_token")
    version = vault_update_doc(slug, updates, remove=tuple(remove))
    cfg_json = _merge_config(con, slug, {"auth_mode": "oauth", "login": login, "scopes": scopes,
                                          "verified_at": now, "oauth_client_id": cfg["client_id"]})
    fields: dict[str, Any] = {
        "github_mode": "oauth",
        "github_login": login,
        "github_credential_last4": token[-4:],
        "github_credential_ref": _secret_ref(slug),
        "github_webhook_url": webhook_url(slug),
        "github_config_json": _json_dumps(cfg_json),
        "github_app_id": "",
        "github_installation_id": "",
        "github_oauth_token_type": meta["token_type"] or "bearer",
        "github_oauth_scopes": " ".join(scopes),
        "github_oauth_connected_at": now,
        "github_oauth_expires_at": meta["token_expires_at"],
        "github_oauth_refresh_expires_at": meta["refresh_expires_at"],
        "github_oauth_has_refresh": "1" if meta["refresh_token"] else "",
        "github_oauth_last_refresh_at": "",
        "github_status": "credential_saved",
        "github_message": "GitHub conectado como %s via OAuth (escopos: %s; token no OpenBao v%s)." % (
            login or "-", " ".join(scopes) or "-", version),
        "github_updated_at": now,
        "github_updated_by": actor,
    }
    row = _load_row(con, slug)
    if str(row.get("github_state") or "") in ("", "not_configured", "disconnected"):
        fields["github_state"] = "credential_saved"
    _upsert_row(con, slug, access.get("tenant") or "", fields)
    _audit(con, slug, actor, "oauth_callback", "ok", "credencial OAuth guardada no OpenBao",
           {"mode": "oauth", "flow": "pkce-s256" if pending.get("code_verifier") else "state"},
           {"login": login, "secretRef": _secret_ref(slug), "version": version,
            "expiresAt": meta["token_expires_at"], "hasRefresh": bool(meta["refresh_token"])})
    return 302, {"ok": True, "redirect": _oauth_portal_target(slug, "connected", login=login),
                 "secretValuesIncluded": False}


# ---------------------------------------------------------------------------
# Card HTML/JS do wizard (aba Integrações)
# ---------------------------------------------------------------------------
def _esc(value: Any) -> str:
    return html.escape("" if value is None else str(value), quote=True)


_CARD_CSS = """<style>
.ghi-card{--ghi-border:var(--border,#d7e2da);--ghi-control:#7b9184;--ghi-surface:var(--surface,#fff);--ghi-paper:var(--paper,#f7faf8);--ghi-text:var(--text,#16211b);--ghi-muted:var(--muted,#5c6b62);--ghi-accent:var(--accent,#14733f);--ghi-accent-soft:rgba(20,115,63,.10);--ghi-on-accent:#fff;--ghi-ok:#15803d;--ghi-warn:#a16207;--ghi-err:#b91c1c;display:block;margin:18px 0;padding:20px clamp(14px,2vw,24px) 22px;border:1px solid var(--ghi-border);border-radius:16px;background:var(--ghi-surface);color:var(--ghi-text);font-size:.95rem;line-height:1.5;color-scheme:light}
.ghi-card *,.ghi-card *::before,.ghi-card *::after{box-sizing:border-box}
.ghi-card .ghi-head{display:flex;align-items:flex-start;justify-content:space-between;gap:10px 18px;flex-wrap:wrap}
.ghi-card .ghi-head-text{min-width:0;flex:1 1 320px}
.ghi-card .ghi-title{margin:0;font-size:1.12rem;line-height:1.3;letter-spacing:-.01em}
.ghi-card .ghi-optional{margin-left:6px;padding:1px 7px;border:1px solid var(--ghi-border);border-radius:999px;font-size:.66rem;font-weight:700;letter-spacing:.04em;text-transform:uppercase;color:var(--ghi-muted);vertical-align:middle}
.ghi-card .ghi-sub{margin:4px 0 0;max-width:72ch;font-size:.85rem;color:var(--ghi-muted)}
.ghi-card .ghi-head-meta{display:flex;flex-direction:column;align-items:flex-end;gap:5px;margin-left:auto;max-width:260px}
.ghi-card .ghi-pill{display:inline-flex;align-items:center;gap:6px;padding:4px 10px;border:1px solid var(--ghi-border);border-radius:999px;background:var(--ghi-paper);color:var(--ghi-muted);font-size:.75rem;font-weight:700;line-height:1.4;white-space:nowrap}
.ghi-card .ghi-pill::before{content:"";width:7px;height:7px;border-radius:50%;background:currentColor}
.ghi-card .ghi-pill.is-ok{color:var(--ghi-ok);border-color:currentColor;background:rgba(21,128,61,.10)}
.ghi-card .ghi-pill.is-warn{color:var(--ghi-warn);border-color:currentColor;background:rgba(161,98,7,.10)}
.ghi-card .ghi-pill.is-err{color:var(--ghi-err);border-color:currentColor;background:rgba(185,28,28,.09)}
.ghi-card .ghi-pill.is-off{color:var(--ghi-muted)}
.ghi-card .ghi-meta{font-size:.74rem;color:var(--ghi-muted);text-align:right}
.ghi-card .ghi-tabs{display:flex;gap:2px;margin:16px 0 0;border-bottom:1px solid var(--ghi-border);overflow-x:auto;scrollbar-width:none}
.ghi-card .ghi-tabs::-webkit-scrollbar{display:none}
.ghi-card .ghi-tab{display:inline-flex;align-items:center;gap:8px;flex:0 0 auto;appearance:none;margin:0 0 -1px;padding:10px 12px;border:0;border-bottom:2px solid transparent;border-radius:10px 10px 0 0;background:transparent;color:var(--ghi-muted);font:inherit;font-size:.9rem;font-weight:600;line-height:1.2;cursor:pointer;white-space:nowrap}
.ghi-card .ghi-tab:hover{color:var(--ghi-text);background:var(--ghi-paper)}
.ghi-card .ghi-tab[aria-selected="true"]{color:var(--ghi-accent);border-bottom-color:var(--ghi-accent);background:var(--ghi-accent-soft)}
.ghi-card .ghi-tab-step{display:inline-flex;align-items:center;justify-content:center;width:18px;height:18px;border:1px solid currentColor;border-radius:50%;font-size:.68rem;font-weight:700;line-height:1}
.ghi-card .ghi-panel{padding:18px 0 0}
.ghi-card .ghi-panel[hidden]{display:none!important}
.ghi-card .ghi-lead{margin:0 0 14px;max-width:76ch;font-size:.87rem;color:var(--ghi-muted)}
.ghi-card .ghi-lead strong{color:var(--ghi-text);font-weight:600}
.ghi-card .ghi-form{display:grid;grid-template-columns:minmax(0,1fr);gap:14px;max-width:760px}
.ghi-card .ghi-form-3{grid-template-columns:repeat(auto-fit,minmax(180px,1fr))}
.ghi-card .ghi-mode-pane{display:grid;gap:12px}
.ghi-card .ghi-mode-pane[hidden]{display:none!important}
.ghi-card .ghi-field{display:flex;flex-direction:column;gap:6px;min-width:0}
.ghi-card .ghi-label{font-size:.82rem;font-weight:600;color:var(--ghi-text)}
.ghi-card .ghi-field input,.ghi-card .ghi-field select,.ghi-card .ghi-field textarea{width:100%;margin:0;padding:9px 11px;border:1px solid var(--ghi-control);border-radius:10px;background:var(--ghi-paper);color:var(--ghi-text);font:inherit;font-size:.9rem;line-height:1.4}
.ghi-card .ghi-field textarea{resize:vertical;font-family:ui-monospace,SFMono-Regular,Menlo,Consolas,monospace;font-size:.78rem}
.ghi-card .ghi-field input[readonly]{opacity:.85}
.ghi-card .ghi-field input:focus,.ghi-card .ghi-field select:focus,.ghi-card .ghi-field textarea:focus{outline:2px solid var(--ghi-accent);outline-offset:1px;border-color:var(--ghi-accent)}
.ghi-card .ghi-hint{margin:0;font-size:.8rem;line-height:1.5;color:var(--ghi-muted)}
.ghi-card .ghi-hint code{font-family:ui-monospace,SFMono-Regular,Menlo,Consolas,monospace;font-size:.85em;padding:1px 5px;border-radius:5px;background:var(--ghi-paper)}
.ghi-card .ghi-link{appearance:none;border:0;background:none;padding:0;color:var(--ghi-accent);font:inherit;text-decoration:underline;cursor:pointer}
.ghi-card .ghi-actions{display:flex;align-items:center;gap:10px;flex-wrap:wrap;margin:16px 0 0}
.ghi-card .ghi-btn{display:inline-flex;align-items:center;justify-content:center;gap:8px;margin:0;padding:9px 16px;border:1px solid var(--ghi-accent);border-radius:10px;background:var(--ghi-accent);color:var(--ghi-on-accent);font:inherit;font-size:.88rem;font-weight:600;line-height:1.2;cursor:pointer}
.ghi-card .ghi-btn.secondary{background:transparent;border-color:var(--ghi-control);color:var(--ghi-text)}
.ghi-card .ghi-btn.secondary:hover{border-color:var(--ghi-accent);color:var(--ghi-accent)}
.ghi-card .ghi-btn.danger{background:transparent;border-color:var(--ghi-err);color:var(--ghi-err)}
.ghi-card .ghi-btn:disabled{opacity:.55;cursor:progress}
.ghi-card .ghi-btn svg{width:16px;height:16px;flex:0 0 auto}
.ghi-card .ghi-oauth{display:grid;gap:10px;margin:0 0 4px;padding:14px 16px;border:1px solid var(--ghi-border);border-radius:12px;background:var(--ghi-paper)}
.ghi-card .ghi-oauth-head{display:flex;flex-wrap:wrap;align-items:center;gap:8px 12px}
.ghi-card .ghi-oauth-head .ghi-meta{text-align:left}
.ghi-card .ghi-alt{margin:16px 0 0;padding:10px 14px;border:1px dashed var(--ghi-border);border-radius:12px;background:transparent}
.ghi-card .ghi-alt>summary{cursor:pointer;font-weight:600;font-size:.86rem;color:var(--ghi-text)}
.ghi-card .ghi-alt[open]>summary{margin-bottom:10px}
.ghi-card .ghi-alt .ghi-form{margin-top:10px}
.ghi-card .ghi-msg{margin:14px 0 0;padding:0;border:1px solid transparent;border-radius:10px;font-size:.85rem;line-height:1.5}
.ghi-card .ghi-msg:empty{display:none}
.ghi-card .ghi-msg.is-note,.ghi-card .ghi-msg.is-ok,.ghi-card .ghi-msg.is-err{padding:10px 12px}
.ghi-card .ghi-msg.is-note{background:var(--ghi-paper);border-color:var(--ghi-border)}
.ghi-card .ghi-msg.is-ok{background:rgba(21,128,61,.10);border-color:rgba(21,128,61,.35);border-left:3px solid var(--ghi-ok)}
.ghi-card .ghi-msg.is-err{background:rgba(185,28,28,.09);border-color:rgba(185,28,28,.32);border-left:3px solid var(--ghi-err)}
.ghi-card .ghi-summary{display:grid;grid-template-columns:minmax(110px,max-content) minmax(0,1fr);gap:6px 14px;margin:0 0 4px;padding:12px 14px;border:1px solid var(--ghi-border);border-radius:12px;background:var(--ghi-paper);font-size:.84rem}
.ghi-card .ghi-summary dt{font-weight:600;color:var(--ghi-muted)}
.ghi-card .ghi-summary dd{margin:0;min-width:0;overflow-wrap:anywhere}
.ghi-card .ghi-summary code{font-family:ui-monospace,SFMono-Regular,Menlo,Consolas,monospace;font-size:.88em}
:where([data-theme="dark"],.dark,.theme-dark) .ghi-card{--ghi-border:var(--border,#2b3a32);--ghi-control:#6b8a79;--ghi-surface:var(--surface,#121a16);--ghi-paper:var(--paper,#17211c);--ghi-text:var(--text,#e7efe9);--ghi-muted:var(--muted,#9fb1a6);--ghi-accent:var(--accent,#4ade80);--ghi-accent-soft:rgba(74,222,128,.12);--ghi-on-accent:#06210f;--ghi-ok:#4ade80;--ghi-warn:#fbbf24;--ghi-err:#f87171;color-scheme:dark}
@media (prefers-color-scheme:dark){:root:not([data-theme="light"]) .ghi-card{--ghi-border:var(--border,#2b3a32);--ghi-control:#6b8a79;--ghi-surface:var(--surface,#121a16);--ghi-paper:var(--paper,#17211c);--ghi-text:var(--text,#e7efe9);--ghi-muted:var(--muted,#9fb1a6);--ghi-accent:var(--accent,#4ade80);--ghi-accent-soft:rgba(74,222,128,.12);--ghi-on-accent:#06210f;--ghi-ok:#4ade80;--ghi-warn:#fbbf24;--ghi-err:#f87171;color-scheme:dark}}
@media (max-width:620px){.ghi-card .ghi-head-meta{align-items:flex-start;margin-left:0;max-width:none}.ghi-card .ghi-actions .ghi-btn{flex:1 1 100%;min-height:42px}.ghi-card .ghi-summary{grid-template-columns:1fr}}
</style>"""

_CARD_HTML = """<section class="ghi-card" data-gh-panel data-gh-base="__GH_BASE__" data-gh-csrf="__GH_CSRF__" data-gh-uid="__GH_UID__" data-gh-can-manage="__GH_MANAGE__" aria-labelledby="ghi-title-__GH_UID__">
  <div class="ghi-head">
    <div class="ghi-head-text">
      <h2 class="ghi-title" id="ghi-title-__GH_UID__">Integrar com GitHub <span class="ghi-optional">opcional</span></h2>
      <p class="ghi-sub">Conecte o GitHub como origem do projeto: credencial no OpenBao, repositório, branch padrão e segredo de webhook. O projeto continua funcionando sem GitHub (modo Forgejo-only); pausar ou desvincular preserva o repositório Forgejo e o histórico.</p>
    </div>
    <div class="ghi-head-meta">
      <span class="ghi-pill is-off" data-gh-pill role="status" aria-live="polite">Verificando...</span>
      <span class="ghi-meta" data-gh-env></span>
    </div>
  </div>
  <div class="ghi-tabs" role="tablist" aria-label="Etapas da integração GitHub">
    <button type="button" class="ghi-tab" role="tab" aria-selected="true" data-gh-tab="cred"><span class="ghi-tab-step">1</span>Credencial</button>
    <button type="button" class="ghi-tab" role="tab" aria-selected="false" data-gh-tab="repo"><span class="ghi-tab-step">2</span>Repositório</button>
    <button type="button" class="ghi-tab" role="tab" aria-selected="false" data-gh-tab="hook"><span class="ghi-tab-step">3</span>Webhook</button>
    <button type="button" class="ghi-tab" role="tab" aria-selected="false" data-gh-tab="test"><span class="ghi-tab-step">4</span>Testar e ativar</button>
  </div>

  <section class="ghi-panel" data-gh-panel-tab="cred">
    <p class="ghi-lead">O caminho principal é o <strong>OAuth direto do GitHub</strong>: clique em <strong>Conectar com GitHub</strong>, autorize a conta no GitHub e o CloudIFF guarda o token no <strong>OpenBao</strong>. O token nunca volta para a tela, para o banco ou para os logs. O projeto continua funcionando sem GitHub (Forgejo-only).</p>
    <div class="ghi-oauth" data-gh-oauth>
      <div class="ghi-oauth-head">
        <span class="ghi-pill is-off" data-gh-oauth-pill role="status" aria-live="polite">GitHub não conectado</span>
        <span class="ghi-meta" data-gh-oauth-line></span>
      </div>
      <div class="ghi-actions">
        <button type="button" class="ghi-btn" data-gh-oauth-start data-gh-oauth-action>
          <svg viewBox="0 0 16 16" aria-hidden="true" focusable="false"><path fill="currentColor" d="M8 0C3.58 0 0 3.58 0 8c0 3.54 2.29 6.53 5.47 7.59.4.07.55-.17.55-.38 0-.19-.01-.82-.01-1.49-2.01.37-2.53-.49-2.69-.94-.09-.23-.48-.94-.82-1.13-.28-.15-.68-.52-.01-.53.63-.01 1.08.58 1.23.82.72 1.21 1.87.87 2.33.66.07-.52.28-.87.51-1.07-1.78-.2-3.64-.89-3.64-3.95 0-.87.31-1.59.82-2.15-.08-.2-.36-1.02.08-2.12 0 0 .67-.21 2.2.82.64-.18 1.32-.27 2-.27.68 0 1.36.09 2 .27 1.53-1.04 2.2-.82 2.2-.82.44 1.1.16 1.92.08 2.12.51.56.82 1.27.82 2.15 0 3.07-1.87 3.75-3.65 3.95.29.25.54.73.54 1.48 0 1.07-.01 1.93-.01 2.2 0 .21.15.46.55.38A7.995 7.995 0 0 0 16 8c0-4.42-3.58-8-8-8Z"/></svg>
          <span>Conectar com GitHub</span>
        </button>
        <button type="button" class="ghi-btn secondary" data-gh-oauth-refresh hidden>Renovar token</button>
      </div>
      <p class="ghi-hint" data-gh-oauth-hint></p>
    </div>
    <details class="ghi-alt" data-gh-alt>
      <summary>Usar PAT ou GitHub App (alternativa)</summary>
      <p class="ghi-hint">Alternativa sem OAuth pelo navegador: cole um token PAT (fine-grained <code>Contents: read</code> + <code>Metadata: read</code>) ou informe um GitHub App (App ID, Installation ID e chave PEM). O segredo vai direto para o OpenBao.</p>
      <div class="ghi-form">
        <label class="ghi-field"><span class="ghi-label">Modo de credencial</span>
          <select data-gh-mode>
            <option value="pat">PAT (fine-grained ou classic)</option>
            <option value="oauth">Token OAuth colado (gho_/ghu_)</option>
            <option value="app">GitHub App (instalação)</option>
          </select>
          <span class="ghi-hint">PAT: escopos <code>Contents: read</code> e <code>Metadata: read</code>. Token OAuth colado: use se já tiver um token emitido. App: App ID, Installation ID e chave privada PEM.</span>
        </label>
        <div class="ghi-mode-pane" data-gh-mode-pane="pat">
          <label class="ghi-field"><span class="ghi-label">Token do GitHub</span>
            <input type="password" autocomplete="new-password" spellcheck="false" data-gh-pat-token placeholder="github_pat_... ou ghp_...">
          </label>
        </div>
        <div class="ghi-mode-pane" data-gh-mode-pane="oauth" hidden>
          <label class="ghi-field"><span class="ghi-label">Token OAuth do GitHub</span>
            <input type="password" autocomplete="new-password" spellcheck="false" data-gh-oauth-token placeholder="gho_...">
          </label>
          <p class="ghi-hint">Prefira o botão <strong>Conectar com GitHub</strong> acima: ele autoriza pelo navegador, usa PKCE e renova o token quando expira.</p>
        </div>
        <div class="ghi-mode-pane" data-gh-mode-pane="app" hidden>
          <label class="ghi-field"><span class="ghi-label">App ID</span><input type="text" inputmode="numeric" autocomplete="off" data-gh-app-id placeholder="123456"></label>
          <label class="ghi-field"><span class="ghi-label">Installation ID</span><input type="text" inputmode="numeric" autocomplete="off" data-gh-installation-id placeholder="98765432"></label>
          <label class="ghi-field"><span class="ghi-label">Chave privada (PEM)</span>
            <textarea rows="4" autocomplete="off" spellcheck="false" data-gh-private-key placeholder="Cole aqui a chave privada PEM do App"></textarea>
          </label>
        </div>
      </div>
      <p class="ghi-hint" data-gh-cred-state></p>
      <div class="ghi-actions">
        <button type="button" class="ghi-btn" data-gh-connect data-gh-action>Validar e guardar credencial</button>
      </div>
    </details>
    <div class="ghi-actions">
      <button type="button" class="ghi-btn secondary" data-gh-refresh data-gh-action>Atualizar status</button>
    </div>
    <p class="ghi-msg" data-gh-msg="cred" role="status" aria-live="polite"></p>
  </section>

  <section class="ghi-panel" data-gh-panel-tab="repo" hidden>
    <p class="ghi-lead">Escolha o repositório e a branch padrão. O CloudIFF valida o acesso com a credencial guardada antes de persistir em <code>project_integrations</code>.</p>
    <div class="ghi-actions">
      <button type="button" class="ghi-btn secondary" data-gh-load-repos data-gh-action>Carregar repositórios</button>
    </div>
    <label class="ghi-field" data-gh-repo-list-wrap hidden><span class="ghi-label">Repositórios disponíveis</span>
      <select data-gh-repo-select><option value="">— selecione —</option></select>
    </label>
    <div class="ghi-form ghi-form-3">
      <label class="ghi-field"><span class="ghi-label">Owner</span><input type="text" autocomplete="off" spellcheck="false" data-gh-owner placeholder="Fine-Composite"></label>
      <label class="ghi-field"><span class="ghi-label">Repositório</span><input type="text" autocomplete="off" spellcheck="false" data-gh-repo placeholder="sgrep_v2"></label>
      <label class="ghi-field"><span class="ghi-label">Branch padrão</span><input type="text" list="ghi-branches-__GH_UID__" autocomplete="off" spellcheck="false" data-gh-branch placeholder="main"><datalist id="ghi-branches-__GH_UID__" data-gh-branch-list></datalist></label>
    </div>
    <div class="ghi-actions">
      <button type="button" class="ghi-btn secondary" data-gh-load-branches data-gh-action>Carregar branches</button>
      <button type="button" class="ghi-btn" data-gh-save-repo data-gh-action>Salvar repositório e branch</button>
    </div>
    <p class="ghi-msg" data-gh-msg="repo" role="status" aria-live="polite"></p>
  </section>

  <section class="ghi-panel" data-gh-panel-tab="hook" hidden>
    <p class="ghi-lead">O segredo do webhook é gerado ou informado aqui e fica somente no <strong>OpenBao</strong>. A URL do receptor é calculada pelo portal; o recebimento dos eventos (push/pull_request) entra na fase G2.</p>
    <label class="ghi-field"><span class="ghi-label">URL do webhook</span>
      <input type="text" readonly data-gh-webhook-url>
    </label>
    <p class="ghi-hint" data-gh-webhook-state></p>
    <div class="ghi-form">
      <label class="ghi-field"><span class="ghi-label">Definir segredo (novo ou rotação)</span>
        <input type="password" autocomplete="new-password" spellcheck="false" data-gh-webhook-secret placeholder="mínimo 16 caracteres">
      </label>
    </div>
    <div class="ghi-actions">
      <button type="button" class="ghi-btn" data-gh-webhook-set data-gh-action>Guardar segredo informado</button>
      <button type="button" class="ghi-btn secondary" data-gh-webhook-generate data-gh-action>Gerar segredo no cofre</button>
    </div>
    <p class="ghi-msg" data-gh-msg="hook" role="status" aria-live="polite"></p>
  </section>

  <section class="ghi-panel" data-gh-panel-tab="test" hidden>
    <p class="ghi-lead">Confira o resumo, teste a conexão e ative. Pausar ou desvincular não apaga o repositório Forgejo nem o histórico do projeto.</p>
    <dl class="ghi-summary" data-gh-summary></dl>
    <div class="ghi-actions">
      <button type="button" class="ghi-btn" data-gh-test data-gh-action>Testar conexão</button>
      <button type="button" class="ghi-btn secondary" data-gh-activate data-gh-action>Ativar integração</button>
      <button type="button" class="ghi-btn secondary" data-gh-pause data-gh-action>Pausar</button>
      <button type="button" class="ghi-btn danger" data-gh-disconnect data-gh-action>Desvincular</button>
    </div>
    <p class="ghi-msg" data-gh-msg="test" role="status" aria-live="polite"></p>
  </section>

  <!-- __GH_SCRIPT__ -->
</section>"""

_CARD_JS = r"""<script>
(function () {
  'use strict';
  var root = null;
  var script = document.currentScript;
  if (script) { root = script.closest ? script.closest('.ghi-card') : null; }
  if (!root) {
    var pending = document.querySelectorAll('.ghi-card[data-gh-panel]:not([data-gh-ready="1"])');
    if (pending.length) { root = pending[pending.length - 1]; }
  }
  if (!root) { return; }
  if (root.getAttribute('data-gh-ready') === '1') { return; }
  root.setAttribute('data-gh-ready', '1');

  var base = root.getAttribute('data-gh-base') || '';
  var csrf = root.getAttribute('data-gh-csrf') || '';
  var canManage = root.getAttribute('data-gh-can-manage') === '1';
  var csrfOk = !!csrf && csrf.indexOf('__GH_') !== 0;
  var st = null;

  function q(sel) { return root.querySelector(sel); }
  function qa(sel) { return Array.prototype.slice.call(root.querySelectorAll(sel)); }
  function on(sel, ev, fn) { var el = q(sel); if (el) { el.addEventListener(ev, fn); } }
  function esc(v) {
    return String(v === null || v === undefined ? '' : v).replace(/[&<>"']/g, function (c) {
      return { '&': '&amp;', '<': '&lt;', '>': '&gt;', '"': '&quot;', "'": '&#39;' }[c];
    });
  }
  function say(name, text, kind) {
    var box = q('[data-gh-msg="' + name + '"]');
    if (!box) { return; }
    box.textContent = text || '';
    box.className = 'ghi-msg' + (kind ? ' is-' + kind : '');
  }
  function busy(btn, flag, label) {
    if (!btn) { return; }
    if (flag) {
      if (!btn.hasAttribute('data-ghi-label')) { btn.setAttribute('data-ghi-label', btn.textContent); }
      if (label) { btn.textContent = label; }
      btn.disabled = true;
    } else {
      btn.disabled = false;
      var original = btn.getAttribute('data-ghi-label');
      if (original) { btn.textContent = original; btn.removeAttribute('data-ghi-label'); }
    }
  }
  var KNOWN = {
    github_integration_disabled: 'A integração GitHub está desligada neste servidor.',
    forbidden: 'Você não tem permissão para gerenciar integrações deste projeto.',
    invalid_csrf: 'Token CSRF inválido. Recarregue a tela e tente de novo.',
    project_not_found: 'Projeto não encontrado.',
    invalid_mode: 'Escolha um modo de credencial válido (PAT, OAuth ou GitHub App).',
    invalid_credential: 'A credencial enviada é inválida.',
    credential_missing: 'Salve primeiro uma credencial válida.',
    invalid_owner: 'Owner inválido.',
    invalid_repo: 'Repositório inválido.',
    invalid_branch: 'Branch inválida.',
    branch_not_found: 'A branch informada não existe no repositório.',
    invalid_webhook_secret: 'O segredo do webhook precisa ter entre 16 e 128 caracteres.',
    secret_store_unconfigured: 'O cofre OpenBao não está configurado no servidor.',
    secret_store_denied: 'O cofre OpenBao recusou a credencial de serviço do portal.',
    secret_store_unavailable: 'Não foi possível falar com o OpenBao agora.',
    github_auth_failed: 'O GitHub recusou a credencial (401). Verifique o token/instalação e os escopos.',
    github_forbidden: 'O GitHub negou acesso ao recurso (403). Confira permissões e escopos.',
    github_not_found: 'Repositório ou recurso não encontrado no GitHub (404).',
    github_rate_limited: 'Limite de requisições do GitHub atingido. Tente em alguns minutos.',
    github_unavailable: 'Não foi possível falar com a API do GitHub agora.',
    oauth_not_configured: 'OAuth app do GitHub não está configurado neste servidor; use PAT ou GitHub App.',
    oauth_state_invalid: 'A sessão OAuth expirou. Clique em Conectar com GitHub novamente.',
    oauth_denied: 'A autorização OAuth foi cancelada no GitHub.',
    oauth_exchange_failed: 'O GitHub recusou a autorização. Clique em Conectar com GitHub novamente.',
    oauth_token_expired: 'A autorização OAuth expirou. Clique em Conectar com GitHub novamente.',
    oauth_refresh_failed: 'A autorização OAuth expirou ou foi revogada. Clique em Conectar com GitHub novamente.',
    oauth_refresh_unavailable: 'A autorização atual não tem refresh token; use Conectar com GitHub para renovar.',
    not_ready: 'Complete credencial e repositório/branch antes de ativar.'
  };
  function codeOf(d) {
    if (!d || !d.error) { return ''; }
    if (typeof d.error === 'object') { return String(d.error.code || ''); }
    return String(d.error);
  }
  function messageOf(d) {
    if (d && d.error && typeof d.error === 'object' && d.error.message) { return String(d.error.message); }
    return '';
  }
  function describe(d) {
    var code = codeOf(d);
    if (code && KNOWN[code]) { return KNOWN[code]; }
    if (d && d.__http === 403) { return 'Acesso negado ou sessão expirada. Recarregue a tela.'; }
    if (messageOf(d)) { return messageOf(d); }
    if (code) { return 'Erro: ' + code + '.'; }
    if (d && d.__http) { return 'O servidor respondeu HTTP ' + d.__http + '.'; }
    return 'Não foi possível concluir a operação.';
  }
  function api(path, method, body) {
    var opts = { method: method || 'GET', credentials: 'same-origin', headers: { 'Accept': 'application/json' } };
    if (method && method !== 'GET') {
      opts.headers['Content-Type'] = 'application/json';
      opts.headers['X-CSRF-Token'] = csrf;
      opts.body = JSON.stringify(body || {});
    }
    return fetch(base + path, opts).then(function (response) {
      return response.text().then(function (text) {
        var data = {};
        if (text) { try { data = JSON.parse(text); } catch (e) { data = {}; } }
        if (!data || typeof data !== 'object') { data = {}; }
        data.__http = response.status;
        return data;
      });
    });
  }

  var tabs = qa('[data-gh-tab]');
  var panels = qa('[data-gh-panel-tab]');
  function selectTab(name) {
    tabs.forEach(function (tab) {
      var active = tab.getAttribute('data-gh-tab') === name;
      tab.setAttribute('aria-selected', active ? 'true' : 'false');
      tab.tabIndex = active ? 0 : -1;
    });
    panels.forEach(function (panel) { panel.hidden = panel.getAttribute('data-gh-panel-tab') !== name; });
  }
  tabs.forEach(function (tab) {
    tab.addEventListener('click', function () { selectTab(tab.getAttribute('data-gh-tab')); });
  });

  function toggleMode() {
    var sel = q('[data-gh-mode]');
    var mode = sel ? sel.value : 'pat';
    qa('[data-gh-mode-pane]').forEach(function (pane) {
      pane.hidden = pane.getAttribute('data-gh-mode-pane') !== mode;
    });
  }
  function stateLabel(s) {
    return {
      '': 'não configurado', not_configured: 'não configurado',
      credential_saved: 'credencial salva', configured: 'configurado',
      active: 'ativo', paused: 'pausado', disconnected: 'desvinculado', error: 'erro'
    }[s] || s || 'não configurado';
  }
  function paint(d) {
    st = d || {};
    var it = st.integration || {};
    var state = it.state || 'not_configured';
    var pill = q('[data-gh-pill]');
    if (pill) {
      var cls = state === 'active' ? 'is-ok' : (state === 'error' ? 'is-err' : ((state === 'paused' || state === 'configured' || state === 'credential_saved') ? 'is-warn' : 'is-off'));
      pill.textContent = stateLabel(state);
      pill.className = 'ghi-pill ' + cls;
    }
    var modeSel = q('[data-gh-mode]');
    if (modeSel && it.mode) { modeSel.value = it.mode; }
    toggleMode();
    var owner = q('[data-gh-owner]'); if (owner) { owner.value = it.owner || ''; }
    var repo = q('[data-gh-repo]'); if (repo) { repo.value = it.repo || ''; }
    var branch = q('[data-gh-branch]'); if (branch) { branch.value = it.branch || ''; }
    var appId = q('[data-gh-app-id]'); if (appId) { appId.value = it.appId || ''; }
    var inst = q('[data-gh-installation-id]'); if (inst) { inst.value = it.installationId || ''; }
    var cred = q('[data-gh-cred-state]');
    if (cred) {
      cred.textContent = it.credentialConfigured
        ? ('Credencial guardada no OpenBao' + (it.credentialLast4 ? ' (final ' + it.credentialLast4 + ')' : '') + (it.mode ? ' · modo ' + it.mode : '') + '. Enviar um novo valor substitui a credencial.')
        : 'Nenhuma credencial guardada ainda.';
    }
    var hook = q('[data-gh-webhook-state]');
    if (hook) {
      hook.textContent = it.webhookSecretConfigured
        ? ('Segredo guardado no OpenBao' + (it.webhookSecretLast4 ? ' (final ' + it.webhookSecretLast4 + ')' : '') + '.')
        : 'Nenhum segredo de webhook guardado.';
    }
    var url = q('[data-gh-webhook-url]'); if (url) { url.value = it.webhookUrl || ''; }
    var sum = q('[data-gh-summary]');
    if (sum) {
      /* Todos os valores dinâmicos passam por esc() antes de entrar no markup. */
      sum.innerHTML =
        '<dt>Situação</dt><dd>' + esc(stateLabel(state)) + '</dd>' +
        '<dt>Modo</dt><dd>' + esc(it.mode || '—') + '</dd>' +
        '<dt>Repositório</dt><dd><code>' + esc((it.owner || '—') + '/' + (it.repo || '—')) + '</code></dd>' +
        '<dt>Branch padrão</dt><dd><code>' + esc(it.branch || '—') + '</code></dd>' +
        '<dt>Login GitHub</dt><dd>' + esc(it.login || '—') + '</dd>' +
        '<dt>Credencial</dt><dd>' + (it.credentialConfigured ? 'no OpenBao' : 'ausente') + '</dd>' +
        '<dt>Webhook</dt><dd>' + (it.webhookSecretConfigured ? 'segredo no OpenBao' : 'sem segredo') + '</dd>' +
        '<dt>Atualizado</dt><dd>' + esc(it.updatedAt || '—') + (it.updatedBy ? ' por ' + esc(it.updatedBy) : '') + '</dd>' +
        '<dt>Mensagem</dt><dd>' + esc(it.message || '—') + '</dd>';
    }
    var oa = st.oauth || {};
    var oauthReady = st.oauthConfigured === true;
    var oPill = q('[data-gh-oauth-pill]'), oLine = q('[data-gh-oauth-line]'), oHint = q('[data-gh-oauth-hint]');
    if (oPill) {
      var oCls = 'is-off', oTxt = 'GitHub não conectado';
      if (oa.connected && (oa.reauthorizeRequired || oa.expired)) { oCls = 'is-err'; oTxt = 'Conexão expirada — reconecte'; }
      else if (oa.connected) { oCls = 'is-ok'; oTxt = 'Conectado ao GitHub' + (oa.login ? ' como ' + oa.login : ''); }
      else if (!oauthReady) { oCls = 'is-warn'; oTxt = 'OAuth indisponível neste servidor'; }
      oPill.className = 'ghi-pill ' + oCls;
      oPill.textContent = oTxt;
    }
    if (oLine) {
      var oParts = [];
      if (oa.connected) {
        if (oa.scopes && oa.scopes.length) { oParts.push('escopos: ' + oa.scopes.join(', ')); }
        if (oa.expiresAt) {
          oParts.push('expira em ' + oa.expiresAt + (oa.hasRefresh ? ' (renova automaticamente)' : ' (sem refresh token)'));
        } else if (st.oauthConfigured !== false) {
          oParts.push('token sem expiração');
        }
        if (oa.lastRefreshAt) { oParts.push('renovado em ' + oa.lastRefreshAt); }
        else if (oa.connectedAt) { oParts.push('conectado em ' + oa.connectedAt); }
      } else if (it.mode && it.mode !== 'oauth' && it.credentialConfigured) {
        oParts.push('credencial atual: modo ' + it.mode + (it.credentialLast4 ? ' (final ' + it.credentialLast4 + ')' : ''));
      }
      oLine.textContent = oParts.join(' · ');
    }
    if (oHint) {
      oHint.textContent = oauthReady
        ? ('OAuth app configurado' + (st.oauthClientId ? ' (client id ' + st.oauthClientId + ')' : '') +
           ' · fluxo ' + (oa.pkce === false ? 'state' : 'state + PKCE S256') +
           '. O GitHub mostra a tela de autorização dos escopos ' + ((oa.scopesRequested || []).join(', ') || 'repo, read:user') +
           '; o token fica no OpenBao e é renovado automaticamente quando expira.')
        : 'OAuth app do GitHub não está configurado neste servidor (faltam CLOUDIF_GITHUB_OAUTH_CLIENT_ID e CLOUDIF_GITHUB_OAUTH_CLIENT_SECRET no portal). Use PAT ou GitHub App em "Usar PAT ou GitHub App (alternativa)".';
    }
    syncOauthButtons();
    var envNote = q('[data-gh-env]');
    if (envNote) {
      var flags = [];
      if (st.secretStoreConfigured === false) { flags.push('OpenBao não configurado neste servidor'); }
      if (st.oauthConfigured === false) { flags.push('OAuth app não configurado (use PAT ou GitHub App)'); }
      envNote.textContent = flags.length ? flags.join(' · ') : 'Cofre OpenBao e OAuth app disponíveis.';
    }
    qa('[data-gh-action]').forEach(function (btn) {
      btn.disabled = !(canManage && csrfOk);
    });
  }
  function syncOauthButtons() {
    var oa = (st && st.oauth) || {};
    var start = q('[data-gh-oauth-start]');
    if (start) { start.disabled = !(canManage && csrfOk && st && st.oauthConfigured === true); }
    var refresh = q('[data-gh-oauth-refresh]');
    if (refresh) {
      refresh.hidden = !(oa.connected && oa.hasRefresh);
      refresh.disabled = !(canManage && csrfOk);
    }
  }
  function loadState(quiet) {
    api('', 'GET').then(function (d) {
      if (d && d.ok) {
        paint(d);
        if (!quiet) { say('test', 'Status atualizado.', 'ok'); }
        return;
      }
      say('test', 'Falha ao ler o estado: ' + describe(d), 'err');
    }).catch(function () { say('test', 'Falha de rede ao ler o estado.', 'err'); });
  }

  function connect() {
    var modeSel = q('[data-gh-mode]');
    var mode = modeSel ? modeSel.value : 'pat';
    var payload = { mode: mode };
    if (mode === 'app') {
      payload.appId = (q('[data-gh-app-id]') || {}).value || '';
      payload.installationId = (q('[data-gh-installation-id]') || {}).value || '';
      payload.privateKey = (q('[data-gh-private-key]') || {}).value || '';
      payload.appId = payload.appId.replace(/\s+/g, '');
      payload.installationId = payload.installationId.replace(/\s+/g, '');
      if (!payload.appId || !payload.installationId || !payload.privateKey) {
        say('cred', 'Informe App ID, Installation ID e a chave privada PEM.', 'err');
        return;
      }
    } else {
      var input = q(mode === 'oauth' ? '[data-gh-oauth-token]' : '[data-gh-pat-token]');
      payload.token = input ? input.value : '';
      if (!payload.token) { say('cred', 'Informe o token do GitHub.', 'err'); return; }
    }
    var btn = q('[data-gh-connect]');
    busy(btn, true, 'Validando...');
    say('cred', 'Validando credencial no GitHub e guardando no OpenBao...', 'note');
    api('/connect', 'POST', payload).then(function (d) {
      if (d && d.ok) {
        qa('[data-gh-pat-token],[data-gh-oauth-token],[data-gh-private-key]').forEach(function (el) { el.value = ''; });
        paint(d);
        say('cred', 'Credencial validada e guardada no OpenBao. Agora escolha o repositório na etapa 2.', 'ok');
        return;
      }
      if (codeOf(d) === 'oauth_flow_required' && d.authorizeUrl) { window.location.href = d.authorizeUrl; return; }
      say('cred', 'Falha ao conectar: ' + describe(d), 'err');
    }).catch(function () { say('cred', 'Falha de rede ao validar a credencial.', 'err'); }).finally(function () { busy(btn, false); });
  }
  function oauthStart() {
    var btn = q('[data-gh-oauth-start]');
    if (btn) { btn.disabled = true; }
    say('cred', 'Gerando a autorização do GitHub (state + PKCE)...', 'note');
    api('/oauth/start', 'GET').then(function (d) {
      if (d && d.ok && d.authorizeUrl) { window.location.href = d.authorizeUrl; return; }
      say('cred', 'Não foi possível iniciar o OAuth: ' + describe(d), 'err');
      syncOauthButtons();
    }).catch(function () { say('cred', 'Falha de rede ao iniciar o OAuth.', 'err'); syncOauthButtons(); });
  }
  function oauthRefresh() {
    var btn = q('[data-gh-oauth-refresh]');
    busy(btn, true, 'Renovando...');
    say('cred', 'Renovando o token OAuth no GitHub...', 'note');
    api('/oauth/refresh', 'POST', {}).then(function (d) {
      if (d && d.ok) { paint(d); say('cred', 'Token OAuth renovado e guardado no OpenBao.', 'ok'); }
      else { say('cred', 'Falha ao renovar: ' + describe(d), 'err'); }
    }).catch(function () { say('cred', 'Falha de rede ao renovar o token.', 'err'); }).finally(function () { busy(btn, false); });
  }
  function consumeOauthReturn() {
    var qs;
    try { qs = new URLSearchParams(window.location.search || ''); } catch (e) { return; }
    var res = qs.get('ghoauth');
    if (!res) { return; }
    var reason = qs.get('ghreason') || '';
    if (res === 'connected') {
      say('cred', 'GitHub conectado. Escolha o repositório e a branch padrão na etapa 2.', 'ok');
      selectTab('repo');
    } else if (res === 'error') {
      say('cred', 'A conexão com GitHub não foi concluída: ' + (KNOWN[reason] || ('erro ' + (reason || 'desconhecido') + '.')), 'err');
    }
    try {
      qs.delete('ghoauth'); qs.delete('ghreason'); qs.delete('ghlogin');
      var rest = qs.toString();
      var clean = window.location.pathname + (rest ? '?' + rest : '') + (window.location.hash || '');
      window.history.replaceState({}, '', clean);
    } catch (e) {}
  }
  function loadRepos() {
    var btn = q('[data-gh-load-repos]');
    busy(btn, true, 'Carregando...');
    say('repo', 'Consultando repositórios no GitHub...', 'note');
    api('/repos', 'GET').then(function (d) {
      if (!d || !d.ok) { say('repo', 'Falha ao listar repositórios: ' + describe(d), 'err'); return; }
      var sel = q('[data-gh-repo-select]');
      var repos = d.repos || [];
      if (sel) {
        /* Opções montadas com esc() (fullName/defaultBranch vêm da API do GitHub). */
        sel.innerHTML = '<option value="">— selecione —</option>' + repos.map(function (r) {
          return '<option value="' + esc(r.fullName) + '" data-default="' + esc(r.defaultBranch || '') + '">' + esc(r.fullName) + (r.private ? ' (privado)' : '') + '</option>';
        }).join('');
      }
      var wrap = q('[data-gh-repo-list-wrap]'); if (wrap) { wrap.hidden = repos.length === 0; }
      say('repo', repos.length ? (repos.length + ' repositório(s) disponível(is).') : 'Nenhum repositório visível para esta credencial.', repos.length ? 'ok' : 'note');
    }).catch(function () { say('repo', 'Falha de rede ao listar repositórios.', 'err'); }).finally(function () { busy(btn, false); });
  }
  function loadBranches() {
    var ownerEl = q('[data-gh-owner]'), repoEl = q('[data-gh-repo]');
    var owner = ownerEl ? ownerEl.value.trim() : '', repo = repoEl ? repoEl.value.trim() : '';
    if (!owner || !repo) { say('repo', 'Informe owner e repositório antes de carregar branches.', 'err'); return; }
    var btn = q('[data-gh-load-branches]');
    busy(btn, true, 'Carregando...');
    api('/branches?owner=' + encodeURIComponent(owner) + '&repo=' + encodeURIComponent(repo), 'GET').then(function (d) {
      if (!d || !d.ok) { say('repo', 'Falha ao listar branches: ' + describe(d), 'err'); return; }
      var list = q('[data-gh-branch-list]');
      var branches = d.branches || [];
      if (list) {
        /* Nomes de branch escapados por esc(). */
        list.innerHTML = branches.map(function (b) {
          return '<option value="' + esc(b.name) + '">' + (b.default ? 'padrão' : '') + '</option>';
        }).join('');
      }
      var branchEl = q('[data-gh-branch]');
      if (branchEl && !branchEl.value && d.defaultBranch) { branchEl.value = d.defaultBranch; }
      say('repo', branches.length + ' branch(es) encontrada(s).', 'ok');
    }).catch(function () { say('repo', 'Falha de rede ao listar branches.', 'err'); }).finally(function () { busy(btn, false); });
  }
  function saveRepo() {
    var ownerEl = q('[data-gh-owner]'), repoEl = q('[data-gh-repo]'), branchEl = q('[data-gh-branch]');
    var owner = ownerEl ? ownerEl.value.trim() : '', repo = repoEl ? repoEl.value.trim() : '', branch = branchEl ? branchEl.value.trim() : '';
    if (!owner || !repo) { say('repo', 'Informe owner e repositório.', 'err'); return; }
    var btn = q('[data-gh-save-repo]');
    busy(btn, true, 'Salvando...');
    api('/repo', 'POST', { owner: owner, repo: repo, branch: branch }).then(function (d) {
      if (d && d.ok) { paint(d); say('repo', 'Repositório e branch salvos em project_integrations.', 'ok'); }
      else { say('repo', 'Falha ao salvar: ' + describe(d), 'err'); }
    }).catch(function () { say('repo', 'Falha de rede ao salvar o repositório.', 'err'); }).finally(function () { busy(btn, false); });
  }
  function saveWebhook(action) {
    var payload = { action: action };
    if (action === 'set') {
      var input = q('[data-gh-webhook-secret]');
      payload.secret = input ? input.value : '';
      if (!payload.secret) { say('hook', 'Informe o segredo do webhook.', 'err'); return; }
    }
    var btn = q(action === 'set' ? '[data-gh-webhook-set]' : '[data-gh-webhook-generate]');
    busy(btn, true, 'Salvando...');
    api('/webhook', 'POST', payload).then(function (d) {
      if (d && d.ok) {
        var input = q('[data-gh-webhook-secret]'); if (input) { input.value = ''; }
        paint(d);
        say('hook', action === 'generate' ? 'Segredo gerado e guardado no OpenBao (o valor não é exibido).' : 'Segredo guardado no OpenBao (o valor não é exibido).', 'ok');
      } else { say('hook', 'Falha ao salvar o segredo: ' + describe(d), 'err'); }
    }).catch(function () { say('hook', 'Falha de rede ao salvar o segredo.', 'err'); }).finally(function () { busy(btn, false); });
  }
  function runTest() {
    var btn = q('[data-gh-test]');
    busy(btn, true, 'Testando...');
    api('/test', 'POST', {}).then(function (d) {
      if (d && d.ok) {
        paint(d);
        var r = (d.repo && d.repo.fullName) || '—';
        var b = (d.branch && d.branch.name) || '—';
        var be = d.branch && d.branch.exists;
        say('test', 'Conexão OK: GitHub ' + (d.login || '?') + ' · ' + r + ' · branch ' + b + (be ? ' (existe).' : ' (NÃO encontrada).'), be ? 'ok' : 'err');
      } else { say('test', 'Teste falhou: ' + describe(d), 'err'); }
    }).catch(function () { say('test', 'Falha de rede ao testar.', 'err'); }).finally(function () { busy(btn, false); });
  }
  function postAction(name, label) {
    var btn = q('[data-gh-' + name + ']');
    busy(btn, true, '...');
    api('/' + name, 'POST', {}).then(function (d) {
      if (d && d.ok) { paint(d); say('test', label + ' concluído.', 'ok'); }
      else { say('test', label + ' falhou: ' + describe(d), 'err'); }
    }).catch(function () { say('test', 'Falha de rede.', 'err'); }).finally(function () { busy(btn, false); });
  }

  on('[data-gh-refresh]', 'click', function () { loadState(false); });
  on('[data-gh-mode]', 'change', toggleMode);
  on('[data-gh-connect]', 'click', connect);
  on('[data-gh-oauth-start]', 'click', oauthStart);
  on('[data-gh-oauth-refresh]', 'click', oauthRefresh);
  on('[data-gh-load-repos]', 'click', loadRepos);
  on('[data-gh-repo-select]', 'change', function () {
    var full = this.value || '';
    if (!full) { return; }
    var parts = full.split('/');
    var ownerEl = q('[data-gh-owner]'), repoEl = q('[data-gh-repo]'), branchEl = q('[data-gh-branch]');
    if (ownerEl) { ownerEl.value = parts[0] || ''; }
    if (repoEl) { repoEl.value = parts[1] || ''; }
    var opt = this.options[this.selectedIndex];
    var def = opt ? opt.getAttribute('data-default') : '';
    if (branchEl) { branchEl.value = def || 'main'; }
  });
  on('[data-gh-load-branches]', 'click', loadBranches);
  on('[data-gh-save-repo]', 'click', saveRepo);
  on('[data-gh-webhook-set]', 'click', function () { saveWebhook('set'); });
  on('[data-gh-webhook-generate]', 'click', function () { saveWebhook('generate'); });
  on('[data-gh-test]', 'click', runTest);
  on('[data-gh-activate]', 'click', function () { postAction('activate', 'Ativar'); });
  on('[data-gh-pause]', 'click', function () { postAction('pause', 'Pausar'); });
  on('[data-gh-disconnect]', 'click', function () {
    if (window.confirm('Desvincular a integração GitHub deste projeto? A credencial e o segredo do webhook são removidos do OpenBao; o repositório Forgejo e o histórico são preservados.')) {
      postAction('disconnect', 'Desvincular');
    }
  });

  if (!csrfOk) {
    say('cred', 'Sessão sem token CSRF. Recarregue a página para o portal injetar o token antes de salvar.', 'err');
  } else if (!canManage) {
    say('cred', 'Você tem acesso de leitura; somente dono, admin ou ACL developer+ pode alterar a integração.', 'note');
  }
  toggleMode();
  syncOauthButtons();
  consumeOauthReturn();
  if (csrfOk) { loadState(true); }
})();
</script>"""


def card(slug: str, actor: str = "", csrf: str = "", can_manage: bool = True) -> str:
    """Card do wizard GitHub (HTML+CSS+JS autocontido, sem segredos)."""
    slug = _slug(slug)
    uid = "ghi" + hashlib.sha1((slug + str(time.time())).encode("utf-8")).hexdigest()[:8]
    base_path = "/cloudiff/portal/api/projects/" + urllib.parse.quote(slug, safe="") + "/integrations/github"
    body = (
        _CARD_HTML.replace("__GH_UID__", uid)
        .replace("__GH_BASE__", _esc(base_path))
        .replace("__GH_CSRF__", _esc(str(csrf or "")))
        .replace("__GH_MANAGE__", "1" if can_manage else "0")
    )
    script = _CARD_JS.replace("__GH_UID__", uid)
    return _CARD_CSS + body.replace("<!-- __GH_SCRIPT__ -->", script)


# ---------------------------------------------------------------------------
# Diagnóstico / CLI
# ---------------------------------------------------------------------------
def feature_state() -> dict[str, Any]:
    cfg = _oauth_config()
    return {
        "ok": True,
        "enabled": enabled(),
        "flag": FLAG_ENV,
        "secretStoreConfigured": secret_store_configured(),
        "oauthConfigured": bool(cfg["configured"]),
        "oauthClientId": str(cfg["client_id"] or ""),
        "oauthSource": str(cfg["source"] or "none"),
        "oauthFlow": "pkce-s256" if cfg["pkce"] else "state",
        "oauthScopes": list(cfg["scopes"]),
        "oauthAuthorizeUrl": str(cfg["authorize_url"]),
        "oauthTokenUrl": str(cfg["token_url"]),
        "webhookEvents": list(WEBHOOK_EVENTS),
        "secretValuesIncluded": False,
    }


def oauth_status() -> dict[str, Any]:
    cfg = _oauth_config()
    return {
        "ok": True,
        "oauthConfigured": bool(cfg["configured"]),
        "oauthClientId": str(cfg["client_id"] or ""),
        "oauthSource": str(cfg["source"] or "none"),
        "pkce": bool(cfg["pkce"]),
        "scopes": list(cfg["scopes"]),
        "authorizeUrl": str(cfg["authorize_url"]),
        "tokenUrl": str(cfg["token_url"]),
        "redirectTemplate": str(cfg["redirect_uri"] or "(por projeto: /cloudiff/portal/api/projects/<slug>/integrations/github/oauth/callback)"),
        "secretStoreConfigured": secret_store_configured(),
        "secretValuesIncluded": False,
    }


def oauth_app_set(client_id: str, client_secret: str, actor: str = "cli") -> dict[str, Any]:
    """Registra o OAuth App no OpenBao (portal/github/_oauth-app) sem imprimir o segredo."""
    cid = str(client_id or "").strip()
    secret = str(client_secret or "").strip()
    if not OAUTH_CLIENT_ID_RE.match(cid):
        raise IntegrationError("invalid_client_id", "Client ID do OAuth app inválido.", 422)
    if not (16 <= len(secret) <= 200) or re.search(r"[\x00-\x20\x7f]", secret):
        raise IntegrationError("invalid_client_secret", "Client Secret do OAuth app inválido.", 422)
    if not secret_store_configured():
        raise IntegrationError("secret_store_unconfigured", "O cofre OpenBao não está configurado no servidor.", 503)
    version = vault_put_doc(OAUTH_VAULT_APP_SLUG, {
        "client_id": cid, "client_secret": secret, "updated_at": _now(), "updated_by": actor,
    })
    _oauth_clear_cache()
    return {"ok": True, "oauthConfigured": True, "oauthSource": "vault", "oauthClientId": cid,
            "secretRef": _secret_ref(OAUTH_VAULT_APP_SLUG), "version": version, "secretValuesIncluded": False}


def oauth_app_clear() -> dict[str, Any]:
    if not secret_store_configured():
        raise IntegrationError("secret_store_unconfigured", "O cofre OpenBao não está configurado no servidor.", 503)
    vault_delete_doc(OAUTH_VAULT_APP_SLUG)
    _oauth_clear_cache()
    return {"ok": True, "removed": True, "secretValuesIncluded": False}


def bootstrap_schema(db_path: str | None = None) -> dict[str, Any]:
    global _SCHEMA_READY
    if db_path:
        os.environ[DB_ENV] = str(db_path)
    con = _connect()
    try:
        ensure_schema(con)
        cols = sorted(c for c in _columns(con, "project_integrations") if c.startswith("github_"))
        _mark_ready()
        return {"ok": True, "db": _db_path(), "githubColumns": len(cols), "secretValuesIncluded": False}
    finally:
        con.close()


def main(argv: list[str] | None = None) -> int:
    import argparse
    import sys
    parser = argparse.ArgumentParser(description="CloudIFF GitHub integration (G1+G4) — diagnóstico/DDL/OAuth App")
    parser.add_argument("--feature", action="store_true", help="imprime o estado da flag/cofre (sem segredos)")
    parser.add_argument("--schema", action="store_true", help="aplica as colunas github_* (idempotente)")
    parser.add_argument("--db", default="", help="caminho do SQLite do portal")
    parser.add_argument("--card", default="", help="renderiza o card para um slug (HTML)")
    parser.add_argument("--oauth-status", action="store_true", help="estado do OAuth app (sem segredos)")
    parser.add_argument("--oauth-app-set", default="", metavar="CLIENT_ID",
                        help="grava o OAuth app no OpenBao; o CLIENT_SECRET é lido do stdin")
    parser.add_argument("--oauth-app-clear", action="store_true", help="remove o OAuth app do OpenBao")
    parser.add_argument("--actor", default="cli", help="autor da operação no OpenBao")
    args = parser.parse_args(argv)
    try:
        if args.feature:
            print(_json_dumps(feature_state()))
        if args.schema:
            print(_json_dumps(bootstrap_schema(args.db or None)))
        if args.card:
            print(card(args.card, "cli", "", True))
        if args.oauth_status:
            print(_json_dumps(oauth_status()))
        if args.oauth_app_set:
            secret = sys.stdin.read().strip() if not sys.stdin.isatty() else ""
            if not secret:
                print(_json_dumps({"ok": False, "error": {"code": "missing_client_secret",
                                                         "message": "Informe o client secret pelo stdin."}}))
                return 2
            print(_json_dumps(oauth_app_set(args.oauth_app_set, secret, args.actor)))
        if args.oauth_app_clear:
            print(_json_dumps(oauth_app_clear()))
    except IntegrationError as exc:
        print(_json_dumps({"ok": False, "error": {"code": exc.code, "message": exc.message},
                           "secretValuesIncluded": False}))
        return 1
    if not (args.feature or args.schema or args.card or args.oauth_status or args.oauth_app_set or args.oauth_app_clear):
        parser.print_help()
    return 0


if __name__ == "__main__":
    raise SystemExit(main())
