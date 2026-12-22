#!/usr/bin/env bash
# Read-only watchdog for the production-public executor. Suitable for a
# systemd timer (deploy/cloudif-production-public-watchdog.timer).
# Default: reports PASS/FAIL and exits 1 on failure. It only restarts the unit
# when explicitly called with --restart, and only after --restart-after
# consecutive failures. Never prints or reads the bearer token.
set -euo pipefail

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
# shellcheck source=scripts/lib.sh
. "$SCRIPT_DIR/lib.sh"

BASE="${PPE_BASE_URL:-http://10.62.91.2:18220}"
UNIT="${PPE_UNIT:-cloudif-production-public-executor.service}"
NETWORK="${PPE_NETWORK:-cloudif-publications}"
ALIAS="${PPE_ALIAS:-cloudif-production-active}"
GATEWAY_URL="${PPE_GATEWAY_URL:-http://10.62.91.2:18150/production/atalhos-cloudif-iff1860746/}"
STATE_FILE="${PPE_STATE_FILE:-/var/lib/cloudif/production-public/state.json}"
DOCKER="${PPE_DOCKER_BIN:-docker}"
RESTART=0
RESTART_AFTER=3
FAIL_STATE="/run/cloudif-production-public/watchdog.failures"

while [ "$#" -gt 0 ]; do
  case "$1" in
    --base) BASE="$2"; shift 2 ;;
    --unit) UNIT="$2"; shift 2 ;;
    --network) NETWORK="$2"; shift 2 ;;
    --alias) ALIAS="$2"; shift 2 ;;
    --gateway-url) GATEWAY_URL="$2"; shift 2 ;;
    --no-gateway) GATEWAY_URL=""; shift ;;
    --state-file) STATE_FILE="$2"; shift 2 ;;
    --restart) RESTART=1; shift ;;
    --restart-after) RESTART_AFTER="$2"; shift 2 ;;
    --failure-state) FAIL_STATE="$2"; shift 2 ;;
    -h|--help) sed -n '2,9p' "$0"; exit 0 ;;
    *) echo "unknown argument: $1" >&2; exit 2 ;;
  esac
done

FAILS=0
ok()  { printf 'PASS  %s\n' "$*"; }
bad() { printf 'FAIL  %s\n' "$*"; FAILS=$((FAILS+1)); }

systemctl is-active --quiet "$UNIT" && ok "unit active: $UNIT" || bad "unit not active: $UNIT"

health="$(curl -sS -m 4 "$BASE/health" 2>/dev/null || true)"
[ "$health" = '{"ok":true,"service":"production-public-executor"}' ] && ok "health exact" || bad "health unexpected: ${health:0:120}"

ready_code="$(curl -sS -m 4 -o /tmp/ppe-watchdog-ready.$$ -w '%{http_code}' "$BASE/readyz" 2>/dev/null || echo 000)"
ready_body="$(cat /tmp/ppe-watchdog-ready.$$ 2>/dev/null || true)"
rm -f /tmp/ppe-watchdog-ready.$$
if [ "$ready_code" = 200 ] && printf '%s' "$ready_body" | grep -q '"ready":true'; then
  ok "readyz 200 ready=true"
else
  bad "readyz code=$ready_code body=${ready_body:0:120}"
fi

holders="$(alias_holders "$DOCKER" "$NETWORK" "$ALIAS" || true)"
holder_count="$(printf '%s\n' "$holders" | sed '/^$/d' | wc -l | tr -d ' ')"
if [ "$holder_count" = 1 ]; then
  ok "alias $ALIAS holder=$holders"
  if [ -r "$STATE_FILE" ]; then
    expected="$(python3 - "$STATE_FILE" <<'PY' 2>/dev/null || true
import json, sys
d = json.load(open(sys.argv[1], encoding="utf-8"))
cur = None
for r in d.get("releases") or []:
    if r.get("id") == d.get("current_release_id"):
        cur = r.get("container_name")
print(cur or "")
PY
)"
    if [ -n "$expected" ] && [ "$expected" != "$holders" ]; then
      bad "alias holder $holders differs from ledger current $expected"
    elif [ -n "$expected" ]; then
      ok "alias holder matches ledger current"
    fi
  fi
else
  bad "alias holders=$holder_count (${holders:-none})"
fi

if [ -n "$GATEWAY_URL" ]; then
  gw="$(curl -sS -m 5 -o /dev/null -w '%{http_code} %{time_total}' "$GATEWAY_URL" 2>/dev/null || echo '000 0')"
  gw_code="${gw%% *}"; gw_time="${gw##* }"
  if [ "$gw_code" = 200 ]; then ok "gateway 200 in ${gw_time}s"; else bad "gateway response: $gw"; fi
fi

if [ "$FAILS" -eq 0 ]; then
  rm -f "$FAIL_STATE" 2>/dev/null || true
  exit 0
fi

if [ "$RESTART" = 1 ]; then
  mkdir -p "$(dirname "$FAIL_STATE")"
  count=0
  [ -r "$FAIL_STATE" ] && count="$(cat "$FAIL_STATE" 2>/dev/null || echo 0)"
  count=$((count + 1))
  printf '%s\n' "$count" > "$FAIL_STATE"
  log "watchdog consecutive failures=$count/$RESTART_AFTER"
  if [ "$count" -ge "$RESTART_AFTER" ]; then
    log "restarting $UNIT after $count consecutive failures"
    systemctl restart "$UNIT" || true
    rm -f "$FAIL_STATE" 2>/dev/null || true
  fi
fi
exit 1
