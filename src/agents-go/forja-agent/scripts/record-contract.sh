#!/usr/bin/env bash
# Record the read-only HTTP contract from the running agent.
#
# Run this ON THE HOST against the legacy Python agent BEFORE stopping it, so
# the transcript reflects the contract production actually serves. Only GET and
# HEAD cases are accepted by the recorder; nothing is written to the agent.
#
#   sudo bash -c 'set -a; . /etc/cloudif/forja-agent.env; set +a;
#                 bash /path/to/forja-agent-go/scripts/record-contract.sh /var/tmp/forja-python-contract.jsonl'
#
# The token is read from FORJA_AGENT_TOKEN and never printed or written to the
# transcript. The contract-replay binary ships in the release; no Go toolchain
# is needed on the host.
set -euo pipefail

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
RELEASE_DIR="$(cd "$SCRIPT_DIR/.." && pwd)"
BASE="${FORJA_AGENT_BASE:-http://127.0.0.1:18095}"
OUT="${1:-/var/tmp/forja-python-contract.jsonl}"
TRANSCRIPT="${FORJA_CONTRACT_TRANSCRIPT:-}"
REPLAY_BIN="${CONTRACT_REPLAY_BIN:-}"

if [ -z "${FORJA_AGENT_TOKEN:-}" ]; then
  echo "FORJA_AGENT_TOKEN is empty; export it from /etc/cloudif/forja-agent.env first" >&2
  exit 2
fi

if [ -z "$TRANSCRIPT" ]; then
  # The legacy Python agent has no /healthz or /readyz; those are additive Go
  # routes. Recording against Python must use the Python-compatible baseline.
  if [ -f "$RELEASE_DIR/testdata/contract-readonly-python.jsonl" ]; then
    TRANSCRIPT="$RELEASE_DIR/testdata/contract-readonly-python.jsonl"
  else
    TRANSCRIPT="testdata/contract-readonly-python.jsonl"
  fi
fi

if [ -z "$REPLAY_BIN" ]; then
  for candidate in "$RELEASE_DIR/contract-replay" "$SCRIPT_DIR/contract-replay" "$(command -v contract-replay 2>/dev/null || true)"; do
    if [ -n "$candidate" ] && [ -x "$candidate" ]; then
      REPLAY_BIN="$candidate"
      break
    fi
  done
fi
if [ -z "$REPLAY_BIN" ] || [ ! -x "$REPLAY_BIN" ]; then
  echo "contract-replay binary not found; set CONTRACT_REPLAY_BIN or run from the release directory" >&2
  exit 2
fi

echo "recording $TRANSCRIPT against $BASE -> $OUT"
"$REPLAY_BIN" -base "$BASE" -transcript "$TRANSCRIPT" -record "$OUT" -token "$FORJA_AGENT_TOKEN"
echo "recorded transcript: $OUT"
