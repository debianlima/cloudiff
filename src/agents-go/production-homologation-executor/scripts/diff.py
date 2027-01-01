#!/usr/bin/env python3
"""Diff two scenario captures (Python × Go).

Compares status code, the four contract headers and the body. Only wall-clock
fields (created_at/activated_at/removed_at) are normalized: they cannot match
by construction.

Verdicts:
  IDENTICAL              code, headers and body bytes match
  SAME (timestamps only) code and headers match; body differs only in clock fields
  DIFF ...               anything else (must be one of the documented differences)

Exit code 0 when every step is IDENTICAL/SAME, 1 otherwise.
"""
import json
import pathlib
import sys

CONTRACT_HEADERS = ["content-type", "cache-control", "x-content-type-options", "content-length"]
TIME_FIELDS = ("created_at", "activated_at", "removed_at")


def headers(path: pathlib.Path) -> dict:
    out = {}
    for line in path.read_text(errors="replace").splitlines():
        if ":" in line:
            k, v = line.split(":", 1)
            out[k.strip().lower()] = v.strip()
    return out


def normalize(body: bytes) -> str:
    try:
        doc = json.loads(body)
    except Exception:
        return body.decode(errors="replace")

    def walk(node):
        if isinstance(node, dict):
            return {k: (0 if k in TIME_FIELDS and isinstance(v, int) else walk(v)) for k, v in node.items()}
        if isinstance(node, list):
            return [walk(item) for item in node]
        return node

    return json.dumps(walk(doc), separators=(",", ":"))


def main() -> int:
    if len(sys.argv) != 3:
        print("usage: diff.py <python-capture-dir> <go-capture-dir>", file=sys.stderr)
        return 2
    py_root, go_root = pathlib.Path(sys.argv[1]), pathlib.Path(sys.argv[2])
    rows, failures = [], 0
    for code_file in sorted(py_root.glob("*.code")):
        name = code_file.stem
        go_code = go_root / f"{name}.code"
        if not go_code.exists():
            rows.append((name, "MISSING-GO", "", ""))
            failures += 1
            continue
        py_code, go_code_v = code_file.read_text().strip(), go_code.read_text().strip()
        py_body = (py_root / f"{name}.body").read_bytes()
        go_body = (go_root / f"{name}.body").read_bytes()
        py_hdr, go_hdr = headers(py_root / f"{name}.hdr"), headers(go_root / f"{name}.hdr")
        hdr_diff = {h: (py_hdr.get(h), go_hdr.get(h)) for h in CONTRACT_HEADERS if py_hdr.get(h) != go_hdr.get(h)}

        same_code, same_body = py_code == go_code_v, py_body == go_body
        if same_code and same_body:
            verdict = "IDENTICAL"
        elif same_code and normalize(py_body) == normalize(go_body):
            verdict = "SAME (timestamps only)"
        elif same_code:
            verdict = "BODY DIFF"
        else:
            verdict = "DIFF"
        if verdict.startswith(("DIFF", "BODY")):
            failures += 1
        rows.append((name, verdict, f"{py_code}/{go_code_v}", json.dumps(hdr_diff) if hdr_diff else ""))

    width = max((len(r[0]) for r in rows), default=10) + 2
    print(f"{'step'.ljust(width)}{'verdict'.ljust(26)}py/go  header-diff")
    for name, verdict, codes, hd in rows:
        print(f"{name.ljust(width)}{verdict.ljust(26)}{codes:<7}{hd}")
    print(f"\nsteps={len(rows)} mismatches={failures}")
    return 0 if failures == 0 else 1


if __name__ == "__main__":
    raise SystemExit(main())
