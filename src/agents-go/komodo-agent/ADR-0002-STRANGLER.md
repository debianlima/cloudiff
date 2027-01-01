# ADR-0002 — Komodo Agent strangler

Status: **proposed / implementation started (2026-12-18)**

## Context

The Go `komodo-agent` implements 36 of 66 routes. The remaining 30 are explicit
`501` and include `ensure`, `destroy`, project rollback, previews/terminals,
authz/membership and publication. The legacy Python owns SQLite state written by
those handlers, `/etc/komodo/stacks`, stage runtime files, Mongo authz and the
publication engine.

A complete replacement of `10.62.91.2:18098` today would break every caller of
those routes.

## Decision

Adopt a strangler cutover:

- `18098` is owned by Go.
- The legacy Python runs as a loopback-only sidecar on `127.0.0.1:18097`.
- Go proxies only routes marked `Implemented=false` in its catalog to the
  sidecar when `KOMODO_AGENT_LEGACY_URL` is set.
- The sidecar gets `KOMODO_AGENT_LEGACY_TOKEN`; the caller token is still
  validated by Go before proxying.
- No retry on mutation; proxy timeouts follow the route timeout.
- Port, sidecar token and proxy metrics are explicit; loopback is enforced.

The proxy is implemented in `internal/api/server.go` and tested by
`TestLegacyProxyForUnimplementedRoute`.

## Prerequisites still open

1. PostgreSQL driver/schema/backfill for `integrations` (R1).
2. Sidecar unit with its own token and SQLite lock ownership.
3. PG sync for `ensure`/publication state; until then `ensure` remains sidecar.
4. Honest gates: `-check-config` must fail without Komodo credentials,
   `compat` and non-authoritative state; `/readyz` must be 503 for JSONL.
5. Contract fixes for audit/runtime-inspect/repair and idempotency/drain.
6. Lab proof for the two native ports (`stack/rollback-filecontents`,
   `project/runtime-info`) and Forgejo `PatchRef` behind NPM.

## Rollback

Unit swap back to Python; Go state is additive and the SQLite file is never
mutated by Go. Sidecar must be stopped before the Python primary is restored to
avoid two processes on one SQLite.
