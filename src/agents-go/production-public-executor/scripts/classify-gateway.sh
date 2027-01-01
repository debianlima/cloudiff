#!/usr/bin/env bash
# Read-only gateway keep-alive / DNS classification (BLOCKED-HOST.md section 3).
# Usage:
#   scripts/classify-gateway.sh [--port 18150] [--container NAME]
#   scripts/classify-gateway.sh --config-file FILE   # offline fixture mode
# Exit 0 = PER_REQUEST_ALIAS (safe), 1 = needs action/unknown, 2 = usage error.
set -euo pipefail

PORT=18150
CONTAINER=""
CONFIG_FILE=""

while [ "$#" -gt 0 ]; do
  case "$1" in
    --port) PORT="$2"; shift 2 ;;
    --container) CONTAINER="$2"; shift 2 ;;
    --config-file) CONFIG_FILE="$2"; shift 2 ;;
    -h|--help) sed -n '2,7p' "$0"; exit 0 ;;
    *) echo "unknown argument: $1" >&2; exit 2 ;;
  esac
done

if [ -n "$CONFIG_FILE" ]; then
  [ -r "$CONFIG_FILE" ] || { echo "config file not readable: $CONFIG_FILE" >&2; exit 2; }
  cfg="$(cat "$CONFIG_FILE")"
else
  if [ -z "$CONTAINER" ]; then
    CONTAINER="$(docker ps --filter "publish=$PORT" --format '{{.Names}}' | head -1)"
  fi
  [ -n "$CONTAINER" ] || { echo "UNKNOWN: no container publishing port $PORT; pass --container NAME" >&2; exit 1; }
  echo "gateway container: $CONTAINER"
  if ! cfg="$(docker exec "$CONTAINER" nginx -T 2>/dev/null)"; then
    echo "UNKNOWN: could not dump nginx config from $CONTAINER (not nginx or no exec). Inspect manually: docker inspect $CONTAINER; docker exec $CONTAINER <config test>" >&2
    exit 1
  fi
fi

# Focus on lines relevant to the production alias/upstream.
relevant="$(printf '%s\n' "$cfg" | grep -nE 'proxy_pass|proxy_http_version|keepalive|resolver|upstream|cloudif-production-active' || true)"
printf '%s\n' "$relevant" | sed 's/^/  /'

has_keepalive=0
has_alias=0
has_resolver=0
has_variable_proxy=0
has_proxy_http11=0
grep -qE '^[[:space:]]*keepalive[[:space:]]+[0-9]+' <<<"$cfg" && has_keepalive=1
grep -q 'cloudif-production-active' <<<"$cfg" && has_alias=1
grep -qE '^[[:space:]]*resolver[[:space:]]' <<<"$cfg" && has_resolver=1
grep -qE 'set[[:space:]]+\$[A-Za-z0-9_]+[[:space:]].*cloudif-production-active|proxy_pass[[:space:]]+http://\$' <<<"$cfg" && has_variable_proxy=1
grep -q 'proxy_http_version[[:space:]]*1.1' <<<"$cfg" && has_proxy_http11=1

if [ "$has_alias" = 1 ] && [ "$has_keepalive" = 1 ]; then
  echo "CLASS=POOLED_UPSTREAM (upstream keepalive + alias/upstream): alias switch may serve stale container until connections turn over"
  echo "ACTION=remove upstream keepalive or reload/drain the gateway immediately after the alias switch before accepting cutover"
  exit 1
fi
if [ "$has_alias" = 1 ] && [ "$has_resolver" = 0 ] && [ "$has_variable_proxy" = 0 ]; then
  echo "CLASS=DNS_CACHED_AT_STARTUP (static proxy_pass alias without resolver/variable): nginx may keep the old container IP"
  echo "ACTION=add resolver + variable proxy_pass, or reload the gateway after the alias switch"
  exit 1
fi
if [ "$has_alias" = 1 ] && { [ "$has_resolver" = 1 ] || [ "$has_variable_proxy" = 1 ]; }; then
  echo "CLASS=PER_REQUEST_ALIAS (resolver/variable proxy_pass, no upstream keepalive): alias re-resolved per request"
  exit 0
fi
echo "CLASS=UNKNOWN (could not find cloudif-production-active in nginx config); inspect the relevant lines above manually"
exit 1
