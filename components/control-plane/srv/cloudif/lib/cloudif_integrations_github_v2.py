#!/usr/bin/env python3
"""Cliente GitHub + OAuth do módulo Integrações v2 (transporte puro, sem banco).

Escopo deste arquivo:

* cliente HTTP mínimo da API do GitHub (stdlib ``urllib``, timeout, teto de resposta,
  erros normalizados em códigos estáveis, token só no header e nunca em log/repr);
* construção da URL de autorização OAuth (``state`` + PKCE S256) e troca de
  ``code`` por token;
* nenhum acesso a SQLite, nenhuma leitura de chave, nenhuma escrita em disco.

Quem orquestra é ``cloudif_project_integrations_v2`` (que importa este módulo). Toda
chamada é **mockável**: o serviço injeta a fábrica ``GitHubClient`` e os testes sobem
servidores HTTP falsos em ``127.0.0.1``.

Regras que não podem ser quebradas:

1. o token nunca aparece em ``repr``, log, mensagem de erro ou URL;
2. nenhuma URL é montada por concatenação de entrada crua: ``owner``/``repo`` passam por
   regex antes de entrar no path;
3. base da API só ``https`` (``http`` aceito apenas com
   ``CLOUDIF_INTEGRATIONS_ALLOW_INSECURE_HTTP=1``, usado por testes/fake servers);
4. timeout curto e erro sempre traduzido para ``{code, message}`` — nunca ``raise`` cru
   do ``urllib`` para a borda HTTP.
"""
from __future__ import annotations

import base64
import hashlib
import json
import os
import re
import socket
import time
import urllib.error
import urllib.parse
import urllib.request
from typing import Any

# ---------------------------------------------------------------------------
# Configuração (lida a cada chamada; nada é congelado no import)
# ---------------------------------------------------------------------------
API_BASE_ENV = "CLOUDIF_GITHUB_API_BASE"
DEFAULT_API_BASE = "https://api.github.com"
WEB_BASE_ENV = "CLOUDIF_GITHUB_WEB_BASE"
DEFAULT_WEB_BASE = "https://github.com"

OAUTH_CLIENT_ID_ENV = "CLOUDIF_GITHUB_OAUTH_CLIENT_ID"
OAUTH_CLIENT_SECRET_ENV = "CLOUDIF_GITHUB_OAUTH_CLIENT_SECRET"
OAUTH_REDIRECT_URI_ENV = "CLOUDIF_GITHUB_OAUTH_REDIRECT_URI"
OAUTH_SCOPES_ENV = "CLOUDIF_GITHUB_OAUTH_SCOPES"
OAUTH_AUTHORIZE_URL_ENV = "CLOUDIF_GITHUB_OAUTH_AUTHORIZE_URL"
OAUTH_TOKEN_URL_ENV = "CLOUDIF_GITHUB_OAUTH_TOKEN_URL"
OAUTH_PKCE_ENV = "CLOUDIF_GITHUB_OAUTH_PKCE"

DEFAULT_SCOPES = "repo read:user"
DEFAULT_AUTHORIZE_URL = "https://github.com/login/oauth/authorize"
DEFAULT_TOKEN_URL = "https://github.com/login/oauth/access_token"
SCOPE_RE = re.compile(r"^[A-Za-z0-9:_-]{1,64}$")
MAX_SCOPES = 10
#: escopos que ampliam demais o token e merecem aviso na UI/estado.
BROAD_SCOPES = frozenset({
    "repo", "admin:org", "admin:repo_hook", "admin:public_key", "admin:gpg_key",
    "delete_repo", "workflow", "write:packages", "delete:packages",
})

TIMEOUT_ENV = "CLOUDIF_GITHUB_API_TIMEOUT"
TIMEOUT_SECONDS = 8.0
INSECURE_HTTP_ENV = "CLOUDIF_INTEGRATIONS_ALLOW_INSECURE_HTTP"
MAX_RESPONSE_BYTES = 8 * 1024 * 1024
MAX_LIST_REPOS = 100

USER_AGENT = "cloudif-portal-integrations/2"
ACCEPT_JSON = "application/vnd.github+json"
API_VERSION = "2022-11-28"

OWNER_RE = re.compile(r"^[A-Za-z0-9](?:[A-Za-z0-9-]{0,37}[A-Za-z0-9])?$")
REPO_RE = re.compile(r"^[A-Za-z0-9._-]{1,100}$")
HOST_RE = re.compile(
    r"^[a-z0-9](?:[a-z0-9-]{0,61}[a-z0-9])?(?:\.[a-z0-9](?:[a-z0-9-]{0,61}[a-z0-9])?)+$"
)
CONTROL_CHARS_RE = re.compile(r"[\x00-\x1f\x7f]")

#: eventos aceitos por ``POST /repos/{o}/{r}/hooks`` (subset estável do GitHub).
GITHUB_HOOK_EVENTS = (
    "push",
    "create",
    "delete",
    "release",
    "repository",
    "branch_protection_rule",
)


# ---------------------------------------------------------------------------
# Erro de transporte com código estável
# ---------------------------------------------------------------------------
class GitHubError(Exception):
    """Erro do cliente GitHub; o serviço converte para ``IntegrationError``."""

    def __init__(self, code: str, message: str, status: int = 502,
                 detail: dict[str, Any] | None = None):
        super().__init__(message)
        self.code = str(code)
        self.message = str(message)
        self.status = int(status)
        self.detail = dict(detail or {})


# ---------------------------------------------------------------------------
# Configuração
# ---------------------------------------------------------------------------
def _env_float(name: str, default: float) -> float:
    try:
        value = float(str(os.environ.get(name, "")).strip())
        return value if value > 0 else float(default)
    except (TypeError, ValueError):
        return float(default)


def insecure_http_allowed() -> bool:
    """Somente testes/fake servers: ``http://`` no lugar de ``https://``."""
    return str(os.environ.get(INSECURE_HTTP_ENV, "")).strip().lower() in {
        "1", "on", "true", "yes", "sim",
    }


def _validate_base(raw: str, *, label: str) -> str:
    text = str(raw or "").strip()
    if not text:
        raise GitHubError("github_not_configured", f"A base {label} do GitHub não está configurada.", 503)
    parsed = urllib.parse.urlsplit(text)
    scheme = parsed.scheme.lower()
    if scheme not in {"https", "http"}:
        raise GitHubError("github_not_configured", f"A base {label} do GitHub é inválida.", 503)
    if scheme == "http" and not insecure_http_allowed():
        raise GitHubError(
            "github_not_configured",
            f"A base {label} do GitHub precisa usar https.",
            503,
        )
    if parsed.username or parsed.password or parsed.fragment:
        raise GitHubError("github_not_configured", f"A base {label} do GitHub é inválida.", 503)
    if not parsed.netloc:
        raise GitHubError("github_not_configured", f"A base {label} do GitHub é inválida.", 503)
    return urllib.parse.urlunsplit((scheme, parsed.netloc, parsed.path.rstrip("/"), "", ""))


def api_base() -> str:
    return _validate_base(
        str(os.environ.get(API_BASE_ENV) or "").strip() or DEFAULT_API_BASE, label="API"
    )


def web_base() -> str:
    return _validate_base(
        str(os.environ.get(WEB_BASE_ENV) or "").strip() or DEFAULT_WEB_BASE, label="web"
    )


def _parse_scopes(raw: str) -> list[str]:
    """Escopos por env: lista, sem duplicata, validada (``repo`` não é o único aceito)."""
    tokens = [token for token in re.split(r"[,\s]+", str(raw or "")) if token]
    clean: list[str] = []
    for token in tokens:
        if not SCOPE_RE.match(token):
            raise GitHubError(
                "invalid_oauth_scopes",
                "CLOUDIF_GITHUB_OAUTH_SCOPES contém um escopo inválido.",
                503,
            )
        if token not in clean:
            clean.append(token)
    if len(clean) > MAX_SCOPES:
        raise GitHubError(
            "invalid_oauth_scopes",
            f"CLOUDIF_GITHUB_OAUTH_SCOPES aceita no máximo {MAX_SCOPES} escopos.",
            503,
        )
    return clean


def parse_scopes_header(raw: str) -> list[str]:
    """Escopos declarados na resposta do GitHub (``x-oauth-scopes``), sem falhar.

    Header ausente/``none``/ inválido não é erro: devolve o que for reconhecível. A
    lista é informativa (a autoridade continua sendo o GitHub), por isso um escopo
    fora do formato é descartado em vez de derrubar a validação do token.
    """
    clean: list[str] = []
    for token in re.split(r"[,\s]+", str(raw or "")):
        if not token or token.lower() == "none":
            continue
        if not SCOPE_RE.match(token) or token in clean:
            continue
        clean.append(token)
    return clean[:MAX_SCOPES]


def oauth_settings() -> dict[str, Any]:
    """Config OAuth: client id/secret só por env (nunca em banco, log ou resposta)."""
    client_id = str(os.environ.get(OAUTH_CLIENT_ID_ENV) or "").strip()
    client_secret = str(os.environ.get(OAUTH_CLIENT_SECRET_ENV) or "").strip()
    redirect_uri = str(os.environ.get(OAUTH_REDIRECT_URI_ENV) or "").strip()
    raw_scopes = str(os.environ.get(OAUTH_SCOPES_ENV) or "").strip()
    scopes = _parse_scopes(raw_scopes or DEFAULT_SCOPES)
    broad = [scope for scope in scopes if scope in BROAD_SCOPES]
    pkce = str(os.environ.get(OAUTH_PKCE_ENV, "1")).strip().lower() not in {"0", "off", "false", "no"}
    authorize_url = str(os.environ.get(OAUTH_AUTHORIZE_URL_ENV) or "").strip() or DEFAULT_AUTHORIZE_URL
    token_url = str(os.environ.get(OAUTH_TOKEN_URL_ENV) or "").strip() or DEFAULT_TOKEN_URL
    return {
        "clientId": client_id,
        "clientSecret": client_secret,
        "configured": bool(client_id and client_secret),
        "redirectUri": redirect_uri,
        "scopes": scopes,
        "scopesRaw": " ".join(scopes),
        "scopesSource": "env" if raw_scopes else "default",
        "scopeWarning": (
            "Os escopos incluem permissões amplas (" + ", ".join(broad) + "); "
            "revise antes de autorizar."
            if broad else ""
        ),
        "pkce": pkce,
        "authorizeUrl": authorize_url,
        "tokenUrl": token_url,
        "timeout": _env_float(TIMEOUT_ENV, TIMEOUT_SECONDS),
    }


# ---------------------------------------------------------------------------
# Helpers de validação (nunca concatenar entrada crua em path/URL)
# ---------------------------------------------------------------------------
def quote_segment(value: Any) -> str:
    return urllib.parse.quote(str(value or ""), safe="")


def validate_owner(value: Any) -> str:
    owner = str(value or "").strip()
    if not OWNER_RE.match(owner):
        raise GitHubError(
            "invalid_destination_owner",
            "O proprietário do repositório é inválido.",
            400,
        )
    return owner


def validate_repo(value: Any) -> str:
    repo = str(value or "").strip()
    if (
        not REPO_RE.match(repo)
        or repo in {".", ".."}
        or repo.endswith(".git")
        or repo.startswith(".")
    ):
        raise GitHubError("invalid_destination_repo", "O nome do repositório é inválido.", 400)
    return repo


def _scrub(value: Any, limit: int = 300) -> str:
    text = CONTROL_CHARS_RE.sub(" ", str(value or "")).strip()
    text = re.sub(r"(://)[^/@\s]+@", r"\1***@", text)
    return text[:limit]


def _now() -> str:
    return time.strftime("%Y-%m-%dT%H:%M:%SZ", time.gmtime())


# ---------------------------------------------------------------------------
# Normalização de payloads (só campos públicos; nada de token)
# ---------------------------------------------------------------------------
def normalize_repo(data: Any) -> dict[str, Any]:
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
        "defaultBranch": str(data.get("default_branch") or ""),
        "archived": bool(data.get("archived")),
        "fork": bool(data.get("fork")),
        "size": int(data.get("size") or 0) if str(data.get("size") or "0").isdigit() else 0,
        "updatedAt": str(data.get("updated_at") or ""),
        "htmlUrl": _scrub(data.get("html_url"), 300),
        "permissions": {
            "admin": bool(permissions.get("admin")),
            "push": bool(permissions.get("push")),
            "pull": bool(permissions.get("pull")),
        },
    }


def normalize_webhook(data: Any) -> dict[str, Any]:
    if not isinstance(data, dict):
        return {}
    config = data.get("config") if isinstance(data.get("config"), dict) else {}
    return {
        "id": data.get("id"),
        "name": str(data.get("name") or ""),
        "url": _scrub(config.get("url"), 300),
        "contentType": str(config.get("content_type") or ""),
        "events": [str(event) for event in (data.get("events") or []) if str(event or "").strip()],
        "active": bool(data.get("active")),
        "createdAt": str(data.get("created_at") or ""),
        "updatedAt": str(data.get("updated_at") or ""),
    }


# ---------------------------------------------------------------------------
# Cliente
# ---------------------------------------------------------------------------
class GitHubClient:
    """Cliente mínimo e mockável da API REST do GitHub (token no header)."""

    def __init__(self, token: str = "", *, base_url: str | None = None,
                 timeout: float | None = None):
        self._token = str(token or "")
        self.base_url = (base_url or api_base()).rstrip("/")
        self.timeout = float(timeout if timeout is not None else _env_float(TIMEOUT_ENV, TIMEOUT_SECONDS))
        #: headers da última resposta (nunca inclui ``Authorization``); usado só para
        #: ler ``x-oauth-scopes`` na validação do token de identidade.
        self._last_headers: dict[str, str] = {}

    # -- higiene ----------------------------------------------------------
    def __repr__(self) -> str:  # nunca imprimir token
        return f"GitHubClient(base_url={self.base_url!r}, token={'set' if self._token else 'unset'})"

    @property
    def has_token(self) -> bool:
        return bool(self._token)

    @property
    def last_headers(self) -> dict[str, str]:
        """Headers (minúsculos) da última resposta; nunca inclui o token enviado."""
        return dict(self._last_headers)

    # -- transporte -------------------------------------------------------
    def _headers(self, *, json_body: bool = False) -> dict[str, str]:
        headers = {
            "Accept": ACCEPT_JSON,
            "User-Agent": USER_AGENT,
            "X-GitHub-Api-Version": API_VERSION,
        }
        if json_body:
            headers["Content-Type"] = "application/json"
        if self._token:
            headers["Authorization"] = "Bearer " + self._token
        return headers

    def _request(self, method: str, path: str, payload: dict[str, Any] | None = None,
                 expect: tuple[int, ...] = (200,)) -> tuple[int, Any]:
        url = self.base_url + path
        data: bytes | None = None
        if payload is not None:
            data = json.dumps(payload, ensure_ascii=False, separators=(",", ":")).encode("utf-8")
        request = urllib.request.Request(
            url, data=data, headers=self._headers(json_body=payload is not None), method=method
        )
        rawh: dict[str, str] = {}
        self._last_headers = {}
        try:
            with urllib.request.urlopen(request, timeout=self.timeout) as response:
                status = int(getattr(response, "status", 200) or 200)
                rawh = {str(k).lower(): str(v) for k, v in response.headers.items()}
                raw = response.read(MAX_RESPONSE_BYTES) or b""
        except urllib.error.HTTPError as error:
            status = int(error.code)
            try:
                rawh = {str(k).lower(): str(v) for k, v in error.headers.items()}
            except Exception:
                rawh = {}
            self._last_headers = dict(rawh)
            try:
                error.read(MAX_RESPONSE_BYTES)
            except Exception:
                pass
            finally:
                try:
                    error.close()
                except Exception:
                    pass
            raise self._http_error(status, rawh) from None
        except (TimeoutError, socket.timeout):
            raise GitHubError("github_timeout", "O GitHub não respondeu dentro do tempo limite.", 504) from None
        except urllib.error.URLError as error:
            reason = getattr(error, "reason", None)
            if isinstance(reason, (TimeoutError, socket.timeout)):
                raise GitHubError("github_timeout", "O GitHub não respondeu dentro do tempo limite.", 504) from None
            raise GitHubError("github_unavailable", "Não foi possível alcançar o GitHub.", 503) from None
        except OSError:
            raise GitHubError("github_unavailable", "Não foi possível alcançar o GitHub.", 503) from None
        self._last_headers = dict(rawh)
        if status not in expect:
            raise self._http_error(status, rawh)
        if not raw or status == 204:
            return status, None
        try:
            return status, json.loads(raw.decode("utf-8", "replace"))
        except (ValueError, UnicodeDecodeError):
            raise GitHubError("github_invalid_response", "O GitHub devolveu uma resposta inválida.", 502) from None

    @staticmethod
    def _http_error(status: int, headers: dict[str, str]) -> GitHubError:
        remaining = str(headers.get("x-ratelimit-remaining", "")).strip()
        if status == 401:
            return GitHubError(
                "github_token_invalid",
                "O GitHub recusou o token da sessão; reconecte a conta.",
                401,
                {"upstreamStatus": 401},
            )
        if status == 403 and remaining == "0":
            return GitHubError(
                "github_rate_limited",
                "O GitHub recusou por limite de requisições; tente novamente mais tarde.",
                429,
                {"upstreamStatus": 403},
            )
        mapping = {
            403: ("github_forbidden", "O GitHub recusou a operação por falta de permissão.", 403),
            404: ("github_not_found", "O recurso não existe no GitHub.", 404),
            409: ("github_conflict", "O GitHub recusou por conflito de estado.", 409),
            410: ("github_gone", "O recurso não está mais disponível no GitHub.", 404),
            422: ("github_rejected", "O GitHub recusou os dados enviados.", 422),
            429: ("github_rate_limited", "O GitHub recusou por limite de requisições.", 429),
        }
        if status in mapping:
            code, message, normalized = mapping[status]
            return GitHubError(code, message, normalized, {"upstreamStatus": status})
        if 500 <= status <= 599:
            return GitHubError(
                "github_unavailable", "O GitHub está temporariamente indisponível.", 503,
                {"upstreamStatus": status},
            )
        return GitHubError(
            "github_rejected", "O GitHub recusou a operação.", 502, {"upstreamStatus": status}
        )

    # -- usuário / orgs ---------------------------------------------------
    def get_user(self) -> dict[str, Any]:
        _, data = self._request("GET", "/user", expect=(200,))
        data = data if isinstance(data, dict) else {}
        return {
            "login": str(data.get("login") or ""),
            "id": data.get("id"),
            "name": str(data.get("name") or ""),
            "type": str(data.get("type") or ""),
        }

    def get_identity(self) -> dict[str, Any]:
        """Identidade do token + escopos declarados pelo GitHub.

        O endpoint ``GET /user`` responde com o header ``x-oauth-scopes`` para tokens
        clássicos (OAuth e PAT clássico). PAT fine-grained responde vazio/``none``:
        nesse caso ``scopesKnown`` é ``False`` e a UI avisa que os escopos são
        definidos no GitHub. Nenhum token aparece no retorno.
        """
        user = self.get_user()
        raw = str(self._last_headers.get("x-oauth-scopes", "") or "").strip()
        scopes = parse_scopes_header(raw)
        user["scopes"] = scopes
        user["scopesKnown"] = bool(raw) and raw.lower() != "none"
        return user

    def get_org(self, login: str) -> dict[str, Any]:
        owner = validate_owner(login)
        _, data = self._request("GET", f"/orgs/{quote_segment(owner)}", expect=(200,))
        data = data if isinstance(data, dict) else {}
        return {
            "login": str(data.get("login") or ""),
            "id": data.get("id"),
            "type": str(data.get("type") or ""),
        }

    # -- repositórios -----------------------------------------------------
    def list_repos(self, *, per_page: int = MAX_LIST_REPOS, sort: str = "updated") -> list[dict[str, Any]]:
        limit = max(1, min(int(per_page or MAX_LIST_REPOS), MAX_LIST_REPOS))
        path = (
            f"/user/repos?per_page={limit}&sort={quote_segment(sort)}"
            "&affiliation=owner%2Ccollaborator%2Corganization_member"
        )
        _, data = self._request("GET", path, expect=(200,))
        items = data if isinstance(data, list) else []
        return [normalize_repo(item) for item in items if isinstance(item, dict)]

    def get_repo(self, owner: str, repo: str) -> dict[str, Any]:
        owner = validate_owner(owner)
        repo = validate_repo(repo)
        _, data = self._request("GET", f"/repos/{quote_segment(owner)}/{quote_segment(repo)}", expect=(200,))
        return normalize_repo(data)

    def list_branches(self, owner: str, repo: str, *, per_page: int = 1) -> list[dict[str, Any]]:
        owner = validate_owner(owner)
        repo = validate_repo(repo)
        limit = max(1, min(int(per_page or 1), 100))
        _, data = self._request(
            "GET",
            f"/repos/{quote_segment(owner)}/{quote_segment(repo)}/branches?per_page={limit}",
            expect=(200,),
        )
        items = data if isinstance(data, list) else []
        return [item for item in items if isinstance(item, dict)]

    def get_branch(self, owner: str, repo: str, branch: str) -> dict[str, Any]:
        """SHA do branch (comparação das duas pontas do espelho)."""
        owner = validate_owner(owner)
        repo = validate_repo(repo)
        name = str(branch or "").strip()
        if (
            not name
            or len(name) > 255
            or CONTROL_CHARS_RE.search(name)
            or name.startswith("-")
            or ".." in name
            or name.startswith("/")
            or name.endswith("/")
        ):
            raise GitHubError("github_rejected", "Nome de branch inválido.", 400)
        _, data = self._request(
            "GET",
            f"/repos/{quote_segment(owner)}/{quote_segment(repo)}/branches/{quote_segment(name)}",
            expect=(200,),
        )
        data = data if isinstance(data, dict) else {}
        commit = data.get("commit") if isinstance(data.get("commit"), dict) else {}
        return {
            "name": str(data.get("name") or name),
            "sha": str(commit.get("sha") or ""),
            "protected": bool(data.get("protected")),
        }

    def repo_state(self, owner: str, repo: str) -> dict[str, Any]:
        """Existência + conteúdo + permissão de escrita (sem criar nada)."""
        info = self.get_repo(owner, repo)
        branches = self.list_branches(owner, repo, per_page=1)
        permissions = info.get("permissions") if isinstance(info.get("permissions"), dict) else {}
        return {
            "exists": True,
            "hasContent": bool(branches),
            "defaultBranch": str(info.get("defaultBranch") or ""),
            "private": bool(info.get("private")),
            "archived": bool(info.get("archived")),
            "canPush": bool(permissions.get("push")),
            "admin": bool(permissions.get("admin")),
            "htmlUrl": str(info.get("htmlUrl") or ""),
        }

    def create_repo(self, owner: str, name: str, *, private: bool = True,
                    description: str = "", auto_init: bool = False) -> dict[str, Any]:
        """Cria repositório: ``/user/repos`` para conta, ``/orgs/{o}/repos`` para org."""
        owner = validate_owner(owner)
        name = validate_repo(name)
        me = self.get_user()
        payload: dict[str, Any] = {
            "name": name,
            "private": bool(private),
            "auto_init": bool(auto_init),
            "has_issues": False,
            "has_wiki": False,
            "has_projects": False,
        }
        if description:
            payload["description"] = _scrub(description, 300)
        login = str(me.get("login") or "")
        path = "/user/repos" if login.lower() == owner.lower() else f"/orgs/{quote_segment(owner)}/repos"
        _, data = self._request("POST", path, payload, expect=(200, 201))
        normalized = normalize_repo(data)
        normalized["created"] = True
        return normalized

    # -- webhooks ---------------------------------------------------------
    def list_webhooks(self, owner: str, repo: str) -> list[dict[str, Any]]:
        owner = validate_owner(owner)
        repo = validate_repo(repo)
        _, data = self._request("GET", f"/repos/{quote_segment(owner)}/{quote_segment(repo)}/hooks", expect=(200,))
        items = data if isinstance(data, list) else []
        return [normalize_webhook(item) for item in items if isinstance(item, dict)]

    def create_webhook(self, owner: str, repo: str, *, url: str, secret: str,
                       events: list[str] | None = None, active: bool = True) -> dict[str, Any]:
        owner = validate_owner(owner)
        repo = validate_repo(repo)
        body = {
            "name": "web",
            "active": bool(active),
            "events": list(events or GITHUB_HOOK_EVENTS),
            "config": {
                "url": str(url),
                "content_type": "json",
                "secret": str(secret),
                "insecure_ssl": "0",
            },
        }
        _, data = self._request(
            "POST", f"/repos/{quote_segment(owner)}/{quote_segment(repo)}/hooks", body, expect=(200, 201)
        )
        return normalize_webhook(data)

    def update_webhook(self, owner: str, repo: str, hook_id: Any, *, url: str | None = None,
                       secret: str | None = None, events: list[str] | None = None,
                       active: bool = True) -> dict[str, Any]:
        owner = validate_owner(owner)
        repo = validate_repo(repo)
        try:
            hook = int(hook_id)
        except (TypeError, ValueError):
            raise GitHubError("github_rejected", "Identificador de webhook inválido.", 400) from None
        body: dict[str, Any] = {"active": bool(active)}
        config: dict[str, Any] = {}
        if url:
            config["url"] = str(url)
            config["content_type"] = "json"
            config["insecure_ssl"] = "0"
        if secret:
            config["secret"] = str(secret)
        if config:
            body["config"] = config
        if events:
            body["events"] = list(events)
        _, data = self._request(
            "PATCH", f"/repos/{quote_segment(owner)}/{quote_segment(repo)}/hooks/{hook}", body, expect=(200,)
        )
        return normalize_webhook(data)

    def delete_webhook(self, owner: str, repo: str, hook_id: Any) -> None:
        owner = validate_owner(owner)
        repo = validate_repo(repo)
        try:
            hook = int(hook_id)
        except (TypeError, ValueError):
            raise GitHubError("github_rejected", "Identificador de webhook inválido.", 400) from None
        self._request(
            "DELETE", f"/repos/{quote_segment(owner)}/{quote_segment(repo)}/hooks/{hook}", expect=(200, 204)
        )


# ---------------------------------------------------------------------------
# OAuth: authorize URL + PKCE + troca de code
# ---------------------------------------------------------------------------
def pkce_pair() -> tuple[str, str]:
    """(verifier, challenge S256) — verifier 43..128 chars, base64url sem padding."""
    verifier = base64.urlsafe_b64encode(os.urandom(48)).decode("ascii").rstrip("=")
    digest = hashlib.sha256(verifier.encode("ascii")).digest()
    challenge = base64.urlsafe_b64encode(digest).decode("ascii").rstrip("=")
    return verifier, challenge


def build_authorize_url(*, state: str, code_challenge: str, redirect_uri: str,
                        scopes: list[str] | None = None) -> str:
    settings = oauth_settings()
    if not settings.get("clientId"):
        raise GitHubError("github_oauth_not_configured", "O OAuth do GitHub não está configurado.", 503)
    if not redirect_uri:
        raise GitHubError("github_oauth_not_configured", "O redirect URI do OAuth não está configurado.", 503)
    params = {
        "client_id": settings["clientId"],
        "redirect_uri": redirect_uri,
        "scope": " ".join(scopes or settings["scopes"]),
        "state": state,
        "allow_signup": "false",
    }
    if settings.get("pkce") and code_challenge:
        params["code_challenge"] = code_challenge
        params["code_challenge_method"] = "S256"
    return settings["authorizeUrl"] + "?" + urllib.parse.urlencode(params, quote_via=urllib.parse.quote)


def exchange_code(code: str, *, code_verifier: str | None = None,
                  redirect_uri: str | None = None) -> dict[str, Any]:
    """Troca ``code`` por token. Devolve ``{accessToken, scopes, tokenType, expiresAt}``."""
    settings = oauth_settings()
    if not settings.get("configured"):
        raise GitHubError("github_oauth_not_configured", "O OAuth do GitHub não está configurado.", 503)
    payload: dict[str, str] = {
        "client_id": settings["clientId"],
        "client_secret": settings["clientSecret"],
        "code": str(code or ""),
    }
    target_redirect = str(redirect_uri or settings.get("redirectUri") or "")
    if target_redirect:
        payload["redirect_uri"] = target_redirect
    if code_verifier and settings.get("pkce"):
        payload["code_verifier"] = code_verifier
    data = urllib.parse.urlencode(payload).encode("ascii")
    request = urllib.request.Request(
        settings["tokenUrl"],
        data=data,
        headers={
            "Accept": "application/json",
            "Content-Type": "application/x-www-form-urlencoded",
            "User-Agent": USER_AGENT,
        },
        method="POST",
    )
    try:
        with urllib.request.urlopen(request, timeout=settings["timeout"]) as response:
            raw = response.read(65536) or b""
    except urllib.error.HTTPError as error:
        try:
            error.read(65536)
        except Exception:
            pass
        finally:
            try:
                error.close()
            except Exception:
                pass
        if int(error.code) in (400, 401):
            raise GitHubError(
                "github_oauth_exchange_failed",
                "O GitHub recusou o código de autorização; refaça a conexão.",
                401,
            ) from None
        raise GitHubError("github_unavailable", "Não foi possível concluir o OAuth com o GitHub.", 503) from None
    except (TimeoutError, socket.timeout):
        raise GitHubError("github_timeout", "O GitHub não respondeu dentro do tempo limite.", 504) from None
    except (urllib.error.URLError, OSError):
        raise GitHubError("github_unavailable", "Não foi possível alcançar o GitHub.", 503) from None
    return _parse_token_response(raw)


def _parse_token_response(raw: bytes) -> dict[str, Any]:
    text = (raw or b"").decode("utf-8", "replace").strip()
    parsed: dict[str, Any] = {}
    if text.startswith("{"):
        try:
            loaded = json.loads(text)
            parsed = loaded if isinstance(loaded, dict) else {}
        except ValueError:
            parsed = {}
    if not parsed and "=" in text:
        query = urllib.parse.parse_qs(text, keep_blank_values=True)
        parsed = {key: (values or [""])[0] for key, values in query.items()}
    token = str(parsed.get("access_token") or "").strip()
    if not token:
        error = str(parsed.get("error") or "").strip()
        raise GitHubError(
            "github_oauth_exchange_failed",
            "O GitHub não devolveu um token de acesso; refaça a conexão.",
            401,
            {"githubError": error[:80]} if error else {},
        )
    scopes_raw = str(parsed.get("scope") or "").strip()
    scopes = [token for token in re.split(r"[,\s]+", scopes_raw) if token]
    expires_in = parsed.get("expires_in")
    expires_at = ""
    try:
        if expires_in not in (None, ""):
            expires_at = time.strftime(
                "%Y-%m-%dT%H:%M:%SZ", time.gmtime(time.time() + max(0, int(expires_in)))
            )
    except (TypeError, ValueError):
        expires_at = ""
    return {
        "accessToken": token,
        "scopes": scopes,
        "tokenType": str(parsed.get("token_type") or "bearer"),
        "expiresAt": expires_at,
        "refreshToken": str(parsed.get("refresh_token") or ""),
    }


def revoke_hint_url() -> str:
    """Deep link (público) para o usuário revogar a autorização no GitHub."""
    return web_base() + "/settings/applications"


def pat_hint_url() -> str:
    """Deep link público para o usuário gerenciar/revogar PATs no GitHub."""
    return web_base() + "/settings/tokens"


def repo_web_url(owner: str, repo: str) -> str:
    return f"{web_base()}/{owner}/{repo}"


def repo_hooks_url(owner: str, repo: str) -> str:
    return f"{web_base()}/{owner}/{repo}/settings/hooks"


__all__ = [
    "GitHubClient",
    "GitHubError",
    "GITHUB_HOOK_EVENTS",
    "api_base",
    "build_authorize_url",
    "exchange_code",
    "insecure_http_allowed",
    "normalize_repo",
    "normalize_webhook",
    "oauth_settings",
    "parse_scopes_header",
    "pat_hint_url",
    "pkce_pair",
    "repo_hooks_url",
    "repo_web_url",
    "revoke_hint_url",
    "validate_owner",
    "validate_repo",
    "web_base",
]
