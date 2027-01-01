# CUTOVER — access-telemetry Python → Go (edge 10.62.91.25)

Executed on 2026-12-21 UTC. Host `cloudiff-edge-19`. All times UTC.

## Backup

`/var/backups/cloudiff/access-telemetry-python-20261221T0252Z/` (root-only 0700):
`python-current.tar.gz` (sha256 `40e6716c…`), `python-release.tar.gz`
(`396f58eb…`), `access-telemetry.env` (0600), `access.db` consistent SQLite
snapshot 58,798,080 bytes (`f11c6f76…`; integrity ok; 176,552 rows / 33 offsets
/ 4 meta), `units/` (api, collector, timer + state.txt),
`python-current-dir/`, `manifest.txt`, `rollback.sh` (mode 700).

## Release installed

- `/srv/cloudif/app-releases/access-telemetry-go/0.1.0-20261221/` — binary
  sha256 `f5694d3a0571b460bdf411393151c580642e31cf274c62cd982a49d29126e271`,
  static ELF amd64, `SHA256SUMS` verified on host.
- Pointer `/srv/cloudif/app-pointers/access-telemetry-go-current` →
  `../app-releases/access-telemetry-go/0.1.0-20261221`.
- Units `cloudif-access-api-go.service`, `cloudif-access-collector-go.service`,
  `cloudif-access-collector-go.timer` installed in `/etc/systemd/system`,
  `systemd-analyze verify` clean. `PrivateTmp=true` + `ProtectSystem=strict` +
  `ReadOnlyPaths` as in `MIGRATION.md`.

## Pre-cutover checks

- `cloudif-access-telemetry check api` as `cloudif-telemetry` under the unit
  sandbox: `{"ok":true,…,"db_ok":true,"allowed_count":4,"token_set":true}`.
- `check collector`: `ok:true`, `logdir_ok:true`, `log_files:33`, `salt_set:true`.
- Transient sandboxed API (`ProtectSystem=strict`, `PrivateTmp=true`, port
  18215): `/health`, `/v1/summary?days=90`, `/v1/hosts?days=90`,
  `/v1/routes?days=90`, `/v1/routes?days=7&host=…` all **200** as
  `cloudif-telemetry` — confirms `PrivateTmp=true` removes the Python unit's
  `disk I/O error` on large GROUP BY queries.
- Oracle capture (unsandboxed Python on live DB, 13 responses incl. big
  queries) saved to `/var/lib/cloudif/access-telemetry-go-stage/oracle-pre-cutover.json`.

## Cutover execution

- 02:53:28 first attempt created the oracle but aborted before any unit change
  (`tee` permission error on a stage path); **no production change occurred**.
- 02:53:44 capture oracle (13 responses) → disable/stop Python timer,
  collector, API → port free → `enable --now cloudif-access-api-go.service`
  and `cloudif-access-collector-go.timer`.
- 02:53:51 state: `cloudif-access-api-go.service` active/enabled,
  `cloudif-access-collector-go.timer` active/enabled, collector service static.
  Listener `10.62.91.25:18210`.
- 02:53:51–02:53:56 oracle compare: **13/13 responses byte-identical**
  (`{"matches":13,"total":13,"diffs":[],"ok":true}`), before any Go collector run.

## Post-cutover verification

- PID 55129: `exe=/srv/cloudif/app-releases/access-telemetry-go/0.1.0-20261221/bin/cloudif-access-telemetry`,
  cmdline `…/cloudif-access-telemetry api`, user `cloudif-telemetry`,
  `PrivateTmp=yes`, `ProtectSystem=strict`; `ss` shows `cloudif-access-` PID
  55129 on `10.62.91.25:18210`.
- Manual `systemctl start cloudif-access-collector-go.service` (02:54:16):
  `Result=success`, exit 0, `{"ok": true, "files": 33, "parsed": 637, "skipped": 0}`,
  1.1 s CPU, 15.9 MB peak; `last_run=2026-12-21T02:54:16Z`, `last_parsed=637`.
- Live API checks: `/health` 200 (headers exact), `/v1/summary?days=1` 200
  (4.5 ms), `days=90` 200 (514 ms), `/v1/hosts?days=90` 200 (851 ms),
  `/v1/routes?days=90` 200 (1202 ms) — the four queries that failed in the
  Python sandbox now succeed. No auth 401, wrong token 401, `days=abc` 400,
  unknown 404, POST 501 (357 bytes, `text/html;charset=utf-8`).
- Allowlist live: workstation `172.16.0.2` → `403 {"ok":false,"error":"source_denied"}`;
  hub `10.62.92.7` → `200` health.
- DB: `integrity_check=ok`, `journal_mode=delete`, 176,600 rows, 33 offsets,
  meta `last_run=2026-12-21T02:54:16Z,last_parsed=637,last_skipped=0,retention_days=90`.
- RSS after cutover: VmRSS 26,596 KB / VmHWM 26,892 KB.
- Scheduled timer tick: **03:00:05–03:00:13**, Go collector ran automatically
  (`ExecMainStatus=0`, `Result=success`, `{"ok": true, "files": 33, "parsed": 78, "skipped": 0}`);
  `/health` → `last_run=2026-12-21T03:00:05Z,last_parsed=78`; next timer 03:15.

## Rollback drill (executed)

- 03:00:45 ran backup `rollback.sh`: Go timer/API disabled+stopped; Python API
  enabled+started; Python timer enabled+started.
- Verified Python listener PID 56312 (`/usr/bin/python3.13`,
  `cloudif-access-api.py`), `/health` 200
  (`last_run=2026-12-21T03:00:47Z,last_parsed=11` — Python collector catch-up
  run wrote to the same DB, proving bidirectional compatibility).
- Recutover 03:00:49–03:00:58: Python timer/API disabled+stopped (the Python
  collector was killed by SIGTERM during its post-commit `integrity_check`;
  data was already committed; `systemctl reset-failed` cleared the unit state),
  Go API + timer enabled/started. Go listener PID 56544, `/health` 200,
  `/v1/summary?days=90` 200, `/v1/hosts?days=90` 200, `/v1/routes?days=90` 200.
- Final unit state (03:01): `cloudif-access-api-go.service` active/enabled;
  `cloudif-access-collector-go.timer` active/enabled;
  `cloudif-access-collector-go.service` static/inactive;
  `cloudif-access-api.service` inactive/disabled;
  `cloudif-access-collector.timer` inactive/disabled;
  `cloudif-access-collector.service` inactive (static).
- Python files untouched: sha256 `0ddfeef7…` (api), `1c6e12f8…` (collector),
  `f14aa300…` (push) equal to the backup manifest. No Python file was removed;
  Python release/pointer remain as rollback path.
- Stage snapshot copies/logs removed after validation (`/var/lib/cloudif/access-telemetry-go-stage`
  now 812 KB, only `oracle-pre-cutover.json`).

## Rollback command (if ever needed)

```sh
sudo /var/backups/cloudiff/access-telemetry-python-20261221T0252Z/rollback.sh
```
