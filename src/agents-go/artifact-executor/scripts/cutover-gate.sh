#!/usr/bin/env bash
# Read-only pre-cutover gate for artifact-executor (Go).
#
# Run on the forja host (root) before the cutover window:
#
#   sudo EXPECTED_SHA256=<sha256 from VALIDATION.md> scripts/cutover-gate.sh
#
# It never prints secret values (only variable names), never starts/stops a
# unit and never writes to the artifact/state roots. Exit code 0 means every
# mandatory gate passed; 1 means NO-GO. Optional checks are reported separately.
#
# Overrides exist for lab validation: ENV_FILE, BIN, STATE_ROOT, ARTIFACT_ROOT,
# CATALOG, SCANNER_ENV, TRIVY_CACHE, FORJA_URL, PORT, SLUG,
# MAX_DB_AGE_DAYS, REQUIRE_FORJA, EXPECTED_SHA256.
set -uo pipefail

ENV_FILE=${ENV_FILE:-/etc/cloudif/artifact-executor-go.env}
BIN=${BIN:-/opt/cloudiff/artifact-executor/artifact-executor}
STATE_ROOT=${STATE_ROOT:-/var/lib/cloudif/artifact-executor}
ARTIFACT_ROOT=${ARTIFACT_ROOT:-/srv/cloudif/artifacts}
CATALOG=${CATALOG:-/etc/cloudif/toolchain-catalog-v2.json}
SCANNER_ENV=${SCANNER_ENV:-/srv/cloudif/scanners/images.env}
TRIVY_CACHE=${TRIVY_CACHE:-/srv/cloudif/scanners/trivy-cache}
FORJA_URL=${FORJA_URL:-http://127.0.0.1:18095}
PORT=${PORT:-18216}
SLUG=${SLUG:-validacao-botao-cloudif-iff1860746}
MAX_DB_AGE_DAYS=${MAX_DB_AGE_DAYS:-45}
REQUIRE_FORJA=${REQUIRE_FORJA:-1}
EXPECTED_SHA256=${EXPECTED_SHA256:-}
SCANNER_PIN_RE='^[^@[:space:]]+@sha256:[a-f0-9]{64}$'

PASS=0
FAIL=0
WARN=0

ok()   { PASS=$((PASS + 1)); printf 'PASS  %s\n' "$*"; }
bad()  { FAIL=$((FAIL + 1)); printf 'FAIL  %s\n' "$*"; }
warn() { WARN=$((WARN + 1)); printf 'WARN  %s\n' "$*"; }

env_value() {
  local key="$1" file="$2" value
  value=$(grep -E "^${key}=" "$file" | head -1 | cut -d= -f2-)
  value=${value%\"}
  value=${value#\"}
  printf "%s" "$value"
}

require_cmd() {
  if command -v "$1" >/dev/null 2>&1; then
    ok "command $1 present"
  else
    bad "command $1 missing"
  fi
}

echo "== artifact-executor cutover gate =="
date -Is
echo "bin=$BIN env=$ENV_FILE state=$STATE_ROOT artifacts=$ARTIFACT_ROOT port=$PORT"

echo
echo "-- host tooling --"
for cmd in docker curl python3 sha256sum systemctl ss; do require_cmd "$cmd"; done

echo
echo "-- binary --"
if [[ -x "$BIN" ]]; then
  ok "binary is executable: $BIN"
else
  bad "binary missing or not executable: $BIN"
fi
if [[ -n "$EXPECTED_SHA256" && -x "$BIN" ]]; then
  if [[ ! "$EXPECTED_SHA256" =~ ^[a-f0-9]{64}$ ]]; then
    bad "EXPECTED_SHA256 is not a 64-hex sha256 digest"
  else
    actual=$(sha256sum "$BIN" | cut -d' ' -f1)
    if [[ "$actual" == "$EXPECTED_SHA256" ]]; then
      ok "binary sha256 matches VALIDATION.md ($actual)"
    else
      bad "binary sha256 $actual != expected $EXPECTED_SHA256"
    fi
  fi
elif [[ -z "$EXPECTED_SHA256" ]]; then
  bad "EXPECTED_SHA256 not set; refusing to validate an unidentified binary"
fi

echo
echo "-- docker engine --"
if docker info >/dev/null 2>&1; then
  ok "docker daemon reachable: $(docker version --format '{{.Server.Version}}' 2>/dev/null)"
else
  bad "docker daemon unreachable"
fi

echo
echo "-- environment file (names only, values never printed) --"
if [[ -r "$ENV_FILE" ]]; then
  mode=$(stat -c '%a' "$ENV_FILE")
  owner=$(stat -c '%U:%G' "$ENV_FILE")
  if [[ "$mode" == "600" ]]; then ok "env file mode 600"; else bad "env file mode $mode (expected 600)"; fi
  if [[ "$owner" == "root:root" ]]; then ok "env file owner root:root"; else bad "env file owner $owner (expected root:root)"; fi
  for key in CLOUDIF_ARTIFACT_EXECUTOR_TOKEN FORJA_AGENT_TOKEN SYFT_IMAGE TRIVY_IMAGE \
             CLOUDIF_ARTIFACT_SIGNING_KEY CLOUDIF_ARTIFACT_SIGNING_PUBLIC_KEY CLOUDIF_TOOLCHAIN_CATALOG; do
    value=$(env_value "$key" "$ENV_FILE")
    if [[ -n "$value" ]]; then
      ok "env $key set"
    else
      bad "env $key missing or empty"
    fi
  done
  for key in CLOUDIF_ARTIFACT_SIGNING_KEY CLOUDIF_ARTIFACT_SIGNING_PUBLIC_KEY; do
    path=$(env_value "$key" "$ENV_FILE")
    if [[ -f "$path" && -r "$path" && -s "$path" ]]; then
      ok "env $key points to a readable non-empty file"
    else
      bad "env $key file missing, unreadable or empty: $path"
    fi
  done
  for key in SYFT_IMAGE TRIVY_IMAGE; do
    value=$(env_value "$key" "$ENV_FILE")
    if [[ "$value" =~ $SCANNER_PIN_RE ]]; then
      ok "$key pinned by digest"
    else
      bad "$key is not pinned by @sha256:<64 hex>"
    fi
  done
else
  bad "env file not readable: $ENV_FILE"
fi

echo
echo "-- scanner cache --"
syft_effective=""
trivy_effective=""
if [[ -r "$ENV_FILE" ]]; then
  syft_effective=$(env_value SYFT_IMAGE "$ENV_FILE")
  trivy_effective=$(env_value TRIVY_IMAGE "$ENV_FILE")
fi
if [[ -r "$TRIVY_CACHE/db/trivy.db" ]]; then
  age_days=$(( ( $(date +%s) - $(stat -c '%Y' "$TRIVY_CACHE/db/trivy.db") ) / 86400 ))
  if (( age_days <= MAX_DB_AGE_DAYS )); then
    ok "Trivy DB age ${age_days}d <= ${MAX_DB_AGE_DAYS}d"
  else
    bad "Trivy DB age ${age_days}d > ${MAX_DB_AGE_DAYS}d; refresh the cache before the window"
  fi
else
  bad "Trivy DB missing under $TRIVY_CACHE/db"
fi
if [[ -r "$SCANNER_ENV" ]]; then
  ok "scanner env file readable: $SCANNER_ENV"
  scan_syft=$(env_value SYFT_IMAGE "$SCANNER_ENV")
  scan_trivy=$(env_value TRIVY_IMAGE "$SCANNER_ENV")
  [[ -n "$scan_syft" ]] && syft_effective="$scan_syft"
  [[ -n "$scan_trivy" ]] && trivy_effective="$scan_trivy"
else
  warn "scanner env file not readable: $SCANNER_ENV (executor falls back to the process env)"
fi
for spec in "SYFT_IMAGE=$syft_effective" "TRIVY_IMAGE=$trivy_effective"; do
  name=${spec%%=*}; image=${spec#*=}
  if [[ -z "$image" ]]; then
    bad "$name missing; cannot verify local scanner image"
  elif [[ ! "$image" =~ $SCANNER_PIN_RE ]]; then
    bad "$name is not pinned by @sha256:<64 hex>"
  elif docker image inspect "$image" >/dev/null 2>&1; then
    ok "$name present locally"
  else
    bad "$name not present locally: $image (docker pull before the window)"
  fi
done

echo
echo "-- catalog and base identity --"
if [[ -r "$CATALOG" ]]; then
  base=$(python3 - "$CATALOG" <<'PY'
import json, sys
catalog = json.load(open(sys.argv[1]))
entry = catalog["baseImages"]["static"]["versions"]["default"]
print(entry["image"])
print(entry["imageId"])
PY
)
  base_image=$(printf '%s\n' "$base" | sed -n '1p')
  base_id=$(printf '%s\n' "$base" | sed -n '2p')
  if [[ "$base_image" =~ $SCANNER_PIN_RE ]]; then
    ok "catalog base image is pinned by digest"
  else
    bad "catalog base image is not pinned by @sha256:<64 hex>"
  fi
  if [[ "$base_id" =~ ^sha256:[a-f0-9]{64}$ ]]; then
    ok "catalog base imageId has sha256 shape"
  else
    bad "catalog base imageId is not sha256:<64 hex>: $base_id"
  fi
  if docker image inspect "$base_image" >/dev/null 2>&1; then
    ok "base image present locally: $base_image"
  else
    bad "base image not present locally: $base_image (docker pull it before the window)"
  fi
  actual_id=$(docker image inspect "$base_image" --format '{{.Id}}' 2>/dev/null || true)
  if [[ -n "$actual_id" && "$actual_id" == "$base_id" ]]; then
    ok "base imageId matches catalog ($base_id)"
  else
    bad "base imageId ${actual_id:-none} != catalog $base_id"
  fi
else
  bad "catalog not readable: $CATALOG"
fi

echo
echo "-- state and artifact roots --"
for dir in "$STATE_ROOT" "$ARTIFACT_ROOT"; do
  if [[ -d "$dir" && -w "$dir" ]]; then
    ok "writable $dir"
  else
    bad "missing or not writable: $dir"
  fi
done
if [[ -d "$STATE_ROOT/results" ]]; then
  count=$(find "$STATE_ROOT/results" -maxdepth 1 -name '*.json' -type f | wc -l)
  warn "state already has $count evidence files; state-migrate import must be planned"
fi

echo
echo "-- port and legacy unit (report only) --"
if ss -ltn "( sport = :$PORT )" 2>/dev/null | grep -q LISTEN; then
  owner=$(ss -ltnp "( sport = :$PORT )" 2>/dev/null | sed -n '2p')
  legacy_pid=$(systemctl show -p MainPID --value cloudif-artifact-executor.service 2>/dev/null || true)
  if systemctl is-active --quiet cloudif-artifact-executor.service 2>/dev/null && [[ -n "$legacy_pid" && "$legacy_pid" != "0" && "$owner" == *"pid=$legacy_pid,"* ]]; then
    warn "port $PORT is owned by the legacy Python unit (expected until the window): $owner"
  else
    bad "port $PORT is occupied by a non-Python process: $owner"
  fi
else
  ok "port $PORT is free"
fi
if systemctl is-active --quiet cloudif-artifact-executor.service 2>/dev/null; then
  warn "Python unit cloudif-artifact-executor.service is active (expected until the window)"
else
  ok "Python unit is not active"
fi
if systemctl is-enabled --quiet cloudif-artifact-executor-go.service 2>/dev/null; then
  warn "Go unit is already enabled"
else
  ok "Go unit is not enabled yet"
fi

echo
echo "-- Forja archive endpoint --"
if [[ "$REQUIRE_FORJA" == "1" ]]; then
  forja_token=${FORJA_AGENT_TOKEN:-}
  if [[ -z "$forja_token" && -r "$ENV_FILE" ]]; then
    forja_token=$(grep -E '^FORJA_AGENT_TOKEN=' "$ENV_FILE" | head -1 | cut -d= -f2-)
  fi
  if [[ -z "$forja_token" ]]; then
    bad "FORJA_AGENT_TOKEN not available to probe /project/archive"
  else
    curl_cfg=$(printf "header = \"Authorization: Bearer %s\"\n" "$forja_token")
    code=$(printf "%s\n" "$curl_cfg" | curl -sS -K - -o /dev/null -w "%{http_code}" --max-time 15 \
      "$FORJA_URL/project/archive?project_slug=$SLUG&ref=main" || true)
    case "$code" in
      200) ok "Forja /project/archive answered 200" ;;
      404) bad "Forja /project/archive answered 404 for $SLUG (project/ref missing)" ;;
      401|403) bad "Forja /project/archive rejected the token ($code)" ;;
      *) bad "Forja /project/archive answered $code" ;;
    esac
  fi
else
  warn "FORJA check skipped (REQUIRE_FORJA=0)"
fi

echo
echo "== summary: PASS=$PASS WARN=$WARN FAIL=$FAIL =="
if (( FAIL > 0 )); then
  echo "NO-GO: fix every FAIL before the cutover window"
  exit 1
fi
echo "GO for the soak/cutover window (review WARN items)"
