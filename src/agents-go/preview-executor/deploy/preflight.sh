#!/usr/bin/env bash
# Cutover preflight for the preview-executor Go replacement.
# Read-only: it changes nothing. Every check must pass before cutover.sh runs.
set -euo pipefail

PREFIX="${PREFIX:-/opt/cloudiff/preview-executor}"
STATE_DIR="${STATE_DIR:-/var/lib/cloudif/preview-executor}"
ENV_FILE="${ENV_FILE:-/etc/cloudif/preview-executor.env}"
LEGACY_UNIT="${LEGACY_UNIT:-cloudif-preview-executor.service}"
GO_UNIT="${GO_UNIT:-cloudif-preview-executor-go.service}"
SHADOW_LEDGER="${SHADOW_LEDGER:-$STATE_DIR/shadow.jsonl}"
BIN="${BIN:-$PREFIX/current/bin/preview-executor}"
DB="${DB:-$STATE_DIR/previews.sqlite3}"
SERVICE_USER="${SERVICE_USER:-cloudif-preview}"
REQUIRED_API="${REQUIRED_API:-1.43}"
SHADOW_MIN="${SHADOW_MIN:-24h}"
SHADOW_GAP="${SHADOW_GAP:-6m}"
SHADOW_MAX_AGE="${SHADOW_MAX_AGE:-10m}"
SQLITE3="${SQLITE3:-sqlite3}"
DEPLOY_DIR="${DEPLOY_DIR:-$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)}"

failures=0
pass() { printf 'PASS %s\n' "$*"; }
fail() { printf 'FAIL %s\n' "$*" >&2; failures=$((failures + 1)); }

[[ $(id -u) -eq 0 ]] && pass "running as root" || fail "must run as root"

if [[ -x "$BIN" ]]; then
	pass "binary executable: $BIN"
	version="$("$BIN" version 2>/dev/null | awk '{print $2}')"
	[[ -n "$version" ]] && pass "binary version: $version" || fail "binary did not report a version"
else
	fail "binary missing or not executable: $BIN"
	version=""
fi

if [[ -f "$ENV_FILE" ]]; then
	mode="$(stat -c '%a' "$ENV_FILE")"
	if (( (8#$mode & 8#077) == 0 )); then
		pass "env file mode $mode does not expose secrets to group/world"
	else
		fail "env file mode $mode is too open (want 0600/0640)"
	fi
	token_value="$(grep -E '^CLOUDIF_PREVIEW_EXECUTOR_TOKEN=' "$ENV_FILE" | tail -n1 | cut -d= -f2- || true)"
	if [[ -z "${token_value//[[:space:]]/}" ]]; then
		token_value="$(grep -E '^CLOUDIFF_PREVIEW_EXECUTOR_TOKEN=' "$ENV_FILE" | tail -n1 | cut -d= -f2- || true)"
	fi
	if [[ -n "${token_value//[[:space:]]/}" ]]; then
		pass "bearer token is configured (value not printed)"
	else
		fail "CLOUDIF_PREVIEW_EXECUTOR_TOKEN (or CLOUDIFF alias) is missing or empty"
	fi
else
	fail "env file missing: $ENV_FILE"
fi

if id -u "$SERVICE_USER" >/dev/null 2>&1; then
	pass "service user exists: $SERVICE_USER"
	if runuser -u "$SERVICE_USER" -- test -w "$STATE_DIR"; then
		pass "state dir writable by $SERVICE_USER: $STATE_DIR"
	else
		fail "state dir not writable by $SERVICE_USER: $STATE_DIR"
	fi
	if getent group docker >/dev/null 2>&1 && grep -qE '^SupplementaryGroups=.*\bdocker\b' "$DEPLOY_DIR/$GO_UNIT" 2>/dev/null; then
		pass "unit grants SupplementaryGroups=docker (socket $(stat -c '%A %G' /run/docker.sock 2>/dev/null || echo missing))"
	else
		fail "unit does not grant docker group access to $SERVICE_USER"
	fi
else
	fail "service user missing: $SERVICE_USER"
fi

api="$(docker version --format '{{.Server.APIVersion}}' 2>/dev/null || true)"
if [[ -n "$api" ]]; then
	lowest="$(printf '%s\n%s\n' "$api" "$REQUIRED_API" | sort -V | head -n1)"
	if [[ "$lowest" == "$REQUIRED_API" ]]; then
		pass "Docker Engine API $api >= $REQUIRED_API"
	else
		fail "Docker Engine API $api < $REQUIRED_API"
	fi
else
	fail "cannot read Docker Server.APIVersion"
fi

network="$(grep -E '^CLOUDIFF_PREVIEW_EXECUTOR_NETWORK=' "$ENV_FILE" 2>/dev/null | tail -n1 | cut -d= -f2- || true)"
network="${network:-cloudif-publications}"
if docker network inspect "$network" >/dev/null 2>&1; then
	pass "preview network exists: $network"
else
	fail "preview network missing: $network"
fi

if systemctl is-active --quiet "$LEGACY_UNIT"; then
	pass "legacy unit active: $LEGACY_UNIT"
else
	fail "legacy unit is not active: $LEGACY_UNIT"
fi
if systemctl is-active --quiet "$GO_UNIT" || systemctl is-enabled --quiet "$GO_UNIT" 2>/dev/null; then
	fail "Go unit is already active/enabled: $GO_UNIT (remove the previous attempt first)"
else
	pass "Go unit not active/enabled yet: $GO_UNIT"
fi
[[ -f "$DEPLOY_DIR/$GO_UNIT" ]] && pass "unit file available: $DEPLOY_DIR/$GO_UNIT" || fail "unit file missing: $DEPLOY_DIR/$GO_UNIT"

if [[ -f "$DB" ]]; then
	if command -v "$SQLITE3" >/dev/null 2>&1; then
		count="$("$SQLITE3" "$DB" 'select count(*) from previews;' 2>/dev/null || true)"
		if [[ "$count" =~ ^[0-9]+$ ]]; then
			pass "legacy SQLite readable: $count previews"
		else
			fail "cannot count rows in $DB"
		fi
	else
		fail "sqlite3 not installed: $SQLITE3"
	fi
else
	fail "legacy SQLite missing: $DB"
fi

if [[ -x "$BIN" && -f "$SHADOW_LEDGER" ]]; then
	if "$BIN" shadow-gate -ledger "$SHADOW_LEDGER" -min-duration "$SHADOW_MIN" \
		-max-gap "$SHADOW_GAP" -max-age "$SHADOW_MAX_AGE" -require-docker-api "$REQUIRED_API" \
		${version:+-expect-version "$version"} >/dev/null 2>&1; then
		pass "shadow ledger passes: $SHADOW_LEDGER (>= $SHADOW_MIN, gap <= $SHADOW_GAP)"
	else
		fail "shadow ledger does not pass the 24 h gate: $SHADOW_LEDGER"
	fi
else
	fail "shadow ledger missing or binary not executable: $SHADOW_LEDGER"
fi

if df -Pk "$STATE_DIR" | awk 'NR==2 {exit !($4 > 102400)}'; then
	pass "at least 100 MiB free under $STATE_DIR"
else
	fail "less than 100 MiB free under $STATE_DIR"
fi

if (( failures > 0 )); then
	printf '\n%d preflight check(s) failed; cutover must not start.\n' "$failures" >&2
	exit 1
fi
printf '\nAll preflight checks passed.\n'
