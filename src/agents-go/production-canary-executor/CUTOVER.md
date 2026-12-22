# CUTOVER — production-canary-executor (Python → Go)

Operational runbook for moving `forja:10.62.91.2:18219` from
`cloudif-production-canary-executor.py` to the Go binary without changing the
wire contract (`CONTRACT.md`).

**Current gate state (2026-12-14 evening):** local gates on the fixed artifact
`4921abf4…` are **PASS** (`deploy/evidence/2026-12-14-fix-apply-alias/`). The
earlier real-Docker gate (`deploy/evidence/2026-12-14-wsl2/`, `STATUS.md`,
`VALIDATION.md` §7) was run on the **pre-fix** artifact `902ea2cc…`; the fixed
artifact must pass the real-Docker gate again (WSL2 `self-test.sh` or
`BLOCKED-HOST.md` §2–§4/§7–§8) before cutover. The remaining steps are
**host-specific** (forja's real image, production SQLite, systemd install,
production p99 and the cutover itself). They are listed with exact commands in
**`BLOCKED-HOST.md`**.

Do not start this runbook until every box in §2 is checked. The canary executor
moves the production network alias; a mistake is visible to whatever consumes
`cloudif-prod-canary`.

---

## 1. Gate matrix

| # | Gate | Off-host evidence | Host execution | Blocking? |
|---|---|---|---|---|
| G1 | Real Docker deploy (create/start/connect/smoke) | PASS — real daemon, 2 releases + rollback | `BLOCKED-HOST.md` §2 with the real image | yes |
| G2 | Container rootless / read-only | PASS — `Config.User=65532:65532`, runtime UID 65532, `ReadonlyRootfs=true`, `CapDrop=["ALL"]`, `no-new-privileges`, memory/pids/tmpfs; runtime probe proves `/` is not writable and `/tmp` is | `BLOCKED-HOST.md` §3 | yes |
| G3 | Crash / orphan recovery (`kill -9`) | PASS — orphan labeled, no ledger row, current preserved, stale alias reproduced, reconciler repaired, same `execution_id` retried | `BLOCKED-HOST.md` §4 | yes |
| G4 | SQLite → JSON export parity | PASS — 3-release ledger field-for-field identical, `current`/`next`/mode 0600 | `BLOCKED-HOST.md` §5 against the real DB | yes |
| G5 | `systemd-analyze verify` | PASS — unit accepted with no warnings (systemd 255); exposure 3.0 OK | `BLOCKED-HOST.md` §6 | yes |
| G6 | p99 `/healthz` ≤ 20 ms | PASS — p99 1.88 ms (1.88–2.18 across runs), n=500, local WSL2 (harness proof only) | `BLOCKED-HOST.md` §7 | yes |
| G7 | Alias rollback + rollback-to-Python | PASS — API rollback (alias, statuses, ledger) + reconciler | `BLOCKED-HOST.md` §8 | yes |
| G8 | Contract/unit/race/static build | PASS — 98 top-level tests (78 original preserved), 155 passes, race clean, static ELF (`4921abf4…`) | same commands on the build host | yes |

“Off-host” means a disposable Ubuntu 24.04 WSL2 host with Docker Engine 29.1.3;
it is not forja. Treat G1–G7 as **code-proven on the pre-fix artifact** and **pending re-run on
the fixed artifact**; G8 is proven on the fixed artifact. None of it is
**production-proven**.

---

## 2. Preconditions (all must be true)

Set the release path used by every command in this runbook:

```bash
RELEASE=/srv/cloudif/app-releases/production-canary-<version>
```

The release directory (binary, scripts, docs) is staged in §5; the unit and
symlink wait until §6.

- [ ] `CONTRACT.md` signed off; `CONTRACT.md` §10 differences accepted.
- [ ] `go test ./...`, `go vet ./...`, `gofmt -l .` green on the build host.
- [ ] Binary hash recorded: `sha256sum bin/canary-linux-amd64`.
- [ ] `BLOCKED-HOST.md` §1/§5/§6 executed (pre-swap); §2–§4/§7–§8 scheduled
      for the freeze window.
- [ ] Deploy freeze announced: no `can_…` / `crb_…` request in flight.
- [ ] SQLite backup exists and is readable (`sqlite3 … 'pragma integrity_check'`).
- [ ] The Python release directory and unit file are backed up for rollback.
- [ ] `state.json` does **not** exist yet (or is a verified previous export).
- [ ] Window agreed; one operator + one reviewer.

Two-ledger warning: after cutover `state.json` is the only ledger the Go
executor reads. SQLite is frozen at the export. A later rollback to Python does
not contain Go-created releases (`MIGRATION.md` §6).

---

## 3. Step 0 — host preparation (once)

```bash
# dedicated service user (the Python unit ran as root)
useradd --system --no-create-home --shell /usr/sbin/nologin --groups docker cloudiff-canary

install -d -o root -g root -m 0755 /srv/cloudif/app-releases
install -d -o root -g root -m 0755 /srv/cloudif/app-pointers
install -d -o cloudiff-canary -g cloudiff-canary -m 0750 /var/lib/cloudif/production-canary

stat -c '%U:%G %a %n' /var/lib/cloudif/production-canary
id cloudiff-canary
```

The SQLite file stays root-owned and read-only to the service; the Go process
never opens it.

---

## 4. Step 1 — freeze and snapshot

```bash
# 1. Freeze: announce; then prove no mutation is in flight
journalctl -u cloudif-production-canary-executor --since '-2 min' --no-pager | tail -50
ss -tnp | grep ':18219' || true

# 2. Record the Python release and the current ledger
readlink -f /srv/cloudif/app-pointers/production-canary-executor-current
sqlite3 /var/lib/cloudif/production-canary/state.sqlite3 \
  "select count(*), max(id) from releases; select value from state where key='current_release_id';"

# 3. Backup the SQLite file (read-only safe copy; keep the original untouched)
install -d -o root -g root -m 0700 /var/backups/cloudif
sqlite3 /var/lib/cloudif/production-canary/state.sqlite3 \
  ".backup '/var/backups/cloudif/production-canary-$(date +%Y%m%dT%H%M%S).sqlite3'"
sha256sum /var/backups/cloudif/production-canary-*.sqlite3

# 4. Back up the Python unit and note its enablement state
cp -a /etc/systemd/system/cloudif-production-canary-executor.service \
      /var/backups/cloudif/cloudif-production-canary-executor.service.python
systemctl is-enabled cloudif-production-canary-executor
```

Record in the change log: timestamp, current release id, release count, SQLite
sha256, Python release path, unit backup path.

---

## 5. Step 2 — stage the release, export SQLite, prove parity

Stage the Go release first: the exporter and the gate harness live in it, and
the `-current` pointer still names the Python release at this point.

```bash
VERSION=0.1.0-$(sha256sum bin/canary-linux-amd64 | cut -c1-12)
RELEASE=/srv/cloudif/app-releases/production-canary-$VERSION
install -d -o root -g root -m 0755 "$RELEASE" "$RELEASE/bin" "$RELEASE/scripts"
install -o root -g root -m 0755 bin/canary-linux-amd64 "$RELEASE/bin/cloudiff-production-canary"
cp -a scripts/. "$RELEASE/scripts/"
cp -a deploy "$RELEASE/"
cp -a CONTRACT.md MIGRATION.md CUTOVER.md BLOCKED-HOST.md "$RELEASE/"
sha256sum "$RELEASE/bin/cloudiff-production-canary" | tee "$RELEASE/BINARY.sha256"
```

Then export and verify:

```bash
DB=/var/lib/cloudif/production-canary/state.sqlite3
TMP=/tmp/production-canary-state.$$.json

# read-only export; refuses to overwrite without --force
sudo -u root python3 "$RELEASE/scripts/export-sqlite-state.py" \
  --db "$DB" --out "$TMP"

# parity gate: every column, current_release_id, next_release_id and mode 0600;
# --keep preserves the verified file so it is the one installed below
bash "$RELEASE/scripts/host-gate.sh" \
  export --db "$DB" --out "$TMP" --keep --evidence-dir /var/backups/cloudif/evidence

# install the verified document (ownership + 0600)
install -o cloudiff-canary -g cloudiff-canary -m 0600 "$TMP" \
  /var/lib/cloudif/production-canary/state.json
rm -f "$TMP"
python3 -c 'import json;d=json.load(open("/var/lib/cloudif/production-canary/state.json"));print(len(d["releases"]),d["current_release_id"],d["next_release_id"])'
```

**Abort if** the parity gate fails, the counts differ, or the current release is
not the one the Python agent reported. Do not start the Go unit on an
unverified ledger.

Note: the exporter writes exactly `--out`; `install` moves it into the
service-owned path with the right owner and mode.

---

## 6. Step 3 — install the unit and the release pointer

The release directory and binary were staged and hash-recorded in §5. This step
installs the unit and moves the pointer; it never edits the staged files.

```bash
test -x "$RELEASE/bin/cloudiff-production-canary"
test -f "$RELEASE/scripts/host-gate.sh"
sha256sum -c "$RELEASE/BINARY.sha256"

# install the unit (it already contains ExecStartPre -reconcile)
install -o root -g root -m 0644 "$RELEASE/deploy/cloudif-production-canary-executor.service" \
  /etc/systemd/system/cloudif-production-canary-executor.service

# point the release symlink at the Go release; keep the Python target for rollback
ln -sfn "$RELEASE" /srv/cloudif/app-pointers/production-canary-executor-current.new
mv -Tf /srv/cloudif/app-pointers/production-canary-executor-current.new \
       /srv/cloudif/app-pointers/production-canary-executor-current

systemd-analyze verify /etc/systemd/system/cloudif-production-canary-executor.service
systemctl daemon-reload
systemctl cat cloudif-production-canary-executor | sed -n '1,40p'
```

`ExecStartPre=-… -reconcile -apply -min-age 0s` runs before the server starts.
The leading `-` keeps a Docker-not-ready boot from failing the unit; the
reconciler refuses to touch an empty or missing ledger, so it is safe on the
first cutover boot.

---

## 7. Step 4 — start and verify parity

```bash
systemctl restart cloudif-production-canary-executor
systemctl status cloudif-production-canary-executor --no-pager
journalctl -u cloudif-production-canary-executor -n 40 --no-pager

# dependency-free liveness
curl -sS http://10.62.91.2:18219/health
curl -sS http://10.62.91.2:18219/healthz

# readiness must be docker=ok, state=ok
curl -sS http://10.62.91.2:18219/readyz | python3 -m json.tool

# authenticated status: must match the Python snapshot
set -a; . /etc/cloudif/production-canary.env; set +a
curl -sS -H "Authorization: Bearer $CLOUDIF_PRODUCTION_CANARY_TOKEN" \
  http://10.62.91.2:18219/v1/status | python3 -m json.tool | head -30
```

**Abort if** `/readyz` is not `{"docker":"ok","state":"ok"}` after 30 s, the
process is restarting, or `current.id` differs from §4. Restore the Python unit
and symlink (§12) and stop here.

---

## 8. Step 5 — controlled canary deploy (the real gate)

Use a real rootless image that differs in content from the current release.
`host-gate.sh deploy` performs the request and every runtime assertion.

```bash
export CLOUDIF_GATE_URL=http://10.62.91.2:18219
export CLOUDIF_GATE_TOKEN="$CLOUDIF_PRODUCTION_CANARY_TOKEN"
export CLOUDIF_GATE_STATE=/var/lib/cloudif/production-canary/state.json
export CLOUDIF_GATE_EVIDENCE=/var/backups/cloudif/evidence

IMAGE=sha256:<64 hex of the release candidate>   # never a tag
bash "$RELEASE/scripts/host-gate.sh" deploy --image "$IMAGE"
```

Expected evidence, all asserted by the command:

- HTTP 200, `atomic_switch:true`, `post_switch_smoke.status:200`;
- container name `cloudif-prod-canary-<last 10 of execution_id>`;
- `docker inspect`: `Config.User=65532:65532`, `HostConfig.ReadonlyRootfs=true`,
  `CapDrop=["ALL"]`, `SecurityOpt=["no-new-privileges"]`, `Memory=134217728`,
  `PidsLimit=128`, tmpfs `/tmp` with the exact flags, no published ports;
- runtime UID 65532 from `/proc/<State.Pid>/status`;
- exactly one container holds `cloudif-prod-canary` (the new release);
- `/v1/status.current.id` equals the new `release_id`.

Then measure latency on the target host:

```bash
bash "$RELEASE/scripts/host-gate.sh" latency --requests 2000 --max-p99-ms 20 --url http://10.62.91.2:18219
```

**Abort/unfreeze decision:** any failed assertion → keep the freeze, run
`host-gate.sh alias-audit`; if the alias is not on the previous release, run
`reconcile` (dry-run first) and then restore the Python unit if the Go release
cannot be trusted. Do not unfreeze with a split alias.

---

## 9. Step 6 — crash/orphan gate on the host (before unfreeze)

This deliberately kills the service during a deploy. The service is not serving
production traffic yet, so the window is safe.

```bash
# widen the window and make the crash deterministic
install -d -o root -g root -m 0755 /etc/systemd/system/cloudif-production-canary-executor.service.d
printf '[Service]\nEnvironment=CLOUDIF_PRODUCTION_CANARY_SETTLE_DELAY=10s\nRestart=no\n' \
  >/etc/systemd/system/cloudif-production-canary-executor.service.d/90-gate-settle.conf
systemctl daemon-reload
systemctl restart cloudif-production-canary-executor
PID=$(systemctl show -p MainPID --value cloudif-production-canary-executor)

# kill -9 while a deploy is in the 10 s settle window; asserts orphan + ledger
IMAGE_DIFFERENT=sha256:<64 hex of an image with a body distinct from current>
bash "$RELEASE/scripts/host-gate.sh" crash-inject --image "$IMAGE_DIFFERENT" --pid "$PID"
read -r EID NAME < /var/backups/cloudif/evidence/crash.txt

# simulate the worst case: crash landed after the alias connect
bash "$RELEASE/scripts/host-gate.sh" crash-simulate-alias --container "$NAME"

# remove the drop-in; ExecStartPre reconcile repairs the stale alias/orphan
rm -f /etc/systemd/system/cloudif-production-canary-executor.service.d/90-gate-settle.conf
systemctl daemon-reload
systemctl restart cloudif-production-canary-executor
bash "$RELEASE/scripts/host-gate.sh" reconcile --binary /srv/cloudif/app-pointers/production-canary-executor-current/bin/cloudiff-production-canary
bash "$RELEASE/scripts/host-gate.sh" alias-audit

# retry the killed execution id: must be a fresh deploy, no duplicate alias
bash "$RELEASE/scripts/host-gate.sh" crash-recover --execution-id "$EID" --image "$IMAGE_DIFFERENT"
bash "$RELEASE/scripts/host-gate.sh" alias-audit
```

Expected: ledger has no row for the killed id and the current is unchanged; the
orphan is labeled `org.cloudiff.execution-id`; after reconcile exactly one alias
holder remains; the retry returns 200 with a new `release_id` and one holder.
If the restart's `ExecStartPre` already removed the orphan, the explicit
`reconcile` is a harmless no-op — the alias audit and retry are the assertions
that matter. The gate uses `-min-age 0s` because it runs before any new deploy;
if you ever reconcile a **live** service by hand, set `RECONCILE_MIN_AGE=10m`.

**Abort if** reconcile reports errors, more than one alias holder remains, or the
retry is not a fresh 200. Roll back to Python (§12) and keep the freeze.

---

## 10. Step 7 — rollback rehearsal (API) and freeze lift

```bash
# alias rollback to the previous release (the Go path that must be rehearsed)
bash "$RELEASE/scripts/host-gate.sh" rollback
bash "$RELEASE/scripts/host-gate.sh" alias-audit
```

The rollback response must be `status:"rolled_back"` with `from_release_id` /
`to_release_id`; the alias must move back; `/v1/status.current` must be the
previous release; both containers stay rootless/read-only.

Then:

1. Attach the evidence directory to the change record.
2. Reviewer checks the §11 checklist.
3. Operator lifts the deploy freeze.
4. Watch `/readyz`, `/metrics` (`cloudiff_executor_deploys_total`,
   `cloudiff_executor_rollbacks_total`) and the alias for 30 minutes.

---

## 11. Cutover acceptance checklist

- [ ] SQLite backup + sha256 recorded.
- [ ] Export parity gate PASS; `current_release_id` matches Python.
- [ ] Binary sha256 matches the recorded artifact; ELF static; no cgo.
- [ ] Unit `systemd-analyze verify` clean on forja.
- [ ] `/health` exact body; `/healthz` 200; `/readyz` docker/state ok.
- [ ] Controlled deploy: 200, exact flags, runtime UID, one alias holder.
- [ ] p99 `/healthz` ≤ 20 ms on the target host.
- [ ] Crash gate: no ledger row, labeled orphan, reconcile, one holder, retry 200.
- [ ] API rollback: statuses, alias, ledger correct.
- [ ] Rollback-to-Python path documented and a decision recorded for Go-created
      releases (SQLite is frozen at export).
- [ ] Freeze lifted by the operator, in writing.

---

## 12. Rollback to Python (binary rollback)

Only if the Go release must be abandoned.

```bash
systemctl stop cloudif-production-canary-executor

# restore the Python unit (the Go unit executes bin/cloudiff-production-canary,
# which does not exist in the Python release)
cp -a /var/backups/cloudif/cloudif-production-canary-executor.service.python \
      /etc/systemd/system/cloudif-production-canary-executor.service

# point -current back at the Python release recorded in §4
ln -sfn /srv/cloudif/app-releases/production-canary-<python-release> \
  /srv/cloudif/app-pointers/production-canary-executor-current

systemctl daemon-reload
systemctl restart cloudif-production-canary-executor
curl -sS http://10.62.91.2:18219/health
set -a; . /etc/cloudif/production-canary.env; set +a
curl -sS -H "Authorization: Bearer $CLOUDIF_PRODUCTION_CANARY_TOKEN" \
  http://10.62.91.2:18219/v1/status
```

Consequences:

- Python reads SQLite, which contains only pre-cutover releases. **Every release
  created by Go after the export exists only in `state.json`.**
- Choose and record one:
  (a) re-create the needed release with a new `can_…` id under Python, or
  (b) restore the SQLite backup and accept the loss of Go-era history, or
  (c) stay on Go and fix forward.
- Do not delete `state.json`; it is the newer ledger if you roll forward again.
- Never run both executors against `cloudif-prod-canary` at the same time.

---

## 13. Failure modes and exact response

| Symptom | Likely cause | Response |
|---|---|---|
| Unit restart loop after install | ExecStart path wrong or binary not executable | `systemctl status`, `journalctl -n 50`; fix path/perms; do not unfreeze |
| `/readyz` `docker:error` | daemon not ready / socket permissions | `systemctl status docker`; `id cloudiff-canary`; group `docker`; wait, then restart |
| `/readyz` `state:error` | missing/corrupt `state.json` or wrong owner/mode | restore from verified export; `chown cloudiff-canary:cloudiff-canary`, `chmod 600` |
| Deploy 502 `CalledProcessError` | Docker API failure | `journalctl`; do not retry blindly; alias audit first |
| Deploy 502 `RuntimeError: canary_content_not_distinct` | candidate image serves the same body as current | use a distinct release candidate; no alias moved |
| Two alias holders / DNS round-robin | crash after alias connect | `reconcile` dry-run, then `-apply`; verify audit |
| `/v1/status.current` null after cutover | export not installed or wrong path | restore export; never deploy against an empty ledger |
| p99 > 20 ms | host load / wrong bind | measure again with `latency`; check `top`, `journalctl`; do not tune blindly |

---

## 14. Related documents

- `CONTRACT.md` — frozen wire behaviour.
- `MIGRATION.md` — design, state export, differences.
- `BLOCKED-HOST.md` — exact forja commands for the remaining host gates.
- `STATUS.md` — artifact hash, test counts, evidence index.
- `deploy/evidence/2026-12-14-wsl2/` — raw local gate logs.
