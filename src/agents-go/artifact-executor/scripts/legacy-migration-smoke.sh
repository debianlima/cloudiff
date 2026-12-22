#!/usr/bin/env bash
# Legacy SQLite -> Go evidence -> SQLite round trip against the real binaries.
#
#   scripts/legacy-migration-smoke.sh [module-dir]
#
# Requires python3 (sqlite3 module) and creates everything under a temp dir.
# It uses scripts/legacy-sqlite-fixture.py to build a fixture with the exact
# Python schema; no production database or secret is read.
set -euo pipefail

ROOT=$(cd "${1:-$(dirname "$0")/..}" && pwd)
MIGRATE=${MIGRATE:-$ROOT/bin/state-migrate-linux-amd64}
WORK=$(mktemp -d /tmp/cloudiff-legacy-smoke.XXXXXX)
trap 'rm -rf "$WORK"' EXIT

[[ -x "$MIGRATE" ]] || {
  echo "missing $MIGRATE (build with CGO_ENABLED=0 GOOS=linux go build ./cmd/state-migrate)" >&2
  exit 1
}

echo "work=$WORK"
python3 "$ROOT/scripts/legacy-sqlite-fixture.py" create \
  --db "$WORK/artifacts.sqlite3" --json "$WORK/artifacts.json"

echo "--- import legacy snapshot ---"
"$MIGRATE" -rows "$WORK/artifacts.json" -state "$WORK/state"
echo "evidence files:"
for file in "$WORK"/state/results/*.json; do
  stat -c '  %a %n' "$file"
done

echo "--- export SQL for rollback and apply to a copy of the Python database ---"
"$MIGRATE" -export-sql -state "$WORK/state" >"$WORK/rollback.sql"
cp "$WORK/artifacts.sqlite3" "$WORK/roundtrip.sqlite3"
python3 "$ROOT/scripts/legacy-sqlite-fixture.py" apply \
  --db "$WORK/roundtrip.sqlite3" --sql "$WORK/rollback.sql"
python3 "$ROOT/scripts/legacy-sqlite-fixture.py" dump \
  --db "$WORK/roundtrip.sqlite3" --json "$WORK/after.json"
python3 - "$WORK/artifacts.json" "$WORK/after.json" <<'PY'
import json
import sys
before = json.load(open(sys.argv[1]))
after = json.load(open(sys.argv[2]))
assert before == after, (before, after)
print("round-trip identical: %d rows" % len(before))
PY

echo "--- export JSON and re-import into a second state dir ---"
"$MIGRATE" -export-json -state "$WORK/state" >"$WORK/exported.json"
"$MIGRATE" -rows "$WORK/exported.json" -state "$WORK/state2"
diff -r "$WORK/state/results" "$WORK/state2/results"
echo "export-json re-import identical"
echo "PASS: legacy import, SQL rollback round-trip and JSON re-import"
