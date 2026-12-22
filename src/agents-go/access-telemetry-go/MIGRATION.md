# MIGRATION — access-telemetry Python → Go (edge 10.62.91.25)

## Units

New units (distinct names, same port/env/state; Python units stay intact):

- `cloudif-access-api-go.service` — `ExecStart=/srv/cloudif/app-pointers/access-telemetry-go-current/bin/cloudif-access-telemetry api`
- `cloudif-access-collector-go.service` — `Type=oneshot`, `ExecStart=… collector`
- `cloudif-access-collector-go.timer` — `OnCalendar=*:0/15`, `Persistent=true`

Common hardening (mirrors the Python units, plus the temp-dir fix):

```ini
User=cloudif-telemetry
Group=cloudif-telemetry
EnvironmentFile=/etc/cloudif/access-telemetry.env
NoNewPrivileges=true
ProtectSystem=strict
PrivateTmp=true
```

`PrivateTmp=true` is required: with `ProtectSystem=strict` and no private temp,
SQLite cannot create temp files for large `GROUP BY`/`count(distinct)` queries
and returns `disk I/O error` (the Python unit has this defect today; see
`../../reports/cloudiff-debian13-20261219/PRE-ESTUDO-ACCESS-TELEMETRY-GO-20261221.md`
in the workstation workspace). API adds
`ReadOnlyPaths=/var/lib/cloudif/access-telemetry /srv/cloudif/app-releases/access-telemetry-go /srv/cloudif/app-pointers`;
collector adds `ReadOnlyPaths=/srv/cloudif/proxy/npm/data/logs /srv/cloudif/app-releases/access-telemetry-go /srv/cloudif/app-pointers`
and `ReadWritePaths=/var/lib/cloudif/access-telemetry`.

## Release layout

```
/srv/cloudif/app-releases/access-telemetry-go/0.1.0-20261221/
  bin/cloudif-access-telemetry
  README.md CONTRACT.md MIGRATION.md VALIDATION.md CUTOVER.md STATUS.md SHA256SUMS
/srv/cloudif/app-pointers/access-telemetry-go-current -> ../app-releases/access-telemetry-go/0.1.0-20261221
```

## Backup (before touching any unit)

`/var/backups/cloudiff/access-telemetry-python-<UTC>/` contains:

- `python-current.tar.gz` (pointer copy incl. `.py`), `python-release.tar.gz`
  (`/srv/cloudif/app-releases/access-telemetry`), `units/` (api, collector,
  timer unit files + state), `access-telemetry.env` (root-only), `access.db`
  (consistent SQLite backup API snapshot), `manifest.txt` (sha256 + modes),
  `rollback.sh`.

## Cutover order

1. Preflight: binary sha256, `check api|collector|push` as `cloudif-telemetry`,
   backup verified, no tick in progress, pre-cutover responses recorded from an
   unsandboxed Python oracle against the live DB.
2. `systemctl disable --now cloudif-access-collector.timer cloudif-access-collector.service`
3. `systemctl stop cloudif-access-api.service && systemctl disable cloudif-access-api.service`
4. Install units, `systemctl daemon-reload`, `systemctl enable --now cloudif-access-api-go.service`, `systemctl enable --now cloudif-access-collector-go.timer`
5. Verify listener PID is the Go binary, `is-active`/`is-enabled`, health, auth
   401, big-query 200, and response bytes equal to the pre-cutover oracle.
6. Run `systemctl start cloudif-access-collector-go.service` once, verify DB
   integrity and `last_run`; then observe the next scheduled tick.
7. Rollback drill: run `rollback.sh` (stops/disables Go units, re-enables and
   starts Python units), verify Python health, then repeat step 4–5 to return to Go.

## Rollback (manual equivalent)

```sh
systemctl disable --now cloudif-access-collector-go.timer cloudif-access-collector-go.service
systemctl disable --now cloudif-access-api-go.service
systemctl enable --now cloudif-access-api.service
systemctl enable --now cloudif-access-collector.timer
```

Python files and pointers were never modified or deleted; the DB schema and
data format are unchanged, so both implementations can read/write the same
`access.db`. Do not run both collectors scheduled at the same time.
