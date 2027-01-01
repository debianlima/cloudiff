#!/usr/bin/env bash
# shadow-harness.sh — esboço do harness de shadow/rollback das 5 ondas do
# komodo-agent (ver SHADOW-ROLLBACK.md e deploy/shadow-waves.json).
#
# NÃO executa nada em produção:
#   - os endpoints default são loopback (sidecar legado 127.0.0.1:18097 e
#     shadow Go 127.0.0.1:18099);
#   - rollback-rehearsal é dry-run por padrão e recusa host de produção.
#
# Subcomandos:
#   routes <1-5>                 confere /agent/routes contra o manifesto
#   shadow <1-5>                 replay das fixtures contra legado e Go shadow
#   rollback-plan <1-5>          imprime o plano de rollback da onda
#   rollback-rehearsal <1-5>     imprime passos do ensaio (dry-run)
set -euo pipefail

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
# Git Bash/MSYS: convert to a mixed Windows path so native python3/jq can open
# the manifest. On Linux cygpath is absent and the POSIX path is kept.
if command -v cygpath >/dev/null 2>&1; then
  SCRIPT_DIR="$(cygpath -m "$SCRIPT_DIR")"
fi
MANIFEST="${SCRIPT_DIR}/shadow-waves.json"

# Loopback only. O endpoint de produção (10.62.91.2:18098) é proibido aqui.
LEGACY_URL="${LEGACY_URL:-http://127.0.0.1:18097}"
SHADOW_URL="${SHADOW_URL:-http://127.0.0.1:18099}"
EVIDENCE_ROOT="${EVIDENCE_ROOT:-${SCRIPT_DIR}/../shadow-evidence}"

usage() {
  cat <<'EOF'
Uso: shadow-harness.sh <comando> <1-5>

  routes <1-5>               confronta /agent/routes com deploy/shadow-waves.json
  shadow <1-5>               compara respostas legado x Go shadow (jq -S + diff)
  rollback-plan <1-5>        imprime o plano de rollback da onda
  rollback-rehearsal <1-5> [--lab-execute]
                             ensaio de rollback (dry-run por padrão)

Variáveis:
  LEGACY_URL                default http://127.0.0.1:18097 (sidecar legado)
  SHADOW_URL                default http://127.0.0.1:18099 (Go shadow)
  KOMODO_PUBLICATION_TOKEN  token publication-class (obrigatório no shadow)
  KOMODO_AGENT_TOKEN        token agent-class (para /agent/routes)
  SHADOW_PROJECT            default demo
  SHADOW_PUBLIC_NUMBER      default 1
  SHADOW_PUBLICATION_NUMBER default 1
  SHADOW_STACK_ID           opcional (runtime-info com stack_id)
  SHADOW_KIND               default node (node|php)
  SHADOW_STAGE_CODE         default W1
  SHADOW_ENVIRONMENT        default preview
  SHADOW_ENV_REVISION       default 0

Ondas 2-5 exigem fixtures em deploy/shadow-fixtures/wave<N>.tsv no formato
  label<TAB>path<TAB>payload-json
EOF
}

die() { printf 'erro: %s\n' "$*" >&2; exit 1; }
log() { printf '[%s] %s\n' "$(date -u +%H:%M:%SZ)" "$*" >&2; }
need_cmd() { command -v "$1" >/dev/null 2>&1 || die "comando obrigatório ausente: $1"; }

# wave_payload_cases <wave> — TSV label<TAB>path<TAB>payload.
wave_payload_cases() {
  local wave="$1"
  case "$wave" in
    1)
      need_cmd jq
      local project="${SHADOW_PROJECT:-demo}"
      local public_number="${SHADOW_PUBLIC_NUMBER:-1}"
      local publication_number="${SHADOW_PUBLICATION_NUMBER:-1}"
      local stack_id="${SHADOW_STACK_ID:-}"
      local kind="${SHADOW_KIND:-node}"
      local stage="${SHADOW_STAGE_CODE:-W1}"
      local environment="${SHADOW_ENVIRONMENT:-preview}"
      local env_revision="${SHADOW_ENV_REVISION:-0}"
      local ri base preview release
      if [[ -n "$stack_id" ]]; then
        ri=$(jq -nc --arg p "$project" --arg k "$kind" --arg s "$stack_id" \
          --arg sc "$stage" --arg env "$environment" --argjson n "$public_number" \
          '{project:$p,kind:$k,stack_id:$s,environment:$env,stage_code:$sc,public_number:$n}')
      else
        ri=$(jq -nc --arg p "$project" --arg k "$kind" \
          --arg sc "$stage" --arg env "$environment" --argjson n "$public_number" \
          '{project:$p,kind:$k,environment:$env,stage_code:$sc,public_number:$n}')
      fi
      base=$(jq -nc --arg p "$project" --argjson n "$public_number" '{project:$p,public_number:$n}')
      preview=$(jq -nc --arg p "$project" --argjson n "$public_number" --argjson r "$env_revision" \
        '{project:$p,public_number:$n,environment_revision:$r}')
      release=$(jq -nc --arg p "$project" --argjson n "$public_number" --argjson pub "$publication_number" \
        '{project:$p,public_number:$n,publication_number:$pub}')
      printf '%s\t%s\t%s\n' "runtime-info" "/komodo/project/runtime-info" "$ri"
      printf '%s\t%s\t%s\n' "base-status" "/komodo/project/base/status" "$base"
      printf '%s\t%s\t%s\n' "preview-status" "/komodo/project/preview/status" "$preview"
      printf '%s\t%s\t%s\n' "release-status" "/komodo/publication/release/status" "$release"
      ;;
    2|3|4|5)
      local fixtures="${SCRIPT_DIR}/shadow-fixtures/wave${wave}.tsv"
      [[ -f "$fixtures" ]] || die "onda ${wave}: fixtures ausentes em ${fixtures} (ver SHADOW-ROLLBACK.md)"
      cat "$fixtures"
      ;;
    *)
      die "onda inválida: ${wave} (use 1-5)"
      ;;
  esac
}

routes_check() {
  local wave="$1"
  need_cmd curl
  need_cmd python3
  local raw
  raw=$(mktemp)
  trap 'rm -f "$raw"' RETURN
  curl -fsS -H "X-CloudIF-Token: ${KOMODO_AGENT_TOKEN:-}" "${SHADOW_URL}/agent/routes" -o "$raw"
  python3 - "$MANIFEST" "$wave" "$raw" <<'PY'
import json, sys
manifest = json.load(open(sys.argv[1], encoding="utf-8"))
wave = int(sys.argv[2])
data = json.load(open(sys.argv[3], encoding="utf-8"))
routes = {r["name"]: r for r in data.get("routes", [])}
w = next((x for x in manifest["waves"] if x["id"] == wave), None)
if not w:
    sys.exit(f"onda {wave} ausente no manifesto")
missing = [r["name"] for r in w["routes"] if r["name"] not in routes]
if missing:
    sys.exit("rotas ausentes no /agent/routes: " + ", ".join(missing))
if wave == 1:
    bad = [r["name"] for r in w["routes"] if not routes[r["name"]].get("implemented")]
    if bad:
        sys.exit("rotas da onda 1 nao implementadas: " + ", ".join(bad))
print(f"onda {wave}: {len(w['routes'])} rotas presentes; "
      f"implemented_count={data.get('implemented_count')} "
      f"unimplemented_count={data.get('unimplemented_count')}")
PY
}

shadow_run() {
  local wave="$1"
  need_cmd curl
  need_cmd jq
  [[ -n "${KOMODO_PUBLICATION_TOKEN:-}" ]] || die "KOMODO_PUBLICATION_TOKEN não definido"
  local stamp dir failures=0
  stamp=$(date -u +%Y%m%dT%H%M%SZ)
  dir="${EVIDENCE_ROOT}/${stamp}-wave${wave}"
  mkdir -p "$dir"
  log "onda ${wave}: legado=${LEGACY_URL} shadow=${SHADOW_URL} evidência=${dir}"

  local label path payload
  while IFS=$'\t' read -r label path payload; do
    [[ -z "${label:-}" || "$label" == \#* || -z "${path:-}" ]] && continue
    local legacy_raw="${dir}/${label}.legacy.json"
    local shadow_raw="${dir}/${label}.shadow.json"
    local legacy_code shadow_code
    legacy_code=$(curl -sS -o "$legacy_raw" -w '%{http_code}' -X POST \
      -H 'Content-Type: application/json' \
      -H "X-CloudIF-Token: ${KOMODO_PUBLICATION_TOKEN}" \
      --data-binary "$payload" "${LEGACY_URL}${path}" || true)
    local -a shadow_headers=(-H 'Content-Type: application/json' -H "X-CloudIF-Token: ${KOMODO_PUBLICATION_TOKEN}")
    if [[ -n "${KOMODO_AGENT_TOKEN:-}" ]]; then
      shadow_headers+=(-H "X-CloudIF-Agent-Token: ${KOMODO_AGENT_TOKEN}")
    fi
    shadow_code=$(curl -sS -o "$shadow_raw" -w '%{http_code}' -X POST \
      "${shadow_headers[@]}" --data-binary "$payload" "${SHADOW_URL}${path}" || true)
    printf '%s\t%s\t%s\n' "$label" "$legacy_code" "$shadow_code" >> "${dir}/codes.tsv"
    if [[ "$legacy_code" != "$shadow_code" ]]; then
      log "DIFF HTTP ${label}: legado=${legacy_code} shadow=${shadow_code}"
      failures=$((failures + 1))
      continue
    fi
    if jq -S 'del(.generated_at)' "$legacy_raw" > "${dir}/${label}.legacy.norm.json" 2>/dev/null \
      && jq -S 'del(.generated_at)' "$shadow_raw" > "${dir}/${label}.shadow.norm.json" 2>/dev/null; then
      if ! diff -u "${dir}/${label}.legacy.norm.json" "${dir}/${label}.shadow.norm.json" \
        > "${dir}/${label}.diff"; then
        log "DIFF JSON ${label} -> ${dir}/${label}.diff"
        failures=$((failures + 1))
      fi
    else
      log "WARN ${label}: resposta não-JSON; diff bruto salvo"
      if ! diff -u "$legacy_raw" "$shadow_raw" > "${dir}/${label}.diff"; then
        failures=$((failures + 1))
      fi
    fi
  done < <(wave_payload_cases "$wave")

  log "onda ${wave}: falhas=${failures}; evidência em ${dir}"
  [[ "$failures" -eq 0 ]]
}

rollback_plan() {
  local wave="$1"
  need_cmd python3
  python3 - "$MANIFEST" "$wave" <<'PY'
import json, sys
manifest = json.load(open(sys.argv[1], encoding="utf-8"))
wave = int(sys.argv[2])
w = next((x for x in manifest["waves"] if x["id"] == wave), None)
if not w:
    sys.exit(f"onda {wave} ausente no manifesto")
rb = w["rollback"]
print(f"Onda {w['id']} — {w['name']} ({w['status']})")
print(f"Tipo de rollback: {rb['kind']} | alvo <= {rb['max_minutes']} min")
print(f"Estado a restaurar: {rb['state_to_restore']}")
for i, step in enumerate(rb["steps"], 1):
    print(f"{i}. {step}")
PY
}

rollback_rehearsal() {
  local wave="$1" execute="${2:-}"
  rollback_plan "$wave"
  cat <<'EOF'

Passos operacionais (SOMENTE host de laboratório; nunca contra 10.62.91.2):
  systemctl stop cloudif-komodo-agent.service
  cp /root/cloudif-komodo-agent.service.legacy-<stamp> /etc/systemd/system/cloudif-komodo-agent.service
  systemctl daemon-reload && systemctl start cloudif-komodo-agent.service
  curl -fsS http://127.0.0.1:18098/health >/dev/null
  # medir do stop até /health responder; alvo < 5 min (CUTOVER.md §4)
EOF
  if [[ "$execute" == "--lab-execute" ]]; then
    [[ "${SHADOW_LAB:-0}" == "1" ]] || die "rollback-rehearsal --lab-execute exige SHADOW_LAB=1"
    case "$(hostname)" in
      10.62.91.2|*prod*) die "host de produção recusado" ;;
    esac
    log "esqueleto: conecte aqui os comandos systemd revisados de SHADOW-ROLLBACK.md antes do ensaio"
  else
    log "dry-run: nenhum comando systemd executado (use --lab-execute em laboratório)"
  fi
}

main() {
  [[ $# -ge 1 ]] || { usage; exit 2; }
  local cmd="$1"
  shift || true
  case "$cmd" in
    -h|--help|help) usage ;;
    routes)
      [[ $# -eq 1 ]] || die "uso: routes <1-5>"
      routes_check "$1"
      ;;
    shadow)
      [[ $# -eq 1 ]] || die "uso: shadow <1-5>"
      shadow_run "$1"
      ;;
    rollback-plan)
      [[ $# -eq 1 ]] || die "uso: rollback-plan <1-5>"
      rollback_plan "$1"
      ;;
    rollback-rehearsal)
      [[ $# -ge 1 ]] || die "uso: rollback-rehearsal <1-5> [--lab-execute]"
      rollback_rehearsal "$@"
      ;;
    *)
      usage
      exit 2
      ;;
  esac
}

main "$@"
