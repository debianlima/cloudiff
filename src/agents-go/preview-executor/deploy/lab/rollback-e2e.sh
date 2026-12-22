#!/usr/bin/env bash
# Lab-only rehearsal of the unit swap and rollback:
#   legacy stub (SQLite) -> Go (imported JSON state) -> rollback to legacy.
# It also proves that preflight refuses a ledger shorter than 24 h.
set -Eeuo pipefail
umask 077

ROOT="${ROOT:-$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd)}"
BIN="${BIN:-/tmp/preview-executor}"
LEGACY_UNIT="cloudif-preview-executor.service"
GO_UNIT="cloudif-preview-executor-go.service"
STATE_DIR="/var/lib/cloudif/preview-executor"
DB="$STATE_DIR/previews.sqlite3"
STATE="$STATE_DIR/previews.json"
ENV_FILE="/etc/cloudif/preview-executor.env"
PREFIX="/opt/cloudiff/preview-executor"
TOKEN="lab-rollback-token-$(date +%s)"
WORK="$(mktemp -d /tmp/rollback-e2e.XXXXXX)"

log() { printf '[rollback-e2e] %s\n' "$*"; }
die() { printf '[rollback-e2e] FAIL: %s\n' "$*" >&2; exit 1; }

cleanup() {
	local rc=$?
	systemctl stop "$GO_UNIT" >/dev/null 2>&1 || true
	systemctl stop "$LEGACY_UNIT" >/dev/null 2>&1 || true
	systemctl disable "$GO_UNIT" >/dev/null 2>&1 || true
	systemctl disable "$LEGACY_UNIT" >/dev/null 2>&1 || true
	exit "$rc"
}
trap cleanup EXIT

[[ $(id -u) -eq 0 ]] || die "must run as root"
[[ -x "$BIN" ]] || die "binary missing: $BIN"

log "installing legacy lab stub and unit"
install -d -m 0755 /opt/cloudiff/legacy
install -m 0755 "$ROOT/deploy/lab/legacy-stub.py" /opt/cloudiff/legacy/preview-executor-stub.py
install -m 0644 "$ROOT/deploy/lab/$LEGACY_UNIT" "/etc/systemd/system/$LEGACY_UNIT"
install -m 0644 "$ROOT/deploy/$GO_UNIT" "/etc/systemd/system/$GO_UNIT"
systemctl daemon-reload
systemctl stop "$GO_UNIT" 2>/dev/null || true
systemctl disable "$GO_UNIT" >/dev/null 2>&1 || true
rm -f "/etc/systemd/system/$GO_UNIT"
systemctl daemon-reload

install -d -m 0750 -o cloudif-preview -g cloudif-preview "$STATE_DIR"
rm -f "$DB" "$STATE" /run/cloudif-legacy-stub.started
systemctl start "$LEGACY_UNIT"
for _ in $(seq 1 30); do
	curl -fsS --max-time 1 http://127.0.0.1:18215/health >/dev/null 2>&1 && break
	sleep 0.2
done
curl -fsS http://127.0.0.1:18215/health | grep -q '"listen_port":8080' || die "legacy stub unhealthy"
DB_HASH_BEFORE="$(sha256sum "$DB" | awk '{print $1}')"
log "legacy SQLite hash $DB_HASH_BEFORE"

log "a short ledger must be refused by the 24 h gate"
python3 - "$WORK/short.jsonl" <<'PY'
import hashlib, json, sys
path = sys.argv[1]
prev = ""
for i in range(2):
    sample = {
        "seq": i + 1,
        "at": f"2026-12-14T0{i}:00:00Z",
        "run_id": "lab-short",
        "pass": True,
        "candidate_version": "0.1.0",
        "docker_api_version": "1.52",
        "checks": [{"name": "probe", "pass": True}],
        "prev_hash": prev,
    }
    payload = json.dumps(sample, separators=(",", ":"))
    sample["hash"] = hashlib.sha256((prev + "\n" + payload).encode()).hexdigest()
    prev = sample["hash"]
    with open(path, "a") as fh:
        fh.write(json.dumps(sample, separators=(",", ":")) + "\n")
PY
if "$BIN" shadow-gate -ledger "$WORK/short.jsonl" -min-duration 24h -max-gap 5m >/dev/null 2>&1; then
	die "shadow-gate accepted a 2-sample ledger"
fi
log "gate correctly refused the short ledger"

log "preflight must refuse this host (no 24 h ledger, no sqlite3 CLI)"
if OUT="$(
	PREFIX="$PREFIX" STATE_DIR="$STATE_DIR" ENV_FILE="$ENV_FILE" BIN="$BIN" DB="$DB" \
		SHADOW_LEDGER="$WORK/short.jsonl" SQLITE3=sqlite3 \
		DEPLOY_DIR="$ROOT/deploy" "$ROOT/deploy/preflight.sh" 2>&1
)"; then
	die "preflight passed without a real 24 h ledger"
fi
printf '%s\n' "$OUT" | grep -q 'FAIL shadow ledger' || die "preflight did not report the shadow ledger failure"
log "preflight correctly refused the cutover"

log "manual cutover: stop legacy, export SQLite, atomic import, start Go"
systemctl stop "$LEGACY_UNIT"
python3 - "$DB" "$WORK/export.json" <<'PY'
import json, sqlite3, sys
db, out = sys.argv[1:3]
conn = sqlite3.connect(db)
conn.row_factory = sqlite3.Row
rows = [dict(row) for row in conn.execute("select * from previews")]
conn.close()
with open(out, "w") as fh:
    json.dump(rows, fh, separators=(",", ":"))
PY
rm -f "$STATE"
"$BIN" import-legacy -json -from "$WORK/export.json" -state "$STATE" -expect 1 >"$WORK/import.json"
jq -e '.ok==true and .total==1' "$WORK/import.json" >/dev/null || die "import failed"
chown cloudif-preview:cloudif-preview "$STATE"
chmod 0600 "$STATE"

cat >"$ENV_FILE" <<EOF
CLOUDIF_PREVIEW_EXECUTOR_TOKEN=$TOKEN
CLOUDIFF_PREVIEW_EXECUTOR_ADDR=127.0.0.1:18215
CLOUDIFF_PREVIEW_EXECUTOR_STATE_FILE=$STATE
CLOUDIFF_PREVIEW_EXECUTOR_NETWORK=cloudif-publications
CLOUDIFF_PREVIEW_EXECUTOR_PUBLIC_BASE_URL=https://cloudiff.duckdns.org
CLOUDIFF_PREVIEW_EXECUTOR_MAX_CONCURRENT=8
EOF
chmod 0600 "$ENV_FILE"
install -m 0644 "$ROOT/deploy/$GO_UNIT" "/etc/systemd/system/$GO_UNIT"
systemctl daemon-reload
systemctl start "$GO_UNIT"
for _ in $(seq 1 30); do
	curl -fsS --max-time 1 http://127.0.0.1:18215/healthz >/dev/null 2>&1 && break
	sleep 0.2
done
curl -fsS http://127.0.0.1:18215/health | grep -q '"listen_port":8080' || die "Go /health mismatch"
curl -fsS -H "Authorization: Bearer $TOKEN" http://127.0.0.1:18215/v1/previews/prv_0123456789abcdef0123 \
	| jq -e '.ok==true and .preview.id=="prv_0123456789abcdef0123" and .preview.status=="active"' >/dev/null \
	|| die "imported preview not readable through Go"
systemctl is-active --quiet "$GO_UNIT" || die "Go unit not active"
log "Go is serving the imported SQLite row"

log "rollback through deploy/rollback.sh --auto"
install -d -m 0700 "$WORK/backup"
cp -a "$DB" "$WORK/backup/previews.sqlite3"
BACKUP_DIR="$WORK/backup" ENV_FILE="$ENV_FILE" STATE_DIR="$STATE_DIR" DB="$DB" \
	LEGACY_UNIT="$LEGACY_UNIT" GO_UNIT="$GO_UNIT" "$ROOT/deploy/rollback.sh" --auto
systemctl is-active --quiet "$LEGACY_UNIT" || die "legacy unit not active after rollback"
curl -fsS http://127.0.0.1:18215/health | grep -q '"listen_port":8080' || die "legacy /health after rollback"
systemctl is-active --quiet "$GO_UNIT" && die "Go unit still active after rollback"
DB_HASH_AFTER="$(sha256sum "$DB" | awk '{print $1}')"
[[ "$DB_HASH_BEFORE" == "$DB_HASH_AFTER" ]] || die "SQLite changed during cutover/rollback"
log "SQLite unchanged: $DB_HASH_AFTER"
log "ROLLBACK E2E PASS"
