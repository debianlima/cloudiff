set -euo pipefail
BK=/var/backups/cloudiff/remote-gateway-sync-python-20261221T023651Z
echo "== before =="
systemctl is-active cloudif-remote-gateway-sync.service
systemctl is-enabled cloudif-remote-gateway-sync.service
echo "python MainPID=$(systemctl show cloudif-remote-gateway-sync.service -p MainPID --value)"
install -o root -g root -m 0644 "$BK/go-unit/cloudif-remote-gateway-sync.service" /etc/systemd/system/cloudif-remote-gateway-sync.service
echo "== unit diff (python -> go) =="
diff -u "$BK/unit/cloudif-remote-gateway-sync.service" /etc/systemd/system/cloudif-remote-gateway-sync.service || true
systemd-analyze verify /etc/systemd/system/cloudif-remote-gateway-sync.service 2>&1 || true
systemctl daemon-reload
systemctl restart cloudif-remote-gateway-sync.service
sleep 5
echo "== after =="
systemctl is-active cloudif-remote-gateway-sync.service
systemctl is-enabled cloudif-remote-gateway-sync.service
systemctl show cloudif-remote-gateway-sync.service -p MainPID -p ExecMainStartTimestamp -p NRestarts -p MemoryCurrent -p CPUUsageNSec -p ExecStart -p RuntimeDirectory -p ProtectSystem
PID=$(systemctl show cloudif-remote-gateway-sync.service -p MainPID --value)
echo "exe=$(readlink /proc/$PID/exe)"
echo "cmd=$(tr '\0' ' ' < /proc/$PID/cmdline)"
stat -c '%U:%G %a %s %y' /run/cloudif-remote/leases.json
cat /run/cloudif-remote/leases.json
sleep 3
echo "== 3s later =="
stat -c '%U:%G %a %s %y' /run/cloudif-remote/leases.json
cat /run/cloudif-remote/leases.json
ls -la /run/cloudif-remote/
echo "== journal since restart =="
journalctl -u cloudif-remote-gateway-sync.service --since "-20 seconds" --no-pager
echo "== failures since restart =="
journalctl -u cloudif-remote-gateway-sync.service --since "-20 seconds" --no-pager | grep -c remote_gateway_sync_failed || true
echo "== consumers =="
systemctl is-active cloudif-remote-gateway.service cloudif-443-relay.service
sudo ss -ltnp | grep -E ':10022|:443 '
timeout 4 bash -c 'exec 3<>/dev/tcp/10.62.91.25/10022; head -c 40 <&3' || true
echo
