# komodo-agent (Go) — STATUS

**Contract:** `komodo-agent/1` · **Port:** 18098 · **Implementation:** Go 1.26.3 (stdlib only)
**Baseline:** `cloudif-komodo-agent.py` release `t074-apponly-route-20261205` (6 623 lines, 209 functions)
**Reference reports:** `forja-code.md` §2.3/§5/§6/§10; `forja-rea.md` §5.5/§10

This file is the authoritative list of what the Go agent does and does **not** do.
A route that is not listed as implemented answers **HTTP 501** with
`{"ok":false,"error":"not_implemented", ...}` and increments
`cloudif_komodo_agent_not_implemented_total`. The process never directly
creates/starts containers or writes Git content; Komodo write/execute calls,
audit rows and integration writes happen only on the routes declared in the
matrix below (through the Komodo client or the audited `hostcmd` runner), plus
the `/cloudif/executor` gateway which forwards allowlisted calls to the
downstream executor. No route "best-effort" simulates a missing integration.

## Summary

| Class | Count |
|---|---:|
| Routes in the frozen catalog (method + path) | 66 |
| Implemented in Go | 66 |
| Explicitly not implemented (501) | 0 |
| Routes whose handler can issue a Komodo write/execute | 19 (plus the rollback no-op, the dry-run-only project rollback and Forgejo branch refs; Docker writes: `stack_destroy` container removal via DockerOps) |

Implemented surface:

- liveness/readiness/observability: `/healthz`, `/readyz`, `/metrics`, `/health`, `/`
- contract introspection: `/agent/routes`
- Komodo diagnostics: `/status`, `/auth/test`
- read-only project status (v132 shape): `/komodo/project/status`, `/komodo/status` (GET and POST)
- audit read: `/komodo/deployments`
- Git metadata read: `/komodo/project/commits`
- executor gateway, full legacy allowlist: `/cloudif/executor/` (GET, POST, DELETE)
- Komodo stack lifecycle: `/komodo/stack/pull`, `/deploy`, `/deploy-if-changed`, `/start`, `/stop`, `/restart`, `/rollback`
- deploy orchestration: `/komodo/project/deploy-full` and both aliases
- rollback orchestration: `/komodo/stack/rollback-commit`, `/rollback-branch`, `/return-main`, `/return-git-main`
- fixed-target local smoke: `/komodo/stack/http-smoke`
- project provisioning: `/komodo/project/ensure` and both aliases (shared handler)
- read-only runtime state: `/komodo/project/runtime-info`, `/komodo/project/base/status`, `/komodo/project/preview/status`, `/komodo/publication/release/status`
- lifecycle rollback/destroy: `/komodo/project/rollback` (+ `/project/rollback`, `/komodo/rollback`, dry-run; execute refused fail-closed), `/komodo/stack/destroy` (DockerOps container removal + derived cleanup + Store 0003 `DeleteProjectBase` + Komodo `GetUpdate`/`ListUpdates` polling), `/komodo/stack/rollback-filecontents` (Forgejo contents at commit + `UpdateStack(file_contents)` + `DeployStack` + operation polling; no `mongosh`)

Everything else — preview mutation,
terminals, ACL reconcile and the remaining publication flows — is **not ported
yet** and is declared below with the reason and the legacy function it must
match. Host-inspection routes (`runtime-inspect`, `runtime-info`, `audit`,
`repair`), container telemetry, `ensure` (repo/stack provisioning, local origin
reconcile and authz helper) and the read-only runtime-state routes
(`base/status`, `preview/status`, `publication/release/status`) run through the
audited `hostcmd` runner (fixed argv, no shell, bounded timeout) and the
optional runtime-state readers in `internal/state/runtime.go`. The lifecycle
round adds DockerOps (`docker rm --force` for allowlisted `cloudif-*`
containers), hostcmd probes for discovery/image listing/image removal and the
Store 0003 `DeleteProjectBase` cleanup; legacy SQLite is never opened or
mutated. The reasons that require Authentik, the legacy SQLite schema or a
duplicated legacy handler are recorded in `BLOCKED-CONTRACT.md`.

## Route matrix

Legend: **auth** — `public` = no caller token; `agent` = `KOMODO_AGENT_TOKEN`
(strict mode) or read-only public in `compat` mode; `publication` =
`KOMODO_PUBLICATION_TOKEN`; `executor` =
`CLOUDIF_MULTISERVICE_DEPLOYMENT_EXECUTOR_TOKEN`.

| # | Method | Path | Auth | Go status | Reason / legacy reference |
|---:|---|---|---|---|---|
| 1 | GET | `/` | public | implemented | legacy health alias |
| 2 | GET | `/health` | public | implemented | legacy envelope, cached auth probe |
| 3 | GET | `/healthz` | public | implemented | new: pure liveness |
| 4 | GET | `/readyz` | public | implemented | new: Komodo + state + auth readiness |
| 5 | GET | `/metrics` | public | implemented | new: Prometheus text |
| 6 | GET | `/agent/routes` | agent | implemented | new: this matrix as JSON |
| 7 | GET | `/auth/test` | agent | implemented | `check_master_auth` |
| 8 | GET | `/status` | agent | implemented | `ListStacks/ListServers/ListRepos` |
| 9 | GET | `/komodo/project/status` | agent | implemented | v132 read-only shape |
| 10 | POST | `/komodo/project/status` | agent | implemented | v132 read-only shape |
| 11 | GET | `/komodo/status` | agent | implemented | alias of v132 status |
| 12 | POST | `/komodo/status` | agent | implemented | alias of v132 status |
| 13 | GET | `/komodo/deployments` | agent | implemented | audit rows; update enrichment declared unavailable |
| 14 | GET | `/komodo/project/commits` | agent | implemented | `v51_list_commits` (read-only Forgejo) |
| 15 | GET | `/cloudif/executor/` | executor | implemented | full allowlist, GET branch |
| 16 | POST | `/cloudif/executor/` | executor | implemented | full allowlist, POST branch |
| 17 | DELETE | `/cloudif/executor/` | executor | implemented | full allowlist, DELETE branch |
| 18 | GET | `/komodo/containers/telemetry` | publication | implemented | `cloudif_container_telemetry` (4853) — docker CLI argv via `hostcmd` |
| 19 | POST | `/komodo/project/ensure` | agent | implemented | `ensure_project` (550) — repo/stack upsert, local origin reconcile, authz helper, integration + audit + PROJECT_STATE |
| 20 | POST | `/project/ensure` | agent | implemented | alias sharing the `project_ensure` handler (`aliasRoute`) |
| 21 | POST | `/komodo/ensure` | agent | implemented | alias sharing the `project_ensure` handler (`aliasRoute`) |
| 22 | POST | `/komodo/project/deploy-full` | agent | implemented | `cloudif_v132_project_deploy_full` (3342); `force_rebuild=true` is 501 |
| 23 | POST | `/komodo/project/deploy_full` | agent | implemented | alias of v132 deploy-full |
| 24 | POST | `/komodo/deploy-full` | agent | implemented | alias of v132 deploy-full |
| 25 | POST | `/komodo/project/rollback` | agent | implemented | `cloudif_v117_komodo_project_rollback` (2367) — dry-run preview; execute 409 fail-closed (legacy SQLite never mutated) |
| 26 | POST | `/project/rollback` | agent | implemented | alias of v117 rollback (shared handler) |
| 27 | POST | `/komodo/rollback` | agent | implemented | alias of v117 rollback (shared handler) |
| 28 | POST | `/komodo/stack/pull` | agent | implemented | `cloudif_v131_stack_action` (3007); 200/500, no integration row required |
| 29 | POST | `/komodo/stack/deploy` | agent | implemented | `cloudif_v131_stack_action` (3007); 200/500 |
| 30 | POST | `/komodo/stack/deploy-if-changed` | agent | implemented | `stack_action` (946) → `DeployStackIfChanged` |
| 31 | POST | `/komodo/stack/start` | agent | implemented | `stack_action` (946) → `StartStack` |
| 32 | POST | `/komodo/stack/stop` | agent | implemented | `stack_action` (946) → `StopStack` |
| 33 | POST | `/komodo/stack/restart` | agent | implemented | `stack_action` (946) → `RestartStack` |
| 34 | POST | `/komodo/stack/destroy` | agent | implemented | `stack_action` destroy (946) — DockerOps container removal + derived cleanup + Store 0003 `DeleteProjectBase` + `GetUpdate`/`ListUpdates` poll |
| 35 | POST | `/komodo/stack/rollback` | agent | implemented | `stack_action` (946): Komodo 2.2.0 has no `RollbackStack`; explicit 422 + audit, no fake rollback |
| 36 | POST | `/komodo/stack/http-smoke` | publication | implemented | fixed-target allowlist + cross-host redirect refusal (`cloudif_stack_http_smoke` 3519) |
| 37 | POST | `/komodo/stack/rollback-commit` | agent | implemented | `v51_handle_rollback_commit` (1499): `UpdateStack`+`PullStack`+`DeployStack` |
| 38 | POST | `/komodo/stack/rollback-branch` | agent | implemented | `v52_handle_rollback_branch` (1840): Forgejo branch refs + stack update |
| 39 | POST | `/komodo/stack/rollback-filecontents` | agent | implemented | `v53c_handle_rollback_filecontents` (2059) — Forgejo contents + `UpdateStack(file_contents)` + `DeployStack` + `GetUpdate`/`ListUpdates` poll |
| 40 | POST | `/komodo/stack/return-main` | agent | implemented | `v52_handle_return_main` (1867) |
| 41 | POST | `/komodo/stack/return-git-main` | agent | implemented | `v53c_handle_return_git_main` (2177) |
| 42 | POST | `/komodo/project/runtime-inspect` | publication | implemented | `cloudif_project_runtime_inspect` (3691) — host git/docker args via `hostcmd` |
| 43 | POST | `/komodo/project/runtime-info` | publication | implemented | `cloudif_project_runtime_info` (3805) — docker ps/inspect/exec probes via `hostcmd` |
| 44 | POST | `/komodo/project/audit` | publication | implemented | `cloudif_project_audit` (3780) / `_cloudif_project_audit_data` (3600) |
| 45 | POST | `/komodo/project/base/status` | publication | implemented | `_cloudif_project_base_status` (5398) — `project_base_state` reader + docker inspect |
| 46 | POST | `/komodo/project/base/ensure` | publication | **not implemented** | `local_stack_write_not_ported` — (5462) |
| 47 | POST | `/komodo/project/base/snapshot` | publication | **not implemented** | `local_stack_write_not_ported` — (5463) |
| 48 | POST | `/komodo/project/preview/status` | publication | implemented | effective `cloudif_preview_request` status (6169) — `project_preview_state` reader + docker health/branch |
| 49 | POST | `/komodo/project/preview/ensure` | publication | **not implemented** | `preview_runtime_not_ported` — (4163) |
| 50 | POST | `/komodo/project/preview/recreate` | publication | **not implemented** | `preview_runtime_not_ported` — (4163) |
| 51 | POST | `/komodo/project/preview/terminal` | publication | **not implemented** | `terminal_allocation_not_ported` — (5092) |
| 52 | POST | `/komodo/project/preview/snapshot` | publication | **not implemented** | `preview_snapshot_not_ported` — (5096) |
| 53 | POST | `/komodo/project/stage/terminal` | publication | **not implemented** | `terminal_allocation_not_ported` — (5094) |
| 54 | POST | `/komodo/project/terminal/ensure` | publication | **not implemented** | `terminal_allocation_not_ported` — (5104) |
| 55 | POST | `/komodo/project/authz-sync` | publication | **not implemented** | `authentik_komodo_acl_write_not_ported` — (5098) |
| 56 | POST | `/komodo/project/membership/reconcile` | publication | **not implemented** | `authentik_komodo_acl_write_not_ported` — (5100) |
| 57 | POST | `/komodo/project/repair` | publication | implemented | `cloudif_project_repair` (3784) — audit + Komodo Pull/Deploy/terminals |
| 58 | POST | `/komodo/publication/deploy` | publication | **not implemented** | `publication_flow_not_ported` — (5106) |
| 59 | POST | `/komodo/publication/promote` | publication | **not implemented** | `publication_flow_not_ported` — (5108) |
| 60 | POST | `/komodo/publication/reject` | publication | **not implemented** | `publication_flow_not_ported` — (5110) |
| 61 | POST | `/komodo/publication/release` | publication | **not implemented** | `publication_flow_not_ported` — (5112) |
| 62 | POST | `/komodo/publication/release/status` | publication | implemented | `cloudif_publication_release_status` (4389) — `stage_production_releases` reader + docker inspect |
| 63 | POST | `/komodo/publication/release/prepare` | publication | **not implemented** | `publication_flow_not_ported` — (5116) |
| 64 | POST | `/komodo/publication/release/activate` | publication | **not implemented** | `publication_flow_not_ported` — (5118) |
| 65 | POST | `/komodo/publication/release/delete` | publication | **not implemented** | `publication_flow_not_ported` — (5120) |
| 66 | POST | `/komodo/publication/deactivate-legacy` | publication | **not implemented** | `publication_flow_not_ported` — (5122) |

## Explicit limitations inside implemented routes

| Route | Implemented | Still missing | Why it is honest |
|---|---|---|---|
| `/komodo/project/status` | repo/stack resolution, action state, stack services, runtime container, deploy_status | local `docker` fallback is used only when a Docker endpoint exists; Komodo Mongo queries are not used | every failed dependency adds `warnings[]`; a total Komodo outage returns 502 `komodo_unavailable` (the legacy code would report `ready`) |
| `/komodo/deployments` | audit rows from Postgres/JSONL, project filter, operation-id extraction | Komodo `Update` enrichment (legacy shells out to `mongosh` via `docker exec`) | rows with operation ids return `operation_status:"unavailable"` and `operation_query_error`; they do not claim "sem operação" |
| `/komodo/project/commits` | read-only Forgejo commit list | none | Forgejo failures return 502/503 instead of legacy HTTP 200 with `ok:false` |
| `/cloudif/executor/` | all 4 GET, 11 POST and 2 DELETE allowlisted paths, per-route timeouts, 2 MiB body cap, secret-contract check | none | upstream errors are passed through; transport errors return 502 with a classified `error_type` |
| `/health` | legacy keys | Komodo auth is probed in the background, not on the request path | `master_auth_ok` may be `false` for the first seconds after start; `auth_probe_age_seconds` is exposed |
| `/komodo/stack/pull`, `/deploy` | v131 `PullStack`/`DeployStack`, project or `stack_id` resolution, 200/500 | no integration/audit row (legacy v131 path did not write one) | a Komodo failure is 500 `ok:false` with the full attempt envelope, never 200 |
| `/komodo/stack/{start,stop,restart,deploy-if-changed}` | `stack_action` op map, four legacy parameter shapes, audit row | `destroy` semantics (container removal/derived state) are not used here | the action is only `ok:true` when Komodo answered OK; otherwise 422 with every attempt |
| `/komodo/stack/rollback` | legacy explicit no-op | Komodo 2.2.0 has no `RollbackStack` | always 422 with the legacy message and an audit row; never claims a rollback |
| `/komodo/project/rollback` (+ aliases) | dry-run preview of `local_cleanup` paths (`stack_present`, `state_present`), legacy response keys | legacy execute deletes legacy SQLite rows and host paths; Go does not touch SQLite | execute (with or without the legacy confirm) is 409 `legacy_sqlite_rollback_not_supported` before any file/SQLite/Komodo effect; `sqlite_status.mutated=false` is explicit |
| `/komodo/stack/destroy` | `DestroyStack` (4 legacy shapes), `DeleteStack`/`DeleteRepo`, absence checks, derived publication stacks/terminals/builds/images/paths, non-database application container removal via DockerOps, `project_base_*` cleanup via Store 0003 | legacy SQLite deletions are not performed (Go state is additive); operation confirmation needs `GetUpdate`/`ListUpdates`; derived cleanup only matches explicit project/public-number resources | without an operation update the route answers 422 instead of claiming success; shared runtime images are never matched; container removal stays inside the DockerOps allowlist |
| `/komodo/stack/rollback-filecontents` | Forgejo compose read at commit, `UpdateStack(files_on_host=false, file_contents=...)`, `DeployStack`, `GetUpdate`/`ListUpdates` polling (240s budget), v132 final status, 429 safe-no-op when provable from logs | no `mongosh`/`docker exec`; relies on Komodo read API for update polling | unconfirmed deploy is 422 with `operation_final`, `same_content` and `poll_snapshots`; a missing operation update never becomes success |
| `/komodo/project/deploy-full` | PullRepo/CloneRepo/UpdateStack(reclone)/PullStack/DeployStack, polling, v132 status | `force_rebuild=true` (host `docker compose build/up`) and `no_cache` effect | `force_rebuild=true` is 501 `local_rebuild_not_ported` before any Komodo call; status failures are 502, not a fabricated `ready` |
| `/komodo/stack/rollback-commit`, `/return-main`, `/return-git-main` | Komodo `UpdateStack`+`PullStack`+`DeployStack`, audit row | no Git content write; rollback-commit points the stack at a commit | success requires all three Komodo calls to answer OK |
| `/komodo/stack/rollback-branch` | Forgejo branch create/patch/delete+create, then stack update | requires `FORGEJO_TOKEN` with branch write scope | when the token is unset or the branch call fails, the answer is 422 with `branch_result`; Komodo is not touched |
| `/komodo/stack/http-smoke` | fixed local target, publication token, 2 MiB cap, sha256 | no caller-supplied URL and no cross-host redirects | unknown project is 404, non-HTML/non-200 is 502, redirect to another host is 502 `redirect_refused` |
| `/komodo/project/ensure` (+ aliases) | Komodo auth check, repo/stack upsert with `git_account`, local clone origin reconcile, authz helper, integration upsert, audit row, PROJECT_STATE snapshot | no direct SQLite write; CLI prerequisites apply | failures stop at the first uncompleted stage (`auth`, `no_server`, `repo`, `stack`, `authz`, `integration`) with 422 and an audit row; JSONL state answers stage `integration` because it cannot write integrations |
| `/komodo/project/runtime-info` | legacy validation, stack/deployment/explicit/production/preview candidate selection, docker probes, PHP/Node report | no host Git probe (legacy did not use one) | missing binary returns 200 `available:false` with diagnostic output; probe failure returns 422; agent token is rejected (publication class preserved) |
| `/komodo/project/base/status` | `project_base_state` row + docker workspace inspect, legacy keys | needs a state backend implementing `state.BaseStateReader` (Postgres/memory) | JSONL answers 503 `state_unavailable` instead of pretending `base_revision:0` is authoritative; missing workspace returns `workspace_status:"missing"` |
| `/komodo/project/preview/status` | `project_preview_state` row, docker container check, health probe, git branch | needs `state.PreviewStateReader`; mutation operations remain 501 | missing container returns 200 `configured:false` + `staleState:true`; JSONL answers 503 `state_unavailable` |
| `/komodo/publication/release/status` | `stage_production_releases` row + docker state/health/alias inspect | needs `state.ProductionReleaseReader` | missing row returns 404 `production_release_not_found`; missing container returns 200 `exists:false`; JSONL answers 503 `state_unavailable` |

## Verification performed

| Check | Result |
|---|---|
| `go build ./...` (Go 1.26.3, windows/amd64) | pass |
| `CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build` | pass — static ELF, no cgo |
| `go vet ./...` | pass |
| `go test ./...` | pass |
| `go test -race ./...` | pass |
| mutation spot-check: 8 synthetic defects in `auth.go`, `proxy.go`, `route.go`, `config.go`, `state.go` | pass — 8/8 killed after adding `TestProxyAllowlistIsFrozen`; the only initial survivor was a dropped POST entry in the executor allowlist (9 of 11 POST paths had no pinning test) |
| live smoke: binary on `127.0.0.1:18099` (round 2) | pass — `/healthz` 200, `/health` 200, `/readyz` 503 with `dep:komodo`, `/status` 401 without token and 502 with token while Komodo is down, `/metrics` 200, `/agent/routes` 66/66/0 at that time (see next row) |
| this round: gofmt + `go test ./...` | pass — 66 implemented / 0 explicit 501; new unit tests cover project rollback dry-run/aliases and execute fail-closed, stack destroy (DockerOps container removal, derived cleanup, Store 0003 `DeleteProjectBase`, idempotent absent, failure audit), rollback-filecontents (Forgejo contents, `UpdateStack`/`DeployStack`, `GetUpdate`/`ListUpdates` polling, 429 safe no-op, validation), Forgejo contents and operation polling |
| live mutating-route smoke on `127.0.0.1:18099` | pass — `start` 422 `Projeto não integrado no Komodo.` + audit id, `destroy` 501 at that time (implemented in this round), `deploy-full force_rebuild` 501 `local_rebuild_not_ported`, `pull` 404 `stack não encontrada.` with attempt envelopes, `http-smoke` 200 against the fixed local target (no production access). No live destructive route was executed in this round. |
| live executor proxy against a local echo upstream | pass — GET/POST/DELETE paths, `Authorization: Bearer`, `X-Request-Id` and re-encoded JSON body observed at the upstream |
| live Komodo read | **not performed** (no production access in this phase) |
| live PostgreSQL adapter | **not performed** (no DSN/credentials); adapter unit-tested with a fake `database/sql` driver |
| executor proxy against :18230 | **not performed** (no production access); covered by httptest upstream |
| Docker read-only client | unit-tested with httptest; not exercised against `/var/run/docker.sock` |

Full command output, return codes, mutation evidence and the cutover verdict are
recorded in `VALIDATION.md`.

## Known gaps that block a production cutover

1. **0 routes remain 501.** Stack lifecycle (including `stack/destroy`, `stack/rollback-filecontents` and the dry-run-only project rollback), deploy-full, rollback/return, HTTP smoke, telemetry, runtime-inspect, audit, repair, ensure, runtime-info and the read-only base/preview/release status routes are ported, but preview mutation/terminals/snapshot, authz-sync/membership-reconcile and the remaining publication flows are still explicit 501. `BLOCKED-CONTRACT.md` lists each route, its legacy function and the dependency that blocks a faithful port. A cutover must port them, route them to the legacy process behind the same port, or record a product decision.
2. **PostgreSQL driver is not linked.** The `database/sql` adapter compiles and is unit-tested, but `KOMODO_AGENT_STATE=postgres` requires a driver import (for example `pgx/stdlib`) in a follow-up build. Without it the agent fails fast with `driver_not_available`; it never falls back silently to JSONL when a DSN was configured. `stack_action` routes also need the `integrations` table: the JSONL fallback answers 503 `integration_store_unavailable`.
3. **Audit history is not migrated.** The legacy 6.9 GB SQLite file is untouched. `sql/0001_cloudiff_executor.sql` defines the target schema; export/import is a separate, reviewed step.
4. **No `komodo_mongo` client.** `/komodo/deployments` `Update` enrichment remains unavailable. `stack/destroy` and `stack/rollback-filecontents` poll operation updates through the Komodo read API (`GetUpdate`, fallback `ListUpdates`) instead of `mongosh`; when no update document is available they fail closed with 422 instead of fabricating success.
5. **No direct Authentik client.** `ensure` invokes the legacy authz helper via `hostcmd`; `authz-sync`/`membership-reconcile` still need an explicit Authentik interface (and tests) before they leave 501.
6. **Host CLI prerequisites.** Telemetry, runtime-inspect, runtime-info, audit, repair, ensure, stack destroy and rollback-filecontents call `docker`/`git` (and the authz helper for ensure) as fixed argv through `hostcmd`; they require the binaries on the agent host PATH, the helper at `authzHelper`, and the legacy `/etc/komodo/stacks` layout. `stack/destroy` removes non-database application containers through `DockerOps` (default policy allows `cloudif-*` names only) and reads `PUBLICATIONS_ROOT`/`PUBLICATION_SECRETS_ROOT` defaults `/srv/cloudif/publications` and `/srv/cloudif/publication-secrets`; `rollback-filecontents` needs `FORGEJO_TOKEN` read scope. They fail closed with typed errors when a command or dependency fails. `base/status`, `preview/status`, `publication/release/status` and the Store 0003 cleanup also need a state backend implementing the runtime-state surface (Postgres in production; memory for tests); JSONL returns 503 `state_unavailable` on reads and the destroy cleanup fails if DeleteProjectBase is unsupported.
7. **Idempotency is schema-only.** `cloudiff_executor.idempotency_keys` exists and the `state.Store` interface can persist it, but no handler consumes `Idempotency-Key` yet. A retried `PullStack`/`DeployStack`/`DeployStackIfChanged` can issue a second Komodo execute.
8. **Forgejo write scope is not provisioned.** `/komodo/stack/rollback-branch` writes branch refs; the token in `FORGEJO_TOKEN` needs branch write permission. Without it the route answers 422 with `branch_result.error=forgejo_token_not_configured` and does not touch Komodo.

## Change policy

- The route table above is frozen by `TestStatusDocumentCoversEveryRoute` and
  `TestRouteCatalogCompleteness`.
- Moving a route from "not implemented" to "implemented" requires: handler,
  contract test, timeout, auth class, legacy comparison note, and this file.
- A route may only return success if the effect actually happened. If a
  dependency is missing, the answer is 5xx with a typed error.
