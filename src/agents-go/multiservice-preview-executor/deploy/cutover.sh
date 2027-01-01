#!/usr/bin/env bash
# Gated cutover: Python multiservice-preview-executor -> Go, same unit name,
# same EnvironmentFile, same port. The legacy unit fragment is backed up and
# restored verbatim by rollback.sh; it is never overwritten in place without a
# copy.
#
# Two paths (CUTOVER.md §4):
#   CUTOVER_PATH=conditional  (default) P0 1-3 open: strict payload gate must be
#                             on in the running process; zero drift expected.
#   CUTOVER_PATH=full         P0 1-3 closed with host contract.
#
# Requires explicit confirmation:
#   CLOUDIF_CUTOVER_CONFIRM=YES BIN=/path/to/multiservice-preview-executor ./cutover.sh
set -Eeuo pipefail
umask 077

PREFIX="${PREFIX:-/opt/cloudiff/multiservice-preview-executor}"
STATE_DIR="${STATE_DIR:-/var/lib/cloudif/multiservice-preview-executor}"
ENV_FILE="${ENV_FILE:-/etc/cloudif/multiservice-preview-executor.env}"
UNIT="${UNIT:-cloudif-multiservice-preview-executor.service}"
BACKUP_ROOT="${BACKUP_ROOT:-/var/backups/cloudiff/multiservice-preview-executor}"
CUTOVER_PATH="${CUTOVER_PATH:-conditional}"
BIN="${BIN:-}"
DEPLOY_DIR="${DEPLOY_DIR:-$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)}"
MODULE_DIR="$(cd "$DEPLOY_DIR/.." && pwd)"

log() { printf '[cutover] %s\n' "$*"; }
die() { printf '[cutover] ERROR: %s\n' "$*" >&2; exit 1; }

[[ $(id -u) -eq 0 ]] || die "must run as root"
[[ "${CLOUDIF_CUTOVER_CONFIRM:-}" == "YES" ]] || die "set CLOUDIF_CUTOVER_CONFIRM=YES to authorise the cutover"
[[ -n "$BIN" && -x "$BIN" ]] || die "set BIN=/path/to/multiservice-preview-executor"
[[ "$CUTOVER_PATH" == "conditional" || "$CUTOVER_PATH" == "full" ]] || die "CUTOVER_PATH must be conditional or full"
command -v curl >/dev/null || die "curl not installed"
command -v python3 >/dev/null || die "python3 not installed"

export BIN CUTOVER_PATH
log "preflight"
"$DEPLOY_DIR/preflight.sh"

VERSION="$("$BIN" -version | awk '{print $2}')"
[[ -n "$VERSION" ]] || die "cannot read binary version"
TS="$(date -u +%Y%m%dT%H%M%SZ)"
BK="$BACKUP_ROOT/$TS"
CUTOVER_STARTED=0

on_error() {
	local rc=$?
	if (( CUTOVER_STARTED == 1 )); then
		log "cutover failed (rc=$rc); running rollback"
		"$DEPLOY_DIR/rollback.sh" --auto || true
	fi
	exit "$rc"
}
trap on_error ERR

install -d -m 0700 "$BK"
FRAGMENT="$(systemctl show -p FragmentPath --value "$UNIT")"
[[ -n "$FRAGMENT" && -f "$FRAGMENT" ]] || die "cannot locate the legacy unit fragment"
printf '%s\n' "$FRAGMENT" > "$BK/legacy-unit-path.txt"
cp -a "$FRAGMENT" "$BK/legacy-unit.service"
systemctl show "$UNIT" > "$BK/unit-show.txt" 2>&1 || true
cp -a "$ENV_FILE" "$BK/env-file"
[[ -f "$STATE_DIR/previews.json" ]] && cp -a "$STATE_DIR/previews.json" "$BK/previews.json.pre-cutover" || true
[[ -f "$STATE_DIR/previews.db" ]] && cp -a "$STATE_DIR/previews.db" "$BK/previews.db.pre-cutover" || true
sha256sum "$BIN" > "$BK/binary.sha256"
if [[ -e "$PREFIX/current" || -L "$PREFIX/current" ]]; then
	readlink -f "$PREFIX/current" > "$BK/current-pointer.txt" 2>/dev/null || echo "ABSENT" > "$BK/current-pointer.txt"
else
	echo "ABSENT" > "$BK/current-pointer.txt"
fi
docker ps --format '{{.Names}}\t{{.Image}}\t{{.Status}}' > "$BK/containers.txt" 2>&1 || true
docker network ls --format '{{.Name}}' > "$BK/networks.txt" 2>&1 || true
log "backup -> $BK"

log "installing release $VERSION"
RELEASE="$PREFIX/releases/$VERSION"
install -d -m 0755 "$PREFIX/releases" "$RELEASE"
install -m 0755 "$BIN" "$RELEASE/multiservice-preview-executor"
for doc in README.md CONTRACT.md BLOCKED-HOST.md CUTOVER.md; do
	if [[ -f "$MODULE_DIR/$doc" ]]; then
		install -m 0644 "$MODULE_DIR/$doc" "$RELEASE/$doc"
	fi
done
if [[ -e "$PREFIX/current" && ! -L "$PREFIX/current" ]]; then
	die "$PREFIX/current is not a symlink; refusing to replace a directory"
fi
ln -sfn "$RELEASE" "$PREFIX/.current.tmp"
mv -Tf "$PREFIX/.current.tmp" "$PREFIX/current"

log "stopping legacy unit $UNIT"
systemctl stop "$UNIT"
for _ in $(seq 1 30); do
	systemctl is-active --quiet "$UNIT" || break
	sleep 1
done
systemctl is-active --quiet "$UNIT" && die "legacy unit did not stop"
CUTOVER_STARTED=1

install -m 0644 "$DEPLOY_DIR/$UNIT" "/etc/systemd/system/$UNIT"
systemctl daemon-reload
log "starting Go unit $UNIT"
systemctl start "$UNIT"

HOST="$(grep -E '^CLOUDIF_MULTISERVICE_PREVIEW_EXECUTOR_HOST=' "$ENV_FILE" | tail -n1 | cut -d= -f2- || true)"
PORT="$(grep -E '^CLOUDIF_MULTISERVICE_PREVIEW_EXECUTOR_PORT=' "$ENV_FILE" | tail -n1 | cut -d= -f2- || true)"
BASE="http://${HOST:-10.62.91.2}:${PORT:-18227}"

ready=0
for _ in $(seq 1 30); do
	if curl -fsS --max-time 2 "$BASE/healthz" >/dev/null 2>&1; then
		ready=1
		break
	fi
	sleep 1
done
(( ready == 1 )) || die "Go unit did not become healthy at $BASE"

log "validating wire, state and the conditional gate"
curl -fsS "$BASE/health" > "$BK/health.json"
grep -q '"service":"cloudif-multiservice-preview-executor"' "$BK/health.json" || die "/health contract mismatch"
curl -fsS "$BASE/healthz" > "$BK/healthz.json"
curl -fsS "$BASE/readyz" > "$BK/readyz.json" || die "/readyz failed (Docker unreachable)"
grep -q '"docker":"ok"' "$BK/readyz.json" || die "/readyz does not report docker ok"
grep -q '"state":"ok"' "$BK/readyz.json" || die "/readyz does not report state ok"
code="$(curl -s -o /dev/null -w '%{http_code}' --max-time 5 "$BASE/v1/previews" || true)"
[[ "$code" == "401" ]] || die "/v1/previews without token answered $code (want 401)"
curl -fsS "$BASE/metrics" > "$BK/metrics.txt"
grep -q "\"version\":\"$VERSION\"" "$BK/metrics.txt" || die "/metrics build_info does not report version $VERSION"
if grep -qE '^cloudiff_executor_unsupported_payload_fields_total\{' "$BK/metrics.txt"; then
	die "drift counter is not zero right after cutover; the broker already sent a u47 extension"
fi
if grep -qE '^cloudiff_executor_unsupported_route_requests_total\{' "$BK/metrics.txt"; then
	die "host-release route counter is not zero right after cutover"
fi

if [[ "$CUTOVER_PATH" == "conditional" ]]; then
	MAINPID="$(systemctl show -p MainPID --value "$UNIT")"
	[[ -n "$MAINPID" && -r "/proc/$MAINPID/environ" ]] || die "cannot read /proc/$MAINPID/environ"
	strict="$(tr '\0' '\n' < "/proc/$MAINPID/environ" | grep -E '^CLOUDIF_PREVIEW_STRICT_PAYLOAD=' || true)"
	[[ "$strict" == "CLOUDIF_PREVIEW_STRICT_PAYLOAD=1" || "$strict" == "CLOUDIF_PREVIEW_STRICT_PAYLOAD=true" ]] \
		|| die "conditional path requires CLOUDIF_PREVIEW_STRICT_PAYLOAD=1 in the running process (got: ${strict:-unset})"
	printf '%s\n' "$strict" > "$BK/strict-payload.txt"
fi

MEMORY="$(systemctl show -p MemoryCurrent --value "$UNIT" 2>/dev/null || true)"
ACTIVE_STATE="$(systemctl is-active "$UNIT" || true)"
python3 - "$BK" "$VERSION" "$CUTOVER_PATH" "$MEMORY" "$ACTIVE_STATE" "$TS" <<'PY'
import hashlib
import json
import os
import sys

bk, version, path, memory, active, ts = sys.argv[1:7]


def read(name):
    p = os.path.join(bk, name)
    if not os.path.exists(p):
        return None
    with open(p, encoding="utf-8") as fh:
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
    "cutover_path": path,
    "version": version,
    "go_active": active,
    "memory_current_bytes": int(memory) if memory.lstrip("-").isdigit() else None,
    "health": load("health.json"),
    "readyz": load("readyz.json"),
    "binary_sha256": read("binary.sha256"),
    "strict_payload": read("strict-payload.txt"),
    "evidence": {
        "unsupported_payload_fields_zero": "cloudiff_executor_unsupported_payload_fields_total{" not in (read("metrics.txt") or ""),
        "unsupported_route_requests_zero": "cloudiff_executor_unsupported_route_requests_total{" not in (read("metrics.txt") or ""),
    },
}
with open(os.path.join(bk, "CUTOVER-EVIDENCE.json"), "w", encoding="utf-8") as fh:
    json.dump(report, fh, indent=2, sort_keys=True)
    fh.write("\n")
os.chmod(os.path.join(bk, "CUTOVER-EVIDENCE.json"), 0o600)
PY

trap - ERR
log "cutover complete: $UNIT (Go $VERSION, path=$CUTOVER_PATH) active on $BASE"
log "evidence: $BK/CUTOVER-EVIDENCE.json"
log "rollback: BACKUP_DIR=$BK $DEPLOY_DIR/rollback.sh   (or --auto)"
log "NEXT (manual): keep STRICT=1 until P0 1-3 are closed; watch the drift counters for 24 h (CUTOVER.md §4)."
