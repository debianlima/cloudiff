#!/usr/bin/env python3
"""Shadow equivalence harness: Go executor vs the Python reference.

The Go binary and the unmodified Python reference
(cloudif-multiservice-preview-executor.py) are started side by side, each
against its own fake Docker engine, and driven with the same sanitized case
matrix. For every case the harness compares:

  * HTTP status, selected headers and the parsed JSON body (timestamps
    normalized, internal paths ignored per case);
  * the Docker effects the case produced (container names, labels, network,
    hardened flags, loopback-only port binding, aliases).

Declared differences from CONTRACT.md §9 are annotated per case. A difference
in a non-declared case is a hard failure, and so is a Go response that does
not match the contract expectation pinned in the case.

No secret, no production host, no real Docker daemon is involved: the engines
are in-process fakes that only bind 127.0.0.1 ephemeral ports.
"""
from __future__ import annotations

import argparse
import hashlib
import http.client
import json
import os
import shutil
import signal
import socket
import sqlite3
import subprocess
import sys
import time
from pathlib import Path

SHADOW = Path(__file__).resolve().parent
MODULE = SHADOW.parent
OUT = SHADOW / "out"
REFERENCE = Path(os.environ.get(
    "CLOUDIF_PREVIEW_REFERENCE",
    r"E:/pgh-work/repos/cloudiff-work/components/runtime/current-apps/"
    r"multiservice-preview-executor-current/cloudif-multiservice-preview-executor.py",
))
TOKEN = "shadow-token-not-a-secret"
PROJECT = "project-a"
REVISION = 3
TTL = 900


def sha(text: str) -> str:
    return hashlib.sha256(text.encode()).hexdigest()


PLAN = sha("plan:canonical")
ARCHIVE = sha("archive:canonical")


def image_id(service: str) -> str:
    return "sha256:" + sha("image:" + service)


def app_digest(service: str) -> str:
    return sha("application:" + service)


def labels_for(service: str, *, project: str = PROJECT, revision: int = REVISION) -> dict:
    return {
        "org.cloudiff.kind": "application",
        "org.cloudiff.project": project,
        "org.cloudiff.service": service,
        "org.cloudiff.config-revision": str(revision),
        "org.cloudiff.archive-sha256": ARCHIVE,
        "org.cloudiff.application-digest": app_digest(service),
    }


SERVICES = [f"svc{i}" for i in range(1, 17)]
PORTS = {name: 8000 + index for index, name in enumerate(SERVICES, start=1)}

# Images seeded in both engines: one valid image per service, plus the proof
# images used by the label/user policy cases.
SEEDED_SERVICES = SERVICES + ["web", "api", "rooted"]
SEED_IMAGES = []
for _name in SEEDED_SERVICES:
    SEED_IMAGES.append({"id": image_id(_name), "user": "app", "labels": labels_for(_name)})


def service(name: str, *, port: int | None = None, healthcheck: str | None = None,
            image: str | None = None, digest: str | None = None) -> dict:
    item = {
        "service": name,
        "image_id": image or image_id(name),
        "application_digest": digest or app_digest(name),
        "port": port if port is not None else PORTS.get(name, 8080),
    }
    if healthcheck is not None:
        item["healthcheck"] = healthcheck
    return item


def preview_id_for(case_id: str) -> str:
    return "pv_" + sha("case:" + case_id)[:24]


def plan(services: list[dict], routes: list[dict] | None = None, *,
         case_id: str, preview_id: str | None = None, ttl: int | None = TTL,
         revision: int | None = REVISION, plan_digest: str | None = None,
         extra: dict | None = None) -> dict:
    payload = {
        "preview_id": preview_id or preview_id_for(case_id),
        "project_slug": PROJECT,
        "build_job_id": "build_" + sha("build:" + case_id)[:24],
        "plan_digest": plan_digest or PLAN,
        "config_revision": revision if revision is not None else REVISION,
        "archive_sha256": ARCHIVE,
        "applications": services,
        "routes": routes if routes is not None else [{"pathPrefix": "/", "service": services[0]["service"]}],
    }
    if ttl is not None:
        payload["ttl_seconds"] = ttl
    if extra:
        payload.update(extra)
    return payload


# --------------------------------------------------------------------------
# case matrix
# --------------------------------------------------------------------------
def build_cases() -> list[dict]:
    cases: list[dict] = []

    def add(item: dict) -> None:
        cases.append(item)

    # --- protocol basics ---------------------------------------------------
    add({"id": "health-initial", "method": "GET", "path": "/health", "token": False,
         "desc": "legacy /health without auth"})
    add({"id": "unauthorized-create", "method": "POST", "path": "/v1/previews",
         "token": False, "json": plan([service("svc1")], case_id="unauthorized-create"),
         "expect": {"status": 401, "error": "unauthorized"}, "declared": "9.15",
         "desc": "create without Bearer"})
    add({"id": "not-found", "method": "GET", "path": "/nope",
         "expect": {"status": 404, "error": "not_found"}, "declared": "9.15",
         "desc": "unknown route with a valid token"})

    # --- happy path: 1 service --------------------------------------------
    one = plan([service("svc1")], case_id="create-1svc")
    add({"id": "create-1svc", "method": "POST", "path": "/v1/previews", "json": one,
         "expect": {"status": 201, "json": {
             "ok": True, "status": "running", "idempotent": False,
             "preview_id": one["preview_id"], "ttl_seconds": TTL,
             "network_internal": True, "ports_loopback_only": True,
             "read_only": True, "capabilities_dropped": True,
             "secrets_included": False}},
         "effects": True, "desc": "single-service preview"})
    add({"id": "status-1svc", "method": "GET",
         "path": "/v1/previews/{create-1svc}",
         "expect": {"status": 200, "json": {"status": "running", "error": {}}},
         "desc": "status of the single-service preview"})
    add({"id": "create-1svc-replay", "method": "POST", "path": "/v1/previews", "json": one,
         "expect": {"status": 201, "json": {"idempotent": True, "status": "running"}},
         "desc": "idempotent replay of the same plan"})
    add({"id": "create-1svc-conflict", "method": "POST", "path": "/v1/previews",
         "json": dict(one, plan_digest=sha("other-plan")),
         "expect": {"status": 409, "error": "preview_id_conflict"},
         "desc": "same preview_id, different plan"})
    add({"id": "proxy-echo", "method": "GET",
         "path": "/v1/proxy/{create-1svc}/echo?x=1&y=two",
         "headers": {"Accept": "application/json", "Cookie": "cloudif-app-session=leak",
                     "Authorization": "Bearer client-secret", "X-Should-Not-Arrive": "1",
                     "User-Agent": "shadow-harness/1"},
         "expect": {"status": 200, "json": {"method": "GET", "path": "/echo", "query": "x=1&y=two"},
                    "json_paths": {"headers.accept": "application/json",
                                   "headers.user-agent": "shadow-harness/1",
                                   "headers.x-forwarded-prefix": "/cloudiff/portal/preview/{preview_id}"},
                    "absent_paths": ["headers.cookie", "headers.authorization",
                                     "headers.x-should-not-arrive"]},
         "desc": "proxy GET: query preserved, cookie/authorization/client headers filtered"})
    add({"id": "proxy-post-body", "method": "POST",
         "path": "/v1/proxy/{create-1svc}/echo", "body": b"hello-shadow",
         "headers": {"Content-Type": "text/plain", "User-Agent": "shadow-harness/1"},
         "expect": {"status": 200, "json": {"method": "POST", "body": "hello-shadow", "received": 12}},
         "desc": "proxy POST body relay"})
    add({"id": "proxy-head", "method": "HEAD", "path": "/v1/proxy/{create-1svc}/echo",
         "expect": {"status": 200, "headers": {"content-length": "0"}},
         "desc": "proxied HEAD has no body and Content-Length 0"})
    add({"id": "proxy-cookie-response", "method": "GET",
         "path": "/v1/proxy/{create-1svc}/cookie",
         "expect": {"status": 200, "headers": {"cache-control": "max-age=60"},
                    "absent_headers": ["set-cookie", "x-upstream-only"]},
         "desc": "upstream Set-Cookie dropped, Cache-Control preserved"})
    add({"id": "proxy-redirect", "method": "GET",
         "path": "/v1/proxy/{create-1svc}/redirect",
         "declared": "9.3", "desc": "3xx relayed to the client instead of followed"})
    add({"id": "proxy-too-large", "method": "GET",
         "path": "/v1/proxy/{create-1svc}/big",
         "expect": {"status": 502, "error": "preview_response_too_large"},
         "desc": "upstream body above 2 MiB"})
    add({"id": "proxy-unknown-preview", "method": "GET",
         "path": "/v1/proxy/" + preview_id_for("never-created") + "/",
         "expect": {"status": 404, "error": "preview_not_running"},
         "desc": "proxy for an unknown preview"})

    # --- 2 services, 3 routes ---------------------------------------------
    two = plan(
        [service("web", port=8080, healthcheck="/healthz"), service("api", port=9000)],
        routes=[
            {"pathPrefix": "/", "service": "web"},
            {"pathPrefix": "/api/", "service": "api", "stripPrefix": True},
            {"pathPrefix": "/api/v2", "service": "api"},
        ],
        case_id="create-2svc",
    )
    add({"id": "create-2svc", "method": "POST", "path": "/v1/previews", "json": two,
         "expect": {"status": 201, "json": {"status": "running"}},
         "effects": True, "desc": "two services, three routes, stripPrefix"})
    add({"id": "status-2svc", "method": "GET", "path": "/v1/previews/{create-2svc}",
         "expect": {"status": 200, "json": {"status": "running", "config_revision": REVISION}},
         "desc": "status of the two-service preview"})
    add({"id": "proxy-strip", "method": "GET",
         "path": "/v1/proxy/{create-2svc}/api/v2/echo?keep=1",
         "headers": {"User-Agent": "shadow-harness/1"},
         "expect": {"status": 200, "raw_text": "ok:/api/v2/echo"},
         "desc": "longest prefix wins (/api/v2 beats /api, no strip)"})
    add({"id": "proxy-strip-prefix", "method": "GET",
         "path": "/v1/proxy/{create-2svc}/api/echo", "headers": {"User-Agent": "shadow-harness/1"},
         "expect": {"status": 200, "json": {"path": "/echo"}},
         "desc": "stripPrefix removes /api before the upstream"})

    # --- 16 services (contract ceiling) -----------------------------------
    many = plan([service(name) for name in SERVICES], case_id="create-16svc")
    add({"id": "create-16svc", "method": "POST", "path": "/v1/previews", "json": many,
         "expect": {"status": 201}, "effects": True, "desc": "16 services (maximum)"})
    add({"id": "status-16svc", "method": "GET", "path": "/v1/previews/{create-16svc}",
         "expect": {"status": 200}, "desc": "status of the 16-service preview"})

    # --- validation matrix ------------------------------------------------
    add({"id": "invalid-17svc", "method": "POST", "path": "/v1/previews",
         "json": plan([service(name) for name in SERVICES] + [service("svc17")], case_id="invalid-17svc"),
         "expect": {"status": 422, "error": "invalid_applications"},
         "desc": "17 services is above the ceiling"})
    add({"id": "invalid-0svc", "method": "POST", "path": "/v1/previews",
         "json": plan([], routes=[{"pathPrefix": "/", "service": "svc1"}], case_id="invalid-0svc"),
         "expect": {"status": 422, "error": "invalid_applications"},
         "desc": "empty applications"})
    add({"id": "missing-fields", "method": "POST", "path": "/v1/previews",
         "json": {"preview_id": preview_id_for("missing-fields")},
         "expect": {"status": 400, "error": "required_field_missing"},
         "desc": "required fields missing"})
    add({"id": "invalid-preview-id", "method": "POST", "path": "/v1/previews",
         "json": plan([service("svc1")], case_id="invalid-preview-id", preview_id="pv_NOT_HEX"),
         "expect": {"status": 400, "error": "invalid_preview_id"}, "desc": "preview_id grammar"})
    add({"id": "invalid-slug", "method": "POST", "path": "/v1/previews",
         "json": dict(plan([service("svc1")], case_id="invalid-slug"), project_slug="Projeto A"),
         "expect": {"status": 400, "error": "invalid_project_slug"}, "desc": "project_slug grammar"})
    add({"id": "invalid-build-job", "method": "POST", "path": "/v1/previews",
         "json": dict(plan([service("svc1")], case_id="invalid-build-job"), build_job_id="bld_1"),
         "expect": {"status": 400, "error": "invalid_build_job_id"}, "desc": "build_job_id grammar"})
    add({"id": "invalid-digest", "method": "POST", "path": "/v1/previews",
         "json": dict(plan([service("svc1")], case_id="invalid-digest"), plan_digest="abc"),
         "expect": {"status": 400, "error": "invalid_digest"}, "desc": "plan_digest grammar"})
    add({"id": "invalid-ttl-low", "method": "POST", "path": "/v1/previews",
         "json": plan([service("svc1")], case_id="invalid-ttl-low", ttl=299),
         "expect": {"status": 400, "error": "invalid_ttl"}, "desc": "ttl 299"})
    add({"id": "invalid-ttl-high", "method": "POST", "path": "/v1/previews",
         "json": plan([service("svc1")], case_id="invalid-ttl-high", ttl=7201),
         "expect": {"status": 400, "error": "invalid_ttl"}, "desc": "ttl 7201"})
    add({"id": "invalid-revision-zero", "method": "POST", "path": "/v1/previews",
         "json": plan([service("svc1")], case_id="invalid-revision-zero", revision=0),
         "expect": {"status": 422, "error": "configuration_required"},
         "desc": "config_revision below 1"})
    add({"id": "duplicate-service", "method": "POST", "path": "/v1/previews",
         "json": plan([service("svc1"), service("svc1")], case_id="duplicate-service"),
         "expect": {"status": 422, "error": "invalid_service_name"},
         "desc": "duplicate service name"})
    add({"id": "invalid-port-low", "method": "POST", "path": "/v1/previews",
         "json": plan([service("svc1", port=1023)], case_id="invalid-port-low"),
         "expect": {"status": 422, "error": "invalid_container_port"}, "desc": "port 1023"})
    add({"id": "invalid-port-high", "method": "POST", "path": "/v1/previews",
         "json": plan([service("svc1", port=65536)], case_id="invalid-port-high"),
         "expect": {"status": 422, "error": "invalid_container_port"}, "desc": "port 65536"})
    add({"id": "invalid-healthcheck", "method": "POST", "path": "/v1/previews",
         "json": plan([service("svc1", healthcheck="healthz")], case_id="invalid-healthcheck"),
         "expect": {"status": 422, "error": "invalid_healthcheck"},
         "desc": "healthcheck without a leading slash"})
    add({"id": "invalid-healthcheck-dotdot", "method": "POST", "path": "/v1/previews",
         "json": plan([service("svc1", healthcheck="/../etc/passwd")], case_id="invalid-healthcheck-dotdot"),
         "expect": {"status": 422, "error": "invalid_healthcheck"}, "desc": "healthcheck with .."})
    add({"id": "no-root-route", "method": "POST", "path": "/v1/previews",
         "json": plan([service("svc1")], routes=[{"pathPrefix": "/app", "service": "svc1"}],
                      case_id="no-root-route"),
         "expect": {"status": 422, "error": "root_route_required"}, "desc": "routes without /"})
    add({"id": "duplicate-route", "method": "POST", "path": "/v1/previews",
         "json": plan([service("svc1")],
                      routes=[{"pathPrefix": "/", "service": "svc1"},
                              {"pathPrefix": "/app", "service": "svc1"},
                              {"pathPrefix": "/app/", "service": "svc1"}],
                      case_id="duplicate-route"),
         "expect": {"status": 422, "error": "duplicate_route"},
         "desc": "duplicate route after trailing-slash normalization"})
    add({"id": "route-unknown-service", "method": "POST", "path": "/v1/previews",
         "json": plan([service("svc1")],
                      routes=[{"pathPrefix": "/", "service": "nope"}],
                      case_id="route-unknown-service"),
         "expect": {"status": 422, "error": "route_service_not_found"},
         "desc": "route pointing at a missing service"})
    add({"id": "invalid-route-prefix", "method": "POST", "path": "/v1/previews",
         "json": plan([service("svc1")],
                      routes=[{"pathPrefix": "/", "service": "svc1"},
                              {"pathPrefix": "//x", "service": "svc1"}],
                      case_id="invalid-route-prefix"),
         "expect": {"status": 422, "error": "invalid_route_prefix"}, "desc": "route with //"})
    add({"id": "applications-not-list", "method": "POST", "path": "/v1/previews",
         "json": dict(plan([service("svc1")], case_id="applications-not-list"), applications={"svc1": {}}),
         "expect": {"status": 422, "error": "invalid_applications"},
         "desc": "applications is not an array"})
    add({"id": "application-not-object", "method": "POST", "path": "/v1/previews",
         "json": dict(plan([service("svc1")], case_id="application-not-object"), applications=["svc1"]),
         "expect": {"status": 422, "error": "invalid_application"},
         "desc": "application item is not an object"})
    add({"id": "body-not-object", "method": "POST", "path": "/v1/previews",
         "json": [1, 2, 3], "expect": {"status": 400, "error": "invalid_request"},
         "desc": "JSON array instead of object"})
    add({"id": "invalid-json", "method": "POST", "path": "/v1/previews",
         "raw_body": b'{"preview_id":', "declared": "9.1",
         "desc": "malformed JSON (Python raises, Go answers 400)"})
    add({"id": "empty-body", "method": "POST", "path": "/v1/previews",
         "raw_body": b"", "expect": {"status": 400, "error": "required_field_missing"},
         "desc": "empty body"})
    add({"id": "oversized-body", "method": "POST", "path": "/v1/previews",
         "raw_body": b'{"pad":"' + b"x" * (2 * 1024 * 1024) + b'"}',
         "expect": {"status": 413, "error": "request_too_large"},
         "tolerate_python_status": [0],
         "tolerate_reason": "legacy answers 413 without draining the request body, so the client sees a reset",
         "desc": "body above 2 MiB"})
    add({"id": "string-coercion", "method": "POST", "path": "/v1/previews",
         "json": dict(plan([service("svc1")], case_id="string-coercion"),
                      config_revision="3", ttl_seconds="600"),
         "expect": {"status": 201, "json": {"status": "running"}},
         "desc": "numeric strings accepted for config_revision and ttl_seconds"})
    add({"id": "fractional-port", "method": "POST", "path": "/v1/previews",
         "json": plan([service("svc1", port=8000.5)], case_id="fractional-port"),
         "declared": "9.7", "desc": "fractional port rejected by Go, truncated by Python"})

    # --- image proof ------------------------------------------------------
    add({"id": "image-not-found", "method": "POST", "path": "/v1/previews",
         "json": plan([service("svc1", image="sha256:" + sha("missing-image"))], case_id="image-not-found"),
         "expect": {"status": 404, "error": "image_not_found"}, "declared": "9.14",
         "desc": "unknown image before any side effect"})
    add({"id": "image-label-mismatch", "method": "POST", "path": "/v1/previews",
         "json": plan([service("svc1", image="sha256:" + sha("image:wrong-project"))],
                      case_id="image-label-mismatch"),
         "expect": {"status": 409, "error": "image_label_mismatch"},
         "desc": "image labelled for another project"})
    add({"id": "image-root-user", "method": "POST", "path": "/v1/previews",
         "json": plan([service("rooted")], case_id="image-root-user"),
         "expect": {"status": 409, "error": "image_user_policy_failed"},
         "desc": "image running as root"})

    # --- docker failure ---------------------------------------------------
    add({"id": "docker-run-failure", "method": "POST", "path": "/v1/previews",
         "json": plan([service("svc1")], case_id="docker-run-failure"),
         "expect": {"status": 502, "error": "docker_operation_failed"},
         "ignore": ["detail.error"], "declared": "9.6", "hook": "fail-run",
         "desc": "Engine refusing to start the container"})

    # --- reconciliation, delete, expiry -----------------------------------
    add({"id": "kill-container", "method": "GET", "path": "/health", "token": False,
         "hook": "kill:create-2svc:api", "expect": {"status": 200},
         "ignore": ["previews"],
         "desc": "stop one container of the two-service preview (hook only)"})
    add({"id": "status-after-kill", "method": "GET", "path": "/v1/previews/{create-2svc}",
         "expect": {"status": 200, "json": {"status": "failed"},
                    "json_paths": {"error.code": "preview_container_missing"}},
         "declared": "9.4",
         "desc": "status reconciliation (Go exposes error on the first read)"})
    add({"id": "status-after-kill-again", "method": "GET", "path": "/v1/previews/{create-2svc}",
         "expect": {"status": 200, "json": {"status": "failed"}},
         "desc": "failed is terminal and persisted"})
    add({"id": "proxy-failed-preview", "method": "GET",
         "path": "/v1/proxy/{create-2svc}/echo",
         "expect": {"status": 404, "error": "preview_not_running"},
         "desc": "proxy refuses a non-running preview"})
    add({"id": "delete-failed-preview", "method": "DELETE",
         "path": "/v1/previews/{create-2svc}",
         "expect": {"status": 200, "json": {"status": "deleted"}},
         "desc": "delete of a failed preview"})
    add({"id": "delete-1svc", "method": "DELETE", "path": "/v1/previews/{create-1svc}",
         "expect": {"status": 200, "json": {"status": "deleted", "containersRemoved": 1}},
         "desc": "delete of a running preview"})
    add({"id": "delete-1svc-again", "method": "DELETE", "path": "/v1/previews/{create-1svc}",
         "expect": {"status": 200, "json": {"status": "deleted"}},
         "desc": "delete is idempotent for the terminal row (contract §4.3)"})
    add({"id": "status-unknown", "method": "GET", "path": "/v1/previews/" + preview_id_for("never-created"),
         "expect": {"status": 404, "error": "preview_not_found"}, "desc": "status of an unknown preview"})
    add({"id": "status-bad-id", "method": "GET", "path": "/v1/previews/pv_zzz",
         "expect": {"status": 404, "error": "not_found"}, "declared": "9.15",
         "desc": "status path that fails the id regex"})
    add({"id": "unsupported-method", "method": "PUT", "path": "/v1/previews/{create-16svc}",
         "expect": {"status": 404, "error": "not_found"}, "declared": "9.15",
         "desc": "unsupported method on a known route"})
    add({"id": "options-request", "method": "OPTIONS", "path": "/v1/previews",
         "declared": "9.10", "desc": "OPTIONS: Python answers 501 HTML, Go 404 JSON"})

    # --- TTL --------------------------------------------------------------
    expired = plan([service("svc1")], case_id="create-expiring")
    add({"id": "create-expiring", "method": "POST", "path": "/v1/previews", "json": expired,
         "expect": {"status": 201}, "desc": "preview used by the expiry cases"})
    add({"id": "proxy-expired", "method": "GET",
         "path": "/v1/proxy/{create-expiring}/echo", "hook": "expire:{create-expiring}",
         "expect": {"status": 410, "error": "preview_expired"},
         "desc": "proxy after TTL removes the preview and answers 410"})
    add({"id": "status-expired", "method": "GET", "path": "/v1/previews/{create-expiring}",
         "expect": {"status": 200, "json": {"status": "expired"}}, "declared": "9.4",
         "desc": "expired preview is terminal (Python's expire_loop may persist the reconciliation error)"})
    add({"id": "health-final", "method": "GET", "path": "/health", "token": False,
         "ignore": ["previews"], "desc": "legacy /health after the whole matrix"})
    add({"id": "health-with-query", "method": "GET", "path": "/health?probe=1", "token": False,
         "declared": "9.11", "desc": "/health?query accepted by Go only"})

    return cases


SEED_IMAGES.extend([
    {"id": image_id("rooted"), "user": "0", "labels": labels_for("rooted")},
    {"id": "sha256:" + sha("image:wrong-project"), "user": "app",
     "labels": labels_for("svc1", project="project-b")},
])


# --------------------------------------------------------------------------
# infrastructure
# --------------------------------------------------------------------------
def free_port() -> int:
    sock = socket.socket()
    sock.bind(("127.0.0.1", 0))
    port = sock.getsockname()[1]
    sock.close()
    return port


def wait_http(port: int, path: str = "/health", timeout: float = 20.0) -> bool:
    deadline = time.time() + timeout
    while time.time() < deadline:
        try:
            status, _, _ = request(port, "GET", path, token=False)
            if status in (200, 503):
                return True
        except OSError:
            pass
        time.sleep(0.05)
    return False


def request(port: int, method: str, path: str, *, token: bool = True,
            headers: dict | None = None, body: bytes | None = None):
    conn = http.client.HTTPConnection("127.0.0.1", port, timeout=600)
    sent = {key: value for key, value in (headers or {}).items()}
    if token:
        sent["Authorization"] = "Bearer " + TOKEN
    if body is not None and "content-type" not in {key.lower() for key in sent}:
        sent["Content-Type"] = "application/json"
    try:
        conn.request(method, path, body=body, headers=sent)
        response = conn.getresponse()
        raw = response.read()
        collected: dict[str, str] = {}
        for key, value in response.getheaders():
            collected.setdefault(key.lower(), value)
        return response.status, collected, raw
    finally:
        conn.close()


def engine_control(port: int, method: str, path: str, payload: dict | None = None):
    status, _, raw = request(port, method, path, token=False,
                             headers={"Content-Type": "application/json"},
                             body=None if payload is None else json.dumps(payload).encode())
    if status != 200:
        raise RuntimeError(f"engine {path} -> {status} {raw[:200]!r}")
    return json.loads(raw or b"{}")


class Executor:
    def __init__(self, name: str, port: int, engine_port: int, workdir: Path,
                 kind: str, argv: list[str], env: dict, log_name: str):
        self.name = name
        self.port = port
        self.engine_port = engine_port
        self.workdir = workdir
        self.kind = kind
        self.argv = argv
        self.env = env
        self.log_path = workdir / log_name
        self.proc: subprocess.Popen | None = None
        self.state_path = env.get("CLOUDIF_PREVIEW_EXECUTOR_STATE") or env.get("CLOUDIF_PREVIEW_EXECUTOR_DB")

    def start(self) -> None:
        log = open(self.log_path, "ab", buffering=0)
        self.proc = subprocess.Popen(self.argv, cwd=str(self.workdir), env=self.env,
                                     stdout=log, stderr=log, stdin=subprocess.DEVNULL)
        if not wait_http(self.port):
            raise RuntimeError(f"{self.name}: did not become healthy (see {self.log_path})")

    def stop(self) -> None:
        if self.proc and self.proc.poll() is None:
            self.proc.terminate()
            try:
                self.proc.wait(timeout=10)
            except subprocess.TimeoutExpired:
                self.proc.kill()
                self.proc.wait(timeout=10)
        self.proc = None


def effect_spec(state: dict, preview_id: str) -> dict:
    prefix = "cloudif-" + preview_id.replace("_", "-") + "-"
    network_name = "cloudif-" + preview_id.replace("_", "-")
    containers = []
    for item in sorted(state.get("containers", []), key=lambda entry: entry["name"]):
        if not item["name"].startswith(prefix):
            continue
        containers.append({
            "name": item["name"],
            "image": item["image"],
            "labels": item.get("labels") or {},
            "network": item["network"],
            "alias": item["alias"],
            "container_port": item["container_port"],
            "exposed_ports": item.get("exposed_ports") or [],
            "host_ip": item["host_ip"],
            "host_port_is_ephemeral": bool(item["host_port"]) and item["host_port"] > 0,
            "read_only": item["read_only"],
            "cap_drop": item.get("cap_drop") or [],
            "security_opt": item.get("security_opt") or [],
            "pids_limit": item["pids_limit"],
            "memory": item["memory"],
            "nano_cpus": item["nano_cpus"],
            "restart": item["restart"],
            "tmpfs": item.get("tmpfs") or {},
            "running": item["running"],
        })
    networks = [dict(name=item["name"], driver=item["driver"], internal=item["internal"],
                     labels=item.get("labels") or {})
                for item in state.get("networks", []) if item["name"] == network_name]
    return {"containers": containers, "networks": networks}


# --------------------------------------------------------------------------
# comparison helpers
# --------------------------------------------------------------------------
TS_KEYS = {"created_at", "expires_at", "updated_at", "deleted_at"}
HEADER_KEYS = ["content-type", "cache-control", "x-content-type-options", "server",
               "content-length", "location", "etag", "retry-after"]
GLOBAL_IGNORES = {"server"}  # Python emits "CloudIFFPreviewExecutor/1 Python/3.x"


def normalize(value, ignore: set[str], prefix: str = ""):
    if isinstance(value, dict):
        out = {}
        for key, item in value.items():
            path = f"{prefix}.{key}" if prefix else key
            if path in ignore:
                out[key] = "<ignored>"
                continue
            if key in TS_KEYS and isinstance(item, int):
                out[key] = "<timestamp>"
                continue
            out[key] = normalize(item, ignore, path)
        return out
    if isinstance(value, list):
        return [normalize(item, ignore, f"{prefix}[]") for item in value]
    return value


def diff(expected, actual, path: str = "") -> list[str]:
    if isinstance(expected, dict) and isinstance(actual, dict):
        problems = []
        for key in sorted(set(expected) | set(actual)):
            child = f"{path}.{key}" if path else key
            if key not in expected:
                problems.append(f"{child}: unexpected key in Go ({actual[key]!r})")
            elif key not in actual:
                problems.append(f"{child}: missing in Go (Python {expected[key]!r})")
            else:
                problems.extend(diff(expected[key], actual[key], child))
        return problems
    if isinstance(expected, list) and isinstance(actual, list):
        problems = []
        if len(expected) != len(actual):
            problems.append(f"{path}: length {len(expected)} (Python) != {len(actual)} (Go)")
        for index, (left, right) in enumerate(zip(expected, actual)):
            problems.extend(diff(left, right, f"{path}[{index}]"))
        return problems
    if expected != actual:
        return [f"{path or '<root>'}: Python {expected!r} != Go {actual!r}"]
    return []


def lookup(value, path: str):
    current = value
    for part in path.split("."):
        if not isinstance(current, dict) or part not in current:
            return False, None
        current = current[part]
    return True, current


def parse_body(raw: bytes, headers: dict):
    if not raw:
        return None
    if "json" in (headers.get("content-type") or ""):
        try:
            return json.loads(raw)
        except json.JSONDecodeError:
            return {"<invalid-json>": raw[:200].decode("utf-8", "replace")}
    return raw.decode("utf-8", "replace")


# --------------------------------------------------------------------------
# hooks
# --------------------------------------------------------------------------
def stop_container(engine_port: int, preview_id: str, service_name: str) -> None:
    name = "cloudif-" + preview_id.replace("_", "-") + "-" + service_name
    engine_control(engine_port, "POST", "/__kill?name=" + name)


def fast_forward_expiry(executor: "Executor", preview_id: str) -> None:
    past = int(time.time()) - 1
    if executor.kind == "python":
        conn = sqlite3.connect(executor.state_path)
        try:
            conn.execute("update previews set expires_at=? where preview_id=?", (past, preview_id))
            conn.commit()
        finally:
            conn.close()
        return
    executor.stop()
    document = json.loads(Path(executor.state_path).read_text())
    document["previews"][preview_id]["expires_at"] = past
    Path(executor.state_path).write_text(json.dumps(document))
    executor.start()


# --------------------------------------------------------------------------
# main
# --------------------------------------------------------------------------
def build(args) -> None:
    go_env = os.environ.copy()
    for key in ("GOCACHE", "GOTMPDIR"):
        if key in go_env:
            go_env[key] = go_env[key]
    OUT.mkdir(parents=True, exist_ok=True)
    steps = [
        ([args.go, "build", "-o", str(OUT / "shadowengine.exe"), "./engine"], SHADOW),
        ([args.go, "build", "-o", str(OUT / "docker.exe"), "./dockercli"], SHADOW),
        ([args.go, "build", "-o", str(OUT / "executor.exe"), "./cmd/multiservice-preview-executor"], MODULE),
    ]
    for command, cwd in steps:
        completed = subprocess.run(command, cwd=str(cwd), env=go_env,
                                   capture_output=True, text=True)
        if completed.returncode != 0:
            raise SystemExit(f"build failed: {' '.join(command)}\n{completed.stdout}\n{completed.stderr}")


def main() -> int:
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--go", default="go")
    parser.add_argument("--keep", action="store_true", help="keep the work directory")
    args = parser.parse_args()

    if not REFERENCE.exists():
        print(f"reference not found: {REFERENCE}", file=sys.stderr)
        return 4
    build(args)

    work = OUT / "work"
    if work.exists():
        shutil.rmtree(work)
    work.mkdir(parents=True)

    seed_path = work / "seed.json"
    seed_path.write_text(json.dumps({"images": SEED_IMAGES}, indent=1))

    go_engine_port = free_port()
    py_engine_port = free_port()
    go_port = free_port()
    py_port = free_port()

    engines = []
    executors: list[Executor] = []
    try:
        for name, port in (("go", go_engine_port), ("python", py_engine_port)):
            log = open(work / f"engine-{name}.log", "wb")
            proc = subprocess.Popen([str(OUT / "shadowengine.exe"), "-addr", f"127.0.0.1:{port}",
                                     "-seed", str(seed_path)],
                                    stdout=subprocess.PIPE, stderr=log, text=True)
            line = proc.stdout.readline().strip()
            if not line.startswith("SHADOW_ENGINE_READY"):
                raise RuntimeError(f"engine {name} did not start: {line!r}")
            engines.append(proc)

        engine_control(go_engine_port, "POST", "/__seed", {"images": SEED_IMAGES})
        engine_control(py_engine_port, "POST", "/__seed", {"images": SEED_IMAGES})

        base_env = os.environ.copy()
        base_env.pop("http_proxy", None)
        base_env.pop("HTTP_PROXY", None)

        go_env = dict(base_env)
        go_env.update({
            "CLOUDIF_MULTISERVICE_PREVIEW_EXECUTOR_HOST": "127.0.0.1",
            "CLOUDIF_MULTISERVICE_PREVIEW_EXECUTOR_PORT": str(go_port),
            "CLOUDIF_PREVIEW_EXECUTOR_TOKEN": TOKEN,
            "CLOUDIF_PREVIEW_EXECUTOR_STATE": str(work / "go-previews.json"),
            "DOCKER_HOST": f"tcp://127.0.0.1:{go_engine_port}",
            "CLOUDIF_PREVIEW_PROBE_TIMEOUT_SECONDS": "15",
            "CLOUDIF_PREVIEW_EXPIRE_INTERVAL_SECONDS": "3600",
            "CLOUDIF_PREVIEW_MAX_CONCURRENT_CREATES": "0",
        })
        go_executor = Executor("go", go_port, go_engine_port, work, "go",
                               [str(OUT / "executor.exe")], go_env, "go-executor.log")

        python_env = dict(base_env)
        python_env.update({
            "CLOUDIF_MULTISERVICE_PREVIEW_EXECUTOR_HOST": "127.0.0.1",
            "CLOUDIF_MULTISERVICE_PREVIEW_EXECUTOR_PORT": str(py_port),
            "CLOUDIF_PREVIEW_EXECUTOR_TOKEN": TOKEN,
            "CLOUDIF_PREVIEW_EXECUTOR_DB": str(work / "python-previews.db"),
            "CLOUDIF_SHADOW_ENGINE_URL": f"http://127.0.0.1:{py_engine_port}",
            "PYTHONUTF8": "1",
            "PATH": str(OUT) + os.pathsep + base_env.get("PATH", ""),
        })
        py_executor = Executor("python", py_port, py_engine_port, work, "python",
                               [sys.executable, str(REFERENCE)], python_env, "python-executor.log")

        executors = [go_executor, py_executor]
        for executor in executors:
            executor.start()

        results = []
        failures = []
        for case in build_cases():
            case_id = case["id"]
            preview_id = case["json"].get("preview_id") if isinstance(case.get("json"), dict) else None
            if "{" in case.get("path", ""):
                case = dict(case, path=resolve_path(case["path"], case))

            body = case.get("body")
            if body is None and case.get("json") is not None:
                body = json.dumps(case["json"], separators=(",", ":")).encode()
            elif body is None:
                body = case.get("raw_body")

            hook = case.get("hook") or ""
            hook_kind = hook.split(":", 1)[0]
            hook_target = hook.split(":", 1)[1].strip("{}") if ":" in hook else ""

            record = {"id": case_id, "desc": case.get("desc", ""), "path": case["path"],
                      "method": case["method"], "declared": case.get("declared"),
                      "results": {}, "problems": [], "notes": []}

            for executor in executors:
                try:
                    if hook_kind == "fail-run":
                        engine_control(executor.engine_port, "POST", "/__fail",
                                       {"op": "run", "message": "shadow forced failure"})
                    elif hook_kind == "kill":
                        target_case, service_name = hook_target.split(":")
                        stop_container(executor.engine_port, resolve_preview(target_case), service_name)
                    elif hook_kind == "expire":
                        fast_forward_expiry(executor, resolve_preview(hook_target))
                except Exception as error:  # noqa: BLE001 - reported as a case failure
                    record["problems"].append(f"hook {hook!r} failed: {error}")

                try:
                    status, headers, raw = request(
                        executor.port, case["method"], case["path"],
                        token=case.get("token", True),
                        headers=case.get("headers"), body=body)
                    payload = parse_body(raw, headers)
                except Exception as error:  # noqa: BLE001 - reported as a case failure
                    status, headers, raw, payload = 0, {}, b"", {"<exception>": str(error)}

                if hook_kind == "fail-run":
                    engine_control(executor.engine_port, "POST", "/__fail", {"op": "run"})

                record["results"][executor.name] = {
                    "status": status,
                    "headers": {key: headers.get(key) for key in HEADER_KEYS if key in headers},
                    "json": payload,
                    "body_len": len(raw),
                    "raw_text": raw.decode("utf-8", "replace") if "json" not in (headers.get("content-type") or "") else None,
                }

            python_result = record["results"]["python"]
            go_result = record["results"]["go"]

            # 1. hard contract expectations for the Go build
            expectation = case.get("expect") or {}
            if "status" in expectation and go_result["status"] != expectation["status"]:
                record["problems"].append(
                    f"Go status {go_result['status']} != contract {expectation['status']}")
            if "error" in expectation:
                actual_code = None
                if isinstance(go_result["json"], dict):
                    actual_code = (go_result["json"].get("error") or {}).get("code")
                if actual_code != expectation["error"]:
                    record["problems"].append(
                        f"Go error code {actual_code!r} != contract {expectation['error']!r}")
            if "raw_text" in expectation:
                if go_result["raw_text"] != expectation["raw_text"]:
                    record["problems"].append(
                        f"Go body text {go_result['raw_text']!r} != contract {expectation['raw_text']!r}")
            for key, value in (expectation.get("json") or {}).items():
                if not isinstance(go_result["json"], dict) or go_result["json"].get(key) != value:
                    record["problems"].append(
                        f"Go body[{key}] {go_result['json'].get(key) if isinstance(go_result['json'], dict) else None!r}"
                        f" != contract {value!r}")
            for key, value in (expectation.get("headers") or {}).items():
                if go_result["headers"].get(key) != value:
                    record["problems"].append(
                        f"Go header {key}={go_result['headers'].get(key)!r} != contract {value!r}")
            for key in expectation.get("absent_headers") or []:
                if key in go_result["headers"]:
                    record["problems"].append(f"Go leaked header {key}")
            effective_preview = preview_id
            if effective_preview is None and "pv_" in case["path"]:
                effective_preview = "pv_" + case["path"].split("pv_", 1)[1][:24]
            for dotted, value in (expectation.get("json_paths") or {}).items():
                if isinstance(value, str):
                    value = value.replace("{preview_id}", effective_preview or "")
                found, actual = lookup(go_result["json"], dotted)
                if not found or actual != value:
                    record["problems"].append(
                        f"Go body[{dotted}] {actual!r} != contract {value!r}")
            for dotted in expectation.get("absent_paths") or []:
                found, actual = lookup(go_result["json"], dotted)
                if found:
                    record["problems"].append(f"Go body leaked {dotted}={actual!r}")
            if record["problems"]:
                failures.append((case_id, list(record["problems"])))

            # 2. differential comparison against the Python reference
            go_only = (case.get("tolerate_python_status") is not None
                       and python_result["status"] in case["tolerate_python_status"])
            ignore = set(case.get("ignore") or [])
            differences: list[str] = []
            if go_only:
                record["notes"].append(
                    f"legacy answered {python_result['status']}" +
                    (f" ({case['tolerate_reason']})" if case.get("tolerate_reason") else "") +
                    "; Go is pinned by the contract expectation only")
            else:
                differences = diff(normalize(python_result["json"], ignore),
                                   normalize(go_result["json"], ignore), "body")
                for key in HEADER_KEYS:
                    if key in GLOBAL_IGNORES:
                        continue
                    if python_result["headers"].get(key) != go_result["headers"].get(key):
                        differences.append(
                            f"header.{key}: Python {python_result['headers'].get(key)!r}"
                            f" != Go {go_result['headers'].get(key)!r}")
                if python_result["status"] != go_result["status"]:
                    differences.append(
                        f"status: Python {python_result['status']} != Go {go_result['status']}")
            if python_result["headers"].get("server") != go_result["headers"].get("server"):
                record["notes"].append(
                    f"server header: Python {python_result['headers'].get('server')!r}"
                    f" / Go {go_result['headers'].get('server')!r} (declared: contract value)")
            if go_result["headers"].get("server") != "CloudIFFPreviewExecutor/1":
                record["problems"].append(
                    f"Go Server header {go_result['headers'].get('server')!r} != CloudIFFPreviewExecutor/1")
                failures.append((case_id + "/headers",
                                 [f"Go Server header {go_result['headers'].get('server')!r}"]))

            record["differences"] = differences
            if record["problems"]:
                record["verdict"] = "CONTRACT-FAIL"
            elif case.get("declared"):
                record["verdict"] = "DECLARED-DIFF" if differences else "DECLARED-NO-DIFF"
                if not differences:
                    record["notes"].append("declared difference did not reproduce")
            elif go_only:
                record["verdict"] = "GO-ONLY"
            else:
                record["verdict"] = "MATCH" if not differences else "MISMATCH"
                if differences:
                    failures.append((case_id, differences))

            # 3. effects
            if case.get("effects"):
                go_state = engine_control(go_engine_port, "GET", "/__state")
                py_state = engine_control(py_engine_port, "GET", "/__state")
                go_spec = effect_spec(go_state, preview_id)
                py_spec = effect_spec(py_state, preview_id)
                record["effects"] = {"python": py_spec, "go": go_spec}
                effect_differences = diff(py_spec, go_spec, "effects")
                record["effect_differences"] = effect_differences
                if effect_differences:
                    record["verdict"] = "MISMATCH"
                    failures.append((case_id + "/effects", effect_differences))
                if not go_spec["containers"]:
                    record["problems"].append("no container was created for an expected create")
                    failures.append((case_id + "/effects", ["Go created no container"]))
                network = go_spec["networks"][0] if go_spec["networks"] else None
                if not network or not network["internal"]:
                    failures.append((case_id + "/effects", ["network is not internal"]))
                for item in go_spec["containers"]:
                    if item["host_ip"] != "127.0.0.1":
                        failures.append((case_id + "/effects",
                                         [f"{item['name']}: host_ip {item['host_ip']!r} is not loopback"]))
                    if not item["host_port_is_ephemeral"]:
                        failures.append((case_id + "/effects",
                                         [f"{item['name']}: no ephemeral loopback port"]))
            results.append(record)
            print(f"{record['verdict']:<16} {case_id:<28} {case['method']:<7} {case['path']}")

        report = {
            "generated_at": int(time.time()),
            "environment": {
                "go": subprocess.run([args.go, "version"], capture_output=True, text=True).stdout.strip(),
                "python": sys.version.split()[0],
                "reference": str(REFERENCE),
                "reference_sha256": sha(REFERENCE.read_text(encoding="utf-8")),
                "reference_lines": len(REFERENCE.read_text(encoding="utf-8").splitlines()),
                "contract": "multiservice-preview-v1",
            },
            "cases": results,
            "failures": [{"id": case_id, "problems": problems} for case_id, problems in failures],
        }
        (OUT / "report.json").write_text(json.dumps(report, indent=2, ensure_ascii=False))
        summary = summarize(report)
        (OUT / "report.md").write_text(summary, encoding="utf-8")
        counts: dict[str, int] = {}
        for case in report["cases"]:
            counts[case["verdict"]] = counts.get(case["verdict"], 0) + 1
        print()
        print("== shadow verdict ==")
        print("cases:", len(report["cases"]),
              " ".join(f"{key}={value}" for key, value in sorted(counts.items())))
        print("failures:", len(report["failures"]))
        for failure in report["failures"]:
            print(f"  - {failure['id']}")
            for problem in failure["problems"][:12]:
                print(f"      {problem}")
        print("report:", OUT / "report.md")
        return 0 if not failures else 2
    finally:
        for executor in executors:
            executor.stop()
        for proc in engines:
            if proc.poll() is None:
                proc.terminate()
                try:
                    proc.wait(timeout=5)
                except subprocess.TimeoutExpired:
                    proc.kill()
        if not args.keep:
            pass  # artifacts stay in out/ on purpose; the work dir is overwritten next run


def resolve_preview(case_id: str) -> str:
    case_id = case_id.strip("{}")
    for case in build_cases():
        if case["id"] == case_id and case.get("json"):
            return case["json"]["preview_id"]
    raise KeyError(case_id)


def resolve_path(path: str, case: dict) -> str:
    if "{" not in path:
        return path
    out = path
    while "{" in out:
        start = out.index("{")
        end = out.index("}", start)
        token = out[start + 1:end]
        out = out[:start] + resolve_preview(token) + out[end + 1:]
    return out


def summarize(report: dict) -> str:
    counts: dict[str, int] = {}
    for case in report["cases"]:
        counts[case["verdict"]] = counts.get(case["verdict"], 0) + 1
    lines = []
    lines.append("# Shadow equivalence — Go vs Python (multiservice-preview-executor)")
    lines.append("")
    lines.append(f"- Cases: **{len(report['cases'])}**")
    lines.append("- Verdicts: " + ", ".join(f"{key}={value}" for key, value in sorted(counts.items())))
    lines.append(f"- Hard failures: **{len(report['failures'])}**")
    lines.append("")
    env = report["environment"]
    lines.append("| Environment | Value |")
    lines.append("|---|---|")
    for key, value in env.items():
        lines.append(f"| {key} | `{value}` |")
    lines.append("")
    lines.append("## Cases")
    lines.append("")
    lines.append("| Case | Method | Path | Python | Go | Verdict | Notes |")
    lines.append("|---|---|---|---:|---:|---|---|")
    for case in report["cases"]:
        py = case["results"]["python"]["status"]
        go = case["results"]["go"]["status"]
        notes = "; ".join(case.get("differences") or [])[:180]
        if case.get("declared"):
            notes = f"declared §{case['declared']}: " + notes
        lines.append(f"| `{case['id']}` | {case['method']} | `{case['path']}` | {py} | {go} | "
                     f"{case['verdict']} | {notes} |")
    if report["failures"]:
        lines.append("")
        lines.append("## Failures")
        lines.append("")
        for failure in report["failures"]:
            lines.append(f"### `{failure['id']}`")
            for problem in failure["problems"]:
                lines.append(f"- {problem}")
            lines.append("")
    return "\n".join(lines) + "\n"


if __name__ == "__main__":
    sys.exit(main())
