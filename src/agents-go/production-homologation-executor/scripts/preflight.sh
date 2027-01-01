#!/bin/sh
# Read-only preflight for the production-homologation executor host.
# It changes nothing: every check is an inspect, a stat, a curl GET or a
# `systemctl show`. Safe to run before the cutover window.
#
#   scripts/preflight.sh [--base-url http://10.62.91.2:18217] [--token-env NAME]
#                        [--expect-sha256 <hex>]
#
# The bearer token is taken from the named environment variable and, when that
# is unset, read from /etc/cloudif/production-homologation-executor.env without
# printing it. --expect-sha256 pins the installed Go binary hash.
#
# Exit code 0 when no FAIL was printed, 1 otherwise.
set -u
BASE=${BASE_URL:-http://10.62.91.2:18217}
UNIT=cloudif-production-homologation-executor.service
BIN=/usr/local/lib/cloudif/production-homologation-executor/production-homologation-executor
STATE=/var/lib/cloudif/production-homologation/state.json
LEGACY=/var/lib/cloudif/production-homologation/state.sqlite3
ENVFILE=/etc/cloudif/production-homologation-executor.env
TOKEN_ENV=CLOUDIF_PRODUCTION_HOMOLOGATION_TOKEN
EXPECT_SHA=

while [ $# -gt 0 ]; do
  case "$1" in
    --base-url) BASE=$2; shift 2 ;;
    --token-env) TOKEN_ENV=$2; shift 2 ;;
    --expect-sha256) EXPECT_SHA=$2; shift 2 ;;
    -h|--help) sed -n '2,14p' "$0"; exit 0 ;;
    *) echo "unknown option $1" >&2; exit 2 ;;
  esac
done

for c in awk cut curl date grep sed stat tr wc; do
  command -v "$c" >/dev/null 2>&1 || { echo "preflight: missing required command: $c" >&2; exit 1; }
done

HOSTPORT=$(printf '%s' "$BASE" | sed -e 's#^[A-Za-z][A-Za-z0-9+.-]*://##' -e 's#/.*##')
PORT=$(printf '%s' "$HOSTPORT" | sed -n 's/.*:\([0-9][0-9]*\)$/\1/p')
[ -n "$PORT" ] || PORT=18217

FAILS=0
ok()   { printf 'PASS  %s\n' "$*"; }
warn() { printf 'WARN  %s\n' "$*"; }
fail() { printf 'FAIL  %s\n' "$*"; FAILS=$((FAILS+1)); }
info() { printf '      %s\n' "$*"; }

echo "== identity"
info "host=$(hostname) user=$(id -un) date=$(date -Is)"
info "kernel=$(uname -r) systemd=$(systemctl --version 2>/dev/null | sed -n '1p')"

echo "== docker"
if command -v docker >/dev/null 2>&1; then
  if ver=$(docker version --format '{{.Server.Version}}' 2>/dev/null) && [ -n "$ver" ]; then
    ok "docker server $ver"
  else
    fail "docker CLI present but daemon unreachable"
  fi
  if docker network inspect cloudif-publications >/dev/null 2>&1; then
    ok "network cloudif-publications exists"
    alias_owner=""
    for name in $(docker network inspect cloudif-publications --format '{{range .Containers}}{{.Name}} {{end}}' 2>/dev/null); do
      if docker inspect -f '{{json .NetworkSettings.Networks}}' "$name" 2>/dev/null | grep -q '"cloudif-prod-homologation"'; then
        alias_owner=$name
      fi
    done
    if [ -n "$alias_owner" ]; then
      ok "alias cloudif-prod-homologation is attached to $alias_owner"
    else
      warn "alias cloudif-prod-homologation is not attached right now"
    fi
  else
    fail "network cloudif-publications missing"
  fi
  leaks=$(docker ps -a --filter name=cloudif-prod-h- --format '{{.Names}}' 2>/dev/null | wc -l | tr -d ' ')
  [ "${leaks:-0}" -le 3 ] && ok "candidate containers present: $leaks" || warn "candidate containers present: $leaks (review before cutover)"
  [ -S /run/docker.sock ] && ok "/run/docker.sock is a socket" || warn "/run/docker.sock not found or not a socket"
else
  fail "docker CLI not found"
fi

echo "== port"
if command -v ss >/dev/null 2>&1; then
  if ss -ltnp 2>/dev/null | grep -E ":${PORT}\b" >/dev/null; then
    ok "something is listening on $PORT"
    ss -ltnp 2>/dev/null | grep -E ":${PORT}\b" | sed 's/^/      /'
  else
    warn "nothing listening on $PORT"
  fi
else
  warn "ss not available: cannot check port $PORT"
fi

echo "== systemd unit"
if systemctl cat "$UNIT" >/dev/null 2>&1; then
  ok "unit $UNIT installed"
  info "active=$(systemctl is-active "$UNIT" 2>/dev/null) enabled=$(systemctl is-enabled "$UNIT" 2>/dev/null)"
  execstart=$(systemctl show "$UNIT" -p ExecStart --value 2>/dev/null || true)
  info "ExecStart=$execstart"
  case "$execstart" in
    *"/production-homologation-executor serve"*) ok "unit ExecStart points at the Go binary" ;;
    *) warn "unit ExecStart is not the Go binary yet (legacy/Python unit is expected before the window)" ;;
  esac
  stop=$(systemctl show "$UNIT" -p TimeoutStopUSec --value 2>/dev/null || echo 0)
  info "TimeoutStopUSec=$stop"
  case "$stop" in
    infinity) ok "TimeoutStopSec is infinite" ;;
    ''|*[!0-9]*) warn "TimeoutStopSec is not a numeric timeout ($stop)" ;;
    *)
      if [ "$stop" -lt 180000000 ]; then
        warn "TimeoutStopSec=${stop}us is below the 180 s shutdown budget (see CUTOVER.md §3)"
      else
        ok "TimeoutStopSec allows a full deploy to drain"
      fi
      ;;
  esac
  systemctl show "$UNIT" -p MemoryMax -p Restart -p User | sed 's/^/      /'
else
  warn "unit $UNIT not installed yet (expected before the cutover step)"
fi

echo "== files"
for f in "$BIN" "$STATE" "$LEGACY"; do
  if [ -e "$f" ]; then
    stat -c '      %n mode=%a size=%s mtime=%y' "$f"
    if [ -f "$f" ]; then
      info "sha256=$(sha256sum "$f" | cut -d' ' -f1)"
    fi
  else
    info "$f absent"
  fi
done
if [ -n "$EXPECT_SHA" ]; then
  if [ -f "$BIN" ]; then
    actual=$(sha256sum "$BIN" | cut -d' ' -f1)
    if [ "$actual" = "$EXPECT_SHA" ]; then
      ok "installed Go binary sha256 matches --expect-sha256"
    else
      fail "installed Go binary sha256 $actual != expected $EXPECT_SHA"
    fi
  else
    fail "binary $BIN missing: cannot verify --expect-sha256"
  fi
fi
if [ -e "$ENVFILE" ]; then
  mode=$(stat -c '%a' "$ENVFILE")
  [ "$mode" = "600" ] && ok "env file mode 600" || fail "env file mode $mode (must be 600)"
  info "owner=$(stat -c '%U:%G' "$ENVFILE") (contents never printed)"
  shutdown=$(sed -n 's/^CLOUDIF_HOMOLOGATION_SHUTDOWN_TIMEOUT=//p' "$ENVFILE" 2>/dev/null | sed -n '1p' | tr -d '[:space:]')
  if [ -n "$shutdown" ]; then
    s_num=${shutdown%s}; s_mult=1
    case "$shutdown" in
      *m) s_num=${shutdown%m}; s_mult=60 ;;
      *h) s_num=${shutdown%h}; s_mult=3600 ;;
    esac
    case "$s_num" in
      ''|*[!0-9]*) warn "could not parse CLOUDIF_HOMOLOGATION_SHUTDOWN_TIMEOUT=$shutdown" ;;
      *)
        if [ $((s_num * s_mult)) -lt 180 ]; then
          fail "CLOUDIF_HOMOLOGATION_SHUTDOWN_TIMEOUT=$shutdown is below the 180 s deploy budget"
        else
          ok "env SHUTDOWN_TIMEOUT=$shutdown covers the 180 s deploy budget"
        fi
        ;;
    esac
  else
    warn "env file has no SHUTDOWN_TIMEOUT (Go default 20s is below the 180s deploy budget)"
  fi
else
  warn "env file $ENVFILE absent"
fi

echo "== sqlite3 (state import)"
if command -v sqlite3 >/dev/null 2>&1; then
  v=$(sqlite3 --version | awk '{print $1}')
  ok "sqlite3 $v"
  v_major=${v%%.*}; v_rest=${v#*.}; v_minor=${v_rest%%.*}
  case "$v_major" in ''|*[!0-9]*) v_major=0 ;; esac
  case "$v_minor" in ''|*[!0-9]*) v_minor=0 ;; esac
  if [ "$v_major" -gt 3 ] || { [ "$v_major" -eq 3 ] && [ "$v_minor" -ge 33 ]; }; then
    ok "sqlite3 supports -json (3.33+)"
  else
    fail "sqlite3 $v is older than 3.33 (no -json)"
  fi
else
  warn "sqlite3 CLI absent: run import-state from a workstation against a copy"
fi

echo "== http (read-only)"
code=$(curl -sS -m 5 -o /dev/null -w '%{http_code}' "$BASE/health" 2>/dev/null || echo 000)
[ "$code" = "200" ] && ok "GET /health -> 200" || fail "GET /health -> $code"
body=$(curl -sS -m 5 "$BASE/health" 2>/dev/null || true)
case "$body" in
  *'"service":"production-homologation-executor"'*) ok "/health identifies the service" ;;
  *) warn "/health body unexpected: $(printf '%s' "$body" | sed -n '1p' | cut -c1-120)" ;;
esac
code=$(curl -sS -m 5 -o /dev/null -w '%{http_code}' "$BASE/readyz" 2>/dev/null || echo 000)
[ "$code" = "200" ] && ok "GET /readyz -> 200" || warn "GET /readyz -> $code (Go-only route; 404 on the Python unit is expected)"

token=""
case "$TOKEN_ENV" in
  ''|*[!A-Za-z0-9_]*) warn "invalid --token-env name: $TOKEN_ENV" ;;
  *) token=$(eval "printf '%s' \"\${$TOKEN_ENV:-}\"") ;;
esac
token_source=""
if [ -n "$token" ]; then
  token_source="environment ($TOKEN_ENV)"
elif [ -r "$ENVFILE" ] && [ -n "$TOKEN_ENV" ]; then
  case "$TOKEN_ENV" in
    *[!A-Za-z0-9_]*) ;;
    *)
      token=$(sed -n "s/^${TOKEN_ENV}=//p" "$ENVFILE" 2>/dev/null | sed -n '1p')
      [ -n "$token" ] && token_source="env file $ENVFILE"
      ;;
  esac
fi
if [ -n "$token" ]; then
  ok "token loaded from $token_source (not printed)"
  TMP=$(mktemp 2>/dev/null || echo "/tmp/phe-status.$$")
  trap 'rm -f "$TMP"' EXIT
  code=$(curl -sS -m 5 -o "$TMP" -w '%{http_code}' -H "Authorization: Bearer $token" "$BASE/v1/status" 2>/dev/null || echo 000)
  [ "$code" = "200" ] && ok "GET /v1/status -> 200" || fail "GET /v1/status -> $code"
  if [ "$code" = "200" ]; then
    if command -v python3 >/dev/null 2>&1; then
      python3 - "$TMP" <<'PY' 2>/dev/null || true
import json, sys
d = json.load(open(sys.argv[1]))
cur = d.get("current")
print(f"      current={cur.get('id') if cur else None} history={len(d.get('history') or [])}")
PY
    else
      info "response bytes=$(wc -c < "$TMP" | tr -d ' ') (python3 absent; not parsed)"
    fi
  fi
else
  warn "no token found in \$$TOKEN_ENV or $ENVFILE: /v1/status not probed"
fi

echo "== capacity"
df -h /var/lib/cloudif 2>/dev/null | sed 's/^/      /' || warn "df not available for /var/lib/cloudif"
awk '/MemAvailable/ {printf "      MemAvailable=%.1f GiB\n", $2/1048576}' /proc/meminfo 2>/dev/null || true

echo
if [ "$FAILS" -eq 0 ]; then echo "preflight: no FAIL"; exit 0; fi
echo "preflight: $FAILS FAIL(s)"; exit 1
