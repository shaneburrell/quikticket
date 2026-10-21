# Load & Capacity (Day 12)

Measured 2026-10-12 on the development box: **8 vCPU / 31 GB**, one machine
running the full compose stack (PG 18.6, API, worker, web) *and* the k6 load
generator (k6 2.3.0, container on the compose network). Single API replica,
`QUIK_DB_MAX_CONNS=40`, rate limiters raised for the test window (they meter
per-IP and would otherwise measure the limiter, not the API). Everything in
this doc is one tenant (`loadtest`: 100k tickets, 10k CIs, 500 users).

Reproduce: `bash scripts/loadtest.sh all` (seed → k6 baseline+stress gates →
chaos drill). Raw k6 output lands in `.drill/k6-baseline.out` /
`.drill/k6-stress.out`.

## Profile

Per-VU journey, session-cookie auth exactly like the browser (login → CSRF →
create → FTS search → transition → CI lookup → dashboard):

| step | statement |
|---|---|
| create | `POST /api/v1/tickets` (insert + counter + FTS trigger + outbox + audit-chain append) |
| search | `GET /api/v1/tickets?q=load&limit=25` (FTS + filters, sorted) |
| transition | `POST /api/v1/tickets/{id}/transition` (guarded transition + activity + audit append) |
| ci | `GET /api/v1/cmdb/cis?q=db&limit=20` |
| dash | `GET /api/v1/reports/summary` (aggregate SQL) |

## Baseline (25 VUs, 0.2 s think — the CI gate on this box)

100.0 % checks passed at every run (~240 req/s sustained, zero 5xx/4xx):

| metric | lean box* | warm box* | gate |
|---|---:|---:|---:|
| create | 1.30 s | ≈ 5 s | p95 < 6 s |
| search | 85 ms | ≈ 70 ms | p95 < 150 ms |
| transition | 123 ms | ≈ 260 ms | p95 < 400 ms |
| ci lookup | 215 ms | ≈ 185 ms | (observed) |
| dashboard | 338 ms | ≈ 3.5 s | (observed) |

\* *lean* = fresh seed; *warm* = after several runs' worth of fan-out rows
(audit chain, notifications, deliveries, tickets) have accumulated — the
write path is a per-tenant serial queue (see below), so create p95 grows
with the depth of live contention, and `loadtest.sh` drains the outbox
before measuring to keep runs comparable. The gates are tripwires against
pathological regressions on this box, not SLOs; production SLOs belong to
the multi-replica K8s sizing (Day 13).

## Capacity ladder (0.2 s think, 40 s holds, same box)

checks stayed at **100.0 %** at every rung — the box degrades in latency, not
correctness, all the way down.

| VUs | create p95 | search p95 | transition p95 | shape |
|---:|---:|---:|---:|---|
| 25 | 1.30 s | 85 ms | 123 ms | service rate |
| 50 | 8.0 s | 203 ms | 276 ms | create queueing begins |
| 100 | 9.9 s | 1.07 s | 1.47 s | knee (≈ 250 req/s total) |
| 200 | 11.9 s | 3.2 s | 3.8 s | flat throughput, linear latency |
| 500 | 46 s | 43 s | 45 s | saturated (stress tier, correctness-only gate) |

Aggregate throughput saturates around **~50 iterations/s ≈ 250 req/s** from
50 VUs onward; adding VUs past that only deepens queues (Little's law, exactly
as it should). The 500-VU run therefore gates on *zero failed requests +
nothing wedged (p95 < 60 s)* — that profile is the K8s sizing target for
Day 13 (multiple replicas + read capacity), not a single-replica dev-box SLO.

## Why `create` is the bottleneck (by design, not a bug)

Every tenant-scoped write funnels through two per-tenant row locks in the
same transaction as the mutation:

1. **`audit_chain … SELECT … FOR UPDATE`** — the tamper-evident hash chain is
   a sequential ledger by design (Day 11); one append per tenant at a time.
2. **`ticket_counters` upsert** — human-readable ticket numbers (TCK-000123)
   allocate from a per-(tenant, type) row.

Plus per-row work: FTS trigger, outbox insert, activity row. The read path
(search/ci/dash) is far cheaper and stays healthy an order of magnitude longer.

Measured, not guessed: during a 25-VU baseline, `pg_stat_activity` showed
10–16 backends in `Lock:transactionid` — the queue at the chain-head row.

If single-tenant write throughput ever needs to grow on one box: pre-allocate
counter segments (no row lock per insert), batch audit-chain appends (hash N
events per link), or shard the chain. On the roadmap, not Day 12.

## Test-harness gotchas (both cost real debugging time)

- **k6 2.x resets its cookie jar between iterations.** The profile logs in
  once per VU and replays `qt_session`/`qt_csrf` as an explicit `Cookie`
  header — the exact bytes a browser sends, so the middleware path under
  test is unchanged.
- **Cookies for the dotless compose host `api` are refused** by k6/curl
  (single-label domains), producing silent 401 storms. Load rides
  `host.docker.internal:8090` (dotted) via the host-published port.
- 500 simultaneous argon2id logins are a CPU storm that starves the measured
  requests (60 s logins → k6 timeouts), so VUs ramp over 60 s with a 180 s
  login timeout, and each VU owns its own seeded user (also dodges the
  per-user session cap).

## Honest caveats

- Load generator shares the box with the system under test — real client-side
  headroom is better than these numbers.
- One tenant; multi-tenant fan-out would spread the chain lock across tenants.
- `reports/summary` at 500 VUs (dash p95 ≈ 44 s) is queue-serve, not query
  time; see ladder shape.
