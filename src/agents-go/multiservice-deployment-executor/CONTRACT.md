# CONTRACT — multiservice-deployment-executor

Status: **frozen for migration review**. Every statement below was taken from
the reference implementation:

```
components/runtime/current-apps/multiservice-deployment-executor-current/
  cloudif-multiservice-deployment-executor.py
release t074-apponly-v2-20261205 · 1904 lines
```

The Go implementation in this directory is the candidate. Where behaviour is
intentionally different, see **§9 Differences**; nothing else may differ.

---

## 1. Transport

| Item | Value |
|---|---|
| Bind | `CLOUDIF_MULTISERVICE_DEPLOYMENT_EXECUTOR_HOST`, default `10.62.91.2` (systemd unit sets it) |
| Port | `CLOUDIF_MULTISERVICE_DEPLOYMENT_EXECUTOR_PORT`, default **18230** |
| Protocol | HTTP/1.1, one request per connection semantics are irrelevant (Go keeps alive) |
| Body encoding | JSON, compact (`{"a":1}`), UTF-8, no HTML escaping, no trailing newline |
| Max body | **2 MiB** (`MAX_BODY`); `Content-Length` must satisfy `2 <= n <= 2097152` |
| Success content type | `application/json` (no charset, same as Python) |
| Cache headers | `Cache-Control: no-store`, `X-Content-Type-Options: nosniff` on every response |
| Version string | `Server` header is not part of the contract (Python `server_version` is internal) |

The request target is matched **literally** for `POST`/`DELETE`, including a
query string. `POST /v1/deployments?x=1` is `404 not_found`, exactly like the
reference. Only `GET /v1/projects/{slug}/runtime-state` parses the query.

## 2. Authentication

- Header `Authorization: Bearer <token>`.
- Token from `CLOUDIF_MULTISERVICE_DEPLOYMENT_EXECUTOR_TOKEN` (systemd
  `EnvironmentFile=/etc/cloudif/multiservice-deployment-executor.env`).
- The process **refuses to start** when the token is empty.
- Comparison is constant time (`subtle.ConstantTimeCompare`; Python uses
  `hmac.compare_digest`).
- Missing/wrong/empty token → `401`:

```json
{"ok":false,"error":{"code":"unauthorized","message":"Credencial interna inválida.","documentation":"multiservice-deployment-v1"}}
```

- Public endpoints (no auth): `GET /health`, `GET /healthz`, `GET /readyz`,
  `GET /metrics`. Everything under `/v1/` requires the bearer token.

## 3. Error envelope

```json
{"ok":false,"error":{"code":"<code>","message":"<mensagem>","documentation":"multiservice-deployment-v1","detail":{...}}}
```

- `detail` is omitted when the reference does not set one.
- `documentation` is always the literal `multiservice-deployment-v1`.
- Non-contract failures (invalid JSON body, uncaught runtime-configuration
  `ValueError`, Docker output that is not JSON in a path the reference does not
  wrap) answer `500` with:

```json
{"ok":false,"error":{"code":"deployment_executor_failed","message":"O executor falhou."}}
```

### 3.1 Codes by HTTP status

`422` is the reference default for validation errors (it passes no status).

| Status | Codes |
|---:|---|
| 400 | `invalid_request`, `required_field_missing`, `invalid_length`, `invalid_deployment_id`, `invalid_project_slug`, `invalid_environment`, `invalid_build_job_id`, `invalid_digest`, `invalid_source_digest`, `invalid_snapshot_id`, `invalid_source_commit`, `invalid_stage_identity`, `invalid_publication_bridge_request`, `invalid_publication_runtime_host`, `invalid_publication_number`, `invalid_publication_stage`, `invalid_publication_activation_request`, `invalid_bridge_deactivation_request`, `invalid_deactivation_request`, `invalid_promotion_request`, `invalid_source_preview_bridge_request`, `invalid_preview_runtime_request`, `invalid_preview_runtime_snapshot_request`, `invalid_variables`*, `invalid_service_name`*, `invalid_environment_name`*, `invalid_variable_value`* |
| 401 | `unauthorized` |
| 404 | `not_found`, `deployment_not_found`, `image_not_found`, `compose_snapshot_not_found`, `compose_source_not_found`, `preview_runtime_app_not_found`, `publication_bridge_not_found` |
| 409 | `variables_digest_mismatch`, `dependency_must_be_persistent`, `dependency_password_missing`, `dependency_variable_collision`, `dependency_image_validation_failed`, `dependency_volume_mismatch`, `dependency_container_mismatch`, `dependency_healthcheck_failed`, `dependency_credentials_mismatch`, `deployment_id_conflict`, `deployment_identity_mismatch`, `deployment_project_mismatch`, `deployment_container_missing`, `deployment_container_not_running`, `deployment_container_unhealthy`, `deployment_services_missing`, `deployment_healthcheck_failed`, `image_label_mismatch`, `image_user_policy_failed`, `compose_source_*`, `compose_snapshot_*` (not `_not_found`), `compose_*`, `preview_runtime_*`, `promotion_identity_mismatch`, `promotion_snapshot_digest_mismatch`, `promotion_requires_running_homologation`, `publication_bridge_*` (not `_not_found`), `source_preview_bridge_*` |
| 422 | `configuration_required`, `invalid_applications`, `invalid_application`, `invalid_service_name`, `invalid_image_id`, `invalid_application_digest`, `invalid_container_port`, `invalid_healthcheck`, `routes_required`, `invalid_routes`, `invalid_route`, `invalid_route_prefix`, `route_service_not_found`, `invalid_variables`, `invalid_service_variables`, `variable_limit_exceeded`, `invalid_variable_name`, `invalid_variable_value`, `invalid_dependencies`, `invalid_dependency`, `dependency_kind_not_approved`, `dependency_service_not_found`, `invalid_dependency_name`, `invalid_dependency_database`, `invalid_dependency_username`, `invalid_dependency_variable_map`, `invalid_dependency_variable_name` |
| 429 | `executor_busy` — **additive**, see §9 D2 |
| 500 | `deployment_executor_failed` |
| 502 | `docker_operation_failed`, `docker_response_invalid`, `deployment_port_unavailable`, `compose_rootfs_export_failed`, `compose_rootfs_compress_failed`, `compose_snapshot_archive_failed`, `compose_snapshot_image_import_failed`, `compose_snapshot_restore_failed`, `promotion_container_identity_changed`, `publication_activation_alias_missing`, `publication_activation_alias_conflict` |
| 503 | `publication_bridge_rollback_failed` |
| 504 | `compose_snapshot_archive_timeout`, `compose_snapshot_image_import_timeout` |

\* `invalid_variables`, `invalid_service_name`, `invalid_environment_name` and
`invalid_variable_value` are **400** on
`POST /v1/compose-deployments/reconfigure` and **422** on `POST /v1/deployments`;
the reference uses different code paths. Follow the tables per route.

## 4. Identifiers and validation

| Name | Pattern |
|---|---|
| deployment id | `^dep_[a-f0-9]{24}$` |
| build job id | `^build_[a-f0-9]{24}$` |
| snapshot id | `^snap_[a-f0-9]{24}$` |
| project slug | `^[a-z0-9][a-z0-9-]{0,62}$` |
| service name | `^[a-z][a-z0-9-]{0,31}$` |
| image id | `^sha256:[a-f0-9]{64}$` |
| digest | `^[a-f0-9]{64}$` (lowercased before validation) |
| env variable name | `^[A-Za-z_][A-Za-z0-9_]{0,127}$` |
| runtime env name (runtimeConfiguration) | `^[A-Z][A-Z0-9_]{0,127}$` |
| git commit | `^[a-f0-9]{40,64}$` |
| route prefix | starts `/`, no `..`, no `//`, length ≤ 128, trailing `/` trimmed when > 1 |
| healthcheck | starts `/`, no `..`, length ≤ 256 |
| service count | 1–16 |
| variables per scope | ≤ 128 names; value ≤ 16384 bytes; `\x00`, `\n`, `\r` rejected |

`variables_digest` is `sha256(canonical_json(variables))` where canonical JSON is
Python `json.dumps(value, ensure_ascii=False, sort_keys=True,
separators=(',',':'))`. The same canonicalisation is used for
`source_digest`, `service_digest`, `snapshot_digest`,
`deployment_plan_digest` comparisons and the reconfigure material.

## 5. Routes

Status column is the success status; errors use §3.

| Method | Path | Status |
|---|---|---:|
| GET | `/health` | 200 |
| GET | `/healthz` | 200 (additive) |
| GET | `/readyz` | 200 / 503 (additive) |
| GET | `/metrics` | 200 (additive) |
| GET | `/v1/projects/{slug}/runtime-state?environment=homologation\|production` | 200 |
| GET | `/v1/compose-sources/{slug}` | 200 |
| GET | `/v1/compose-snapshots/{snap_…}` | 200 |
| GET | `/v1/deployments/{dep_…}` | 200 |
| POST | `/v1/deployments` | 201 |
| POST | `/v1/preview-runtime-snapshots` | 201 |
| POST | `/v1/compose-snapshots/deploy` | 201 |
| POST | `/v1/compose-deployments/reconfigure` | 200 |
| POST | `/v1/compose-deployments/promote` | 200 |
| POST | `/v1/deployments/deactivate` | 200 |
| POST | `/v1/compose-source-preview-bridge` | 201 |
| POST | `/v1/publication-bridges` | 201 |
| POST | `/v1/publication-bridges/activate` | 200 |
| POST | `/v1/publication-bridges/deactivate` | 200 |
| DELETE | `/v1/deployments/{dep_…}` | 200 |
| DELETE | `/v1/compose-snapshots/{snap_…}` | 200 |

Unknown path/method → `404 not_found`.

### 5.1 `GET /health`

Public. Body (`deployments` counts by status, absent statuses omitted):

```json
{"ok":true,"service":"cloudif-multiservice-deployment-executor","deployments":{"running":2},"portsLoopbackOnly":true,"persistent":true,"variableValuesReturned":false}
```

### 5.2 `POST /v1/deployments` — classic artifact deployment

Required keys (presence, even if null): `deployment_id`, `project_slug`,
`environment`, `build_job_id`, `deployment_plan_digest`, `build_plan_digest`,
`config_revision`, `config_digest`, `toolchain_digest`, `archive_sha256`,
`applications`, `routes`, `variables`, `variables_digest`.

`runtimeConfiguration` is optional. When present it must satisfy:

- `secretValuesIncluded === false`;
- `project_slug`/`projectSlug` equals `project_slug`; `environment` equals;
  `job_id`/`buildJobId` equals `build_job_id` when non-empty;
- `publicRuntimeEnvironment` is `{service: {NAME: scalar}}` with uppercase names;
- `secretRuntimeReferences` must contain no non-empty values
  (`secret_resolution_unavailable` otherwise);
- `runtimeEnvironmentDigest` and `environmentDigest` are 64-hex;
  `buildEnvironmentDigest` optional 64-hex.

The public runtime environment is merged into `variables` (service scope
wins over existing values only after the merge described in the reference) and
`variables_digest` is recomputed before validation.

`applications[]`: `{service, image_id (sha256:…), application_digest,
port (1024–65535), healthcheck (HTTP path, default "/")}`.

`routes[]`: `{pathPrefix, service, stripPrefix}`; at least one; duplicate
prefixes rejected; `/` required.

`dependencies[]` (optional, ≤ 8): exactly the keys `kind,name,service,database,
username,variableMap,persistent`; `kind` must be `mongodb`; `persistent` must be
`true`; `variableMap` exactly `host,port,database,username,password` with five
distinct env names; the password variable must already be present in the
service variables; generated bindings must not collide.

Effects:

1. `docker image inspect` each image; labels must equal
   `org.cloudiff.kind=application`, `org.cloudiff.project`,
   `org.cloudiff.service`, `org.cloudiff.config-revision`,
   `org.cloudiff.config-digest`, `org.cloudiff.toolchain-digest`,
   `org.cloudiff.archive-sha256`, `org.cloudiff.application-digest`;
   `Config.User` must be non-root (`""`, `0`, `root`, `0:0` rejected) →
   `image_label_mismatch` / `image_user_policy_failed` (`409`).
2. `docker network create` `cloudif-<dep with _→->` labelled with deployment,
   environment.
3. Managed MongoDB: volume `cloudif-data-<slug>-<env>-<name>` and container
   `cloudif-managed-<slug>-<env>-<name>`, image pinned to
   `cgr.dev/chainguard/mongodb@sha256:2ef525…`, user `65532`, read-only tmpfs,
   volume at `/data/db`, capabilities dropped, credentials verified.
4. App container: `docker run -d --name cloudif-<dep>-<service> --network …
   --network-alias <service> --restart unless-stopped --read-only --tmpfs
   /tmp:rw,noexec,nosuid,size=64m --cap-drop ALL --security-opt
   no-new-privileges --pids-limit 256 --memory 512m --cpus 1.0 -p
   127.0.0.1::<port> --env-file <temp 0600> --label … <image_id>`.
5. Injects `CLOUDIF_PROJECT_SLUG`, `CLOUDIF_ENVIRONMENT`,
   `CLOUDIF_CONFIG_REVISION`, `CLOUDIF_BUILD_JOB_ID`, `CLOUDIF_DEPLOYMENT_ID`,
   `CLOUDIF_SERVICE`.
6. Waits for `/healthcheck` on the loopback port (90 s); failure →
   `deployment_healthcheck_failed` (`409`) after cleaning containers/network.

Success body keys: `ok, deployment_id, project_slug, environment, build_job_id,
status ("running"), services[], dependencies[], routes, health{container: {ok,
status, path}}, created_at, network_internal (false), ports_loopback_only
(true), dependency_ports_published (false), persistent_dependencies,
read_only (true), capabilities_dropped (true), variables_digest,
variable_values_returned (false), secrets_persisted (false), idempotent`.
Service records never include `host_port` or `image_validation`.
No variable value is ever returned.

Idempotent replay: same `deployment_id` + same `deployment_plan_digest` + same
`variables_digest` + status `running` → the stored status document with
`idempotent:true` (still HTTP 201). Any other reuse → `deployment_id_conflict`
(`409`).

### 5.3 `GET /v1/deployments/{dep_…}`

Returns the persisted record:

`ok, deployment_id, project_slug, environment, build_job_id, plan_digest,
build_plan_digest, config_revision, config_digest, toolchain_digest,
archive_sha256, variables_digest, status, services[], routes[], error{},
created_at, updated_at, ports_loopback_only, dependency_ports_published,
persistent_dependencies, variable_values_returned, secrets_persisted`.

If status is `running` and any expected container (or dependency container) is
missing from `docker ps`, the record is marked `failed` with
`error={"code":"deployment_container_missing","message":"Um container não está
em execução."}` before the response.

Snapshot-backed records additionally carry `source_kind:"linked-compose"`,
`snapshot_id`, `snapshotBacked:true`, `secretValuesPersistedRootOnly:true` and
`secrets_persisted:true`.

### 5.4 `POST /v1/deployments/deactivate` and `DELETE /v1/deployments/{dep_…}`

Deactivate body exactly `{project_slug, deployment_id, reason}`; reason is
truncated to 160 characters. Stops publication bridges and service containers,
marks deployment + runtime state `inactive`, preserves volumes, containers and
images. Response:

`ok, project_slug, deployment_id, status:"inactive", servicesStopped[],
bridgesStopped[], resourcesPreserved:true, volumesRemoved:0,
containersRemoved:0, secretValuesIncluded:false`.
Already inactive → `idempotent:true` short body.

Delete removes bridges, containers with the deployment prefix, networks,
volumes with `org.cloudiff.deployment` label and the runtime directory; deletes
the deployment and runtime state. Missing deployment → `{ok:true,
deployment_id, status:"removed", removed:true, idempotent:true, removed_at}`.
Success otherwise adds `containersRemoved, dependencyContainersDetached,
volumesRemoved, networkRemoved, egressNetworkRemoved, removed_at` and
`idempotent:false`.

### 5.5 `POST /v1/compose-snapshots/deploy` — durable compose deployment

Required: `deployment_id, project_slug, environment, deployment_plan_digest,
config_revision, config_digest, toolchain_digest, routes, variables,
variables_digest`; optional `snapshot_id, source_digest, source_commit,
stage_identity, runtime_environment_digest, environment_digest`.

- `environment == "production"` →
  `compose_production_requires_homologation_promotion` (`409`). Production is
  only reachable through `promote`.
- Without `snapshot_id`, `environment` must be `homologation` and a snapshot is
  captured first (`compose_snapshot_required` otherwise).
- `stage_identity` (optional) is exactly `{public_number, stage, number}` and
  must be `stage:"homologation"` with `public_number` 1–999999999 and `number`
  1–999999.
- The snapshot private spec is verified against
  `manifest.json.private_spec_sha256` → `compose_snapshot_private_spec_invalid`.
- Creates an `--internal` network per deployment, an egress network when a
  service needs non-internal egress, restores every mount (volume or bind),
  imports each rootfs as `cloudif/compose-snapshot:<snap>-<service>` with labels
  `org.cloudiff.snapshot`, `org.cloudiff.rootfs-sha256`, `org.cloudiff.service`,
  and creates containers with the captured entrypoint/cmd/user/workdir/
  capabilities/security opts/limits/healthcheck.
- Injects `CLOUDIF_PROJECT_SLUG`, `CLOUDIF_ENVIRONMENT`,
  `CLOUDIF_DEPLOYMENT_ID`, `CLOUDIF_SERVICE`, `CLOUDIF_COMPOSE_SNAPSHOT_ID`.
  `paperclip` homologation also gets `PAPERCLIP_AUTH_BASE_URL_MODE=auto` and the
  computed `PAPERCLIP_ALLOWED_HOSTNAMES`.
- Waits up to 900 s for every container → `compose_snapshot_health_failed`.

Success body:

`ok, deployment_id, project_slug, environment, source_kind, snapshot_id,
snapshot_digest, artifact_image_id ("sha256:"+snapshot_digest), source_commit,
status:"running", services[], routes, edge_service, edge_port, snapshotBacked,
sameSnapshotReusable, secretValuesIncluded:false,
secretValuesPersistedRootOnly:true, idempotent`.

### 5.6 `POST /v1/compose-deployments/reconfigure`

Required: `deployment_id, project_slug, environment, values_by_service,
managed_names_by_service, variables_digest, runtime_environment_digest,
environment_digest`. Requires a **running** deployment with a snapshot
(`compose_snapshot_required`).

`variables_digest` must equal
`sha256(canonical({"managed_names_by_service": …, "values_by_service": …}))`
with `values_by_service` as `{service: {NAME: value}}` and
`managed_names_by_service` as `{service: [NAME]}` (`""` is the global scope).
Values must be scalars.

Behaviour: if deployment digest + runtime digests already match → idempotent
response without touching Docker. Otherwise stop each container
(`docker stop -t 30`), rename to `<name>-envbak`, recreate from the inspected
spec with the merged environment, start, wait for health (900 s), update
`services_json`/`variable_names`/digests, remove backups. Failure restores the
backups (`compose_reconfigure_health_failed` on health timeout).

Response: `ok, deploymentId, deployment_id, environment, changedServices[],
deploymentIdentityPreserved:true, snapshotPreserved:true, volumesPreserved:true,
containersRecreated, idempotent, secretValuesIncluded:false`.

### 5.7 `POST /v1/compose-deployments/promote`

Body exactly `{project_slug, deployment_id, snapshot_id, snapshot_digest}`.
The referenced deployment must be the running **same** deployment from
homologation whose `build_plan_digest` and snapshot digest match
(`promotion_identity_mismatch` / `promotion_snapshot_digest_mismatch`).
Promotion changes `environment` to `production` in place — containers are not
recreated (`containerIdsPreserved:true`, `containersRecreated:false`,
`sameHomologatedDeployment:true`), records a promotion row with the container
identity digest and verifies the digest is unchanged
(`promotion_container_identity_changed`, `502` otherwise). Re-promoting an
already-running production deployment returns `idempotent:true`.

### 5.8 Compose snapshots and sources

`GET /v1/compose-sources/{slug}` inspects the linked compose stack
(`com.docker.compose.project=cloudif-<slug>`), requires every service running,
one checkout, one HEAD, safe mounts (binds inside the checkout), one public
edge (publication network, or exactly one port 80 / `org.cloudiff.public-port`)
and returns `source_digest` + `service_digest` per service.

`GET /v1/compose-snapshots/{snap_…}` returns:

`ok (capturing|ready), source_kind, snapshot_id, project_slug, source_digest,
snapshot_digest, source_commit, edge_service, edge_port, services, status,
errorCode, created_at, cloneIncludesPrivateEnvironment,
cloneIncludesWritableVolumeData, homologationCloneMode:"full-runtime-clone",
productionPromotionMode:"same-homologated-deployment", secretValuesIncluded:
false, secretValuesPersistedRootOnly, effectsExecuted:false`.

`DELETE /v1/compose-snapshots/{snap_…}` refuses snapshots referenced by a
running deployment (`compose_snapshot_in_use`, `409`) or by containers
(`compose_snapshot_containers_exist`, `409`), removes the directory, labelled
images and the record. Unknown snapshot → idempotent `removed:true`.

`POST /v1/preview-runtime-snapshots` captures a preview runtime:
`{project_slug, public_number, generation}` required; optional
`expected_source_commit, app_container, source_checkout, snapshot_id`.
Identity rules: app container must be
`cloudif-p<N>-w<G>-preview-app`, `cloudif-<slug>-preview-app`, or (generation 1)
`cloudif-p<N>-preview-web`; stage label `preview|restored-candidate`; project
matches; checkout is one of `/etc/komodo/stacks/cloudif-<slug>`,
`/srv/cloudif/<slug>/preview/source` (or the supplied one, if equal to those);
HEAD must equal `expected_source_commit` when given. Response is the snapshot
status document (201).

### 5.9 Publication bridges

`POST /v1/publication-bridges` body keys ⊆
`{project_slug, deployment_id, public_number, stage, number, runtime_host}` with
the first five required. `stage` is `homologation|publication`; the deployment
must be `running` and in the matching environment. `runtime_host`, when set,
must be `<public_number>.cloudiff.duckdns.org` and only for `publication`.

Bridge container names: `cloudif-p<N>-d<number>-web` (homologation) and
`cloudif-p<N>-p<number>-publication-web` (publication). The nginx config is
rendered from the deployment routes and **must** point at the deployment's
container names (never a generic service name). Image is pinned nginx
`sha256:65645c…`, user `101:101`, read-only, only `NET_BIND_SERVICE`, 128 MiB,
0.25 CPU, no published ports. Existing bridges are reconciled in place
(`nginx -t` + `nginx -s reload`, rollback on failure, `idempotent:true`).

`POST /v1/publication-bridges/activate` body exactly
`{project_slug, public_number, publication_number}` moves the stable alias
`cloudif-p<N>-active-web` to the canonical publication bridge and verifies it is
the only holder (`publication_activation_alias_missing`/`_conflict`, `502`).

`POST /v1/publication-bridges/deactivate` body exactly
`{project_slug, deployment_id, stage}` stops labelled bridges.

`POST /v1/compose-source-preview-bridge` body exactly
`{project_slug, public_number, generation}` creates/refreshes
`cloudif-p<N>-w<G>-preview-web` in front of the compose edge service, using a
candidate + rename swap with rollback and a 45 s health/upstream probe.

### 5.10 Runtime state

`GET /v1/projects/{slug}/runtime-state?environment=…` requires both values
(`invalid_project_slug`/`invalid_environment`). Response:

```json
{"ok":true,"projectSlug":"demo","environment":"homologation","states":[{"deploymentId":"dep_…","status":"running","configRevision":7,"configDigest":"…","toolchainDigest":"…","buildEnvironmentDigest":"…","runtimeEnvironmentDigest":"…","environmentDigest":"…","buildJobId":"…","variableNames":{"web":["A"]},"updatedAt":123}],"count":1,"secretValuesIncluded":false,"secretReferencesIncluded":false,"effectsExecuted":false}
```

Variable **names** are returned, never values. No row → `states:[]`, `count:0`.

## 6. Idempotency summary

| Key | Behaviour |
|---|---|
| `deployment_id` + plan digest (classic) | identical response + `idempotent:true` |
| `deployment_id` + plan digest (compose) | stored status + `idempotent:true` |
| `snapshot_id` | existing snapshot returned; other project → `409` |
| reconfigure digests | idempotent short response, no effects |
| promotion | already in production/running → `idempotent:true` |
| deactivate / delete | `idempotent:true` when already applied |
| bridge create | in-place reconcile + `idempotent:true` |

## 7. State

No SQLite. One JSON document (`CLOUDIF_MULTISERVICE_DEPLOYMENT_STATE_PATH`,
default `/var/lib/cloudif/multiservice-deployment-executor/state.json`),
written atomically with mode 0600:

```json
{"version":1,"deployments":{...},"runtime_states":{"<project>\u0000<env>":{...}},"snapshots":{...},"promotions":[...]}
```

Records mirror the reference tables: `deployments`, `runtime_states`,
`compose_snapshots`, `deployment_promotions`. Secrets/variable values are never
persisted in state (only digests and variable **names**); the private snapshot
spec (0600, root) is the only place with environment values, same as today.

Snapshot directory layout is unchanged: `<snapshot_root>/<snap_id>/manifest.json`,
`private-spec.json`, `artifacts/<service>/rootfs.tar.gz` (compose) or
`rootfs.tar` (preview), `artifacts/<service>/mount-<n>.tar`.

## 8. Observability

- `/healthz`: liveness only, no dependency.
- `/readyz`: `docker version` must succeed; 503 with
  `{"ok":false,…,"docker":"unavailable"}` otherwise.
- `/metrics`: `cloudiff_executor_requests_total{op,code}`,
  `cloudiff_executor_request_duration_seconds{op}` histogram,
  `cloudiff_executor_inflight`, `cloudiff_executor_idempotent_replays_total`,
  `cloudiff_executor_process_operations_total{op}`,
  `cloudiff_executor_uptime_seconds`.
- Logs: JSON via slog, no request body, no variable values, no token.

## 9. Differences from the reference

Everything here is deliberate and reviewed; no silent divergence.

| # | Difference | Why | Impact |
|---|---|---|---|
| D1 | State is one JSON document instead of `deployments.db` (SQLite/WAL) | Workspace rule: no new local SQLite. `state.Store` is the seam for Postgres. | Same records and semantics; no SQL access for operators. Migration needs a one-off export (see MIGRATION.md §5). |
| D2 | Added `GET /healthz`, `GET /readyz`, `GET /metrics`; deploy concurrency guard answers `429 executor_busy` | ADR acceptance criteria (health/ready, metrics, bounded concurrency). | Additive; existing routes unchanged. `executor_busy` is a new code. |
| D3 | Bind archives are written with uid/gid 0 (modes, names, links preserved) | Portable Go build cannot read uid/gid on every OS. Restore runs as root in the pinned helper. | Ownership of extracted bind files becomes root; file modes/content/digests unchanged. Review before bind-heavy projects. |
| D4 | `docker import` runs synchronously (1200 s) instead of polling for a partially-created tag | The poll exists to survive a slow daemon; blocking with the same timeout and labels has identical observable results. | `504 compose_snapshot_image_import_timeout` still produced on timeout. Compose rootfs archives are gzip-compressed (`rootfs.tar.gz`); preview-runtime snapshots keep the plain `rootfs.tar`, as today. |
| D5 | Bridge config reconciliation uses a process-local mutex, not `fcntl.flock` | Single executor process; no cross-process writer by design. | Concurrent reconciliations in the same process are serialised. |
| D6 | Runtime-configuration `ValueError`s and invalid JSON bodies stay `500 deployment_executor_failed` | Faithful: the reference lets them escape to the generic handler. | A malformed `runtimeConfiguration` is a 500, not a 400. Documented so brokers do not retry-fix. **Reference quirk confirmed with the Python module:** a classic `POST /v1/deployments` whose `variables` contains the global `""` scope (legacy, no `runtimeConfiguration`) fails with `runtime_environment_unknown_service` → `500`. The port reproduces this; brokers must send per-service variables or a valid `runtimeConfiguration`. |
| D7 | `/health.deployments` map key order is alphabetical | Go maps; JSON object order is not semantic. | Wire-equivalent for JSON parsers; byte-golden tests normalize it. |
| D8 | Routes documented in `forja-code.md` but absent from the release (`/v1/deployments/reactivate`, `/v1/compose-snapshots/rehydrate-*`) are **not** implemented | They do not exist in `t074-apponly-v2-20261205`; the wire contract is the binary. | Those calls return `404 not_found`, exactly like today. Revisit only when a release adds them. |
| D9 | Unsupported methods (`PUT`, `PATCH`, `HEAD`, `OPTIONS`) answer `404 not_found` (JSON) after auth | The reference `BaseHTTPRequestHandler` answers `501` with an HTML error page because it defines only GET/POST/DELETE. No broker uses those methods. | Only affects manual probes; documented so an operator does not read 404 as a routing bug. |
| D10 | Optional TLS listener (`CLOUDIF_MULTISERVICE_DEPLOYMENT_TLS_CERT`/`_KEY`), TLS 1.2 minimum, off by default | The release relies on `IPAddressAllow` for transport security. Terminating TLS in-process is needed when the broker runs on another host and the unit-level restriction is not enough. | Additive and opt-in: unset means byte-identical cleartext behaviour, same bind, same port. |
| D11 | Optional Postgres state backend (`CLOUDIF_MULTISERVICE_DEPLOYMENT_STATE_DSN`) behind the same `state.Backend` as the JSON document | The migration deliberately avoids new local SQLite; the shared `cloudiff_executor` schema is where the records live after cutover. | Same records/semantics; the DSN is never logged. Schema is applied by migration (`sql/0001_multiservice_deployment_state.sql`); the agent never runs DDL and fails closed when the schema is missing. |
| D12 | With the Docker **daemon unreachable**, a deploy fails at the first image inspection as `404 image_not_found` (an operation later in the flow would be `502 docker_operation_failed`) | `docker image inspect` writes `[]`/nothing on stdout and exits non-zero; the shared JSON reader sees "no rows", exactly like a missing image. The reference has the same shape because it only parses stdout. | Fail-closed either way; `/readyz` reports `503` so the broker's preflight stops the traffic. Recorded as a known mapping so nobody debugs 404 as a missing build. |

## 10. Equivalence tests shipped

The unit/contract suite (`go test ./...`) covers:

- canonical JSON + digests vs Python-generated constants;
- nginx bridge config byte-golden vs Python-generated output;
- payload validation table (codes/statuses) per rule;
- HTTP auth/health/headers/body-limit/unknown-route semantics;
- deploy happy path with a scripted Docker runner (one effect on replay);
- image-label rejection before any container is created;
- deactivate/delete idempotency;
- reconfigure digest material matches Python and replays without Docker;
- snapshot capture (pause/export/bind tar/gzip/manifest/private spec) and
  removal on a temp filesystem;
- private-spec guard on compose deploy;
- state persistence/reopen and concurrent writes;
- boot refusal (missing token, half-configured TLS), boot + graceful shutdown
  and TLS termination through `run()`;
- `pgwire` DSN parsing, PBKDF2/SCRAM primitives, protocol decoding.

The real-Docker suite (`internal/integration`, opt-in with
`CLOUDIFF_MULTISERVICE_INTEGRATION=1`) covers the eight forja-code §11.2
scenarios plus managed MongoDB, publication bridges, Postgres parity/end-to-end
and the rollback rehearsal. See `CUTOVER.md §2` for the mapping.

Run: `go test ./... && go vet ./...` (unit) and
`CLOUDIFF_MULTISERVICE_INTEGRATION=1 go test -timeout 40m ./internal/integration/ -v`
(host with Docker).
