# VALIDATION — production-canary-executor (Go)

Independent validation of `C:/Users/aluno/pgh-work/cloudiff-go/agents/production-canary-executor`
against `CONTRACT.md`, ADR-0001-GO-AGENTS, and the source-of-truth reports
`forja-code.md` / `forja-rea.md`.

| Field | Value |
|---|---|
| Date | 2026-12-14 (America/Sao_Paulo) |
| Validator | independent subagent (not the module author) |
| Host | development workstation, Windows 11 (bash/MSYS) |
| Go | **go1.26.3 windows/amd64** |
| Module | `cloudiff.local/production-canary-executor` (stdlib only, no `go.sum`) |
| Scope | module only; no production access, no Docker daemon, no secrets, no other modules |

No SSH, no Docker daemon, no token value, no write outside this directory.
`GOCACHE`/`GOTMPDIR`/`GOPATH` were redirected to
`C:/Users/aluno/AppData/Local/hermes/cache`.

---

## 1. Verdict

**Code and artifact: CUTOVER-READY (fixed artifact `4921abf4…`, §8).**
**Off-host production gates: CLOSED for pre-fix artifact `902ea2cc…` (§7); real-Docker re-run on the fixed artifact is PENDING (§8).**
**Production cutover: NO-GO until the real-Docker re-run and the forja-only steps in `BLOCKED-HOST.md` close.**

Every gate that can be executed without a Linux host and a live Docker daemon
passes, and every number claimed in `STATUS.md` was reproduced independently
(test counts, binary size, binary sha256, live HTTP bodies). The residual gaps
are all environmental — they need the target host, not more code.

---

## 2. The pending `errors.go`

**Finding: no correction was required. The file is intact.**

`STATUS.md` was left consistent with a failed patch on
`internal/executor/errors.go`. Evidence gathered:

| Check | Result |
|---|---|
| File present and terminal? | Yes — 110 lines, ends correctly at `isTimeout` (no truncation, no stray fragment) |
| Compiles? | Yes — `go build ./...` exit 0 |
| Formatting? | Yes — `gofmt -l .` returns nothing |
| Patch artifacts (`*.orig`, `*.rej`, `*.bak`, `*~`, `*.patch`)? | **None anywhere in the tree** |
| Declared constants all reachable? | Yes — all 7 `Code*` and all 8 `Wire*` values are referenced; `CodeBusy` is used by `busy()` inside the same file |
| Helpers all used? | Yes — `invalid` (4), `invalidf` (7), `runtimeErr`, `busy` (2 call sites in `service.go`), `IsValidation`, `isErr`, `errAs`, `isTimeout` |
| Contract coverage complete? | Yes — see §4; nothing referenced by `CONTRACT.md` §8 is missing |

Timestamps support the reading that the failed patch **never landed**: `errors.go`
is stamped `21:46:34`, while the files that would have depended on an edit
(`deploy.go` 23:34, `rollback.go` 23:35, `service.go` 23:41) were modified two
hours later. A half-applied patch at 23:4x would have left `errors.go` newer, or
would have broken the build against those newer call sites. Neither happened.

The file was therefore **left byte-for-byte as authored** and is correct as-is.
No edit was made, which is the whole point: correcting a file that is not broken
would have invalidated the recorded binary hash for no reason.

---

## 3. Gates executed (all reproduced, not taken from STATUS.md)

> These are the original 2026-12-13 Windows-only numbers. After the reconciler
> was added and the real-Docker gates ran, the current figures are in §7.3:
> 94 top-level tests / 151 passes, artifact 7 254 178 bytes / sha256
> `902ea2cc…`. The table below is kept as the first-validation record.

| Gate | Command | Result |
|---|---|---|
| Formatting | `gofmt -l .` | **PASS** — no output (0 files) |
| Vet | `go vet ./...` | **PASS** — exit 0, no diagnostics |
| Build (host) | `go build ./...` | **PASS** — exit 0 |
| Unit + contract tests | `go test ./...` | **PASS** — exit 0, 9 test packages `ok` |
| Test volume | `go test -json` parse | **PASS** — **78** top-level tests, **55** subtests, **133** test+subtest passes (matches `STATUS.md` exactly) |
| Race detector | `go test -race -count=1 ./...` | **PASS** — every package `ok` |
| Cross-build Linux | `CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build -trimpath -ldflags '-s -w'` | **PASS** — see below |
| No cgo | `go list -deps ./cmd/cloudiff-production-canary \| grep -c runtime/cgo` | **PASS** — `0` |
| Live binary smoke | real Windows binary, `BIND=127.0.0.1`, `PORT=18219`, unreachable Docker TCP endpoint | **PASS** — see §3.2 |

### 3.1 Cross-build artifact

```
CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build -trimpath -ldflags "-s -w" \
  -o canary-linux-amd64 ./cmd/cloudiff-production-canary
```

| Property | Measured |
|---|---|
| Size | **7 184 546** bytes |
| sha256 | **`683e3b5102a3d47ff46a831fe753149f32c4ea066b9353bb22c6368b02b4141b`** |
| Magic | `7f 45 4c 46 02 01 01 00` → **ELF 64-bit LSB**, `02 00 3e 00` → `ET_EXEC`, **x86-64** |
| `go version -m` | `go1.26.3`, `build CGO_ENABLED=0`, `GOARCH=amd64`, `-trimpath=true` |

This **reproduces the hash recorded in `STATUS.md` bit-for-bit**, which is the
strongest available proof that the tree was not silently mutated after the
original validation and that the "failed patch" left no residue.

### 3.2 Live smoke (real binary, port 18219)

```
GET  /health               200 {"ok":true,"service":"production-canary-executor","internal_only":true,"public_traffic":false}
                                Content-Type: application/json | Cache-Control: no-store
                                X-Content-Type-Options: nosniff | Content-Length: 94
GET  /healthz              200 {"ok":true,"service":"production-canary-executor","version":"0.1.0","public_traffic":false}
GET  /readyz               503 {"ok":false,"version":"0.1.0","checks":{"docker":"error","state":"ok"}}
GET  /v1/status (no auth)  401 {"ok":false,"error":"unauthorized"}
GET  /v1/status (token)    200 {"ok":true,"project_slug":"atalhos-cloudif-iff1860746","current":null,"history":[],
                                "network_internal":true,"public_traffic":false,"secrets_exposed":false}
GET  /metrics              200 Prometheus text, 81 lines
POST /v1/deploy (bad keys) 400 {"ok":false,"error":"invalid_request"}
POST /v1/deploy (bad image)400 {"ok":false,"error":"invalid_image_id"}
POST /v1/deploy (bad exec) 400 {"ok":false,"error":"invalid_execution_id"}
POST /v1/deploy (docker ↓) 502 {"ok":false,"error":"CalledProcessError","secrets_exposed":false}
PUT  /v1/status            405 {"ok":false,"error":"method_not_allowed"}
GET  /nope                 404 {"ok":false,"error":"not_found"}
```

`state.json` created as
`{"schema":"cloudiff.production-canary.state/v1","next_release_id":1,"current_release_id":null,"releases":[]}`.
Log lines are JSON with `op`/`code`/`duration_ms`/`trace_id`; the token appears
only as configured/not-configured, never in clear.

Validation **order** is observable in the smoke above and matches
`CONTRACT.md` §5: key set → slug → `execution_id` → `artifact_image_id`.
The 502 on an unreachable daemon confirms the Docker-adapter error path maps to
the Python exception name rather than leaking a Go error string.

---

## 4. Contract conformance audit

`CONTRACT.md` §8 was walked code-path by code-path.

**400 codes — all present and reachable:**

| Code | Where emitted |
|---|---|
| `invalid_request` | `httpapi` key-set/slug, `executor.validateDeploy`, `executor.validateRollback` |
| `invalid_execution_id` | `validateDeploy` / `validateRollback` / `httpapi` non-string |
| `invalid_image_id` | `executor.inspectImage` |
| `image_not_rootless` | `executor.inspectImage` (user `""` / `0` / `root`) |
| `current_missing` | `executor.Rollback` |
| `previous_missing` | `executor.Rollback` (null and dangling cases) |
| `invalid_json` | `httpapi` body decode |
| `payload_too_large` | `httpapi` 1 MiB cap → 413 |
| `method_not_allowed` | `httpapi` → 405 |

**502 wire names — all 8 present and exercised:**
`CalledProcessError`, `TimeoutExpired`, `RuntimeError`, `HTTPError`, `URLError`,
`KeyError`, `TypeError`, `OperationalError`.

**503:** `busy` + `Retry-After: 2`, emitted only when the single mutation slot is
not acquired within `LOCK_WAIT`.

**Routes:** `/health`, `/healthz`, `/readyz`, `/metrics`, `/v1/status`,
`/v1/deploy`, `/v1/rollback` — all present with the documented auth split
(`/health`, `/healthz`, `/readyz`, `/metrics` unauthenticated; the rest
`Bearer`-gated, and the token compares constant-time via SHA-256 + `subtle`).

**Port and identity preserved:** `DefaultPort = 18219`, `DefaultBind = 10.62.91.2`,
`DefaultSlug = atalhos-cloudif-iff1860746`, `DefaultNetwork = cloudif-production-canary`,
`DefaultAlias = cloudif-prod-canary`, `/health` `service` string fixed. Port
18219 and the frozen contract are untouched — no route was renamed and no status
code was re-mapped.

**Contract tests actually exist.** Spot-checked 11 of the tests claimed in
`MIGRATION.md` §7 by name; all 11 are present as `func Test…` in the tree
(incl. `TestDeployRejectsNonStringImageIDLikePythonTypeError`,
`TestDeployContentNotDistinctFailsClosedBeforeSwitch`,
`TestDeployIsSerializedAndRejectsExcessWith503`, `TestStatusHistoryCapsAtTen`).

**Documented differences are additive or fail-closed only** (`CONTRACT.md` §10),
in particular: the distinctness gate now refuses *before* moving the alias
instead of switching first and then raising, and post-switch failures
compensate the alias back. Both are strictly safer than the Python behaviour and
keep the same status code and wire name.

---

## 5. Gaps — what this validation could not close

These are environmental. They need a Linux host with a Docker daemon; no amount
of local work substitutes for them. All are already open in `STATUS.md` and
unchecked in `MIGRATION.md` §10.

**Update 2026-12-14:** gaps 1–7 below were subsequently executed on a disposable
Ubuntu 24.04 host with a real Docker daemon and systemd 255; results are in §7.
The table is kept as the record of what this first Windows-only validation could
not close. The only remaining work is on forja itself (`BLOCKED-HOST.md`).

| # | Gap | Why it blocks production | Evidence required |
|---|---|---|---|
| 1 | **Real Docker integration** | The entire deploy/rollback effect path is exercised only against fakes. Container create flags, the network alias switch and the disconnect/reconnect ordering have never run against a real daemon. | `docker create/start`, alias switch, rollback against a live daemon |
| 2 | **Container really rootless/read-only** | The `image_not_rootless` gate reads `Config.User` from inspect; the runtime side (`ReadonlyRootfs`, `CapDrop`, `no-new-privileges`) is asserted only in unit tests, not observed. | `docker inspect`: `Config.User=65532:65532`, `HostConfig.ReadonlyRootfs=true`, `CapDrop=["ALL"]` |
| 3 | **Crash/restart orphan recovery** | The `SIGKILL` window between the two network connects is documented as a known risk (`STATUS.md` "Alias crash window") but the reconciliation path has never been executed. | `kill -9` between create and ledger commit; reconcile via `org.cloudiff.execution-id` |
| 4 | **State export vs production SQLite** | `state.json` is the only ledger; nothing has compared it against the live `/var/lib/cloudif/production-canary/state.sqlite3` counts. | exported `releases` count and `current_release_id` equal to SQLite |
| 5 | **`systemd-analyze verify`** | The unit is written and hardened but never parsed by systemd. `MemoryDenyWriteExecute=yes` plus a Go binary is normally fine, but this is unverified. | unit accepted, no warnings |
| 6 | **Cutover + rollback rehearsal** | ADR-0001 acceptance requires "cutover com rollback testado". | `MIGRATION.md` §6 steps executed and timed |
| 7 | **p99 `/healthz` ≤ 20 ms** | The ADR/perf target is unmeasured; the local smoke is single-shot on a workstation. | Prometheus or a `curl -w` loop on the target host |

**Non-blocking observations (no action recommended):**

- `errors.go` has no dedicated `errors_test.go`. Its behaviour is covered
  indirectly through `service_test.go` and `httpapi/server_test.go`, which assert
  on `Wire*` values via `errors.As`. An isolated table test would be nicer but
  does not change risk.
- `acquire()` answers `503 busy` when the mutation context expires while waiting
  for the slot. With the defaults (`LOCK_WAIT` 30 s < `MutationTimeout` 120 s)
  the lock timer always wins, so this branch is unreachable unless an operator
  inverts the two durations. Harmless, documented by the defaults.
- The declared read/write timeouts (`WriteTimeout` 150 s > `MutationTimeout`
  120 s) mean a full-length deploy is never truncated mid-response.

---

## 6. Cutover readiness

**Cutover-ready on code, artifact and contract. Not production-ready.**

What is proven here:

- the module builds clean, vets clean, is gofmt-clean, and has no cgo;
- the test suite is green including `-race`, at the exact counts claimed;
- the Linux artifact is reproducible and **matches the recorded sha256**, so the
  tree is byte-identical to the one the author validated;
- the live binary honours port 18219, the exact `/health` body, the 401/400/502/
  405/404 map, the new `/healthz` `/readyz` `/metrics` endpoints, and the ledger
  schema;
- every error code and wire name in `CONTRACT.md` §8 is reachable by a real code
  path;
- the pending `errors.go` is intact — no correction was needed and none was made.

What must happen before the port moves from Python to Go, in order:

1. Linux host with Docker → close gaps 1, 2, 3 (real deploy, inspect proof,
   `kill -9` recovery);
2. `systemd-analyze verify` on the unit (gap 5);
3. state export executed and diffed against the SQLite counts (gap 4);
4. deploy freeze announced and confirmed (two-ledger risk: there is no reverse
   exporter, so Python cannot see Go-created releases);
5. cutover per `MIGRATION.md` §6 with one controlled `can_…` deploy;
6. rollback rehearsal — symlink, unit and SQLite intact (gap 6);
7. latency check on the target host (gap 7);
8. freeze lifted by the operator.

**Honest summary:** the Go rewrite is a faithful, well-tested translation of the
69-line Python executor, and everything measurable off-host passes — several of
it more strictly than `STATUS.md` claimed. The risk that remains is entirely
"never touched a real Docker daemon", which is precisely the thing a canary
executor cannot be trusted to do until it has been demonstrated once.

---

## 7. Addendum — production gates executed on a real Linux + Docker host

Date: 2026-12-14, later in the same day. This addendum closes §5 gaps 1–7 on a
disposable host; it does **not** touch forja or production.

| Item | Value |
|---|---|
| Host | disposable Ubuntu 24.04.4 LTS WSL2, kernel 6.18.33.2 |
| Docker | Engine 29.1.3, cgroup v2, real daemon `/var/run/docker.sock` |
| systemd | 255 (255.4-1ubuntu8.18), `systemd-analyze` available |
| Go build | go1.26.3 windows/amd64 → linux/amd64 static |
| Workload | `deploy/testdata/canary`, `scratch` image, `USER 65532:65532` |
| Scope | no SSH, no forja, no production DB, no secrets |

### 7.1 Results against the §5 gaps

| # | Gap | Evidence produced | Verdict |
|---|---|---|---|
| 1 | Real Docker integration | two real deploys (v1, v2), alias moved, smokes 200, rollback to v1 | **CLOSED off-host** |
| 2 | Container really rootless/read-only | inspect: `User=65532:65532`, `ReadonlyRootfs=true`, `CapDrop=["ALL"]`, `no-new-privileges`, 128 MiB, 128 pids, exact tmpfs, no ports; runtime UID 65532 from `/proc/<pid>/status`; fixture probe observed a failed write to `/` and a successful write to `/tmp` | **CLOSED off-host** |
| 3 | Crash/restart orphan recovery | `kill -9` during deploy settle: ledger unchanged, no row for the killed id, orphan labeled `org.cloudiff.execution-id`; stale alias injected to reproduce the worst case (2 holders); reconciler removed the orphan and left one holder; retry of the same `execution_id` returned a fresh 200 | **CLOSED off-host, with a code fix** |
| 4 | State export vs SQLite | 3-release fixture (standby/rolled_back/active): every column, `result_json`, `current_release_id`, `next_release_id`, mode 0600 identical | **CLOSED off-host** (production DB still forja-only) |
| 5 | `systemd-analyze verify` | unit accepted with zero warnings, including the new `ExecStartPre=-… -reconcile -apply -min-age 0s`; `security --offline` exposure **3.0 OK** | **CLOSED off-host** |
| 6 | Cutover + rollback rehearsal | API rollback: `status=rolled_back`, from/to ids, ledger, alias, rootless re-inspect; binary-rollback procedure documented with its ledger-gap consequence | **CLOSED off-host** (real cutover still forja-only) |
| 7 | p99 `/healthz` ≤ 20 ms | 500-sample curl loop: mean 0.90 ms, p50 0.84 ms, p95 1.27 ms, **p99 1.88 ms**, max 5.45 ms (earlier runs measured p99 2.07–2.18 ms) | **CLOSED off-host** (target host measurement still required) |

### 7.2 Defect found and fixed by the crash gate

The earlier claim that a later deploy "converges" after SIGKILL
(`STATUS.md`, risk "Alias crash window") was **incomplete**. It converges only
when the retry reuses the same `execution_id` (same container name, removed by
`rm -f`). A crash after the alias connect but before the ledger commit leaves a
different-named container holding `cloudif-prod-canary`; Docker permits the same
alias on several containers, so a new deploy produces DNS round-robin between
two releases.

Fix, exercised on the real daemon:

- new `internal/reconcile` package: deterministic plan over ledger + labeled
  containers (attach current, remove stale alias, remove old orphan);
- safety rules: empty/missing ledger, missing/stopped current, no current
  release → report only; destructive actions only with `-apply`; only the two
  executor labels are touched; `-min-age` protects in-flight work;
- new CLI `-reconcile [-apply] [-json] [-min-age]`, no HTTP/wire change;
- unit `ExecStartPre=-… -reconcile -apply -min-age 0s`, safe before the server
  starts and tolerant of a Docker-not-ready boot (same class as the 2026-12-13
  boot defect);
- gate sequence: kill -9 → stale alias injection → 2 holders → reconcile →
  1 holder → retry 200.

### 7.3 Regression state after the change

| Gate | Result |
|---|---|
| `gofmt -l .` | clean |
| `go vet ./...` | clean |
| `go test ./... -count=1` | 10 packages ok |
| test volume | **94** top-level / **151** test+subtest passes; the contractual **78** top-level tests are unchanged and all pass |
| `go test -race -count=1 ./...` | all packages ok |
| Linux artifact | static ELF x86-64, stripped, **7 254 178** bytes, sha256 `902ea2ccad9cc4347eaadcc88ffd2b8075c8401396a9ce53e332ea813b7334b0` |
| no cgo | dependency scan count 0 |
| end-to-end self-test | **14/14** gate checks |

Raw logs: `deploy/evidence/2026-12-14-wsl2/`. Commands: `scripts/self-test.sh`,
`scripts/host-gate.sh`. The runbook is `CUTOVER.md`; the remaining host-only
commands are `BLOCKED-HOST.md`.

### 7.4 What this addendum still does not prove

1. The **real production image** and forja's daemon (only a scratch fixture was
   used here).
2. The **real SQLite** `state.sqlite3` (only a schema-identical fixture).
3. forja's **systemd users/paths** (the unit was verified on systemd 255 with
   the paths staged).
4. forja's **CPU/kernel p99** (WSL2 proves the harness, not the target).
5. The **cutover itself** and the binary rollback on forja.

Those five are the exact list in `BLOCKED-HOST.md` §2–§9. Until they run there,
the verdict is: code proven, production NOT-GO.

---

## 8. Addendum 2 — post-evidence fixes (2026-12-14 evening)

While resuming a partially interrupted pass, two latent ordering defects were
found and fixed in code; the fixes are covered by new unit tests but have **not**
been re-run against a real Docker daemon in this pass.

| Defect | Fix | Tests |
|---|---|---|
| `reconcile.Apply`: after a failed `attach_current_alias`, only `remove_orphan_container` was skipped; `remove_stale_alias` could still strip the alias from a known standby that was the only holder | skip both `remove_stale_alias` and `remove_orphan_container` while `aliasRepairFailed`; report both; best-effort plain re-attach if alias reconnect fails after detach | `TestApplyDoesNotStripAliasFromStaleReleaseWhenCurrentReattachFails`, `TestApplyAttachFailureRestoresNetworkAttachmentWithoutAlias`, strengthened ordering assertion in `TestApplyRepairsAliasesAndRemovesOrphans` |
| `executor.compensateDeploy` / `compensateRollback`: reconnected the alias without disconnecting first; Docker rejects connecting an already-attached container, so compensation could fail and leave zero alias holders | disconnect the container from the canary network before reconnecting with the alias | `TestDeployCompensationDisconnectsPreviousBeforeAliasRestore`, `TestRollbackCompensationDisconnectsCurrentBeforeAliasRestore` |

### 8.1 Local gates actually executed (this pass)

Evidence: `deploy/evidence/2026-12-14-fix-apply-alias/`.

| Gate | Result |
|---|---|
| `gofmt -l .` | PASS — no output (`unit.log`) |
| `go vet ./...` | PASS — exit 0 (`unit.log`) |
| `go test ./... -count=1` | PASS — every package `ok` (`unit.log`) |
| test volume (`go test -json`) | PASS — **98** top-level, **57** subtests, **155** pass / **0** fail (`test-counts.log`) |
| `go test -race -count=1 ./...` | PASS — every package `ok` (`race.log`) |
| Linux static build | PASS — ELF 64-bit x86-64 static, stripped, **7 258 274** bytes, sha256 `4921abf4bc259b021c892b13ebe08d07632c714522e987fdddf40fabb7a1c446`; `CGO_ENABLED=0`, `GOOS=linux`, `GOARCH=amd64`; cgo deps `0` (`build.log`) |
| `bash -n scripts/*.sh` | PASS — exit 0 (`build.log`) |

### 8.2 What remains host-only (not claimed as run)

1. Re-running the real-Docker gate (`scripts/self-test.sh` or `BLOCKED-HOST.md`
   §2–§4/§7–§8) with the fixed artifact `4921abf4…`. The §7 WSL2 evidence was
   recorded on the pre-fix artifact `902ea2cc…` and must not be attributed to
   the new binary.
2. All forja gates: real image deploy, runtime inspect, real SQLite export,
   systemd on forja, p99 on forja, `kill -9` on forja, cutover and binary
   rollback rehearsal (`BLOCKED-HOST.md` §1–§9, `CUTOVER.md` §4–§12).

Verdict for this pass: **local code/test/build READY; production BLOCKED**
pending real-Docker re-run with the new artifact and the forja-only gates.
