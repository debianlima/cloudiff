# STATUS — access-telemetry-go

| Field | Value |
|---|---|
| State | **Cut over to Go on 2026-12-21 02:53 UTC**; validated, timer tick + rollback drill executed. Python kept inactive/disabled as rollback (not removed) |
| Host | `cloudiff-edge-19` `10.62.91.25` (Debian 13.8) |
| Service user | `cloudif-telemetry` |
| Port | `10.62.91.25:18210` (listener belongs to the Go release binary) |
| State/DB | `/var/lib/cloudif/access-telemetry/access.db` (schema/format unchanged; integrity ok) |
| Binary release | `/srv/cloudif/app-releases/access-telemetry-go/0.1.0-20261221/bin/cloudif-access-telemetry` — sha256 `f5694d3a0571b460bdf411393151c580642e31cf274c62cd982a49d29126e271` |
| Pointer | `/srv/cloudif/app-pointers/access-telemetry-go-current` → `../app-releases/access-telemetry-go/0.1.0-20261221` |
| Active units | `cloudif-access-api-go.service` (active/enabled), `cloudif-access-collector-go.timer` (active/enabled, `*:0/15`), `cloudif-access-collector-go.service` (static/oneshot) |
| Legacy Python | `/srv/cloudif/app-pointers/access-telemetry-current` + `/srv/cloudif/app-releases/access-telemetry/prod-split-20260917T220749Z` intact; `cloudif-access-api.service` and `cloudif-access-collector.timer` inactive/disabled, collector static/inactive; files never modified |
| Backup | `/var/backups/cloudiff/access-telemetry-python-20261221T0252Z/` (release/pointer tars, units, env 0600, consistent DB snapshot, manifest, `rollback.sh`) |
| Push | `push` subcommand ported and unit-tested; not configured/scheduled on the edge (no `CLOUDIF_ACCESS_INGEST_*`) |
| Known notes | Python unit had `disk I/O error` on large GROUP BY queries (sandbox without PrivateTmp); Go unit uses `PrivateTmp=true` and fixes it. Go modernc SQLite ~24% slower on the heavy summary query and lower throughput at high concurrency; no known consumers |
| Evidence | `evidence/` in this repo + `C:/Users/aluno/pgh-work/reports/cloudiff-debian13-20261219/access-telemetry-go-evidence/` and `RELATORIO-ACCESS-TELEMETRY-GO-20261221.md` |
