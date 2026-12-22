#!/usr/bin/env bash
# Rollback from the Go executor to the Python service (CUTOVER.md section 5).
# Default is a dry-run. Pass --yes to mutate. Never deletes state.sqlite3 or
# the Go state.json; it restores the Python unit from the pre-cutover backup
# saved by preflight.sh --window-dir.
set -euo pipefail

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
# shellcheck source=scripts/lib.sh
. "$SCRIPT_DIR/lib.sh"

WINDOW_DIR="/root/cutover-$(date -u +%Y%m%d)"
STATE_DIR="/var/lib/cloudif/production-public"
ENV_FILE="/etc/cloudif/production-public.env"
UNIT="cloudif-production-public-executor.service"
UNIT_PATH="/etc/systemd/system/$UNIT"
LIB_DIR="/usr/local/lib/cloudif/production-public-executor"
BASE="http://10.62.91.2:18220"
PY_UNIT_BACKUP=""
APPLY=0

while [ "$#" -gt 0 ]; do
  case "$1" in
    --window-dir) WINDOW_DIR="$2"; shift 2 ;;
    --state-dir) STATE_DIR="$2"; shift 2 ;;
    --env-file) ENV_FILE="$2"; shift 2 ;;
    --unit) UNIT="$2"; UNIT_PATH="/etc/systemd/system/$UNIT"; shift 2 ;;
    --python-unit-backup) PY_UNIT_BACKUP="$2"; shift 2 ;;
    --base) BASE="$2"; shift 2 ;;
    --yes) APPLY=1; shift ;;
    -h|--help) sed -n '2,7p' "$0"; exit 0 ;;
    *) echo "unknown argument: $1" >&2; exit 2 ;;
  esac
done

[ -n "$PY_UNIT_BACKUP" ] || PY_UNIT_BACKUP="$WINDOW_DIR/python-unit.service.bak"
STATE_JSON="$STATE_DIR/state.json"
SQLITE="$STATE_DIR/state.sqlite3"
RESTORE_SQL="$WINDOW_DIR/restore.sql"
ROLLBACK_BAK="$WINDOW_DIR/state.sqlite3.before-rollback"

log "rollback mode: $([ "$APPLY" = 1 ] && echo APPLY || echo DRY-RUN)"
log "window=$WINDOW_DIR state_dir=$STATE_DIR unit=$UNIT"

need_cmd python3
need_cmd sqlite3
need_cmd systemctl
need_cmd curl
if [ "$APPLY" = 1 ]; then require_root; fi

[ -r "$STATE_JSON" ] || die "Go ledger not found: $STATE_JSON"
[ -r "$SQLITE" ] || die "legacy SQLite ledger not found: $SQLITE"
[ -r "$PY_UNIT_BACKUP" ] || die "Python unit backup missing: $PY_UNIT_BACKUP (create it with scripts/preflight.sh --window-dir DIR before installing the Go unit)"
if ! grep -Eq 'ExecStart=.*\.py' "$PY_UNIT_BACKUP"; then
  die "refusing rollback: $PY_UNIT_BACKUP ExecStart does not look like the Python unit"
fi
if grep -q '/usr/local/lib/cloudif/production-public-executor/production-public-executor' "$PY_UNIT_BACKUP"; then
  die "refusing rollback: $PY_UNIT_BACKUP points at the Go binary, not Python"
fi

go_count="$(python3 - "$STATE_JSON" <<'PY'
import json, sys
with open(sys.argv[1], encoding="utf-8") as fh:
    d = json.load(fh)
print(len(d.get("releases") or []))
PY
)"
sqlite_count="$(sqlite3 "$SQLITE" 'select count(*) from releases;')"
log "go ledger releases=$go_count sqlite releases=$sqlite_count"

if [ "$go_count" = "$sqlite_count" ]; then
  log "ledger unchanged by Go (counts equal): skipping SQL export/apply"
  NEED_SQL=0
elif [ "$go_count" -gt "$sqlite_count" ]; then
  NEED_SQL=1
  log "Go ledger has additional releases: export/apply required"
else
  die "Go ledger has fewer releases ($go_count) than SQLite ($sqlite_count): refusing automatic rollback"
fi

if [ "$NEED_SQL" = 1 ]; then
  if [ -x "$LIB_DIR/state-migrate" ] || command -v state-migrate >/dev/null 2>&1; then :; else die "state-migrate not found in $LIB_DIR or PATH"; fi
  MIGRATE="$LIB_DIR/state-migrate"; [ -x "$MIGRATE" ] || MIGRATE="$(command -v state-migrate)"
else
  MIGRATE=""
fi

run_step() {
  if [ "$APPLY" = 1 ]; then
    "$@"
  else
    printf 'WOULD RUN: '; printf '%q ' "$@"; printf '\n'
  fi
}

if [ "$NEED_SQL" = 1 ]; then
  mkdir -p "$WINDOW_DIR"
  run_step "$MIGRATE" -export-sql -dir "$STATE_DIR" > "$RESTORE_SQL" || die "state-migrate export failed"
  if [ "$APPLY" = 1 ]; then
    [ -s "$RESTORE_SQL" ] || die "exported SQL is empty: $RESTORE_SQL"
    grep -q '^INSERT INTO releases' "$RESTORE_SQL" || die "exported SQL has no releases INSERT"
    log "exported $(grep -c '^INSERT INTO releases' "$RESTORE_SQL") release rows to $RESTORE_SQL"
    sqlite3 "$SQLITE" ".backup '$ROLLBACK_BAK'" || die "SQLite backup before rollback failed"
    sha256_file "$ROLLBACK_BAK" | tee "$ROLLBACK_BAK.sha256"
    sqlite3 "$SQLITE" < "$RESTORE_SQL" || die "applying restore.sql failed"
    new_count="$(sqlite3 "$SQLITE" 'select count(*) from releases;')"
    [ "$new_count" = "$go_count" ] || die "post-restore SQLite count $new_count != go ledger count $go_count"
    log "SQLite restored: releases=$new_count"
  fi
fi

# Stop the Go service.
if [ "$APPLY" = 1 ]; then
  systemctl stop "$UNIT" || true
  for _ in $(seq 1 30); do
    if ! ss -ltnp 2>/dev/null | grep -q ':18220'; then break; fi
    sleep 1
  done
  ss -ltnp 2>/dev/null | grep -q ':18220' && die "port 18220 still busy after stopping $UNIT"
  log "port 18220 free"
else
  printf 'WOULD RUN: systemctl stop %s\n' "$UNIT"
fi

run_step install -o root -g root -m 0644 "$PY_UNIT_BACKUP" "$UNIT_PATH"
run_step systemctl daemon-reload
run_step systemd-analyze verify "$UNIT_PATH"
run_step systemctl start "$UNIT"
if [ "$APPLY" = 1 ]; then
  sleep 2
  systemctl is-active --quiet "$UNIT" || die "Python unit did not start"
fi

if [ "$APPLY" = 1 ]; then
  code="$(curl -sS -m 5 -o "$WINDOW_DIR/health.rolledback" -w '%{http_code}' "$BASE/health" || true)"
  [ "$code" = 200 ] || die "Python /health returned $code"
  ready="$(curl -sS -m 5 -o "$WINDOW_DIR/readyz.rolledback" -w '%{http_code}' "$BASE/readyz" || true)"
  log "health=$code readyz=$ready"
  token="$(env_token "$ENV_FILE")"
  curl -sS -m 10 -H "Authorization: Bearer $token" "$BASE/v1/status" > "$WINDOW_DIR/status.rolledback.json"
  if [ -s "$WINDOW_DIR/status.before.json" ]; then
    if python3 - "$WINDOW_DIR/status.before.json" "$WINDOW_DIR/status.rolledback.json" <<'PY'
import json, sys
a = json.load(open(sys.argv[1], encoding="utf-8"))
b = json.load(open(sys.argv[2], encoding="utf-8"))
if a != b:
    raise SystemExit("status differs from baseline")
PY
    then log "status matches baseline"; else log "WARN status differs from baseline; see $WINDOW_DIR/status.rolledback.json"; fi
  fi
  log "rollback complete; Go binary/unit remain installed, state.json kept for forensics"
else
  log "dry-run complete; re-run with --yes to apply"
fi
