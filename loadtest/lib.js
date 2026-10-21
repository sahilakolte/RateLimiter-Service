// Shared helpers for the k6 load tests.

// BASE_URLS: comma-separated app instances. The default targets the
// docker-compose service names, for running k6 inside the compose network
// (`docker compose run k6 ...`). Running k6 on the host instead:
//   BASE_URLS=http://localhost:8081,http://localhost:8082 k6 run ...
export const BASE_URLS = (__ENV.BASE_URLS || 'http://app1:8080,http://app2:8080')
  .split(',')
  .map((u) => u.trim().replace(/\/$/, ''))
  .filter(Boolean);

// RESULTS_DIR: where handleSummary writes its files. run.sh sets a
// per-run folder; the default is fine for a one-off manual run.
export const RESULTS_DIR = (__ENV.RESULTS_DIR || 'results/manual').replace(/\/$/, '');

// instanceName turns "http://app1:8080" into "app1" for tags and reports.
// For localhost targets (k6 on the host) the port is what tells instances
// apart: "http://localhost:8081" -> "localhost-8081".
export function instanceName(url) {
  const hostPort = url.replace(/^https?:\/\//, '').split('/')[0];
  const [host, port] = hostPort.split(':');
  if ((host === 'localhost' || host === '127.0.0.1') && port) return `${host}-${port}`;
  return host;
}

export function pick(arr) {
  return arr[Math.floor(Math.random() * arr.length)];
}

export function round(n, digits = 2) {
  if (n === undefined || n === null || Number.isNaN(n)) return 'n/a';
  const f = Math.pow(10, digits);
  return Math.round(n * f) / f;
}

// metricValues returns data.metrics[name].values, or {} if k6 didn't record
// that metric (or submetric) at all.
export function metricValues(data, name) {
  return (data.metrics[name] && data.metrics[name].values) || {};
}

// thresholdsPassed reports whether every threshold in the run passed.
export function thresholdsPassed(data) {
  for (const name of Object.keys(data.metrics)) {
    const th = data.metrics[name].thresholds;
    if (!th) continue;
    for (const t of Object.keys(th)) {
      if (!th[t].ok) return false;
    }
  }
  return true;
}
