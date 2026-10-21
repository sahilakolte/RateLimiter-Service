// Correctness under load.
//
// Question: with many concurrent clients hitting BOTH app instances at
// once, does the limiter ever let through more than the limit?
//
// Setup: four "hot" client keys with known limits that don't refill during
// the test (see loadtest/clients.loadtest.json): token bucket with
// capacity 100 / 1000 and a near-zero refill rate, sliding window with
// limit 100 / 1000 and a 1h window. 200 VUs fire 20,000 requests between
// them (5,000 per key), each request going to a random instance. Redis
// must be empty at the start (run.sh flushes it), otherwise the keys are
// already used up.
//
// Pass = for every key, allowed (200) == limit exactly. More than the
// limit is an over-allow (the bug the Lua scripts exist to prevent); fewer
// means something else went wrong. Also requires zero fail-mode fallbacks
// (a fallback under fail-open would be a legitimate over-allow, so it must
// not be hiding in the numbers) and zero unexpected statuses.

import http from 'k6/http';
import exec from 'k6/execution';
import { Counter } from 'k6/metrics';
import { BASE_URLS, RESULTS_DIR, instanceName, pick, metricValues, thresholdsPassed } from './lib.js';

const KEYS = [
  { key: 'hot-tb-100', algorithm: 'token_bucket', limit: 100 },
  { key: 'hot-tb-1000', algorithm: 'token_bucket', limit: 1000 },
  { key: 'hot-sw-100', algorithm: 'sliding_window', limit: 100 },
  { key: 'hot-sw-1000', algorithm: 'sliding_window', limit: 1000 },
];

const VUS = Number(__ENV.VUS || 200);
const REQUESTS_PER_KEY = Number(__ENV.REQUESTS_PER_KEY || 5000);
const INSTANCES = BASE_URLS.map(instanceName);

const requests = new Counter('limiter_requests');
const allowed = new Counter('limiter_allowed');
const rejected = new Counter('limiter_rejected');
const fallback = new Counter('limiter_fallback');
const unexpected = new Counter('limiter_unexpected_status');

// Thresholds double as the pass/fail check AND as the way to get per-key /
// per-instance submetrics into handleSummary's data (k6 only reports
// tagged submetrics that a threshold mentions).
const thresholds = {
  limiter_fallback: ['count==0'],
  limiter_unexpected_status: ['count==0'],
};
for (const k of KEYS) {
  thresholds[`limiter_allowed{key:${k.key}}`] = [`count==${k.limit}`];
  thresholds[`limiter_requests{key:${k.key}}`] = ['count>=0'];
  for (const inst of INSTANCES) {
    thresholds[`limiter_allowed{key:${k.key},instance:${inst}}`] = ['count>=0'];
  }
}
for (const inst of INSTANCES) {
  thresholds[`http_reqs{instance:${inst}}`] = ['count>=0'];
}

export const options = {
  scenarios: {
    hammer: {
      executor: 'shared-iterations',
      vus: VUS,
      iterations: REQUESTS_PER_KEY * KEYS.length,
      maxDuration: '3m',
    },
  },
  thresholds,
  // 429 is an expected answer here, not a failed request.
  summaryTrendStats: ['avg', 'med', 'p(95)', 'p(99)', 'max'],
};

http.setResponseCallback(http.expectedStatuses(200, 429));

export default function () {
  // Round-robin over keys by the test-wide iteration number, so each key
  // gets exactly REQUESTS_PER_KEY requests; random instance so every key
  // is hit through both instances concurrently.
  const k = KEYS[exec.scenario.iterationInTest % KEYS.length];
  const url = pick(BASE_URLS);
  const inst = instanceName(url);
  const tags = { key: k.key, instance: inst };

  const res = http.post(`${url}/check`, JSON.stringify({ client_key: k.key, algorithm: k.algorithm }), {
    headers: { 'Content-Type': 'application/json' },
    tags: { instance: inst },
  });

  // Always add (0 or 1) so every metric exists even when nothing happens --
  // a threshold on a metric with no samples would be meaningless.
  requests.add(1, tags);
  allowed.add(res.status === 200 ? 1 : 0, tags);
  rejected.add(res.status === 429 ? 1 : 0, tags);
  fallback.add(res.headers['X-Ratelimit-Fallback'] ? 1 : 0, tags);
  unexpected.add(res.status !== 200 && res.status !== 429 ? 1 : 0, tags);
}

export function handleSummary(data) {
  const rows = KEYS.map((k) => {
    const got = metricValues(data, `limiter_allowed{key:${k.key}}`).count || 0;
    const perInstance = INSTANCES.map(
      (inst) => `${inst}: ${metricValues(data, `limiter_allowed{key:${k.key},instance:${inst}}`).count || 0}`,
    ).join(', ');
    const sent = metricValues(data, `limiter_requests{key:${k.key}}`).count || 0;
    return { ...k, got, sent, overAllowed: Math.max(0, got - k.limit), perInstance, ok: got === k.limit };
  });

  const totalReqs = metricValues(data, 'http_reqs').count || 0;
  const fallbacks = metricValues(data, 'limiter_fallback').count || 0;
  const unexpectedCount = metricValues(data, 'limiter_unexpected_status').count || 0;
  const overAllowedTotal = rows.reduce((s, r) => s + r.overAllowed, 0);
  const durationS = data.state.testRunDurationMs / 1000;
  const passed = thresholdsPassed(data);

  const lines = [];
  lines.push('# Correctness under load');
  lines.push('');
  lines.push(`- **Result:** ${passed ? 'PASS' : 'FAIL'}`);
  lines.push(`- **Requests:** ${totalReqs} from ${VUS} concurrent VUs in ${durationS.toFixed(1)}s, spread across ${INSTANCES.join(' + ')}`);
  lines.push(`- **Over-allowed requests (total):** ${overAllowedTotal}`);
  lines.push(`- **Fail-mode fallbacks:** ${fallbacks}  |  **Unexpected statuses:** ${unexpectedCount}`);
  lines.push('');
  lines.push('| Client key | Algorithm | Limit | Requests | Allowed (200) | Over-allowed | Allowed per instance | OK |');
  lines.push('|---|---|---|---|---|---|---|---|');
  for (const r of rows) {
    lines.push(`| ${r.key} | ${r.algorithm} | ${r.limit} | ${r.sent} | ${r.got} | ${r.overAllowed} | ${r.perInstance} | ${r.ok ? 'yes' : 'NO'} |`);
  }
  lines.push('');
  const md = lines.join('\n') + '\n';

  return {
    stdout: '\n' + md,
    [`${RESULTS_DIR}/correctness.md`]: md,
    [`${RESULTS_DIR}/correctness-summary.json`]: JSON.stringify(data, null, 2),
  };
}
