#!/usr/bin/env python3
"""Lifecycle of the CloudIFF-<Projeto>-MCP groups in Authentik.

This is the single boundary used by the tenant/project create and delete
flows.  It talks to Authentik through the same mechanism already used by
``cloudif-komodo-authz-sync.py``: ``docker exec authentik-server-1 ak shell``.

The deploy path must never break because Authentik is unavailable, so every
public function returns a JSON-serialisable dict and never raises.  Failures
are reported as ``{"ok": false, "warning": ...}`` and the caller only logs
them.
"""
from __future__ import annotations

import argparse
import base64
import json
import os
import re
import subprocess
import sys

AUTHENTIK_CONTAINER = os.environ.get("CLOUDIF_AUTHENTIK_CONTAINER", "authentik-server-1")
DEFAULT_TIMEOUT = int(os.environ.get("CLOUDIF_MCP_GROUP_TIMEOUT", "25"))
GROUP_PREFIX = "CloudIFF-"
GROUP_SUFFIX = "-MCP"
PROTECTED_GROUPS = frozenset({"CloudIFF-Admin-MCP"})
GROUP_NAME_RE = re.compile(r"^CloudIFF-[A-Za-z0-9]+-MCP$")
TENANT_RE = re.compile(r"^[a-z0-9][a-z0-9._-]{0,62}$")
MATRICULA_RE = re.compile(r"^iff\d+[-_]", re.IGNORECASE)

# Tenant slug -> project token already used by the provisioned groups.
# The name is derived from the tenant (the same field that names
# /srv/cloudif/tenants/<nome>); this table only keeps the human spelling that
# the existing groups use (e.g. agendaunica -> AgendaUnica).  Unknown tenants
# fall back to a deterministic PascalCase conversion of the slug.
PROJECT_TOKENS = {
    "akadmin": "Akadmin",
    "iff1742962-agendaunica": "AgendaUnica",
    "iff1742962-cadales": "Cadales",
    "iff1742962-cpuhub": "Cpuhub",
    "iff1742962-laboratoriodehardware": "LaboratorioDeHardware",
    "iff1742962-paperclip": "Paperclip",
    "iff1860746-silvipro": "Silvipro",
    "iff3546365-msha": "Msha",
}
ALIAS_FILE = os.environ.get("CLOUDIF_MCP_GROUP_ALIASES", "/etc/cloudif/mcp-group-tokens.json")


def _load_aliases():
    data = dict(PROJECT_TOKENS)
    try:
        with open(ALIAS_FILE, encoding="utf-8") as fh:
            extra = json.load(fh)
        if isinstance(extra, dict):
            for tenant, token in extra.items():
                if isinstance(tenant, str) and isinstance(token, str) and token:
                    data[tenant.strip().lower()] = token.strip()
    except FileNotFoundError:
        pass
    except Exception:
        pass
    return data


def _token_from_slug(tenant):
    value = MATRICULA_RE.sub("", tenant)
    parts = [p for p in re.split(r"[^A-Za-z0-9]+", value) if p]
    return "".join(p[:1].upper() + p[1:].lower() for p in parts)


def project_token(tenant):
    """Project token derived from the tenant slug (never invented)."""
    tenant = str(tenant or "").strip().lower()
    if not tenant:
        return ""
    token = _load_aliases().get(tenant) or _token_from_slug(tenant)
    return re.sub(r"[^A-Za-z0-9]", "", token or "")


def group_name(tenant):
    token = project_token(tenant)
    if not token:
        return ""
    return GROUP_PREFIX + token + GROUP_SUFFIX


def _docker_prefix():
    if hasattr(os, "geteuid") and os.geteuid() != 0:
        return ["sudo", "-n", "docker"]
    return ["docker"]


def _ak_shell(code, marker, timeout=DEFAULT_TIMEOUT):
    encoded = base64.b64encode(code.encode("utf-8")).decode("ascii")
    bootstrap = "import base64;exec(base64.b64decode('%s'))" % encoded
    cmd = _docker_prefix() + [
        "exec", AUTHENTIK_CONTAINER, "ak", "shell", "-c", bootstrap,
    ]
    proc = subprocess.run(
        cmd,
        text=True,
        stdout=subprocess.PIPE,
        stderr=subprocess.PIPE,
        timeout=timeout,
    )
    for line in reversed((proc.stdout or "").splitlines()):
        if line.startswith(marker + "="):
            return json.loads(line.split("=", 1)[1])
    detail = (proc.stderr or proc.stdout or "").strip().splitlines()
    raise RuntimeError(
        "authentik_shell_failed: rc=%s %s" % (proc.returncode, (detail[-1] if detail else "")[:300])
    )


def _ensure_code(name, owner, email):
    return """
import json
from authentik.core.models import Group, User

name = %s
owner = %s
email = %s
result = {"ok": True, "group": name, "created": False, "linked": False, "member": ""}
group, created = Group.objects.get_or_create(name=name)
result["created"] = bool(created)
if owner:
    user = User.objects.filter(username__iexact=owner).first()
    if user is None and email:
        user = User.objects.filter(email__iexact=email).first()
    if user is None:
        result["ok"] = False
        result["warning"] = "owner_not_found"
    else:
        already = group.users.filter(pk=user.pk).exists()
        if not already:
            group.users.add(user)
        result["linked"] = not already
        result["member"] = user.username
print("CLOUDIF_MCP_GROUP=" + json.dumps(result, separators=(",", ":")))
""" % (json.dumps(name), json.dumps(owner or ""), json.dumps(email or ""))


def _release_code(name, delete):
    return """
import json
from authentik.core.models import Group

name = %s
delete_group = %s
result = {"ok": True, "group": name, "removed_members": 0, "deleted": False}
group = Group.objects.filter(name=name).first()
if group is None:
    result["missing"] = True
else:
    members = list(group.users.values_list("username", flat=True))
    result["removed_members"] = len(members)
    result["members"] = members
    group.users.clear()
    if delete_group:
        group.delete()
        result["deleted"] = True
print("CLOUDIF_MCP_GROUP=" + json.dumps(result, separators=(",", ":")))
""" % (json.dumps(name), "True" if delete else "False")


def _unlink_code(name, username):
    return """
import json
from authentik.core.models import Group, User

name = %s
username = %s
result = {"ok": True, "group": name, "unlinked": False, "member": "",
          "missing_group": False, "missing_user": False}
group = Group.objects.filter(name=name).first()
if group is None:
    result["missing_group"] = True
else:
    user = User.objects.filter(username__iexact=username).first()
    if user is None:
        result["missing_user"] = True
    else:
        result["member"] = user.username
        already = group.users.filter(pk=user.pk).exists()
        if already:
            group.users.remove(user)
        result["unlinked"] = bool(already)
print("CLOUDIF_MCP_GROUP=" + json.dumps(result, separators=(",", ":")))
""" % (json.dumps(name), json.dumps(username))


def _status_code(name):
    return """
import json
from authentik.core.models import Group

group = Group.objects.filter(name=%s).first()
if group is None:
    print("CLOUDIF_MCP_GROUP=" + json.dumps({"ok": True, "group": %s, "exists": False, "members": []}))
else:
    members = sorted(group.users.values_list("username", flat=True))
    print("CLOUDIF_MCP_GROUP=" + json.dumps({"ok": True, "group": %s, "exists": True, "members": members}))
""" % (json.dumps(name), json.dumps(name), json.dumps(name))


def _guard(name):
    if not name or not GROUP_NAME_RE.match(name):
        return {"ok": False, "skipped": True, "reason": "invalid_group_name", "group": name}
    if name in PROTECTED_GROUPS:
        return {"ok": False, "skipped": True, "reason": "protected_group", "group": name}
    return None


def ensure_project_group(tenant, owner="", email="", dry_run=False):
    """Ensure CloudIFF-<Projeto>-MCP exists and link the project owner."""
    owner = str(owner or "").strip()
    if owner.lower() in ("unknown", "system", "root", "-"):
        owner = ""
    name = group_name(tenant)
    blocked = _guard(name)
    if blocked:
        return blocked
    if dry_run:
        return {"ok": True, "dry_run": True, "action": "ensure", "group": name,
                "tenant": tenant, "owner": owner}
    try:
        result = _ak_shell(_ensure_code(name, owner, email), "CLOUDIF_MCP_GROUP")
        result.update({"action": "ensure", "tenant": tenant, "owner": owner})
        return result
    except subprocess.TimeoutExpired:
        return {"ok": False, "action": "ensure", "group": name, "tenant": tenant,
                "warning": "authentik_timeout"}
    except Exception as exc:  # noqa: BLE001 - deploy path must survive
        return {"ok": False, "action": "ensure", "group": name, "tenant": tenant,
                "warning": "%s: %s" % (type(exc).__name__, str(exc)[:300])}


def release_project_group(tenant, delete=False, dry_run=False):
    """Unlink every user from the group and optionally delete the group."""
    name = group_name(tenant)
    blocked = _guard(name)
    if blocked:
        return blocked
    if dry_run:
        return {"ok": True, "dry_run": True, "action": "release", "group": name,
                "tenant": tenant, "delete": bool(delete)}
    try:
        result = _ak_shell(_release_code(name, delete), "CLOUDIF_MCP_GROUP")
        result.update({"action": "release", "tenant": tenant, "delete": bool(delete)})
        return result
    except subprocess.TimeoutExpired:
        return {"ok": False, "action": "release", "group": name, "tenant": tenant,
                "warning": "authentik_timeout"}
    except Exception as exc:  # noqa: BLE001 - deploy path must survive
        return {"ok": False, "action": "release", "group": name, "tenant": tenant,
                "warning": "%s: %s" % (type(exc).__name__, str(exc)[:300])}


def unlink_project_member(tenant, username, dry_run=False):
    """Remove only ``username`` from CloudIFF-<Projeto>-MCP (never the admin group).

    A missing group or user means the desired state already holds, so the call
    still reports ``ok``; repeated calls are safe.
    """
    username = str(username or "").strip()
    name = group_name(tenant)
    blocked = _guard(name)
    if blocked:
        return blocked
    if not username or username.lower() in ("unknown", "system", "root", "-"):
        return {"ok": False, "skipped": True, "reason": "invalid_username",
                "group": name, "tenant": tenant}
    if dry_run:
        return {"ok": True, "dry_run": True, "action": "unlink", "group": name,
                "tenant": tenant, "username": username}
    try:
        result = _ak_shell(_unlink_code(name, username), "CLOUDIF_MCP_GROUP")
        result.update({"action": "unlink", "tenant": tenant, "username": username})
        return result
    except subprocess.TimeoutExpired:
        return {"ok": False, "action": "unlink", "group": name, "tenant": tenant,
                "username": username, "warning": "authentik_timeout"}
    except Exception as exc:  # noqa: BLE001 - ACL operation must survive
        return {"ok": False, "action": "unlink", "group": name, "tenant": tenant,
                "username": username,
                "warning": "%s: %s" % (type(exc).__name__, str(exc)[:300])}


def group_status(tenant):
    """Read-only status used by tests and diagnostics."""
    name = group_name(tenant)
    blocked = _guard(name)
    if blocked:
        return blocked
    try:
        result = _ak_shell(_status_code(name), "CLOUDIF_MCP_GROUP")
        result.update({"action": "status", "tenant": tenant})
        return result
    except subprocess.TimeoutExpired:
        return {"ok": False, "action": "status", "group": name, "warning": "authentik_timeout"}
    except Exception as exc:  # noqa: BLE001
        return {"ok": False, "action": "status", "group": name,
                "warning": "%s: %s" % (type(exc).__name__, str(exc)[:300])}


def main(argv=None):
    parser = argparse.ArgumentParser(description=__doc__)
    sub = parser.add_subparsers(dest="command", required=True)

    ensure = sub.add_parser("ensure")
    ensure.add_argument("--tenant", required=True)
    ensure.add_argument("--owner", default="")
    ensure.add_argument("--email", default="")
    ensure.add_argument("--dry-run", action="store_true")
    ensure.add_argument("--strict", action="store_true")

    release = sub.add_parser("release")
    release.add_argument("--tenant", required=True)
    release.add_argument("--delete", action="store_true")
    release.add_argument("--dry-run", action="store_true")
    release.add_argument("--strict", action="store_true")

    unlink = sub.add_parser("unlink")
    unlink.add_argument("--tenant", required=True)
    unlink.add_argument("--username", required=True)
    unlink.add_argument("--dry-run", action="store_true")
    unlink.add_argument("--strict", action="store_true")

    status = sub.add_parser("status")
    status.add_argument("--tenant", required=True)

    args = parser.parse_args(argv)
    if args.command == "ensure":
        result = ensure_project_group(args.tenant, args.owner, args.email, args.dry_run)
    elif args.command == "release":
        result = release_project_group(args.tenant, args.delete, args.dry_run)
    elif args.command == "unlink":
        result = unlink_project_member(args.tenant, args.username, args.dry_run)
    else:
        result = group_status(args.tenant)

    print(json.dumps(result, ensure_ascii=False, sort_keys=True))
    if getattr(args, "strict", False) and not result.get("ok"):
        return 1
    return 0


if __name__ == "__main__":
    raise SystemExit(main())
