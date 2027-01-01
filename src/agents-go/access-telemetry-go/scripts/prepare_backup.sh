#!/bin/sh
# Prepare verified backup of the Python access-telemetry stack. Run as root.
set -eu
TS="${1:-$(date -u +%Y%m%dT%H%M%SZ)}"
BK="/var/backups/cloudiff/access-telemetry-python-$TS"
SRC_CURRENT="/srv/cloudif/app-pointers/access-telemetry-current"
SRC_RELEASE="/srv/cloudif/app-releases/access-telemetry"
UNITS="/etc/systemd/system"
umask 077
mkdir -p "$BK/units"
cp -a "$SRC_CURRENT" "$BK/python-current-dir"
tar -C /srv/cloudif/app-pointers -czf "$BK/python-current.tar.gz" access-telemetry-current
tar -C /srv/cloudif/app-releases -czf "$BK/python-release.tar.gz" access-telemetry
cp -a "$UNITS/cloudif-access-api.service" "$UNITS/cloudif-access-collector.service" "$UNITS/cloudif-access-collector.timer" "$BK/units/"
cp -a /etc/cloudif/access-telemetry.env "$BK/access-telemetry.env"
chmod 600 "$BK/access-telemetry.env"
{
  echo "timestamp=$TS"
  for u in cloudif-access-api.service cloudif-access-collector.service cloudif-access-collector.timer; do
    echo "== $u"
    echo "enabled=$(systemctl is-enabled "$u" 2>&1 || true)"
    echo "active=$(systemctl is-active "$u" 2>&1 || true)"
    echo "fragment=$(systemctl show -p FragmentPath --value "$u")"
  done
  echo "== listener"
  ss -ltnp 'sport = :18210' || true
  echo "== python"
  /usr/bin/python3 --version
  /usr/bin/python3 -c 'import sqlite3; print("sqlite", sqlite3.sqlite_version)'
} > "$BK/units/state.txt" 2>&1
# Consistent SQLite snapshot via the backup API (root reads the DB; service keeps running).
python3 - "$BK/access.db" <<'PY'
import sqlite3, sys
src = sqlite3.connect("file:/var/lib/cloudif/access-telemetry/access.db?mode=ro", uri=True)
dst = sqlite3.connect(sys.argv[1])
with dst:
    src.backup(dst)
dst.close(); src.close()
PY
chmod 600 "$BK/access.db"
{
  cd "$BK"
  sha256sum python-current.tar.gz python-release.tar.gz access-telemetry.env access.db units/*.service units/*.timer
  echo "== file hashes"
  sha256sum "$SRC_CURRENT"/*.py
  echo "== db snapshot counts"
  python3 - "$BK/access.db" <<'PY'
import sqlite3, sys
c = sqlite3.connect(f"file:{sys.argv[1]}?mode=ro", uri=True)
print("integrity", c.execute("pragma integrity_check").fetchone()[0])
for t in ("access_daily", "offsets", "collector_meta"):
    print(t, c.execute(f"select count(*) from {t}").fetchone()[0])
print("meta", c.execute("select key,value from collector_meta order by key").fetchall())
c.close()
PY
} > "$BK/manifest.txt" 2>&1
cat > "$BK/rollback.sh" <<'SH'
#!/bin/sh
# Rollback access-telemetry Go -> Python. Run as root.
set -eu
systemctl disable --now cloudif-access-collector-go.timer 2>/dev/null || true
systemctl stop cloudif-access-collector-go.service 2>/dev/null || true
systemctl disable --now cloudif-access-api-go.service 2>/dev/null || true
systemctl enable cloudif-access-api.service
systemctl start cloudif-access-api.service
systemctl enable cloudif-access-collector.timer
systemctl start cloudif-access-collector.timer
sleep 1
systemctl is-active cloudif-access-api.service
systemctl is-active cloudif-access-collector.timer
ss -ltnp 'sport = :18210' || true
SH
chmod 700 "$BK/rollback.sh"
echo "$BK"
