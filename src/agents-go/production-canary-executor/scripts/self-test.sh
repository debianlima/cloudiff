#!/usr/bin/env bash
# self-test.sh — local/staging end-to-end rehearsal of the production gates.
#
# This is the executable form of MIGRATION.md §6 on a disposable Docker host:
# real deploy, rootless/read-only inspection, second release, rollback, p99,
# SQLite export parity, systemd verify, kill -9 crash, stale-alias split-brain
# and the reconciler repair. It never touches production: it binds 127.0.0.1,
# uses a work directory and refuses to remove existing canary containers unless
# --reset is given.
#
# Requirements: Linux, bash, docker (daemon), curl, python3, and a Linux binary
# of this module. For the systemd gate the binary must be installed at the path
# the unit references (pass --stage-unit-path as root), or pass --skip-systemd.
#
# Usage:
#   scripts/self-test.sh --image-v1 sha256:<id> --image-v2 sha256:<id> \
#       [--binary bin/canary-linux-amd64] [--reset] [--keep]
#
# Fixture images: build them with scripts/build-canary-fixtures.sh, or use any
# two rootless (Config.User=65532:65532) images with distinct response bodies.
set -uo pipefail

REPO=$(cd "$(dirname "$0")/.." && pwd)
BIN="$REPO/bin/canary-linux-amd64"
IMAGE_V1=""
IMAGE_V2=""
PORT=18219
TOKEN="gate-token-$$"
WORK="${TMPDIR:-/tmp}/canary-self-test"
EVIDENCE="$WORK/evidence"
UNIT="$REPO/deploy/cloudif-production-canary-executor.service"
EXPORT_DB=""
RESET=0
KEEP=0
SKIP_SYSTEMD=0
STAGE_UNIT_PATH=0

usage() { sed -n '2,30p' "$0" | sed 's/^# \{0,1\}//'; exit 2; }
die() { printf 'ERROR %s\n' "$*" >&2; exit 2; }

while [ $# -gt 0 ]; do
  case "$1" in
    --binary) BIN="$2"; shift 2;;
    --image-v1) IMAGE_V1="$2"; shift 2;;
    --image-v2) IMAGE_V2="$2"; shift 2;;
    --port) PORT="$2"; shift 2;;
    --workdir) WORK="$2"; shift 2;;
    --evidence) EVIDENCE="$2"; shift 2;;
    --export-db) EXPORT_DB="$2"; shift 2;;
    --reset) RESET=1; shift;;
    --keep) KEEP=1; shift;;
    --skip-systemd) SKIP_SYSTEMD=1; shift;;
    --stage-unit-path) STAGE_UNIT_PATH=1; shift;;
    -h|--help) usage;;
    *) die "unknown option $1";;
  esac
done

[ -n "$IMAGE_V1" ] && [ -n "$IMAGE_V2" ] || die "--image-v1 and --image-v2 are required (build them with scripts/build-canary-fixtures.sh)"
[ -x "$BIN" ] || die "binary $BIN is missing or not executable"
command -v docker >/dev/null || die "docker not found"
command -v curl >/dev/null || die "curl not found"
command -v python3 >/dev/null || die "python3 not found"
mkdir -p "$WORK" "$EVIDENCE"
URL="http://127.0.0.1:$PORT"
STATE="$WORK/state.json"
LOG="$WORK/executor.log"
EXEC_PID=""
PASS=0
FAIL=0

say() { printf '%s\n' "$*"; }
ok() { PASS=$((PASS+1)); printf 'SELF-TEST PASS  %s\n' "$*"; }
no() { FAIL=$((FAIL+1)); printf 'SELF-TEST FAIL  %s\n' "$*" >&2; }

stop_executor() {
  if [ -n "$EXEC_PID" ] && kill -0 "$EXEC_PID" 2>/dev/null; then
    kill -TERM "$EXEC_PID" 2>/dev/null || true
    for _ in $(seq 1 100); do kill -0 "$EXEC_PID" 2>/dev/null || break; sleep 0.1; done
    kill -9 "$EXEC_PID" 2>/dev/null || true
    wait "$EXEC_PID" 2>/dev/null || true
  fi
  EXEC_PID=""
}

cleanup() {
  stop_executor
  if [ "$KEEP" -eq 0 ]; then
    docker ps -aq --filter "label=org.cloudiff.kind=production-canary" 2>/dev/null | xargs -r docker rm -f >/dev/null 2>&1 || true
  fi
}
trap cleanup EXIT

start_executor() {
  local settle="$1" logname="$2"
  CLOUDIF_PRODUCTION_CANARY_TOKEN="$TOKEN" \
  CLOUDIF_PRODUCTION_CANARY_BIND=127.0.0.1 \
  CLOUDIF_PRODUCTION_CANARY_PORT="$PORT" \
  CLOUDIF_PRODUCTION_CANARY_STATE="$STATE" \
  CLOUDIF_PRODUCTION_CANARY_SETTLE_DELAY="$settle" \
  CLOUDIF_PRODUCTION_CANARY_LOG_LEVEL=debug \
    "$BIN" >"$WORK/$logname" 2>&1 &
  EXEC_PID=$!
  disown "$EXEC_PID" 2>/dev/null || true
  for _ in $(seq 1 100); do
    if curl -fsS "$URL/healthz" >/dev/null 2>&1; then return 0; fi
    kill -0 "$EXEC_PID" 2>/dev/null || { cat "$WORK/$logname" >&2; return 1; }
    sleep 0.1
  done
  return 1
}

run_gate() {
  local name="$1"; shift
  say ""
  say "### host-gate $name"
  if bash "$REPO/scripts/host-gate.sh" "$@" --evidence-dir "$EVIDENCE"; then
    ok "gate $name"
  else
    no "gate $name"
  fi
}

if [ "$RESET" -eq 1 ]; then
  docker ps -aq --filter "label=org.cloudiff.kind=production-canary" | xargs -r docker rm -f >/dev/null 2>&1 || true
  rm -f "$STATE"
fi
if [ -e "$STATE" ]; then die "state $STATE already exists; pass --reset or --workdir"; fi
existing=$(docker ps -aq --filter "label=org.cloudiff.kind=production-canary")
[ -z "$existing" ] || die "labeled canary containers already exist; pass --reset (this host must be disposable)"

docker network inspect cloudif-production-canary >/dev/null 2>&1 || docker network create cloudif-production-canary >/dev/null
say "workdir=$WORK url=$URL"
say "v1=$IMAGE_V1"
say "v2=$IMAGE_V2"

if [ "$STAGE_UNIT_PATH" -eq 1 ]; then
  dest=/srv/cloudif/app-pointers/production-canary-executor-current/bin/cloudiff-production-canary
  mkdir -p "$(dirname "$dest")"
  cp "$BIN" "$dest" && chmod 0755 "$dest" || die "cannot stage $dest (run as root)"
fi

if ! start_executor 2s executor-1.log; then
  say "executor failed to start:"; cat "$WORK/executor-1.log"; exit 1
fi
ok "executor started on $URL"

export CLOUDIF_GATE_URL="$URL"
export CLOUDIF_GATE_TOKEN="$TOKEN"
export CLOUDIF_GATE_PORT="$PORT"
export CLOUDIF_GATE_STATE="$STATE"
export CLOUDIF_GATE_EVIDENCE="$EVIDENCE"
export CLOUDIF_GATE_SLUG=atalhos-cloudif-iff1860746
export CLOUDIF_GATE_RUNTIME_PROBE=1

run_gate preflight preflight --binary "$BIN" --state "$STATE"
run_gate deploy-v1 deploy --image "$IMAGE_V1"
run_gate deploy-v2 deploy --image "$IMAGE_V2"
run_gate rollback rollback
run_gate latency latency --requests 500 --max-p99-ms 20
if [ -z "$EXPORT_DB" ]; then
  EXPORT_DB="$WORK/export-gate.sqlite3"
  python3 - "$EXPORT_DB" <<'PY'
import json, os, sqlite3, sys
path = sys.argv[1]
if os.path.exists(path):
    os.unlink(path)
con = sqlite3.connect(path)
con.executescript("""
CREATE TABLE releases(
  id INTEGER PRIMARY KEY AUTOINCREMENT,
  execution_id TEXT UNIQUE,
  image_id TEXT,
  container_name TEXT,
  status TEXT,
  created_at INTEGER,
  previous_release_id INTEGER,
  body_sha256 TEXT,
  result_json TEXT);
CREATE TABLE state(key TEXT PRIMARY KEY, value TEXT);
""")
rows = [
    (1, "can_0123456789abcdef01234567", "sha256:" + "1" * 64, "cloudif-prod-canary-ef01234567",
     "standby", 1700000100, None, "a" * 64, {"ok": True, "status": "active", "body_sha256": "a" * 64}),
    (2, "can_fedcba987654321001234567", "sha256:" + "2" * 64, "cloudif-prod-canary-ef01234567",
     "rolled_back", 1700000200, 1, "b" * 64, {"ok": True, "status": "active", "body_sha256": "b" * 64}),
    (3, "can_89abcdef0123456789abcdef", "sha256:" + "3" * 64, "cloudif-prod-canary-89abcdef",
     "active", 1700000300, 2, "c" * 64, {"ok": True, "status": "active", "body_sha256": "c" * 64}),
]
for rid, eid, image, name, status, created, prev, sha, result in rows:
    con.execute(
        "insert into releases(id,execution_id,image_id,container_name,status,created_at,"
        "previous_release_id,body_sha256,result_json) values(?,?,?,?,?,?,?,?,?)",
        (rid, eid, image, name, status, created, prev, sha, json.dumps(result, separators=(",", ":"))),
    )
con.execute("insert into state(key,value) values('current_release_id','3')")
con.commit()
con.close()
PY
fi
run_gate export export --db "$EXPORT_DB"
if [ "$SKIP_SYSTEMD" -eq 1 ]; then
  say "### systemd gate skipped (--skip-systemd)"
else
  run_gate systemd systemd --unit "$UNIT"
fi

say ""
say "### crash gate: kill -9 during a deploy"
stop_executor
if ! start_executor 10s executor-crash.log; then say "executor failed to restart"; cat "$WORK/executor-crash.log"; exit 1; fi
CRASH_PID="$EXEC_PID"
# The crash image must differ in body from the current release, otherwise the
# distinctness gate would (correctly) refuse before the window closes.
run_gate crash-inject crash-inject --image "$IMAGE_V2" --pid "$CRASH_PID" --state "$STATE"
if [ -f "$EVIDENCE/crash.txt" ]; then
  read -r CRASH_EID CRASH_NAME < "$EVIDENCE/crash.txt"
  say "crash eid=$CRASH_EID orphan=$CRASH_NAME"
  run_gate crash-simulate-alias crash-simulate-alias --container "$CRASH_NAME"
else
  no "crash.txt missing; cannot continue crash gate"
fi
say ""
say "### restart: reconciler (ExecStartPre equivalent) then retry"
if ! start_executor 2s executor-2.log; then say "executor failed to restart"; cat "$WORK/executor-2.log"; exit 1; fi
run_gate reconcile reconcile --binary "$BIN" --state "$STATE"
run_gate alias-audit-after-reconcile alias-audit
if [ -n "${CRASH_EID:-}" ]; then
  run_gate crash-recover crash-recover --execution-id "$CRASH_EID" --image "$IMAGE_V2" --state "$STATE"
  run_gate alias-audit-final alias-audit
else
  no "crash execution id unavailable"
fi

say ""
say "final status:"
curl -sS -H "Authorization: Bearer $TOKEN" "$URL/v1/status" | python3 -m json.tool | sed 's/^/  /' || true
say ""
say "evidence: $EVIDENCE"
say "SELF-TEST SUMMARY pass=$PASS fail=$FAIL"
[ "$FAIL" -eq 0 ] || exit 1
