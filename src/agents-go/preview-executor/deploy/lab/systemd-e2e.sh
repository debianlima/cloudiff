#!/usr/bin/env bash
# Lab-only systemd rehearsal for the hardened Go unit.
# Run as root in a systemd Linux host/VM (WSL Ubuntu 24.04 is enough).
# It installs a local user, directories, env file and unit, exercises start,
# readiness, hardening, kill -9 restart and graceful stop, and tests the
# late-Docker recovery path. It never touches production.
set -Eeuo pipefail
umask 077

ROOT="${ROOT:-$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd)}"
BIN="${BIN:-/tmp/preview-executor}"
UNIT_NAME="cloudif-preview-executor-go.service"
UNIT_SRC="$ROOT/deploy/$UNIT_NAME"
PREFIX="/opt/cloudiff/preview-executor"
STATE_DIR="/var/lib/cloudif/preview-executor"
ENV_FILE="/etc/cloudif/preview-executor.env"
USER_NAME="cloudif-preview"
TOKEN="lab-systemd-token-$(date +%s)"
PORT="${PORT:-18215}"
NET="${NET:-cloudif-publications}"

log() { printf '[systemd-e2e] %s\n' "$*"; }
die() { printf '[systemd-e2e] FAIL: %s\n' "$*" >&2; exit 1; }

cleanup() {
	local rc=$?
	systemctl stop "$UNIT_NAME" >/dev/null 2>&1 || true
	rm -f /run/docker-late.sock
	exit "$rc"
}
trap cleanup EXIT

[[ $(id -u) -eq 0 ]] || die "must run as root"
[[ -x "$BIN" ]] || die "binary missing: $BIN"
command -v systemd-analyze >/dev/null || die "systemd-analyze missing"
systemctl is-system-running >/dev/null 2>&1 || true

log "installing service user and directories"
getent group "$USER_NAME" >/dev/null || groupadd --system "$USER_NAME"
id -u "$USER_NAME" >/dev/null 2>&1 || useradd --system --gid "$USER_NAME" \
	--home-dir "$STATE_DIR" --no-create-home --shell /usr/sbin/nologin "$USER_NAME"
install -d -m 0755 -o root -g root "$PREFIX" "$PREFIX/releases" "$PREFIX/releases/lab" "$PREFIX/releases/lab/bin"
install -m 0755 "$BIN" "$PREFIX/releases/lab/bin/preview-executor"
ln -sfn "$PREFIX/releases/lab" "$PREFIX/current"
install -d -m 0750 -o "$USER_NAME" -g "$USER_NAME" "$STATE_DIR"
install -d -m 0700 -o root -g root /etc/cloudif
cat >"$ENV_FILE" <<EOF
CLOUDIF_PREVIEW_EXECUTOR_TOKEN=$TOKEN
CLOUDIFF_PREVIEW_EXECUTOR_ADDR=127.0.0.1:$PORT
CLOUDIFF_PREVIEW_EXECUTOR_STATE_FILE=$STATE_DIR/previews.json
CLOUDIFF_PREVIEW_EXECUTOR_NETWORK=$NET
CLOUDIFF_PREVIEW_EXECUTOR_PUBLIC_BASE_URL=https://cloudiff.duckdns.org
CLOUDIFF_PREVIEW_EXECUTOR_MAX_CONCURRENT=8
EOF
chmod 0600 "$ENV_FILE"

log "installing unit"
install -m 0644 "$UNIT_SRC" "/etc/systemd/system/$UNIT_NAME"
systemctl daemon-reload
systemctl reset-failed "$UNIT_NAME" 2>/dev/null || true

log "systemd-analyze verify"
systemd-analyze verify "/etc/systemd/system/$UNIT_NAME" > /tmp/systemd-verify.txt 2>&1 || true
cat /tmp/systemd-verify.txt
if grep -qi 'Unknown key\|Invalid setting\|Failed to parse' /tmp/systemd-verify.txt; then
	die "unit has a real parse error"
fi

log "starting unit"
systemctl start "$UNIT_NAME"
for _ in $(seq 1 30); do
	if systemctl is-active --quiet "$UNIT_NAME"; then break; fi
	sleep 0.5
done
systemctl is-active --quiet "$UNIT_NAME" || die "unit did not start"
for _ in $(seq 1 50); do
	if curl -fsS --max-time 1 "http://127.0.0.1:$PORT/healthz" >/dev/null 2>&1; then break; fi
	sleep 0.2
done
curl -fsS "http://127.0.0.1:$PORT/healthz" | jq -e '.ok==true and .service=="preview-executor"' >/dev/null || die "/healthz failed"
curl -fsS "http://127.0.0.1:$PORT/readyz" | jq -e '.ok==true and .checks.docker=="ok"' >/dev/null || die "/readyz failed"

MEM="$(systemctl show -p MemoryCurrent --value "$UNIT_NAME")"
log "MemoryCurrent=$MEM bytes"
[[ "$MEM" =~ ^[0-9]+$ ]] || die "MemoryCurrent not reported"
(( MEM < 25*1024*1024 )) || die "RSS $MEM >= 25 MB target"

log "hardening score"
systemd-analyze security --no-pager "$UNIT_NAME" > /tmp/systemd-security.txt 2>&1 || true
tail -n 8 /tmp/systemd-security.txt
grep -q 'Overall exposure level' /tmp/systemd-security.txt || die "systemd-analyze security did not report"

log "kill -9 must be recovered by Restart=on-failure"
OLD_PID="$(systemctl show -p MainPID --value "$UNIT_NAME")"
kill -9 "$OLD_PID"
NEW_PID=""
for _ in $(seq 1 50); do
	NEW_PID="$(systemctl show -p MainPID --value "$UNIT_NAME")"
	if [[ "$NEW_PID" != "0" && "$NEW_PID" != "$OLD_PID" ]] && systemctl is-active --quiet "$UNIT_NAME"; then
		break
	fi
	sleep 0.3
done
[[ "$NEW_PID" != "0" && "$NEW_PID" != "$OLD_PID" ]] || die "systemd did not restart after kill -9"
for _ in $(seq 1 50); do
	if curl -fsS --max-time 1 "http://127.0.0.1:$PORT/healthz" >/dev/null 2>&1; then break; fi
	sleep 0.2
done
curl -fsS "http://127.0.0.1:$PORT/healthz" >/dev/null || die "service unhealthy after restart"
log "restarted as PID $NEW_PID"

log "late Docker socket: readyz recovers without restart"
{
	printf 'CLOUDIF_PREVIEW_EXECUTOR_TOKEN=%s\n' "$TOKEN"
	printf 'CLOUDIFF_PREVIEW_EXECUTOR_ADDR=127.0.0.1:%s\n' "$PORT"
	printf 'CLOUDIFF_PREVIEW_EXECUTOR_STATE_FILE=%s/previews.json\n' "$STATE_DIR"
	printf 'CLOUDIFF_PREVIEW_EXECUTOR_NETWORK=%s\n' "$NET"
	printf 'CLOUDIFF_PREVIEW_EXECUTOR_DOCKER_ENDPOINT=unix:///run/docker-late.sock\n'
} >"$ENV_FILE"
rm -f /run/docker-late.sock
systemctl restart "$UNIT_NAME"
for _ in $(seq 1 50); do
	if curl -fsS --max-time 1 "http://127.0.0.1:$PORT/healthz" >/dev/null 2>&1; then break; fi
	sleep 0.2
done
LATE_PID="$(systemctl show -p MainPID --value "$UNIT_NAME")"
code="$(curl -sS -o /tmp/ready-late.json -w '%{http_code}' "http://127.0.0.1:$PORT/readyz")"
[[ "$code" == "503" ]] || die "readyz without late socket = $code, want 503"
ln -s /run/docker.sock /run/docker-late.sock
RECOVERED=0
for _ in $(seq 1 50); do
	if curl -fsS --max-time 1 "http://127.0.0.1:$PORT/readyz" >/dev/null 2>&1; then RECOVERED=1; break; fi
	sleep 0.2
done
(( RECOVERED == 1 )) || die "readyz did not recover after the socket appeared"
PID_AFTER="$(systemctl show -p MainPID --value "$UNIT_NAME")"
[[ "$PID_AFTER" == "$LATE_PID" ]] || die "service restarted instead of recovering lazily"
rm -f /run/docker-late.sock

log "graceful stop"
systemctl stop "$UNIT_NAME"
systemctl is-active --quiet "$UNIT_NAME" && die "unit still active after stop"
journalctl -u "$UNIT_NAME" --no-pager -n 20 > /tmp/systemd-journal.txt 2>&1 || true
if grep -qi 'Failed to apply\|Failed to set up' /tmp/systemd-journal.txt; then
	die "hardening failure in journal"
fi
systemctl start "$UNIT_NAME"
log "SYSTEMD E2E PASS"
