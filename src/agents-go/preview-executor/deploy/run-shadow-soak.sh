#!/usr/bin/env bash
# Host-only 24 h shadow soak. Run this on the Forja host, not on a workstation.
# It refuses to start without both tokens and a real rootless artifact image.
#
# Environment (no secret on the command line):
#   SHADOW_LEGACY_URL       default http://10.62.91.2:18215
#   SHADOW_CANDIDATE_URL    default http://10.62.91.2:18231
#   CLOUDIFF_SHADOW_LEGACY_TOKEN / CLOUDIFF_SHADOW_CANDIDATE_TOKEN
#   IMAGE / DIGEST / COMMIT / PROJECT
#   SHADOW_LEDGER           default /var/lib/cloudif/preview-executor/shadow.jsonl
#   SHADOW_INTERVAL         default 5m
#   SHADOW_DURATION         default 24h
set -euo pipefail

BIN="${BIN:-/opt/cloudiff/preview-executor/current/bin/preview-executor}"
SHADOW_LEGACY_URL="${SHADOW_LEGACY_URL:-http://10.62.91.2:18215}"
SHADOW_CANDIDATE_URL="${SHADOW_CANDIDATE_URL:-http://10.62.91.2:18231}"
SHADOW_LEDGER="${SHADOW_LEDGER:-/var/lib/cloudif/preview-executor/shadow.jsonl}"
SHADOW_INTERVAL="${SHADOW_INTERVAL:-5m}"
SHADOW_DURATION="${SHADOW_DURATION:-24h}"
PROJECT="${PROJECT:-atalhos-cloudif-iff1860746}"
NETWORK="${NETWORK:-cloudif-publications}"
DOCKER="${DOCKER:-unix:///var/run/docker.sock}"

die() { printf '[shadow-soak] ERROR: %s\n' "$*" >&2; exit 1; }
[[ -x "$BIN" ]] || die "binary not executable: $BIN"
[[ -n "${CLOUDIFF_SHADOW_LEGACY_TOKEN:-}" ]] || die "CLOUDIFF_SHADOW_LEGACY_TOKEN is empty"
[[ -n "${CLOUDIFF_SHADOW_CANDIDATE_TOKEN:-}" ]] || die "CLOUDIFF_SHADOW_CANDIDATE_TOKEN is empty"
[[ -n "${IMAGE:-}" && "$IMAGE" == sha256:* ]] || die "IMAGE must be the rootless artifact image id (sha256:...)"
[[ "${DIGEST:-}" =~ ^[0-9a-f]{64}$ ]] || die "DIGEST must be 64 lowercase hex chars"
[[ "${COMMIT:-}" =~ ^[a-f0-9]{40,64}$ ]] || die "COMMIT must be 40-64 lowercase hex chars"
docker network inspect "$NETWORK" >/dev/null 2>&1 || die "network missing: $NETWORK"
docker image inspect -f '{{.Config.User}}' "$IMAGE" >/dev/null 2>&1 || die "image missing: $IMAGE"
user="$(docker image inspect -f '{{.Config.User}}' "$IMAGE")"
first="${user%%:*}"
first="${first//[[:space:]]/}"
[[ -n "$first" && "$first" != "root" && "$first" != "0" ]] || die "image is not rootless: User=$user"

install -d -m 0750 "$(dirname "$SHADOW_LEDGER")"
printf '[shadow-soak] starting 24h parity: legacy=%s candidate=%s ledger=%s\n' \
	"$SHADOW_LEGACY_URL" "$SHADOW_CANDIDATE_URL" "$SHADOW_LEDGER"
exec "$BIN" shadow \
	-legacy "$SHADOW_LEGACY_URL" -candidate "$SHADOW_CANDIDATE_URL" \
	-project "$PROJECT" -image "$IMAGE" -digest "$DIGEST" -commit "$COMMIT" \
	-interval "$SHADOW_INTERVAL" -duration "$SHADOW_DURATION" \
	-ledger "$SHADOW_LEDGER" -docker "$DOCKER" -network "$NETWORK"
