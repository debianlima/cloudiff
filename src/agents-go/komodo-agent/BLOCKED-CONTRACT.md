# komodo-agent — BLOCKED-CONTRACT

> **Updated in the lifecycle (R1) round.** 11 routes remain explicit 501. The
> following entries left this list because they are now implemented in Go:
> `project/rollback` + aliases (dry-run preview; execute refused fail-closed),
> `stack/destroy` (DockerOps container removal + hostcmd probes + Store 0003
> `DeleteProjectBase` + `GetUpdate`/`ListUpdates` polling),
> `stack/rollback-filecontents` (Forgejo contents + UpdateStack/DeployStack +
> `GetUpdate`/`ListUpdates` polling; no `mongosh`). Earlier rounds also ported
> `ensure` + aliases, `runtime-info`, `base/status`, `preview/status` and
> `publication/release/status`. See `STATUS.md` and `CONTRACT.md` §5.18–5.19.

**Purpose:** evidence for every route that still answers `501 not_implemented`.
A route is only moved to implemented when this file's blocker is cleared. No
route in this list has a hand-written stub that returns success: the 501 body
carries `reason`, `legacy_ref` and `status_doc` (`CONTRACT.md` §6).

**Contract source used for this audit**

| Item | Value |
|---|---|
| File | `components/runtime/current-apps/komodo-agent-current/cloudif-komodo-agent.py` in the CloudIFF source checkout |
| Local path on this workstation | `C:/Users/aluno/AppData/Local/Temp/cloudiff-src/components/runtime/current-apps/komodo-agent-current/cloudif-komodo-agent.py` |
| Release | `t074-apponly-route-20261205` (matches `STATUS.md`) |
| Size | 6 623 lines |
| SHA-256 | `0004b7e04e3a2693261485d764763299a6afb8c57e5b227437754945de5ff9d6` |

The Go agent has no SQLite, no `mongosh`, no Authentik helper and no direct
`docker exec`. Host `git`/`docker` CLI probes are routed through the `hostcmd`
runner (fixed argv, no shell, timeouts) for telemetry, runtime-inspect, audit,
repair and the lifecycle routes; container removal uses `DockerOps` with the
allowlisted `cloudif-*` policy; runtime state removed by `stack/destroy` comes
from Store 0003 (`DeleteProjectBase`), never from the legacy SQLite. Operation
updates are read through Komodo `GetUpdate`/`ListUpdates` instead of `mongosh`.
Any remaining legacy handler that depends on the legacy SQLite schema, Authentik
or an unported Docker write is blocked until a dedicated interface exists
**with tests**, per the module change policy.

## 1. Blocked by host-side effects (no faithful port possible in this build)

| Route(s) | Legacy handler | Blocker | Evidence |
|---|---|---|---|
| `POST /komodo/project/base/ensure` | `_cloudif_project_base_request` (5454) → `_cloudif_project_base_ensure` | local stack write | 5454-5465 |
| `POST /komodo/project/base/snapshot` | `_cloudif_project_base_request` (5454) → `_cloudif_project_base_snapshot` | local stack write | 5454-5465 |
| `POST /komodo/project/authz-sync` | `cloudif_project_authz_sync` (540) → `_cloudif_sync_project_authz` (531) | executes `/usr/local/sbin/cloudif-komodo-project-authz.py` (Authentik + Komodo ACL) | 531-538 |
| `POST /komodo/project/membership/reconcile` | effective `cloudif_project_membership_reconcile` (6565; first definition at 5912) | Authentik/Komodo ACL write through the same helper | 6565+ |
| `POST /komodo/project/preview/ensure` | effective `cloudif_preview_request` (6148) | same + `_cloudif_preview_create` (docker compose) | 6148-6211 |
| `POST /komodo/project/preview/recreate` | effective `cloudif_preview_request` (6148) | same | 6148-6211 |
| `POST /komodo/project/preview/terminal` | effective `cloudif_preview_terminal` (6212; first definition at 4203) | `docker inspect`, `docker ps`, SQLite `integration`, Komodo `CreateTerminal`; several payload branches require host labels | 6212-6260 |
| `POST /komodo/project/stage/terminal` | effective `cloudif_stage_terminal` (6486; first definition at 4223) | `docker ps --filter label=…`, `docker inspect`, `stage_production_releases` SQLite, Komodo `CreateTerminal` | 6486-6564 |
| `POST /komodo/project/terminal/ensure` | `cloudif_project_terminal_ensure` (3979) | actor ACL check, `_cloudif_sync_project_authz` (Authentik helper), host audit probe, container terminal allocation | 3979-4050 |
| `POST /komodo/project/preview/snapshot` | `cloudif_preview_snapshot` (4267) | host `git read-tree/write-tree/commit-tree`, `docker diff`, `docker inspect` | 4267-4400 |

## 2. Blocked by the legacy state schema (publication)

`sql/0001_cloudiff_executor.sql` creates only `integrations`, `deployments` and
`idempotency_keys`. Every publication handler writes/reads legacy SQLite tables
that are **not** part of the Go schema (`grep` of the migration returns 0):

| Route | Legacy handler | Tables / host effects |
|---|---|---|
| `POST /komodo/publication/deploy` | effective `cloudif_publication_deploy` (5594; first definition at 4492) | `stage_production_releases`, `publication_runtimes`, Docker compose, host git, preview bridge |
| `POST /komodo/publication/promote` | effective `cloudif_publication_promote` (5872; first at 4799) | same + image promotion |
| `POST /komodo/publication/reject` | `cloudif_homologation_reject` (6466) | candidate/release tables + Docker cleanup |
| `POST /komodo/publication/release` | effective `cloudif_publication_release` (6384; first at 4319) | `stage_production_releases`, Docker run/inspect |
| `POST /komodo/publication/release/prepare` | `cloudif_publication_release_prepare` (4457) | `stage_production_releases`, image build |
| `POST /komodo/publication/release/activate` | effective `cloudif_publication_release_activate` (6434; first at 4355) | release table + Docker/alias switch |
| `POST /komodo/publication/release/delete` | `cloudif_publication_release_delete` (4433) | release table + Docker removal |
| `POST /komodo/publication/deactivate-legacy` | `cloudif_publication_deactivate_legacy` (4395) | `publication_runtimes`, Docker |

Exit criterion: a reviewed PostgreSQL schema for these tables, a persistence
interface with tests, and a decision on image/container effects. None of that
exists in `sql/0001_cloudiff_executor.sql`.

## 3. BLOCKED-CONTRACT: ambiguous or duplicated legacy definitions

These are contract problems, not just missing clients. Python keeps the **last**
definition, so the line reference currently in `STATUS.md` points at a shadowed
function for several routes. Porting the earlier body would implement the wrong
contract.

| Effective handler | Shadowed duplicate | Consequence |
|---|---|---|
| `cloudif_preview_request` (6148) | (4163) | `preview/status|ensure|recreate` contract is the later one; the earlier body differs in status payload |
| `cloudif_preview_terminal` (6212) | (4203) | terminal payload branches differ |
| `cloudif_stage_terminal` (6486) | (4223) | stage terminal contract differs |
| `cloudif_publication_deploy` (5594) | (4492) | publication deploy contract differs |
| `cloudif_publication_promote` (5872) | (4799) | publication promote contract differs |
| `cloudif_publication_release` (6384) | (4319) | release contract differs |
| `cloudif_publication_release_activate` (6434) | (4355) | activate contract differs |
| `cloudif_project_membership_reconcile` (6565) | (5912) | membership contract differs |

Required before porting: a signed decision naming the effective definition
(the last one) and updating `STATUS.md` line references. Until then these routes
stay 501 with `reason` `*_not_ported`.

## 4. BLOCKED-CONTRACT: paths without a handler in the frozen source

`forja-code.md` (not present in this workspace; cited by `VALIDATION.md`)
mentions `/komodo/project/preview/branches` and `/komodo/project/preview/branch`.
Neither path exists in the release `t074-apponly-route-20261205` source
(`grep -n "preview/branch"` returns nothing) nor in `docs/CATALOGO-DE-ROTAS.md`
of the CloudIFF checkout. They are therefore not in the 66-route catalog and
return 404, never a fabricated success. Adding them requires a real contract.

## 5. Non-blocking, declared

| Item | Impact |
|---|---|
| No Komodo Mongo client | `/komodo/deployments` cannot enrich `Update` rows (`operation_status:"unavailable"`). `stack/destroy` and `rollback-filecontents` poll `GetUpdate`/`ListUpdates` instead; a missing update keeps `operation_ok=false` (422) |
| No Authentik client | `authz-sync` / `membership-reconcile` remain 501 |
| No general Docker write CLI | telemetry/runtime-inspect/audit/repair probes use `hostcmd`; `stack/destroy` removes allowlisted application containers through `DockerOps` and runs `docker image rm -f` for project/publication images via `hostcmd`; `build/commit/run` effects remain 501 |
| Idempotency not wired | a retried mutating call can duplicate a Komodo execute |
| `FORGEJO_TOKEN` write scope | `rollback-branch` answers 422 without it |

## 6. Rule

A blocked route may not be replaced by a "best effort" handler. The option set
is: (a) implement the missing interface with tests and update this file, (b)
delegate the path to the legacy process behind the same port, or (c) record an
explicit product decision that the route will not be served. Silence, fake
success and 200-with-`ok:false` are not options.
