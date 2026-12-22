set -euo pipefail
BK=/var/backups/cloudiff/remote-gateway-sync-python-20261221T023651Z
mkdir -p /tmp/rgs/live_py
python3 - <<'PY'
from pathlib import Path
src = Path('/usr/local/libexec/cloudif-remote-gateway-sync.py').read_text()
old = "CACHE=Path('/run/cloudif-remote/leases.json')"
assert src.count(old) == 1
Path('/tmp/rgs/live_py_ref.py').write_text(src.replace(old, "CACHE=Path('/tmp/rgs/live_py/leases.json')"))
PY
chmod 755 /tmp/rgs/live_py_ref.py
rm -f /tmp/rgs/live_py/leases.json
timeout 5 python3 /tmp/rgs/live_py_ref.py || true
echo "== python reference (real portal, shadow cache) =="
cat /tmp/rgs/live_py/leases.json
echo "== go service cache =="
cat /run/cloudif-remote/leases.json
python3 - <<'PY'
import json
a = json.load(open('/tmp/rgs/live_py/leases.json'))
b = json.load(open('/run/cloudif-remote/leases.json'))
print('leases_equal=', a['leases'] == b['leases'], 'ts_diff=', abs(a['fetched_at'] - b['fetched_at']))
PY
echo "== retire python from active path =="
mkdir -p "$BK/python-retired"
mv /usr/local/libexec/cloudif-remote-gateway-sync.py "$BK/python-retired/cloudif-remote-gateway-sync.py"
(cd "$BK" && sha256sum python/cloudif-remote-gateway-sync.py python-retired/cloudif-remote-gateway-sync.py)
ls -la /usr/local/libexec/
grep -n '^ExecStart=' /etc/systemd/system/cloudif-remote-gateway-sync.service
echo "== post-retire check =="
sleep 4
systemctl is-active cloudif-remote-gateway-sync.service
PID=$(systemctl show cloudif-remote-gateway-sync.service -p MainPID --value)
echo "MainPID=$PID exe=$(readlink /proc/$PID/exe)"
stat -c '%U:%G %a %s %y' /run/cloudif-remote/leases.json
cat /run/cloudif-remote/leases.json
sleep 2
stat -c '%U:%G %a %s %y' /run/cloudif-remote/leases.json
cat /run/cloudif-remote/leases.json
journalctl -u cloudif-remote-gateway-sync.service --since "-15 seconds" --no-pager | grep -c remote_gateway_sync_failed || true
