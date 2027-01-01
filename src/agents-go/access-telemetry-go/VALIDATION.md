# VALIDATION — access-telemetry-go

Evidence collected on the workstation (Windows 11, Go 1.26.3) and on the edge
host (`cloudiff-edge-19`, Debian 13.8, 4 vCPU, 1.3 GiB RAM). Raw outputs are in
`C:/Users/aluno/pgh-work/reports/cloudiff-debian13-20261219/access-telemetry-go-evidence/`
and `evidence/`.

## 1. Go toolchain gates

| Check | Result |
|---|---|
| `gofmt -l .` | empty |
| `go vet ./...` | exit 0 |
| `go test ./... -count=1` | 7/7 packages ok (accesslog golden vs Python oracle, api, collector, config, jsonx, push, store) |
| Linux static build | `CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build -trimpath -ldflags "-s -w"` → ELF 64-bit statically linked |
| Binary SHA-256 | `f5694d3a0571b460bdf411393151c580642e31cf274c62cd982a49d29126e271` |

## 2. API parity (byte-for-byte)

- Local (workstation, snapshot DB 58 MB, Python 3.11 / SQLite 3.53.1):
  `parity-local-api.txt` — **32 MATCH, 0 unexpected, 2 expected diffs**
  (`days=abc` only). Covers health, auth, 501/HEAD, summary/hosts/routes for
  days 1/2/7/30/90/0/-5/100/blank/multiple, host filters, 404.
- Edge (live 176k-row DB, Python 3.13.5 unsandboxed oracle vs Go stage binary):
  `parity-api-edge.txt` — **34 MATCH, 0 unexpected, 2 expected diffs**.
  `db_stable_during_test=true`.
- Live sandboxed Python vs Go: 30 identical, 6 failures in Python — 4 are the
  pre-existing sandbox bug (`disk I/O error` on `/v1/hosts?days=7|90`,
  `/v1/routes?days=7|90`; reproduced with `systemd-run -p ProtectSystem=strict`,
  fixed by `PrivateTmp=true`) and 2 are the expected `days=abc` connection drop.
- 501 body is byte-identical (357 bytes for POST); JSON headers identical.

## 3. Collector parity (full re-ingest of real logs)

Snapshot: 33 `*access.log` files, 178,421,230 bytes, 652,455 lines, frozen copy
on the edge. Fresh databases, same salt/env.

| Run | Python | Go | Result |
|---|---|---|---|
| Full round 1 (cold cache) | 49.569 s, max RSS 21,708 KB, `parsed=652000 skipped=455` | 29.068 s, max RSS 26,176 KB, same counters | **identical** schema, 176,537 rows, requests 652,000, bytes 1,871,051,459, 698 hosts, 33 offsets, meta (except last_run) |
| Full round 2 (warm cache) | 43.840 s, 21,792 KB | 30.910 s, 26,256 KB | **identical** (same hashes/counts) |
| Incremental (+2 real lines, +1 garbage line) | 1.123 s, `parsed=2 skipped=1` | 1.420 s, `parsed=2 skipped=1` | **identical** DB rows/offsets/meta |

Exact row-set SHA-256, offsets (path/inode/offset), sqlite_master SQL,
`journal_mode=delete` and `integrity_check=ok` all matched (see
`parity-collector-edge.json`).

## 4. API benchmark (edge, same DB, same token, 127.0.0.1 vs 10.62.91.25)

Run 2 (no collector tick during run; `bench-api-edge-run2.json`):

| Endpoint | Python mean/p95 | Go mean/p95 | Python rps | Go rps |
|---|---|---|---|---|
| `/health` | 2.31 / 3.90 ms | **0.81 / 0.98 ms** | 427 | **1160** |
| `/v1/summary?days=2` (119k rows) | **246.7 / 297.2 ms** | 307.1 / 392.5 ms | 4.1 | 3.3 |
| `/v1/hosts?days=1` | 7.62 / 11.47 ms | **6.67 / 9.27 ms** | 128 | 145 |
| `/v1/routes?days=1` | 9.36 / 13.62 ms | **8.31 / 12.22 ms** | 105 | 118 |

- Body SHA-256 identical for every endpoint (`sequential_body_parity` all true);
  0 errors in all cells.
- Mixed load (240 reqs/cell, concurrency 1/8/32): Python 14.9 / 49.2 / 49.1 rps;
  Go 11.1 / 21.2 / 20.6 rps. Python serialises heavy SQLite work under its
  threading/GIL model; Go's `modernc` SQLite runs concurrently and pays CPU/GC
  contention on 4 vCPU (peak VmHWM 276 MB at c=32 vs Python 96 MB). Go RSS at
  rest ~13.5 MB vs Python ~20 MB; after load Go RSS ~47 MB vs Python ~96 MB.
  No heavy consumer of this internal API is known; this is a documented
  capacity note, not a parity failure.
- `summary days=2` is inherently ~250 ms in SQLite (scan of ~119k rows with
  `count(distinct)` temp B-tree); Go's pure-Go SQLite is ~24% slower there and
  faster on the other three endpoints.

## 5. Unit hardening and live cutover validation

- `check api`/`check collector` as `cloudif-telemetry` under the unit sandbox:
  both `ok:true` (`db_ok:true`, `allowed_count:4`, `token_set:true`,
  `logdir_ok:true`, `log_files:33`, `salt_set:true`).
- Transient API under `ProtectSystem=strict` + `PrivateTmp=true` as
  `cloudif-telemetry` on port 18215: `/health` 200, `/v1/summary?days=90` 200,
  `/v1/hosts?days=90` 200, `/v1/routes?days=90` 200,
  `/v1/routes?days=7&host=…` 200 — confirms the large-query sandbox failure of
  the Python unit is fixed by `PrivateTmp=true`.
- Production cutover evidence: `evidence/cutover-20261221.txt`,
  `evidence/post-cutover-verify.txt`, `evidence/timer-tick-0300.txt`,
  `evidence/rollback-drill.txt`, `evidence/final-state-cleanup.txt`.
- Post-cutover live: listener PID belongs to the Go release binary, user
  `cloudif-telemetry`, `PrivateTmp=yes`, `ProtectSystem=strict`; allowlist
  `172.16.0.2` → 403 `source_denied`, `10.62.92.7` → 200; auth 401/404/400/501
  verified; manual Go collector 637 lines/0 skipped; scheduled timer tick at
  03:00:05 parsed 78 lines, exit 0; DB integrity ok, 176,602 rows, 33 offsets.
- Rollback drill executed (`rollback.sh`): Python listener + health 200, Python
  collector catch-up wrote 11 lines to the same DB; recutover returned to Go
  (PID 56544, health 200, all big queries 200). Final state: Go units
  active/enabled, Python units inactive/disabled, Python files unchanged and
  retained as rollback.
- Benchmark note: `bench-api-edge.json` (run 1) is retained but not used for
  conclusions because the live collector tick at 02:45 changed the DB during
  Python's mixed c=1 cell (90 body mismatches); run 2 ran between ticks with 0
  mismatches and is the reported result.
