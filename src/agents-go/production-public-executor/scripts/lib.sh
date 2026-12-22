#!/usr/bin/env bash
# Shared helpers for the production-public-executor operator scripts.
# shellcheck shell=bash

set -euo pipefail

log() {
  printf '[%s] %s\n' "$(date -u +%Y-%m-%dT%H:%M:%SZ 2>/dev/null || printf 'now')" "$*"
}

warn() {
  printf 'WARN  %s\n' "$*" >&2
}

die() {
  printf 'ERROR %s\n' "$*" >&2
  exit 1
}

need_cmd() {
  command -v "$1" >/dev/null 2>&1 || die "required command not found: $1"
}

require_root() {
  [ "$(id -u)" = "0" ] || die "must run as root"
}

# alias_holders <docker-bin> <network> <alias>
# Prints one line per holder container name. Uses docker CLI + python3 so no
# jq dependency is needed on forja.
alias_holders() {
  local docker_bin="$1" network="$2" alias="$3"
  local ids
  ids="$("$docker_bin" ps --filter "network=$network" -q 2>/dev/null || true)"
  if [ -z "$ids" ]; then
    return 0
  fi
  # shellcheck disable=SC2086
  "$docker_bin" inspect $ids 2>/dev/null | python3 -c '
import json, sys
alias = sys.argv[1]
network = sys.argv[2]
try:
    containers = json.load(sys.stdin)
except Exception:
    sys.exit(0)
if isinstance(containers, dict):
    containers = [containers]
for c in containers:
    name = (c.get("Name") or "").lstrip("/")
    nets = ((c.get("NetworkSettings") or {}).get("Networks") or {})
    net = nets.get(network) or {}
    aliases = net.get("Aliases") or []
    if alias in aliases:
        print(name)
' "$alias" "$network"
}

# json_get <python expression over obj named d> <file>
json_get() {
  local expr="$1" file="$2"
  python3 - "$expr" "$file" <<'PY'
import json, sys
expr, path = sys.argv[1], sys.argv[2]
with open(path, encoding="utf-8") as fh:
    d = json.load(fh)
print(eval(expr, {"__builtins__": {}}, {"d": d}))
PY
}

env_token() {
  local env_file="$1"
  [ -r "$env_file" ] || die "environment file is not readable: $env_file"
  python3 - "$env_file" <<'PY'
import sys
path = sys.argv[1]
token = ""
with open(path, encoding="utf-8") as fh:
    for line in fh:
        line = line.strip()
        if line.startswith("CLOUDIF_PRODUCTION_PUBLIC_TOKEN="):
            token = line.split("=", 1)[1].strip()
if not token:
    raise SystemExit("CLOUDIF_PRODUCTION_PUBLIC_TOKEN is missing or empty in " + path)
sys.stdout.write(token)
PY
}

sha256_file() {
  local file="$1"
  if command -v sha256sum >/dev/null 2>&1; then
    sha256sum "$file" | awk '{print $1}'
  else
    python3 - "$file" <<'PY'
import hashlib, sys
h = hashlib.sha256()
with open(sys.argv[1], "rb") as fh:
    for chunk in iter(lambda: fh.read(65536), b""):
        h.update(chunk)
print(h.hexdigest())
PY
  fi
}
