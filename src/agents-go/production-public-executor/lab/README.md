# lab — cutover gate harness

A throwaway Linux host (validated on WSL Ubuntu 24.04, systemd 255, Docker 29)
that runs the **real** systemd unit and the **real** Docker daemon against a
lab-only network, so the gates that cannot be observed on a Windows build host
(deploy effects, alias moves, crash convergence, sandbox, p99) are measured
instead of asserted.

It never touches forja: the unit name, environment file, containers, images and
network are lab-scoped, and `down` removes them.

## What a full run proves

| # | Scenario | Gate |
|---|---|---|
| S5 | Legacy SQLite → `state.json` (dry-run, import, refusal of a second import) | migration |
| M2 | Imported ledger served unchanged; alias holder adopted without a deploy | import parity |
| M3 | Deploy: hardened `docker create`, connect, start, internal probe, alias move, external probe | effect path |
| M4 | Idempotent replay: `idempotent:true`, no `release_id`, no second container | idempotency |
| M5 | External digest mismatch: 502 `RuntimeError`, alias restored, candidate removed, no id consumed | revert |
| M6 | Rollback to the imported release: `from/to`, alias back, statuses | rollback |
| M7 | `kill -9` after the alias switch: systemd restarts, reconcile finalises the release | crash convergence |
| M8 | `kill -9` before the alias switch: candidate removed, alias untouched | crash convergence |
| M9 | Graceful restart: byte-identical status | durability |
| M10 | Alias detached outside the process: `/readyz` 503 within one interval, 200 after restore | readiness |
| M11 | p99 for `/health`, `/v1/status`, `/metrics`, and `/v1/status` during a deploy | latency |
| M12 | `systemd-analyze verify`, exposure score, real unit properties, Docker CLI under the sandbox | systemd |
| M13 | `state-migrate -export-sql` applied to a fresh Python schema: rows, pointer and `sqlite_sequence` | rollback SQL |
| M14 | Strict state dir: legacy SQLite without import and missing ledger exit 1 with the operator message; opt-in starts | fail-closed |

Reference run (2026-12-14): **89 PASS, 0 FAIL**, log in
`evidence/run-20261214-123041.log`; host/unit snapshot in
`evidence/gates-20261214-130010.txt`.

## Build

Binaries are cross-compiled on the build host and baked into scratch images.
`lab/tools` is a separate Go module, so it never affects `go test ./...` of the
service.

```sh
cd agents/production-public-executor
mkdir -p lab/bin
CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build -trimpath \
  -ldflags '-s -w -X main.version=0.1.0' -o lab/bin/production-public-executor \
  ./cmd/production-public-executor
CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build -trimpath -ldflags '-s -w' \
  -o lab/bin/state-migrate ./cmd/state-migrate
cd lab/tools
CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build -trimpath -ldflags '-s -w' -o ../bin/labweb ./web
CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build -trimpath -ldflags '-s -w' -o ../bin/labgateway ./gateway
CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build -trimpath -ldflags '-s -w' -o ../bin/labload ./loadgen
```

Image builds happen inside the lab host and need the Docker daemon and network
access for `alpine:3.20`.

## Run

```sh
# as root on the lab host (WSL: wsl -d Ubuntu-24.04 -e bash -lc '...')
MODULE=/mnt/c/Users/aluno/pgh-work/cloudiff-go/agents/production-public-executor
bash $MODULE/lab/run-lab.sh setup      # user, network, images, SQLite fixture, import, unit
bash $MODULE/lab/run-lab.sh scenarios  # M2..M14 (service must be running)
bash $MODULE/lab/run-lab.sh all        # setup + scenarios, resets the lab first
bash $MODULE/lab/run-lab.sh down       # lab-scoped teardown
```

`all` is idempotent: it stops the unit, removes lab containers, recreates the
SQLite fixture and re-imports, so every run starts from 3 releases with release
3 holding the alias.

Logs land in `lab/evidence/run-<timestamp>.log` (copied from the host's tee).

## Lab-only deviations (all documented in VALIDATION.md)

| Deviation | Production | Lab | Why |
|---|---|---|---|
| Listen address | `10.62.91.2:18220` | `127.0.0.1:18220` | `10.62.91.2` exists only on forja; port and routes are unchanged |
| Environment file | `/etc/cloudif/production-public.env` | `/etc/cloudif/production-public-lab.env` | never touch the production env file or token |
| Gateway | CloudIFF publication gateway on `:18150` | `labgateway` Go proxy on `127.0.0.1:18150` | same alias-resolution contract, plus control modes (`stale`, `slow`, `fail`) |
| Candidate images | real publication images | `cloudif-lab-web:v1..v3`, scratch, `USER 65532:65532`, fixed body | distinct digests per release and a rootless proof |
| Pre-cutover container | Python-created, no Go labels | `cloudif-prod-public-legacy000003`, no labels | exercises the label-less adoption path |
| Teardown | — | removes only `production-public*` state dirs | other projects keep `portal/`, `production-canary/`, `reconcile-queue/` under `/var/lib/cloudif` |

## Files

| Path | Purpose |
|---|---|
| `run-lab.sh` | the harness (setup / scenarios / down) |
| `unit/cloudif-production-public-executor.lab.service` | the production unit with the two lab values |
| `docker/web.Dockerfile` | scratch, non-root, fixed-body candidate |
| `docker/gateway.Dockerfile` | scratch lab gateway |
| `tools/web`, `tools/gateway`, `tools/loadgen` | lab binaries (separate module) |
| `bin/` | cross-compiled binaries (not committed anywhere; rebuild with the commands above) |
| `evidence/` | real logs from the reference runs |

## Known lab artifacts

- **Gateway keep-alive.** An HTTP proxy that pools upstream connections keeps
  serving the pre-switch container after the alias moves, so the executor's
  digest gate fires (`external_health_mismatch`). `labgateway` therefore
  disables upstream keep-alive. Production gateways must be classified the same
  way before cutover (`BLOCKED-HOST.md` §3).
- **A/B contamination.** The pre-fix latency comparison runs a second binary
  against the same network; it can adopt containers into its own copy of the
  ledger. Run `all` again to return to the clean fixture.
