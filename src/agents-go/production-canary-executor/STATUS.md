# STATUS — production-canary-executor (Go)

Phase: **post-evidence fixes applied locally; real-Docker re-run on the fixed artifact pending; forja-only execution pending.**
Date: 2026-12-14 evening (America/Sao_Paulo).
Build host: Windows 11, Go **1.26.3** `windows/amd64`.
Gate host: disposable Ubuntu 24.04 WSL2, Docker Engine **29.1.3**, systemd **255**.
No production access was used: no SSH to forja, no production token, no
production SQLite, no write outside this module and the disposable WSL host.

## Delivered

| Item | Path |
|---|---|
| Module (stdlib only, no `go.sum`) | `go.mod` |
| Entrypoint + reconcile CLI | `cmd/cloudiff-production-canary/{main.go,reconcile.go}` |
| Wire contract (frozen) | `CONTRACT.md` |
| Migration/cutover/rollback | `MIGRATION.md` |
| Production cutover runbook | `CUTOVER.md` |
| Host-only gate commands | `BLOCKED-HOST.md` |
| Operator README | `README.md` |
| Hardened unit (with ExecStartPre reconcile) | `deploy/cloudif-production-canary-executor.service` |
| Gate harness (deploy/rollback/crash/export/systemd/latency) | `scripts/host-gate.sh` |
| End-to-end staging rehearsal | `scripts/self-test.sh` |
| Fixture image builder + workload | `scripts/build-canary-fixtures.sh`, `deploy/testdata/` |
| Legacy SQLite → JSON exporter | `scripts/export-sqlite-state.py` |
| Legacy fixture builder | `scripts/build-legacy-fixture.py` |
| Ledger import fixture | `internal/state/testdata/exported-state.json` (source SQLite reproduced by `scripts/build-legacy-fixture.py`) |
| Local gate evidence, pre-fix artifact (12 logs) | `deploy/evidence/2026-12-14-wsl2/` |
| Post-fix local validation (gofmt/vet/test/race/build) | `deploy/evidence/2026-12-14-fix-apply-alias/` |

Source: `internal/{config,executor,state,engine,engine/enginetest,dockerx,probe,probe/probetest,httpapi,metrics,logging,app,reconcile,version}`.
Docker/Komodo-style dependencies are behind interfaces; the real adapters are
`dockerx` (Docker Engine HTTP API over unix/tcp) and `probe.HTTPProber`.

## Gates executed

| Gate | Command | Result |
|---|---|---|
| Formatting | `gofmt -l .` | **PASS** — no output |
| Vet | `go vet ./...` | **PASS** — exit 0 |
| Unit/contract tests | `go test ./... -count=1` | **PASS** — 10 test packages `ok` |
| Test volume | `go test -json` parse | **PASS** — **98** top-level tests, **155** test+subtest passes. The original **78** top-level tests are unchanged and all pass; +16 reconcile, +2 executor compensation, +2 dockerx |
| Race detector | `go test -race -count=1 ./...` | **PASS** — every package `ok` |
| Static Linux build | `CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build -trimpath -ldflags '-s -w'` | **PASS** — ELF 64-bit x86-64, statically linked, stripped, **7 258 274** bytes, sha256 **`4921abf4bc259b021c892b13ebe08d07632c714522e987fdddf40fabb7a1c446`** |
| No cgo | `go list -deps ./cmd/… \| grep -c runtime/cgo` | **PASS** — `0` |
| Real Docker deploy | `scripts/self-test.sh` (real daemon, 2 releases) | **PASS** — deploy, smoke, alias move |
| Rootless/read-only runtime | `host-gate.sh deploy` inspect + `/proc/<pid>/status` | **PASS** — `User=65532:65532`, runtime UID 65532, `ReadonlyRootfs=true`, `CapDrop=["ALL"]`, `no-new-privileges`, 128 MiB, 128 pids, exact tmpfs, no ports |
| Runtime enforcement probe | fixture writes to `/` and `/tmp` | **PASS** — `/` read-only, `/tmp` writable |
| Alias rollback | `host-gate.sh rollback` | **PASS** — `rolled_back`, alias moved, ledger correct |
| Crash / orphan (`kill -9`) | `host-gate.sh crash-inject` | **PASS** — no ledger row, current preserved, orphan labeled |
| Stale-alias split-brain | `host-gate.sh crash-simulate-alias` | **PASS** — 2 holders reproduced |
| Reconciler repair | `host-gate.sh reconcile` | **PASS** — orphan removed, one holder |
| Retry same `execution_id` | `host-gate.sh crash-recover` | **PASS** — fresh 200, one holder |
| SQLite export parity | `host-gate.sh export` (3-release fixture) | **PASS** — every field, current, next id, mode 0600 |
| `systemd-analyze verify` | `host-gate.sh systemd` | **PASS** — no warnings (systemd 255); `security --offline` exposure **3.0 OK** |
| p99 `/healthz` ≤ 20 ms | `host-gate.sh latency --requests 500` | **PASS** — **1.88 ms** p99 (1.88–2.18 ms across runs; WSL2 harness proof) |
| End-to-end rehearsal | `scripts/self-test.sh` | **PASS** — **14/14** gate checks |

> **Artifact note (2026-12-14 evening):** the real-Docker rows and the `self-test` 14/14 above were executed with the pre-fix artifact sha256 `902ea2cc…` (`deploy/evidence/2026-12-14-wsl2/`). The post-evidence fixes below changed the reconciler and the executor compensation paths, producing the current artifact `4921abf4…`. Its local gates are in `deploy/evidence/2026-12-14-fix-apply-alias/`; the real-Docker gate MUST be re-run against this artifact before cutover.

### Post-evidence fixes (2026-12-14 evening)

- **Reconcile apply/alias safety bug (fixed):** after a failed `attach_current_alias`, `Apply` used to skip only `remove_orphan_container` and still ran `remove_stale_alias`, which could strip the alias from a known standby that was the only remaining holder (production outage). It now skips **both** alias-removing actions and reports them; on a failed alias reconnect after detach it also best-effort re-attaches the current container without the alias.
- **Executor compensation ordering bug (fixed):** `compensateDeploy` and `compensateRollback` re-connected the previous/current container with the alias while it was still attached to the canary network. Docker rejects a second connect for an already-attached container, so the restore could fail and drop the alias. Both paths now `NetworkDisconnect` before re-attaching the alias.
- **Tests added:** stale-release holder skip, fallback re-attach, deploy/rollback compensation detach-before-connect; local gates 98 top-level / 155 passes, race clean, gofmt/vet clean, static ELF rebuilt.

### Crash-window finding and fix

`STATUS.md` previously claimed the next deploy's `rm -f` + reconnect "converges"
after a SIGKILL. That is only true when the retry reuses the same
`execution_id`. A crash **after the alias connect and before the ledger commit**
leaves a different-named container holding `cloudif-prod-canary`; Docker allows
the same alias on several containers, so a later deploy of a new id would have
answered from two releases (DNS round-robin).

Closed in code and on a real daemon:

- `internal/reconcile` compares the ledger with labeled containers and plans
  alias repair / orphan removal;
- safety: empty/missing ledger, missing/stopped current, or no current release
  produce **reports only**; only `apply` mutates; only containers with both
  `org.cloudiff.kind=production-canary` and
  `org.cloudiff.managed-by=cloudiff-production-canary-executor` are touched;
- `cloudiff-production-canary -reconcile [-apply] [-min-age 10m] [-json]`
  (dry-run default, exit 1 on apply errors); a missing ledger exits 0 with
  `status=no_ledger` and is **not** created, so an ExecStartPre on the first
  cutover boot cannot race the export;
- the unit runs `ExecStartPre=-… -reconcile -apply -min-age 0s` (safe at
  startup: the old process is gone and the server has not accepted requests);
- gate evidence: kill -9 → orphan labeled, no ledger row → stale alias injected
  → reconcile removes the orphan → exactly one holder → retry 200.

## Real-Docker evidence (summary, pre-fix artifact 902ea2cc…)

```
deploy v1: 200 atomic_switch=true, runtime user=65532 uid=65532
           readonly=true cap_drop=['ALL'] mem=134217728 pids=128
           aliases=['cloudif-prod-canary'], one holder
deploy v2: 200, alias moved, one holder
rollback : status=rolled_back, current back to release 1, one holder
crash    : kill -9 during settle; ledger releases unchanged (no row),
           orphan labeled can_…, alias still on the current
simulate : 2 alias holders (split-brain)
reconcile: remove_orphan_container applied=1 errors=0, one holder
retry    : 200 fresh release, one holder
export   : sqlite_releases=3 json_releases=3 current=3 next=4 mode=0o600
systemd  : unit accepted with no warnings
latency  : mean=0.90ms p50=0.84ms p95=1.27ms p99=1.88ms max=5.45ms
self-test: pass=14 fail=0
```

Raw logs: `deploy/evidence/2026-12-14-wsl2/`.

## NOT RUN (must run on forja)

| Item | Why | Required evidence | Command |
|---|---|---|---|
| Real image on forja | no SSH/production access | deploy 200 + exact inspect flags + one alias holder | `BLOCKED-HOST.md` §2–§3 |
| Export real SQLite | production data excluded | parity `ok:true`, backup sha256 | §5 |
| systemd on forja | needs host users/paths | `verify` clean; `security` profile | §6 |
| p99 on forja | needs target CPU/kernel | p99 ≤ 20 ms | §7 |
| kill -9 on forja | mutates the production host | orphan/reconcile/retry transcript | §4 |
| Cutover + binary rollback | changes production | `CUTOVER.md` checklist | §9 / `CUTOVER.md` §12 |

These are tracked as unchecked boxes in `MIGRATION.md` §10 and are the only
remaining blockers. The code path is exercised on a real daemon; the production
host is not.

## Contract summary (frozen)

- `GET /health` (no auth, original body), `GET /v1/status` (Bearer).
- `POST /v1/deploy` `{project_slug, artifact_image_id, execution_id}` → creates
  rootless read-only canary, 2 s settle, two smokes, atomic alias switch.
- `POST /v1/rollback` `{project_slug, execution_id}` → alias back to previous.
- Idempotency by `execution_id`, replay answers `idempotent:true` without
  `release_id` and without effects (image inspect still runs, as in Python).
- Errors: 400 codes verbatim, 502 with the Python exception class name,
  401 before everything else. New: `/healthz`, `/readyz`, `/metrics`, `405`,
  `413`, `503 busy`.
- State: one JSON ledger (`state.json`), same fields as the Python tables,
  `result_json` kept as a string.
- Out-of-band CLI `-reconcile` only; no HTTP route or wire change.

## Deliberate differences (full list in CONTRACT.md §10 / MIGRATION.md §2.3)

1. Distinctness gate before the alias switch (Python switched then raised,
   leaving an unrecorded container on the production alias).
2. Compensation when the alias connect, the post-smoke, or the ledger write
   fails — the previous release keeps/regains `cloudif-prod-canary`.
3. Mutations serialised; excess returns `503 busy` + `Retry-After: 2`.
4. 1 MiB body cap; `invalid_json` instead of Python's decoder text.
5. `HEAD` 200/no body, unknown method JSON 405 (Python: 501 HTML).
6. HTTP/1.1 keep-alive instead of HTTP/1.0 close.
7. Startup reconciler for the alias crash window (new, out-of-band).

## Open risks

- **Two ledgers.** Cutover needs a deploy freeze. Rolling back to Python after
  Go-created releases loses those rows (SQLite is frozen at export). Documented
  in MIGRATION.md §6 / CUTOVER.md §12; no reverse exporter was built on purpose.
- **Reconciler scope.** It repairs labels, aliases and orphans; it does **not**
  start a stopped current container or invent a release when the ledger is
  empty. Those are report-only by design.
- **Manual reconcile while live.** Default `-min-age 10m` protects an in-flight
  deploy; the systemd startup path uses `-min-age 0s` because it runs before the
  server accepts requests.
- **Shutdown drain (30 s) < mutation timeout (120 s).** A deploy longer than the
  drain is cut at process exit; raise `TimeoutStopSec` and
  `CLOUDIF_PRODUCTION_CANARY_SHUTDOWN_TIMEOUT` together if deploys are slow.
- **Python ordering quirk preserved:** a replay still inspects the image first,
  so a replay can fail if the image was pruned.
- **`result_json` included in `/v1/status.current`** because Python does; it is
  a string, not an object. Do not "fix" it without changing the contract.

## Next step

First re-run the real-Docker gate (`scripts/self-test.sh` or `BLOCKED-HOST.md` §2–§8) with the current fixed artifact `4921abf4…`; the WSL2 evidence predates the evening fixes. Then execute `BLOCKED-HOST.md` §1–§8 on forja and `CUTOVER.md` §4–§11 in the freeze window. The first failure in §2–§8 is a NO-GO: keep the freeze and restore the Python unit per `CUTOVER.md` §12.
