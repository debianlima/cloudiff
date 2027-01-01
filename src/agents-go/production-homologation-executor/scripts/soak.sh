#!/bin/sh
# Soak harness for the production-homologation executor.
#
# Probes /health at a fixed rate, samples the service RSS from /proc and, at
# the end, prints request count, error count, p50/p95/p99/max latency, RSS
# profile and candidate-container leaks. It is read-only for the service and
# for Docker (no deploy is issued); run the deploy churn separately if the
# window allows it.
#
#   scripts/soak.sh --base-url http://10.62.91.2:18217 --duration 24h
#
# Options:
#   --base-url URL       service base URL (default http://10.62.91.2:18217)
#   --duration D         e.g. 24h, 4h, 30m, 90s (default 24h)
#   --rate N             requests per second, total (default 5)
#   --workers N          parallel curl loops (default 2)
#   --pid PID            service PID to sample (default: systemd MainPID of the unit)
#   --unit UNIT          systemd unit used to resolve MainPID
#   --expect-pid-cmdline TEXT
#                        abort unless /proc/PID/cmdline contains TEXT
#   --docker-filter F    docker ps filter for leak counting (default name=cloudif-prod-h-)
#   --out DIR            artifact directory (default ./soak-<timestamp>)
#   --p99-ms N           threshold (default 10)
#   --rss-mb N           threshold (default 60)
#   --allowed-new-containers N
#                        candidate containers the soak is allowed to create
#                        (default 0; only raise it when running deploy churn)
#   --min-achieved-pct N minimum percentage of the expected request count
#                        required to PASS (default 50)
#
# Exit code 0 when total >= minimum, errors=0, p99 < threshold, RSS < threshold
# and no unexpected container leak; 1 otherwise.
set -u
BASE=${BASE_URL:-http://10.62.91.2:18217}
DURATION=24h
RATE=5
WORKERS=2
PID=
EXPECT_PID_CMDLINE=
DOCKER_FILTER=${DOCKER_FILTER:-name=cloudif-prod-h-}
OUT=
P99_MAX=10
RSS_MAX=60
ALLOWED_NEW=0
MIN_ACHIEVED_PCT=50
UNIT=${UNIT:-cloudif-production-homologation-executor.service}

while [ $# -gt 0 ]; do
  case "$1" in
    --base-url) BASE=$2; shift 2 ;;
    --duration) DURATION=$2; shift 2 ;;
    --rate) RATE=$2; shift 2 ;;
    --workers) WORKERS=$2; shift 2 ;;
    --pid) PID=$2; shift 2 ;;
    --unit) UNIT=$2; shift 2 ;;
    --expect-pid-cmdline) EXPECT_PID_CMDLINE=$2; shift 2 ;;
    --docker-filter) DOCKER_FILTER=$2; shift 2 ;;
    --out) OUT=$2; shift 2 ;;
    --p99-ms) P99_MAX=$2; shift 2 ;;
    --rss-mb) RSS_MAX=$2; shift 2 ;;
    --allowed-new-containers) ALLOWED_NEW=$2; shift 2 ;;
    --min-achieved-pct) MIN_ACHIEVED_PCT=$2; shift 2 ;;
    -h|--help) sed -n '2,35p' "$0"; exit 0 ;;
    *) echo "unknown option $1" >&2; exit 2 ;;
  esac
done

for c in awk cut curl date grep mkdir rm sed sort tr wc; do
  command -v "$c" >/dev/null 2>&1 || { echo "missing required command: $c" >&2; exit 2; }
done

case "$DURATION" in
  *h) D_NUM=${DURATION%h}; D_MULT=3600 ;;
  *m) D_NUM=${DURATION%m}; D_MULT=60 ;;
  *s) D_NUM=${DURATION%s}; D_MULT=1 ;;
  *)  D_NUM=$DURATION; D_MULT=1 ;;
esac
case "$D_NUM" in ''|*[!0-9]*) echo "bad --duration: $DURATION" >&2; exit 2 ;; esac
case "$RATE" in ''|*[!0-9]*) echo "bad --rate: $RATE" >&2; exit 2 ;; esac
case "$WORKERS" in ''|*[!0-9]*) echo "bad --workers: $WORKERS" >&2; exit 2 ;; esac
case "$ALLOWED_NEW" in ''|*[!0-9]*) echo "bad --allowed-new-containers: $ALLOWED_NEW" >&2; exit 2 ;; esac
case "$MIN_ACHIEVED_PCT" in ''|*[!0-9]*) echo "bad --min-achieved-pct: $MIN_ACHIEVED_PCT" >&2; exit 2 ;; esac
[ "$MIN_ACHIEVED_PCT" -le 100 ] || { echo "--min-achieved-pct must be <= 100" >&2; exit 2; }
SECONDS_TOTAL=$((D_NUM * D_MULT))
[ "$SECONDS_TOTAL" -gt 0 ] || { echo "bad --duration: $DURATION" >&2; exit 2; }
[ "$RATE" -gt 0 ] || { echo "--rate must be >= 1" >&2; exit 2; }
[ "$WORKERS" -ge 1 ] || WORKERS=1
# Each worker sleeps WORKERS/RATE seconds, so the aggregate target is RATE/s
# even when RATE is not divisible by WORKERS (5 rps / 2 workers -> 0.4 s).
SLEEP_S=$(awk -v w="$WORKERS" -v r="$RATE" 'BEGIN{printf "%.4f", w/r}')

if [ -z "$PID" ]; then
  PID=$(systemctl show "$UNIT" -p MainPID --value 2>/dev/null || true)
fi
case "$PID" in ''|0|*[!0-9]*) PID="" ;; esac
if [ -z "$PID" ] && command -v pgrep >/dev/null 2>&1; then
  PID=$(pgrep -f 'production-homologation-executor(-go)? serve' 2>/dev/null | sed -n '1p' || true)
fi
[ -n "${PID:-}" ] || { echo "could not determine the service PID; pass --pid" >&2; exit 2; }
[ -r "/proc/$PID/status" ] || { echo "cannot read /proc/$PID/status (pid=$PID); pass --pid of the service process" >&2; exit 2; }
if [ -n "$EXPECT_PID_CMDLINE" ]; then
  CMDLINE=$(tr '\0' ' ' < "/proc/$PID/cmdline" 2>/dev/null || true)
  case "$CMDLINE" in
    *"$EXPECT_PID_CMDLINE"*) ;;
    *) echo "PID $PID cmdline does not contain '$EXPECT_PID_CMDLINE': $CMDLINE" >&2; exit 2 ;;
  esac
fi

OUT=${OUT:-soak-$(date +%Y%m%dT%H%M%S)}
mkdir -p "$OUT" || exit 2
SAMPLES=$OUT/requests.txt
RSSFILE=$OUT/rss.txt
STOP=$OUT/.stop
rm -f "$STOP"
: > "$SAMPLES"; : > "$RSSFILE"

DOCKER_OK=0
LEAKS_BASELINE=N/A
if command -v docker >/dev/null 2>&1 && docker ps -a --filter "$DOCKER_FILTER" --format '{{.Names}}' > "$OUT/containers-before.txt" 2>/dev/null; then
  DOCKER_OK=1
  LEAKS_BASELINE=$(wc -l < "$OUT/containers-before.txt" | tr -d ' ')
else
  : > "$OUT/containers-before.txt"
fi

SPID=
WPIDS=
CLEANED=0
cleanup() {
  if [ "$CLEANED" -eq 1 ]; then return; fi
  CLEANED=1
  : > "$STOP" 2>/dev/null || true
  [ -n "${SPID:-}" ] && kill "$SPID" 2>/dev/null || true
  for p in ${WPIDS:-}; do kill "$p" 2>/dev/null || true; done
  wait 2>/dev/null || true
}
trap 'cleanup' EXIT
trap 'exit 130' INT
trap 'exit 143' TERM

STARTED_ISO=$(date -Is)
DEADLINE=$(( $(date +%s) + SECONDS_TOTAL ))
echo "soak: base=$BASE duration=$DURATION rate=${RATE}/s workers=$WORKERS pid=$PID out=$OUT"
echo "started $STARTED_ISO"

sampler() {
  while [ ! -f "$STOP" ] && [ "$(date +%s)" -lt "$DEADLINE" ]; do
    ts=$(date +%s)
    rss=$(awk '/VmRSS/ {print $2}' "/proc/$PID/status" 2>/dev/null)
    [ -n "${rss:-}" ] && echo "$ts $rss" >> "$RSSFILE"
    sleep 10
  done
}
worker() {
  while [ ! -f "$STOP" ] && [ "$(date +%s)" -lt "$DEADLINE" ]; do
    curl -sS -m 5 -o /dev/null -w '%{http_code} %{time_total}\n' "$BASE/health" 2>/dev/null >> "$SAMPLES" \
      || echo "000 5.0" >> "$SAMPLES"
    sleep "$SLEEP_S"
  done
}

sampler & SPID=$!
i=0
while [ $i -lt "$WORKERS" ]; do
  worker & WPIDS="$WPIDS $!"
  i=$((i+1))
done
LAST_REPORT=$(( $(date +%s) + 900 ))
while :; do
  now=$(date +%s)
  [ "$now" -ge "$DEADLINE" ] && break
  remain=$((DEADLINE - now))
  if [ "$remain" -gt 30 ]; then sleep 30; else sleep "$remain"; fi
  now=$(date +%s)
  if [ "$now" -ge "$LAST_REPORT" ]; then
    echo "progress $(date -Is): $(wc -l < "$SAMPLES" | tr -d ' ') requests, $(awk '$1 != 200' "$SAMPLES" | wc -l | tr -d ' ') non-200"
    LAST_REPORT=$((now + 900))
  fi
done
: > "$STOP"
[ -n "${SPID:-}" ] && kill "$SPID" 2>/dev/null || true
for p in ${WPIDS:-}; do kill "$p" 2>/dev/null || true; done
wait 2>/dev/null || true
CLEANED=1

FINISHED_ISO=$(date -Is)
echo "finished $FINISHED_ISO"

TOTAL=$(wc -l < "$SAMPLES" | tr -d ' ')
ERRORS=$(awk '$1 != 200' "$SAMPLES" | wc -l | tr -d ' ')
LC_ALL=C sort -n -k2 "$SAMPLES" | awk '{printf "%.3f\n", $2*1000}' > "$OUT/latency-ms.txt"
PCT() { awk -v p="$1" 'BEGIN{n=0} {a[n++]=$1+0} END{if(n==0){printf "0.00"; exit} idx=int((n-1)*p); printf "%.2f", a[idx]}'; }
P50=$(PCT 0.50 < "$OUT/latency-ms.txt")
P95=$(PCT 0.95 < "$OUT/latency-ms.txt")
P99=$(PCT 0.99 < "$OUT/latency-ms.txt")
MAX=$(awk 'BEGIN{m=0} {if($1+0>m)m=$1+0} END{printf "%.2f", m}' "$OUT/latency-ms.txt")
RSS_COUNT=$(wc -l < "$RSSFILE" | tr -d ' ')
RSSTAT=$(awk '{v[n++]=$2} END{if(n==0){print "0 0 0"; exit} min=v[0]; max=v[0]; for(i=1;i<n;i++){if(v[i]<min)min=v[i]; if(v[i]>max)max=v[i]} printf "%.1f %.1f %.1f", min/1024, max/1024, v[n-1]/1024}' "$RSSFILE")
RSS_MIN=$(printf '%s' "$RSSTAT" | cut -d' ' -f1)
RSS_MAX_SEEN=$(printf '%s' "$RSSTAT" | cut -d' ' -f2)
RSS_LAST=$(printf '%s' "$RSSTAT" | cut -d' ' -f3)
if [ "$DOCKER_OK" -eq 1 ]; then
  docker ps -a --filter "$DOCKER_FILTER" --format '{{.Names}}' > "$OUT/containers-after.txt" 2>/dev/null || : > "$OUT/containers-after.txt"
  LEAKS=$(wc -l < "$OUT/containers-after.txt" | tr -d ' ')
  LEAKS_NEW=$((LEAKS - LEAKS_BASELINE))
  [ "$LEAKS_NEW" -lt 0 ] && LEAKS_NEW=0
else
  LEAKS="n/a"; LEAKS_NEW="n/a"
fi
EXPECTED=$((SECONDS_TOTAL * RATE))
MIN_TOTAL=$((EXPECTED * MIN_ACHIEVED_PCT / 100))

cat > "$OUT/summary.md" <<EOF
# Soak — $BASE

- window: $STARTED_ISO -> $FINISHED_ISO (${DURATION})
- requests: $TOTAL (target ${RATE}/s, $WORKERS workers; expected ~$EXPECTED, minimum $MIN_TOTAL)
- non-200: $ERRORS
- latency /health: p50 ${P50} ms · p95 ${P95} ms · p99 ${P99} ms · max ${MAX} ms
- RSS (pid $PID, $RSS_COUNT samples): min ${RSS_MIN} MiB · max ${RSS_MAX_SEEN} MiB · last ${RSS_LAST} MiB
- candidate containers: before $LEAKS_BASELINE · after $LEAKS · new ${LEAKS_NEW} (allowed ${ALLOWED_NEW})
- thresholds: p99 < ${P99_MAX} ms · RSS < ${RSS_MAX} MiB · non-200 = 0
EOF
cat "$OUT/summary.md"

STATUS=0
if [ "$TOTAL" -eq 0 ]; then
  echo "FAIL no requests were recorded"; STATUS=1
elif [ "$TOTAL" -lt "$MIN_TOTAL" ]; then
  echo "FAIL only $TOTAL requests recorded, below the $MIN_ACHIEVED_PCT% floor ($MIN_TOTAL of $EXPECTED)"; STATUS=1
fi
awk -v v="$P99" -v m="$P99_MAX" 'BEGIN{exit !(v>m)}' && { echo "FAIL p99 ${P99} ms > ${P99_MAX} ms"; STATUS=1; }
if [ "$RSS_COUNT" -eq 0 ]; then
  echo "FAIL no RSS samples collected for pid $PID"; STATUS=1
else
  awk -v v="$RSS_MAX_SEEN" -v m="$RSS_MAX" 'BEGIN{exit !(v>m)}' && { echo "FAIL RSS ${RSS_MAX_SEEN} MiB > ${RSS_MAX} MiB"; STATUS=1; }
fi
[ "$ERRORS" -eq 0 ] || { echo "FAIL non-200 responses: $ERRORS"; STATUS=1; }
if [ "$DOCKER_OK" -eq 1 ]; then
  [ "$LEAKS_NEW" -le "$ALLOWED_NEW" ] || { echo "FAIL candidate container leak: $LEAKS_NEW new > $ALLOWED_NEW allowed"; STATUS=1; }
else
  echo "NOTE docker CLI/daemon unavailable: candidate-container leak not verified"
fi
if [ "$STATUS" -eq 0 ]; then
  if [ "$DOCKER_OK" -eq 1 ]; then echo "soak: PASS"; else echo "soak: PASS (container leak not verified)"; fi
fi
exit "$STATUS"
