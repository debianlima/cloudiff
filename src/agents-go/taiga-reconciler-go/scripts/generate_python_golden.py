#!/usr/bin/env python3
"""Generate Python golden vectors for the Go reconciler tests.

Imports the original taiga-reconciler.py (no server is started, no Docker is
called: subprocess.run is monkeypatched) and records, for a matrix of inputs,
the exact stdin/argv/timeout and the JSON result returned by:

  reconcile(payload), grant_access(slug, payload), delete_project(slug),
  project_summary(slug, subject, include_members)

Output: internal/reconciler/testdata/python-golden.json
Usage:  python scripts/generate_python_golden.py --source <path/to/taiga-reconciler.py>
"""
import argparse
import hashlib
import importlib.util
import json
import os
import subprocess
import sys


def load_module(path):
    spec = importlib.util.spec_from_file_location("taiga_reconciler", path)
    mod = importlib.util.module_from_spec(spec)
    spec.loader.exec_module(mod)
    return mod


def main():
    ap = argparse.ArgumentParser()
    ap.add_argument(
        "--source",
        default=os.environ.get("TAIGA_RECONCILER_PY_SOURCE", ""),
        help="path to the Python taiga-reconciler.py source",
    )
    ap.add_argument(
        "--output",
        default=os.path.join(
            os.path.dirname(os.path.dirname(os.path.abspath(__file__))),
            "internal",
            "reconciler",
            "testdata",
            "python-golden.json",
        ),
    )
    args = ap.parse_args()
    if not args.source or not os.path.isfile(args.source):
        ap.error("--source must point to the Python taiga-reconciler.py")

    src = open(args.source, "rb").read()
    mod = load_module(args.source)

    state = {"calls": [], "op": "", "rc": 0, "stdout": None}

    def fake_run(argv, input=None, text=None, capture_output=None, timeout=None, **kwargs):
        payload = json.loads(input)
        state["calls"].append({"argv": argv, "input": input, "timeout": timeout})
        if state["stdout"] is not None:
            out = state["stdout"]
        else:
            out = json.dumps(
                {"ok": True, "op": state["op"], "echo": payload}, separators=(",", ":")
            ) + "\n"
        return subprocess.CompletedProcess(argv, state["rc"], stdout=out, stderr="")

    mod.subprocess.run = fake_run

    cases = []

    def add(name, fn, *fnargs, rc=0, stdout=None, **kwargs):
        state["calls"].clear()
        state["rc"] = rc
        state["stdout"] = stdout
        result = fn(*fnargs, **kwargs)
        call = state["calls"][0] if state["calls"] else None
        entry = {
                "name": name,
                "result": result,
                "want_stdin": call["input"] if call else None,
                "want_argv": call["argv"] if call else None,
                "want_timeout": call["timeout"] if call else None,
                "fake_rc": rc,
                "fake_stdout": stdout,
        }
        cases.append(entry)
        return entry

    def reconcile_case(name, slug, payload, **kw):
        state["op"] = "reconcile"
        if isinstance(payload, dict):
            p = dict(payload)
            p["slug"] = slug  # handler line 325
            entry = add(name, mod.reconcile, p, **kw)
        else:
            entry = add(name, mod.reconcile, payload, **kw)
        entry.update({"kind": "reconcile", "slug": slug, "payload": payload})

    def grant_case(name, slug, payload, **kw):
        state["op"] = "grant"
        entry = add(name, mod.grant_access, slug, payload, **kw)
        entry.update({"kind": "grant", "slug": slug, "payload": payload})

    def delete_case(name, slug, **kw):
        state["op"] = "delete"
        entry = add(name, mod.delete_project, slug, **kw)
        entry.update({"kind": "delete", "slug": slug})

    def summary_case(name, slug, subject="", include=False, **kw):
        state["op"] = "summary"
        entry = add(name, mod.project_summary, slug, subject, include, **kw)
        entry.update({"kind": "summary", "slug": slug, "subject": subject, "include_members": include})

    # ---------------- reconcile ----------------
    reconcile_case("reconcile_minimal", "demo", {})
    reconcile_case(
        "reconcile_full_unicode",
        "demo",
        {
            "name": "Projeto São <x> & \"y\"",
            "description": "desc " + "é" * 2100,
            "owner": " Owner " + "x" * 200,
            "desired_members": [
                {
                    "username": " Alice ",
                    "email": " Alice@Example.COM ",
                    "full_name": " Alice Silva ",
                    "is_owner": True,
                },
                {"username": "bob", "email": None, "full_name": "", "is_owner": 0},
                {"username": "bad name", "email": "ignored@example.com"},
                "not-a-dict",
                {"username": "carol", "email": "c" * 400, "is_owner": "false"},
                {"username": "dave", "email": "dave@example.com", "full_name": "F" * 300},
            ],
        },
    )
    reconcile_case("reconcile_slug_override", "demo", {"slug": "other", "desired_members": []})
    reconcile_case("reconcile_empty_name_fallback", "demo", {"name": "", "desired_members": []})
    reconcile_case(
        "reconcile_nonstring_scalars",
        "demo",
        {"name": 123, "description": 1.5, "owner": True, "desired_members": []},
    )
    reconcile_case("reconcile_float_exponent", "demo", {"name": 1e2, "desired_members": []})
    reconcile_case("reconcile_members_empty_dict", "demo", {"desired_members": {}})
    reconcile_case("reconcile_members_empty_string", "demo", {"desired_members": ""})
    reconcile_case("reconcile_members_zero", "demo", {"desired_members": 0})
    reconcile_case("reconcile_members_null", "demo", {"desired_members": None})
    reconcile_case("reconcile_members_nonlist", "demo", {"desired_members": {"a": 1}})
    reconcile_case("reconcile_members_string", "demo", {"desired_members": "abc"})
    reconcile_case(
        "reconcile_members_500",
        "demo",
        {"desired_members": [{"username": "u%03d" % i} for i in range(500)]},
    )
    reconcile_case(
        "reconcile_members_501",
        "demo",
        {"desired_members": [{"username": "u%03d" % i} for i in range(501)]},
    )
    reconcile_case("reconcile_nonobject_list", "demo", [])
    reconcile_case("reconcile_nonobject_string", "demo", "x")
    reconcile_case("reconcile_nonobject_null", "demo", None)
    reconcile_case("reconcile_invalid_slug", "Bad_Slug", {"desired_members": []})
    reconcile_case(
        "reconcile_username_edges",
        "demo",
        {
            "desired_members": [
                {"username": "  "},
                {"username": "A.b_c@d-e"},
                {"username": "x" * 150},
                {"username": "y" * 151},
                {"username": "ç"},
            ]
        },
    )
    reconcile_case(
        "reconcile_rune_truncation",
        "demo",
        {"name": "é" * 210, "description": "😀" * 2005, "owner": "o" * 151, "desired_members": []},
    )
    reconcile_case("reconcile_extra_fields_ignored", "demo", {"extra": {"a": 1}, "desired_members": []})
    reconcile_case(
        "reconcile_rc3",
        "demo",
        {"desired_members": []},
        rc=3,
        stdout="",
    )
    reconcile_case(
        "reconcile_no_braces",
        "demo",
        {"desired_members": []},
        stdout="INFO boot\nhello\n",
    )
    reconcile_case(
        "reconcile_bad_json",
        "demo",
        {"desired_members": []},
        stdout='{"ok": true, broken\n',
    )
    reconcile_case(
        "reconcile_last_brace_line",
        "demo",
        {"desired_members": []},
        stdout='{"ok": false, "error": "first"}\n  {"ok": true, "error": ""}\n',
    )

    # ---------------- grant_access ----------------
    grant_case("grant_valid_minimal", "demo", {"username": " Alice ", "email": "", "full_name": ""})
    grant_case(
        "grant_valid_email_unicode",
        "demo",
        {"username": "bob", "email": " Bob@Example.COM ", "full_name": "  Bob São  "},
    )
    grant_case(
        "grant_long_fullname",
        "demo",
        {"username": "alice", "full_name": "F" * 250},
    )
    grant_case("grant_invalid_username", "demo", {"username": "bad name"})
    grant_case("grant_invalid_email_no_at", "demo", {"username": "alice", "email": "nope"})
    grant_case(
        "grant_invalid_email_long",
        "demo",
        {"username": "alice", "email": "a" * 320 + "@x.com"},
    )
    grant_case(
        "grant_email_320_valid",
        "demo",
        {"username": "alice", "email": "a" * 318 + "@b"},
    )
    grant_case("grant_nonobject_list", "demo", [])
    grant_case("grant_nonobject_null", "demo", None)
    grant_case("grant_invalid_slug", "Bad_Slug", {"username": "alice"})
    grant_case("grant_rc4", "demo", {"username": "alice"}, rc=4, stdout="")
    grant_case("grant_bad_json", "demo", {"username": "alice"}, stdout="{oops\n")

    # ---------------- delete_project ----------------
    delete_case("delete_valid", "demo")
    delete_case("delete_invalid_slug", "Bad_Slug")
    delete_case("delete_rc2", "demo", rc=2, stdout="")
    delete_case("delete_no_braces", "demo", stdout="nothing\n")
    delete_case("delete_bad_json", "demo", stdout="{broken\n")

    # ---------------- project_summary ----------------
    summary_case("summary_minimal", "demo")
    summary_case("summary_subject_include", "demo", " Alice ", True)
    summary_case("summary_subject_empty_include", "demo", "", True)
    summary_case("summary_invalid_subject", "demo", "bad subject")
    summary_case("summary_subject_too_long", "demo", "z" * 151)
    summary_case("summary_invalid_slug", "Bad_Slug")
    summary_case("summary_subject_at_edge", "demo", "a" * 150, False)
    summary_case("summary_rc5", "demo", "", False, rc=5, stdout="")
    summary_case("summary_bad_json", "demo", "", False, stdout='{"ok":\n')

    out = {
        "source_sha256": hashlib.sha256(src).hexdigest(),
        "source_lines": len(src.splitlines()),
        "cases": cases,
    }
    os.makedirs(os.path.dirname(args.output), exist_ok=True)
    with open(args.output, "w", encoding="utf-8", newline="\n") as f:
        json.dump(out, f, ensure_ascii=False, indent=1)
        f.write("\n")
    print("wrote", args.output, "cases:", len(cases))


if __name__ == "__main__":
    main()
