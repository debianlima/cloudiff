#!/usr/bin/env bash
# Rollback: stop the Go preview-executor and bring the untouched Python unit
# back on the same address/port. The legacy SQLite is never written by Go, so
# it is the recovery source of truth.
#
# Usage:
#   ./rollback.sh                 # interactive confirmation
#   ./rollback.sh --auto          # used by cutover.sh on failure
set -Eeuo pipefail
umask 077

PREFIX="${PREFIX:-/opt/cloudiff/preview-executor}"
STATE_DIR="${STATE_DIR:-/var/lib/cloudif/preview-executor}"
ENV_FILE="${ENV_FILE:-/etc/cloudif/preview-executor.env}"
LEGACY_UNIT="${LEGACY_UNIT:-cloudif-preview-executor.service}"
GO_UNIT="${GO_UNIT:-cloudif-preview-executor-go.service}"
DB="${DB:-$STATE_DIR/previews.sqlite3}"
BACKUP_ROOT="${BACKUP_ROOT:-/var/backups/cloudiff/preview-executor}"
BACKUP_DIR="${BACKUP_DIR:-}"

AUTO=0
[[ "${1:-}" == "--auto" ]] && AUTO=1

log() { printf '[rollback] %s\n' "$*"; }
die() { printf '[rollback] ERROR: %s\n' "$*" >&2; exit 1; }

[[ $(id -u) -eq 0 ]] || die "must run as root"
systemctl cat "$LEGACY_UNIT" >/dev/null 2>&1 || die "legacy unit not installed: $LEGACY_UNIT"

if (( AUTO == 0 )); then
	printf 'Rollback preview-executor to %s? [yes/NO] ' "$LEGACY_UNIT"
	read -r answer
	[[ "$answer" == "yes" ]] || die "aborted"
fi

if [[ -z "$BACKUP_DIR" && -d "$BACKUP_ROOT" ]]; then
	BACKUP_DIR="$(find "$BACKUP_ROOT" -mindepth 1 -maxdepth 1 -type d | sort | tail -n1)"
fi

DB_BEFORE=""
if [[ -f "$DB" ]]; then
	DB_BEFORE="$(sha256sum "$DB" | awk '{print $1}')"
fi

log "stopping Go unit $GO_UNIT"
systemctl stop "$GO_UNIT" 2>/dev/null || true
systemctl disable "$GO_UNIT" >/dev/null 2>&1 || true
for _ in $(seq 1 30); do
	systemctl is-active --quiet "$GO_UNIT" || break
	sleep 1
done
if systemctl is-active --quiet "$GO_UNIT"; then
	die "Go unit did not stop"
fi

log "starting legacy unit $LEGACY_UNIT"
systemctl start "$LEGACY_UNIT"
for _ in $(seq 1 30); do
	if systemctl is-active --quiet "$LEGACY_UNIT"; then
		break
	fi
	sleep 1
done
systemctl is-active --quiet "$LEGACY_UNIT" || die "legacy unit did not become active"
systemctl enable "$LEGACY_UNIT" >/dev/null 2>&1 || true

ADDR="$(grep -E '^CLOUDIFF_PREVIEW_EXECUTOR_ADDR=' "$ENV_FILE" 2>/dev/null | tail -n1 | cut -d= -f2- || true)"
ADDR="${ADDR:-10.62.91.2:18215}"
BASE="http://$ADDR"
health=""
for _ in $(seq 1 30); do
	if health="$(curl -fsS --max-time 2 "$BASE/health" 2>/dev/null)"; then
		break
	fi
	sleep 1
done
[[ "$health" == *'"service":"preview-executor"'* ]] || die "legacy /health did not answer"
[[ "$health" == *'"listen_port":8080'* ]] || die "legacy /health contract mismatch"

if [[ -n "$DB_BEFORE" ]]; then
	DB_AFTER="$(sha256sum "$DB" | awk '{print $1}')"
	[[ "$DB_BEFORE" == "$DB_AFTER" ]] || die "legacy SQLite changed during rollback"
	if [[ -n "$BACKUP_DIR" && -f "$BACKUP_DIR/previews.sqlite3" ]]; then
		BACKUP_HASH="$(sha256sum "$BACKUP_DIR/previews.sqlite3" | awk '{print $1}')"
		if [[ "$BACKUP_HASH" != "$DB_AFTER" ]]; then
			log "WARNING: current SQLite differs from the cutover backup ($BACKUP_HASH vs $DB_AFTER)"
		else
			log "SQLite matches the cutover backup ($DB_AFTER)"
		fi
	fi
fi

log "rollback complete: $LEGACY_UNIT active on $ADDR"
log "Go state was preserved in $STATE_DIR for diagnosis; Go unit is stopped and disabled; $LEGACY_UNIT is enabled."
