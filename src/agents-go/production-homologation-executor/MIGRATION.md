# MIGRATION — Python → Go

Source: `cloudif-production-homologation-executor.py` (88 lines, release
`cycle120d-…-20260728`, port 18217).
Target: `production-homologation-executor` (Go 1.26.3, static, stdlib only).

This document is the cutover plan. Nothing here has been executed on
production; the implementation lives outside the host and no effect was
applied during the migration.

## 1. Code mapping

| Python (88 lines) | Go | Notes |
|---|---|---|
| module constants (`DB`, `HOST`, `PORT`, `NETWORK`, `ALIAS`, `SLUG`) | `internal/domain/release.go`, `internal/config/config.go` | same defaults, env-overridable |
| `db()`, `current()`, SQL schema | `internal/state/store.go`, `internal/domain/release.go` | JSON document instead of SQLite; same release columns |
| `auth()` | `internal/httpapi/server.go` (`authorized`) | constant-time compare, fail closed |
| `image_proof()` | `internal/runtime/dockercli.go` (`ProveImage`) + service pre-check | same regex and rootless rule |
| `running()`, `smoke()`, `connect_alias()`, `disconnect()`, `connect_plain()` | `internal/runtime` | Docker behind a `Runtime` interface |
| `create_container()` | `internal/homologation` (`candidateSpec`) + runtime `Create` | identical hardening flags |
| `deploy()` | `internal/homologation.Service.Deploy` | same order, idempotency by `execution_id` |
| `rollback()` | `internal/homologation.Service.Rollback` | same order, `rbk_` validation |
| `status()` | `internal/homologation.Service.Status` | history limit 10, `result_json` string |
| `H.do_GET` / `H.do_POST` | `internal/httpapi/server.go` | same envelopes, headers and auth order |
| `ThreadingHTTPServer((HOST, PORT))` | `internal/cli` + `net/http.Server` | read/write/idle timeouts, graceful shutdown |

## 2. Pre-cutover gates

The authoritative gate register, with status and owner per gate, is
[CUTOVER.md](CUTOVER.md) §3. Summary:

1. `go test ./...` and `go vet ./...` green (they are — see STATUS.md).
2. `CGO_ENABLED=0 go build -trimpath -ldflags "-s -w"` produces a static
   binary.
3. Contract review against `CONTRACT.md` by the parent/operator.
4. Real-Docker equivalence: `scripts/lab-real-docker.sh` (Python × Go,
   same daemon) — **done in the lab**, see VALIDATION.md §5.
5. Shadow run on a lab host or a non-production port, replaying real
   requests; compare bodies with the Python executor (`BLOCKED-HOST.md` §2–§3).
6. 24 h soak: RSS, `/health` p99, error rate, no container leaks
   (`scripts/soak.sh`, `BLOCKED-HOST.md` §4).
7. Approval of the cutover window (`CUTOVER.md` §7).

## 3. State import (run before first start)

The legacy database is untouched and stays as the rollback state.

```sh
sudo install -d -m 0750 /var/lib/cloudif/production-homologation
sudo /usr/local/lib/cloudif/production-homologation-executor/production-homologation-executor \
  import-state \
  --from /var/lib/cloudif/production-homologation/state.sqlite3 \
  --to   /var/lib/cloudif/production-homologation/state.json
```

- Requires the `sqlite3` CLI (3.33+ for `-json`). The import is read-only.
- `--force` is required to overwrite an existing `state.json`.
- Verify: `jq '.current_release_id, (.releases|length)' state.json` matches
  the Python `/v1/status` `current.id` before the cutover.
- If the CLI is unavailable on the host, run the import from an
  administrative workstation against a copy; never install a Go SQLite
  driver into this module.

## 4. systemd unit (hardened)

Keep the unit name `cloudif-production-homologation-executor.service`.
Python runs as root only because of the Docker socket; the Go service keeps
that requirement but adds confinement that the original lacked.

The unit is versioned at
[`deploy/cloudif-production-homologation-executor.service`](deploy/cloudif-production-homologation-executor.service)
and the environment template at
[`deploy/production-homologation-executor.env.example`](deploy/production-homologation-executor.env.example).
Install them as-is; do not copy an inline block from this document.

Key settings and why:

| Setting | Value | Why |
|---|---|---|
| `After=docker.service` + `Wants=network-online.target` | — | the original units used only `Requires=` and systemd gave up permanently on dependency failure (`forja-code.md` §9); `Restart=on-failure` + `RestartSec=5s` close that |
| `StartLimitIntervalSec=60`, `StartLimitBurst=3` | — | a unit that flaps must stop, not spin |
| `TimeoutStopSec=210s` | 210 s | must exceed `CLOUDIF_HOMOLOGATION_SHUTDOWN_TIMEOUT` (180 s) so `systemctl stop` waits for an in-flight deploy |
| `KillMode=mixed` | — | SIGTERM reaches the service only; the transient `docker` CLI children finish on their own |
| `MemoryMax=256M` | 256 MiB | the service is ~23 MiB RSS; a transient `docker` CLI child can take ~30 MiB, so 64 MiB left no headroom |
| `TasksMax=64` | — | deploy and rollback are serialized and run one docker command at a time |
| `ReadWritePaths=/var/lib/cloudif/production-homologation /run/docker.sock` | — | `ProtectSystem=strict` makes everything else read-only, including the socket path (`/var/run` is a symlink to `/run`) |
| `RestrictAddressFamilies=AF_UNIX AF_INET AF_INET6` | — | Docker socket + HTTP smoke + the bind address |

The shutdown budget is the one setting that differs from the original proposal
of 20 s. Evidence (`VALIDATION.md` §5.5): with `SHUTDOWN_TIMEOUT=20s`, a
`SIGTERM` that lands inside a 29 s deploy makes `Shutdown` return at its
deadline while the deploy is still running; the process exits with
`graceful shutdown: context deadline exceeded`, no state is written and a
`cloudif-prod-h-*` container is left in `Created`. With `120s` the same test
completes the deploy, writes the release and exits 0. The service now logs
`shutdown budget below deploy budget` at startup when the two are inverted.

Environment file:

```sh
CLOUDIF_PRODUCTION_HOMOLOGATION_TOKEN=<same secret as today>
CLOUDIF_HOMOLOGATION_SHUTDOWN_TIMEOUT=180s
# optional, defaults already match production:
# CLOUDIF_HOMOLOGATION_BIND=10.62.91.2:18217
# CLOUDIF_HOMOLOGATION_STATE_PATH=/var/lib/cloudif/production-homologation/state.json
```

Notes:

- Exactly one instance may run per host: `state.json` is a single-writer
  document and systemd owns the lifecycle.
- The token stays in the `EnvironmentFile` (mode 0600, root) and is never in
  `argv` or logs. `Config.Redacted()` logs only `token_configured=true`.
- `/readyz` exposes Docker/state readiness for the future probe; `/healthz`
  never touches a dependency.

## 5. Cutover sequence

The full sequence with timings, checklists and the decision record is
[CUTOVER.md](CUTOVER.md) §5. The steps, in order:

1. Announce the window; no deploys during it.
2. Capture evidence: `curl -H "Authorization: Bearer $TOKEN"
   http://10.62.91.2:18217/v1/status` → save the body; save the binary and
   `state.sqlite3` hashes (`CUTOVER.md` §6 L0).
3. `systemctl stop cloudif-production-homologation-executor` (Python).
4. After the stop, take a final consistent copy with `sqlite3 ... ".backup
   '/root/phe-cutover.sqlite3'"` + `PRAGMA integrity_check` (never copy only
   the bare WAL db while Python runs); run the state import (§3) from that
   copy; compare `current_release_id` with the captured `current.id`.
5. Install the **staged** unit/env (built from the existing token in
   `BLOCKED-HOST.md` §5.1, applied in §5.2) after backing up the live
   unit/drop-ins/env; `systemctl daemon-reload`; `systemd-analyze verify`;
   confirm `TimeoutStopUSec=210000000`.
6. `systemctl start cloudif-production-homologation-executor`.
7. Verify (`CUTOVER.md` §5.1):
   - `curl http://10.62.91.2:18217/health` → exact Python body;
   - `curl /readyz` → `{"ok":true}`;
   - `curl /v1/status` with the token → same `current.id`, same history;
   - replay the last `execution_id` from history → `"idempotent":true` and
     **no** Docker calls (check `journalctl` and `docker ps` timestamps);
   - `curl /metrics` shows `cloudif_state_releases` equal to the imported
     count.
8. Only with explicit approval: run `scripts/rollback-drill.sh` in a quiet
   window and confirm the alias moves and returns.
9. Soak 24 h with `scripts/soak.sh`; compare RSS (`systemd-cgtop`),
   `/health` p99 and error rate against the Python baseline.

## 6. Rollback

The Python release and its `state.sqlite3` remain in place for the whole
first cutover cycle.

The full procedure, with the alias-recovery layer and the data caveat, is
[CUTOVER.md](CUTOVER.md) §6. Short form:

1. `systemctl stop cloudif-production-homologation-executor` (Go).
2. Re-enable/start the Python unit (same unit name, previous `ExecStart`).
3. Restore the real unit file, drop-ins and env file backed up in
   `CUTOVER.md` §6 L0 (not just `systemctl cat`); the binary does not touch
   `/srv/cloudif/app-pointers`. If the alias was left detached or points at a
   Go-only release, repair it with L2 (host-side smoke via container IP).
4. Restore traffic; the alias and containers are Docker state and survive
   either implementation.

If the stop/kill landed **inside** the alias switch, the publication endpoint
can be detached from every container. That is a Docker-level repair, not a
code-level one (`CUTOVER.md` §6 L2):

```sh
docker network inspect cloudif-publications --format '{{range .Containers}}{{.Name}} {{end}}'
docker network connect --alias cloudif-prod-homologation cloudif-publications cloudif-prod-h-<suffix>
```

Known consequence: releases created while Go was active exist only in
`state.json`. After a rollback they are invisible to Python (its SQLite is
stale), so idempotency for those `exe_` ids is lost until the next cutover.
Mitigation: cut over in a quiet window, keep the window short, and re-import
is impossible after rollback (SQLite is authoritative again). Record the
`state.json` next to the database for forensics.

## 7. Equivalence tests (must pass before cutover)

Result column is the real-Docker lab run (`VALIDATION.md` §5).

| # | Test | Expected | Result (lab) |
|---|---|---|---|
| 1 | Replay of a known `execution_id` from the imported history | `200`, `idempotent:true`, no container created (`docker ps` unchanged) | PASS — replay body identical Python × Go, no new container |
| 2 | Deploy with a candidate whose health never answers | `502 operation_failed`, state unchanged | PASS — 502, no release written (slow-start artifact, G14) |
| 3 | Deploy with `Config.User=root` image | `400 image_not_rootless` | PASS — identical body on both |
| 4 | Two concurrent deploys | serialized, two releases, alias on the newest | PASS — mutex; alias ends on release 2 (`-race` test too) |
| 5 | `SIGKILL` during deploy | state not advanced; leftover `cloudif-prod-h-*` removed by the next deploy's `rm -f` | PASS — see §5.5 (SIGTERM abort left a `Created` container; the next deploy reaped it) |
| 6 | Rollback with the previous container stopped | `502 operation_failed`, alias unchanged | PASS — 502 identical, alias stays on the current release |
| 7 | Side-by-side body diff Python vs Go (health/status/deploy/rollback) | identical keys, values, status codes and headers | PASS — 22/31 byte-identical, 3 timestamps-only, 6 documented |
| 8 | Resource comparison | RSS < 50 MB, `/health` p99 < 10 ms | PASS — 22.7 MiB service RSS, p99 1.95 ms at 20 rps |

## 8. What this migration deliberately does not do

- No production, SSH, Docker daemon or secret is touched by the repository
  or its tests.
- No new SQLite database or driver; the legacy file is read-only input.
- No new port, unit name, network, alias, container prefix or route is
  invented for the existing surface.
- No Komodo/gateway change; the executor remains a plain HTTP service behind
  the existing brokers.
