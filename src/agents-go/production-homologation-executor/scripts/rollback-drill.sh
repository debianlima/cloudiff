#!/bin/sh
# Rollback drill: proves that two deploys and a rollback move the alias and the
# release log correctly on the target instance.
#
# This MUTATES the release log (adds two releases and rolls the pointer back),
# so it is a windowed operation: run it in a quiet window with approval, or
# against a lab/shadow instance. The production address is refused unless
# --allow-production is given, exactly once per cutover. On production the
# --image must equal the current release image unless --allow-image-change is
# given, so a drill never swaps the served artifact.
#
#   scripts/rollback-drill.sh --base-url http://10.62.91.2:18217 \
#       --image sha256:<64 hex> [--token "$TK"] [--allow-production]
#
# Against the shadow instance use --network cloudif-publications-shadow and
# --alias cloudif-prod-homologation-shadow. --token defaults to $TOKEN or
# $CLOUDIF_PRODUCTION_HOMOLOGATION_TOKEN.
#
# Exit 0 only when every assertion passes.
set -u
BASE=
IMAGE=
TOKEN=${TOKEN:-${CLOUDIF_PRODUCTION_HOMOLOGATION_TOKEN:-}}
SLUG=atalhos-cloudif-iff1860746
ALLOW=0
ALLOW_IMAGE_CHANGE=0
NETWORK=cloudif-publications
ALIAS=cloudif-prod-homologation
SKIP_DOCKER=0

while [ $# -gt 0 ]; do
  case "$1" in
    --base-url) BASE=$2; shift 2 ;;
    --image) IMAGE=$2; shift 2 ;;
    --token) TOKEN=$2; shift 2 ;;
    --slug) SLUG=$2; shift 2 ;;
    --network) NETWORK=$2; shift 2 ;;
    --alias) ALIAS=$2; shift 2 ;;
    --allow-production) ALLOW=1; shift ;;
    --allow-image-change) ALLOW_IMAGE_CHANGE=1; shift ;;
    --skip-docker-check) SKIP_DOCKER=1; shift ;;
    -h|--help) sed -n '2,21p' "$0"; exit 0 ;;
    *) echo "unknown option $1" >&2; exit 2 ;;
  esac
done
[ -n "$BASE" ] && [ -n "$IMAGE" ] && [ -n "$TOKEN" ] || { echo "--base-url, --image and --token are required" >&2; exit 2; }
printf '%s' "$IMAGE" | grep -Eq '^sha256:[0-9a-f]{64}$' || { echo "--image must be sha256:<64 lowercase hex>" >&2; exit 2; }
for c in awk curl grep mktemp od python3 sed tr; do
  command -v "$c" >/dev/null 2>&1 || { echo "missing required command: $c" >&2; exit 2; }
done

HOST=$(printf '%s' "$BASE" | sed -e 's#^[A-Za-z][A-Za-z0-9+.-]*://##' -e 's#[:/].*##')
IS_PROD=0
[ "$HOST" = "10.62.91.2" ] && IS_PROD=1
if [ "$IS_PROD" -eq 1 ] && [ "$ALLOW" -ne 1 ]; then
  echo "refusing to mutate the production instance ($BASE) without --allow-production" >&2
  exit 3
fi

FAILS=0
ok()   { printf 'PASS  %s\n' "$*"; }
fail() { printf 'FAIL  %s\n' "$*"; FAILS=$((FAILS+1)); }
jget() { python3 -c 'import json,sys;d=json.load(open(sys.argv[1]));print(eval("d"+sys.argv[2],{"__builtins__":{}},{"d":d,"len":len}))' "$1" "$2" 2>/dev/null; }
newid() { printf '%s_%s' "$1" "$(od -An -N12 -tx1 /dev/urandom | tr -d ' \n')"; }
call() { # method path json outfile
  method=$1; path=$2; body=$3; out=$4
  if [ -n "$body" ]; then
    curl -sS -m 300 -o "$out" -w '%{http_code}' -X "$method" -H "Authorization: Bearer $TOKEN" --data-binary "$body" "$BASE$path"
  else
    curl -sS -m 30 -o "$out" -w '%{http_code}' -H "Authorization: Bearer $TOKEN" "$BASE$path"
  fi
}
aliases_of() {
  docker inspect -f '{{json .NetworkSettings.Networks}}' "$1" 2>/dev/null \
    | python3 -c 'import json,sys; d=json.load(sys.stdin); n=d.get(sys.argv[1]) or {}; print(" ".join(n.get("Aliases") or []))' "$NETWORK" 2>/dev/null
}
has_alias() {
  al=$(aliases_of "$1")
  case " $al " in *" $ALIAS "*) return 0 ;; *) return 1 ;; esac
}
container_count() {
  docker ps -a --filter name=cloudif-prod-h- --format '{{.Names}}' 2>/dev/null | wc -l | tr -d ' '
}

if [ "$SKIP_DOCKER" -ne 1 ]; then
  command -v docker >/dev/null 2>&1 || { echo "docker CLI not found (use --skip-docker-check only off-host)" >&2; exit 2; }
  docker network inspect "$NETWORK" >/dev/null 2>&1 || { echo "docker network $NETWORK not found" >&2; exit 2; }
fi

TMP=$(mktemp -d); trap 'rm -rf "$TMP"' EXIT
echo "rollback drill against $BASE (slug $SLUG network $NETWORK alias $ALIAS)"

code=$(call GET /health '' "$TMP/health.json")
[ "$code" = "200" ] && ok "GET /health -> 200" || fail "GET /health -> $code"
code=$(call GET /v1/status '' "$TMP/before.json")
BEFORE_CUR=
if [ "$code" = "200" ]; then
  BEFORE_CUR=$(jget "$TMP/before.json" "['current']['id'] if d['current'] else None")
  ok "GET /v1/status -> 200 (current=$BEFORE_CUR)"
else
  fail "GET /v1/status -> $code"
fi

if [ "$IS_PROD" -eq 1 ]; then
  before_img=$(jget "$TMP/before.json" "['current']['image_id'] if d['current'] else None")
  if [ "$before_img" != "$IMAGE" ] && [ "$ALLOW_IMAGE_CHANGE" -ne 1 ]; then
    echo "refusing: --image $IMAGE differs from the production current image ($before_img); pass the current image_id or --allow-image-change" >&2
    exit 3
  fi
fi

if [ "$SKIP_DOCKER" -ne 1 ]; then
  owners=""
  for name in $(docker network inspect "$NETWORK" --format '{{range .Containers}}{{.Name}} {{end}}' 2>/dev/null); do
    if has_alias "$name"; then owners="$owners $name"; fi
  done
  [ -n "$owners" ] && ok "alias $ALIAS currently owned by:$owners" || fail "alias $ALIAS is not attached before the drill"
fi

A=$(newid exe); B=$(newid exe); RB=$(newid rbk)
code=$(call POST /v1/deploy "{\"project_slug\":\"$SLUG\",\"artifact_image_id\":\"$IMAGE\",\"execution_id\":\"$A\"}" "$TMP/d1.json")
R1=$(jget "$TMP/d1.json" "['release_id']")
C1=$(jget "$TMP/d1.json" "['container_name']")
[ "$code" = "200" ] && ok "deploy A -> 200 release_id=$R1 container=$C1" || fail "deploy A -> $code $(sed -n '1p' "$TMP/d1.json" | cut -c1-160)"

code=$(call POST /v1/deploy "{\"project_slug\":\"$SLUG\",\"artifact_image_id\":\"$IMAGE\",\"execution_id\":\"$B\"}" "$TMP/d2.json")
R2=$(jget "$TMP/d2.json" "['release_id']")
C2=$(jget "$TMP/d2.json" "['container_name']")
PREV=$(jget "$TMP/d2.json" "['previous_release_id']")
READY=$(jget "$TMP/d2.json" "['rollback_ready']")
[ "$code" = "200" ] && ok "deploy B -> 200 release_id=$R2 container=$C2" || fail "deploy B -> $code $(sed -n '1p' "$TMP/d2.json" | cut -c1-160)"
[ "$PREV" = "$R1" ] && ok "deploy B points previous_release_id at A ($R1)" || fail "previous_release_id=$PREV, want $R1"
[ "$READY" = "True" ] && ok "deploy B reports rollback_ready=true" || fail "rollback_ready=$READY"

if [ "$SKIP_DOCKER" -ne 1 ] && [ -n "$C1" ] && [ -n "$C2" ]; then
  has_alias "$C2" && ok "alias $ALIAS is on B ($C2)" || fail "alias $ALIAS is not on B ($C2)"
  has_alias "$C1" && fail "alias $ALIAS still on A ($C1) after deploy B" || ok "A ($C1) has no alias while standby"
fi

code=$(call POST /v1/rollback "{\"project_slug\":\"$SLUG\",\"execution_id\":\"$RB\"}" "$TMP/rb.json")
FROM=$(jget "$TMP/rb.json" "['from_release_id']")
TO=$(jget "$TMP/rb.json" "['to_release_id']")
STS=$(jget "$TMP/rb.json" "['status']")
[ "$code" = "200" ] && ok "rollback -> 200" || fail "rollback -> $code $(sed -n '1p' "$TMP/rb.json" | cut -c1-160)"
[ "$FROM" = "$R2" ] && [ "$TO" = "$R1" ] && ok "rollback moved $FROM -> $TO" || fail "rollback moved $FROM -> $TO, want $R2 -> $R1"
[ "$STS" = "rolled_back" ] && ok "rollback status=rolled_back" || fail "rollback status=$STS"

code=$(call GET /v1/status '' "$TMP/after.json")
CUR=$(jget "$TMP/after.json" "['current']['id'] if d['current'] else None")
[ "$CUR" = "$R1" ] && ok "status current=$CUR (back on A)" || fail "status current=$CUR, want $R1"
old=$(jget "$TMP/after.json" "['history'][0]['status']")
[ "$old" = "rolled_back" ] && ok "history newest entry is rolled_back (release $R2)" || fail "history newest status=$old"

if [ "$SKIP_DOCKER" -ne 1 ] && [ -n "$C1" ] && [ -n "$C2" ]; then
  has_alias "$C1" && ok "alias $ALIAS returned to A ($C1)" || fail "alias $ALIAS did not return to A ($C1)"
  has_alias "$C2" && fail "alias $ALIAS stayed on B ($C2)" || ok "B ($C2) has no alias after rollback"
  running=$(docker inspect -f '{{.State.Running}}' "$C1" 2>/dev/null || echo false)
  [ "$running" = "true" ] && ok "A ($C1) is running" || fail "A ($C1) is not running"
fi

# Idempotent replay of A after the rollback must not create a container.
if [ "$SKIP_DOCKER" -ne 1 ]; then before_n=$(container_count); else before_n=; fi
code=$(call POST /v1/deploy "{\"project_slug\":\"$SLUG\",\"artifact_image_id\":\"$IMAGE\",\"execution_id\":\"$A\"}" "$TMP/replay.json")
RID=$(jget "$TMP/replay.json" "['id']")
IDEM=$(jget "$TMP/replay.json" "['idempotent']")
[ "$code" = "200" ] && ok "replay A -> 200" || fail "replay A -> $code"
[ "$RID" = "$R1" ] && ok "replay A returns release $R1" || fail "replay id=$RID, want $R1"
[ "$IDEM" = "True" ] && ok "replay A reports idempotent=true" || fail "replay idempotent=$IDEM"
if [ "$SKIP_DOCKER" -ne 1 ]; then
  after_n=$(container_count)
  [ "$before_n" = "$after_n" ] && ok "replay created no container ($before_n)" || fail "replay changed container count $before_n -> $after_n"
fi

echo
if [ "$FAILS" -eq 0 ]; then
  echo "drill: PASS (releases $R1 and $R2 stay in the log; pointer on $R1; before was $BEFORE_CUR)"
  exit 0
fi
echo "drill: $FAILS FAIL(s)"; exit 1
