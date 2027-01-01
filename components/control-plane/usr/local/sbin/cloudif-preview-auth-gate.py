#!/usr/bin/env python3
"""CloudIF preview forward-auth gate (P1-E).

Protects H (h*-homologation), P (p*-publication) and branch previews
(w2+ *-preview) with Authentik outpost forward-auth and a per-domain/slot
allowlist (users, e-mails, groups, e-mail domains).  Canonical W1, stable
production hosts (e.g. 1031) and legacy d* hosts are never restricted here.
"""
import hashlib
import json
import os
import re
import sqlite3
import sys
import threading
import time
import urllib.error
import urllib.request
from datetime import datetime, timezone
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer
from pathlib import Path

DOMAIN = os.environ.get("CLOUDIF_DOMAIN", "cloudiff.duckdns.org").strip().lower().strip(".")
OUTPOST_URL = os.environ.get(
    "CLOUDIF_AUTHENTIK_OUTPOST", "http://10.62.91.26:9000/outpost.goauthentik.io/auth/nginx"
)
LISTEN_HOST = os.environ.get("CLOUDIF_PREVIEW_AUTH_LISTEN_HOST", "10.62.91.27")
LISTEN_PORT = int(os.environ.get("CLOUDIF_PREVIEW_AUTH_LISTEN_PORT", "18096"))
ACCESS_DIR = Path(os.environ.get("CLOUDIF_PREVIEW_ACCESS_DIR", "/var/lib/cloudif/preview-access"))
PORTAL_DB = Path(os.environ.get("CLOUDIF_PORTAL_DB", "/var/lib/cloudif/portal/cloudif-portal.db"))

CACHE_ALLOW_TTL = int(os.environ.get("CLOUDIF_PREVIEW_AUTH_CACHE_ALLOW_TTL", "10"))
CACHE_DENY_TTL = int(os.environ.get("CLOUDIF_PREVIEW_AUTH_CACHE_DENY_TTL", "3"))
MEMBERSHIP_TTL = int(os.environ.get("CLOUDIF_PREVIEW_AUTH_MEMBERSHIP_TTL", "30"))
AUDIT_ENABLED = os.environ.get("CLOUDIF_PREVIEW_AUTH_AUDIT", "true").lower() in {"1", "true", "yes", "on"}

ADMIN_USERS = {
    x.strip().lower()
    for x in os.environ.get("CLOUDIF_ADMIN_USERS", "iff1742962").split(",")
    if x.strip()
}
ADMIN_GROUPS = {
    x.strip().lower()
    for x in os.environ.get(
        "CLOUDIF_ADMIN_GROUPS",
        "CloudIF-Tenants-Admin,CloudIF-Professor,Domain Admins,Enterprise Admins,Administrators",
    ).split(",")
    if x.strip()
}

HOST_RE = re.compile(
    r"^(?P<pub>[0-9]+)-(?P<kind>[hpw])(?P<num>[0-9]+)-(?P<label>homologation|publication|preview)\.(?P<domain>[a-z0-9.-]+)$"
)
SUBJECT_RE = re.compile(r"^[^\s\x00]{1,256}$")

CACHE = {}
CACHE_LOCK = threading.Lock()
MEMBERSHIP_CACHE = {}
MEMBERSHIP_LOCK = threading.Lock()
AUDIT_LOCK = threading.Lock()


class NoRedirect(urllib.request.HTTPRedirectHandler):
    def redirect_request(self, req, fp, code, msg, headers, newurl):
        return None


OPENER = urllib.request.build_opener(NoRedirect)


def clean_host(value: str) -> str:
    value = (value or "").strip().lower()
    if "," in value:
        value = value.split(",", 1)[0].strip()
    if ":" in value:
        value = value.split(":", 1)[0].strip()
    return value


def classify_host(host: str):
    host = clean_host(host)
    m = HOST_RE.fullmatch(host)
    if not m or m.group("domain") != DOMAIN:
        return None
    kind = m.group("kind")
    label = m.group("label")
    if kind == "h" and label != "homologation":
        return None
    if kind == "p" and label != "publication":
        return None
    if kind == "w" and label != "preview":
        return None
    pub = int(m.group("pub"))
    num = int(m.group("num"))
    if kind == "h":
        default_enforce = True
    elif kind == "p":
        default_enforce = True
    else:
        default_enforce = num >= 2
    return {
        "host": host,
        "public": pub,
        "kind": kind,
        "num": num,
        "label": label,
        "slot_key": f"{pub}-{kind}{num}",
        "default_enforce": default_enforce,
    }


def read_json(path: Path):
    try:
        raw = path.read_text(encoding="utf-8")
        data = json.loads(raw)
        if isinstance(data, dict):
            return data, raw
    except FileNotFoundError:
        pass
    except Exception:
        pass
    return {}, ""


def as_list(value):
    if value is None:
        return []
    if isinstance(value, str):
        return [value]
    if isinstance(value, (list, tuple, set)):
        return list(value)
    return []


def normalize_subjects(value):
    out = set()
    for item in as_list(value):
        s = str(item).strip().lower()
        if s and SUBJECT_RE.fullmatch(s):
            out.add(s)
    return out


def normalize_domains(value):
    out = set()
    for item in as_list(value):
        d = str(item).strip().lower().lstrip("@").strip(".")
        if d and re.fullmatch(r"[a-z0-9.-]+", d):
            out.add(d)
    return out


def load_global_config():
    data, raw = read_json(ACCESS_DIR / "config.json")
    cfg = {
        "enabled": data.get("enabled", True) is not False,
        "enforce_w1": bool(data.get("enforce_w1", False)),
        "admin_users": normalize_subjects(data.get("admin_users")),
        "admin_groups": normalize_subjects(data.get("admin_groups")),
        "raw": raw,
    }
    return cfg


def merge_rule(dst, src):
    for key in ("users", "emails", "groups"):
        dst[key] |= normalize_subjects(src.get(key))
    dst["domains"] |= normalize_domains(src.get("domains"))
    for key in ("enforce", "enabled"):
        if key in src and isinstance(src.get(key), bool):
            dst[key] = src[key]


def resolve_rule(info, host):
    cfg = load_global_config()
    slot_path = ACCESS_DIR / "slots" / f"{info['slot_key']}.json"
    host_path = ACCESS_DIR / "hosts" / f"{info['host']}.json"
    slot_data, slot_raw = read_json(slot_path)
    host_data, host_raw = read_json(host_path)

    rule = {"users": set(), "emails": set(), "groups": set(), "domains": set()}
    merge_rule(rule, slot_data)
    merge_rule(rule, host_data)

    enforce = info["default_enforce"]
    if info["kind"] == "w" and info["num"] == 1:
        enforce = cfg["enforce_w1"]
    if isinstance(slot_data.get("enforce"), bool):
        enforce = slot_data["enforce"]
    if isinstance(slot_data.get("enabled"), bool):
        enforce = slot_data["enabled"]
    if isinstance(host_data.get("enforce"), bool):
        enforce = host_data["enforce"]
    if isinstance(host_data.get("enabled"), bool):
        enforce = host_data["enabled"]
    if not cfg["enabled"]:
        enforce = False

    rule["enforce"] = enforce
    rule["version"] = hashlib.sha256(
        (cfg["raw"] + "\x00" + slot_raw + "\x00" + host_raw).encode("utf-8", "ignore")
    ).hexdigest()[:16]
    rule["config"] = cfg
    rule["sources"] = {"slot": str(slot_path), "host": str(host_path)}
    return rule


def groups_to_set(groups_header: str):
    raw = groups_header or ""
    for separator in (";", "|"):
        raw = raw.replace(separator, ",")
    return {x.strip().lower() for x in raw.split(",") if x.strip()}


def portal_members(info):
    """Owner, project ACL and preview slot grants from the live portal DB (read-only)."""
    pub = info["public"]
    now = time.time()
    with MEMBERSHIP_LOCK:
        cached = MEMBERSHIP_CACHE.get(pub)
        if cached and cached[0] > now:
            return cached[1], cached[2]
    users, groups = set(), set()
    try:
        if PORTAL_DB.exists():
            con = sqlite3.connect(f"file:{PORTAL_DB}?mode=ro", uri=True, timeout=2)
            try:
                row = con.execute(
                    "select project_slug from project_public_ids where public_number=?", (pub,)
                ).fetchone()
                slug = row[0] if row else None
                if slug:
                    row = con.execute("select owner from projects where slug=?", (slug,)).fetchone()
                    if row and row[0]:
                        users.add(str(row[0]).strip().lower())
                    try:
                        for st, su in con.execute(
                            "select subject_type, subject from project_acl where slug=?", (slug,)
                        ):
                            su = str(su or "").strip().lower()
                            if not su:
                                continue
                            if str(st).lower() == "group":
                                groups.add(su)
                            else:
                                users.add(su)
                    except sqlite3.Error:
                        pass
                    try:
                        for st, su in con.execute(
                            "select subject_type, subject_value from project_permissions where project=?",
                            (slug,),
                        ):
                            su = str(su or "").strip().lower()
                            if not su:
                                continue
                            if str(st).lower() == "group":
                                groups.add(su)
                            else:
                                users.add(su)
                    except sqlite3.Error:
                        pass
                    for table in ("project_publication_permissions", "project_homologators"):
                        try:
                            for (u,) in con.execute(f"select username from {table} where project_slug=?", (slug,)):
                                u = str(u or "").strip().lower()
                                if u:
                                    users.add(u)
                        except sqlite3.Error:
                            pass
                    if info["kind"] == "w":
                        try:
                            for st, su in con.execute(
                                "select subject_type, subject from project_preview_slot_grants where project_slug=? and slot=? and permission in ('read','use','manage')",
                                (slug, info["num"]),
                            ):
                                su = str(su or "").strip().lower()
                                if not su:
                                    continue
                                if str(st).lower() == "group":
                                    groups.add(su)
                                else:
                                    users.add(su)
                        except sqlite3.Error:
                            pass
            finally:
                con.close()
    except Exception:
        pass
    with MEMBERSHIP_LOCK:
        MEMBERSHIP_CACHE[pub] = (now + MEMBERSHIP_TTL, users, groups)
    return users, groups


def authorize(info, rule, username, email, groups):
    cfg = rule["config"]
    admin_users = ADMIN_USERS | cfg.get("admin_users", set())
    admin_groups = ADMIN_GROUPS | cfg.get("admin_groups", set())
    username = (username or "").strip().lower()
    email = (email or "").strip().lower()
    if username and username in admin_users:
        return True, "admin-user"
    if groups & admin_groups:
        return True, "admin-group"
    mem_users, mem_groups = portal_members(info)
    if username in mem_users:
        return True, "project-member-user"
    if groups & mem_groups:
        return True, "project-member-group"
    if username in rule["users"]:
        return True, "allowlist-user"
    if email and email in rule["emails"]:
        return True, "allowlist-email"
    if groups & rule["groups"]:
        return True, "allowlist-group"
    if email and "@" in email:
        dom = email.rsplit("@", 1)[1]
        for d in rule["domains"]:
            if dom == d or dom.endswith("." + d):
                return True, "allowlist-domain"
    return False, "not-in-allowlist"


def audit(event, **fields):
    if not AUDIT_ENABLED:
        return
    try:
        ACCESS_DIR.mkdir(parents=True, exist_ok=True)
        line = {"ts": datetime.now(timezone.utc).isoformat(), "event": event}
        line.update(fields)
        data = (json.dumps(line, ensure_ascii=False) + "\n").encode("utf-8")
        with AUDIT_LOCK:
            with open(ACCESS_DIR / "audit.jsonl", "ab") as fh:
                fh.write(data)
    except Exception:
        pass


def cache_key(cookie, host, version):
    raw = f"{cookie}|{host}|{version}".encode("utf-8", "ignore")
    return hashlib.sha256(raw).hexdigest()


def cache_get(key):
    now = time.time()
    with CACHE_LOCK:
        item = CACHE.get(key)
        if not item:
            return None
        expires, status, headers, body = item
        if expires <= now:
            CACHE.pop(key, None)
            return None
        return status, headers, body


def cache_set(key, ttl, status, headers, body):
    if ttl <= 0:
        return
    with CACHE_LOCK:
        if len(CACHE) > 5000:
            now = time.time()
            for k in [k for k, v in CACHE.items() if v[0] <= now]:
                CACHE.pop(k, None)
        CACHE[key] = (time.time() + ttl, status, dict(headers), body)


class Handler(BaseHTTPRequestHandler):
    server_version = "CloudIFPreviewAuth/1"

    def log_message(self, fmt, *args):
        sys.stderr.write("[%s] %s\n" % (self.log_date_time_string(), fmt % args))

    def send_reply(self, status, body="", headers=None, content_type="text/plain; charset=utf-8"):
        data = body.encode("utf-8")
        self.send_response(status)
        self.send_header("Content-Type", content_type)
        self.send_header("Content-Length", str(len(data)))
        for k, v in (headers or {}).items():
            if v:
                self.send_header(k, v)
        self.end_headers()
        if self.command != "HEAD" and data:
            self.wfile.write(data)

    def do_HEAD(self):
        self.do_GET()

    def do_GET(self):
        path = self.path.split("?", 1)[0]
        if path == "/health":
            body = json.dumps({"ok": True, "service": "cloudif-preview-auth-gate", "port": LISTEN_PORT})
            self.send_reply(200, body, {"Cache-Control": "no-store"}, "application/json")
            return
        if path != "/auth":
            self.send_reply(404, "not found\n")
            return

        host = clean_host(
            self.headers.get("X-Forwarded-Host") or self.headers.get("Host") or ""
        )
        uri = self.headers.get("X-Original-URI") or self.headers.get("X-Forwarded-Uri") or "/"
        original_url = self.headers.get("X-Original-URL") or f"https://{host}{uri}"
        cookie = self.headers.get("Cookie", "")
        info = classify_host(host)

        if not info:
            self.send_reply(204, "", {"X-CloudIF-Preview-Reason": "not-preview-host"})
            return

        rule = resolve_rule(info, host)
        if not rule["enforce"]:
            reason = "toggle-off" if not rule["config"]["enabled"] else "not-enforced"
            self.send_reply(204, "", {"X-CloudIF-Preview-Reason": reason})
            return

        ck = cache_key(cookie, host, rule["version"]) if cookie else ""
        if ck:
            cached = cache_get(ck)
            if cached:
                status, headers, body = cached
                headers = dict(headers)
                headers["X-CloudIF-Preview-Auth-Cache"] = "hit"
                self.send_reply(status, body, headers)
                return

        out_headers = {
            "Host": host,
            "Cookie": cookie,
            "X-Original-URL": original_url,
            "X-Forwarded-Proto": "https",
            "X-Forwarded-Host": host,
            "X-Forwarded-Uri": uri,
            "X-Real-IP": self.client_address[0],
            "X-Forwarded-For": self.headers.get("X-Forwarded-For", self.client_address[0]),
        }
        req = urllib.request.Request(OUTPOST_URL, headers=out_headers, method="GET")
        try:
            resp = OPENER.open(req, timeout=8)
            status = resp.getcode()
            resp_headers = resp.headers
        except urllib.error.HTTPError as exc:
            status = exc.code
            resp_headers = exc.headers
        except Exception as exc:
            audit("decision", host=host, slot=info["slot_key"], result="error", reason=f"authentik-error:{type(exc).__name__}")
            self.send_reply(
                503,
                "CloudIF preview auth: Authentik indispon\u00edvel.\n",
                {"X-CloudIF-Preview-Reason": "authentik-error", "Cache-Control": "no-store"},
            )
            return

        set_cookie = resp_headers.get("Set-Cookie", "")
        if status in (401, 403) or 300 <= status < 400:
            audit("decision", host=host, slot=info["slot_key"], result="auth-required", reason="auth-required")
            self.send_reply(
                401,
                "login required\n",
                {
                    "Set-Cookie": set_cookie,
                    "X-CloudIF-Preview-Reason": "auth-required",
                    "X-CloudIF-Preview-Auth-Cache": "miss",
                },
            )
            return
        if not (200 <= status < 300):
            audit("decision", host=host, slot=info["slot_key"], result="error", reason=f"outpost-status-{status}")
            self.send_reply(
                503,
                f"CloudIF preview auth: status inesperado do Authentik ({status}).\n",
                {"X-CloudIF-Preview-Reason": "authentik-unexpected-status", "Cache-Control": "no-store"},
            )
            return

        username = (resp_headers.get("X-authentik-username") or "").strip().lower()
        email = (resp_headers.get("X-authentik-email") or "").strip().lower()
        groups_header = resp_headers.get("X-authentik-groups") or ""
        groups = groups_to_set(groups_header)
        allowed, reason = authorize(info, rule, username, email, groups)
        audit(
            "decision",
            host=host,
            slot=info["slot_key"],
            kind=info["kind"],
            result="allow" if allowed else "deny",
            reason=reason,
            username=username,
            email=email,
        )

        if not allowed:
            headers = {
                "Set-Cookie": set_cookie,
                "X-CloudIF-Preview-Reason": reason,
                "X-CloudIF-Preview-Auth-Cache": "miss",
                "Cache-Control": "no-store",
            }
            body = f"CloudIF: acesso deste preview exige autoriza\u00e7\u00e3o (usu\u00e1rio '{username}', motivo '{reason}').\n"
            if ck:
                cache_set(ck, CACHE_DENY_TTL, 403, headers, body)
            self.send_reply(403, body, headers)
            return

        headers = {
            "Set-Cookie": set_cookie,
            "X-CloudIF-Preview-Reason": reason,
            "X-CloudIF-Preview-Auth-Cache": "miss",
            "Cache-Control": "no-store",
        }
        if ck:
            cache_set(ck, CACHE_ALLOW_TTL, 204, headers, "")
        self.send_reply(204, "", headers)


def main():
    print(f"CloudIF Preview Auth Gate ouvindo em {LISTEN_HOST}:{LISTEN_PORT}", flush=True)
    print(f"DOMAIN={DOMAIN}", flush=True)
    print(f"OUTPOST={OUTPOST_URL}", flush=True)
    print(f"ACCESS_DIR={ACCESS_DIR}", flush=True)
    print(f"PORTAL_DB={PORTAL_DB}", flush=True)
    print(f"ADMIN_USERS={sorted(ADMIN_USERS)}", flush=True)
    print(f"ADMIN_GROUPS={sorted(ADMIN_GROUPS)}", flush=True)
    server = ThreadingHTTPServer((LISTEN_HOST, LISTEN_PORT), Handler)
    server.serve_forever()


if __name__ == "__main__":
    main()
