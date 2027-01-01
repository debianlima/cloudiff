# HOST-VALUES — worksheet for forja (no invented values)

Copy this worksheet into the cutover window directory and fill **Observed** by
running the commands from `BLOCKED-HOST.md` on `forja` (never from the build
host). Do not paste token values. Leave unobserved rows open; they are gate
evidence for `CUTOVER.md` §2 G3/G4, not assumptions.

| Item | Command (read-only) | Expected / criterion | Observed |
|---|---|---|---|
| Host kernel | `hostname; uname -a` | record exact strings | |
| Python source hash | `sha256sum /srv/cloudif/app-pointers/production-public-executor-current/cloudif-production-public-executor.py` | `62d23374b670a9a5c76626fcc9739fa621026b1354233bba87561873b2de6483` | |
| Python version | `python3 --version` | record | |
| SQLite version | `sqlite3 --version` | `-json` support (3.33+) | |
| Unit active/owning port | `systemctl is-active cloudif-production-public-executor.service; ss -ltnp \| grep ':18220'` | active, one listener owned by Python | |
| Unit ExecStart | `systemctl show cloudif-production-public-executor.service -p ExecStart -p User -p Group -p Restart -p TimeoutStopUSec --value` | Python `.py`, record user/group | |
| Unit file backup | `cp -a /etc/systemd/system/cloudif-production-public-executor.service "$WINDOW/python-unit.service.bak"`; `sha256sum ...` | saved before T+10 overwrite | |
| Token key present | `grep -q '^CLOUDIF_PRODUCTION_PUBLIC_TOKEN=' /etc/cloudif/production-public.env && echo present` | `present` (never print value) | |
| State dir permissions | `stat -c '%U:%G %a %n' /var/lib/cloudif/production-public /var/lib/cloudif/production-public/state.sqlite3` | owner/mode recorded | |
| SQLite release count | `sqlite3 /var/lib/cloudif/production-public/state.sqlite3 'select count(*), max(id) from releases;'` | equals `/v1/status` history length (capped 20) / current id | |
| SQLite backup hash | `.backup` + `sha256sum` (CUTOVER G4) | hash recorded | |
| Docker socket / group | `stat -c '%U:%G %a %n' /var/run/docker.sock; getent group docker; id cloudif-prod-public` | `root:docker 660`; service user in docker | |
| Service user Docker access | `sudo -u cloudif-prod-public docker version --format 'server={{.Server.Version}}'` | succeeds | |
| LSM | `aa-status 2>/dev/null \| head -3 \|\| getenforce 2>/dev/null \|\| echo none` | record | |
| Network subnet | `docker network inspect cloudif-publications --format '{{range .IPAM.Config}}{{.Subnet}}{{end}}'` | inside unit `IPAddressAllow` (expected `172.23.0.0/16`) | |
| Alias holder | `docker network inspect cloudif-publications --format '{{range .Containers}}{{.Name}} {{end}}'` + `docker inspect <holder> --format '{{json (index .NetworkSettings.Networks "cloudif-publications").Aliases}}'` | exactly one holder, active ledger release | |
| Container-IP route | `ip route get <container-ip>; curl -sS -m 3 -o /dev/null -w '%{http_code}\n' http://<container-ip>:8080/` | bridge route, `200` | |
| Gateway classification | `scripts/classify-gateway.sh --container "$gw"` | record `CLASS=` (`PER_REQUEST_ALIAS` safe; pooled/DNS-cached needs action) | |
| Gateway config excerpt | `docker exec "$gw" nginx -T \| grep -nE 'proxy_pass\|proxy_http_version\|keepalive\|resolver\|upstream'` | paste lines, no secrets | |
| Public gateway probe | `curl -sS -o /dev/null -w '%{http_code} %{time_total}s\n' http://10.62.91.2:18150/production/atalhos-cloudif-iff1860746/` | `200` in < 1 s | |
| Golden capture (Python) | `scripts/golden-capture.sh --out "$D"` then `golden-verify -dir "$D" -mode python` | `fail=0` | |
| p99 Python baseline | `labload` commands in `BLOCKED-HOST.md` §7 | record p50/p90/p99/max/over_1s | |
| Free space | `df -h /var/lib/cloudif/production-public` | ≥ 1 GiB | |
| systemd verify/security | `systemd-analyze verify ...; systemd-analyze security --offline=true ... \| tail -3` | exit 0; exposure ≤ 2.5 OK | |

## Divergence rule

Any observed value that differs from the expected/criterion is a gate failure:
stop the window, record the actual value, and update `CONTRACT.md` or the unit
only through review. Never set `CLOUDIF_PRODUCTION_PUBLIC_STATE_ALLOW_EMPTY=1`
on `forja`.
