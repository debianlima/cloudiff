# komodo-agent — CUTOVER

**Status:** gate plan, not an authorisation. Nothing in this document was
executed against production. `VALIDATION.md` records the local gates that did
run; `BLOCKED-CONTRACT.md` records the routes that must not be switched on.

**Current surface:** 54 of 66 routes implemented, 12 explicit 501.
**Contract:** `komodo-agent/1` · **Port:** 18098 (legacy) / 18099 (shadow).
**Linux binary (this round):** `sha256 36985edce9e6c46820c51c8781c1c5babba6ceda535eea545b8cf2b093bcbe48`.

## 0. Decision summary

| Question | Answer |
|---|---|
| Can the whole of 18098 move to Go today? | **No.** 12 routes are 501, including `destroy`, project rollback, terminals/preview snapshot, authz and the remaining publication flows. `ensure`, `runtime-info`, the read-only base/preview/release status routes and the base/preview lifecycle writes (`base/ensure`, `base/snapshot`, `preview/ensure`, `preview/recreate`) are now in Go. |
| What can move first? | The read-only surface on 18099 (shadow), then the stack lifecycle subset. |
| What must stay on the legacy process? | Any path in `BLOCKED-CONTRACT.md` that its caller still uses. Either keep a router in front, or keep the legacy unit on a second port during the window. |
| Rollback window | Legacy SQLite is never touched by the Go agent; rollback is a unit swap, target < 5 minutes. |
| Mandatory state backend for mutating routes | PostgreSQL. `start|stop|restart|deploy-if-changed` need `cloudiff_executor.integrations`; the JSONL fallback answers 503 `integration_store_unavailable`. |

## 1. Gates

Each gate is a hard stop. A gate is only PASS when the named evidence exists and
is attached to the change record.

### G0 — build and quality (local, repeatable)

```bash
cd C:/Users/aluno/pgh-work/cloudiff-go/agents/komodo-agent
export GOCACHE=C:/Users/aluno/AppData/Local/hermes/cache/go-build-cloudiff
export GOTMPDIR=C:/Users/aluno/AppData/Local/hermes/cache/go-tmp-cloudiff

gofmt -l cmd internal                 # must print nothing
go test -count=1 ./...                # RC 0, 107 tests
go vet ./...                          # RC 0
go test -race -count=1 ./...          # RC 0
go build -trimpath -o bin/komodo-agent ./cmd/komodo-agent
CGO_ENABLED=0 GOOS=linux GOARCH=amd64 \
  go build -trimpath -ldflags "-s -w" -o bin/komodo-agent-linux-amd64 ./cmd/komodo-agent
file bin/komodo-agent-linux-amd64     # ELF 64-bit, statically linked, stripped
```

PASS evidence: command output, return codes, binary hash (`sha256sum`).

### G1 — route inventory and honesty

```bash
curl -s -H "X-CloudIF-Token: $KOMODO_AGENT_TOKEN" http://127.0.0.1:18099/agent/routes \
  | jq '{route_count, implemented_count, unimplemented_count}'
# expected: 66 / 54 / 12
curl -s -H "X-CloudIF-Token: $KOMODO_AGENT_TOKEN" http://127.0.0.1:18099/agent/routes \
  | jq -r '.routes[] | select(.implemented==false) | "\(.method) \(.path) \(.reason)"'
```

PASS evidence: the 12 rows above match `BLOCKED-CONTRACT.md` one-for-one. Any
route that returns 501 without `reason` + `legacy_ref` is a failure.

### G2 — configuration preflight

```bash
/usr/local/bin/komodo-agent -check-config     # used as ExecStartPre
```

PASS: `ok:true`, secret-free summary, RC 0. FAIL: RC 1/2/3. `ExecStartPre` is
written with `-` so a bad config does not hide the unit log, but the process
still fails closed.

Required for the mutating subset:

- `KOMODO_AGENT_AUTH_MODE=strict`
- `KOMODO_AGENT_TOKEN` set
- `KOMODO_PUBLICATION_TOKEN` set (telemetry/publication callers)
- `CLOUDIF_MULTISERVICE_DEPLOYMENT_EXECUTOR_TOKEN` set (executor gateway)
- `KOMODO_AGENT_STATE=postgres` + `KOMODO_AGENT_STATE_DSN` + a linked driver
- `FORGEJO_TOKEN` only if `rollback-branch` is admitted
- `KOMODO_AGENT_HOST` explicitly `10.62.91.2` at cutover

### G3 — shadow on 18099 (read-only)

```bash
install -m 0640 -o root -g cloudiff-komodo \
  /etc/cloudif/komodo-agent.env /etc/cloudif/komodo-agent-go.env
printf '\nKOMODO_AGENT_HOST=127.0.0.1\nKOMODO_AGENT_PORT=18099\nKOMODO_AGENT_AUTH_MODE=compat\nKOMODO_AGENT_STATE=jsonl\n' \
  >> /etc/cloudif/komodo-agent-go.env
systemctl start cloudif-komodo-agent-go-shadow.service
```

Compare, with the same inputs and `jq -S` normalisation:

```bash
for p in /health /status '/komodo/project/status?project=<slug>' \
         '/komodo/project/commits?project=<slug>&limit=5' \
         '/komodo/deployments?project=<slug>'; do
  curl -s "http://10.62.91.2:18098$p"                      > /tmp/legacy.json
  curl -s -H "X-CloudIF-Token: $KOMODO_AGENT_TOKEN" \
       "http://127.0.0.1:18099$p"                          > /tmp/go.json
  diff -u <(jq -S . /tmp/legacy.json) <(jq -S . /tmp/go.json) || true
done
```

PASS: only the differences listed in `CONTRACT.md` §10. Any extra diff is a bug
and blocks the next gate. `/readyz` is expected to be 503 until Komodo and the
state backend are healthy.

### G4 — lab mutating smoke (no production)

Use a fake Komodo and Forgejo (the Go tests do this) or a disposable lab stack:

```bash
go test -count=1 ./internal/api -run 'TestStack|TestRollback|TestReturn|TestDeployFull|TestStackHTTPSmoke'
```

Manual probes against a lab instance:

```bash
# stack lifecycle (integration seeded in the lab Postgres)
curl -s -X POST -H "X-CloudIF-Token: $KOMODO_AGENT_TOKEN" -H 'Content-Type: application/json' \
  -d '{"project":"<slug>","actor":"cutover-smoke"}' \
  http://127.0.0.1:18099/komodo/stack/restart | jq '{ok,action,attempts:(.attempts|length),audit}'

# deploy-full without host rebuild
curl -s -X POST -H "X-CloudIF-Token: $KOMODO_AGENT_TOKEN" -H 'Content-Type: application/json' \
  -d '{"project":"<slug>","force_rebuild":false,"wait_for_completion":true,"max_wait_seconds":90}' \
  http://127.0.0.1:18099/komodo/project/deploy-full | jq '{ok,deploy_status,audit}'

# must stay 501
curl -s -o /dev/null -w '%{http_code}\n' -X POST \
  -H "X-CloudIF-Token: $KOMODO_AGENT_TOKEN" -H 'Content-Type: application/json' \
  -d '{"project":"<slug>"}' http://127.0.0.1:18099/komodo/stack/destroy   # 501
```

PASS: every action that returns `ok:true` is visible in Komodo and in the audit
row; every failure is 4xx/5xx with a body. A 200 with `ok:false` for a route
documented as 200/422 is acceptable only where `CONTRACT.md` says so.

### G5 — state and audit reconciliation

```bash
curl -s -H "X-CloudIF-Token: $KOMODO_AGENT_TOKEN" \
  'http://127.0.0.1:18099/komodo/deployments?project=<slug>' | jq '.items[0]'
```

PASS: new rows appear with `action` = the route action, `status` = `ok|failed`,
non-empty `request_json`/`response_json`. `operation_status` is `unavailable`
when the row has operation ids (Mongo enrichment not ported) — that is expected,
not a failure.

### G6 — cutover authorisation

- [ ] G0–G5 evidence attached.
- [ ] Callers of every 501 route identified; each is either unused or pinned to
      the legacy process.
- [ ] Rollback rehearsal timed (< 5 min) on a non-production host.
- [ ] Operator approval recorded (ADR-0001).
- [ ] Route admission set written down (see §2).

## 2. Route admission sets

Use the smallest set that satisfies the caller. Do not admit a route because it
is implemented; admit it because a caller needs it.

| Set | Routes | Preconditions |
|---|---|---|
| R0 read-only | health/readyz/metrics, `/agent/routes`, `/status`, `/auth/test`, project status, commits, deployments, executor gateway | G0–G3 |
| R1 stack lifecycle | R0 + `stack/pull`, `deploy`, `deploy-if-changed`, `start`, `stop`, `restart`, `rollback` | G4–G5, PostgreSQL `integrations` populated |
| R2 rollback orchestration | R1 + `rollback-commit`, `return-main`, `return-git-main`, `rollback-branch` | Forgejo write token; lab proof that the stack returns to the requested commit/branch |
| R3 deploy orchestration | R1 + `deploy-full` (+ aliases) | `force_rebuild` callers confirmed false; 90s polling budget accepted by the caller |
| R4 smoke | `stack/http-smoke` | publication token; fixed target reachable from the agent host |
| R5 host diagnostics | R0 + `containers/telemetry`, `project/runtime-inspect`, `project/audit` | publication token; `docker` CLI on PATH (`git` for runtime-inspect); `/etc/komodo/stacks` readable; no SQLite |
| R6 repair | R5 + `project/repair` | R5 + Komodo terminal create/delete permission; explicit operator approval for Pull/Deploy |
| R7 base/preview writes | R0 + `project/base/ensure`, `project/base/snapshot`, `project/preview/ensure`, `project/preview/recreate` | PostgreSQL `sql/0003` applied; DockerOps allowlist; `/etc/komodo/stacks`, `/srv/cloudif/stage-runtime` and `/srv/cloudif/preview-data` writable; lab approval for Docker/Komodo effects |

Publication flows, destroy and project rollback are **not** in any set; they
require `BLOCKED-CONTRACT.md` §1–§3 to be cleared first. `ensure`,
`runtime-info`, `base/status`, `preview/status` and `release/status` are
implemented but not yet assigned to a rollout set here.
Recommended gate for the next window: R0 + R1 (stack lifecycle) + R5
(diagnostics, read-only). R6 and R7 are mutating and need a separate lab
rehearsal.

## 3. Cutover procedure

Preconditions: G6 signed and the legacy unit file backed up.

1. Record the current legacy artefact and unit:
   ```bash
   sha256sum /srv/cloudif/app-pointers/komodo-agent-current/cloudif-komodo-agent.py
   cp /etc/systemd/system/cloudif-komodo-agent.service /root/cloudif-komodo-agent.service.legacy-$(date +%Y%m%d%H%M)
   ```
2. Stop the legacy unit and confirm the port is free:
   ```bash
   systemctl stop cloudif-komodo-agent.service
   ss -ltnp | grep ':18098 ' || true
   ```
3. Install the Go unit (production bind, strict auth, PostgreSQL):
   ```bash
   install -m 0755 bin/komodo-agent-linux-amd64 /usr/local/bin/komodo-agent
   install -m 0644 deploy/komodo-agent.service /etc/systemd/system/cloudif-komodo-agent.service
   systemctl daemon-reload
   systemctl start cloudif-komodo-agent.service
   ```
4. Verify:
   ```bash
   curl -s http://10.62.91.2:18098/healthz | jq .
   curl -s http://10.62.91.2:18098/readyz  | jq .
   curl -s -H "X-CloudIF-Token: $KOMODO_AGENT_TOKEN" http://10.62.91.2:18098/status | jq .ok
   curl -s -H "X-CloudIF-Token: $KOMODO_AGENT_TOKEN" http://10.62.91.2:18098/agent/routes \
     | jq '{route_count,implemented_count,unimplemented_count}'
   ```
5. Run the admitted caller paths (Portal status, a stack `pull`/`deploy`, the
   deployment broker executor path). Check `/metrics` for
   `cloudif_komodo_agent_not_implemented_total` growing on a route the caller
   expected to work.

## 4. Rollback (target < 5 minutes)

Trigger: any admitted path fails, `/readyz` stays 503, audit writes fail, or an
unexpected 501 appears on a caller path.

1. `systemctl stop cloudif-komodo-agent.service`
2. Restore the saved legacy unit:
   `cp /root/cloudif-komodo-agent.service.legacy-<stamp> /etc/systemd/system/cloudif-komodo-agent.service`
3. `systemctl daemon-reload && systemctl start cloudif-komodo-agent.service`
4. Confirm `/health` and `/status` on 18098.
5. The Go binary/env file stay in place for the next attempt. The unit file now
   contains the legacy `ExecStart`, so a reboot starts the legacy process; do not
   re-enable a separate Go unit.

State notes:

- The Go agent never opens the legacy SQLite file. No data restore is needed.
- PostgreSQL audit rows written by the Go agent are additive and remain readable
  by `/komodo/deployments` after rollback only if the legacy reads them; it does
  not. They are evidence, not authoritative state.
- Komodo writes already executed (start/stop/deploy) are **not** undone by a
  rollback. The operator must decide whether to issue the inverse action.
- `rollback-branch` creates a `cloudif-rollback/<slug>` branch in Forgejo; it is
  intentionally left in place (the legacy does the same).

## 5. Abort criteria (do not start)

- G0 has a failing test, vet or build.
- `-check-config` is not `ok:true`.
- A caller uses a route in `BLOCKED-CONTRACT.md` and has no legacy fallback.
- For R5/R6: `docker`/`git` CLI or `/etc/komodo/stacks` are absent on the host.
- PostgreSQL `integrations` is empty for a project that will receive a stack
  action.
- The rollback rehearsal has not been timed.
- No operator approval on record.

## 6. Evidence pack

Attach to the change record:

1. `go test`, `go vet`, `go test -race`, `gofmt -l`, both builds (output + RC).
2. `sha256sum bin/komodo-agent-linux-amd64`.
3. `/agent/routes` JSON (66/66/0) and the 501 inventory diff.
4. `-check-config` output (secret-free).
5. Shadow diff for `/health`, `/status`, project status, commits, deployments.
6. Lab mutating smoke transcripts (restart, deploy-full, one rollback route).
7. Audit rows for each action (`id`, `action`, `status`).
8. Rollback rehearsal timing and the restored unit hash.
9. Signed route admission set (§2).

## 7. Links

- `STATUS.md` — what is implemented and what is 501.
- `CONTRACT.md` — wire contract, including the new §5.12–§5.16.
- `BLOCKED-CONTRACT.md` — evidence for every remaining 501.
- `VALIDATION.md` — last local gate run and mutation spot-check.
- `MIGRATION.md` — phase plan.
