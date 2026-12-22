#!/usr/bin/env bash
# Build static Linux/amd64 artifacts for the edge host.
set -euo pipefail
cd "$(dirname "$0")/.."
OUT="${1:-dist}"
mkdir -p "$OUT"
VERSION_SUFFIX="${VERSION:-1.0.0}"

CGO_ENABLED=0 GOOS=linux GOARCH=amd64 GOAMD64=v1 \
  go build -trimpath -ldflags "-s -w -buildid=" -o "$OUT/cloudif-remote-gateway-sync" .

CGO_ENABLED=0 GOOS=linux GOARCH=amd64 GOAMD64=v1 \
  go test -c -trimpath -ldflags "-s -w" -o "$OUT/remote-gateway-sync.test" .

sha256sum "$OUT/cloudif-remote-gateway-sync" "$OUT/remote-gateway-sync.test" > "$OUT/SHA256SUMS"
file "$OUT/cloudif-remote-gateway-sync" || true
ls -la "$OUT"
