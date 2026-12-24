"""P2 — schedules declarativos (cron + timezone) por projeto/ambiente/app/host.

Adaptado do padrão Dokploy (Apache-2.0, ver NOTICE): cron por serviço/host,
cada execução registrada. Regras CloudIFF: nível ``host`` só é permitido a
owner/admin global; execução real exige ``apply=True`` + executor explícito
(o default é dry-run, para que um timer nunca execute comando arbitrário).
"""
from __future__ import annotations

import json
import re
import sqlite3
from datetime import datetime, timedelta, timezone as dt_timezone
from typing import Any, Callable, Iterable
from zoneinfo import ZoneInfo

from .common import now_utc, parse_utc, transaction
from .schema import ensure_schema

NAME_RE = re.compile(r"^[a-z0-9][a-z0-9._-]{1,62}$")
SCOPES = ("project", "environment", "app", "host")
SHELLS = ("bash", "sh")

# minute, hour, day-of-month, month, day-of-week (0=Sunday..6=Saturday)
_FIELD_SPEC = ((0, 59), (0, 23), (1, 31), (1, 12), (0, 6))


class ScheduleError(Exception):
    def __init__(self, code: str, message: str, status: int = 400):
        super().__init__(message)
        self.code = code
        self.message = message
        self.status = status

    def as_dict(self) -> dict[str, Any]:
        return {"ok": False, "code": self.code, "message": self.message, "status": self.status}


def _parse_field(expr: str, low: int, high: int, *, dow: bool = False) -> tuple[set[int], bool]:
    """Parse one cron field. Returns (values, is_wildcard)."""
    text = str(expr or "").strip()
    if not text:
        raise ScheduleError("invalid_cron", "campo cron vazio", 400)
    wildcard = text == "*"
    values: set[int] = set()
    for part in text.split(","):
        part = part.strip()
        if not part:
            raise ScheduleError("invalid_cron", f"campo cron inválido: {expr!r}", 400)
        step = 1
        if "/" in part:
            part, step_text = part.split("/", 1)
            if not step_text.isdigit() or int(step_text) < 1:
                raise ScheduleError("invalid_cron", f"step inválido: {expr!r}", 400)
            step = int(step_text)
        if part in ("*", "?"):
            start, end = low, high
        elif "-" in part:
            a, b = part.split("-", 1)
            if not (a.isdigit() and b.isdigit()):
                raise ScheduleError("invalid_cron", f"range inválido: {expr!r}", 400)
            start, end = int(a), int(b)
        elif part.isdigit():
            start = end = int(part)
        else:
            raise ScheduleError("invalid_cron", f"campo cron inválido: {expr!r}", 400)
        if dow:
            if start == 7:
                start = 0
            if end == 7:
                end = 6 if start == 0 else 0
        if start < low or end > high or start > end:
            raise ScheduleError("invalid_cron", f"valor fora do intervalo: {expr!r}", 400)
        values.update(range(start, end + 1, step))
    return values, wildcard


def validate_cron(cron: str) -> dict[str, Any]:
    parts = str(cron or "").strip().split()
    if len(parts) != 5:
        raise ScheduleError("invalid_cron", "cron deve ter 5 campos (min hora dia mês dow)", 400)
    for index, (part, (low, high)) in enumerate(zip(parts, _FIELD_SPEC)):
        _parse_field(part, low, high, dow=(index == 4))
    return {"ok": True, "cron": " ".join(parts)}


def parse_cron(cron: str) -> dict[str, Any]:
    parts = str(cron or "").strip().split()
    if len(parts) != 5:
        raise ScheduleError("invalid_cron", "cron deve ter 5 campos (min hora dia mês dow)", 400)
    parsed: dict[str, Any] = {}
    names = ("minutes", "hours", "doms", "months", "dows")
    for index, (part, (low, high)) in enumerate(zip(parts, _FIELD_SPEC)):
        values, wildcard = _parse_field(part, low, high, dow=(index == 4))
        parsed[names[index]] = values
        if index == 2:
            parsed["dom_wild"] = wildcard
        if index == 4:
            parsed["dow_wild"] = wildcard
    return parsed


def validate_timezone(tz: str) -> str:
    name = str(tz or "UTC").strip() or "UTC"
    try:
        ZoneInfo(name)
    except Exception:
        raise ScheduleError("invalid_timezone", f"timezone inválida: {tz!r}", 400)
    return name


def next_run(cron: str, after: datetime | str | None = None, tz: str = "UTC") -> datetime:
    """Next matching instant (UTC) strictly after ``after``."""
    zone = ZoneInfo(validate_timezone(tz))
    if isinstance(after, str):
        reference = parse_utc(after).astimezone(zone)
    elif isinstance(after, datetime):
        reference = (after if after.tzinfo else after.replace(tzinfo=dt_timezone.utc)).astimezone(zone)
    else:
        reference = datetime.now(dt_timezone.utc).astimezone(zone)
    start = reference.replace(second=0, microsecond=0) + timedelta(minutes=1)

    parsed = parse_cron(cron)
    minutes = sorted(parsed["minutes"])
    hours = sorted(parsed["hours"])
    doms = parsed["doms"]
    months = parsed["months"]
    dows = parsed["dows"]
    dom_wild = bool(parsed.get("dom_wild"))
    dow_wild = bool(parsed.get("dow_wild"))

    day = start.date()
    for _ in range(366 * 8):
        if day.month in months:
            cron_dow = (day.weekday() + 1) % 7  # Python Mon=0 → cron Sun=0
            dom_ok = day.day in doms
            dow_ok = cron_dow in dows
            if dom_wild and dow_wild:
                day_ok = True
            elif dom_wild:
                day_ok = dow_ok
            elif dow_wild:
                day_ok = dom_ok
            else:
                day_ok = dom_ok or dow_ok
            if day_ok:
                for hour in hours:
                    for minute in minutes:
                        candidate = datetime(day.year, day.month, day.day, hour, minute,
                                             tzinfo=zone)
                        if candidate >= start:
                            return candidate.astimezone(dt_timezone.utc)
        day = day + timedelta(days=1)
    raise ScheduleError("cron_no_next_run", "cron não produz próxima execução em 8 anos", 400)


def next_run_iso(cron: str, after: datetime | str | None = None, tz: str = "UTC") -> str:
    return next_run(cron, after, tz).replace(microsecond=0).isoformat().replace("+00:00", "Z")


def upsert_schedule(
    con: sqlite3.Connection,
    spec: dict[str, Any],
    *,
    actor: str = "",
    is_admin: bool = False,
) -> dict[str, Any]:
    ensure_schema(con)
    project_slug = str(spec.get("project_slug") or spec.get("project") or "").strip()
    if not re.match(r"^[a-z0-9][a-z0-9._-]{0,62}$", project_slug):
        raise ScheduleError("invalid_project_slug", f"project_slug inválido: {project_slug!r}", 400)
    name = str(spec.get("name") or "").strip()
    if not NAME_RE.match(name):
        raise ScheduleError("invalid_name", f"name inválido: {name!r}", 400)
    scope = str(spec.get("scope") or "project").strip().lower()
    if scope not in SCOPES:
        raise ScheduleError("invalid_scope", f"scope inválido: {scope!r} (use {SCOPES})", 400)
    if scope == "host" and not is_admin:
        raise ScheduleError("host_schedule_forbidden", "schedule de nível host exige owner/admin", 403)
    cron = " ".join(str(spec.get("cron") or "").split())
    validate_cron(cron)
    tz = validate_timezone(str(spec.get("timezone") or "UTC"))
    shell = str(spec.get("shell") or "sh").strip().lower()
    if shell not in SHELLS:
        raise ScheduleError("invalid_shell", f"shell inválido: {shell!r} (use bash|sh)", 400)
    command = str(spec.get("command") or "").strip()
    if not command or len(command) > 4000:
        raise ScheduleError("invalid_command", "command obrigatório (1..4000 chars)", 400)
    target = str(spec.get("target") or "").strip()
    enabled = 1 if spec.get("enabled", True) else 0
    now = datetime.now(dt_timezone.utc)
    nxt = next_run_iso(cron, now, tz)
    ts = now_utc()
    with transaction(con):
        existing = con.execute(
            "SELECT id,created_by,created_at FROM schedules WHERE project_slug=? AND name=?",
            (project_slug, name),
        ).fetchone()
        if existing:
            con.execute(
                "UPDATE schedules SET scope=?,target=?,cron=?,timezone=?,shell=?,command=?,"
                "enabled=?,updated_at=?,next_run_at=? WHERE id=?",
                (scope, target, cron, tz, shell, command, enabled, ts, nxt, existing["id"]),
            )
            schedule_id = existing["id"]
            created = False
        else:
            cur = con.execute(
                "INSERT INTO schedules(project_slug,name,scope,target,cron,timezone,shell,command,"
                "enabled,created_by,created_at,updated_at,next_run_at) VALUES(?,?,?,?,?,?,?,?,?,?,?,?,?)",
                (project_slug, name, scope, target, cron, tz, shell, command, enabled,
                 actor, ts, ts, nxt),
            )
            schedule_id = cur.lastrowid
            created = True
    row = con.execute("SELECT * FROM schedules WHERE id=?", (schedule_id,)).fetchone()
    item = dict(row)
    item["enabled"] = bool(item["enabled"])
    item["ok"] = True
    item["created"] = created
    return item


def get_schedule(con: sqlite3.Connection, project_slug: str, name: str) -> dict[str, Any] | None:
    row = con.execute(
        "SELECT * FROM schedules WHERE project_slug=? AND name=?", (project_slug, name)
    ).fetchone()
    if not row:
        return None
    item = dict(row)
    item["enabled"] = bool(item["enabled"])
    return item


def list_schedules(con: sqlite3.Connection, project_slug: str | None = None) -> list[dict[str, Any]]:
    sql = "SELECT * FROM schedules"
    params: list[Any] = []
    if project_slug:
        sql += " WHERE project_slug=?"
        params.append(project_slug)
    sql += " ORDER BY project_slug, name"
    out = []
    for row in con.execute(sql, params).fetchall():
        item = dict(row)
        item["enabled"] = bool(item["enabled"])
        out.append(item)
    return out


def delete_schedule(con: sqlite3.Connection, project_slug: str, name: str) -> dict[str, Any]:
    with transaction(con):
        cur = con.execute(
            "DELETE FROM schedules WHERE project_slug=? AND name=?", (project_slug, name)
        )
    return {"ok": True, "deleted": cur.rowcount}


def due_schedules(con: sqlite3.Connection, now: datetime | str | None = None) -> list[dict[str, Any]]:
    ensure_schema(con)
    reference = now if isinstance(now, str) else (
        now.replace(microsecond=0).isoformat().replace("+00:00", "Z")
        if isinstance(now, datetime) else now_utc()
    )
    rows = con.execute(
        "SELECT * FROM schedules WHERE enabled=1 AND next_run_at IS NOT NULL AND next_run_at<=? "
        "ORDER BY next_run_at, id",
        (reference,),
    ).fetchall()
    out = []
    for row in rows:
        item = dict(row)
        item["enabled"] = True
        out.append(item)
    return out


def run_due(
    con: sqlite3.Connection,
    *,
    now: datetime | str | None = None,
    executor: Callable[[dict[str, Any]], dict[str, Any]] | None = None,
    apply: bool = False,
    actor: str = "",
    is_admin: bool = False,
    limit: int = 50,
) -> dict[str, Any]:
    """Advance due schedules. Default is dry-run: no command is executed."""
    ensure_schema(con)
    due = due_schedules(con, now)[: int(limit)]
    results: list[dict[str, Any]] = []
    for schedule in due:
        started = now_utc()
        with transaction(con):
            cur = con.execute(
                "INSERT INTO schedule_runs(schedule_id,started_at,status,triggered_by) VALUES(?,?,?,?)",
                (schedule["id"], started, "running", actor or "scheduler"),
            )
            run_id = cur.lastrowid
        status = "dry_run"
        exit_code: int | None = None
        output = ""
        if apply:
            if schedule["scope"] == "host" and not is_admin:
                status = "forbidden"
                output = "host schedule exige owner/admin"
            elif executor is None:
                status = "failed"
                output = "no_executor"
            else:
                try:
                    outcome = executor(schedule) or {}
                    exit_code = int(outcome.get("exit_code", 0))
                    status = "done" if exit_code == 0 else "failed"
                    output = str(outcome.get("output") or "")[:1000]
                except Exception as exc:  # executor failure is recorded, never re-raised mid-batch
                    status = "failed"
                    exit_code = -1
                    output = f"executor_error:{type(exc).__name__}"
        finished = now_utc()
        if isinstance(now, datetime):
            reference = now if now.tzinfo else now.replace(tzinfo=dt_timezone.utc)
        elif isinstance(now, str):
            reference = parse_utc(now)
        else:
            reference = parse_utc(finished)
        nxt = next_run_iso(schedule["cron"], reference, schedule["timezone"])
        with transaction(con):
            con.execute(
                "UPDATE schedule_runs SET finished_at=?,status=?,exit_code=?,output_excerpt=? WHERE id=?",
                (finished, status, exit_code, output, run_id),
            )
            con.execute(
                "UPDATE schedules SET last_run_at=?, next_run_at=? WHERE id=?",
                (started, nxt, schedule["id"]),
            )
        results.append({
            "schedule_id": schedule["id"], "project_slug": schedule["project_slug"],
            "name": schedule["name"], "scope": schedule["scope"], "run_id": run_id,
            "status": status, "exit_code": exit_code, "next_run_at": nxt,
        })
    return {"ok": True, "applied": bool(apply), "due": len(due), "results": results}


def _run_one(
    con: sqlite3.Connection,
    schedule: dict[str, Any],
    *,
    now: datetime | str | None = None,
    executor: Callable[[dict[str, Any]], dict[str, Any]] | None = None,
    apply: bool = False,
    actor: str = "",
    is_admin: bool = False,
) -> dict[str, Any]:
    started = now_utc()
    with transaction(con):
        cur = con.execute(
            "INSERT INTO schedule_runs(schedule_id,started_at,status,triggered_by) VALUES(?,?,?,?)",
            (schedule["id"], started, "running", actor or "scheduler"),
        )
        run_id = cur.lastrowid
    status = "dry_run"
    exit_code: int | None = None
    output = ""
    if apply:
        if schedule["scope"] == "host" and not is_admin:
            status = "forbidden"
            output = "host schedule exige owner/admin"
        elif executor is None:
            status = "failed"
            output = "no_executor"
        else:
            try:
                outcome = executor(schedule) or {}
                exit_code = int(outcome.get("exit_code", 0))
                status = "done" if exit_code == 0 else "failed"
                output = str(outcome.get("output") or "")[:1000]
            except Exception as exc:  # executor failure is recorded, never re-raised mid-batch
                status = "failed"
                exit_code = -1
                output = f"executor_error:{type(exc).__name__}"
    finished = now_utc()
    if isinstance(now, datetime):
        reference = now if now.tzinfo else now.replace(tzinfo=dt_timezone.utc)
    elif isinstance(now, str):
        reference = parse_utc(now)
    else:
        reference = parse_utc(finished)
    nxt = next_run_iso(schedule["cron"], reference, schedule["timezone"])
    with transaction(con):
        con.execute(
            "UPDATE schedule_runs SET finished_at=?,status=?,exit_code=?,output_excerpt=? WHERE id=?",
            (finished, status, exit_code, output, run_id),
        )
        con.execute(
            "UPDATE schedules SET last_run_at=?, next_run_at=? WHERE id=?",
            (started, nxt, schedule["id"]),
        )
    return {
        "schedule_id": schedule["id"], "project_slug": schedule["project_slug"],
        "name": schedule["name"], "scope": schedule["scope"], "run_id": run_id,
        "status": status, "exit_code": exit_code, "next_run_at": nxt,
        "output_excerpt": output,
    }


def run_schedule_now(
    con: sqlite3.Connection,
    project_slug: str,
    name: str,
    *,
    executor: Callable[[dict[str, Any]], dict[str, Any]] | None = None,
    apply: bool = False,
    actor: str = "",
    is_admin: bool = False,
    now: datetime | str | None = None,
) -> dict[str, Any]:
    """Run one schedule immediately (manual "executar agora"), same rules as run_due."""
    ensure_schema(con)
    schedule = get_schedule(con, project_slug, name)
    if not schedule:
        raise ScheduleError("schedule_not_found", f"schedule {project_slug}/{name} não existe", 404)
    if apply and not schedule.get("enabled"):
        raise ScheduleError("schedule_disabled", f"schedule {project_slug}/{name} está desabilitado", 409)
    result = _run_one(con, schedule, now=now, executor=executor, apply=apply,
                      actor=actor, is_admin=is_admin)
    return {"ok": True, "applied": bool(apply), "due": 1, "results": [result]}


def run_history(con: sqlite3.Connection, schedule_id: int | None = None, limit: int = 50) -> list[dict[str, Any]]:
    sql = ("SELECT r.*, s.project_slug, s.name FROM schedule_runs r JOIN schedules s ON s.id=r.schedule_id")
    params: list[Any] = []
    if schedule_id is not None:
        sql += " WHERE r.schedule_id=?"
        params.append(int(schedule_id))
    sql += " ORDER BY r.id DESC LIMIT ?"
    params.append(int(limit))
    return [dict(row) for row in con.execute(sql, params).fetchall()]
