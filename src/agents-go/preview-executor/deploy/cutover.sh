#!/usr/bin/env bash
# Gateado cutover: Python preview-executor -> Go preview-executor.
#
# The legacy unit is never overwritten. Both units bind the same address/port;
# only one is active. Rollback therefore stops the Go unit and starts the
# untouched Python unit.
#
# Requires an explicit confirmation:
#   CLOUDIFF_CUTOVER_CONFIRM=YES ./cutover.sh
set -Eeuo pipefail
umask 077

PREFIX="${PREFIX:-/opt/cloudiff/preview-executor}"
STATE_DIR="${STATE_DIR:-/var/lib/cloudif/preview-executor}"
ENV_FILE="${ENV_FILE:-/etc/cloudif/preview-executor.env}"
LEGACY_UNIT="${LEGACY_UNIT:-cloudif-preview-executor.service}"
GO_UNIT="${GO_UNIT:-cloudif-preview-executor-go.service}"
SHADOW_LEDGER="${SHADOW_LEDGER:-$STATE_DIR/shadow.jsonl}"
SHADOW_UNIT="${SHADOW_UNIT:-cloudif-preview-executor-shadow.service}"
BIN="${BIN:-$PREFIX/current/bin/preview-executor}"
DB="${DB:-$STATE_DIR/previews.sqlite3}"
SERVICE_USER="${SERVICE_USER:-cloudif-preview}"
REQUIRED_API="${REQUIRED_API:-1.43}"
SHADOW_MIN="${SHADOW_MIN:-24h}"
SHADOW_GAP="${SHADOW_GAP:-6m}"
SHADOW_MAX_AGE="${SHADOW_MAX_AGE:-10m}"
BACKUP_ROOT="${BACKUP_ROOT:-/var/backups/cloudiff/preview-executor}"
SQLITE3="${SQLITE3:-sqlite3}"
DEPLOY_DIR="${DEPLOY_DIR:-$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)}"

log() { printf '[cutover] %s\n' "$*"; }
die() { printf '[cutover] ERROR: %s\n' "$*" >&2; exit 1; }

[[ $(id -u) -eq 0 ]] || die "must run as root"
[[ "${CLOUDIFF_CUTOVER_CONFIRM:-}" == "YES" ]] || die "set CLOUDIFF_CUTOVER_CONFIRM=YES to authorise the cutover"
[[ -x "$BIN" ]] || die "binary not executable: $BIN"
command -v "$SQLITE3" >/dev/null || die "sqlite3 not installed: $SQLITE3"
command -v curl >/dev/null || die "curl not installed"
command -v python3 >/dev/null || die "python3 not installed"

VERSION="$("$BIN" version | awk '{print $2}')"
[[ -n "$VERSION" ]] || die "cannot read binary version"
TS="$(date -u +%Y%m%dT%H%M%SZ)"
BK="$BACKUP_ROOT/$TS"
CUTOVER_STARTED=0

log "preflight"
"$DEPLOY_DIR/preflight.sh"

on_error() {
	local rc=$?
	if (( CUTOVER_STARTED == 1 )); then
		log "cutover failed (rc=$rc); running rollback"
		"$DEPLOY_DIR/rollback.sh" --auto || true
	fi
	exit "$rc"
}
trap on_error ERR

install -d -m 0700 -o root -g root "$BK"
log "backup -> $BK"
systemctl cat "$LEGACY_UNIT" >"$BK/legacy-unit.txt" 2>&1 || true
systemctl show "$LEGACY_UNIT" >"$BK/legacy-show.txt" 2>&1 || true
cp -a "$ENV_FILE" "$BK/preview-executor.env"
cp -a "$DB" "$BK/previews.sqlite3"
"$SQLITE3" "$DB" ".backup '$BK/previews.backup.sqlite3'"
sha256sum "$DB" "$BK/previews.sqlite3" "$BK/previews.backup.sqlite3" "$BIN" >"$BK/hashes.txt"
readlink -f "$PREFIX/current" >"$BK/app-pointer.txt" 2>/dev/null || true
docker ps --format '{{.Names}}\t{{.Image}}\t{{.Status}}' >"$BK/containers.txt" 2>&1 || true
ls -la "$STATE_DIR" >"$BK/state-dir.txt" 2>&1 || true

# Freeze the shadow proof before stopping the legacy service.  The shadow probe
# writes the same ledger; if it keeps running through the switch, samples from
# the Python and Go sides are mixed and the gate can never be trusted.
log "stopping shadow unit $SHADOW_UNIT"
systemctl stop "$SHADOW_UNIT" 2>/dev/null || true
if systemctl is-active --quiet "$SHADOW_UNIT"; then
	die "shadow unit did not stop: $SHADOW_UNIT"
fi
if [[ -f "$SHADOW_LEDGER" ]]; then
	cp -a "$SHADOW_LEDGER" "$BK/shadow.jsonl"
	sha256sum "$SHADOW_LEDGER" "$BK/shadow.jsonl" >"$BK/shadow-hashes.txt"
	SHADOW_GATE_LEDGER="$BK/shadow.jsonl"
else
	SHADOW_GATE_LEDGER="$SHADOW_LEDGER"
fi
SHADOW_MAX_AGE=20m
export SHADOW_GATE_LEDGER SHADOW_MAX_AGE

log "stopping legacy unit $LEGACY_UNIT"
systemctl stop "$LEGACY_UNIT"
for _ in $(seq 1 30); do
	systemctl is-active --quiet "$LEGACY_UNIT" || break
	sleep 1
done
systemctl is-active --quiet "$LEGACY_UNIT" && die "legacy unit did not stop"
CUTOVER_STARTED=1

log "exporting legacy SQLite (read-only)"
COUNT_DB="$("$SQLITE3" "$DB" 'select count(*) from previews;')"
[[ "$COUNT_DB" =~ ^[0-9]+$ ]] || die "cannot count legacy rows"
"$SQLITE3" -json "$DB" 'select * from previews;' >"$BK/previews-export.json"
chmod 0600 "$BK/previews-export.json"
log "legacy rows: $COUNT_DB"

log "validating export"
"$BIN" import-legacy -dry-run -json -from "$BK/previews-export.json" -expect "$COUNT_DB" >"$BK/import-dry-run.json"
python3 -c 'import json,sys; d=json.load(open(sys.argv[1])); assert d["ok"] and d["rows"]==int(sys.argv[2])' \
	"$BK/import-dry-run.json" "$COUNT_DB"

log "importing into a fresh JSON state (single atomic write)"
rm -f "$BK/previews.json"
"$BIN" import-legacy -json -from "$BK/previews-export.json" -state "$BK/previews.json" \
	-expect "$COUNT_DB" >"$BK/import.json"
python3 -c 'import json,sys; d=json.load(open(sys.argv[1])); assert d["ok"] and d["total"]==int(sys.argv[2])' \
	"$BK/import.json" "$COUNT_DB"
chmod 0600 "$BK/previews.json"

log "installing release $VERSION"
RELEASE="$PREFIX/releases/$VERSION"
install -d -m 0755 "$RELEASE/bin"
if [[ -f "$RELEASE/bin/preview-executor" && "$BIN" -ef "$RELEASE/bin/preview-executor" ]]; then
	# The current symlink may already point at this release (common after the
	# shadow install); installing a file onto itself fails.
	log "release binary already in place: $RELEASE/bin/preview-executor"
	chmod 0755 "$RELEASE/bin/preview-executor"
else
	install -m 0755 "$BIN" "$RELEASE/bin/preview-executor"
fi
if [[ -e "$PREFIX/current" && ! -L "$PREFIX/current" ]]; then
	die "$PREFIX/current is not a symlink; refusing to replace a directory"
fi
ln -sfn "$RELEASE" "$PREFIX/.current.tmp"
mv -Tf "$PREFIX/.current.tmp" "$PREFIX/current"

if [[ -f "$STATE_DIR/previews.json" ]]; then
	mv "$STATE_DIR/previews.json" "$BK/previews.json.pre-cutover"
fi
install -d -m 0750 -o "$SERVICE_USER" -g "$SERVICE_USER" "$STATE_DIR"
install -m 0600 -o "$SERVICE_USER" -g "$SERVICE_USER" "$BK/previews.json" "$STATE_DIR/previews.json"

install -m 0644 "$DEPLOY_DIR/$GO_UNIT" "/etc/systemd/system/$GO_UNIT"
systemctl daemon-reload
log "starting $GO_UNIT"
systemctl start "$GO_UNIT"

ADDR="$(grep -E '^CLOUDIFF_PREVIEW_EXECUTOR_ADDR=' "$ENV_FILE" | tail -n1 | cut -d= -f2- || true)"
ADDR="${ADDR:-10.62.91.2:18215}"
BASE="http://$ADDR"
TOKEN="$(grep -E '^CLOUDIF_PREVIEW_EXECUTOR_TOKEN=' "$ENV_FILE" | tail -n1 | cut -d= -f2- || true)"
if [[ -z "${TOKEN//[[:space:]]/}" ]]; then
	TOKEN="$(grep -E '^CLOUDIFF_PREVIEW_EXECUTOR_TOKEN=' "$ENV_FILE" | tail -n1 | cut -d= -f2- || true)"
fi

# Keep the bearer token out of process listings: curl reads the header from a
# root-only config file inside the 0700 backup directory.
AUTH_CONFIG="$BK/curl-auth.conf"
( umask 077; printf 'header = "Authorization: Bearer %s"\n' "$TOKEN" >"$AUTH_CONFIG" )
api_curl() { curl --config "$AUTH_CONFIG" "$@"; }

ready=0
for _ in $(seq 1 30); do
	if curl -fsS --max-time 2 "$BASE/healthz" >/dev/null 2>&1; then
		ready=1
		break
	fi
	sleep 1
done
(( ready == 1 )) || die "Go unit did not become healthy"

log "validating wire and state"
curl -fsS "$BASE/health" >"$BK/health.json"
grep -q '"listen_port":8080' "$BK/health.json" || die "/health contract mismatch"
curl -fsS "$BASE/healthz" >"$BK/healthz.json"
curl -fsS "$BASE/readyz" >"$BK/readyz.json" || die "/readyz failed (Docker unreachable)"
grep -q '"docker":"ok"' "$BK/readyz.json" || die "/readyz does not report docker ok"
curl -fsS "$BASE/metrics" >"$BK/metrics.txt"

if (( COUNT_DB > 0 )); then
	FIRST_ID="$("$SQLITE3" "$DB" 'select id from previews order by id limit 1;')"
	[[ -n "$FIRST_ID" ]] || die "cannot select a preview id for the smoke read"
	api_curl -fsS "$BASE/v1/previews/$FIRST_ID" >"$BK/preview.json"
	python3 -c 'import json,sys; d=json.load(open(sys.argv[1])); assert d["ok"] and d["preview"]["id"]==sys.argv[2]' \
		"$BK/preview.json" "$FIRST_ID"
fi
rm -f "$AUTH_CONFIG"

log "re-checking the 24 h gate against the installed version"
"$BIN" shadow-gate -ledger "$SHADOW_GATE_LEDGER" -min-duration "$SHADOW_MIN" -max-gap "$SHADOW_GAP" \
	-max-age "$SHADOW_MAX_AGE" -require-docker-api "$REQUIRED_API" -expect-version "$VERSION" \
	-out "$BK/shadow-gate.json" -json >/dev/null

log "persisting boot state: enabling $GO_UNIT, disabling $LEGACY_UNIT"
systemctl enable "$GO_UNIT" >/dev/null
systemctl disable "$LEGACY_UNIT" >/dev/null 2>&1 || true

MEMORY="$(systemctl show -p MemoryCurrent --value "$GO_UNIT" 2>/dev/null || true)"
ACTIVE_STATE="$(systemctl is-active "$GO_UNIT")"

python3 - "$BK" "$VERSION" "$COUNT_DB" "$MEMORY" "$ACTIVE_STATE" "$TS" "$RELEASE/bin/preview-executor" "$SHADOW_LEDGER" <<'PY'
import hashlib, json, os, sys
bk, version, count, memory, active, ts, binary, ledger = sys.argv[1:9]
def read(name):
    path = os.path.join(bk, name)
    if not os.path.exists(path):
        return None
    with open(path) as fh:
        return fh.read().strip()
def load(name):
    text = read(name)
    return json.loads(text) if text else None
def sha(path):
    h = hashlib.sha256()
    with open(path, "rb") as fh:
        for chunk in iter(lambda: fh.read(1 << 20), b""):
            h.update(chunk)
    return h.hexdigest()
report = {
    "cutover_at": ts,
    "version": version,
    "legacy_rows": int(count),
    "go_active": active,
    "memory_current_bytes": int(memory) if memory.lstrip("-").isdigit() else None,
    "import": load("import.json"),
    "shadow_gate": load("shadow-gate.json"),
    "health": load("health.json"),
    "readyz": load("readyz.json"),
    "binary_sha256": sha(binary),
    "shadow_ledger_sha256": sha(ledger) if os.path.exists(ledger) else None,
}
with open(os.path.join(bk, "CUTOVER-EVIDENCE.json"), "w") as fh:
    json.dump(report, fh, indent=2, sort_keys=True)
    fh.write("\n")
os.chmod(os.path.join(bk, "CUTOVER-EVIDENCE.json"), 0o600)
PY

trap - ERR
log "cutover complete: $GO_UNIT active on $ADDR, $COUNT_DB previews imported"
log "evidence: $BK/CUTOVER-EVIDENCE.json"
log "NEXT (manual): release preview traffic in the broker; $GO_UNIT is enabled, $LEGACY_UNIT is stopped/disabled (unit file preserved for rollback)."
