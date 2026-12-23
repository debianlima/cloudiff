"""Common helpers for the CloudIFF P2/P3 package (stdlib only).

No secrets are ever logged or persisted by these helpers. Secrets live in
OpenBao; database rows keep only references (paths) to them.
"""
from __future__ import annotations

import contextlib
import datetime as dt
import hashlib
import json
import os
import re
import sqlite3
from pathlib import Path
from typing import Any, Iterator

DEFAULT_DB = "/var/lib/cloudif/portal/cloudif-portal.db"

SECRET_KEY_RE = re.compile(
    r"(?i)(secret|passwd|password|token|api[_-]?key|access[_-]?key|private[_-]?key|"
    r"credential|auth|cookie|dsn|connection[_-]?string|encryption[_-]?key)"
)
URL_CRED_RE = re.compile(r"(?i)([a-z][a-z0-9+.-]*://)([^/@\s:]+):([^/@\s]+)@")
ENV_KEY_RE = re.compile(r"^[A-Za-z_][A-Za-z0-9_]*$")
#: chaves de metadados que contêm "secret" no nome mas não carregam segredo
SAFE_META_KEYS = {"secrets_included", "secrets_policy"}


def db_path(value: str | os.PathLike[str] | None = None) -> Path:
    return Path(value or os.environ.get("CLOUDIF_PORTAL_DB") or DEFAULT_DB)


def now_utc() -> str:
    return (
        dt.datetime.now(dt.timezone.utc)
        .replace(microsecond=0)
        .isoformat()
        .replace("+00:00", "Z")
    )


def now_epoch() -> int:
    return int(dt.datetime.now(dt.timezone.utc).timestamp())


def parse_utc(value: str | None) -> dt.datetime:
    text = str(value or "").strip()
    if not text:
        return dt.datetime.now(dt.timezone.utc)
    if text.endswith("Z"):
        text = text[:-1] + "+00:00"
    parsed = dt.datetime.fromisoformat(text)
    if parsed.tzinfo is None:
        parsed = parsed.replace(tzinfo=dt.timezone.utc)
    return parsed.astimezone(dt.timezone.utc)


def canonical_json(value: Any) -> str:
    return json.dumps(value, ensure_ascii=False, sort_keys=True, separators=(",", ":"))


def sha256_text(text: str) -> str:
    return hashlib.sha256(text.encode("utf-8")).hexdigest()


def sha256_file(path: str | os.PathLike[str]) -> str:
    digest = hashlib.sha256()
    with open(path, "rb") as handle:
        for chunk in iter(lambda: handle.read(1 << 20), b""):
            digest.update(chunk)
    return digest.hexdigest()


def connect(path: str | os.PathLike[str] | None = None) -> sqlite3.Connection:
    target = db_path(path)
    if str(target) != ":memory:":
        target.parent.mkdir(parents=True, exist_ok=True)
    con = sqlite3.connect(str(target), timeout=30)
    con.row_factory = sqlite3.Row
    con.execute("PRAGMA busy_timeout=30000")
    con.execute("PRAGMA foreign_keys=ON")
    return con


@contextlib.contextmanager
def transaction(con: sqlite3.Connection) -> Iterator[sqlite3.Connection]:
    try:
        con.execute("BEGIN IMMEDIATE")
        yield con
        con.commit()
    except Exception:
        con.rollback()
        raise


def read_env(path: str | os.PathLike[str]) -> dict[str, str]:
    data: dict[str, str] = {}
    try:
        for raw in Path(path).read_text(errors="ignore").splitlines():
            line = raw.strip()
            if line and not line.startswith("#") and "=" in line:
                key, value = line.split("=", 1)
                data[key.strip()] = value.strip().strip('"').strip("'")
    except FileNotFoundError:
        pass
    return data


# ---------------------------------------------------------------------------
# Secret sanitisation (snapshots, export bundles)
# ---------------------------------------------------------------------------

def redact_url_credentials(text: str) -> str:
    return URL_CRED_RE.sub(lambda m: f"{m.group(1)}{m.group(2)}:***@", text)


def _is_env_mapping(value: Any) -> bool:
    return isinstance(value, dict) and value and all(
        isinstance(k, str) and ENV_KEY_RE.match(k) for k in value
    )


ENV_CONTAINER_KEYS = {"env", "environment", "env_vars", "envvars", "variables", "preview_env"}


def sanitize_config(value: Any, *, _path: str = "config") -> Any:
    """Return a deep copy with every secret value replaced by a reference.

    * keys matching SECRET_KEY_RE are replaced by ``{"$redacted": true, "$ref": "openbao://..."}``
      when a reference is discoverable, otherwise just ``{"$redacted": true}``;
    * env-style mappings keep variable *names* as ``{"$ref": "env:<NAME>"}``;
    * credentials embedded in URLs are masked.
    """
    if isinstance(value, dict):
        out: dict[str, Any] = {}
        for key, item in value.items():
            name = str(key)
            if name in ENV_CONTAINER_KEYS and isinstance(item, dict):
                out[name] = {
                    str(k): {"$ref": f"env:{k}"} for k in item.keys()
                }
                continue
            if name in ENV_CONTAINER_KEYS and isinstance(item, list):
                refs = []
                for entry in item:
                    text = str(entry)
                    var = text.split("=", 1)[0].strip()
                    if var:
                        refs.append({"$ref": f"env:{var}"})
                out[name] = refs
                continue
            if SECRET_KEY_RE.search(name) and name not in SAFE_META_KEYS:
                ref = None
                if isinstance(item, dict):
                    ref = item.get("$ref") or item.get("ref") or item.get("openbao")
                out[name] = {"$redacted": True}
                if isinstance(ref, str) and ref.startswith("openbao://"):
                    out[name]["$ref"] = ref
                continue
            out[name] = sanitize_config(item, _path=f"{_path}.{name}")
        return out
    if isinstance(value, list):
        return [sanitize_config(item, _path=f"{_path}[]") for item in value]
    if isinstance(value, str):
        return redact_url_credentials(value)
    return value


def url_credentials_leaks(text: str) -> bool:
    for match in URL_CRED_RE.finditer(str(text or "")):
        if match.group(3) not in ("***", "$redacted", "REDACTED"):
            return True
    return False


def assert_no_secrets(value: Any, *, _path: str = "$") -> list[str]:
    """Return paths that still look like secrets (used by tests/guards)."""
    hits: list[str] = []
    if isinstance(value, dict):
        for key, item in value.items():
            name = str(key)
            if (
                name not in ("$redacted", "$ref") and name not in SAFE_META_KEYS
                and SECRET_KEY_RE.search(name)
                and not (
                    isinstance(item, dict)
                    and (item.get("$redacted") is True or "$ref" in item)
                )
            ):
                hits.append(f"{_path}.{name}")
            hits.extend(assert_no_secrets(item, _path=f"{_path}.{name}"))
    elif isinstance(value, list):
        for index, item in enumerate(value):
            hits.extend(assert_no_secrets(item, _path=f"{_path}[{index}]"))
    elif isinstance(value, str) and url_credentials_leaks(value):
        hits.append(_path)
    return hits


# ---------------------------------------------------------------------------
# OpenBao (Vault-compatible) — references only, never print values
# ---------------------------------------------------------------------------

def openbao_config() -> tuple[str, str]:
    url = str(os.environ.get("CLOUDIF_OPENBAO_URL") or "").strip().rstrip("/")
    token = str(os.environ.get("CLOUDIF_OPENBAO_TOKEN") or "").strip()
    return url, token


def openbao_configured() -> bool:
    url, token = openbao_config()
    return bool(url and token)


def openbao_get_kv(path: str, *, mount: str = "homolog", timeout: int = 15) -> dict[str, Any]:
    """Read a KV v2 document. Raises RuntimeError when not configured."""
    import urllib.error
    import urllib.request

    url, token = openbao_config()
    if not (url and token):
        raise RuntimeError("openbao_not_configured")
    clean = str(path or "").strip().strip("/")
    if not clean or ".." in clean:
        raise ValueError("invalid_openbao_path")
    endpoint = f"{url}/v1/{mount}/data/{clean}"
    req = urllib.request.Request(
        endpoint,
        headers={"X-Vault-Token": token, "Accept": "application/json"},
        method="GET",
    )
    try:
        with urllib.request.urlopen(req, timeout=timeout) as response:
            body = json.loads(response.read().decode("utf-8", "ignore") or "{}")
    except urllib.error.HTTPError as exc:
        raise RuntimeError(f"openbao_http_{exc.code}") from exc
    except Exception as exc:  # network error; do not echo URL with token hints
        raise RuntimeError(f"openbao_unreachable:{type(exc).__name__}") from exc
    data = body.get("data") or {}
    inner = data.get("data")
    return inner if isinstance(inner, dict) else data


def openbao_put_kv(path: str, doc: dict[str, Any], *, mount: str = "homolog", timeout: int = 15) -> dict[str, Any]:
    import urllib.error
    import urllib.request

    url, token = openbao_config()
    if not (url and token):
        raise RuntimeError("openbao_not_configured")
    clean = str(path or "").strip().strip("/")
    if not clean or ".." in clean:
        raise ValueError("invalid_openbao_path")
    req = urllib.request.Request(
        f"{url}/v1/{mount}/data/{clean}",
        data=json.dumps({"data": doc}).encode("utf-8"),
        headers={
            "X-Vault-Token": token,
            "Content-Type": "application/json",
            "Accept": "application/json",
        },
        method="POST",
    )
    try:
        with urllib.request.urlopen(req, timeout=timeout) as response:
            return json.loads(response.read().decode("utf-8", "ignore") or "{}")
    except urllib.error.HTTPError as exc:
        raise RuntimeError(f"openbao_http_{exc.code}") from exc
