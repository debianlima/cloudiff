#!/usr/bin/env bash
# Cutover gate harness for the production-public-executor Go service.
#
# Runs on a throwaway Linux host (WSL Ubuntu-24.04 with systemd + Docker). It
# installs the real systemd unit, a lab-only Docker network that uses the same
# 172.23.0.0/16 subnet and the same alias name, and exercises the contract
# against a real daemon: SQLite import, deploy, replay, mismatch revert,
# rollback, kill -9 convergence, readiness staleness, p99 and the rollback
# export back to SQLite.
#
# Nothing here touches forja: the unit name, env file, containers and network
# are lab-scoped and removed by `down`.
set -euo pipefail

MODULE="${MODULE:-/mnt/c/Users/aluno/pgh-work/cloudiff-go/agents/production-public-executor}"
LAB="$MODULE/lab"
BIN="$LAB/bin"
EVID="${EVID:-$LAB/evidence}"
NET="${NET:-cloudif-publications}"
ALIAS="${ALIAS:-cloudif-production-active}"
SVC=cloudif-production-public-executor.service
UNIT=/etc/systemd/system/$SVC
LIB=/usr/local/lib/cloudif/production-public-executor
STATEDIR=/var/lib/cloudif/production-public
ENVFILE=/etc/cloudif/production-public-lab.env
TOKENFILE=/etc/cloudif/production-public-lab.token
BASE=http://127.0.0.1:18220
GW=http://127.0.0.1:18150
SLUG=atalhos-cloudif-iff1860746

mkdir -p "$EVID"
LOG="$EVID/run-$(date +%Y%m%d-%H%M%S).log"
exec > >(tee -a "$LOG") 2>&1

section() { printf '\n\n=== %s (%s) ===\n' "$1" "$(date -u +%H:%M:%SZ)"; }
pass() { printf 'PASS  %s\n' "$*"; }
fail() { printf 'FAIL  %s\n' "$*" >&2; exit 1; }
expect_eq() { [ "$1" = "$2" ] || fail "$3: got '$1' want '$2'"; pass "$3=$1"; }
need_root() { [ "$(id -u)" = 0 ] || fail "run as root inside the lab host"; }

TOKEN="$(cat "$TOKENFILE" 2>/dev/null || true)"
auth() { printf 'Authorization: Bearer %s' "${TOKEN:-lab-token-missing}"; }
jqr() { jq -r "$1"; }

# start_deploy <image-tag> <execution-id> -> response body on stdout
start_deploy() {
  local img id
  img="$(docker image inspect -f '{{.Id}}' "$1")"
  id="$2"
  curl -sS -m 180 -X POST -H "$(auth)" -H 'Content-Type: application/json' \
    -d "{\"project_slug\":\"$SLUG\",\"artifact_image_id\":\"$img\",\"execution_id\":\"$id\"}" \
    "$BASE/v1/deploy"
}

wait_ready() {
  local deadline=$((SECONDS + ${1:-60}))
  while [ $SECONDS -lt $deadline ]; do
    if [ "$(curl -sS -o /dev/null -w '%{http_code}' -m 3 "$BASE/readyz" || true)" = 200 ]; then return 0; fi
    sleep 1
  done
  return 1
}

alias_holder() {
  docker ps --filter "network=$NET" --format '{{.Names}}' | while read -r n; do
    if docker inspect "$n" --format '{{json .NetworkSettings.Networks}}' \
      | jq -e --arg net "$NET" --arg a "$ALIAS" '.[$net].Aliases | index($a)' >/dev/null; then
      echo "$n"
    fi
  done
}

wait_alias() { # wait_alias <container> <seconds>
  local want=$1 deadline=$((SECONDS + ${2:-60}))
  while [ $SECONDS -lt $deadline ]; do
    [ "$(alias_holder)" = "$want" ] && return 0
    sleep 0.2
  done
  return 1
}

sqlite_run() { docker run --rm -i -v "$STATEDIR:/data" cloudif-lab-sqlite:latest "$@"; }

# ---------------------------------------------------------------------------
phase_setup() {
  need_root
  section "S1 preflight"
  docker version --format 'server={{.Server.Version}}' || fail "docker unavailable"
  systemctl is-system-running || true
  go_bin="$(file -b "$BIN/production-public-executor" 2>/dev/null || true)"
  case "$go_bin" in
    *ELF*64-bit*) pass "service binary: $go_bin" ;;
    *) fail "missing static linux binary in $BIN (build it first, see lab/README.md)" ;;
  esac

  section "S2 lab image build"
  for tag in v1 v2 v3; do
    if docker image inspect "cloudif-lab-web:$tag" >/dev/null 2>&1; then
      pass "image cloudif-lab-web:$tag present"
      continue
    fi
    docker build -q -f "$LAB/docker/web.Dockerfile" \
      --build-arg BODY="lab-body-$tag" \
      -t "cloudif-lab-web:$tag" "$LAB" >/dev/null
    pass "image cloudif-lab-web:$tag built"
  done
  if ! docker image inspect cloudif-lab-gateway:latest >/dev/null 2>&1; then
    docker build -q -f "$LAB/docker/gateway.Dockerfile" -t cloudif-lab-gateway:latest "$LAB" >/dev/null
  fi
  pass "image cloudif-lab-gateway:latest present"
  if ! docker image inspect cloudif-lab-sqlite:latest >/dev/null 2>&1; then
    printf 'FROM alpine:3.20\nRUN apk add --no-cache sqlite\nENTRYPOINT ["sqlite3"]\n' \
      | docker build -q -t cloudif-lab-sqlite:latest - >/dev/null
  fi
  pass "image cloudif-lab-sqlite:latest present"
  for tag in v1 v2 v3; do
    docker image inspect -f "{{.Id}} {{index .Config.Env 0}} {{.Config.User}}" "cloudif-lab-web:$tag"
  done

  section "S3 service user, network, gateway"
  install -d -o root -g root -m 0755 "$LIB"
  install -o root -g root -m 0755 "$BIN/production-public-executor" "$LIB/production-public-executor"
  install -o root -g root -m 0755 "$BIN/state-migrate" "$LIB/state-migrate"
  pass "installed binaries in $LIB"
  if ! id cloudif-prod-public >/dev/null 2>&1; then
    useradd --system --user-group --home /nonexistent --shell /usr/sbin/nologin cloudif-prod-public
    pass "created system user cloudif-prod-public"
  fi
  usermod -aG docker cloudif-prod-public
  pass "cloudif-prod-public groups: $(id -nG cloudif-prod-public)"

  if ! docker network inspect "$NET" >/dev/null 2>&1; then
    docker network create --subnet 172.23.0.0/16 "$NET" >/dev/null
    pass "created network $NET 172.23.0.0/16"
  fi
  docker network inspect "$NET" --format '{{range .IPAM.Config}}{{.Subnet}}{{end}}'

  docker rm -f cloudif-lab-gateway >/dev/null 2>&1 || true
  docker run -d --name cloudif-lab-gateway --network "$NET" --network-alias lab-gateway \
    -p 127.0.0.1:18150:18150 cloudif-lab-gateway:latest >/dev/null
  for _ in $(seq 1 30); do
    curl -sS -m 2 "$GW/__lab/status" >/dev/null 2>&1 && break
    sleep 0.5
  done
  curl -sS "$GW/__lab/status"; echo

  section "S4 pre-cutover container + legacy SQLite ledger"
  systemctl stop "$SVC" 2>/dev/null || true
  docker ps -aq --filter "name=cloudif-prod-public-" | xargs -r docker rm -f >/dev/null 2>&1 || true
  docker rm -f cloudif-prod-public-legacy000003 >/dev/null 2>&1 || true
  docker run -d --name cloudif-prod-public-legacy000003 --network "$NET" \
    --network-alias "$ALIAS" cloudif-lab-web:v1 >/dev/null
  pass "legacy alias holder: $(alias_holder)"

  install -d -o cloudif-prod-public -g cloudif-prod-public -m 0750 "$STATEDIR"
  docker rm -f cloudif-lab-sqlite-bootstrap >/dev/null 2>&1 || true
  sqlite_run /data/state.sqlite3 <<'SQL'
PRAGMA journal_mode=WAL;
CREATE TABLE IF NOT EXISTS releases(
  id INTEGER PRIMARY KEY AUTOINCREMENT,
  execution_id TEXT UNIQUE,
  image_id TEXT,
  container_name TEXT,
  status TEXT,
  created_at INTEGER,
  previous_release_id INTEGER,
  body_sha256 TEXT,
  result_json TEXT
);
CREATE TABLE IF NOT EXISTS state(key TEXT PRIMARY KEY, value TEXT);
DELETE FROM releases; DELETE FROM state; DELETE FROM sqlite_sequence;
INSERT INTO releases VALUES(1,'prd_111111111111111111111111','sha256:1111111111111111111111111111111111111111111111111111111111111111','cloudif-prod-public-legacy000001','rolled_back',1700000001,NULL,'legacy1','{"ok":true,"status":"active"}');
INSERT INTO releases VALUES(2,'prd_222222222222222222222222','sha256:2222222222222222222222222222222222222222222222222222222222222222','cloudif-prod-public-legacy000002','standby',1700000002,1,'legacy2','{"ok":true,"status":"active"}');
INSERT INTO releases VALUES(3,'prd_333333333333333333333333','sha256:1111111111111111111111111111111111111111111111111111111111111111','cloudif-prod-public-legacy000003','active',1700000003,2,'legacy3','{"ok":true,"status":"active"}');
INSERT INTO state VALUES('current_release_id','3');
SQL
  pass "legacy SQLite schema created"
  sqlite_run /data/state.sqlite3 "select id,status,container_name from releases order by id"

  section "S5 SQLite -> JSON migration (dry-run, import, refusal)"
  rm -f "$STATEDIR/state.json"
  sqlite_run -json /data/state.sqlite3 \
    'select id,execution_id,image_id,container_name,status,created_at,previous_release_id,body_sha256,result_json from releases order by id' \
    > /root/production-public-releases.json
  sqlite_run -json /data/state.sqlite3 'select key,value from state' \
    > /root/production-public-state.json
  pass "exported $(jq length /root/production-public-releases.json) releases"

  "$LIB/state-migrate" -releases /root/production-public-releases.json \
    -state /root/production-public-state.json -dir "$STATEDIR" -dry-run
  [ ! -f "$STATEDIR/state.json" ] || fail "dry-run wrote state.json"
  pass "dry-run left state.json absent"

  "$LIB/state-migrate" -releases /root/production-public-releases.json \
    -state /root/production-public-state.json -dir "$STATEDIR"
  chown cloudif-prod-public:cloudif-prod-public "$STATEDIR/state.json"
  chmod 0600 "$STATEDIR/state.json"
  jq '{releases: (.releases|length), next_release_id, current_release_id}' "$STATEDIR/state.json"

  if "$LIB/state-migrate" -releases /root/production-public-releases.json \
      -state /root/production-public-state.json -dir "$STATEDIR" 2>/root/second-import.err; then
    fail "second import was not refused"
  fi
  pass "second import refused: $(cat /root/second-import.err)"

  section "S6 install unit, token, env"
  install -o root -g root -m 0644 "$LAB/unit/cloudif-production-public-executor.lab.service" "$UNIT"
  install -d -o root -g root -m 0755 /etc/cloudif
  head -c 24 /dev/urandom | od -An -tx1 | tr -d ' \n' > "$TOKENFILE"
  chmod 0600 "$TOKENFILE"
  TOKEN="$(cat "$TOKENFILE")"
  # Lab-only env file: never the production one. Rewritten on every setup so a
  # stale token from an earlier run cannot break the harness.
  cat > "$ENVFILE" <<EOF
CLOUDIF_PRODUCTION_PUBLIC_TOKEN=$TOKEN
CLOUDIF_PRODUCTION_PUBLIC_LISTEN=127.0.0.1:18220
CLOUDIF_PRODUCTION_PUBLIC_EXTERNAL_URL=http://127.0.0.1:18150/production/$SLUG/
CLOUDIF_LOG_LEVEL=info
EOF
  chmod 0600 "$ENVFILE"
  pass "env file written with $(grep -c . "$ENVFILE") keys"
  systemctl daemon-reload
  systemctl enable "$SVC" >/dev/null
  pass "unit enabled"
  systemctl start "$SVC"
  wait_ready 60 || { journalctl -u "$SVC" -n 50 --no-pager; fail "service not ready after import"; }
  pass "service ready after import (no deploy)"
}

# ---------------------------------------------------------------------------
phase_scenarios() {
  need_root
  section "M2 imported ledger served unchanged"
  expect_eq "$(curl -sS "$BASE/health")" '{"ok":true,"service":"production-public-executor"}' "health"
  expect_eq "$(curl -sS "$BASE/healthz")" '{"ok":true,"service":"production-public-executor"}' "healthz"
  expect_eq "$(curl -sS -o /dev/null -w '%{http_code}' "$BASE/readyz")" 200 "readyz"
  expect_eq "$(curl -sS -o /dev/null -w '%{http_code}' "$BASE/v1/status")" 401 "status_without_token"
  expect_eq "$(curl -sS -o /dev/null -w '%{http_code}' -H "$(auth)" "$BASE/v1/status?x=1")" 404 "query_string_is_404"
  status="$(curl -sS -H "$(auth)" "$BASE/v1/status")"
  expect_eq "$(jq -r '.current.id' <<<"$status")" 3 "current_id"
  expect_eq "$(jq -r '.current.status' <<<"$status")" active "current_status"
  expect_eq "$(jq -r '.history|length' <<<"$status")" 3 "history_len"
  expect_eq "$(jq -r '.current.result_json' <<<"$status")" '{"ok":true,"status":"active"}' "result_json_preserved"
  expect_eq "$(jq -r '.public_traffic' <<<"$status")" true "public_traffic"
  expect_eq "$(jq -r '.secrets_exposed' <<<"$status")" false "secrets_exposed"
  expect_eq "$(alias_holder)" cloudif-prod-public-legacy000003 "alias_after_import"
  journalctl -u "$SVC" --no-pager -n 5 | grep -E 'startup reconcile|state loaded' || true

  section "M3 deploy a new release (real docker create/connect/alias)"
  body="$(start_deploy cloudif-lab-web:v2 prd_bbbbbbbbbbbbbbbbbbbbbbbb)"
  echo "$body" | jq -c .
  expect_eq "$(jq -r '.ok' <<<"$body")" true "deploy_ok"
  expect_eq "$(jq -r '.status' <<<"$body")" active "deploy_status"
  expect_eq "$(jq -r '.release_id' <<<"$body")" 4 "release_id"
  expect_eq "$(jq -r '.previous_release_id' <<<"$body")" 3 "previous_release_id"
  expect_eq "$(jq -r '.container_name' <<<"$body")" cloudif-prod-public-bbbbbbbbbbbb "container_name"
  expect_eq "$(jq -r '.atomic_switch' <<<"$body")" true "atomic_switch"
  expect_eq "$(jq -r '.public_traffic' <<<"$body")" true "public_traffic"
  expect_eq "$(jq -r '.rollback_ready' <<<"$body")" true "rollback_ready"
  expect_eq "$(jq -r '.internal_health.status' <<<"$body")" 200 "internal_status"
  expect_eq "$(jq -r '.external_health.status' <<<"$body")" 200 "external_status"
  expect_eq "$(jq -r '.internal_health.sha256' <<<"$body")" "$(jq -r '.external_health.sha256' <<<"$body")" "digest_equality"
  expect_eq "$(alias_holder)" cloudif-prod-public-bbbbbbbbbbbb "alias_after_deploy"
  expect_eq "$(docker inspect cloudif-prod-public-legacy000003 --format "{{.State.Running}} {{json (index .NetworkSettings.Networks \"$NET\").Aliases}}")" 'true []' "previous_drained"
  expect_eq "$(docker inspect cloudif-prod-public-bbbbbbbbbbbb --format '{{.Config.User}} {{json .HostConfig.CapDrop}} {{.HostConfig.ReadonlyRootfs}} {{.HostConfig.Memory}}')" '65532:65532 ["ALL"] true 201326592' "hardening_applied"
  status="$(curl -sS -H "$(auth)" "$BASE/v1/status")"
  expect_eq "$(jq -r '.current.id' <<<"$status")" 4 "status_current_after_deploy"
  expect_eq "$(jq -r '.history[1].status' <<<"$status")" standby "previous_becomes_standby"
  jq '{current_release_id, next_release_id, releases: (.releases|length)}' "$STATEDIR/state.json"

  section "M4 idempotent replay"
  before="$(docker ps -a --format '{{.Names}}' | grep -c cloudif-prod-public- || true)"
  body="$(start_deploy cloudif-lab-web:v2 prd_bbbbbbbbbbbbbbbbbbbbbbbb)"
  echo "$body" | jq -c .
  expect_eq "$(jq -r '.idempotent' <<<"$body")" true "replay_idempotent"
  expect_eq "$(jq -r 'has("release_id")' <<<"$body")" false "replay_has_no_release_id"
  after="$(docker ps -a --format '{{.Names}}' | grep -c cloudif-prod-public- || true)"
  expect_eq "$after" "$before" "replay_created_no_container"

  section "M5 external digest mismatch reverts"
  curl -sS "$GW/__lab/mode?m=stale" >/dev/null
  code="$(curl -sS -o /root/m5.json -w '%{http_code}' -m 180 -X POST -H "$(auth)" \
    -H 'Content-Type: application/json' \
    -d "{\"project_slug\":\"$SLUG\",\"artifact_image_id\":\"$(docker image inspect -f '{{.Id}}' cloudif-lab-web:v3)\",\"execution_id\":\"prd_cccccccccccccccccccccccc\"}" \
    "$BASE/v1/deploy")"
  expect_eq "$code" 502 "mismatch_status"
  expect_eq "$(jq -r '.error' /root/m5.json)" RuntimeError "mismatch_error"
  expect_eq "$(jq -r '.secrets_exposed' /root/m5.json)" false "mismatch_secrets"
  expect_eq "$(alias_holder)" cloudif-prod-public-bbbbbbbbbbbb "alias_restored_after_mismatch"
  expect_eq "$(docker ps -a --format '{{.Names}}' | grep -c cccccccccccc || true)" 0 "candidate_removed"
  status="$(curl -sS -H "$(auth)" "$BASE/v1/status")"
  expect_eq "$(jq -r '.current.id' <<<"$status")" 4 "no_release_recorded"
  expect_eq "$(jq -r '.next_release_id' "$STATEDIR/state.json")" 5 "failed_deploy_consumed_no_id"
  curl -sS "$GW/__lab/mode?m=normal" >/dev/null

  section "M6 rollback to the imported release"
  body="$(curl -sS -m 180 -X POST -H "$(auth)" -H 'Content-Type: application/json' \
    -d "{\"project_slug\":\"$SLUG\",\"execution_id\":\"prb_dddddddddddddddddddddddd\"}" "$BASE/v1/rollback")"
  echo "$body" | jq -c .
  expect_eq "$(jq -r '.status' <<<"$body")" rolled_back "rollback_status"
  expect_eq "$(jq -r '.from_release_id' <<<"$body")" 4 "rollback_from"
  expect_eq "$(jq -r '.to_release_id' <<<"$body")" 3 "rollback_to"
  expect_eq "$(alias_holder)" cloudif-prod-public-legacy000003 "alias_after_rollback"
  status="$(curl -sS -H "$(auth)" "$BASE/v1/status")"
  expect_eq "$(jq -r '.current.id' <<<"$status")" 3 "current_after_rollback"
  expect_eq "$(jq -r '.history[0].status' <<<"$status")" rolled_back "previous_marked_rolled_back"

  section "M7 kill -9 after the alias switch converges"
  curl -sS "$GW/__lab/mode?m=slow&ms=20000" >/dev/null
  img="$(docker image inspect -f '{{.Id}}' cloudif-lab-web:v2)"
  curl -sS -m 180 -X POST -H "$(auth)" -H 'Content-Type: application/json' \
    -d "{\"project_slug\":\"$SLUG\",\"artifact_image_id\":\"$img\",\"execution_id\":\"prd_eeeeeeeeeeeeeeeeeeeeeeee\"}" \
    "$BASE/v1/deploy" > /root/m7-deploy.json 2>/dev/null &
  deploy_pid=$!
  wait_alias cloudif-prod-public-eeeeeeeeeeee 60 || fail "alias never moved to the candidate"
  pass "alias moved to candidate; killing the process"
  pid="$(systemctl show -p MainPID --value "$SVC")"
  kill -9 "$pid"
  wait "$deploy_pid" || true
  wait_ready 90 || { journalctl -u "$SVC" -n 60 --no-pager; fail "not ready after kill -9"; }
  pass "service restarted by systemd (Restart=always) and became ready"
  journalctl -u "$SVC" --no-pager -n 30 | grep -E 'startup reconcile|recovered release' || true
  status="$(curl -sS -H "$(auth)" "$BASE/v1/status")"
  expect_eq "$(jq -r '.current.id' <<<"$status")" 5 "recovered_release_id"
  expect_eq "$(jq -r '.current.result_json' <<<"$status")" "" "recovered_result_json_empty"
  expect_eq "$(jq -r '.history|length' <<<"$status")" 5 "no_duplicate_release"
  expect_eq "$(alias_holder)" cloudif-prod-public-eeeeeeeeeeee "single_alias_holder_after_crash"
  expect_eq "$(jq -r '[.pending[]?]|length' "$STATEDIR/state.json")" 0 "no_pending_left"
  curl -sS "$GW/__lab/mode?m=normal" >/dev/null

  section "M8 kill -9 before the alias switch cleans the candidate"
  before_status="$(curl -sS -H "$(auth)" "$BASE/v1/status" | jq -S .)"
  img="$(docker image inspect -f '{{.Id}}' cloudif-lab-web:v3)"
  curl -sS -m 180 -X POST -H "$(auth)" -H 'Content-Type: application/json' \
    -d "{\"project_slug\":\"$SLUG\",\"artifact_image_id\":\"$img\",\"execution_id\":\"prd_ffffffffffffffffffffffff\"}" \
    "$BASE/v1/deploy" > /root/m8-deploy.json 2>/dev/null &
  deploy_pid=$!
  for _ in $(seq 1 200); do
    docker ps --filter name=cloudif-prod-public-ffffffffffff --format '{{.Names}}' | grep -q . && break
    sleep 0.1
  done
  pid="$(systemctl show -p MainPID --value "$SVC")"
  kill -9 "$pid"
  wait "$deploy_pid" || true
  wait_ready 90 || fail "not ready after kill -9 before alias"
  status="$(curl -sS -H "$(auth)" "$BASE/v1/status")"
  expect_eq "$(jq -r '.current.id' <<<"$status")" 5 "current_unchanged_after_pre_alias_crash"
  expect_eq "$(alias_holder)" cloudif-prod-public-eeeeeeeeeeee "alias_untouched"
  sleep 2
  expect_eq "$(docker ps -a --format '{{.Names}}' | grep -c ffffffffffff || true)" 0 "unserved_candidate_removed"

  section "M9 graceful restart keeps the ledger"
  curl -sS -H "$(auth)" "$BASE/v1/status" | jq -S . > /root/m9-before.json
  systemctl restart "$SVC"
  wait_ready 30 || fail "not ready after restart"
  curl -sS -H "$(auth)" "$BASE/v1/status" | jq -S . > /root/m9-after.json
  diff -u /root/m9-before.json /root/m9-after.json && pass "status identical across restart"

  section "M10 /readyz notices an externally detached alias"
  cur="$(curl -sS -H "$(auth)" "$BASE/v1/status" | jq -r '.current.container_name')"
  docker network disconnect "$NET" "$cur"
  docker network connect "$NET" "$cur"
  pass "alias externally detached from $cur"
  t0=$SECONDS
  rc=200
  while [ $((SECONDS - t0)) -lt 40 ]; do
    rc="$(curl -sS -o /dev/null -w '%{http_code}' -m 3 "$BASE/readyz" || true)"
    [ "$rc" = 503 ] && break
    sleep 1
  done
  expect_eq "$rc" 503 "readyz_after_external_detach"
  pass "detected after $((SECONDS - t0))s (interval is 30s)"
  curl -sS "$BASE/readyz"; echo
  docker network disconnect "$NET" "$cur"
  docker network connect --alias "$ALIAS" "$NET" "$cur"
  t0=$SECONDS
  rc=503
  while [ $((SECONDS - t0)) -lt 40 ]; do
    rc="$(curl -sS -o /dev/null -w '%{http_code}' -m 3 "$BASE/readyz" || true)"
    [ "$rc" = 200 ] && break
    sleep 1
  done
  expect_eq "$rc" 200 "readyz_after_alias_restore"
  pass "recovered after $((SECONDS - t0))s"

  section "M11 p99 latency gates"
  "$BIN/labload" -url "$BASE/health" -c 32 -n 20000 | tee /root/p99-health.txt
  "$BIN/labload" -url "$BASE/v1/status" -token "$TOKEN" -c 32 -n 20000 | tee /root/p99-status.txt
  "$BIN/labload" -url "$BASE/metrics" -c 16 -n 10000 | tee /root/p99-metrics.txt
  curl -sS "$GW/__lab/mode?m=slow&ms=14000" >/dev/null
  img="$(docker image inspect -f '{{.Id}}' cloudif-lab-web:v1)"
  curl -sS -m 180 -X POST -H "$(auth)" -H 'Content-Type: application/json' \
    -d "{\"project_slug\":\"$SLUG\",\"artifact_image_id\":\"$img\",\"execution_id\":\"prd_777777777777777777777777\"}" \
    "$BASE/v1/deploy" > /root/m11-deploy.json 2>/dev/null &
  deploy_pid=$!
  sleep 2
  # Three consecutive runs (~9 s) inside a deploy that stays in flight for
  # ~17 s because the gateway holds the external probe for 14 s.
  for _ in 1 2 3; do
    "$BIN/labload" -url "$BASE/v1/status" -token "$TOKEN" -c 32 -n 20000 | tee -a /root/p99-status-during-deploy.txt
  done
  wait "$deploy_pid" || true
  jq -r '{ok,release_id,status}' /root/m11-deploy.json
  expect_eq "$(jq -r '.ok' /root/m11-deploy.json)" true "deploy_ok_during_load"
  expect_eq "$(jq -r '.release_id' /root/m11-deploy.json)" 6 "release_after_slow_deploy"
  curl -sS "$GW/__lab/mode?m=normal" >/dev/null
  grep -E 'p99=' /root/p99-*.txt

  section "M12 systemd sandbox"
  systemd-analyze verify "$UNIT" && pass "systemd-analyze verify"
  systemd-analyze security --offline=true "$UNIT" | tail -25
  systemctl show "$SVC" -p User -p SupplementaryGroups -p NoNewPrivileges -p ProtectSystem \
    -p MemoryDenyWriteExecute -p SystemCallFilter -p RestrictAddressFamilies \
    -p IPAddressAllow -p IPAddressDeny -p Restart -p TimeoutStopSec -p StateDirectory
  systemd-run -q --wait --pipe --uid=cloudif-prod-public --gid=cloudif-prod-public \
    --property=SupplementaryGroups=docker --property=NoNewPrivileges=yes \
    --property=MemoryDenyWriteExecute=yes --property=SystemCallFilter=@system-service \
    --property=ProtectSystem=strict --property=RestrictAddressFamilies='AF_UNIX AF_INET AF_INET6 AF_NETLINK' \
    --property=IPAddressDeny=any --property=IPAddressAllow=localhost \
    --property=IPAddressAllow=172.23.0.0/16 \
    docker version --format 'sandboxed docker client={{.Client.Version}} server={{.Server.Version}}' \
    && pass "docker CLI works under the unit sandbox"

  section "M13 rollback SQL export (back to Python)"
  systemctl stop "$SVC"
  "$LIB/state-migrate" -export-sql -dir "$STATEDIR" > /root/production-public-restore.sql
  head -5 /root/production-public-restore.sql
  pass "export rows: $(grep -c '^INSERT INTO releases' /root/production-public-restore.sql)"
  rm -f /root/rollback-verify.sqlite3
  docker run --rm -i -v /root:/data cloudif-lab-sqlite:latest /data/rollback-verify.sqlite3 <<'SQL'
PRAGMA journal_mode=WAL;
CREATE TABLE releases(
  id INTEGER PRIMARY KEY AUTOINCREMENT, execution_id TEXT UNIQUE, image_id TEXT,
  container_name TEXT, status TEXT, created_at INTEGER, previous_release_id INTEGER,
  body_sha256 TEXT, result_json TEXT);
CREATE TABLE state(key TEXT PRIMARY KEY, value TEXT);
SQL
  docker run --rm -i -v /root:/data cloudif-lab-sqlite:latest /data/rollback-verify.sqlite3 < /root/production-public-restore.sql
  docker run --rm -i -v /root:/data cloudif-lab-sqlite:latest /data/rollback-verify.sqlite3 <<'SQL'
select 'releases', count(*) from releases;
select 'current', value from state where key='current_release_id';
select 'seq', seq from sqlite_sequence where name='releases';
select 'active', count(*) from releases where status='active';
select id,status,container_name from releases order by id desc limit 3;
SQL
  expect_eq "$(docker run --rm -i -v /root:/data cloudif-lab-sqlite:latest /data/rollback-verify.sqlite3 'select count(*) from releases;')" \
    "$(jq '.releases|length' "$STATEDIR/state.json")" "rollback_row_count"
  expect_eq "$(docker run --rm -i -v /root:/data cloudif-lab-sqlite:latest /data/rollback-verify.sqlite3 "select value from state where key='current_release_id';")" \
    "$(jq -r '.current_release_id' "$STATEDIR/state.json")" "rollback_current_pointer"

  section "M14 strict STATE_DIR gates (P2-5)"
  install -d -o cloudif-prod-public -g cloudif-prod-public -m 0750 /tmp/ppe-empty /tmp/ppe-legacy
  cp "$STATEDIR/state.sqlite3" /tmp/ppe-legacy/state.sqlite3
  chown -R cloudif-prod-public:cloudif-prod-public /tmp/ppe-legacy
  run_as_service() {
    local dir=$1 rc=0
    shift
    runuser -u cloudif-prod-public -- env \
      CLOUDIF_PRODUCTION_PUBLIC_TOKEN="$TOKEN" \
      CLOUDIF_PRODUCTION_PUBLIC_LISTEN=127.0.0.1:18299 \
      CLOUDIF_PRODUCTION_PUBLIC_STATE_DIR="$dir" \
      "$@" "$LIB/production-public-executor" > /tmp/ppe.out 2>&1 || rc=$?
    tail -1 /tmp/ppe.out
    return "$rc"
  }
  rc=0; out="$(run_as_service /tmp/ppe-legacy)" || rc=$?
  expect_eq "$rc" 1 "legacy_db_exit_code"
  grep -q 'legacy SQLite ledger is not migrated' <<<"$out" && pass "legacy db without import refused: $out" \
    || fail "legacy db accepted: $out"
  rc=0; out="$(run_as_service /tmp/ppe-empty)" || rc=$?
  expect_eq "$rc" 1 "missing_ledger_exit_code"
  grep -q 'state ledger is missing' <<<"$out" && pass "missing ledger refused: $out" \
    || fail "missing ledger accepted: $out"
  out="$(timeout -s TERM 4 runuser -u cloudif-prod-public -- env \
    CLOUDIF_PRODUCTION_PUBLIC_TOKEN="$TOKEN" \
    CLOUDIF_PRODUCTION_PUBLIC_LISTEN=127.0.0.1:18299 \
    CLOUDIF_PRODUCTION_PUBLIC_STATE_DIR=/tmp/ppe-empty \
    CLOUDIF_PRODUCTION_PUBLIC_STATE_ALLOW_EMPTY=1 \
    "$LIB/production-public-executor" 2>&1 || true)"
  grep -q '"listening"' <<<"$out" && pass "STATE_ALLOW_EMPTY=1 starts a first-boot listener" \
    || fail "first-boot opt-in did not start: $out"

  systemctl start "$SVC"
  wait_ready 60 || fail "service did not restart at the end of the run"
  pass "service ready again"
}

# ---------------------------------------------------------------------------
phase_down() {
  need_root
  section "D1 teardown (lab-scoped only)"
  # Never touch /var/lib/cloudif as a whole: other projects keep portal/,
  # production-canary/ and reconcile-queue/ there.
  systemctl stop "$SVC" 2>/dev/null || true
  systemctl disable "$SVC" 2>/dev/null || true
  rm -f "$UNIT"
  systemctl daemon-reload
  pkill -x ppe-prefix 2>/dev/null || true
  docker rm -f cloudif-lab-gateway >/dev/null 2>&1 || true
  docker ps -aq --filter "name=cloudif-prod-public-" | xargs -r docker rm -f >/dev/null 2>&1 || true
  docker network rm "$NET" >/dev/null 2>&1 || true
  docker rmi cloudif-lab-web:v1 cloudif-lab-web:v2 cloudif-lab-web:v3 \
    cloudif-lab-gateway:latest cloudif-lab-sqlite:latest >/dev/null 2>&1 || true
  rm -rf "$STATEDIR" "$STATEDIR-ab" /tmp/ppe-empty /tmp/ppe-legacy /usr/local/bin/ppe-prefix
  rm -f "$ENVFILE" "$TOKENFILE"
  rmdir /etc/cloudif 2>/dev/null || true
  rm -rf "$LIB"
  rmdir /usr/local/lib/cloudif 2>/dev/null || true
  if id cloudif-prod-public >/dev/null 2>&1; then
    if [ -z "$(find /var/lib /etc /usr/local /opt /srv -maxdepth 4 -user cloudif-prod-public 2>/dev/null)" ]; then
      userdel cloudif-prod-public && pass "removed lab user cloudif-prod-public"
    else
      pass "user cloudif-prod-public kept (still owns files outside the lab)"
    fi
  fi
  pass "lab resources removed; evidence kept in $EVID"
}

case "${1:-all}" in
  setup) phase_setup ;;
  scenarios) phase_scenarios ;;
  down) phase_down ;;
  all) phase_setup; phase_scenarios ;;
  *) echo "usage: $0 [setup|scenarios|down|all]" >&2; exit 2 ;;
esac
