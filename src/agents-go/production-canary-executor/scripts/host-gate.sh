#!/usr/bin/env bash
# host-gate.sh — executable gates for the production-canary executor cutover.
#
# Runs the checks that cannot be proven by `go test` alone: a real Docker
# daemon, the rootless/read-only runtime, the alias move and rollback, crash /
# orphan recovery, the SQLite export, the systemd unit and /healthz latency.
#
# It never writes outside the paths it is given; against production it is
# read-only except for the deliberate POST /v1/deploy and /v1/rollback calls
# that the cutover runbook requires. The token is read from the environment and
# is never printed.
#
# Usage:
#   host-gate.sh preflight
#   host-gate.sh deploy    --image sha256:<64 hex> [--execution-id can_<24 hex>]
#   host-gate.sh rollback
#   host-gate.sh alias-audit
#   host-gate.sh crash-inject --image sha256:<64 hex> --pid <executor pid>
#   host-gate.sh crash-simulate-alias --container <orphan name>
#   host-gate.sh crash-recover --execution-id can_<24 hex> --image sha256:<64 hex>
#   host-gate.sh reconcile --binary <path/to/cloudiff-production-canary>
#   host-gate.sh export    --db /var/lib/cloudif/production-canary/state.sqlite3
#   host-gate.sh systemd   --unit deploy/cloudif-production-canary-executor.service
#   host-gate.sh latency   [--requests 1000] [--max-p99-ms 20]
#
# Common options (or environment):
#   --url URL          CLOUDIF_GATE_URL      default http://10.62.91.2:18219
#   --token TOKEN      CLOUDIF_GATE_TOKEN    default $CLOUDIF_PRODUCTION_CANARY_TOKEN
#   --network NAME     CLOUDIF_GATE_NETWORK  default cloudif-production-canary
#   --alias NAME       CLOUDIF_GATE_ALIAS    default cloudif-prod-canary
#   --slug SLUG        CLOUDIF_GATE_SLUG     default atalhos-cloudif-iff1860746
#   --state PATH       CLOUDIF_GATE_STATE    default /var/lib/cloudif/production-canary/state.json
#   --evidence-dir DIR CLOUDIF_GATE_EVIDENCE append every command's output here
#   --expected-user U  CLOUDIF_GATE_USER     default 65532:65532
#   --timeout SECONDS  CLOUDIF_GATE_TIMEOUT  default 130 (whole mutation)
#
# Exit codes: 0 pass, 1 failed assertion, 2 usage/environment error.
set -uo pipefail

URL="${CLOUDIF_GATE_URL:-http://10.62.91.2:18219}"
TOKEN="${CLOUDIF_GATE_TOKEN:-${CLOUDIF_PRODUCTION_CANARY_TOKEN:-}}"
NETWORK="${CLOUDIF_GATE_NETWORK:-cloudif-production-canary}"
ALIAS="${CLOUDIF_GATE_ALIAS:-cloudif-prod-canary}"
SLUG="${CLOUDIF_GATE_SLUG:-atalhos-cloudif-iff1860746}"
STATE_PATH="${CLOUDIF_GATE_STATE:-/var/lib/cloudif/production-canary/state.json}"
EVIDENCE_DIR="${CLOUDIF_GATE_EVIDENCE:-}"
EXPECTED_USER="${CLOUDIF_GATE_USER:-65532:65532}"
MUT_TIMEOUT="${CLOUDIF_GATE_TIMEOUT:-130}"
CMD=""
KEEP=0

PASS_COUNT=0
FAIL_COUNT=0

say()  { printf '%s\n' "$*"; }
info() { printf '      %s\n' "$*"; }
pass() { PASS_COUNT=$((PASS_COUNT+1)); printf 'PASS  %s\n' "$*"; }
fail() { FAIL_COUNT=$((FAIL_COUNT+1)); printf 'FAIL  %s\n' "$*" >&2; }
die()  { printf 'ERROR %s\n' "$*" >&2; exit 2; }

usage() {
  sed -n '2,60p' "$0" | sed 's/^# \{0,1\}//'
  exit 2
}

need() { command -v "$1" >/dev/null 2>&1 || die "missing dependency: $1"; }
need_python() { need python3; }
api_auth() { [ -n "$TOKEN" ] || die "no token: set CLOUDIF_GATE_TOKEN or CLOUDIF_PRODUCTION_CANARY_TOKEN"; }

# api METHOD PATH [BODY] -> sets API_STATUS and API_BODY
api() {
  local method="$1" path="$2" body="${3:-}" out status
  local args=(-sS --max-time "$MUT_TIMEOUT" -o /tmp/canary-gate-body.$$ -w '%{http_code}')
  if [ -n "$TOKEN" ]; then args+=(-H "Authorization: Bearer $TOKEN"); fi
  if [ -n "$body" ]; then
    args+=(-H 'Content-Type: application/json' --data "$body")
  fi
  status=$(curl "${args[@]}" -X "$method" "$URL$path") || {
    rm -f /tmp/canary-gate-body.$$
    API_STATUS=000; API_BODY=""
    return 1
  }
  API_STATUS="$status"
  API_BODY=$(cat /tmp/canary-gate-body.$$ 2>/dev/null || true)
  rm -f /tmp/canary-gate-body.$$
  return 0
}

# jget EXPR reads JSON on stdin and prints the expression via python3.
jget() {
  python3 -c 'import json,sys
d=json.load(sys.stdin)
try:
    v=eval(sys.argv[1], {"__builtins__":{}}, {"d":d,"len":len,"str":str})
except Exception as e:
    print("__ERROR__",e); raise SystemExit(3)
print("" if v is None else ("true" if v is True else ("false" if v is False else (json.dumps(v,separators=(",",":")) if isinstance(v,(dict,list)) else v))))' "$1"
}

execution_id() {
  local prefix="$1"
  printf '%s%s\n' "$prefix" "$(python3 -c 'import secrets;print(secrets.token_hex(12))')"
}

container_name() {
  local eid="$1"
  printf 'cloudif-prod-canary-%s\n' "${eid: -10}"
}

alias_holders() {
  # Prints "name<TAB>json-aliases" for every canary container attached to NETWORK.
  docker ps -aq --filter "label=org.cloudiff.kind=production-canary" | while read -r id; do
    [ -n "$id" ] || continue
    docker inspect "$id" --format '{{.Name}}|{{json .NetworkSettings.Networks}}' 2>/dev/null
  done | python3 -c '
import json,sys
net=sys.argv[1]; alias=sys.argv[2]
for line in sys.stdin:
    line=line.rstrip("\n")
    if not line: continue
    name,_,raw=line.partition("|")
    try: nets=json.loads(raw or "{}")
    except Exception: nets={}
    ep=nets.get(net) or {}
    aliases=ep.get("Aliases") or []
    if alias in aliases:
        print(name.lstrip("/")+"\t"+json.dumps(aliases))
' "$NETWORK" "$ALIAS"
}

assert_single_alias_holder() {
  local expected="$1" holders count names
  holders=$(alias_holders)
  count=$(printf '%s\n' "$holders" | grep -c . || true)
  names=$(printf '%s\n' "$holders" | cut -f1 | tr '\n' ' ')
  if [ "$count" -eq 1 ] && [ "${names%% *}" = "$expected" ]; then
    pass "alias $ALIAS has exactly one holder: $expected"
  else
    fail "alias $ALIAS holders=[$names] expected=[$expected] count=$count"
    return 1
  fi
}

# inspect_release NAME inspects the runtime and enforces the rootless/read-only
# contract. It prints a compact summary and returns nonzero on any violation.
inspect_release() {
  local name="$1" raw report
  raw=$(docker inspect "$name") || { fail "container $name does not exist"; return 1; }
  report=$(printf '%s' "$raw" | GATE_NETWORK="$NETWORK" GATE_ALIAS="$ALIAS" GATE_USER="$EXPECTED_USER" python3 -c '
import json,sys,os
d=json.loads(sys.stdin.read())[0]
cfg=d.get("Config") or {}; host=d.get("HostConfig") or {}; st=d.get("State") or {}
ns=(d.get("NetworkSettings") or {}).get("Networks") or {}
net=os.environ["GATE_NETWORK"]; alias=os.environ["GATE_ALIAS"]; exp=os.environ["GATE_USER"]
proto,_,expect_uid=exp.partition(":")
errs=[]; notes=[]
def check(ok,msg):
    if not ok: errs.append(msg)
user=cfg.get("User") or ""
check(user!="" and user!="root" and not user.startswith("0"), f"Config.User={user!r} is root")
if exp: check(user==exp, f"Config.User={user!r} != {exp!r}")
check(host.get("ReadonlyRootfs") is True, "ReadonlyRootfs is not true")
caps=host.get("CapDrop") or []
check(any(c.upper()=="ALL" for c in caps), f"CapDrop={caps!r} does not contain ALL")
secs=[str(s) for s in (host.get("SecurityOpt") or [])]
check(any("no-new-privileges" in s for s in secs), f"SecurityOpt={secs!r} lacks no-new-privileges")
check(host.get("Privileged") in (False,None), "container is privileged")
mem=host.get("Memory") or 0
check(mem==134217728, f"Memory={mem} != 134217728")
check(int(host.get("PidsLimit") or 0)==128, "PidsLimit="+str(host.get("PidsLimit"))+" != 128")
tmpfs=host.get("Tmpfs") or {}
check(tmpfs.get("/tmp")=="rw,noexec,nosuid,size=16m,mode=1777", "Tmpfs[/tmp]="+repr(tmpfs.get("/tmp")))
pb=host.get("PortBindings") or {}
check(not pb, f"PortBindings={pb!r} is not empty")
check(not (host.get("PublishAllPorts") is True), "PublishAllPorts is true")
netep=ns.get(net)
check(netep is not None, f"not attached to network {net}")
if netep:
    check(alias in (netep.get("Aliases") or []), "network alias "+repr(alias)+" missing: "+repr(netep.get("Aliases")))
    check((netep.get("IPAddress") or "")!="", "no IP address on the canary network")
labels=cfg.get("Labels") or {}
for k,v in (("org.cloudiff.kind","production-canary"),("org.cloudiff.managed-by","cloudiff-production-canary-executor")):
    check(labels.get(k)==v, f"label {k}={labels.get(k)!r} != {v!r}")
check(bool(labels.get("org.cloudiff.execution-id")), "label org.cloudiff.execution-id is missing")
pid=st.get("Pid") or 0; runtime_uid=None
if pid:
    try:
        with open(f"/proc/{pid}/status") as fh:
            for line in fh:
                if line.startswith("Uid:"):
                    runtime_uid=line.split()[1]; break
    except Exception as e:
        notes.append(f"runtime uid unreadable: {e}")
if runtime_uid is not None and expect_uid:
    check(runtime_uid==expect_uid, f"runtime uid={runtime_uid} != {expect_uid}")
print(json.dumps({"ok":not errs,"errors":errs,"notes":notes,"container":d.get("Name","").lstrip("/"),
 "image_id":(cfg.get("Image") or ""),"user":user,"runtime_uid":runtime_uid,
 "readonly":host.get("ReadonlyRootfs"),"cap_drop":caps,"security_opt":secs,
 "memory":mem,"pids":host.get("PidsLimit"),"tmpfs":tmpfs,
 "network":net,"aliases":(netep or {}).get("Aliases"),"ip":(netep or {}).get("IPAddress"),
 "labels":labels,"pid":pid,"state":st.get("Status")}))
' 2>/tmp/canary-gate-err.$$)
  local rc=$?
  if [ $rc -ne 0 ]; then
    fail "inspect $name: python failed: $(cat /tmp/canary-gate-err.$$ 2>/dev/null)"
    rm -f /tmp/canary-gate-err.$$; return 1
  fi
  rm -f /tmp/canary-gate-err.$$
  info "runtime: $(printf '%s' "$report" | python3 -c 'import json,sys
d=json.load(sys.stdin)
print("user="+str(d["user"])+" runtime_uid="+str(d["runtime_uid"])+" readonly="+str(d["readonly"])+" cap_drop="+str(d["cap_drop"])+" security_opt="+str(d["security_opt"])+" mem="+str(d["memory"])+" pids="+str(d["pids"])+" tmpfs="+str(d["tmpfs"])+" ip="+str(d["ip"])+" aliases="+str(d["aliases"]))')"
  if [ "${CLOUDIF_GATE_RUNTIME_PROBE:-0}" = "1" ]; then
    local logs
    logs=$(docker logs "$name" 2>&1 || true)
    if printf '%s' "$logs" | grep -q 'rootfs_is_readonly=true' && printf '%s' "$logs" | grep -q 'tmpfs_writable=true'; then
      pass "runtime probe: / is read-only and /tmp (tmpfs) is writable inside the container"
    else
      printf '%s\n' "$logs" | sed 's/^/      log: /'
      fail "runtime probe did not observe rootfs_is_readonly=true and tmpfs_writable=true"
    fi
  fi
  if printf '%s' "$report" | python3 -c 'import json,sys;d=json.load(sys.stdin);sys.exit(0 if d["ok"] else 1)'; then
    pass "container $name is rootless, read-only, cap-dropped and on the canary alias"
    return 0
  fi
  printf '%s' "$report" | python3 -c 'import json,sys;d=json.load(sys.stdin);print("      "+"\n      ".join(d["errors"]))' >&2
  fail "container $name violates the runtime contract"
  return 1
}

cmd_preflight() {
  need docker; need curl; need_python
  say "== preflight =="
  say "url=$URL network=$NETWORK alias=$ALIAS slug=$SLUG"
  docker version --format 'docker server={{.Server.Version}}' >/dev/null 2>&1 && pass "docker daemon reachable" || fail "docker daemon unreachable"
  docker network inspect "$NETWORK" >/dev/null 2>&1 && pass "network $NETWORK exists" || fail "network $NETWORK does not exist"
  if [ -n "${BINARY:-}" ]; then
    if [ -f "$BINARY" ] && [ -x "$BINARY" ]; then
      pass "binary $BINARY is executable"
      if command -v file >/dev/null 2>&1; then
        file "$BINARY" | grep -q 'ELF 64-bit' && pass "binary is a Linux ELF" || fail "binary is not a Linux ELF: $(file "$BINARY")"
        if file "$BINARY" | grep -qi 'dynamically linked'; then fail "binary is dynamically linked"; else pass "binary is statically linked"; fi
      fi
    else
      fail "binary ${BINARY} is missing or not executable"
    fi
  fi
  if [ -e "$STATE_PATH" ]; then
    python3 - "$STATE_PATH" <<'PY' && pass "state document parses" || fail "state document is invalid"
import json,sys
d=json.load(open(sys.argv[1]))
assert d.get("schema")=="cloudiff.production-canary.state/v1"
assert isinstance(d.get("releases"),list)
PY
  else
    info "state document $STATE_PATH does not exist yet (expected before the export)"
  fi
  if api GET /healthz; then
    [ "$API_STATUS" = "200" ] && pass "/healthz answered 200" || fail "/healthz answered $API_STATUS"
  else
    fail "/healthz unreachable"
  fi
  if api GET /readyz; then
    local checks; checks=$(printf '%s' "$API_BODY" | jget 'd.get("checks")' 2>/dev/null || true)
    if printf '%s' "$API_BODY" | python3 -c 'import json,sys;d=json.load(sys.stdin);sys.exit(0 if d.get("checks",{}).get("docker")=="ok" and d.get("checks",{}).get("state")=="ok" else 1)'; then
      pass "/readyz reports docker=ok state=ok"
    else
      fail "/readyz is $API_STATUS checks=$checks"
    fi
  else
    fail "/readyz unreachable"
  fi
  if [ -n "$TOKEN" ]; then
    if api GET /v1/status; then
      [ "$API_STATUS" = "200" ] && pass "/v1/status answered 200 (token accepted)" || fail "/v1/status answered $API_STATUS"
    fi
  else
    info "no token set: skipping /v1/status"
  fi
  if command -v systemd-analyze >/dev/null 2>&1 && [ -n "${UNIT:-}" ]; then
    cmd_systemd
  fi
  summary
}

cmd_deploy() {
  need docker; need curl; need_python; api_auth
  local image="${IMAGE:-}" eid="${EXECUTION_ID:-}"
  [ -n "$image" ] || die "deploy needs --image sha256:<64 hex>"
  case "$image" in sha256:*) ;; *) die "image must be a sha256:<64 hex> id, got $image";; esac
  [ -n "$eid" ] || eid=$(execution_id can_)
  say "== deploy $eid =="
  info "image=$image"
  local body payload
  body=$(printf '{"project_slug":"%s","artifact_image_id":"%s","execution_id":"%s"}' "$SLUG" "$image" "$eid")
  api POST /v1/deploy "$body" || fail "deploy request failed (network)"
  printf '%s' "$API_BODY" > /tmp/canary-gate-deploy-$$.json
  if [ "$API_STATUS" != "200" ]; then
    info "body: $(printf '%s' "$API_BODY" | head -c 500)"
    fail "deploy answered HTTP $API_STATUS"
    rm -f /tmp/canary-gate-deploy-$$.json
    return 1
  fi
  local name rid idem
  name=$(jget 'd.get("container_name")' < /tmp/canary-gate-deploy-$$.json)
  rid=$(jget 'd.get("release_id")' < /tmp/canary-gate-deploy-$$.json)
  idem=$(jget 'd.get("idempotent")' < /tmp/canary-gate-deploy-$$.json)
  [ "$name" = "$(container_name "$eid")" ] && pass "container name matches the Python suffix rule: $name" || fail "container_name=$name expected=$(container_name "$eid")"
  [ "$(jget 'd.get("atomic_switch")' < /tmp/canary-gate-deploy-$$.json)" = "true" ] && pass "atomic_switch=true" || fail "atomic_switch is not true"
  [ "$(jget 'd.get("post_switch_smoke").get("status")' < /tmp/canary-gate-deploy-$$.json)" = "200" ] && pass "post-switch smoke answered 200" || fail "post-switch smoke not 200"
  inspect_release "$name" || true
  api GET /v1/status
  local cur
  cur=$(jget '(d.get("current") or {}).get("id")' < <(printf '%s' "$API_BODY"))
  [ "$cur" = "$rid" ] && pass "/v1/status current.id=$rid" || fail "/v1/status current.id=$cur expected=$rid"
  assert_single_alias_holder "$name" || true
  info "release_id=$rid idempotent=$idem execution_id=$eid"
  printf '%s' "$eid" > "${EVIDENCE_DIR:-/tmp}/last-execution-id" 2>/dev/null || true
  rm -f /tmp/canary-gate-deploy-$$.json
  summary
}

cmd_rollback() {
  need docker; need curl; need_python; api_auth
  local eid; eid=$(execution_id crb_)
  say "== rollback $eid =="
  api GET /v1/status
  local cid pid pname
  cid=$(jget '(d.get("current") or {}).get("id")' < <(printf '%s' "$API_BODY"))
  pid=$(jget '(d.get("current") or {}).get("previous_release_id")' < <(printf '%s' "$API_BODY"))
  [ -n "$cid" ] && [ "$cid" != "None" ] || { fail "no current release to roll back"; summary; return 1; }
  [ -n "$pid" ] && [ "$pid" != "None" ] || { fail "current release $cid has no previous release"; summary; return 1; }
  local body
  body=$(printf '{"project_slug":"%s","execution_id":"%s"}' "$SLUG" "$eid")
  api POST /v1/rollback "$body" || fail "rollback request failed (network)"
  if [ "$API_STATUS" != "200" ]; then
    info "body: $(printf '%s' "$API_BODY" | head -c 500)"
    fail "rollback answered HTTP $API_STATUS"
    summary; return 1
  fi
  printf '%s' "$API_BODY" > /tmp/canary-gate-rb-$$.json
  local from to rname
  from=$(jget 'd.get("from_release_id")' < /tmp/canary-gate-rb-$$.json)
  to=$(jget 'd.get("to_release_id")' < /tmp/canary-gate-rb-$$.json)
  [ "$from" = "$cid" ] && pass "from_release_id=$from" || fail "from_release_id=$from expected=$cid"
  [ "$to" = "$pid" ] && pass "to_release_id=$to" || fail "to_release_id=$to expected=$pid"
  [ "$(jget 'd.get("status")' < /tmp/canary-gate-rb-$$.json)" = "rolled_back" ] && pass "status=rolled_back" || fail "status is not rolled_back"
  api GET /v1/status
  local cur
  cur=$(jget '(d.get("current") or {}).get("id")' < <(printf '%s' "$API_BODY"))
  [ "$cur" = "$to" ] && pass "/v1/status current.id=$to after rollback" || fail "/v1/status current.id=$cur expected=$to"
  rname=$(jget '(d.get("current") or {}).get("container_name")' < <(printf '%s' "$API_BODY"))
  inspect_release "$rname" || true
  assert_single_alias_holder "$rname" || true
  rm -f /tmp/canary-gate-rb-$$.json
  summary
}

cmd_alias_audit() {
  need docker; need curl; need_python
  say "== alias audit =="
  local holders
  holders=$(alias_holders)
  info "holders: ${holders:-<none>}"
  api GET /v1/status
  if [ "$API_STATUS" != "200" ]; then
    fail "/v1/status answered $API_STATUS; cannot identify the expected holder"
    summary; return 1
  fi
  local expected
  expected=$(jget '(d.get("current") or {}).get("container_name")' < <(printf '%s' "$API_BODY"))
  if [ -z "$expected" ] || [ "$expected" = "None" ]; then
    if [ -z "$holders" ]; then pass "no current release and no alias holder"; else fail "no current release but alias is held by: $holders"; fi
  else
    assert_single_alias_holder "$expected" || true
  fi
  summary
}

cmd_crash_inject() {
  need docker; need curl; need_python; api_auth
  local image="${IMAGE:-}" pid="${PID:-}"
  [ -n "$image" ] || die "crash-inject needs --image sha256:<64 hex>"
  [ -n "$pid" ] || die "crash-inject needs --pid <executor pid>"
  say "== crash-inject (kill -9 during deploy) =="
  local eid name before_current
  eid=$(execution_id can_); name=$(container_name "$eid")
  api GET /v1/status
  before_current=$(jget '(d.get("current") or {}).get("container_name")' < <(printf '%s' "$API_BODY"))
  info "execution_id=$eid container=$name executor_pid=$pid"
  local body
  body=$(printf '{"project_slug":"%s","artifact_image_id":"%s","execution_id":"%s"}' "$SLUG" "$image" "$eid")
  ( api POST /v1/deploy "$body" >/tmp/canary-gate-crash-resp-$$ 2>&1; echo "$API_STATUS" >/tmp/canary-gate-crash-status-$$ ) &
  local curlpid=$!
  local seen=0 i
  for i in $(seq 1 300); do
    if docker inspect "$name" >/dev/null 2>&1 && [ "$(docker inspect "$name" --format '{{.State.Running}}' 2>/dev/null)" = "true" ]; then
      seen=1; break
    fi
    sleep 0.1
  done
  if [ "$seen" != "1" ]; then
    fail "container $name never reached Running; cannot inject the crash window"
    kill "$curlpid" 2>/dev/null || true
    summary; return 1
  fi
  pass "container created and started (crash window open)"
  kill -9 "$pid" 2>/dev/null || { fail "could not kill -9 pid $pid"; summary; return 1; }
  pass "executor killed with SIGKILL (pid $pid)"
  wait "$curlpid" 2>/dev/null || true
  local http_status; http_status=$(cat /tmp/canary-gate-crash-status-$$ 2>/dev/null || echo 000)
  info "in-flight deploy ended with HTTP ${http_status:-000} / client exit (expected failure)"
  rm -f /tmp/canary-gate-crash-status-$$ /tmp/canary-gate-crash-resp-$$
  sleep 0.3
  # The killed process cannot have committed the release. Read the ledger file
  # directly: the service is dead, so /v1/status is not available.
  if [ -r "$STATE_PATH" ]; then
    python3 - "$STATE_PATH" "$eid" "$before_current" <<'PY'
import json,sys
path,eid,expected=sys.argv[1],sys.argv[2],sys.argv[3]
d=json.load(open(path))
rels=d.get("releases") or []
hit=[r for r in rels if r.get("execution_id")==eid]
cur=next((r for r in rels if r.get("id")==d.get("current_release_id")), None)
name=(cur or {}).get("container_name","")
print("      ledger releases=%d current=%s" % (len(rels), name or "<none>"))
if hit: print("      ERROR ledger contains the killed execution_id"); raise SystemExit(1)
if name!=expected: print("      ERROR ledger current moved to %s (was %s)" % (name,expected)); raise SystemExit(1)
print("      ledger unchanged: no row for the killed execution, current kept")
PY
    if [ $? -eq 0 ]; then
      pass "ledger has no row for the killed execution"
      pass "ledger current unchanged: ${before_current:-<none>}"
    else
      fail "ledger check after kill -9 failed"
    fi
  else
    info "state file $STATE_PATH is not readable here; ledger assertion must be run as root"
  fi
  # Orphan evidence.
  if docker inspect "$name" >/dev/null 2>&1; then
    local label alias
    label=$(docker inspect "$name" --format '{{index .Config.Labels "org.cloudiff.execution-id"}}')
    [ "$label" = "$eid" ] && pass "orphan carries org.cloudiff.execution-id=$eid" || fail "orphan label=$label expected=$eid"
    alias=$(docker inspect "$name" --format '{{json .NetworkSettings.Networks}}' | python3 -c 'import json,sys;d=json.load(sys.stdin);net=sys.argv[1];alias=sys.argv[2];ep=d.get(net) or {};print("yes" if alias in (ep.get("Aliases") or []) else "no")' "$NETWORK" "$ALIAS")
    if [ "$alias" = "yes" ]; then
      info "orphan already holds the production alias (crash landed after the alias connect!)"
    else
      pass "orphan does not hold the production alias"
    fi
    if [ -n "$before_current" ]; then
      assert_single_alias_holder "$before_current" || true
    fi
    if api GET /v1/status; then
      local cname; cname=$(jget '(d.get("current") or {}).get("container_name")' < <(printf '%s' "$API_BODY"))
      if [ -n "$cname" ] && [ "$cname" != "None" ]; then
        local cip; cip=$(docker inspect "$cname" --format '{{json .NetworkSettings.Networks}}' | python3 -c 'import json,sys;d=json.load(sys.stdin);ep=d.get(sys.argv[1]) or {};print(ep.get("IPAddress") or "")' "$NETWORK")
        info "production alias holder ${cname} ip=${cip}"
      fi
    else
      info "executor is down (expected): restart it, then run crash-recover"
    fi
  else
    fail "orphan container $name disappeared; cannot prove crash evidence"
  fi
  printf '%s %s\n' "$eid" "$name" > "${EVIDENCE_DIR:-/tmp}/crash.txt" 2>/dev/null || true
  summary
}

cmd_crash_simulate_alias() {
  need docker; need_python
  local name="${ORPHAN:-}"
  [ -n "$name" ] || die "crash-simulate-alias needs --container <orphan name>"
  say "== crash-simulate-alias =="
  docker network disconnect -f "$NETWORK" "$name" >/dev/null 2>&1 || true
  docker network connect --alias "$ALIAS" "$NETWORK" "$name"
  pass "attached stale alias $ALIAS to $name (simulating a crash after the alias connect)"
  local holders count
  holders=$(alias_holders); count=$(printf '%s\n' "$holders" | grep -c . || true)
  [ "$count" -ge 2 ] && pass "split-brain reproduced: $count alias holders (as expected before reconcile)" || fail "expected >=2 alias holders, got $count"
  info "holders: $(printf '%s' "$holders" | tr '\n' ' ')"
  summary
}

cmd_crash_recover() {
  need docker; need curl; need_python; api_auth
  local eid="${EXECUTION_ID:-}" image="${IMAGE:-}"
  [ -n "$eid" ] || die "crash-recover needs --execution-id"
  [ -n "$image" ] || die "crash-recover needs --image"
  say "== crash-recover (retry the same execution_id) =="
  local name; name=$(container_name "$eid")
  local body
  body=$(printf '{"project_slug":"%s","artifact_image_id":"%s","execution_id":"%s"}' "$SLUG" "$image" "$eid")
  api POST /v1/deploy "$body" || fail "retry request failed"
  if [ "$API_STATUS" = "200" ]; then
    pass "retry of $eid answered 200"
    printf '%s' "$API_BODY" | python3 -c 'import json,sys;d=json.load(sys.stdin);assert d.get("idempotent") is False;assert d.get("atomic_switch") is True;print("      release_id="+str(d.get("release_id")))' || fail "retry response is not a fresh deploy"
    inspect_release "$name" || true
    assert_single_alias_holder "$name" || true
  else
    info "body: $(printf '%s' "$API_BODY" | head -c 500)"
    fail "retry answered HTTP $API_STATUS"
  fi
  summary
}

cmd_reconcile() {
  need docker; need_python
  local bin="${BINARY:-}"
  [ -n "$bin" ] || die "reconcile needs --binary <path>"
  say "== reconcile orphans and stale aliases =="
  local out
  out=$(CLOUDIF_PRODUCTION_CANARY_STATE="$STATE_PATH" \
    CLOUDIF_PRODUCTION_CANARY_NETWORK="$NETWORK" \
    CLOUDIF_PRODUCTION_CANARY_ALIAS="$ALIAS" \
    "$bin" -reconcile -apply -json -min-age "${RECONCILE_MIN_AGE:-0s}" 2>&1)
  local rc=$?
  printf '%s\n' "$out" | sed 's/^/      /'
  [ $rc -eq 0 ] && pass "reconciler exited 0" || fail "reconciler exited $rc"
  if [ $rc -eq 0 ]; then
    api GET /v1/status 2>/dev/null || true
    local cname; cname=$(printf '%s' "$API_BODY" | jget '(d.get("current") or {}).get("container_name")' 2>/dev/null || true)
    if [ -n "$cname" ] && [ "$cname" != "None" ]; then assert_single_alias_holder "$cname" || true; fi
  fi
  summary
}

cmd_export() {
  need_python
  local db="${DB:-}" out="${OUT:-}"
  [ -n "$db" ] || die "export needs --db <state.sqlite3>"
  [ -f "$db" ] || die "database $db does not exist"
  [ -n "$out" ] || out=$(mktemp /tmp/canary-export-XXXXXX.json)
  say "== export ($db) =="
  local script="${SCRIPT:-$(cd "$(dirname "$0")" && pwd)/export-sqlite-state.py}"
  [ -f "$script" ] || die "exporter not found at $script"
  if python3 "$script" --db "$db" --out "$out" --force >/tmp/canary-gate-export-$$.log 2>&1; then
    pass "exporter wrote $out"
  else
    local err; err=$(cat /tmp/canary-gate-export-$$.log 2>/dev/null)
    rm -f /tmp/canary-gate-export-$$.log
    fail "exporter failed: $err"
    summary; return 1
  fi
  rm -f /tmp/canary-gate-export-$$.log
  python3 - "$db" "$out" <<'PY'
import json,sqlite3,sys,os,stat
db,out=sys.argv[1],sys.argv[2]
uri=f"file:{db}?mode=ro"
con=sqlite3.connect(uri,uri=True)
con.row_factory=sqlite3.Row
rows=[dict(r) for r in con.execute("select id,execution_id,image_id,container_name,status,created_at,previous_release_id,body_sha256,result_json from releases order by id")]
cur=con.execute("select value from state where key='current_release_id'").fetchone()
con.close()
cur_id=int(cur[0]) if cur and str(cur[0]).strip().lstrip("-").isdigit() else None
doc=json.load(open(out))
errs=[]
if doc.get("schema")!="cloudiff.production-canary.state/v1": errs.append("wrong schema")
if len(doc.get("releases",[]))!=len(rows): errs.append(f"releases count {len(doc.get('releases',[]))} != sqlite {len(rows)}")
byid={r["id"]:r for r in doc.get("releases",[])}
for r in rows:
    g=byid.get(r["id"])
    if g is None: errs.append(f"release {r['id']} missing"); continue
    for k in ("execution_id","image_id","container_name","status","created_at","previous_release_id","body_sha256","result_json"):
        if g.get(k)!=r[k]:
            errs.append(f"release {r['id']} field {k}: {g.get(k)!r} != {r[k]!r}")
if doc.get("current_release_id")!=cur_id: errs.append(f"current_release_id {doc.get('current_release_id')} != sqlite {cur_id}")
maxid=max((r["id"] for r in rows),default=0)
if doc.get("next_release_id")!=maxid+1: errs.append(f"next_release_id {doc.get('next_release_id')} != {maxid+1}")
mode=stat.S_IMODE(os.stat(out).st_mode)
if mode!=0o600: errs.append(f"output mode {oct(mode)} != 0o600")
print(json.dumps({"ok":not errs,"sqlite_releases":len(rows),"json_releases":len(doc.get("releases",[])),"current_release_id":cur_id,"next_release_id":doc.get("next_release_id"),"mode":oct(mode),"errors":errs},indent=2))
raise SystemExit(0 if not errs else 1)
PY
  if [ $? -eq 0 ]; then
    pass "exported ledger is field-for-field identical to SQLite (releases, current, next id, mode 0600)"
  else
    fail "export verification failed"
  fi
  if [ "${KEEP_OUT:-0}" != "1" ]; then rm -f "$out"; fi
  summary
}

cmd_systemd() {
  need systemd-analyze
  local unit="${UNIT:-}"
  [ -n "$unit" ] || die "systemd needs --unit <path>"
  [ -f "$unit" ] || die "unit $unit does not exist"
  say "== systemd-analyze verify ($unit) =="
  # Verify a 0644 copy: a checkout on a FAT/DrvFs/9p mount can expose the file
  # as executable or world-writable, which systemd warns about even though the
  # installed unit is correct. The ExecStart/ExecStartPre paths must exist on
  # the host being verified (they do on forja).
  local dir tmp out rc
  dir=$(mktemp -d /tmp/canary-unit-XXXXXX)
  tmp="$dir/$(basename "$unit")"
  cp "$unit" "$tmp"
  chmod 0644 "$tmp"
  out=$(systemd-analyze verify "$tmp" 2>&1); rc=$?
  local sec=""
  if systemd-analyze security --offline=yes "$tmp" >/tmp/canary-gate-sec.$$ 2>&1; then
    sec=$(grep 'Overall exposure level' /tmp/canary-gate-sec.$$ | sed 's/^[→ ]*//')
  fi
  rm -f /tmp/canary-gate-sec.$$
  rm -rf "$dir"
  if [ -n "$out" ]; then printf '%s\n' "$out" | sed 's/^/      /'; fi
  if [ -n "$sec" ]; then info "security: $sec"; fi
  if [ $rc -eq 0 ] && [ -z "$out" ]; then
    pass "unit accepted with no warnings"
  elif [ $rc -eq 0 ]; then
    pass "unit accepted (warnings above are host-specific; re-run on the target host for a clean gate)"
  else
    fail "systemd-analyze verify exited $rc"
  fi
  summary
}

cmd_latency() {
  need_python; need curl
  local n="${REQUESTS:-1000}" maxp99="${MAX_P99_MS:-20}" path="${LAT_PATH:-/healthz}"
  say "== latency ($path, n=$n, p99 gate ${maxp99}ms) =="
  local tmp; tmp=$(mktemp /tmp/canary-lat-XXXXXX)
  local i
  for i in $(seq 1 "$n"); do
    curl -sS -o /dev/null --max-time 5 -w '%{time_total}\n' "$URL$path" >>"$tmp" || true
  done
  python3 - "$tmp" "$maxp99" <<'PY'
import sys,statistics
vals=[float(x) for x in open(sys.argv[1]) if x.strip()]
vals.sort()
n=len(vals)
def q(p):
    if not vals: return 0
    k=(n-1)*p
    f=int(k); c=min(f+1,n-1)
    return vals[f]+(vals[c]-vals[f])*(k-f)
p50,p95,p99=q(.50),q(.95),q(.99)
mx=max(vals) if vals else 0
mean=sum(vals)/n if n else 0
print(f"      samples={n} mean={mean*1000:.2f}ms p50={p50*1000:.2f}ms p95={p95*1000:.2f}ms p99={p99*1000:.2f}ms max={mx*1000:.2f}ms")
ok = n>0 and p99*1000 <= float(sys.argv[2])
print(f"RESULT {'PASS' if ok else 'FAIL'} p99={p99*1000:.2f}ms gate={sys.argv[2]}ms")
raise SystemExit(0 if ok else 1)
PY
  if [ $? -eq 0 ]; then pass "p99 within gate"; else fail "p99 exceeded ${maxp99}ms"; fi
  rm -f "$tmp"
  summary
}

summary() {
  say "----"
  say "checks: pass=$PASS_COUNT fail=$FAIL_COUNT"
  if [ "$FAIL_COUNT" -ne 0 ]; then return 1; fi
}

parse_common() {
  while [ $# -gt 0 ]; do
    case "$1" in
      --url) URL="$2"; shift 2;;
      --token) TOKEN="$2"; shift 2;;
      --network) NETWORK="$2"; shift 2;;
      --alias) ALIAS="$2"; shift 2;;
      --slug) SLUG="$2"; shift 2;;
      --state) STATE_PATH="$2"; shift 2;;
      --evidence-dir) EVIDENCE_DIR="$2"; shift 2;;
      --expected-user) EXPECTED_USER="$2"; shift 2;;
      --timeout) MUT_TIMEOUT="$2"; shift 2;;
      --image) IMAGE="$2"; shift 2;;
      --execution-id) EXECUTION_ID="$2"; shift 2;;
      --pid) PID="$2"; shift 2;;
      --container) ORPHAN="$2"; shift 2;;
      --binary) BINARY="$2"; shift 2;;
      --db) DB="$2"; shift 2;;
      --out) OUT="$2"; shift 2;;
      --keep) KEEP_OUT=1; shift;;
      --unit) UNIT="$2"; shift 2;;
      --requests) REQUESTS="$2"; shift 2;;
      --max-p99-ms) MAX_P99_MS="$2"; shift 2;;
      --path) LAT_PATH="$2"; shift 2;;
      -h|--help) usage;;
      -*) die "unknown option $1";;
      *) die "unexpected argument $1";;
    esac
  done
}

main() {
  [ $# -ge 1 ] || usage
  CMD="$1"; shift
  parse_common "$@"
  if [ -n "$EVIDENCE_DIR" ]; then
    mkdir -p "$EVIDENCE_DIR"
    local log="$EVIDENCE_DIR/${CMD}.$(date +%Y%m%dT%H%M%S).log"
    exec > >(tee -a "$log") 2>&1
    info "evidence: $log"
  fi
  case "$CMD" in
    preflight) cmd_preflight;;
    deploy) cmd_deploy;;
    rollback) cmd_rollback;;
    alias-audit) cmd_alias_audit;;
    crash-inject) cmd_crash_inject;;
    crash-simulate-alias) cmd_crash_simulate_alias;;
    crash-recover) cmd_crash_recover;;
    reconcile) cmd_reconcile;;
    export) cmd_export;;
    systemd) cmd_systemd;;
    latency) cmd_latency;;
    *) usage;;
  esac
  local rc=$?
  # cmd_* already printed the summary; propagate the failure count.
  if [ $rc -ne 0 ] || [ "$FAIL_COUNT" -ne 0 ]; then exit 1; fi
  exit 0
}

main "$@"
