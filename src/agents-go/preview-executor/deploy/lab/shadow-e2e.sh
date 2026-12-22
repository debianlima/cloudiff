#!/usr/bin/env bash
# Lab-only proof that the shadow soak harness and its 24 h gate work against a
# real Docker Engine. It runs two Go instances (legacy/candidate roles) with
# distinct state and compares them for a short window; it never claims to
# replace the real 24 h Python-vs-Go soak on Forja.
set -Eeuo pipefail
umask 077

BIN="${BIN:-/tmp/preview-executor}"
TOKEN="lab-shadow-token-$(date +%s)"
PROJECT="atalhos-cloudif-iff1860746"
DIGEST="$(printf 'b%.0s' $(seq 1 64))"
COMMIT="$(printf 'c%.0s' $(seq 1 40))"
NET="${NET:-cloudif-publications}"
PORT_LEGACY="${PORT_LEGACY:-18271}"
PORT_CANDIDATE="${PORT_CANDIDATE:-18272}"
WORK="$(mktemp -d /tmp/shadow-e2e.XXXXXX)"
PIDS=()

log() { printf '[shadow-e2e] %s\n' "$*"; }
die() { printf '[shadow-e2e] FAIL: %s\n' "$*" >&2; exit 1; }

cleanup() {
	local rc=$?
	for pid in "${PIDS[@]:-}"; do
		kill "$pid" 2>/dev/null || true
		wait "$pid" 2>/dev/null || true
	done
	docker ps -aq --filter 'name=cloudif-prv-' | xargs -r docker rm -f >/dev/null 2>&1 || true
	exit "$rc"
}
trap cleanup EXIT

[[ -x "$BIN" ]] || die "binary missing: $BIN"
command -v docker >/dev/null || die "docker missing"
command -v jq >/dev/null || die "jq missing"

IMAGE="$(docker image inspect -f '{{.Id}}' cloudiff-lab/preview-rootless:1 2>/dev/null || true)"
if [[ -z "$IMAGE" ]]; then
	IMAGE="$(docker build -q -t cloudiff-lab/preview-rootless:1 - <<'EOF'
FROM alpine:3.20
USER 65532:65532
ENTRYPOINT ["/bin/sleep","3600"]
EOF
)"
fi
[[ -n "$IMAGE" ]] || die "rootless fixture image unavailable"
docker network inspect "$NET" >/dev/null 2>&1 || docker network create "$NET" >/dev/null

start() {
	local port=$1 state=$2 logfile=$3
	env CLOUDIF_PREVIEW_EXECUTOR_TOKEN="$TOKEN" \
		CLOUDIFF_PREVIEW_EXECUTOR_ADDR="127.0.0.1:$port" \
		CLOUDIFF_PREVIEW_EXECUTOR_STATE_FILE="$state" \
		CLOUDIFF_PREVIEW_EXECUTOR_NETWORK="$NET" \
		"$BIN" serve >"$logfile" 2>&1 &
	PIDS+=("$!")
}

wait_health() {
	local port=$1
	for _ in $(seq 1 50); do
		curl -fsS --max-time 1 "http://127.0.0.1:$port/healthz" >/dev/null 2>&1 && return 0
		sleep 0.1
	done
	return 1
}

log "starting two Go instances for role parity"
start "$PORT_LEGACY" "$WORK/legacy.json" "$WORK/legacy.log"
start "$PORT_CANDIDATE" "$WORK/candidate.json" "$WORK/candidate.log"
wait_health "$PORT_LEGACY" || die "legacy role unhealthy"
wait_health "$PORT_CANDIDATE" || die "candidate role unhealthy"

log "running 3 shadow cycles"
"$BIN" shadow \
	-legacy "http://127.0.0.1:$PORT_LEGACY" -candidate "http://127.0.0.1:$PORT_CANDIDATE" \
	-legacy-token "$TOKEN" -candidate-token "$TOKEN" \
	-project "$PROJECT" -image "$IMAGE" -digest "$DIGEST" -commit "$COMMIT" \
	-ttl 3600 -interval 2s -cycles 3 -ledger "$WORK/shadow.jsonl" \
	-network "$NET" -docker unix:///var/run/docker.sock >"$WORK/shadow.out" 2>"$WORK/shadow.err" \
	|| { cat "$WORK/shadow.err" >&2; die "shadow soak failed"; }

jq -e 'select(.pass==true)' "$WORK/shadow.jsonl" >/dev/null || {
	jq -c 'select(.pass==false) | {seq,checks:[.checks[]|select(.pass==false)]}' "$WORK/shadow.jsonl" >&2
	die "shadow sample failed"
}
[[ "$(wc -l <"$WORK/shadow.jsonl")" -eq 3 ]] || die "expected 3 samples"
log "3/3 shadow samples passed"

log "gate accepts the short window with matching thresholds"
"$BIN" shadow-gate -ledger "$WORK/shadow.jsonl" -min-duration 4s -max-gap 15s \
	-require-docker-api 1.43 -expect-version 0.1.0 >/dev/null || die "gate rejected a valid short window"

log "gate refuses the same ledger as a 24 h proof"
if "$BIN" shadow-gate -ledger "$WORK/shadow.jsonl" -min-duration 24h -max-gap 5m >/dev/null 2>&1; then
	die "gate accepted a short ledger as 24 h"
fi

log "tamper detection"
cp "$WORK/shadow.jsonl" "$WORK/tampered.jsonl"
python3 - "$WORK/tampered.jsonl" <<'PY'
import json, sys
path = sys.argv[1]
lines = open(path).read().splitlines()
sample = json.loads(lines[1])
sample["pass"] = False
lines[1] = json.dumps(sample, separators=(",", ":"))
open(path, "w").write("\n".join(lines) + "\n")
PY
if "$BIN" shadow-gate -ledger "$WORK/tampered.jsonl" -min-duration 4s -max-gap 15s >/dev/null 2>&1; then
	die "gate accepted a tampered ledger"
fi

log "SHADOW E2E PASS (short window; the real gate still requires 24 h)"
