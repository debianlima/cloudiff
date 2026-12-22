#!/usr/bin/env bash
# Read-only preflight for the multiservice-preview-executor Python -> Go
# cutover. It changes nothing on the host: every check must pass before
# cutover.sh runs. Run as root on the host.
set -euo pipefail

PREFIX="${PREFIX:-/opt/cloudiff/multiservice-preview-executor}"
STATE_DIR="${STATE_DIR:-/var/lib/cloudif/multiservice-preview-executor}"
ENV_FILE="${ENV_FILE:-/etc/cloudif/multiservice-preview-executor.env}"
UNIT="${UNIT:-cloudif-multiservice-preview-executor.service}"
SERVICE_USER="${SERVICE_USER:-cloudiff-preview}"
CUTOVER_PATH="${CUTOVER_PATH:-conditional}"
BIN="${BIN:-}"
DEPLOY_DIR="${DEPLOY_DIR:-$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)}"

failures=0
pass() { printf 'PASS %s\n' "$*"; }
fail() { printf 'FAIL %s\n' "$*" >&2; failures=$((failures + 1)); }

[[ $(id -u) -eq 0 ]] && pass "running as root" || fail "must run as root"
[[ "$CUTOVER_PATH" == "conditional" || "$CUTOVER_PATH" == "full" ]] \
	&& pass "cutover path: $CUTOVER_PATH" || fail "CUTOVER_PATH must be conditional or full"

if [[ -f "$ENV_FILE" ]]; then
	mode="$(stat -c '%a' "$ENV_FILE")"
	if (( (8#$mode & 8#077) == 0 )); then
		pass "env file mode $mode does not expose secrets to group/world"
	else
		fail "env file mode $mode is too open (want 0600)"
	fi
	if grep -qE '^CLOUDIF_PREVIEW_EXECUTOR_TOKEN=.+' "$ENV_FILE"; then
		pass "bearer token is configured (value not printed)"
	else
		fail "CLOUDIF_PREVIEW_EXECUTOR_TOKEN is missing or empty in $ENV_FILE"
	fi
else
	fail "env file missing: $ENV_FILE"
fi

if systemctl is-active --quiet "$UNIT"; then
	pass "legacy unit active: $UNIT"
else
	fail "legacy unit is not active: $UNIT"
fi
fragment="$(systemctl show -p FragmentPath --value "$UNIT" 2>/dev/null || true)"
if [[ -n "$fragment" && -f "$fragment" ]]; then
	pass "legacy unit fragment: $fragment"
else
	fail "cannot locate the unit fragment for $UNIT"
fi
execstart="$(systemctl show -p ExecStart --value "$UNIT" 2>/dev/null || true)"
if [[ "$execstart" == *".py"* ]]; then
	pass "legacy ExecStart is the Python script"
else
	fail "legacy ExecStart does not look like the Python script: $execstart"
fi

[[ -f "$DEPLOY_DIR/$UNIT" ]] && pass "unit file available: $DEPLOY_DIR/$UNIT" \
	|| fail "unit file missing: $DEPLOY_DIR/$UNIT"

if [[ "$CUTOVER_PATH" == "conditional" ]]; then
	if { [[ -f "$ENV_FILE" ]] && grep -qE '^CLOUDIF_PREVIEW_STRICT_PAYLOAD=(1|true|yes|on)$' "$ENV_FILE"; } \
		|| grep -qE '^Environment=CLOUDIF_PREVIEW_STRICT_PAYLOAD=1$' "$DEPLOY_DIR/$UNIT" 2>/dev/null; then
		pass "conditional path: strict payload gate will be enabled"
	else
		fail "conditional path requires CLOUDIF_PREVIEW_STRICT_PAYLOAD=1 (env file or unit)"
	fi
fi

if [[ -n "$BIN" && -x "$BIN" ]]; then
	pass "candidate binary executable: $BIN"
	version="$("$BIN" -version 2>/dev/null | awk '{print $2}' || true)"
	[[ -n "$version" ]] && pass "candidate binary version: $version" \
		|| fail "candidate binary did not answer -version"
	if command -v file >/dev/null 2>&1; then
		desc="$(file -b "$BIN" 2>/dev/null || true)"
		if [[ "$desc" == *"ELF 64-bit"* && "$desc" == *"statically linked"* ]]; then
			pass "candidate binary is a static ELF 64-bit executable ($version)"
		else
			fail "candidate binary is not a static linux/amd64 ELF: $desc"
		fi
	fi
	sha256sum "$BIN" >/dev/null 2>&1 && pass "candidate binary readable for sha256" || fail "cannot read $BIN"
else
	fail "candidate binary missing or not executable (set BIN=/path/to/multiservice-preview-executor)"
fi

if id -u "$SERVICE_USER" >/dev/null 2>&1; then
	pass "service user exists: $SERVICE_USER"
else
	fail "service user missing: $SERVICE_USER"
fi
if [[ -d "$STATE_DIR" ]]; then
	pass "state dir exists: $STATE_DIR"
	if id -u "$SERVICE_USER" >/dev/null 2>&1 \
		&& runuser -u "$SERVICE_USER" -- test -w "$STATE_DIR" 2>/dev/null; then
		pass "state dir writable by $SERVICE_USER"
	else
		fail "state dir not writable by $SERVICE_USER: $STATE_DIR"
	fi
else
	pass "state dir absent: $STATE_DIR (StateDirectory= creates it at start)"
fi
if [[ -f "$STATE_DIR/previews.json" ]]; then
	if command -v python3 >/dev/null 2>&1; then
		if python3 -c 'import json,sys; d=json.load(open(sys.argv[1])); assert d.get("version")==1' \
			"$STATE_DIR/previews.json" 2>/dev/null; then
			pass "existing previews.json is a valid version 1 state document"
		else
			fail "existing previews.json is not a valid version 1 state document"
		fi
	else
		printf 'WARN python3 missing: skipped previews.json validation\n'
	fi
fi
if [[ -f "$STATE_DIR/previews.db" ]]; then
	pass "legacy SQLite present (will NOT be read by Go; previews expire by TTL)"
fi

if command -v docker >/dev/null 2>&1 && docker version --format '{{.Server.Version}}' >/dev/null 2>&1; then
	pass "Docker daemon reachable: $(docker version --format '{{.Server.Version}}')"
else
	fail "Docker daemon not reachable"
fi

if [[ -d "$PREFIX" && -e "$PREFIX/current" && ! -L "$PREFIX/current" ]]; then
	fail "$PREFIX/current exists and is not a symlink; refusing to replace a directory"
fi

if (( failures > 0 )); then
	printf 'PREFLIGHT FAILED: %d check(s)\n' "$failures" >&2
	exit 1
fi
printf 'PREFLIGHT OK\n'
