"""P2 — ACL ação×recurso, 2FA para ações sensíveis, API keys escopadas.

Mantém a ACL própria do CloudIFF (não migra para better-auth). Combina:
  * papéis por projeto já existentes (projects.owner / project_permissions / project_acl);
  * grants explícitos ``acl_grants`` (subject × resource_type/resource_id × actions);
  * exigência de 2FA (evidência ``amr`` da sessão: totp/webauthn/mfa) em ações sensíveis;
  * API keys com escopo de ações + projeto + atestado de 2FA, guardando só sha256 do segredo.

Toda decisão (allow/deny) é auditada em ``acl_audit`` sem segredos.
"""
from __future__ import annotations

import hashlib
import hmac
import json
import os
import secrets
import sqlite3
from typing import Any, Iterable

from .common import now_utc, transaction
from .schema import ensure_schema

# ---------------------------------------------------------------------------
# Catálogo ação×recurso
# ---------------------------------------------------------------------------
ACTIONS: tuple[str, ...] = (
    "project.read", "project.write", "project.manage", "project.delete",
    "service.read", "service.write", "service.deploy",
    "environment.read", "environment.write",
    "deployment.read", "deployment.create", "deployment.cancel",
    "version.read", "version.promote", "version.rollback",
    "env.read", "env.write", "env.secret_ref.write",
    "backup.read", "backup.create", "backup.restore", "backup.manage",
    "domain.read", "domain.manage",
    "logs.read", "monitoring.read",
    "schedule.read", "schedule.manage", "schedule.host",
    "apikey.read", "apikey.create", "apikey.revoke", "apikey.manage",
    "acl.read", "acl.manage",
    "api.read", "api.write",
)

RESOURCES: tuple[str, ...] = (
    "project", "service", "environment", "deployment", "version", "env",
    "backup", "domain", "logs", "monitoring", "schedule", "apikey", "acl", "api",
)

READ_ACTIONS = frozenset(a for a in ACTIONS if a.endswith(".read")) | {"api.read"}

SENSITIVE_ACTIONS = frozenset({
    "version.promote", "version.rollback", "backup.restore", "apikey.create",
    "apikey.revoke", "apikey.manage", "acl.manage", "schedule.host", "project.delete",
})

ROLE_ACTIONS: dict[str, frozenset[str]] = {
    "viewer": frozenset(READ_ACTIONS),
    "member": frozenset(READ_ACTIONS | {
        "service.deploy", "deployment.create", "deployment.cancel",
    }),
    "developer": frozenset(READ_ACTIONS | {
        "service.deploy", "service.write", "deployment.create", "deployment.cancel",
        "project.write", "environment.write", "env.read", "env.write",
        "domain.read",
    }),
    "editor": frozenset(READ_ACTIONS | {
        "service.deploy", "service.write", "deployment.create", "deployment.cancel",
        "project.write", "environment.write", "env.read", "env.write",
        "domain.read", "schedule.read", "schedule.manage",
    }),
    "maintainer": frozenset(READ_ACTIONS | {
        "service.deploy", "service.write", "deployment.create", "deployment.cancel",
        "project.write", "project.manage", "environment.write", "env.read", "env.write",
        "env.secret_ref.write", "version.promote", "version.rollback",
        "backup.create", "backup.restore", "backup.manage", "domain.manage",
        "schedule.manage", "api.write",
    }),
    "admin": frozenset(ACTIONS) - {"project.delete", "schedule.host", "acl.manage"},
    "administrator": frozenset(ACTIONS) - {"project.delete", "schedule.host", "acl.manage"},
    "owner": frozenset(ACTIONS),
}
ROLE_ALIASES = {"read": "viewer", "write": "editor", "manager": "maintainer"}
ROLE_RANK = {"viewer": 10, "member": 40, "developer": 60, "editor": 65,
             "maintainer": 80, "admin": 90, "administrator": 90, "owner": 100}

ADMIN_GROUPS = {
    x.strip().lower()
    for x in os.environ.get("CLOUDIF_ADMIN_GROUPS", "cloudif-tenants-admin,cloudif-admin")
    .replace("|", ",").split(",")
    if x.strip()
}

MFA_AMR_VALUES = {"mfa", "totp", "otp", "webauthn", "passkey", "hwk", "2fa"}


class AclError(Exception):
    def __init__(self, code: str, message: str, status: int = 403):
        super().__init__(message)
        self.code = code
        self.message = message
        self.status = status

    def as_dict(self) -> dict[str, Any]:
        return {"ok": False, "code": self.code, "message": self.message, "status": self.status}


def normalize_role(role: Any) -> str:
    value = str(role or "").strip().lower()
    value = ROLE_ALIASES.get(value, value)
    return value if value in ROLE_RANK else ""


def _groups_of(subject: Any) -> set[str]:
    raw = subject.get("groups") if isinstance(subject, dict) else None
    if isinstance(raw, (list, tuple, set)):
        values = raw
    else:
        values = str(raw or "").replace("|", ",").split(",")
    return {str(v).strip().lower() for v in values if str(v).strip()}


def _identities(subject: Any) -> set[str]:
    if isinstance(subject, str):
        values = {subject}
    elif isinstance(subject, dict):
        values = {str(subject.get(k) or "") for k in ("username", "email", "name")}
    else:
        values = set()
    return {v.strip().lower() for v in values if v and v.strip()}


def is_global_admin(subject: Any) -> bool:
    if isinstance(subject, dict) and subject.get("admin"):
        return True
    return bool(_groups_of(subject) & ADMIN_GROUPS)


def _project_role(con: sqlite3.Connection, subject: Any, slug: str) -> str:
    ids = _identities(subject)
    groups = _groups_of(subject)
    best = ""
    try:
        row = con.execute("SELECT owner FROM projects WHERE slug=?", (slug,)).fetchone()
        if row and str(row[0] or "").strip().lower() in ids:
            best = "owner"
    except sqlite3.Error:
        pass
    try:
        rows = con.execute(
            "SELECT subject_type,subject_value,role FROM project_permissions WHERE project=?",
            (slug,),
        ).fetchall()
        for stype, value, role in rows:
            subject_value = str(value or "").strip().lower()
            if (stype == "user" and subject_value in ids) or (
                stype == "group" and subject_value in groups
            ):
                if ROLE_RANK.get(normalize_role(role), 0) > ROLE_RANK.get(best, 0):
                    best = normalize_role(role)
    except sqlite3.Error:
        pass
    try:
        rows = con.execute("SELECT subject_type,subject,role FROM project_acl WHERE slug=?", (slug,)).fetchall()
        for stype, value, role in rows:
            subject_value = str(value or "").strip().lower()
            if (stype == "user" and subject_value in ids) or (
                stype == "group" and subject_value in groups
            ):
                if ROLE_RANK.get(normalize_role(role or "viewer"), 0) > ROLE_RANK.get(best, 0):
                    best = normalize_role(role or "viewer")
    except sqlite3.Error:
        pass
    return best


def _scope_match(scope: str, action: str) -> bool:
    scope = str(scope or "").strip().lower()
    if not scope:
        return False
    if scope in ("*", "*:*"):
        return True
    if scope == action:
        return True
    if scope.endswith(".*"):
        return action.startswith(scope[:-1])
    return False


def _grant_allows(
    con: sqlite3.Connection,
    subject: Any,
    action: str,
    resource_type: str,
    resource_id: str,
    project_slug: str,
) -> bool:
    ids = _identities(subject)
    groups = _groups_of(subject)
    try:
        rows = con.execute(
            "SELECT subject_type,subject,resource_type,resource_id,actions_json FROM acl_grants"
        ).fetchall()
    except sqlite3.Error:
        return False
    for row in rows:
        stype = str(row["subject_type"])
        value = str(row["subject"] or "").strip().lower()
        if stype == "user" and value in ids:
            pass
        elif stype == "group" and value in groups:
            pass
        else:
            continue
        rtype = str(row["resource_type"])
        if rtype not in ("*", resource_type):
            continue
        rid = str(row["resource_id"] or "*")
        if rid not in ("*", resource_id, project_slug):
            continue
        try:
            actions = json.loads(row["actions_json"] or "[]")
        except Exception:
            actions = []
        if any(_scope_match(scope, action) for scope in actions):
            return True
    return False


def two_factor_satisfied(
    con: sqlite3.Connection,
    actor: str,
    amr: Iterable[str] | None = None,
) -> bool:
    values = {str(v).strip().lower() for v in (amr or [])}
    if values & MFA_AMR_VALUES:
        return True
    return False


def _audit(
    con: sqlite3.Connection,
    subject: str,
    action: str,
    resource_type: str,
    resource_id: str,
    allowed: bool,
    reason: str,
    detail: dict[str, Any] | None = None,
) -> None:
    con.execute(
        "INSERT INTO acl_audit(ts,subject,action,resource_type,resource_id,allowed,reason,detail_json) "
        "VALUES(?,?,?,?,?,?,?,?)",
        (now_utc(), str(subject)[:160], action, resource_type, str(resource_id)[:200],
         1 if allowed else 0, reason, json.dumps(detail or {}, ensure_ascii=False)[:4000]),
    )


def authorize(
    con: sqlite3.Connection,
    subject: Any,
    action: str,
    resource_type: str,
    resource_id: str = "*",
    *,
    project_slug: str = "",
    amr: Iterable[str] | None = None,
    record: bool = True,
) -> dict[str, Any]:
    """Return an allow/deny decision dict; records the decision in acl_audit."""
    ensure_schema(con)
    action = str(action or "").strip().lower()
    resource_type = str(resource_type or "").strip().lower()
    subject_label = (
        str(subject.get("username") or subject.get("name") or "api_key")
        if isinstance(subject, dict) else str(subject or "")
    )

    def decide(allowed: bool, reason: str, detail: dict[str, Any] | None = None) -> dict[str, Any]:
        if record:
            with transaction(con):
                _audit(con, subject_label, action, resource_type, resource_id, allowed, reason, detail)
        return {
            "ok": True,
            "allowed": allowed,
            "action": action,
            "resource_type": resource_type,
            "resource_id": resource_id,
            "project_slug": project_slug,
            "subject": subject_label,
            "reason": reason,
            **(detail or {}),
        }

    if action not in ACTIONS:
        return decide(False, "unknown_action", {"known": False})
    if resource_type not in RESOURCES and resource_type != "*":
        return decide(False, "unknown_resource_type")

    if isinstance(subject, dict) and subject.get("api_key"):
        key = subject["api_key"]
        decision = _api_key_decision(key, action, project_slug or resource_id)
        return decide(decision["allowed"], decision["reason"], decision.get("detail"))

    if is_global_admin(subject):
        if action in SENSITIVE_ACTIONS and not two_factor_satisfied(con, subject_label, amr):
            return decide(False, "two_factor_required", {"role": "owner"})
        return decide(True, "global_admin", {"role": "owner"})

    role = ""
    if project_slug:
        role = _project_role(con, subject, project_slug)
    elif resource_type == "project":
        role = _project_role(con, subject, resource_id)

    if role and action in ROLE_ACTIONS.get(role, frozenset()):
        if action in SENSITIVE_ACTIONS and not two_factor_satisfied(con, subject_label, amr):
            return decide(False, "two_factor_required", {"role": role})
        return decide(True, "role", {"role": role})

    if _grant_allows(con, subject, action, resource_type, resource_id, project_slug):
        if action in SENSITIVE_ACTIONS and not two_factor_satisfied(con, subject_label, amr):
            return decide(False, "two_factor_required", {"role": role})
        return decide(True, "acl_grant", {"role": role})

    reason = "role_insufficient" if role else "no_role"
    return decide(False, reason, {"role": role})


def require(
    con: sqlite3.Connection,
    subject: Any,
    action: str,
    resource_type: str,
    resource_id: str = "*",
    *,
    project_slug: str = "",
    amr: Iterable[str] | None = None,
) -> dict[str, Any]:
    decision = authorize(con, subject, action, resource_type, resource_id,
                         project_slug=project_slug, amr=amr)
    if not decision["allowed"]:
        code = decision["reason"] if decision["reason"] in {
            "two_factor_required", "unknown_action", "unknown_resource_type",
        } else "forbidden"
        raise AclError(code, f"Ação {action} em {resource_type}:{resource_id} negada ({decision['reason']}).", 403)
    return decision


# ---------------------------------------------------------------------------
# Grants management
# ---------------------------------------------------------------------------

def grant(
    con: sqlite3.Connection,
    *,
    subject_type: str,
    subject: str,
    resource_type: str,
    resource_id: str = "*",
    actions: Iterable[str],
    role: str = "",
    created_by: str = "",
) -> dict[str, Any]:
    ensure_schema(con)
    if subject_type not in ("user", "group", "api_key"):
        raise AclError("invalid_subject_type", "subject_type deve ser user|group|api_key", 400)
    if resource_type not in RESOURCES and resource_type != "*":
        raise AclError("invalid_resource_type", f"resource_type inválido: {resource_type}", 400)
    action_list = sorted({str(a).strip().lower() for a in actions if str(a).strip()})
    for action in action_list:
        if action not in ACTIONS and not action.endswith(".*") and action != "*":
            raise AclError("invalid_action", f"action inválida: {action}", 400)
    with transaction(con):
        con.execute(
            "INSERT INTO acl_grants(subject_type,subject,resource_type,resource_id,actions_json,"
            "role,created_by,created_at) VALUES(?,?,?,?,?,?,?,?) "
            "ON CONFLICT(subject_type,subject,resource_type,resource_id) DO UPDATE SET "
            "actions_json=excluded.actions_json, role=excluded.role, created_by=excluded.created_by",
            (subject_type, subject, resource_type, resource_id or "*",
             json.dumps(action_list), role or "", created_by, now_utc()),
        )
    return {"ok": True, "subject_type": subject_type, "subject": subject,
            "resource_type": resource_type, "resource_id": resource_id or "*",
            "actions": action_list}


def revoke_grant(con: sqlite3.Connection, *, subject_type: str, subject: str,
                 resource_type: str, resource_id: str = "*") -> dict[str, Any]:
    with transaction(con):
        cur = con.execute(
            "DELETE FROM acl_grants WHERE subject_type=? AND subject=? AND resource_type=? AND resource_id=?",
            (subject_type, subject, resource_type, resource_id or "*"),
        )
    return {"ok": True, "deleted": cur.rowcount}


# ---------------------------------------------------------------------------
# API keys (scoped, hashed, 2FA-attested for sensitive actions)
# ---------------------------------------------------------------------------

def create_api_key(
    con: sqlite3.Connection,
    *,
    name: str,
    owner: str,
    scopes: Iterable[str],
    project_scope: str = "*",
    expires_at: str | None = None,
    two_factor_attested: bool = False,
    actor: str = "",
) -> dict[str, Any]:
    ensure_schema(con)
    scope_list = sorted({str(s).strip().lower() for s in scopes if str(s).strip()})
    if not scope_list:
        raise AclError("invalid_scopes", "informe ao menos um escopo (ex.: project.read, version.rollback)", 400)
    for scope in scope_list:
        if scope not in ("*", "*:*") and not scope.endswith(".*") and scope not in ACTIONS:
            raise AclError("invalid_scope", f"escopo inválido: {scope}", 400)
    if project_scope != "*":
        project_scope = str(project_scope).strip()
    key_id = secrets.token_hex(6)
    secret = f"ciff_pk_{key_id}_{secrets.token_hex(24)}"
    key_hash = hashlib.sha256(secret.encode("utf-8")).hexdigest()
    with transaction(con):
        con.execute(
            "INSERT INTO api_keys(key_id,name,owner,scopes_json,project_scope,key_hash,"
            "two_factor_attested,created_at,expires_at) VALUES(?,?,?,?,?,?,?,?,?)",
            (key_id, name, owner, json.dumps(scope_list), project_scope, key_hash,
             1 if two_factor_attested else 0, now_utc(), expires_at),
        )
        _audit(con, actor or owner, "apikey.create", "apikey", key_id, True, "created",
               {"name": name, "scopes": scope_list, "project_scope": project_scope,
                "two_factor_attested": bool(two_factor_attested)})
    return {
        "ok": True,
        "key_id": key_id,
        "name": name,
        "owner": owner,
        "scopes": scope_list,
        "project_scope": project_scope,
        "two_factor_attested": bool(two_factor_attested),
        "secret": secret,  # shown once, never stored in clear
        "warning": "guarde o secret agora; só o sha256 fica no banco",
    }


def _parse_key(secret: str) -> tuple[str, str] | None:
    text = str(secret or "").strip()
    if not text.startswith("ciff_pk_"):
        return None
    parts = text.split("_", 3)
    if len(parts) != 4:
        return None
    return parts[2], text


def verify_api_key(con: sqlite3.Connection, secret: str) -> dict[str, Any] | None:
    parsed = _parse_key(secret)
    if not parsed:
        return None
    key_id, full = parsed
    row = con.execute("SELECT * FROM api_keys WHERE key_id=?", (key_id,)).fetchone()
    if not row:
        return None
    expected = str(row["key_hash"])
    provided = hashlib.sha256(full.encode("utf-8")).hexdigest()
    if not hmac.compare_digest(expected, provided):
        return None
    if row["revoked_at"]:
        raise AclError("api_key_revoked", "API key revogada.", 401)
    if row["expires_at"]:
        from .common import parse_utc

        try:
            if parse_utc(row["expires_at"]) <= parse_utc(now_utc()):
                raise AclError("api_key_expired", "API key expirada.", 401)
        except ValueError:
            raise AclError("api_key_expired", "API key expirada.", 401)
    with transaction(con):
        con.execute("UPDATE api_keys SET last_used_at=? WHERE key_id=?", (now_utc(), key_id))
    item = dict(row)
    item["scopes"] = json.loads(item.get("scopes_json") or "[]")
    item.pop("key_hash", None)
    return item


def _api_key_decision(key: dict[str, Any], action: str, project_slug: str) -> dict[str, Any]:
    scopes = key.get("scopes") or []
    project_scope = str(key.get("project_scope") or "*")
    detail = {"key_id": key.get("key_id"), "scopes": scopes, "project_scope": project_scope}
    if project_scope not in ("*", "", project_slug or "*"):
        return {"allowed": False, "reason": "api_key_project_scope", "detail": detail}
    if not any(_scope_match(scope, action) for scope in scopes):
        return {"allowed": False, "reason": "api_key_scope", "detail": detail}
    if action in SENSITIVE_ACTIONS and not int(key.get("two_factor_attested") or 0):
        return {"allowed": False, "reason": "api_key_2fa_not_attested", "detail": detail}
    return {"allowed": True, "reason": "api_key", "detail": detail}


def authorize_api_key(
    con: sqlite3.Connection,
    secret: str,
    action: str,
    resource_type: str,
    resource_id: str = "*",
    *,
    project_slug: str = "",
) -> dict[str, Any]:
    try:
        key = verify_api_key(con, secret)
    except AclError as exc:
        with transaction(con):
            _audit(con, "api_key", action, resource_type, resource_id, False, exc.code)
        return {"ok": True, "allowed": False, "reason": exc.code, "action": action}
    if not key:
        with transaction(con):
            _audit(con, "api_key", action, resource_type, resource_id, False, "api_key_invalid")
        return {"ok": True, "allowed": False, "reason": "api_key_invalid", "action": action}
    return authorize(con, {"api_key": key, "username": f"api_key:{key['key_id']}"},
                     action, resource_type, resource_id, project_slug=project_slug, record=True)


def revoke_api_key(con: sqlite3.Connection, key_id: str, actor: str = "") -> dict[str, Any]:
    with transaction(con):
        cur = con.execute(
            "UPDATE api_keys SET revoked_at=?, revoked_by=? WHERE key_id=? AND revoked_at IS NULL",
            (now_utc(), actor, key_id),
        )
        _audit(con, actor or "system", "apikey.revoke", "apikey", key_id, cur.rowcount > 0, "revoked")
    return {"ok": True, "key_id": key_id, "revoked": cur.rowcount > 0}


def list_api_keys(con: sqlite3.Connection) -> list[dict[str, Any]]:
    rows = con.execute(
        "SELECT key_id,name,owner,scopes_json,project_scope,two_factor_attested,created_at,"
        "expires_at,last_used_at,revoked_at FROM api_keys ORDER BY id DESC"
    ).fetchall()
    out = []
    for row in rows:
        item = dict(row)
        item["scopes"] = json.loads(item.pop("scopes_json") or "[]")
        out.append(item)
    return out


def set_user_security(
    con: sqlite3.Connection,
    username: str,
    *,
    totp_enrolled: bool = False,
    webauthn_count: int = 0,
    require_2fa: bool = True,
) -> dict[str, Any]:
    ensure_schema(con)
    with transaction(con):
        con.execute(
            "INSERT INTO user_security(username,totp_enrolled,webauthn_count,require_2fa,updated_at) "
            "VALUES(?,?,?,?,?) ON CONFLICT(username) DO UPDATE SET totp_enrolled=excluded.totp_enrolled,"
            "webauthn_count=excluded.webauthn_count, require_2fa=excluded.require_2fa, updated_at=excluded.updated_at",
            (str(username).strip().lower(), 1 if totp_enrolled else 0, int(webauthn_count),
             1 if require_2fa else 0, now_utc()),
        )
    return {"ok": True, "username": username, "totp_enrolled": bool(totp_enrolled),
            "webauthn_count": int(webauthn_count), "require_2fa": bool(require_2fa)}


def audit_tail(con: sqlite3.Connection, limit: int = 50) -> list[dict[str, Any]]:
    rows = con.execute(
        "SELECT ts,subject,action,resource_type,resource_id,allowed,reason,detail_json "
        "FROM acl_audit ORDER BY id DESC LIMIT ?", (int(limit),)
    ).fetchall()
    out = []
    for row in rows:
        item = dict(row)
        try:
            item["detail"] = json.loads(item.pop("detail_json") or "{}")
        except Exception:
            item["detail"] = {}
        out.append(item)
    return out
