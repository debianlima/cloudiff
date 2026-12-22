# MIGRATION — production-public-executor (Python → Go)

Status: **plan and tooling only. No production change was executed.**

Target: replace
`/srv/cloudif/app-pointers/production-public-executor-current/cloudif-production-public-executor.py`
(85 lines, unit `cloudif-production-public-executor.service`, port `18220`,
host `forja` / `10.62.91.2`) with the static Go binary in this directory.

The Python unit remains installed and is the rollback path. Both processes must
never run at the same time: they bind the same port and write different state
backends.

---

## 1. What changes

| Concern | Python | Go |
|---|---|---|
| Runtime | CPython + stdlib | static Go 1.26.3, `CGO_ENABLED=0` |
| Listener | `10.62.91.2:18220` | same, configurable via env |
| Routes | `/health`, `/v1/status`, `/v1/deploy`, `/v1/rollback` | same + `/healthz`, `/readyz`, `/metrics` |
| Auth | `Bearer` env token | same token, constant-time compare |
| State | `/var/lib/cloudif/production-public/state.sqlite3` (`releases`, `state`) | `state.json` (same dir) + Docker labels |
| Idempotency | SQLite unique `execution_id` | ledger lookup by `execution_id` |
| Mutations | `ThreadingHTTPServer`, races possible | one mutex, serialised |
| Timeouts | urllib 12 s / 15 s | same probes + 120 s operation + Docker command timeout |
| Shutdown | process kill | SIGTERM → HTTP drain (150 s) |
| Observability | none | JSON logs, `/readyz`, Prometheus metrics |

The HTTP contract is frozen in [`CONTRACT.md`](CONTRACT.md). Read it before
changing any field.

---

## 2. Preconditions

- Go 1.26.3 on the build host (verified locally).
- `docker` CLI on `forja`; the service user must reach
  `/var/run/docker.sock`.
- `sqlite3` with `-json` support (3.33+) on `forja` for the one-time export.
- The Docker network `cloudif-publications` and alias
  `cloudif-production-active` exist.
- The external probe URL is reachable from the host:
  `http://10.62.91.2:18150/production/atalhos-cloudif-iff1860746/`.
- An approved production window, queue freeze and rollback owner.
- **The ledger import must have run.** The service fails closed when
  `<state_dir>/state.json` is missing, or when `state.sqlite3` sits next to it
  without an import (`CONTRACT.md` §8.15). Do not set
  `CLOUDIF_PRODUCTION_PUBLIC_STATE_ALLOW_EMPTY=1` on `forja`.

Verify before the window (read-only):

```sh
go version
docker network inspect cloudif-publications --format '{{json .IPAM.Config}}'
docker inspect <current-container> --format '{{json .NetworkSettings.Networks.cloudif-publications.Aliases}}'
curl -sS -o /dev/null -w '%{http_code} %{time_total}s\n' \
  http://10.62.91.2:18150/production/atalhos-cloudif-iff1860746/
sqlite3 --version
```

The `IPAddressAllow` subnet in the unit must cover the Docker network subnet.
If `cloudif-publications` is not `172.23.0.0/16`, adjust the unit (see §4).

---

## 3. Build and install

On a build host (no production access needed):

```sh
cd agents/production-public-executor
go test ./...
go vet ./...
CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build -trimpath \
  -ldflags '-s -w -X main.version=0.1.0' \
  -o bin/production-public-executor ./cmd/production-public-executor
CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build -trimpath \
  -o bin/state-migrate ./cmd/state-migrate
sha256sum bin/production-public-executor bin/state-migrate
file bin/production-public-executor        # statically linked
```

Install on `forja` (copy via the approved channel; this repository does not
open SSH):

```sh
useradd --system --user-group --home /nonexistent --shell /usr/sbin/nologin cloudif-prod-public
usermod -aG docker cloudif-prod-public

install -d -o root -g root -m 0755 /usr/local/lib/cloudif/production-public-executor
install -o root -g root -m 0755 production-public-executor \
  /usr/local/lib/cloudif/production-public-executor/production-public-executor
install -o root -g root -m 0755 state-migrate /usr/local/lib/cloudif/production-public-executor/state-migrate

install -d -o cloudif-prod-public -g cloudif-prod-public -m 0750 \
  /var/lib/cloudif/production-public
# Preserve the existing token from the Python EnvironmentFile. Create the file
# only when it does not exist; never truncate an existing env file.
if [ ! -f /etc/cloudif/production-public.env ]; then
  install -m 0600 -o root -g root /dev/null /etc/cloudif/production-public.env
fi
# Verify the token key exists without printing its value:
grep -q '^CLOUDIF_PRODUCTION_PUBLIC_TOKEN=' /etc/cloudif/production-public.env
```

`docker` group membership is root-equivalent. The systemd hardening below
still limits filesystem, device and network reach; it does not make the Docker
socket safe by itself. Accept and document this residual risk, or keep
`User=root` initially with the same hardening if the operator prefers the
Python trust model.

---

## 4. systemd unit

Install as `/etc/systemd/system/cloudif-production-public-executor.service`.
The unit fixes the 2026-12-13 boot failure (`Requires=docker.service` without
`After=docker.service` and without retry).

The canonical file is [`deploy/cloudif-production-public-executor.service`](deploy/cloudif-production-public-executor.service);
install that file rather than retyping the unit:

```sh
install -o root -g root -m 0644 deploy/cloudif-production-public-executor.service \
  /etc/systemd/system/cloudif-production-public-executor.service
systemctl daemon-reload
systemd-analyze verify /etc/systemd/system/cloudif-production-public-executor.service
systemd-analyze security --offline=true \
  /etc/systemd/system/cloudif-production-public-executor.service | tail -3
```

The sandbox directives in that file were executed on a real systemd 255 host
with the real Docker CLI and scored `2.5 OK` (VALIDATION §6 M12), so they are
not paper-only any more. The unit deliberately leaves
`CLOUDIF_PRODUCTION_PUBLIC_STATE_ALLOW_EMPTY` unset: production always starts
from an imported ledger.

Notes:

- `StateDirectory` creates `/var/lib/cloudif/production-public` owned by the
  service user and is the only writable data path under `ProtectSystem=strict`.
- `IPAddressAllow=172.23.0.0/16` is the observed Docker default. Verify the
  actual subnet; otherwise the internal smoke to the container IP is blocked
  by the kernel and deploy fails.
- `MemoryDenyWriteExecute` and `SystemCallFilter=@system-service` are safe for a
  static Go binary but must be validated against the Docker CLI in the lab. If
  the CLI fails, remove those two lines first; keep the rest.
- `Restart=always` plus `StartLimitIntervalSec=0` keeps retrying when Docker is
  slow at boot; `After=docker.service` fixes the ordering.
- Do not add `ReadWritePaths` for the Docker socket; it is consumed read-only
  through `/run`.

Reload and enable only during the cutover window:

```sh
systemctl daemon-reload
systemctl enable cloudif-production-public-executor.service
```

---

## 5. State migration

The Python schema is:

```sql
CREATE TABLE releases(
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
CREATE TABLE state(key TEXT PRIMARY KEY, value TEXT);
```

Procedure (production window, Python stopped):

```sh
systemctl stop cloudif-production-public-executor.service

# Consistent backup, including WAL.
sqlite3 /var/lib/cloudif/production-public/state.sqlite3 \
  ".backup '/root/production-public-state-$(date +%Y%m%d-%H%M%S).sqlite3'"

sqlite3 -json /var/lib/cloudif/production-public/state.sqlite3 \
  'select id,execution_id,image_id,container_name,status,created_at,previous_release_id,body_sha256,result_json from releases order by id' \
  > /root/production-public-releases.json

sqlite3 -json /var/lib/cloudif/production-public/state.sqlite3 \
  'select key,value from state' \
  > /root/production-public-state.json

/usr/local/lib/cloudif/production-public-executor/state-migrate \
  -releases /root/production-public-releases.json \
  -state /root/production-public-state.json \
  -dir /var/lib/cloudif/production-public \
  -dry-run
```

The dry-run prints `releases=<n> next_release_id=<n+1> current_release_id=<id>`.
Check that the count and current id match the Python status response captured
before the stop. Then write (the tool refuses to overwrite an existing
`state.json`; add `-force` only after backing it up):

```sh
/usr/local/lib/cloudif/production-public-executor/state-migrate \
  -releases /root/production-public-releases.json \
  -state /root/production-public-state.json \
  -dir /var/lib/cloudif/production-public

chown cloudif-prod-public:cloudif-prod-public \
  /var/lib/cloudif/production-public/state.json
chmod 0600 /var/lib/cloudif/production-public/state.json
```

`state-migrate` only reads JSON; it never opens SQLite. `state.json` is
validated before writing. Release ids, statuses, `result_json`, timestamps and
`current_release_id` are preserved.

Verify the imported ledger before starting anything (record the hash in the
window log):

```sh
jq -e '.releases | length > 0' /var/lib/cloudif/production-public/state.json
jq -c '{releases: (.releases|length), next_release_id, current_release_id}' \
  /var/lib/cloudif/production-public/state.json
sha256sum /var/lib/cloudif/production-public/state.json | tee \
  /root/production-public-state.json.sha256
```

`releases` and `current_release_id` must equal the Python `/v1/status`
(`history` length and `current.id`, with `null` for no current). From this point
the service fails closed if `state.json` disappears or if it is pointed at a
directory that still has only `state.sqlite3` — see `CONTRACT.md` §8.15.

Existing Python containers have no Go labels. Start-up reconciliation also
inspects the containers named by the ledger, so the current alias holder is
recognised and `/readyz` turns green without a new deploy. New containers get
the labels listed in the README.

---

## 6. Cutover runbook

[`CUTOVER.md`](CUTOVER.md) is the authoritative gate and rollback plan (G1–G5,
acceptance matrix, rollback triggers). The steps below are the short form; when
they differ, `CUTOVER.md` wins.

Pre-window (lab/staging):

1. Build the exact commit; record `sha256sum` and `go test ./...` output.
2. Run the contract checklist in `CONTRACT.md` against a lab image and a lab
   network/alias. Freeze after two consecutive green runs.
3. Rehearse rollback: stop Go, apply exported SQL, start Python, verify
   `/v1/status` and the public URL.
4. Rehearse `kill -9` during a deploy with a fake/lab image; confirm
   reconciliation converges to one alias holder.

Steps 2–4 are executable on any Linux host with systemd and Docker:

```sh
bash lab/run-lab.sh all      # 89 assertions: deploy, replay, revert, rollback,
                             # kill -9, readyz, p99, systemd, SQLite round-trip
bash lab/run-lab.sh down
```

See [`lab/README.md`](lab/README.md) and VALIDATION §6 for the reference run.

Production window:

1. Announce window; pause publication jobs in the portal so no deploy is
   queued.
2. Capture baseline (read-only):
   ```sh
   TOKEN='...'
   curl -sS -H "Authorization: Bearer $TOKEN" http://10.62.91.2:18220/v1/status \
     > /root/production-public-status-before.json
   docker ps -a --format '{{.Names}}' > /root/production-public-containers-before.txt
   docker network inspect cloudif-publications \
     --format '{{range .Containers}}{{.Name}} {{end}}' > /root/production-public-network-before.txt
   ```
3. Stop Python if still running; confirm port `18220` is closed.
4. Import state (§5 if not already done during the stop).
5. Install binary/unit; `systemctl daemon-reload`; start the Go unit.
6. Verify:
   ```sh
   curl -sS http://10.62.91.2:18220/health
   curl -sS http://10.62.91.2:18220/readyz
   curl -sS -H "Authorization: Bearer $TOKEN" http://10.62.91.2:18220/v1/status \
     > /root/production-public-status-after.json
   curl -sS http://10.62.91.2:18220/metrics | head
   docker inspect <current-container> \
     --format '{{json .NetworkSettings.Networks.cloudif-publications.Aliases}}'
   ```
   Accept when `/health` is the exact object, `/readyz` is `200`, the status
   `current`, `history` count and `public_url` match the baseline, and the
   alias remains on the same container.
7. Compare JSON structurally (key order is not significant):
   ```sh
   jq -S . /root/production-public-status-before.json > /tmp/before.json
   jq -S . /root/production-public-status-after.json  > /tmp/after.json
   diff -u /tmp/before.json /tmp/after.json
   ```
   `result_json` is a string; compare it too.
8. Do **not** force a production deploy just to test. Resume the queue and
   observe the next scheduled deploy/rollback. The first live deploy is the
   equivalence test for the effect path.
9. Watch for 15 minutes: `journalctl -u cloudif-production-public-executor -f`,
   `/metrics`, alias holder, public URL status.

---

## 7. Rollback to Python

Triggers: readiness red after the window, status/history mismatch, failed
deploy that cannot be explained, or any contract deviation.

1. Stop the Go unit:
   ```sh
   systemctl stop cloudif-production-public-executor.service
   ```
2. If no Go deploy/rollback succeeded, `state.sqlite3` is untouched. Start
   Python and skip to step 5.
3. If the Go ledger changed, export it to SQL:
   ```sh
   /usr/local/lib/cloudif/production-public-executor/state-migrate \
     -export-sql -dir /var/lib/cloudif/production-public \
     > /root/production-public-restore.sql
   ```
   The tool refuses an empty ledger because that export would clear the Python
   tables; in that case there was no Go release and step 3 is unnecessary.
4. Back up SQLite again, then apply:
   ```sh
   sqlite3 /var/lib/cloudif/production-public/state.sqlite3 \
     ".backup '/root/production-public-before-rollback-$(date +%s).sqlite3'"
   sqlite3 /var/lib/cloudif/production-public/state.sqlite3 \
     < /root/production-public-restore.sql
   ```
   The export deletes and reinserts `releases` and `state` in one transaction
   and preserves explicit ids, so Python's next AUTOINCREMENT continues
   correctly.
5. Start Python:
   ```sh
   systemctl start cloudif-production-public-executor.service
   ```
6. Verify `/health`, `/v1/status`, the alias holder and the public URL. If the
   alias is on a Go-created container, Python's ledger has that container name
   from the export and can roll back to the prior release normally.
7. Keep the Go binary/unit installed but disabled. Do not run both.

---

## 8. Verification matrix

| Check | Command | Pass |
|---|---|---|
| Build | `go build ./...` | exit 0 |
| Unit/contract | `go test ./...` | exit 0 |
| Vet | `go vet ./...` | exit 0 |
| Format | `gofmt -l .` | empty |
| Static Linux build | `CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build` | exit 0 |
| Health | `curl /health` | exact JSON |
| Ready | `curl /readyz` | 200 after reconcile |
| Status parity | `jq -S` diff before/after | no structural diff |
| Idempotency | replay same `prd_…` | `idempotent:true`, one container |
| Alias | `docker inspect` aliases | exactly one holder |
| Deploy effect | lab deploy | 200 same digest, old `standby` |
| Rollback | lab `prb_…` | `from/to`, alias back, old `active` |
| Mismatch | forced bad digest | 502 `RuntimeError`, alias restored |
| Restart | `systemctl restart` | status unchanged, ready |
| Crash | `kill -9` mid-deploy | reconcile converges, no duplicate release |
| Crash (real) | `lab/run-lab.sh` M7/M8 | systemd restarts, recovered release, candidate cleaned |
| systemd sandbox | `systemd-analyze verify` + `security` | exit 0, exposure 2.5 OK |
| Latency | `labload` against `/health`, `/v1/status`, `/metrics` | p99 ≤ 20 ms, `over_1s=0` (VALIDATION §7) |
| Strict state dir | start with only `state.sqlite3`, then with nothing | exit 1 with `legacy SQLite ledger is not migrated` / `state ledger is missing` |
| Rollback SQL (real) | import → export → apply to Python schema | rows, `current_release_id` and `sqlite_sequence` identical |
| Metrics | `curl /metrics` | counters increment |
| Rollback to Python | export SQL + start Python | status identical |

---

## 9. Risks and mitigations

| Risk | Mitigation |
|---|---|
| Docker group is root-equivalent | Dedicated user, `CapabilityBoundingSet=`, `ProtectSystem=strict`, network allow-list; accept residual risk explicitly |
| Boot dependency | `After=docker.service`, `Requires=docker.service`, `Restart=always`, `StartLimitIntervalSec=0` |
| Docker subnet not in `IPAddressAllow` | Verify `docker network inspect`; adjust subnet before start |
| systemd sandbox breaks Docker CLI | Validate in lab; remove only `MemoryDenyWriteExecute` / `SystemCallFilter` if needed |
| State file corrupted/lost | Write-fsync-rename, `0600`; startup fails closed when the ledger is missing or unmigrated (`CONTRACT.md` §8.15); backup before cutover; containers rebuild identity from labels; ledger import from SQLite remains available |
| Both agents run simultaneously | Port 18220 binds exclusively; runbook forbids overlap; stop/start explicit |
| Go-created release then Python rollback | `state-migrate -export-sql` preserves ids/result_json; apply while Python stopped |
| Crash after alias switch | Startup reconciliation finalizes from alias + pending; recovered `result_json` may be empty (documented) |
| Crash between alias detach and attach | No alias holder: `/readyz` fails; reconcile does not guess traffic. Operator reconnects the previous release or completes rollback |
| Multiple alias holders | Reconciliation reports ambiguity, `/readyz` fails; operator inspects `docker network inspect` |
| Failed candidate orphan | Go removes it only after a confirmed alias restore; otherwise leaves for diagnosis |
| Operation killed by client disconnect | HTTP layer uses `context.WithoutCancel` + 120 s deadline; systemd stop waits 180 s |
| Public gateway route drift | Unchanged; external smoke catches digest/status |

---

## 10. Explicit non-actions

- No production command, SSH session, secret read, Docker mutation or database
  write was performed on any CloudIFF host for this migration.
- No SQLite database was created by the Go service. The legacy exporter reads
  JSON only; the Python `state.sqlite3` is backed up and left untouched.
- The Python unit and `state.sqlite3` remain in place for rollback.
