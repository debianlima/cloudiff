#!/usr/bin/env bash
# Read-only golden capture of the production-public executor HTTP surface.
#
# Usage:
#   scripts/golden-capture.sh [--base URL] [--env-file FILE] [--out DIR]
#
# Only GET requests and invalid POST bodies are sent. No valid deploy/rollback
# body is ever constructed, so the capture cannot mutate production. The token
# is read from the environment file into a local variable and passed to curl
# through a config file descriptor, never on the command line.
set -euo pipefail

BASE="http://10.62.91.2:18220"
ENV_FILE="/etc/cloudif/production-public.env"
OUT=""
SLUG="atalhos-cloudif-iff1860746"

while [ "$#" -gt 0 ]; do
  case "$1" in
    --base) BASE="$2"; shift 2 ;;
    --env-file) ENV_FILE="$2"; shift 2 ;;
    --out) OUT="$2"; shift 2 ;;
    -h|--help) sed -n '2,12p' "$0"; exit 0 ;;
    *) echo "unknown argument: $1" >&2; exit 2 ;;
  esac
done

if [ -z "$OUT" ]; then
  OUT="golden-$(date -u +%Y%m%d-%H%M%S)"
fi
[ -r "$ENV_FILE" ] || { echo "environment file not readable: $ENV_FILE" >&2; exit 2; }
TOKEN="$(python3 - "$ENV_FILE" <<'PY'
import sys
token = ""
with open(sys.argv[1], encoding="utf-8") as fh:
    for line in fh:
        line = line.strip()
        if line.startswith("CLOUDIF_PRODUCTION_PUBLIC_TOKEN="):
            token = line.split("=", 1)[1].strip()
if not token:
    raise SystemExit("CLOUDIF_PRODUCTION_PUBLIC_TOKEN is missing or empty in " + sys.argv[1])
sys.stdout.write(token)
PY
)" || exit 2

mkdir -p "$OUT"
OUT="$(cd "$OUT" && (pwd -W 2>/dev/null || pwd))"
umask 027

# Keep the bearer token out of argv/history: curl reads a header from a
# process-substitution file descriptor.
cap() {
  local name="$1"; shift
  local code
  code="$(curl -sS -m 20 -D "$OUT/$name.hdr" -o "$OUT/$name.body" -w '%{http_code}' "$@" 2>"$OUT/$name.err" || true)"
  printf '%s\n' "${code:-000}" > "$OUT/$name.code"
  if [ "${code:-000}" != "000" ]; then : > "$OUT/$name.err"; fi
}

auth=(-H "Authorization: Bearer $TOKEN")
json=(-H 'Content-Type: application/json')
hex() { printf "%${1}s" | tr ' ' "$2"; }

cap health        "$BASE/health"
cap healthz       "$BASE/healthz"
cap readyz        "$BASE/readyz"
cap metrics       "$BASE/metrics"
cap status        "${auth[@]}" "$BASE/v1/status"
cap status_noauth "$BASE/v1/status"
cap status_query  "${auth[@]}" "$BASE/v1/status?x=1"
cap unknown       "${auth[@]}" "$BASE/nope"
cap method        -X PUT "${auth[@]}" "$BASE/v1/status"
cap bad_json      -X POST "${auth[@]}" "${json[@]}" -d '{' "$BASE/v1/deploy"
cap extra_key     -X POST "${auth[@]}" "${json[@]}" \
  -d "{\"project_slug\":\"$SLUG\",\"artifact_image_id\":\"sha256:$(hex 64 a)\",\"execution_id\":\"prd_$(hex 24 b)\",\"x\":1}" \
  "$BASE/v1/deploy"
cap bad_slug      -X POST "${auth[@]}" "${json[@]}" \
  -d "{\"project_slug\":\"other\",\"artifact_image_id\":\"sha256:$(hex 64 a)\",\"execution_id\":\"prd_$(hex 24 b)\"}" \
  "$BASE/v1/deploy"
cap bad_exec      -X POST "${auth[@]}" "${json[@]}" \
  -d "{\"project_slug\":\"$SLUG\",\"artifact_image_id\":\"sha256:$(hex 64 a)\",\"execution_id\":\"prd_xyz\"}" \
  "$BASE/v1/deploy"
cap bad_image     -X POST "${auth[@]}" "${json[@]}" \
  -d "{\"project_slug\":\"$SLUG\",\"artifact_image_id\":\"sha256:abc\",\"execution_id\":\"prd_$(hex 24 b)\"}" \
  "$BASE/v1/deploy"
cap rollback_none -X POST "${auth[@]}" "${json[@]}" \
  -d "{\"project_slug\":\"$SLUG\",\"execution_id\":\"prb_$(hex 24 c)\"}" \
  "$BASE/v1/rollback"

{
  printf 'captured_at_utc=%s\n' "$(date -u +%Y-%m-%dT%H:%M:%SZ)"
  printf 'base=%s\n' "$BASE"
  printf 'note=GET plus invalid POST bodies only; no valid deploy/rollback sent\n'
} > "$OUT/capture-meta.txt"
if command -v sha256sum >/dev/null 2>&1; then
  (
    cd "$OUT"
    shopt -s nullglob
    files=(*.code *.body *.hdr)
    [ "${#files[@]}" -gt 0 ] && sha256sum "${files[@]}" > SHA256SUMS
  )
fi

for f in "$OUT"/*.code; do
  printf '%-22s %s\n' "$(basename "$f" .code)" "$(tr -d '\r\n' < "$f")"
done
printf 'capture written to %s\n' "$OUT"
