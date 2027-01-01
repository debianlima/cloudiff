#!/usr/bin/env bash
# Evidence that the Go server serves records imported from the legacy SQLite
# snapshot. Self-contained: creates the fixture and state in a temp dir, starts
# the real Linux binary on 127.0.0.1, verifies succeeded/blocked/running and
# checks graceful SIGTERM. No production path or secret is read.
set -euo pipefail
ROOT=$(cd "${1:-$(dirname "$0")/..}" && pwd)
BIN=${BIN:-$ROOT/bin/artifact-executor-linux-amd64}
MIGRATE=${MIGRATE:-$ROOT/bin/state-migrate-linux-amd64}
PORT=${PORT:-19217}
WORK=$(mktemp -d "${TMPDIR:-/tmp}/cloudiff-legacy-http.XXXXXX")
PID=""
cleanup() {
  local code=$?
  if [ -n "$PID" ] && kill -0 "$PID" 2>/dev/null; then
    kill -TERM "$PID" 2>/dev/null || true
    wait "$PID" 2>/dev/null || true
  fi
  rm -rf "$WORK"
  exit "$code"
}
trap cleanup EXIT
[ -x "$BIN" ] || { echo "missing $BIN" >&2; exit 1; }
[ -x "$MIGRATE" ] || { echo "missing $MIGRATE" >&2; exit 1; }
python3 "$ROOT/scripts/legacy-sqlite-fixture.py" create --db "$WORK/artifacts.sqlite3" --json "$WORK/artifacts.json"
"$MIGRATE" -rows "$WORK/artifacts.json" -state "$WORK/state"
TOKEN=legacy-http-smoke-token
DIGEST=0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef
SYFT_IMAGE="example.invalid/syft@sha256:$DIGEST" \
TRIVY_IMAGE="example.invalid/trivy@sha256:$DIGEST" \
CLOUDIF_ARTIFACT_EXECUTOR_BIND=127.0.0.1 \
CLOUDIF_ARTIFACT_EXECUTOR_PORT="$PORT" \
CLOUDIF_ARTIFACT_EXECUTOR_TOKEN="$TOKEN" \
CLOUDIF_ARTIFACT_EXECUTOR_STATE="$WORK/state" \
CLOUDIF_ARTIFACT_ROOT="$WORK/artifacts" \
  "$BIN" >"$WORK/server.log" 2>&1 &
PID=$!
ready=0
for _ in $(seq 1 60); do
  if curl -fsS "http://127.0.0.1:$PORT/health" >/dev/null 2>&1; then ready=1; break; fi
  sleep 0.25
done
[ "$ready" = "1" ] || { cat "$WORK/server.log" >&2; exit 1; }
get_artifact() {
  printf "header = \"Authorization: Bearer %s\"\n" "$TOKEN" |
    curl -sS -K - "http://127.0.0.1:$PORT/v1/artifacts/$1"
}
get_artifact 01234567-89ab-cdef-0123-456789abcdef | python3 -c "import json,sys; d=json.load(sys.stdin); assert d[\"ok\"] and d[\"status\"]==\"succeeded\" and d[\"artifact\"][\"artifact_image_id\"].startswith(\"sha256:\"), d; print(\"succeeded:\", d[\"artifact\"][\"artifact_tag\"])"
get_artifact fedcba98-7654-3210-fedc-ba9876543210 | python3 -c "import json,sys; d=json.load(sys.stdin); assert d[\"status\"]==\"blocked\" and d[\"artifact\"] is None, d; print(\"blocked: artifact=null\")"
get_artifact 11111111-2222-3333-4444-555555555555 | python3 -c "import json,sys; d=json.load(sys.stdin); assert d[\"status\"]==\"running\" and d[\"artifact\"] is None, d; print(\"running: artifact=null\")"
kill -TERM "$PID"
set +e
wait "$PID"
EXIT_CODE=$?
set -e
PID=""
[ "$EXIT_CODE" = "0" ] || { echo "server exit=$EXIT_CODE" >&2; exit 1; }
grep -q "artifact-executor stopped" "$WORK/server.log"
echo "server exit=$EXIT_CODE (SIGTERM), graceful stop logged"
echo "PASS: imported legacy state served by the Go server"
