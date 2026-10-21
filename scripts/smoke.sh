#!/usr/bin/env bash
# Smoke test for the docker-compose stack.
#
# Proves the limit is shared across instances: one client key, requests
# alternating between app1 and app2. With a per-instance (in-memory) limiter
# each instance would allow its own 5, so ~10 would get through. With the
# shared Redis state, exactly 5 should.
#
# Usage: ./scripts/smoke.sh            (stack must be up: docker compose up -d --build)
#        APP1=... APP2=... ./scripts/smoke.sh
set -euo pipefail

APP1="${APP1:-http://localhost:8081}"
APP2="${APP2:-http://localhost:8082}"
# sliding_window by default: a fresh key gets exactly 5 per 10s window, with
# no refill drift if the curls are slow (token_bucket refills 0.5/s).
ALGO="${ALGO:-sliding_window}"
REQUESTS="${REQUESTS:-10}"
# Fresh key every run so old Redis state doesn't affect the result.
KEY="smoke-$(date +%s)-$RANDOM"

for url in "$APP1" "$APP2"; do
  if ! curl -fsS "$url/healthz" >/dev/null; then
    echo "FAIL: $url/healthz not reachable. Is the stack up? (docker compose up -d --build)" >&2
    exit 1
  fi
done

echo "client_key=$KEY algorithm=$ALGO (default limit: 5 per 10s)"
allowed=0
for i in $(seq 1 "$REQUESTS"); do
  if (( i % 2 == 1 )); then url="$APP1"; name=app1; else url="$APP2"; name=app2; fi
  code=$(curl -s -o /dev/null -w '%{http_code}' -X POST "$url/check" \
    -d "{\"client_key\":\"$KEY\",\"algorithm\":\"$ALGO\"}")
  printf '  #%-2d %s -> %s\n' "$i" "$name" "$code"
  [[ "$code" == "200" ]] && allowed=$((allowed + 1))
done

echo "allowed: $allowed / $REQUESTS"
if (( allowed == 5 )); then
  echo "PASS: limit enforced once across both instances"
else
  echo "FAIL: expected exactly 5 allowed" >&2
  exit 1
fi
