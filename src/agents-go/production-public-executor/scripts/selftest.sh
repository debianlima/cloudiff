#!/usr/bin/env bash
# Local self-test for the operator scripts (syntax, gateway classifier,
# rollback refusal guards, watchdog failure behavior). Runs without touching
# production: all host commands are stubbed in a temporary PATH.
set -euo pipefail

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
cd "$SCRIPT_DIR/.."

pass=0; fail=0
ok()  { printf 'PASS  %s\n' "$*"; pass=$((pass+1)); }
bad() { printf 'FAIL  %s\n' "$*"; fail=$((fail+1)); }

for f in scripts/*.sh; do
  if bash -n "$f"; then ok "bash -n $f"; else bad "bash -n $f"; fi
done

# Gateway classifier fixtures.
tmp="$(mktemp -d)"
trap 'rm -rf "$tmp"' EXIT
cat > "$tmp/per-request.conf" <<'EOF'
server {
  location /production/atalhos-cloudif-iff1860746/ {
    resolver 127.0.0.11 valid=10s;
    set $upstream http://cloudif-production-active:8080;
    proxy_pass $upstream;
    proxy_http_version 1.1;
  }
}
EOF
cat > "$tmp/pooled.conf" <<'EOF'
upstream production {
  server cloudif-production-active:8080;
  keepalive 32;
}
server {
  location /production/atalhos-cloudif-iff1860746/ {
    proxy_pass http://production;
    proxy_http_version 1.1;
  }
}
EOF
cat > "$tmp/static.conf" <<'EOF'
server {
  location /production/atalhos-cloudif-iff1860746/ {
    proxy_pass http://cloudif-production-active:8080;
  }
}
EOF
if scripts/classify-gateway.sh --config-file "$tmp/per-request.conf" >/dev/null; then ok "classifier: per-request config is safe"; else bad "classifier: per-request config rejected"; fi
if ! scripts/classify-gateway.sh --config-file "$tmp/pooled.conf" >/dev/null; then ok "classifier: pooled config requires action"; else bad "classifier: pooled config passed"; fi
if ! scripts/classify-gateway.sh --config-file "$tmp/static.conf" >/dev/null; then ok "classifier: static alias config requires action"; else bad "classifier: static alias config passed"; fi

# Rollback must refuse without a Python unit backup and without mutating.
if ! scripts/rollback.sh --window-dir "$tmp/none" --state-dir "$tmp/state" >/dev/null 2>&1; then
  ok "rollback dry-run refuses missing state/unit backup"
else
  bad "rollback dry-run unexpectedly succeeded without files"
fi

# Watchdog: all stubs fail; without --restart it must exit 1 and must NOT call
# systemctl restart. Build a stub PATH.
stub="$tmp/bin"; mkdir -p "$stub"
cat > "$stub/systemctl" <<'EOF'
#!/usr/bin/env bash
if [ "$1" = "is-active" ]; then exit 3; fi
echo "systemctl $*" >> "${STUB_LOG:?}"
exit 0
EOF
cat > "$stub/curl" <<'EOF'
#!/usr/bin/env bash
printf '000'
exit 7
EOF
cat > "$stub/docker" <<'EOF'
#!/usr/bin/env bash
exit 1
EOF
cat > "$stub/sleep" <<'EOF'
#!/usr/bin/env bash
exit 0
EOF
chmod +x "$stub"/*
log="$tmp/stub.log"; : > "$log"
rc=0
PATH="$stub:$PATH" STUB_LOG="$log" scripts/watchdog.sh --base http://127.0.0.1:9 --restart-after 1 --failure-state "$tmp/failures" --no-gateway >"$tmp/watchdog.out" 2>&1 || rc=$?
if [ "$rc" = 1 ] && grep -q '^FAIL' "$tmp/watchdog.out" && ! grep -q 'restart' "$log"; then
  ok "watchdog reports failure without restarting by default"
else
  bad "watchdog default behavior unexpected (rc=$rc)"
fi

printf '\nscripts selftest: PASS=%d FAIL=%d\n' "$pass" "$fail"
[ "$fail" -eq 0 ]
