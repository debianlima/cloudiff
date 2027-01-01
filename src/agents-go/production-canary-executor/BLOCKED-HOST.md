# BLOCKED-HOST — production gates that must run on forja

The migration subagent that produced this document had **no SSH and no
production access by mandate**. Everything that can be proven off-host is
proven and recorded in `STATUS.md`, `VALIDATION.md` §7 and
`deploy/evidence/2026-12-14-wsl2/`. This file is the exact, copy-paste procedure
for the gates that can only run on **forja (10.62.91.2)**.

Nothing here is optional. Do not lift the deploy freeze until every section has
an attached transcript and a checked box.

**Artifact note (2026-12-14 evening):** the prior WSL2 evidence was produced
with sha256 `902ea2cc…`. The evening fixes (reconcile apply/alias ordering and
executor compensation detach-before-connect) produced the current artifact
sha256 `4921abf4…` (7 258 274 bytes), which has local gofmt/vet/test/race/build
evidence only in `deploy/evidence/2026-12-14-fix-apply-alias/`. Every gate below
must be executed against the fixed artifact; no real-Docker run of the fixed
artifact exists yet.

---

## 0. What is blocked, and why

| Gate | Why it cannot run here | Where the command is |
|---|---|---|
| G1 real image on forja's daemon | No SSH; the local daemon used a fixture image | §2 |
| G2 rootless/read-only of the real container | Needs forja's image + daemon | §3 |
| G3 `kill -9`/orphan on forja | Mutates the production host (deliberate, in a freeze) | §4 |
| G4 export of the real SQLite | Production data, excluded | §5 |
| G5 systemd unit on forja | Needs forja's systemd and users | §6 |
| G6 p99 on the target host | Needs forja's CPU/kernel, not WSL2 | §7 |
| G7 rollback rehearsal | Changes production, excluded | §8 |
| Cutover itself | Changes production, excluded | §9 → `CUTOVER.md` |

Common environment for all sections:

```bash
# run as root on forja
export RELEASE=/srv/cloudif/app-releases/production-canary-<version>   # Go release staged in CUTOVER.md §5
export GATE="$RELEASE/scripts/host-gate.sh"
export EVID=/var/backups/cloudif/evidence
export DB=/var/lib/cloudif/production-canary/state.sqlite3
export URL=http://10.62.91.2:18219
set -a; . /etc/cloudif/production-canary.env; set +a
export CLOUDIF_GATE_TOKEN="$CLOUDIF_PRODUCTION_CANARY_TOKEN"
export CLOUDIF_GATE_URL="$URL"
export CLOUDIF_GATE_STATE=/var/lib/cloudif/production-canary/state.json
export CLOUDIF_GATE_EVIDENCE="$EVID"
```

Order matters:

- **before the swap, after `CUTOVER.md` §5 stages `$RELEASE`:** §5 (export) and
  §6 (unit verify);
- **after `CUTOVER.md` §7 starts the Go unit, with the freeze still held:**
  §1 (preflight), §2, §3, §4, §7, §8;
- §9 is the cutover flow itself.

Never `echo "$CLOUDIF_PRODUCTION_CANARY_TOKEN"`; the commands below only pass it
to `curl` through the environment. Do not run `docker system prune`, do not
remove the `cloudif-production-canary` network, and do not touch containers that
lack the `org.cloudiff.kind=production-canary` label.

---

## 1. Preflight (after the Go unit starts)

```bash
mkdir -p "$EVID"
docker version --format 'server={{.Server.Version}} os={{.OperatingSystem}}'
docker network inspect cloudif-production-canary --format '{{.Name}} {{.Driver}}'
ls -l /srv/cloudif/app-pointers/production-canary-executor-current
sha256sum "$RELEASE/bin/cloudiff-production-canary"

bash "$GATE" preflight --binary "$RELEASE/bin/cloudiff-production-canary"
```

**Expected:** daemon reachable; network exists; binary is a static ELF 64-bit
x86-64; `/healthz` 200; `/readyz` `{"docker":"ok","state":"ok"}`; `/v1/status`
200 with the token. **Abort** on any FAIL. Attach `$EVID/preflight.*.log`.

---

## 2. G1 — real Docker deploy (the effect path)

Pick a **rootless** release-candidate image whose response body differs from the
current release (`image_not_rootless` and `canary_content_not_distinct` are
fail-closed gates, so both mistakes stop before the alias). Never use a tag in
the request: the contract requires `sha256:<64 hex>`.

```bash
IMAGE=$(docker image inspect <registry>/<image>:<tag> --format '{{.Id}}')
docker image inspect "$IMAGE" --format 'User={{.Config.User}} Id={{.Id}}'
# User must not be "", "0" or "root"

bash "$GATE" deploy --image "$IMAGE"
```

**Expected (all asserted):**

- HTTP 200, `atomic_switch:true`, `post_switch_smoke.status:200`;
- `container_name = cloudif-prod-canary-<last 10 of execution_id>`;
- `/v1/status.current.id` equals `release_id`;
- exactly one container holds `cloudif-prod-canary`.

If this is the first Go deploy after export, also confirm the release number
continues from the exported `current_release_id` (no restart at 1).

**Abort criteria:** non-200, `atomic_switch:false`, smoke not 200, more than one
alias holder, or a release id that ignores the exported ledger. Run
`bash "$GATE" alias-audit` before any retry.

---

## 3. G2 — the container is really rootless and read-only

`deploy` already runs these assertions; this section is the manual proof to
attach to the change record.

```bash
NAME=$(curl -sS -H "Authorization: Bearer $CLOUDIF_PRODUCTION_CANARY_TOKEN" "$URL/v1/status" \
  | python3 -c 'import json,sys;print(json.load(sys.stdin)["current"]["container_name"])')

docker inspect "$NAME" --format \
'User={{.Config.User}}
ReadonlyRootfs={{.HostConfig.ReadonlyRootfs}}
CapDrop={{json .HostConfig.CapDrop}}
SecurityOpt={{json .HostConfig.SecurityOpt}}
Memory={{.HostConfig.Memory}}
PidsLimit={{.HostConfig.PidsLimit}}
Tmpfs={{json .HostConfig.Tmpfs}}
Privileged={{.HostConfig.Privileged}}
PortBindings={{json .HostConfig.PortBindings}}
Aliases={{json (index .NetworkSettings.Networks "cloudif-production-canary").Aliases}}'

PID=$(docker inspect "$NAME" --format '{{.State.Pid}}')
grep -E '^(Name|Uid|Gid):' "/proc/$PID/status"
```

**Expected:**

```
User=65532:65532
ReadonlyRootfs=true
CapDrop=["ALL"]
SecurityOpt=["no-new-privileges"]
Memory=134217728
PidsLimit=128
Tmpfs={"/tmp":"rw,noexec,nosuid,size=16m,mode=1777"}
Privileged=false
PortBindings={}
Aliases=["cloudif-prod-canary"]
Uid:	65532	65532	65532	65532
```

The runtime UID line is the proof that the `--user` flag was enforced, not just
recorded. If the real image needs a different non-root UID, the executor still
forces 65532 on the container; the image's `Config.User` only has to be non-root.

Optional but recommended: add the fixture probe only on staging, never on the
production image.

**Abort** if any value differs. A writable rootfs or extra capability is a
production defect regardless of the HTTP contract.

---

## 4. G3 — `kill -9` / orphan / stale alias on forja

Run this **before** the freeze is lifted and before the service carries
production traffic. It deliberately kills the service; systemd's
`Restart=on-failure` may restart it, so stop it first and use a drop-in to widen
the settle window.

```bash
systemctl stop cloudif-production-canary-executor

install -d -o root -g root -m 0755 /etc/systemd/system/cloudif-production-canary-executor.service.d
cat >/etc/systemd/system/cloudif-production-canary-executor.service.d/90-gate-settle.conf <<'EOF'
[Service]
Environment=CLOUDIF_PRODUCTION_CANARY_SETTLE_DELAY=10s
Restart=no
EOF
systemctl daemon-reload
systemctl start cloudif-production-canary-executor
sleep 1
PID=$(systemctl show -p MainPID --value cloudif-production-canary-executor)
echo "executor pid=$PID"
curl -sS "$URL/readyz"

# choose an image whose body differs from the current release
IMAGE2=$(docker image inspect <other-rootless-image> --format '{{.Id}}')
bash "$GATE" crash-inject --image "$IMAGE2" --pid "$PID"

read -r EID ORPHAN < "$EVID/crash.txt"
echo "crashed execution=$EID orphan=$ORPHAN"

# worst case: the crash landed after the alias connect
bash "$GATE" crash-simulate-alias --container "$ORPHAN"

# restore the normal settle; ExecStartPre reconciles before serving
rm -f /etc/systemd/system/cloudif-production-canary-executor.service.d/90-gate-settle.conf
systemctl daemon-reload
systemctl restart cloudif-production-canary-executor
journalctl -u cloudif-production-canary-executor -n 30 --no-pager

bash "$GATE" reconcile --binary /srv/cloudif/app-pointers/production-canary-executor-current/bin/cloudiff-production-canary
bash "$GATE" alias-audit

# retry the killed id: must be a fresh 200, not an idempotent replay
bash "$GATE" crash-recover --execution-id "$EID" --image "$IMAGE2"
bash "$GATE" alias-audit
```

**Expected sequence:**

1. `crash-inject`: `PASS ledger has no row…`, `PASS ledger current unchanged…`,
   `PASS orphan carries org.cloudiff.execution-id=…`.
2. `crash-simulate-alias`: `split-brain reproduced: 2 alias holders`.
3. `reconcile`: one `remove_orphan_container` action, `applied=1 errors=0`
   (or a no-op if the restart's `ExecStartPre` already removed it).
4. `alias-audit`: exactly one holder (the ledger current).
5. `crash-recover`: 200, `idempotent:false`, new `release_id`, one holder.

**Abort** if the ledger gained a row for the killed id, the current moved, more
than one alias holder survives reconcile, or the retry is a replay. Restore the
Python unit (`CUTOVER.md` §12) and keep the freeze.

The gate calls `reconcile` with `-min-age 0s` because it runs before any new
deploy; for a live manual reconcile set `RECONCILE_MIN_AGE=10m` so an in-flight
container is protected.

Note: the reconciler's safety rules are deliberate — empty/missing ledger,
missing/stopped current, or no current release produce **reports only**, never
alias movement or deletions. If you see `status=empty_ledger` on forja, the
export was not installed; stop and fix §5.

---

## 5. G4 — export the real SQLite and prove parity

```bash
# 1. integrity + backup (read-only)
sqlite3 "$DB" 'pragma integrity_check;'
install -d -o root -g root -m 0700 /var/backups/cloudif
BACKUP=/var/backups/cloudif/production-canary-$(date +%Y%m%dT%H%M%S).sqlite3
sqlite3 "$DB" ".backup '$BACKUP'"
sha256sum "$BACKUP" | tee "$EVID/sqlite-backup.sha256"

# 2. read-only export to a temp file
TMP=/tmp/production-canary-state.$$.json
python3 "$RELEASE/scripts/export-sqlite-state.py" \
  --db "$DB" --out "$TMP"

# 3. field-for-field parity gate (also checks current/next/mode); --keep
#    preserves the verified file so it is the one installed below
bash "$GATE" export --db "$DB" --out "$TMP" --keep --evidence-dir "$EVID"

# 4. install as the service ledger
install -o cloudiff-canary -g cloudiff-canary -m 0600 "$TMP" \
  /var/lib/cloudif/production-canary/state.json
rm -f "$TMP"
python3 -c 'import json;d=json.load(open("/var/lib/cloudif/production-canary/state.json"));print("releases",len(d["releases"]),"current",d["current_release_id"],"next",d["next_release_id"])'
```

**Expected:** `pragma integrity_check` = `ok`; parity gate prints
`"ok": true` with `sqlite_releases == json_releases`, the same
`current_release_id`, `next_release_id = max(id)+1`, `mode 0o600`.

**Abort** on any mismatch. Never hand-edit `state.json`; re-export from the
untouched SQLite backup instead.

---

## 6. G5 — systemd on forja

```bash
systemd-analyze verify /etc/systemd/system/cloudif-production-canary-executor.service
systemd-analyze security --no-pager cloudif-production-canary-executor.service | tail -20
systemctl cat cloudif-production-canary-executor | sed -n '1,45p'
```

**Expected:** `verify` exits 0 with no output; `security` shows the hardened
profile (no `CAP_*`, `ProtectSystem=strict`, `MemoryDenyWriteExecute=yes`,
`RestrictAddressFamilies=AF_INET AF_INET6 AF_UNIX`, IP allowlist preserved).
`systemctl cat` must show `ExecStartPre=… -reconcile -apply -min-age 0s` and
`ExecStart=…/bin/cloudiff-production-canary`.

Attach the `verify` output and the `security` tail to `$EVID`. A warning-free
`verify` is the gate; a high `security` exposure score is a review item, not an
excuse to remove hardening.

---

## 7. G6 — p99 `/healthz` on the target host

Run on forja, against the real bind, with the service otherwise idle (then
repeat under normal load if possible):

```bash
bash "$GATE" latency --requests 2000 --max-p99-ms 20 --path /healthz
```

**Expected:** `RESULT PASS p99=<x>ms gate=20ms`, with p99 ≤ 20 ms. The command
measures end-to-end curl latency (client overhead included), so it is
conservative.

If Prometheus already scrapes the executor, cross-check:

```promql
histogram_quantile(0.99,
  sum(rate(cloudiff_executor_request_duration_seconds_bucket{op="health"}[5m])) by (le))
```

(`/health` and `/healthz` share `op="health"`.) Attach the command output and the
query result/time range. **Abort** if p99 > 20 ms sustained; do not "fix" it by
removing the freshness of the measurement.

---

## 8. G7 — rollback rehearsal on forja

Two different rollbacks must be distinguished and both recorded.

### 8.1 Alias rollback (safe, required)

```bash
bash "$GATE" rollback
bash "$GATE" alias-audit
```

Expected: `status=rolled_back`, `from_release_id`/`to_release_id` correct,
`/v1/status.current` is the previous release, exactly one alias holder, both
containers still rootless/read-only.

### 8.2 Binary rollback to Python (decision, not a routine step)

Only fully faithful before the first Go-created release. After the controlled
deploy, a binary rollback loses that release from SQLite; record the gap and
choose one of the options in `CUTOVER.md` §12. Commands:

```bash
systemctl stop cloudif-production-canary-executor
cp -a /var/backups/cloudif/cloudif-production-canary-executor.service.python \
      /etc/systemd/system/cloudif-production-canary-executor.service
ln -sfn /srv/cloudif/app-releases/production-canary-<python-release> \
       /srv/cloudif/app-pointers/production-canary-executor-current
systemctl daemon-reload
systemctl restart cloudif-production-canary-executor
curl -sS "$URL/health"
```

Record: the Python release path, whether any Go release existed at rollback
time, and the chosen handling (re-create / restore SQLite / fix forward).

**Do not** run both executors against the alias simultaneously.

---

## 9. Cutover (not an extra gate)

Follow `CUTOVER.md` §4–§11 in order. The gate scripts are the same ones used in
§2–§8; `host-gate.sh deploy` is the controlled `can_…` deploy, and
`host-gate.sh latency` is the target-host measurement.

Minimum evidence bundle for the change record:

```
$EVID/preflight.*.log
$EVID/deploy.*.log                 # real image, all runtime assertions
$EVID/rollback.*.log
$EVID/alias-audit.*.log
$EVID/export.*.log
$EVID/systemd.*.log
$EVID/latency.*.log
$EVID/crash-inject.*.log
$EVID/crash-simulate-alias.*.log
$EVID/reconcile.*.log
$EVID/crash-recover.*.log
$EVID/sqlite-backup.sha256
$EVID/crash.txt
sha256sum of the installed binary
```

---

## 10. Definition of done

- [ ] §1 preflight attached, all PASS (after the Go unit starts).
- [ ] §2 real-image deploy: 200, exact flags, one alias holder, ledger continues.
- [ ] §3 runtime UID 65532 + `ReadonlyRootfs=true` + caps/tmpfs/no-ports.
- [ ] §4 kill -9: no ledger row, labeled orphan, reconcile, one holder, retry 200.
- [ ] §5 export parity `ok:true`, backup sha256 recorded, state installed 0600.
- [ ] §6 `systemd-analyze verify` clean on forja.
- [ ] §7 p99 ≤ 20 ms on forja (command and/or Prometheus).
- [ ] §8 API rollback rehearsed; binary rollback decision recorded.
- [ ] §9 `CUTOVER.md` checklist complete, freeze lifted in writing.

Any unchecked box means **NO-GO**. The code is ready; the production host is
not proven until these commands have run there.
