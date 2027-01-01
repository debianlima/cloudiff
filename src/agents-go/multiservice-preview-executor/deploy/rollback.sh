#!/usr/bin/env bash
# Rollback: stop the Go executor and restore the untouched legacy Python unit
# fragment backed up by cutover.sh, on the same unit name, address and port.
#
# Usage:
#   ./rollback.sh              # interactive confirmation; newest backup
#   ./rollback.sh --auto       # used by cutover.sh on failure
#   BACKUP_DIR=/var/backups/cloudiff/multiservice-preview-executor/<ts> ./rollback.sh
#
# Go previews live in previews.json (the Python executor reads previews.db), so
# they are orphaned for the legacy process. This script only *lists* them; set
# CLEANUP_GO_PREVIEWS=1 to remove exactly the containers/networks recorded in
# previews.json (never a blanket cloudif-pv-* sweep that could hit live legacy
# previews).
set -Eeuo pipefail
umask 077

PREFIX="${PREFIX:-/opt/cloudiff/multiservice-preview-executor}"
STATE_DIR="${STATE_DIR:-/var/lib/cloudif/multiservice-preview-executor}"
ENV_FILE="${ENV_FILE:-/etc/cloudif/multiservice-preview-executor.env}"
UNIT="${UNIT:-cloudif-multiservice-preview-executor.service}"
BACKUP_ROOT="${BACKUP_ROOT:-/var/backups/cloudiff/multiservice-preview-executor}"
BACKUP_DIR="${BACKUP_DIR:-}"
CLEANUP_GO_PREVIEWS="${CLEANUP_GO_PREVIEWS:-0}"

AUTO=0
[[ "${1:-}" == "--auto" ]] && AUTO=1

log() { printf '[rollback] %s\n' "$*"; }
die() { printf '[rollback] ERROR: %s\n' "$*" >&2; exit 1; }

[[ $(id -u) -eq 0 ]] || die "must run as root"

if (( AUTO == 0 )); then
	printf 'Rollback %s to the legacy Python unit? [yes/NO] ' "$UNIT"
	read -r answer
	[[ "$answer" == "yes" ]] || die "aborted"
fi

if [[ -z "$BACKUP_DIR" && -d "$BACKUP_ROOT" ]]; then
	BACKUP_DIR="$(ls -1dt "$BACKUP_ROOT"/*/ 2>/dev/null | head -n1 || true)"
	BACKUP_DIR="${BACKUP_DIR%/}"
fi
[[ -n "$BACKUP_DIR" && -f "$BACKUP_DIR/legacy-unit.service" && -f "$BACKUP_DIR/legacy-unit-path.txt" ]] \
	|| die "backup not complete (need legacy-unit.service and legacy-unit-path.txt)"
FRAGMENT="$(cat "$BACKUP_DIR/legacy-unit-path.txt")"
[[ -n "$FRAGMENT" ]] || die "empty legacy unit path in backup"

log "stopping $UNIT"
systemctl stop "$UNIT" 2>/dev/null || true
for _ in $(seq 1 30); do
	systemctl is-active --quiet "$UNIT" || break
	sleep 1
done
systemctl is-active --quiet "$UNIT" && die "unit did not stop"

log "restoring legacy unit fragment to $FRAGMENT"
install -d -m 0755 "$(dirname "$FRAGMENT")"
install -m 0644 "$BACKUP_DIR/legacy-unit.service" "$FRAGMENT"
if [[ "$FRAGMENT" != "/etc/systemd/system/$UNIT" && -f "/etc/systemd/system/$UNIT" ]]; then
	rm -f "/etc/systemd/system/$UNIT"
fi
systemctl daemon-reload

if [[ -f "$BACKUP_DIR/current-pointer.txt" ]]; then
	previous="$(cat "$BACKUP_DIR/current-pointer.txt")"
	if [[ "$previous" == "ABSENT" ]]; then
		rm -f "$PREFIX/current"
	else
		ln -sfn "$previous" "$PREFIX/current"
	fi
	log "release pointer restored to: $previous"
fi

log "starting legacy unit $UNIT"
systemctl start "$UNIT"
for _ in $(seq 1 30); do
	systemctl is-active --quiet "$UNIT" && break
	sleep 1
done
systemctl is-active --quiet "$UNIT" || die "legacy unit did not become active"

HOST="$(grep -E '^CLOUDIF_MULTISERVICE_PREVIEW_EXECUTOR_HOST=' "$ENV_FILE" 2>/dev/null | tail -n1 | cut -d= -f2- || true)"
PORT="$(grep -E '^CLOUDIF_MULTISERVICE_PREVIEW_EXECUTOR_PORT=' "$ENV_FILE" 2>/dev/null | tail -n1 | cut -d= -f2- || true)"
BASE="http://${HOST:-10.62.91.2}:${PORT:-18227}"
health=""
for _ in $(seq 1 30); do
	if health="$(curl -fsS --max-time 2 "$BASE/health" 2>/dev/null)"; then
		break
	fi
	sleep 1
done
[[ "$health" == *'"ok":true'* ]] || die "legacy /health did not answer at $BASE"
[[ "$health" == *'"service":"cloudif-multiservice-preview-executor"'* ]] || die "legacy /health contract mismatch"
code="$(curl -s -o /dev/null -w '%{http_code}' --max-time 5 "$BASE/v1/previews" || true)"
[[ "$code" == "401" ]] || die "legacy /v1/previews without token answered $code (want 401)"

# Go-state orphans for the legacy executor.
if [[ -f "$STATE_DIR/previews.json" ]] && command -v python3 >/dev/null 2>&1; then
	python3 - "$STATE_DIR/previews.json" > "$BACKUP_DIR/orphans.txt" <<'PY'
import json
import sys

doc = json.load(open(sys.argv[1], encoding="utf-8"))
for preview_id, row in sorted((doc.get("previews") or {}).items()):
    if row.get("status") != "running":
        continue
    print("container " + preview_id.replace("_", "-"))
    for service in row.get("services_json") or []:
        name = service.get("container_name")
        if name:
            print("container " + name)
PY
fi

if [[ -f "$BACKUP_DIR/orphans.txt" ]] && [[ -s "$BACKUP_DIR/orphans.txt" ]]; then
	log "Go previews orphaned for the legacy executor (previews.json):"
	cat "$BACKUP_DIR/orphans.txt"
	if [[ "$CLEANUP_GO_PREVIEWS" == "1" ]] && command -v docker >/dev/null 2>&1; then
		while read -r kind name; do
			[[ "$kind" == "container" ]] || continue
			docker rm -f "$name" >/dev/null 2>&1 || true
		done < "$BACKUP_DIR/orphans.txt"
		log "removed the containers listed above (CLEANUP_GO_PREVIEWS=1); remove their networks with: docker network rm cloudif-pv-<24hex>"
	else
		log "to remove them: docker rm -f \$(awk '\$1==\"container\"{print \$2}' \"$BACKUP_DIR/orphans.txt\")"
	fi
fi

log "rollback complete: $UNIT (legacy Python) active on $BASE"
log "Go state preserved in $STATE_DIR/previews.json for diagnosis; backup in $BACKUP_DIR"
