# MIGRATION — multiservice-deployment-executor

Reference: Python agent on `forja` (`10.62.91.2:18230`, unit
`cloudif-multiservice-deployment-executor.service`, release
`t074-apponly-v2-20261205`).
Candidate: this Go module. **Nothing here has been executed against the
production host.** Every command is written for a maintenance window approved by
the operator.

---

## 1. Gates before touching the host

- [ ] `go test ./...` and `go vet ./...` green on the build host.
- [ ] `CONTRACT.md` reviewed by the parent/owner of the brokers.
- [ ] Contract tests replayed against a **staging copy** of the Python agent
      (golden files from §4).
- [ ] State export from `deployments.db` rehearsed and diffed (see §5).
- [ ] Snapshot root (`compose-snapshots`) copied/available, with free space
      equal to the current usage + 10%.
- [ ] Docker daemon reachable and `docker version` works for the service user.
- [ ] Rollback path (§7) rehearsed once.

Do not proceed if any box is unchecked.

## 2. Build the artifact

```bash
cd agents/multiservice-deployment-executor
CGO_ENABLED=0 GOOS=linux GOARCH=amd64 \
  go build -trimpath -ldflags="-s -w" \
  -o dist/multiservice-deployment-executor ./cmd/multiservice-deployment-executor
sha256sum dist/multiservice-deployment-executor > dist/SHA256SUMS
```

Expected: a static ELF (`linux/amd64`), no cgo, no external modules. Two builds
with these flags are byte-identical; the delivered artifact is
`e9b141c3aba4c6ff655bbd7b6537b5d418d90e4ff3ebce7d9069f19b68f0ebf7`
(amd64) and `a2f536fdc67374417bdd0c877ad20e3b61d88167201ab979335dd2f19ca49769`
(arm64), matching `dist/SHA256SUMS`. Record the digest in the change ticket.

## 3. Host layout (new release, side by side)

```
/srv/cloudif/app-releases/multiservice-deployment-executor/go-<version>/bin/multiservice-deployment-executor
/srv/cloudif/app-pointers/multiservice-deployment-executor-go -> ../app-releases/...
/var/lib/cloudif/multiservice-deployment-executor/
  state.json                     # written atomically, 0600
  compose-snapshots/             # snapshots (unchanged layout)
  compose-runtime/               # restored binds per deployment
  bridges/                       # rendered nginx.conf per bridge
/run/cloudif-multiservice-deployment/   # 0700 temp env files
/etc/cloudif/multiservice-deployment-executor.env
```

The Python release and its `deployments.db` stay untouched for rollback.

## 4. Environment file

Same variable as today for the token; the Go port adds only the state path:

```ini
CLOUDIF_MULTISERVICE_DEPLOYMENT_EXECUTOR_TOKEN=<unchanged secret>
CLOUDIF_MULTISERVICE_DEPLOYMENT_STATE_PATH=/var/lib/cloudif/multiservice-deployment-executor/state.json
```

Optional tuning (defaults shown):

```ini
CLOUDIF_MULTISERVICE_DEPLOYMENT_EXECUTOR_HOST=10.62.91.2
CLOUDIF_MULTISERVICE_DEPLOYMENT_EXECUTOR_PORT=18230
CLOUDIF_MULTISERVICE_DEPLOYMENT_RUN_DIR=/run/cloudif-multiservice-deployment
CLOUDIF_MULTISERVICE_DEPLOYMENT_BRIDGE_DIR=/var/lib/cloudif/multiservice-deployment-executor/bridges
CLOUDIF_COMPOSE_SNAPSHOT_ROOT=/var/lib/cloudif/multiservice-deployment-executor/compose-snapshots
CLOUDIF_COMPOSE_RUNTIME_ROOT=/var/lib/cloudif/multiservice-deployment-executor/compose-runtime
CLOUDIF_COMPOSE_SNAPSHOT_MAX_BYTES=17179869184
CLOUDIF_SNAPSHOT_ARCHIVE_ATTEMPTS=3
CLOUDIF_SNAPSHOT_ARCHIVE_RETRY_DELAY_SECONDS=1.0
CLOUDIF_DEPLOYMENT_HEALTH_TIMEOUT_SECONDS=900
CLOUDIF_DEPLOYMENT_HEALTH_POLL_MILLISECONDS=2000
CLOUDIF_DEPLOYMENT_RECONFIGURE_TIMEOUT_SECONDS=900
CLOUDIF_DEPLOYMENT_MAX_CONCURRENT=2
```

Two optional switches, both off by default (contract differences D10/D11):

```ini
# Terminate TLS in-process (TLS 1.2+). Unset keeps the cleartext listener.
CLOUDIF_MULTISERVICE_DEPLOYMENT_TLS_CERT=/etc/cloudif/executor.crt
CLOUDIF_MULTISERVICE_DEPLOYMENT_TLS_KEY=/etc/cloudif/executor.key

# Use the shared Postgres schema instead of state.json. The DSN carries the
# password and is never logged.
CLOUDIF_MULTISERVICE_DEPLOYMENT_STATE_DSN=postgres://cloudiff_executor@10.62.90.20:5432/cloudiff?sslmode=verify-full&sslrootcert=/etc/cloudif/pg-ca.pem
```

`chmod 600`, owner root (or the dedicated user below). The token is read once
and never logged.

## 5. State export (SQLite → JSON)

`deployments.db` tables map 1:1 to the state document:

| SQLite | JSON |
|---|---|
| `deployments` | `deployments[deployment_id]` |
| `runtime_states` | `runtime_states["<project_slug>\u0000<environment>"]` |
| `compose_snapshots` | `snapshots[snapshot_id]` |
| `deployment_promotions` | `promotions[]` |

The Go fields are the same names; `services_json` → `services`,
`routes_json` → `routes`, `error_json` → `error` (raw JSON), `manifest_json` →
`manifest`, timestamps stay Unix seconds. `host_port`/`image_validation` remain
inside `services` exactly as stored.

The checked-in exporter implements this mapping, opens the source SQLite
read-only (`mode=ro`) and writes the output atomically with mode 0600. Run it
from the module root during the maintenance window:

```bash
python3 tools/export_state.py \
  --database /var/lib/cloudif/multiservice-deployment-executor/deployments.db \
  --output /root/state-export.json
```

It prints the per-table counts as JSON (`deployments`, `runtime_states`,
`compose_snapshots`, `deployment_promotions`). The mapping is covered by
`internal/state/export_test.go` (`TestLegacySQLiteExportParity`), which builds a
legacy SQLite fixture, verifies the source file is unchanged, loads the export
through `state.Open` and compares every field.

Compare the printed counts with `select count(*)` per table before installing
the file as `state.json` (mode 0600). Snapshots referencing `compose-snapshots/<snap>` must
have their directories copied/in-place **before** the Go service starts; it
verifies `private_spec_sha256` on every deploy, so a missing directory fails
closed with `compose_snapshot_private_spec_invalid`.

### 5.1 Alternative: Postgres backend

When the shared `cloudiff_executor` schema is available, apply
`sql/0001_multiservice_deployment_state.sql` once (reviewed migration job; the
agent never runs DDL) and set `CLOUDIF_MULTISERVICE_DEPLOYMENT_STATE_DSN`.
`OpenPostgres` verifies all four tables at boot and fails closed naming the
migration file when one is missing. To mimic the export above without SQLite,
read the legacy tables once and insert them into
`cloudiff_executor.multiservice_*` inside the same window; counts must match
before the Go unit starts. Rolling back to Python is unaffected either way:
`deployments.db` is never written by the Go binary.

## 6. systemd unit (hardened)

The unit ships in `deploy/cloudif-multiservice-deployment-executor-go.service`.
Install it **side by side** with the Python unit (different name,
`Conflicts=cloudif-multiservice-deployment-executor.service` guarantees the two
never bind `10.62.91.2:18230` at the same time). Nothing replaces the existing
unit file, so rollback is a `start`, not a reinstall:

```bash
install -o root -g root -m 0644 deploy/cloudif-multiservice-deployment-executor-go.service \
  /etc/systemd/system/cloudif-multiservice-deployment-executor-go.service
systemctl daemon-reload
```

```ini
[Unit]
Description=CloudIFF persistent multiservice deployment executor (Go)
After=network-online.target docker.service
Wants=network-online.target docker.service
StartLimitIntervalSec=0

[Service]
Type=simple
User=cloudiff-exec
Group=cloudiff-exec
SupplementaryGroups=docker
EnvironmentFile=/etc/cloudif/multiservice-deployment-executor.env
Environment=CLOUDIF_MULTISERVICE_DEPLOYMENT_EXECUTOR_HOST=10.62.91.2
Environment=CLOUDIF_MULTISERVICE_DEPLOYMENT_EXECUTOR_PORT=18230
Environment=CLOUDIF_MULTISERVICE_DEPLOYMENT_STATE_PATH=/var/lib/cloudif/multiservice-deployment-executor/state.json
Environment=CLOUDIF_MULTISERVICE_DEPLOYMENT_RUN_DIR=/run/cloudif-multiservice-deployment
# Wait for the daemon instead of failing the unit: `Requires=docker.service`
# without a retry is what left seven executors dead after the 2026-12-13 boot.
ExecStartPre=/bin/sh -c 'for i in $(seq 1 60); do docker version >/dev/null 2>&1 && exit 0; sleep 2; done; exit 1'
ExecStart=/srv/cloudif/app-pointers/multiservice-deployment-executor-go/bin/multiservice-deployment-executor
Restart=on-failure
RestartSec=2
TimeoutStartSec=30s
TimeoutStopSec=35s
KillSignal=SIGTERM

NoNewPrivileges=true
PrivateTmp=true
ProtectHome=true
ProtectSystem=strict
ReadWritePaths=/var/lib/cloudif/multiservice-deployment-executor /run/cloudif-multiservice-deployment
ReadOnlyPaths=/srv/cloudif/app-releases /srv/cloudif/app-pointers /etc/cloudif/multiservice-deployment-executor.env
PrivateDevices=false
ProtectClock=true
ProtectKernelLogs=true
ProtectControlGroups=true
ProtectKernelModules=true
ProtectKernelTunables=true
ProtectHostname=true
ProtectProc=invisible
ProcSubset=pid
RestrictNamespaces=true
RestrictSUIDSGID=true
LockPersonality=true
MemoryDenyWriteExecute=true
RestrictRealtime=true
RestrictAddressFamilies=AF_INET AF_INET6 AF_UNIX
CapabilityBoundingSet=
AmbientCapabilities=
RemoveIPC=true
UMask=0077
MemoryMax=256M
TasksMax=256
IPAddressAllow=10.62.92.7/32
IPAddressAllow=10.62.91.2/32
IPAddressAllow=127.0.0.0/8
IPAddressDeny=any

[Install]
WantedBy=multi-user.target
```

Notes:

- `Requires=docker.service` was **removed** on purpose: the reference unit's
  dependency failure is a known outage mode (`forja-code.md` §9.1). The unit now
  waits for the daemon and restarts on failure. If the operator insists on
  ordering, add `After=docker.service` only (never `Requires` without
  `Restart=`).
- `User=cloudiff-exec` with `SupplementaryGroups=docker` replaces root. Create
  the user and chown `state.json`, snapshot/runtime/bridge roots to it.
  `ProtectSystem=strict` + `ReadWritePaths` keeps the rest read-only.
- `IPAddressAllow/Deny` preserves the original source restriction
  (`hospedagem` 10.62.92.7, the host itself, loopback).
- Socket access: `/var/run/docker.sock` is reachable through the docker group;
  no `ReadWritePaths` entry is needed for the socket.

## 7. Cutover

The gated runbook (gates, canary, observation, abort criteria) is
**`CUTOVER.md`**; this section is only the command sequence.

```bash
systemctl stop cloudif-multiservice-deployment-executor.service   # Python
install -d -o cloudiff-exec -g cloudiff-exec -m 0700 \
  /var/lib/cloudif/multiservice-deployment-executor \
  /var/lib/cloudif/multiservice-deployment-executor/compose-snapshots \
  /var/lib/cloudif/multiservice-deployment-executor/compose-runtime \
  /var/lib/cloudif/multiservice-deployment-executor/bridges
# install state.json (0600, owner cloudiff-exec) from §5, or apply §5.1
systemctl daemon-reload
systemctl start cloudif-multiservice-deployment-executor-go.service
systemctl status --no-pager cloudif-multiservice-deployment-executor-go.service
```

Smoke checks (token is read from the env file without echoing it):

```bash
curl -fsS http://10.62.91.2:18230/healthz
curl -fsS http://10.62.91.2:18230/readyz
curl -fsS http://10.62.91.2:18230/health
```

> Do not paste the token on a command line (it lands in shell history/`ps`).
> Export `TOKEN` in an operator shell that already loaded the unit environment,
> or use `systemd-run --pty --pipe -p EnvironmentFile=…`.

Read-only parity checks:

```bash
curl -fsS -H "Authorization: Bearer $TOKEN" \
  "http://10.62.91.2:18230/v1/projects/<slug>/runtime-state?environment=homologation" | jq .
curl -fsS -H "Authorization: Bearer $TOKEN" \
  "http://10.62.91.2:18230/v1/compose-sources/<slug>" | jq '.source_digest, .edge_service'
curl -fsS -H "Authorization: Bearer $TOKEN" \
  "http://10.62.91.2:18230/v1/deployments/<dep_id>" | jq '.status'
```

Run the broker's `POST /v1/plan` and `POST /v1/validate` (side-effect free)
against the new executor through the existing `/cloudif/executor` proxy before
any real deploy. Then a homologation deploy of a disposable project.

## 8. Rollback

1. `systemctl stop cloudif-multiservice-deployment-executor-go.service`.
2. `systemctl start cloudif-multiservice-deployment-executor.service` (the
   Python unit was never replaced, so there is no pointer to move).
3. The Python unit uses `deployments.db`, which was never written by the Go
   binary.
4. Containers created by the Go executor are ordinary Docker objects with the
   same labels/prefixes; the Python executor can inspect/remove them. If a Go
   deploy is still running, deactivate it first through the Python API
   (`/v1/deployments/deactivate`) or remove by label
   `org.cloudiff.deployment=<dep_id>`.
5. Audit: compare `docker ps` for `cloudif-*`, publication bridges and the
   `state.json` deployment list.

Rollback is safe because:

- the Go binary never writes `deployments.db`;
- snapshot directories are append-only and named exactly as before;
- bridge/container names and labels are identical;
- `state.json` can be deleted (it is derived from live deploys + history).

## 9. Post-cutover monitoring

- `/readyz` every 30 s; alert after 2 consecutive failures.
- `/metrics`: watch `cloudiff_executor_requests_total{code="5xx"}`,
  `cloudiff_executor_inflight` (saturation), and the histogram p99.
- `journalctl -u cloudif-multiservice-deployment-executor -g '"level":"ERROR"'`.
- Disk: `compose-snapshots/` growth; `state.json` size (history grows with
  deployments/promotions; compact only with a maintenance window).
- Docker: no container with `org.cloudiff.deployment` label left after a failed
  deploy (the executor cleans up, but verify).

## 10. Decommission (only after the rollback window)

1. Keep the Python release and `deployments.db` for one retention cycle.
2. Remove the old pointer, keep the release tarball.
3. Do not delete `state.json` or snapshot directories: they are the only record
   of Go-era deployments until Postgres replaces the store.
