#!/usr/bin/env python3
"""Generate Python-oracle golden vectors for the Go accesslog/config tests.

Run from the repository root:
    python scripts/gen_golden.py > internal/accesslog/testdata/golden.json

It executes the original cloudif-access-collector.py helpers (unmodified) on
fixed inputs. Requires src-python/app/ relative to the workspace (the copy
pulled from the edge) or PYTHON_SRC pointing at the directory holding
cloudif-access-collector.py.
"""
import importlib.util
import json
import os
import sys

HERE = os.path.dirname(os.path.abspath(__file__))
ROOT = os.path.dirname(HERE)
SRC = os.environ.get("PYTHON_SRC", os.path.join(os.path.dirname(ROOT), "..", "..", "..", "access-telemetry-go", "src-python", "app"))
SRC = os.path.abspath(SRC)
PY = os.path.join(SRC, "cloudif-access-collector.py")

os.environ.setdefault("CLOUDIF_ACCESS_SALT", "golden-salt")
os.environ.setdefault("CLOUDIF_ACCESS_DB", os.path.join(os.environ.get("TMP", "/tmp"), "golden-unused.db"))

spec = importlib.util.spec_from_file_location("pycollector", PY)
mod = importlib.util.module_from_spec(spec)
spec.loader.exec_module(mod)

LINES = [
    '[21/Dec/2026:02:15:18 +0000] - 200 200 - GET https 1025.cloudiff.duckdns.org "/sw.js" [Client 10.62.91.25] [Length 10314] [Gzip -] [Sent-to ] "Mozilla/5.0 (Windows NT 10.0; Win64; x64) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/160.0.0.0 Safari/537.36" "https://1025.cloudiff.duckdns.org/sw.js"',
    '[20/Dec/2026:10:00:00 +0000] - 404 200 - GET https Cloudiff.DuckDNS.org "/cloudiff/portal/assets/app.js?v=1" [Client 8.8.8.8] [Length 512] [Gzip 2.0] [Sent-to 10.62.92.7] "Googlebot/2.1 (+http://www.google.com/bot.html)" "-"',
    '[20/Dec/2026:20:02:43 +0000] - - 499 - GET https aluno.cloudiff.duckdns.org "/" [Client 192.168.1.10] [Length 0] [Gzip -] [Sent-to ] "curl/8.23.0" "-"',
    '[21/Dec/2026:02:16:52 +0000] - 301 301 - GET https example.org "/project/abc/deploy?x=1" [Client 2001:db8::1] [Length 0] [Gzip -] [Sent-to ] "Mozilla/5.0 (iPhone; CPU iPhone OS 17_0 like Mac OS X) Mobile/15E148" "-"',
    '[21/Dec/2026:00:42:36 +0000] - 302 302 - GET https pghd-auth.cloudiff.duckdns.org "/" [Client not-an-ip] [Length 0] [Gzip -] [Sent-to 10.62.91.24] "python-urllib/3.13" "-"',
    '[21/Dec/2026:02:16:52 +0000] - - - - GET https weird.example "/api/rest/v2/items/9" [Client 100.64.0.1] [Length 1234567890123] [Gzip -] [Sent-to ] "Wget/1.21" "-"',
    '[01/Jan/2026:00:00:00 +0000] - 500 503 - POST https api.example.org "/rest/v1/x" [Client 172.16.5.4] [Length 9] [Gzip -] [Sent-to ] "Mozilla/5.0 (iPad; CPU OS 17_0 like Mac OS X)" "-"',
    'not a log line at all',
    '',
]

URIS = [
    "/", "", "?q=1", "/api", "/api/", "/api/v1/x", "/rest/v1/x", "/auth?x=1",
    "/storage/bucket/key", "/realtime/ws", "/functions/abc",
    "/cloudiff", "/cloudiff/", "/cloudiff/portal/assets/app.js?x=1",
    "/cloudif/a/b/c/d", "/supabase/rest/v1/t", "/git/org/repo", "/project/abc/deploy",
    "/project/abc", "//double//slash/a", "/unknown/x/y",
]

UAS = [
    "Mozilla/5.0 (Windows NT 10.0; Win64; x64) Chrome/160", "curl/8.23.0",
    "Wget/1.21", "python-urllib/3.13", "PostmanRuntime/7.36", "insomnia/9.0",
    "Googlebot/2.1", "SomeCrawler", "spider", "Yahoo! Slurp",
    "Mozilla/5.0 (iPhone) Mobile", "Android 14", "iPad", "", "random-agent",
]

IPS = [
    "10.0.0.1", "100.64.0.1", "127.0.0.1", "169.254.1.1", "172.16.0.1",
    "192.0.0.1", "192.0.0.170", "192.0.2.1", "192.168.1.1", "198.18.0.1",
    "198.51.100.1", "203.0.113.1", "240.0.0.1", "255.255.255.255", "8.8.8.8",
    "0.0.0.1", "192.88.99.1", "::1", "fc00::1", "fe80::1", "2001:db8::1",
    "::ffff:10.0.0.1", "::ffff:8.8.8.8", "64:ff9b::1", "64:ff9b:1::1",
    "2002::1", "3fff::1", "100::1", "2001::1", "not-an-ip", "", " 10.0.0.1",
]

TS = [
    "21/Dec/2026:02:15:18 +0000", "01/Jan/2026:00:00:00 +0000",
    "31/Dec/2026:23:59:59 -0300", "21/Dec/2026:02:15:18",
]

SALT = os.environ["CLOUDIF_ACCESS_SALT"].encode()

out = {"lines": [], "routes": {}, "clients": {}, "ips": {}, "ts": {}, "visitors": []}
for line in LINES:
    m = mod.PAT.match(line)
    if not m:
        out["lines"].append({"line": line, "match": False})
        continue
    d = m.groupdict()
    ts = mod.parse_ts(d["ts"])
    day = ts[:10]
    status = d["status"]
    sc = (status[0] + "xx") if status != "-" else "unknown"
    length = int(d["length"]) if d["length"].isdigit() else 0
    out["lines"].append({
        "line": line,
        "match": True,
        "expected": {
            "ts": ts,
            "day": day,
            "host": d["host"].lower(),
            "route": mod.route_of(d["uri"]),
            "status_class": sc,
            "source": mod.source_of(d["ip"]),
            "client_class": mod.client_class(d["ua"]),
            "visitor": mod.visitor(day, d["ip"]),
            "bytes": length,
            "last_seen": ts,
        },
    })
for uri in URIS:
    out["routes"][uri] = mod.route_of(uri)
for ua in UAS:
    out["clients"][ua] = mod.client_class(ua)
for ip in IPS:
    out["ips"][ip] = mod.source_of(ip)
for ts in TS:
    out["ts"][ts] = mod.parse_ts(ts)
for day, ip in [("2026-12-21", "10.62.91.25"), ("2026-12-21", "8.8.8.8"), ("2026-01-01", "2001:db8::1")]:
    out["visitors"].append({"day": day, "ip": ip, "hash": mod.visitor(day, ip)})

print(json.dumps(out, ensure_ascii=False, indent=1, sort_keys=True))
