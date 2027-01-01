# MIGRATION — production-canary-executor (Python → Go)

Target: replace `cloudif-production-canary-executor.py` on **forja**
(`10.62.91.2:18219`) without changing the wire contract in `CONTRACT.md`.

Status: **implemented; all off-host production gates executed on a disposable
Linux + Docker host (2026-12-14); forja-only steps remain.** Nothing in this
document was executed against forja; no SSH, no production Docker daemon, no
production token, no production SQLite was used. Read `CUTOVER.md` for the
operational runbook and `BLOCKED-HOST.md` for the exact forja commands. The
checklist in §10 is the gate list.

## 1. Inventory of the original

| Item | Value | Evidence |
|---|---|---|
| Program | `/srv/cloudif/app-pointers/production-canary-executor-current/cloudif-production-canary-executor.py` | forja-code.md §2.2, §Anexo B |
| Size | 69 lines / 7 123 bytes | `wc -l`, `stat` |
| Unit | `cloudif-production-canary-executor.service` | components/runtime/etc/systemd/system/ |
| Port | 18219 (bind `10.62.91.2`) | source line 4 |
| User | `root` | unit file |
| Runtime deps | Docker CLI via `subprocess`, SQLite `state.sqlite3` | source lines 2-6 |
| Token | `CLOUDIF_PRODUCTION_CANARY_TOKEN` | `config/runtime/production-canary.env.example` |
| Unit hardening | `NoNewPrivileges`, `ProtectHome`, `ProtectSystem=strict`, `ReadWritePaths=/var/lib/cloudif/production-canary`, IP allowlist | unit file |
| Known boot defect | `Requires=docker.service` + no retry → the unit did not start after the 2026-12-13 reboot | forja-code.md §9.1 |

Note on the runtime report: forja-rea.md §5.3 describes the *portal's* publication
counter model (`cloudif-p<proj>-p<n>-publication-web`). The unit's own code — the
authority for this migration — names containers `cloudif-prod-canary-<last 10 of
execution_id>` and attaches them to the dedicated `cloudif-production-canary`
network, not to `cloudif-publications`. Port 18219 also exists on the hospedagem
host (`project-config-controller`); diagnose by service name, not by port.

Functions and their Go home:

| Python | Go |
|---|---|
| `db()`, `cur()` | `internal/state` (`FileStore`, `Snapshot.Current`) |
| `auth()` | `internal/httpapi` (`Server.authorized`) |
| `inspect_image()` | `internal/executor.inspectImage` + `internal/dockerx.ImageInspect` |
| `ip()`, `smoke()` | `internal/executor.smoke` + `internal/probe.HTTPProber` |
| `connect()`, `disconnect()` | `internal/executor.connect/disconnect` + `internal/dockerx.NetworkConnect/Disconnect` |
| `create()` | `internal/executor.createContainer` + `internal/dockerx.ContainerCreate/Start` |
| `deploy()` | `internal/executor.Deploy` |
| `rollback()` | `internal/executor.Rollback` |
| `status()` | `internal/executor.Status` |
| `H.do_GET/do_POST` | `internal/httpapi.Server` |

## 2. Design decisions

### 2.1 Docker without subprocess

Python runs `docker …` and parses text. The Go executor calls the Docker Engine
HTTP API over `unix:///var/run/docker.sock` (or `tcp://…`), with a context and a
per-operation timeout. No shell, no text parsing, no orphaned child process when
a request is cancelled.

| Operation | Timeout |
|---|---|
| `image inspect` | 10 s |
| `container remove` | 30 s |
| `container create` | 30 s |
| `container start` | 30 s |
| `network connect/disconnect` | 10 s |
| `container inspect` (smoke address) | 10 s |
| smoke HTTP | 10 s (Python `urlopen(timeout=10)`) |
| whole mutation | 120 s (`CLOUDIF_PRODUCTION_CANARY_MUTATION_TIMEOUT`) |
| settle after start | 2 s (Python `time.sleep(2)`) |

**Retry:** only read-only calls (`Ping`, `ImageInspect`, `ContainerInspect`) are
retried, twice, with 100 ms/300 ms backoff on transport errors and 5xx. Mutations
are never retried automatically: the idempotency key is `execution_id`, and a
blind retry of `create`/`start`/`connect` can produce a second container or a
duplicate network alias. A broker retry of `POST /v1/deploy` is safe because the
replay path answers from the ledger.

### 2.2 No new SQLite

The ledger is one JSON document (`state.json`) written with
`CreateTemp` + `fsync` + atomic `rename` + directory `fsync` (best effort on
Windows). It holds exactly the same information as the two Python tables:
`releases` (id, execution_id, image_id, container_name, status, created_at,
previous_release_id, body_sha256, result_json) and `state.current_release_id`.

Why not SQLite: the workspace rule forbids a new local SQLite database, and a Go
SQLite driver either needs CGO (breaks the static build) or a large pure-Go
dependency. Why not Postgres now: this phase explicitly excludes production
credentials and network access; the `state.Store` interface is the seam where a
Postgres implementation (schema `cloudiff_executor`, append-only audit with
retention — forja-code.md §10.3 rule 5) plugs in later.

Properties:

- single writer process (systemd unit), file mode `0600`, directory `0750`;
- `Load` re-reads the file, so an operator edit or the import is visible
  without a restart and the document — not a cache — is the source of truth;
- structural validation on every read (`schema`, monotonic `next_release_id`,
  unique `id`/`execution_id`, existing `previous_release_id` and
  `current_release_id`) → a truncated or hand-edited file fails closed with
  `OperationalError` instead of silently rewriting history;
- the file is small: one record per canary execution, `result_json` included
  (the same payload Python stores).

### 2.3 Fail-closed differences (each documented in CONTRACT.md §10)

1. **Distinctness gate before the switch.**
   Python: create → pre-smoke → switch aliases → post-smoke → *then*
   `if pre.sha == previous.body_sha: raise canary_content_not_distinct`.
   The 502 is answered after the switch, leaving an untracked container holding
   the production alias while `current_release_id` still points at the previous
   release. The next deploy then adds a second container with the same alias.
   Go: the same comparison runs after the pre-smoke and **before any network
   mutation**. Same status and error name, no split-brain.
2. **Compensation on post-switch failures.**
   If the alias connect or the post-smoke fails, Python leaves the broken
   container on the alias with no ledger entry. Go restores the previous
   release's alias and removes the new container's alias (best effort, logged
   as `compensation_failed`). Same 502 body. Compensation always disconnects
   the container from the canary network before re-attaching the alias because
   Docker rejects a second connect for an already-attached container.
3. **Compensation when the ledger write fails.**
   If `state.json` cannot be written after a successful switch, Go restores the
   previous alias so the observable production state matches the ledger (which
   still names the previous release). Response: `502 OperationalError`.
4. **Serialised mutations.**
   Python's `ThreadingHTTPServer` lets two deploys interleave between the
   idempotency check and the insert. Go holds a single mutation slot: the second
   caller either waits (`LOCK_WAIT`, default 30 s) or gets
   `503 busy` + `Retry-After: 2`. Rollback uses the same slot.
5. **Detached from client cancellation.**
   A deploy continues if the broker disconnects (context values such as
   `trace_id` are preserved), bounded by `MUTATION_TIMEOUT`. Python threads did
   the same by accident.
6. **Distinctness errors are not stored.**
   Python's failed deploy leaves the switch in place but records nothing; Go
   refuses before switching and records nothing. Consistent.

### 2.4 Boot dependency (fixes forja-code.md §9.1)

The Python unit used `Requires=docker.service`; when Docker was slow after the
2026-12-13 reboot, systemd recorded `Dependency failed` and never retried. The
Go unit in `deploy/` uses:

- `After=network-online.target docker.service` and `Wants=docker.service`
  (no `Requires`), so the process starts and stays up;
- `/readyz` reports `"docker":"error"` until the daemon answers;
- every request that needs Docker fails closed with `502 CalledProcessError`
  until then;
- `Restart=on-failure`, `RestartSec=2s`;
- `ExecStartPre=-… -reconcile -apply -min-age 0s` repairs a stale alias/orphan
  left by a crash before the server accepts requests (see §2.8). The leading
  `-` keeps the same boot failure mode from returning when Docker is not ready.

### 2.5 Graceful shutdown

`SIGTERM`/`SIGINT` cancels the run context: the server stops accepting, drains
in-flight requests for `CLOUDIF_PRODUCTION_CANARY_SHUTDOWN_TIMEOUT` (default
30 s), then exits 0. A deploy that outlives the drain is cut when the process
exits — keep deploys shorter than the drain or raise both
`TimeoutStopSec` (unit) and the shutdown timeout. Python killed the handler
thread immediately.

### 2.6 Observability

- `/healthz`: process only. `/readyz`: Docker ping + ledger read. Python's
  `/health` is kept untouched and remains dependency-free.
- `/metrics`: request counters by op/status, latency histogram, in-flight gauge,
  idempotent replays, deploy/rollback outcomes, build info, plus three Go
  runtime gauges. Fixed label sets only (no user input → no cardinality risk).
- Logs: one JSON object per line on stderr (journald), `trace_id` taken from
  `X-Cloudiff-Trace-Id` / `X-Trace-Id` / `X-Request-Id`, echoed as
  `X-Request-Id`. Request bodies and environment values are never logged;
  errors pass through `logging.Redact` (`token|password|secret|api_key`,
  `Authorization: Bearer …`) and are capped at 512 bytes.

### 2.7 Security posture (no behavior change on the wire)

| Control | Python | Go |
|---|---|---|
| Bind | `10.62.91.2` (hardcoded) | same default, overridable |
| Peer restriction | unit `IPAddressDeny/Allow` | unit keeps it; app does not add an IP check |
| Auth | string compare | SHA-256 + `subtle.ConstantTimeCompare`, empty token fails closed |
| Container | rootless user, read-only, cap-drop, pids/memory, no ports | identical flags, via API |
| Secrets in response | `secrets_exposed:false` | identical |
| Body size | none | 1 MiB cap |

Added labels on the container (not visible on the wire, useful for orphan
reconciliation): `org.cloudiff.kind=production-canary`,
`org.cloudiff.project`, `org.cloudiff.execution-id`,
`org.cloudiff.managed-by=cloudiff-production-canary-executor`.

### 2.8 Crash-window reconciliation (new)

The deploy sequence has one side effect that cannot be committed with the
ledger: the network alias. A `SIGKILL` after the alias connect and before the
ledger write leaves a different-named container holding
`cloudif-prod-canary`; because Docker allows the same alias on several
containers, the next deploy (new `execution_id`) would answer from two releases.
The old claim that `rm -f` + reconnect converges was true only for a retry with
the **same** execution id.

`internal/reconcile` closes this:

| Input | Plan |
|---|---|
| ledger current running but missing the alias | disconnect (if attached) + connect with the alias |
| any other ledger release holding the alias | disconnect + reconnect without the alias |
| labeled container absent from the ledger | remove it once older than `-min-age` |
| empty/missing ledger, missing/stopped current, no current | **report only**, never move the alias |

CLI: `cloudiff-production-canary -reconcile [-apply] [-json] [-min-age 10m]`.
Dry-run is the default; `apply` exits 1 if any action failed. If re-attaching
the ledger-current container fails, `Apply` refuses every subsequent
alias-removing action (`remove_stale_alias` and `remove_orphan_container`) and
reports them, so a failed repair can never strip the last working alias holder. The unit runs it
in `ExecStartPre` with `-min-age 0s` (no concurrent deploy is possible before
the server listens); manual runs keep the 10 min floor. No HTTP route and no
wire response changed (CONTRACT.md §10).

## 3. State migration

The Go executor never opens SQLite. Convert the ledger once, with the bundled
read-only exporter:

```bash
# On forja, as root (reads only; writes state.json next to the DB):
python3 scripts/export-sqlite-state.py \
  --db /var/lib/cloudif/production-canary/state.sqlite3 \
  --out /var/lib/cloudif/production-canary/state.json

# Dry run first if you want the summary without writing:
python3 scripts/export-sqlite-state.py --db … --out /tmp/state.json
```

The exporter:

- opens the database with `file:…?mode=ro`; it cannot modify it;
- requires the `releases` columns used by the Python code and rejects anything
  else instead of guessing;
- preserves `id`, `previous_release_id`, `created_at` and `result_json` (still a
  JSON *string*, as `/v1/status` expects);
- reads `state.current_release_id`; a non-numeric value becomes `null` (the
  Python `cast(... as integer)` would also fail to match a row);
- validates uniqueness and references; refuses to write an inconsistent ledger;
- writes with temp file + `fsync` + rename, mode `0600`; refuses to overwrite
  without `--force`.

`internal/state/testdata/` contains the fixture used by the Go tests:
`exported-state.json` (output of `scripts/export-sqlite-state.py` run against
the legacy SQLite database). The `.sqlite3` source is reproduced locally by
`scripts/build-legacy-fixture.py` (Python DDL) and is not committed — the
repository gate forbids `.sqlite3` files. **The Go binary never opens SQLite**,
and the fixture is not shipped with the binary.
`TestLoadsExportedLegacyState` proves the Go store reads the exported document,
keeps the history, and continues numbering at `max(id)+1`.

The same parity check is executable on the host, against the real database:

```bash
bash scripts/host-gate.sh export \
  --db /var/lib/cloudif/production-canary/state.sqlite3 \
  --out /tmp/state.export.json --evidence-dir /var/backups/cloudif/evidence
```

It compares every `releases` column, `result_json` as a string,
`current_release_id`, `next_release_id = max(id)+1` and the output mode `0600`.
On 2026-12-14 it passed against a 3-release fixture
(`deploy/evidence/2026-12-14-wsl2/export.*.log`); the real file is a host-only
step (`BLOCKED-HOST.md` §5).

**Important:** after cutover, `state.json` is the only ledger. The SQLite file is
frozen at the export point. Rolling back to Python after new Go deploys loses
those releases (see §6).

## 4. Build

```bash
cd agents/production-canary-executor
MOD=cloudiff.local/production-canary-executor
CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build -trimpath \
  -ldflags "-s -w -X $MOD/internal/version.Version=<version> -X $MOD/internal/version.Commit=<sha>" \
  -o bin/cloudiff-production-canary ./cmd/cloudiff-production-canary
```

Static, no cgo, no runtime dependency. The binary is the whole deliverable.

Local verification (Windows development host, Go 1.26.3): `go test ./...`,
`go vet ./...`, `gofmt -l` clean, Linux cross-build — see STATUS.md for the
recorded output.

## 5. systemd unit

`deploy/cloudif-production-canary-executor.service` (install as
`/etc/systemd/system/cloudif-production-canary-executor.service`):

- dedicated `cloudiff-canary` user, `SupplementaryGroups=docker`
  (root-equivalent access is inherent to the Docker socket; the dedicated user
  still bounds filesystem and process capabilities);
- `NoNewPrivileges`, `ProtectSystem=strict`, `ProtectHome`, `PrivateTmp`,
  `PrivateDevices`, `ProtectKernel*`, `ProtectControlGroups`,
  `RestrictAddressFamilies=AF_INET AF_INET6 AF_UNIX`, `RestrictNamespaces`,
  `LockPersonality`, `MemoryDenyWriteExecute`, `SystemCallArchitectures=native`;
- `ReadWritePaths=/var/lib/cloudif/production-canary` (state directory only);
- `MemoryMax=64M`, `TasksMax=64`, `UMask=0077`;
- the original IP allowlist (`localhost`, `10.62.91.2/32`,
  `172.31.125.0/24`) is preserved;
- `After=… docker.service` **without** `Requires`;
- `ExecStartPre=-…/bin/cloudiff-production-canary -reconcile -apply -min-age 0s`
  (repairs the alias crash window before serving; failure is tolerated so a
  Docker-not-ready boot does not recreate the 2026-12-13 defect).

`ExecStart` points at the release pointer:
`/srv/cloudif/app-pointers/production-canary-executor-current/bin/cloudiff-production-canary`.
Keep the Python release in `app-releases/` untouched for rollback.

One-time host preparation (the Python unit ran as root, so the user and the
ownership do not exist yet):

```bash
useradd --system --no-create-home --shell /usr/sbin/nologin --groups docker cloudiff-canary
install -d -o cloudiff-canary -g cloudiff-canary -m 0750 /var/lib/cloudif/production-canary
# after the export, hand the ledger to the service user:
chown cloudiff-canary:cloudiff-canary /var/lib/cloudif/production-canary/state.json
```

The SQLite file stays root-owned and read-only to the service (it never opens
it).

## 6. Cutover and rollback

Preconditions: contract reviewed (CONTRACT.md), `go test`/`go vet` green, build
hash recorded, state export verified, and a **deploy freeze** during the swap
(the two ledgers cannot be dual-written).

The operational runbook is **`CUTOVER.md`** (roles, abort criteria, exact
commands, evidence checklist). The executable gates are in
`scripts/host-gate.sh`: `preflight`, `deploy`, `rollback`, `alias-audit`,
`crash-inject`, `crash-simulate-alias`, `crash-recover`, `reconcile`, `export`,
`systemd`, `latency`; `scripts/self-test.sh` runs the whole sequence on a
disposable host (14/14 on 2026-12-14). The forja-only commands are in
`BLOCKED-HOST.md`.

1. Freeze deploys (no `POST /v1/deploy` or `/v1/rollback` in flight).
2. Record the current release and a checksum of the SQLite file.
3. Export: `export-sqlite-state.py --db … --out /var/lib/cloudif/production-canary/state.json`.
4. Verify: compare the JSON with the SQLite counts, e.g.
   `python3 -c 'import json;d=json.load(open("/var/lib/cloudif/production-canary/state.json"));print(len(d["releases"]),d["current_release_id"])'`
   against `select count(*), (select value from state where key='current_release_id') from releases;`.
5. Install the binary under a new immutable release directory; update the
   `production-canary-executor-current` symlink (keep the old target).
6. `systemctl daemon-reload && systemctl restart cloudif-production-canary-executor`.
7. Check `curl -s http://10.62.91.2:18219/health`, `/healthz`, `/readyz`
   (`"docker":"ok"`, `"state":"ok"`), and `GET /v1/status` with the token:
   `current` must be the same release the Python agent reported.
8. Execute a controlled canary deploy with a fresh `can_…` id and verify
   `atomic_switch:true`, the container name, and `GET /v1/status`.
9. Only then unfreeze deploys.

Rollback to Python:

1. Stop the Go unit; restore the `-current` symlink to the Python release; start
   the Python unit.
2. The Python agent reads SQLite, which still contains the pre-cutover ledger.
   **Any release created by Go after the export exists only in `state.json`.**
   If that matters, re-create it with a new `can_…` execution (the old one is
   not in SQLite) or restore the SQLite backup and accept the gap. Record the
   decision in the change log.
3. Keep `state.json` (do not delete) so a later retry can re-import nothing —
   it is already the newer ledger; simply re-export only if you roll forward
   from a restored SQLite.

Do not run both executors against the same alias at the same time: each would
manage `cloudif-prod-canary` independently.

## 7. Equivalence tests (what the Go suite proves)

| Test (package) | Proves |
|---|---|
| `TestHealthIsUnauthenticatedAndExact` (httpapi) | byte-identical `/health`, headers |
| `TestUnauthorizedMatrix` | 401 before anything else, on every authenticated route |
| `TestStatusEmptyLedger` | exact empty `/v1/status` shape |
| `TestDeployFirstReleaseExactResponse` | exact deploy JSON + all `docker create` flags + network order |
| `TestDeploySecondReleaseMovesCurrentAndMarksStandby` | alias movement, standby transition |
| `TestDeployReplayIsIdempotentAndInspectsImageFirst` | replay without effects, `idempotent:true`, no `release_id`, image inspected |
| `TestDeployReplayFailsWhenImageIsGone` | Python ordering (inspect before idempotency) |
| `TestDeployValidationErrors` | every 400 code and the exact-key rule |
| `TestDeployImageNotRootless` | `""`/`root`/`0`/`0:0`/`root:root` rejected |
| `TestDeployRejectsNonStringImageIDLikePythonTypeError` | 502 `TypeError` |
| `TestDeployInvalidJSONAndOversizedBody` | `invalid_json`, `invalid_request`, `413` |
| `TestDeployEngineFailuresMapToPythonExceptions` | every Docker/smoke failure → the Python class name |
| `TestDeployContentNotDistinctFailsClosedBeforeSwitch` | 502 `RuntimeError`, no alias move, no ledger row |
| `TestRollbackHappyPath` | exact rollback JSON, statuses, history |
| `TestRollbackErrors` | `current_missing`, `previous_missing`, invalid id, slug, extra key |
| `TestRollbackContentNotDistinctFailsClosed` | 502 `RuntimeError`, no alias move |
| `TestUnknownRoutes` | 404 / 400-before-404 / 405 |
| `TestNewEndpoints` | healthz, readyz 200/503 |
| `TestMetricsEndpoint` | counters after a deploy |
| `TestDeployIsSerializedAndRejectsExcessWith503` | one mutation at a time, `Retry-After` |
| `TestStatusHistoryCapsAtTen` | 11 deploys → history 10, newest first |
| `TestDeployCompensatesWhenLedgerWriteFails` (executor) | alias restored when `state.json` fails |
| `TestDeployRestoresPreviousWhenPostSmokeFails` | alias restored after a failed post smoke |
| `TestDeployRestoresAliasWhenPreviousReconnectFails` | alias restored when the previous reconnect fails |
| `TestDeployRemovesAliasWhenFirstReleasePostSmokeFails` | no dangling alias on a failed first release |
| `TestRollbackCompensatesWhenLedgerWriteFails` | current restored when the ledger fails |
| `TestRollbackRestoresCurrentWhenPostSmokeFails` | current restored when the rollback smoke fails |
| `TestInspectImageRootlessRules`, `TestContainerNameMatchesPythonSuffix` | pure-function parity |
| `TestStoredResultShapeMatchesPython` | stored `result_json` lacks `release_id`/`idempotent` |
| `TestLoadsExportedLegacyState` (state) | exporter output is accepted, numbering continues |
| `TestCommitDeploy*`, `TestCommitRollbackTransitions`, `TestLoadRejects*` | ledger invariants |
| `TestImageInspect`, `TestContainerCreatePayload…`, `TestNetworkConnect…`, retry tests (dockerx) | Docker API adapter contract |
| `TestContainerInspectParsesAliasesLabelsAndCreated`, `TestListContainersSendsLabelFilterAndParses` (dockerx) | reconciler's read surface |
| `TestSmoke*` (probe) | hashing, redirects, 4xx/5xx, timeout, refused |
| `TestRunDrainsInflightRequestsOnCancel` (app) | graceful shutdown really drains |
| `TestRedact*`, metrics tests | redaction and exposition |
| `TestBuildEmptyLedgerRefusesEveryDestructiveAction` (reconcile) | empty ledger never deletes/re-aliases |
| `TestBuildHealthyCurrentIsNoop`, `TestBuildReattachesRunningCurrentWithoutAlias` | steady state and alias repair |
| `TestBuildRemovesAliasFromKnownNonCurrentRelease` | standby cannot keep the alias |
| `TestBuildRemovesOldOrphanAndSkipsYoungOne` | age floor protects in-flight work |
| `TestBuildOrphanWithAliasIsRemovedAsOneAction` | stale alias + orphan is one removal |
| `TestBuildRefusesToGuessWhenCurrentIsMissingOrStopped`, `TestBuildWithoutCurrentReleaseRefusesDestructiveActions` | no alias guessing on inconsistent ledgers |
| `TestApplyRepairsAliasesAndRemovesOrphans`, `TestApplyContinuesAfterFailureAndReportsIt`, `TestApplyDoesNotRemoveOrphansWhenCurrentAliasRepairFails`, `TestApplyDoesNotStripAliasFromStaleReleaseWhenCurrentReattachFails`, `TestApplyAttachFailureRestoresNetworkAttachmentWithoutAlias` | apply ordering, partial-failure reporting, no alias/orphan removal when the current alias cannot be restored, plain re-attach fallback |
| `TestDeployCompensationDisconnectsPreviousBeforeAliasRestore`, `TestRollbackCompensationDisconnectsCurrentBeforeAliasRestore` | compensation detaches before re-attaching the alias (Docker rejects duplicate connect) |
| `TestBuildIgnoresContainersWithoutTheManagedLabels` | foreign lookalikes are never touched |

Totals on 2026-12-14 evening: **98** top-level tests / **155** test+subtest passes
(57 subtests). The original contractual **78** top-level tests are unchanged and
all pass. Post-evidence fixes are recorded in `VALIDATION.md` §8; the real-Docker
gate must be re-run with the fixed artifact `4921abf4…` before cutover.

Executed on a real Linux + Docker host on 2026-12-14 (not unit tests): a real
container run, the network alias switch against a live daemon, a `kill -9`
crash with orphan/stale-alias repair, and the export/systemd/p99 gates — see
`VALIDATION.md` §7 and `deploy/evidence/2026-12-14-wsl2/`. The **forja** version
of the same gates is still mandatory and is listed in `BLOCKED-HOST.md`.

## 8. Risks

1. **Two ledgers cannot be dual-written.** Cutover requires a freeze; rollback
   after Go deploys loses those records unless re-created. Mitigation: freeze +
   export verification + no rollback after new releases (or accept the gap).
2. **Docker API surface is larger than the CLI flags used here.** The adapter
   sends the same `HostConfig` fields, but only a live daemon proves the
   container really starts rootless. The Linux integration test is pending.
3. **Alias semantics.** Docker allows the same network alias on more than one
   container (DNS round-robin). The Go code never intentionally leaves two
   containers with the alias: it fails closed before switching and compensates
   after failures. A SIGKILL between the alias connect and the ledger commit can
   still leave a container holding the alias with no ledger entry; because a
   later deploy uses a different container name, `rm -f` does **not** remove it.
   `internal/reconcile` now repairs this: it removes the alias from every
   non-current holder, re-attaches the running current release, and removes old
   labeled orphans. The unit runs it in `ExecStartPre`; operators can run it
   manually (`-reconcile`, dry-run by default). Orphan containers carry
   `org.cloudiff.execution-id` for audit.
4. **JSON ledger is not concurrent-writer safe.** Two processes on the same
   file would lose updates. systemd starts one; the file is not shared.
5. **`result_json` grows with every release.** One JSON string per release, like
   the SQLite row. At canary frequency this is negligible; if it ever matters,
   move the ledger to Postgres with retention (interface already in place).
6. **Readiness is not liveness, but `/healthz` is not a dependency check.** A
   process with a dead Docker daemon stays `200` on `/healthz`; use `/readyz`.

## 9. Non-goals

- No change to the Portal, brokers, Docker network names, container names,
  labels consumed by others, or the token environment variable.
- No multi-tenant support: the slug remains a single configured value
  (default `atalhos-cloudif-iff1860746`), as in Python.
- No approval workflow, queue, or Prometheus discovery: the canary stays a
  single-tenant synchronous executor.
- No Postgres, no SQLite driver, no external Go modules.
- No changes to the Python release: it remains the rollback artifact.

## 10. Cutover checklist

**Code / off-host (closed 2026-12-14; evidence in `deploy/evidence/`):**

- [x] `go test ./...` green (98 top-level; original 78 preserved; 155 passes; post-fix local gates in `deploy/evidence/2026-12-14-fix-apply-alias/`).
- [x] `go vet ./...` green; `gofmt -l .` clean.
- [x] Linux static build hash recorded; `file` shows static ELF, no cgo.
- [x] Contract reviewed against CONTRACT.md §10.
- [x] Linux+Docker integration: deploy, alias switch, rollback, `kill -9`
      recovery, stale-alias reconcile, same-id retry.
- [x] SQLite export parity against the schema-identical 3-release fixture.
- [x] `systemd-analyze verify` clean (systemd 255, paths staged).
- [x] p99 `/healthz` 1.88 ms off-host (gate 20 ms).
- [x] API rollback rehearsed; binary rollback documented.
- [x] End-to-end self-test 14/14 (pre-fix artifact `902ea2cc…`; re-run required with current artifact `4921abf4…`).

**Forja (open; exact commands in `BLOCKED-HOST.md`):**

- [ ] Real image deploy on forja's daemon; exact inspect flags; one alias holder.
- [ ] Export of the real `state.sqlite3`, parity gate, `state.json` installed
      0600 and owned by `cloudiff-canary`.
- [ ] Unit installed with the dedicated user; `systemd-analyze verify` clean on
      forja; `ExecStartPre` reconcile present.
- [ ] `/readyz` returns `"docker":"ok","state":"ok"`; `/v1/status` matches the
      Python snapshot.
- [ ] p99 `/healthz` ≤ 20 ms on the target host.
- [ ] One controlled canary deploy verified end-to-end.
- [ ] `kill -9`/orphan gate executed on forja.
- [ ] Rollback runbook rehearsed on forja (API + binary decision recorded).
- [ ] Deploy freeze announced; no in-flight `can_`/`crb_` request.
- [ ] Deploy freeze lifted by the operator.

Production remains **NO-GO** until every forja box is checked.
