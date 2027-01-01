#!/usr/bin/env python3
"""Manage CloudIF preview forward-auth allowlists (P1-E).

Targets:
  host:<fqdn>            e.g. host:1022-p8-publication.cloudiff.duckdns.org
  slot:<pub>-<k><n>      e.g. slot:1022-p8, slot:1026-w2, slot:1022-h9

Example:
  cloudif-preview-access set host:1022-p8-publication.cloudiff.duckdns.org \
      --emails alice@example.com --domains ifes.edu.br --groups CloudIF-Professor
  cloudif-preview-access set slot:1026-w2 --emails dev@example.com --enforce true
  cloudif-preview-access show slot:1026-w2
  cloudif-preview-access list
"""
import argparse
import json
import os
import re
import sys
import tempfile
import time
from datetime import datetime, timezone
from pathlib import Path

ACCESS_DIR = Path(os.environ.get("CLOUDIF_PREVIEW_ACCESS_DIR", "/var/lib/cloudif/preview-access"))
DOMAIN = os.environ.get("CLOUDIF_DOMAIN", "cloudiff.duckdns.org").strip().lower().strip(".")
HOST_RE = re.compile(r"^[0-9]+-(?:h[0-9]+-homologation|p[0-9]+-publication|w[0-9]+-preview)\." + re.escape(DOMAIN) + r"$")
SLOT_RE = re.compile(r"^[0-9]+-[hpw][0-9]+$")


def split_csv(values):
    out = []
    for value in values or []:
        for item in str(value).split(","):
            item = item.strip()
            if item:
                out.append(item)
    return out


def target_path(target):
    kind, _, name = target.partition(":")
    kind = kind.strip().lower()
    name = name.strip().lower()
    if kind == "host":
        if not HOST_RE.fullmatch(name):
            raise SystemExit(f"host alvo inválido: {name!r} (esperado N-hN-homologation|N-pN-publication|N-wN-preview.{DOMAIN})")
        return "hosts", ACCESS_DIR / "hosts" / f"{name}.json", name
    if kind == "slot":
        if not SLOT_RE.fullmatch(name):
            raise SystemExit(f"slot alvo inválido: {name!r} (esperado <pub>-<h|p|w><n>, ex.: 1022-p8)")
        return "slots", ACCESS_DIR / "slots" / f"{name}.json", name
    raise SystemExit("use host:<fqdn> ou slot:<pub>-<k><n>")


def read_json(path):
    try:
        return json.loads(path.read_text(encoding="utf-8"))
    except FileNotFoundError:
        return {}
    except Exception as exc:
        raise SystemExit(f"json inválido em {path}: {exc}")


def audit(event, **fields):
    line = {"ts": datetime.now(timezone.utc).isoformat(), "event": event}
    line.update(fields)
    try:
        ACCESS_DIR.mkdir(parents=True, exist_ok=True)
        with open(ACCESS_DIR / "audit.jsonl", "a", encoding="utf-8") as fh:
            fh.write(json.dumps(line, ensure_ascii=False) + "\n")
    except Exception as exc:
        print(f"aviso: falha ao registrar auditoria: {exc}", file=sys.stderr)


def write_atomic(path, data):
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


def cmd_set(args):
    kind, path, name = target_path(args.target)
    data = read_json(path)
    if args.replace:
        data = {}
    for field in ("emails", "groups", "domains", "users"):
        values = split_csv(getattr(args, field))
        if values:
            data[field] = sorted(set([v.lower().lstrip("@").strip(".") if field == "domains" else v.lower() for v in values]))
    if args.clear_emails:
        data.pop("emails", None)
    if args.clear_groups:
        data.pop("groups", None)
    if args.clear_domains:
        data.pop("domains", None)
    if args.clear_users:
        data.pop("users", None)
    if args.enforce is not None:
        data["enforce"] = args.enforce.lower() in {"1", "true", "yes", "on"}
    if args.note:
        data["note"] = args.note
    data["updated_at"] = datetime.now(timezone.utc).isoformat()
    data["updated_by"] = os.environ.get("SUDO_USER") or os.environ.get("USER") or "root"
    write_atomic(path, data)
    audit("config_change", target=args.target, kind=kind, name=name, config=data)
    print(json.dumps({"target": args.target, "path": str(path), "config": data}, ensure_ascii=False, indent=2))


def cmd_show(args):
    kind, path, name = target_path(args.target)
    data = read_json(path)
    print(json.dumps({"target": args.target, "path": str(path), "exists": path.exists(), "config": data}, ensure_ascii=False, indent=2))


def cmd_global(args):
    path = ACCESS_DIR / "config.json"
    data = read_json(path)
    changed = False
    if args.enabled is not None:
        data["enabled"] = args.enabled.lower() in {"1", "true", "yes", "on"}
        changed = True
    if args.enforce_w1 is not None:
        data["enforce_w1"] = args.enforce_w1.lower() in {"1", "true", "yes", "on"}
        changed = True
    if changed:
        data["updated_at"] = datetime.now(timezone.utc).isoformat()
        data["updated_by"] = os.environ.get("SUDO_USER") or os.environ.get("USER") or "root"
        write_atomic(path, data)
        audit("config_change", target="global", kind="config", name="config.json", config=data)
    print(json.dumps({"path": str(path), "config": data}, ensure_ascii=False, indent=2))


def cmd_list(_args):
    out = {}
    for kind in ("hosts", "slots"):
        directory = ACCESS_DIR / kind
        entries = {}
        if directory.is_dir():
            for path in sorted(directory.glob("*.json")):
                entries[path.stem] = read_json(path)
        out[kind] = entries
    print(json.dumps({"access_dir": str(ACCESS_DIR), "entries": out}, ensure_ascii=False, indent=2))


def main():
    parser = argparse.ArgumentParser(description="CloudIF preview allowlists (P1-E)")
    sub = parser.add_subparsers(dest="cmd", required=True)

    p = sub.add_parser("set", help="upsert a host/slot allowlist")
    p.add_argument("target", help="host:<fqdn> | slot:<pub>-<k><n>")
    p.add_argument("--emails", action="append", help="e-mails allowlist (csv, repetível)")
    p.add_argument("--groups", action="append", help="grupos Authentik (csv, repetível)")
    p.add_argument("--domains", action="append", help="domínios de e-mail (csv, repetível)")
    p.add_argument("--users", action="append", help="usuários Authentik (csv, repetível)")
    p.add_argument("--enforce", choices=["true", "false"], help="toggle auditado de enforcement")
    p.add_argument("--note", help="observação livre")
    p.add_argument("--replace", action="store_true", help="substitui o documento inteiro")
    p.add_argument("--clear-emails", action="store_true")
    p.add_argument("--clear-groups", action="store_true")
    p.add_argument("--clear-domains", action="store_true")
    p.add_argument("--clear-users", action="store_true")
    p.set_defaults(func=cmd_set)

    p = sub.add_parser("show", help="mostra o allowlist de um host/slot")
    p.add_argument("target")
    p.set_defaults(func=cmd_show)

    p = sub.add_parser("global", help="toggle global auditado (config.json)")
    p.add_argument("--enabled", choices=["true", "false"], help="desliga/liga toda a proteção (kill-switch)")
    p.add_argument("--enforce-w1", choices=["true", "false"], help="protege também W1 canônico")
    p.set_defaults(func=cmd_global)

    p = sub.add_parser("list", help="lista hosts/slots configurados")
    p.set_defaults(func=cmd_list)

    args = parser.parse_args()
    args.func(args)


if __name__ == "__main__":
    main()
