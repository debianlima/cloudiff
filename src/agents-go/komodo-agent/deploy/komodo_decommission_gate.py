#!/usr/bin/env python3
"""Machine-checkable gates for deploy/komodo-decommission.sh.

This helper performs no network I/O and no mutations outside the explicit
``archive`` subcommand (which creates a new read-only SQLite snapshot). The
shell script fetches live responses with the correct auth headers and passes
the files here so every gate produces the same JSON evidence.

Exit codes: 0 = PASS, 1 = gate failure, 2 = usage/operational error.
"""
from __future__ import annotations

import argparse
import hashlib
import json
import os
import sqlite3
import sys
import time
from datetime import datetime, timezone
from pathlib import Path

EXPECTED_ROUTES = 66


def utc_now() -> str:
    return datetime.now(timezone.utc).strftime("%Y-%m-%dT%H:%M:%SZ")


def load_json(path: str):
    try:
        return json.loads(Path(path).read_text(encoding="utf-8"))
    except FileNotFoundError:
        raise ValueError(f"file not found: {path}")
    except json.JSONDecodeError as exc:
        raise ValueError(f"invalid JSON in {path}: {exc}")


def write_report(path: str | None, report: dict) -> None:
    text = json.dumps(report, ensure_ascii=False, indent=2, sort_keys=True) + "\n"
    if path:
        Path(path).parent.mkdir(parents=True, exist_ok=True)
        Path(path).write_text(text, encoding="utf-8")


def finish(report: dict, out: str | None, human: list[str]) -> int:
    write_report(out, report)
    for line in human:
        print(line)
    print(json.dumps({"ok": report.get("ok", False),
                      "problems": report.get("problems", [])},
                     ensure_ascii=False))
    if report.get("status") == "error":
        return 2
    return 0 if report.get("ok") else 1


def default_ignore_keys() -> list[str]:
    # CONTRACT.md §10 differences that are inherent to the Go implementation
    # (implementation/version metadata, cached auth probe, clock fields).
    return [
        "time", "auth_probe_age_seconds", "master_auth_ok", "master_method",
        "master_message", "implementation", "version", "contract", "bind",
        "auth_mode", "warnings", "served_by", "served-by",
    ]


# --------------------------------------------------------------------------- routes
def cmd_routes(args) -> int:
    report = {
        "check": "routes", "ok": False, "status": "error", "checked_at": utc_now(),
        "url": getattr(args, "url", "") or "", "problems": [],
        "expected": args.expect, "route_count": 0, "implemented_count": 0,
        "unimplemented_count": 0, "baseline_count": 0, "missing": [], "extra": [],
        "unimplemented": [], "legacy_proxy_configured": None,
    }
    try:
        body = load_json(args.input)
        baseline = set()
        for line in Path(args.baseline).read_text(encoding="utf-8").splitlines():
            line = line.strip()
            if not line or line.startswith("#"):
                continue
            parts = line.split()
            if len(parts) != 2:
                raise ValueError(f"bad baseline line: {line!r}")
            baseline.add(f"{parts[0]} {parts[1]}")
        report["baseline_count"] = len(baseline)
        if len(baseline) != args.expect:
            report["problems"].append(f"baseline_count={len(baseline)} != {args.expect}")
        if not isinstance(body, dict):
            raise ValueError("/agent/routes body is not an object")
        routes = body.get("routes")
        if not isinstance(routes, list):
            raise ValueError("/agent/routes has no routes[] array")
        live = set()
        for r in routes:
            if not isinstance(r, dict):
                raise ValueError("routes[] contains a non-object")
            key = f"{r.get('method')} {r.get('path')}"
            if key in live:
                report["problems"].append(f"duplicate_route:{key}")
            live.add(key)
            if r.get("implemented") is not True:
                report["unimplemented"].append(key)
        report.update({
            "route_count": body.get("route_count"),
            "implemented_count": body.get("implemented_count"),
            "unimplemented_count": body.get("unimplemented_count"),
            "implementation": body.get("implementation"),
            "legacy_proxy_configured": body.get("legacy_proxy_configured"),
            "state": body.get("state"),
            "missing": sorted(baseline - live),
            "extra": sorted(live - baseline),
        })
        if body.get("route_count") != args.expect:
            report["problems"].append(f"route_count={body.get('route_count')} != {args.expect}")
        if body.get("implemented_count") != args.expect:
            report["problems"].append(f"implemented_count={body.get('implemented_count')} != {args.expect}")
        if body.get("unimplemented_count") != 0:
            report["problems"].append(f"unimplemented_count={body.get('unimplemented_count')} != 0")
        if len(live) != args.expect:
            report["problems"].append(f"live_route_pairs={len(live)} != {args.expect}")
        if report["missing"]:
            report["problems"].append(f"missing_routes:{len(report['missing'])}")
        if report["extra"]:
            report["problems"].append(f"extra_routes:{len(report['extra'])}")
        if report["unimplemented"]:
            report["problems"].append(f"unimplemented_routes:{len(report['unimplemented'])}")
        if args.require_go and body.get("implementation") != "go":
            report["problems"].append(f"implementation={body.get('implementation')!r} != 'go'")
        if args.require_no_legacy_proxy is True:
            if body.get("legacy_proxy_configured") is not False:
                report["problems"].append(
                    f"legacy_proxy_configured={body.get('legacy_proxy_configured')} != false"
                )
        elif args.require_no_legacy_proxy is False:
            if body.get("legacy_proxy_configured") is not True:
                report["problems"].append(
                    f"legacy_proxy_configured={body.get('legacy_proxy_configured')} != true"
                )
        if not report["problems"]:
            report["ok"] = True
            report["status"] = "pass"
        else:
            report["status"] = "fail"
    except (ValueError, OSError) as exc:
        report["problems"].append(str(exc))
    return finish(report, args.out, [
        f"routes: ok={report['ok']} count={report['route_count']} implemented={report['implemented_count']} "
        f"unimplemented={report['unimplemented_count']} baseline={report['baseline_count']} "
        f"legacy_proxy_configured={report['legacy_proxy_configured']}"
    ])


# --------------------------------------------------------------------------- config
def cmd_config(args) -> int:
    report = {"check": f"config:{args.kind}", "ok": False, "status": "error",
              "checked_at": utc_now(), "problems": []}
    try:
        body = load_json(args.input)
        if not isinstance(body, dict):
            raise ValueError("config output is not an object")
        report.update({k: body.get(k) for k in (
            "decommission_ready", "auth_mode", "state_mode", "state_driver",
            "postgres_driver_linked", "route_count", "implemented_count",
            "unimplemented_count", "legacy_proxy_configured",
            "legacy_proxy_token_configured",
        )})
        report["reported_ok"] = body.get("ok")
        report["reported_problems"] = body.get("problems") or body.get("error") or ""
        if body.get("ok") is not True:
            report["problems"].append(f"component_ok={body.get('ok')}: {body.get('error', '')}")
        if body.get("auth_mode") != "strict":
            report["problems"].append(f"auth_mode={body.get('auth_mode')!r} != 'strict'")
        if body.get("state_mode") != "postgres":
            report["problems"].append(f"state_mode={body.get('state_mode')!r} != 'postgres'")
        if body.get("postgres_driver_linked") is not True:
            report["problems"].append("postgres_driver_linked != true")
        if body.get("legacy_proxy_configured") is not False:
            report["problems"].append(
                f"legacy_proxy_configured={body.get('legacy_proxy_configured')} != false")
        if args.kind == "check-decommission":
            if body.get("decommission_ready") is not True:
                report["problems"].append("decommission_ready != true")
            if body.get("legacy_proxy_token_configured") is not False:
                report["problems"].append("legacy_proxy_token_configured != false")
            if body.get("route_count") != EXPECTED_ROUTES:
                report["problems"].append(f"route_count={body.get('route_count')} != {EXPECTED_ROUTES}")
            if body.get("implemented_count") != EXPECTED_ROUTES:
                report["problems"].append(
                    f"implemented_count={body.get('implemented_count')} != {EXPECTED_ROUTES}")
            if body.get("unimplemented_count") != 0:
                report["problems"].append(
                    f"unimplemented_count={body.get('unimplemented_count')} != 0")
            problems = body.get("problems") or []
            if problems:
                report["problems"].append("reported_problems:" + ",".join(map(str, problems)))
        if not report["problems"]:
            report["ok"] = True
            report["status"] = "pass"
        else:
            report["status"] = "fail"
    except (ValueError, OSError) as exc:
        report["problems"].append(str(exc))
    return finish(report, args.out, [
        f"config[{args.kind}]: ok={report['ok']} auth={report.get('auth_mode')} "
        f"state={report.get('state_mode')} routes={report.get('implemented_count')}/"
        f"{report.get('route_count')} legacy_proxy={report.get('legacy_proxy_configured')}"
    ])


# --------------------------------------------------------------------------- metrics
def parse_metrics(text: str) -> dict[str, float]:
    totals: dict[str, float] = {}
    line_re = None
    import re
    line_re = re.compile(r"^([a-zA-Z_:][a-zA-Z0-9_:]*)(\{.*\})?\s+([-+]?[0-9.eE]+)\s*$")
    for raw in text.splitlines():
        line = raw.strip()
        if not line or line.startswith("#"):
            continue
        m = line_re.match(line)
        if not m:
            continue
        totals[m.group(1)] = totals.get(m.group(1), 0.0) + float(m.group(3))
    return totals


def cmd_metrics(args) -> int:
    report = {"check": "metrics", "ok": False, "status": "error",
              "checked_at": utc_now(), "problems": [], "values": {}}
    try:
        text = Path(args.input).read_text(encoding="utf-8")
        values = parse_metrics(text)
        report["values"] = values
        report["legacy_proxy_enabled"] = values.get("cloudif_komodo_agent_legacy_proxy_enabled")
        report["legacy_proxy_total"] = values.get("cloudif_komodo_agent_legacy_proxy_total", 0.0)
        report["not_implemented_total"] = values.get("cloudif_komodo_agent_not_implemented_total", 0.0)
        if "cloudif_komodo_agent_legacy_proxy_enabled" not in values:
            report["problems"].append("legacy_proxy_enabled metric missing")
        elif values["cloudif_komodo_agent_legacy_proxy_enabled"] != 0:
            report["problems"].append(
                f"legacy_proxy_enabled={values['cloudif_komodo_agent_legacy_proxy_enabled']} != 0")
        if report["legacy_proxy_total"] != 0:
            report["problems"].append(f"legacy_proxy_total={report['legacy_proxy_total']} != 0")
        if report["not_implemented_total"] != 0:
            report["problems"].append(
                f"not_implemented_total={report['not_implemented_total']} != 0")
        if not report["problems"]:
            report["ok"] = True
            report["status"] = "pass"
        else:
            report["status"] = "fail"
    except OSError as exc:
        report["problems"].append(str(exc))
    return finish(report, args.out, [
        f"metrics: ok={report['ok']} proxy_enabled={report.get('legacy_proxy_enabled')} "
        f"proxy_total={report.get('legacy_proxy_total')} not_implemented={report.get('not_implemented_total')}"
    ])


# --------------------------------------------------------------------------- readyz
def cmd_readyz(args) -> int:
    report = {"check": "readyz", "ok": False, "status": "error",
              "checked_at": utc_now(), "http_code": args.http_code,
              "problems": []}
    try:
        body = load_json(args.input)
        if not isinstance(body, dict):
            raise ValueError("readyz body is not an object")
        state = body.get("state") if isinstance(body.get("state"), dict) else {}
        report.update({
            "body_ok": body.get("ok"), "status_field": body.get("status"),
            "state": state, "components": body.get("components"),
        })
        if args.http_code != 200:
            report["problems"].append(f"http_code={args.http_code} != 200")
        if body.get("ok") is not True:
            report["problems"].append(f"ok={body.get('ok')} != true")
        if body.get("status") != "ready":
            report["problems"].append(f"status={body.get('status')!r} != 'ready'")
        if state.get("mode") != "postgres":
            report["problems"].append(f"state.mode={state.get('mode')!r} != 'postgres'")
        if state.get("authoritative") is not True:
            report["problems"].append("state.authoritative != true")
        if not report["problems"]:
            report["ok"] = True
            report["status"] = "pass"
        else:
            report["status"] = "fail"
    except (ValueError, OSError) as exc:
        report["problems"].append(str(exc))
    return finish(report, args.out, [
        f"readyz: ok={report['ok']} http={args.http_code} state={report.get('state')}"
    ])


# --------------------------------------------------------------------------- shadow
def strip_keys(value, ignored: set[str]):
    if isinstance(value, dict):
        return {k: strip_keys(v, ignored) for k, v in value.items() if k not in ignored}
    if isinstance(value, list):
        return [strip_keys(v, ignored) for v in value]
    return value


def collect_diffs(a, b, path: str, out: list[dict], limit: int = 25) -> None:
    if len(out) >= limit:
        return
    if type(a) is not type(b):
        out.append({"path": path, "legacy": repr(a)[:200], "go": repr(b)[:200]})
        return
    if isinstance(a, dict):
        for k in sorted(set(a) | set(b)):
            p = f"{path}.{k}" if path else k
            if k not in a:
                out.append({"path": p, "legacy": "<absent>", "go": repr(b[k])[:200]})
            elif k not in b:
                out.append({"path": p, "legacy": repr(a[k])[:200], "go": "<absent>"})
            else:
                collect_diffs(a[k], b[k], p, out, limit)
            if len(out) >= limit:
                return
        return
    if isinstance(a, list):
        if len(a) != len(b):
            out.append({"path": f"{path}.length", "legacy": str(len(a)), "go": str(len(b))})
            return
        for i, (x, y) in enumerate(zip(a, b)):
            collect_diffs(x, y, f"{path}[{i}]", out, limit)
            if len(out) >= limit:
                return
        return
    if a != b:
        out.append({"path": path, "legacy": repr(a)[:200], "go": repr(b)[:200]})


def cmd_shadow(args) -> int:
    ignored = set(default_ignore_keys())
    for extra in (args.ignore or "").split(","):
        if extra.strip():
            ignored.add(extra.strip())
    report = {"check": "shadow", "ok": False, "status": "error",
              "checked_at": utc_now(), "ignored_keys": sorted(ignored),
              "pairs": [], "problems": []}
    try:
        if not args.pair:
            raise ValueError("no --pair supplied")
        for spec in args.pair:
            try:
                label, legacy_path, go_path = spec.split("|", 2)
            except ValueError:
                raise ValueError(f"bad --pair {spec!r}; want LABEL|LEGACY_FILE|GO_FILE")
            entry = {"label": label, "legacy": legacy_path, "go": go_path,
                     "ok": False, "diffs": []}
            try:
                legacy = load_json(legacy_path)
                go = load_json(go_path)
                for side, doc in (("legacy", legacy), ("go", go)):
                    if isinstance(doc, dict) and doc.get("ok") is False:
                        report["problems"].append(f"{label}: {side} body has ok=false")
                la = strip_keys(legacy, ignored)
                ga = strip_keys(go, ignored)
                diffs: list[dict] = []
                collect_diffs(la, ga, "", diffs)
                entry["diffs"] = diffs
                entry["legacy_ok"] = legacy.get("ok") if isinstance(legacy, dict) else None
                entry["go_ok"] = go.get("ok") if isinstance(go, dict) else None
                if diffs:
                    report["problems"].append(f"{label}: {len(diffs)} unexpected diff(s)")
                else:
                    entry["ok"] = True
            except (ValueError, OSError) as exc:
                report["problems"].append(f"{label}: {exc}")
            report["pairs"].append(entry)
        if not report["problems"]:
            report["ok"] = True
            report["status"] = "pass"
        else:
            report["status"] = "fail"
    except ValueError as exc:
        report["problems"].append(str(exc))
    return finish(report, args.out, [
        f"shadow: ok={report['ok']} pairs={len(report['pairs'])} "
        f"green={sum(1 for p in report['pairs'] if p.get('ok'))}"
    ])


# --------------------------------------------------------------------------- backfill report
def cmd_backfill_report(args) -> int:
    report = {"check": "backfill-report", "ok": False, "status": "error",
              "checked_at": utc_now(), "problems": []}
    try:
        body = load_json(args.input)
        if not isinstance(body, dict):
            raise ValueError("backfill report is not an object")
        report["source_report_status"] = body.get("status")
        report["source_report_ok"] = body.get("ok")
        report["generated_at"] = body.get("generated_at")
        if body.get("ok") is not True:
            report["problems"].append(f"report.ok={body.get('ok')} != true")
        if body.get("status") not in ("reconciled", "green", "match"):
            report["problems"].append(f"report.status={body.get('status')!r} not reconciled")
        gen = body.get("generated_at")
        if not gen:
            report["problems"].append("generated_at missing")
        else:
            try:
                stamp = datetime.fromisoformat(gen.replace("Z", "+00:00"))
                if stamp.tzinfo is None:
                    stamp = stamp.replace(tzinfo=timezone.utc)
                age_h = (datetime.now(timezone.utc) - stamp).total_seconds() / 3600.0
                report["age_hours"] = round(age_h, 3)
                if age_h < -0.1:
                    report["problems"].append(f"generated_at is in the future ({age_h:.2f}h)")
                if age_h > args.max_age_hours:
                    report["problems"].append(
                        f"report stale: {age_h:.1f}h > {args.max_age_hours}h")
            except ValueError as exc:
                report["problems"].append(f"generated_at not ISO-8601: {exc}")
        expected = [t.strip() for t in (args.expected_tables or "").split(",") if t.strip()]
        tables = body.get("tables")
        if not isinstance(tables, list):
            report["problems"].append("tables[] missing")
            tables = []
        by_name = {t.get("table"): t for t in tables if isinstance(t, dict)}
        report["tables"] = tables
        for name in expected:
            if name not in by_name:
                report["problems"].append(f"table_missing:{name}")
        for name, t in by_name.items():
            if t.get("ok") is not True:
                report["problems"].append(f"table_not_ok:{name}")
            if "source_count" in t and "target_count" in t and t["source_count"] != t["target_count"]:
                report["problems"].append(
                    f"count_mismatch:{name}:{t['source_count']}!={t['target_count']}")
            sd, td = t.get("source_digest"), t.get("target_digest")
            if sd and td and sd != td:
                report["problems"].append(f"digest_mismatch:{name}")
        if args.sqlite_db:
            src = body.get("source") if isinstance(body.get("source"), dict) else {}
            reported = src.get("path")
            if reported:
                try:
                    same = Path(reported).resolve() == Path(args.sqlite_db).resolve()
                except OSError:
                    same = os.path.normpath(reported) == os.path.normpath(args.sqlite_db)
                if not same:
                    report["problems"].append(
                        f"report source {reported!r} != current legacy SQLite {args.sqlite_db!r}")
        if not report["problems"]:
            report["ok"] = True
            report["status"] = "pass"
        else:
            report["status"] = "fail"
    except (ValueError, OSError) as exc:
        report["problems"].append(str(exc))
    return finish(report, args.out, [
        f"backfill-report: ok={report['ok']} status={report.get('source_report_status')} "
        f"age_h={report.get('age_hours')}"
    ])


# --------------------------------------------------------------------------- archive
def sqlite_introspect(con: sqlite3.Connection) -> dict:
    tables = [r[0] for r in con.execute(
        "select name from sqlite_master where type='table' and name not like 'sqlite_%' order by name")]
    counts = {}
    for name in tables:
        # Table names come from sqlite_master; quote identifiers defensively.
        q = '"' + name.replace('"', '""') + '"'
        counts[name] = con.execute(f"select count(*) from {q}").fetchone()[0]
    return {"tables": counts}


def sha256_file(path: Path) -> str:
    digest = hashlib.sha256()
    with path.open("rb") as fh:
        for chunk in iter(lambda: fh.read(1024 * 1024), b""):
            digest.update(chunk)
    return digest.hexdigest()


def cmd_archive(args) -> int:
    report = {"check": "archive", "ok": False, "status": "error",
              "checked_at": utc_now(), "problems": []}
    dest = Path(args.dest)
    src_path = Path(args.db)
    try:
        if not src_path.is_file():
            raise ValueError(f"legacy SQLite not found: {src_path}")
        if dest.exists():
            raise ValueError(f"archive destination already exists: {dest}")
        dest.parent.mkdir(parents=True, exist_ok=True)
        if args.approval:
            report["approval"] = args.approval
        report["stamp"] = args.stamp or ""
        st = src_path.stat()
        src_uri = src_path.resolve().as_uri() + "?mode=ro"
        src = sqlite3.connect(src_uri, uri=True, timeout=30.0)
        try:
            src.execute("pragma query_only=on")
            integrity = [r[0] for r in src.execute("pragma integrity_check")]
            source_info = sqlite_introspect(src)
        finally:
            src.close()
        if integrity != ["ok"]:
            raise ValueError("source integrity_check failed: " + "; ".join(integrity[:5]))
        src = sqlite3.connect(src_uri, uri=True, timeout=30.0)
        try:
            dst = sqlite3.connect(str(dest))
            try:
                src.backup(dst)
                dst.execute("pragma journal_mode=delete")
                dst.commit()
                dst_integrity = [r[0] for r in dst.execute("pragma integrity_check")]
                dest_info = sqlite_introspect(dst)
            finally:
                dst.close()
        finally:
            src.close()
        if dst_integrity != ["ok"]:
            raise ValueError("archive integrity_check failed: " + "; ".join(dst_integrity[:5]))
        if source_info["tables"] != dest_info["tables"]:
            raise ValueError("table row counts differ between source and archive")
        os.chmod(dest, 0o440)
        digest = sha256_file(dest)
        archive_stat = dest.stat()
        manifest = {
            "format": "komodo-agent-sqlite-archive/1",
            "generated_at": utc_now(),
            "stamp": args.stamp or "",
            "approval": args.approval or "",
            "source": {
                "path": str(src_path), "size": st.st_size,
                "mtime": int(st.st_mtime),
                "integrity_check": "ok",
                "tables": source_info["tables"],
            },
            "archive": {
                "path": str(dest), "size": archive_stat.st_size,
                "sha256": digest, "mode": "0440",
                "integrity_check": "ok",
                "tables": dest_info["tables"],
            },
        }
        if args.manifest:
            Path(args.manifest).parent.mkdir(parents=True, exist_ok=True)
            Path(args.manifest).write_text(
                json.dumps(manifest, ensure_ascii=False, indent=2, sort_keys=True) + "\n",
                encoding="utf-8",
            )
        report.update({
            "ok": True, "status": "pass",
            "manifest": args.manifest or "",
            "archive": manifest["archive"],
            "source": manifest["source"],
        })
    except (ValueError, OSError, sqlite3.Error) as exc:
        report["problems"].append(str(exc))
        if dest.exists() and not report.get("ok"):
            try:
                dest.unlink()
            except OSError:
                pass
    return finish(report, args.out, [
        f"archive: ok={report['ok']} path={report.get('archive', {}).get('path', '')} "
        f"sha256={report.get('archive', {}).get('sha256', '')}"
    ])


def build_parser() -> argparse.ArgumentParser:
    p = argparse.ArgumentParser(description=__doc__.splitlines()[0])
    sub = p.add_subparsers(dest="cmd", required=True)

    r = sub.add_parser("routes")
    r.add_argument("--input", required=True)
    r.add_argument("--baseline", required=True)
    r.add_argument("--out")
    r.add_argument("--expect", type=int, default=EXPECTED_ROUTES)
    r.add_argument("--url")
    r.add_argument("--require-go", action="store_true")
    r.add_argument("--require-no-legacy-proxy", default="true",
                   help="true|false|any (default true)")
    r.set_defaults(func=cmd_routes)

    c = sub.add_parser("config")
    c.add_argument("--input", required=True)
    c.add_argument("--kind", choices=["check-config", "check-decommission"], required=True)
    c.add_argument("--out")
    c.set_defaults(func=cmd_config)

    m = sub.add_parser("metrics")
    m.add_argument("--input", required=True)
    m.add_argument("--out")
    m.set_defaults(func=cmd_metrics)

    z = sub.add_parser("readyz")
    z.add_argument("--input", required=True)
    z.add_argument("--http-code", type=int, required=True)
    z.add_argument("--out")
    z.set_defaults(func=cmd_readyz)

    s = sub.add_parser("shadow")
    s.add_argument("--pair", action="append", default=[])
    s.add_argument("--ignore", default="")
    s.add_argument("--out")
    s.set_defaults(func=cmd_shadow)

    b = sub.add_parser("backfill-report")
    b.add_argument("--input", required=True)
    b.add_argument("--out")
    b.add_argument("--expected-tables", default="")
    b.add_argument("--max-age-hours", type=float, default=24.0)
    b.add_argument("--sqlite-db", default="")
    b.set_defaults(func=cmd_backfill_report)

    a = sub.add_parser("archive")
    a.add_argument("--db", required=True)
    a.add_argument("--dest", required=True)
    a.add_argument("--manifest")
    a.add_argument("--out")
    a.add_argument("--approval", default="")
    a.add_argument("--stamp", default="")
    a.set_defaults(func=cmd_archive)

    return p


def main(argv: list[str] | None = None) -> int:
    args = build_parser().parse_args(argv)
    if args.cmd == "routes":
        raw = getattr(args, "require_no_legacy_proxy", "true")
        args.require_no_legacy_proxy = None if raw == "any" else (raw.lower() == "true")
    return args.func(args)


if __name__ == "__main__":
    sys.exit(main())
