#!/usr/bin/env bash
# Linux smoke for artifact-executor: real Docker, real Syft/Trivy, real HTTP.
#
#   SYFT_IMAGE=<repo>@sha256:<digest> \
#   TRIVY_IMAGE=<repo>@sha256:<digest> \
#   CLOUDIF_DOCKER_TRIVY_CACHE=/path/with/trivy-db \
#   scripts/smoke-linux.sh [module-dir]
#
# Optional: BIN, PORT (default 19216), KEEP_DIR=1 to keep the work directory.
# The script never reads production configuration: tokens are generated locally
# and the Forja archive comes from scripts/smoke-forja.py.
set -euo pipefail

ROOT=$(cd "${1:-$(dirname "$0")/..}" && pwd)
BIN=${BIN:-$ROOT/bin/artifact-executor-linux-amd64}
PORT=${PORT:-19216}
FORJA_PORT=${FORJA_PORT:-18095}
SLUG=validacao-botao-cloudif-iff1860746
REF=smoke/main
BUILD_ID=$(python3 - <<'PY'
import uuid
print(uuid.uuid4())
PY
)
CLASSIC_BUILD_ID=$(python3 - <<'PY'
import uuid
print(uuid.uuid4())
PY
)

fail() {
  echo "FAIL: $*" >&2
  exit 1
}

[[ -x "$BIN" ]] || fail "binary not found: $BIN (build it with CGO_ENABLED=0 GOOS=linux)"
command -v docker >/dev/null 2>&1 || fail "docker CLI is required"
docker info >/dev/null 2>&1 || fail "docker daemon is not reachable"
command -v curl >/dev/null 2>&1 || fail "curl is required"
command -v openssl >/dev/null 2>&1 || fail "openssl is required for the Ed25519 smoke keys"
command -v python3 >/dev/null 2>&1 || fail "python3 is required for the JSON assertions"
: "${SYFT_IMAGE:?set SYFT_IMAGE to a digest-pinned Syft image}"
: "${TRIVY_IMAGE:?set TRIVY_IMAGE to a digest-pinned Trivy image}"
: "${CLOUDIF_DOCKER_TRIVY_CACHE:?set CLOUDIF_DOCKER_TRIVY_CACHE to a populated Trivy cache}"
[[ "$SYFT_IMAGE" == *"@sha256:"* ]] || fail "SYFT_IMAGE must be pinned by digest"
[[ "$TRIVY_IMAGE" == *"@sha256:"* ]] || fail "TRIVY_IMAGE must be pinned by digest"

WORK=$(mktemp -d /tmp/cloudiff-artifact-smoke.XXXXXX)
KEEP_DIR=${KEEP_DIR:-0}
SERVER_PID=""
FORJA_PID=""
cleanup() {
  local code=$?
  if [[ -n "$SERVER_PID" ]] && kill -0 "$SERVER_PID" 2>/dev/null; then
    kill -TERM "$SERVER_PID" 2>/dev/null || true
    wait "$SERVER_PID" 2>/dev/null || true
  fi
  if [[ -n "$FORJA_PID" ]] && kill -0 "$FORJA_PID" 2>/dev/null; then
    kill -TERM "$FORJA_PID" 2>/dev/null || true
    wait "$FORJA_PID" 2>/dev/null || true
  fi
  if [[ "$KEEP_DIR" == "1" ]]; then
    echo "work directory kept: $WORK"
  else
    rm -rf "$WORK"
  fi
  exit "$code"
}
trap cleanup EXIT

TOKEN=$(openssl rand -hex 24)
CLASSIC_TOKEN=$(openssl rand -hex 24)
FORJA_TOKEN=$(openssl rand -hex 24)

mkdir -p "$WORK/site/assets" "$WORK/state" "$WORK/artifacts" "$WORK/multiservice" \
  "$WORK/src/repo-main/site" "$WORK/src/repo-main/web/public" "$WORK/src/repo-main/docs/public"
echo '<h1>artifact-executor smoke</h1>' >"$WORK/site/index.html"
echo 'body{margin:0}' >"$WORK/site/assets/app.css"
echo '<h1>archive site</h1>' >"$WORK/src/repo-main/site/index.html"
echo '<h1>web</h1>' >"$WORK/src/repo-main/web/public/index.html"
echo '<h1>docs</h1>' >"$WORK/src/repo-main/docs/public/index.html"

tar -czf "$WORK/archive.tar.gz" -C "$WORK/src" repo-main
ARCHIVE_SHA=$(sha256sum "$WORK/archive.tar.gz" | cut -d' ' -f1)
openssl genpkey -algorithm ED25519 -out "$WORK/signing.key" 2>/dev/null
openssl pkey -in "$WORK/signing.key" -pubout -out "$WORK/signing.pub" 2>/dev/null

SITES_JSON=$(python3 - "$WORK/site" "$SLUG" <<'PY'
import json
import sys
print(json.dumps({sys.argv[2]: sys.argv[1]}))
PY
)

SMOKE_ARCHIVE="$WORK/archive.tar.gz" \
SMOKE_FORJA_TOKEN="$FORJA_TOKEN" \
SMOKE_SLUG="$SLUG" \
SMOKE_REF="$REF" \
SMOKE_FORJA_PORT="$FORJA_PORT" \
  python3 "$ROOT/scripts/smoke-forja.py" >"$WORK/forja.log" 2>&1 &
FORJA_PID=$!

CLOUDIF_ARTIFACT_EXECUTOR_BIND=127.0.0.1 \
CLOUDIF_ARTIFACT_EXECUTOR_PORT="$PORT" \
CLOUDIF_ARTIFACT_EXECUTOR_TOKEN="$TOKEN" \
CLOUDIFF_ARTIFACT_CLASSIC_TOKEN="$CLASSIC_TOKEN" \
CLOUDIF_ARTIFACT_EXECUTOR_STATE="$WORK/state" \
CLOUDIF_ARTIFACT_ROOT="$WORK/artifacts" \
CLOUDIF_MULTISERVICE_ARTIFACT_ROOT="$WORK/multiservice" \
CLOUDIF_TRIVY_CACHE="$CLOUDIF_DOCKER_TRIVY_CACHE" \
CLOUDIF_TOOLCHAIN_CATALOG="$ROOT/internal/artifact/testdata/toolchain-catalog-v2.json" \
CLOUDIF_ARTIFACT_SIGNING_KEY="$WORK/signing.key" \
CLOUDIF_ARTIFACT_SIGNING_PUBLIC_KEY="$WORK/signing.pub" \
CLOUDIF_FORJA_LOCAL_URL="http://127.0.0.1:$FORJA_PORT" \
FORJA_AGENT_TOKEN="$FORJA_TOKEN" \
CLOUDIF_ARTIFACT_EXECUTOR_SITES_JSON="$SITES_JSON" \
SYFT_IMAGE="$SYFT_IMAGE" \
TRIVY_IMAGE="$TRIVY_IMAGE" \
  "$BIN" >"$WORK/server.log" 2>&1 &
SERVER_PID=$!

echo "work=$WORK port=$PORT build_id=$BUILD_ID classic_build_id=$CLASSIC_BUILD_ID"

request() {
  local expected=$1
  shift
  local code
  code=$(curl -sS -o "$WORK/body.json" -w '%{http_code}' "$@") || fail "curl $*"
  [[ "$code" == "$expected" ]] || {
    echo "body: $(cat "$WORK/body.json")" >&2
    fail "expected HTTP $expected, got $code for $*"
  }
}

ready=0
for _ in $(seq 1 60); do
  if curl -fsS "http://127.0.0.1:$PORT/health" >/dev/null 2>&1; then
    ready=1
    break
  fi
  sleep 0.5
done
[[ "$ready" == "1" ]] || fail "server did not become healthy: $(tail -20 "$WORK/server.log")"

request 200 "http://127.0.0.1:$PORT/health"
python3 - "$WORK/body.json" "$SLUG" <<'PY'
import json, sys
body = json.load(open(sys.argv[1]))
assert body == {"ok": True, "service": "artifact-executor",
                "base_image": "cgr.dev/chainguard/nginx@sha256:e4ff957080737c90a9ecfeaa40e3d19ea9d687e9cacda2f2a031c75ffcdd72b7",
                "secrets_exposed": False}, body
PY
request 200 "http://127.0.0.1:$PORT/healthz"
request 200 "http://127.0.0.1:$PORT/readyz"
request 401 "http://127.0.0.1:$PORT/v1/artifacts/01234567-89ab-cdef-0123-456789abcdef"
python3 - "$WORK/body.json" <<'PY'
import json, sys
assert json.load(open(sys.argv[1])) == {"ok": False, "error": "unauthorized"}
PY
request 404 -H "Authorization: Bearer $TOKEN" "http://127.0.0.1:$PORT/v1/artifacts/not-a-uuid"
request 400 -H "Authorization: Bearer $TOKEN" -H 'Content-Type: application/json' \
  --data-binary '{' "http://127.0.0.1:$PORT/v1/artifacts"
python3 - "$WORK/body.json" <<'PY'
import json, sys
assert json.load(open(sys.argv[1])) == {"ok": False, "error": "invalid_json"}
PY

echo "POST /v1/artifacts (classic static-v1, real docker build)"
request 200 -H "Authorization: Bearer $TOKEN" -H 'Content-Type: application/json' \
  -d "{\"project_slug\":\"$SLUG\",\"build_id\":\"$BUILD_ID\"}" "http://127.0.0.1:$PORT/v1/artifacts"
cp "$WORK/body.json" "$WORK/build1.json"
python3 - "$WORK/build1.json" "$BUILD_ID" <<'PY'
import json, sys
body = json.load(open(sys.argv[1]))
assert body["build_id"] == sys.argv[2], body
status_blocked = body["scanner_blocked"]
assert body["ok"] == (not status_blocked), body
assert body["production_ready"] == (not status_blocked), body
assert body["artifact_image_id"].startswith("sha256:"), body
assert body["sbom_sha256"] and body["scanner_sha256"], body
proof = body["runtime_proof"]
assert proof == {"user": "65532:65532", "read_only": True, "cap_drop": ["ALL"],
                 "published_ports": [], "listen_port": 8080}, proof
assert body["secrets_exposed"] is False
print("  status=%s image=%s counts=%s" % (
    "blocked" if status_blocked else "succeeded", body["artifact_tag"], body["scanner_counts"]))
PY
request 200 -H "Authorization: Bearer $TOKEN" "http://127.0.0.1:$PORT/v1/artifacts/$BUILD_ID"
python3 - "$WORK/body.json" "$WORK/build1.json" <<'PY'
import json, sys
fetched = json.load(open(sys.argv[1]))
built = json.load(open(sys.argv[2]))
assert fetched["ok"] is True and fetched["status"] in {"succeeded", "blocked"}, fetched
assert fetched["artifact"]["artifact_image_id"] == built["artifact_image_id"]
PY

echo "POST /v1/artifacts replay"
request 200 -H "Authorization: Bearer $TOKEN" -H 'Content-Type: application/json' \
  -d "{\"project_slug\":\"$SLUG\",\"build_id\":\"$BUILD_ID\"}" "http://127.0.0.1:$PORT/v1/artifacts"
python3 - "$WORK/body.json" "$WORK/build1.json" <<'PY'
import json, sys
replay = json.load(open(sys.argv[1]))
first = json.load(open(sys.argv[2]))
if first["scanner_blocked"]:
    assert replay["idempotent"] is False, replay  # blocked is reprocessable
else:
    assert replay["idempotent"] is True, replay
PY

echo "POST /v1/build classic-static-v2 (classic token scope + archive)"
request 403 -H "Authorization: Bearer $TOKEN" -H 'Content-Type: application/json' \
  -d "{\"profile\":\"classic-static-v2\",\"project_slug\":\"$SLUG\",\"build_id\":\"$CLASSIC_BUILD_ID\",\"ref\":\"$REF\",\"archive_sha256\":\"$ARCHIVE_SHA\"}" \
  "http://127.0.0.1:$PORT/v1/build"
python3 - "$WORK/body.json" <<'PY'
import json, sys
assert json.load(open(sys.argv[1])) == {"ok": False, "error": "classic_token_required"}
PY
request 200 -H "Authorization: Bearer $CLASSIC_TOKEN" -H 'Content-Type: application/json' \
  -d "{\"profile\":\"classic-static-v2\",\"project_slug\":\"$SLUG\",\"build_id\":\"$CLASSIC_BUILD_ID\",\"ref\":\"$REF\",\"archive_sha256\":\"$ARCHIVE_SHA\"}" \
  "http://127.0.0.1:$PORT/v1/build"
cp "$WORK/body.json" "$WORK/build2.json"
python3 - "$WORK/build2.json" "$CLASSIC_BUILD_ID" "$REF" "$ARCHIVE_SHA" <<'PY'
import json, sys
body = json.load(open(sys.argv[1]))
assert body["source_mode"] == "forja-archive", body
assert body["ref"] == sys.argv[3] and body["archive_sha256"] == sys.argv[4], body
assert body["artifact_image_id"].startswith("sha256:"), body
print("  archive build status=%s" % ("blocked" if body["scanner_blocked"] else "succeeded"))
PY

echo "GET /metrics"
request 200 "http://127.0.0.1:$PORT/metrics"
grep -q 'cloudiff_artifact_executor_builds_total' "$WORK/body.json" || fail "metrics missing builds_total"
grep -q 'cloudiff_artifact_executor_requests_total' "$WORK/body.json" || fail "metrics missing requests_total"

grep -q '^\$ docker build ' "$WORK/state/results/$BUILD_ID.json" 2>/dev/null || \
  python3 - "$WORK/state/results/$BUILD_ID.json" <<'PY'
import json, sys
log = json.load(open(sys.argv[1]))["log"]
assert "$ docker build " in log and "docker run" in log, log[:500]
PY

echo "SIGTERM graceful shutdown"
kill -TERM "$SERVER_PID"
set +e
wait "$SERVER_PID"
SERVER_EXIT=$?
set -e
SERVER_PID=""
[[ "$SERVER_EXIT" == "0" ]] || fail "server exit code $SERVER_EXIT after SIGTERM"
grep -q 'artifact-executor stopped' "$WORK/server.log" || fail "missing shutdown log"
grep -q 'artifact-executor listening' "$WORK/server.log" || fail "missing startup log"

echo "PASS: health, auth, real docker build (static-v1 + classic-static-v2), archive, metrics, SIGTERM"
