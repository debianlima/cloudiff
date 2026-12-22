#!/usr/bin/env bash
# Read-only preflight for the production-public-executor cutover (G4).
# Usage: scripts/preflight.sh [--window-dir DIR] [--backup-state]
# Default: no mutation. --window-dir copies the Python unit file and records
# baseline status/containers/network counts. --backup-state also performs the
# SQLite .backup and records its SHA-256.
set -euo pipefail

BASE="http://10.62.91.2:18220"
ENV_FILE="/etc/cloudif/production-public.env"
STATE_DIR="/var/lib/cloudif/production-public"
NETWORK="cloudif-publications"
ALIAS="cloudif-production-active"
UNIT="cloudif-production-public-executor.service"
GATEWAY_URL="http://10.62.91.2:18150/production/atalhos-cloudif-iff1860746/"
PY_SOURCE="/srv/cloudif/app-pointers/production-public-executor-current/cloudif-production-public-executor.py"
PY_SHA="62d23374b670a9a5c76626fcc9739fa621026b1354233bba87561873b2de6483"
DOCKER="docker"
WINDOW_DIR=""
BACKUP_STATE=0

while [ "$#" -gt 0 ]; do
  case "$1" in
    --window-dir) WINDOW_DIR="$2"; shift 2 ;;
    --backup-state) BACKUP_STATE=1; shift ;;
    -h|--help) sed -n '2,8p' "$0"; exit 0 ;;
    *) echo "unknown argument: $1" >&2; exit 2 ;;
  esac
done

PASS=0; FAIL=0
ok()   { printf 'PASS  %s\n' "$*"; PASS=$((PASS+1)); }
bad()  { printf 'FAIL  %s\n' "$*"; FAIL=$((FAIL+1)); }
check(){ local label="$1"; shift; if "$@" >/dev/null 2>&1; then ok "$label"; else bad "$label"; fi; }

need_cmd() { command -v "$1" >/dev/null 2>&1 || { bad "missing command: $1"; return 1; }; }

for c in "$DOCKER" curl python3 sqlite3 systemctl ss sha256sum; do
  if need_cmd "$c"; then ok "command present: $c"; fi
done

if [ -n "$WINDOW_DIR" ]; then
  mkdir -p "$WINDOW_DIR"
  if [ -f "/etc/systemd/system/$UNIT" ]; then
    cp -a "/etc/systemd/system/$UNIT" "$WINDOW_DIR/python-unit.service.bak"
    sha256sum "$WINDOW_DIR/python-unit.service.bak" | tee "$WINDOW_DIR/python-unit.service.sha256"
    ok "saved Python unit backup in $WINDOW_DIR/python-unit.service.bak"
  else
    bad "unit file missing: /etc/systemd/system/$UNIT"
  fi
  curl -sS -m 5 -H "Authorization: Bearer $(python3 - "$ENV_FILE" <<'PY'
import sys
for line in open(sys.argv[1], encoding="utf-8"):
    line = line.strip()
    if line.startswith("CLOUDIF_PRODUCTION_PUBLIC_TOKEN="):
        print(line.split("=", 1)[1].strip()); break
PY
)" "$BASE/v1/status" > "$WINDOW_DIR/status.before.json" || bad "baseline status capture failed"
  "$DOCKER" ps -a --format '{{.Names}}' > "$WINDOW_DIR/containers.before" 2>/dev/null || true
  "$DOCKER" network inspect "$NETWORK" --format '{{range .Containers}}{{.Name}} {{end}}' > "$WINDOW_DIR/network.before" 2>/dev/null || true
  sqlite3 "$STATE_DIR/state.sqlite3" 'select count(*) from releases;' > "$WINDOW_DIR/release-count.before" 2>/dev/null || true
  ok "window baseline recorded in $WINDOW_DIR"
fi

systemctl is-active --quiet "$UNIT" && ok "unit active: $UNIT" || bad "unit not active: $UNIT"
if systemctl show "$UNIT" -p ExecStart --value 2>/dev/null | grep -q 'production-public-executor.py'; then
  ok "unit ExecStart is the Python implementation"
else
  bad "unit ExecStart is not the Python implementation (unexpected before cutover)"
fi
ss -ltnp 2>/dev/null | grep ':18220' | grep -q python && ok "port 18220 owned by Python" || bad "port 18220 not owned by Python or ss unavailable"

if [ -f "$PY_SOURCE" ]; then
  got="$(sha256sum "$PY_SOURCE" | awk '{print $1}')"
  [ "$got" = "$PY_SHA" ] && ok "Python source SHA-256 matches CONTRACT.md" || bad "Python source SHA-256 differs: $got"
else
  bad "Python source not found: $PY_SOURCE"
fi

if [ -f "$STATE_DIR/state.sqlite3" ]; then
  ok "state.sqlite3 present: $(stat -c '%U:%G %a' "$STATE_DIR/state.sqlite3" 2>/dev/null || true)"
else
  bad "state.sqlite3 missing in $STATE_DIR"
fi
[ -f "$STATE_DIR/state.json" ] && warn_note="state.json already exists (pre-cutover check expects only SQLite)" || true
if [ -n "${warn_note:-}" ]; then printf 'WARN  %s\n' "$warn_note"; fi

avail_kb="$(df -Pk "$STATE_DIR" 2>/dev/null | awk 'NR==2 {print $4}' || true)"
if [ -n "$avail_kb" ] && [ "$avail_kb" -ge 1048576 ]; then ok "state dir free space >= 1 GiB"; else bad "state dir free space < 1 GiB or unknown"; fi

subnet="$("$DOCKER" network inspect "$NETWORK" --format '{{range .IPAM.Config}}{{.Subnet}} {{end}}' 2>/dev/null | awk '{print $1}')"
if [ "$subnet" = "172.23.0.0/16" ]; then
  ok "network subnet $subnet matches unit IPAddressAllow"
elif [ -n "$subnet" ] && systemctl show "$UNIT" -p IPAddressAllow --value 2>/dev/null | grep -q "$subnet"; then
  ok "network subnet $subnet is allowed by unit IPAddressAllow"
else
  bad "network subnet '${subnet:-unknown}' is not allowed by the unit (adjust IPAddressAllow and re-verify)"
fi

holders="$("$DOCKER" network inspect "$NETWORK" --format '{{range .Containers}}{{.Name}} {{end}}' 2>/dev/null | tr ' ' '\n' | sed '/^$/d' | while read -r name; do
  if "$DOCKER" inspect "$name" --format '{{json (index .NetworkSettings.Networks "'"$NETWORK"'").Aliases}}' 2>/dev/null | grep -q "\"$ALIAS\""; then echo "$name"; fi
done)"
holder_count="$(printf '%s\n' "$holders" | sed '/^$/d' | wc -l | tr -d ' ')"
if [ "$holder_count" = "1" ]; then
  ok "alias $ALIAS has exactly one holder: $holders"
  ledger_holder="$(sqlite3 "$STATE_DIR/state.sqlite3" "select container_name from releases where status='active' order by id desc limit 1;" 2>/dev/null || true)"
  if [ -n "$ledger_holder" ] && [ "$ledger_holder" != "$holders" ]; then
    bad "alias holder $holders differs from active ledger release $ledger_holder"
  elif [ -n "$ledger_holder" ]; then
    ok "alias holder matches active ledger release: $ledger_holder"
  fi
else
  bad "alias $ALIAS holders: ${holder_count} (${holders:-none})"
fi

if [ -r "$ENV_FILE" ] && grep -q '^CLOUDIF_PRODUCTION_PUBLIC_TOKEN=' "$ENV_FILE"; then
  ok "token key present in $ENV_FILE (value not printed)"
else
  bad "token key missing in $ENV_FILE"
fi

gw="$(curl -sS -m 5 -o /dev/null -w '%{http_code} %{time_total}' "$GATEWAY_URL" 2>/dev/null || echo '000 0')"
gw_code="${gw%% *}"; gw_time="${gw##* }"
[ "$gw_code" = "200" ] && awk -v t="$gw_time" 'BEGIN {exit !(t < 1.0)}' && ok "gateway 200 in ${gw_time}s" || bad "gateway response: $gw (want 200 in <1s)"

if [ -f "$WINDOW_DIR/release-count.before" ] && [ "$BACKUP_STATE" = 1 ]; then
  [ "$(id -u)" = 0 ] || bad "--backup-state requires root"
  ts="$(date -u +%Y%m%d-%H%M%S)"
  sqlite3 "$STATE_DIR/state.sqlite3" ".backup '$WINDOW_DIR/state.sqlite3.bak'" && {
    sha256sum "$WINDOW_DIR/state.sqlite3.bak" | tee "$WINDOW_DIR/state.sqlite3.bak.sha256"
    ok "SQLite backup written to $WINDOW_DIR/state.sqlite3.bak"
  } || bad "SQLite backup failed"
fi

printf '\npreflight summary: PASS=%d FAIL=%d\n' "$PASS" "$FAIL"
[ "$FAIL" -eq 0 ]
