#!/usr/bin/env bash
# Build the sealed target as a small static linux/amd64 binary.
set -euo pipefail
cd "$(dirname "$0")"

VERSION="${VERSION:-0.1.0}"
OUT="dist/cloudif-production-sealed-target-linux-amd64"

mkdir -p dist
CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build \
  -trimpath \
  -tags netgo,osusergo \
  -ldflags "-s -w -buildid= -X cloudiff.local/agents/production-sealed-target/internal/sealed.Version=${VERSION}" \
  -o "$OUT" \
  ./cmd/cloudif-production-sealed-target

ls -l "$OUT"
sha256sum "$OUT"
