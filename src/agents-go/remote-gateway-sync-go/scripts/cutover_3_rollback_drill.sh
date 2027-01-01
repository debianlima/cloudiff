set -euo pipefail
BK=/var/backups/cloudiff/remote-gateway-sync-python-20261221T023651Z
echo "== rollback drill: run ROLLBACK.sh =="
"$BK/ROLLBACK.sh"
sleep 3
echo "== verify python back =="
systemctl is-active cloudif-remote-gateway-sync.service
systemctl is-enabled cloudif-remote-gateway-sync.service
PID=$(systemctl show cloudif-remote-gateway-sync.service -p MainPID --value)
echo "MainPID=$PID exe=$(readlink /proc/$PID/exe) cmd=$(tr '\0' ' ' < /proc/$PID/cmdline)"
stat -c '%U:%G %a %s %y' /run/cloudif-remote/leases.json
cat /run/cloudif-remote/leases.json
sleep 3
stat -c '%U:%G %a %s %y' /run/cloudif-remote/leases.json
cat /run/cloudif-remote/leases.json
journalctl -u cloudif-remote-gateway-sync.service --since "-10 seconds" --no-pager | tail -6
echo "== re-apply Go =="
install -o root -g root -m 0644 "$BK/go-unit/cloudif-remote-gateway-sync.service" /etc/systemd/system/cloudif-remote-gateway-sync.service
systemctl daemon-reload
systemctl restart cloudif-remote-gateway-sync.service
sleep 4
systemctl is-active cloudif-remote-gateway-sync.service
systemctl is-enabled cloudif-remote-gateway-sync.service
PID=$(systemctl show cloudif-remote-gateway-sync.service -p MainPID --value)
echo "MainPID=$PID exe=$(readlink /proc/$PID/exe) cmd=$(tr '\0' ' ' < /proc/$PID/cmdline)"
systemctl show cloudif-remote-gateway-sync.service -p NRestarts -p MemoryCurrent -p CPUUsageNSec
stat -c '%U:%G %a %s %y' /run/cloudif-remote/leases.json
cat /run/cloudif-remote/leases.json
sleep 3
stat -c '%U:%G %a %s %y' /run/cloudif-remote/leases.json
cat /run/cloudif-remote/leases.json
journalctl -u cloudif-remote-gateway-sync.service --since "-10 seconds" --no-pager | grep -c remote_gateway_sync_failed || true
