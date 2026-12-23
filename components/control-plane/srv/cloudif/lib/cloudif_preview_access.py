#!/usr/bin/env python3
"""Portal API for P1-E preview allowlists (forward-auth gate).

Lê/grava os mesmos arquivos JSON usados pela CLI `cloudif-preview-access` e pelo
`cloudif-preview-auth-gate.py`:

    /var/lib/cloudif/preview-access/config.json          (global: enabled, enforce_w1)
    /var/lib/cloudif/preview-access/hosts/<fqdn>.json    (regra por host)
    /var/lib/cloudif/preview-access/slots/<pub>-<k><n>.json (regra por slot)
    /var/lib/cloudif/preview-access/audit.jsonl         (append-only)

O portal (roda como root) expõe `handle_get`/`handle_post` para a UI da aba
Integrações. Toda escrita valida o alvo contra o número público do projeto,
respeita a ACL de escrita e registra auditoria; nenhum segredo é lido ou exposto.
"""
from __future__ import annotations

import json
import os
import re
import sqlite3
import tempfile
from datetime import datetime, timezone
from pathlib import Path
from typing import Any

ACCESS_DIR = Path(os.environ.get("CLOUDIF_PREVIEW_ACCESS_DIR", "/var/lib/cloudif/preview-access"))
DB = Path(os.environ.get("CLOUDIF_PORTAL_DB", "/var/lib/cloudif/portal/cloudif-portal.db"))
DOMAIN = os.environ.get("CLOUDIF_DOMAIN", "cloudiff.duckdns.org").strip().lower().strip(".")
HOST_RE = re.compile(r"^([0-9]+)-(h[0-9]+-homologation|p[0-9]+-publication|w[0-9]+-preview)\." + re.escape(DOMAIN) + r"$")
SLOT_RE = re.compile(r"^([0-9]+)-([hpw][0-9]+)$")
EMAIL_RE = re.compile(r"^[^@\s,]+@[^@\s,]+$")
DOMAIN_RE = re.compile(r"^[a-z0-9.-]+$")
SUBJECT_RE = re.compile(r"^[^\s\x00]{1,256}$")
MAX_LIST = 128
MAX_ITEMS = 512


def _now() -> str:
    return datetime.now(timezone.utc).isoformat()


def _read_json(path: Path) -> dict[str, Any]:
    try:
        data = json.loads(path.read_text(encoding="utf-8"))
        return data if isinstance(data, dict) else {}
    except FileNotFoundError:
        return {}
    except Exception:
        return {}


def _write_atomic(path: Path, data: dict[str, Any]) -> None:
    path.parent.mkdir(parents=True, exist_ok=True)
    fd, tmp = tempfile.mkstemp(prefix=path.name + ".", suffix=".tmp", dir=str(path.parent))
    try:
        with os.fdopen(fd, "w", encoding="utf-8") as fh:
            json.dump(data, fh, ensure_ascii=False, indent=2, sort_keys=True)
            fh.write("\n")
        os.chmod(tmp, 0o640)
        os.replace(tmp, path)
    finally:
        try:
            os.unlink(tmp)
        except FileNotFoundError:
            pass


def _audit(event: str, **fields: Any) -> None:
    line = {"ts": _now(), "event": event, "source": "portal-ui"}
    line.update(fields)
    try:
        ACCESS_DIR.mkdir(parents=True, exist_ok=True)
        with open(ACCESS_DIR / "audit.jsonl", "a", encoding="utf-8") as fh:
            fh.write(json.dumps(line, ensure_ascii=False) + "\n")
    except Exception:
        pass


def _actor(user: dict[str, Any]) -> str:
    return str((user or {}).get("username") or "portal").strip().lower() or "portal"


def _connect() -> sqlite3.Connection:
    con = sqlite3.connect(str(DB), timeout=10)
    con.row_factory = sqlite3.Row
    return con


def _public_number(con: sqlite3.Connection, slug: str) -> int:
    row = con.execute("select public_number from project_public_ids where project_slug=?", (slug,)).fetchone()
    if row is None or not row[0]:
        raise LookupError("project_not_found")
    return int(row[0])


def _can_view(con: sqlite3.Connection, slug: str, user: dict[str, Any]) -> bool:
    import cloudif_publication_permissions as perms
    if perms.is_admin(user) or perms.is_professor(user):
        return True
    who = _actor(user)
    if who == perms.owner(con, slug):
        return True
    groups = {str(g).strip().lower() for g in ((user or {}).get("groups") or []) if str(g).strip()}
    try:
        rows = list(con.execute("select subject_type,subject,role from project_acl where slug=?", (slug,)))
    except sqlite3.OperationalError:
        rows = []
    for row in rows:
        stype = str(row[0] or "").lower()
        subject = str(row[1] or "").strip().lower()
        if stype == "user" and subject == who:
            return True
        if stype == "group" and subject in groups:
            return True
    return False


def _require_write(con: sqlite3.Connection, slug: str, user: dict[str, Any]) -> None:
    import cloudif_publication_permissions as perms
    if not perms.project_slug_write_allowed(con, slug, user):
        raise PermissionError("forbidden")


def _target(target: Any) -> dict[str, Any]:
    text = str(target or "").strip()
    kind, _, name = text.partition(":")
    kind = kind.strip().lower()
    name = name.strip().lower()
    if kind == "host":
        match = HOST_RE.fullmatch(name)
        if not match:
            raise ValueError("invalid_target")
        return {"target": "host:" + name, "kind": "host", "name": name,
                "public": int(match.group(1)),
                "path": ACCESS_DIR / "hosts" / f"{name}.json"}
    if kind == "slot":
        match = SLOT_RE.fullmatch(name)
        if not match:
            raise ValueError("invalid_target")
        return {"target": "slot:" + name, "kind": "slot", "name": name,
                "public": int(match.group(1)),
                "path": ACCESS_DIR / "slots" / f"{name}.json"}
    raise ValueError("invalid_target")


def _clean_list(value: Any, *, kind: str) -> list[str]:
    if value is None:
        return []
    if isinstance(value, str):
        raw = [part for part in re.split(r"[\n,;]+", value) if part.strip()]
    elif isinstance(value, (list, tuple)):
        raw = [str(part) for part in value if str(part).strip()]
    else:
        raise ValueError("invalid_list")
    out: list[str] = []
    for item in raw[:MAX_ITEMS]:
        text = str(item).strip()
        if not text:
            continue
        if kind == "domains":
            text = text.lower().lstrip("@").strip(".")
            if not DOMAIN_RE.fullmatch(text) or "." not in text:
                raise ValueError("invalid_domain")
        elif kind == "emails":
            text = text.lower()
            if not EMAIL_RE.fullmatch(text):
                raise ValueError("invalid_email")
        else:
            text = text.lower()
            if not SUBJECT_RE.fullmatch(text):
                raise ValueError("invalid_subject")
        if text not in out:
            out.append(text)
        if len(out) > MAX_LIST:
            raise ValueError("too_many_items")
    return sorted(out)


def _candidates(con: sqlite3.Connection, slug: str, num: int) -> list[dict[str, Any]]:
    items: list[dict[str, Any]] = []
    seen: set[str] = set()

    def add(host_target: str, slot_target: str, label: str, detail: str = "") -> None:
        if host_target in seen:
            return
        seen.add(host_target)
        items.append({"hostTarget": host_target, "slotTarget": slot_target,
                      "label": label, "detail": detail})

    try:
        for row in con.execute("select slot,kind,status,source_ref from project_preview_slots "
                               "where project_slug=? order by slot", (slug,)):
            slot = int(row["slot"])
            name = f"{num}-w{slot}-preview.{DOMAIN}"
            add("host:" + name, f"slot:{num}-w{slot}", f"Preview W{slot}",
                str(row["status"] or "") + ((" · " + str(row["source_ref"])) if row["source_ref"] else ""))
    except sqlite3.Error:
        pass
    try:
        for row in con.execute("select distinct candidate_number from publication_candidates "
                               "where project_slug=? order by candidate_number desc limit 20", (slug,)):
            n = int(row["candidate_number"])
            add(f"host:{num}-h{n}-homologation.{DOMAIN}", f"slot:{num}-h{n}",
                f"Homologação H{n}", "H")
    except sqlite3.Error:
        pass
    try:
        for row in con.execute("select publication_number,is_active from production_releases "
                               "where project_slug=? order by publication_number desc limit 20", (slug,)):
            n = int(row["publication_number"])
            add(f"host:{num}-p{n}-publication.{DOMAIN}", f"slot:{num}-p{n}",
                f"Produção P{n}", "ativa" if int(row["is_active"] or 0) else "histórica")
    except sqlite3.Error:
        pass
    return items


def _entries_for(num: int) -> list[dict[str, Any]]:
    entries: list[dict[str, Any]] = []
    for kind in ("hosts", "slots"):
        directory = ACCESS_DIR / kind
        if not directory.is_dir():
            continue
        for path in sorted(directory.glob("*.json")):
            name = path.stem.lower()
            try:
                info = _target(("host:" if kind == "hosts" else "slot:") + name)
            except ValueError:
                continue
            if info["public"] != num:
                continue
            entries.append({"target": info["target"], "kind": info["kind"], "name": info["name"],
                            "config": _read_json(path)})
    entries.sort(key=lambda item: (item["kind"], item["name"]))
    return entries


def _global_config() -> dict[str, Any]:
    data = _read_json(ACCESS_DIR / "config.json")
    return {"enabled": data.get("enabled", True) is not False,
            "enforceW1": bool(data.get("enforce_w1", False)),
            "updatedAt": str(data.get("updated_at") or ""),
            "updatedBy": str(data.get("updated_by") or "")}


def handle_get(slug: str, user: dict[str, Any]) -> tuple[int, dict[str, Any]]:
    con = None
    try:
        con = _connect()
        num = _public_number(con, slug)
        if not _can_view(con, slug, user):
            raise PermissionError("forbidden")
        can_write = False
        try:
            _require_write(con, slug, user)
            can_write = True
        except PermissionError:
            can_write = False
        try:
            import cloudif_publication_permissions as perms
            is_admin = bool(perms.is_admin(user))
        except Exception:
            is_admin = bool((user or {}).get("admin"))
        return 200, {"ok": True, "project": slug, "publicNumber": num, "domain": DOMAIN,
                     "canWrite": can_write, "isAdmin": is_admin,
                     "global": _global_config(),
                     "entries": _entries_for(num),
                     "candidates": _candidates(con, slug, num),
                     "secretValuesIncluded": False}
    except LookupError:
        return 404, {"ok": False, "error": {"code": "project_not_found", "message": "Projeto não encontrado."}}
    except PermissionError:
        return 403, {"ok": False, "error": {"code": "forbidden", "message": "Acesso negado."}}
    except Exception as exc:
        return 503, {"ok": False, "error": {"code": "preview_access_unavailable",
                                            "message": "Não foi possível consultar a allowlist.",
                                            "detail": type(exc).__name__}}
    finally:
        if con is not None:
            con.close()


def handle_post(slug: str, payload: dict[str, Any], user: dict[str, Any]) -> tuple[int, dict[str, Any]]:
    con = None
    try:
        if not isinstance(payload, dict):
            raise ValueError("invalid_json_object")
        con = _connect()
        num = _public_number(con, slug)
        _require_write(con, slug, user)
        action = str(payload.get("action") or "").strip().lower()
        actor = _actor(user)
        if action == "global":
            try:
                import cloudif_publication_permissions as perms
                if not perms.is_admin(user):
                    raise PermissionError("forbidden")
            except PermissionError:
                raise
            path = ACCESS_DIR / "config.json"
            data = _read_json(path)
            changed = False
            if "enabled" in payload:
                data["enabled"] = bool(payload.get("enabled"))
                changed = True
            if "enforceW1" in payload:
                data["enforce_w1"] = bool(payload.get("enforceW1"))
                changed = True
            if changed:
                data["updated_at"] = _now()
                data["updated_by"] = actor
                _write_atomic(path, data)
                _audit("config_change", target="global", kind="config", name="config.json",
                       config=data, actor=actor)
            return 200, {"ok": True, "global": _global_config(), "secretValuesIncluded": False}
        if action == "delete":
            info = _target(payload.get("target"))
            if info["public"] != num:
                raise PermissionError("forbidden")
            existed = info["path"].exists()
            if existed:
                info["path"].unlink()
            _audit("config_delete", target=info["target"], kind=info["kind"], name=info["name"],
                   existed=existed, actor=actor)
            return 200, {"ok": True, "deleted": existed, "target": info["target"],
                         "secretValuesIncluded": False}
        if action == "set":
            info = _target(payload.get("target"))
            if info["public"] != num:
                raise PermissionError("forbidden")
            data = _read_json(info["path"])
            for field in ("emails", "groups", "domains", "users"):
                if field in payload:
                    values = _clean_list(payload.get(field), kind=field)
                    if values:
                        data[field] = values
                    else:
                        data.pop(field, None)
            enforce = payload.get("enforce", "__keep__")
            if enforce != "__keep__":
                if enforce is None or str(enforce).strip().lower() in {"", "inherit", "default"}:
                    data.pop("enforce", None)
                else:
                    data["enforce"] = bool(enforce) if isinstance(enforce, bool) else str(enforce).strip().lower() in {"1", "true", "yes", "on"}
            note = str(payload.get("note") or "").strip()
            if note:
                data["note"] = note[:240]
            elif "note" in payload:
                data.pop("note", None)
            data["updated_at"] = _now()
            data["updated_by"] = actor
            _write_atomic(info["path"], data)
            _audit("config_change", target=info["target"], kind=info["kind"], name=info["name"],
                   config=data, actor=actor)
            return 200, {"ok": True, "target": info["target"], "config": data,
                         "secretValuesIncluded": False}
        raise ValueError("invalid_action")
    except ValueError as exc:
        return 400, {"ok": False, "error": {"code": str(exc)[:64] or "invalid_request",
                                            "message": "Requisição inválida."}}
    except LookupError:
        return 404, {"ok": False, "error": {"code": "project_not_found", "message": "Projeto não encontrado."}}
    except PermissionError:
        return 403, {"ok": False, "error": {"code": "forbidden", "message": "Acesso negado."}}
    except Exception as exc:
        return 503, {"ok": False, "error": {"code": "preview_access_unavailable",
                                            "message": "Não foi possível salvar a allowlist.",
                                            "detail": type(exc).__name__}}
    finally:
        if con is not None:
            con.close()
