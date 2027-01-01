# access-telemetry-go

Go port of the CloudIFF edge access telemetry stack: HTTP API
(`cloudif-access-api.py`), NPM access-log collector
(`cloudif-access-collector.py`) and push one-shot (`cloudif-access-push.py`).

- Module: `cloudiff.local/agents/access-telemetry-go`
- Go 1.26.3, `CGO_ENABLED=0`, static Linux amd64 binary
- Dependency: `modernc.org/sqlite v1.64.0` (pure-Go SQLite; Go stdlib has no
  SQLite driver). Everything else is stdlib.
- Single binary with subcommands: `api`, `collector`, `push`, `check`, `version`.

## Build / test

```sh
go test ./... -count=1
go vet ./...
CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build -trimpath -ldflags "-s -w" \
  -o bin/cloudif-access-telemetry-linux-amd64 ./cmd/cloudif-access-telemetry
sha256sum bin/cloudif-access-telemetry-linux-amd64
```

## Configuration (same environment contract as the Python scripts)

| Variable | Default | Used by |
|---|---|---|
| `CLOUDIF_ACCESS_DB` | `/var/lib/cloudif/access-telemetry/access.db` | api, collector, push |
| `CLOUDIF_ACCESS_TOKEN` | required | api |
| `CLOUDIF_ACCESS_HOST` | `10.62.91.3` | api |
| `CLOUDIF_ACCESS_PORT` | `18210` | api |
| `CLOUDIF_ACCESS_ALLOWED` | `127.0.0.1,10.62.92.7` | api (exact client IPs) |
| `CLOUDIF_ACCESS_LOGDIR` | `/srv/cloudif/proxy/npm/data/logs` | collector |
| `CLOUDIF_ACCESS_SALT` | required | collector |
| `CLOUDIF_ACCESS_INGEST_URL` | `http://10.62.92.7:18094/cloudiff/internal/access-ingest` | push |
| `CLOUDIF_ACCESS_INGEST_TOKEN` | required | push |
| `CLOUDIF_ACCESS_PUSH_DAYS` | `7` (clamped 1..90) | push |
| `CLOUDIF_ACCESS_PUSH_SOURCE_HOST` | `mauricio` | push (Go-only optional override; legacy default preserved) |

## Operations

```sh
# API (systemd: cloudif-access-api-go.service)
cloudif-access-telemetry api

# Collector (systemd: cloudif-access-collector-go.service + timer every 15 min)
cloudif-access-telemetry collector      # prints {"ok": true, "files": N, ...}

# Push one-shot (not scheduled on the edge; no ingest env configured there)
cloudif-access-telemetry push

# Preflight without printing secrets
cloudif-access-telemetry check api|collector|push
cloudif-access-telemetry version
```

See `CONTRACT.md` for the frozen behaviour, `MIGRATION.md` for the unit
hardening and rollback, `VALIDATION.md` for measured parity/benchmark evidence
and `CUTOVER.md` for the executed cutover.
