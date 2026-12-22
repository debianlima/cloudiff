# production-public-executor (Go)

Go implementation of the CloudIFF **production-public** blue-green executor.
It replaces the 85-line Python agent on `forja` (`10.62.91.2:18220`) while
preserving its HTTP contract: same routes, request bodies, response fields,
validation order, error codes, alias switch, smoke checks and rollback
semantics.

Status: **gates closed in the lab; nothing deployed.** The cutover is gated
only on the forja-only golden capture (`BLOCKED-HOST.md`). See
[`CUTOVER.md`](CUTOVER.md) for the gate and rollback plan and
[`VALIDATION.md`](VALIDATION.md) for the evidence.

## Why this agent

The Python executor is small but sits on the most sensitive path in the
platform: it moves the Docker network alias `cloudif-production-active`
between two containers after verifying the same body digest internally and
through the public gateway. The Go version keeps that sequence, adds a
context deadline, serialises mutations, exposes `/readyz` and `/metrics`, and
replaces the local SQLite file with an atomically replaced JSON ledger plus
Docker labels.

See:

- [`CONTRACT.md`](CONTRACT.md) — frozen HTTP/state contract and differences.
- [`MIGRATION.md`](MIGRATION.md) — SQLite import, systemd unit, cutover and
  rollback runbook.
- [`CUTOVER.md`](CUTOVER.md) — go/no-go gates, window steps, rollback triggers.
- [`BLOCKED-HOST.md`](BLOCKED-HOST.md) — the commands that must run on `forja`.
- [`VALIDATION.md`](VALIDATION.md) — what was executed, with real output.
- [`STATUS.md`](STATUS.md) — inventory and gate summary.
- [`lab/README.md`](lab/README.md) — the Linux harness that runs the real unit
  against a real Docker daemon.

## Layout

```text
cmd/production-public-executor/   service entry point
cmd/state-migrate/                legacy SQLite JSON -> state.json (+ export SQL)
deploy/                           installable systemd unit (+ optional watchdog service/timer)
scripts/                          golden capture/verify, preflight, rollback, watchdog,
                                  gateway classifier and selftest (see scripts/README or below)
HOST-VALUES.md                    forja worksheet with commands and blank observed values
internal/config/                  environment configuration and validation
internal/docker/                  Runtime interface + docker CLI implementation
internal/executor/                deploy/rollback/status/reconcile state machine
internal/httpapi/                 exact HTTP handler, auth, metrics
internal/legacy/                  SQLite JSON snapshot conversion
internal/probe/                   internal/external body-digest probes
internal/retry/                   bounded retry for read-only Docker calls
internal/state/                   JSON ledger, strict loader, atomic store
lab/                              real-daemon harness (separate Go module)
```

No third-party dependencies. The binary is static (`CGO_ENABLED=0`).

## Build and test

```sh
go test ./...
go vet ./...
bash scripts/selftest.sh      # operator script syntax/classification/guards
CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build -trimpath \
  -ldflags '-s -w -X main.version=dev' \
  -o bin/production-public-executor ./cmd/production-public-executor
CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build -trimpath \
  -o bin/golden-verify ./cmd/golden-verify
```

For the migration helper:

```sh
CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build -trimpath \
  -o bin/state-migrate ./cmd/state-migrate
```

## Run

Only `CLOUDIF_PRODUCTION_PUBLIC_TOKEN` is mandatory. Defaults match the Python
agent and its systemd unit.

```sh
export CLOUDIF_PRODUCTION_PUBLIC_TOKEN='...'      # from /etc/cloudif/production-public.env
./bin/production-public-executor
```

| Variable | Default |
|---|---|
| `CLOUDIF_PRODUCTION_PUBLIC_TOKEN` | **required** |
| `CLOUDIF_PRODUCTION_PUBLIC_LISTEN` | `10.62.91.2:18220` |
| `CLOUDIF_PRODUCTION_PUBLIC_STATE_DIR` | `/var/lib/cloudif/production-public` |
| `CLOUDIF_PRODUCTION_PUBLIC_NETWORK` | `cloudif-publications` |
| `CLOUDIF_PRODUCTION_PUBLIC_ALIAS` | `cloudif-production-active` |
| `CLOUDIF_PRODUCTION_PUBLIC_SLUG` | `atalhos-cloudif-iff1860746` |
| `CLOUDIF_PRODUCTION_PUBLIC_URL` | `https://cloudiff.duckdns.org/production/atalhos-cloudif-iff1860746/` |
| `CLOUDIF_PRODUCTION_PUBLIC_EXTERNAL_URL` | `http://10.62.91.2:18150/production/atalhos-cloudif-iff1860746/` |
| `CLOUDIF_PRODUCTION_PUBLIC_DOCKER_BIN` | `docker` |
| `CLOUDIF_PRODUCTION_PUBLIC_INTERNAL_PORT` | `8080` |
| `CLOUDIF_PRODUCTION_PUBLIC_MAX_REQUEST_BODY` | `1048576` |
| `CLOUDIF_PRODUCTION_PUBLIC_STATE_ALLOW_EMPTY` | `false` (production: keep it unset) |
| `CLOUDIF_LOG_LEVEL` | `info` |

`CLOUDIF_PRODUCTION_PUBLIC_STATE_ALLOW_EMPTY` only exists for a genuine first
deploy with no legacy ledger. Leave it unset on `forja`: after the import the
service must fail closed when `state.json` is missing, and it also refuses a
directory that contains `state.sqlite3` without an imported ledger.

On Windows-based rehearsals use a native state path (`C:/Users/...`); an MSYS
path such as `/c/Users/...` is read by the native binary as `C:\c\Users\...`
and the strict loader will refuse to start.

## Operator scripts (forja host)

| Script | Use |
|---|---|
| `scripts/golden-capture.sh --out DIR` | Read-only capture (GET + invalid POST bodies); token from `--env-file`, never argv |
| `bin/golden-verify -dir DIR -mode python\|go` | Verify capture against `CONTRACT.md` (exit 0 = pass) |
| `scripts/classify-gateway.sh --container GW` | Read-only gateway keep-alive/DNS classification |
| `scripts/preflight.sh --window-dir DIR --backup-state` | G4 preflight; saves the Python unit backup and baseline/ledger backup |
| `scripts/rollback.sh --window-dir DIR` | Dry-run by default; `--yes` performs CUTOVER §5 rollback, refusing a non-Python unit backup |
| `scripts/watchdog.sh` | Report-only health/readiness/alias/gateway check; add `--restart` explicitly if wanted |
| `scripts/selftest.sh` | Local fixture/syntax tests; no production access |

See `HOST-VALUES.md` for the commands and blank observed-value worksheet; host
results must be filled on `forja`, never inferred from the build host.

## Endpoints

| Method | Path | Auth | Purpose |
|---|---|---|---|
| GET | `/health` | no | Python-compatible liveness: `{"ok":true,"service":"production-public-executor"}` |
| GET | `/healthz` | no | Alias of `/health` |
| GET | `/readyz` | no | Docker reachable, state persisted, alias attached |
| GET | `/metrics` | no | Prometheus text exposition |
| GET | `/v1/status` | Bearer | Current release, history (20), public URL |
| POST | `/v1/deploy` | Bearer | Create, smoke, switch alias, record release |
| POST | `/v1/rollback` | Bearer | Move alias back to the previous release |

`/health`, `/v1/status`, `/v1/deploy` and `/v1/rollback` keep the Python
status codes, bodies and `error` values. `/healthz`, `/readyz` and `/metrics`
are additive; old clients ignore them.

Metrics exposed:

```text
cloudiff_production_public_requests_total{method,route,status}
cloudiff_production_public_deploy_total{result}
cloudiff_production_public_rollback_total{result}
cloudiff_production_public_operation_duration_seconds_sum{operation}
cloudiff_production_public_operation_duration_seconds_count{operation}
cloudiff_production_public_ready
cloudiff_production_public_build_info{version,go_version}
```

## Deploy sequence (preserved)

1. Validate the exact body keys, slug, `prd_[0-9a-f]{24}` execution id and
   `sha256:[0-9a-f]{64}` image id, in the Python order.
2. `docker image inspect` and reject `User` empty/`0`/`root`
   (`image_not_rootless`).
3. Return the recorded result when the execution id already succeeded
   (`idempotent:true`, no `release_id` — as in Python).
4. Reserve a **pending** attempt in the ledger; failed attempts never consume
   a visible release id or appear in `/v1/status`.
5. `docker rm -f` (ignored), `docker create` with read-only root, user
   `65532:65532`, 16 MB tmpfs, 192 MB memory, 160 pids, `--cap-drop ALL`,
   `no-new-privileges`, then connect without alias, start and wait 2 s.
6. Internal smoke: container IP on `cloudif-publications`, port `8080`, body
   SHA-256 and size.
7. Drain the alias from the previous release, attach it to the candidate, wait
   1 s, fetch the public gateway URL and require `200` plus the same SHA-256.
8. On success record the release and mark the previous one `standby`. On any
   failure restore the previous alias and remove the unserved candidate.

## State

`state.json` holds `version`, `next_release_id`, `current_release_id`,
`releases` (visible history) and `pending` (in-flight attempts). Writes are
write-fsync-rename with mode `0600`; no SQLite, no embedded database, no new
service. A missing ledger is fatal, and a corrupt one stops startup rather than
being replaced (`CONTRACT.md` §8.14–8.15). `/v1/status` serves the last
committed snapshot, so a deploy holding the write lock cannot stall reads.

New containers carry identity labels:

```text
cloudif.project=<slug>
cloudif.stage=production-public
cloudif.role=production-public-web
cloudif.execution_id=prd_...
cloudif.image_id=sha256:...
cloudif.previous_release_id=<id>     (when present)
cloudif.created_at=<unix>
cloudif.managed_by=cloudif-production-public-executor-go
```

The alias holder is the routing truth during startup reconciliation. Python
containers imported from SQLite have no labels; the reconciler also inspects
containers named by the ledger, so the first Go start recognises the existing
production container.

## Security

- Bearer token only from the environment; never logged or returned.
- Constant-time token comparison.
- Containers: rootless user, read-only rootfs, no capabilities,
  `no-new-privileges`, bounded tmpfs/memory/pids.
- The Docker socket is root-equivalent; run under a dedicated user in the
  `docker` group and keep the systemd hardening from `MIGRATION.md`.
- No secrets in the repository, state file or responses
  (`secrets_exposed:false` everywhere).

## License / provenance

Internal CloudIFF component. Python source of truth:
`components/runtime/current-apps/production-public-executor-current/cloudif-production-public-executor.py`
(SHA-256 `62d23374b670a9a5c76626fcc9739fa621026b1354233bba87561873b2de6483`).
