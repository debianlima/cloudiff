# BLOCKED-HOST — evidence that can only be captured on forja

Everything in this file needs the production host (`forja`, `10.62.91.2`), the
production Docker daemon or the live Python service. None of it can run from
the build host, and none of it was run as part of this change.

Each block lists the purpose, the exact commands, the expected output and what
to do when the output diverges. **Read-only unless a step is marked MUTATES.**
Never put the bearer token on a command line that lands in shell history; read
it into a variable from the environment file.

Copy this file to the window directory and paste command output under each
heading; that output is the gate evidence for `CUTOVER.md` §2 G3.

---

## 0. Shared prelude (run once per session, on forja)

```sh
set -u
BASE=http://10.62.91.2:18220
TOKEN="$(grep '^CLOUDIF_PRODUCTION_PUBLIC_TOKEN=' /etc/cloudif/production-public.env | cut -d= -f2-)"
[ -n "$TOKEN" ] || { echo "token missing"; return 1; }
python_service=/srv/cloudif/app-pointers/production-public-executor-current/cloudif-production-public-executor.py
docker network inspect cloudif-publications >/dev/null && echo "network ok"
```

Expected: `network ok`. If the token is empty, stop: the environment file is not
the one the unit uses.

---

## 1. Host and unit inventory

Purpose: freeze the starting point (what runs, as whom, with which files) so a
later diff proves nothing else changed.

```sh
hostname; uname -a
systemctl cat cloudif-production-public-executor.service
systemctl show cloudif-production-public-executor.service \
  -p FragmentPath -p User -p Group -p ExecStart -p Restart -p TimeoutStopUSec \
  -p EnvironmentFiles -p StateDirectory -p IPAddressAllow -p IPAddressDeny
python3 --version            # or: head -1 $(command -v python3)
sqlite3 --version
docker version --format 'client={{.Client.Version}} server={{.Server.Version}}'
docker info --format 'root={{.DockerRootDir}} driver={{.Driver}} cgroup={{.CgroupDriver}}'
ss -ltnp | grep ':18220'
sha256sum "$python_service"
stat -c '%U:%G %a %n' /var/lib/cloudif/production-public /var/lib/cloudif/production-public/state.sqlite3
```

Expected:

- `ss` shows **one** listener on `18220`, owned by the Python process.
- `sha256sum "$python_service"` equals
  `62d23374b670a9a5c76626fcc9739fa621026b1354233bba87561873b2de6483`
  (`CONTRACT.md` header). A different hash means the Python source changed
  after the contract was frozen: re-read `CONTRACT.md` §8 before cutover and
  record the diff.
- `state.sqlite3` is owned by the account the Python unit runs as, mode 0600 or
  0640.

Divergence: if the hash differs, or the Python unit already runs on a different
port, stop and re-validate `CONTRACT.md`. If a second listener exists on 18220,
the window cannot start.

Also record the Python unit's sandbox surface for comparison:

```sh
systemd-analyze security --offline=true cloudif-production-public-executor.service | tail -3
```

---

## 2. Golden capture against the live Python service (G3)

Purpose: prove that `CONTRACT.md` describes the *running* Python service, not
only the source file, before the Go binary replaces it.

Only `GET` requests and invalid `POST` bodies are used. Every `POST` below fails
validation before any Docker side effect. **Never send a valid deploy body
during this capture.**

```sh
D=/root/golden-$(date +%Y%m%d-%H%M%S); mkdir -p "$D"; cd "$D"

cap() { # cap <name> <curl args...>
  name=$1; shift
  curl -sS -D "$name.hdr" -o "$name.body" -w '%{http_code}\n' "$@" > "$name.code" || true
}

cap health        "$BASE/health"
cap healthz       "$BASE/healthz"
cap readyz        "$BASE/readyz"
cap metrics       "$BASE/metrics"
cap status        -H "Authorization: Bearer $TOKEN" "$BASE/v1/status"
cap status_noauth "$BASE/v1/status"
cap status_query  -H "Authorization: Bearer $TOKEN" "$BASE/v1/status?x=1"
cap unknown       -H "Authorization: Bearer $TOKEN" "$BASE/nope"
cap method        -X PUT -H "Authorization: Bearer $TOKEN" "$BASE/v1/status"
cap bad_json      -X POST -H "Authorization: Bearer $TOKEN" \
                  -H 'Content-Type: application/json' -d '{' "$BASE/v1/deploy"
cap extra_key     -X POST -H "Authorization: Bearer $TOKEN" \
                  -H 'Content-Type: application/json' \
                  -d '{"project_slug":"atalhos-cloudif-iff1860746","artifact_image_id":"sha256:'"$(printf 'a%.0s' {1..64})"'","execution_id":"prd_'"$(printf 'b%.0s' {1..24})"'","x":1}' \
                  "$BASE/v1/deploy"
cap bad_slug      -X POST -H "Authorization: Bearer $TOKEN" \
                  -H 'Content-Type: application/json' \
                  -d '{"project_slug":"other","artifact_image_id":"sha256:'"$(printf 'a%.0s' {1..64})"'","execution_id":"prd_'"$(printf 'b%.0s' {1..24})"'"}' \
                  "$BASE/v1/deploy"
cap bad_exec      -X POST -H "Authorization: Bearer $TOKEN" \
                  -H 'Content-Type: application/json' \
                  -d '{"project_slug":"atalhos-cloudif-iff1860746","artifact_image_id":"sha256:'"$(printf 'a%.0s' {1..64})"'","execution_id":"prd_xyz"}' \
                  "$BASE/v1/deploy"
cap bad_image     -X POST -H "Authorization: Bearer $TOKEN" \
                  -H 'Content-Type: application/json' \
                  -d '{"project_slug":"atalhos-cloudif-iff1860746","artifact_image_id":"sha256:abc","execution_id":"prd_'"$(printf 'b%.0s' {1..24})"'"}' \
                  "$BASE/v1/deploy"
cap rollback_none -X POST -H "Authorization: Bearer $TOKEN" \
                  -H 'Content-Type: application/json' \
                  -d '{"project_slug":"atalhos-cloudif-iff1860746","execution_id":"prb_'"$(printf 'c%.0s' {1..24})"'"}' \
                  "$BASE/v1/rollback"

for f in *.code; do printf '%-22s %s\n' "${f%.code}" "$(cat "$f")"; done
```

Expected codes (Python, per `CONTRACT.md` §2, §3, §7):

| capture | expected |
|---|---|
| health | `200` `{"ok":true,"service":"production-public-executor"}` |
| healthz | `401` `{"ok":false,"error":"unauthorized"}` (Python checks auth before routing and has no `/healthz`; Go adds it) |
| readyz | `401` `{"ok":false,"error":"unauthorized"}` (same: no Python route without auth) |
| metrics | `401` `{"ok":false,"error":"unauthorized"}` (same: no Python route without auth) |
| status | `200`, keys exactly as `CONTRACT.md` §6 |
| status_noauth | `401` `{"ok":false,"error":"unauthorized"}` |
| status_query | `404` |
| unknown | `404` |
| method | `501` HTML (Python `BaseHTTPRequestHandler`) — Go returns `405` JSON |
| bad_json | `400` with a decoder message, **not** `invalid_json` |
| extra_key / bad_slug | `400` `invalid_request` |
| bad_exec | `400` `invalid_execution_id` |
| bad_image | `400` `invalid_image_id` |
| rollback_none | `400` `previous_missing` |

Then verify the header surface:

```sh
grep -iE '^(content-type|cache-control|content-length|x-request-id):' health.hdr status.hdr
jq -S . status.body | head -40
jq -r '.current.result_json' status.body
```

Divergence handling: any code or body that contradicts the table is a contract
change. Record it, and either amend `CONTRACT.md` §8 (documented difference) or
fix the Go implementation. Do **not** proceed with a mismatch that is not
written down.

---

## 3. Gateway behaviour: keep-alive, DNS, and the blue-green window

Purpose: the lab proved the executor's digest gate; the lab gateway had to
disable upstream keep-alive to make the alias switch observable per request
(VALIDATION §6). Production must be classified as "per-request resolution" or
"pooled upstream", because pooled upstream connections can serve the previous
container for the lifetime of a keep-alive connection.

Read-only inspection of the gateway (adjust the container name):

```sh
docker ps --format '{{.Names}}\t{{.Image}}\t{{.Ports}}' | grep -E '18150|gateway|nginx|traefik'
gw=$(docker ps --format '{{.Names}}' | grep -E 'gateway|nginx' | head -1)
docker exec "$gw" nginx -T 2>/dev/null | grep -nE 'proxy_pass|proxy_http_version|keepalive|resolver' | head -40
```

Expected: if `proxy_pass` points at `http://cloudif-production-active:8080` with
`proxy_http_version 1.1` and a `keepalive` directive plus `resolver`, connections
are pooled. Without `keepalive`, nginx opens a new connection per request and the
alias resolves each time.

Also confirm that the alias resolves to the current container from inside the
network:

```sh
cur=$(docker network inspect cloudif-publications --format '{{range .Containers}}{{.Name}} {{end}}')
echo "holders: $cur"
docker run --rm --network cloudif-publications curlimages/curl:8.11.0 \
  -sS -o /dev/null -w '%{http_code} %{remote_ip}\n' \
  http://cloudif-production-active:8080/
```

Expected: one holder, `200`, and `%{remote_ip}` equal to that container's IP
(`docker inspect <holder> --format '{{range .NetworkSettings.Networks}}{{.IPAddress}}{{end}}'`).

Divergence handling: if the gateway pools upstream connections, a deploy can
briefly serve the old body to requests on pooled connections; the executor will
fail the deploy with `external_health_mismatch` and restore the alias. That is
safe but means every deploy depends on connection turnover. Fix before the
window by removing upstream keep-alive or by draining (reload) after the switch,
and record the decision in `CUTOVER.md` §8.

Offline/read-only classifier (same rules, no nginx config retained):

```sh
scripts/classify-gateway.sh --container "$gw"
# or offline against a saved config dump:
# docker exec "$gw" nginx -T > /root/nginx-T.txt && scripts/classify-gateway.sh --config-file /root/nginx-T.txt
```

Exit 0 means `PER_REQUEST_ALIAS` (safe); exit 1 means `POOLED_UPSTREAM`,
`DNS_CACHED_AT_STARTUP` (static `proxy_pass` alias without resolver/variable)
or `UNKNOWN`. Record the class and the relevant config lines as gate evidence.
Also run the local golden verifier after the capture:

```sh
golden-verify -dir "$D" -mode python
```

The script captures only GET and invalid POST bodies; `golden-verify -mode
python` accepts `401`/`404`/`501` for `/healthz`, `/readyz` and `/metrics`
because Python has no additive endpoints and authenticates before routing.

---

## 4. systemd sandbox on the real PID 1

Purpose: the lab ran the unit under systemd 255 with Docker 29. Production may
differ in version, socket permissions, LSM and network subnet. These checks pin
the differences.

```sh
systemd --version | head -1
systemctl daemon-reload
systemd-analyze verify /etc/systemd/system/cloudif-production-public-executor.service
systemd-analyze security --offline=true cloudif-production-public-executor.service | tail -3
stat -c '%U:%G %a %n' /var/run/docker.sock
getent group docker
id cloudif-prod-public
sudo -u cloudif-prod-public docker version --format 'server={{.Server.Version}}'
aa-status 2>/dev/null | head -3 || getenforce 2>/dev/null || echo "no LSM reported"
```

Expected:

- `verify` prints nothing (or only a deprecation warning) and exits 0.
- exposure level `2.5 OK` or better.
- `/var/run/docker.sock` is `root:docker 660` and `cloudif-prod-public` is in
  `docker`.
- `sudo -u cloudif-prod-public docker version` succeeds. If it fails with
  permission denied, the socket ACL is different: add a `SupplementaryGroups=`
  entry that matches `stat` output, or use an ACL, and re-run.

Subnet check — the unit allows `172.23.0.0/16`:

```sh
docker network inspect cloudif-publications --format '{{range .IPAM.Config}}{{.Subnet}}{{end}}'
```

Expected `172.23.0.0/16`. If it differs, edit the unit's `IPAddressAllow` to the
real subnet, run `systemctl daemon-reload`, and record the edit. Without it the
internal probe to `<container-ip>:8080` is blocked by the kernel and every
deploy fails with `URLError`.

Container-IP reachability from the host (the internal probe path):

```sh
ip route get "$(docker inspect <current-container> --format '{{range .NetworkSettings.Networks}}{{.IPAddress}}{{end}}')"
curl -sS -m 3 -o /dev/null -w '%{http_code}\n' "http://<container-ip>:8080/"
```

Expected: route via the docker bridge, `200`. A timeout here means host
firewall rules (not the unit) block the bridge; open them before the window.

---

## 5. Docker reality on the production network

Purpose: confirm the operations the executor performs are permitted with the
production user and network options.

```sh
# Read-only: the alias a container currently carries.
docker inspect "$(docker network inspect cloudif-publications \
  --format '{{range .Containers}}{{.Name}} {{end}}' | awk '{print $1}')" \
  --format '{{json (index .NetworkSettings.Networks "cloudif-publications")}}' | jq .

# Read-only: image user of the current release (rootless proof must hold).
docker image inspect <current-image-id> --format 'user={{.Config.User}} id={{.Id}}'

# Read-only: list the containers that belong to the ledger.
jq -r '.releases[] | "\(.id) \(.status) \(.container_name)"' \
  /var/lib/cloudif/production-public/state.json 2>/dev/null \
  || sqlite3 /var/lib/cloudif/production-public/state.sqlite3 \
     'select id,status,container_name from releases order by id desc limit 10;'
```

MUTATES (needs approval, in the window or a maintenance slot): prove that
connect/disconnect with the alias works for the service user on this daemon:

```sh
docker run -d --name cloudif-alias-probe --network cloudif-publications alpine:3.20 sleep 300
sudo -u cloudif-prod-public docker network disconnect cloudif-publications cloudif-alias-probe
sudo -u cloudif-prod-public docker network connect --alias cloudif-production-active-probe \
  cloudif-publications cloudif-alias-probe
docker inspect cloudif-alias-probe \
  --format '{{json (index .NetworkSettings.Networks "cloudif-publications").Aliases}}'
sudo -u cloudif-prod-public docker rm -f cloudif-alias-probe
```

Expected: the alias probe appears, then the container is removed. Use a
different alias name (`-probe`) so production routing is never touched.

---

## 6. Python rollback rehearsal with real data (no window needed)

Purpose: prove the exported SQL applies to the *real* schema and data shape
before it is ever needed.

```sh
D=/root/rollback-rehearsal-$(date +%Y%m%d); mkdir -p "$D"; cd "$D"
sqlite3 /var/lib/cloudif/production-public/state.sqlite3 \
  ".backup '$D/state.sqlite3.copy'"
sqlite3 -json "$D/state.sqlite3.copy" \
  'select id,execution_id,image_id,container_name,status,created_at,previous_release_id,body_sha256,result_json from releases order by id' \
  > releases.json
sqlite3 -json "$D/state.sqlite3.copy" 'select key,value from state' > state.json

# Import into a scratch directory, then export back.
install -d -m 0750 "$D/ledger"
/usr/local/lib/cloudif/production-public-executor/state-migrate \
  -releases releases.json -state state.json -dir "$D/ledger" -dry-run
/usr/local/lib/cloudif/production-public-executor/state-migrate \
  -releases releases.json -state state.json -dir "$D/ledger"
/usr/local/lib/cloudif/production-public-executor/state-migrate \
  -export-sql -dir "$D/ledger" > restore.sql

# Apply to a scratch database with the Python schema and compare.
sqlite3 "$D/scratch.sqlite3" < schema.sql        # schema from MIGRATION.md §5
sqlite3 "$D/scratch.sqlite3" < restore.sql
sqlite3 "$D/scratch.sqlite3" 'select count(*), max(id) from releases;'
sqlite3 "$D/scratch.sqlite3" "select value from state where key='current_release_id';"
sqlite3 "$D/state.sqlite3.copy" 'select count(*), max(id) from releases;'
sqlite3 "$D/state.sqlite3.copy" "select value from state where key='current_release_id';"
sqlite3 "$D/scratch.sqlite3" 'select seq from sqlite_sequence where name="releases";'
```

Expected: counts, `max(id)`, `current_release_id` and `sqlite_sequence` identical
between the copy and the scratch database. This is the same round trip the lab
executed with six releases (VALIDATION §6 M1/M13).

---

## 7. p99 baseline on forja (Python before, Go after)

Purpose: replace the lab numbers (VALIDATION §7) with host-real numbers and make
the Python/Go comparison explicit.

Copy the `labload` binary (built by `lab/README.md`) to `/usr/local/bin/labload`.

Before the switch (Python serving):

```sh
TOKEN="$(grep '^CLOUDIF_PRODUCTION_PUBLIC_TOKEN=' /etc/cloudif/production-public.env | cut -d= -f2-)"
labload -url http://10.62.91.2:18220/health  -c 32 -n 20000 | tee /root/p99-python-health.txt
labload -url http://10.62.91.2:18220/v1/status -token "$TOKEN" -c 32 -n 20000 | tee /root/p99-python-status.txt
```

After the switch (Go serving): the same two commands into `p99-go-*.txt`.

Gate values to record: `p50`, `p90`, `p99`, `p99.9`, `max`, `over_1s`, `rps`.
Accept when Go's `p99` is within 2× Python's on the same host and `over_1s` is 0
for both. The lab reference (same host for both binaries) was:

| route | p50 | p90 | p99 | p99.9 | max | over_1s |
|---|---:|---:|---:|---:|---:|---:|
| `/health` Go | 2.7 ms | 6.8 ms | 10.8 ms | — | 25 ms | 0 |
| `/v1/status` Go | 4.0 ms | 9.7 ms | 19.6 ms | — | 57 ms | 0 |
| `/v1/status` Go during a 17 s deploy | 2.9 ms | 7.0 ms | 11.7 ms | 24 ms | 30 ms | 0 |
| `/v1/status` pre-fix during a 17 s deploy | 3.6 ms | 8.6 ms | 14.0 ms | 16.9 s | 16.9 s | 32 |
| `/metrics` Go | 1.8 ms | 4.5 ms | 7.7 ms | — | 17 ms | 0 |

The last two rows are the A/B that justifies the status snapshot: the blocking
implementation parked all 32 workers for the length of the deploy, collapsing
throughput from ~6300 rps to ~1000 rps and producing a 16.9 s tail.

---

## 8. What must not be done

| Do not | Why |
|---|---|
| Send a valid deploy/rollback body to production outside a real queue event | It would move production traffic as a test |
| Print the token (`echo $TOKEN`, `set -x` around curl) | Secret leakage into journals |
| Remove or disable the Python unit before the Go acceptance matrix passes | It is the only rollback path |
| Delete or rewrite `state.sqlite3` | Rollback source of truth |
| Run both services at the same time | Port 18220 binds exclusively and they write different state backends |
| Change `IPAddressAllow` without re-running `systemd-analyze verify` and the reachability test | A blocked bridge makes every deploy fail |
| Reuse the production token in a lab | Separate token, separate environment file |
