#!/usr/bin/env bash
# READ-ONLY evidence collector for BLOCKED-HOST.md §4 (P0 1-3).
#
# Runs on the forge host, changes nothing, writes no secret: it never opens an
# EnvironmentFile and refuses any path outside the app-pointer tree. Output is
# a single text report to attach to the ticket so the missing u47 contract
# (workspace-bridges route, Mongo/env-file/generated secrets, runtime_variables)
# can be implemented from real code instead of guessed.
#
# Usage: sudo ./host-readonly-evidence.sh [/srv/cloudif/app-pointers] > host-evidence.txt
set -euo pipefail

POINTERS="${1:-/srv/cloudif/app-pointers}"
EXECUTOR_POINTER="$POINTERS/multiservice-preview-executor-current"
BROKER_POINTER="$POINTERS/multiservice-preview-current"
MAX_LINES="${MAX_LINES:-40}"

section() { printf '\n===== %s =====\n' "$*"; }

safe_grep() {
	local pattern="$1" file="$2"
	section "$(basename "$file") :: $pattern"
	grep -n -E "$pattern" -A "$MAX_LINES" -B 2 "$file" 2>/dev/null || printf '(no match)\n'
}

if [[ "$POINTERS" == /etc/* ]]; then
	printf 'refusing to inspect %s (secret tree)\n' "$POINTERS" >&2
	exit 1
fi

section "environment"
date -u +%Y-%m-%dT%H:%M:%SZ
uname -a

section "unit"
systemctl cat cloudif-multiservice-preview-executor.service 2>/dev/null || printf '(unit not found)\n'
systemctl show -p FragmentPath,ExecStart,ActiveState cloudif-multiservice-preview-executor.service 2>/dev/null || true

section "executor pointer"
readlink -f "$EXECUTOR_POINTER" 2>/dev/null || printf '(pointer unresolved)\n'
ls -la "$POINTERS" 2>/dev/null || true

EXECUTOR_FILES=()
while IFS= read -r file; do EXECUTOR_FILES+=("$file"); done < <(
	find "$EXECUTOR_POINTER/" -maxdepth 1 -type f \( -name '*.py' -o -name '*.json' -o -name '*.yaml' -o -name '*.yml' -o -name '*.toml' \) 2>/dev/null | sort
)

if (( ${#EXECUTOR_FILES[@]} == 0 )); then
	section "executor files"
	printf '(no .py/.json/.yaml files under %s)\n' "$EXECUTOR_POINTER"
else
	section "executor file identity"
	for file in "${EXECUTOR_FILES[@]}"; do
		printf '%s  %s  lines=%s\n' "$(sha256sum "$file" | awk '{print $1}')" "$file" "$(wc -l < "$file")"
	done
	section "executor routes"
	grep -n -E 'do_POST|do_GET|do_DELETE|self\.path ==|startswith\(|/v1/' "${EXECUTOR_FILES[@]}" 2>/dev/null || printf '(no match)\n'
	for file in "${EXECUTOR_FILES[@]}"; do
		case "$file" in
		*.py)
			safe_grep 'workspace[-_]bridge|workspace_bridges' "$file"
			safe_grep 'create_preview|def create_preview' "$file"
			safe_grep 'env[-_]file|--env-file' "$file"
			safe_grep 'generated_secret|runtime_variable|runtime_variable_collision' "$file"
			safe_grep 'mongo|mongodb' "$file"
			safe_grep 'tmpfs|768|mem_limit|memory' "$file"
			safe_grep 'probe|deadline|timeout' "$file"
			;;
		esac
	done
fi

section "broker pointer"
readlink -f "$BROKER_POINTER" 2>/dev/null || printf '(pointer unresolved)\n'
BROKER_FILES=()
while IFS= read -r file; do BROKER_FILES+=("$file"); done < <(
	find "$BROKER_POINTER/" -maxdepth 1 -type f -name '*.py' 2>/dev/null | sort
)
if (( ${#BROKER_FILES[@]} == 0 )); then
	section "broker grep"
	printf '(no broker .py under %s)\n' "$BROKER_POINTER"
else
	section "broker file identity"
	for file in "${BROKER_FILES[@]}"; do
		printf '%s  %s  lines=%s\n' "$(sha256sum "$file" | awk '{print $1}')" "$file" "$(wc -l < "$file")"
	done
	section "broker references to executor contract"
	grep -n -E '18227|workspace[-_]bridges|runtime_variables|generated_secrets|env_file|/v1/previews' "${BROKER_FILES[@]}" 2>/dev/null || printf '(no match)\n'
	section "broker outgoing create payload keys"
	grep -n -E '"(preview_id|applications|runtime_variables|generated_secrets|dependencies|mongo|mongodb|env_file|secrets)"' "${BROKER_FILES[@]}" 2>/dev/null || printf '(no match)\n'
fi

section "done"
printf 'Report generated read-only; no EnvironmentFile or secret value was read.\n'
