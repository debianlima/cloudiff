# cloudif-remote-gateway-sync (Go)

Go port of the CloudIFF edge daemon `/usr/local/libexec/cloudif-remote-gateway-sync.py`
(service `cloudif-remote-gateway-sync.service` on `cloudiff-edge-19`, `10.62.91.25`).

The daemon polls the Portal feed
`GET {CLOUDIF_REMOTE_PORTAL_INTERNAL_URL}/cloudiff/portal/internal/remote-ssh/active-users`
with `Authorization: Bearer <CLOUDIF_REMOTE_GATEWAY_TOKEN>` every 2 s (12 s timeout)
and atomically writes `/run/cloudif-remote/leases.json` (root:cloudif-authz, 0640)
for the gateway's `AuthorizedKeysCommand` (`cloudif-remote-authorized-key.py`).

## Parity contract (from the Python reference)

| Item | Behaviour |
|---|---|
| Config | `/etc/cloudif/remote-gateway.env`, `KEY=VALUE` lines, `#` comments, `strip()`, no unquoting, last duplicate wins, read once at startup |
| Request | GET, path above, `Authorization: Bearer …`, `Accept: application/json`, 12 s timeout, redirects followed |
| Validation | payload must be dict, `ok` truthy, `secrets_exposed` literally `false`; else `RuntimeError` |
| Rows | `leases` falsy → none; truthy non-list → `AttributeError`; non-object row → `AttributeError`; rows missing truthy `gateway_user`/`ssh_public_key`/`targets_json` dropped; only 7 keys kept, missing ones become `null` |
| Output | compact JSON `{"fetched_at":<unix>,"leases":[…]}\n`, ASCII-only escaping (`\uXXXX`), fixed key order (Python's set order is process-random; consumers ignore order) |
| Write | tmp `leases.tmp` in same dir → write → chmod 0640 → chown 0:cloudif-authz → rename; mkdir -p parent |
| Errors | stdout line `remote_gateway_sync_failed=<Class>` (HTTPError, URLError, TimeoutError, JSONDecodeError, RuntimeError, AttributeError, KeyError, OSError, ValueError), keep previous cache, sleep 2 s, retry |
| Startup failure | env file missing/unreadable → `remote_gateway_sync_config_failed=<Class>` on stderr, exit 1 (systemd restarts) |

## Build

```bash
bash scripts/build.sh          # dist/cloudif-remote-gateway-sync + remote-gateway-sync.test (linux/amd64, static, CGO_ENABLED=0)
```

## Test

```bash
go vet ./... && go test ./...                # unit + integration (httptest) — 75.5% statements
go test -bench=BenchmarkCycle -benchmem .    # synthetic cycle benchmark
# Linux semantics (chmod 0640, chown root:cloudif-authz) — run the cross-compiled test binary on the edge as root:
sudo ./remote-gateway-sync.test -test.v
```

Parity/benchmark and consumer checks (run on the edge as root, private work dirs,
never touching production paths):

```bash
sudo python3 scripts/parity_bench.py /tmp/rgs/cloudif-remote-gateway-sync \
     /usr/local/libexec/cloudif-remote-gateway-sync.py /tmp/rgs-parity
sudo python3 scripts/consumer_check.py /tmp/rgs/cloudif-remote-gateway-sync \
     /usr/local/libexec/cloudif-remote-authorized-key.py /tmp/rgs-consumer
```

## Flags (production defaults match Python)

`-env-file /etc/cloudif/remote-gateway.env` · `-cache-file /run/cloudif-remote/leases.json`
· `-group cloudif-authz` (empty disables chown) · `-interval 2s` · `-timeout 12s`
· `-once` (single cycle, exit 0/1) · `-iterations N` (0 = forever) · `-version`

## Rollback (edge)

Backup: `/var/backups/cloudiff/remote-gateway-sync-python-<ts>/` contains the original
`.py`, the original unit, `ROLLBACK.sh`, `SHA256SUMS` and a cache snapshot.

```bash
sudo /var/backups/cloudiff/remote-gateway-sync-python-<ts>/ROLLBACK.sh
```
