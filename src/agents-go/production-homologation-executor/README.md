# production-homologation-executor (Go)

Go implementation of the CloudIFF disposable production-homologation
executor, replacing the 88-line Python service
(`components/runtime/current-apps/production-homologation-executor-current/cloudif-production-homologation-executor.py`)
under [ADR-0001](../../ADR-0001-GO-AGENTS.md).

It deploys a hardened, disposable candidate container on the
`cloudif-publications` Docker network, proves its health payload, moves the
`cloudif-prod-homologation` alias to it atomically, and can roll back to the
previous release. The HTTP contract on port **18217** is preserved; see
[CONTRACT.md](CONTRACT.md) and [MIGRATION.md](MIGRATION.md).

Status: **RC-2 — code and lab gates green, production cutover not approved**.
See [STATUS.md](STATUS.md), [CUTOVER.md](CUTOVER.md) (gate register and
rollback) and [VALIDATION.md](VALIDATION.md) (measured evidence).

## Build

```sh
go build ./cmd/production-homologation-executor
CGO_ENABLED=0 go build -trimpath -ldflags "-s -w" -o production-homologation-executor ./cmd/production-homologation-executor
```

Go 1.26.3, standard library only, no SQLite driver, no third-party modules.

## Run

```sh
export CLOUDIF_PRODUCTION_HOMOLOGATION_TOKEN=...        # required for protected routes
export CLOUDIF_HOMOLOGATION_BIND=10.62.91.2:18217       # default
export CLOUDIF_HOMOLOGATION_STATE_PATH=/var/lib/cloudif/production-homologation/state.json
./production-homologation-executor serve
```

Without a token the process still starts but every protected route answers
401 (fail closed), exactly like the Python executor.

### Configuration

| Variable | Default | Meaning |
|---|---|---|
| `CLOUDIF_PRODUCTION_HOMOLOGATION_TOKEN` | *(empty)* | Bearer token; empty means fail closed |
| `CLOUDIF_HOMOLOGATION_BIND` | `10.62.91.2:18217` | Listen address |
| `CLOUDIF_HOMOLOGATION_STATE_PATH` | `/var/lib/cloudif/production-homologation/state.json` | Durable release log |
| `CLOUDIF_HOMOLOGATION_PROJECT_SLUG` | `atalhos-cloudif-iff1860746` | Single-tenant slug |
| `CLOUDIF_HOMOLOGATION_NETWORK` | `cloudif-publications` | Publication network |
| `CLOUDIF_HOMOLOGATION_ALIAS` | `cloudif-prod-homologation` | Network alias |
| `CLOUDIF_HOMOLOGATION_DOCKER_BIN` | `docker` | Docker CLI path |
| `CLOUDIF_HOMOLOGATION_DEPLOY_TIMEOUT` | `3m` | Deploy deadline |
| `CLOUDIF_HOMOLOGATION_ROLLBACK_TIMEOUT` | `2m` | Rollback deadline |
| `CLOUDIF_HOMOLOGATION_DOCKER_TIMEOUT` | `45s` | Per-docker-command deadline |
| `CLOUDIF_HOMOLOGATION_SMOKE_TIMEOUT` | `10s` | Smoke HTTP deadline |
| `CLOUDIF_HOMOLOGATION_SETTLE_AFTER_START` | `2s` | Wait after `docker start` |
| `CLOUDIF_HOMOLOGATION_SETTLE_AFTER_SWITCH` | `1s` | Wait after alias switch |
| `CLOUDIF_HOMOLOGATION_SHUTDOWN_TIMEOUT` | `20s` | Graceful drain. **Production sets `180s`** (see `deploy/`): a shorter budget than `DEPLOY_TIMEOUT` lets a `systemctl stop` abort an alias switch |
| `CLOUDIF_HOMOLOGATION_READY_TIMEOUT` | `3s` | `/readyz` dependency budget |
| `CLOUDIF_HOMOLOGATION_MAX_BODY_BYTES` | `65536` | POST body cap |
| `CLOUDIF_HOMOLOGATION_SMOKE_PORT` | `8080` | Candidate health port |
| `CLOUDIF_HOMOLOGATION_LOG_LEVEL` | `info` | `debug|info|warn|error` |

## Routes

| Method | Route | Auth | Purpose |
|---|---|---|---|
| GET | `/health`, `/healthz` | no | liveness, exact Python body |
| GET | `/readyz` | no | state + Docker readiness |
| GET | `/metrics` | no | Prometheus text |
| GET | `/v1/status` | Bearer | current release + 10-entry history |
| POST | `/v1/deploy` | Bearer | create, smoke, alias switch |
| POST | `/v1/rollback` | Bearer | restore the previous release |

## Layout

```
cmd/production-homologation-executor/  main
internal/config/                       env parsing and validation
internal/domain/                       frozen contract types, error codes, state model
internal/state/                        JSON state store + legacy SQLite importer
internal/runtime/                      Docker CLI port and implementation
internal/homologation/                 deploy/rollback/status orchestration
internal/httpapi/                      HTTP contract, auth, envelopes, metrics
internal/metrics/                      dependency-free Prometheus registry
internal/testkit/                      in-memory test doubles
internal/cli/                          serve, version, import-state
deploy/                                hardened systemd unit + env template
scripts/                               lab harness, preflight, soak, rollback drill
```

## Verification and cutover

```sh
scripts/preflight.sh                  # read-only host inspection
scripts/soak.sh --duration 24h        # /health p99, RSS, error rate
scripts/rollback-drill.sh --base-url ... --image sha256:... --token ...
scripts/lab-real-docker.sh --legacy /path/to/cloudif-production-homologation-executor.py
```

The lab harness runs the Python executor and this binary against the same
Docker daemon, replays a 31-step scenario on both and diffs status, headers and
body. The gate register, window plan and rollback are in
[CUTOVER.md](CUTOVER.md); the steps that need the production host are in
[BLOCKED-HOST.md](BLOCKED-HOST.md).

## Tests

```sh
go test ./...
go vet ./...
go test -race ./internal/homologation ./internal/httpapi
```

Coverage: contract envelopes and key order, auth ordering, idempotent replay,
alias switching, rollback, validation codes, docker argument construction,
smoke digesting, state atomicity and migration, metrics, concurrency.

## Migration tooling

```sh
production-homologation-executor import-state \
  --from /var/lib/cloudif/production-homologation/state.sqlite3 \
  --to   /var/lib/cloudif/production-homologation/state.json
```

Read-only on the legacy database; requires the `sqlite3` CLI (3.33+ for
`-json`). Details and rollback in [MIGRATION.md](MIGRATION.md).
