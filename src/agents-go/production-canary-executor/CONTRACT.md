# CONTRACT — production-canary-executor (Go)

Frozen wire contract for `cloudif-production-canary-executor.py`
(69 lines, `/srv/cloudif/app-pointers/production-canary-executor-current/`).
Line references below point to that file. Everything here was read from the
Python source, not inferred from runtime: the daemon was not running during the
migration (forja-code.md §9.1).

Port **18219**, bind **10.62.91.2**, plain HTTP. No TLS: the systemd unit
restricts the source addresses (`IPAddressDeny=any` + allowlist).

## 1. Transport and common behavior

| Item | Value |
|---|---|
| Protocol | HTTP/1.1 (Python used HTTP/1.0 via `BaseHTTPRequestHandler`; see §8) |
| Request body limit | **1 MiB** (new; Python had none) → `413` |
| Response headers | `Content-Type: application/json`, `Cache-Control: no-store`, `X-Content-Type-Options: nosniff`, `Content-Length` |
| JSON encoding | compact (`separators=(',',':')`), UTF-8, no trailing newline |
| Authentication | `Authorization: Bearer <CLOUDIF_PRODUCTION_CANARY_TOKEN>` — exactly one space, exact match, constant-time compare |
| Empty token | every authenticated route answers `401` (fail closed), exactly like Python's `auth()` when `TOKEN` is empty |
| Other methods | `GET`/`HEAD`/`POST` only; anything else → `405 {"ok":false,"error":"method_not_allowed"}` (Python: 501 HTML) |

Routing compares the **raw request target** (`self.path` in Python, including
any query string): `/health?x=1` is not `/health`.

## 2. Routes

| Method | Path | Auth | Purpose |
|---|---|---|---|
| GET/HEAD | `/health` | no | liveness, original body |
| GET | `/healthz` | no | liveness (new) |
| GET | `/readyz` | no | readiness: Docker ping + state file (new) |
| GET | `/metrics` | no | Prometheus text (new) |
| GET | `/v1/status` | yes | current release + last 10 |
| POST | `/v1/deploy` | yes | create canary, smoke, atomic alias switch |
| POST | `/v1/rollback` | yes | return the alias to the previous release |

Unknown path: `404 {"ok":false,"error":"not_found"}` — but only after auth for
`GET`, and after body parsing for `POST` (Python parses first).

## 3. `GET /health`

Exact body (Python line 60):

```json
{"ok":true,"service":"production-canary-executor","internal_only":true,"public_traffic":false}
```

`service` is fixed. No auth, no state, no Docker.

## 4. `GET /v1/status`

Python `status()` lines 54-55. `current` is the full release row
(`dict(sqlite3.Row)`), so **`result_json` is a JSON string**, not an object.
`history` is the last 10 rows by `id desc` **without** `result_json`.

```json
{"ok":true,"project_slug":"atalhos-cloudif-iff1860746","current":{"id":2,"execution_id":"can_fedcba987654321001234567","image_id":"sha256:…","container_name":"cloudif-prod-canary-ef01234567","status":"active","created_at":1700000200,"previous_release_id":1,"body_sha256":"…","result_json":"{\"ok\":true,…}"},"history":[{"id":2,"execution_id":"…","image_id":"…","container_name":"…","status":"active","created_at":1700000200,"previous_release_id":1,"body_sha256":"…"}],"network_internal":true,"public_traffic":false,"secrets_exposed":false}
```

Empty ledger: `"current":null,"history":[]`.

## 5. `POST /v1/deploy`

Request — **exactly** these three keys, no more, no less
(Python `set(a) != {...}`, line 29):

```json
{"project_slug":"atalhos-cloudif-iff1860746","artifact_image_id":"sha256:<64 hex>","execution_id":"can_<24 hex>"}
```

Validation order (must not be reordered; each failure has a distinct code):

1. key set → `invalid_request`
2. `project_slug == SLUG` → `invalid_request`
3. `execution_id` matches `^can_[0-9a-f]{24}$` → `invalid_execution_id`
4. `artifact_image_id` matches `^sha256:[0-9a-f]{64}$` → `invalid_image_id`
5. Docker image inspect must succeed; `Config.User` split on `:` must not be
   `""`, `"0"` or `"root"` → `image_not_rootless`
6. `execution_id` already recorded → **idempotent replay** (see §7)

Step 5 runs **before** step 6, exactly like Python (line 32): a replay whose
image no longer exists fails instead of answering from history.

Effects (Python lines 24-27):

| Step | Docker call | Flags / expectation |
|---|---|---|
| 1 | `docker rm -f <name>` | errors ignored |
| 2 | `docker create --name <name>` | `--read-only`, `--user 65532:65532`, `--tmpfs /tmp:rw,noexec,nosuid,size=16m,mode=1777`, `--memory 128m`, `--pids-limit 128`, `--cap-drop ALL`, `--security-opt no-new-privileges` |
| 3 | network connect | network `cloudif-production-canary`, **no alias** |
| 4 | `docker start` | |
| 5 | wait 2 s | Python `time.sleep(2)` |
| 6 | smoke (pre) | `GET http://<container-ip>:8080/`, 10 s timeout, must be 200 |
| 7 | previous container | disconnect + connect **without** alias |
| 8 | new container | disconnect + connect **with** alias `cloudif-prod-canary` |
| 9 | smoke (post) | same as 6 |

`<name>` = `cloudif-prod-canary-` + last 10 chars of `execution_id`.

Response `200` (fresh deploy):

```json
{"ok":true,"status":"active","project_slug":"atalhos-cloudif-iff1860746","artifact_image_id":"sha256:<resolved Id>","container_name":"cloudif-prod-canary-ef01234567","previous_release_id":null,"pre_switch_smoke":{"status":200,"sha256":"<hex>","size":123},"post_switch_smoke":{"status":200,"sha256":"<hex>","size":123},"body_sha256":"<post sha>","atomic_switch":true,"network_internal":true,"published_ports":[],"public_traffic":false,"secrets_exposed":false,"release_id":1,"idempotent":false}
```

Notes:

- `artifact_image_id` is the **resolved** image ID from `docker image inspect`,
  not necessarily the requested reference.
- `previous_release_id` is `null` for the first release.
- `release_id` and `idempotent` appear only in the live response; the stored
  `result_json` has neither.
- `published_ports` is always `[]`; the canary publishes nothing.

## 6. `POST /v1/rollback`

Request — exactly two keys:

```json
{"project_slug":"atalhos-cloudif-iff1860746","execution_id":"crb_<24 hex>"}
```

Order: key set / slug → `invalid_request`; `execution_id` matches
`^crb_[0-9a-f]{24}$` → `invalid_execution_id`; there must be a current release
→ `current_missing`; it must have `previous_release_id` and that row must exist
→ `previous_missing`.

Effects: smoke the **previous** container → disconnect/connect the current
(no alias) → disconnect/connect the previous (**alias**) → smoke again.

Response `200` (Python line 53) — no `release_id`, no `idempotent`; rollback is
not idempotent in the original:

```json
{"ok":true,"status":"rolled_back","from_release_id":2,"to_release_id":1,"artifact_image_id":"sha256:…","body_sha256":"<after sha>","atomic_switch":true,"public_traffic":false,"secrets_exposed":false}
```

Ledger: the rolled-back release becomes `rolled_back`, the previous one
`active`, `current_release_id` moves back.

## 7. Idempotency

Key: `execution_id` (`can_…`), unique in the ledger. A replay returns the stored
`result_json` merged with `{"idempotent": true}`:

```json
{…stored deploy result…,"idempotent":true}
```

- **no** `release_id` in the replay (Python merges only `idempotent`);
- no container, network or smoke effect is repeated;
- the image inspect **is** repeated (see §5 step 5);
- concurrent mutations are serialised; a caller that cannot enter within
  `CLOUDIF_PRODUCTION_CANARY_LOCK_WAIT` (default 30 s) gets
  `503 {"ok":false,"error":"busy","secrets_exposed":false}` + `Retry-After: 2`.

Rollback has no idempotency key. Repeating it either rolls back again (if a
previous remains) or answers `previous_missing`.

## 8. Errors

Client errors (`400`), `{"ok":false,"error":"<code>"}`:

| Code | Origin |
|---|---|
| `invalid_request` | key set, slug, non-string slug |
| `invalid_execution_id` | `str(value)` fails `can_…` / `crb_…` |
| `invalid_image_id` | not `sha256:<64 hex>` |
| `image_not_rootless` | image user is empty/`0`/`root` |
| `current_missing` | rollback without a current release |
| `previous_missing` | rollback without a previous release |
| `invalid_json` | body is not valid JSON (normalised; Python emitted the decoder message) |
| `payload_too_large` | body > 1 MiB (new, `413`) |
| `method_not_allowed` | non-GET/POST (new, `405`) |

Dependency/state errors (`502`),
`{"ok":false,"error":"<Python exception name>","secrets_exposed":false}`:

| Wire value | Meaning |
|---|---|
| `CalledProcessError` | any Docker API failure (inspect/create/start/connect) |
| `TimeoutExpired` | a Docker call or smoke exceeded its deadline |
| `RuntimeError` | smoke answered 2xx but not 200; `canary_content_not_distinct`; `rollback_content_not_distinct` |
| `HTTPError` | smoke answered 4xx/5xx (urllib raises before the body) |
| `URLError` | smoke transport failure |
| `KeyError` | container has no address on the canary network |
| `TypeError` | non-string `artifact_image_id` (Python `re.fullmatch(None)`) |
| `OperationalError` | ledger read/write failure (Python: `sqlite3.OperationalError`) |

`401 {"ok":false,"error":"unauthorized"}` precedes all of the above, except on
`/health`, `/healthz`, `/readyz`, `/metrics`.

## 9. New endpoints

| Path | Body |
|---|---|
| `GET /healthz` | `{"ok":true,"service":"production-canary-executor","version":"…","public_traffic":false}` |
| `GET /readyz` | `200`/`503` `{"ok":true,"version":"…","checks":{"docker":"ok","state":"ok"}}` |
| `GET /metrics` | Prometheus 0.0.4 text: `cloudiff_executor_requests_total{op,code}`, `…_request_duration_seconds` histogram, `…_inflight`, `…_idempotent_replays_total`, `…_deploys_total{outcome}`, `…_rollbacks_total{outcome}`, `…_info`, `go_goroutines`, `go_memstats_alloc_bytes`, `process_start_time_seconds` |

`/readyz` answers `503` with `"docker":"error"` or `"state":"error"`; it never
authenticates against an external system (the Python komodo-agent does, and that
is a known anti-pattern — forja-code.md §8.2).

## 10. Documented differences from the Python wire behavior

| Difference | Why | Impact |
|---|---|---|
| HTTP/1.1 keep-alive instead of HTTP/1.0 + close | `net/http` | brokers see a persistent connection; bodies are identical |
| `X-Content-Type-Options: nosniff` added | hygiene | additive header |
| 1 MiB body cap → `413` | DoS hardening | no legitimate body approaches it |
| `invalid_json` instead of the decoder message | stable machine code | message text was never part of the contract |
| Non-object JSON → `400 invalid_request` | Python could raise `TypeError` → 502 for exotic arrays | malformed input, fail closed |
| Distinctness gate before the alias switch | Python switched first, then raised, leaving an unrecorded container holding the alias | same 502, no split-brain; see MIGRATION.md |
| Post-switch failures compensate (restore previous alias) | same reason | same 502, production keeps an address |
| Mutations serialised; excess → `503 busy` | Python had a check-then-act race between threads | one deploy at a time |
| `HEAD` answers 200 without body | Go | Python answered 501 |
| Unknown method → JSON `405` | Go | Python answered 501 HTML |
| Token compared via SHA-256 + `subtle` | constant time without length leak | unchanged semantics |
| Token trimmed of surrounding whitespace | avoid invisible config errors | unchanged for normal tokens |

Everything else — paths, status codes, JSON keys, types, idempotency, order of
validation — is byte-compatible with the Python executor.

## 11. Out-of-band CLI (not part of the wire contract)

The binary also has a maintenance mode:

```
cloudiff-production-canary -reconcile [-apply] [-json] [-min-age 10m]
```

It compares the ledger with the containers labeled
`org.cloudiff.kind=production-canary` + `org.cloudiff.managed-by=cloudiff-production-canary-executor`
and repairs the one non-transactional side effect of a deploy: the network
alias. It has **no HTTP route**, changes no status code, header or body, and is
not reachable through port 18219. Default is a dry run; `-apply` executes.
Safety: an empty/missing ledger, a missing/stopped current container, or a
ledger without a current release are reported, never "fixed" by moving the
alias. The systemd unit runs it in `ExecStartPre` with `-min-age 0s`, before
the server accepts requests (MIGRATION.md §2.8, CUTOVER.md §6).
