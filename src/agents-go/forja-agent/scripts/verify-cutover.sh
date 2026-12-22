#!/usr/bin/env bash
# Post-start verification for the forja-agent cutover.
#
# Everything here is read-only. The script fails (non-zero exit) on the first
# check that does not match, so it can gate the cutover window:
#
#   sudo bash -c 'set -a; . /etc/cloudif/forja-agent.env; set +a;
#                 export FORJA_PYTHON_REPLAY=/var/tmp/forja-python-contract.jsonl
#                 bash /srv/cloudif/app-pointers/forja-agent-go-current/scripts/verify-cutover.sh'
#
# Optional environment:
#   FORJA_PYTHON_REPLAY=/var/tmp/forja-python-contract.jsonl  replay a recorded transcript
#   CONTRACT_REPLAY_BIN=/path/to/contract-replay
#   FORJA_AGENT_BASE=http://127.0.0.1:18095
#   EXPECT_SERVICE=cloudif-forja-agent-v4
set -euo pipefail

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
RELEASE_DIR="$(cd "$SCRIPT_DIR/.." && pwd)"
BASE="${FORJA_AGENT_BASE:-http://127.0.0.1:18095}"
TOKEN="${FORJA_AGENT_TOKEN:-}"
EXPECT_SERVICE="${EXPECT_SERVICE:-cloudif-forja-agent-v4}"
REPLAY="${FORJA_PYTHON_REPLAY:-}"
REPLAY_BIN="${CONTRACT_REPLAY_BIN:-}"
failures=0

fail() { echo "FAIL $*" >&2; failures=$((failures + 1)); }
pass() { echo "PASS $*"; }

if [ -z "$TOKEN" ]; then
  echo "FORJA_AGENT_TOKEN is empty; export it from /etc/cloudif/forja-agent.env first" >&2
  exit 2
fi

health="$(curl -fsS --max-time 5 "$BASE/health" || true)"
if printf '%s' "$health" | grep -Eq '"ok"[[:space:]]*:[[:space:]]*true' &&
   printf '%s' "$health" | grep -Eq "\"service\"[[:space:]]*:[[:space:]]*\"$EXPECT_SERVICE\""; then
  pass "GET /health"
else
  fail "GET /health -> $health"
fi

healthz="$(curl -fsS --max-time 5 "$BASE/healthz" || true)"
if printf '%s' "$healthz" | grep -Eq '"ok"[[:space:]]*:[[:space:]]*true'; then
  pass "GET /healthz"
else
  fail "GET /healthz -> $healthz"
fi

readyz="$(curl -fsS --max-time 5 "$BASE/readyz" || true)"
if printf '%s' "$readyz" | grep -Eq '"ok"[[:space:]]*:[[:space:]]*true'; then
  pass "GET /readyz"
else
  fail "GET /readyz -> $readyz"
fi

unauth_status="$(curl -sS -o /dev/null -w '%{http_code}' --max-time 5 "$BASE/projects" || true)"
if [ "$unauth_status" = "403" ]; then
  pass "GET /projects without token -> 403"
else
  fail "GET /projects without token -> $unauth_status (want 403)"
fi

for route in "/status" "/projects" "/project/file/history?project_slug=cutover-probe"; do
  code="$(curl -sS -o /dev/null -w '%{http_code}' --max-time 10 -H "X-CloudIF-Token: $TOKEN" "$BASE$route" || true)"
  if [ "$code" = "200" ]; then
    pass "GET $route -> 200"
  else
    fail "GET $route -> $code (want 200)"
  fi
done

if [ -n "$REPLAY" ]; then
  if [ -z "$REPLAY_BIN" ]; then
    for candidate in "$RELEASE_DIR/contract-replay" "$SCRIPT_DIR/contract-replay" "$(command -v contract-replay 2>/dev/null || true)"; do
      if [ -n "$candidate" ] && [ -x "$candidate" ]; then
        REPLAY_BIN="$candidate"
        break
      fi
    done
  fi
  if [ ! -r "$REPLAY" ]; then
    fail "contract transcript not readable: $REPLAY"
  elif [ -z "$REPLAY_BIN" ] || [ ! -x "$REPLAY_BIN" ]; then
    fail "contract-replay binary not found; set CONTRACT_REPLAY_BIN or ship it in the release"
  elif "$REPLAY_BIN" -base "$BASE" -transcript "$REPLAY" -token "$TOKEN"; then
    pass "contract replay ($REPLAY)"
  else
    fail "contract replay ($REPLAY)"
  fi
fi

GO_REPLAY="$RELEASE_DIR/testdata/contract-readonly.jsonl"
if [ -r "$GO_REPLAY" ]; then
  if [ -z "${REPLAY_BIN:-}" ]; then
    for candidate in "$RELEASE_DIR/contract-replay" "$SCRIPT_DIR/contract-replay" "$(command -v contract-replay 2>/dev/null || true)"; do
      if [ -n "$candidate" ] && [ -x "$candidate" ]; then
        REPLAY_BIN="$candidate"
        break
      fi
    done
  fi
  if [ -z "${REPLAY_BIN:-}" ] || [ ! -x "$REPLAY_BIN" ]; then
    fail "contract-replay binary not found for full Go contract"
  elif "$REPLAY_BIN" -base "$BASE" -transcript "$GO_REPLAY" -token "$TOKEN"; then
    pass "go contract replay ($GO_REPLAY)"
  else
    fail "go contract replay ($GO_REPLAY)"
  fi
fi

if command -v systemctl >/dev/null 2>&1; then
  main_pid="$(systemctl show -p MainPID --value cloudif-forja-agent-go 2>/dev/null || true)"
  if [ -n "$main_pid" ] && [ "$main_pid" != "0" ] && [ -r "/proc/$main_pid/status" ]; then
    rss_kb="$(awk '/^VmRSS:/ {print $2}' "/proc/$main_pid/status")"
    echo "INFO VmRSS=${rss_kb} kB (target <= 25600 kB)"
  fi
fi

if [ "$failures" -ne 0 ]; then
  echo "cutover verification failed: $failures check(s)" >&2
  exit 1
fi
echo "cutover verification passed"
