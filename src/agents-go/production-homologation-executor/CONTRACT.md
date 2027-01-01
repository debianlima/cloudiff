# CONTRACT — production-homologation-executor v1

Frozen HTTP and runtime contract. Source of truth: the Python service
`cloudif-production-homologation-executor.py` (88 lines, release
`cycle120d-…-20260728`) as reported in `forja-code.md` §2.3 and
`forja-rea.md` §5/§10. Every response below was reproduced from that code and
is covered by tests in `internal/httpapi` and `internal/domain`.

## 1. Identity and topology

| Item | Value |
|---|---|
| Service name | `production-homologation-executor` |
| Bind | `10.62.91.2:18217` (configurable, default is the production value) |
| Tenant | single, fixed slug `atalhos-cloudif-iff1860746` |
| Docker network | `cloudif-publications` |
| Network alias | `cloudif-prod-homologation` |
| Container name | `cloudif-prod-h-` + last 12 chars of `execution_id` |
| Candidate health | `GET http://<candidate-ip>:8080/__cloudif_health` |
| Public path | `/production-homologation/atalhos-cloudif-iff1860746/` |
| Durable state | release log + current release pointer (see §8) |

The executor is single-tenant by design; `project_slug` is validated against
the configured slug, never used to derive paths.

## 2. Transport and auth

- HTTP/1.1, JSON bodies compact (`json.Marshal`, no spaces).
- Every response sets `Content-Type: application/json`,
  `Cache-Control: no-store`, `X-Content-Type-Options: nosniff`,
  `Content-Length`.
- `Authorization: Bearer <CLOUDIF_PRODUCTION_HOMOLOGATION_TOKEN>`.
  Comparison is constant-time. An empty configured token denies every
  protected route (fail closed).
- Auth ordering matches Python:
  - `GET /health` and `GET /healthz` are public.
  - Every other GET, including unknown paths, answers `401 unauthorized`
    before any routing decision.
  - Every POST answers `401` before the body is read; with a valid token the
    body is parsed before routing, so an unknown POST path with malformed
    JSON returns `400 invalid_json`.

## 3. Routes

| Method | Route | Auth | Success |
|---|---|---|---|
| GET | `/health` | no | 200 `HealthResponse` |
| GET | `/healthz` | no | 200, identical body (new alias) |
| GET | `/readyz` | no | 200 `{"ok":true}` or 503 `{"ok":false,"error":"not_ready"}` (new) |
| GET | `/metrics` | no | 200 Prometheus text (new) |
| GET | `/v1/status` | yes | 200 `StatusResponse` |
| POST | `/v1/deploy` | yes | 200 `DeployResponse` or `ReplayResponse` |
| POST | `/v1/rollback` | yes | 200 `RollbackResponse` |

`/healthz`, `/readyz` and `/metrics` are additions required by the workspace
rules; they never appear in the Python process.

### 3.1 `GET /health` — exact body

```json
{"ok":true,"service":"production-homologation-executor","project_slug":"atalhos-cloudif-iff1860746","atomic_switch":true,"secrets_exposed":false}
```

### 3.2 `POST /v1/deploy`

Body must be a JSON object with **exactly** these keys:

```json
{"project_slug":"atalhos-cloudif-iff1860746","artifact_image_id":"sha256:<64 hex>","execution_id":"exe_<24 hex>"}
```

Validation order (first failure wins, HTTP 400):

1. key set ≠ {project_slug, artifact_image_id, execution_id} → `invalid_request`
2. `project_slug` ≠ configured slug → `project_not_allowed`
3. `execution_id` not `^exe_[0-9a-f]{24}$` → `invalid_execution_id`
4. `artifact_image_id` not `^sha256:[0-9a-f]{64}$` → `invalid_image_id`
5. `docker image inspect` fails → `image_not_found`
6. image `Config.User` empty / `0` / `root` (before `:`) → `image_not_rootless`

A body that is valid JSON but not an object → `400 invalid_request`.
Malformed JSON → `400 invalid_json`.

Success body (key order is part of the contract):

```json
{"ok":true,"status":"active","project_slug":"atalhos-cloudif-iff1860746",
 "artifact_image_id":"sha256:<inspect Id>","container_name":"cloudif-prod-h-<12>",
 "previous_release_id":null,
 "pre_switch_smoke":{"status":200,"sha256":"<hex>","size":16},
 "post_switch_smoke":{"status":200,"sha256":"<hex>","size":16},
 "runtime":{"user":"65532:65532","read_only":true,"cap_drop":["ALL"],
            "published_ports":[],"network_alias":"cloudif-prod-homologation"},
 "atomic_switch":true,"rollback_ready":false,"secrets_exposed":false,
 "release_id":1,"idempotent":false}
```

Semantics: deploy is idempotent by `execution_id`. A repeat returns **200**
with the stored release row echoed plus the parsed result object and
`"idempotent":true`:

```json
{"id":1,"execution_id":"exe_...","project_slug":"...","image_id":"sha256:...",
 "container_name":"cloudif-prod-h-...","status":"active","created_at":1797212122,
 "activated_at":1797212122,"removed_at":0,"previous_release_id":null,
 "health_sha256":"<hex>","result":{"ok":true,...},"idempotent":true,
 "secrets_exposed":false}
```

The image is re-proved before the idempotency lookup, as in Python, so a
replay with a now-missing image still fails `image_not_found`. No container
or network effect happens on replay.

### 3.3 `POST /v1/rollback`

Body: exactly `{"project_slug": "...", "execution_id": "rbk_<24 hex>"}`.

Validation order:

1. key set → `invalid_request`
2. project → `project_not_allowed`
3. `execution_id` not `^rbk_[0-9a-f]{24}$` → `invalid_execution_id`
4. no current release → `current_release_missing`
5. no previous release → `previous_release_missing`
6. previous container not running → **502** `operation_failed` (internal code
   `previous_container_not_running`, not exposed)

Success body:

```json
{"ok":true,"status":"rolled_back","project_slug":"atalhos-cloudif-iff1860746",
 "from_release_id":2,"to_release_id":1,
 "artifact_image_id":"sha256:<previous image>",
 "pre_switch_smoke":{"status":200,"sha256":"<hex>","size":16},
 "post_switch_smoke":{"status":200,"sha256":"<hex>","size":16},
 "atomic_switch":true,"secrets_exposed":false}
```

### 3.4 `GET /v1/status`

```json
{"ok":true,"project_slug":"atalhos-cloudif-iff1860746",
 "current":{"id":2,"execution_id":"exe_...","project_slug":"...","image_id":"...",
            "container_name":"cloudif-prod-h-...","status":"active",
            "created_at":1797212132,"activated_at":1797212132,"removed_at":0,
            "previous_release_id":1,"health_sha256":"<hex>",
            "result_json":"{\"ok\":true,...}"},
 "history":[{"id":2,"execution_id":"...","image_id":"...","container_name":"...",
             "status":"active","created_at":1797212132,"activated_at":1797212132,
             "previous_release_id":1,"health_sha256":"<hex>"}, ...],
 "public_path":"/production-homologation/atalhos-cloudif-iff1860746/",
 "secrets_exposed":false}
```

`current` is `null` when nothing was ever deployed. `history` is always an
array (max 10, newest first) and never `null`. `result_json` is the stored
result serialized as a JSON **string**, compact, exactly as Python exposes
the SQLite `result_json` column.

## 4. Error envelopes

```json
{"ok":false,"error":"<code>"}
```

| Code | HTTP | When |
|---|---:|---|
| `unauthorized` | 401 | missing/wrong bearer (also when no token is configured) |
| `invalid_json` | 400 | unparsable body |
| `invalid_request` | 400 | wrong key set; JSON not an object |
| `project_not_allowed` | 400 | slug mismatch |
| `invalid_execution_id` | 400 | id pattern mismatch |
| `invalid_image_id` | 400 | not `sha256:<64 hex>` |
| `image_not_found` | 400 | `docker image inspect` failed |
| `image_not_rootless` | 400 | image user is root/empty |
| `current_release_missing` | 400 | rollback without a release |
| `previous_release_missing` | 400 | rollback without a predecessor |
| `not_found` | 404 | unknown path (after auth) |
| `payload_too_large` | 413 | body over the cap (new, protective) |
| `method_not_allowed` | 405 | method other than GET/POST (new) |
| `operation_failed` | 502 | any docker/smoke/state failure |

`operation_failed` body is exactly
`{"ok":false,"error":"operation_failed","secrets_exposed":false}`. Internal
codes (`candidate_not_running`, `candidate_ip_missing`,
`candidate_smoke_failed`, `previous_container_not_running`) appear only in
logs and metrics, never in the response. No stderr, path, image id or token
is echoed.

## 5. Runtime effects (deploy)

1. `docker image inspect <id>` and rootless proof.
2. Load state; if `execution_id` exists → replay, stop.
3. `docker rm -f <name>` (missing container tolerated).
4. `docker create --name <name> --read-only --user 65532:65532
   --tmpfs /tmp:rw,noexec,nosuid,size=16m,mode=1777 --memory 128m
   --pids-limit 128 --cap-drop ALL --security-opt no-new-privileges <image>`
5. `docker network connect cloudif-publications <name>` (no alias)
6. `docker start <name>`, wait 2 s, require `State.Running == true`.
7. Smoke `GET http://<ip>:8080/__cloudif_health`, require 200; record
   `{status, sha256, size}`.
8. If a previous release exists **and** is running: disconnect it from the
   network, re-attach it without alias (it stays alive as rollback target).
9. Disconnect the candidate, reconnect it with alias
   `cloudif-prod-homologation`, wait 1 s.
10. Smoke again; persist release (`status=active`, timestamps in Unix
    seconds, `health_sha256` from the post-switch smoke); previous release
    becomes `standby`; state pointer moves.

No host port is published; the candidate is reachable only through the
publication network alias. `published_ports` is always `[]`.

Operational notes proved in the real-Docker lab (`VALIDATION.md` §5):

- The candidate must answer `/__cloudif_health` within the 2 s settle window;
  the pre-switch smoke is a single attempt, exactly as in Python. An artifact
  that starts slower fails `502 operation_failed` with internal code
  `candidate_smoke_failed`.
- Every deploy leaves the previous release's container running as the rollback
  target, and nothing reaps containers from older releases. Ten deploys leave
  ten running `cloudif-prod-h-*` containers in both implementations; host
  hygiene (pruning releases older than the rollback horizon) is an operational
  task, not a migration difference.
- `docker create` without `--network` attaches the candidate to the default
  `bridge` network before `docker network connect` adds the publication network
  (visible in `docker inspect`). Python produces the same two attachments.

## 6. Runtime effects (rollback)

1. Require current release and its `previous_release_id`.
2. Require the previous container running.
3. Attach previous (plain), smoke it.
4. Disconnect current, re-attach current plain.
5. Disconnect previous, re-attach previous with the alias.
6. Wait 1 s, smoke previous.
7. Persist: current → `rolled_back` + `removed_at`; previous → `active` +
   `activated_at`; pointer moves.

## 7. Idempotency and concurrency

- Deploy idempotency key: `execution_id` (`exe_`). Replays never touch
  Docker.
- Rollback idempotency key: `execution_id` (`rbk_`) is validated but not
  stored (the Python executor ignores it beyond validation as well); calling
  rollback twice fails the second time with `previous_release_missing`
  because the new current release has no predecessor.
- Deploy and rollback are serialized in-process (one mutex). Python's
  `ThreadingHTTPServer` allowed concurrent switching; serialization is a
  documented safety improvement, invisible on the wire.
- Mutating operations ignore HTTP request cancellation. If the client
  disconnects mid-deploy, the switch still completes under its own
  deadline and only the response is lost; Python behaved the same way (its
  handler had no cancellation). Aborting halfway would leave the alias
  attached to no container.

## 8. Durable state

`state.json`, atomically replaced (temp file, fsync, rename), mode 0640:

```json
{"version":1,"current_release_id":2,"releases":[
  {"id":1,"execution_id":"exe_...","project_slug":"...","image_id":"sha256:...",
   "container_name":"cloudif-prod-h-...","status":"standby","created_at":100,
   "activated_at":100,"removed_at":0,"previous_release_id":null,
   "health_sha256":"...","result":{...}}
]}
```

- `status ∈ {active, standby, rolled_back}`; ids sequential from 1.
- Load validates uniqueness of `id`/`execution_id`, status values, referential
  integrity of `previous_release_id` and `current_release_id`; a corrupt or
  inconsistent file fails startup instead of silently resetting.
- No SQLite file is created. `import-state` converts a legacy
  `state.sqlite3` read-only.

## 9. Documented differences from the Python executor

| # | Difference | Why / impact |
|---|---|---|
| 1 | Adds `GET /healthz`, `/readyz`, `/metrics` | Workspace rules + REA §10.2; existing routes unchanged |
| 2 | State is JSON, not `state.sqlite3` | "no new SQLite" rule; `import-state` preserves the log |
| 3 | Deploy/rollback serialized | Avoids concurrent alias mutation on `ThreadingHTTPServer` |
| 4 | Disconnect failures abort the operation | Fail closed; Python ignored them (no `check=True`) |
| 5 | POST body capped (64 KiB) → 413 | Python read unbounded `Content-Length` |
| 6 | Valid JSON that is not an object → 400 `invalid_request` | Python: a JSON string fails the key-set check (400), but `null`/numbers/arrays raise `TypeError` inside `set()` and answer **502** |
| 6a | Non-string `artifact_image_id` (e.g. `4242`) → 400 `invalid_image_id` | Python passes it to `re.fullmatch`, gets `TypeError` and answers **502**; the broker only sends strings |
| 7 | Other HTTP methods → 405 JSON + `Allow` | Python returned the stdlib's 501 HTML |
| 8 | Query strings ignored in routing | Python compared the raw `self.path` |
| 9 | Smoke bodies capped at 1 MiB | Memory bound; health payloads are tiny |
| 10 | Non-200 smoke maps to 502 `operation_failed` | Same observable result as Python's `urllib` exception |
| 11 | `result_json` re-compacted on load | Keeps the string compact after a pretty-printed state file |
| 12 | Invalid `previous_release_id` refs rejected on load | Prevents silent rollback to a ghost release |
| 13 | Duplicate execution ids rejected on load | Idempotency must be unambiguous |
| 14 | State write failure after alias switch returns 502 | Same failure mode exists in Python (SQLite write); recovery is manual and documented in MIGRATION.md |
| 15 | HTTP/1.1 with keep-alive and server timeouts | Python used HTTP/1.0 (connection close) and no timeouts; clients see the same status/body/headers |

The wire contract (routes, request key sets, validation order, error codes,
response key order, container name, hardening flags, alias, smoke path,
timestamps, history limit, `secrets_exposed`) is unchanged.
