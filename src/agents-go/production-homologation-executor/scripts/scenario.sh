#!/bin/sh
# Frozen-surface scenario runner. Executes every documented step against one
# executor and records status/headers/body per step so two runs can be diffed.
#
#   scenario.sh OUTDIR BASEURL IMAGE_ID [ROOT_IMAGE_ID]
#
# Env: TOKEN (default labtoken). Runs inside the lab toolbox container (it calls
# `docker` to inspect side effects) or on any host with docker + curl.
set -u
OUT=$1
BASE=$2
IMG=$3
ROOT_IMG=${4:-}
TOKEN=${TOKEN:-labtoken}
mkdir -p "$OUT"
TMP=$(mktemp -d)
trap 'rm -rf "$TMP"' EXIT

req() {
  name=$1; method=$2; path=$3; body=${4:-}
  : > "$TMP/body"
  [ -n "$body" ] && printf '%s' "$body" > "$TMP/body"
  if [ "$method" = "GET" ]; then
    code=$(curl -sS -m 120 -o "$OUT/$name.body" -D "$OUT/$name.hdr" -w '%{http_code}' \
      -H "Authorization: Bearer $TOKEN" "$BASE$path")
  else
    code=$(curl -sS -m 180 -o "$OUT/$name.body" -D "$OUT/$name.hdr" -w '%{http_code}' \
      -X "$method" -H "Authorization: Bearer $TOKEN" --data-binary @"$TMP/body" "$BASE$path")
  fi
  printf '%s\n' "$code" > "$OUT/$name.code"
  printf '%-28s %s %s\n' "$name" "$code" "$(head -c 110 "$OUT/$name.body" | tr -d '\n')"
}

noauth() { # name path
  name=$1; path=$2
  code=$(curl -sS -m 30 -o "$OUT/$name.body" -D "$OUT/$name.hdr" -w '%{http_code}' "$BASE$path")
  printf '%s\n' "$code" > "$OUT/$name.code"
  printf '%-28s %s %s\n' "$name" "$code" "$(head -c 110 "$OUT/$name.body" | tr -d '\n')"
}

ZERO=$(printf '0%.0s' $(seq 1 64))
E1=exe_111111111111111111111111
E2=exe_222222222222222222222222
R1=rbk_111111111111111111111111
SLUG=atalhos-cloudif-iff1860746

D1="{\"project_slug\":\"$SLUG\",\"artifact_image_id\":\"$IMG\",\"execution_id\":\"$E1\"}"
D2="{\"project_slug\":\"$SLUG\",\"artifact_image_id\":\"$IMG\",\"execution_id\":\"$E2\"}"

noauth health /health
noauth status_noauth /v1/status
noauth unknown_get_noauth /nope
req status_empty GET /v1/status
req unknown_get_auth GET /nope
req status_query GET "/v1/status?probe=1"
req deploy_invalid_json POST /v1/deploy '{"project_slug":'
req deploy_empty_body POST /v1/deploy ''
req deploy_null POST /v1/deploy 'null'
req deploy_array POST /v1/deploy '["project_slug","artifact_image_id","execution_id"]'
req deploy_wrong_slug POST /v1/deploy "{\"project_slug\":\"other\",\"artifact_image_id\":\"sha256:$ZERO\",\"execution_id\":\"$E1\"}"
req deploy_bad_exec POST /v1/deploy "{\"project_slug\":\"$SLUG\",\"artifact_image_id\":\"sha256:$ZERO\",\"execution_id\":\"exe_zzz\"}"
req deploy_numeric_exec POST /v1/deploy "{\"project_slug\":\"$SLUG\",\"artifact_image_id\":\"sha256:$ZERO\",\"execution_id\":123}"
req deploy_bad_image POST /v1/deploy "{\"project_slug\":\"$SLUG\",\"artifact_image_id\":\"sha256:xyz\",\"execution_id\":\"$E1\"}"
req deploy_numeric_image POST /v1/deploy "{\"project_slug\":\"$SLUG\",\"artifact_image_id\":4242,\"execution_id\":\"$E1\"}"
req deploy_image_missing POST /v1/deploy "{\"project_slug\":\"$SLUG\",\"artifact_image_id\":\"sha256:$(printf 'a%.0s' $(seq 1 64))\",\"execution_id\":\"$E1\"}"
req deploy_extra_key POST /v1/deploy "{\"project_slug\":\"$SLUG\",\"artifact_image_id\":\"$IMG\",\"execution_id\":\"$E1\",\"dry_run\":true}"
if [ -n "$ROOT_IMG" ]; then
  req deploy_root_image POST /v1/deploy "{\"project_slug\":\"$SLUG\",\"artifact_image_id\":\"$ROOT_IMG\",\"execution_id\":\"exe_333333333333333333333333\"}"
fi

req deploy_1 POST /v1/deploy "$D1"
docker ps --filter name=cloudif-prod-h- --format '{{.Names}} {{.Status}}' > "$OUT/docker_ps_after_deploy1.txt" 2>&1
docker inspect cloudif-prod-h-111111111111 > "$OUT/docker_inspect_deploy1.json" 2>&1
req deploy_1_replay POST /v1/deploy "$D1"
req deploy_2 POST /v1/deploy "$D2"
req status_two_releases GET /v1/status
req rollback_bad_id POST /v1/rollback "{\"project_slug\":\"$SLUG\",\"execution_id\":\"rbk_zzz\"}"
req rollback_wrong_slug POST /v1/rollback "{\"project_slug\":\"other\",\"execution_id\":\"$R1\"}"

docker stop cloudif-prod-h-111111111111 >/dev/null 2>&1
req rollback_prev_stopped POST /v1/rollback "{\"project_slug\":\"$SLUG\",\"execution_id\":\"$R1\"}"
docker start cloudif-prod-h-111111111111 >/dev/null 2>&1
sleep 2
req rollback_ok POST /v1/rollback "{\"project_slug\":\"$SLUG\",\"execution_id\":\"$R1\"}"
docker inspect cloudif-prod-h-111111111111 > "$OUT/docker_inspect_after_rollback.json" 2>&1
req status_after_rollback GET /v1/status
req rollback_twice POST /v1/rollback "{\"project_slug\":\"$SLUG\",\"execution_id\":\"$R1\"}"

# 70 KiB body: Python reads it unbounded, Go caps at 64 KiB.
BIG=$TMP/big
i=0
while [ $i -lt 600 ]; do printf '%0120d' 0 >> "$BIG"; i=$((i+1)); done
req_body=$(cat "$BIG")
req deploy_oversized POST /v1/deploy "$req_body"
req put_health PUT /health ''
req post_unknown POST /nope '{"x":1}'
req post_unknown_badjson POST /nope '{"x":'

echo "scenario complete: $OUT"
