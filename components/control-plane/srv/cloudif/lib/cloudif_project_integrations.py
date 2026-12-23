#!/usr/bin/env python3
"""Serviço da aba "Integrações" do Portal CloudIFF (feature ``integracoes-v1``).

Entrega **backend puro**, offline e aditivo:

* push mirror Forgejo -> GitHub (o Forgejo faz o push; o Portal só configura e lê o estado);
* webhooks Git (CRUD + teste + rotação de segredo write-only);
* persistência SQLite em tabelas ``integration_*`` (o banco do Portal já tem uma tabela
  ``project_integrations`` de provisionamento e ela **não** é alterada);
* credencial de destino cifrada com AES-256-GCM em tabela própria;
* auditoria append-only em sucesso **e** falha, sempre sem segredo;
* CSRF e permissões decididos no servidor.

Contrato de borda (usado pelo shim ``cloudif_portal_v2_coexist.py``)::

    handle_get(slug, operation, query, user) -> (status, body)
    handle_post(slug, operation, payload, user, csrf_ok) -> (status, body)

Princípios que não podem ser quebrados neste módulo:

1. nenhuma resposta HTTP contém credencial, segredo, ciphertext, nonce, prefixo ou hash;
2. nenhum log/print contém payload, ``Authorization`` ou credencial;
3. o Portal **não** faz push ao GitHub: quem faz é o Forgejo;
4. fonte que é pull mirror (``mirror:true``) é recusada com 409 ``source_is_pull_mirror``;
5. destino igual à origem é recusado com 409 ``destination_equals_source``;
6. filtro de branches é obrigatório, não vazio e no máximo 8 padrões;
7. ``acknowledge_overwrite`` é obrigatório na criação; ``confirm`` é obrigatório no disable;
8. flag desligada => 404 ``flag_disabled`` com ``state:"disabled"`` e nenhum efeito.

Dependências: stdlib + ``cryptography`` (opcional em runtime para leitura de estado; obrigatória
para gravar/rotacionar credencial). Sem ``cryptography`` ou sem chave a gravação falha fechada
com 503 ``integration_key_unavailable`` — não existe fallback em texto claro.
"""
from __future__ import annotations

import base64
import calendar
import hashlib
import ipaddress
import json
import os
import re
import socket
import sqlite3
import threading
import time
import urllib.error
import urllib.parse
import urllib.request
import uuid
from contextlib import contextmanager
from pathlib import Path
from typing import Any, Iterator

try:
    from cloudif_roles import WRITE_RANK, role_rank
except ModuleNotFoundError:  # carregamento por caminho absoluto, sem /srv/cloudif/lib no sys.path
    import sys
    sys.path.insert(0, str(Path(__file__).resolve().parent))
    from cloudif_roles import WRITE_RANK, role_rank

# ---------------------------------------------------------------------------
# Constantes de produto / configuração
# ---------------------------------------------------------------------------
ENABLED_ENV = "CLOUDIF_INTEGRATIONS_ENABLED"
DB_ENV = "CLOUDIF_PORTAL_DB"
PRODUCTION_DB = "/var/lib/cloudif/portal/cloudif-portal.db"
KEY_PATH_ENV = "CLOUDIF_INTEGRATIONS_KEY_PATH"
DEFAULT_KEY_PATH = "/etc/cloudif/portal/integrations.key"

FORGEJO_URL_ENV = "FORGEJO_URL"
FORGEJO_TOKEN_ENV = "FORGEJO_TOKEN"
FORGEJO_TOKEN_FALLBACK_ENV = "CLOUDIF_INTEGRATIONS_FORGEJO_TOKEN"
FORGEJO_ENV_FILE_ENV = "CLOUDIF_INTEGRATIONS_FORGEJO_ENV_FILE"
FORGEJO_ENV_FILE = "/etc/cloudif/portal-forgejo-read.env"
FORGEJO_DEFAULT_URL = "https://cloudiff.duckdns.org/git/api/v1"
FORGEJO_TIMEOUT_SECONDS = 8.0
FORGEJO_TIMEOUT_ENV = "CLOUDIF_INTEGRATIONS_FORGEJO_TIMEOUT"
FORGEJO_MAX_RESPONSE_BYTES = 65536

GITHUB_HOST_ENV = "CLOUDIF_INTEGRATIONS_GITHUB_HOST"
GITHUB_USERNAME_ENV = "CLOUDIF_INTEGRATIONS_GITHUB_USERNAME"
DEFAULT_GITHUB_HOST = "github.com"
DEFAULT_GITHUB_USERNAME = "x-access-token"

MAX_BODY_BYTES = 262144          # mesmo teto do release-flow
MAX_HOOKS_PER_PROJECT = 10       # §6.3 do plano
MAX_BRANCH_PATTERNS = 8          # §4.3 do plano
MIN_INTERVAL_SECONDS = 5 * 60    # contrato desta entrega (Forgejo efetivo: [mirror] MIN_INTERVAL)
MAX_INTERVAL_SECONDS = 24 * 3600
SYNC_DEDUPE_SECONDS = 60
PENDING_WINDOW_ENV = "CLOUDIF_INTEGRATIONS_SYNC_DEDUPE_SECONDS"

INTEGRATION = "github_push_mirror"
PURPOSE_GITHUB = "github_token"
PURPOSE_HOOK = "hook_secret"
CIPHER = "aes256gcm-v1"
CIPHER_AAD = b"cloudif-integrations-v1"
ADMIN_GROUP = "cloudif-tenants-admin"
WRITE_ROLES = ("owner", "developer", "editor", "maintainer", "admin", "write", "manager")  # legado; gate real usa role_rank

#: vocabulário real do Forgejo 15.0.12 (audit-forgejo §3.6 / plano §5.4).
VALID_HOOK_EVENTS = (
    "push",
    "create",
    "delete",
    "repository",
    "release",
    "issues",
    "action_run_success",
    "action_run_failure",
    "action_run_recover",
)

SLUG_RE = re.compile(r"^[a-z0-9][a-z0-9-]{0,62}$")
OWNER_RE = re.compile(r"^[A-Za-z0-9](?:[A-Za-z0-9-]{0,37}[A-Za-z0-9])?$")
REPO_RE = re.compile(r"^[A-Za-z0-9._-]{1,100}$")
BRANCH_TOKEN_RE = re.compile(r"^[A-Za-z0-9._*/-]{1,120}$")
REF_RE = re.compile(r"^[A-Za-z0-9._/-]{1,120}$")
HOST_RE = re.compile(r"^[a-z0-9](?:[a-z0-9-]{0,61}[a-z0-9])?(?:\.[a-z0-9](?:[a-z0-9-]{0,61}[a-z0-9])?)+$")
CONTROL_CHARS_RE = re.compile(r"[\x00-\x1f\x7f]")

#: chaves que **nunca** podem sair numa resposta/ser gravadas em auditoria.
FORBIDDEN_KEYS = frozenset({
    "credential",
    "credentials",
    "credential_value",
    "credentialvalue",
    "secret",
    "secrets",
    "secret_value",
    "ciphertext",
    "cipher",
    "nonce",
    "token",
    "access_token",
    "refresh_token",
    "remote_password",
    "password",
    "plaintext",
    "authorization",
    "private_key",
})
FORBIDDEN_KEY_SUBSTRINGS = ("password", "ciphertext", "private_key", "authorization", "bearer")

#: allowlist de chaves de ``detail_json`` na auditoria (nada de valor de formulário).
AUDIT_DETAIL_KEYS = frozenset({
    "destination",
    "branches",
    "interval",
    "syncOnCommit",
    "httpCode",
    "code",
    "hookId",
    "remoteId",
    "remoteName",
    "host",
    "reason",
    "revision",
    "deduplicated",
    "source",
    "pullMirror",
    "repoId",
    "events",
})


# ---------------------------------------------------------------------------
# Erros de domínio
# ---------------------------------------------------------------------------
class IntegrationError(Exception):
    """Erro com código estável; vira ``{ok:false,error:{code,message}}`` na borda HTTP."""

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
            error["detail"] = sanitize_tree(self.detail)
        return {
            "ok": False,
            "error": error,
            "effectsExecuted": False,
            "secretValuesIncluded": False,
        }


# ---------------------------------------------------------------------------
# Configuração (env; nada é lido no import)
# ---------------------------------------------------------------------------
ENABLED_VALUES = frozenset({"1", "on", "true", "yes", "sim", "enabled"})


def integration_enabled() -> bool:
    """Feature flag ``CLOUDIF_INTEGRATIONS_ENABLED``; default **desligada** (D1)."""
    return str(os.environ.get(ENABLED_ENV, "")).strip().lower() in ENABLED_VALUES


def feature_state() -> dict[str, Any]:
    """Estado da flag para boot/smoke — não abre banco e não fala com o Forgejo."""
    enabled = integration_enabled()
    return {
        "ok": True,
        "state": "enabled" if enabled else "disabled",
        "featureEnabled": enabled,
        "flag": ENABLED_ENV,
        "scope": "project",
        "secretValuesIncluded": False,
    }


def portal_db_path() -> Path:
    return Path(str(os.environ.get(DB_ENV) or PRODUCTION_DB))


def integrations_key_path() -> Path:
    return Path(str(os.environ.get(KEY_PATH_ENV) or DEFAULT_KEY_PATH))


def _env_float(name: str, default: float) -> float:
    try:
        value = float(str(os.environ.get(name, "")).strip())
        return value if value > 0 else float(default)
    except (TypeError, ValueError):
        return float(default)


def _read_env_file(path: str) -> dict[str, str]:
    """Lê ``CHAVE=valor`` de um ``.env`` 0600 sem nunca logar valores."""
    values: dict[str, str] = {}
    try:
        raw = Path(path).read_text(encoding="utf-8", errors="ignore")
    except OSError:
        return values
    for line in raw.splitlines():
        line = line.strip()
        if not line or line.startswith("#") or "=" not in line:
            continue
        key, _, value = line.partition("=")
        key = key.strip()
        if key.startswith("export "):
            key = key[len("export "):].strip()
        value = value.strip()
        if len(value) >= 2 and value[0] == value[-1] and value[0] in {'"', "'"}:
            value = value[1:-1]
        if key:
            values[key] = value
    return values


def normalize_forgejo_base(raw: str | None) -> str:
    """Normaliza ``FORGEJO_URL`` para a base da API (``.../api/v1``)."""
    text = str(raw or "").strip() or FORGEJO_DEFAULT_URL
    if "://" not in text:
        text = "https://" + text
    parsed = urllib.parse.urlsplit(text)
    path = parsed.path.rstrip("/")
    if path.endswith("/api/v1"):
        api_path = path
    elif path.endswith("/git"):
        api_path = path + "/api/v1"
    elif path in ("", "/"):
        api_path = "/git/api/v1"
    else:
        api_path = path + "/api/v1"
    return urllib.parse.urlunsplit((
        (parsed.scheme or "https").lower(),
        parsed.netloc,
        api_path,
        "",
        "",
    ))


def forgejo_settings() -> dict[str, Any]:
    """Base/token/timeout do Forgejo. Token: env dedicada -> env do Portal -> arquivo 0600."""
    raw_url = str(os.environ.get(FORGEJO_URL_ENV) or "").strip()
    token = str(os.environ.get(FORGEJO_TOKEN_ENV) or "").strip()
    if not token:
        token = str(os.environ.get(FORGEJO_TOKEN_FALLBACK_ENV) or "").strip()
    if not raw_url or not token:
        env_file = str(os.environ.get(FORGEJO_ENV_FILE_ENV) or FORGEJO_ENV_FILE)
        file_values = _read_env_file(env_file)
        raw_url = raw_url or str(file_values.get(FORGEJO_URL_ENV) or "").strip()
        token = token or str(file_values.get(FORGEJO_TOKEN_ENV) or "").strip()
    return {
        "baseUrl": normalize_forgejo_base(raw_url),
        "token": token,
        "configured": bool(token),
        "timeout": _env_float(FORGEJO_TIMEOUT_ENV, FORGEJO_TIMEOUT_SECONDS),
        "envFile": str(os.environ.get(FORGEJO_ENV_FILE_ENV) or FORGEJO_ENV_FILE),
    }


def github_host() -> str:
    return str(os.environ.get(GITHUB_HOST_ENV) or DEFAULT_GITHUB_HOST).strip().lower() or DEFAULT_GITHUB_HOST


def github_username() -> str:
    return str(os.environ.get(GITHUB_USERNAME_ENV) or DEFAULT_GITHUB_USERNAME).strip() or DEFAULT_GITHUB_USERNAME


# ---------------------------------------------------------------------------
# Sanitização / serialização
# ---------------------------------------------------------------------------
def _is_forbidden_key(key: str) -> bool:
    lowered = str(key or "").strip().lower()
    if not lowered:
        return False
    if lowered in FORBIDDEN_KEYS:
        return True
    return any(part in lowered for part in FORBIDDEN_KEY_SUBSTRINGS)


def sanitize_tree(value: Any) -> Any:
    """Remove recursivamente qualquer chave proibida (defesa em profundidade)."""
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
    """Caminhos de chaves proibidas presentes no payload (usado pelos testes)."""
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


def scrub_text(value: Any, limit: int = 300) -> str:
    """Texto curto e seguro para estado/erro (sem controle, sem userinfo de URL)."""
    text = CONTROL_CHARS_RE.sub(" ", str(value or "")).strip()
    text = re.sub(r"(://)[^/@\s]+@", r"\1***@", text)
    return text[:limit]


def _now() -> str:
    return time.strftime("%Y-%m-%dT%H:%M:%SZ", time.gmtime())


def _parse_iso(value: Any) -> float | None:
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


def _json_loads(value: Any, default: Any = None) -> Any:
    if isinstance(value, (dict, list)):
        return value
    try:
        return json.loads(str(value or ""))
    except (TypeError, ValueError):
        return default


def _json_dumps(value: Any) -> str:
    return json.dumps(value, ensure_ascii=False, separators=(",", ":"), sort_keys=True)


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


# ---------------------------------------------------------------------------
# Validações (tabela de casos inválidos do §9.1 do plano)
# ---------------------------------------------------------------------------
def validate_slug(slug: Any) -> str:
    text = str(slug or "").strip()
    if not SLUG_RE.match(text):
        raise IntegrationError("project_not_found", "Projeto não encontrado.", 404)
    return text


def validate_owner(value: Any) -> str:
    owner = str(value or "").strip()
    if not owner or not OWNER_RE.match(owner):
        raise IntegrationError(
            "invalid_destination_owner",
            "O proprietário do repositório de destino é inválido (use apenas letras, números e hífen).",
            400,
        )
    return owner


def validate_repo(value: Any) -> str:
    repo = str(value or "").strip()
    invalid = (
        not repo
        or not REPO_RE.match(repo)
        or repo in {".", ".."}
        or repo.endswith(".git")
        or repo.startswith(".")
    )
    if invalid:
        raise IntegrationError(
            "invalid_destination_repo",
            "O nome do repositório de destino é inválido.",
            400,
        )
    return repo


def validate_branches(value: Any) -> str:
    """Filtro de branches obrigatório (D5), até 8 padrões, com glob ``*``/``**``."""
    if isinstance(value, (list, tuple)):
        tokens = [str(item or "").strip() for item in value]
    elif isinstance(value, str):
        tokens = [item.strip() for item in value.split(",")]
    else:
        raise IntegrationError("invalid_branch_filter", "Informe o filtro de branches.", 400)
    tokens = [token for token in tokens if token]
    deduped: list[str] = []
    for token in tokens:
        if token not in deduped:
            deduped.append(token)
    if not deduped:
        raise IntegrationError(
            "branch_filter_required",
            "O filtro de branches é obrigatório: sem ele o Forgejo usa git push --mirror e apaga branches no destino.",
            400,
        )
    if len(deduped) > MAX_BRANCH_PATTERNS:
        raise IntegrationError(
            "too_many_branch_patterns",
            f"Informe no máximo {MAX_BRANCH_PATTERNS} padrões de branch.",
            400,
        )
    for token in deduped:
        if (
            not BRANCH_TOKEN_RE.match(token)
            or token in {"*", "**"}
            or ".." in token
            or "//" in token
            or token.startswith(("/", "-"))
            or token.endswith("/")
        ):
            raise IntegrationError(
                "invalid_branch_filter",
                "Padrão de branch inválido: use apenas letras, números, '.', '_', '-', '/' e glob.",
                400,
            )
    return ",".join(deduped)


_DURATION_TOKEN_RE = re.compile(r"([0-9]+(?:\.[0-9]+)?)(ns|us|µs|ms|s|m|h)")
_DURATION_UNITS = {"ns": 1e-9, "us": 1e-6, "µs": 1e-6, "ms": 1e-3, "s": 1.0, "m": 60.0, "h": 3600.0}


def parse_go_duration(value: Any) -> float:
    text = str(value or "").strip()
    if not text or text.startswith("-") or text.startswith("+"):
        raise IntegrationError("invalid_interval", "Intervalo inválido: use uma duração como 10m0s ou 1h0m0s.", 400)
    position = 0
    total = 0.0
    for match in _DURATION_TOKEN_RE.finditer(text):
        if match.start() != position:
            raise IntegrationError("invalid_interval", "Intervalo inválido: use uma duração como 10m0s ou 1h0m0s.", 400)
        total += float(match.group(1)) * _DURATION_UNITS[match.group(2)]
        position = match.end()
    if position != len(text):
        raise IntegrationError("invalid_interval", "Intervalo inválido: use uma duração como 10m0s ou 1h0m0s.", 400)
    return total


def format_go_duration(seconds: float) -> str:
    total = int(round(float(seconds)))
    hours, remainder = divmod(total, 3600)
    minutes, secs = divmod(remainder, 60)
    if hours:
        return f"{hours}h{minutes}m{secs}s"
    return f"{minutes}m{secs}s"


def validate_interval(value: Any) -> str:
    if value in (None, ""):
        raise IntegrationError("interval_required", "Informe o intervalo de sincronização (5m a 24h).", 400)
    seconds = parse_go_duration(value)
    if not float(seconds).is_integer():
        raise IntegrationError("invalid_interval", "O intervalo deve ser um número inteiro de segundos.", 400)
    if seconds < MIN_INTERVAL_SECONDS or seconds > MAX_INTERVAL_SECONDS:
        raise IntegrationError(
            "interval_out_of_range",
            "O intervalo precisa estar entre 5m0s e 24h0m0s.",
            400,
        )
    return format_go_duration(seconds)


def validate_credential(value: Any, *, required_label: str = "token do GitHub") -> str:
    text = str(value or "")
    if not 8 <= len(text) <= 512:
        raise IntegrationError("invalid_credential", f"O {required_label} precisa ter entre 8 e 512 caracteres.", 400)
    if CONTROL_CHARS_RE.search(text) or any(ch.isspace() for ch in text) or text.startswith("-"):
        raise IntegrationError("invalid_credential", f"O {required_label} contém caracteres inválidos.", 400)
    return text


def validate_hook_secret(value: Any) -> str:
    text = str(value or "")
    if not 8 <= len(text) <= 256:
        raise IntegrationError(
            "invalid_secret",
            "O segredo do webhook precisa ter entre 8 e 256 caracteres.",
            400,
        )
    if CONTROL_CHARS_RE.search(text) or any(ch.isspace() for ch in text) or text.startswith("-"):
        raise IntegrationError("invalid_secret", "O segredo do webhook contém caracteres inválidos.", 400)
    return text


def validate_hook_events(value: Any) -> list[str]:
    if isinstance(value, str):
        raw = [value]
    elif isinstance(value, (list, tuple)):
        raw = list(value)
    else:
        raise IntegrationError("hook_events_required", "Informe ao menos um evento para o webhook.", 400)
    events: list[str] = []
    for item in raw:
        name = str(item or "").strip().lower()
        if not name:
            continue
        if name not in VALID_HOOK_EVENTS:
            raise IntegrationError(
                "invalid_hook_event",
                "Evento de webhook inválido. Use o vocabulário do Forgejo (push, create, delete, repository, release, issues, action_run_*).",
                400,
                {"event": name[:40]},
            )
        if name not in events:
            events.append(name)
    if not events:
        raise IntegrationError("hook_events_required", "Informe ao menos um evento para o webhook.", 400)
    return events


def _blocked_host(host: str) -> bool:
    host = str(host or "").strip(".").lower()
    if not host:
        return True
    if host in {"localhost", "localhost.localdomain"}:
        return True
    if host.endswith((".localhost", ".local", ".internal", ".home.arpa")):
        return True
    try:
        address = ipaddress.ip_address(host)
    except ValueError:
        return False
    return not address.is_global or address.is_multicast or address.is_reserved


def validate_webhook_url(value: Any) -> str:
    """Só ``https`` para host público; bloqueia loopback/RFC1918/link-local/localhost/*.local."""
    text = str(value or "").strip()
    if not text or len(text) > 2048:
        raise IntegrationError("invalid_hook_url", "Informe uma URL de webhook válida.", 400)
    parsed = urllib.parse.urlsplit(text)
    if parsed.scheme.lower() != "https":
        raise IntegrationError("invalid_hook_scheme", "A URL do webhook precisa usar https.", 400)
    if parsed.username or parsed.password:
        raise IntegrationError("userinfo_not_allowed", "A URL do webhook não pode conter usuário ou senha.", 400)
    if parsed.fragment:
        raise IntegrationError("invalid_hook_url", "A URL do webhook não pode conter fragmento.", 400)
    for query_key in urllib.parse.parse_qs(parsed.query, keep_blank_values=True):
        if re.search(r"(token|secret|password|api[-_]?key|access[-_]?key)", str(query_key).lower()):
            raise IntegrationError(
                "hook_url_secret_not_allowed",
                "O segredo do webhook não pode ir na URL; use o campo secret (HMAC).",
                400,
            )
    try:
        host = (parsed.hostname or "").strip(".").lower()
        port = parsed.port
    except ValueError:
        raise IntegrationError("invalid_hook_url", "A URL do webhook é inválida.", 400) from None
    if not host:
        raise IntegrationError("invalid_hook_url", "A URL do webhook não tem host.", 400)
    if port not in (None, 443):
        raise IntegrationError("invalid_hook_port", "A URL do webhook precisa usar a porta 443.", 400)
    if _blocked_host(host):
        raise IntegrationError(
            "blocked_hook_host",
            "O host do webhook é interno ou local e não é permitido (proteção contra SSRF).",
            400,
        )
    if not HOST_RE.match(host):
        raise IntegrationError("invalid_hook_host", "O host do webhook é inválido.", 400)
    return text


def validate_ref(value: Any, default: str = "main") -> str:
    ref = str(value or default or "main").strip()
    if not ref or "*" in ref or ".." in ref or ref.startswith(("-", "/")) or not REF_RE.match(ref):
        raise IntegrationError("invalid_ref", "Referência de branch inválida.", 400)
    return ref


# ---------------------------------------------------------------------------
# Criptografia (AES-256-GCM; falha fechada sem chave/lib)
# ---------------------------------------------------------------------------
def _decode_key(raw: bytes) -> bytes | None:
    if len(raw) == 32:
        return raw
    text = raw.strip()
    if len(text) == 32:
        return text
    if len(text) == 64:
        try:
            return bytes.fromhex(text.decode("ascii"))
        except (ValueError, UnicodeDecodeError):
            pass
    try:
        decoded = base64.b64decode(text, validate=True)
    except Exception:
        decoded = b""
    if len(decoded) == 32:
        return decoded
    return None


def load_key(path: str | Path | None = None) -> bytes:
    """Lê a chave de 32 bytes; arquivo 0400, sem fallback em caso de erro."""
    target = Path(path) if path else integrations_key_path()
    try:
        raw = target.read_bytes()
    except OSError:
        raise IntegrationError(
            "integration_key_unavailable",
            "A chave de criptografia das integrações não está disponível; a gravação de credenciais está desabilitada.",
            503,
        ) from None
    if os.name == "posix":
        try:
            mode = target.stat().st_mode & 0o777
        except OSError:
            raise IntegrationError(
                "integration_key_unavailable",
                "Não foi possível verificar a permissão da chave de criptografia.",
                503,
            ) from None
        if mode & 0o077:
            raise IntegrationError(
                "integration_key_unavailable",
                "A chave de criptografia precisa ter permissão 0400 (sem leitura por grupo/outros).",
                503,
            )
    key = _decode_key(raw)
    if key is None or len(key) != 32:
        raise IntegrationError(
            "integration_key_unavailable",
            "A chave de criptografia das integrações é inválida (esperado 32 bytes, hex de 64 ou base64 de 32 bytes).",
            503,
        )
    return key


def key_id(key: bytes) -> str:
    """Referência versionada da chave — nunca a chave."""
    return "aes256gcm-v1:" + hashlib.sha256(key).hexdigest()[:16]


def _crypto_module():
    try:
        from cryptography.hazmat.primitives.ciphers.aead import AESGCM
    except Exception:
        raise IntegrationError(
            "integration_key_unavailable",
            "A biblioteca de criptografia não está instalada; a gravação de credenciais está desabilitada.",
            503,
        ) from None
    return AESGCM


def encrypt_secret(plaintext: str, path: str | Path | None = None) -> dict[str, Any]:
    """Cifra um segredo com nonce aleatório de 12 bytes por gravação."""
    material = str(plaintext or "")
    if not material:
        raise IntegrationError("invalid_credential", "Credencial vazia.", 400)
    key = load_key(path)
    aesgcm = _crypto_module()
    nonce = os.urandom(12)
    ciphertext = aesgcm(key).encrypt(nonce, material.encode("utf-8"), CIPHER_AAD)
    return {
        "cipher": CIPHER,
        "ciphertext": ciphertext,
        "nonce": nonce,
        "keyId": key_id(key),
    }


def decrypt_secret(ciphertext: bytes | memoryview, nonce: bytes | memoryview,
                   stored_key_id: str | None, path: str | Path | None = None) -> str:
    key = load_key(path)
    if stored_key_id and str(stored_key_id) != key_id(key):
        raise IntegrationError(
            "integration_key_unavailable",
            "A credencial foi cifrada com outra versão da chave e não pode ser lida.",
            503,
        )
    aesgcm = _crypto_module()
    try:
        plain = aesgcm(key).decrypt(bytes(nonce), bytes(ciphertext), CIPHER_AAD)
    except Exception:
        raise IntegrationError(
            "integration_key_unavailable",
            "Não foi possível decifrar a credencial armazenada.",
            503,
        ) from None
    try:
        return plain.decode("utf-8")
    except UnicodeDecodeError:
        raise IntegrationError(
            "integration_key_unavailable",
            "A credencial armazenada está corrompida.",
            503,
        ) from None


# ---------------------------------------------------------------------------
# DDL idempotente (§4.4 do plano — nomes finais, sem tocar project_integrations)
# ---------------------------------------------------------------------------
SCHEMA_SQL = """
CREATE TABLE IF NOT EXISTS integration_mirrors (
  project_slug     TEXT    NOT NULL,
  integration      TEXT    NOT NULL CHECK (integration IN ('github_push_mirror')),
  state            TEXT    NOT NULL CHECK (state IN ('disabled','active','error','pending')),
  config_json      TEXT    NOT NULL DEFAULT '{}',
  secret_id        TEXT,
  last_sync_at     TEXT,
  last_sync_code   INTEGER,
  last_sync_msg    TEXT,
  revision         INTEGER NOT NULL DEFAULT 1,
  created_by       TEXT    NOT NULL,
  created_at       TEXT    NOT NULL,
  updated_by       TEXT    NOT NULL,
  updated_at       TEXT    NOT NULL,
  PRIMARY KEY (project_slug, integration)
);

CREATE TABLE IF NOT EXISTS integration_secrets (
  secret_id    TEXT PRIMARY KEY,
  project_slug TEXT NOT NULL,
  integration  TEXT NOT NULL,
  purpose      TEXT NOT NULL CHECK (purpose IN ('github_token','hook_secret')),
  cipher       TEXT NOT NULL,
  ciphertext   BLOB NOT NULL,
  nonce        BLOB NOT NULL,
  key_id       TEXT NOT NULL,
  created_by   TEXT NOT NULL,
  created_at   TEXT NOT NULL,
  rotated_at   TEXT
);

CREATE TABLE IF NOT EXISTS integration_hooks (
  hook_id          INTEGER PRIMARY KEY AUTOINCREMENT,
  project_slug     TEXT NOT NULL,
  remote_hook_id   INTEGER,
  url              TEXT NOT NULL,
  events_json      TEXT NOT NULL,
  secret_id        TEXT,
  status           TEXT NOT NULL DEFAULT 'pending'
                   CHECK (status IN ('pending','active','failing','disabled')),
  last_delivery_at TEXT,
  last_delivery_code INTEGER,
  created_by TEXT NOT NULL, created_at TEXT NOT NULL, updated_by TEXT NOT NULL, updated_at TEXT NOT NULL
);

CREATE TABLE IF NOT EXISTS integration_audit (
  id           INTEGER PRIMARY KEY AUTOINCREMENT,
  at           TEXT NOT NULL,
  actor        TEXT NOT NULL,
  project_slug TEXT NOT NULL,
  integration  TEXT NOT NULL,
  action       TEXT NOT NULL,
  outcome      TEXT NOT NULL,
  detail_json  TEXT NOT NULL DEFAULT '{}'
);

CREATE INDEX IF NOT EXISTS idx_pia_slug_at
  ON integration_audit (project_slug, at DESC);
CREATE INDEX IF NOT EXISTS idx_pih_slug
  ON integration_hooks (project_slug);
"""


def connect(db_path: str | Path | None = None, *, timeout: float = 30.0) -> sqlite3.Connection:
    target = str(db_path) if db_path else str(portal_db_path())
    con = sqlite3.connect(target, timeout=timeout)
    con.row_factory = sqlite3.Row
    con.isolation_level = None
    con.execute("PRAGMA busy_timeout=20000")
    return con


def ensure_schema(con: sqlite3.Connection) -> sqlite3.Connection:
    """Migração idempotente; pode rodar N vezes no boot e a cada request."""
    con.execute("PRAGMA busy_timeout=20000")
    con.executescript(SCHEMA_SQL)
    return con


@contextmanager
def _transaction(con: sqlite3.Connection) -> Iterator[sqlite3.Connection]:
    con.execute("BEGIN IMMEDIATE")
    try:
        yield con
    except Exception:
        con.execute("ROLLBACK")
        raise
    else:
        con.execute("COMMIT")


# ---------------------------------------------------------------------------
# Auditoria e log (append-only, sem segredo)
# ---------------------------------------------------------------------------
def _sanitize_detail(detail: dict[str, Any] | None) -> dict[str, Any]:
    clean: dict[str, Any] = {}
    for key, value in dict(detail or {}).items():
        if key not in AUDIT_DETAIL_KEYS:
            continue
        if isinstance(value, dict):
            nested = {
                str(nested_key): scrub_text(nested_value, 120)
                for nested_key, nested_value in value.items()
                if str(nested_key) in {"owner", "repo", "forgejoRepo", "repoId", "pullMirror"}
            }
            clean[str(key)] = nested
        elif isinstance(value, bool):
            clean[str(key)] = value
        elif isinstance(value, int):
            clean[str(key)] = int(value)
        elif value is None:
            clean[str(key)] = None
        else:
            clean[str(key)] = scrub_text(value, 240)
    return clean


def _audit(con: sqlite3.Connection, *, slug: str, action: str, outcome: str, actor: str,
           detail: dict[str, Any] | None = None, integration: str = INTEGRATION) -> None:
    con.execute(
        "insert into integration_audit(at, actor, project_slug, integration, action, outcome, detail_json) "
        "values(?,?,?,?,?,?,?)",
        (_now(), scrub_text(actor, 120) or "unknown", slug, integration, action, outcome,
         _json_dumps(_sanitize_detail(detail))),
    )


def _log_token(value: Any, limit: int = 80) -> str:
    text = re.sub(r"[^A-Za-z0-9._:@-]+", "_", str(value or ""))
    return text[:limit] or "-"


def _log(action: str, *, slug: str = "", actor: str = "", outcome: str = "",
         code: str = "", status: int = 0) -> None:
    print(
        "cloudif_integrations "
        f"action={_log_token(action)} slug={_log_token(slug)} actor={_log_token(actor)} "
        f"outcome={_log_token(outcome)} code={_log_token(code)} status={int(status)}",
        flush=True,
    )


# ---------------------------------------------------------------------------
# Autorização (reutiliza preview_slots.project_access quando importável)
# ---------------------------------------------------------------------------
def _subject_groups(user: dict[str, Any]) -> set[str]:
    return {str(group).strip().lower() for group in (user.get("groups") or []) if str(group).strip()}


def _username(user: dict[str, Any]) -> str:
    return str(user.get("username") or "").strip().lower()


def _is_admin(user: dict[str, Any]) -> bool:
    if user.get("admin") is True:
        return True
    return ADMIN_GROUP in _subject_groups(user)


def _fallback_project_access(con: sqlite3.Connection, slug: str, user: dict[str, Any]) -> dict[str, Any]:
    """Fallback documentado de ``preview_slots.project_access`` (se o módulo não importar)."""
    row = con.execute("select slug,owner,created_by from projects where slug=?", (slug,)).fetchone()
    if row is None:
        raise IntegrationError("project_not_found", "Projeto não encontrado.", 404)
    owner = str(_row_value(row, "owner") or _row_value(row, "created_by") or "").strip().lower()
    who = _username(user)
    groups = _subject_groups(user)
    roles: list[str] = []
    if _is_admin(user):
        roles.append("admin")
    if who and who == owner:
        roles.append("owner")
    acl_rows: list[Any] = []
    try:
        acl_rows = con.execute(
            "select subject_type,subject,role from project_acl where slug=?", (slug,)
        ).fetchall()
    except sqlite3.Error:
        try:
            acl_rows = con.execute(
                "select subject_type,subject from project_acl where slug=?", (slug,)
            ).fetchall()
        except sqlite3.Error:
            acl_rows = []
    for acl in acl_rows:
        subject_type = str(_row_value(acl, "subject_type", "") or "").strip().lower()
        subject = str(_row_value(acl, "subject", "") or "").strip().lower()
        role = str(_row_value(acl, "role", "") or "viewer").strip().lower() or "viewer"
        if subject_type == "user" and subject and subject == who:
            roles.append(role)
        elif subject_type == "group" and subject and subject in groups:
            roles.append(role)
    return _access_view(slug, owner, who, groups, roles)


def _access_view(slug: str, owner: str, who: str, groups: set[str],
                 roles: list[str]) -> dict[str, Any]:
    unique = sorted(set(roles))
    access = {
        "project": slug,
        "owner": owner,
        "username": who,
        "groups": sorted(groups),
        "roles": unique,
        "canRead": bool(unique),
        "canWrite": any(role_rank(role) >= WRITE_RANK for role in unique),
        "isOwner": "owner" in unique,
        "admin": "admin" in unique,
    }
    return access


def project_access(con: sqlite3.Connection, slug: str, user: dict[str, Any]) -> dict[str, Any]:
    """Permissões do projeto. Professor **não** ganha acesso implícito (decisão A-06)."""
    try:
        import preview_slots as ps  # type: ignore
    except Exception:
        return _fallback_project_access(con, slug, user)
    try:
        access = ps.project_access(con, slug, user)
    except Exception as exc:  # PreviewSlotError(project_not_found) ou falha de banco
        code = str(getattr(exc, "code", "") or "")
        if code == "project_not_found" or isinstance(exc, LookupError):
            raise IntegrationError("project_not_found", "Projeto não encontrado.", 404) from None
        raise IntegrationError(
            "integration_access_unavailable",
            "Não foi possível verificar o acesso ao projeto.",
            503,
        ) from None
    return {
        "project": slug,
        "owner": str(access.get("owner") or "").strip().lower(),
        "username": str(access.get("username") or "").strip().lower(),
        "roles": [str(role).strip().lower() for role in (access.get("roles") or [])],
        "canRead": bool(access.get("canRead")),
        "canWrite": bool(access.get("canWrite")),
        "isOwner": bool(access.get("isOwner")),
        "admin": bool(access.get("admin")),
    }


def _can_manage(access: dict[str, Any]) -> bool:
    """Admin CloudIF, dono/created_by ou admin/manager do projeto.

    Decisão do usuário: **admin + dono do projeto**. Editor/viewer (canWrite) não
    gerencia credencial; professor também fica fora (sem acesso implícito).
    """
    roles = {str(role).strip().lower() for role in (access.get("roles") or [])}
    return bool(access.get("admin") or access.get("isOwner")
                or roles & {"maintainer", "manager"})


def _permissions(access: dict[str, Any]) -> dict[str, Any]:
    roles = [str(role) for role in (access.get("roles") or [])]
    if access.get("admin"):
        role = "admin"
    elif access.get("isOwner"):
        role = "owner"
    elif access.get("canWrite"):
        role = next((item for item in roles if role_rank(item) >= WRITE_RANK), "editor")
    elif access.get("canRead"):
        role = next((item for item in roles if item), "viewer")
    else:
        role = ""
    return {
        "canView": bool(access.get("canRead")),
        "canManage": _can_manage(access),
        "role": role,
        "isOwner": bool(access.get("isOwner")),
        "admin": bool(access.get("admin")),
        "roles": roles,
    }


def _read_access(con: sqlite3.Connection, slug: str, user: dict[str, Any]) -> dict[str, Any]:
    access = project_access(con, slug, user)
    if not access.get("canRead"):
        raise IntegrationError("forbidden", "Você não possui acesso a este projeto.", 403)
    return access


# ---------------------------------------------------------------------------
# Fonte (project_integrations) e leitura do banco
# ---------------------------------------------------------------------------
def read_source_repository(con: sqlite3.Connection, slug: str) -> dict[str, Any]:
    """Origem do push mirror: ``project_integrations.forgejo_repo_url`` (nunca hardcoded)."""
    try:
        row = con.execute(
            "select forgejo_repo_url, repo_url, repo_name from project_integrations where project=?",
            (slug,),
        ).fetchone()
    except sqlite3.Error:
        row = None
    url = str(_row_value(row, "forgejo_repo_url", "") or "").strip()
    repo_name = str(_row_value(row, "repo_name", "") or "").strip()
    if not url:
        return {
            "linked": False,
            "url": "",
            "forgejoRepo": "",
            "owner": "",
            "repo": "",
            "reason": "project_repo_not_linked",
        }
    parsed = urllib.parse.urlsplit(url)
    segments = [segment for segment in parsed.path.split("/") if segment]
    owner = segments[-2] if len(segments) >= 2 else ""
    name = segments[-1] if segments else ""
    if name.endswith(".git"):
        name = name[:-4]
    if not name and repo_name:
        name = repo_name[:-4] if repo_name.endswith(".git") else repo_name
    if not owner or not name:
        return {
            "linked": False,
            "url": url,
            "forgejoRepo": "",
            "owner": "",
            "repo": "",
            "reason": "project_repo_unparsable",
        }
    return {
        "linked": True,
        "url": url,
        "forgejoRepo": f"{owner}/{name}",
        "owner": owner,
        "repo": name,
        "reason": "",
    }


def _load_mirror(con: sqlite3.Connection, slug: str) -> sqlite3.Row | None:
    return con.execute(
        "select * from integration_mirrors where project_slug=? and integration=?",
        (slug, INTEGRATION),
    ).fetchone()


def _load_secret(con: sqlite3.Connection, secret_id: str | None) -> sqlite3.Row | None:
    if not secret_id:
        return None
    return con.execute("select * from integration_secrets where secret_id=?", (secret_id,)).fetchone()


def _secret_meta(con: sqlite3.Connection, secret_id: str | None) -> dict[str, Any]:
    row = _load_secret(con, secret_id)
    if row is None:
        return {"present": False, "updatedAt": "", "updatedBy": ""}
    return {
        "present": True,
        "updatedAt": str(_row_value(row, "rotated_at") or _row_value(row, "created_at") or ""),
        "updatedBy": str(_row_value(row, "created_by") or ""),
    }


def _load_hooks(con: sqlite3.Connection, slug: str) -> list[dict[str, Any]]:
    rows = con.execute(
        "select * from integration_hooks where project_slug=? order by hook_id", (slug,)
    ).fetchall()
    hooks: list[dict[str, Any]] = []
    for row in rows:
        events = _json_loads(_row_value(row, "events_json", "[]"), [])
        if not isinstance(events, list):
            events = []
        secret = _secret_meta(con, str(_row_value(row, "secret_id", "") or ""))
        last_at = str(_row_value(row, "last_delivery_at", "") or "")
        last_code = _row_value(row, "last_delivery_code", None)
        hooks.append({
            "id": int(_row_value(row, "hook_id", 0) or 0),
            "remoteId": int(_row_value(row, "remote_hook_id")) if _row_value(row, "remote_hook_id") else None,
            "url": str(_row_value(row, "url", "") or ""),
            "events": [str(event) for event in events],
            "status": str(_row_value(row, "status", "pending") or "pending"),
            "managedByPortal": bool(_row_value(row, "remote_hook_id")),
            "hasSecret": bool(secret["present"]),
            "secretUpdatedAt": secret["updatedAt"] if secret["present"] else "",
            "lastDelivery": (
                {"at": last_at, "httpCode": int(last_code) if last_code is not None else None}
                if last_at else None
            ),
        })
    return hooks


def _github_section(con: sqlite3.Connection, source: dict[str, Any],
                    mirror: sqlite3.Row | None) -> dict[str, Any]:
    config = _json_loads(_row_value(mirror, "config_json", "{}"), {}) if mirror else {}
    if not isinstance(config, dict):
        config = {}
    destination = config.get("destination") if isinstance(config.get("destination"), dict) else {}
    source_config = config.get("source") if isinstance(config.get("source"), dict) else {}
    secret = _secret_meta(con, str(_row_value(mirror, "secret_id", "") or ""))
    state = str(_row_value(mirror, "state", "disabled") or "disabled") if mirror else "disabled"
    if not source.get("linked"):
        state = "unavailable"
    last_code = _row_value(mirror, "last_sync_code", None) if mirror else None
    last_at = str(_row_value(mirror, "last_sync_at", "") or "") if mirror else ""
    if state == "error":
        result = "error"
    elif state in {"active", "pending"} and last_code in (200, 204):
        result = "ok"
    else:
        result = "unknown"
    return {
        "state": state,
        "provider": "github",
        "destination": {
            "owner": str(destination.get("owner") or ""),
            "repo": str(destination.get("repo") or ""),
            "remoteAddress": str(config.get("remoteAddress") or ""),
            # Sem chamada à API do GitHub na v1: a existência é comprovada pelo primeiro push.
            "exists": config.get("destinationExists"),
        },
        "branches": str(config.get("branches") or ""),
        "interval": str(config.get("interval") or ""),
        "syncOnCommit": bool(config.get("syncOnCommit")),
        "credentialPresent": bool(secret["present"]),
        "credentialUpdatedAt": secret["updatedAt"] if secret["present"] else "",
        "credentialUpdatedBy": secret["updatedBy"] if secret["present"] else "",
        "sourceIsPullMirror": bool(source_config.get("pullMirror")) if source_config else None,
        "lastSync": (
            {
                "at": last_at,
                "result": result,
                "httpCode": int(last_code) if last_code is not None else None,
                "message": str(_row_value(mirror, "last_sync_msg", "") or ""),
            }
            if mirror and (last_at or last_code is not None) else None
        ),
        "remote": config.get("remote") if isinstance(config.get("remote"), dict) else None,
    }


def _state(con: sqlite3.Connection, slug: str, access: dict[str, Any],
           *, remote: bool = False) -> dict[str, Any]:
    source = read_source_repository(con, slug)
    mirror = _load_mirror(con, slug)
    github = _github_section(con, source, mirror)
    if (remote and source.get("linked") and mirror is not None
            and str(_row_value(mirror, "state", "")) != "disabled"):
        _refresh_remote_view(con, source, mirror, github)
    hooks = _load_hooks(con, slug)
    revision = int(_row_value(mirror, "revision", 0) or 0) if mirror else 0
    return sanitize_tree({
        "ok": True,
        "scope": "project",
        "project": slug,
        "provider": "github",
        "featureEnabled": True,
        "state": github.get("state", "disabled"),
        "revision": revision,
        "permissions": _permissions(access),
        "source": {
            "forgejoRepo": source.get("forgejoRepo", ""),
            "repoId": _source_config_repo_id(con, slug),
            "readOnlyPullMirror": github.get("sourceIsPullMirror"),
            "linked": bool(source.get("linked")),
            "url": source.get("url", ""),
            "reason": source.get("reason", ""),
        },
        "github": github,
        "hooks": hooks,
        "hooksCount": len(hooks),
        "secretValuesIncluded": False,
    })


def _source_config_repo_id(con: sqlite3.Connection, slug: str) -> int | None:
    mirror = _load_mirror(con, slug)
    config = _json_loads(_row_value(mirror, "config_json", "{}"), {}) if mirror else {}
    source_config = config.get("source") if isinstance(config, dict) else None
    if isinstance(source_config, dict):
        try:
            value = int(source_config.get("repoId"))
            return value
        except (TypeError, ValueError):
            return None
    return None


def _refresh_remote_view(con: sqlite3.Connection, source: dict[str, Any],
                         mirror: sqlite3.Row, github: dict[str, Any]) -> None:
    """Best-effort **somente leitura** (``GET`` nunca escreve); falha vira ``remoteUnavailable``."""
    try:
        client = _forgejo_client()
        mirrors = client.list_push_mirrors(source["owner"], source["repo"])
    except IntegrationError as exc:
        github["remoteUnavailable"] = True
        github["remoteErrorCode"] = exc.code
        return
    except Exception:
        github["remoteUnavailable"] = True
        github["remoteErrorCode"] = "forgejo_unavailable"
        return
    config = _json_loads(_row_value(mirror, "config_json", "{}"), {})
    remote_name = str((config.get("remoteName") if isinstance(config, dict) else "") or "")
    remote_address = str((config.get("remoteAddress") if isinstance(config, dict) else "") or "")
    match = _match_push_mirror(mirrors, remote_name=remote_name, remote_address=remote_address)
    github["remoteUnavailable"] = False
    if match is None:
        github["remote"] = None
        github["state"] = "error"
        github["remoteErrorCode"] = "push_mirror_missing"
        return
    github["remote"] = match
    if match.get("lastError"):
        github["state"] = "error"
    elif str(_row_value(mirror, "state", "")) in {"active", "pending"}:
        github["state"] = "active"


# ---------------------------------------------------------------------------
# Cliente Forgejo (o Portal nunca faz push; só configura e lê)
# ---------------------------------------------------------------------------
FORGEJO_HTTP_ERRORS: dict[int, tuple[str, str, int]] = {
    401: ("forgejo_unauthorized", "O Forgejo recusou a credencial de serviço configurada.", 502),
    403: ("forgejo_forbidden", "O Forgejo recusou a operação por falta de permissão.", 502),
    404: ("forgejo_not_found", "O recurso não existe no Forgejo.", 404),
    409: ("forgejo_conflict", "O Forgejo recusou a operação por conflito de estado.", 409),
    413: ("forgejo_quota_exceeded", "O Forgejo recusou a operação por cota excedida.", 409),
    422: ("forgejo_rejected", "O Forgejo recusou os dados enviados.", 422),
}


def _forgejo_http_error(status: int) -> IntegrationError:
    code, message, normalized = FORGEJO_HTTP_ERRORS.get(int(status), ("", "", 0))
    if not code:
        if 500 <= int(status) <= 599:
            code, message, normalized = (
                "forgejo_unavailable",
                "O Forgejo está temporariamente indisponível.",
                503,
            )
        else:
            code, message, normalized = (
                "forgejo_rejected",
                "O Forgejo recusou a operação.",
                502,
            )
    return IntegrationError(code, message, normalized, {"upstreamStatus": int(status)})


class ForgejoClient:
    """Cliente mínimo da API do Forgejo (somente os endpoints confirmados na auditoria)."""

    def __init__(self, base_url: str, token: str, *, timeout: float = FORGEJO_TIMEOUT_SECONDS):
        self.base_url = str(base_url or "").rstrip("/")
        self.token = str(token or "")
        self.timeout = float(timeout or FORGEJO_TIMEOUT_SECONDS)

    # -- transporte -------------------------------------------------------
    def _request(self, method: str, path: str, payload: dict[str, Any] | None = None,
                 expect: tuple[int, ...] = (200,)) -> tuple[int, Any]:
        url = self.base_url + path
        data: bytes | None = None
        headers = {"Accept": "application/json", "User-Agent": "cloudif-portal-integrations/1"}
        if payload is not None:
            data = json.dumps(payload, ensure_ascii=False, separators=(",", ":")).encode("utf-8")
            headers["Content-Type"] = "application/json"
        if self.token:
            headers["Authorization"] = "token " + self.token
        request = urllib.request.Request(url, data=data, headers=headers, method=method)
        try:
            with urllib.request.urlopen(request, timeout=self.timeout) as response:
                status = int(getattr(response, "status", 200) or 200)
                raw = response.read(FORGEJO_MAX_RESPONSE_BYTES) or b""
        except urllib.error.HTTPError as error:
            status = int(error.code)
            try:
                error.read(FORGEJO_MAX_RESPONSE_BYTES)
            except Exception:
                pass
            raise _forgejo_http_error(status) from None
        except (TimeoutError, socket.timeout):
            raise IntegrationError(
                "forgejo_timeout",
                "O Forgejo não respondeu dentro do tempo limite.",
                504,
            ) from None
        except urllib.error.URLError as error:
            reason = getattr(error, "reason", None)
            if isinstance(reason, (TimeoutError, socket.timeout)):
                raise IntegrationError(
                    "forgejo_timeout",
                    "O Forgejo não respondeu dentro do tempo limite.",
                    504,
                ) from None
            raise IntegrationError(
                "forgejo_unavailable",
                "Não foi possível alcançar o Forgejo.",
                503,
            ) from None
        except OSError:
            raise IntegrationError(
                "forgejo_unavailable",
                "Não foi possível alcançar o Forgejo.",
                503,
            ) from None
        if status not in expect:
            raise _forgejo_http_error(status)
        if not raw or status == 204:
            return status, None
        try:
            return status, json.loads(raw.decode("utf-8", "replace"))
        except (ValueError, UnicodeDecodeError):
            raise IntegrationError(
                "forgejo_invalid_response",
                "O Forgejo devolveu uma resposta inválida.",
                502,
            ) from None

    # -- repositório ------------------------------------------------------
    def get_repo(self, owner: str, repo: str) -> dict[str, Any]:
        path = f"/repos/{_quote(owner)}/{_quote(repo)}"
        _, data = self._request("GET", path, expect=(200,))
        return _normalize_repo(data)

    # -- push mirrors -----------------------------------------------------
    def list_push_mirrors(self, owner: str, repo: str) -> list[dict[str, Any]]:
        path = f"/repos/{_quote(owner)}/{_quote(repo)}/push_mirrors"
        _, data = self._request("GET", path, expect=(200,))
        return [_normalize_push_mirror(item) for item in _as_list(data) if isinstance(item, dict)]

    def create_push_mirror(self, owner: str, repo: str, *, remote_address: str,
                           remote_username: str, remote_password: str, interval: str,
                           sync_on_commit: bool, branch_filter: str) -> dict[str, Any]:
        path = f"/repos/{_quote(owner)}/{_quote(repo)}/push_mirrors"
        body = {
            "remote_address": remote_address,
            "remote_username": remote_username,
            "remote_password": remote_password,
            "interval": interval,
            "sync_on_commit": bool(sync_on_commit),
            "branch_filter": branch_filter,
        }
        _, data = self._request("POST", path, body, expect=(200, 201))
        return _normalize_push_mirror(data if isinstance(data, dict) else {})

    def delete_push_mirror(self, owner: str, repo: str, remote_name: str) -> None:
        path = f"/repos/{_quote(owner)}/{_quote(repo)}/push_mirrors/{_quote(remote_name)}"
        self._request("DELETE", path, expect=(200, 204))

    def sync_push_mirrors(self, owner: str, repo: str) -> None:
        path = f"/repos/{_quote(owner)}/{_quote(repo)}/push_mirrors-sync"
        self._request("POST", path, expect=(200, 204))

    # -- hooks ------------------------------------------------------------
    def list_hooks(self, owner: str, repo: str) -> list[dict[str, Any]]:
        path = f"/repos/{_quote(owner)}/{_quote(repo)}/hooks"
        _, data = self._request("GET", path, expect=(200,))
        return [_normalize_hook(item) for item in _as_list(data) if isinstance(item, dict)]

    def create_hook(self, owner: str, repo: str, *, url: str, events: list[str],
                    secret: str, branch_filter: str = "") -> dict[str, Any]:
        path = f"/repos/{_quote(owner)}/{_quote(repo)}/hooks"
        body: dict[str, Any] = {
            "type": "forgejo",
            "config": {"url": url, "content_type": "json", "secret": secret},
            "events": list(events),
            "active": True,
        }
        if branch_filter:
            body["branch_filter"] = branch_filter
        _, data = self._request("POST", path, body, expect=(201, 200))
        return _normalize_hook(data if isinstance(data, dict) else {})

    def edit_hook(self, owner: str, repo: str, hook_id: int, *, url: str, events: list[str],
                  secret: str | None = None, branch_filter: str = "",
                  active: bool = True) -> dict[str, Any]:
        path = f"/repos/{_quote(owner)}/{_quote(repo)}/hooks/{int(hook_id)}"
        config: dict[str, Any] = {"url": url, "content_type": "json"}
        if secret:
            config["secret"] = secret
        body: dict[str, Any] = {"config": config, "events": list(events), "active": bool(active)}
        if branch_filter:
            body["branch_filter"] = branch_filter
        _, data = self._request("PATCH", path, body, expect=(200,))
        return _normalize_hook(data if isinstance(data, dict) else {})

    def delete_hook(self, owner: str, repo: str, hook_id: int) -> None:
        path = f"/repos/{_quote(owner)}/{_quote(repo)}/hooks/{int(hook_id)}"
        self._request("DELETE", path, expect=(200, 204))

    def test_hook(self, owner: str, repo: str, hook_id: int, *, ref: str = "main") -> None:
        path = (f"/repos/{_quote(owner)}/{_quote(repo)}/hooks/{int(hook_id)}/tests"
                f"?ref={urllib.parse.quote(ref, safe='')}")
        self._request("POST", path, expect=(200, 204))


def _quote(value: Any) -> str:
    return urllib.parse.quote(str(value or ""), safe="")


def _normalize_repo(data: Any) -> dict[str, Any]:
    if not isinstance(data, dict):
        return {}
    permissions = data.get("permissions") if isinstance(data.get("permissions"), dict) else {}
    return {
        "id": data.get("id"),
        "fullName": str(data.get("full_name") or ""),
        "name": str(data.get("name") or ""),
        "owner": str((data.get("owner") or {}).get("login") or "") if isinstance(data.get("owner"), dict) else "",
        "private": bool(data.get("private")),
        "mirror": bool(data.get("mirror")),
        "mirrorInterval": str(data.get("mirror_interval") or ""),
        "defaultBranch": str(data.get("default_branch") or ""),
        "empty": bool(data.get("empty")),
        "admin": bool(permissions.get("admin")),
    }


def _normalize_push_mirror(data: Any) -> dict[str, Any]:
    if not isinstance(data, dict):
        return {}
    return sanitize_tree({
        "remoteName": str(data.get("remote_name") or ""),
        "remoteAddress": scrub_text(data.get("remote_address"), 300),
        "interval": str(data.get("interval") or ""),
        "syncOnCommit": bool(data.get("sync_on_commit")),
        "branchFilter": str(data.get("branch_filter") or ""),
        "lastUpdate": str(data.get("last_update") or ""),
        "lastError": scrub_text(data.get("last_error"), 300),
        "created": str(data.get("created") or ""),
    })


def _normalize_hook(data: Any) -> dict[str, Any]:
    if not isinstance(data, dict):
        return {}
    config = data.get("config") if isinstance(data.get("config"), dict) else {}
    return sanitize_tree({
        "id": data.get("id"),
        "type": str(data.get("type") or ""),
        "url": str(data.get("url") or config.get("url") or ""),
        "contentType": str(data.get("content_type") or config.get("content_type") or ""),
        "events": [str(event) for event in _as_list(data.get("events")) if str(event or "").strip()],
        "active": bool(data.get("active")),
        "branchFilter": str(data.get("branch_filter") or ""),
        "createdAt": str(data.get("created_at") or ""),
        "updatedAt": str(data.get("updated_at") or ""),
    })


def _forgejo_client() -> ForgejoClient:
    settings = forgejo_settings()
    if not settings.get("configured"):
        raise IntegrationError(
            "forgejo_not_configured",
            "O serviço não tem credencial do Forgejo configurada.",
            503,
        )
    return ForgejoClient(settings["baseUrl"], settings["token"], timeout=settings["timeout"])


def _match_push_mirror(mirrors: list[dict[str, Any]], *, remote_name: str,
                       remote_address: str) -> dict[str, Any] | None:
    wanted_name = str(remote_name or "").strip()
    wanted_address = str(remote_address or "").strip().lower()
    for mirror in mirrors:
        if wanted_name and str(mirror.get("remoteName") or "") == wanted_name:
            return mirror
    for mirror in mirrors:
        if wanted_address and str(mirror.get("remoteAddress") or "").strip().lower() == wanted_address:
            return mirror
    return None


def _github_remote_address(owner: str, repo: str) -> str:
    host = github_host()
    if _blocked_host(host) or not HOST_RE.match(host):
        raise IntegrationError(
            "invalid_destination",
            "O host de destino configurado para o espelho é inválido.",
            400,
        )
    return f"https://{host}/{owner}/{repo}.git"


def _same_repo(owner_a: str, repo_a: str, owner_b: str, repo_b: str) -> bool:
    return (str(owner_a).strip().lower(), str(repo_a).strip().lower()) == (
        str(owner_b).strip().lower(), str(repo_b).strip().lower()
    )


# ---------------------------------------------------------------------------
# Locks de mutação (ThreadingHTTPServer: serializa por projeto)
# ---------------------------------------------------------------------------
_MUTATION_GUARD = threading.Lock()
_MUTATION_LOCKS: dict[str, threading.Lock] = {}
#: último instante em que um sync foi aceito por projeto (dedupe de duplo clique).
_SYNC_STARTED: dict[str, float] = {}


def _mutation_lock(slug: str) -> threading.Lock:
    with _MUTATION_GUARD:
        lock = _MUTATION_LOCKS.get(slug)
        if lock is None:
            lock = threading.Lock()
            _MUTATION_LOCKS[slug] = lock
        return lock


# ---------------------------------------------------------------------------
# Mutação: push mirror
# ---------------------------------------------------------------------------
def _validate_destination(data: dict[str, Any]) -> tuple[str, str, dict[str, Any]]:
    destination = data.get("destination")
    if not isinstance(destination, dict):
        raise IntegrationError(
            "invalid_destination",
            "Informe o repositório de destino como {owner, repo}.",
            400,
        )
    owner = validate_owner(destination.get("owner"))
    repo = validate_repo(destination.get("repo"))
    return owner, repo, destination


def _expected_revision(data: dict[str, Any]) -> int | None:
    for key in ("expectedRevision", "expected_revision", "revision"):
        if key in data and data[key] not in (None, ""):
            try:
                value = int(data[key])
            except (TypeError, ValueError):
                raise IntegrationError("invalid_revision", "expectedRevision inválido.", 400) from None
            if value < 0:
                raise IntegrationError("invalid_revision", "expectedRevision inválido.", 400)
            return value
    return None


def _store_secret(con: sqlite3.Connection, *, slug: str, purpose: str,
                  sealed: dict[str, Any], actor: str, previous_id: str | None) -> str:
    """Grava/rotaciona o segredo no mesmo registro (sem histórico de ciphertext).

    Plano §6.1: "o registro antigo vira rotated_at e o ciphertext é substituído".
    """
    now = _now()
    if previous_id:
        con.execute(
            "update integration_secrets set cipher=?, ciphertext=?, nonce=?, key_id=?, "
            "created_by=?, rotated_at=? where secret_id=?",
            (sealed["cipher"], sqlite3.Binary(sealed["ciphertext"]),
             sqlite3.Binary(sealed["nonce"]), sealed["keyId"], actor, now, previous_id),
        )
        return str(previous_id)
    secret_id = uuid.uuid4().hex
    con.execute(
        "insert into integration_secrets(secret_id, project_slug, integration, purpose, cipher, "
        "ciphertext, nonce, key_id, created_by, created_at, rotated_at) values(?,?,?,?,?,?,?,?,?,?,NULL)",
        (secret_id, slug, INTEGRATION, purpose, sealed["cipher"],
         sqlite3.Binary(sealed["ciphertext"]), sqlite3.Binary(sealed["nonce"]),
         sealed["keyId"], actor, now),
    )
    return secret_id


def _decrypt_stored_secret(con: sqlite3.Connection, secret_id: str) -> str:
    row = _load_secret(con, secret_id)
    if row is None:
        raise IntegrationError(
            "credential_required",
            "A credencial armazenada não está disponível; informe o token novamente.",
            400,
        )
    return decrypt_secret(
        _row_value(row, "ciphertext"), _row_value(row, "nonce"), _row_value(row, "key_id")
    )


def _mirror_config(*, owner: str, repo: str, branches: str, interval: str,
                   sync_on_commit: bool, remote_name: str, source: dict[str, Any],
                   repo_info: dict[str, Any], remote_username: str) -> dict[str, Any]:
    return {
        "destination": {"owner": owner, "repo": repo},
        "branches": branches,
        "interval": interval,
        "syncOnCommit": bool(sync_on_commit),
        "remoteAddress": _github_remote_address(owner, repo),
        "remoteUsername": remote_username,
        "remoteName": remote_name,
        "destinationExists": None,
        "source": {
            "forgejoRepo": source.get("forgejoRepo", ""),
            "owner": source.get("owner", ""),
            "repo": source.get("repo", ""),
            "repoId": repo_info.get("id"),
            "pullMirror": bool(repo_info.get("mirror")),
        },
    }


def save_github_mirror(con: sqlite3.Connection, slug: str, data: dict[str, Any],
                       access: dict[str, Any], actor: str) -> dict[str, Any]:
    with _mutation_lock(slug):
        source = read_source_repository(con, slug)
        existing = _load_mirror(con, slug)
        creating = existing is None
        owner, repo, _destination = _validate_destination(data)
        branches = validate_branches(data.get("branches"))
        interval = validate_interval(data.get("interval"))
        sync_on_commit = _as_bool(data.get("sync_on_commit"), False)
        credential = str(data.get("credential") or "").strip()

        if creating:
            if not _as_bool(data.get("acknowledge_overwrite"), False):
                raise IntegrationError(
                    "overwrite_not_acknowledged",
                    "É obrigatório reconhecer que o espelho faz force push e pode sobrescrever o repositório de destino.",
                    400,
                )
            if not credential:
                raise IntegrationError(
                    "credential_required",
                    "Informe o token do GitHub para criar o espelho.",
                    400,
                )
        if credential:
            validate_credential(credential)

        if not source.get("linked"):
            raise IntegrationError(
                "source_repository_missing",
                "O projeto não tem repositório Forgejo vinculado; a origem do espelho é desconhecida.",
                409,
            )
        if _same_repo(owner, repo, source["owner"], source["repo"]):
            raise IntegrationError(
                "destination_equals_source",
                "O destino não pode ser o mesmo repositório da origem (cria laço pull/push).",
                409,
            )

        existing_config = _json_loads(_row_value(existing, "config_json", "{}"), {}) if existing else {}
        if not isinstance(existing_config, dict):
            existing_config = {}
        existing_destination = existing_config.get("destination") if isinstance(
            existing_config.get("destination"), dict) else {}
        if existing and not (
            str(existing_destination.get("owner") or "").strip().lower() == owner.lower()
            and str(existing_destination.get("repo") or "").strip().lower() == repo.lower()
        ):
            raise IntegrationError(
                "destination_change_requires_disable",
                "Trocar o repositório de destino exige desabilitar a integração atual primeiro.",
                409,
            )
        previous_secret = str(_row_value(existing, "secret_id", "") or "") if existing else ""
        if not credential and not previous_secret:
            raise IntegrationError(
                "credential_required",
                "Informe o token do GitHub (a credencial anterior não está disponível).",
                400,
            )

        expected = _expected_revision(data)
        current_revision = int(_row_value(existing, "revision", 0) or 0) if existing else 0
        if expected is not None and expected != current_revision:
            raise IntegrationError(
                "integration_conflict",
                "A configuração mudou desde que esta tela foi carregada. Recarregue e tente de novo.",
                409,
                {"currentRevision": current_revision},
            )

        client = _forgejo_client()
        try:
            repo_info = client.get_repo(source["owner"], source["repo"])
        except IntegrationError as exc:
            if exc.code == "forgejo_not_found":
                raise IntegrationError(
                    "source_repository_missing",
                    "O repositório de origem não existe no Forgejo.",
                    409,
                ) from None
            raise
        if bool(repo_info.get("mirror")):
            raise IntegrationError(
                "source_is_pull_mirror",
                "O repositório de origem é um pull mirror (somente leitura): criar push mirror nele produziria um laço destrutivo.",
                409,
            )

        sealed = encrypt_secret(credential) if credential else None
        remote_username = github_username()
        remote_name = str(existing_config.get("remoteName") or "") if existing else ""
        config = _mirror_config(
            owner=owner,
            repo=repo,
            branches=branches,
            interval=interval,
            sync_on_commit=sync_on_commit,
            remote_name=remote_name,
            source=source,
            repo_info=repo_info,
            remote_username=remote_username,
        )

        # 1) grava a intenção (pending) e a credencial antes de tocar no Forgejo
        now = _now()
        with _transaction(con):
            secret_id = previous_secret
            if sealed is not None:
                secret_id = _store_secret(
                    con, slug=slug, purpose=PURPOSE_GITHUB, sealed=sealed,
                    actor=actor, previous_id=previous_secret or None,
                )
            if creating:
                con.execute(
                    "insert into integration_mirrors(project_slug, integration, state, config_json, "
                    "secret_id, last_sync_at, last_sync_code, last_sync_msg, revision, created_by, "
                    "created_at, updated_by, updated_at) values(?,?,?,?,?,?,?,?,?,?,?,?,?)",
                    (slug, INTEGRATION, "pending", _json_dumps(config), secret_id, None, None, "",
                     1, actor, now, actor, now),
                )
            else:
                con.execute(
                    "update integration_mirrors set state=?, config_json=?, secret_id=?, "
                    "last_sync_msg='', revision=revision+1, updated_by=?, updated_at=? "
                    "where project_slug=? and integration=?",
                    ("pending", _json_dumps(config), secret_id, actor, now, slug, INTEGRATION),
                )
        revision = current_revision + 1

        # 2) efeito externo (Forgejo faz o push; o Portal nunca fala com o GitHub)
        try:
            if existing and remote_name:
                try:
                    client.delete_push_mirror(source["owner"], source["repo"], remote_name)
                except IntegrationError as exc:
                    if exc.code != "forgejo_not_found":
                        raise
            created = client.create_push_mirror(
                source["owner"],
                source["repo"],
                remote_address=config["remoteAddress"],
                remote_username=remote_username,
                remote_password=(
                    credential if credential
                    else _decrypt_stored_secret(con, previous_secret)
                ),
                interval=interval,
                sync_on_commit=sync_on_commit,
                branch_filter=branches,
            )
            remote_name = str(created.get("remoteName") or remote_name or "")
            if not remote_name:
                remote_name = _lookup_remote_name(
                    client, source["owner"], source["repo"], config["remoteAddress"]
                )
            config["remoteName"] = remote_name
        except IntegrationError as exc:
            with _transaction(con):
                con.execute(
                    "update integration_mirrors set state='error', last_sync_at=?, last_sync_code=?, "
                    "last_sync_msg=?, config_json=?, updated_by=?, updated_at=? "
                    "where project_slug=? and integration=?",
                    (now, int(exc.status), exc.code, _json_dumps(config), actor, _now(),
                     slug, INTEGRATION),
                )
                _audit(con, slug=slug, action="create" if creating else "update", outcome="error",
                       actor=actor, detail={
                           "destination": f"{owner}/{repo}",
                           "branches": branches,
                           "interval": interval,
                           "syncOnCommit": sync_on_commit,
                           "code": exc.code,
                           "revision": revision,
                       })
            raise

        # 3) confirma o estado real; criar/recriar não é "sync", então lastSync fica nulo
        #    até o primeiro "Sincronizar agora" (status honesto, R-25).
        with _transaction(con):
            con.execute(
                "update integration_mirrors set state='active', config_json=?, last_sync_at=NULL, "
                "last_sync_code=NULL, last_sync_msg='', updated_by=?, updated_at=? "
                "where project_slug=? and integration=?",
                (_json_dumps(config), actor, _now(), slug, INTEGRATION),
            )
            _audit(con, slug=slug, action="create" if creating else "update", outcome="ok",
                   actor=actor, detail={
                       "destination": f"{owner}/{repo}",
                       "branches": branches,
                       "interval": interval,
                       "syncOnCommit": sync_on_commit,
                       "httpCode": 200,
                       "remoteName": remote_name,
                       "revision": revision,
                       "source": config["source"],
                   })
        _log("github_create" if creating else "github_update", slug=slug, actor=actor,
             outcome="ok", code="active", status=200)
        return _state(con, slug, access)


def _lookup_remote_name(client: ForgejoClient, owner: str, repo: str, remote_address: str) -> str:
    try:
        mirrors = client.list_push_mirrors(owner, repo)
    except IntegrationError:
        return ""
    match = _match_push_mirror(mirrors, remote_name="", remote_address=remote_address)
    return str((match or {}).get("remoteName") or "")


def sync_github_mirror(con: sqlite3.Connection, slug: str, data: dict[str, Any],
                       access: dict[str, Any], actor: str) -> dict[str, Any]:
    with _mutation_lock(slug):
        source = read_source_repository(con, slug)
        mirror = _load_mirror(con, slug)
        if mirror is None:
            raise IntegrationError("integration_not_found", "Este projeto não tem integração configurada.", 404)
        if str(_row_value(mirror, "state", "")) == "disabled":
            raise IntegrationError(
                "integration_disabled",
                "A integração está desabilitada; habilite o espelho antes de sincronizar.",
                409,
            )
        if not source.get("linked"):
            raise IntegrationError(
                "source_repository_missing",
                "O projeto não tem repositório Forgejo vinculado.",
                409,
            )
        config = _json_loads(_row_value(mirror, "config_json", "{}"), {})
        if not isinstance(config, dict):
            config = {}
        dedupe = int(_env_float(PENDING_WINDOW_ENV, SYNC_DEDUPE_SECONDS))
        state = str(_row_value(mirror, "state", ""))
        # Só o marcador em memória conta como "sync em voo": o last_sync_at da criação
        # não pode suprimir o primeiro "Sincronizar agora".
        started = _SYNC_STARTED.get(slug) or 0.0
        if started and (time.time() - started) < dedupe:
            _log("github_sync", slug=slug, actor=actor, outcome="ok", code="deduplicated", status=200)
            body = _state(con, slug, access)
            body["operation"] = "github/sync"
            body["queued"] = True
            body["deduplicated"] = True
            return body

        _SYNC_STARTED[slug] = time.time()
        now = _now()
        with _transaction(con):
            con.execute(
                "update integration_mirrors set state='pending', last_sync_at=?, updated_by=?, "
                "updated_at=? where project_slug=? and integration=?",
                (now, actor, now, slug, INTEGRATION),
            )
        client = _forgejo_client()
        try:
            client.sync_push_mirrors(source["owner"], source["repo"])
            mirrors = client.list_push_mirrors(source["owner"], source["repo"])
            match = _match_push_mirror(
                mirrors,
                remote_name=str(config.get("remoteName") or ""),
                remote_address=str(config.get("remoteAddress") or ""),
            )
            if match is None:
                raise IntegrationError(
                    "push_mirror_missing",
                    "O espelho não foi encontrado no Forgejo após a sincronização.",
                    409,
                )
            if match.get("lastError"):
                raise IntegrationError(
                    "push_mirror_failed",
                    "O Forgejo registrou erro na última sincronização do espelho.",
                    409,
                    {"lastError": match["lastError"][:200]},
                )
        except IntegrationError as exc:
            with _transaction(con):
                con.execute(
                    "update integration_mirrors set state='error', last_sync_at=?, last_sync_code=?, "
                    "last_sync_msg=?, updated_by=?, updated_at=? "
                    "where project_slug=? and integration=?",
                    (now, int(exc.status), exc.code, actor, _now(), slug, INTEGRATION),
                )
                _audit(con, slug=slug, action="sync", outcome="error", actor=actor,
                       detail={"httpCode": int(exc.status), "code": exc.code})
            _log("github_sync", slug=slug, actor=actor, outcome="error", code=exc.code,
                 status=exc.status)
            raise

        config["remote"] = {
            "remoteName": str(match.get("remoteName") or ""),
            "lastUpdate": str(match.get("lastUpdate") or ""),
            "lastError": str(match.get("lastError") or ""),
        }
        with _transaction(con):
            con.execute(
                "update integration_mirrors set state='active', config_json=?, last_sync_at=?, "
                "last_sync_code=200, last_sync_msg='', updated_by=?, updated_at=? "
                "where project_slug=? and integration=?",
                (_json_dumps(config), now, actor, _now(), slug, INTEGRATION),
            )
            _audit(con, slug=slug, action="sync", outcome="ok", actor=actor,
                   detail={"httpCode": 200, "remoteName": config["remote"].get("remoteName", "")})
        _log("github_sync", slug=slug, actor=actor, outcome="ok", code="200", status=200)
        body = _state(con, slug, access)
        body["operation"] = "github/sync"
        body["queued"] = True
        return body


def disable_github_mirror(con: sqlite3.Connection, slug: str, data: dict[str, Any],
                          access: dict[str, Any], actor: str) -> dict[str, Any]:
    with _mutation_lock(slug):
        source = read_source_repository(con, slug)
        mirror = _load_mirror(con, slug)
        if mirror is None:
            raise IntegrationError("integration_not_found", "Este projeto não tem integração configurada.", 404)
        config = _json_loads(_row_value(mirror, "config_json", "{}"), {})
        if not isinstance(config, dict):
            config = {}
        destination = config.get("destination") if isinstance(config.get("destination"), dict) else {}
        destination_repo = str(destination.get("repo") or "").strip()
        confirm = str(data.get("confirm") or "").strip()
        if not destination_repo or confirm != destination_repo:
            raise IntegrationError(
                "confirm_mismatch",
                "Para desabilitar, digite exatamente o nome do repositório de destino.",
                400,
            )
        remote_name = str(config.get("remoteName") or "")
        if not source.get("linked"):
            raise IntegrationError(
                "source_repository_missing",
                "O projeto não tem repositório Forgejo vinculado.",
                409,
            )
        client = _forgejo_client()
        try:
            if remote_name:
                try:
                    client.delete_push_mirror(source["owner"], source["repo"], remote_name)
                except IntegrationError as exc:
                    if exc.code != "forgejo_not_found":
                        raise
            else:
                mirrors = client.list_push_mirrors(source["owner"], source["repo"])
                match = _match_push_mirror(
                    mirrors, remote_name="", remote_address=str(config.get("remoteAddress") or "")
                )
                if match and match.get("remoteName"):
                    client.delete_push_mirror(
                        source["owner"], source["repo"], str(match["remoteName"])
                    )
        except IntegrationError as exc:
            with _transaction(con):
                _audit(con, slug=slug, action="disable", outcome="error", actor=actor,
                       detail={"code": exc.code, "httpCode": int(exc.status)})
            _log("github_disable", slug=slug, actor=actor, outcome="error", code=exc.code,
                 status=exc.status)
            raise

        previous_secret = str(_row_value(mirror, "secret_id", "") or "")
        config["remoteName"] = ""
        config["remote"] = None
        now = _now()
        with _transaction(con):
            con.execute(
                "update integration_mirrors set state='disabled', config_json=?, secret_id=NULL, "
                "revision=revision+1, updated_by=?, updated_at=? "
                "where project_slug=? and integration=?",
                (_json_dumps(config), actor, now, slug, INTEGRATION),
            )
            if previous_secret:
                con.execute("delete from integration_secrets where secret_id=?", (previous_secret,))
            _audit(con, slug=slug, action="disable", outcome="ok", actor=actor,
                   detail={"destination": f"{destination.get('owner') or ''}/{destination_repo}",
                           "reason": str(data.get("reason") or "")[:200],
                           "revision": int(_row_value(mirror, "revision", 0) or 0) + 1})
        _log("github_disable", slug=slug, actor=actor, outcome="ok", code="disabled", status=200)
        body = _state(con, slug, access)
        body["operation"] = "github/disable"
        return body


# ---------------------------------------------------------------------------
# Mutação: webhooks
# ---------------------------------------------------------------------------
def _find_remote_hook(hooks: list[dict[str, Any]], url: str) -> dict[str, Any] | None:
    wanted = str(url or "").strip()
    for hook in hooks:
        candidate = str(hook.get("url") or "").strip()
        if candidate == wanted or candidate.rstrip("/") == wanted.rstrip("/"):
            return hook
    return None


def create_hook(con: sqlite3.Connection, slug: str, data: dict[str, Any],
                access: dict[str, Any], actor: str) -> dict[str, Any]:
    with _mutation_lock(slug):
        source = read_source_repository(con, slug)
        if not source.get("linked"):
            raise IntegrationError(
                "source_repository_missing",
                "O projeto não tem repositório Forgejo vinculado.",
                409,
            )
        url = validate_webhook_url(data.get("url"))
        events = validate_hook_events(data.get("events"))
        secret = validate_hook_secret(data.get("secret"))
        branch_filter = ""
        if str(data.get("branch_filter") or "").strip():
            branch_filter = validate_branches(data.get("branch_filter"))

        local_hooks = _load_hooks(con, slug)
        existing_local = next(
            (hook for hook in local_hooks
             if str(hook.get("url") or "").rstrip("/") == url.rstrip("/")),
            None,
        )
        if existing_local is None and len(local_hooks) >= MAX_HOOKS_PER_PROJECT:
            raise IntegrationError(
                "too_many_hooks",
                f"O projeto já tem {MAX_HOOKS_PER_PROJECT} webhooks; remova um antes de adicionar outro.",
                409,
            )

        sealed = encrypt_secret(secret)
        client = _forgejo_client()
        remote_hooks = client.list_hooks(source["owner"], source["repo"])
        remote = _find_remote_hook(remote_hooks, url)
        if remote is not None:
            remote_id = int(remote.get("id") or 0)
            client.edit_hook(
                source["owner"], source["repo"], remote_id,
                url=url, events=events, secret=secret, branch_filter=branch_filter, active=True,
            )
        else:
            created = client.create_hook(
                source["owner"], source["repo"], url=url, events=events,
                secret=secret, branch_filter=branch_filter,
            )
            remote_id = int(created.get("id") or 0)
            if not remote_id:
                found = _find_remote_hook(
                    client.list_hooks(source["owner"], source["repo"]), url
                )
                remote_id = int((found or {}).get("id") or 0)
        if not remote_id:
            raise IntegrationError(
                "forgejo_invalid_response",
                "O Forgejo não devolveu o identificador do webhook criado.",
                502,
            )

        now = _now()
        host = urllib.parse.urlsplit(url).hostname or ""
        previous_secret = ""
        if existing_local is not None:
            row = con.execute(
                "select secret_id from integration_hooks where hook_id=?",
                (int(existing_local["id"]),),
            ).fetchone()
            previous_secret = str(_row_value(row, "secret_id", "") or "")
        with _transaction(con):
            secret_id = _store_secret(
                con, slug=slug, purpose=PURPOSE_HOOK, sealed=sealed, actor=actor,
                previous_id=previous_secret or None,
            )
            if existing_local is not None:
                con.execute(
                    "update integration_hooks set remote_hook_id=?, url=?, events_json=?, "
                    "secret_id=?, status='active', updated_by=?, updated_at=? where hook_id=?",
                    (remote_id, url, _json_dumps(events), secret_id, actor, now,
                     int(existing_local["id"])),
                )
            else:
                con.execute(
                    "insert into integration_hooks(project_slug, remote_hook_id, url, events_json, "
                    "secret_id, status, last_delivery_at, last_delivery_code, created_by, created_at, "
                    "updated_by, updated_at) values(?,?,?,?,?,?,?,?,?,?,?,?)",
                    (slug, remote_id, url, _json_dumps(events), secret_id, "active",
                     None, None, actor, now, actor, now),
                )
            _audit(con, slug=slug, integration=INTEGRATION, action="hook_create", outcome="ok",
                   actor=actor, detail={"hookId": remote_id, "host": host,
                                        "events": events})
        _log("hook_create", slug=slug, actor=actor, outcome="ok", code="active", status=200)
        body = _state(con, slug, access)
        body["operation"] = "hooks"
        return body


def _local_hook(con: sqlite3.Connection, slug: str, hook_id: int) -> sqlite3.Row:
    row = con.execute(
        "select * from integration_hooks where project_slug=? and hook_id=?", (slug, int(hook_id))
    ).fetchone()
    if row is None:
        raise IntegrationError("hook_not_found", "Webhook não encontrado neste projeto.", 404)
    return row


def test_hook(con: sqlite3.Connection, slug: str, hook_id: int, data: dict[str, Any],
              access: dict[str, Any], actor: str) -> dict[str, Any]:
    with _mutation_lock(slug):
        source = read_source_repository(con, slug)
        row = _local_hook(con, slug, hook_id)
        remote_id = _row_value(row, "remote_hook_id", None)
        if not remote_id:
            raise IntegrationError("hook_not_synced", "O webhook ainda não foi criado no Forgejo.", 409)
        if not source.get("linked"):
            raise IntegrationError(
                "source_repository_missing", "O projeto não tem repositório Forgejo vinculado.", 409
            )
        ref = validate_ref(data.get("ref"), "main")
        client = _forgejo_client()
        try:
            client.test_hook(source["owner"], source["repo"], int(remote_id), ref=ref)
        except IntegrationError as exc:
            with _transaction(con):
                _audit(con, slug=slug, action="hook_test", outcome="error", actor=actor,
                       detail={"hookId": int(remote_id), "code": exc.code,
                               "httpCode": int(exc.status)})
            raise
        now = _now()
        with _transaction(con):
            con.execute(
                "update integration_hooks set last_delivery_at=?, last_delivery_code=NULL, "
                "status='active', updated_by=?, updated_at=? where hook_id=?",
                (now, actor, now, int(hook_id)),
            )
            _audit(con, slug=slug, action="hook_test", outcome="ok", actor=actor,
                   detail={"hookId": int(remote_id), "httpCode": 204})
        _log("hook_test", slug=slug, actor=actor, outcome="ok", code="queued", status=200)
        body = _state(con, slug, access)
        body["operation"] = "hooks/%d/test" % int(hook_id)
        body["queued"] = True
        return body


def rotate_hook(con: sqlite3.Connection, slug: str, hook_id: int, data: dict[str, Any],
                access: dict[str, Any], actor: str) -> dict[str, Any]:
    with _mutation_lock(slug):
        source = read_source_repository(con, slug)
        row = _local_hook(con, slug, hook_id)
        remote_id = _row_value(row, "remote_hook_id", None)
        url = str(_row_value(row, "url", "") or "")
        events = _json_loads(_row_value(row, "events_json", "[]"), [])
        if not isinstance(events, list):
            events = []
        secret = validate_hook_secret(data.get("secret"))
        if not source.get("linked"):
            raise IntegrationError(
                "source_repository_missing", "O projeto não tem repositório Forgejo vinculado.", 409
            )
        if not remote_id:
            raise IntegrationError("hook_not_synced", "O webhook ainda não foi criado no Forgejo.", 409)
        sealed = encrypt_secret(secret)
        client = _forgejo_client()
        try:
            client.edit_hook(
                source["owner"], source["repo"], int(remote_id),
                url=url, events=[str(event) for event in events], secret=secret, active=True,
            )
        except IntegrationError as exc:
            with _transaction(con):
                _audit(con, slug=slug, action="hook_rotate", outcome="error", actor=actor,
                       detail={"hookId": int(remote_id), "code": exc.code,
                               "httpCode": int(exc.status)})
            raise
        previous_secret = str(_row_value(row, "secret_id", "") or "")
        now = _now()
        with _transaction(con):
            new_secret = _store_secret(
                con, slug=slug, purpose=PURPOSE_HOOK, sealed=sealed, actor=actor,
                previous_id=previous_secret or None,
            )
            con.execute(
                "update integration_hooks set secret_id=?, status='active', updated_by=?, "
                "updated_at=? where hook_id=?",
                (new_secret, actor, now, int(hook_id)),
            )
            _audit(con, slug=slug, action="hook_rotate", outcome="ok", actor=actor,
                   detail={"hookId": int(remote_id), "httpCode": 200})
        _log("hook_rotate", slug=slug, actor=actor, outcome="ok", code="rotated", status=200)
        body = _state(con, slug, access)
        body["operation"] = "hooks/%d/rotate" % int(hook_id)
        return body


def delete_hook(con: sqlite3.Connection, slug: str, hook_id: int,
                access: dict[str, Any], actor: str) -> dict[str, Any]:
    with _mutation_lock(slug):
        source = read_source_repository(con, slug)
        row = _local_hook(con, slug, hook_id)
        remote_id = _row_value(row, "remote_hook_id", None)
        if remote_id:
            if not source.get("linked"):
                raise IntegrationError(
                    "source_repository_missing", "O projeto não tem repositório Forgejo vinculado.", 409
                )
            client = _forgejo_client()
            try:
                client.delete_hook(source["owner"], source["repo"], int(remote_id))
            except IntegrationError as exc:
                if exc.code != "forgejo_not_found":
                    with _transaction(con):
                        _audit(con, slug=slug, action="hook_delete", outcome="error", actor=actor,
                               detail={"hookId": int(remote_id), "code": exc.code,
                                       "httpCode": int(exc.status)})
                    raise
        previous_secret = str(_row_value(row, "secret_id", "") or "")
        with _transaction(con):
            con.execute("delete from integration_hooks where hook_id=?", (int(hook_id),))
            if previous_secret:
                con.execute("delete from integration_secrets where secret_id=?", (previous_secret,))
            _audit(con, slug=slug, action="hook_delete", outcome="ok", actor=actor,
                   detail={"hookId": int(remote_id) if remote_id else int(hook_id)})
        _log("hook_delete", slug=slug, actor=actor, outcome="ok", code="deleted", status=200)
        body = _state(con, slug, access)
        body["operation"] = "hooks/%d/delete" % int(hook_id)
        return body


# ---------------------------------------------------------------------------
# Entrada HTTP — GET
# ---------------------------------------------------------------------------
def _coerce_user(user: Any) -> dict[str, Any]:
    if isinstance(user, dict):
        normalized = dict(user)
        normalized.setdefault("groups", [])
        normalized["username"] = str(normalized.get("username") or "").strip()
        return normalized
    return {"username": str(user or "").strip(), "groups": [], "admin": False, "professor": False}


def _coerce_query(query: Any) -> dict[str, str]:
    if not isinstance(query, dict):
        return {}
    normalized: dict[str, str] = {}
    for key, value in query.items():
        if isinstance(value, (list, tuple)):
            normalized[str(key)] = str(value[0]) if value else ""
        else:
            normalized[str(key)] = str(value if value is not None else "")
    return normalized


def _coerce_payload(payload: Any) -> dict[str, Any]:
    if payload is None:
        return {}
    if isinstance(payload, dict):
        return dict(payload)
    if isinstance(payload, (bytes, bytearray)):
        try:
            payload = bytes(payload).decode("utf-8")
        except UnicodeDecodeError:
            raise IntegrationError("invalid_json", "O corpo JSON é inválido.", 400) from None
    if isinstance(payload, str):
        text = payload.strip()
        if not text:
            return {}
        try:
            parsed = json.loads(text)
        except ValueError:
            raise IntegrationError("invalid_json", "O corpo JSON é inválido.", 400) from None
        if not isinstance(parsed, dict):
            raise IntegrationError("invalid_json_object", "O corpo JSON precisa ser um objeto.", 400)
        return parsed
    raise IntegrationError("invalid_json_object", "O corpo JSON precisa ser um objeto.", 400)


def _payload_too_large(payload: dict[str, Any]) -> bool:
    try:
        encoded = json.dumps(payload, ensure_ascii=False, separators=(",", ":")).encode("utf-8")
    except (TypeError, ValueError):
        raise IntegrationError("invalid_json_object", "O corpo JSON precisa ser um objeto.", 400) from None
    return len(encoded) > MAX_BODY_BYTES


def _disabled_response() -> tuple[int, dict[str, Any]]:
    """Flag desligada: 404 limpo + ``state:"disabled"`` (contrato de rollback §10.2)."""
    return 404, {
        "ok": False,
        "state": "disabled",
        "featureEnabled": False,
        "error": {
            "code": "flag_disabled",
            "message": "A aba de Integrações não está habilitada neste ambiente.",
        },
        "secretValuesIncluded": False,
    }


def handle_get(slug: str, operation: str, query: Any, user: Any) -> tuple[int, dict[str, Any]]:
    """GET do contrato: ``''`` (estado completo) e ``'hooks'`` (lista)."""
    if not integration_enabled():
        return _disabled_response()
    actor = str(_coerce_user(user).get("username") or "")
    try:
        slug = validate_slug(slug)
        operation = str(operation or "").strip()
        if operation not in {"", "hooks"}:
            raise IntegrationError("operation_not_found", "Operação desconhecida.", 404)
        query_map = _coerce_query(query)
        con = connect()
        try:
            ensure_schema(con)
            access = _read_access(con, slug, _coerce_user(user))
            remote = str(query_map.get("remote") or "").strip().lower() in {"1", "true", "yes", "on"}
            state = _state(con, slug, access, remote=remote)
        finally:
            con.close()
        if operation == "hooks":
            return 200, sanitize_tree({
                "ok": True,
                "scope": "project",
                "project": slug,
                "featureEnabled": True,
                "state": state.get("state", "disabled"),
                "revision": state.get("revision", 0),
                "permissions": state.get("permissions", {}),
                "hooks": state.get("hooks", []),
                "hooksCount": state.get("hooksCount", 0),
                "secretValuesIncluded": False,
            })
        state["operation"] = ""
        return 200, state
    except IntegrationError as exc:
        _log("get", slug=str(slug or ""), actor=actor, outcome="error", code=exc.code,
             status=exc.status)
        return exc.status, sanitize_tree(exc.body())
    except LookupError:
        body = IntegrationError("project_not_found", "Projeto não encontrado.", 404).body()
        return 404, body
    except PermissionError:
        body = IntegrationError("forbidden", "Acesso negado.", 403).body()
        return 403, body
    except Exception as exc:
        _log("get", slug=str(slug or ""), actor=actor, outcome="error",
             code="integrations_unavailable", status=503)
        body = IntegrationError(
            "integrations_unavailable",
            "A integração está temporariamente indisponível.",
            503,
            {"exception": type(exc).__name__},
        ).body()
        return 503, body


# ---------------------------------------------------------------------------
# Entrada HTTP — POST
# ---------------------------------------------------------------------------
_OP_ACTIONS = {
    "github": "create",
    "github/sync": "sync",
    "github/disable": "disable",
    "hooks": "hook_create",
}
_HOOK_OP_RE = re.compile(r"^hooks/(\d+)/(test|rotate|delete)$")


def handle_post(slug: str, operation: str, payload: Any, user: Any,
                csrf_ok: bool) -> tuple[int, dict[str, Any]]:
    """POST do contrato: CSRF fail-closed, ``can_manage`` e envelope ``{ok:false,error}``."""
    if not integration_enabled():
        return _disabled_response()
    actor = str(_coerce_user(user).get("username") or "")
    if not csrf_ok:
        _log("post", slug=str(slug or ""), actor=actor, outcome="denied", code="invalid_csrf",
             status=403)
        return 403, IntegrationError(
            "invalid_csrf", "Token CSRF inválido ou ausente.", 403
        ).body()
    try:
        slug = validate_slug(slug)
        operation = str(operation or "").strip()
        data = _coerce_payload(payload)
        if _payload_too_large(data):
            raise IntegrationError(
                "payload_too_large", "O corpo da requisição excede o limite.", 413
            )
        action = _OP_ACTIONS.get(operation)
        hook_match = _HOOK_OP_RE.match(operation)
        if action is None and hook_match is None:
            raise IntegrationError("operation_not_found", "Operação desconhecida.", 404)
        con = connect()
        try:
            ensure_schema(con)
            access = project_access(con, slug, _coerce_user(user))
            if not access.get("canRead") or not _can_manage(access):
                _audit(
                    con, slug=slug, action=action or ("hook_" + (hook_match.group(2) if hook_match else "unknown")),
                    outcome="denied", actor=actor,
                    detail={"code": "forbidden"},
                )
                raise IntegrationError(
                    "forbidden",
                    "Somente o dono, um administrador CloudIF ou um membro com permissão de escrita pode gerenciar integrações.",
                    403,
                )
            if operation == "github":
                return 200, save_github_mirror(con, slug, data, access, actor)
            if operation == "github/sync":
                return 200, sync_github_mirror(con, slug, data, access, actor)
            if operation == "github/disable":
                return 200, disable_github_mirror(con, slug, data, access, actor)
            if operation == "hooks":
                return 200, create_hook(con, slug, data, access, actor)
            hook_id = int(hook_match.group(1))
            hook_action = hook_match.group(2)
            if hook_action == "test":
                return 200, test_hook(con, slug, hook_id, data, access, actor)
            if hook_action == "rotate":
                return 200, rotate_hook(con, slug, hook_id, data, access, actor)
            return 200, delete_hook(con, slug, hook_id, access, actor)
        finally:
            con.close()
    except IntegrationError as exc:
        _log("post", slug=str(slug or ""), actor=actor, outcome="error", code=exc.code,
             status=exc.status)
        return exc.status, sanitize_tree(exc.body())
    except LookupError:
        return 404, IntegrationError("project_not_found", "Projeto não encontrado.", 404).body()
    except PermissionError:
        return 403, IntegrationError("forbidden", "Acesso negado.", 403).body()
    except sqlite3.Error:
        _log("post", slug=str(slug or ""), actor=actor, outcome="error",
             code="integrations_unavailable", status=503)
        return 503, IntegrationError(
            "integrations_unavailable",
            "Não foi possível gravar o estado da integração agora.",
            503,
        ).body()
    except Exception as exc:
        _log("post", slug=str(slug or ""), actor=actor, outcome="error",
             code="integrations_unavailable", status=503)
        return 503, IntegrationError(
            "integrations_unavailable",
            "A integração está temporariamente indisponível.",
            503,
            {"exception": type(exc).__name__},
        ).body()
