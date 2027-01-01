#!/usr/bin/env python3
"""Coleta o estado dos containers Docker e publica metricas Prometheus no
collector textfile do node_exporter (/var/lib/prometheus/node-exporter).

Saida atomica em /var/lib/prometheus/node-exporter/cloudiff_docker.prom.
Executado como root por cloudiff-docker-metrics.timer (30 s).
"""
import http.client
import json
import os
import socket
import sys
import time
from datetime import datetime, timezone

SOCK = "/var/run/docker.sock"
OUT = "/var/lib/prometheus/node-exporter/cloudiff_docker.prom"
TMP = OUT + ".tmp"


class UnixHTTPConnection(http.client.HTTPConnection):
    def __init__(self, path, timeout=10):
        super().__init__("localhost", timeout=timeout)
        self.unix_path = path

    def connect(self):
        sock = socket.socket(socket.AF_UNIX, socket.SOCK_STREAM)
        sock.settimeout(self.timeout)
        sock.connect(self.unix_path)
        self.sock = sock


def api_get(path):
    conn = UnixHTTPConnection(SOCK)
    try:
        conn.request("GET", path, headers={"Host": "localhost"})
        resp = conn.getresponse()
        body = resp.read()
        if resp.status != 200:
            raise RuntimeError("docker api %s -> HTTP %s" % (path, resp.status))
        return json.loads(body)
    finally:
        conn.close()


def esc(value):
    return (
        str(value)
        .replace("\\", "\\\\")
        .replace('"', '\\"')
        .replace("\n", "\\n")
    )


def parse_started(value):
    if not value or value.startswith("0001-01-01"):
        return 0.0
    raw = value.rstrip("Z")
    try:
        if "." in raw:
            head, frac = raw.split(".", 1)
            raw = head + "." + frac[:6]
            dt = datetime.strptime(raw, "%Y-%m-%dT%H:%M:%S.%f")
        else:
            dt = datetime.strptime(raw, "%Y-%m-%dT%H:%M:%S")
        return dt.replace(tzinfo=timezone.utc).timestamp()
    except ValueError:
        return 0.0


def health_from_status(status):
    if "(healthy)" in status:
        return "healthy"
    if "(unhealthy)" in status:
        return "unhealthy"
    if "(health: starting)" in status:
        return "starting"
    return "none"


def main():
    containers = api_get("/containers/json?all=1")
    now = time.time()
    total = len(containers)
    by_state = {}
    by_health = {}
    rows = []

    for item in containers:
        names = item.get("Names") or ["/?"]
        name = names[0].lstrip("/")
        image = item.get("Image", "")
        state = item.get("State", "unknown")
        health = health_from_status(item.get("Status", ""))
        started = 0.0

        if state == "running":
            try:
                info = api_get("/containers/%s/json" % item["Id"])
                state_info = info.get("State", {}) or {}
                hstatus = (state_info.get("Health") or {}).get("Status")
                if hstatus:
                    health = hstatus
                started = parse_started(state_info.get("StartedAt", ""))
            except Exception:
                pass

        by_state[state] = by_state.get(state, 0) + 1
        by_health[health] = by_health.get(health, 0) + 1
        uptime = max(0, int(now - started)) if started else 0
        rows.append((name, image, state, health, uptime))

    rows.sort(key=lambda row: row[0])

    out = []
    out.append("# HELP cloudiff_docker_containers_total Total de containers conhecidos pelo Docker.")
    out.append("# TYPE cloudiff_docker_containers_total gauge")
    out.append("cloudiff_docker_containers_total %d" % total)

    out.append("# HELP cloudiff_docker_containers Containers Docker por estado.")
    out.append("# TYPE cloudiff_docker_containers gauge")
    for state in sorted(by_state):
        out.append('cloudiff_docker_containers{state="%s"} %d' % (esc(state), by_state[state]))

    out.append("# HELP cloudiff_docker_containers_health Containers Docker por saude (healthcheck).")
    out.append("# TYPE cloudiff_docker_containers_health gauge")
    for health in sorted(set(list(by_health.keys()) + ["healthy", "unhealthy", "starting", "none"])):
        out.append('cloudiff_docker_containers_health{health="%s"} %d' % (esc(health), by_health.get(health, 0)))

    out.append("# HELP cloudiff_docker_container_uptime_seconds Uptime do container em segundos (labels: container, image, state, health).")
    out.append("# TYPE cloudiff_docker_container_uptime_seconds gauge")
    for name, image, state, health, uptime in rows:
        out.append(
            'cloudiff_docker_container_uptime_seconds{container="%s",image="%s",state="%s",health="%s"} %d'
            % (esc(name), esc(image), esc(state), esc(health), uptime)
        )

    out.append("# HELP cloudiff_docker_collector_last_run_timestamp_seconds Timestamp da ultima coleta bem-sucedida.")
    out.append("# TYPE cloudiff_docker_collector_last_run_timestamp_seconds gauge")
    out.append("cloudiff_docker_collector_last_run_timestamp_seconds %d" % int(now))
    out.append("")

    payload = "\n".join(out)
    with open(TMP, "w", encoding="utf-8") as fh:
        fh.write(payload)
        fh.flush()
        os.fsync(fh.fileno())
    os.chmod(TMP, 0o644)
    os.replace(TMP, OUT)


if __name__ == "__main__":
    try:
        main()
    except Exception as exc:  # noqa: BLE001
        sys.stderr.write("cloudiff-docker-metrics: %s\n" % exc)
        sys.exit(1)
