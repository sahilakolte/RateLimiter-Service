#!/usr/bin/env bash
# Runs the full load test and records everything in one folder:
#
#   loadtest/results/<YYYY-MM-DD_HHMM>/
#     SUMMARY.md                 <- the one file to read / quote / commit
#     environment.md             machine + software versions
#     correctness.md             over-allow check, per key and instance
#     throughput.md              req/s + client-side latency (k6)
#     prometheus.md              server-side numbers for the same window
#     *-summary.json             raw k6 output, for later digging
#     screenshots/               put your Grafana screenshots here
#
# Usage (from the repo root):   ./loadtest/run.sh
# Options (env vars):           VUS=100 STEADY=60 ./loadtest/run.sh
#                               SKIP_CORRECTNESS=1 / SKIP_THROUGHPUT=1
#
# What it does to your stack: restarts app1/app2 with the load-test limits
# (loadtest/clients.loadtest.json) and LOG_LEVEL=warn, FLUSHES REDIS (all
# rate-limit state is lost -- fine locally, never point this at anything
# real), runs both tests, then puts app1/app2 back on the normal config.
set -uo pipefail

cd "$(dirname "$0")/.."

VUS="${VUS:-100}"
STEADY="${STEADY:-60}"
WARMUP_SECONDS=30

# Use plain docker if this user can, otherwise sudo.
if [[ -z "${DOCKER:-}" ]]; then
  if docker info >/dev/null 2>&1; then DOCKER="docker"; else DOCKER="sudo docker"; fi
fi
LT_COMPOSE="$DOCKER compose --env-file loadtest/.env.loadtest"
COMPOSE="$DOCKER compose"

RUN_ID="$(date +%Y-%m-%d_%H%M)"
OUT="loadtest/results/$RUN_ID"
mkdir -p "$OUT/screenshots"

say() { printf '\n\033[1m==> %s\033[0m\n' "$*"; }

restore() {
  say "Restoring app1/app2 to the normal config (clients.example.json, LOG_LEVEL=info)"
  $COMPOSE up -d app1 app2 >/dev/null 2>&1 || echo "  (restore failed; run: docker compose up -d app1 app2)"
}
trap restore EXIT

# ---------------------------------------------------------------- stack ---
say "Starting the stack with load-test limits"
$LT_COMPOSE up -d --build redis app1 app2 prometheus grafana || exit 1

printf 'Waiting for app1/app2 to be healthy'
for _ in $(seq 1 60); do
  if curl -fsS localhost:8081/healthz >/dev/null 2>&1 && curl -fsS localhost:8082/healthz >/dev/null 2>&1; then
    ok=1; break
  fi
  printf '.'; sleep 1
done
echo
[[ "${ok:-}" == 1 ]] || { echo "app1/app2 never became healthy; check: $COMPOSE logs app1"; exit 1; }

# The load-test config gives unknown keys a ~1e9 limit. With the normal
# config the 6th request would be a 429 -- so this proves the right file
# is mounted before we spend two minutes measuring the wrong thing.
probe="config-probe-$RANDOM"
for i in 1 2 3 4 5 6; do
  code=$(curl -s -o /dev/null -w '%{http_code}' -X POST localhost:8081/check \
    -d "{\"client_key\":\"$probe\",\"algorithm\":\"token_bucket\"}")
done
if [[ "$code" != "200" ]]; then
  echo "Load-test limits are NOT active (6th probe request got $code)."
  echo "Check that loadtest/clients.loadtest.json exists and re-run."
  exit 1
fi
echo "Load-test limits active."

# ---------------------------------------------------------- environment ---
say "Recording environment -> $OUT/environment.md"
{
  echo "# Test environment"
  echo
  echo "- **Run:** $RUN_ID"
  echo "- **Host OS:** $(uname -sr)"
  cpu="$(lscpu 2>/dev/null | sed -n 's/^Model name:[[:space:]]*//p' | head -1)"
  [[ -z "$cpu" ]] && cpu="$(sysctl -n machdep.cpu.brand_string 2>/dev/null || echo unknown)"
  echo "- **CPU:** $cpu ($(nproc 2>/dev/null || sysctl -n hw.ncpu) logical cores)"
  mem="$(free -h 2>/dev/null | awk '/^Mem:/{print $2}')"
  echo "- **Memory:** ${mem:-unknown}"
  echo "- **Docker:** $($DOCKER version --format '{{.Server.Version}}' 2>/dev/null)"
  echo "- **k6:** $($LT_COMPOSE --profile loadtest run --rm --no-deps k6 version 2>/dev/null | head -1)"
  echo "- **Topology:** k6, app1, app2, Redis, Prometheus and Grafana all as containers on this one machine (they share its CPU)"
  echo "- **App config:** loadtest/clients.loadtest.json, FAIL_MODE=open, LOG_LEVEL=warn"
  echo "- **Git commit:** $(git rev-parse --short HEAD 2>/dev/null || echo 'n/a')"
} > "$OUT/environment.md"
cat "$OUT/environment.md"

run_k6() { # $1 = script
  $LT_COMPOSE --profile loadtest run --rm --no-deps --user "$(id -u):$(id -g)" \
    -e RESULTS_DIR="/loadtest/results/$RUN_ID" -e VUS="$VUS" -e STEADY="$STEADY" \
    k6 run --quiet "/loadtest/$1"
}

status_correctness="skipped"
status_throughput="skipped"

# ---------------------------------------------------------- correctness ---
if [[ -z "${SKIP_CORRECTNESS:-}" ]]; then
  say "Flushing Redis (the hot keys must start full)"
  $COMPOSE exec -T redis redis-cli FLUSHALL

  say "Test 1/2: correctness under load (200 VUs, 20,000 requests, both instances)"
  if VUS=200 run_k6 correctness.js; then status_correctness="PASS"; else status_correctness="FAIL"; fi
  # (VUS=200 is fixed for this test; the env above only matters for throughput)
fi

# ----------------------------------------------------------- throughput ---
if [[ -z "${SKIP_THROUGHPUT:-}" ]]; then
  say "Test 2/2: throughput ($VUS VUs, ${WARMUP_SECONDS}s warm-up + ${STEADY}s steady)"
  cat <<EOF
  >>> Screenshot time: open http://localhost:3000 now (last 5 minutes view).
  >>> About 45s from now the steady phase is in full swing -- take a
  >>> screenshot of the whole dashboard and save it as
  >>>   $OUT/screenshots/grafana.png
EOF
  sleep 3
  if run_k6 throughput.js; then status_throughput="PASS"; else status_throughput="FAIL"; fi
  T_END=$(date +%s)

  # ------------------------------------------------- server-side numbers ---
  say "Querying Prometheus for the server-side view of the same steady window"
  # The steady phase ended roughly when k6 exited. Leave a few seconds of
  # margin at both ends so the window is entirely steady-state traffic.
  W=$((STEADY - 10)); AT=$((T_END - 3))
  python3 - "$AT" "$W" > "$OUT/prometheus.md" <<'PY' || echo "(python3 not found or Prometheus unreachable; skipped)" > "$OUT/prometheus.md"
import json, sys, urllib.parse, urllib.request
at, w = sys.argv[1], sys.argv[2]
def q(expr):
    url = "http://localhost:9090/api/v1/query?" + urllib.parse.urlencode({"query": expr, "time": at})
    with urllib.request.urlopen(url, timeout=5) as r:
        return json.load(r)["data"]["result"]
def one(expr, scale=1.0, digits=2):
    res = q(expr)
    return "0" if not res else f"{float(res[0]['value'][1]) * scale:.{digits}f}"
r = f"[{w}s]"
print("# Server side (Prometheus), steady window\n")
print(f"Measured inside the app (`evaluate()`: Lua decision + Remaining/ResetAt reads), over the last {w}s of the steady phase.\n")
print("| Metric | Value |")
print("|---|---|")
print(f"| Decisions/sec, all instances | {one(f'sum(rate(ratelimiter_check_requests_total{r}))', digits=0)} |")
for s in q(f"sum by (instance) (rate(ratelimiter_check_requests_total{r}))"):
    print(f"| Decisions/sec, {s['metric'].get('instance','?')} | {float(s['value'][1]):.0f} |")
for p in ("0.5", "0.95", "0.99"):
    print(f"| Decision latency p{int(float(p)*100)} | {one(f'histogram_quantile({p}, sum by (le) (rate(ratelimiter_check_duration_seconds_bucket{r})))', 1000, 3)} ms |")
for s in q(f"histogram_quantile(0.99, sum by (le, algorithm) (rate(ratelimiter_check_duration_seconds_bucket{r})))"):
    print(f"| Decision latency p99, {s['metric'].get('algorithm','?')} | {float(s['value'][1])*1000:.3f} ms |")
print(f"| Redis errors (fail-mode decisions) | {one(f'sum(increase(ratelimiter_backend_errors_total{r}))', digits=0)} |")
print("\nHistogram quantiles are interpolated within buckets (0.25, 0.5, 1, 2, 5 ms ...), so treat them as approximate.")
PY
  cat "$OUT/prometheus.md"
fi

# --------------------------------------------------------------- summary ---
say "Writing $OUT/SUMMARY.md"
{
  echo "# Load test run $RUN_ID"
  echo
  echo "- Correctness: **$status_correctness**"
  echo "- Throughput: **$status_throughput**"
  echo
  for f in environment correctness throughput prometheus; do
    if [[ -f "$OUT/$f.md" ]]; then sed 's/^# /## /' "$OUT/$f.md"; echo; fi
  done
  echo "## Screenshots"
  echo
  echo "![Grafana during the throughput test](screenshots/grafana.png)"
} > "$OUT/SUMMARY.md"

say "Done"
echo "  Correctness: $status_correctness   Throughput: $status_throughput"
echo "  Results:     $OUT/SUMMARY.md"
echo "  Next:        add the screenshot, then copy the numbers into README.md 'Load test results'"
