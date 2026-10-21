// k6 load profile for quikticket (Day 12): 500 virtual users hitting a
// seeded tenant — ticket create, boolean-DSL search, transition, CI lookup,
// report aggregation.
//
// Two k6 2.x cookie pitfalls, both learned the hard way today:
//   1. The cookie jar resets between iterations — a session logged in during
//      iteration 0 is gone by iteration 1. So the session cookies are
//      captured from the login response and replayed as an explicit Cookie
//      header (the exact bytes a browser sends; the middleware path under
//      test is unchanged).
//   2. Cookies stored for the dotless compose name "api" are refused
//      outright (single-label domains), hence BASE rides the host-published
//      port via host.docker.internal — a dotted host.
//
//   docker run --rm --network qt_default --add-host host.docker.internal:host-gateway \
//     -v $PWD/load/testdata:/d:ro grafana/k6:latest run /d/loadtest_k6.js
//
// All requests ride the session-cookie flow (the same cookies the browser
// sends), so this exercises CSRF + session middleware end to end, not a
// bypass.
import http from 'k6/http';
import { check } from 'k6';
import { Counter, Trend } from 'k6/metrics';
import { sleep } from 'k6';

const BASE = (__ENV.BASE || 'http://host.docker.internal:8090').replace(/\/$/, '');
const TENANT = __ENV.TENANT || 'loadtest';
const PASSWORD = __ENV.PASSWORD || 'ChaosLoad!23';
const VUS = Number(__ENV.VUS || 500);
const HOLD = __ENV.HOLD || '2m';

const createTrend = new Trend('create_ms', true);
const searchTrend = new Trend('search_ms', true);
const transitionTrend = new Trend('transition_ms', true);
const ciTrend = new Trend('ci_ms', true);
const dashTrend = new Trend('dash_ms', true);
const failures = new Counter('http_failures');

// Two gate tiers (measured on the 8-core dev box — see docs/LOAD.md):
//   baseline (VUS<=25, ≈ service rate): p95 tripwires that catch per-commit
//     regressions. The 6 s create budget is not sloppiness — tenant writes
//     serialize on the audit-chain head lock by design; pg_stat_activity
//     showed the queue. Anything past ~15 s means a regression, not the chain.
//   stress (VUS>25, e.g. the 500-VU capacity probe): the honest gate is
//     correctness (zero failures) + nothing wedged (p95 < 60s); throughput at
//     500 VUs is documented in docs/LOAD.md, not gated here.
const BASELINE = VUS <= 25;

export const options = {
  scenarios: {
    steady: {
      // Ramp over 60s: 500 simultaneous argon2 logins at t=0 is a CPU
      // thundering herd that starves the very requests being measured.
      executor: 'ramping-vus',
      startVus: 0,
      stages: [
        { duration: '60s', target: VUS },
        { duration: HOLD, target: VUS },
      ],
      exec: 'journey',
    },
  },
  thresholds: BASELINE
    ? {
        create_ms: ['p(95)<6000'],
        search_ms: ['p(95)<150'],
        transition_ms: ['p(95)<400'],
        http_failures: ['count==0'],
      }
    : {
        create_ms: ['p(95)<60000'],
        search_ms: ['p(95)<60000'],
        transition_ms: ['p(95)<60000'],
        http_failures: ['count==0'],
      },
};

// Per-VU session state. NB: k6 2.x resets the cookie jar between iterations
// (empirically verified on 2.3.0), so the session cookies are captured from
// the login response and replayed as an explicit Cookie header — the exact
// bytes a browser sends, so the middleware path under test is unchanged.
let csrf = '';
let cookieHeader = '';
let authed = false;
let loginTried = false;

function email() {
  return `load${String(__VU).padStart(3, '0')}@${TENANT}.local`;
}

function login() {
  const res = http.post(
    `${BASE}/api/v1/auth/login`,
    JSON.stringify({ tenant: TENANT, email: email(), password: PASSWORD }),
    { headers: { 'Content-Type': 'application/json' }, tags: { name: 'login' }, timeout: '180s' }
  );
  authed = check(res, { 'login 200': (r) => r.status === 200 });
  if (!authed) {
    return;
  }
  csrf = res.json('csrf_token') || '';
  const c = res.cookies;
  if (!c.qt_session || !c.qt_session[0] || !c.qt_csrf || !c.qt_csrf[0]) {
    authed = false;
    return;
  }
  cookieHeader = `qt_session=${c.qt_session[0].value}; qt_csrf=${c.qt_csrf[0].value}`;
}

export function setup() {
  // Validate the credentials once before 500 VUs hammer a wrong password.
  // NB: pinned to load001 — __VU during setup is not the scenario VU space.
  const res = http.post(
    `${BASE}/api/v1/auth/login`,
    JSON.stringify({ tenant: TENANT, email: `load001@${TENANT}.local`, password: PASSWORD }),
    { headers: { 'Content-Type': 'application/json' }, tags: { name: 'login' } }
  );
  if (res.status !== 200) {
    throw new Error(`setup login failed with status ${res.status}`);
  }
}

export function journey() {
  if (!authed) {
    // One login attempt per VU, ever: a VU that cannot log in idles instead
    // of re-storming argon2 (CPU bound) and the session cap every iteration.
    if (loginTried) {
      sleep(0.5);
      return;
    }
    loginTried = true;
    login();
  }
  if (!authed) {
    failures.add(1);
    return;
  }
  const H = {
    headers: {
      'Content-Type': 'application/json',
      'X-CSRF-Token': csrf,
      Cookie: cookieHeader,
    },
  };

  // 1. create — the write path (txn + notify outbox + audit chain in one tx)
  const create = http.post(
    `${BASE}/api/v1/tickets`,
    JSON.stringify({
      type: 'incident',
      title: `Load ${__VU}-${__ITER}`,
      description: 'Generated by k6 load profile. Ignore.',
      priority: 'high',
    }),
    { ...H, tags: { name: 'create' } }
  );
  createTrend.add(create.timings.duration, { name: 'create' });
  if (!check(create, { 'create 201': (r) => r.status === 201 })) {
    failures.add(1);
    if (__ITER < 3) {
      console.log(`create ${create.status}: ${String(create.body).slice(0, 200)}`);
    }
  }

  // 2. search — the read path against 100k tickets (FTS + filters)
  const search = http.get(
    `${BASE}/api/v1/tickets?q=${encodeURIComponent('load')}&limit=25`,
    { ...H, tags: { name: 'search' } }
  );
  searchTrend.add(search.timings.duration, { name: 'search' });
  if (!check(search, { 'search 200': (r) => r.status === 200 })) {
    failures.add(1);
    if (__ITER < 3) {
      console.log(`search ${search.status}: ${String(search.body).slice(0, 200)}`);
    }
  }

  // 3. transition a freshly created ticket when possible (conflicts are legal
  // under concurrency and not counted as failures)
  if (create.status === 201) {
    const tid = create.json('ticket.id') || create.json('id');
    if (tid) {
      const tr = http.post(
        `${BASE}/api/v1/tickets/${tid}/transition`,
        JSON.stringify({ to: 'in_progress' }),
        { ...H, tags: { name: 'transition' } }
      );
      transitionTrend.add(tr.timings.duration, { name: 'transition' });
      if (tr.status !== 200 && tr.status !== 409) {
        failures.add(1);
        if (__ITER < 3) {
          console.log(`transition ${tr.status}: ${String(tr.body).slice(0, 200)}`);
        }
      }
    }
  }

  // 4. CMDB lookup + report aggregation (report SQL under load)
  const ci = http.get(`${BASE}/api/v1/cmdb/cis?limit=20&q=db`, { ...H, tags: { name: 'ci' } });
  ciTrend.add(ci.timings.duration, { name: 'ci' });
  if (!check(ci, { 'ci 200': (r) => r.status === 200 })) {
    failures.add(1);
  }
  const dash = http.get(`${BASE}/api/v1/reports/summary`, { ...H, tags: { name: 'dash' } });
  dashTrend.add(dash.timings.duration, { name: 'dash' });
  if (!check(dash, { 'dash 200': (r) => r.status === 200 })) {
    failures.add(1);
  }

  sleep(Number(__ENV.THINK || 0.2)); // think time between iterations
}
