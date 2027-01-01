#!/usr/bin/env bash
# Read-only soak probes against an isolated artifact-executor instance.
#
#   BASE_URL=http://127.0.0.1:19216 scripts/soak-check.sh
#
# It does not read secrets, change state, or invoke Docker. A failing probe
# exits non-zero; the operator must then abort the cutover (see CUTOVER.md).
set -euo pipefail
BASE_URL=${BASE_URL:-http://127.0.0.1:19216}
EXPECTED_BASE=${EXPECTED_BASE:-cgr.dev/chainguard/nginx@sha256:e4ff957080737c90a9ecfeaa40e3d19ea9d687e9cacda2f2a031c75ffcdd72b7}
TMP=$(mktemp -d "${TMPDIR:-/tmp}/cloudiff-soak-check.XXXXXX")
trap "rm -rf "$TMP"" EXIT
fail() { echo "FAIL: $*" >&2; exit 1; }
probe() {
  local expected=$1; shift
  local code
  code=$(curl -sS -o "$TMP/body" -w "%{http_code}" "$@") || fail "curl failed"
  if [ "$code" != "$expected" ]; then
    echo "body: $(cat "$TMP/body")" >&2
    fail "expected HTTP $expected, got $code"
  fi
}
probe 200 "$BASE_URL/health"
python3 - "$TMP/body" "$EXPECTED_BASE" <<"PY"
import json, sys
body = json.load(open(sys.argv[1]))
assert body == {"ok": True, "service": "artifact-executor", "base_image": sys.argv[2], "secrets_exposed": False}, body
print("health: contract body OK")
PY
probe 200 "$BASE_URL/healthz"
probe 200 "$BASE_URL/readyz"
python3 - "$TMP/body" <<"PY"
import json, sys
body = json.load(open(sys.argv[1]))
assert body.get("ok") is True and body.get("service") == "artifact-executor", body
checks = body.get("checks") or {}
assert checks.get("state_writable") is True and checks.get("token_configured") is True, body
print("readyz: state_writable=true token_configured=true")
PY
probe 401 "$BASE_URL/v1/artifacts/01234567-89ab-cdef-0123-456789abcdef"
python3 - "$TMP/body" <<"PY"
import json, sys
assert json.load(open(sys.argv[1])) == {"ok": False, "error": "unauthorized"}
print("auth: /v1/artifacts without token returns 401 unauthorized")
PY
probe 200 "$BASE_URL/metrics"
grep -q "cloudiff_artifact_executor_builds_total" "$TMP/body" || fail "metrics missing builds_total"
grep -q "cloudiff_artifact_executor_requests_total" "$TMP/body" || fail "metrics missing requests_total"
python3 - "$TMP/body" <<"PY"
import re, sys
text = open(sys.argv[1]).read()
match = re.search(r"^cloudiff_artifact_executor_builds_inflight (\d+)$", text, re.M)
assert match and int(match.group(1)) == 0, "builds_inflight stuck or missing"
print("metrics: builds_total/requests_total present, builds_inflight=0")
PY
echo "SOAK CHECK PASS: $BASE_URL"
