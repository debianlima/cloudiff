#!/usr/bin/env bash
# Post-rollback verification: the legacy Python agent must be serving on the
# same port and state directory again.
#
#   sudo bash -c 'set -a; . /etc/cloudif/forja-agent.env; set +a;
#                 bash /path/to/scripts/verify-rollback.sh'
set -euo pipefail

BASE="${FORJA_AGENT_BASE:-http://127.0.0.1:18095}"
TOKEN="${FORJA_AGENT_TOKEN:-}"
failures=0

fail() { echo "FAIL $*" >&2; failures=$((failures + 1)); }
pass() { echo "PASS $*"; }

if [ -z "$TOKEN" ]; then
  echo "FORJA_AGENT_TOKEN is empty; export it from /etc/cloudif/forja-agent.env first" >&2
  exit 2
fi

health="$(curl -fsS --max-time 5 "$BASE/health" || true)"
if printf '%s' "$health" | grep -Eq '"ok"[[:space:]]*:[[:space:]]*true' &&
   printf '%s' "$health" | grep -Eq '"service"[[:space:]]*:[[:space:]]*"cloudif-forja-agent-v4"'; then
  pass "GET /health (legacy service)"
else
  fail "GET /health -> $health"
fi

unauth_status="$(curl -sS -o /dev/null -w '%{http_code}' --max-time 5 "$BASE/projects" || true)"
if [ "$unauth_status" = "403" ]; then
  pass "GET /projects without token -> 403"
else
  fail "GET /projects without token -> $unauth_status (want 403)"
fi

code="$(curl -sS -o /dev/null -w '%{http_code}' --max-time 10 -H "X-CloudIF-Token: $TOKEN" "$BASE/projects" || true)"
if [ "$code" = "200" ]; then
  pass "GET /projects -> 200"
else
  fail "GET /projects -> $code (want 200)"
fi

if [ "$failures" -ne 0 ]; then
  echo "rollback verification failed: $failures check(s)" >&2
  exit 1
fi
echo "rollback verification passed"
