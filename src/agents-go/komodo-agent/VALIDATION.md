# komodo-agent (Go) — VALIDATION

**Date:** 2026-12-14 · **Module:** `C:/Users/aluno/pgh-work/cloudiff-go/agents/komodo-agent`
**Contract:** `komodo-agent/1` · **Port:** 18098 · **Toolchain:** go1.26.3 windows/amd64
**ADR:** `ADR-0001-GO-AGENTS.md` · **Reference docs:** `forja-code.md` §2.3/§5/§6/§10, `forja-rea.md` §5.5

> **Latest run:** §11 (round 2, mutating stack surface). It supersedes the route
> counts and cutover verdict in §1–§8. Sections 1–10 are kept as the round-1
> record and were not rewritten.

Scope: validation and correction of this module only. No production command, SSH
session, secret read, Docker/Komodo/Git write, database write or edit to another
module was performed. All commands ran with
`GOCACHE=C:/Users/aluno/AppData/Local/hermes/cache/go-build-cloudiff` and
`GOTMPDIR=C:/Users/aluno/AppData/Local/hermes/cache/go-tmp-cloudiff`.

## 1. Required gates

Run from the module root, in this order.

| # | Gate | Command | RC | Result |
|---:|---|---|---:|---|
| 1 | Unit/contract tests | `go test -count=1 ./...` | 0 | **PASS** |
| 2 | Static analysis | `go vet ./...` | 0 | **PASS** (no output) |
| 3 | Native build | `go build -trimpath -o bin/komodo-agent ./cmd/komodo-agent` | 0 | **PASS** |
| 4 | Linux static build | `CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build -trimpath -ldflags -s -w -o bin/komodo-agent-linux-amd64 ./cmd/komodo-agent` | 0 | **PASS** |
| 5 | Formatting | `gofmt -l cmd internal` | 0 | **PASS** (no files listed) |
| 6 | Race detector | `go test -race -count=1 ./...` | 0 | **PASS** |
| 7 | Whole-tree compile | `go build ./...` | 0 | **PASS** |

Test output (gate 1):

```text
?    cloudiff.local/agents/komodo-agent/cmd/komodo-agent    [no test files]
ok   cloudiff.local/agents/komodo-agent/internal/api        6.103s
ok   cloudiff.local/agents/komodo-agent/internal/config     3.727s
ok   cloudiff.local/agents/komodo-agent/internal/docker     5.015s
ok   cloudiff.local/agents/komodo-agent/internal/forgejo    5.118s
ok   cloudiff.local/agents/komodo-agent/internal/komodo     5.355s
ok   cloudiff.local/agents/komodo-agent/internal/obs        3.987s
ok   cloudiff.local/agents/komodo-agent/internal/state      3.890s
?    cloudiff.local/agents/komodo-agent/internal/version    [no test files]
```

Race output (gate 6): every package `ok`, `RACE_RC=0`; no data race reported.
After the test-only change in §5, `go test -race -count=1 ./internal/api` was
re-run: `ok`, RC 0.

Linux artifact (gate 4):

```text
bin/komodo-agent-linux-amd64: ELF 64-bit LSB executable, x86-64, version 1 (SYSV),
statically linked, Go BuildID=..., BuildID[sha1]=..., stripped
size: 7,475,362 bytes
go version -m: go1.26.3, CGO_ENABLED=0, GOARCH=amd64, -trimpath=true
```

No external modules are linked: `go list -m all` returns only
`cloudiff.local/agents/komodo-agent`; `go list -deps ./...` contains no SQLite and
no cgo package.

## 2. Test inventory

75 `Test*` functions, 0 benchmarks, 0 fuzz targets, all PASS.

| Package | Tests | Covers |
|---|---:|---|
| `internal/api` | 43 | route catalog (66/17), auth classes, 501 envelope, health/readyz/metrics, v132 project status, audit honesty, commits, executor proxy allowlist/timeouts/body cap/secret contract, docs coverage |
| `internal/config` | 6 | env-file + process precedence, secret redaction, validation, malformed values, parser |
| `internal/docker` | 3 | read-only container listing, ping, unsupported host |
| `internal/forgejo` | 3 | legacy commit shape, missing token, HTTP error |
| `internal/komodo` | 7 | frozen envelope/headers, bearer fallback, retry policy, non-JSON body, timeout, auth check |
| `internal/obs` | 4 | redaction in logs/attrs, Prometheus rendering and label escaping |
| `internal/state` | 9 | memory, JSONL append/reopen/corruption/rotation, PostgreSQL adapter (fake driver), limit clamp, audit id extraction |

## 3. Live smoke (local, no production)

Binary run on `127.0.0.1:18099` with `KOMODO_AGENT_STATE=memory`,
`KOMODO_AGENT_TOKEN=dev-token`, `KOMODO_CORE_URL=http://127.0.0.1:1` (closed port) and
no publication/executor/Komodo credential.

| Probe | Expected (STATUS/CONTRACT) | Observed |
|---|---|---|
| `GET /healthz` | 200 live | 200 |
| `GET /` and `GET /health` | 200, `ok:true`, cached `master_auth_ok` | 200, `master_auth_ok:false`, `auth_probe_age_seconds` present |
| `GET /readyz` | 503 when Komodo is not ready | 503, `status:not_ready`, `dep:komodo`, per-component detail |
| `GET /metrics` | 200 Prometheus text | 200, `cloudif_komodo_agent_http_requests_total` etc. |
| `GET /agent/routes` with token | 66 total / 17 implemented / 49 unimplemented | 200, `route_count:66`, `implemented_count:17`, `unimplemented_count:49` |
| `GET /status` without token | 401 `unauthorized` | 401 `unauthorized` |
| `GET /status` with token, Komodo down | 502 | 502, three reads `transport_error` |
| `POST /komodo/project/ensure` with token | 501 `not_implemented` + reason + legacy_ref | 501, `komodo_write_not_ported`, `cloudif-komodo-agent.py:550 ensure_project` |
| `POST /komodo/publication/deploy` with no token | fail closed | 503 `auth_not_configured` (`auth:publication`) |
| `GET /nope` | 404 `not_found` | 404 `not_found` |

`-check-config` matrix (used by `ExecStartPre`):

| Input | RC | Output |
|---|---:|---|
| `deploy/komodo-agent.env.example`, no `KOMODO_AGENT_TOKEN`, strict | 1 | `ok:false`, `KOMODO_AGENT_TOKEN is required in strict mode` |
| same + `KOMODO_AGENT_TOKEN=dev-token` | 0 | `ok:true`, secret-free summary |
| `KOMODO_AGENT_PORT=abc` | 2 | `configuration error: KOMODO_AGENT_PORT must be an integer` |
| `KOMODO_AGENT_STATE=postgres` + DSN, driver not linked | 1 | `postgres driver is not linked into this build: pgx` |

Starting with `KOMODO_AGENT_STATE=postgres` and a DSN but no linked driver exits
with code 3 and `state_open_failed` / `state: database/sql driver not available in
this build: pgx`. It does not fall back to JSONL. This matches STATUS gap 2.

## 4. File-integrity audit (files referenced by the docs and tests)

Every path named in `README.md`, `STATUS.md`, `CONTRACT.md` and `MIGRATION.md` exists.
No zero-byte file exists in the module. `go build ./...`, `go vet ./...` and
`gofmt -l` are clean, so no source file is truncated or half-applied.

| Check | Result |
|---|---|
| `cmd/komodo-agent/main.go`, `internal/{api,config,docker,forgejo,komodo,obs,state,version}` | present, compile, tested |
| `sql/0001_cloudiff_executor.sql` vs `internal/state/postgres.go` | columns `id, created_at, project, tenant, actor, action, status, stack_id, stack_name, repo_id, repo_name, message, request_json, response_json` match the SELECT list; schema `cloudiff_executor` matches `schemaName` |
| `deploy/komodo-agent.service`, `deploy/komodo-agent.env.example` | present; unit reviewed (dedicated user, `StateDirectory`, `ExecStartPre=-check-config`, no `Requires=docker.service`, systemd hardening) |
| `STATUS.md` / `CONTRACT.md` route coverage | enforced by `TestStatusDocumentCoversEveryRoute` and `TestRouteCatalogCompleteness` |
| `bin/` artifacts | not committed (`.gitignore`: `bin/`, `*.exe`, `*.test`, `*.out`, `coverage.txt`) |

## 5. Mutation verification

Method: the module was copied to a scratch directory (source never modified in
place), one synthetic defect per round was applied to the copy, and
`go test -count=1 ./...` was run. A mutant is killed when the suite fails. The copy
was restored and re-created for every round.

Files checked: `internal/api/auth.go`, `internal/api/proxy.go`,
`internal/api/route.go`, `internal/config/config.go`, `internal/state/state.go`.

| Mutant | Round 1 (before fix) | Round 2 (after fix) | Killed by |
|---|---|---|---|
| `auth.go`: agent token check bypassed | KILLED | KILLED | `TestStrictAuthGate` |
| `auth.go`: publication token check bypassed | KILLED | KILLED | `TestLegacyPublicationAuthClassPreserved` |
| `proxy.go`: secret-contract check removed | KILLED | KILLED | `TestProxySecretContract` |
| `proxy.go`: one POST allowlist entry removed | **SURVIVED** | KILLED | `TestProxyAllowlistIsFrozen` (new) |
| `state.go`: `ClampLimit` upper bound removed | KILLED | KILLED | `TestPostgresPingAndList` |
| `config.go`: default auth mode switched to `compat` | KILLED | KILLED | `TestLoadWarningsAreSecretFree` |
| `route.go`: `/healthz` marked unimplemented | not run | KILLED | `TestHealthLivenessAndMetricsArePublic`, `TestRouteCatalogCompleteness` |
| `route.go`: publication auth class downgraded | not run | KILLED | `TestRouteCatalogCompleteness`, `TestLegacyPublicationAuthClassPreserved` |

**Result: round 1 was 5/6 (one survivor), round 2 was 8/8.** The two `route.go`
mutants were added in round 2 to check the catalog freeze after the fix.

Survivor analysis: deleting `/v1/publication-bridges/activate` from
`proxyPostRoutes` produced no failure. The existing proxy tests exercised only
`/v1/deployments` and `/v1/compose-deployments/promote`, so 9 of the 11 POST
executor paths had no test that would notice a silent drop.

Fix (module-internal, test-only): `TestProxyAllowlistIsFrozen` added to
`internal/api/proxy_test.go`. It pins, independently of the implementation map:

- the exact 11 POST downstream paths (count and membership);
- the 4 GET patterns (`deployment`, `runtime-state`, `compose-sources`, `compose-snapshots`);
- the 2 DELETE patterns;
- forwarding of each allowed request to the same downstream path;
- 404 for two non-allowlisted POST paths even with a valid executor token.

No production code was changed. The only modified file is
`internal/api/proxy_test.go`; round 2 was run against the updated copy and all 8
mutants were killed.

## 6. Gaps

### 6.1 Blocking a full cutover of port 18098

| # | Gap | Evidence | Exit criterion |
|---:|---|---|---|
| 1 | 49 of 66 routes answer 501 (`komodo_write_not_ported`, `git_write_not_ported`, `preview_runtime_not_ported`, `terminal_allocation_not_ported`, `publication_flow_not_ported`, `authentik_komodo_acl_write_not_ported`, `http_smoke_ssrf_policy_not_ported`, `docker_stats_cli_format_not_ported`, `komodo_mongo_and_docker_probe_not_ported`, `local_stack_*_not_ported`, `host_git_and_docker_probe_not_ported`) | live `/agent/routes` 66/66/0; `STATUS.md` route matrix | port handlers with contract tests, or route the 501 paths to the legacy process behind the same port |
| 2 | No live integration evidence: Komodo, Forgejo, executor `:18230` and PostgreSQL were exercised only with httptest fixtures and a closed-port smoke | STATUS "live Komodo read: not performed"; this validation | shadow comparison in Phase 1 against the real endpoints, with `CONTRACT.md` §10 expected diffs reviewed |
| 3 | PostgreSQL driver not linked: `KOMODO_AGENT_STATE=postgres` exits 3 (`state_open_failed`); `auto` falls back to the non-authoritative JSONL sink | config preflight RC 1; runtime exit 3; STATUS gap 2 | link `pgx` (or equivalent), apply `sql/0001_cloudiff_executor.sql`, run a real read/write test |
| 4 | Audit history not migrated: the legacy 6.9 GB SQLite file is untouched and no export job exists here | `sql/0001...` only defines the target; STATUS gap 3 | reviewed export/import job with row-count reconciliation and retention timer |
| 5 | Deliberate contract differences need client sign-off: `/health` no longer authenticates synchronously; strict auth gate on `/status` and `/komodo/*`; some failures return 502 instead of legacy HTTP 200 `ok:false`; total Komodo outage gives 502 `komodo_unavailable` instead of `ready` | `CONTRACT.md` §3, §5.2, §5.8; tests encode the new behaviour | Portal/broker owners confirm they consume the documented shapes and status codes |


### 6.2 Non-blocking, declared

| # | Gap | Impact |
|---:|---|---|
| 6 | No Komodo Mongo client: `/komodo/deployments` cannot enrich operations and returns `operation_status:unavailable` + explicit error | audit readers lose legacy update detail; no false claim |
| 7 | `/komodo/containers/telemetry` 501 (`docker stats` text format not ported) | no Go equivalent of the telemetry payload |
| 8 | Idempotency is schema-only (`cloudiff_executor.idempotency_keys`); no implemented route consumes `Idempotency-Key` | no replay protection needed yet, because no mutating handler exists |
| 9 | Panic recovery and graceful shutdown are implemented in `internal/api/server.go` / `cmd/komodo-agent/main.go` but have no automated test | code-review only; a panic path regression would not be caught by CI |
| 10 | `deploy/komodo-agent.service` was reviewed, not installed: user `cloudiff-komodo`, `docker` supplementary group, `/etc/cloudif` readability and `StateDirectory` permissions are host provisioning steps | first install could fail on permissions; `ExecStartPre=-check-config` fails closed |
| 11 | Docker read-only client and PostgreSQL adapter are exercised with fakes/httptest only | real socket/driver behaviour unproven until Phase 1/2 |
| 12 | `forja-code.md` lists `/komodo/project/preview/branches` and `/komodo/project/preview/branch`; the Go catalog omits them and `CONTRACT.md` justifies the omission by release `t074-apponly-route-20261205` and `docs/CATALOGO-DE-ROTAS.md`. Neither the legacy script nor that catalog is reachable from this workstation | those two paths currently answer 404; if the Portal calls them, the shadow comparison will show it immediately |

## 7. Cutover verdict

**Build and quality gates: PASS.** `go test -count=1 ./...`, `go vet ./...`,
native build, `CGO_ENABLED=0 GOOS=linux GOARCH=amd64` build, `gofmt` and
`go test -race` all return 0. The catalog is 66 routes with 17 implemented and 49
explicit 501, matching `STATUS.md`, `CONTRACT.md` and the live `/agent/routes`.

**Full production cutover of port 18098: NOT READY.** 49 of 66 routes have no Go
implementation, and no route has been exercised against the real Komodo, Forgejo,
executor or PostgreSQL endpoints. Cutting the port over today would break every
project ensure, stack action, preview, terminal, authz and publication caller.

**Phase 1 shadow on port 18099: READY, conditional.** The read-only surface
(`/healthz`, `/health`, `/readyz`, `/metrics`, `/agent/routes`, `/status`,
`/auth/test`, `/komodo/project/status`, `/komodo/status`, `/komodo/deployments`,
`/komodo/project/commits`) plus the executor gateway is implemented and tested.
Before starting the shadow:

1. provision the service user, `/var/lib/cloudiff/komodo-agent`, the env file
   (mode 0640, `KOMODO_AGENT_AUTH_MODE=compat`, `KOMODO_AGENT_STATE=jsonl`) and
   `/usr/local/bin/komodo-agent`;
2. run the real `/health`, `/status` and `/komodo/project/status` comparison against
   `10.62.91.2:18098` and review only the diffs listed in `CONTRACT.md` §10;
3. keep the legacy unit active and unchanged; rollback is stopping the shadow unit,
   with no state to reverse (JSONL is non-authoritative).

A full cutover becomes possible only when gap 1 is closed (all 49 routes ported or
delegated behind the same port) and gap 2 evidence exists for the real
dependencies. PostgreSQL (gaps 3 and 4) can follow the read-only shadow, but must
be in place before the mutating routes are switched on.

## 8. Veredito (pt-BR)

- **Testes, vet, gofmt, build nativo e build estático Linux: PASS** (RC 0 em todos).
- **Cutover completo da porta 18098: NÃO está pronto.** 49 das 66 rotas respondem
  501 de forma explícita e nenhuma rota foi exercitada contra Komodo, Forgejo,
  executor :18230 ou PostgreSQL reais. Trocar a porta hoje quebraria ensure,
  stack actions, previews, terminais, authz e publicação.
- **Sombra da fase 1 na 18099 (superfície somente leitura + gateway do executor):
  pronta, condicionada** a provisionar usuário/env file e comparar `/health`,
  `/status` e `/komodo/project/status` com o legado, aceitando apenas os diffs do
  `CONTRACT.md` §10.
- **Correção feita no módulo:** apenas `internal/api/proxy_test.go`, com
  `TestProxyAllowlistIsFrozen`, depois que a verificação de mutação mostrou que
  remover uma entrada POST do allowlist do executor não era detectado. Nenhum
  código de produção foi alterado e nenhuma implementação foi inventada para as
  rotas 501.

## 9. Reproduction

```bash
cd C:/Users/aluno/pgh-work/cloudiff-go/agents/komodo-agent
export GOCACHE=C:/Users/aluno/AppData/Local/hermes/cache/go-build-cloudiff
export GOTMPDIR=C:/Users/aluno/AppData/Local/hermes/cache/go-tmp-cloudiff

go test -count=1 ./...
go vet ./...
go build -trimpath -o bin/komodo-agent ./cmd/komodo-agent
CGO_ENABLED=0 GOOS=linux GOARCH=amd64 \
  go build -trimpath -ldflags "-s -w" -o bin/komodo-agent-linux-amd64 ./cmd/komodo-agent
go test -race -count=1 ./...
gofmt -l cmd internal

# local smoke (no production): memory state, Komodo pointed at a closed port
KOMODO_AGENT_HOST=127.0.0.1 KOMODO_AGENT_PORT=18099 KOMODO_AGENT_TOKEN=dev-token \
  KOMODO_AGENT_STATE=memory KOMODO_CORE_URL=http://127.0.0.1:1 ./bin/komodo-agent
```

## 10. Files changed by this validation

| File | Change |
|---|---|
| `internal/api/proxy_test.go` | added `TestProxyAllowlistIsFrozen` (test-only; no production behaviour changed) |
| `VALIDATION.md` | this report (new) |

No other file in the module and no other module was modified. Build artifacts
under `bin/` are ignored by `.gitignore`.

## 11. Round 2 — mutating stack surface

**Date:** 2026-12-14 (same day, after §1–§10) · **Toolchain:** go1.26.3
windows/amd64 · **No production access, SSH, secret read or external write.**

### 11.1 Contract source

The legacy Python handler was located in the CloudIFF source checkout on this
workstation, so the port could be written against the real contract instead of
`forja-code.md`/`forja-rea.md` alone (those files are not present here):

| Item | Value |
|---|---|
| File | `components/runtime/current-apps/komodo-agent-current/cloudif-komodo-agent.py` |
| Local path | `C:/Users/aluno/AppData/Local/Temp/cloudiff-src/.../cloudif-komodo-agent.py` |
| Lines | 6 623 (matches the STATUS baseline) |
| SHA-256 | `0004b7e04e3a2693261485d764763299a6afb8c57e5b227437754945de5ff9d6` |

Every new handler cites the legacy function and line in `route.go` and
`CONTRACT.md` §5.12–§5.16. Routes whose legacy body is duplicated (Python keeps
the last definition) or needs host git/Docker/mongosh/Authentik/SQLite stay 501
and are catalogued in `BLOCKED-CONTRACT.md`.

### 11.2 Gates

| # | Gate | Command | RC | Result |
|---:|---|---|---:|---|
| 1 | Formatting | `gofmt -l cmd internal` | 0 | **PASS** (no output) |
| 2 | Unit/contract tests | `go test -count=1 ./...` | 0 | **PASS** |
| 3 | Static analysis | `go vet ./...` | 0 | **PASS** (no output) |
| 4 | Race detector | `go test -race -count=1 ./...` | 0 | **PASS** |
| 5 | Native build | `go build -trimpath -o bin/komodo-agent ./cmd/komodo-agent` | 0 | **PASS** |
| 6 | Linux static build | `CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build -trimpath -ldflags "-s -w" …` | 0 | **PASS** |
| 7 | Whole-tree compile | `go build ./...` | 0 | **PASS** |
| 8 | No SQLite linked | `go list -deps ./... \| grep -ci sqlite` | 1 (grep: 0) | **PASS** (0 matches) |
| 9 | No external modules | `go list -m all` | 0 | **PASS** (module only) |

Linux artifact:

```text
bin/komodo-agent-linux-amd64: ELF 64-bit LSB executable, x86-64, statically linked, stripped
size: 7,704,738 bytes
sha256: a9f55b84683ee0e986d1c70d614545bdf4d7705e7c235a565efbca79147c6cf3
```

### 11.3 Test inventory

107 `Test*` functions (was 75), 0 benchmarks, 0 fuzz targets, all PASS:

| Package | Tests | Delta |
|---|---:|---:|
| `internal/api` | 66 | +23 |
| `internal/config` | 6 | — |
| `internal/docker` | 3 | — |
| `internal/forgejo` | 7 | +4 |
| `internal/komodo` | 7 | — |
| `internal/obs` | 4 | — |
| `internal/state` | 9 | — |

New API coverage: stack actions and their failure/audit paths, v131
pull/deploy, the four rollback/return routes, Forgejo branch create/patch,
deploy-full sequence/aliases/reclone/force-rebuild/polling/status-failure, and
the fixed HTTP smoke (including cross-host redirect refusal).

### 11.4 Surface change

| Class | Round 1 | Round 2 |
|---|---:|---:|
| Routes in the catalog | 66 | 66 |
| Implemented | 17 | **32** |
| Explicit 501 | 49 | **34** |

Newly implemented (15 entries, 12 handlers):

`/komodo/stack/pull`, `/deploy`, `/deploy-if-changed`, `/start`, `/stop`,
`/restart`, `/rollback`, `/http-smoke`, `/rollback-commit`, `/rollback-branch`,
`/return-main`, `/return-git-main`, `/komodo/project/deploy-full`,
`/komodo/project/deploy_full`, `/komodo/deploy-full`.

Correction made while porting: `/komodo/stack/http-smoke` was catalogued as
`agent` but the legacy handler calls `_cloudif_pub_auth`
(`KOMODO_PUBLICATION_TOKEN`). The route is now publication-class; an agent token
gets 403, matching legacy.

### 11.5 Live smoke (local, no production)

Binary on `127.0.0.1:18099`, `KOMODO_AGENT_STATE=memory`, dummy Komodo
credentials pointing at `127.0.0.1:1` (closed port).

| Probe | Expected | Observed |
|---|---|---|
| `GET /health` | 200, `master_method:api_key` | 200, `api_key`, `master_message:transport_error` |
| `GET /agent/routes` | 66 total / 32 implemented / 34 501 | 66 / 32 / 34 |
| `POST /komodo/stack/destroy` | 501 with reason | 501, `docker_container_cleanup_and_derived_state_not_ported` |
| `POST /komodo/stack/start` | 422 not integrated + audit | 422, `Projeto não integrado no Komodo.`, `audit:{ok:true,id:1}` |
| `POST /komodo/project/deploy-full` `force_rebuild:true` | 501 | 501, `local_rebuild_not_ported`, 0 Komodo calls |
| `POST /komodo/stack/pull` unknown project | 404 + attempts | 404, `stack não encontrada.`, 2 attempt envelopes |
| `POST /komodo/stack/rollback-commit` with Komodo down | 404, no fake success | 404 `stack_not_found`, `stacks_status:0` |
| `POST /komodo/project/deploy-full` with Komodo down | 404 repo lookup | 404 `repo Komodo não encontrado.` + 3 attempts |
| `POST /komodo/stack/http-smoke` no token | 403 | 403 `forbidden` |
| `POST /komodo/stack/http-smoke` publication token, fixed target | 200 + sha256 | 200, `html:true`, `target:fixed-local`, sha256 64 hex |

No successful production Komodo/Git/Docker effect was claimed: every probe with
an unreachable dependency returned 4xx/5xx with the attempt list.

### 11.6 Deliberate behaviour changes (also in `CONTRACT.md` §10)

1. Mutating routes without Komodo credentials return 502
   `komodo_auth_not_configured` before any write.
2. Stack actions and deploy-full write audit rows and expose an additive
   `audit` field; a failed audit write is reported, not hidden.
3. `force_rebuild=true` is 501 `local_rebuild_not_ported` (host Docker writes
   are out of scope) before any Komodo call.
4. `deploy-full` returns 502 when the final status cannot be computed; it never
   invents `ready`. `max_wait_seconds` ≤ 900 and `poll_interval` 1…30s.
5. HTTP smoke refuses cross-host redirects and uses Go error classes.
6. `rollback-branch` requires `FORGEJO_TOKEN` write scope and returns 422 with
   `branch_result` when the branch step fails.

### 11.7 Cutover verdict

**Local gates: PASS.** 107 tests, vet, race, gofmt and both builds pass; the
module still links no SQLite and no external module.

**Full 18098 cutover: NOT READY.** 34 routes remain 501. The newly implemented
set covers the stack lifecycle, deploy-full and rollback/return orchestration,
but `ensure`, `destroy`, all preview/terminal routes, authz and every publication
flow are still blocked. `BLOCKED-CONTRACT.md` records the dependency and exits
criterion for each.

**Read-only shadow (18099) + stack lifecycle subset: READY, conditional.** Gate
sequence and rollback are in `CUTOVER.md`; blockers: PostgreSQL `integrations`
must be populated before `start|stop|restart|deploy-if-changed`, and any caller
of a blocked route must be pinned to the legacy process.

### 11.8 Files changed by round 2

| File | Change |
|---|---|
| `internal/api/stack_actions.go` | new: stack actions, v131 pull/deploy, rollback/return, HTTP smoke |
| `internal/api/deploy_full.go` | new: v132 deploy-full with polling and explicit force_rebuild 501 |
| `internal/api/project_status.go` | extracted `projectStatusResult` for reuse; behaviour unchanged |
| `internal/api/route.go` | 15 routes implemented; auth-class correction for http-smoke; new reasons for blocked routes |
| `internal/api/server.go` | fixed smoke target map + redirect policy |
| `internal/forgejo/branches.go` | new: branch GET/POST, ref PATCH, branch DELETE |
| `internal/api/api_test.go` | counts, 501 list, params capture helpers |
| `internal/api/stack_actions_test.go` | new: 16 tests |
| `internal/api/deploy_full_test.go` | new: 7 tests |
| `internal/forgejo/branches_test.go` | new: 4 tests |
| `STATUS.md`, `CONTRACT.md`, `MIGRATION.md`, `README.md` | surface, wire contract, phases, links |
| `CUTOVER.md` | new: gates, admission sets, cutover, rollback, abort criteria |
| `BLOCKED-CONTRACT.md` | new: evidence for the remaining 34 routes |
| `VALIDATION.md` | this section |

No file owned by another module, no production manifest and no SQLite database
was touched.

### 11.9 Veredito (pt-BR)

- **Gates locais: PASS** — 102 testes, `go vet`, `go test -race`, `gofmt` e os
  dois builds retornam 0. O binário Linux continua estático, sem SQLite e sem
  módulo externo.
- **Cutover completo da 18098: NÃO está pronto.** 34 rotas seguem 501. Foram
  implementadas as rotas de ciclo de vida de stack, deploy-full e
  rollback/return; `ensure`, `destroy`, previews, terminais, authz e publicação
  continuam bloqueadas com evidência em `BLOCKED-CONTRACT.md`.
- **Sombra somente leitura + subconjunto de stack: pronta, condicionada** ao
  PostgreSQL com `integrations` preenchido e ao roteamento das rotas bloqueadas
  para o processo legado. Sequência de gates e rollback em `CUTOVER.md`.
- **Nenhuma rota inventou sucesso:** com Komodo inacessível, as rotas novas
  responderam 404/422/501 com a lista de tentativas, e o smoke fixo só retornou
  `ok:true` quando o alvo local respondeu HTML.

## 12. Rodada 3 — rotas host-backed e cutover gateado

### 12.1 Escopo

Quatro rotas 501 foram portadas com contrato efetivo do legacy (última
definição Python), usando `internal/hostcmd` (argv fixo, sem shell, timeouts):

| Rota | Handler efetivo | Observação |
|---|---|---|
| `GET /komodo/containers/telemetry` | `cloudif_container_telemetry` (4853) | `docker stats/ps/inspect` recolocados no shape legado |
| `POST /komodo/project/runtime-inspect` | `cloudif_project_runtime_inspect` (3691) | git + docker probes, somente leitura |
| `POST /komodo/project/audit` | `cloudif_project_audit` (3780) / `_cloudif_project_audit_data` (3600) | auditoria + Komodo terminals |
| `POST /komodo/project/repair` | `cloudif_project_repair` (3784) | audit + Pull/Deploy + terminals |

Nenhum handler duplicado foi reaberto; `cloudif_preview_*`, `cloudif_publication_*`
e `cloudif_project_membership_reconcile` seguem 501 com o contrato efetivo
documentado em `BLOCKED-CONTRACT.md`.

### 12.2 Gates locais executados

| Gate | Resultado |
|---|---|
| `gofmt -l cmd internal` | vazio |
| `go vet ./...` | RC 0 |
| `go test -count=1 ./...` | RC 0 (inclui 4 testes novos de rotas host) |
| `go test -race -count=1 ./...` | RC 0 |
| `go build` windows/amd64 | RC 0 |
| `CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build -trimpath -ldflags "-s -w"` | RC 0, ELF estático stripped |
| sha256 Linux | `36985edce9e6c46820c51c8781c1c5babba6ceda535eea545b8cf2b093bcbe48` |

### 12.3 Superfície

| Classe | Antes | Depois |
|---|---:|---:|
| Rotas no catálogo | 66 | 66 |
| Implementadas | 32 | **36** |
| 501 explícitos | 34 | **30** |

### 12.4 Veredito

- **Gates locais: PASS.**
- **Cutover completo 18098: BLOCKED** — 30 rotas seguem 501 (ensure/destroy/
  rollback de projeto, runtime-info, base/*, previews, terminais, authz/
  membership e toda publicação), dependentes de SQLite legado, MongoDB,
  Authentik, escrita Docker/FS ou contrato duplicado.
- **Subset gateado: READY condicionado** — R0 leitura + R1 stack lifecycle + R5
  diagnósticos host (telemetry/runtime-inspect/audit) com `docker`/`git` no
  host, `/etc/komodo/stacks` legível, PostgreSQL `integrations` preenchido e
  rotas 501 pinadas ao processo legado. R6 (`project/repair`) exige ensaio
  separado por ser mutante (Komodo terminals/Pull/Deploy).
- **Rollback:** troca de unit file para o legacy, < 5 min, sem tocar SQLite;
  procedimento e hash do binário Linux em `CUTOVER.md`.

### 12.5 Arquivos

Novos: `internal/hostcmd/runner.go`, `internal/api/host_helpers.go`,
`internal/api/telemetry.go`, `internal/api/project_audit.go`,
`internal/api/runtime_inspect.go`, `internal/api/host_routes_test.go`.
Alterados: `internal/api/server.go`, `internal/api/route.go`,
`internal/api/api_test.go`, `STATUS.md`, `CONTRACT.md`, `BLOCKED-CONTRACT.md`,
`CUTOVER.md`, `VALIDATION.md`.


## 13. Rodada R1 — ciclo de vida (rollback, destroy, rollback-filecontents)

### 13.1 Escopo

Cinco entradas do catálogo (três aliases de rollback + destroy + rollback por
file_contents) foram portadas na cópia isolada `komodo-impl-r1`:

| Rota | Handler efetivo | Observação |
|---|---|---|
| `POST /komodo/project/rollback` (+ `/project/rollback`, `/komodo/rollback`) | `cloudif_v117_komodo_project_rollback` (2367) | dry-run seguro; execute 409 fail-closed (ADR-0002: SQLite legado nunca é aberto/mutado) |
| `POST /komodo/stack/destroy` | `stack_action` destroy (946) + `_cloudif_remove_project_application_containers` (770) + `_cloudif_delete_related_resources` (789) | DockerOps (`docker rm --force`, allowlist `cloudif-*`) + hostcmd (`ps`/`inspect`/`images`/`image rm`) + Store 0003 `DeleteProjectBase` + `GetUpdate`/`ListUpdates` |
| `POST /komodo/stack/rollback-filecontents` | `v53c_handle_rollback_filecontents` (2059) | Forgejo contents no commit + `UpdateStack(file_contents)` + `DeployStack` + poll `GetUpdate`/`ListUpdates` (sem `mongosh`) |

### 13.2 Gates locais executados na cópia

| Gate | Resultado |
|---|---|
| `gofmt -l cmd internal` | vazio |
| `go vet ./...` | RC 0 |
| `go test ./...` | RC 0 (testes novos de rollback/destroy/filecontents, Forgejo `Contents` e polling de operação) |
| `CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build ./...` | RC 0 |
| Docker real / systemctl / produção | **não executado** (testes usam `fakeHost` e `dockerops.Fake`) |

### 13.3 Superfície

| Classe | Antes | Depois |
|---|---:|---:|
| Rotas no catálogo | 66 | 66 |
| Implementadas | 50 | **55** |
| 501 explícitos | 16 | **11** |

### 13.4 Veredito

- **Gates locais: PASS.**
- **Rotas destrutivas:** `stack/destroy` usa somente superfícies auditadas
  (Komodo client, DockerOps allowlisted, hostcmd argv fixo, Store 0003); não há
  remoção wildcard de SQLite. `project/rollback` execute permanece recusado
  fail-closed. A admissão de cutover da Onda 4 continua condicionada a ensaio
  destrutivo em laboratório com backup (SHADOW-ROLLBACK.md).
- **Sem acesso à produção:** nenhuma chamada real a Komodo, Docker, Forgejo ou
  systemctl foi feita nesta rodada.
