# VALIDATION — production-public-executor (Go)

Date: **2026-12-14 16:10 UTC** (13:10 local, UTC-03:00)
Module: `github.com/debianlima/cloudiff/agents/production-public-executor`
Hosts: Windows 11 / Go **1.26.3 windows/amd64** for build and unit gates;
throwaway Linux lab (WSL Ubuntu 24.04.4, **systemd 255**, **Docker 29.1.3**,
network `172.23.0.0/16`, real alias `cloudif-production-active`) for the daemon,
sandbox, crash and latency gates.
Inputs: `CONTRACT.md`, `STATUS.md`, `MIGRATION.md`, `CUTOVER.md`,
`BLOCKED-HOST.md`, `ADR-0001-GO-AGENTS.md`,
`E:/pgh-work/reports/cloudiff-agents-20261213/forja-code.md` (`production-public`:
85 lines, port 18220, network `cloudif-publications`, alias
`cloudif-production-active`) and `forja-rea.md`.
Workspace is **not** a git repository; evidence is by command output, file size
and SHA-256, plus the logs in `lab/evidence/`.

**Veredito (PT-BR): APROVADO PARA O LABORATÓRIO E PARA A JANELA — com uma
pendência que só existe em forja.** Os quatro gates P1 que faltavam (Docker real
e alias, systemd, `kill -9`, p99) e os dois P2 (`STATE_DIR` ausente e `/readyz`
desatualizado) estão fechados com execução real, não com análise. A captura
golden contra o serviço Python em produção continua bloqueada por acesso a
forja (`BLOCKED-HOST.md` §2) e é pré-requisito da janela, não deste módulo.

**Verdict: GATES CLOSED (lab) — the production window is still gated on the
forja-only golden capture.** Contract-conformant on every locally observable
surface, now including real Docker effects, the real sandbox, crash
convergence, latency and the SQLite round trip.

---

## 1. Scope and method

- Static review of the module after this pass.
- Build-host gates: `gofmt`, `go vet` (host and `GOOS=linux`), `go build`,
  `go test` (`-count=1`, `-count=3 -shuffle=on`, `-race`), coverage, static
  Linux cross-build, version flag.
- **Lab gates (new in this pass):** a Linux host with systemd as PID 1 and a
  real Docker daemon runs the production unit (two lab-only values, §4), a real
  `172.23.0.0/16` network and the real alias name. The harness installs the
  unit, imports a real SQLite fixture, then drives deploys, replays, mismatch
  reverts, rollbacks, `kill -9` in both crash windows, alias detach, latency
  load, strict state-dir refusals and the SQL export round trip.
- **No production access, no SSH, no secrets, no other module was touched.**
  The lab user, unit, containers, images and network are lab-scoped and were
  removed by `lab/run-lab.sh down`; other projects' resources under
  `/var/lib/cloudif` (`portal/`, `production-canary/`, `reconcile-queue/`) and
  the `cloudif-production-canary` network were left untouched.

## 2. Changes in this pass

| Change | Files | Why |
|---|---|---|
| P2-5 — fail-closed state directory | `internal/state/store.go`, `internal/config/config.go`, `cmd/production-public-executor/main.go` | A missing `state.json` (or a legacy `state.sqlite3` with no import) now stops startup with an actionable error instead of starting an empty ledger that would adopt the live alias container and renumber history |
| P2-6 — readiness refresh | `internal/executor/reconcile.go` | `/readyz` re-inspects the current release's container on every 30 s readiness tick, so an alias detached outside the process is reported within one interval instead of after a 300 s reconcile |
| P3-8 — status latency | `internal/executor/service.go` | `/v1/status` answers from the last committed snapshot while a mutation holds the write lock, so a 120 s deploy cannot stall status reads. Visible state is the pre-operation ledger, as in Python |
| Tests | `internal/state/state_test.go`, `internal/config/config_test.go`, `internal/executor/service_test.go` | +5 tests: strict loader (2), allow-empty config (1), readiness alias refresh (1), status during a blocked deploy (1) |
| Unit file | `deploy/cloudif-production-public-executor.service` | The unit is now a real file installed by the runbook, not a fenced block that can drift |
| Docs | `CUTOVER.md` (new), `BLOCKED-HOST.md` (new), `lab/README.md` (new), `CONTRACT.md` §3/§8.15–17, `MIGRATION.md` §2/§4/§5/§6/§8/§9, `STATUS.md`, `README.md` | Gate, rollback, forja-only commands and the new documented differences |
| Harness | `lab/` (separate Go module), `lab/bin/` build output | Reproducible real-daemon gates |

No wire change: routes, key sets, error codes, status field order, port 18220,
network and alias names are unchanged.

## 3. Gates executed (real output)

| Gate | Command | Result |
|---|---|---|
| Format | `gofmt -l .` | empty |
| Vet (host) | `go vet ./...` | exit 0 |
| Vet (Linux) | `GOOS=linux GOARCH=amd64 go vet ./...` | exit 0 |
| Build | `go build ./...` | exit 0 |
| Tests | `go test ./... -count=1` | 8/8 packages `ok`, exit 0 |
| Tests (repeat/shuffle) | `go test ./... -count=3 -shuffle=on` | 8/8 `ok` |
| Race | `go test -race ./... -count=1` | 8/8 `ok` |
| Test inventory | `grep '^func Test' internal/*/*_test.go \| wc -l` | **89** test functions |
| Coverage | `go test ./... -cover` | config 83.5%, docker 43.4%, executor 73.4%, httpapi 84.5%, legacy 86.2%, probe 78.0%, retry 82.1%, state 74.5% |
| Cross-build (service) | `CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build -trimpath -ldflags '-s -w -X main.version=0.1.0'` | `ELF 64-bit LSB executable, x86-64, statically linked, stripped`, **7,319,714 bytes**, SHA-256 `0eb09ca8bdeebfcfd72d13196dd1731abf1a4b0343909c28d98753ab01975866` |
| Cross-build (helper) | same flags for `./cmd/state-migrate` | static ELF, **2,355,362 bytes**, SHA-256 `e2823373d05e163530cb3f269ca4b08b0652057a94b206b9985d2c668ac5be16` |
| Version | `go run ./cmd/production-public-executor -version` | `dev`; ldflags build prints `0.1.0` |
| Lab matrix | `bash lab/run-lab.sh all` | **89 PASS, 0 FAIL** (`lab/evidence/run-20261214-123041.log`) |

No flaky, order-dependent or timing-sensitive failure appeared with
`-count=3 -shuffle=on` or under `-race`.

## 4. Lab environment (executed)

```text
Ubuntu 24.04.4 LTS · Linux 6.18 (WSL2) · systemd 255 (255.4-1ubuntu8.18)
Docker 29.1.3 (client and server) · network cloudif-publications 172.23.0.0/16
alias cloudif-production-active · service user cloudif-prod-public (system, docker group)
unit cloudif-production-public-executor.service [LAB]
```

Two values differ from `deploy/cloudif-production-public-executor.service` and
are the only deviations:

1. `EnvironmentFile=/etc/cloudif/production-public-lab.env` (never the
   production file); the listen address inside it is `127.0.0.1:18220` because
   `10.62.91.2` exists only on forja. Port, routes and timings are unchanged.
2. The external probe points at the lab gateway on `127.0.0.1:18150`, which
   proxies to the alias exactly like the publication gateway.

Everything else — sandbox directives, `User`, `SupplementaryGroups=docker`,
`StateDirectory`, `Restart=always`, `TimeoutStopSec=180s`, `IPAddressAllow`
including `172.23.0.0/16` — is byte-identical to the production unit.

## 5. Gate matrix (abridged from the run log)

| Gate | Observed |
|---|---|
| S5 import | `releases=3 next_release_id=4 current_release_id=3`; dry-run wrote nothing; second import refused: `state.json already exists; re-run with -force only after a backup` |
| M2 import served | `/health`, `/healthz` byte-exact, `/readyz` 200, status `current.id=3`, `history=3`, `result_json` preserved, alias still on the label-less `cloudif-prod-public-legacy000003` |
| M3 deploy | `release_id=4`, `previous_release_id=3`, `atomic_switch=true`, internal 200 and external 200 with equal SHA-256, alias moved to `cloudif-prod-public-bbbbbbbbbbbb`, previous container still running with `[]` aliases |
| M3 hardening | `docker inspect`: `user=65532:65532 readOnly=true capDrop=["ALL"] mem=201326592 pids=160 tmpfs={"/tmp":"rw,noexec,nosuid,size=16m,mode=1777"} securityOpt=["no-new-privileges"]` plus the documented `cloudif.*` labels |
| M4 replay | `idempotent=true`, no `release_id`, container count unchanged |
| M5 mismatch | 502 `RuntimeError`, `secrets_exposed=false`, alias restored, candidate removed, `next_release_id=5` (no id consumed) |
| M6 rollback | `rolled_back`, `from=4 to=3`, alias back on the imported container, previous marked `rolled_back` |
| M7 `kill -9` after alias switch | journal `recovered release from alias after crash` `release_id=5`; `startup reconcile ... finalized=1 pending=0 alias_present=true`; status `current=5`, `result_json=""`, history 5, exactly one alias holder, no pending |
| M8 `kill -9` before alias switch | current unchanged, alias untouched, unserved candidate removed (`cleaned=1`) |
| M9 graceful restart | `diff` of the pretty-printed status empty |
| M10 alias detached externally | `/readyz` 503 after **27–28 s** (`{"ok":false,"ready":false,"error":"not_ready"}`); back to 200 **26–27 s** after the alias was restored |
| M12 systemd | `systemd-analyze verify` exit 0; exposure **2.5 OK**; `systemctl show` confirms User, SupplementaryGroups, `ProtectSystem=strict`, `MemoryDenyWriteExecute`, `SystemCallFilter`, `IPAddressAllow/Deny`, `Restart=always`, `TimeoutStopUSec=3min`, `StateDirectory`; `systemd-run` with the same sandbox runs `docker version` successfully |
| M13 export | `state-migrate -export-sql` on the live ledger; applied to a fresh Python schema: `releases=6`, `current=6`, `sqlite_sequence=6`, exactly one `active`, top ids/statuses match |
| M14 strict state | exit 1 with `legacy SQLite ledger is not migrated: .../state.sqlite3 exists but .../state.json does not; run state-migrate with -dir ...` and with `state ledger is missing: state.json not found in ...; import the legacy state ... (CLOUDIF_PRODUCTION_PUBLIC_STATE_ALLOW_EMPTY=1 only for a genuine first deploy)`; with the opt-in the process logs `listening` |

Both refusals exited 1 (`legacy_db_exit_code=1`,
`missing_ledger_exit_code=1`), so a `Restart=always` unit fails visibly in
`systemctl status` instead of serving an empty ledger.

## 6. Docker, alias and crash evidence in detail

**Deploy effect (M3).** Real `docker create` with the hardened argv, real
`network connect` without alias, real `start`, 2 s readiness, HTTP probe against
the container IP `172.23.0.x:8080`, alias drained from the previous container,
alias attached to the candidate, 1 s, gateway probe, commit. `docker inspect` on
the candidate after the deploy shows the flags and labels in §5, and the
previous container keeps running without aliases — exactly the standby model.

**Kill -9 after the switch (M7).** The gateway was put in `slow` mode (20 s) so
the deploy was still inside the external probe when the process was killed with
`SIGKILL` at the alias-moved point. `Restart=always` brought the unit back in
2 s; startup reconciliation saw that the alias holder matched a pending attempt,
finalised it as release 5 with an empty `result_json`, cleared the pending list
and left exactly one alias holder. No duplicate release id, no orphan candidate.

**Kill -9 before the switch (M8).** Killed as soon as the candidate container
existed (during the 2 s readiness delay). The restart found a pending attempt
whose container was live but not serving; because another container still held
the alias, the candidate was removed (`cleaned=1`) and the ledger was unchanged.

**Alias staleness (M10).** The alias was detached and re-attached without it
while the service was running. `/readyz` was still 200 immediately after (the
cached value) and turned 503 within 27–28 s — one readiness interval. Restoring
the alias returned it to 200 in 26–27 s. Before this pass the same situation
could stay green for up to 300 s.

## 7. Latency (p99) and the status A/B

Load: `labload` on the lab host, keep-alive, 32 workers, 20,000 requests per
route (16 for `/metrics`).

| Route | p50 | p90 | p99 | p99.9 | max | over_1s | rps |
|---|---:|---:|---:|---:|---:|---:|---:|
| `/health` | 2.7 ms | 6.8 ms | 10.8 ms | — | 25 ms | 0 | 7,600 |
| `/v1/status` | 4.0 ms | 9.7 ms | 19.6 ms | — | 57 ms | 0 | 5,300 |
| `/v1/status` (repeat) | 2.9 ms | 7.0 ms | 11.7 ms | — | 29 ms | 0 | 7,400 |
| `/v1/status` during a 17 s deploy | 2.9–3.2 ms | 7.0–7.8 ms | 11.4–12.7 ms | 24 ms | 32 ms | 0 | 6,700–7,400 |
| `/metrics` | 1.8 ms | 4.5 ms | 7.7 ms | — | 17 ms | 0 | 6,500 |

A/B for the P3-8 fix, same host, same deploy shape (gateway holding the external
probe for 10–14 s), 20,000 status requests:

| Implementation | elapsed | rps | p99 | p99.9 | max | over_1s |
|---|---:|---:|---:|---:|---:|---:|
| Pre-fix (blocking `RLock`) | 19.9 s | 1,004 | 14.0 ms | **16.85 s** | 16.85 s | **32** |
| Current (snapshot) | 3.2 s | 6,305 | 13.8 ms | 24 ms | 30 ms | **0** |

The blocking version parked all 32 workers for the rest of the deploy; the
snapshot version serves the last committed ledger and keeps the tail flat. The
gate is `p99 ≤ 20 ms` and `over_1s = 0`; both hold with and without a concurrent
deploy. Python's `ThreadingHTTPServer` also answered from the pre-commit row
set, so this restores Python's latency shape rather than adding a new one.

## 8. SQLite → JSON → SQL round trip (executed with real sqlite3)

Fixture: the Python schema exactly as in `MIGRATION.md` §5, WAL enabled, three
releases (`rolled_back`, `standby`, `active`) and `current_release_id=3`, with
the active release held by a container that has **no Go labels** — the
pre-cutover shape.

- `sqlite3 -json` produced three release rows and one state row.
- `state-migrate -dry-run` printed `releases=3 next_release_id=4
  current_release_id=3` and wrote nothing.
- The import wrote `state.json`; the service served it unchanged, adopted the
  label-less alias holder and reported `/readyz` 200 **without a deploy**.
- After the scenario matrix (three more visible releases, one recovered from a
  crash) `state-migrate -export-sql` produced six `INSERT INTO releases` rows,
  one `state` row and a single transaction.
- Applying it to a fresh database with the Python schema gave `releases|6`,
  `current|6`, `seq|6`, `active|1`, and the three newest rows matched the
  ledger. `state.json` was `0600` owned by the service user; `state.sqlite3`
  stayed root-owned and untouched.

## 9. Findings after this pass

### Closed

1. **P1-1 — real Docker daemon and alias.** Create/connect/start/inspect/remove
   and the alias move executed against Docker 29.1.3 on a real
   `172.23.0.0/16` network (§5 M3–M8).
2. **P1-3 — systemd sandbox.** The unit ran under PID 1 with
   `MemoryDenyWriteExecute`, `SystemCallFilter=@system-service`,
   `ProtectSystem=strict`, `IPAddressDeny=any` + `IPAddressAllow=172.23.0.0/16`
   and `SupplementaryGroups=docker`; deploys worked under it and a sandboxed
   `docker version` succeeded. `systemd-analyze security` = 2.5 OK.
3. **P1-4 — crash convergence.** `kill -9` in both crash windows (§6).
4. **P2-5 — state directory fail-open.** Strict loader plus tests and live
   exit-code evidence (§5 M14); `CONTRACT.md` §8.15.
5. **P2-6 — readiness staleness.** Per-tick alias re-check plus test and live
   27 s detection (§5 M10); `CONTRACT.md` §3 and §8.17.
6. **P3-8 — deploy stalls status.** Snapshot plus unit test and live A/B (§7);
   `CONTRACT.md` §8.16.

### Remaining (cannot be produced on this host)

7. **Golden capture against the live Python service.** `CONTRACT.md` was
   derived from the 85-line source and the `[C][R]` reports; the SHA-256 in the
   header was not independently verified against forja, and the Python
   responses were not captured live. `BLOCKED-HOST.md` §2 has the exact commands
   and acceptance table; this is a window gate, not a code gap.
8. **Real gateway behaviour.** The lab gateway had to disable upstream
   keep-alive to make the alias switch observable per request. Production must
   be classified as per-request or pooled (`BLOCKED-HOST.md` §3); if it pools,
   every deploy depends on connection turnover and the digest gate can force a
   revert.
9. **Production host values.** Token, network subnet, socket ACL, LSM policy
   and container-IP reachability are forja-specific (`BLOCKED-HOST.md` §1, §4,
   §5).

### Accepted, documented

10. `cmd/*` still has no tests (0% coverage); flags, wiring, signals and
    shutdown are exercised only by the lab service runs and the strict-state
    exit-code checks.
11. `internal/docker` stays at 43.4%: the CLI execution path is now proven in
    the lab, but that harness is separate from `go test`.
12. Non-GET/POST methods return `405` before authentication; unchanged and
    still recorded so it is not "fixed" by accident.
13. A probe that exhausts the operation deadline is classified `URLError`
    (transport), not `TimeoutError`; unchanged, `CONTRACT.md` §7 documents both.
14. Windows footgun for local drills: a POSIX-style `STATE_DIR`
    (`/c/Users/...`) is still interpreted by the native binary as
    `C:\c\Users\...`. It is no longer silent — the strict loader refuses to
    start because that directory has no ledger — but a Windows-based rehearsal
    must use a native path. Linux deployment is unaffected.

## 10. Reproduction

```sh
export GOCACHE="C:/Users/aluno/AppData/Local/hermes/cache/gocache"
export GOTMPDIR="C:/Users/aluno/AppData/Local/hermes/cache/gotmp"
export GOMODCACHE="C:/Users/aluno/AppData/Local/hermes/cache/gomodcache"
cd C:/Users/aluno/pgh-work/cloudiff-go/agents/production-public-executor

gofmt -l .
go vet ./... && GOOS=linux GOARCH=amd64 go vet ./...
go build ./... && go test ./... -count=1
go test ./... -count=3 -shuffle=on
go test -race ./... -count=1
go test ./... -cover
CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build -trimpath \
  -ldflags '-s -w -X main.version=0.1.0' -o bin/production-public-executor \
  ./cmd/production-public-executor
```

Lab (Linux with systemd and Docker; see `lab/README.md`):

```sh
bash lab/run-lab.sh all      # 89 assertions, writes lab/evidence/run-*.log
bash lab/run-lab.sh down     # lab-scoped teardown
```

## 11. ADR-0001 acceptance checklist

| ADR criterion | Status |
|---|---|
| Contract and messages equivalent | ✅ against `CONTRACT.md`; live Python capture still forja-only (finding 7) |
| Health/ready and metrics | ✅ implemented and exercised against the real service |
| Timeouts, retry, graceful shutdown | ✅ 120 s operation deadline, 12 s/15 s probes, bounded retries, SIGTERM shutdown under systemd |
| Unit and contract tests | ✅ 89 tests, 8 packages, race-clean |
| Comparison with documented behaviour | ✅ `forja-code.md`/`forja-rea.md` port, routes, network, alias and single-tenant Bearer all match |
| Cutover with tested rollback | ✅ gates G1/G2/G4/G5 executable and rehearsed; G3 (live Python golden) remains forja-only |

## 12. Cutover tooling added (local-only)

This pass adds local tooling only; no production, SSH, secrets or other module
was touched. Host-only gates remain open.

| Artifact | Purpose | Local evidence |
|---|---|---|
| `internal/golden/` + `cmd/golden-verify/` | Verifies capture dirs (`*.code/.body/.hdr`) against Python/Go contract, headers and status key sets | `go test ./internal/golden` PASS; mock capture `checks=49 pass=49 fail=0` |
| `scripts/golden-capture.sh` | Read-only capture (GET + invalid POST bodies), token from env file, checksums | executed against local contract mock on `127.0.0.1:18299` |
| `scripts/preflight.sh` | G4 preflight, read-only default; `--window-dir` saves Python unit backup + baseline; `--backup-state` records SQLite backup hash | `bash -n` PASS |
| `scripts/rollback.sh` | CUTOVER §5 rollback; dry-run default, refuses missing/non-Python unit backup | dry-run refusal tested in `scripts/selftest.sh` |
| `scripts/watchdog.sh` + `deploy/cloudif-production-public-watchdog.{service,timer}` | Read-only health/readiness/alias/gateway checks; report-only unless `--restart` explicit | default failure/no-restart tested in `scripts/selftest.sh` |
| `scripts/classify-gateway.sh` | Gateway keep-alive/DNS classifier (`PER_REQUEST_ALIAS`, `POOLED_UPSTREAM`, `DNS_CACHED_AT_STARTUP`, `UNKNOWN`) | fixtures in `scripts/selftest.sh` PASS |
| `scripts/selftest.sh` | Syntax, classifier fixtures, rollback refusal, watchdog default | PASS (12), FAIL 0 |
| `HOST-VALUES.md` | Blank forja worksheet with exact read-only commands; no invented values | documentation only |

Gates re-run on build host: `gofmt -l .` empty; `go vet ./...` and
`GOOS=linux GOARCH=amd64 go vet ./...` exit 0; `go test ./... -count=1` 9
packages ok (including `internal/golden`); `go test -race ./... -count=1` 9
packages ok; `go build ./...` and static Linux cross-build exit 0.

## 13. Non-actions

- No production command, SSH session, secret read, Docker mutation or database
  write on any CloudIFF host.
- No SQLite database is created by the Go service; `state-migrate` reads JSON
  and the fixtures lived only on the lab host.
- No other module was modified; the lab never touched the canary network, its
  containers or `/var/lib/cloudif/{portal,production-canary,reconcile-queue}`.
