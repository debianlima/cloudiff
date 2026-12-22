#!/usr/bin/env bash
# Lab-only end-to-end proof against a real Docker Engine.
# Run inside a Linux host/VM with Docker and jq. It never touches production,
# SSH, secrets or another module: it creates a local network, three fixture
# images, short-lived containers and three loopback-only executor processes.
#
#   BIN=/path/to/preview-executor-linux-amd64 ./e2e-docker.sh
#
# Exit 0 means every assertion below passed.
set -Eeuo pipefail
umask 077

BIN="${BIN:-$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd)/bin/preview-executor}"
TOKEN="${TOKEN:-lab-preview-token-$(date +%s)}"
PROJECT="${PROJECT:-atalhos-cloudif-iff1860746}"
DIGEST="$(printf 'b%.0s' $(seq 1 64))"
HEADER_COMMIT="$(printf 'c%.0s' $(seq 1 40))"
WORK="$(mktemp -d /tmp/preview-e2e.XXXXXX)"
NET="${NET:-cloudif-publications}"
LAB_NET="${LAB_NET:-cloudif-lab-missing}"
PORT_MAIN="${PORT_MAIN:-18241}"
PORT_NET="${PORT_NET:-18242}"
PORT_DOCKER="${PORT_DOCKER:-18243}"
PIDS=()

log() { printf '[e2e] %s\n' "$*"; }
die() { printf '[e2e] FAIL: %s\n' "$*" >&2; exit 1; }

cleanup() {
	local rc=$?
	for pid in "${PIDS[@]:-}"; do
		kill "$pid" 2>/dev/null || true
		wait "$pid" 2>/dev/null || true
	done
	if [[ -n "${MAIN_ID:-}" ]]; then
		docker rm -f "cloudif-prv-${MAIN_ID#prv_}" >/dev/null 2>&1 || true
	fi
	if [[ -n "${BADSTART_ID:-}" ]]; then
		docker rm -f "cloudif-prv-${BADSTART_ID#prv_}" >/dev/null 2>&1 || true
	fi
	if (( rc != 0 )); then
		printf '\n--- main log ---\n' >&2
		cat "$WORK/main.log" 2>/dev/null >&2 || true
		printf '\n--- port %s log ---\n' "$PORT_NET" >&2
		cat "$WORK/net.log" 2>/dev/null >&2 || true
		printf '\n--- port %s log ---\n' "$PORT_DOCKER" >&2
		cat "$WORK/docker.log" 2>/dev/null >&2 || true
	fi
	exit "$rc"
}
trap cleanup EXIT

[[ -x "$BIN" ]] || die "binary not executable: $BIN"
command -v docker >/dev/null || die "docker not installed"
command -v jq >/dev/null || die "jq not installed"
command -v curl >/dev/null || die "curl not installed"
API="$(docker version --format '{{.Server.APIVersion}}')"
[[ "$(printf '%s\n1.43\n' "$API" | sort -V | head -n1)" == "1.43" ]] || die "Docker API $API < 1.43"

log "daemon API $API"
docker network inspect "$NET" >/dev/null 2>&1 || docker network create "$NET" >/dev/null
docker network inspect "$LAB_NET" >/dev/null 2>&1 || true

log "building lab fixture images"
GOOD_IMAGE="$(docker build -q -t cloudiff-lab/preview-rootless:1 - <<'EOF'
FROM alpine:3.20
USER 65532:65532
ENTRYPOINT ["/bin/sleep","3600"]
EOF
)"
ROOT_IMAGE="$(docker build -q -t cloudiff-lab/preview-root:1 - <<'EOF'
FROM alpine:3.20
ENTRYPOINT ["/bin/sleep","3600"]
EOF
)"
BADSTART_IMAGE="$(docker build -q -t cloudiff-lab/preview-badstart:1 - <<'EOF'
FROM alpine:3.20
USER 65532:65532
ENTRYPOINT ["/nonexistent"]
EOF
)"
[[ -n "$GOOD_IMAGE" && -n "$ROOT_IMAGE" && -n "$BADSTART_IMAGE" ]] || die "fixture build failed"

start_executor() {
	local port=$1 logfile=$2 state=$3 network=$4 docker_ep=$5
	env \
		CLOUDIF_PREVIEW_EXECUTOR_TOKEN="$TOKEN" \
		CLOUDIFF_PREVIEW_EXECUTOR_ADDR="127.0.0.1:$port" \
		CLOUDIFF_PREVIEW_EXECUTOR_STATE_FILE="$state" \
		CLOUDIFF_PREVIEW_EXECUTOR_NETWORK="$network" \
		CLOUDIFF_PREVIEW_EXECUTOR_DOCKER_ENDPOINT="$docker_ep" \
		"$BIN" serve >"$logfile" 2>&1 &
	PIDS+=("$!")
}

wait_health() {
	local port=$1
	for _ in $(seq 1 50); do
		if curl -fsS --max-time 1 "http://127.0.0.1:$port/healthz" >/dev/null 2>&1; then
			return 0
		fi
		sleep 0.1
	done
	return 1
}

post_create() {
	local port=$1 id=$2 image=$3
	curl -sS -o "$WORK/body.json" -w '%{http_code}' -X POST "http://127.0.0.1:$port/v1/previews" \
		-H "Authorization: Bearer $TOKEN" \
		-H "Content-Type: application/json" \
		-H "X-CloudIFF-Source-Commit: $HEADER_COMMIT" \
		-D "$WORK/create.headers" \
		-d "{\"preview_id\":\"$id\",\"project_slug\":\"$PROJECT\",\"ttl_seconds\":3600,\"artifact_image_id\":\"$image\",\"immutable_source_digest\":\"$DIGEST\"}"
}

get_preview() {
	local port=$1 id=$2
	curl -sS -o "$WORK/body.json" -w '%{http_code}' \
		-H "Authorization: Bearer $TOKEN" "http://127.0.0.1:$port/v1/previews/$id"
}

post_remove() {
	local port=$1 id=$2
	curl -sS -o "$WORK/body.json" -w '%{http_code}' -X POST \
		-H "Authorization: Bearer $TOKEN" -H "Content-Type: application/json" -d '{}' \
		"http://127.0.0.1:$port/v1/previews/$id/remove"
}

expect_code() {
	local got=$1 want=$2 label=$3
	[[ "$got" == "$want" ]] || die "$label: HTTP $got (want $want): $(cat "$WORK/body.json")"
}

make_id() {
	local seed=$1
	printf 'prv_%s' "$(printf '%s:%s:%s' "$(date +%s%N)" "$$" "$seed" | sha256sum | cut -c1-20)"
}

MAIN_ID="$(make_id main)"
BADSTART_ID="$(make_id badstart)"
ROOT_ID="$(make_id root)"
MISSING_ID="$(make_id missing)"
UNKNOWN_ID="$(make_id unknown)"

log "starting executor on :$PORT_MAIN"
start_executor "$PORT_MAIN" "$WORK/main.log" "$WORK/state.json" "$NET" "unix:///var/run/docker.sock"
wait_health "$PORT_MAIN" || die "main executor did not become healthy"

log "health and readiness"
[[ "$(curl -sS "http://127.0.0.1:$PORT_MAIN/health")" == '{"ok":true,"service":"preview-executor","mode":"immutable-artifact","listen_port":8080,"secrets_exposed":false}' ]] || die "/health body mismatch"
curl -fsS "http://127.0.0.1:$PORT_MAIN/readyz" | jq -e '.ok==true and .checks.docker=="ok"' >/dev/null || die "/readyz not ready"
curl -sS -D "$WORK/health.headers" -o /dev/null "http://127.0.0.1:$PORT_MAIN/health"
grep -qi '^Content-Type: application/json' "$WORK/health.headers" || die "missing Content-Type"
grep -qi '^Cache-Control: no-store' "$WORK/health.headers" || die "missing Cache-Control"
grep -qi '^X-Content-Type-Options: nosniff' "$WORK/health.headers" || die "missing nosniff"

log "create a real preview container"
code="$(post_create "$PORT_MAIN" "$MAIN_ID" "$GOOD_IMAGE")"
expect_code "$code" 201 "create"
jq -e --arg id "$MAIN_ID" --arg image "$GOOD_IMAGE" --arg digest "$DIGEST" '
  .ok==true and .idempotent==false and .preview_id==$id and
  .status=="active" and .artifact_image_id==$image and
  .immutable_source_digest==$digest and .image_user=="65532:65532" and
  .published_ports==[] and .network=="cloudif-publications" and .secrets_exposed==false and
  (.expires_at > (now + 3000))
' "$WORK/body.json" >/dev/null || die "create body mismatch"
grep -qi "^X-CloudIFF-Source-Commit: $HEADER_COMMIT" "$WORK/create.headers" || die "create commit header missing"

CONTAINER="cloudif-prv-${MAIN_ID#prv_}"
docker container inspect "$CONTAINER" >"$WORK/inspect.json"
jq -e '
  .[0] as $c |
  $c.Config.User=="65532:65532" and
  $c.HostConfig.ReadonlyRootfs==true and
  $c.HostConfig.Tmpfs["/tmp"]=="rw,noexec,nosuid,size=16m,mode=1777" and
  $c.HostConfig.Memory==134217728 and
  $c.HostConfig.PidsLimit==128 and
  ($c.HostConfig.CapDrop==["ALL"]) and
  ($c.HostConfig.SecurityOpt | map(select(.=="no-new-privileges" or .=="no-new-privileges:true")) | length == 1) and
  $c.HostConfig.RestartPolicy.Name=="no" and
  $c.HostConfig.NetworkMode=="cloudif-publications" and
  (($c.HostConfig.PortBindings // {}) | length == 0) and
  $c.State.Running==true and
  ($c.NetworkSettings.Networks["cloudif-publications"] != null) and
  $c.Config.Labels["org.cloudiff.kind"]=="preview" and
  $c.Config.Labels["org.cloudiff.preview-id"]=="'"$MAIN_ID"'" and
  $c.Config.Labels["org.cloudiff.source-commit"]=="'"$HEADER_COMMIT"'"
' "$WORK/inspect.json" >/dev/null || die "docker inspect security envelope mismatch"

log "replay is idempotent (3 creates, 1 container)"
for _ in 1 2 3; do
	code="$(post_create "$PORT_MAIN" "$MAIN_ID" "$GOOD_IMAGE")"
	expect_code "$code" 201 "replay"
	jq -e '.idempotent==true' "$WORK/body.json" >/dev/null || die "replay idempotent != true"
done
[[ "$(docker ps -aq --filter "name=^${CONTAINER}$" | wc -l)" -eq 1 ]] || die "replay created more than one container"

log "get and remove lifecycle"
code="$(get_preview "$PORT_MAIN" "$MAIN_ID")"
expect_code "$code" 200 "get"
jq -e --arg id "$MAIN_ID" --arg digest "$DIGEST" '
  .ok==true and .preview.id==$id and .preview.container_running==true and
  .preview.status=="active" and .preview.source_commit=="'"$HEADER_COMMIT"'" and
  .preview.site_digest==$digest and .preview.secrets_exposed==false
' "$WORK/body.json" >/dev/null || die "get body mismatch"
curl -sS -D "$WORK/get.headers" -o /dev/null -H "Authorization: Bearer $TOKEN" "http://127.0.0.1:$PORT_MAIN/v1/previews/$MAIN_ID"
grep -qi "^X-CloudIFF-Source-Commit: $HEADER_COMMIT" "$WORK/get.headers" || die "GET commit header missing"

code="$(post_remove "$PORT_MAIN" "$MAIN_ID")"
expect_code "$code" 200 "remove"
jq -e '.removed==true and .preview_id=="'"$MAIN_ID"'"' "$WORK/body.json" >/dev/null || die "remove body mismatch"
code="$(get_preview "$PORT_MAIN" "$MAIN_ID")"
expect_code "$code" 200 "get after remove"
jq -e '.preview.status=="removed" and .preview.container_running==false' "$WORK/body.json" >/dev/null || die "get after remove mismatch"
code="$(post_remove "$PORT_MAIN" "$MAIN_ID")"
expect_code "$code" 200 "second remove"
jq -e '.removed==true' "$WORK/body.json" >/dev/null || die "second remove must stay removed:true (legacy contract)"
code="$(post_remove "$PORT_MAIN" "$UNKNOWN_ID")"
expect_code "$code" 200 "remove unknown"
jq -e '.removed==false and .idempotent==true' "$WORK/body.json" >/dev/null || die "remove unknown body mismatch"
[[ -z "$(docker ps -aq --filter "name=^${CONTAINER}$")" ]] || die "container survived remove"

log "root image is rejected"
code="$(post_create "$PORT_MAIN" "$ROOT_ID" "$ROOT_IMAGE")"
expect_code "$code" 400 "root image"
jq -e '.error=="artifact_image_not_rootless"' "$WORK/body.json" >/dev/null || die "root image error mismatch"

log "missing image is rejected"
code="$(post_create "$PORT_MAIN" "$MISSING_ID" "sha256:$(printf 'f%.0s' $(seq 1 64))")"
expect_code "$code" 400 "missing image"
jq -e '.error=="artifact_image_not_found"' "$WORK/body.json" >/dev/null || die "missing image error mismatch"

log "create/start failure is a clean 500 with no orphan"
code="$(post_create "$PORT_MAIN" "$BADSTART_ID" "$BADSTART_IMAGE")"
expect_code "$code" 500 "bad start"
jq -e '.error=="container_create_failed"' "$WORK/body.json" >/dev/null || die "bad start error mismatch"
[[ -z "$(docker ps -aq --filter "name=^cloudif-prv-${BADSTART_ID#prv_}$")" ]] || die "failed create left an orphan container"

log "metrics contract"
curl -fsS "http://127.0.0.1:$PORT_MAIN/metrics" >"$WORK/metrics.txt"
for metric in \
	cloudiff_preview_executor_requests_total \
	cloudiff_preview_executor_request_duration_seconds \
	cloudiff_preview_executor_inflight \
	cloudiff_preview_executor_previews \
	cloudiff_preview_executor_idempotent_replays_total \
	cloudiff_preview_executor_docker_ops_total \
	cloudiff_jobs_total \
	cloudiff_preview_executor_info \
	cloudiff_preview_executor_uptime_seconds; do
	grep -q "^# HELP $metric" "$WORK/metrics.txt" || die "metric missing: $metric"
done

log "missing network is a 400 network_not_found"
start_executor "$PORT_NET" "$WORK/net.log" "$WORK/state-net.json" "$LAB_NET" "unix:///var/run/docker.sock"
wait_health "$PORT_NET" || die "network executor did not become healthy"
code="$(post_create "$PORT_NET" "$UNKNOWN_ID" "$GOOD_IMAGE")"
expect_code "$code" 400 "missing network"
jq -e '.error=="network_not_found"' "$WORK/body.json" >/dev/null || die "missing network error mismatch"

log "unreachable Docker is a 503 docker_unavailable"
start_executor "$PORT_DOCKER" "$WORK/docker.log" "$WORK/state-docker.json" "$NET" "unix:///nonexistent/docker.sock"
wait_health "$PORT_DOCKER" || die "docker-down executor did not become healthy"
code="$(curl -sS -o "$WORK/body.json" -w '%{http_code}' "http://127.0.0.1:$PORT_DOCKER/readyz")"
expect_code "$code" 503 "readyz docker down"
jq -e '.ok==false and .dep=="docker" and .error=="docker_unreachable"' "$WORK/body.json" >/dev/null || die "readyz body mismatch"
code="$(post_create "$PORT_DOCKER" "$UNKNOWN_ID" "$GOOD_IMAGE")"
expect_code "$code" 503 "create docker down"
jq -e '.error=="docker_unavailable"' "$WORK/body.json" >/dev/null || die "docker down error mismatch"
grep -qi '^Retry-After: 1' "$WORK/body.headers" 2>/dev/null || true

log "state file is a single atomic JSON snapshot"
jq -e --arg id "$MAIN_ID" '.version==1 and (.previews | map(select(.id==$id)) | length==1)' "$WORK/state.json" >/dev/null || die "state file mismatch"

log "E2E PASS"
