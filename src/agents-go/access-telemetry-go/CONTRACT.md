# CONTRACT — access-telemetry-go

Frozen from the Python source read on the edge (2026-12-21 UTC). Responses were
compared byte-for-byte against the Python implementation; see `VALIDATION.md`.

## API (`cloudif-access-telemetry api`)

- Listener: `CLOUDIF_ACCESS_HOST:CLOUDIF_ACCESS_PORT` (production
  `10.62.91.25:18210`), source allowlist is an exact string set from
  `CLOUDIF_ACCESS_ALLOWED`.
- Only `GET` is implemented. Other methods return `501` with Python's
  `Unsupported method ('<METHOD>')` HTML body, `Content-Type:
  text/html;charset=utf-8` (HEAD has no body).
- JSON is compact (`separators=(',', ':')`) with `ensure_ascii=False` escaping
  and the exact Python key/column order. Response headers on JSON:
  `Content-Type: application/json`, `Cache-Control: no-store`,
  `X-Content-Type-Options: nosniff`, `Content-Length`.
- `GET /health` (no auth): allowlist only. Reads `collector_meta`.
  `200 {"ok":true,"service":"cloudif-access-telemetry","last_run":<string|null>,"last_parsed":<int>}`;
  `403 {"ok":false,"error":"source_denied"}` for a source outside the allowlist;
  `503 {"ok":false,"error":"db_unavailable"}` when the DB cannot be read or
  `last_parsed` is not an integer.
- Other paths: allowlist check (`403 source_denied`) → `Authorization` must
  equal `Bearer <TOKEN>` (`401 {"ok":false,"error":"unauthorized"}`) → `days`
  clamp → route (`404 {"ok":false,"error":"not_found"}`).
- `days`: first non-blank value from the query string (blank values are dropped
  like `parse_qs(keep_blank_values=False)`), default `7`, Python `int()` syntax,
  clamped to `1..90`.
- `/v1/summary?days=N`:
  `{"ok":true,"days":N,"summary":{"requests":int,"unique_visitors":int,"bytes":int,"hosts":int,"public_requests":int|null,"internal_requests":int|null}}`.
  `sum(case …)` is `null` when the window has no rows.
- `/v1/hosts?days=N`:
  `{"ok":true,"days":N,"hosts":[{host,requests,unique_visitors,bytes,errors,public_requests,internal_requests,public_errors,internal_errors,public_unique_visitors,internal_unique_visitors,last_seen}]}`
  ordered by `requests desc`.
- `/v1/routes?days=N&host=H`: optional exact host filter (`host=` blank means
  all); `{"ok":true,"days":N,"routes":[{host,route,requests,unique_visitors,bytes,public_requests,internal_requests,public_errors,internal_errors,public_unique_visitors,last_seen}]}`,
  `order by requests desc limit 200`.
- SQL windows: `day >= date('now', '-{days-1} days')`, identical statements to
  the Python file, read-only connection (`mode=ro`, busy_timeout 10 s).

### Documented deviations (intentional)

| Case | Python | Go |
|---|---|---|
| `days` not an integer | uncaught `ValueError`, connection closed without response | `400 {"ok":false,"error":"invalid_days"}` |
| DB error on `/v1/*` | uncaught exception, connection closed without response | `503 {"ok":false,"error":"db_unavailable"}` |
| HTTP framing | `BaseHTTP/0.6`, HTTP/1.0, `Connection: close` | Go `net/http` HTTP/1.1, keep-alive; `Server` header absent |
| `days` huge int | Python big int then clamp | `math/big` parse then clamp (same result) |
| invalid UTF-8 bytes in log line | `errors='replace'` (one U+FFFD per bad unit) | `strings.ToValidUTF8` (one U+FFFD per invalid run); valid UTF-8 identical |
| ping | none | `check api|collector|push` and `version` subcommands (additive) |

## Collector (`cloudif-access-telemetry collector`)

- Files: `filepath.Join(CLOUDIF_ACCESS_LOGDIR, "*access.log")`, sorted,
  regular files only.
- Offset logic: if `offsets` row has same inode and `offset <= size`, resume at
  `offset`; otherwise start at 0. Progress is written per file (`inode`,
  final byte offset, `updated_at` UTC).
- Line pipeline and regex are the Python regex translated to RE2; `source`
  classification embeds Python 3.13's IPv4/IPv6 `is_private` network lists
  (including IPv4-mapped → IPv4 mapping); `visitor` is
  `hex(HMAC-SHA256(salt, day+"|"+ip))[:32]`.
- Schema/sqlite_master text, upsert, 90-day deletion and meta keys
  (`retention_days`, `last_run`, `last_parsed`, `last_skipped`) are identical;
  single transaction; `pragma integrity_check` must return `ok`; stdout is
  `{"ok": true, "files": N, "parsed": P, "skipped": S}`.
- `journal_mode=delete`, busy_timeout 30 s.

## Push (`cloudif-access-telemetry push`)

- DB opened `mode=ro&immutable=1`, busy_timeout 20 s; window clamp 1..90.
- Payload compact JSON in order `source_host`, `window_days`, `summary`,
  `hosts`, `routes` (routes limit 500); `source_host` defaults to legacy
  `mauricio` and can be overridden with `CLOUDIF_ACCESS_PUSH_SOURCE_HOST`.
- POST headers `Authorization: Bearer`, `Content-Type: application/json`,
  `User-Agent: cloudif-access-push/1.0`, 20 s timeout; requires HTTP 202 and
  truthy `ok`; stdout `{"ok": true, "requests": R, "hosts": H, "routes": N, "at": "..."}`.
- Not configured or scheduled on the edge (no `CLOUDIF_ACCESS_INGEST_*` in
  `/etc/cloudif/access-telemetry.env`).
