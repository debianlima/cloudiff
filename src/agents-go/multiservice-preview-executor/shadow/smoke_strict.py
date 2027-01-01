#!/usr/bin/env python3
"""End-to-end smoke of the cutover gate at binary level.

Starts the fake engine plus the real Go binary twice:

  1. with CLOUDIF_PREVIEW_STRICT_PAYLOAD=1 — a payload carrying a u47 extension
     (`runtime_variables`) must be refused with 422 unsupported_contract_field
     and must not create a network or a container;
  2. without it — the same payload is accepted (legacy behaviour) and the drift
     counter cloudiff_executor_unsupported_payload_fields_total{field} appears
     in /metrics.

No daemon, no image, no registry, no secret. Everything is 127.0.0.1/ephemeral.
"""
from __future__ import annotations

import hashlib
import http.client
import json
import os
import subprocess
import sys
import time
from pathlib import Path

SHADOW = Path(__file__).resolve().parent
OUT = SHADOW / "out"
TOKEN = "smoke-token-not-a-secret"
PROJECT = "project-a"
REVISION = 3


def sha(text) -> str:
    if isinstance(text, bytes):
        return hashlib.sha256(text).hexdigest()
    return hashlib.sha256(text.encode()).hexdigest()


ARCHIVE = sha("archive:canonical")
PLAN = sha("plan:canonical")


def free_port() -> int:
    import socket

    sock = socket.socket()
    sock.bind(("127.0.0.1", 0))
    port = sock.getsockname()[1]
    sock.close()
    return port


def call(port: int, method: str, path: str, body: bytes | None = None,
         token: bool = True, headers: dict | None = None):
    conn = http.client.HTTPConnection("127.0.0.1", port, timeout=120)
    sent = dict(headers or {})
    if token:
        sent["Authorization"] = "Bearer " + TOKEN
    if body is not None:
        sent.setdefault("Content-Type", "application/json")
    try:
        conn.request(method, path, body=body, headers=sent)
        response = conn.getresponse()
        return response.status, response.read()
    finally:
        conn.close()


def wait(port: int, attempts: int = 100) -> None:
    for _ in range(attempts):
        try:
            status, _ = call(port, "GET", "/healthz", token=False)
            if status == 200:
                return
        except OSError:
            pass
        time.sleep(0.1)
    raise SystemExit("executor did not become healthy")


def payload(service: str, preview_id: str, *, extension: bool) -> dict:
    body = {
        "preview_id": preview_id,
        "project_slug": PROJECT,
        "build_job_id": "build_" + sha("build:" + preview_id)[:24],
        "plan_digest": PLAN,
        "config_revision": REVISION,
        "archive_sha256": ARCHIVE,
        "applications": [{
            "service": service,
            "image_id": "sha256:" + sha("image:" + service),
            "application_digest": sha("application:" + service),
            "port": 8080,
        }],
        "routes": [{"pathPrefix": "/", "service": service}],
        "ttl_seconds": 600,
    }
    if extension:
        body["runtime_variables"] = {"API_URL": "http://api:3000"}
    return body


def main() -> int:
    work = OUT / "smoke"
    work.mkdir(parents=True, exist_ok=True)
    seed = work / "seed.json"
    images = [{
        "id": "sha256:" + sha("image:svc1"),
        "user": "app",
        "labels": {
            "org.cloudiff.kind": "application",
            "org.cloudiff.project": PROJECT,
            "org.cloudiff.service": "svc1",
            "org.cloudiff.config-revision": str(REVISION),
            "org.cloudiff.archive-sha256": ARCHIVE,
            "org.cloudiff.application-digest": sha("application:svc1"),
        },
    }]
    seed.write_text(json.dumps({"images": images}))

    engine_port = free_port()
    engine_log = open(work / "engine.log", "wb")
    engine = subprocess.Popen([str(OUT / "shadowengine.exe"), "-addr", f"127.0.0.1:{engine_port}",
                               "-seed", str(seed)], stdout=subprocess.PIPE, stderr=engine_log, text=True)
    if not engine.stdout.readline().startswith("SHADOW_ENGINE_READY"):
        raise SystemExit("fake engine did not start")

    failures: list[str] = []
    executor = None
    try:
        for strict in (True, False):
            port = free_port()
            env = os.environ.copy()
            env.update({
                "CLOUDIF_MULTISERVICE_PREVIEW_EXECUTOR_HOST": "127.0.0.1",
                "CLOUDIF_MULTISERVICE_PREVIEW_EXECUTOR_PORT": str(port),
                "CLOUDIF_PREVIEW_EXECUTOR_TOKEN": TOKEN,
                "CLOUDIF_PREVIEW_EXECUTOR_STATE": str(work / f"previews-{'strict' if strict else 'lenient'}.json"),
                "DOCKER_HOST": f"tcp://127.0.0.1:{engine_port}",
                "CLOUDIF_PREVIEW_PROBE_TIMEOUT_SECONDS": "10",
                "CLOUDIF_PREVIEW_EXPIRE_INTERVAL_SECONDS": "3600",
                "CLOUDIF_PREVIEW_MAX_CONCURRENT_CREATES": "0",
                "CLOUDIF_PREVIEW_STRICT_PAYLOAD": "1" if strict else "0",
            })
            log = open(work / f"executor-{'strict' if strict else 'lenient'}.log", "wb")
            executor = subprocess.Popen([str(OUT / "executor.exe")], env=env,
                                        stdout=log, stderr=log, stdin=subprocess.DEVNULL)
            wait(port)

            drift_id = "pv_" + sha("drift:" + str(strict))[:24]
            status, raw = call(port, "POST", "/v1/previews",
                               json.dumps(payload("svc1", drift_id, extension=True)).encode())
            body = json.loads(raw or b"{}")
            code = (body.get("error") or {}).get("code")
            if strict:
                print(f"strict   drift payload -> {status} {code}")
                if status != 422 or code != "unsupported_contract_field":
                    failures.append(f"strict mode answered {status} {code}, want 422 unsupported_contract_field")
                fields = (body.get("error") or {}).get("detail", {}).get("fields")
                if fields != ["runtime_variables"]:
                    failures.append(f"strict mode detail.fields = {fields!r}")
                _, state = call(engine_port, "GET", "/__state", token=False)
                if json.loads(state)["containers"]:
                    failures.append("strict mode created docker resources")
            else:
                print(f"lenient  drift payload -> {status} {code}")
                if status != 201:
                    failures.append(f"lenient mode answered {status}, want 201 (legacy ignores unknown keys)")
                status, raw = call(port, "GET", "/metrics", token=False)
                if b'cloudiff_executor_unsupported_payload_fields_total{field="runtime_variables"} 1' not in raw:
                    failures.append("drift counter not exposed by /metrics")

            clean_id = "pv_" + sha("clean:" + str(strict))[:24]
            status, raw = call(port, "POST", "/v1/previews",
                               json.dumps(payload("svc1", clean_id, extension=False)).encode())
            print(f"{'strict  ' if strict else 'lenient '} clean payload -> {status}")
            if status != 201:
                failures.append(f"clean payload answered {status}: {raw[:200]!r}")

            executor.terminate()
            executor.wait(timeout=15)
            executor = None
    finally:
        if executor is not None and executor.poll() is None:
            executor.kill()
        engine.terminate()
        try:
            engine.wait(timeout=5)
        except subprocess.TimeoutExpired:
            engine.kill()

    print()
    if failures:
        print("SMOKE FAIL")
        for failure in failures:
            print("  -", failure)
        return 2
    print("SMOKE OK: strict refuses the u47 extension before effects; lenient keeps legacy behaviour and counts the drift")
    return 0


if __name__ == "__main__":
    sys.exit(main())
