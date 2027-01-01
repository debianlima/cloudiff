# komodo-agent — CONTRACT (v1)

Status: **frozen for the routes implemented in Go**; unimplemented routes are
listed with an explicit 501. This document is the wire reference for clients and
for the contract tests in `internal/api`.

Source of truth for the legacy behaviour: `cloudif-komodo-agent.py` (release
`t074-apponly-route-20261205`) plus `forja-code.md` §2.3/§5/§10 and
`forja-rea.md` §5.5.

## 1. Process

| Item | Go agent |
|---|---|
| Binary | static, `CGO_ENABLED=0`, standard library only |
| Default bind | `127.0.0.1:18098` (legacy default was `10.62.91.2`; set `KOMODO_AGENT_HOST` explicitly in production) |
| TLS | none (plain HTTP on the private bind, like legacy) |
| Shutdown | SIGTERM/SIGINT → stop accepting, drain up to `KOMODO_AGENT_SHUTDOWN_TIMEOUT` (default 30s), close store |
| Panic | recovered, logged with route and stack, 500 `internal_error` if nothing was written |

## 2. Envelope

Every JSON response:

```http
Content-Type: application/json; charset=utf-8
Cache-Control: no-store
X-Content-Type-Options: nosniff
X-Request-Id: <caller id or 16 hex chars>
```

Body is pretty-printed with two spaces and UTF-8 (same visual shape as Python
`json.dumps(indent=2)`), no trailing newline. HTML escaping is disabled.

Success envelopes keep the legacy keys: `ok`, plus route-specific fields.
Errors keep the legacy **string** style:

```json
{"ok": false, "error": "not_found", "path": "/nope"}
```

`error` is always a stable string code, never a raw exception. Extra diagnostic
fields are additive (`reason`, `detail`, `class`, `warnings`, `status_doc`).

## 3. Authentication

Tokens are compared in constant time over SHA-256 digests (length-independent).

| Class | Header(s) | Env | Rejection |
|---|---|---|---|
| public | none | — | — |
| agent | `X-CloudIF-Token`, `X-CloudIF-Agent-Token`, `Authorization: Bearer` | `KOMODO_AGENT_TOKEN` | 401 `unauthorized` + `WWW-Authenticate`; 503 `auth_not_configured` when unset in strict mode |
| publication | `X-CloudIF-Token`, `Authorization: Bearer` | `KOMODO_PUBLICATION_TOKEN` | 403 `forbidden`; 503 `auth_not_configured` when unset |
| executor | `X-CloudIF-Executor-Token`, `Authorization: Bearer` | `CLOUDIF_MULTISERVICE_DEPLOYMENT_EXECUTOR_TOKEN` | 403 `forbidden`; 503 `auth_not_configured` when unset |

`KOMODO_AGENT_AUTH_MODE`:

- `strict` (default): every agent-class route requires the token.
- `compat`: **read-only** agent-class routes are public on the private bind;
  mutating routes still require the token and fail closed if it is unset. This
  exists only to shorten the cutover window and logs a warning.

The legacy agent had no gate on `/status`, `/auth/test` or most `/komodo/*`
routes. Strict mode is a deliberate, documented hardening; clients already send
`KOMODO_AGENT_TOKEN` (they send both `X-CloudIF-Token` and `Authorization`).

**Publication-class routes (legacy `_cloudif_pub_auth`):** `/komodo/containers/telemetry`,
`/komodo/stack/http-smoke`, `/komodo/project/{runtime-inspect,runtime-info,audit,repair}`,
`/komodo/project/base/*`, `/komodo/project/preview/*`, `/komodo/project/stage/terminal`,
`/komodo/project/terminal/ensure`, `/komodo/project/authz-sync`,
`/komodo/project/membership/reconcile` and all `/komodo/publication/*` routes.
They require `KOMODO_PUBLICATION_TOKEN`, not the agent token; this preserves the
legacy 403/200 behaviour for the Portal and brokers.

## 4. Surface index (all 66 method+path entries)

`F` = fully implemented · `P` = partial, declared in §7 · `501` = explicit
`not_implemented` (reason and legacy reference in `STATUS.md`).

```text
GET    /                                      F   health alias
GET    /health                                F   legacy health envelope
GET    /healthz                               F   liveness
GET    /readyz                                F   readiness
GET    /metrics                               F   Prometheus
GET    /agent/routes                          F   catalog introspection
GET    /auth/test                             F   Komodo credential probe
GET    /status                                F   Komodo resource summary

GET    /komodo/project/status                 F   v132 read-only status
POST   /komodo/project/status                 F   v132 read-only status
GET    /komodo/status                         F   alias of v132 status
POST   /komodo/status                         F   alias of v132 status
GET    /komodo/deployments                    P   audit list (no Mongo enrichment)
GET    /komodo/project/commits                F   Forgejo commits

GET    /cloudif/executor/                     F   executor gateway (GET branch)
POST   /cloudif/executor/                     F   executor gateway (POST branch)
DELETE /cloudif/executor/                     F   executor gateway (DELETE branch)

GET    /komodo/containers/telemetry            F   docker CLI argv via hostcmd (read-only)
POST   /komodo/project/ensure                 F   ensure_project: repo/stack upsert + origin reconcile + authz helper
POST   /project/ensure                        F   alias sharing the ensure handler
POST   /komodo/ensure                         F   alias sharing the ensure handler
POST   /komodo/project/deploy-full            P   full v132 orchestration; force_rebuild=501
POST   /komodo/project/deploy_full            P   alias of deploy-full
POST   /komodo/deploy-full                    P   alias of deploy-full
POST   /komodo/project/rollback                F   v117 dry-run; execute 409 fail-closed (no SQLite)
POST   /project/rollback                       F   alias of project rollback
POST   /komodo/rollback                        F   alias of project rollback

POST   /komodo/stack/pull                     F   v131 PullStack
POST   /komodo/stack/deploy                   F   v131 DeployStack
POST   /komodo/stack/deploy-if-changed        F   DeployStackIfChanged
POST   /komodo/stack/start                    F   StartStack
POST   /komodo/stack/stop                     F   StopStack
POST   /komodo/stack/restart                  F   RestartStack
POST   /komodo/stack/destroy                  F   DockerOps container removal + derived cleanup + Store 0003
POST   /komodo/stack/rollback                 F   legacy explicit 422 (no Komodo API)
POST   /komodo/stack/http-smoke               F   fixed local target + SSRF policy
POST   /komodo/stack/rollback-commit          F   UpdateStack(commit) + Pull + Deploy
POST   /komodo/stack/rollback-branch          F   Forgejo branch refs + stack update
POST   /komodo/stack/rollback-filecontents     F   Forgejo contents + UpdateStack(file_contents) + DeployStack + update poll
POST   /komodo/stack/return-main              F   UpdateStack(main) + Pull + Deploy
POST   /komodo/stack/return-git-main          F   PullRepo + UpdateStack(main) + Pull + Deploy

POST   /komodo/project/runtime-inspect        F   host git/docker probes via hostcmd (read-only)
POST   /komodo/project/runtime-info           F   docker probes via hostcmd (read-only)
POST   /komodo/project/audit                  F   audit collector (docker/Komodo, read-only)
POST   /komodo/project/base/status            F   project_base_state reader + docker inspect (read-only)
POST   /komodo/project/base/ensure            501 local stack write
POST   /komodo/project/base/snapshot          501 local stack write
POST   /komodo/project/preview/status         F   project_preview_state reader + docker health/branch
POST   /komodo/project/preview/ensure         501 preview runtime + legacy schema
POST   /komodo/project/preview/recreate       501 preview runtime + legacy schema
POST   /komodo/project/preview/terminal       501 terminal allocation
POST   /komodo/project/preview/snapshot       501 preview snapshot
POST   /komodo/project/stage/terminal         501 terminal allocation
POST   /komodo/project/terminal/ensure        501 terminal allocation
POST   /komodo/project/authz-sync             501 Authentik/Komodo ACL write
POST   /komodo/project/membership/reconcile   501 Authentik/Komodo ACL write
POST   /komodo/project/repair                 F   audit + Komodo Pull/Deploy/terminals

POST   /komodo/publication/deploy             501 publication flow
POST   /komodo/publication/promote            501 publication flow
POST   /komodo/publication/reject             501 publication flow
POST   /komodo/publication/release            501 publication flow
POST   /komodo/publication/release/status     F   release row reader + docker inspect
POST   /komodo/publication/release/prepare    501 publication flow
POST   /komodo/publication/release/activate   501 publication flow
POST   /komodo/publication/release/delete     501 publication flow
POST   /komodo/publication/deactivate-legacy  501 publication flow
```

**Catalog note:** the code report also mentions
`/komodo/project/preview/branches` and `/komodo/project/preview/branch`; those
paths do not exist in release `t074-apponly-route-20261205` nor in
`docs/CATALOGO-DE-ROTAS.md`, so they are not part of this frozen catalog. An
unknown path returns 404 `not_found`, never a fabricated success.

## 5. Implemented routes

### 5.1 `GET /healthz`

Pure liveness. No auth, no dependency, no state.

```json
{"ok":true,"status":"live","time":"2026-12-13T22:00:00-0300","version":"1.0.0","contract":"komodo-agent/1","uptime_seconds":12}
```

### 5.2 `GET /health` and `GET /`

Legacy keys preserved:

```json
{
  "ok": true,
  "service": "cloudif-komodo-agent",
  "implementation": "go",
  "version": "1.0.0",
  "contract": "komodo-agent/1",
  "time": "2026-12-13T22:00:00-0300",
  "bind": "10.62.91.2:18098",
  "komodo_core_url": "http://10.62.91.2:9120",
  "auth_method_config": "api_key",
  "auth_mode": "strict",
  "master_auth_ok": true,
  "master_method": "api_key",
  "master_message": "",
  "auth_probe_age_seconds": 4
}
```

`ok` is liveness (`true`). `master_auth_ok` comes from the background Komodo
probe (default every 60s). **Difference:** the legacy `/health` authenticated to
Komodo synchronously; the Go agent never makes `/health` depend on Komodo.

### 5.3 `GET /readyz`

200 only when: agent token configured (strict), Komodo credentials present and
the last probe (≤30s, refreshed live) is OK, and the state store `Ping` succeeds.
503 otherwise with per-component detail:

```json
{
  "ok": false,
  "status": "not_ready",
  "degraded": true,
  "dep": "komodo",
  "error": "auth_not_configured",
  "components": {
    "auth": {"ok": true, "required": true},
    "komodo": {"ok": false, "error": "auth_not_configured", "required": true},
    "state": {"ok": true, "required": true}
  },
  "state": {"mode": "postgres", "authoritative": true}
}
```

### 5.4 `GET /metrics`

Prometheus text (`text/plain; version=0.0.4`). Metrics:

- `cloudif_komodo_agent_build_info{version,contract,go_version}`
- `cloudif_komodo_agent_start_time_seconds`
- `cloudif_komodo_agent_config_warnings`
- `cloudif_komodo_agent_http_requests_total{route,method,code}`
- `cloudif_komodo_agent_http_request_duration_seconds{route,method}` (histogram)
- `cloudif_komodo_agent_http_inflight_requests`
- `cloudif_komodo_agent_not_implemented_total{route}`
- `cloudif_komodo_agent_auth_failures_total{class,reason}`
- `cloudif_komodo_agent_komodo_calls_total{kind,op,result}`
- `cloudif_komodo_agent_komodo_call_duration_seconds{kind,op}`
- `cloudif_komodo_agent_forgejo_requests_total{op,result}`
- `cloudif_komodo_agent_executor_proxy_total{route,code}`
- `cloudif_komodo_agent_state_operations_total{op,result}`
- `cloudif_komodo_agent_ready{component=auth|komodo|state}`

### 5.5 `GET /agent/routes`

Agent-class, read-only. Returns `route_count`, `implemented_count`,
`unimplemented_count`, `auth_mode`, `state{mode,authoritative}`, `warnings[]`
and `routes[]` with `name, method, path, prefix, auth, read_only, implemented,
reason, legacy_ref`.

### 5.6 `GET /auth/test`

Runs `ListStacks` with the configured credential. HTTP 200 when OK, 422 when
not. Body:

```json
{"ok":true,"method":"api_key","status":200,"message":""}
```

### 5.7 `GET /status`

Three sequential Komodo reads. 200 only when `ListStacks` **and** `ListServers`
are OK; otherwise 502 (legacy behaviour). `data` is passed through verbatim.

```json
{
  "ok": true,
  "method": "api_key",
  "stacks":  {"ok": true, "status": 200, "count": 3, "data": []},
  "servers": {"ok": true, "status": 200, "count": 1, "data": []},
  "repos":   {"ok": true, "status": 200, "count": 3, "data": []}
}
```

`count` is `null` when the upstream `data` is not an array (legacy shape).

### 5.8 `GET|POST /komodo/project/status` and `GET|POST /komodo/status`

Read-only translation of `_cloudif_v132_status_from_payload`. GET reads
`project`, `project_slug`, `slug`, `repo_id`, `stack_id` from the query; POST
reads the same keys from a JSON object. Unknown keys are ignored (legacy).
Response (200 when `ok`, 207 otherwise):

```json
{
  "ok": true,
  "project": "demo",
  "repo_id": "…",
  "stack_id": "…",
  "deploy_status": "completed",
  "repo": {"id":"…","name":"cloudif-demo","last_pulled_at":"…","latest_hash":"…","latest_message":"…","cloned_hash":"…","cloned_message":"…","git_account":"cloudif-bot","repo":"cloudif/cloudif-demo","branch":"main"},
  "stack": {"id":"…","name":"cloudif-demo","state":"running","status":"running","missing_files":[],"latest_hash":"…","latest_message":"…","remote_errors":[],"services":["web"],"git_account":"cloudif-bot","repo":"cloudif/cloudif-demo","file_paths":["docker-compose.yml"],"reclone":false,"deployed_hash":"…","deployed_message":"ok","deployed_services":["web"],"latest_services":["web"]},
  "action_state": {"repo": null, "stack": null},
  "busy": {"repo": false, "stack": false},
  "runtime": {"running": true, "container_name": "cloudif-demo-web-1", "container_state": "running", "service": "web", "services_count": 1},
  "lookup": {"repo_attempts_count": 1, "stack_attempts_count": 1},
  "warnings": ["stack_services_unavailable"]
}
```

`deploy_status` algorithm (identical to legacy): busy → `in_progress`; remote
errors → `failed`; missing files → `needs_attention`; running container →
`completed`; latest/deployed hash present → `in_progress`; else `ready`.
`warnings` is additive and only present when a dependency failed.

**Safety difference:** if every Komodo read fails at transport/5xx/auth level and
no repo/stack can be resolved, the answer is **502 `komodo_unavailable`**. The
legacy code would compute `ready` with empty data.

### 5.9 `GET /komodo/deployments`

Reads the audit store (`cloudiff_executor.deployments` in PostgreSQL, or the
explicitly non-authoritative JSONL fallback). Query: `project` optional
(normalized with the legacy `safe_slug`), fixed newest-first limit 100.

```json
{
  "ok": true,
  "items": [{
    "id": 814742, "created_at": "2026-12-13T22:00:00-0300", "project": "demo",
    "tenant": "", "actor": "ops", "action": "deploy", "status": "ok",
    "stack_id": "…", "stack_name": "cloudif-demo", "repo_id": "", "repo_name": "",
    "message": "", "request_json": "{}", "response_json": "{}",
    "operation_ids": ["…24 hex…"],
    "komodo_updates": [],
    "operation_status": "unavailable",
    "operation_query_error": "legacy_enrichment_requires_komodo_mongo_docker_exec_not_ported"
  }]
}
```

- No operation ids → `operation_status:"sem_operação"` (legacy).
- Operation ids present → `operation_status:"unavailable"` and an explicit
  `operation_query_error`; the agent does not claim the operation is absent.
- `request_json`/`response_json` are returned verbatim as legacy does. They are
  audit payloads: callers must not persist secrets in them.
- Store unavailable → 503 `state_unavailable` with `mode`, `class`, `detail`.

### 5.10 `GET /komodo/project/commits`

Read-only Forgejo call: `GET {FORGEJO_URL}/api/v1/repos/cloudif/cloudif-<repo>/commits?sha=main&limit=N`.
`limit` is 1..100 (default 20). Response:

```json
{"ok":true,"project":"demo","repo":"cloudif/cloudif-demo",
 "items":[{"sha":"…","short":"0123456","message":"hello","author":"Ana","date":"…","html_url":"…"}]}
```

Errors: 400 `project obrigatório` (legacy string), 400 `invalid_limit`, 503
`forgejo_token_not_configured`, 502 `forgejo_unavailable` with
`upstream_status` when applicable. **Difference:** legacy returned HTTP 200 with
`ok:false` on Forgejo failure.

### 5.11 `/cloudif/executor/*` gateway

Exact legacy allowlist. All bodies are JSON objects. Request body cap: 2 MiB
(`CLOUDIF_MULTISERVICE_EXECUTOR_PROXY_TARGET` unchanged; cap override
`KOMODO_AGENT_MAX_BODY_BYTES`). Auth: executor class. Unknown subpath → 404
**before** auth (legacy ordering).

| Method | Downstream path | Timeout |
|---|---|---:|
| GET | `/v1/deployments/dep_[a-f0-9]{24}` (no query) | 30s |
| GET | `/v1/projects/[a-z0-9][a-z0-9-]{0,62}/runtime-state?environment=homologation\|production` (exactly one value) | 30s |
| GET | `/v1/compose-sources/[a-z0-9][a-z0-9-]{0,62}` (no query) | 30s |
| GET | `/v1/compose-snapshots/snap_[a-f0-9]{24}` (no query) | 30s |
| POST | `/v1/deployments` | 600s |
| POST | `/v1/preview-runtime-snapshots` | 1200s |
| POST | `/v1/compose-snapshots/deploy` | 1200s |
| POST | `/v1/compose-deployments/reconfigure` | 600s |
| POST | `/v1/compose-deployments/promote` | 180s |
| POST | `/v1/deployments/deactivate` | 120s |
| POST | `/v1/publication-bridges/deactivate` | 60s |
| POST | `/v1/compose-snapshots/rehydrate-historical` | 1200s |
| POST | `/v1/compose-source-preview-bridge` | 120s |
| POST | `/v1/publication-bridges` | 120s |
| POST | `/v1/publication-bridges/activate` | 60s |
| DELETE | `/v1/deployments/dep_[a-f0-9]{24}` | 120s |
| DELETE | `/v1/compose-snapshots/snap_[a-f0-9]{24}` | 360s |

Upstream request headers: `Authorization: Bearer <executor token>`,
`Content-Type: application/json`, `Accept: application/json`,
`User-Agent: CloudIF-Komodo-Executor-Gateway/1.0`, `X-Request-Id` propagated.

Response rules:

- Upstream JSON object → passed through with the upstream status.
- Non-object / invalid JSON from a 2xx → 502 `executor_proxy_contract_invalid`.
- `secretValuesIncluded:true` or `secretReferencesIncluded:true` → 502
  `executor_proxy_secret_contract_invalid` (also on error responses).
- Upstream non-2xx JSON object → same status and body.
- Upstream non-2xx non-JSON → same status, `{"ok":false,"error":"executor_request_failed"}`.
- Transport error → 502 `executor_proxy_unavailable` with `error_type`
  (`timeout`, `connection_refused`, `dns_failure`, `transport_error`, `canceled`).

### 5.12 `POST /komodo/stack/pull` and `POST /komodo/stack/deploy`

Legacy dispatcher sends these two paths to `cloudif_v131_stack_action`, not to
the generic `stack_action`, so they do **not** require an `integrations` row.

Request (JSON object):

```json
{"project": "demo"}
```

`project|project_slug|slug|name` (lowercased, a leading `cloudif-` is removed) or
`stack_id|stack`. Empty object → 400
`{"ok":false,"error":"Informe stack_id ou project/project_slug/slug."}`.

Behaviour: resolve `cloudif-<project>` with `GetStack{name}` then `ListStacks`;
`PullStack` or `DeployStack` with `{"stack": self.stack_id}` and a 60s Komodo
timeout. HTTP 200 when the execute is OK, 500 otherwise. Body:

```json
{
  "ok": true,
  "project": "demo",
  "action": "pull",
  "operation": "PullStack",
  "stack_id": "…24 hex…",
  "result": {"ok":true,"status":200,"kind":"execute","type":"PullStack","params":{"stack":"…"},"data":{}}
}
```

Unresolved stack → 404 `{"ok":false,"error":"stack não encontrada.","project":"demo","attempts":[…]}`.

### 5.13 `POST /komodo/stack/{start,stop,restart,deploy-if-changed,rollback}`

Port of `stack_action`. Payload: `project`, `tenant`, `actor`,
`public_number` (read by the `destroy` branch). `project` and
`tenant` pass through the legacy `safe_slug`; a missing value becomes `unknown`.

The project binding comes from `cloudiff_executor.integrations`:

- no row → 422 `{"ok":false,"stage":"integration","project":"…","message":"Projeto não integrado no Komodo."}` (and an audit row);
- backend cannot serve integrations (JSONL) → 503 `integration_store_unavailable`;
- database error → 503 `state_unavailable`.

Operation map: `start→StartStack`, `stop→StopStack`, `restart→RestartStack`,
`deploy-if-changed→DeployStackIfChanged`. Each operation is tried with the four
legacy parameter shapes, in order: `{"stack":id}`, `{"id":id}`,
`{"stack_id":id}`, `{"name":name}`. The first OK stops the loop. A failed action
is 422 with every attempt, never 200:

```json
{
  "ok": true,
  "project": "demo", "tenant": "t1", "actor": "ops", "action": "start",
  "stack_id": "…", "stack_name": "cloudif-demo",
  "attempts": [{"op":"StartStack","params":{"stack":"…"},"response":{"ok":true,"status":200,"url":"…","data":{}}}],
  "operation_id": "", "operation_final": {}, "delete_stack": {},
  "verified_absent": false, "absence_check": {}, "delete_repo": {},
  "repo_verified_absent": true, "repo_absence_check": {"ok":true,"found":null},
  "container_cleanup": {"ok":true,"skipped":true},
  "message": "Ação executada.",
  "audit": {"ok": true, "id": 123}
}
```

`rollback` is the documented legacy no-op: Komodo 2.2.0 has no `RollbackStack`,
so the answer is always 422 with the legacy message and an audit row. Nothing is
sent to Komodo.

`audit` is additive. A failed audit write does not hide the Komodo result; it is
reported as `{"ok":false,"error":"…"}`.

### 5.14 Rollback and return orchestration

All four routes are agent-class and accept `project`, `tenant`, `actor`, and
`commit` (or `sha`). `project` is normalised with `safe_slug`; the stack and repo
names are `cloudif-<project>`.

| Route | Komodo calls | Extra |
|---|---|---|
| `/komodo/stack/rollback-commit` | `UpdateStack` (branch `main`, `commit=<sha>`, `reclone=true`) → `PullStack` → `DeployStack` | 400 on missing project or `commit` shorter than 7 chars; 404 `stack_not_found`; 422 `server_id não localizado na stack` |
| `/komodo/stack/return-main` | `UpdateStack` (branch `main`) → `PullStack` → `DeployStack` | 400 on missing project; 422 `stack_not_found`/`server_id_not_found` |
| `/komodo/stack/return-git-main` | optional `PullRepo` → `UpdateStack` (`files_on_host=false`, `file_contents=""`, branch `main`) → `PullStack` → `DeployStack` | 404 `{"locate":{"error":"stack_not_found"}}` |
| `/komodo/stack/rollback-branch` | Forgejo branch `cloudif-rollback/<slug>` → the same stack update/deploy | 422 `rollback_branch_failed` with `branch_result` |

Rollback-branch Forgejo sequence (legacy `v52_ensure_rollback_branch`): GET the
branch; if present, PATCH `git/refs/heads/<branch>` with `{"sha":commit,"force":true}`;
if the PATCH fails, DELETE the branch and POST a new branch with
`{"new_branch_name":…,"old_ref_name":commit}`; if absent, POST the branch.
`branch_result.mode` is `patch_ref`, `delete_create` or `create`. Without
`FORGEJO_TOKEN` the answer is 422 with
`branch_result.error="forgejo_token_not_configured"` and no Komodo call.

Success body (rollback-commit example):

```json
{
  "ok": true, "project": "demo", "tenant": "t1", "actor": "ops",
  "action": "rollback-commit", "commit": "abcdef1",
  "stack_id": "…", "stack_name": "cloudif-demo",
  "update": {"ok":true,"status":200,"kind":"write","type":"UpdateStack","params":{…},"data":{}},
  "pull":   {"ok":true,"status":200,"kind":"execute","type":"PullStack","params":{…},"data":{}},
  "deploy": {"ok":true,"status":200,"kind":"execute","type":"DeployStack","params":{…},"data":{}},
  "message": "Rollback por commit enviado ao Komodo.",
  "audit": {"ok":true,"id":124}
}
```

`ok` is true only when every Komodo call answered OK; otherwise the HTTP code is
422 and the failing envelopes are in the body.

### 5.15 `POST /komodo/project/deploy-full` (and aliases)

Payload keys and defaults (Python truthiness is preserved: a non-empty string is
true, `0`/empty string/`[]`/`{}`/`null` are false):

| Key | Default | Meaning |
|---|---|---|
| `project` / `project_slug` / `slug` / `name` | required | lowercased, leading `cloudif-` removed |
| `repo_id`, `stack_id` | resolved by name | optional overrides |
| `deploy` | `true` | run `DeployStack` after `PullStack` |
| `force_clone` | `true` | run `CloneRepo` after `PullRepo` |
| `force_reclone` | `false` | force `UpdateStack{reclone:true}` |
| `force_rebuild` | `false` | **not ported**: `true` → 501 `local_rebuild_not_ported` before any Komodo call |
| `wait_for_completion` | `true` | poll the v132 status until it leaves `in_progress` |
| `max_wait_seconds` | `90` | clamped to 0…900 |
| `poll_interval` | `5` | clamped to 1…30 seconds |
| `reset_reclone_after` | `false` | set `reclone=false` when the stack has no missing files/remote errors |
| `wait_after_*` | legacy 8/8/3/10/3 s | test/ops override, cancelled with the request |

Sequence: `PullRepo` → `CloneRepo` → reload repo/stack → `UpdateStack(reclone)`
when needed → `PullStack` → `DeployStack` → final v132 status. `force_reclone`
or a `repo.latest_hash` different from `stack.latest_hash` or non-empty
`missing_files` forces the reclone.

HTTP codes: 200 when `deploy_status` is `completed|ready`; 202 when
`in_progress`; 207 otherwise. Body:

```json
{
  "ok": true, "project": "demo", "repo_id": "…", "stack_id": "…",
  "deploy_status": "completed",
  "sequence": ["PullRepo","CloneRepo","UpdateStack(reclone=true) quando necessário","PullStack","docker compose build/up --force-recreate quando force_rebuild=true","DeployStack quando deploy=true","Polling GetRepoActionState/GetStackActionState","GetRepo/GetStack final"],
  "before": {"repo":{…},"stack":{…}},
  "after": {…v132 status…},
  "actions": [{"ok":true,"status":200,"kind":"execute","type":"PullRepo","params":{…},"data":{}}],
  "poll_snapshots": [{"elapsed":0,"deploy_status":"completed","busy":{"repo":false,"stack":false},"stack":{…}}],
  "force_rebuild": false, "no_cache": false,
  "reset_reclone_after": false, "reset_action": null,
  "local_health": {"ok": false},
  "message": "Deploy completo Komodo v132 executado.",
  "audit": {"ok":true,"id":125}
}
```

Missing repo/stack → 404 with the lookup attempts. If the final status cannot be
computed, the answer is 502 `komodo_unavailable` with the actions already
performed; the agent never invents `ready`.

### 5.16 `POST /komodo/stack/http-smoke`

Publication-class (`KOMODO_PUBLICATION_TOKEN`). Payload must be exactly
`{"project":"…"}`; any extra key is 400 `invalid_request`. The legacy target
map is fixed and internal (`sistema-de-biblioteca-teste → http://127.0.0.1:18080/`);
an unknown project is 404 `project_not_allowed`. The agent never accepts a
caller-supplied URL.

GET with `User-Agent: CloudIF-Komodo-Local-Smoke/1.0`, `Accept: text/html`, 8s
timeout, 2 MiB cap. `ok` requires HTTP 200, `Content-Type` starting with
`text/html`, body ≥ 32 bytes and containing `<html`. Response (200 if `ok`, else
502):

```json
{"ok":true,"project":"sistema-de-biblioteca-teste","status":200,
 "content_type":"text/html; charset=utf-8","size":244,
 "sha256":"…64 hex…","html":true,"target":"fixed-local",
 "checked_at":"2026-12-14T11:39:21-0300"}
```

Failures: transport → 502 `http_smoke_failed` with a classified `error_type`;
upstream ≥ 400 → 502 `http_error` + `upstream_status` (legacy urllib raised);
body > 2 MiB → 502 `body_too_large`. Redirects are followed only to the same
host; a cross-host redirect is refused with `error_type="redirect_refused"`
(SSRF hardening).

## 5.17 Host-backed routes (implemented in this round)

`GET /komodo/containers/telemetry`, `POST /komodo/project/runtime-inspect`,
`POST /komodo/project/audit` and `POST /komodo/project/repair` keep the legacy
handler bodies and exact external commands, but run them through
`internal/hostcmd` with fixed argv (no shell), per-command timeouts and bounded
output. Telemetry/audit/repair use `docker stats --no-stream --format
{{json .}}`, `docker ps`, `docker inspect`; runtime-inspect adds `git -C
/etc/komodo/stacks/cloudif-<slug> ...` and `docker exec` probes. `repair` uses
Komodo `PullStack`/`DeployStack`/`ListTerminals`/`CreateTerminal`/`DeleteTerminal`.
A missing host binary or non-zero command exit is reported as a typed 502 (or
kept in the audit issues list), never as fabricated success.

## 5.18 Runtime-state and provisioning routes (this round)

`POST /komodo/project/ensure` (+ `/project/ensure`, `/komodo/ensure`) ports
`ensure_project` (550) step by step through the Komodo client and `hostcmd`:
auth probe, Forgejo repo normalization, repo/stack upsert with `git_account`
injection, local clone origin reconcile (`git remote get-url/set-url/fetch`),
ACL helper (`authzHelper`, JSON stdin), integration upsert, `PROJECT_STATE`
snapshot and audit row. Failures stop at the first stage and answer 422 with
the legacy `stage`/`message` and an audit row. The two aliases are built with
`aliasRoute`, so they share the canonical handler, auth class and timeout.

`POST /komodo/project/runtime-info` ports `cloudif_project_runtime_info`
(3805): legacy validation (`invalid_request`, `invalid_deployment_id`,
`ambiguous_runtime_identity`), candidate resolution (stack services,
deployment label, explicit candidates or active publication/audit discovery),
docker inspect filtering for preview/production stages, and `docker exec`
PHP/Node reports through `hostcmd`. A missing binary is 200
`available:false` with diagnostic output, matching the legacy contract.

The three read-only state routes keep the legacy envelopes and read the
reviewed tables from `sql/0003_project_runtime_state.sql` through optional
interfaces in `internal/state/runtime.go` (`BaseStateReader`,
`PreviewStateReader`, `ProductionReleaseReader`):

- `POST /komodo/project/base/status` — `project_base_state` + workspace
  `docker inspect --format`.
- `POST /komodo/project/preview/status` — `project_preview_state` +
  `docker inspect` + `waitHealth` + `git rev-parse --abbrev-ref HEAD`; a
  missing container returns 200 `configured:false` + `staleState:true`.
- `POST /komodo/publication/release/status` — `stage_production_releases`
  (`status='ready'`) + docker state/health/alias inspect.

When the configured state backend cannot serve a reader (JSONL), these routes
answer 503 `state_unavailable` instead of fabricating "not configured"/zeros.
Auth classes are unchanged: ensure is `agent`; runtime-info, base/status,
preview/status and release/status are `publication`.

## 5.19 Lifecycle rollback, destroy and rollback-filecontents (R1)

These five agent-class routes were the last cycle of the stack lifecycle. They
follow the effective v144 handlers and ADR-0002: the legacy agent SQLite is
never opened or mutated by Go, destructive effects stay inside audited
interfaces (Komodo client, DockerOps, hostcmd, Store 0003), and every
unconfirmed effect answers 4xx instead of success.

### 5.19.1 `POST /komodo/project/rollback` (+ `/project/rollback`, `/komodo/rollback`)

Port of `cloudif_v117_komodo_project_rollback` (2367), shared by the three
paths via `aliasRoute`. Payload: `project_slug` (or `slug` / `project`),
`execute` (strict boolean) or `mode:"execute"`, and `confirm`.

- Invalid/empty slug (after the v117 rule: lowercase, non `[a-z0-9]` runs to
  `-`, trim `-`) → 400 `{"ok":false,"error":"project_slug inválido"}`.
- `execute` with `confirm != "ROLLBACK <slug>"` → 400
  `{"ok":false,"error":"confirmacao_invalida","expected_confirm":"ROLLBACK <slug>"}`.
- Dry-run (default) is 200 and side-effect free. Legacy keys are preserved:

```json
{
  "ok": true,
  "component": "komodo-agent",
  "mode": "dry-run",
  "project_slug": "demo",
  "repo": "cloudif-demo",
  "sqlite": [],
  "sqlite_status": {"skipped": true, "mutated": false, "authoritative": false,
    "reason": "legacy_sqlite_is_owned_by_the_python_sidecar_and_is_never_opened_by_go"},
  "local_cleanup": {"stack_path": "/etc/komodo/stacks/cloudif-demo", "stack_present": true,
    "state_path": "/var/lib/cloudif/komodo-agent/projects/demo.json", "state_present": true,
    "stack_removed": false, "state_removed": false},
  "remote_stack_delete": {"attempted": false, "status": "dry_run", "message": "..."},
  "mutated": false,
  "message": "..."
}
```

- **Execute is refused fail-closed with 409**
  `legacy_sqlite_rollback_not_supported` (even with a valid confirmation and
  before any local path, SQLite or Komodo effect), because the legacy mode
  deletes matching rows from the agent SQLite databases and this Go agent must
  never mutate them. `local_cleanup` still reports presence, `stack_removed` and
  `state_removed` stay `false`, `sqlite_status.mutated` is `false` and
  `remote_stack_delete.status` is `refused_fail_closed`. Use the Python sidecar
  with backup for a real execute.

### 5.19.2 `POST /komodo/stack/destroy`

Port of the `destroy` branch of `stack_action` (946),
`_cloudif_remove_project_application_containers` (770) and
`_cloudif_delete_related_resources` (789). Payload: `project`, `tenant`,
`actor`, optional `public_number`. HTTP 200 when `ok`, 422 otherwise; every
answer carries an audit row (`action=destroy`, additive `audit`).

- **No integration row**: runs derived cleanup and container cleanup,
  answers `stage:"integration"`, `idempotent_absent:true`,
  `container_cleanup`, `derived_cleanup` and the legacy message; 200 only when
  both cleanups are ok.
- **Integration row**: derived cleanup runs first. Then `DestroyStack` is tried
  with the four legacy parameter shapes (`stack`, `id`, `stack_id`, `name`); a
  response containing `Did not find any Stack matching` marks the attempt
  `idempotent_absent:true`. When an operation id (`data._id`) is returned, the
  agent polls it for up to 180s through `GetUpdate` (fallback `ListUpdates`);
  `operation_ok` requires `success:true` **and** `end_ts` (or
  `idempotent_absent`). On confirmed success it calls `DeleteStack{id}`, then
  verifies absence with `ListStacks`, deletes the resolved repo with
  `DeleteRepo{id}` (or reports `repo_not_found`), verifies repo absence with
  `ListRepos`, and removes application containers. `ok` is true only when
  `operation_ok`, stack absence, container cleanup, repo absence and derived
  cleanup are all true.
- **Derived cleanup** mirrors `_cloudif_delete_related_resources`:
  public numbers from `cloudif.project` / compose-config-file containers and
  `cloudif-p<N>-d<M>` stacks; `DeleteTerminal` for matching terminals;
  `DestroyStack` + `DeleteStack` only for publication stacks (tenant stack
  excluded); `DeleteBuild` for matching builds; `docker image rm -f` only for
  `cloudif/publication-p<N>-d*` and `cloudif/project-<N>:*` (shared runtime
  images never match); removal of `/srv/cloudif/publications/p<N>`,
  `/srv/cloudif/publication-secrets/p<N>` and
  `/etc/komodo/stacks/cloudif-p<N>-d*`; then verification of remaining
  publication stacks/terminals. When the cleanup is ok it deletes
  `project_base_state` + `project_base_revisions` for the project through
  **Store 0003 `DeleteProjectBase`** (reported as `project_base_cleanup`), never
  the legacy SQLite file.
- **Container cleanup** discovers containers with `docker ps -a --format
  {{.ID}}` and `docker inspect` via hostcmd, matches only `cloudif.project` or
  config files under `/etc/komodo/stacks/cloudif-<slug>/`, classifies database
  containers (`-db-`, `_db_`, `postgres`, `supabase-db`, `cloudif.role=database`
  / `cloudif.service=database`) and preserves them. Non-database containers
  are removed by **DockerOps `Remove(..., Force:true)`** (`docker rm --force`,
  allowlisted `cloudif-*` names, no shell); the post-check reports
  `remaining_application`, `preserved_database`, `removed` and `errors`. A
  failed discovery or a missing DockerOps surface fails closed (`ok:false`).
- **Differences from legacy**: no legacy SQLite access; operation polling uses
  Komodo read API instead of mongosh; missing `GetUpdate`/`ListUpdates` leaves
  `operation_ok` false (422); list/verify failures are recorded in the stage
  `errors[]` instead of being treated as empty; `derived_cleanup` and
  `project_base_cleanup` are additive diagnostics.

### 5.19.3 `POST /komodo/stack/rollback-filecontents`

Prefix route, port of `v53c_handle_rollback_filecontents` (2059). Payload:
`project`, `tenant`, `actor` (default `portal`), `commit` (or `sha`).

- 400 `project obrigatório` / `commit obrigatório` (commit shorter than 7
  chars); validation happens before any Komodo call.
- Compose read at the commit from Forgejo (`docker-compose.yml`, `compose.yaml`,
  `compose.yml`; 3 attempts on retryable statuses 0/404/408/429/5xx, base64
  decoded as UTF-8): failure or empty file → 422
  `{ok:false, project, commit, compose}` with `compose.error`
  (`compose_not_found`, `compose_decode_failed`, `compose_empty`) and attempts.
- Stack lookup (`cloudif-<slug>` with `id` and `info.server_id`): failure → 404
  `{ok:false, project, locate}` (`stack_not_found` or
  `stack_id_or_server_id_empty`).
- `UpdateStack{id, config}` with `server_id`, `files_on_host:false`,
  `file_contents:<compose>`, `file_paths:[]`, empty repo/branch/commit/git
  provider, `git_https:true`, `git_account` (`KOMODO_GIT_ACCOUNT` →
  `FORGEJO_SERVICE_USER` → `cloudif-bot`), `run_directory:"."`,
  `webhook_enabled:false`, `reclone:false`; then `DeployStack{stack:<id>}`.
- When both calls are OK and an operation id (`data._id`) exists, the update is
  polled up to 240s via `GetUpdate`/`ListUpdates` (4s interval, last 20
  snapshots in `poll_snapshots`). `operation_ok` requires `success:true` and
  `end_ts`. If the update document never appears after 3 polls the loop stops
  early (read API cannot serve updates) and `operation_ok` stays false.
- Final v132 status is computed (`final_status`). `same_content` compares the
  commit compose with `update.data.info.deployed_contents[].contents`.
  `rate_limited_pull` is true when every log entry is `Compose Pull` with `429
  Too Many Requests`. `safe_noop` requires update+deploy OK, operation not
  confirmed, same_content, rate_limited_pull and a healthy final status
  (`ready|completed`, not busy). `ok = update.ok && deploy.ok &&
  (operation_ok || safe_noop)`.
- Response keeps `action:"rollback-filecontents"`, `commit`, `commit_short`,
  `stack_id`, `stack_name`, `mode:"file_contents"`, `update`, `deploy`,
  `operation_id`, `operation_final`, `safe_noop`, `same_content`,
  `rate_limited_pull`, `poll_snapshots`, `final_status`, `message`, plus the
  additive `audit`; HTTP 200 when ok, 422 otherwise.
- **Difference**: polling uses Komodo read API, never `mongosh`/`docker exec`;
  without an update document the route answers 422 (safe-noop still applies when
  proven by logs).

## 6. Not implemented routes

501 body:

```json
{
  "ok": false,
  "error": "not_implemented",
  "route": "/komodo/project/ensure",
  "method": "POST",
  "implementation": "pending",
  "reason": "host_git_authentik_and_runtime_templates_not_ported",
  "legacy_ref": "cloudif-komodo-agent.py:550 ensure_project",
  "status_doc": "STATUS.md#route-matrix"
}
```

Auth is evaluated first (401/403/503); an authorized caller always gets 501, never
a fabricated success. The body is not parsed for these routes, so an invalid
payload cannot turn a 501 into a misleading 400.

## 7. Partial implementations

- `/komodo/project/status`: Komodo-backed, with optional read-only Docker
  container listing. It does not read `/etc/komodo/stacks`, run `git`, run
  `docker exec` or query Komodo Mongo. Failed sub-calls add `warnings[]`.
- `/komodo/deployments`: no Komodo `Update` enrichment; see §5.9.
- `/komodo/project/deploy-full` (+ aliases): the Komodo sequence and polling are
  ported; `force_rebuild=true` (host `docker compose build/up`) is explicitly 501
  `local_rebuild_not_ported`. `no_cache` only affects that unported branch.
- `/komodo/stack/rollback`: implements the legacy no-op (422); it never claims a
  rollback because Komodo 2.2.0 has no `RollbackStack`.
- `/komodo/project/rollback` (+ aliases): implements the safe dry-run preview;
  execute mode (which mutates the legacy SQLite in Python) is refused 409
  `legacy_sqlite_rollback_not_supported` per ADR-0002.
- `/komodo/stack/destroy`: container removal is limited to the DockerOps
  allowlist and derived cleanup uses Store 0003 `DeleteProjectBase` plus
  explicit project/public-number matches; operation confirmation needs the
  Komodo read API (`GetUpdate`/`ListUpdates`).
- `/komodo/stack/rollback-filecontents`: no `mongosh`; operation polling uses
  the Komodo read API and fails closed (422) when no update is available.

## 8. Configuration

Process environment overrides the EnvironmentFile. Canonical credentials beat
bootstrap aliases.

| Variable | Default | Purpose |
|---|---|---|
| `KOMODO_AGENT_HOST` | `127.0.0.1` | bind address (production: `10.62.91.2`) |
| `KOMODO_AGENT_PORT` | `18098` | bind port |
| `KOMODO_AGENT_ENV_FILE` | `/etc/cloudif/komodo-agent.env` | EnvironmentFile path |
| `KOMODO_AGENT_TOKEN` | unset | agent-class token |
| `KOMODO_AGENT_AUTH_MODE` | `strict` | `strict` or `compat` |
| `KOMODO_PUBLICATION_TOKEN` | unset | publication-class token |
| `CLOUDIF_MULTISERVICE_DEPLOYMENT_EXECUTOR_TOKEN` | unset | executor-class token |
| `CLOUDIF_MULTISERVICE_EXECUTOR_PROXY_TARGET` | `http://10.62.91.2:18230` | executor upstream |
| `KOMODO_CORE_URL` | `http://10.62.91.2:9120` | Komodo core |
| `KOMODO_READ_ENDPOINT` / `WRITE` / `EXECUTE` | `/read` `/write` `/execute` | API paths |
| `KOMODO_API_KEY` / `KOMODO_API_SECRET` | unset | preferred Komodo auth |
| `KOMODO_API_TOKEN` | unset | bearer fallback |
| `KOMODO_AUTH_METHOD` | computed | informational value echoed by `/health` as `auth_method_config` |
| `KOMODO_BOOTSTRAP_API_KEY` / `SECRET` / `TOKEN` | unset | legacy aliases |
| `KOMODO_AGENT_TLS_INSECURE_SKIP_VERIFY` | `false` | explicit opt-in for self-signed Komodo TLS |
| `KOMODO_AGENT_STATE` | `auto` | `auto`, `memory`, `jsonl`, `postgres` |
| `KOMODO_AGENT_STATE_DSN` | unset | PostgreSQL DSN (secret) |
| `KOMODO_AGENT_STATE_DRIVER` | `pgx` | database/sql driver name |
| `KOMODO_AGENT_AUDIT_PATH` | `/var/lib/cloudiff/komodo-agent/audit.jsonl` | JSONL fallback |
| `KOMODO_AGENT_MAX_BODY_BYTES` | `2097152` | global and proxy body cap |
| `KOMODO_AGENT_REQUEST_TIMEOUT` | `60s` | default route timeout |
| `KOMODO_AGENT_SHUTDOWN_TIMEOUT` | `30s` | drain deadline |
| `KOMODO_AGENT_AUTH_PROBE_INTERVAL` | `60s` | Komodo auth probe cadence |
| `KOMODO_AGENT_METRICS_ENABLED` | `true` | expose `/metrics` |
| `KOMODO_AGENT_LOG_LEVEL` | `info` | `debug`, `info`, `warn`, `error` |
| `FORGEJO_URL` | `https://cloudiff.duckdns.org/git` | Forgejo base |
| `FORGEJO_TOKEN` | unset | Forgejo read token |
| `DOCKER_HOST` | `unix:///var/run/docker.sock` | read-only Docker client |

`state=auto` uses PostgreSQL when `KOMODO_AGENT_STATE_DSN` is set and JSONL
otherwise. When a DSN is configured but the driver is missing or the ping fails,
startup fails with an explicit error; there is no silent fallback.

## 9. State schema

`sql/0001_cloudiff_executor.sql` creates schema `cloudiff_executor` with:

- `integrations` (project PK, legacy columns)
- `deployments` (audit, legacy columns, `bigserial` id, `created_ts` ready for
  monthly partitioning)
- `idempotency_keys` (resource key, request hash, response, timestamps)

`sql/0002_integrations_runtime.sql` adds the integration runtime columns and
`sql/0003_project_runtime_state.sql` defines the runtime tables read by the
newly ported routes: `project_base_state`, `project_base_revisions`,
`project_preview_state`, `publication_runtimes`, `stage_production_releases`
and `project_member_terminals`.
- `prune_deployments(days)` retention helper function

The agent never runs DDL. Migrations are applied by a separate reviewed job.

## 10. Differences from the legacy agent (explicit)

1. **Bind default** `127.0.0.1` instead of `10.62.91.2`; production must set
   `KOMODO_AGENT_HOST`.
2. **Auth enforced** (strict) on agent-class routes; legacy was open on the
   private network.
3. **`/health` no longer authenticates synchronously**; readiness is `/readyz`.
4. **Unimplemented routes return 501** (legacy executed them).
5. **`/komodo/project/status` returns 502** when Komodo is unreachable instead
   of reporting `ready` with empty data.
6. **Forgejo failures return 5xx** instead of HTTP 200 with `ok:false`.
7. **General body cap 2 MiB**; legacy read `Content-Length` without a global cap.
8. **TLS verification is on by default**; legacy used an unverified context.
9. **Komodo reads retry once** on transport/502/503/504; writes/executes never
   retry. Legacy never retried.
10. **JSON is pretty-printed by Go** with the same 2-space shape; key order is
    lexical (maps), not insertion order.
11. **`/komodo/deployments` does not query Komodo Mongo**; operation rows say
    `unavailable` instead of silently saying `sem_operação`.
12. **Executor responses are capped at 16 MiB** and Komodo responses at 8 MiB;
    legacy buffered without a bound.
13. **Malformed JSON on `POST /komodo/project/status` returns 400**;
    legacy treated an unparsable body as an empty payload.
14. **`/komodo/project/commits` and `/komodo/deployments` are exact paths**;
    legacy used `startswith`, so a suffixed path now returns 404 instead of
    being treated as the base route.
15. **Mutating routes fail closed without Komodo credentials.** A missing
    `KOMODO_API_KEY/SECRET` or token returns 502 `komodo_auth_not_configured`
    before any write; the legacy handlers attempted the call and returned
    `ok:false` with HTTP 200/422.
16. **Stack actions now write an audit row** (`deployments`) and expose the
    additive `audit` field. The legacy `stack_action` also wrote one; the field
    is new.
17. **`/komodo/project/deploy-full` writes an audit row** (`action=deploy-full`);
    legacy did not audit this route. `force_rebuild=true` is 501
    `local_rebuild_not_ported` because host Docker writes are out of scope.
18. **`deploy-full` returns 502 when the final status cannot be computed**
    instead of guessing from the earlier reads. `max_wait_seconds` is clamped to
    900 and `poll_interval` to 1…30s to bound the request.
19. **`/komodo/stack/http-smoke` refuses cross-host redirects** and classifies
    transport failures with Go error classes (`timeout`, `connection_refused`,
    `dns_failure`, `tls_failure`, `redirect_refused`, `transport_error`) instead
    of Python exception class names. Upstream ≥ 400 is 502 `http_error` with
    `upstream_status`.
20. **`/komodo/stack/rollback-branch` returns 422** (not a silent `ok:false`
    with 200) when `FORGEJO_TOKEN` is unset or the branch operation fails, and
    includes the per-step `branch_result`.
21. **`/komodo/stack/pull` and `/deploy` return 502 `komodo_auth_not_configured`**
    without credentials; with credentials they use the v131 200/500 contract.
    `stack_action`-based routes keep the legacy 200/422 shape.
22. **Project rollback never mutates the legacy SQLite.** Dry-run is safe and
    side-effect free; execute is 409 `legacy_sqlite_rollback_not_supported`
    before any effect, even with the legacy confirmation, per ADR-0002.
23. **Stack destroy operates only through audited interfaces.** Container
    discovery/image probes use hostcmd fixed argv, container removal uses
    DockerOps (allowlisted `cloudif-*` names, `docker rm --force`), and the
    `project_base_state`/`project_base_revisions` delete uses Store 0003
    `DeleteProjectBase` instead of the legacy SQLite file. Derived cleanup is
    explicit by project/public number (no wildcard SQLite delete).
24. **Operation polling no longer uses `mongosh`.** `stack/destroy` and
    `stack/rollback-filecontents` poll `GetUpdate` (fallback `ListUpdates`)
    through the Komodo read API; a missing update never becomes success (422).
25. **`stack/destroy` fails closed on failed discovery/verification.** Missing
    DockerOps, failed `docker ps`/`docker inspect` or failed list calls add an
    explicit error and return 422 instead of treating the empty result as
    absence.
26. **`stack/destroy` preserves database containers and shared runtime images.**
    `preserved_database` reports database containers that were not removed;
    only `cloudif/publication-p<N>-d*` and `cloudif/project-<N>:*` images match
    derived cleanup, never `cloudif/base:*`.
