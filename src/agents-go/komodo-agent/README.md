# komodo-agent (Go)

Go implementation of the CloudIFF `cloudif-komodo-agent` contract (port 18098),
built under ADR-0001. Standard library only, static binary, no SQLite, no
production writes.

**Read first:** [STATUS.md](STATUS.md) — 55 of 66 routes are implemented; the
other 11 answer an explicit `501 not_implemented` with the reason and the legacy
function they must match. [CONTRACT.md](CONTRACT.md) is the wire reference.
[CUTOVER.md](CUTOVER.md) is the gate/rollback plan.
[BLOCKED-CONTRACT.md](BLOCKED-CONTRACT.md) is the evidence for every remaining
501. [MIGRATION.md](MIGRATION.md) is the phase plan.
[VALIDATION.md](VALIDATION.md) records the last gate run (tests, vet, static
build, mutation spot-check) and the cutover verdict.

## Build

```bash
# local
go build -o bin/komodo-agent ./cmd/komodo-agent

# Linux static binary
CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build \
  -trimpath \
  -ldflags "-s -w -X cloudiff.local/agents/komodo-agent/internal/version.Version=1.0.0" \
  -o bin/komodo-agent ./cmd/komodo-agent
```

Go 1.26.3 is the reference toolchain. No external modules are required.

## Run

```bash
KOMODO_AGENT_ENV_FILE=./deploy/komodo-agent.env.example \
KOMODO_AGENT_HOST=127.0.0.1 \
KOMODO_AGENT_PORT=18098 \
KOMODO_AGENT_TOKEN=dev-token \
KOMODO_AGENT_STATE=memory \
./bin/komodo-agent
```

Flags:

- `-version` — print version and contract.
- `-check-config` — validate the EnvironmentFile, print a secret-free summary,
  exit 0 when usable, 1 when strict mode has no agent token or PostgreSQL is
  configured without a linked driver, 2 on an invalid configuration. Intended
  for `ExecStartPre`.

Useful probes:

```bash
curl -s localhost:18098/healthz
curl -s localhost:18098/readyz
curl -s -H 'X-CloudIF-Token: dev-token' localhost:18098/agent/routes
curl -s -H 'X-CloudIF-Token: dev-token' 'localhost:18098/komodo/project/status?project=demo'
```

## Test

```bash
go test ./...
go test -race ./...
go vet ./...
```

The suite covers the route catalog, strict/compat auth, the 501 envelope, the
v132 project status, audit honesty, the Forgejo commits route, the executor
proxy allowlist/timeouts/body cap/secret contract, the stack lifecycle
(`pull|deploy|deploy-if-changed|start|stop|restart|rollback`), deploy-full and
its polling, the rollback/return routes with Forgejo branch refs, the fixed
HTTP smoke, the terminal/membership/snapshot routes (preview terminal branches,
preview snapshot, stage terminal, terminal ensure, membership reconcile), the
Komodo client, DockerOps, the Docker read-only client, config precedence and
both state backends. `STATUS.md` and `CONTRACT.md` are checked against the
live route catalog.

## Layout

```
cmd/komodo-agent/          main, flags, signal handling, graceful shutdown
internal/api/              router, auth, handlers, proxy, route catalog
internal/komodo/           Komodo /read /write /execute client
internal/forgejo/          read-only Forgejo client
internal/docker/           read-only Docker Engine client
internal/state/            Store interface, memory, JSONL, PostgreSQL adapter
internal/config/           EnvironmentFile + env precedence, validation
internal/obs/              JSON logging with redaction, Prometheus registry
internal/version/          build identity
sql/                       PostgreSQL schema (cloudiff_executor)
deploy/                    hardened systemd unit and env example
```

## Safety rules

- No SQLite is created or opened. The legacy 6.9 GB file is read-only until a
  separate export job.
- Mutating Komodo/Forgejo routes are limited to the ported stack lifecycle,
  deploy-full (without host rebuild), rollback/return orchestration and the
  terminal/membership/snapshot routes. Every other mutating path is 501; the
  executor gateway forwards the exact allowlisted calls downstream and does not
  implement the deployment itself. `preview/snapshot` writes only a git commit
  object (throwaway index, no ref/working-tree write) and a `docker commit`
  image through the policy allowlist in `dockerops`.
- Every configured secret is redacted in logs and `fmt` output.
- Unimplemented routes, missing dependencies and upstream failures return
  explicit 5xx errors; no route fabricates success.
- `KOMODO_AGENT_AUTH_MODE=strict` is the default; `compat` exists only for the
  shadow cutover window.

See `STATUS.md` for what is verified and what is not.
