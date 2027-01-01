# CUTOVER — production-public-executor (Python → Go)
Operational gate and rollback plan for replacing
`cloudif-production-public-executor.py` (port `18220`, host `forja` /
`10.62.91.2`) with the static Go binary in this directory.

Companion documents: [`CONTRACT.md`](CONTRACT.md) (wire contract),
[`MIGRATION.md`](MIGRATION.md) (install, import, unit),
[`VALIDATION.md`](VALIDATION.md) (what was proven, how, with numbers),
[`STATUS.md`](STATUS.md) (inventory),
[`BLOCKED-HOST.md`](BLOCKED-HOST.md) (commands that need `forja`).

**Rule zero:** the Python unit is never uninstalled and `state.sqlite3` is never
deleted. Both are the rollback path until the Go service has survived a
production deploy, a rollback and 24 h of traffic.

---

## 1. Current readiness

| Gate group | State on 2026-12-14 | Evidence |
|---|---|---|
| Contract conformance (local) | closed | VALIDATION §4 |
| Real Docker daemon, real network alias, hardened create | **closed** (lab) | VALIDATION §6 M3–M8 |
| systemd unit on a real PID 1 with the documented sandbox | **closed** (lab) | VALIDATION §6 M12 |
| `kill -9` convergence after and before the alias switch | **closed** (lab) | VALIDATION §6 M7–M8 |
| p99 / throughput, including during a deploy | **closed** (lab) | VALIDATION §7 |
| SQLite → JSON import and SQL export rollback | **closed** (lab) | VALIDATION §6 M1, M13 |
| Strict `STATE_DIR` fail-closed behaviour | **closed** (lab) | VALIDATION §6 M14 |
| Golden capture against the live Python service | **open — forja only** | BLOCKED-HOST §2 |
| Real gateway keep-alive / DNS behaviour on `forja` | **open — forja only** | BLOCKED-HOST §3 |
| Production token, port, network and container names | **open — forja only** | BLOCKED-HOST §1 |

Cutover may only be scheduled once every "open" row is closed in the same
change window, or explicitly waived in writing by the rollback owner.

---

## 2. Go / no-go gates

Each gate is binary. A failing gate stops the window before any file is
installed on `forja`.

### G1 — build reproducibility (build host)

```sh
cd agents/production-public-executor
gofmt -l .                                   # empty
go vet ./...                                 # exit 0
GOOS=linux GOARCH=amd64 go vet ./...          # exit 0
go test ./... -count=1                       # 8 packages ok, 89 test functions
go test ./... -count=3 -shuffle=on           # ok
go test -race ./... -count=1                 # ok
CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build -trimpath \
  -ldflags '-s -w -X main.version=0.1.0' -o bin/production-public-executor \
  ./cmd/production-public-executor
CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build -trimpath -ldflags '-s -w' \
  -o bin/state-migrate ./cmd/state-migrate
sha256sum bin/production-public-executor bin/state-migrate
file bin/production-public-executor          # ELF 64-bit, statically linked, stripped
```

Pass: every command exits 0, the service is 7,319,714 bytes / SHA-256
`0eb09ca8bdeebfcfd72d13196dd1731abf1a4b0343909c28d98753ab01975866` and the
helper 2,355,362 bytes / `e2823373d05e163530cb3f269ca4b08b0652057a94b206b9985d2c668ac5be16`
for the reference build. A different toolchain or path changes the hash: record
the hashes of *the artifact you install* in the window log.

### G2 — lab replay (real daemon + real systemd)

```sh
# Linux host with systemd and Docker; builds the lab images and runs the matrix
MODULE=/path/to/production-public-executor bash lab/run-lab.sh all
```

Pass: 89 `PASS` lines, zero `FAIL`, including M3 (deploy), M5 (digest revert),
M6 (rollback), M7/M8 (`kill -9`), M10 (readyz staleness), M11 (p99), M13
(SQLite round-trip), M14 (strict state dir). See `lab/README.md`.

### G3 — golden capture against the live Python service (forja)

Commands and acceptance criteria are in `BLOCKED-HOST.md` §2. Pass: every key
set, status code and header in `CONTRACT.md` matches on the Python service, and
the captures are stored next to the window log.

### G4 — production preflight (forja, read-only)

```sh
# 1. Port is owned by the Python unit, and only by it.
systemctl status cloudif-production-public-executor.service --no-pager
ss -ltnp | grep ':18220'

# 2. Ledger exists and is backed up; the backup hash is recorded.
ls -l /var/lib/cloudif/production-public/state.sqlite3
sqlite3 /var/lib/cloudif/production-public/state.sqlite3 \
  ".backup '/root/production-public-state-$(date +%Y%m%d-%H%M%S).sqlite3'"
sha256sum /root/production-public-state-*.sqlite3

# 3. Network subnet is the one the unit allows.
docker network inspect cloudif-publications --format '{{json .IPAM.Config}}'

# 4. Alias is held by exactly one container, and it is the current release.
docker network inspect cloudif-publications --format '{{range .Containers}}{{.Name}} {{end}}'
docker inspect <current-container> \
  --format '{{json (index .NetworkSettings.Networks "cloudif-publications").Aliases}}'

# 5. Token key exists (never print the value).
grep -q '^CLOUDIF_PRODUCTION_PUBLIC_TOKEN=' /etc/cloudif/production-public.env

# 6. Public gateway answers.
curl -sS -o /dev/null -w '%{http_code} %{time_total}s\n' \
  http://10.62.91.2:18150/production/atalhos-cloudif-iff1860746/

# 7. Disk and permissions for the state directory.
df -h /var/lib/cloudif/production-public
stat -c '%U:%G %a %n' /var/lib/cloudif/production-public
```

Pass: one alias holder, subnet inside `172.23.0.0/16` (or the unit adjusted and
reviewed), gateway `200` in under 1 s, backup hash recorded, ≥ 1 GiB free.

### G5 — go/no-go

| Item | Owner | Required answer |
|---|---|---|
| G1–G4 | operator | all pass, artefacts hashed |
| Queue frozen | portal/ops | no publication queued for the window |
| Rollback owner present | ops | named, with sudo on `forja` |
| Window length | ops | ≥ 60 min, no other change in the same window |
| Communication sent | ops | start and end messages prepared |

---

## 3. Cutover procedure

Times are relative to T0 (window start). Every command is copy-paste ready;
`$TOKEN` is read from the environment file, never echoed.

### T-15 — baseline capture (Python still serving)

```sh
TOKEN="$(grep '^CLOUDIF_PRODUCTION_PUBLIC_TOKEN=' /etc/cloudif/production-public.env | cut -d= -f2-)"
BASE=http://10.62.91.2:18220
mkdir -p /root/cutover-$(date +%Y%m%d)
cd /root/cutover-$(date +%Y%m%d)

curl -sS "$BASE/health"                                           > health.before
curl -sS "$BASE/healthz"                                          > healthz.before
curl -sS -o readyz.before -w '%{http_code}\n' "$BASE/readyz"
curl -sS -H "Authorization: Bearer $TOKEN" "$BASE/v1/status"       > status.before.json
curl -sS -o /dev/null -w '%{http_code}\n' "$BASE/v1/status"        > status.noauth.before
curl -sS -o /dev/null -w '%{http_code}\n' -H "Authorization: Bearer $TOKEN" \
  "$BASE/v1/status?x=1"                                            > status.query.before
curl -sS -o /dev/null -w '%{http_code}\n' -X PUT "$BASE/v1/status" > method.before
curl -sS -o /dev/null -w '%{http_code} %{time_total}\n' \
  http://10.62.91.2:18150/production/atalhos-cloudif-iff1860746/   > gateway.before

docker ps -a --format '{{.Names}}'                                > containers.before
docker network inspect cloudif-publications \
  --format '{{range .Containers}}{{.Name}} {{end}}'               > network.before
```

Record `status.before.json` twice, 5 s apart, and confirm they are identical;
a moving baseline is a reason to postpone.

### T0 — freeze and stop Python

```sh
# 1. Freeze the publication queue in the portal (operator action).
# 2. Stop the Python unit and confirm the port is free.
systemctl stop cloudif-production-public-executor.service
systemctl is-active cloudif-production-public-executor.service   # inactive
ss -ltnp | grep ':18220' || echo "port 18220 free"
```

### T+5 — import the ledger

```sh
# Consistent backup first (again, after the stop).
sqlite3 /var/lib/cloudif/production-public/state.sqlite3 \
  ".backup '/root/cutover-$(date +%Y%m%d)/state.sqlite3.bak'"
sha256sum /root/cutover-$(date +%Y%m%d)/state.sqlite3.bak | tee \
  /root/cutover-$(date +%Y%m%d)/state.sqlite3.bak.sha256

sqlite3 -json /var/lib/cloudif/production-public/state.sqlite3 \
  'select id,execution_id,image_id,container_name,status,created_at,previous_release_id,body_sha256,result_json from releases order by id' \
  > /root/cutover-$(date +%Y%m%d)/releases.json
sqlite3 -json /var/lib/cloudif/production-public/state.sqlite3 \
  'select key,value from state' \
  > /root/cutover-$(date +%Y%m%d)/state.json.sql

/usr/local/lib/cloudif/production-public-executor/state-migrate \
  -releases /root/cutover-$(date +%Y%m%d)/releases.json \
  -state /root/cutover-$(date +%Y%m%d)/state.json.sql \
  -dir /var/lib/cloudif/production-public -dry-run
```

Pass: `releases=<n>` and `current_release_id=<id>` equal the baseline
`status.before.json` (`history` length and `current.id`; `null` maps to `-`).
Write only after that check:

```sh
/usr/local/lib/cloudif/production-public-executor/state-migrate \
  -releases /root/cutover-$(date +%Y%m%d)/releases.json \
  -state /root/cutover-$(date +%Y%m%d)/state.json.sql \
  -dir /var/lib/cloudif/production-public
chown cloudif-prod-public:cloudif-prod-public /var/lib/cloudif/production-public/state.json
chmod 0600 /var/lib/cloudif/production-public/state.json
sha256sum /var/lib/cloudif/production-public/state.json | tee \
  /root/cutover-$(date +%Y%m%d)/state.json.sha256
jq -e '.releases | length >= 0' /var/lib/cloudif/production-public/state.json >/dev/null \
  && echo "ledger parseable"
```

The Go service refuses to start when `state.json` is missing or when
`state.sqlite3` sits next to it without an import, so a skipped or misplaced
import fails loudly instead of serving an empty ledger.

### T+10 — install binary and unit

```sh
# Save the Python unit before overwriting the shared unit path. Rollback
# restores this file; without it `systemctl start` would start the Go binary.
cp -a /etc/systemd/system/cloudif-production-public-executor.service \
  /root/cutover-$(date +%Y%m%d)/python-unit.service.bak
sha256sum /root/cutover-$(date +%Y%m%d)/python-unit.service.bak | tee \
  /root/cutover-$(date +%Y%m%d)/python-unit.service.sha256
grep -q 'ExecStart=.*\.py' /root/cutover-$(date +%Y%m%d)/python-unit.service.bak \
  || { echo "Python unit backup does not look like Python"; exit 1; }

install -d -o root -g root -m 0755 /usr/local/lib/cloudif/production-public-executor
install -o root -g root -m 0755 bin/production-public-executor \
  /usr/local/lib/cloudif/production-public-executor/production-public-executor
install -o root -g root -m 0755 bin/state-migrate \
  /usr/local/lib/cloudif/production-public-executor/state-migrate
sha256sum /usr/local/lib/cloudif/production-public-executor/*

install -o root -g root -m 0644 \
  deploy/cloudif-production-public-executor.service \
  /etc/systemd/system/cloudif-production-public-executor.service
systemctl daemon-reload
systemd-analyze verify /etc/systemd/system/cloudif-production-public-executor.service
```

### T+15 — start and verify

```sh
systemctl start cloudif-production-public-executor.service
systemctl is-active cloudif-production-public-executor.service

for i in $(seq 1 30); do
  code=$(curl -sS -o /dev/null -w '%{http_code}' -m 2 http://10.62.91.2:18220/readyz || true)
  [ "$code" = 200 ] && break
  sleep 1
done
echo "readyz=$code"
```

Accept **only** when all of the following hold; otherwise go to §5 rollback.

```sh
BASE=http://10.62.91.2:18220
TOKEN="$(grep '^CLOUDIF_PRODUCTION_PUBLIC_TOKEN=' /etc/cloudif/production-public.env | cut -d= -f2-)"

# exact liveness object
[ "$(curl -sS "$BASE/health")" = '{"ok":true,"service":"production-public-executor"}' ]
[ "$(curl -sS "$BASE/healthz")" = '{"ok":true,"service":"production-public-executor"}' ]
[ "$(curl -sS "$BASE/readyz")" = '{"ok":true,"ready":true,"service":"production-public-executor"}' ]

# status parity
curl -sS -H "Authorization: Bearer $TOKEN" "$BASE/v1/status" > status.after.json
diff -u <(jq -S . status.before.json) <(jq -S . status.after.json)

# alias unchanged and exactly one holder
docker inspect <current-container> \
  --format '{{json (index .NetworkSettings.Networks "cloudif-publications").Aliases}}'
docker network inspect cloudif-publications --format '{{range .Containers}}{{.Name}} {{end}}'

# public path still serves the same bytes
curl -sS -o /dev/null -w '%{http_code} %{time_total}\n' \
  http://10.62.91.2:18150/production/atalhos-cloudif-iff1860746/

# counters are live
curl -sS "$BASE/metrics" | grep -E '^cloudif_production_public_(requests|http)' | head
```

`status.after.json` must be byte-identical to the baseline under `jq -S`
(`X-Request-Id` is a header, not a body field). The alias must not have moved
during the switch: the Go service reconciles at startup and must not create a
release.

### T+25 — observe, then resume the queue

Watch for **15 minutes** before resuming publication:

```sh
journalctl -u cloudif-production-public-executor -f
watch -n 5 'curl -sS -o /dev/null -w "%{http_code} %{time_total}s\n" \
  http://10.62.91.2:18220/readyz; docker network inspect cloudif-publications \
  --format "{{range .Containers}}{{.Name}} {{end}}"'
```

Optional report-only watchdog (read-only; does not restart unless `--restart` is
added to ExecStart). Install after the Go unit is healthy:

```sh
install -o root -g root -m 0755 scripts/watchdog.sh \
  /usr/local/lib/cloudif/production-public-executor/watchdog.sh
install -o root -g root -m 0644 deploy/cloudif-production-public-watchdog.service \
  deploy/cloudif-production-public-watchdog.timer /etc/systemd/system/
systemctl daemon-reload
systemctl enable --now cloudif-production-public-watchdog.timer
systemctl list-timers cloudif-production-public-watchdog.timer
```

The operator scripts `scripts/preflight.sh` (read-only G4 plus optional
`--window-dir` Python-unit backup and baseline), `scripts/golden-capture.sh`,
`scripts/golden-verify`, `scripts/classify-gateway.sh` and `scripts/rollback.sh`
(default dry-run, `--yes` to apply) implement the checks above without embedding
host-specific values or secrets.

Then resume the queue and let the first real deploy run unforced. That deploy is
the effect-path equivalence test; do not trigger a synthetic deploy in
production. For it, verify: `release_id` incremented by one, previous release
`standby`, alias moved once, external digest equals the internal digest, and the
public URL serves the new bytes.

### T+120 — close the window

Record: artifact hashes, `state.json` hash, baseline/after status, alias holder,
first deploy response, journal excerpt, and the go/no-go table. The Python unit
stays installed but **disabled**.

---

## 4. Acceptance matrix (all mandatory)

| # | Check | Pass condition |
|---|---|---|
| A1 | Process | `systemctl is-active` = active, `Restart=always` in effect |
| A2 | Liveness | `/health` and `/healthz` byte-exact |
| A3 | Readiness | `/readyz` 200 within 30 s, and stays 200 |
| A4 | Status parity | `jq -S` diff of `status.before/after` empty |
| A5 | Alias | exactly one holder, same container as the baseline |
| A6 | Auth | `/v1/status` without token = 401 |
| A7 | Routing | `/v1/status?x=1` with token = 404; `PUT` = 405 |
| A8 | Metrics | `/metrics` exposes the documented families |
| A9 | State | `state.json` 0600, owned by `cloudif-prod-public`, hash recorded |
| A10 | Legacy intact | `state.sqlite3` and its backup unchanged (hash equal) |
| A11 | First deploy | one new release, previous `standby`, alias moved, digests equal |
| A12 | Rollback path | `state-migrate -export-sql` produces a non-empty, valid script |

A12 is executed read-only during the window (the export is generated to a file
and applied only in a scratch database or in a real rollback). It proves the
rollback artefact exists while production is healthy.

---

## 5. Rollback to Python

### Triggers (any one is sufficient)

| Trigger | Detail |
|---|---|
| Readiness red | `/readyz` ≠ 200 for more than 2 minutes after the window close |
| Status mismatch | A4 fails and cannot be explained by a concurrent deploy |
| Lost alias | No alias holder, or more than one, for more than 1 minute |
| Deploy failure | A live deploy returns 502 that the journal cannot attribute to the candidate image |
| Crash loop | The unit restarts more than 3 times in 5 minutes |
| Operator decision | Rollback owner calls it; no justification needed |

### Procedure

```sh
# R1. Stop the Go unit. This is the only traffic-affecting step.
systemctl stop cloudif-production-public-executor.service
ss -ltnp | grep ':18220' || echo "port free"

# R2. Decide whether the Go ledger changed (a successful deploy or rollback).
jq -r '.releases | length' /var/lib/cloudif/production-public/state.json
# Compare with the count recorded at import time (T+5).
```

If the count is unchanged (no Go release): skip to R5.

```sh
# R3. Export the Go ledger back to SQL.
/usr/local/lib/cloudif/production-public-executor/state-migrate \
  -export-sql -dir /var/lib/cloudif/production-public \
  > /root/cutover-$(date +%Y%m%d)/restore.sql
head -6 /root/cutover-$(date +%Y%m%d)/restore.sql
grep -c '^INSERT INTO releases' /root/cutover-$(date +%Y%m%d)/restore.sql   # > 0

# R4. Back up SQLite, then apply. Both tables are replaced in one transaction.
sqlite3 /var/lib/cloudif/production-public/state.sqlite3 \
  ".backup '/root/cutover-$(date +%Y%m%d)/state.sqlite3.before-rollback'"
sqlite3 /var/lib/cloudif/production-public/state.sqlite3 \
  < /root/cutover-$(date +%Y%m%d)/restore.sql
sqlite3 /var/lib/cloudif/production-public/state.sqlite3 \
  "select count(*) from releases; select value from state where key='current_release_id';"

# R5. Restore the Python unit file saved before the installation, then start it.
install -o root -g root -m 0644 \
  /root/cutover-$(date +%Y%m%d)/python-unit.service.bak \
  /etc/systemd/system/cloudif-production-public-executor.service
grep -q 'ExecStart=.*\.py' /etc/systemd/system/cloudif-production-public-executor.service \
  || { echo "unit is not the Python unit; refusing to start"; exit 1; }
systemctl daemon-reload
systemctl start cloudif-production-public-executor.service
systemctl is-active cloudif-production-public-executor.service
curl -sS http://10.62.91.2:18220/health
curl -sS http://10.62.91.2:18220/readyz
curl -sS -H "Authorization: Bearer $TOKEN" http://10.62.91.2:18220/v1/status \
  | jq -S . > status.rolledback.json
diff -u <(jq -S . status.before.json) status.rolledback.json   # explain every line
```

The exported SQL preserves explicit ids, `result_json`, `created_at`,
`previous_release_id` and `current_release_id`, and re-seeds
`sqlite_sequence`, so Python's next deploy continues with the next id. It
refuses to export an empty ledger, because that would clear the Python tables.

### After a rollback

1. Keep the Go binary and unit installed, **disabled**:
   `systemctl disable cloudif-production-public-executor.service`.
2. Do not delete `state.json`: it is the forensic record of what the Go
   service did. Move it aside if a re-attempt is planned.
3. If the alias is on a Go-created container, Python can roll back to the
   previous release normally: the exported ledger names that container and
   `previous_release_id` points at the release Python is to restore.
4. Re-open the gate list: the cause must be reproduced in the lab harness before
   a second window is scheduled.

---

## 6. Decision matrix during the window

| Situation | Action |
|---|---|
| `/readyz` 503 because Docker is slow at boot | Wait up to 3 min; `Restart=always` keeps retrying; do not touch state |
| Startup fails with `legacy SQLite ledger is not migrated` | The import did not run or ran in the wrong directory: stop, run `state-migrate -dir /var/lib/cloudif/production-public`, start again |
| Startup fails with `state ledger is missing` | `STATE_DIR` is not the production directory (check the unit's `EnvironmentFile`); do **not** set `CLOUDIF_PRODUCTION_PUBLIC_STATE_ALLOW_EMPTY=1` |
| Status shows fewer releases than the baseline | Wrong ledger imported: rollback (R5 with the untouched SQLite) and re-run the import |
| Two alias holders | Operator intervention: `docker network disconnect/connect` to leave exactly one, then confirm `/readyz` |
| Deploy 502 with `external_health_mismatch` | Expected guard: the alias was restored, no release recorded. Investigate the gateway before retrying |
| Deploy 502 with `TimeoutError` | Operation exceeded 120 s; check Docker responsiveness, retry once with the same `execution_id` (idempotent) |

---

## 7. Post-cutover watch

| When | What |
|---|---|
| +15 min | acceptance matrix A1–A12 re-checked, queue resumed |
| +2 h | first real deploy: alias, digest, status, journal |
| +24 h | no crash loop, `/metrics` counters monotonic, ledger size stable, rollback artefact still valid |
| +7 days | second deploy and a rehearsed rollback of a real release (`prb_…`) in a low-traffic slot |

---

## 8. Sign-off

| Role | Name | Time | Decision |
|---|---|---|---|
| Operator (executes) | | | go / no-go |
| Rollback owner | | | go / no-go |
| Change manager | | | window approved |

Artefacts attached to the window record: `bin/*` hashes, `status.before.json`,
`status.after.json`, `state.json.sha256`, `state.sqlite3.bak.sha256`,
`restore.sql` (if generated), journal excerpt, `systemctl show` snapshot and
`systemd-analyze security` output.

---

## 9. Explicit non-actions

- No production command, SSH session, Docker mutation, secret read or database
  write was performed for this plan. Everything above runs in the window by the
  operator.
- The Python unit and `state.sqlite3` are never removed by this migration.
- The Go service never opens SQLite; only `state-migrate` reads the exported
  JSON and writes the rollback SQL.
