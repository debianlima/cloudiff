#!/bin/sh
# Real-Docker equivalence harness (lab only).
#
# Runs the Python executor and the Go executor one after the other against the
# same Docker daemon, the same network and the same rootless artifact, replays
# the frozen scenario on both and diffs status/headers/body step by step.
#
# It never touches production: it creates its own network/volume/containers on
# the local daemon and removes them afterwards. The Python side is used
# unmodified; it binds 10.62.91.2:18217 inside a container that owns that IP on
# a dedicated /24, so no host or service of value is addressed.
#
# Usage:
#   scripts/lab-real-docker.sh --legacy /path/to/cloudif-production-homologation-executor.py
#
# Options:
#   --work DIR        artifact directory (default ./.lab)
#   --network NAME    network name (default cloudif-publications)
#   --subnet CIDR     subnet (default 10.62.91.0/24, the production /24 shape)
#   --keep            leave the containers/volume/network in place for inspection
#
# Requirements: docker (Linux engine), go, python3.
set -eu

LEGACY=
WORK=$(pwd)/.lab
NETWORK=cloudif-publications
SUBNET=10.62.91.0/24
KEEP=0
while [ $# -gt 0 ]; do
  case "$1" in
    --legacy) LEGACY=$2; shift 2 ;;
    --work) WORK=$2; shift 2 ;;
    --network) NETWORK=$2; shift 2 ;;
    --subnet) SUBNET=$2; shift 2 ;;
    --keep) KEEP=1; shift ;;
    -h|--help) sed -n '2,25p' "$0"; exit 0 ;;
    *) echo "unknown option $1" >&2; exit 2 ;;
  esac
done
[ -n "$LEGACY" ] || { echo "--legacy is required" >&2; exit 2; }
[ -f "$LEGACY" ] || { echo "legacy executor not found: $LEGACY" >&2; exit 2; }

REPO=$(CDPATH= cd -- "$(dirname -- "$0")/.." && pwd)
# MSYS/Git Bash returns /c/Users/... which native docker.exe cannot read; use
# the Windows form when the shell can produce it.
if (pwd -W >/dev/null 2>&1); then
  REPO=$(cd "$REPO" && pwd -W)
fi
mkdir -p "$WORK"
if (pwd -W >/dev/null 2>&1); then
  WORK=$(cd "$WORK" && pwd -W)
fi
CTX=$WORK/ctx
OUT=$WORK/out
C=phe-lab-$$
VOL=phe-lab-state-$$
CREATED_NET=0

log() { printf '\n== %s\n' "$*"; }
die() { echo "error: $*" >&2; exit 1; }

cleanup() {
  if [ "$KEEP" -eq 1 ]; then
    echo "keeping container $C, volume $VOL and captures under $OUT"
    return
  fi
  docker rm -f "$C" >/dev/null 2>&1 || true
  for c in $(docker ps -aq --filter name=cloudif-prod-h- 2>/dev/null); do docker rm -f "$c" >/dev/null 2>&1 || true; done
  docker volume rm "$VOL" >/dev/null 2>&1 || true
  [ "$CREATED_NET" -eq 1 ] && docker network rm "$NETWORK" >/dev/null 2>&1 || true
}
trap cleanup EXIT INT TERM

command -v docker >/dev/null || die "docker not found"
command -v go >/dev/null || die "go not found"
command -v python3 >/dev/null || die "python3 not found (needed for diff.py)"
docker info >/dev/null 2>&1 || die "docker daemon not reachable"
[ "$(docker info --format '{{.OSType}}')" = "linux" ] || die "this harness needs the Linux engine (Linux containers)"

log "1/7 building artifacts in $CTX"
rm -rf "$CTX"; mkdir -p "$CTX/health" "$CTX/bin" "$CTX/legacy"
cp "$REPO/scripts/lab/healthserver/main.go" "$CTX/health/main.go"
cp "$REPO/scripts/lab/Dockerfile.health" "$REPO/scripts/lab/Dockerfile.health-root" "$CTX/health/"
cp "$REPO/scripts/lab/Dockerfile.toolbox" "$CTX/"
cp "$LEGACY" "$CTX/legacy/cloudif-production-homologation-executor.py"
(cd "$CTX/health" && go mod init labhealth >/dev/null 2>&1 && CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build -trimpath -ldflags '-s -w' -o phe-health .)
(cd "$REPO" && CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build -trimpath -ldflags '-s -w' -o "$CTX/bin/phe" ./cmd/production-homologation-executor)
docker build -q -t phe-lab-health:rootless -f "$CTX/health/Dockerfile.health" "$CTX/health" >/dev/null
docker build -q -t phe-lab-health:root -f "$CTX/health/Dockerfile.health-root" "$CTX/health" >/dev/null
docker build -q -t phe-lab-toolbox:local -f "$CTX/Dockerfile.toolbox" "$CTX" >/dev/null

log "2/7 network $NETWORK ($SUBNET) and state volume"
if docker network inspect "$NETWORK" >/dev/null 2>&1; then
  echo "reusing existing network $NETWORK (not removed afterwards)"
  docker network inspect "$NETWORK" --format '{{range .IPAM.Config}}{{.Subnet}}{{end}}' | grep -qx "$SUBNET" \
    || die "network $NETWORK exists with a different subnet; the executors bind 10.62.91.2 and need $SUBNET"
else
  docker network create --subnet "$SUBNET" --gateway "${SUBNET%.*}.1" "$NETWORK" >/dev/null
  CREATED_NET=1
fi
docker volume create "$VOL" >/dev/null

log "3/7 starting toolbox container $C on 10.62.91.2"
docker run -d --name "$C" --network "$NETWORK" --ip 10.62.91.2 \
  -v /var/run/docker.sock:/var/run/docker.sock \
  -v "$VOL":/var/lib/cloudif/production-homologation \
  phe-lab-toolbox:local >/dev/null
docker exec "$C" mkdir -p /lab
docker cp "$REPO/scripts/scenario.sh" "$C:/lab/scenario.sh"
docker exec "$C" sh -c 'docker version --format "docker {{.Server.Version}} inside the lab"'

wait_ready() {
  i=0
  while [ $i -lt 40 ]; do
    if docker exec "$C" curl -sS -f -m 2 -o /dev/null http://10.62.91.2:18217/health 2>/dev/null; then return 0; fi
    i=$((i+1)); sleep 1
  done
  return 1
}
stop_service() {
  pid=$(docker exec "$C" sh -c 'cat /tmp/phe.pid 2>/dev/null' 2>/dev/null || true)
  [ -n "$pid" ] && docker exec "$C" kill -TERM "$pid" >/dev/null 2>&1 || true
  i=0
  while [ $i -lt 40 ]; do
    docker exec "$C" curl -sS -m 1 -o /dev/null http://10.62.91.2:18217/health 2>/dev/null || return 0
    i=$((i+1)); sleep 1
  done
  return 0
}
reset_state() {
  docker exec "$C" sh -c 'rm -rf /var/lib/cloudif/production-homologation/* /lab/out-*'
  for c in $(docker ps -aq --filter name=cloudif-prod-h- 2>/dev/null); do docker rm -f "$c" >/dev/null 2>&1 || true; done
}

run_round() { # kind extra-env
  kind=$1; shift
  reset_state
  if [ "$kind" = "python" ]; then
    docker exec -d -e CLOUDIF_PRODUCTION_HOMOLOGATION_TOKEN=labtoken "$C" \
      sh -c 'echo $$ > /tmp/phe.pid; exec python3 /opt/legacy/executor.py >/tmp/phe.log 2>&1'
  else
    docker exec -d -e CLOUDIF_PRODUCTION_HOMOLOGATION_TOKEN=labtoken "$C" \
      sh -c 'echo $$ > /tmp/phe.pid; exec env CLOUDIF_HOMOLOGATION_STATE_PATH=/var/lib/cloudif/production-homologation/state.json /usr/local/bin/phe serve >/tmp/phe.log 2>&1'
  fi
  wait_ready || { docker exec "$C" cat /tmp/phe.log; die "$kind executor did not become ready"; }
  echo "--- $kind"
  docker exec -e TOKEN=labtoken "$C" sh /lab/scenario.sh "/lab/out-$kind" http://10.62.91.2:18217 "$IMG" "$ROOT_IMG"
  docker cp "$C:/lab/out-$kind" "$OUT/$kind" >/dev/null
  if [ "$kind" = "python" ]; then
    docker exec "$C" sqlite3 /var/lib/cloudif/production-homologation/state.sqlite3 "PRAGMA wal_checkpoint(TRUNCATE);" >/dev/null
    docker cp "$C:/var/lib/cloudif/production-homologation/state.sqlite3" "$OUT/legacy-state.sqlite3" >/dev/null
  fi
  stop_service
}

log "4/7 running the Python executor"
IMG=$(docker image inspect phe-lab-health:rootless --format '{{.Id}}')
ROOT_IMG=$(docker image inspect phe-lab-health:root --format '{{.Id}}')
mkdir -p "$OUT"
run_round python

log "5/7 importing the Python-produced state.sqlite3 with the Go binary"
docker cp "$OUT/legacy-state.sqlite3" "$C:/tmp/legacy.sqlite3"
docker exec "$C" /usr/local/bin/phe import-state --from /tmp/legacy.sqlite3 --to /tmp/imported.json --force
docker cp "$C:/tmp/imported.json" "$OUT/imported-state.json" >/dev/null
python3 - "$OUT" <<'PY'
import json, pathlib, sys
out = pathlib.Path(sys.argv[1])
imp = json.load(open(out / "imported-state.json"))
py = json.load(open(out / "python" / "status_after_rollback.body"))
cur = py["current"]
mine = next(r for r in imp["releases"] if r["id"] == cur["id"])
ok = imp["current_release_id"] == cur["id"] and mine["execution_id"] == cur["execution_id"] \
    and mine["health_sha256"] == cur["health_sha256"] and mine["created_at"] == cur["created_at"] \
    and json.loads(cur["result_json"]) == mine["result"]
print(f"import check: current={imp['current_release_id']} python_current={cur['id']} rows={len(imp['releases'])} -> {'OK' if ok else 'MISMATCH'}")
PY

log "6/7 running the Go executor with the same scenario"
run_round go

log "7/7 diffing"
set +e
python3 "$REPO/scripts/diff.py" "$OUT/python" "$OUT/go" > "$OUT/diff-report.txt" 2>&1
status=$?
set -e
cat "$OUT/diff-report.txt"
echo
echo "captures: $OUT (python/ go/ diff-report.txt)"
echo "expected non-identical steps: deploy_null, deploy_array, deploy_numeric_image,"
echo "deploy_oversized, status_query, put_health (CONTRACT.md §9)."
exit "$status"
