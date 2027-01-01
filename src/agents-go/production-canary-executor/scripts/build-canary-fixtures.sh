#!/usr/bin/env bash
# build-canary-fixtures.sh — build the two rootless fixture images used by the
# Linux/Docker gates.
#
# With Go installed, the script builds the tiny fixture server for linux/amd64:
#   scripts/build-canary-fixtures.sh --out /tmp/canary-fixtures
#
# With prebuilt Linux binaries (e.g. cross-compiled on a workstation):
#   scripts/build-canary-fixtures.sh --binary-v1 /tmp/v1/canary-server \
#       --binary-v2 /tmp/v2/canary-server
#
# Each image is `scratch` + USER 65532:65532 and serves a different body, which
# is what lets the gate prove the alias move and the content-distinctness rule.
set -euo pipefail
REPO=$(cd "$(dirname "$0")/.." && pwd)
OUT="${TMPDIR:-/tmp}/canary-fixtures"
BIN_V1=""
BIN_V2=""

usage() { sed -n '2,20p' "$0" | sed 's/^# \{0,1\}//'; exit 2; }
while [ $# -gt 0 ]; do
  case "$1" in
    --out) OUT="$2"; shift 2;;
    --binary-v1) BIN_V1="$2"; shift 2;;
    --binary-v2) BIN_V2="$2"; shift 2;;
    -h|--help) usage;;
    *) echo "unknown option $1" >&2; exit 2;;
  esac
done

mkdir -p "$OUT/ctx-v1" "$OUT/ctx-v2"
if [ -z "$BIN_V1" ] || [ -z "$BIN_V2" ]; then
  command -v go >/dev/null || { echo "go not found: pass --binary-v1/--binary-v2" >&2; exit 2; }
  ( cd "$REPO" && CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build -trimpath -ldflags '-s -w -X main.body=canary-fixture-v1' -o "$OUT/ctx-v1/canary-server" ./deploy/testdata/canary )
  ( cd "$REPO" && CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build -trimpath -ldflags '-s -w -X main.body=canary-fixture-v2' -o "$OUT/ctx-v2/canary-server" ./deploy/testdata/canary )
else
  cp "$BIN_V1" "$OUT/ctx-v1/canary-server"
  cp "$BIN_V2" "$OUT/ctx-v2/canary-server"
fi
for v in v1 v2; do
  cp "$REPO/deploy/testdata/Dockerfile.canary" "$OUT/ctx-$v/Dockerfile"
  docker build -q -t "cloudiff-canary-fixture:$v" "$OUT/ctx-$v" >/dev/null
done
V1=$(docker image inspect cloudiff-canary-fixture:v1 --format '{{.Id}}')
V2=$(docker image inspect cloudiff-canary-fixture:v2 --format '{{.Id}}')
printf 'image_v1=%s\nimage_v2=%s\n' "$V1" "$V2"
