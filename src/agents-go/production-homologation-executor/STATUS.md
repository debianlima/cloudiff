# STATUS — production-homologation-executor (Go)

Snapshot: 2026-12-14 (RC-2). Scope: local migration workspace
`C:/Users/aluno/pgh-work/cloudiff-go/agents/production-homologation-executor`.
**No production host, SSH, Docker daemon of record or secret was touched.**

## RC-3 local gate hardening (2026-12-14)

Local, non-production pass over the host gates (`BLOCKED-HOST.md`,
`CUTOVER.md`). No production host, SSH, secret or container was touched.

- `scripts/soak.sh`: validates PID via `/proc/<pid>/status`, removes stale
  `.stop`, traps signals and kills workers, computes aggregate rate correctly,
  records container baseline/final, fails on 0 requests/no RSS/below-floor
  requests, and gates leaks with `--allowed-new-containers` (default 0).
- `scripts/preflight.sh`: alias check now inspects per-container
  `NetworkSettings.Networks` aliases (the old `.Containers` name check always
  warned); numeric `sqlite3 >= 3.33` check; token falls back to the env file
  without printing; checks `TimeoutStopUSec`, Go `ExecStart`, env
  `SHUTDOWN_TIMEOUT >= 180s`; optional `--expect-sha256`.
- `scripts/rollback-drill.sh`: `--network`/`--alias` for shadow, exact alias
  owner assertions before/after, idempotent replay assertion, production
  image guard, optional env token.
- `deploy/*.service`: `DOCKER_CONFIG` inside the writable state dir (because
  `ProtectHome=true`), comment that the state dir must pre-exist; env template
  warns not to overwrite the live Python env before T+3.
- `BLOCKED-HOST.md` / `CUTOVER.md`: pre-window unit/env staging +
  `systemd-analyze verify` (live unit/env are only replaced at T+3 after
  backup), SQLite `.backup` + `PRAGMA integrity_check` for WAL, corrected
  shadow PID in the stop proof, L0 real unit/drop-in/env backup, L2 host-side
  smoke (not `docker exec` into scratch) and stale-alias owner detach, L4 env
  restore.
- `internal/homologation/failures_test.go`: failure branches for deploy and
  rollback (state not advanced, best-effort remove, code mapping).

Still **OPEN-HOST**: 24 h soak on target, applying the staged unit/env at T+3,
host shadow/drill, written window. Cutover remains **not approved**.

## Result

RC-2. The Go service reproduces the frozen contract of the 88-line Python
executor, verified against the **real Python source** and a **real Docker
engine**: 31-step side-by-side, 22 byte-identical, 3 differing only in
timestamps, 6 documented defensive differences. Deploy, idempotent replay,
second deploy, rollback, rollback with a stopped predecessor, rootless proof and
client-disconnect behaviour were exercised end to end.

**Cutover is not approved here.** The remaining gates are host work (24 h soak,
unit application, host shadow) and a written window; see
[CUTOVER.md](CUTOVER.md) §3 and [BLOCKED-HOST.md](BLOCKED-HOST.md).

## Evidence

### Build and static analysis

| Command | Result |
|---|---|
| `go version` | `go1.26.3 windows/amd64` |
| `gofmt -l .` | no files |
| `go vet ./...` | clean |
| `go test ./...` | 8 packages `ok` |
| `go test -race ./internal/homologation ./internal/httpapi` | `ok` |
| `CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build -trimpath -ldflags "-s -w"` | static ELF, 7.291.042 bytes |

### Test coverage (`go test -cover ./...`)

| Package | Coverage |
|---|---:|
| `internal/metrics` | 90.8% |
| `internal/httpapi` | 85.0% |
| `internal/config` | 83.1% |
| `internal/domain` | 77.1% |
| `internal/homologation` | 72.1% |
| `internal/runtime` | 69.6% |
| `internal/state` | 66.1% |
| `internal/cli` | 47.3% |

### Contract coverage (tests)

| Contract element | Test |
|---|---|
| exact `/health` body + headers | `httpapi.TestHealthIsPublicAndMatchesPythonBody` |
| 401 ordering (unknown GET/POST, empty token) | `TestProtectedRoutesRequireBearer`, `TestEmptyConfiguredTokenFailsClosed`, `TestUnknownPathsFollowPythonAuthOrder` |
| `invalid_json` / `invalid_request` / non-object bodies | `TestInvalidJSON`, `TestDeployRequestMustBeObject`, `TestDeployValidationCodes` |
| wrong JSON types (documented divergence) | `TestWrongJSONTypesFollowDocumentedDifference` |
| query strings ignored in routing | `TestQueryStringIsIgnoredInRouting` |
| validation codes and order | `homologation.TestDeployValidation`, `httpapi.TestDeployValidationCodes` |
| deploy body, key order, runtime policy | `TestDeployStatusRollbackContract`, `domain.TestDeployResponseJSONKeyOrderMatchesPython` |
| idempotent replay | `homologation.TestDeployIsIdempotentByExecutionID` |
| alias switch + standby | `homologation.TestDeploySecondReleaseMovesAliasAndMarksStandby` |
| rollback transitions and errors | `homologation.TestRollbackRestoresPreviousRelease`, `TestRollbackValidation`, `httpapi.TestRollbackValidationOverHTTP` |
| client disconnect does not abort the switch | `httpapi.TestMutatingOperationsIgnoreClientDisconnect` |
| shutdown budget warning | `cli.TestWarnShutdownBudget` |
| hardened create args, rootless proof, smoke | `runtime.TestCreateBuildsHardenedArgs`, `TestProveImage*`, `TestSmoke*` |
| state atomicity, validation, compaction, import | `state.*`, `cli.TestImportState*` |
| `/readyz`, `/metrics`, 405, 413 | `TestReadiness`, `TestMetricsEndpoint`, `TestMethodNotAllowed`, `TestPayloadTooLarge` |

### Real-Docker side-by-side (this round)

- Python executor unmodified (same bind `10.62.91.2:18217`, same DB path, same
  network) inside a container that owns that IP on a lab `/24`; Go with its own
  state file; same daemon, same rootless artifact.
- 31 steps: 25 `IDENTICAL`, 3 timestamps-only, 6 documented.
- 6 differences: `null`/array/numeric-image bodies (400 instead of Python's 502),
  86 KB body (413), `PUT` (405 JSON vs 501 HTML), query string (200 vs 404).

### Behaviour measured with Docker real

| Item | Result |
|---|---|
| Hardened candidate | `ReadonlyRootfs=true`, `User=65532:65532`, `CapDrop=[ALL]`, memory 128 MiB, pids 128, tmpfs flags, `no-new-privileges`, no published ports, alias on `cloudif-publications` |
| Replay | `idempotent=true`, no container created |
| Rollback | `2→1`, alias moved and returned, predecessor stopped → 502 |
| Client disconnect during deploy | deploy completed (`status=200 duration_ms=4326`) and alias attached after the client aborted at 2 s |
| SIGTERM inside a 29 s deploy | `SHUTDOWN_TIMEOUT=20s` → aborted, no state, container left `Created`; `120s` → deploy completed, state written, exit 0 |
| 20 min soak, 20 rps | 23.996 requests, 0 non-200, p50 0.93 ms, p99 1.95 ms, service RSS 22.7 MiB |
| `import-state` from a real Python DB | 2 releases, `current=1`, every column and `result` identical to Python's `/v1/status` |

## Known limitations

1. **Cutover not performed.** Python unit and `state.sqlite3` remain the
   production truth.
2. **24 h soak not run here.** 20 min passed; the 24 h run is `scripts/soak.sh`
   on the host.
3. **Import needs `sqlite3` CLI** (3.33+). If absent on the host, import on a
   workstation from a copy; the binary has no SQLite driver.
4. **Slow artifact.** A candidate that does not answer `/__cloudif_health`
   within ~2 s fails the pre-switch smoke (502). Same as Python; artifacts must
   start fast.
5. **Containers are not reaped.** Every deploy leaves its predecessor running as
   the rollback target and older ones are never collected (same as Python);
   host hygiene is manual.
6. **State after rollback.** Releases created under Go are invisible to Python
   after a rollback (SQLite is authoritative again); idempotency for those ids
   is lost until the next cutover.
7. **Shutdown budget.** The binary defaults to 20 s; production must set
   `CLOUDIF_HOMOLOGATION_SHUTDOWN_TIMEOUT=180s` (the env template does) and the
   unit `TimeoutStopSec=210s`.

## Pending gates (parent/operator)

Tracked with status and owner in [CUTOVER.md](CUTOVER.md) §3:

- [ ] Host preflight and shadow (`BLOCKED-HOST.md` §1–§3).
- [ ] 24 h soak (`scripts/soak.sh`, `BLOCKED-HOST.md` §4).
- [ ] Apply unit/env, `systemd-analyze verify`, SIGTERM-during-deploy proof (§5).
- [ ] Import over a copy of the production DB and reconcile (§6).
- [ ] Written window approval, then `CUTOVER.md` §5, drill and rollback §6.
