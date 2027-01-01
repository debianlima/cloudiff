# komodo-agent — MIGRATION

**Scope:** replace the legacy Python `cloudif-komodo-agent` (port 18098, 6 623
lines) with the Go agent without touching production in this phase.
**Status:** migration plan and parallel implementation; no production access was
used. Read `STATUS.md` before promising a cutover: 32 of 66 routes are
implemented and 34 are explicit 501; the blocked set is itemised with evidence in
`BLOCKED-CONTRACT.md`, and `CUTOVER.md` holds the gate/rollback checklist.

## 1. What is being replaced

| Legacy | Go |
|---|---|
| `/srv/cloudif/app-pointers/komodo-agent-current/cloudif-komodo-agent.py` | `cmd/komodo-agent` static binary |
| `cloudif-komodo-agent.service` (root, no hardening) | `deploy/komodo-agent.service` (dedicated user, hardened) |
| `KOMODO_AGENT_PORT=18098`, bind `10.62.91.2` | same port; bind is explicit config |
| SQLite `/var/lib/cloudif/komodo-agent/komodo-agent.db` (6.9 GB) | PostgreSQL `cloudiff_executor` (plus explicit non-authoritative JSONL fallback) |
| `docker` CLI via `subprocess` (173 calls) | no writes; read-only Docker API client |
| Komodo `/read` `/write` `/execute` | same wire contract, typed client |
| `ThreadingHTTPServer` | `net/http` with timeouts, panic recovery, graceful drain |

## 2. Phases

### Phase 0 — contract frozen (this repository)

- 66 method+path entries catalogued in `internal/api/route.go`.
- Implemented routes covered by tests; unimplemented routes answer 501.
- `go test ./...`, `go vet ./...`, static build.
- No production change.

### Phase 0.1 — mutating stack surface (this repository)

- `pull`, `deploy`, `deploy-if-changed`, `start`, `stop`, `restart`, `rollback`
  against Komodo `/execute` and the `integrations` binding.
- `deploy-full` (v132 sequence and polling) with `force_rebuild` explicitly 501.
- `rollback-commit`, `rollback-branch`, `return-main`, `return-git-main`
  (`UpdateStack` + `PullStack` + `DeployStack`; branch refs through Forgejo).
- `http-smoke` with a fixed target allowlist and cross-host redirect refusal.
- Audit rows for every mutating handler unless the legacy route did not write
  one (declared in `CONTRACT.md` §10).
- Still 501: `ensure`, `destroy`, previews, terminals, authz, publication,
  host inspection and telemetry — see `BLOCKED-CONTRACT.md`.

### Phase 1 — shadow on 18099

1. Create the service user and directories:
   ```bash
   useradd --system --home /var/lib/cloudiff/komodo-agent --shell /usr/sbin/nologin cloudiff-komodo
   install -d -o cloudiff-komodo -g cloudiff-komodo -m 0750 /var/lib/cloudiff/komodo-agent
   install -m 0755 komodo-agent /usr/local/bin/komodo-agent
   ```
2. Install a **copy** of the env file with the new keys, mode 0640 owned by
   `root:cloudiff-komodo` (the service user must be able to re-read it for
   `-check-config`; systemd itself reads `EnvironmentFile=` as root):
   ```bash
   install -m 0640 -o root -g cloudiff-komodo /etc/cloudif/komodo-agent.env /etc/cloudif/komodo-agent-go.env
   printf '\nKOMODO_AGENT_HOST=127.0.0.1\nKOMODO_AGENT_PORT=18099\nKOMODO_AGENT_AUTH_MODE=compat\nKOMODO_AGENT_STATE=jsonl\n' >> /etc/cloudif/komodo-agent-go.env
   ```
   `compat` is only for the shadow window. `jsonl` keeps PostgreSQL out of the
   first comparison; it is explicitly non-authoritative. Keep the directory
   `/etc/cloudif` traversable by the service group.
3. Start the shadow unit (separate unit name, no port conflict). Its unit must
   point `EnvironmentFile=` at `/etc/cloudif/komodo-agent-go.env`:
   ```bash
   systemctl start cloudif-komodo-agent-go-shadow.service
   ```
4. Compare read-only responses against legacy with the same inputs:
   ```bash
   for p in /health /status '/komodo/project/status?project=atalhos-cloudif-iff1860746'; do
     curl -s "http://10.62.91.2:18098$p" > /tmp/legacy.json
     curl -s -H "X-CloudIF-Token: $KOMODO_AGENT_TOKEN" "http://127.0.0.1:18099$p" > /tmp/go.json
     jq -S . /tmp/legacy.json > /tmp/legacy.sorted
     jq -S . /tmp/go.json > /tmp/go.sorted
     diff -u /tmp/legacy.sorted /tmp/go.sorted || true
   done
   ```
   Expected diffs are listed in `CONTRACT.md` §10. Any other diff is a bug.
   **Do not exercise mutating routes against production during the shadow**:
   `stack/*`, `deploy-full` and the rollback routes are gated separately in
   `CUTOVER.md` §2 (R1–R4) and are proven in the lab first.

### Phase 2 — PostgreSQL

1. Apply `sql/0001_cloudiff_executor.sql` in a reviewed migration job. The agent
   never runs DDL.
2. Build a binary with a PostgreSQL driver linked (for example
   `github.com/jackc/pgx/v5/stdlib` blank import) or provide the driver in a
   follow-up change. The current stdlib-only build fails fast with
   `driver_not_available` when `KOMODO_AGENT_STATE=postgres` is set; it does not
   silently fall back.
3. Set `KOMODO_AGENT_STATE=postgres` and `KOMODO_AGENT_STATE_DSN` in the env
   file (mode 0600, never argv).
4. Verify:
   ```bash
   curl -s http://127.0.0.1:18099/readyz | jq .
   curl -s -H "X-CloudIF-Token: $KOMODO_AGENT_TOKEN" \
     'http://127.0.0.1:18099/komodo/deployments?project=atalhos-cloudif-iff1860746' | jq '.items[0]'
   ```
5. Backfill audit (separate, reviewed job):
   ```bash
   # read-only export from the legacy SQLite (never attach it to the Go agent)
   sqlite3 -readonly /var/lib/cloudif/komodo-agent/komodo-agent.db \
     ".mode csv" ".headers on" \
     "select id,created_at,project,tenant,actor,action,status,stack_id,stack_name,repo_id,repo_name,message,request_json,response_json from deployments order by id;" \
     > /tmp/komodo-deployments.csv
   # import in a review session:
   #   create temp table deployments_staging
   #     (like cloudiff_executor.deployments including defaults);
   #   \copy deployments_staging (...) from '/tmp/komodo-deployments.csv' csv header
   # validate counts and checksums before inserting into the real table.
   # backfill created_ts from created_at so retention sees the real age:
   #   update cloudiff_executor.deployments
   #      set created_ts = to_timestamp(created_at, 'YYYY-MM-DD"T"HH24:MI:SSOF');
   ```
   Do not truncate the legacy file. Keep it read-only until the rollback window
   closes.

### Phase 3 — cutover with rollback

Preconditions:

- [ ] all routes used by the Portal, forja-agent and brokers are either
      implemented or accepted as 501 with a product decision;
- [ ] `BLOCKED-CONTRACT.md` reviewed: none of the blocked routes is on the
      caller's critical path, or it stays on the legacy process;
- [ ] PostgreSQL is the state backend (`integrations` + `deployments`) so
      `start|stop|restart|deploy-if-changed` can resolve the project binding;
- [ ] `FORGEJO_TOKEN` has branch write scope if `rollback-branch` is enabled;
- [ ] contract tests and shadow diff reviewed;
- [ ] systemd hardening unit tested on a non-production host;
- [ ] rollback rehearsal completed;
- [ ] operator approval recorded (ADR-0001 requires it).

The detailed stop/go checklist is `CUTOVER.md`.

Cutover:

1. Stop `cloudif-komodo-agent.service` (legacy).
2. Install the Go unit as `cloudif-komodo-agent.service` with
   `KOMODO_AGENT_HOST=10.62.91.2`, `KOMODO_AGENT_PORT=18098`,
   `KOMODO_AGENT_AUTH_MODE=strict`.
3. `systemctl daemon-reload && systemctl start cloudif-komodo-agent.service`.
4. Verify from a control-plane host:
   ```bash
   curl -s http://10.62.91.2:18098/healthz
   curl -s http://10.62.91.2:18098/readyz
   curl -s -H "X-CloudIF-Token: $KOMODO_AGENT_TOKEN" http://10.62.91.2:18098/status | jq .ok
   ```
5. Run the Portal smoke path that uses `/komodo/project/status` and the
   deployment-broker path that uses `/cloudif/executor/v1/...`.

Rollback (target < 5 minutes):

1. `systemctl stop cloudif-komodo-agent.service`.
2. Restore the legacy unit file and `systemctl start cloudif-komodo-agent.service`.
3. Confirm `/health` and `/status`; the legacy SQLite file was never modified, so
   no data restore is needed.
4. Keep the Go unit disabled until the failure is understood.

## 3. systemd unit (hardened)

See `deploy/komodo-agent.service`. Key points:

- dedicated `cloudiff-komodo` user, `SupplementaryGroups=docker` only because
  the read-only Docker client needs the socket;
- `NoNewPrivileges`, `ProtectSystem=strict`, `ProtectHome`, `PrivateTmp`,
  `RestrictAddressFamilies`, `MemoryDenyWriteExecute`, `MemoryMax=256M`,
  `TasksMax=64`;
- **no `Requires=docker.service`** — this is the fix for the 2026-12-13 boot
  failure (7 executors did not start after docker came up late). The Go agent
  starts, reports `/readyz` 503 until docker is usable, and recovers without a
  reboot;
- `Restart=on-failure` + `RestartSec=2s`;
- `ExecStartPre=/usr/local/bin/komodo-agent -check-config` fails closed on a bad
  configuration without printing secrets.

## 4. Equivalence and acceptance tests

| Test | Method | Pass criterion |
|---|---|---|
| Route catalog | `go test ./internal/api -run TestRouteCatalogCompleteness` | every route has a handler or reason+legacy ref |
| Documented surface | `TestStatusDocumentCoversEveryRoute` | every path appears in STATUS.md and CONTRACT.md |
| Health split | `TestHealthLivenessAndMetricsArePublic`, `TestReadyzSeparatesLivenessFromReadiness` | liveness never calls Komodo; readiness fails when Komodo fails |
| Auth | `TestStrictAuthGate`, `TestCompatModeReadsArePublicButWritesAreNot` | 401/403/503/200 matrix |
| 501 honesty | `TestNotImplementedRoutesAreExplicit` | 501 with route/reason, never 200 |
| Project status | `TestProjectStatusReadOnlyShape`, `TestProjectStatusFailsExplicitlyWhenKomodoIsDown` | v132 keys; 502 on outage |
| Audit | `TestDeploymentsListAndEnrichmentHonesty` | no fake `sem_operação` for operation rows |
| Proxy | `TestProxy*` | allowlist, body cap, timeouts, secret contract |
| Stack actions | `TestStackActionsExecuteKomodoAndAudit`, `TestStackActionFailedCallIsExplicit`, `TestStackActionWithoutIntegrationIs422`, `TestStackActionBackendWithoutIntegrationsIs503`, `TestStackRollbackIsExplicitAndAudited` | Komodo execute only on OK, four legacy parameter shapes, 422 on failure, no fake rollback |
| v131 pull/deploy | `TestStackPullDeployV131` | project/stack resolution, 200/500, 404 with attempts |
| Rollback/return | `TestRollbackCommitUpdatesStack`, `TestReturnMainUpdatesBranch`, `TestReturnGitMainPullsRepoAndResetsStack`, `TestRollbackBranchCreatesBranchAndDeploys`, `TestRollbackBranchPatchesExistingRef` | `UpdateStack` config, Forgejo branch mode, 422 when the branch fails |
| deploy-full | `TestDeployFullRunsLegacySequence`, `TestDeployFullAliases`, `TestDeployFullRecloneWhenHashesDiffer`, `TestDeployFullForceRebuildIsExplicitlyNotPorted`, `TestDeployFullPollingTimeoutIsInProgress`, `TestDeployFullStatusUnavailableIsNotFaked` | v132 sequence/polling; force_rebuild 501; no fabricated status |
| HTTP smoke | `TestStackHTTPSmoke` | fixed target, extra key 400, unknown project 404, non-HTML 502, cross-host redirect refused |
| Legacy comparison | shadow diff in Phase 1 | only documented differences |
| Crash/restart | `kill -9` during a proxied POST in a lab | no goroutine leak; restart serves `/healthz` |
| Concurrency | 20 parallel `/status` in a lab | no data race (`go test -race`), stable memory |
| Shutdown | SIGTERM during a proxied request | request drains or is cancelled; process exits 0 |

## 5. Risks

1. **34 routes are 501.** The stack lifecycle, deploy-full and rollback/return
   orchestration are implemented; `ensure`, `destroy`, previews, terminals,
   authz, publication, host inspection and telemetry are not. Do not flip the
   unit until the used subset is implemented or the legacy process stays behind a
   router. Evidence per route: `BLOCKED-CONTRACT.md`.
2. **PostgreSQL driver gap.** The adapter is unit-tested with a fake driver but
   not linked into the default build. A cutover must add the driver and test
   against the real database.
3. **Auth strictness.** Clients already send `KOMODO_AGENT_TOKEN`, but any
   unauthenticated caller of `/status` will receive 401. Use `compat` during the
   shadow window and strict at cutover.
4. **Health semantics.** Monitoring that treats `/health` as readiness must
   switch to `/readyz`; `/health` now reports liveness plus a cached auth probe.
5. **Audit growth.** PostgreSQL needs the retention job; the legacy file grew to
   6.9 GB with 814 742 rows and no retention. Define `retention_days` before
   importing history.
6. **Proxy timeouts.** The Go proxy uses the exact legacy per-route timeouts.
   A shorter reverse-proxy timeout in front of 18098 will still cut long
   deployments; keep the upstream timeouts aligned.
7. **Container state is the real source of truth.** `/komodo/project/status`
   reads Komodo and optionally Docker; it does not read local compose files.
   A mismatch with the legacy local fallback must be investigated, not papered
   over.

## 6. Operational checklist

- [ ] `komodo-agent -check-config` prints a secret-free summary and exits 0.
- [ ] `/healthz` 200 within 1s of start.
- [ ] `/readyz` 503 until Komodo auth and state are OK; then 200.
- [ ] `/metrics` scraped; alerts on `cloudif_komodo_agent_ready{component="komodo"} == 0`
      and on `rate(cloudif_komodo_agent_not_implemented_total[5m]) > 0`.
- [ ] log is JSON, no bodies, no secrets; credential redaction verified.
- [ ] SIGTERM drains and exits 0.
- [ ] rollback command rehearsed and timed.
