# Load testing

Two [k6](https://k6.io) tests, one script that runs them and records everything.

| Test | Question it answers | Pass condition |
|---|---|---|
| `correctness.js` | Under heavy concurrent load across **both** instances, does the limiter ever let through more than the limit? | Each hot key gets **exactly** its limit of 200s (0 over-allowed), 0 fail-mode fallbacks, 0 unexpected statuses |
| `throughput.js` | How many decisions per second does the 2-instance stack sustain, and at what latency? | < 1% errors and client-side p99 < 50 ms in the steady phase (a miss is recorded, not hidden) |

Everything runs in Docker, including k6 (the `k6` service in
`docker-compose.yml`, profile `loadtest`). k6 talks to `app1:8080` /
`app2:8080` inside the compose network, so the numbers don't include
Docker's host port-forwarding. Nothing to install besides Docker.

---

## Step by step

### 1. Prepare the machine (2 min)

The numbers you record depend on how busy the machine is, so:

- Plug in the laptop (battery mode throttles the CPU).
- Close heavy apps (browser tabs with video, IDE indexing, other containers).
- Keep **one** browser tab open on Grafana for the screenshot; nothing else.

### 2. Run the tests (about 3 minutes)

From the repo root:

```bash
./loadtest/run.sh
```

It uses `docker` directly if you can, otherwise `sudo docker` (it will ask
for your password once). What it does, in order:

1. Restarts app1/app2 with the **load-test limits**
   (`loadtest/clients.loadtest.json`: very high default limit, plus four
   "hot" keys with known limits) and `LOG_LEVEL=warn`, then checks that the
   right config is actually active.
2. Records the machine and software versions.
3. **Flushes Redis** so the hot keys start full.
4. Runs `correctness.js` (200 VUs, 20,000 requests, ~10 s).
5. Runs `throughput.js` (100 VUs: 30 s warm-up + 60 s steady).
6. Queries Prometheus for the server-side numbers over the same steady window.
7. Writes `SUMMARY.md` and puts app1/app2 back on the normal config.

### 3. Take the Grafana screenshot (during step 5)

When the script prints **"Screenshot time"**:

1. Open http://localhost:3000 (the "RateLimiter" dashboard opens by default).
2. Set the time range (top right) to **Last 5 minutes**.
3. Wait ~45 s until the "Decisions / sec" graph has a flat plateau.
4. Take a screenshot of the whole dashboard and save it as
   `loadtest/results/<run>/screenshots/grafana-throughput.png`
   (the script prints the exact folder).

Linux: `gnome-screenshot -w` or PrtSc; macOS: Cmd+Shift+4, then Space,
click the browser window. Optional second screenshot after the run: the
correctness spike (a burst of mostly-429s in "Allowed vs rejected").

### 4. Read the results

```
loadtest/results/2026-10-22_1930/
├── SUMMARY.md               <- everything below in one file
├── environment.md           CPU, cores, RAM, Docker/k6 versions
├── correctness.md           per-key table: limit vs allowed, per instance
├── throughput.md            req/s + client-side latency (avg/p50/p90/p95/p99/max)
├── prometheus.md            server-side req/s + decision latency for the same window
├── correctness-summary.json raw k6 data
├── throughput-summary.json  raw k6 data
└── screenshots/grafana-throughput.png   (you add this)
```

What to look at:

- **correctness.md:** "Over-allowed requests (total): 0" and every row `OK = yes`.
  The "Allowed per instance" column should show *both* instances
  allowing some requests for each key that add up to exactly the limit;
  that's the cross-instance proof.
- **throughput.md:** "Sustained throughput" (req/s) and the p50/p99 row
  for "all requests".
- **prometheus.md:** decision latency p50/p99 *inside* the app.

**Client vs server latency.** k6's numbers (throughput.md) are the full
round trip: k6 → HTTP → app → Redis → back, *plus* time spent queued on a
CPU that k6, both apps, Redis and Prometheus are all sharing. The
Prometheus numbers are just the decision inside the app. Expect the
server-side p99 to be several times lower. Both are honest; say which one
you're quoting.

### 5. Optional: find the best throughput setting (5 min)

100 VUs may not saturate your machine, or may overload it. Sweep it:

```bash
for v in 50 100 200; do VUS=$v SKIP_CORRECTNESS=1 ./loadtest/run.sh; sleep 10; done
```

Compare the three `throughput.md` files. Throughput grows with VUs until
the CPU is saturated; after that, extra VUs only add queueing latency. Pick
the run with the highest req/s whose p99 is still comfortable, and quote
that one (with its VU count).

### 6. Record the numbers in the project

1. Copy the numbers into the **"Load test results"** table in the main
   `README.md` (replace every `TBD`), and add the screenshot:
   ```markdown
   ![Grafana during the load test](loadtest/results/<run>/screenshots/grafana-throughput.png)
   ```
2. Fill in the resume bullet brackets (see "Turning it into resume
   bullets" below).
3. Commit the run you quoted (raw results are git-ignored by default, so
   this is a deliberate choice):
   ```bash
   git add -f loadtest/results/<run>/
   git add loadtest/ README.md docker-compose.yml
   git commit -m "k6 load tests, results for run <run>"
   ```

---

## Turning it into resume bullets

From the run you picked:

| Placeholder | Where it comes from |
|---|---|
| `[X] req/s` | throughput.md → Sustained throughput |
| `p99 [Y] ms` | throughput.md → "all requests" p99 (client-side, conservative), or prometheus.md p99 if you say "decision latency" |
| `0 over-allowed` | correctness.md → Over-allowed total |
| `[N] concurrent clients` | 200 (correctness) or your VU count (throughput) |

Example (numbers are placeholders):

> Load tested with k6 across two horizontally scaled instances sharing
> Redis: sustained **[X] req/s** at **p99 [Y] ms**, and **0 over-allowed
> requests** out of 20,000 concurrent requests from 200 clients against
> fixed limits.

Be ready to say: "on a single laptop, k6 and all services sharing [N]
cores", because an interviewer will ask what the number was measured on.

---

## Running pieces by hand

```bash
# Start the stack with load-test limits
docker compose --env-file loadtest/.env.loadtest up -d --build
mkdir -p loadtest/results/manual      # k6 won't create the output folder itself

# Correctness (flush first, or the hot keys are already used up)
docker compose exec -T redis redis-cli FLUSHALL
docker compose --env-file loadtest/.env.loadtest --profile loadtest run --rm --no-deps \
  --user "$(id -u):$(id -g)" k6 run /loadtest/correctness.js

# Throughput with different settings
docker compose --env-file loadtest/.env.loadtest --profile loadtest run --rm --no-deps \
  --user "$(id -u):$(id -g)" -e VUS=200 -e STEADY=120 k6 run /loadtest/throughput.js

# Back to normal
docker compose up -d app1 app2
```

Manual runs write to `loadtest/results/manual/`. With k6 installed on the
host instead: `BASE_URLS=http://localhost:8081,http://localhost:8082 k6 run loadtest/throughput.js`
(numbers then include Docker's port-forwarding).

## Troubleshooting

| Symptom | Fix |
|---|---|
| "Load-test limits are NOT active" | `loadtest/clients.loadtest.json` missing, or you ran from outside the repo root |
| Correctness FAIL, allowed = 0 for every key | Redis wasn't flushed (hot keys already used up); `run.sh` does this, manual runs need `FLUSHALL` |
| Correctness FAIL with fallbacks > 0 | Redis errors during the run; check `docker compose logs redis app1`. Fail-open allows those requests, so they'd look like over-allows |
| `permission denied` writing results | Results folder owned by root from an earlier `sudo` run: `sudo chown -R $USER loadtest/results` |
| Throughput test errors / p99 very high | Too many VUs for the machine; try `VUS=50` |
| `prometheus.md` says skipped | `python3` not installed; the k6 numbers are still complete |
