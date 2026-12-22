# CUTOVER — production-homologation-executor (Python → Go)

Single source of truth for the cutover decision, the gates that must be green,
and the rollback that is rehearsed before it. Companion documents:

- `CONTRACT.md` — frozen wire contract and the documented differences.
- `MIGRATION.md` — code mapping, state import, unit, sequence.
- `VALIDATION.md` — evidence, measurements and gap register.
- `BLOCKED-HOST.md` — every step that needs the production host, with commands.
- `deploy/` — hardened unit and environment-file template.
- `scripts/` — lab harness, preflight, soak and rollback drill.

Nothing in this repository touches production. The Go binary has never run on
the production host; every "CLOSED" gate below was closed in a lab against a
real Docker engine (29.10.1, Linux) and the unmodified Python executor.

## 1. Decision

| Question | Answer |
|---|---|
| Is the Go code contract-complete? | **Yes.** 31-step side-by-side against the real Python executor: 22 byte-identical, 3 differing only in wall-clock fields, 6 deliberate defensive differences, all documented in `CONTRACT.md` §9. |
| Is it safe for shadow/soak on a lab host? | **Yes.** Real Docker, real alias switch, real rollback, cancellation and stop/kill behaviour measured. |
| Is production cutover approved by this document? | **No.** Cutover requires the host gates (§4, `OPEN-HOST`) to close, the 24 h soak to pass and the window to be approved. |

**Cutover is GO only when every row of §3 is CLOSED.**

## 2. Exit criteria (what "green" means)

1. `go test ./...`, `go vet ./...`, `gofmt -l .` clean; static linux binary built
   from the same commit that is installed (record `sha256sum`).
2. Side-by-side diff with the Python executor: every step `IDENTICAL` or
   `SAME (timestamps only)`, except the six documented differences.
3. 24 h soak: 0 non-200 on `/health`, p99 < 10 ms, service RSS < 60 MiB, no
   candidate-container leak.
4. Rollback drill passed on the target (two deploys + rollback, alias moves and
   returns).
5. `preflight.sh` with no `FAIL`.
6. Window approved in writing, with the operator, the rollback owner and the
   time box recorded in §7.

## 3. Gate register

Status legend: **CLOSED-LAB** (proven here), **CLOSED-DOC** (proven from source
and pinned by test), **OPEN-HOST** (needs the production host), **ACCEPTED**
(documentado, risco aceito com mitigação).

| # | Gate | Status | Evidence / next action |
|---|---|---|---|
| G0 | Build, vet, gofmt, tests, static linux binary | CLOSED-LAB | `go test ./...` 8 packages ok (new contract pins: wrong-type bodies, query routing, shutdown-budget warning); `CGO_ENABLED=0 GOOS=linux` build, ELF static |
| G1 | Docker real: hardened create, network alias, smoke by container IP, alias switch, rollback | CLOSED-LAB | Real Docker 29.10.1: `ReadonlyRootfs=true`, `User=65532:65532`, `CapDrop=[ALL]`, memory 128 MiB, pids 128, tmpfs flags, `no-new-privileges`, no published ports, alias on `cloudif-publications`; deploy/rollback/replay all green |
| G2 | Python × Go side-by-side, same inputs, same daemon | CLOSED-LAB | 31 steps: 22 `IDENTICAL`, 3 `SAME (timestamps only)`, 6 documented differences. `deploy/rollback/health` bodies byte-identical |
| G3 | 24 h soak (RSS, `/health` p99, error rate, no leaks) | **OPEN-HOST** (20 min lab run passed) | 20 min real-Docker soak: see `VALIDATION.md`; run `scripts/soak.sh --duration 24h` on the host |
| G4 | Shutdown budget vs deploy budget | CLOSED-LAB (engineering) / OPEN-HOST (stage verify + apply at T+3) | A/B measured: with `SHUTDOWN_TIMEOUT=20s` a stop inside a 29 s deploy aborts it (no state, leftover container); with `120s` the deploy completes and the process exits 0. Unit sets `TimeoutStopSec=210s`, env sets `SHUTDOWN_TIMEOUT=180s`; startup warns when the budget is inverted. Pre-window gate: stage unit/env under `/root/phe-stage` and run `systemd-analyze verify` (§5.1); never overwrite the live Python unit/env before T+3; apply and verify `TimeoutStopUSec=210000000` at T+3 |
| G5 | `docker image inspect` failure → `400 image_not_found` | CLOSED-DOC | Python line 12–13 wraps **any** exception (daemon down included) into `image_not_found`; Go identical. No divergence, no 502 |
| G6 | Wrong JSON types (numeric ids, `null`, array) | CLOSED-DOC + CLOSED-LAB | Python: `project_slug` non-string → `project_not_allowed`; `execution_id` non-string → `invalid_execution_id` (it stringifies); numeric `artifact_image_id` → **502** (TypeError); `null`/array → **502**. Go answers 400 with the field code. Deliberate, pinned by `TestWrongJSONTypesFollowDocumentedDifference` |
| G7 | Empty body | CLOSED-DOC + CLOSED-LAB | Python `read(0) or b'{}'` → key-set failure → `400 invalid_request`; Go identical |
| G8 | `import-state` from the real `state.sqlite3` | CLOSED-LAB | Real Python-produced DB (2 releases, one `rolled_back`, current=1): imported fields identical (`current_release_id`, ids, statuses, timestamps, `health_sha256`, `result`) |
| G9 | `cloudif_job_duration_seconds` is a summary without quantiles | ACCEPTED | Dashboards use `_sum`/`_count`; no contract impact |
| G10 | Coverage of `cli` / `state` below 70 % | ACCEPTED | Error paths of `serve`/`import-state` are exercised by the lab; a bind-based test is not worth the flake |
| G11 | `go.mod` requires Go 1.26.3 | ACCEPTED | Ship the static binary; no toolchain needed on the host |
| G12 | `/readyz` is public and calls Docker | ACCEPTED | Contract addition; 3 s budget; monitor scrape volume |
| G13 | Test harness ignored almost all overrides | CLOSED-LAB | `newHarnessWith` now honours every field; no test relied on the old behaviour |
| G14 | Candidate must answer `/__cloudif_health` within ~2 s | ACCEPTED (operational) | Same as Python: settle 2 s then a single pre-switch smoke; a slower artifact fails `502 operation_failed`. Documented here so nobody debugs it as a migration defect |
| G15 | Releases created under Go are invisible to Python after a rollback | ACCEPTED (documented) | See §6 L3; quiet window + recorded `state.json` |
| G16 | Containers from older releases are never reaped (Python does the same) | ACCEPTED (operational) | Host hygiene only; `preflight.sh` reports the count; the soak fails on any new `cloudif-prod-h-*` (`--allowed-new-containers 0`) |
| G17 | Unit/env overwrite risk: Go and Python share the same unit name and env path | CLOSED-DOC | Pre-window staging (§5.1) verifies `systemd-analyze verify` without touching the live unit/env; T+3 backs up live files, installs staged copies, checks `TimeoutStopUSec=210000000`; env is built from the existing token, never from the template placeholder |
| G18 | SQLite copy consistency in WAL mode | CLOSED-DOC | Shadow, import and L0/T+0 use `sqlite3 .backup` + `PRAGMA integrity_check` instead of copying only `state.sqlite3`; L0 backs up the real unit/drop-ins/env, not just `systemctl cat` |

## 4. What is still OPEN and who closes it

| Item | Owner | Where |
|---|---|---|
| 24 h soak on the target host | operator | `BLOCKED-HOST.md` §4 |
| Stage unit/env and run `systemd-analyze verify` before the window | operator | `BLOCKED-HOST.md` §5.1 |
| Apply unit + env file, verify `TimeoutStopSec` | operator | `BLOCKED-HOST.md` §5 |
| `systemd-analyze verify` and a SIGTERM during a deploy | operator | `BLOCKED-HOST.md` §5.3 |
| `import-state` over a **copy** of the production DB and reconcile with `/v1/status` | operator | `BLOCKED-HOST.md` §6 |
| Replay of recorded real broker requests (optional hardening) | operator | `BLOCKED-HOST.md` §3 |
| Written window approval | operator + parent | §7 |

## 5. Window procedure

Time box: 30 min of change, 60 min of observation. No deploys, no promotions
and no Komodo sync during the window.

| T | Action | Success signal |
|---|---|---|
| T-24 h | `scripts/preflight.sh`; stage unit/env and run `systemd-analyze verify` (safe, no live unit change: `BLOCKED-HOST.md` §5.1); start the 24 h soak | no `FAIL`, verify silent, soak PASS |
| T-60 m | Freeze deploys; announce; record the rollback owner | ack in the channel |
| T-15 m | Capture evidence: `/v1/status`, binary sha256, live SQLite consistent `.backup` (prefix `T15`), live unit file + drop-ins and env file backup (`BLOCKED-HOST.md` §5.2) | files stored with hashes |
| T-0 | `systemctl stop cloudif-production-homologation-executor` (Python) | unit inactive |
| T+0 | Final consistent SQLite copy **after** the stop: `sqlite3 ... ".backup '/root/phe-cutover.sqlite3'"` + `PRAGMA integrity_check`; sha256 both; compare its `current` with the T-15 capture | `ok`, ids equal (record any difference) |
| T+1 m | `import-state --from /root/phe-cutover.sqlite3 --to .../state.json --force`; archive any pre-existing `state.json`; compare `current_release_id` with captured `current.id` | equal |
| T+3 m | Install the staged unit + env (never the raw template over the live env); `daemon-reload`; `systemd-analyze verify` | unit clean, `TimeoutStopUSec=210000000` |
| T+5 m | `systemctl start`; `/health`, `/readyz`, `/v1/status`, `/metrics` | §5.1 checklist |
| T+10 m | Replay the last `execution_id` from history | `idempotent:true`, no new container |
| T+15 m | Rollback drill (`scripts/rollback-drill.sh --image <current image_id> --allow-production`), only with explicit approval; it adds 2 releases and leaves the pointer on the first drill release (same image) | drill PASS |
| T+30 m | Close window; keep observation for 24 h | no 5xx, alias stable |

### 5.1 Post-start checklist (exact)

```sh
curl -s http://10.62.91.2:18217/health
# {"ok":true,"service":"production-homologation-executor","project_slug":"atalhos-cloudif-iff1860746","atomic_switch":true,"secrets_exposed":false}
curl -s http://10.62.91.2:18217/readyz            # {"ok":true}
curl -s -H "Authorization: Bearer $TOKEN" http://10.62.91.2:18217/v1/status | python3 -c 'import json,sys; d=json.load(sys.stdin); print(d["current"]["id"], len(d["history"]))'
# must equal the id captured from the Python instance
curl -s http://10.62.91.2:18217/metrics | grep cloudif_state_releases
sha256sum /usr/local/lib/cloudif/production-homologation-executor/production-homologation-executor
```

The first start must log `state loaded` with the imported release count and,
because the env file sets `SHUTDOWN_TIMEOUT=180s`, **must not** log
`shutdown budget below deploy budget`.

## 6. Rollback

Three independent layers. The first is sufficient for a normal cutover; the
others exist because a stop in the wrong millisecond can leave the alias
detached.

### L0 — before touching anything

Back up the **actual** live unit file(s), every drop-in, the env file (contains
the token, so keep it 0600) and a consistent SQLite snapshot. `systemctl cat`
alone is not a restorable unit file.

```sh
install -d -m 0700 /root/phe-backup
UNIT=$(systemctl show cloudif-production-homologation-executor -p FragmentPath --value)
cp -a "$UNIT" /root/phe-backup/
for d in $(systemctl show cloudif-production-homologation-executor -p DropInPaths --value); do
  [ -n "$d" ] && cp -a --parents "$d" /root/phe-backup/
done
systemctl cat cloudif-production-homologation-executor > /root/phe-backup/unit.cat.before
cp -a /etc/cloudif/production-homologation-executor.env /root/phe-backup/
curl -s -H "Authorization: Bearer $TOKEN" http://10.62.91.2:18217/v1/status > /root/phe-status.before.json
# WAL: use .backup (or copy sidecars only with Python stopped). Never copy the bare db alone.
sqlite3 /var/lib/cloudif/production-homologation/state.sqlite3 \
  ".backup '/root/phe-backup/state.sqlite3.before'"
sqlite3 /root/phe-backup/state.sqlite3.before 'PRAGMA integrity_check;'
sha256sum /root/phe-status.before.json /root/phe-backup/state.sqlite3.before "$UNIT"
```

### L1 — return to Python (expected path)

```sh
systemctl stop cloudif-production-homologation-executor        # Go
cp -a /var/lib/cloudif/production-homologation/state.json \
      /root/phe-backup/state.json.go-$(date +%s)               # forensics
# restore the live unit/env files from L0 (drop-ins too if any were added)
install -m 0644 /root/phe-backup/cloudif-production-homologation-executor.service \
  /etc/systemd/system/cloudif-production-homologation-executor.service
install -m 0600 /root/phe-backup/production-homologation-executor.env \
  /etc/cloudif/production-homologation-executor.env
systemctl daemon-reload
systemctl start cloudif-production-homologation-executor
curl -s http://10.62.91.2:18217/health
curl -s -H "Authorization: Bearer $TOKEN" http://10.62.91.2:18217/v1/status | head -c 200
```

`/readyz` answering 404 is expected on Python. `state.sqlite3` is authoritative
again, so if Go created releases during the window, Docker's alias may point at
a Go release that Python's `/v1/status` does not know. Compare the Python
`current.container_name` with the alias owner (L2 commands) and reconcile the
alias with L2; the archived `state.json` is the only record of those releases
(L3).

### L2 — alias detached or owned by the wrong container

Symptom: `/health` works, but the publication path does not; no container — or
the wrong container — owns the alias. `docker network inspect .Containers` only
lists `Name`/IP, so inspect each endpoint's aliases:

```sh
for n in $(docker network inspect cloudif-publications --format '{{range .Containers}}{{.Name}} {{end}}'); do
  printf '%s ' "$n"
  docker inspect -f '{{json .NetworkSettings.Networks}}' "$n" | python3 -c 'import json,sys; d=json.load(sys.stdin); n=d.get("cloudif-publications") or {}; print(n.get("Aliases") or [])'
done
```

Pick `TARGET`: `current.container_name` from `/v1/status` (or the previous
release when the switch died before persisting). Validate it before attaching
the alias — the candidate image is often `scratch` and has no `wget`/`sh`:

```sh
TARGET=cloudif-prod-h-<suffix>
docker inspect -f '{{.State.Running}}' "$TARGET"
docker network connect cloudif-publications "$TARGET" 2>/dev/null || true   # plain if absent
IP=$(docker inspect -f '{{with (index .NetworkSettings.Networks "cloudif-publications")}}{{.IPAddress}}{{end}}' "$TARGET")
curl -sS -m 2 "http://$IP:8080/__cloudif_health"          # candidate alive before alias
```

Detach the alias from any stale owner, then attach it to `TARGET`:

```sh
for n in $(docker network inspect cloudif-publications --format '{{range .Containers}}{{.Name}} {{end}}'); do
  if [ "$n" != "$TARGET" ] && docker inspect -f '{{json .NetworkSettings.Networks}}' "$n" | grep -q '"cloudif-prod-homologation"'; then
    docker network disconnect cloudif-publications "$n"
  fi
done
docker network disconnect cloudif-publications "$TARGET" 2>/dev/null || true
docker network connect --alias cloudif-prod-homologation cloudif-publications "$TARGET"
docker inspect -f '{{json .NetworkSettings.Networks}}' "$TARGET" | grep -q '"cloudif-prod-homologation"'
curl -sS -m 2 "http://$IP:8080/__cloudif_health"
```

Then re-issue the deploy with the same `execution_id` (idempotent) or run the
rollback once the state is consistent again. Never attach the alias to a
container that failed the health probe.

### L3 — data created under Go

Releases written while Go was active exist only in `state.json`. After L1 the
Python executor reads `state.sqlite3` and cannot see them:

- idempotency for those `exe_` ids is lost until the next cutover;
- `previous_release_id` chains continue from the SQLite view;
- mitigation: cut over in a quiet window, record `state.json` (hash in §7), and
  never re-import after a rollback (SQLite is authoritative again).

### L4 — if the Go service must be abandoned entirely

```sh
systemctl disable --now cloudif-production-homologation-executor
cp -a /var/lib/cloudif/production-homologation/state.json \
      /root/phe-backup/state.json.abandoned-$(date +%s)
install -m 0644 /root/phe-backup/cloudif-production-homologation-executor.service \
  /etc/systemd/system/cloudif-production-homologation-executor.service
install -m 0600 /root/phe-backup/production-homologation-executor.env \
  /etc/cloudif/production-homologation-executor.env
systemctl daemon-reload
systemctl start cloudif-production-homologation-executor
systemctl is-active cloudif-production-homologation-executor
```

Remove `state.json` only after archiving it; the Python unit never reads it.
If the Go unit had an extra drop-in, delete it from `/etc/systemd/system/<unit>.d/`
before `daemon-reload`; if the alias was left detached, run L2.

## 7. Decision record

| Field | Value |
|---|---|
| Cutover approved by | _pending_ |
| Window | _pending_ |
| Binary sha256 | _pending_ |
| `state.json` sha256 (post-import) | _pending_ |
| Side-by-side report | `scripts/lab-real-docker.sh` output, `VALIDATION.md` §4 |
| Soak report | `soak/summary.md` from `scripts/soak.sh` |
| Rollback drill | `scripts/rollback-drill.sh` output |
| Staged `systemd-analyze verify` | _pending_ (`BLOCKED-HOST.md` §5.1) |
| Unit applied / `TimeoutStopUSec=210000000` | _pending_ (T+3, `BLOCKED-HOST.md` §5.2) |
| Final post-stop SQLite `.backup` sha256 | _pending_ (T+0) |
| Rollback owner | _pending_ |
| Rollback decision deadline | _pending_ |

## 8. Evidence index

| Artifact | Where |
|---|---|
| Side-by-side captures (31 steps, Python and Go) | lab `out/python`, `out/go`, `out/diff-report.txt` |
| Real-Docker deploy/rollback JSON | lab captures (`deploy_1.body`, `rollback_ok.body`) |
| Cancellation proof (client gone, deploy completed) | `state.json` + `docker inspect` alias, `VALIDATION.md` §5.4 |
| Stop/kill A/B | `VALIDATION.md` §5.5 |
| Real `state.sqlite3` import | `VALIDATION.md` §5.6 |
| Test suite | `go test ./...`, `go test -race ./internal/homologation ./internal/httpapi` |
