# BLOCKED-HOST — steps that require the production host

Everything below is **blocked from this workspace by rule**: no SSH, no
production Docker daemon, no secrets, no other module. Each section is a
self-contained procedure to be executed by an operator on the host and pasted
back here as evidence.

Conventions:

- Run as root on the host that owns `10.62.91.2:18217`.
- `$TOKEN` is exported from the existing environment file; never echo it.
- Record every command's output; the return package is described in §10.
- Nothing here changes another service. The only production unit touched is
  `cloudif-production-homologation-executor.service`, and it is only replaced
  inside the window (T+3). Before the window the new unit/env are **staged**,
  never installed over the live Python ones (they share the same paths).
- `ENVFILE` below is the path used by the running Python unit today; adjust it
  if `systemctl cat` shows a different `EnvironmentFile=`.

```sh
ENVFILE=/etc/cloudif/production-homologation-executor.env
export TOKEN=$(sed -n 's/^CLOUDIF_PRODUCTION_HOMOLOGATION_TOKEN=//p' "$ENVFILE" | sed -n '1p')
[ -n "$TOKEN" ] || { echo "token not found in $ENVFILE" >&2; }
export CLOUDIF_PRODUCTION_HOMOLOGATION_TOKEN="$TOKEN"   # preflight reads this name
export BASE=http://10.62.91.2:18217
```

---

## 1. Preflight (read-only, 2 min)

```sh
cd /usr/local/lib/cloudif/production-homologation-executor
sh scripts/preflight.sh --base-url "$BASE" > /root/phe-preflight.txt 2>&1; cat /root/phe-preflight.txt
```

Expected: `preflight: no FAIL`. Review every `WARN`. Before the window the
unit check is expected to warn that `ExecStart` is not the Go binary yet; that
is the legacy Python unit. After the window it must show the Go binary and
`TimeoutStopUSec=210000000`.

```sh
ss -ltnp | grep 18217
docker network inspect cloudif-publications --format '{{range .Containers}}{{.Name}} {{end}}'
docker ps -a --filter name=cloudif-prod-h- --format '{{.Names}}	{{.Status}}'
sqlite3 --version
df -h /var/lib/cloudif
ls -ld /var/lib/cloudif/production-homologation
```

Record: the container currently owning the alias, the release id from
`/v1/status`, disk headroom, `sqlite3` version (needs >= 3.33), and that
`/var/lib/cloudif/production-homologation` exists (the unit's
`ReadWritePaths=` cannot create it).

---

## 2. Shadow, HTTP only (read-only, no Docker effect)

Purpose: run the Go binary next to Python and compare `GET` answers without
touching the alias.

```sh
install -d -m 0750 /var/lib/cloudif/production-homologation-shadow
install -m 0755 phe-linux-amd64 /usr/local/lib/cloudif/production-homologation-executor/production-homologation-executor-go
# Consistent snapshot: never copy only state.sqlite3 while Python is running
# in WAL mode (the sidecars may be needed). Use sqlite3 .backup.
sqlite3 /var/lib/cloudif/production-homologation/state.sqlite3 \
  ".backup '/root/phe-shadow.sqlite3'"
sqlite3 /root/phe-shadow.sqlite3 'PRAGMA integrity_check;'   # expect: ok
/usr/local/lib/cloudif/production-homologation-executor/production-homologation-executor-go \
  import-state --from /root/phe-shadow.sqlite3 \
  --to /var/lib/cloudif/production-homologation-shadow/state.json
jq '.current_release_id, (.releases|length)' /var/lib/cloudif/production-homologation-shadow/state.json
```

Create the shadow network even in HTTP-only mode, so an accidental deploy can
never reach the production network/alias. Then start the shadow on a parallel
port with a **different alias** and record its PID:

```sh
docker network create cloudif-publications-shadow 2>/dev/null || true
CLOUDIF_PRODUCTION_HOMOLOGATION_TOKEN="$TOKEN" \
CLOUDIF_HOMOLOGATION_BIND=10.62.91.2:18218 \
CLOUDIF_HOMOLOGATION_STATE_PATH=/var/lib/cloudif/production-homologation-shadow/state.json \
CLOUDIF_HOMOLOGATION_NETWORK=cloudif-publications-shadow \
CLOUDIF_HOMOLOGATION_ALIAS=cloudif-prod-homologation-shadow \
CLOUDIF_HOMOLOGATION_SHUTDOWN_TIMEOUT=180s \
  nohup /usr/local/lib/cloudif/production-homologation-executor/production-homologation-executor-go serve \
  >/var/log/phe-shadow.log 2>&1 &
echo $! > /run/phe-shadow.pid
sleep 1; kill -0 "$(cat /run/phe-shadow.pid)" && tail -n 5 /var/log/phe-shadow.log
```

Compare:

```sh
for u in /health /v1/status; do
  echo "== $u"
  curl -s -H "Authorization: Bearer $TOKEN" "$BASE$u"               > /tmp/py.json
  curl -s -H "Authorization: Bearer $TOKEN" "http://10.62.91.2:18218$u" > /tmp/go.json
  diff <(python3 -m json.tool /tmp/py.json) <(python3 -m json.tool /tmp/go.json) && echo "identical"
done
curl -s "$BASE/health" | sha256sum; curl -s http://10.62.91.2:18218/health | sha256sum
curl -s http://10.62.91.2:18218/readyz
curl -s http://10.62.91.2:18218/metrics | grep cloudif_state_releases
```

Expected: `/health` sha256 identical; `/v1/status` identical apart from
timestamps/`result_json` formatting if the Python row was written by an older
release; `/readyz` -> `{"ok":true}`; `cloudif_state_releases` equals the
imported count. The shadow log must contain `state loaded` with the imported
release count and must **not** contain `shutdown budget below deploy budget`.

Stop it with `kill "$(cat /run/phe-shadow.pid)"`, or keep it for the soak in
§4 (it has its own state file and network, so it is safe).

---

## 3. Shadow with Docker effects (separate network)

Only when a real deploy must be proven on the host **without** touching the
production alias. This creates a parallel network and containers.

```sh
docker network create cloudif-publications-shadow 2>/dev/null || true
docker run -d --name phe-shadow-alias-probe --network cloudif-publications-shadow alpine:3.20 sleep infinity
# candidate artifact: a real rootless image already present on the host, or the
# lab fixture (scripts/lab/healthserver) built locally:
#   docker build -t phe-shadow-artifact -f Dockerfile.health .
IMG=$(docker image inspect <artifact-image> --format '{{.Id}}')
```

Stop the HTTP-only shadow first (same port) and start the executor against the
shadow network on port 18218 with its own state:

```sh
[ -f /run/phe-shadow.pid ] && kill "$(cat /run/phe-shadow.pid)" 2>/dev/null || true
CLOUDIF_PRODUCTION_HOMOLOGATION_TOKEN="$TOKEN" \
CLOUDIF_HOMOLOGATION_BIND=10.62.91.2:18218 \
CLOUDIF_HOMOLOGATION_NETWORK=cloudif-publications-shadow \
CLOUDIF_HOMOLOGATION_ALIAS=cloudif-prod-homologation-shadow \
CLOUDIF_HOMOLOGATION_STATE_PATH=/var/lib/cloudif/production-homologation-shadow/state.json \
CLOUDIF_HOMOLOGATION_SHUTDOWN_TIMEOUT=180s \
  nohup /usr/local/lib/cloudif/production-homologation-executor/production-homologation-executor-go serve \
  >/var/log/phe-shadow-docker.log 2>&1 &
echo $! > /run/phe-shadow.pid
```

Deploy + rollback + replay (bash syntax; the helper uses bash substring):

```sh
E1=exe_$(od -An -N12 -tx1 /dev/urandom | tr -d ' \n')
E2=exe_$(od -An -N12 -tx1 /dev/urandom | tr -d ' \n')
RB=rbk_$(od -An -N12 -tx1 /dev/urandom | tr -d ' \n')
post() { curl -sS -o /tmp/out.json -w '%{http_code}\n' -X POST -H "Authorization: Bearer $TOKEN" --data-binary "$2" "http://10.62.91.2:18218$1"; cat /tmp/out.json; echo; }
post /v1/deploy   "{\"project_slug\":\"atalhos-cloudif-iff1860746\",\"artifact_image_id\":\"$IMG\",\"execution_id\":\"$E1\"}"
post /v1/deploy   "{\"project_slug\":\"atalhos-cloudif-iff1860746\",\"artifact_image_id\":\"$IMG\",\"execution_id\":\"$E2\"}"
post /v1/rollback "{\"project_slug\":\"atalhos-cloudif-iff1860746\",\"execution_id\":\"$RB\"}"
post /v1/deploy   "{\"project_slug\":\"atalhos-cloudif-iff1860746\",\"artifact_image_id\":\"$IMG\",\"execution_id\":\"$E1\"}"   # replay: idempotent:true
docker inspect -f '{{json .HostConfig.ReadonlyRootfs}} {{.Config.User}} {{json .HostConfig.CapDrop}}' "cloudif-prod-h-${E1: -12}"
docker inspect -f '{{json .NetworkSettings.Networks}}' "cloudif-prod-h-${E1: -12}" | python3 -c 'import json,sys; d=json.load(sys.stdin); print(d.get("cloudif-publications-shadow",{}).get("Aliases"))'
docker network inspect cloudif-publications-shadow --format '{{range .Containers}}{{.Name}} {{end}}'
```

Expected: deploy 200 with `rollback_ready` false then true; rollback 200
`2→1`; replay `idempotent:true` with **no** new container (`docker ps` count
unchanged); hardened flags exactly as in `CONTRACT.md` §5; alias on release 1.

Optional (recommended) full equivalence replay: copy the lab harness and run it
against the host's engine **on the shadow network**:

```sh
scripts/lab-real-docker.sh --legacy /root/cloudif-production-homologation-executor.py \
  --network cloudif-publications-shadow --work /root/phe-lab
```

It uses `--subnet 10.62.91.0/24`; if that /24 already exists on the host it
reuses it and binds the toolbox container to `10.62.91.2` — which is the
production address. Do **not** run it on the production host unless the
production address is free; use the lab host instead, or override
`--subnet` and the executors' `CLOUDIF_HOMOLOGATION_BIND` in a private copy.

---

## 4. 24 h soak

Two variants; pick one and let it run undisturbed.

### 4.1 Against the shadow instance (recommended for the first pass)

```sh
install -d -m 0750 /var/log/phe-soak
sh scripts/soak.sh --base-url http://10.62.91.2:18218 --duration 24h \
  --rate 5 --out /var/log/phe-soak/shadow --pid "$(cat /run/phe-shadow.pid)"
```

### 4.2 Against the production instance after cutover

```sh
sh scripts/soak.sh --duration 24h --rate 5 --out /var/log/phe-soak/prod
```

The script resolves the PID from the unit (`systemctl show -p MainPID`) or the
process table (`production-homologation-executor[-go] serve`), requires
`/proc/<pid>/status` to be readable, samples RSS every 10 s, captures the
baseline count of `cloudif-prod-h-*` containers before the run, and takes a
baseline-vs-final container count. It prints a progress line every 15 min and
writes `summary.md`, `requests.txt`, `rss.txt`, `latency-ms.txt`,
`containers-before.txt` and `containers-after.txt` to `--out`.

Pass criteria (enforced by exit code): at least 50 % of the expected request
count (`duration × rate`; override with `--min-achieved-pct`), `non-200 = 0`,
`p99 < 10 ms`, `RSS < 60 MiB`, and **no new** `cloudif-prod-h-*` containers
(`--allowed-new-containers 0` default). It fails if no requests or no RSS
samples were recorded, so a wrong PID or a stale `.stop` cannot produce a false
PASS.

If the soak runs on a lab container instead of systemd, pass `--pid`
explicitly (`pgrep -f 'phe serve'`) or `--pid 1` when the executor is PID 1 of a
container.

Deploy churn during the soak (optional, lab only): every 10 min run
`scripts/rollback-drill.sh` against the shadow base URL with
`--network cloudif-publications-shadow --alias cloudif-prod-homologation-shadow`;
it adds two releases and rolls back. Pass `--allowed-new-containers 2` to the
soak in that mode (each drill leaves one new running candidate container).
Do not do this on production during a frozen window.

---

## 5. systemd: stage before the window, apply inside it

The Go unit and the Python unit share the same unit name and the same env file
path. **Installing them before the window would overwrite the live Python unit
and env file.** Before the window only the binary, docs, scripts and a staged
copy of unit/env are placed; the live files are backed up and replaced at T+3.

### 5.1 Pre-window staging (safe, read-only for the running Python unit)

```sh
REPO=/path/to/production-homologation-executor   # checkout with phe-linux-amd64
install -d -m 0755 /usr/local/lib/cloudif/production-homologation-executor/docs \
  /usr/local/lib/cloudif/production-homologation-executor/scripts
install -m 0755 "$REPO/phe-linux-amd64" /usr/local/lib/cloudif/production-homologation-executor/production-homologation-executor
install -m 0644 "$REPO"/CONTRACT.md "$REPO"/MIGRATION.md "$REPO"/CUTOVER.md \
  "$REPO"/BLOCKED-HOST.md "$REPO"/VALIDATION.md "$REPO"/STATUS.md \
  /usr/local/lib/cloudif/production-homologation-executor/docs/
install -m 0755 "$REPO"/scripts/preflight.sh "$REPO"/scripts/soak.sh \
  "$REPO"/scripts/rollback-drill.sh \
  /usr/local/lib/cloudif/production-homologation-executor/scripts/
install -d -m 0700 /root/phe-stage
install -m 0644 "$REPO/deploy/cloudif-production-homologation-executor.service" /root/phe-stage/
```

Build the staged env file from the **existing token** without printing it:

```sh
umask 077
token=$(sed -n 's/^CLOUDIF_PRODUCTION_HOMOLOGATION_TOKEN=//p' "$ENVFILE" | sed -n '1p')
[ -n "$token" ] || { echo "token not found in $ENVFILE" >&2; exit 1; }
{
  printf 'CLOUDIF_PRODUCTION_HOMOLOGATION_TOKEN=%s\n' "$token"
  cat <<'ENV'
CLOUDIF_HOMOLOGATION_SHUTDOWN_TIMEOUT=180s
# CLOUDIF_HOMOLOGATION_BIND=10.62.91.2:18217
# CLOUDIF_HOMOLOGATION_STATE_PATH=/var/lib/cloudif/production-homologation/state.json
ENV
} > /root/phe-stage/production-homologation-executor.env
chmod 0600 /root/phe-stage/production-homologation-executor.env
unset token
sha256sum "$REPO/deploy/cloudif-production-homologation-executor.service" /root/phe-stage/*.service
```

Verify the staged unit. This is the `unit aplicada` verification gate that can
be closed before the window; it does not load or restart anything:

```sh
systemd-analyze verify /root/phe-stage/cloudif-production-homologation-executor.service
grep -E '^(TimeoutStopSec|KillMode|Environment|ExecStart)=' /root/phe-stage/cloudif-production-homologation-executor.service
```

`systemd-analyze verify` must print nothing. Expected values:
`TimeoutStopSec=210s`, `KillMode=mixed`; `TimeoutStopUSec` after install is
`210000000`, i.e. `210 s > SHUTDOWN_TIMEOUT (180 s) >= DEPLOY_TIMEOUT (180 s)`.

### 5.2 Apply inside the window (T+3, only after Python is stopped and state imported)

```sh
install -d -m 0700 /root/phe-backup
cp -a "$(systemctl show cloudif-production-homologation-executor -p FragmentPath --value)" /root/phe-backup/
for d in $(systemctl show cloudif-production-homologation-executor -p DropInPaths --value); do
  [ -n "$d" ] && cp -a --parents "$d" /root/phe-backup/
done
cp -a "$ENVFILE" /root/phe-backup/
systemctl cat cloudif-production-homologation-executor > /root/phe-backup/unit.cat.before
install -m 0644 /root/phe-stage/cloudif-production-homologation-executor.service \
  /etc/systemd/system/cloudif-production-homologation-executor.service
install -m 0600 /root/phe-stage/production-homologation-executor.env "$ENVFILE"
systemctl daemon-reload
systemd-analyze verify /etc/systemd/system/cloudif-production-homologation-executor.service
systemctl show cloudif-production-homologation-executor -p TimeoutStopUSec -p ExecStart
```

`TimeoutStopUSec=210000000` and `ExecStart` must point at the Go binary. Then:

```sh
systemctl start cloudif-production-homologation-executor
systemctl status cloudif-production-homologation-executor --no-pager
journalctl -u cloudif-production-homologation-executor -n 30 --no-pager
```

Must contain `state loaded` with the imported count and must **not** contain
`shutdown budget below deploy budget` (use the log wording as printed by the
binary).

### 5.3 Prove that a stop waits for an in-flight deploy (pre-window, on shadow)

Run this against the shadow process on port 18218; **never** use
`systemctl show ... MainPID` here before the cutover — that returns the live
Python PID. Use the shadow PID file and a deliberately slow `docker create`
shim so the deploy lasts ~29 s (longer than the old 20 s default budget):

```sh
cat > /root/phe-stage/slow-docker <<'SH'
#!/bin/sh
[ "${1:-}" = "create" ] && sleep 25
exec /usr/bin/docker "$@"
SH
chmod 0700 /root/phe-stage/slow-docker
```

```sh
[ -f /run/phe-shadow.pid ] && kill "$(cat /run/phe-shadow.pid)" 2>/dev/null || true
CLOUDIF_PRODUCTION_HOMOLOGATION_TOKEN="$TOKEN" \
CLOUDIF_HOMOLOGATION_BIND=10.62.91.2:18218 \
CLOUDIF_HOMOLOGATION_NETWORK=cloudif-publications-shadow \
CLOUDIF_HOMOLOGATION_ALIAS=cloudif-prod-homologation-shadow \
CLOUDIF_HOMOLOGATION_STATE_PATH=/var/lib/cloudif/production-homologation-shadow/state.json \
CLOUDIF_HOMOLOGATION_SHUTDOWN_TIMEOUT=180s \
CLOUDIF_HOMOLOGATION_DOCKER_BIN=/root/phe-stage/slow-docker \
  nohup /usr/local/lib/cloudif/production-homologation-executor/production-homologation-executor-go serve \
  >/var/log/phe-shadow-stop.log 2>&1 &
echo $! > /run/phe-shadow.pid
sleep 1
EXP=exe_$(od -An -N12 -tx1 /dev/urandom | tr -d ' \n')
PID=$(cat /run/phe-shadow.pid)
( sleep 2; kill -TERM "$PID" ) &
START=$(date +%s)
curl -sS -m 300 -o /tmp/deploy.json -w 'deploy=%{http_code}\n' -X POST \
  -H "Authorization: Bearer $TOKEN" \
  --data-binary "{\"project_slug\":\"atalhos-cloudif-iff1860746\",\"artifact_image_id\":\"$IMG\",\"execution_id\":\"$EXP\"}" \
  http://10.62.91.2:18218/v1/deploy
echo "elapsed=$(( $(date +%s) - START ))s"
tail -n 10 /var/log/phe-shadow-stop.log
jq -c '{release_id,idempotent,rollback_ready}' /tmp/deploy.json 2>/dev/null || cat /tmp/deploy.json
```

Expected with `SHUTDOWN_TIMEOUT=180s`: the deploy answers 200 (~29 s), the
state file contains the new release, and the process exits after the deploy
finished. With `SHUTDOWN_TIMEOUT=20s` the same test answers an empty reply, no
state is written and a `cloudif-prod-h-*` container is left behind — the
failure mode the unit's `TimeoutStopSec=210s` plus env 180 s prevents. Record:
elapsed, deploy code, tail, `docker ps -a | grep cloudif-prod-h-`. Also record
the empty `systemd-analyze verify` output from §5.1 and
`systemctl show -p TimeoutStopUSec` after install (T+3).

---

## 6. Real state import (read-only over a copy)

```sh
sqlite3 /var/lib/cloudif/production-homologation/state.sqlite3 \
  ".backup '/root/phe-import.sqlite3'"
sqlite3 /root/phe-import.sqlite3 'PRAGMA integrity_check;'   # expect: ok
/usr/local/lib/cloudif/production-homologation-executor/production-homologation-executor \
  import-state --from /root/phe-import.sqlite3 \
  --to /root/phe-import.state.json --force
jq -c '{version,current_release_id,n:(.releases|length),statuses:[.releases[].status]}' /root/phe-import.state.json
curl -s -H "Authorization: Bearer $TOKEN" "$BASE/v1/status" \
  | python3 -c 'import json,sys; d=json.load(sys.stdin); print("python current:", d["current"]["id"] if d["current"] else None, "history:", len(d["history"]))'
sqlite3 -readonly -json /root/phe-import.sqlite3 \
  "select id,execution_id,status,previous_release_id,health_sha256 from releases order by id" | jq -c .
```

Reconcile by hand: `current_release_id` must equal the Python `current.id`;
`id` order and `status` must match the SQLite rows; `result` must be a JSON
object with the deploy payload of that release.

Also test WAL handling (production uses WAL):

```sh
sqlite3 /root/phe-import.sqlite3 'PRAGMA wal_checkpoint(TRUNCATE);'   # on the copy
/usr/local/lib/cloudif/production-homologation-executor/production-homologation-executor \
  import-state --from /root/phe-import.sqlite3 --to /root/phe-import.state.json --force
```

Expected: same output as before, no `no such table` error. Never copy only
`state.sqlite3` while Python is running; `.backup` (or a copy with both WAL
sidecars after Python is stopped) is required.

---

## 7. Cutover execution

Follow `CUTOVER.md` §5. The commands are (T+0/T+1 after stopping Python):

```sh
# T-0 stop Python
systemctl stop cloudif-production-homologation-executor
# T+0/T+1 final consistent copy AFTER the stop, then import (never the live file)
sqlite3 /var/lib/cloudif/production-homologation/state.sqlite3 \
  ".backup '/root/phe-cutover.sqlite3'"
sqlite3 /root/phe-cutover.sqlite3 'PRAGMA integrity_check;'
sha256sum /root/phe-cutover.sqlite3 /var/lib/cloudif/production-homologation/state.sqlite3*
install -d -m 0750 /var/lib/cloudif/production-homologation
[ -e /var/lib/cloudif/production-homologation/state.json ] && \
  cp -a /var/lib/cloudif/production-homologation/state.json \
        "/root/phe-backup/state.json.pre-$(date +%s)"
/usr/local/lib/cloudif/production-homologation-executor/production-homologation-executor \
  import-state --from /root/phe-cutover.sqlite3 \
  --to /var/lib/cloudif/production-homologation/state.json --force
jq '.current_release_id, (.releases|length)' /var/lib/cloudif/production-homologation/state.json
# T+3 backup + install staged unit/env, T+5 start (§5.2)
# T+5 verify (CUTOVER.md §5.1)
curl -s "$BASE/health"; curl -s "$BASE/readyz"
curl -s -H "Authorization: Bearer $TOKEN" "$BASE/v1/status" | head -c 200
curl -s "$BASE/metrics" | grep cloudif_state_releases
# T+10 replay the last execution id
LAST=$(curl -s -H "Authorization: Bearer $TOKEN" "$BASE/v1/status" | python3 -c 'import json,sys; print(json.load(sys.stdin)["history"][0]["execution_id"])')
LASTIMG=$(curl -s -H "Authorization: Bearer $TOKEN" "$BASE/v1/status" | python3 -c 'import json,sys; print(json.load(sys.stdin)["history"][0]["image_id"])')
curl -s -o /tmp/replay.json -w '%{http_code}\n' -X POST -H "Authorization: Bearer $TOKEN" \
  --data-binary "{\"project_slug\":\"atalhos-cloudif-iff1860746\",\"artifact_image_id\":\"$LASTIMG\",\"execution_id\":\"$LAST\"}" \
  "$BASE/v1/deploy"
jq -c '{idempotent,release_id}' /tmp/replay.json
docker ps --filter name=cloudif-prod-h- --format '{{.Names}}' | wc -l
```

Compare `current_release_id` from the imported JSON with the `current.id`
captured at T-15 (`CUTOVER.md` §7). If a deploy happened between T-15 and
T-0 the final post-stop `.backup` is authoritative; record both ids.

---

## 8. Rollback drill and rollback

Drill (mutates the log; windowed, or run on the shadow instance). On the
shadow instance pass the shadow network/alias so the Docker assertions check
the right network:

```sh
# shadow
sh scripts/rollback-drill.sh --base-url http://10.62.91.2:18218 \
  --image "$IMG" --network cloudif-publications-shadow \
  --alias cloudif-prod-homologation-shadow
# production requires the extra flag and the CURRENT image id, deliberately:
CURIMG=$(curl -s -H "Authorization: Bearer $TOKEN" "$BASE/v1/status" \
  | python3 -c 'import json,sys; print(json.load(sys.stdin)["current"]["image_id"])')
sh scripts/rollback-drill.sh --base-url "$BASE" --image "$CURIMG" --token "$TOKEN" --allow-production
```

The script refuses production without `--allow-production` and refuses an
`--image` that differs from the live `current.image_id` (otherwise a "drill"
would swap the served artifact; override only with `--allow-image-change`).
It verifies the alias owner with `docker inspect` before/after each switch,
replays the first release (`idempotent:true`, no new container), and reports
the before/after current id. It adds two releases and leaves the pointer on the
first drill release (same image on production).

Full rollback to Python: `CUTOVER.md` §6 L0–L4, verbatim. Verify with:

```sh
systemctl is-active cloudif-production-homologation-executor
curl -s "$BASE/health"
curl -s -H "Authorization: Bearer $TOKEN" "$BASE/v1/status" | head -c 200
docker network inspect cloudif-publications --format '{{range .Containers}}{{.Name}} {{end}}'
```

---

## 9. If something is wrong

| Symptom | Check | Action |
|---|---|---|
| `listen 10.62.91.2:18217: address already in use` | `ss -ltnp \| grep 18217` | the Python unit is still up; stop it first |
| `state ...: unsupported state version` | `jq .version state.json` | wrong file (must be 1); restore `/root/phe-import.state.json` or re-import the post-stop copy |
| `/readyz` 503 `not_ready` | `journalctl -u ...` | state unreadable or Docker unreachable; fix before routing |
| every deploy 502 `operation_failed` | `journalctl` internal code | `candidate_smoke_failed` -> artifact not listening within 2 s (G14); `docker_*` -> daemon |
| deploy 400 `image_not_found` while the image exists | `docker image inspect <id>` | daemon permission/socket; Python would answer the same |
| alias empty after an interrupted stop | `docker network inspect cloudif-publications` | `CUTOVER.md` §6 L2 |
| preflight says alias not attached while `docker inspect` shows it | check script version | fixed: inspects each container's `NetworkSettings.Networks` aliases, not `docker network inspect .Containers` names |

---

## 10. Evidence to return

```sh
tar -czf /root/phe-evidence-$(date +%Y%m%d).tgz \
  /root/phe-preflight.txt \
  /var/log/phe-soak/*/summary.md \
  /var/log/phe-soak/*/rss.txt \
  /var/log/phe-soak/*/containers-before.txt \
  /var/log/phe-soak/*/containers-after.txt \
  /root/phe-import.state.json \
  /root/phe-status.before.json \
  /root/phe-lab/out/diff-report.txt \
  /root/phe-unit.before \
  /root/phe-backup/unit.cat.before
sha256sum /root/phe-evidence-*.tgz
journalctl -u cloudif-production-homologation-executor --since '-24h' --no-pager > /root/phe-journal.txt
sha256sum /root/phe-journal.txt
```

Paste back: the `preflight` output, the staged `systemd-analyze verify` output,
the side-by-side `diff-report.txt`, the soak `summary.md`, the drill output,
`systemctl show -p TimeoutStopUSec`, and the two sha256 sums above.
