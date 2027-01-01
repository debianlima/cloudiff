# STATUS — production-public-executor (Go)

Date: **2026-12-14** (local) / 2026-12-14 16:10 UTC
Workspace: `C:/Users/aluno/pgh-work/cloudiff-go/agents/production-public-executor`
Phase: **gates closed in the lab; not deployed. Cutover is gated only on the
forja-only golden capture (`BLOCKED-HOST.md` §2).** No production, SSH or
secret access was performed. The Go service creates no SQLite database; the
lab used a real SQLite fixture only to validate the import and the rollback SQL.

## 1. Delivered

| Artifact | State |
|---|---|
| `go.mod` | module `github.com/debianlima/cloudiff/agents/production-public-executor`, Go 1.26.3, zero dependencies |
| `cmd/production-public-executor/` | service entry point, flags, config, strict state load, graceful shutdown |
| `cmd/state-migrate/` | legacy SQLite JSON → `state.json` and `state.json` → SQL export |
| `internal/config/` | defaults identical to Python, env overrides (including `..._STATE_ALLOW_EMPTY`), validation |
| `internal/docker/` | `Runtime` interface + `docker` CLI implementation, no SDK/cgo |
| `internal/executor/` | deploy/rollback/status (snapshot), blue-green alias, reconciliation, readiness alias refresh |
| `internal/httpapi/` | exact routes/auth/errors, constant-time auth, metrics |
| `internal/legacy/` | SQLite JSON conversion and SQL export |
| `internal/probe/` | internal/external digest probes, typed errors |
| `internal/retry/` | bounded context-aware retry for read-only calls |
| `internal/state/` | JSON ledger, strict loader, invariants, fsync-rename store |
| `deploy/cloudif-production-public-executor.service` | installable unit (validated under systemd 255, exposure 2.5 OK) |
| `README.md` | build/run/config/layout/security |
| `CONTRACT.md` | frozen wire/state contract, error table, differences (§8.15–17), invariants |
| `MIGRATION.md` | import, systemd unit, cutover, rollback, verification matrix |
| `CUTOVER.md` | gate G1–G5, cutover steps, acceptance matrix, rollback triggers/procedure, sign-off |
| `BLOCKED-HOST.md` | every forja-only command with expected output and divergence handling |
| `VALIDATION.md` | what was proven, with real output and numbers |
| `lab/` | reproducible Linux harness (real Docker + systemd), 89 assertions |
| tests | 89 Go test functions across 8 packages (plus `internal/golden` tests added in the cutover-tooling pass) |
| `scripts/` | golden capture/verify CLI, preflight, rollback, watchdog, gateway classifier, selftest |
| `HOST-VALUES.md` | blank forja worksheet of exact read-only host commands/criteria |

## 2. Gates executed (real output)

Build host: Windows 11, Go 1.26.3. Lab: WSL Ubuntu 24.04.4, systemd 255,
Docker 29.1.3.

| Gate | Command | Result |
|---|---|---|
| Build | `go build ./...` | exit 0 |
| Unit + contract | `go test ./... -count=1` | **PASS**, 8 packages |
| Vet | `go vet ./...` and `GOOS=linux` | exit 0, no output |
| Format | `gofmt -l .` | empty |
| Shuffle ×3 | `go test ./... -count=3 -shuffle=on` | PASS |
| Race detector | `go test -race ./... -count=1` | PASS |
| Static Linux build | `CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build -trimpath -ldflags '-s -w -X main.version=0.1.0' ./cmd/production-public-executor` | exit 0; static ELF, stripped; **7,319,714 bytes**; SHA-256 `0eb09ca8…195866` |
| Helper build | same for `./cmd/state-migrate` | exit 0; **2,355,362 bytes**; SHA-256 `e2823373…c5be16` |
| Binary inspection | `file` | `ELF 64-bit LSB executable, x86-64, statically linked, stripped` |
| Version flag | `go run ./cmd/production-public-executor -version` | `dev` (ldflags builds `0.1.0`) |
| Lab matrix | `bash lab/run-lab.sh all` | **89 PASS, 0 FAIL** |

Coverage (`go test ./... -cover`):

| Package | Coverage |
|---|---:|
| `internal/config` | 83.5% |
| `internal/docker` | 43.4% |
| `internal/executor` | 73.4% |
| `internal/httpapi` | 84.5% |
| `internal/legacy` | 86.2% |
| `internal/probe` | 78.0% |
| `internal/retry` | 82.1% |
| `internal/state` | 74.5% |

`internal/docker` stays lower because its CLI execution path is exercised by the
lab harness (separate module) rather than by `go test`.

## 3. Contract implementation

Preserved exactly:

- routes `/health`, `/v1/status`, `/v1/deploy`, `/v1/rollback`;
- `Bearer` token from `CLOUDIF_PRODUCTION_PUBLIC_TOKEN`;
- exact key sets, fixed slug, `prd_`/`prb_` ids, `sha256:` ids;
- validation order (slug → execution id → image id → image inspect →
  rootless proof → idempotency);
- idempotent replay with `idempotent:true` and **no** `release_id`;
- resolved image `Id` returned as `artifact_image_id`;
- hardened `docker create` flags (`--read-only`, `65532:65532`, 16 MB tmpfs,
  192 MB, 160 pids, `--cap-drop ALL`, `no-new-privileges`), verified with
  `docker inspect` against a real daemon;
- create → connect → start → 2 s → internal smoke → alias drain → alias
  attach → 1 s → external smoke;
- internal 12 s / external 15 s probe timeouts;
- external requires `status == 200` and digest equality; rollback compares only
  the digest (Python behaviour);
- status field set, ordering, `current:null`, history 20 desc,
  `public_traffic = current != nil`;
- Python-compatible error classes and 400 validation codes;
- `secrets_exposed:false` in every success and 502 body;
- single tenant; no per-project auth.

Documented deviations (full list in `CONTRACT.md` §8): JSON ledger instead of
SQLite, additive `/healthz` `/readyz` `/metrics` and `X-Request-Id`, 1 MiB body
cap, `invalid_json` code, 405 instead of 501, candidate cleanup after a
confirmed revert, alias restore on connect failure, 120 s operation deadline,
crash recovery with empty `result_json`, pre-cutover containers recognised
through the ledger, and — new in this pass — a missing ledger is fatal (§8.15),
status reads never block on a mutation (§8.16), readiness re-reads the alias
every interval (§8.17).

## 4. State migration and rollback evidence

Executed in the lab with real `sqlite3` against the Python schema (WAL) and
three releases:

```text
$ state-migrate ... -dry-run
releases=3 next_release_id=4 current_release_id=3
dry-run: state.json not written
$ state-migrate ...
releases=3 next_release_id=4 current_release_id=3
wrote /var/lib/cloudif/production-public/state.json
$ state-migrate ...                     # second import
state-migrate: .../state.json already exists; re-run with -force only after a backup
```

The service served the imported ledger unchanged (current id 3, history 3,
`result_json` preserved) and adopted the label-less alias holder. After the
scenario matrix, `state-migrate -export-sql` produced six release rows in one
transaction; applying it to a fresh database with the Python schema gave
`releases=6`, `current=6`, `sqlite_sequence=6`, one `active`. Details in
`VALIDATION.md` §5 and §8.

## 5. What is verified vs not verified

Verified in the lab (real Docker, real systemd, real SQLite):

- deploy success, second deploy, standby transition, alias move, hardened
  create flags via `docker inspect`;
- idempotent replay (no new container, no `release_id`);
- external mismatch → revert, candidate cleanup, no visible release, id not
  consumed;
- rollback success, `previous_missing`, digest mismatch semantics, reattach;
- `kill -9` after the alias switch (recovered release, one holder, no pending)
  and before the switch (candidate cleaned, ledger unchanged), with systemd
  restarting the unit automatically;
- `/readyz` 503 within one 30 s interval after an external alias detach, 200
  after restore;
- p99 7.7–19.6 ms at 32 workers; `over_1s=0`; status unaffected by a 17 s
  deploy (A/B: pre-fix p99.9 16.85 s → 24 ms);
- systemd sandbox: `verify` exit 0, exposure 2.5 OK, `docker version` works
  under the same sandbox;
- strict state dir: exit 1 with actionable messages for a legacy DB without an
  import and for a missing ledger; opt-in starts;
- SQLite → JSON → SQL round trip with row count, pointer and sequence.

Not verified (needs forja; commands in `BLOCKED-HOST.md`):

- golden capture against the live Python service and the SHA-256 of its source;
- production gateway keep-alive/DNS behaviour and upstream pooling;
- production token, socket ACL, LSM policy, real subnet, container-IP route;
- the real production deploy/rollback (the window itself).

## 6. Next steps

1. Parent review of `CUTOVER.md` and `BLOCKED-HOST.md`.
2. Run `BLOCKED-HOST.md` §2, §3, §4 (golden capture, gateway, sandbox) and
   record the output in the window directory. Use `scripts/golden-capture.sh`
   and `golden-verify -dir "$D" -mode python` (local tooling, verified against
   a contract mock) and record `scripts/classify-gateway.sh` output. Fill
   `HOST-VALUES.md` with observed values only.
3. Schedule the window per `CUTOVER.md` §2 (G1–G5) with the SQLite backup and
   the rollback runbook rehearsed in the lab (`lab/run-lab.sh all`). Save the
   Python unit with `scripts/preflight.sh --window-dir DIR --backup-state`
   before installing the Go unit; `scripts/rollback.sh` defaults to dry-run and
   refuses to start a non-Python unit.
4. Keep Python installed and disabled after the cutover; watch per
   `CUTOVER.md` §7 and optionally enable the report-only watchdog
   (`deploy/cloudif-production-public-watchdog.*`).
