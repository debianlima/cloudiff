set -euo pipefail
TS=$(date -u +%Y%m%dT%H%M%SZ)
BK=/var/backups/cloudiff/remote-gateway-sync-python-$TS
mkdir -p "$BK"/python "$BK"/unit "$BK"/sshd "$BK"/state "$BK"/go-unit
cp -a /usr/local/libexec/cloudif-remote-gateway-sync.py "$BK/python/"
cp -a /etc/systemd/system/cloudif-remote-gateway-sync.service "$BK/unit/"
cp -a /etc/ssh/cloudif-remote-sshd_config "$BK/sshd/"
cp -a /run/cloudif-remote/leases.json "$BK/state/leases.json.snapshot"
(cd "$BK" && sha256sum python/cloudif-remote-gateway-sync.py unit/cloudif-remote-gateway-sync.service sshd/cloudif-remote-sshd_config state/leases.json.snapshot > SHA256SUMS)
cat > "$BK/ROLLBACK.sh" <<'EOS'
#!/usr/bin/env bash
# Restore the Python cloudif-remote-gateway-sync service from this backup.
set -euo pipefail
BK="$(cd "$(dirname "$0")" && pwd)"
install -o root -g root -m 0755 "$BK/python/cloudif-remote-gateway-sync.py" /usr/local/libexec/cloudif-remote-gateway-sync.py
install -o root -g root -m 0644 "$BK/unit/cloudif-remote-gateway-sync.service" /etc/systemd/system/cloudif-remote-gateway-sync.service
systemctl daemon-reload
systemctl restart cloudif-remote-gateway-sync.service
sleep 3
systemctl is-active cloudif-remote-gateway-sync.service
systemctl is-enabled cloudif-remote-gateway-sync.service
MAIN=$(systemctl show cloudif-remote-gateway-sync.service -p MainPID --value)
echo "MainPID=$MAIN exe=$(readlink /proc/$MAIN/exe) cmd=$(tr '\0' ' ' < /proc/$MAIN/cmdline)"
stat -c '%U:%G %a %s %y' /run/cloudif-remote/leases.json
EOS
chmod 0755 "$BK/ROLLBACK.sh"
bash -n "$BK/ROLLBACK.sh"
cat > "$BK/README.md" <<EOS
Backup of Python cloudif-remote-gateway-sync before Go cutover ($TS).
- python/cloudif-remote-gateway-sync.py (original, mode preserved)
- unit/cloudif-remote-gateway-sync.service (Python ExecStart)
- sshd/cloudif-remote-sshd_config (consumer config, unchanged)
- state/leases.json.snapshot (cache at backup time)
- go-unit/cloudif-remote-gateway-sync.service (Go ExecStart, used for cutover/re-apply)
- ROLLBACK.sh: restores python + unit, daemon-reload, restart, verifies MainPID
Rollback: sudo $BK/ROLLBACK.sh
EOS
sed 's#^ExecStart=/usr/local/libexec/cloudif-remote-gateway-sync.py$#ExecStart=/usr/local/libexec/cloudif-remote-gateway-sync#' "$BK/unit/cloudif-remote-gateway-sync.service" > "$BK/go-unit/cloudif-remote-gateway-sync.service"
grep -n '^ExecStart=' "$BK/go-unit/cloudif-remote-gateway-sync.service"
(cd "$BK" && sha256sum -c SHA256SUMS)
install -o root -g root -m 0755 /tmp/rgs/cloudif-remote-gateway-sync /usr/local/libexec/cloudif-remote-gateway-sync
sha256sum /usr/local/libexec/cloudif-remote-gateway-sync /tmp/rgs/cloudif-remote-gateway-sync
/usr/local/libexec/cloudif-remote-gateway-sync -version
ls -la "$BK" "$BK/python" "$BK/unit" "$BK/go-unit"
echo "BACKUP=$BK"
