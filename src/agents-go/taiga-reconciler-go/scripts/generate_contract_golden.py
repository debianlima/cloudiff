#!/usr/bin/env python3
"""Record the HTTP contract of the Python baseline for the Go parity test.

Starts the original taiga-reconciler.py against tools/dockerstub (put first in
PATH as `docker`), sends a matrix of requests over HTTP and writes:

  internal/httpapi/testdata/contract-golden.json

No Docker daemon, Taiga database, production systemd unit or network route is
touched: the Python process binds 127.0.0.1 on a free port and only runs the
stub binary, which returns deterministic JSON.

Usage: python scripts/generate_contract_golden.py --source <taiga-reconciler.py>
"""
import argparse
import http.client
import json
import os
import shutil
import socket
import subprocess
import sys
import tempfile
import time

ROOT = os.path.dirname(os.path.dirname(os.path.abspath(__file__)))
TOKEN = "contract-token"
CONTAINER = "taiga-contract-back"


def build_stub(tmpdir):
    exe = "docker.exe" if os.name == "nt" else "docker"
    out = os.path.join(tmpdir, exe)
    subprocess.run(
        ["go", "build", "-o", out, "./tools/dockerstub"],
        cwd=ROOT,
        check=True,
    )
    return out


def free_port():
    s = socket.socket()
    s.bind(("127.0.0.1", 0))
    port = s.getsockname()[1]
    s.close()
    return port


def wait_health(port, proc, stderr_path, timeout=15.0):
    deadline = time.time() + timeout
    while time.time() < deadline:
        if proc.poll() is not None:
            err = open(stderr_path, "rb").read().decode("utf-8", "replace")
            raise RuntimeError("python service exited early:\n" + err)
        try:
            conn = http.client.HTTPConnection("127.0.0.1", port, timeout=1)
            conn.request("GET", "/health")
            r = conn.getresponse()
            r.read()
            conn.close()
            if r.status == 200:
                return
        except Exception:
            time.sleep(0.05)
    raise RuntimeError("python service did not become healthy")


def main():
    ap = argparse.ArgumentParser()
    ap.add_argument(
        "--source",
        default=os.environ.get("TAIGA_RECONCILER_PY_SOURCE", ""),
        help="path to the Python taiga-reconciler.py source",
    )
    ap.add_argument(
        "--output",
        default=os.path.join(ROOT, "internal", "httpapi", "testdata", "contract-golden.json"),
    )
    ap.add_argument("--stub", default="", help="prebuilt dockerstub binary (optional)")
    args = ap.parse_args()
    if not args.source or not os.path.isfile(args.source):
        ap.error("--source must point to the Python taiga-reconciler.py")

    tmpdir = tempfile.mkdtemp(prefix="taiga-contract-")
    try:
        stub = args.stub
        if not stub:
            stub = build_stub(tmpdir)
        stub_dir = os.path.dirname(os.path.abspath(stub))
        port = free_port()
        env = dict(os.environ)
        env.update(
            {
                "TAIGA_RECONCILER_HOST": "127.0.0.1",
                "TAIGA_RECONCILER_PORT": str(port),
                "TAIGA_RECONCILER_TOKEN": TOKEN,
                "TAIGA_BACK_CONTAINER": CONTAINER,
                "DOCKER_STUB_MODE": "ok",
                "PYTHONUTF8": "1",
                "PYTHONIOENCODING": "utf-8",
                "PATH": stub_dir + os.pathsep + env.get("PATH", ""),
            }
        )
        stderr_path = os.path.join(tmpdir, "python-stderr.log")
        stderr_f = open(stderr_path, "wb")
        proc = subprocess.Popen(
            [sys.executable, args.source],
            env=env,
            stdout=subprocess.DEVNULL,
            stderr=stderr_f,
        )
        try:
            wait_health(port, proc, stderr_path)

            cases = []

            def call(name, method, path, authorization=None, body=None):
                headers = {"Connection": "close"}
                if authorization is not None:
                    headers["Authorization"] = authorization
                conn = http.client.HTTPConnection("127.0.0.1", port, timeout=60)
                if body is None:
                    conn.request(method, path, headers=headers)
                else:
                    data = body.encode("utf-8") if isinstance(body, str) else body
                    conn.request(method, path, body=data, headers=headers)
                resp = conn.getresponse()
                raw = resp.read()
                conn.close()
                parsed = None
                try:
                    parsed = json.loads(raw.decode("utf-8"))
                except Exception:
                    parsed = None
                cases.append(
                    {
                        "name": name,
                        "method": method,
                        "path": path,
                        "authorization": authorization,
                        "body": body,
                        "status": resp.status,
                        "content_type": resp.getheader("Content-Type"),
                        "response": parsed,
                    }
                )

            bearer = "Bearer " + TOKEN

            # health / auth / routing
            call("health_no_auth", "GET", "/health")
            call("health_with_query_no_auth", "GET", "/health?x=1")
            call("summary_no_auth", "GET", "/v1/projects/demo/summary")
            call("summary_wrong_token", "GET", "/v1/projects/demo/summary", "Bearer wrong")
            call("summary_bad_scheme", "GET", "/v1/projects/demo/summary", "bearer " + TOKEN)
            call("get_unknown_with_token", "GET", "/nope", bearer)
            call("post_unknown_with_token", "POST", "/nope", bearer)
            call("get_unknown_no_auth", "GET", "/nope")
            call("post_reconcile_no_auth_empty_body", "POST", "/v1/projects/demo/reconcile")
            call("put_unsupported_method", "PUT", "/v1/projects/demo/summary")

            # summary
            call("summary_minimal", "GET", "/v1/projects/demo/summary", bearer)
            call(
                "summary_subject_include",
                "GET",
                "/v1/projects/demo/summary?subject=alice&include_members=1",
                bearer,
            )
            call(
                "summary_subject_plus_yes",
                "GET",
                "/v1/projects/demo/summary?subject=+Alice+&include_members=YES",
                bearer,
            )
            call(
                "summary_duplicate_subject_true",
                "GET",
                "/v1/projects/demo/summary?subject=%41lice&include_members=true&subject=second",
                bearer,
            )
            call(
                "summary_blank_values",
                "GET",
                "/v1/projects/demo/summary?include_members=yes&subject=",
                bearer,
            )
            call(
                "summary_include_on_not_truthy",
                "GET",
                "/v1/projects/demo/summary?include_members=on&subject=bob",
                bearer,
            )
            call(
                "summary_invalid_subject",
                "GET",
                "/v1/projects/demo/summary?subject=bad%20subject",
                bearer,
            )
            call("summary_project_not_found", "GET", "/v1/projects/missing/summary", bearer)
            call("summary_encoded_slash", "GET", "/v1/projects/demo%2Fextra/summary", bearer)
            call("summary_uppercase_slug", "GET", "/v1/projects/Demo/summary", bearer)

            # grant
            call(
                "grant_minimal",
                "POST",
                "/v1/projects/demo/access/grant",
                bearer,
                '{"username":"Alice"}',
            )
            call(
                "grant_unicode_full",
                "POST",
                "/v1/projects/demo/access/grant",
                bearer,
                '{"username":" Bob ","email":" Bob@Example.COM ","full_name":" Bob São "}',
            )
            call(
                "grant_invalid_username",
                "POST",
                "/v1/projects/demo/access/grant",
                bearer,
                '{"username":"bad name"}',
            )
            call(
                "grant_invalid_email",
                "POST",
                "/v1/projects/demo/access/grant",
                bearer,
                '{"username":"alice","email":"nope"}',
            )
            call(
                "grant_nonobject_payload",
                "POST",
                "/v1/projects/demo/access/grant",
                bearer,
                "[]",
            )
            call(
                "grant_invalid_json",
                "POST",
                "/v1/projects/demo/access/grant",
                bearer,
                "{",
            )
            call("grant_missing_body", "POST", "/v1/projects/demo/access/grant", bearer)
            call(
                "grant_project_not_found",
                "POST",
                "/v1/projects/missing/access/grant",
                bearer,
                '{"username":"alice"}',
            )

            # delete
            call(
                "delete_confirmation_mismatch",
                "POST",
                "/v1/projects/demo/delete",
                bearer,
                '{"confirm_slug":"other"}',
            )
            call(
                "delete_ok",
                "POST",
                "/v1/projects/demo/delete",
                bearer,
                '{"confirm_slug":"demo"}',
            )
            call(
                "delete_project_not_found_maps_502",
                "POST",
                "/v1/projects/missing/delete",
                bearer,
                '{"confirm_slug":"missing"}',
            )
            call(
                "delete_invalid_json",
                "POST",
                "/v1/projects/demo/delete",
                bearer,
                "{",
            )
            call("delete_missing_body", "POST", "/v1/projects/demo/delete", bearer)

            # reconcile
            call("reconcile_minimal", "POST", "/v1/projects/demo/reconcile", bearer, "{}")
            call(
                "reconcile_full",
                "POST",
                "/v1/projects/demo/reconcile",
                bearer,
                json.dumps(
                    {
                        "name": "Projeto São <x> & \"y\"",
                        "description": "linha1\nlinha2",
                        "owner": " Alice ",
                        "desired_members": [
                            {
                                "username": " Alice ",
                                "email": " Alice@Example.COM ",
                                "full_name": " Alice Silva ",
                                "is_owner": True,
                            },
                            {"username": "bob", "email": "", "is_owner": False},
                            {"username": "bad name", "email": "x@y"},
                            "not-a-dict",
                        ],
                    }
                ),
            )
            call(
                "reconcile_invalid_members",
                "POST",
                "/v1/projects/demo/reconcile",
                bearer,
                '{"desired_members":{"a":1}}',
            )
            call(
                "reconcile_invalid_json",
                "POST",
                "/v1/projects/demo/reconcile",
                bearer,
                "{",
            )
            call("reconcile_missing_body", "POST", "/v1/projects/demo/reconcile", bearer)
            call(
                "reconcile_slug_override",
                "POST",
                "/v1/projects/demo/reconcile",
                bearer,
                '{"slug":"other","desired_members":[]}',
            )
            call(
                "reconcile_project_not_found_maps_502",
                "POST",
                "/v1/projects/missing/reconcile",
                bearer,
                "{}",
            )

            doc = {
                "generated_from": "taiga-reconciler.py v0.4.1",
                "token": TOKEN,
                "container": CONTAINER,
                "cases": cases,
            }
            os.makedirs(os.path.dirname(args.output), exist_ok=True)
            with open(args.output, "w", encoding="utf-8", newline="\n") as f:
                json.dump(doc, f, ensure_ascii=False, indent=1)
                f.write("\n")
            print("wrote", args.output, "cases:", len(cases))
        finally:
            proc.terminate()
            try:
                proc.wait(timeout=5)
            except subprocess.TimeoutExpired:
                proc.kill()
                proc.wait(timeout=5)
            stderr_f.close()
    finally:
        shutil.rmtree(tmpdir, ignore_errors=True)


if __name__ == "__main__":
    main()
