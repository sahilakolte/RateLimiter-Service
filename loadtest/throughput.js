// Throughput and latency.
//
// Question: how many /check decisions per second can the two-instance
// stack sustain, and at what latency?
//
// Shape: a 30s warm-up ramp to VUS virtual users, then a steady phase of
// STEADY seconds at VUS. Every VU sends back-to-back requests (no sleep), so
// the stack is driven as hard as these VUs can push it. Only the steady
// phase is used for the reported numbers -- the ramp would drag the
// average down.
//
// Traffic: 10,000 distinct client keys, half token bucket / half sliding
// window, random instance per request. Keys fall through to the
// loadtest config's very high default limit, so (almost) every request is
// a real, allowed Lua decision rather than a cheap rejection -- the
// expensive path is the one being measured.

import http from 'k6/http';
import { check } from 'k6';
import { Counter } from 'k6/metrics';
import { BASE_URLS, RESULTS_DIR, instanceName, pick, round, metricValues, thresholdsPassed } from './lib.js';

const VUS = Number(__ENV.VUS || 100);
const WARMUP = __ENV.WARMUP || '30s';
const STEADY_SECONDS = Number(__ENV.STEADY || 60);
const KEY_SPACE = Number(__ENV.KEYS || 10000);
const ALGORITHMS = ['token_bucket', 'sliding_window'];
const INSTANCES = BASE_URLS.map(instanceName);

const fallback = new Counter('limiter_fallback');

const thresholds = {
  // Targets for the steady phase. A miss marks the run FAIL but the
  // numbers are still recorded -- they're what you report either way.
  'http_req_failed{scenario:steady}': ['rate<0.01'],
  'http_req_duration{scenario:steady}': ['p(99)<50'],
  'checks{scenario:steady}': ['rate>0.99'],
  limiter_fallback: ['count==0'],
};
for (const inst of INSTANCES) {
  thresholds[`http_reqs{scenario:steady,instance:${inst}}`] = ['count>=0'];
  thresholds[`http_req_duration{scenario:steady,instance:${inst}}`] = ['p(99)>=0'];
}
for (const algo of ALGORITHMS) {
  thresholds[`http_req_duration{scenario:steady,algorithm:${algo}}`] = ['p(99)>=0'];
}
thresholds['http_reqs{scenario:steady}'] = ['count>=0'];

export const options = {
  scenarios: {
    warmup: {
      executor: 'ramping-vus',
      startVUs: 1,
      stages: [{ duration: WARMUP, target: VUS }],
      gracefulRampDown: '0s',
    },
    steady: {
      executor: 'constant-vus',
      vus: VUS,
      duration: `${STEADY_SECONDS}s`,
      startTime: WARMUP,
    },
  },
  thresholds,
  summaryTrendStats: ['avg', 'min', 'med', 'p(90)', 'p(95)', 'p(99)', 'max'],
};

http.setResponseCallback(http.expectedStatuses(200, 429));

export default function () {
  const url = pick(BASE_URLS);
  const algorithm = pick(ALGORITHMS);
  const key = `tp-${Math.floor(Math.random() * KEY_SPACE)}`;

  const res = http.post(`${url}/check`, JSON.stringify({ client_key: key, algorithm }), {
    headers: { 'Content-Type': 'application/json' },
    tags: { instance: instanceName(url), algorithm },
  });

  check(res, { 'status is 200': (r) => r.status === 200 });
  fallback.add(res.headers['X-Ratelimit-Fallback'] ? 1 : 0);
}

export function handleSummary(data) {
  const steadyReqs = metricValues(data, 'http_reqs{scenario:steady}').count || 0;
  const dur = metricValues(data, 'http_req_duration{scenario:steady}');
  const failed = metricValues(data, 'http_req_failed{scenario:steady}').rate || 0;
  const non200 = 1 - (metricValues(data, 'checks{scenario:steady}').rate || 0);
  const fallbacks = metricValues(data, 'limiter_fallback').count || 0;
  const rps = steadyReqs / STEADY_SECONDS;
  const passed = thresholdsPassed(data);

  const lines = [];
  lines.push('# Throughput and latency (client side, k6)');
  lines.push('');
  lines.push(`- **Result:** ${passed ? 'PASS' : 'FAIL (a threshold was missed -- see below)'}`);
  lines.push(`- **Load:** ${VUS} VUs, no think time, ${WARMUP} warm-up then ${STEADY_SECONDS}s steady; ${KEY_SPACE} client keys; ${INSTANCES.join(' + ')}`);
  lines.push(`- **Sustained throughput (steady phase):** ${round(rps, 0)} req/s (${steadyReqs} requests in ${STEADY_SECONDS}s)`);
  lines.push(`- **Errors:** ${round(failed * 100, 3)}% failed requests, ${round(non200 * 100, 3)}% non-200, ${fallbacks} fail-mode fallbacks`);
  lines.push('');
  lines.push('Round-trip latency as seen by k6 (HTTP + server + Redis), steady phase, in ms:');
  lines.push('');
  lines.push('| Slice | avg | p50 | p90 | p95 | p99 | max |');
  lines.push('|---|---|---|---|---|---|---|');
  const row = (label, v) =>
    `| ${label} | ${round(v.avg)} | ${round(v.med)} | ${round(v['p(90)'])} | ${round(v['p(95)'])} | ${round(v['p(99)'])} | ${round(v.max)} |`;
  lines.push(row('all requests', dur));
  for (const inst of INSTANCES) {
    lines.push(row(inst, metricValues(data, `http_req_duration{scenario:steady,instance:${inst}}`)));
  }
  for (const algo of ALGORITHMS) {
    lines.push(row(algo, metricValues(data, `http_req_duration{scenario:steady,algorithm:${algo}}`)));
  }
  lines.push('');
  lines.push('Requests per instance (steady phase): ' +
    INSTANCES.map((i) => `${i} ${metricValues(data, `http_reqs{scenario:steady,instance:${i}}`).count || 0}`).join(', '));
  lines.push('');
  const md = lines.join('\n') + '\n';

  return {
    stdout: '\n' + md,
    [`${RESULTS_DIR}/throughput.md`]: md,
    [`${RESULTS_DIR}/throughput-summary.json`]: JSON.stringify(data, null, 2),
  };
}
