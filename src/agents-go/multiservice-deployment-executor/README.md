# multiservice-deployment-executor (Go)

Go port of the CloudIFF **persistent multiservice deployment executor** that
today runs on `forja` as `cloudif-multiservice-deployment-executor.py` on
`10.62.91.2:18230`.

- Reference implementation:
  `E:/pgh-work/repos/cloudiff-work/components/runtime/current-apps/multiservice-deployment-executor-current/cloudif-multiservice-deployment-executor.py`
  (release `t074-apponly-v2-20261205`, 1904 lines).
- Authority for the migration: `C:/Users/aluno/pgh-work/cloudiff-go/ADR-0001-GO-AGENTS.md`.
- Scope of this directory: **no production access, no SSH, no secrets**. The
  binary is a candidate for cutover, not a cutover.

## What it does

The executor is the only component allowed to turn an approved deployment plan
into running containers:

| Capability | Routes |
|---|---|
| Classic artifact deployment (pinned `sha256:` images, rootless check, loopback ports) | `POST /v1/deployments` |
| Compose snapshot capture + durable deploy (paused rootfs/mount freeze) | `POST /v1/compose-snapshots/deploy`, `POST /v1/preview-runtime-snapshots` |
| Environment reconfiguration without recreating the deployment identity | `POST /v1/compose-deployments/reconfigure` |
| Homologation → production promotion of the *same* containers | `POST /v1/compose-deployments/promote` |
| Publication bridges (nginx in front of a deployment, stable alias) | `POST /v1/publication-bridges`, `/activate`, `/deactivate`, `POST /v1/compose-source-preview-bridge` |
| Lifecycle + inspection | `GET`/`DELETE /v1/deployments/{dep}`, `POST /v1/deployments/deactivate`, `GET /v1/compose-sources/{slug}`, `GET /v1/compose-snapshots/{snap}`, `DELETE /v1/compose-snapshots/{snap}`, `GET /v1/projects/{slug}/runtime-state` |

`CONTRACT.md` is the byte-level description of every route, payload and error.
`MIGRATION.md` is the systemd/cutover/rollback runbook.

## Layout

```
cmd/multiservice-deployment-executor/  entrypoint, run(), signal handling, TLS
internal/config/                       env configuration, fail-closed token
internal/contract/                     pure wire contract: canonical JSON,
                                       validation, typed errors, nginx render
internal/executor/                     orchestration (classic + compose + bridge)
internal/state/                        durable records: JSON document or Postgres
                                       (Backend interface), migration SQL in sql/
internal/pgwire/                       dependency-free PostgreSQL client (SCRAM)
internal/dockercmd/                    the only place that executes processes
internal/httpapi/                      exact route table, auth, headers, metrics
internal/jsonx/                        order-preserving JSON objects
internal/metrics/                      dependency-free Prometheus exposition
internal/testkit/                      scripted docker runner for tests
internal/integration/                  real-Docker suite (opt-in, 8 scenarios)
deploy/                                hardened side-by-side systemd unit (+ unit test)
tools/export_state.py                  read-only deployments.db -> state.json exporter
```

## Build

```bash
cd agents/multiservice-deployment-executor
go build ./...
go vet ./...
go test ./...
CGO_ENABLED=0 go build -trimpath -ldflags="-s -w" \
  -o dist/multiservice-deployment-executor ./cmd/multiservice-deployment-executor
```

Target: Go 1.26.3, static `linux/amd64` binary, no third-party modules.

## Integration suite (real Docker)

```bash
CLOUDIFF_MULTISERVICE_INTEGRATION=1 go test -count=1 -timeout 40m \
  ./internal/integration/ -v
```

It builds local images, creates containers/networks/volumes with the executor's
own labels and removes everything at the end. Nothing touches production. Bind
mounts (publication bridges) additionally need
`CLOUDIFF_INTEGRATION_BIND_MOUNTS=1` and a pre-shared
`CLOUDIFF_INTEGRATION_BIND_ROOT`; see `BLOCKED-HOST.md`.

## Artifact smoke (the real binary on Linux)

```bash
docker build -t cloudiff-exec-smoke:local -f deploy/Dockerfile.smoke dist
docker run --rm --tmpfs /tmp -p 127.0.0.1::18230 \
  -e CLOUDIF_MULTISERVICE_DEPLOYMENT_EXECUTOR_TOKEN=smoke-token \
  -e CLOUDIF_MULTISERVICE_DEPLOYMENT_EXECUTOR_HOST=0.0.0.0 \
  -e CLOUDIF_MULTISERVICE_DEPLOYMENT_EXECUTOR_PORT=18230 \
  -e CLOUDIF_MULTISERVICE_DEPLOYMENT_STATE_PATH=/tmp/state/state.json \
  cloudiff-exec-smoke:local
```

`/healthz` answers 200, `/v1/*` stays 401 without the token and `/readyz`
reports 503 because the scratch image has no Docker CLI — the same fail-closed
behaviour the unit has when the daemon is missing.

## Run (staging / cutover dry run)

```bash
export CLOUDIF_MULTISERVICE_DEPLOYMENT_EXECUTOR_TOKEN="$(cat /etc/cloudif/multiservice-deployment-executor.env | ...)"
export CLOUDIF_MULTISERVICE_DEPLOYMENT_EXECUTOR_HOST=10.62.91.2
export CLOUDIF_MULTISERVICE_DEPLOYMENT_EXECUTOR_PORT=18230
export CLOUDIF_MULTISERVICE_DEPLOYMENT_STATE_PATH=/var/lib/cloudif/multiservice-deployment-executor/state.json
./dist/multiservice-deployment-executor
```

The process refuses to start without a token and without a writable state
directory. It logs JSON to stdout (journald) and never logs the token, request
bodies or variable values.

Probes:

```bash
curl -fsS http://10.62.91.2:18230/healthz
curl -fsS http://10.62.91.2:18230/readyz
curl -fsS http://10.62.91.2:18230/metrics | head
curl -fsS http://10.62.91.2:18230/health          # contract endpoint, public
```

## Design decisions worth knowing

- **State is one JSON document, atomically replaced (0600), or Postgres behind
  the same `state.Backend`.** The migration rules forbid a new SQLite database;
  `CLOUDIF_MULTISERVICE_DEPLOYMENT_STATE_DSN` switches to
  `cloudiff_executor.multiservice_*` (schema in `sql/`, applied by migration; the
  agent never runs DDL and fails closed when it is missing). Records keep the
  reference columns.
- **Docker stays behind `dockercmd.Runner`.** Production uses the CLI exactly
  like the Python agent (`docker run/create/inspect/export/cp/…`); unit tests use
  a scripted runner, so `go test ./...` never touches a daemon. The real-Docker
  suite is a separate, opt-in package.
- **Contract first.** `internal/contract` has no I/O: canonical hashing,
  regexes, status codes and the nginx renderer are unit-tested against values
  produced by the Python implementation.
- **Liveness and readiness are separate** (`/healthz` vs `/readyz`), fixing the
  pattern where `/health` authenticated against Komodo.
- **Bounded concurrency.** Deploys take a semaphore slot; saturation answers
  `429 executor_busy` immediately instead of parking the request or spawning
  unbounded goroutines.
- **TLS is opt-in** (`CLOUDIF_MULTISERVICE_DEPLOYMENT_TLS_CERT`/`_KEY`, TLS 1.2+);
  unset keeps the exact cleartext listener of the release.
- **Rollback is a unit switch**: the Go systemd unit is installed side by side
  (`deploy/*-go.service`, `Conflicts=` the Python unit), so rollback is
  `stop go && start python` — no release pointers to move.
- **No third-party code**, including the PostgreSQL client (`internal/pgwire`,
  SCRAM-SHA-256 implemented with stdlib crypto). `go.mod` stays dependency-free.

## Status

See `STATUS.md` (implemented, verified, known gaps), `CUTOVER.md` (gated runbook),
`BLOCKED-HOST.md` (what this workstation cannot prove) and `evidence/local-final.log`
(local gate evidence).
