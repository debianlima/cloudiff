set -euo pipefail
echo "== soak 75s =="
sleep 75
date -u
echo "== service =="
systemctl is-active cloudif-remote-gateway-sync.service
systemctl is-enabled cloudif-remote-gateway-sync.service
systemctl show cloudif-remote-gateway-sync.service -p MainPID -p ExecMainStartTimestamp -p NRestarts -p MemoryCurrent -p MemoryPeak -p CPUUsageNSec -p ExecStart -p FragmentPath -p RuntimeDirectory -p ProtectSystem -p NoNewPrivileges
PID=$(systemctl show cloudif-remote-gateway-sync.service -p MainPID --value)
echo "MainPID=$PID exe=$(readlink /proc/$PID/exe) cmd=$(tr '\0' ' ' < /proc/$PID/cmdline)"
grep -E 'VmRSS|VmHWM|Threads' /proc/$PID/status
echo "== cadence =="
for i in 1 2 3 4; do stat -c '%U:%G %a %s %y' /run/cloudif-remote/leases.json; cat /run/cloudif-remote/leases.json; sleep 2; done
ls -la /run/cloudif-remote/
echo "== errors since go cutover (02:37:50) =="
journalctl -u cloudif-remote-gateway-sync.service --since "2026-12-21 02:37:45" --no-pager | grep -c remote_gateway_sync_failed || true
journalctl -u cloudif-remote-gateway-sync.service --since "2026-12-21 02:37:45" --no-pager | tail -8
echo "== gateway / edge =="
systemctl is-active cloudif-remote-gateway.service cloudif-443-relay.service
ss -ltnp | grep -E ':10022|:443 '
timeout 4 bash -c 'exec 3<>/dev/tcp/10.62.91.25/10022; head -c 40 <&3' || true
echo
curl -s -o /dev/null -w "public_https=%{http_code}\n" -m 8 https://cloudiff.duckdns.org/ || true
echo "== files =="
sha256sum /usr/local/libexec/cloudif-remote-gateway-sync
cat /etc/systemd/system/cloudif-remote-gateway-sync.service
echo "== backup =="
ls -la /var/backups/cloudiff/remote-gateway-sync-python-20261221T023651Z/
