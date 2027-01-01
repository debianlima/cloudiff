# production-canary-executor (Go)

Go replacement for `cloudif-production-canary-executor.py` on **forja**
(`10.62.91.2:18219`). Same wire contract, same port, same Docker effects, no
Python runtime and no SQLite.

- Wire contract: [CONTRACT.md](CONTRACT.md)
- Migration, cutover, rollback, systemd: [MIGRATION.md](MIGRATION.md)
- Production cutover runbook: [CUTOVER.md](CUTOVER.md)
- Exact forja-only gate commands: [BLOCKED-HOST.md](BLOCKED-HOST.md)
- Current gate evidence: [STATUS.md](STATUS.md)
- ADR authorising Go: `../../ADR-0001-GO-AGENTS.md`

## What it does

`POST /v1/deploy` creates an isolated canary container from a rootless image
(`--read-only`, uid 65532, cap-drop ALL, 128 MiB, 128 pids, no published ports),
smoke-tests it on `:8080`, and moves the `cloudif-prod-canary` network alias to
it atomically; the previous release goes to `standby`. `POST /v1/rollback` moves
the alias back. `GET /v1/status` exposes the current release and the last 10.
Every deploy is idempotent by `execution_id` (`can_<24 hex>`).

## Layout

```
cmd/cloudiff-production-canary/   main: env → deps → listener → signal handling
internal/config/                  env parsing, defaults copied from Python
internal/executor/                deploy / rollback / status state machine
internal/state/                   JSON ledger (atomic write) + memory store
internal/engine/                  Docker port + scriptable fake (enginetest)
internal/dockerx/                 Docker Engine API adapter (unix/tcp, timeouts, retries)
internal/probe/                   canary smoke HTTP client (+ probetest fake)
internal/httpapi/                 routes, auth, body limits, error mapping
internal/metrics/                 Prometheus text (no dependency)
internal/logging/                 JSON logs, trace id, redaction
internal/app/                     http.Server lifecycle and graceful drain
internal/reconcile/               crash-window alias/orphan reconciler (CLI)
scripts/                          host gates, staging self-test, SQLite exporter, fixtures
deploy/                           hardened systemd unit, fixture image, gate evidence
```

## Build and test

Go 1.26.3, standard library only (no `go.sum`).

```bash
go test ./...
go vet ./...
gofmt -l .            # must print nothing

CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build -trimpath \
  -ldflags '-s -w' -o bin/cloudiff-production-canary ./cmd/cloudiff-production-canary
```

The result is a statically linked, stripped binary (~7.3 MB) with no cgo and no
runtime dependency.

## Gates

Off-host production gates are executable against any Linux + Docker host:

```bash
scripts/build-canary-fixtures.sh --out /tmp/canary-fixtures   # rootless v1/v2 images
scripts/self-test.sh --image-v1 <id> --image-v2 <id> --reset --stage-unit-path
```

`self-test.sh` runs 14 checks: real deploy, rootless/read-only inspection (plus a
runtime write probe), second release, rollback, p99, 3-release SQLite export
parity, `systemd-analyze verify`, `kill -9`, stale-alias split-brain, reconcile,
and same-`execution_id` retry. On forja, use `BLOCKED-HOST.md`; the runbook is
`CUTOVER.md`. `scripts/host-gate.sh` exposes each gate individually
(`preflight`, `deploy`, `rollback`, `alias-audit`, `crash-inject`,
`crash-simulate-alias`, `crash-recover`, `reconcile`, `export`, `systemd`,
`latency`).

## Configuration

Everything has the Python default; the only required variable is the token.
An empty token does not stop the process — every authenticated route answers
`401` (fail closed, same as Python).

| Variable | Default | Notes |
|---|---|---|
| `CLOUDIF_PRODUCTION_CANARY_TOKEN` | — | `Authorization: Bearer <token>` |
| `CLOUDIF_PRODUCTION_CANARY_BIND` | `10.62.91.2` | IP literal |
| `CLOUDIF_PRODUCTION_CANARY_PORT` | `18219` | |
| `CLOUDIF_PRODUCTION_CANARY_SLUG` | `atalhos-cloudif-iff1860746` | single-tenant |
| `CLOUDIF_PRODUCTION_CANARY_NETWORK` | `cloudif-production-canary` | |
| `CLOUDIF_PRODUCTION_CANARY_ALIAS` | `cloudif-prod-canary` | production alias |
| `CLOUDIF_PRODUCTION_CANARY_STATE` | `/var/lib/cloudif/production-canary/state.json` | JSON ledger |
| `CLOUDIF_DOCKER_HOST` / `DOCKER_HOST` | `unix:///var/run/docker.sock` | `tcp://host:port` also supported |
| `CLOUDIF_PRODUCTION_CANARY_MAX_BODY_BYTES` | `1048576` | |
| `CLOUDIF_PRODUCTION_CANARY_LOCK_WAIT` | `30s` | mutation slot wait → `503 busy` |
| `CLOUDIF_PRODUCTION_CANARY_MUTATION_TIMEOUT` | `120s` | whole deploy/rollback |
| `CLOUDIF_PRODUCTION_CANARY_SETTLE_DELAY` | `2s` | Python `time.sleep(2)` after start |
| `CLOUDIF_PRODUCTION_CANARY_PROBE_TIMEOUT` | `10s` | smoke HTTP timeout |
| `CLOUDIF_PRODUCTION_CANARY_READY_TIMEOUT` | `2s` | `/readyz` dependency checks |
| `CLOUDIF_PRODUCTION_CANARY_SHUTDOWN_TIMEOUT` | `30s` | drain deadline |
| `CLOUDIF_PRODUCTION_CANARY_LOG_LEVEL` | `info` | `debug|info|warn|error` |

## Run

```bash
export CLOUDIF_PRODUCTION_CANARY_TOKEN='…'
export CLOUDIF_PRODUCTION_CANARY_BIND=127.0.0.1     # local experiment
export CLOUDIF_PRODUCTION_CANARY_STATE=/tmp/canary/state.json
./bin/cloudiff-production-canary
```

A real deploy needs a Docker daemon and the `cloudif-production-canary` network.
On a development machine point `CLOUDIF_DOCKER_HOST=tcp://127.0.0.1:2375` at a
TCP-exposed daemon (npipe is deliberately unsupported).

```bash
curl -s http://127.0.0.1:18219/health
curl -s -H "Authorization: Bearer $TOKEN" http://127.0.0.1:18219/v1/status
curl -s http://127.0.0.1:18219/readyz
curl -s http://127.0.0.1:18219/metrics
```

## State

`state.json` mirrors the Python `releases` + `state` tables one-to-one
(including `result_json` as a string). It is written with temp file + `fsync` +
atomic rename and validated on every read. The legacy SQLite file is never
opened by the Go process; `scripts/export-sqlite-state.py` converts it once
during cutover (see MIGRATION.md §3).

## Guarantees beyond Python

- mutations are serialised (no interleaved deploys), excess gets `503 + Retry-After`;
- the distinctness gate runs before the alias switch, and post-switch/ledger
  failures restore the previous release's alias (no unrecorded container holds
  `cloudif-prod-canary`);
- `-reconcile` (also `ExecStartPre`) repairs the alias crash window: stale
  holders lose the alias, the running current release regains it, old labeled
  orphans are removed, and an empty/inconsistent ledger is report-only;
- every Docker call has a context and a timeout; reads retry, mutations don't;
- `/healthz` (liveness) is separate from `/readyz` (Docker + ledger);
- graceful drain on SIGTERM, structured logs with `trace_id` and redaction,
  constant-time token comparison, 1 MiB request cap.

Non-goals: multi-tenant, Postgres, queues/approval, changes to the Python
release (kept as rollback).
