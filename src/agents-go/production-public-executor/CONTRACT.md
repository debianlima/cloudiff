# CONTRACT — production-public-executor

This document freezes the externally observable behaviour of the Go
replacement for `cloudif-production-public-executor.py`.

- Python source: `components/runtime/current-apps/production-public-executor-current/cloudif-production-public-executor.py`
- Lines: 85
- SHA-256: `62d23374b670a9a5c76626fcc9739fa621026b1354233bba87561873b2de6483`
- Reference analysis: `E:/pgh-work/reports/cloudiff-agents-20261213/forja-code.md`,
  `forja-rea.md`
- ADR: `C:/Users/aluno/pgh-work/cloudiff-go/ADR-0001-GO-AGENTS.md`
- Go module: `github.com/debianlima/cloudiff/agents/production-public-executor`
- Go: 1.26.3, no external modules

The Python file remains the rollback implementation. This contract is the
comparison baseline for cutover.

---

## 1. Transport and identity

| Item | Value |
|---|---|
| Default listener | `10.62.91.2:18220` |
| Override | `CLOUDIF_PRODUCTION_PUBLIC_LISTEN` |
| Protocol | HTTP/1.1, JSON objects, UTF-8 |
| Content type | `application/json`; headers `Cache-Control: no-store` |
| Authentication | `Authorization: Bearer <CLOUDIF_PRODUCTION_PUBLIC_TOKEN>` |
| Tenancy | Single tenant, fixed slug `atalhos-cloudif-iff1860746` |
| Docker network | `cloudif-publications` |
| Routing alias | `cloudif-production-active` |
| Internal port | container IP `:8080` |
| External probe | `http://10.62.91.2:18150/production/atalhos-cloudif-iff1860746/` |
| Public URL reported by status | `https://cloudiff.duckdns.org/production/atalhos-cloudif-iff1860746/` |

The bearer comparison is exact (`Bearer` + space + token). A missing, empty or
different header returns `401 unauthorized` before body parsing or routing.
The Go implementation compares in constant time.

Every response carries an additive `X-Request-Id` header. It is not part of
the Python contract and clients must ignore it.

---

## 2. Routes

| Method | Path | Auth | Success |
|---|---|:---:|---|
| GET | `/health` | no | `200` liveness object |
| GET | `/healthz` | no | `200`, same body as `/health` (additive) |
| GET | `/readyz` | no | `200` ready, `503` not ready (additive) |
| GET | `/metrics` | no | `200` Prometheus text (additive) |
| GET | `/v1/status` | yes | `200` status object |
| POST | `/v1/deploy` | yes | `200` deploy result |
| POST | `/v1/rollback` | yes | `200` rollback result |

Path matching is exact and includes the query string, like the Python
`self.path` comparisons. `GET /v1/status?x=1` is `404` after authentication.
Any other GET path is `401` without a token and `404` with a token.

`PUT`, `PATCH`, `DELETE` and other methods return `405` with
`{"ok":false,"error":"method_not_allowed"}` (Python returned `501` HTML from
`BaseHTTPRequestHandler`; see §8).

---

## 3. GET /health

No authentication. Exact body:

```json
{"ok":true,"service":"production-public-executor"}
```

`/healthz` returns the same object. `/readyz` returns:

```json
{"ok":true,"ready":true,"service":"production-public-executor"}
```

or `503`:

```json
{"ok":false,"ready":false,"error":"not_ready"}
```

Readiness is false when the Docker daemon cannot be reached after bounded
retries, when the ledger cannot be persisted, when reconciliation reports an
ambiguous/error state, or when the ledger has a current release but no
container holds `cloudif-production-active`. `/health` remains `200` in those
cases, matching Python liveness.

The alias condition is re-checked on every readiness interval (30 s) and on
every reconcile/mutation, so an alias detached outside this process is reported
within one interval rather than after the next periodic reconcile.

---

## 4. POST /v1/deploy

### Request

Exactly three string keys, no extras:

```json
{
  "project_slug": "atalhos-cloudif-iff1860746",
  "artifact_image_id": "sha256:<64 lowercase hex>",
  "execution_id": "prd_<24 lowercase hex>"
}
```

Validation order (identical to Python):

1. JSON object; key set exactly `{project_slug, artifact_image_id, execution_id}`.
2. `project_slug` equals the configured slug.
3. `execution_id` matches `^prd_[0-9a-f]{24}$`.
4. `artifact_image_id` matches `^sha256:[0-9a-f]{64}$`.
5. `docker image inspect` succeeds.
6. `Config.User` split on `:` is not `""`, `"0"` or `"root"`
   (`image_not_rootless`).
7. Idempotency lookup by `execution_id`.

Image inspection happens **before** idempotency, as in Python: replaying a
deploy whose image was removed from Docker fails with `502 CalledProcessError`.

### Success

```json
{
  "ok": true,
  "status": "active",
  "project_slug": "atalhos-cloudif-iff1860746",
  "artifact_image_id": "sha256:<resolved image Id>",
  "container_name": "cloudif-prod-public-<last 12 chars of execution_id>",
  "previous_release_id": null,
  "internal_health": {"status": 200, "sha256": "<hex>", "size": 1234},
  "external_health": {"status": 200, "sha256": "<hex>", "size": 1234},
  "body_sha256": "<hex>",
  "atomic_switch": true,
  "public_traffic": true,
  "rollback_ready": false,
  "secrets_exposed": false,
  "release_id": 1,
  "idempotent": false
}
```

`artifact_image_id` is the resolved `docker image inspect` `Id`, not the input.
`body_sha256` equals `external_health.sha256`. `rollback_ready` is true iff a
previous release exists.

### Idempotent replay

The stored `result_json` is returned with `"idempotent":true` and **without**
`release_id`, matching Python's `json.loads(old['result_json']) | {'idempotent':True}`.
No container is created, but the image is still inspected first (step 5).

### Effect

1. Reserve an invisible pending attempt (state file).
2. `docker rm -f <name>`; errors ignored.
3. `docker create`:
   `--read-only --user 65532:65532 --tmpfs /tmp:rw,noexec,nosuid,size=16m,mode=1777
   --memory 192m --pids-limit 160 --cap-drop ALL --security-opt no-new-privileges`.
4. `docker network connect cloudif-publications <name>` (no alias).
5. `docker start <name>`, wait 2 s.
6. Internal smoke: `GET http://<container IP>:8080/`, 12 s timeout, require 2xx,
   SHA-256 and size.
7. If a previous release exists, inspect it; when attached, disconnect and
   reconnect it without the alias.
8. Disconnect the candidate, reconnect with `--alias cloudif-production-active`,
   wait 1 s.
9. External smoke: gateway URL, 15 s timeout. Require `status == 200` and
   `sha256 == internal.sha256`.
10. On success write the release as `active`, mark the previous `standby`,
    update `current_release_id`.

On failure the previous alias is restored when possible and the unserved
candidate is removed. Failed attempts do not appear in `/v1/status` and do not
consume a release id (as in Python, where the row is inserted only after
success).

---

## 5. POST /v1/rollback

### Request

Exactly two string keys:

```json
{
  "project_slug": "atalhos-cloudif-iff1860746",
  "execution_id": "prb_<24 lowercase hex>"
}
```

Validation order: key set → slug → `^prb_[0-9a-f]{24}$` → current release
exists and has `previous_release_id` → previous release exists.

`execution_id` is not stored; Python accepts any well-formed `prb_…` per call.

### Success

```json
{
  "ok": true,
  "status": "rolled_back",
  "from_release_id": 2,
  "to_release_id": 1,
  "artifact_image_id": "sha256:...",
  "external_health": {"status": 200, "sha256": "<hex>", "size": 1234},
  "atomic_switch": true,
  "public_traffic": true,
  "secrets_exposed": false
}
```

### Effect

1. Inspect the previous container; connect it without alias if detached.
2. Internal smoke on the previous container.
3. Disconnect the current container, reconnect it without alias.
4. Disconnect the previous container, reconnect with the production alias.
5. Wait 1 s, external smoke.
6. Require `external.sha256 == internal(before).sha256`. The external status is
   **not** checked, preserving Python.
7. Mark the current release `rolled_back`, the previous `active`, update
   `current_release_id`.

If the digest differs, the alias already points at the previous release and
the ledger is unchanged, so the operator can retry. This matches Python's
non-reverting rollback path.

---

## 6. GET /v1/status

```json
{
  "ok": true,
  "project_slug": "atalhos-cloudif-iff1860746",
  "current": {
    "id": 2,
    "execution_id": "prd_...",
    "image_id": "sha256:...",
    "container_name": "cloudif-prod-public-...",
    "status": "active",
    "created_at": 1760000000,
    "previous_release_id": 1,
    "body_sha256": "...",
    "result_json": "{\"ok\":true,...}"
  },
  "history": [
    {
      "id": 2,
      "execution_id": "prd_...",
      "image_id": "sha256:...",
      "container_name": "cloudif-prod-public-...",
      "status": "active",
      "created_at": 1760000000,
      "previous_release_id": 1,
      "body_sha256": "..."
    }
  ],
  "public_url": "https://cloudiff.duckdns.org/production/atalhos-cloudif-iff1860746/",
  "public_traffic": true,
  "secrets_exposed": false
}
```

- `current` is `null` when no release exists.
- `history` is always an array (never `null`), newest first, at most 20 rows,
  with the Python column subset (no `result_json`).
- `public_traffic` is `current != null`, exactly like Python.
- `result_json` is the compact JSON stored for the deploy core (without
  `release_id`/`idempotent`).
- Timestamps are Unix seconds.

---

## 7. Errors

| Condition | HTTP | `error` | `secrets_exposed` |
|---|---:|---|---|
| Missing/wrong bearer | 401 | `unauthorized` | absent |
| Unknown route / method | 404 / 405 | `not_found` / `method_not_allowed` | absent |
| Key set, slug or non-string slug | 400 | `invalid_request` | absent |
| Bad `prd_…` / `prb_…` | 400 | `invalid_execution_id` | absent |
| Bad image id format | 400 | `invalid_image_id` | absent |
| Image user empty/0/root | 400 | `image_not_rootless` | absent |
| No current or no previous release | 400 | `previous_missing` | absent |
| Malformed JSON (Go) | 400 | `invalid_json` | absent |
| Body above limit | 413 | `request_too_large` | absent |
| Docker CLI failure | 502 | `CalledProcessError` | `false` |
| Docker binary missing | 502 | `FileNotFoundError` | `false` |
| Docker binary not executable | 502 | `PermissionError` | `false` |
| Internal/external non-2xx | 502 | `HTTPError` | `false` |
| Transport/timeout/connection | 502 | `URLError` | `false` |
| Digest mismatch (deploy/rollback) | 502 | `RuntimeError` | `false` |
| Candidate not on the network | 502 | `RuntimeError` | `false` |
| Operation deadline | 502 | `TimeoutError` | `false` |
| State persistence failure | 502 | `OperationalError` | `false` |
| Panic/unexpected | 502 | `RuntimeError` | `false` |

`400` bodies are exactly `{"ok":false,"error":"<code>"}`. `502` bodies are
exactly `{"ok":false,"error":"<class>","secrets_exposed":false}`. Validation
messages are returned verbatim, like Python's `ValueError`; execution errors
expose only the Python exception class name. Detailed causes go to structured
logs only.

Error precedence is preserved: authentication → body read/parse → route →
validation → image inspect → idempotency → effect.

---

## 8. Documented differences

These are intentional, test-covered and do not change successful responses.

1. **State backend.** SQLite `state.sqlite3` is replaced by
   `<state_dir>/state.json` + Docker labels. No database engine is embedded.
   Release ids, statuses, `result_json`, timestamps and the current pointer are
   imported from the legacy tables by `state-migrate` and preserved.
2. **Additive endpoints/headers.** `/healthz`, `/readyz`, `/metrics` and
   `X-Request-Id` did not exist in Python.
3. **Request body cap.** Bodies above
   `CLOUDIF_PRODUCTION_PUBLIC_MAX_REQUEST_BODY` (default 1 MiB) return `413`.
   Python read `Content-Length` without a limit.
4. **Malformed JSON code.** Python returned its decoder message (e.g.
   `Expecting value: line 1 column 1 (char 0)`) with `400`; Go returns the
   stable code `invalid_json`.
5. **Non-object JSON.** `[]` or `"x"` returns `400 invalid_json` in Go; Python
   returned `400 invalid_request` for arrays and `502 TypeError` for `null`.
6. **Method not allowed.** `405` JSON instead of Python's `501` HTML.
7. **Failed candidates are cleaned.** After a failed deploy with a confirmed
   alias restore, Go removes the unserved candidate container. Python left it
   running without alias. This reduces orphans; the next deploy with the same
   execution id would have removed it anyway.
8. **Best-effort alias restore.** On candidate attach failure, previous
   detach failure, rollback detach failure or rollback reattach failure, Go
   attempts to put the alias back before returning the error. Python could
   propagate the exception and leave production detached.
9. **Operation deadline.** The HTTP layer bounds deploy/rollback at
   `OperationTimeout` (120 s) and detaches from client disconnect, so a dropped
   caller cannot abort a half-completed switch. Python had no server timeout.
10. **Probe classification.** Any non-2xx response maps to `HTTPError`.
    Python's urllib raised `HTTPError` for 4xx/5xx but could return a 3xx body
    when a redirect had no `Location`.
11. **Crash recovery.** A deploy that crashed after the alias switch is
    finalised at startup from the alias + pending attempt. Such a recovered
    release has `result_json:""` (status) and `null` health in a replayed deploy,
    because those bytes were never persisted. Release ids and routing converge.
12. **Python containers without labels.** The reconciler also inspects
    containers named by the ledger, so the imported pre-cutover production
    container is recognised without labels.
13. **Single-writer serialisation.** Mutations hold one mutex; Python's
    `ThreadingHTTPServer` allowed concurrent deploys to race.
14. **Fail-closed state load.** A corrupt `state.json` stops startup instead of
    serving `/health` with an unreadable database. The file is validated and
    never silently replaced; restore from backup or re-import SQLite.
15. **A missing ledger is fatal.** `<state_dir>/state.json` must exist before
    startup. A missing file, or a legacy `state.sqlite3` sitting in the state
    directory without an imported ledger, stops the process with an actionable
    error. Python created its schema lazily, which in a cutover would adopt the
    live alias container and renumber release history in the wrong directory.
    `CLOUDIF_PRODUCTION_PUBLIC_STATE_ALLOW_EMPTY=1` re-enables a first boot with
    no ledger and is only for a genuine first deploy.
16. **Status reads do not block on a mutation.** While a deploy or rollback
    holds the write lock, `/v1/status` answers from the last committed snapshot
    instead of waiting for the operation (up to 120 s). Visible fields are the
    pre-operation ledger, which is what Python's `ThreadingHTTPServer` also
    read before the SQLite commit; the response itself is unchanged.
17. **Readiness re-reads the alias every interval.** `/readyz` inspects the
    current release's container on each readiness tick (30 s) in addition to
    reconciles and mutations. The inspection is read-only and bounded at 5 s;
    when the ledger has no current release no inspection is made.

---

## 9. Invariants

1. Only one project slug is served; there is no per-project authentication.
2. Exactly one release is `active` at the current pointer after a successful
   deploy/rollback; previous releases become `standby` or `rolled_back`.
3. The alias is moved only after the candidate passes the internal smoke, and
   the result is confirmed through the public gateway.
4. The alias holder is the routing truth; `/readyz` fails if the ledger says
   there is a current release but no alias holder.
5. Visible release ids are sequential and are consumed only by successful
   deploys.
6. `previous_release_id` always points at the release that was current before
   the deploy; rollback only moves to that release.
7. `secrets_exposed` is always `false`; the token never appears in a response,
   log line or state file.
8. Status history is newest-first and capped at 20, matching the SQL `order by
   id desc limit 20`.
9. State writes are atomic and fsynced; a crash cannot leave a half-written
   `state.json`.
10. Pending attempts are invisible to `/v1/status` and never consume ids.

---

## 10. Equivalence test checklist (before cutover)

Run only in a lab or with an approved production window. Never against
production for the first pass.

```sh
TOKEN='...'; BASE='http://10.62.91.2:18220'

curl -sS "$BASE/health"
curl -sS -H "Authorization: Bearer $TOKEN" "$BASE/v1/status"
curl -sS -o /dev/null -w '%{http_code}\n' "$BASE/v1/status"          # 401
curl -sS -H "Authorization: Bearer $TOKEN" "$BASE/v1/status?x=1" -o /dev/null -w '%{http_code}\n'  # 404

# Lab image only:
curl -sS -X POST -H "Authorization: Bearer $TOKEN" -H 'Content-Type: application/json' \
  -d '{"project_slug":"atalhos-cloudif-iff1860746","artifact_image_id":"sha256:<64hex>","execution_id":"prd_<24hex>"}' \
  "$BASE/v1/deploy"

# Replay: same body -> idempotent:true, no release_id, no second container.
# Rollback: prb_<24hex> -> from/to ids, digest equals internal.
```

Acceptance:

- status, headers and key sets match the Python golden captures;
- replays produce `idempotent:true` and one container;
- `docker inspect` shows the alias on exactly one container;
- public URL returns `200` after deploy and after rollback;
- a forced mismatch restores the previous alias and records no release;
- `docker network` operations are visible in `journalctl -u` logs;
- restart and `kill -9` tests converge via reconciliation.

---

## 11. Non-goals

- No change to the portal, publication gateway, Komodo, Forgejo or Authentik.
- No new database, queue, cache or daemon.
- No SSH, production write or secret access in this repository.
- No removal of the Python unit; it remains the rollback path.
