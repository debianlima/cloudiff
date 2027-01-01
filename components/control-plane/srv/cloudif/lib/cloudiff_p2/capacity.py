"""P2 — capacity check antes de criar slot/backup (RAM, IPs de sub-rede, disco).

Gate consultivo/obrigatório: devolve ``verdict`` allow|deny + ``reasons`` +
``evidence`` numérico e grava a checagem em ``capacity_checks``.
"""
from __future__ import annotations

import ipaddress
import json
import os
import re
import sqlite3
from typing import Any

from .common import now_utc
from .schema import ensure_schema

MIB = 1024 * 1024
GIB = 1024 * 1024 * 1024
DEFAULT_NEED = {"ram_mb": 512, "disk_gb": 1, "subnet_ips": 0}
CIDR_RE = re.compile(r"\b(\d{1,3}(?:\.\d{1,3}){3}/\d{1,2})\b")


def _env_float(name: str, default: float) -> float:
    try:
        return float(os.environ.get(name, default))
    except (TypeError, ValueError):
        return float(default)


def thresholds() -> dict[str, float]:
    return {
        "min_free_ram_mb": _env_float("CLOUDIF_P2_MIN_FREE_RAM_MB", 512),
        "max_ram_pct": _env_float("CLOUDIF_P2_MAX_RAM_PCT", 90),
        "min_free_disk_gb": _env_float("CLOUDIF_P2_MIN_FREE_DISK_GB", 10),
        "max_disk_pct": _env_float("CLOUDIF_P2_MAX_DISK_PCT", 90),
        "subnet_headroom_pct": _env_float("CLOUDIF_P2_SUBNET_HEADROOM_PCT", 5),
    }


def parse_bridge_subnets(ips_text: str) -> list[dict[str, Any]]:
    """Extract IPv4 CIDRs of Docker bridge interfaces from the ``ips`` payload.

    Only lines whose interface name starts with ``br-``/``docker``/``veth`` are
    network bridges; host NICs (eth0, ens*, lo, ...) are ignored so the subnet
    capacity estimate is not inflated by the host's own /24 or loopback /8.
    """
    subnets: list[dict[str, Any]] = []
    seen: set[str] = set()
    bridge_lines: list[str] = []
    other_lines: list[str] = []
    for raw in str(ips_text or "").splitlines():
        line = raw.strip()
        if not line:
            continue
        iface = line.split()[0].lower()
        if iface.startswith(("br-", "br_", "docker", "veth")):
            bridge_lines.append(line)
        else:
            other_lines.append(line)
    candidates = bridge_lines or [
        line for line in other_lines
        if not line.split()[0].lower().startswith(("lo", "eth", "ens", "enp", "wl"))
    ]
    for line in candidates:
        for cidr in CIDR_RE.findall(line):
            if cidr in seen:
                continue
            seen.add(cidr)
            try:
                network = ipaddress.ip_network(cidr, strict=False)
            except ValueError:
                continue
            if network.version != 4 or network.is_loopback or network.is_link_local:
                continue
            usable = max(0, network.num_addresses - 3)  # network, broadcast, gateway
            subnets.append({"cidr": str(network), "prefix": network.prefixlen,
                            "usable": usable})
    return subnets


def check_capacity(
    snapshot: dict[str, Any],
    need: dict[str, Any] | None = None,
    *,
    node: str = "",
    thresholds_override: dict[str, float] | None = None,
) -> dict[str, Any]:
    limits = thresholds()
    if thresholds_override:
        limits.update({k: float(v) for k, v in thresholds_override.items()})
    request = {**DEFAULT_NEED, **(need or {})}
    ram_mb = float(request.get("ram_mb", DEFAULT_NEED["ram_mb"]))
    disk_gb = float(request.get("disk_gb", DEFAULT_NEED["disk_gb"]))
    subnet_ips = float(request.get("subnet_ips", DEFAULT_NEED["subnet_ips"]))
    reasons: list[str] = []
    evidence: dict[str, Any] = {"node": node, "request": request, "thresholds": limits}

    memory = snapshot.get("memory") if isinstance(snapshot.get("memory"), dict) else {}
    total_mb = float(memory.get("total", 0) or 0) / MIB
    available_mb = float(memory.get("available", 0) or 0) / MIB
    used_mb = max(0.0, total_mb - available_mb) if total_mb else float(memory.get("used", 0) or 0) / MIB
    ram_ok = True
    if total_mb <= 0:
        ram_ok = False
        reasons.append("memory_metrics_missing")
    else:
        if available_mb < ram_mb + limits["min_free_ram_mb"]:
            ram_ok = False
            reasons.append("ram_insufficient")
        projected_pct = (used_mb + ram_mb) / total_mb * 100.0
        if projected_pct > limits["max_ram_pct"]:
            ram_ok = False
            reasons.append("ram_projected_pct_exceeded")
    evidence["memory"] = {
        "total_mb": round(total_mb, 1), "available_mb": round(available_mb, 1),
        "used_mb": round(used_mb, 1), "required_mb": ram_mb,
        "min_free_mb": limits["min_free_ram_mb"],
        "projected_pct": round((used_mb + ram_mb) / total_mb * 100.0, 1) if total_mb else None,
    }

    disk = snapshot.get("disk_root") if isinstance(snapshot.get("disk_root"), dict) else {}
    disk_total_gb = float(disk.get("size", 0) or 0) / GIB
    disk_avail_gb = float(disk.get("avail", 0) or 0) / GIB
    disk_used_gb = max(0.0, disk_total_gb - disk_avail_gb) if disk_total_gb else float(disk.get("used", 0) or 0) / GIB
    disk_ok = True
    if disk_total_gb <= 0:
        disk_ok = False
        reasons.append("disk_metrics_missing")
    else:
        if disk_avail_gb < disk_gb + limits["min_free_disk_gb"]:
            disk_ok = False
            reasons.append("disk_insufficient")
        projected_disk_pct = (disk_used_gb + disk_gb) / disk_total_gb * 100.0
        if projected_disk_pct > limits["max_disk_pct"]:
            disk_ok = False
            reasons.append("disk_projected_pct_exceeded")
    evidence["disk"] = {
        "total_gb": round(disk_total_gb, 2), "avail_gb": round(disk_avail_gb, 2),
        "required_gb": disk_gb, "min_free_gb": limits["min_free_disk_gb"],
        "projected_pct": round((disk_used_gb + disk_gb) / disk_total_gb * 100.0, 1)
        if disk_total_gb else None,
    }

    subnets = parse_bridge_subnets(snapshot.get("ips", "")) if isinstance(snapshot.get("ips"), str) else []
    free_ips = float(sum(item["usable"] for item in subnets))
    headroom = free_ips * limits["subnet_headroom_pct"] / 100.0
    subnet_ok = True
    if subnet_ips > 0:
        if not subnets:
            subnet_ok = False
            reasons.append("subnet_metrics_missing")
        elif free_ips - headroom < subnet_ips:
            subnet_ok = False
            reasons.append("subnet_ips_insufficient")
    evidence["subnet"] = {
        "bridges": subnets, "free_ips_estimate": int(free_ips),
        "headroom_ips": int(headroom), "required_ips": int(subnet_ips),
    }

    verdict = "allow" if not reasons else "deny"
    return {
        "ok": True,
        "verdict": verdict,
        "allowed": verdict == "allow",
        "reasons": reasons,
        "evidence": evidence,
        "checked_at": now_utc(),
    }


def check_node(
    con: sqlite3.Connection,
    node: str,
    need: dict[str, Any] | None = None,
    *,
    project_slug: str = "",
    stage_code: str = "",
    record: bool = True,
) -> dict[str, Any]:
    """Capacity check against the latest ``node_metrics_cache`` snapshot."""
    ensure_schema(con)
    row = con.execute(
        "SELECT node,payload,updated_at,ok FROM node_metrics_cache WHERE node=?", (node,)
    ).fetchone()
    if not row:
        result = {
            "ok": True, "verdict": "deny", "allowed": False,
            "reasons": ["node_metrics_missing"], "evidence": {"node": node},
            "checked_at": now_utc(),
        }
    else:
        try:
            payload = json.loads(row["payload"] or "{}")
        except Exception:
            payload = {}
        result = check_capacity(payload, need, node=node)
        result["metrics_updated_at"] = row["updated_at"]
    if record:
        with con:
            cur = con.execute(
                "INSERT INTO capacity_checks(created_at,node,project_slug,stage_code,request_json,"
                "verdict,reasons_json,evidence_json) VALUES(?,?,?,?,?,?,?,?)",
                (result["checked_at"], node, project_slug, stage_code,
                 json.dumps(need or DEFAULT_NEED), result["verdict"],
                 json.dumps(result["reasons"]), json.dumps(result["evidence"])[:20000]),
            )
            result["check_id"] = cur.lastrowid
    return result


def check_slot(
    con: sqlite3.Connection,
    node: str,
    *,
    project_slug: str = "",
    stage_code: str = "W",
    services: int = 1,
    ram_mb_per_service: float = 256,
    disk_gb: float = 1,
    subnet_ips: int | None = None,
) -> dict[str, Any]:
    """Capacity check before creating a preview slot (defaults per service)."""
    services = max(1, int(services))
    need = {
        "ram_mb": ram_mb_per_service * services,
        "disk_gb": disk_gb,
        "subnet_ips": int(subnet_ips if subnet_ips is not None else services),
    }
    return check_node(con, node, need, project_slug=project_slug, stage_code=stage_code)
