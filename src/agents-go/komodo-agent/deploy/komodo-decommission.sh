#!/usr/bin/env bash
# komodo-agent decommission — retire the Python sidecar on 127.0.0.1:18097.
#
# This script is a gate + runbook implementation. It never runs in production
# unless invoked explicitly with --execute --approval <change-record>:
#
#   deploy/komodo-decommission.sh check
#       Read-only gates (G0 tests, G1 routes 66/66, G2 backfill reconciliation,
#       G3 shadow green, G4 config/decommission binary, G5 host preflight).
#
#   deploy/komodo-decommission.sh cutover --execute --approval ADR-0001
#       Re-runs the gates, backs up units/env/binary/state, stops the sidecar
#       (18097), removes KOMODO_AGENT_LEGACY_{URL,TOKEN}, installs the candidate
#       binary if requested, restarts Go on 18098 and validates:
#       /agent/routes 66/66 (implemented=66, unimplemented=0), /readyz with
#       authoritative PostgreSQL, proxy/501 counters at zero and port 18097
#       closed. A failed post-check triggers automatic rollback.
#
#   deploy/komodo-decommission.sh archive-sqlite --execute --approval ADR-0001
#       After the cutover has been stable, takes a consistent single-file
#       SQLite snapshot (SQLite backup API, source opened read-only), verifies
#       integrity and row counts, writes the archive manifest and freezes the
#       legacy SQLite files read-only (0440). This is the point of no return
#       for rollback.
#
#   deploy/komodo-decommission.sh rollback --execute --approval ADR-0001 [--from-backup DIR]
#       Restores the pre-cutover Go binary/env/units, re-enables/starts the
#       sidecar and verifies 18097 /health and the previous /agent/routes count.
#       Refused after archive-sqlite.
#
# Without --execute, cutover/archive-sqlite/rollback print the plan and change
# nothing. Every run writes evidence under --evidence-dir (default
# /var/tmp/komodo-decommission-<timestamp>). See DECOMMISSION.md for the
# operator checklist, approvals and abort criteria.
set -Eeuo pipefail

SCRIPT_DIR_RAW="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
# Native programs (python3/go) need native paths on MSYS/Git Bash; production
# Linux keeps the same POSIX path.
if (cd "$SCRIPT_DIR_RAW" && pwd -W) >/dev/null 2>&1; then
	SCRIPT_DIR="$(cd "$SCRIPT_DIR_RAW" && pwd -W)"
else
	SCRIPT_DIR="$SCRIPT_DIR_RAW"
fi
GATE_HELPER="${KOMODO_GATE_HELPER:-$SCRIPT_DIR/komodo_decommission_gate.py}"
RECONCILE_HELPER="${KOMODO_RECONCILE_HELPER:-$SCRIPT_DIR/komodo_decommission_reconcile.py}"
ROUTES_BASELINE="${KOMODO_ROUTES_BASELINE:-$SCRIPT_DIR/routes-66.txt}"

GO_UNIT="${KOMODO_GO_UNIT:-cloudif-komodo-agent-go.service}"
SIDECAR_UNIT="${KOMODO_SIDECAR_UNIT:-komodo-agent-legacy-sidecar.service}"
SHADOW_UNIT="${KOMODO_SHADOW_UNIT:-cloudif-komodo-agent-go-shadow.service}"
LEGACY_PRIMARY_UNIT="${KOMODO_LEGACY_PRIMARY_UNIT:-cloudif-komodo-agent.service}"
UNIT_DIR="${KOMODO_UNIT_DIR:-/etc/systemd/system}"
GO_ENV="${KOMODO_GO_ENV:-/etc/cloudif/komodo-agent-go.env}"
SIDECAR_ENV="${KOMODO_SIDECAR_ENV:-/etc/cloudif/komodo-agent-legacy.env}"
GO_BIN="${KOMODO_GO_BIN:-/usr/local/bin/komodo-agent}"
SQLITE_DB="${KOMODO_SQLITE_DB:-/var/lib/cloudif/komodo-agent/komodo-agent.db}"
BACKUP_ROOT="${KOMODO_BACKUP_ROOT:-/var/backups/cloudiff/komodo-decommission}"
ARCHIVE_ROOT="${KOMODO_ARCHIVE_ROOT:-/var/backups/cloudiff/komodo-agent/sqlite-archive}"
GO_URL="${KOMODO_GO_URL:-http://10.62.91.2:18098}"
SHADOW_URL="${KOMODO_SHADOW_URL:-http://127.0.0.1:18099}"
SIDECAR_URL="${KOMODO_SIDECAR_URL:-http://127.0.0.1:18097}"
SIDECAR_PORT="${KOMODO_SIDECAR_PORT:-18097}"
GO_PORT="${KOMODO_GO_PORT:-18098}"
SHADOW_PROJECT="${KOMODO_SHADOW_PROJECT:-atalhos-cloudif-iff1860746}"
SHADOW_PATHS="${KOMODO_SHADOW_PATHS:-/health;/status;/komodo/project/status?project=${SHADOW_PROJECT};/komodo/project/commits?project=${SHADOW_PROJECT}&limit=5;/komodo/deployments?project=${SHADOW_PROJECT}}"
SYSTEMCTL="${KOMODO_SYSTEMCTL:-systemctl}"
SS_BIN="${KOMODO_SS:-ss}"
CURL_BIN="${KOMODO_CURL:-curl}"
PYTHON_BIN="${KOMODO_PYTHON:-python3}"
ARCHIVE_CHOWN="${KOMODO_ARCHIVE_CHOWN-root:root}"
REPO_DIR="${KOMODO_REPO_DIR:-$SCRIPT_DIR/..}"

MODE=""
EXECUTE=0
APPROVAL=""
RUN_STAMP="${KOMODO_STAMP:-$(date -u +%Y%m%dT%H%M%SZ)}"
EVIDENCE_DIR="${KOMODO_EVIDENCE_DIR:-}"
CANDIDATE_URL=""
CANDIDATE_BIN="${KOMODO_CANDIDATE_BIN:-$GO_BIN}"
G0_EVIDENCE="${KOMODO_G0_EVIDENCE:-}"
BACKFILL_REPORT="${KOMODO_BACKFILL_REPORT:-}"
BACKFILL_TABLES="${KOMODO_RECONCILE_TABLES:-deployments,integrations}"
BACKFILL_MODE="${KOMODO_RECONCILE_MODE:-full}"
BACKFILL_MAX_AGE_HOURS="${KOMODO_BACKFILL_MAX_AGE_HOURS:-24}"
RECONCILE_TIMEOUT="${KOMODO_RECONCILE_TIMEOUT:-1800}"
FROM_BACKUP=""
WAIT_SECONDS="${KOMODO_WAIT_SECONDS:-60}"
STABILIZE_SECONDS="${KOMODO_STABILIZE_SECONDS:-0}"
SHADOW_IGNORE_EXTRA="${KOMODO_SHADOW_IGNORE:-}"

GATE_FAILURES=()
POST_FAILURES=0
BACKUP_DIR=""
VERIFY_ENV=""
TMP_FILES=()

usage() {
	cat <<'EOF'
Usage: komodo-decommission.sh [command] [options]

Commands:
  check                 Run read-only gates and exit (default)
  cutover               Gates + stop sidecar, remove legacy proxy, restart Go, validate
  archive-sqlite        Snapshot legacy SQLite, write manifest, freeze files 0440
  rollback              Restore pre-cutover Go binary/env/units and restart sidecar
  help                  Show this help

Options:
  --execute             Perform mutations (without it, mutating commands are dry-run)
  --approval ID         Change record / ADR-0001 approval id (required with --execute)
  --candidate-url URL   Go candidate used by G1 (default: shadow URL when reachable, else GO URL)
  --candidate-bin PATH  Go binary checked by -check-config/-check-decommission (default: GO bin)
  --go-url URL          Primary Go URL (default 10.62.91.2:18098)
  --shadow-url URL      Shadow Go URL (default 127.0.0.1:18099)
  --sidecar-url URL     Legacy sidecar URL (default 127.0.0.1:18097)
  --shadow-project SLUG Project used in the shadow comparison endpoints
  --g0-evidence FILE    Use a CI/local G0 evidence file instead of running go test/vet/race
  --backfill-report F   Use a previously generated reconciliation report instead of live SQLite/PG compare
  --backfill-tables L   Comma list for live reconciliation (default deployments,integrations)
  --backfill-mode M     full (counts + digests, default) or counts
  --from-backup DIR     Backup directory for rollback/archive-sqlite (default: latest)
  --evidence-dir DIR    Directory for transcripts and gate evidence
  --stabilize-seconds N Wait N seconds before archive validation/after cutover (default 0)
  --wait-seconds N      Timeout for HTTP/port/systemd readiness waits (default 60)
EOF
}

log() { printf '[%s] %s\n' "$(date -u +%H:%M:%S)" "$*"; }
fail_gate() { GATE_FAILURES+=("$1"); log "GATE FAIL [$1]: $2"; }
pass_gate() { log "GATE PASS [$1]: $2"; }
die() { log "FATAL: $*"; exit 1; }

banner() {
	printf '\n===== %s =====\n' "$*"
}

trim() {
	local v="$1"
	v="${v#"${v%%[![:space:]]*}"}"
	v="${v%"${v##*[![:space:]]}"}"
	printf '%s' "$v"
}

read_env_key() { # file key
	local file="$1" key="$2" line k v out=""
	[ -r "$file" ] || return 0
	while IFS= read -r line || [ -n "$line" ]; do
		line="${line%$'\r'}"
		line="$(trim "$line")"
		case "$line" in ''|\#*|';'*) continue ;; esac
		line="${line#export }"
		k="${line%%=*}"
		[ "$k" = "$line" ] && continue
		k="$(trim "$k")"
		[ "$k" = "$key" ] || continue
		v="${line#*=}"
		v="$(trim "$v")"
		if [ "${#v}" -ge 2 ]; then
			case "$v" in
			\"*\") v="${v:1:${#v}-2}" ;;
			\'*\') v="${v:1:${#v}-2}" ;;
			esac
		fi
		out="$v"
	done < "$file"
	printf '%s' "$out"
}

env_has_legacy_keys() { # file -> 0 if an active legacy key exists
	local file="$1" line check
	[ -r "$file" ] || return 1
	while IFS= read -r line || [ -n "$line" ]; do
		check="${line%$'\r'}"
		check="$(trim "$check")"
		if [[ "$check" =~ ^(export[[:space:]]+)?KOMODO_AGENT_LEGACY_(URL|TOKEN)= ]]; then
			return 0
		fi
	done < "$file"
	return 1
}

legacy_keys_in_dropins() { # -> 0 if a systemd drop-in/unit sets an active legacy key
	local f
	for f in "$UNIT_DIR/$GO_UNIT" "$UNIT_DIR/${GO_UNIT}.d"/*.conf "/run/systemd/system/${GO_UNIT}.d"/*.conf; do
		[ -f "$f" ] || continue
		if grep -qE '^[[:space:]]*(Environment=.*)?KOMODO_AGENT_LEGACY_(URL|TOKEN)=' "$f" 2>/dev/null; then
			printf '%s\n' "$f"
			return 0
		fi
	done
	return 1
}

strip_legacy_env() { # src dst [extra-comment]
	local src="$1" dst="$2" line check removed=0 tmp
	tmp="${dst}.tmp.$$"
	umask 077
	: > "$tmp"
	while IFS= read -r line || [ -n "$line" ]; do
		line="${line%$'\r'}"
		check="$(trim "$line")"
		if [[ "$check" =~ ^(export[[:space:]]+)?KOMODO_AGENT_LEGACY_(URL|TOKEN)= ]]; then
			removed=$((removed + 1))
			continue
		fi
		printf '%s\n' "$line" >> "$tmp"
	done < "$src"
	printf '# %s decommission: KOMODO_AGENT_LEGACY_URL/TOKEN removed (%d line(s); sidecar 18097 retired)\n' \
		"$RUN_STAMP" "$removed" >> "$tmp"
	if [ "$dst" != "$src" ] && [ -e "$dst" ] && [ -w "$dst" ]; then
		local mode
		mode="$(stat -c '%a' "$dst" 2>/dev/null || echo 600)"
		chmod "$mode" "$tmp" 2>/dev/null || true
	fi
	chmod 600 "$tmp" 2>/dev/null || true
	mv -f "$tmp" "$dst"
}

cleanup_tmp() {
	local f
	if [ "${#TMP_FILES[@]}" -gt 0 ]; then
		for f in "${TMP_FILES[@]}"; do
			[ -n "$f" ] && rm -f "$f" 2>/dev/null || true
		done
	fi
}
trap cleanup_tmp EXIT

cfg_escape() {
	local v="$1"
	v="${v//\\/\\\\}"
	v="${v//\"/\\\"}"
	v="${v//$'\n'/}"
	v="${v//$'\r'/}"
	printf '%s' "$v"
}

http_fetch() { # url token outfile -> prints HTTP code; returns curl rc
	local url="$1" token="${2:-}" out="$3" cfg code rc esc
	cfg="$(mktemp "${TMPDIR:-/tmp}/kdec-curl.XXXXXX")"
	TMP_FILES+=("$cfg")
	chmod 600 "$cfg" 2>/dev/null || true
	esc="$(cfg_escape "$url")"
	{
		printf 'silent\nshow-error\nmax-time = 30\n'
		if [ -n "$token" ]; then
			local et
			et="$(cfg_escape "$token")"
			printf 'header = "X-CloudIF-Token: %s"\n' "$et"
		fi
		printf 'url = "%s"\n' "$esc"
	} > "$cfg"
	set +e
	code="$("$CURL_BIN" -K "$cfg" -o "$out" -w '%{http_code}' 2>"$out.err")"
	rc=$?
	set -e
	rm -f "$cfg" 2>/dev/null || true
	[ -n "$code" ] || code="000"
	printf '%s' "$code"
	return "$rc"
}

agent_token() {
	if [ -n "${KOMODO_AGENT_TOKEN:-}" ]; then
		printf '%s' "$KOMODO_AGENT_TOKEN"
	else
		read_env_key "$GO_ENV" KOMODO_AGENT_TOKEN
	fi
}

publication_token() {
	if [ -n "${KOMODO_PUBLICATION_TOKEN:-}" ]; then
		printf '%s' "$KOMODO_PUBLICATION_TOKEN"
	else
		read_env_key "$GO_ENV" KOMODO_PUBLICATION_TOKEN
	fi
}

unit_active() {
	"$SYSTEMCTL" is-active "$1" >/dev/null 2>&1
}

unit_enabled() {
	"$SYSTEMCTL" is-enabled "$1" 2>/dev/null | head -1 || true
}

port_listening() { # port -> 0 if listening
	local port="$1" out
	out="$("$SS_BIN" -ltn "sport = :${port}" 2>/dev/null || true)"
	if printf '%s\n' "$out" | grep -q 'LISTEN'; then
		return 0
	fi
	if [ "$(printf '%s\n' "$out" | grep -cvE '^(State|Netid|Recv-Q|[[:space:]]*$)' || true)" -gt 0 ]; then
		return 0
	fi
	return 1
}

wait_http_code() { # url token expected timeout label
	local url="$1" token="${2:-}" want="$3" timeout="$4" label="$5"
	local end=$((SECONDS + timeout)) tmp code rc
	tmp="$(mktemp "${TMPDIR:-/tmp}/kdec-wait.XXXXXX")"
	TMP_FILES+=("$tmp")
	while [ "$SECONDS" -lt "$end" ]; do
		code="$(http_fetch "$url" "$token" "$tmp")" && rc=0 || rc=$?
		if [ "$rc" -eq 0 ] && [ "$code" = "$want" ]; then
			rm -f "$tmp" 2>/dev/null || true
			return 0
		fi
		sleep 1
	done
	rm -f "$tmp" 2>/dev/null || true
	return 1
}

wait_port_closed() { # port timeout
	local port="$1" timeout="$2"
	local end=$((SECONDS + timeout))
	while [ "$SECONDS" -lt "$end" ]; do
		if ! port_listening "$port"; then return 0; fi
		sleep 1
	done
	! port_listening "$port"
}

wait_port_open() { # port timeout
	local port="$1" timeout="$2"
	local end=$((SECONDS + timeout))
	while [ "$SECONDS" -lt "$end" ]; do
		if port_listening "$port"; then return 0; fi
		sleep 1
	done
	port_listening "$port"
}

json_field() { # file key [default]
	"$PYTHON_BIN" - "$1" "$2" "${3:-}" <<'PY'
import json, sys
try:
    d = json.load(open(sys.argv[1], encoding="utf-8"))
    v = d.get(sys.argv[2], sys.argv[3])
    if isinstance(v, bool):
        print("true" if v else "false")
    elif v is None:
        print("")
    else:
        print(v)
except Exception:
    print(sys.argv[3])
PY
}

json_write() { # outfile key=value...
	local out="$1"; shift
	"$PYTHON_BIN" - "$out" "$@" <<'PY'
import json, sys
out = sys.argv[1]
data = {}
for item in sys.argv[2:]:
    k, _, v = item.partition("=")
    data[k] = v
with open(out, "w", encoding="utf-8") as fh:
    fh.write(json.dumps(data, indent=2, sort_keys=True) + "\n")
PY
}

write_transcript_header() {
	mkdir -p "$EVIDENCE_DIR"
	chmod 700 "$EVIDENCE_DIR" 2>/dev/null || true
	exec > >(tee -a "$EVIDENCE_DIR/transcript.log") 2>&1
	log "komodo-decommission mode=$MODE execute=$EXECUTE stamp=$RUN_STAMP host=$(hostname 2>/dev/null || echo unknown) user=$(id -un 2>/dev/null || echo unknown)"
	log "evidence-dir=$EVIDENCE_DIR"
}

# --------------------------------------------------------------------------- G0
gate_g0() {
	banner "G0 testes/build (local ou evidencia)"
	local out="$EVIDENCE_DIR/g0-tests.txt"
	if [ -n "$G0_EVIDENCE" ]; then
		if [ ! -r "$G0_EVIDENCE" ]; then
			fail_gate "G0" "G0 evidence file not readable: $G0_EVIDENCE"
			return
		fi
		cp "$G0_EVIDENCE" "$EVIDENCE_DIR/g0-evidence.txt"
		local missing="" marker
		for marker in gofmt=PASS go_test=PASS go_vet=PASS go_test_race=PASS build_linux=PASS; do
			grep -qx "$marker" "$G0_EVIDENCE" || missing="$missing $marker"
		done
		if [ -n "$missing" ]; then
			fail_gate "G0" "G0 evidence missing marker(s):$missing"
		else
			pass_gate "G0" "pre-signed G0 evidence (kept at $EVIDENCE_DIR/g0-evidence.txt)"
		fi
		return
	fi
	if ! command -v go >/dev/null 2>&1; then
		fail_gate "G0" "go toolchain not found; run G0 in CI and pass --g0-evidence FILE"
		return
	fi
	if [ ! -f "$REPO_DIR/go.mod" ]; then
		fail_gate "G0" "go.mod not found under $REPO_DIR (set KOMODO_REPO_DIR or --g0-evidence)"
		return
	fi
	local rc=0
	(
		set -e
		cd "$REPO_DIR"
		echo "== gofmt -l cmd internal"
		fmt_out="$(gofmt -l cmd internal)"
		printf '%s\n' "$fmt_out"
		[ -z "$fmt_out" ]
		echo "== go vet ./..."
		go vet ./...
		echo "== go test -count=1 ./..."
		go test -count=1 ./...
		echo "== go test -race -count=1 ./..."
		go test -race -count=1 ./...
		echo "== linux static build"
		CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build -trimpath -ldflags "-s -w" \
			-o bin/komodo-agent-linux-amd64 ./cmd/komodo-agent
		sha256sum bin/komodo-agent-linux-amd64
	) > "$out" 2>&1 || rc=$?
	if [ "$rc" -ne 0 ]; then
		fail_gate "G0" "local go gate failed (RC=$rc), see $out"
		return
	fi
	{
		printf 'gofmt=PASS\ngo_test=PASS\ngo_vet=PASS\ngo_test_race=PASS\nbuild_linux=PASS\n'
		grep '^[0-9a-f]' "$out" | tail -1 || true
	} > "$EVIDENCE_DIR/g0-evidence.txt"
	pass_gate "G0" "gofmt/vet/test/race/linux build PASS ($out)"
}

# --------------------------------------------------------------------------- G1
resolve_candidate_url() {
	if [ -n "$CANDIDATE_URL" ]; then
		printf '%s' "$CANDIDATE_URL"
		return
	fi
	local tmp
	tmp="$(mktemp "${TMPDIR:-/tmp}/kdec-probe.XXXXXX")"
	TMP_FILES+=("$tmp")
	local code
	code="$(http_fetch "${SHADOW_URL}/healthz" "" "$tmp" 2>/dev/null || true)"
	rm -f "$tmp" 2>/dev/null || true
	if [ "$code" = "200" ]; then
		printf '%s' "$SHADOW_URL"
	else
		printf '%s' "$GO_URL"
	fi
}

gate_g1_routes() {
	banner "G1 rotas 66/66 (/agent/routes)"
	local url token code rc out="$EVIDENCE_DIR/g1-routes.json" summary="$EVIDENCE_DIR/g1-routes-summary.json"
	url="$(resolve_candidate_url)"
	token="$(agent_token)"
	log "candidate=$url"
	code="$(http_fetch "${url}/agent/routes" "$token" "$out")" && rc=0 || rc=$?
	if [ "$rc" -ne 0 ] || [ "$code" != "200" ]; then
		fail_gate "G1" "GET ${url}/agent/routes rc=$rc http=$code ($(head -c 200 "$out.err" 2>/dev/null || true))"
		return
	fi
	if "$PYTHON_BIN" "$GATE_HELPER" routes --input "$out" --baseline "$ROUTES_BASELINE" \
		--out "$summary" --expect 66 --url "$url" --require-go --require-no-legacy-proxy true; then
		pass_gate "G1" "/agent/routes 66/66 implemented, baseline match, legacy_proxy_configured=false"
	else
		fail_gate "G1" "route inventory is not 66/66 or does not match $ROUTES_BASELINE (see $summary)"
	fi
}

# --------------------------------------------------------------------------- G2
gate_g2_backfill() {
	banner "G2 backfill reconciliado (SQLite legado x PostgreSQL)"
	local report="$EVIDENCE_DIR/g2-backfill.json" summary="$EVIDENCE_DIR/g2-backfill-gate.json"
	if [ -n "$BACKFILL_REPORT" ]; then
		if [ ! -r "$BACKFILL_REPORT" ]; then
			fail_gate "G2" "backfill report not readable: $BACKFILL_REPORT"
			return
		fi
		cp "$BACKFILL_REPORT" "$report"
		if "$PYTHON_BIN" "$GATE_HELPER" backfill-report --input "$report" --out "$summary" \
			--expected-tables "$BACKFILL_TABLES" --max-age-hours "$BACKFILL_MAX_AGE_HOURS" \
			--sqlite-db "$SQLITE_DB"; then
			pass_gate "G2" "backfill report reconciled and fresh ($report)"
		else
			fail_gate "G2" "backfill report invalid/stale/mismatched (see $summary)"
		fi
		return
	fi
	if [ ! -r "$SQLITE_DB" ]; then
		fail_gate "G2" "legacy SQLite not readable: $SQLITE_DB"
		return
	fi
	if [ -z "${KOMODO_PG_DSN:-}" ]; then
		local dsn
		dsn="$(read_env_key "$GO_ENV" KOMODO_AGENT_STATE_DSN)"
		if [ -n "$dsn" ]; then export KOMODO_PG_DSN="$dsn"; fi
	fi
	local rc=0
	"$PYTHON_BIN" "$RECONCILE_HELPER" --db "$SQLITE_DB" --tables "$BACKFILL_TABLES" \
		--mode "$BACKFILL_MODE" --report "$report" --timeout "$RECONCILE_TIMEOUT" \
		> "$EVIDENCE_DIR/g2-backfill.log" 2>&1 || rc=$?
	cat "$EVIDENCE_DIR/g2-backfill.log"
	if [ "$rc" -ne 0 ]; then
		fail_gate "G2" "live reconciliation failed (RC=$rc, see $report)"
		return
	fi
	if "$PYTHON_BIN" "$GATE_HELPER" backfill-report --input "$report" --out "$summary" \
		--expected-tables "$BACKFILL_TABLES" --max-age-hours "$BACKFILL_MAX_AGE_HOURS" \
		--sqlite-db "$SQLITE_DB"; then
		pass_gate "G2" "tables [$BACKFILL_TABLES] source==target counts/digests"
	else
		fail_gate "G2" "reconcile report gate failed (see $summary)"
	fi
}

# --------------------------------------------------------------------------- G3
gate_g3_shadow() {
	banner "G3 shadow verde (sidecar 18097 x Go shadow 18099)"
	local token ltoken tmp_root pair_args=() code rc label legacy_file go_file idx=0 p safe
	local shadow_base="${SHADOW_URL%/}" sidecar_base="${SIDECAR_URL%/}"
	token="$(agent_token)"
	ltoken="${KOMODO_AGENT_LEGACY_TOKEN:-$(read_env_key "$SIDECAR_ENV" KOMODO_AGENT_TOKEN)}"
	tmp_root="$EVIDENCE_DIR/shadow"
	rm -rf "$tmp_root"; mkdir -p "$tmp_root"
	if ! wait_port_open "$SIDECAR_PORT" 2 || [ "$(http_fetch "${sidecar_base}/health" "$ltoken" "$tmp_root/sidecar-health.json" 2>/dev/null || true)" != "200" ]; then
		fail_gate "G3" "legacy sidecar not healthy at ${sidecar_base}/health"
		return
	fi
	local paths=()
	IFS=';' read -r -a paths <<< "$SHADOW_PATHS"
	for p in "${paths[@]}"; do
		p="$(trim "$p")"
		[ -n "$p" ] || continue
		idx=$((idx + 1))
		label="$p"
		safe="$(printf '%s' "$p" | tr -c 'A-Za-z0-9._-' '_')"
		legacy_file="$tmp_root/${idx}-legacy-${safe}.json"
		go_file="$tmp_root/${idx}-go-${safe}.json"
		local lcode gcode lrc grc
		lcode="$(http_fetch "${sidecar_base}${p}" "$ltoken" "$legacy_file")" && lrc=0 || lrc=$?
		gcode="$(http_fetch "${shadow_base}${p}" "$token" "$go_file")" && grc=0 || grc=$?
		if [ "$lrc" -ne 0 ] || [ "$lcode" != "200" ]; then
			fail_gate "G3" "legacy $p rc=$lrc http=$lcode"
			continue
		fi
		if [ "$grc" -ne 0 ] || [ "$gcode" != "200" ]; then
			fail_gate "G3" "shadow $p rc=$grc http=$gcode"
			continue
		fi
		pair_args+=(--pair "${label}|${legacy_file}|${go_file}")
	done
	if [ "${#pair_args[@]}" -eq 0 ]; then
		fail_gate "G3" "no shadow endpoint could be fetched"
		return
	fi
	local ignore_arg=""
	if [ -n "$SHADOW_IGNORE_EXTRA" ]; then ignore_arg="--ignore $SHADOW_IGNORE_EXTRA"; fi
	# shellcheck disable=SC2086
	if "$PYTHON_BIN" "$GATE_HELPER" shadow "${pair_args[@]}" $ignore_arg --out "$EVIDENCE_DIR/g3-shadow.json"; then
		pass_gate "G3" "all ${#pair_args[@]} shadow comparisons green (only documented CONTRACT §10 diffs ignored)"
	else
		fail_gate "G3" "shadow diff detected (see $EVIDENCE_DIR/g3-shadow.json)"
	fi
}

# --------------------------------------------------------------------------- G4
gate_g4_config() {
	banner "G4 config/decommission preflight"
	local out_cc="$EVIDENCE_DIR/g4-check-config.json"
	local out_dc="$EVIDENCE_DIR/g4-check-decommission.json"
	local summary_cc="$EVIDENCE_DIR/g4-check-config-gate.json"
	local summary_dc="$EVIDENCE_DIR/g4-check-decommission-gate.json"
	if [ ! -r "$GO_ENV" ]; then
		fail_gate "G4" "Go env file not readable: $GO_ENV"
		return
	fi
	if [ ! -x "$CANDIDATE_BIN" ]; then
		fail_gate "G4" "candidate binary not executable: $CANDIDATE_BIN"
		return
	fi
	if dropin="$(legacy_keys_in_dropins)"; then
		fail_gate "G4" "systemd unit/drop-in still sets legacy proxy: $dropin"
		return
	fi
	VERIFY_ENV="$(mktemp "${TMPDIR:-/tmp}/kdec-goenv.XXXXXX")"
	TMP_FILES+=("$VERIFY_ENV")
	strip_legacy_env "$GO_ENV" "$VERIFY_ENV"
	local rc_cc=0 rc_dc=0
	(
		unset KOMODO_AGENT_LEGACY_URL KOMODO_AGENT_LEGACY_TOKEN KOMODO_AGENT_ENV_FILE
		KOMODO_AGENT_ENV_FILE="$VERIFY_ENV" "$CANDIDATE_BIN" -check-config > "$out_cc" 2> "$out_cc.err"
	) || rc_cc=$?
	(
		unset KOMODO_AGENT_LEGACY_URL KOMODO_AGENT_LEGACY_TOKEN KOMODO_AGENT_ENV_FILE
		KOMODO_AGENT_ENV_FILE="$VERIFY_ENV" "$CANDIDATE_BIN" -check-decommission > "$out_dc" 2> "$out_dc.err"
	) || rc_dc=$?
	local ok=1
	if ! "$PYTHON_BIN" "$GATE_HELPER" config --input "$out_cc" --kind check-config --out "$summary_cc"; then ok=0; fi
	if ! "$PYTHON_BIN" "$GATE_HELPER" config --input "$out_dc" --kind check-decommission --out "$summary_dc"; then ok=0; fi
	if [ "$rc_cc" -ne 0 ] || [ "$rc_dc" -ne 0 ]; then
		log "candidate binary exit codes: check-config=$rc_cc check-decommission=$rc_dc"
	fi
	if [ "$ok" -eq 1 ] && [ "$rc_cc" -eq 0 ] && [ "$rc_dc" -eq 0 ]; then
		pass_gate "G4" "$CANDIDATE_BIN ready: strict auth, authoritative PostgreSQL, 66/66, legacy proxy absent"
	else
		fail_gate "G4" "config/decommission preflight failed (see $summary_cc / $summary_dc)"
	fi
	rm -f "$VERIFY_ENV" 2>/dev/null || true
}

# --------------------------------------------------------------------------- G5
gate_g5_host() {
	banner "G5 host/units preflight"
	local ok=1
	if [ ! -r "$GO_ENV" ]; then fail_gate "G5" "GO env unreadable: $GO_ENV"; ok=0; fi
	if [ ! -r "$SQLITE_DB" ]; then fail_gate "G5" "legacy SQLite unreadable: $SQLITE_DB"; ok=0; fi
	if ! unit_active "$SIDECAR_UNIT"; then
		fail_gate "G5" "sidecar unit $SIDECAR_UNIT is not active before cutover"
		ok=0
	fi
	if unit_active "$LEGACY_PRIMARY_UNIT"; then
		fail_gate "G5" "legacy primary $LEGACY_PRIMARY_UNIT is active: two Python processes on one SQLite"
		ok=0
	fi
	if [ "$ok" -eq 1 ]; then pass_gate "G5" "sidecar active, legacy primary inactive, env/SQLite readable"; fi
}

run_gates() {
	GATE_FAILURES=()
	gate_g0
	gate_g1_routes
	gate_g2_backfill
	gate_g3_shadow
	gate_g4_config
	gate_g5_host
	printf '\n===== GATE SUMMARY =====\n'
	if [ "${#GATE_FAILURES[@]}" -eq 0 ]; then
		log "ALL GATES PASS"
		printf '%s\n' "PASS" > "$EVIDENCE_DIR/gates-passed.txt"
		return 0
	fi
	printf '%s\n' "${GATE_FAILURES[@]}" > "$EVIDENCE_DIR/gate-failures.txt"
	log "GATES FAILED (${#GATE_FAILURES[@]}): ${GATE_FAILURES[*]}"
	return 1
}

# --------------------------------------------------------------------------- backup helpers
manifest_backup() {
	(cd "$1" && find . -type f ! -name manifest.sha256 | LC_ALL=C sort | while IFS= read -r f; do sha256sum "$f"; done > manifest.sha256)
}

latest_backup_dir() {
	local limit="${1:-}"
	if [ -n "$FROM_BACKUP" ]; then
		printf '%s' "$FROM_BACKUP"
		return 0
	fi
	local f
	f="$(ls -1dt "$BACKUP_ROOT"/*/cutover.json 2>/dev/null | head -1 || true)"
	[ -n "$f" ] || return 1
	dirname "$f"
}

backup_pre_state() {
	BACKUP_DIR="$BACKUP_ROOT/$RUN_STAMP"
	mkdir -p "$BACKUP_DIR/units" "$BACKUP_DIR/env" "$BACKUP_DIR/bin" "$BACKUP_DIR/evidence"
	chmod 700 "$BACKUP_DIR" || true
	local u
	for u in "$GO_UNIT" "$SIDECAR_UNIT" "$SHADOW_UNIT" "$LEGACY_PRIMARY_UNIT"; do
		if [ -f "$UNIT_DIR/$u" ]; then cp -p "$UNIT_DIR/$u" "$BACKUP_DIR/units/$u"; fi
	done
	cp -p "$GO_ENV" "$BACKUP_DIR/env/komodo-agent-go.env"
	[ -r "$SIDECAR_ENV" ] && cp -p "$SIDECAR_ENV" "$BACKUP_DIR/env/komodo-agent-legacy.env" || true
	if [ -x "$GO_BIN" ]; then
		cp -p "$GO_BIN" "$BACKUP_DIR/bin/komodo-agent"
		sha256sum "$BACKUP_DIR/bin/komodo-agent" > "$BACKUP_DIR/bin/komodo-agent.sha256"
	fi
	# Pre-change live inventory, metrics and unit state.
	local token code rc
	token="$(agent_token)"
	code="$(http_fetch "${GO_URL%/}/agent/routes" "$token" "$BACKUP_DIR/pre-routes.json")" && rc=0 || rc=$?
	if [ "$rc" -ne 0 ] || [ "$code" != "200" ]; then
		die "cannot capture pre-cutover /agent/routes from $GO_URL (rc=$rc http=$code); refusing to cut over"
	fi
	code="$(http_fetch "${GO_URL%/}/metrics" "" "$BACKUP_DIR/pre-metrics.txt" 2>/dev/null || true)" || true
	code="$(http_fetch "${GO_URL%/}/healthz" "" "$BACKUP_DIR/pre-healthz.json" 2>/dev/null || true)" || true
	local pre_count pre_impl pre_unimpl pre_proxy side_enabled side_active shadow_active
	pre_count="$(json_field "$BACKUP_DIR/pre-routes.json" route_count '')"
	pre_impl="$(json_field "$BACKUP_DIR/pre-routes.json" implemented_count '')"
	pre_unimpl="$(json_field "$BACKUP_DIR/pre-routes.json" unimplemented_count '')"
	pre_proxy="$(json_field "$BACKUP_DIR/pre-routes.json" legacy_proxy_configured 'unknown')"
	side_enabled="$(unit_enabled "$SIDECAR_UNIT")"
	side_active="inactive"; unit_active "$SIDECAR_UNIT" && side_active="active"
	shadow_active="inactive"; unit_active "$SHADOW_UNIT" && shadow_active="active"
	json_write "$BACKUP_DIR/pre-state.json" \
		"stamp=$RUN_STAMP" "approval=${APPROVAL:-}" "go_url=$GO_URL" \
		"route_count=$pre_count" "implemented_count=$pre_impl" "unimplemented_count=$pre_unimpl" \
		"legacy_proxy_configured=$pre_proxy" "sidecar_was_active=$side_active" \
		"sidecar_was_enabled=$side_enabled" "shadow_was_active=$shadow_active" \
		"sqlite_db=$SQLITE_DB" "sqlite_size=$(stat -c '%s' "$SQLITE_DB" 2>/dev/null || echo '')" \
		"sqlite_mtime=$(stat -c '%Y' "$SQLITE_DB" 2>/dev/null || echo '')"
	manifest_backup "$BACKUP_DIR"
	log "backup created at $BACKUP_DIR (manifest.sha256)"
}

# --------------------------------------------------------------------------- post-cutover validation
fetch_and_gate_primary() {
	# Validates /readyz, /agent/routes (66/66, no proxy), /metrics (proxy 0/501 0)
	# and config against the live primary. Returns 0 when all pass.
	local token rc failures=0 code
	token="$(agent_token)"
	mkdir -p "$EVIDENCE_DIR/post"
	code="$(http_fetch "${GO_URL%/}/readyz" "" "$EVIDENCE_DIR/post/readyz.json")" && rc=0 || rc=$?
	if [ "$rc" -ne 0 ] || [ "$code" != "200" ]; then
		log "post /readyz FAIL rc=$rc http=$code"
		failures=$((failures + 1))
	fi
	"$PYTHON_BIN" "$GATE_HELPER" readyz --input "$EVIDENCE_DIR/post/readyz.json" \
		--http-code "${code:-0}" --out "$EVIDENCE_DIR/post/readyz-gate.json" || failures=$((failures + 1))

	code="$(http_fetch "${GO_URL%/}/agent/routes" "$token" "$EVIDENCE_DIR/post/routes.json")" && rc=0 || rc=$?
	if [ "$rc" -ne 0 ] || [ "$code" != "200" ]; then
		log "post /agent/routes FAIL rc=$rc http=$code"
		failures=$((failures + 1))
	fi
	"$PYTHON_BIN" "$GATE_HELPER" routes --input "$EVIDENCE_DIR/post/routes.json" \
		--baseline "$ROUTES_BASELINE" --out "$EVIDENCE_DIR/post/routes-gate.json" \
		--expect 66 --url "$GO_URL" --require-go --require-no-legacy-proxy true || failures=$((failures + 1))

	code="$(http_fetch "${GO_URL%/}/metrics" "" "$EVIDENCE_DIR/post/metrics.txt")" && rc=0 || rc=$?
	if [ "$rc" -ne 0 ] || [ "$code" != "200" ]; then
		log "post /metrics FAIL rc=$rc http=$code"
		failures=$((failures + 1))
	fi
	"$PYTHON_BIN" "$GATE_HELPER" metrics --input "$EVIDENCE_DIR/post/metrics.txt" \
		--out "$EVIDENCE_DIR/post/metrics-gate.json" || failures=$((failures + 1))

	if port_listening "$SIDECAR_PORT"; then
		log "post port $SIDECAR_PORT still listening: FAIL"
		failures=$((failures + 1))
	else
		log "post port $SIDECAR_PORT closed: PASS"
	fi
	if env_has_legacy_keys "$GO_ENV"; then
		log "post $GO_ENV still has KOMODO_AGENT_LEGACY_*: FAIL"
		failures=$((failures + 1))
	else
		log "post $GO_ENV has no active legacy proxy keys: PASS"
	fi
	local envf="$GO_ENV" out_cc="$EVIDENCE_DIR/post/check-config.json" out_dc="$EVIDENCE_DIR/post/check-decommission.json" rcc=0 rdc=0
	(
		unset KOMODO_AGENT_LEGACY_URL KOMODO_AGENT_LEGACY_TOKEN KOMODO_AGENT_ENV_FILE
		KOMODO_AGENT_ENV_FILE="$envf" "$GO_BIN" -check-config > "$out_cc" 2> "$out_cc.err"
	) || rcc=$?
	(
		unset KOMODO_AGENT_LEGACY_URL KOMODO_AGENT_LEGACY_TOKEN KOMODO_AGENT_ENV_FILE
		KOMODO_AGENT_ENV_FILE="$envf" "$GO_BIN" -check-decommission > "$out_dc" 2> "$out_dc.err"
	) || rdc=$?
	"$PYTHON_BIN" "$GATE_HELPER" config --input "$out_cc" --kind check-config \
		--out "$EVIDENCE_DIR/post/check-config-gate.json" || failures=$((failures + 1))
	"$PYTHON_BIN" "$GATE_HELPER" config --input "$out_dc" --kind check-decommission \
		--out "$EVIDENCE_DIR/post/check-decommission-gate.json" || failures=$((failures + 1))
	[ "$rcc" -eq 0 ] || failures=$((failures + 1))
	[ "$rdc" -eq 0 ] || failures=$((failures + 1))
	return "$failures"
}

# --------------------------------------------------------------------------- cutover
rollback_and_die() { # message — used only after the sidecar has been touched
	local msg="$1"
	log "ERROR during cutover: $msg; automatic rollback"
	do_rollback "$BACKUP_DIR" || true
	die "$msg (rolled back)"
}

do_cutover() {
	banner "CUTOVER: parar sidecar 18097, remover proxy 501 e validar 66/66"
	backup_pre_state
	local started
	started="$(date -u +%Y-%m-%dT%H:%M:%SZ)"

	banner "1/5 parar sidecar $SIDECAR_UNIT"
	"$SYSTEMCTL" stop "$SIDECAR_UNIT" || rollback_and_die "systemctl stop $SIDECAR_UNIT failed"
	if ! wait_port_closed "$SIDECAR_PORT" "$WAIT_SECONDS"; then
		rollback_and_die "port $SIDECAR_PORT is still listening after stopping $SIDECAR_UNIT"
	fi
	if unit_active "$SIDECAR_UNIT"; then
		rollback_and_die "unit $SIDECAR_UNIT is still active after stop"
	fi
	"$SYSTEMCTL" disable "$SIDECAR_UNIT" >/dev/null 2>&1 || true
	log "sidecar stopped and disabled; port $SIDECAR_PORT closed"

	banner "2/5 instalar binario candidato e remover KOMODO_AGENT_LEGACY_*"
	if [ "$CANDIDATE_BIN" != "$GO_BIN" ]; then
		if [ ! -x "$CANDIDATE_BIN" ]; then
			rollback_and_die "candidate binary not executable: $CANDIDATE_BIN"
		fi
		install -m 0755 "$CANDIDATE_BIN" "${GO_BIN}.new.$$" || rollback_and_die "install candidate failed"
		mv -f "${GO_BIN}.new.$$" "$GO_BIN" || rollback_and_die "atomic replace $GO_BIN failed"
		log "installed candidate $CANDIDATE_BIN -> $GO_BIN"
	fi
	local tmp
	tmp="$(mktemp "$(dirname "$GO_ENV")/.komodo-agent-go.env.XXXXXX")" || rollback_and_die "mktemp next to $GO_ENV failed"
	TMP_FILES+=("$tmp")
	strip_legacy_env "$GO_ENV" "$tmp" || rollback_and_die "strip legacy keys failed"
	if [ -e "$GO_ENV" ]; then
		local mode
		mode="$(stat -c '%a' "$GO_ENV" 2>/dev/null || echo 600)"
		chmod "$mode" "$tmp" 2>/dev/null || true
		if [ "$(id -u 2>/dev/null || echo 1)" = "0" ] && command -v chown >/dev/null 2>&1; then
			chown --reference="$GO_ENV" "$tmp" 2>/dev/null || true
		fi
	fi
	mv -f "$tmp" "$GO_ENV" || rollback_and_die "replace $GO_ENV failed"
	if env_has_legacy_keys "$GO_ENV"; then
		rollback_and_die "failed to strip KOMODO_AGENT_LEGACY_* from $GO_ENV"
	fi
	log "KOMODO_AGENT_LEGACY_URL/TOKEN removed from $GO_ENV"

	banner "3/5 reiniciar $GO_UNIT e aguardar /healthz"
	"$SYSTEMCTL" daemon-reload || true
	"$SYSTEMCTL" restart "$GO_UNIT" || rollback_and_die "systemctl restart $GO_UNIT failed"
	if ! wait_http_code "${GO_URL%/}/healthz" "" 200 "$WAIT_SECONDS" healthz; then
		rollback_and_die "primary /healthz failed after cutover"
	fi
	log "primary /healthz 200"

	banner "4/5 validar /readyz, /agent/routes 66/66, metricas e porta 18097 fechada"
	local post_rc=0
	fetch_and_gate_primary || post_rc=$?
	if [ "$post_rc" -ne 0 ]; then
		log "post-cutover validation failed ($post_rc check(s)); automatic rollback"
		do_rollback "$BACKUP_DIR" || true
		die "cutover failed post-validation (rolled back; evidence in $EVIDENCE_DIR/post)"
	fi
	log "post-cutover validation PASS"

	banner "5/5 encerrar shadow e registrar cutover"
	if unit_active "$SHADOW_UNIT"; then
		"$SYSTEMCTL" stop "$SHADOW_UNIT" >/dev/null 2>&1 || true
		log "shadow unit $SHADOW_UNIT stopped"
	fi
	local finished binary_sha
	finished="$(date -u +%Y-%m-%dT%H:%M:%SZ)"
	binary_sha="$(sha256sum "$GO_BIN" | awk '{print $1}')"
	json_write "$BACKUP_DIR/cutover.json" \
		"status=complete" "stamp=$RUN_STAMP" "approval=${APPROVAL:-}" \
		"started_at=$started" "finished_at=$finished" "binary_sha256=$binary_sha" \
		"go_url=$GO_URL" "sidecar_unit=$SIDECAR_UNIT" "sidecar_port=$SIDECAR_PORT" \
		"backup_dir=$BACKUP_DIR" "evidence_dir=$EVIDENCE_DIR"
	cp "$EVIDENCE_DIR/post/routes-gate.json" "$BACKUP_DIR/evidence/" 2>/dev/null || true
	cp "$EVIDENCE_DIR/post/readyz-gate.json" "$BACKUP_DIR/evidence/" 2>/dev/null || true
	cp "$EVIDENCE_DIR/post/metrics-gate.json" "$BACKUP_DIR/evidence/" 2>/dev/null || true
	log "CUTOVER COMPLETE: /agent/routes 66/66, sidecar 18097 stopped, proxy 501 removed"
	log "rollback: $0 rollback --execute --approval ${APPROVAL:-<id>} --from-backup $BACKUP_DIR"
}

# --------------------------------------------------------------------------- rollback
do_rollback() {
	local bdir="${1:-}"
	if [ -z "$bdir" ]; then
		bdir="$(latest_backup_dir || true)"
	fi
	if [ -z "$bdir" ] || [ ! -d "$bdir" ]; then
		die "backup directory not found (use --from-backup DIR)"
	fi
	if [ -f "$bdir/archive.json" ]; then
		die "rollback refused: SQLite archive finalized at $bdir/archive.json (point of no return)"
	fi
	if [ -f "$bdir/manifest.sha256" ]; then
		if ! (cd "$bdir" && sha256sum -c manifest.sha256 >/dev/null 2>&1); then
			die "backup manifest verification failed in $bdir"
		fi
	fi
	[ -f "$bdir/env/komodo-agent-go.env" ] || die "backup missing env/komodo-agent-go.env"
	[ -f "$bdir/bin/komodo-agent" ] || die "backup missing bin/komodo-agent"
	[ -f "$bdir/pre-state.json" ] || die "backup missing pre-state.json"
	local pre_impl side_enabled
	pre_impl="$(json_field "$bdir/pre-state.json" implemented_count '')"
	side_enabled="$(json_field "$bdir/pre-state.json" sidecar_was_enabled '')"
	log "ROLLBACK from $bdir (pre implemented_count=$pre_impl sidecar_was_enabled=$side_enabled)"

	"$SYSTEMCTL" stop "$GO_UNIT" >/dev/null 2>&1 || true
	if [ -f "$bdir/units/$GO_UNIT" ]; then
		cp -p "$bdir/units/$GO_UNIT" "$UNIT_DIR/$GO_UNIT"
	fi
	if [ -f "$bdir/units/$SIDECAR_UNIT" ]; then
		cp -p "$bdir/units/$SIDECAR_UNIT" "$UNIT_DIR/$SIDECAR_UNIT"
	fi
	cp -p "$bdir/env/komodo-agent-go.env" "$GO_ENV"
	if [ -f "$bdir/env/komodo-agent-legacy.env" ] && [ -r "$SIDECAR_ENV" ]; then
		cp -p "$bdir/env/komodo-agent-legacy.env" "$SIDECAR_ENV"
	fi
	install -m 0755 "$bdir/bin/komodo-agent" "$GO_BIN"
	"$SYSTEMCTL" daemon-reload || true
	case "$side_enabled" in
	enabled) "$SYSTEMCTL" enable "$SIDECAR_UNIT" >/dev/null 2>&1 || true ;;
	disabled) "$SYSTEMCTL" disable "$SIDECAR_UNIT" >/dev/null 2>&1 || true ;;
	esac
	"$SYSTEMCTL" start "$SIDECAR_UNIT"
	local side_token
	side_token="${KOMODO_AGENT_LEGACY_TOKEN:-$(read_env_key "$SIDECAR_ENV" KOMODO_AGENT_TOKEN)}"
	if ! wait_http_code "${SIDECAR_URL%/}/health" "$side_token" 200 "$WAIT_SECONDS" sidecar-health; then
		die "rollback: sidecar /health did not return 200"
	fi
	if ! wait_port_open "$SIDECAR_PORT" "$WAIT_SECONDS"; then
		die "rollback: sidecar port $SIDECAR_PORT is not listening"
	fi
	"$SYSTEMCTL" restart "$GO_UNIT"
	if ! wait_http_code "${GO_URL%/}/healthz" "" 200 "$WAIT_SECONDS" go-healthz; then
		die "rollback: Go /healthz did not return 200"
	fi
	local token tmp code rc now_impl
	token="$(agent_token)"
	tmp="$(mktemp "${TMPDIR:-/tmp}/kdec-rb.XXXXXX")"
	TMP_FILES+=("$tmp")
	code="$(http_fetch "${GO_URL%/}/agent/routes" "$token" "$tmp")" && rc=0 || rc=$?
	if [ "$rc" -ne 0 ] || [ "$code" != "200" ]; then
		die "rollback: /agent/routes failed (rc=$rc http=$code)"
	fi
	now_impl="$(json_field "$tmp" implemented_count '')"
	if [ "$now_impl" != "$pre_impl" ]; then
		die "rollback: implemented_count=$now_impl != pre-cutover $pre_impl"
	fi
	local shadow_active
	shadow_active="$(json_field "$bdir/pre-state.json" shadow_was_active '')"
	if [ "$shadow_active" = "active" ] && [ -f "$bdir/units/$SHADOW_UNIT" ] && [ ! -f "$UNIT_DIR/$SHADOW_UNIT" ]; then
		cp -p "$bdir/units/$SHADOW_UNIT" "$UNIT_DIR/$SHADOW_UNIT"
	fi
	if [ "$shadow_active" = "active" ]; then
		"$SYSTEMCTL" start "$SHADOW_UNIT" >/dev/null 2>&1 || true
	fi
	json_write "$bdir/rollback.json" \
		"status=complete" "rolled_back_at=$(date -u +%Y-%m-%dT%H:%M:%SZ)" \
		"approval=${APPROVAL:-}" "implemented_count=$now_impl" "backup_dir=$bdir"
	log "ROLLBACK COMPLETE: sidecar 18097 restarted, Go $GO_BIN restored, /agent/routes implemented=$now_impl"
}

# --------------------------------------------------------------------------- archive
process_holding_db() { # path -> 0 if another process holds it open
	local db="$1" real fd target
	if [ "$(uname -s 2>/dev/null || echo unknown)" != "Linux" ]; then
		log "process check skipped: non-Linux host"
		return 1
	fi
	if command -v fuser >/dev/null 2>&1; then
		fuser "$db" >/dev/null 2>&1 && return 0
		return 1
	fi
	if command -v lsof >/dev/null 2>&1; then
		lsof -- "$db" >/dev/null 2>&1 && return 0
		return 1
	fi
	if [ -d /proc ]; then
		real="$(readlink -f "$db" 2>/dev/null || printf '%s' "$db")"
		for fd in /proc/[0-9]*/fd/*; do
			[ -L "$fd" ] || continue
			target="$(readlink "$fd" 2>/dev/null || true)"
			[ "$target" = "$real" ] && return 0
		done
	fi
	return 1
}

validate_primary_gates() { # side-effect free; appends failures
	local rc=0
	fetch_and_gate_primary || rc=$?
	return "$rc"
}

do_archive() {
	banner "ARCHIVE: snapshot SQLite legado somente leitura"
	local bdir
	bdir="$(latest_backup_dir || true)"
	[ -n "$bdir" ] && [ -f "$bdir/cutover.json" ] || die "cutover.json not found; run cutover before archive-sqlite"
	if [ -f "$bdir/archive.json" ]; then
		die "SQLite archive already recorded at $bdir/archive.json"
	fi
	if unit_active "$SIDECAR_UNIT"; then
		die "sidecar $SIDECAR_UNIT is active; stop it before archiving"
	fi
	if port_listening "$SIDECAR_PORT"; then
		die "port $SIDECAR_PORT is listening; refusing to archive a live SQLite"
	fi
	if [ ! -r "$SQLITE_DB" ]; then
		die "legacy SQLite not readable: $SQLITE_DB"
	fi
	local ready_rc=0
	validate_primary_gates || ready_rc=$?
	if [ "$ready_rc" -ne 0 ]; then
		die "primary validation failed ($ready_rc); fix before archiving"
	fi
	if process_holding_db "$SQLITE_DB"; then
		die "a process still has $SQLITE_DB open"
	fi
	if [ "$STABILIZE_SECONDS" -gt 0 ]; then
		log "stabilization wait ${STABILIZE_SECONDS}s before archive"
		sleep "$STABILIZE_SECONDS"
	fi
	local adir="$ARCHIVE_ROOT/$RUN_STAMP-sqlite"
	local dest="$adir/komodo-agent.db"
	local manifest="$adir/archive-manifest.json"
	mkdir -p "$adir"
	chmod 750 "$adir" 2>/dev/null || true
	if ! "$PYTHON_BIN" "$GATE_HELPER" archive --db "$SQLITE_DB" --dest "$dest" \
		--manifest "$manifest" --approval "$APPROVAL" --stamp "$RUN_STAMP" \
		--out "$EVIDENCE_DIR/archive-result.json"; then
		die "SQLite archive snapshot failed"
	fi
	# Freeze the legacy files: archive copy and original are read-only.
	chmod 0440 "$dest" "$manifest" 2>/dev/null || true
	if [ -n "$ARCHIVE_CHOWN" ] && [ "$(id -u 2>/dev/null || echo 1)" = "0" ]; then
		chown "$ARCHIVE_CHOWN" "$dest" "$manifest" 2>/dev/null || log "WARN: chown $ARCHIVE_CHOWN failed"
	fi
	local db
	for db in "$SQLITE_DB" "$SQLITE_DB-wal" "$SQLITE_DB-shm" "$SQLITE_DB-journal"; do
		if [ -e "$db" ]; then
			chmod 0440 "$db" || die "failed to chmod 0440 $db"
			if [ -n "$ARCHIVE_CHOWN" ] && [ "$(id -u 2>/dev/null || echo 1)" = "0" ]; then
				chown "$ARCHIVE_CHOWN" "$db" 2>/dev/null || true
			fi
		fi
	done
	if [ "$(uname -s 2>/dev/null || echo unknown)" = "Linux" ] && [ "$(id -u 2>/dev/null || echo 1)" = "0" ] && command -v chattr >/dev/null 2>&1; then
		for db in "$SQLITE_DB" "$SQLITE_DB-wal" "$SQLITE_DB-shm"; do
			[ -e "$db" ] || continue
			if chattr +i "$db" 2>/dev/null; then log "chattr +i $db"; else log "chattr +i unavailable for $db (chmod 0440 in place)"; fi
		done
	fi
	chmod 0550 "$adir" 2>/dev/null || true
	cp "$manifest" "$EVIDENCE_DIR/archive-manifest.json"
	cp "$manifest" "$bdir/archive.json"
	json_write "$bdir/archive-state.json" \
		"status=complete" "archived_at=$(date -u +%Y-%m-%dT%H:%M:%SZ)" \
		"approval=${APPROVAL:-}" "archive_dir=$adir" "manifest=$manifest" \
		"sqlite_readonly_mode=0440" "rollback_window=closed"
	log "ARCHIVE COMPLETE: $dest read-only (0440); original $SQLITE_DB frozen 0440; manifest $manifest"
}

# --------------------------------------------------------------------------- argument parsing
while [ $# -gt 0 ]; do
	case "$1" in
	check|cutover|archive-sqlite|rollback|help) MODE="$1" ;;
	--execute) EXECUTE=1 ;;
	--approval) APPROVAL="${2:-}"; shift ;;
	--approval=*) APPROVAL="${1#*=}" ;;
	--candidate-url) CANDIDATE_URL="${2:-}"; shift ;;
	--candidate-url=*) CANDIDATE_URL="${1#*=}" ;;
	--candidate-bin) CANDIDATE_BIN="${2:-}"; shift ;;
	--candidate-bin=*) CANDIDATE_BIN="${1#*=}" ;;
	--go-url) GO_URL="${2:-}"; shift ;;
	--go-url=*) GO_URL="${1#*=}" ;;
	--shadow-url) SHADOW_URL="${2:-}"; shift ;;
	--shadow-url=*) SHADOW_URL="${1#*=}" ;;
	--sidecar-url) SIDECAR_URL="${2:-}"; shift ;;
	--sidecar-url=*) SIDECAR_URL="${1#*=}" ;;
	--shadow-project) SHADOW_PROJECT="${2:-}"; shift; SHADOW_PATHS="/health;/status;/komodo/project/status?project=${SHADOW_PROJECT};/komodo/project/commits?project=${SHADOW_PROJECT}&limit=5;/komodo/deployments?project=${SHADOW_PROJECT}" ;;
	--g0-evidence) G0_EVIDENCE="${2:-}"; shift ;;
	--g0-evidence=*) G0_EVIDENCE="${1#*=}" ;;
	--backfill-report) BACKFILL_REPORT="${2:-}"; shift ;;
	--backfill-report=*) BACKFILL_REPORT="${1#*=}" ;;
	--backfill-tables) BACKFILL_TABLES="${2:-}"; shift ;;
	--backfill-tables=*) BACKFILL_TABLES="${1#*=}" ;;
	--backfill-mode) BACKFILL_MODE="${2:-}"; shift ;;
	--backfill-mode=*) BACKFILL_MODE="${1#*=}" ;;
	--from-backup) FROM_BACKUP="${2:-}"; shift ;;
	--from-backup=*) FROM_BACKUP="${1#*=}" ;;
	--evidence-dir) EVIDENCE_DIR="${2:-}"; shift ;;
	--evidence-dir=*) EVIDENCE_DIR="${1#*=}" ;;
	--stabilize-seconds) STABILIZE_SECONDS="${2:-}"; shift ;;
	--stabilize-seconds=*) STABILIZE_SECONDS="${1#*=}" ;;
	--wait-seconds) WAIT_SECONDS="${2:-}"; shift ;;
	--wait-seconds=*) WAIT_SECONDS="${1#*=}" ;;
	-h|--help) usage; exit 0 ;;
	*) echo "unknown argument: $1 (use --help)" >&2; exit 2 ;;
	esac
	shift
done
[ -n "$MODE" ] || MODE="check"
if [ "$MODE" = "help" ]; then usage; exit 0; fi
if [ -z "$EVIDENCE_DIR" ]; then
	EVIDENCE_DIR="${TMPDIR:-/tmp}/komodo-decommission-${RUN_STAMP}"
fi
if ! mkdir -p "$EVIDENCE_DIR" 2>/dev/null; then
	EVIDENCE_DIR="${TMPDIR:-/tmp}/komodo-decommission-${RUN_STAMP}"
	mkdir -p "$EVIDENCE_DIR"
fi
write_transcript_header
[ -r "$GATE_HELPER" ] || die "gate helper not found: $GATE_HELPER"
[ -r "$ROUTES_BASELINE" ] || die "route baseline not found: $ROUTES_BASELINE"
command -v "$PYTHON_BIN" >/dev/null 2>&1 || die "python3 is required (found in legacy komodo host)"

case "$MODE" in
check)
	if run_gates; then exit 0; else exit 1; fi
	;;
cutover)
	if [ "$EXECUTE" -ne 1 ]; then
		log "DRY-RUN cutover (no changes). Plan: gates -> backup $BACKUP_ROOT/$RUN_STAMP -> stop/disable $SIDECAR_UNIT -> strip KOMODO_AGENT_LEGACY_* from $GO_ENV -> restart $GO_UNIT -> validate /agent/routes 66/66, /readyz postgres, metrics proxy=0, port $SIDECAR_PORT closed"
		if run_gates; then
			log "DRY-RUN gates PASS; re-run with: $0 cutover --execute --approval <change-record>"
			exit 0
		else
			exit 1
		fi
	fi
	[ -n "$APPROVAL" ] || die "--execute requires --approval <change-record/ADR-0001 id>"
	run_gates || die "gates failed; cutover not started"
	do_cutover
	;;
archive-sqlite)
	if [ "$EXECUTE" -ne 1 ]; then
		log "DRY-RUN archive-sqlite: would snapshot $SQLITE_DB -> $ARCHIVE_ROOT/$RUN_STAMP-sqlite/, verify integrity/row counts, write manifest, and freeze $SQLITE_DB 0440 (point of no return for rollback)"
		exit 0
	fi
	[ -n "$APPROVAL" ] || die "--execute requires --approval <change-record/ADR-0001 id>"
	do_archive
	;;
rollback)
	if [ "$EXECUTE" -ne 1 ]; then
		log "DRY-RUN rollback: would restore Go binary/env/units and restart $SIDECAR_UNIT + $GO_UNIT from ${FROM_BACKUP:-latest backup under $BACKUP_ROOT}"
		exit 0
	fi
	[ -n "$APPROVAL" ] || die "--execute requires --approval <change-record/ADR-0001 id>"
	do_rollback "${FROM_BACKUP:-}"
	;;
esac
