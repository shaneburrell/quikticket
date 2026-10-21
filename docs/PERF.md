# Performance audit (Day 14)

Reproducible: `bash scripts/perf_audit.sh` (seed → explain). Every number below
came from `EXPLAIN (ANALYZE, BUFFERS)` runs on **2026-10-13** against Postgres
18.6 in the compose stack on the dev box, using the `loadtest` tenant at
production-representative volume:

| table | rows | table | rows |
|---|---|---|---|
| tickets | 119,518 | problems | 1,000 |
| ticket_comments | 59,759 | sla_timers (running) | 4,000 |
| configuration_items | 16,532 | catalog_orders | 2,000 |
| changes | 3,000 | assets | 5,000 |
| kb_articles | 2,000 | ticket_ratings | 5,000 |

Volume is seeded idempotently by the script (`seed`); the query battery
(`explain`) materializes the SQL `internal/repo` builds — same WHERE shapes,
same ORDER, same LIMITs. Related: [LOAD.md](LOAD.md) covers the Day-12 k6
latency ladder (search p95 < 150 ms met then, re-confirmable against this data).

## Headline result

No user-reported slow paths existed (demo product — honest scope note), so the
audit was proactive. It found **one real defect class**: `ILIKE '%…%'` fuzzy
search against **citext** columns silently cannot use trigram indexes —
`gin_trgm_ops` has no citext operator family, so the planner doesn't even build
the bitmap alternative (verified: plan unchanged with `enable_seqscan=off`).

| query | before | after | how |
|---|---|---|---|
| CMDB CI search (Q13) | **121 ms** seq scan | **0.66 ms** | cast citext→`::text` in `SearchCIs` + migration 0020 trigram GINs |
| asset search (Q15) | 24 ms seq scan | 5.7 ms | trigram GINs (query already cast `asset_tag`) |

The cast is semantically free (`ILIKE` is case-insensitive either way) but
load-bearing for the planner. Migration `0020_text_search_trgm.sql` indexes the
matching expressions — **index expressions and the SQL must move together**;
that contract is commented on both sides.

Two traps worth remembering (both measured above, both avoided by existing code):

- **`ORDER BY name LIMIT n` is a planner trap**: the sort-free btree scan hopes
  to early-stop, but a rare/deep match forces a full filtered scan (measured
  105 ms — *slower than a seq scan*). The repo's `ORDER BY lower(name)`
  already invalidates that path, letting the trigram bitmap win (1.2 ms).
  New sorted search listings should not order by a bare indexed column.
- **Trigram at small scale**: for short, common substrings the planner
  legitimately seq-scans a few-hundred-page table — the index is for selective
  terms and for growth, which is when seq scans stop being cheap.

## Top-20 audit

Measured on the shapes above; "verdict" is the audit's honest judgment, not a
score.

| # | query (repo origin) | plan | ms | verdict |
|---|---|---|---|---|
| Q1 | my open queue — requester + sort (tickets Search) | `tickets_tenant_requester_idx` + top-N sort | 129 | within budget but slowest; see notes |
| Q2 | assigned-to-me queue | `tickets_tenant_assignee_idx` | 21 | fine |
| Q3 | group queue | `tickets_tenant_updated_idx` | 3.6 | fine |
| Q4 | ticket text search (title+comment vectors) | GIN `tickets_search_idx` | 0.41 | excellent |
| Q5 | status+priority board filter | tenant index + filter | 12 | fine |
| Q6 | keyset page 2 (cursor tuple compare) | `tickets_tenant_updated_idx`, exact | 0.15 | excellent — keyset design pays off |
| Q7 | overview `GROUP BY status` | aggregate over tenant | 59 | dashboard-only; see notes |
| Q8 | comment thread cap (ListComments) | `ticket_comments_ticket_idx` | 0.27¹ | excellent¹ |
| Q9 | KB published text search (ranked) | GIN FTS bitmap | 2.5 | fine |
| Q10 | KB space listing paged | `kb_articles_tenant_idx` | 0.70 | fine |
| Q11 | changes state filter, deep page | bitmap + sort | 4.2 | fine |
| Q12 | problem trigram search | seq scan (planner preference at 1k rows) | 5.1 | fine at size; index present |
| Q13 | **CI search ILIKE** | was seq scan; now BitmapOr of 3 trigram GINs | **121 → 0.66** | **fixed — migration 0020** |
| Q14 | CI list by type paged | `configuration_items_tenant_id_name_key` | 1.2 | fine |
| Q15 | **asset search ILIKE** | trigrams apply (5.7 ms) | 24 → 5.7 | fixed (indexes only) |
| Q16 | worker due-timer tick (cross-tenant) | partial index present; seq scan preferred at 4k rows | 2.3 | fine; `sla_timers_due_idx` matches the predicate |
| Q17 | timers on one ticket (panel) | `sla_timers_ticket_idx` | 0.94¹ | fine¹ |
| Q18 | catalog orders by state paged | `catalog_orders_tenant_idx` (state, created DESC) | 0.28 | excellent |
| Q19 | scorecard ticket aggregate | seq + hash aggregate | 165 | report path; see notes |
| Q20 | audit newest-first | `audit_log_tenant_time_idx`; loadtest has no audit rows | 0.38 | shape verified; real trail small in demo |

¹ The battery's Q8/Q17 pick their target id via a `GROUP BY` subquery, which
seq-scans — that is an audit artifact. With the app's real fixed `ticket_id`
parameter both use index scans at 0.27 / 0.94 ms (measured separately). The
report records both numbers because only the app-shaped measurement is the
truth about the product.

### Deliberately not fixed (with reasons)

- **Q1 my-open-queue (129 ms)**: `(tenant_id, requester_id, updated_at DESC,
  id DESC)` would make it ~1 ms, but that index churns on every ticket touch
  and the worst case only hits tenants where one person requested >1k tickets.
  Revisit if a real tenant reports a slow "my requests" page — the plan is
  visible in `EXPLAIN` exactly as Q1.
- **Q7 / Q19 aggregates (59 / 165 ms)**: overview counts and scorecards are
  inherently O(open work) per tenant. At 119k tickets they run in well under
  the render budget, once per dashboard. A status-counting materialized view
  refreshed by the worker is the known escalation path if tenants outgrow it.

## Pagination audit

Repo-layer clamps are uniform: an out-of-range or missing limit falls back to a
small default, never to unlimited (`if limit <= 0 || limit > MAX { limit = DEF }`).

| surface | bound | page style |
|---|---|---|
| tickets search/queues | default 25, cap 200 | **keyset** (cursor = sort value + id) — no offset drift |
| ticket comments / activities | 50 / 200 cap, activities 500 | tail window |
| changes | 50, cap 200 | offset |
| problems | cap 100 | offset |
| CMDB CI + asset search | 50, cap 200 | offset |
| KB search | cap 10 | ranked top-k |
| catalog orders | cap per SearchOrders clamp | offset |
| audit | 50, cap 500 | cursor |
| notifications inbox | 25, cap 200 | tail |
| email ingestion ledger | 50, cap 200 | tail |
| SLA due timers | 50, cap 200 | tick window |
| tenant export | **5,000 per table**, truncation declared in payload | declared cap (Day-14) |
| config surfaces (CI types, categories, calendars, policies, groups, spaces, releases, models) | unbounded by design | tenant configuration; cardinality is human-scale |

Unbounded config lists are a deliberate decision, not an oversight: the rows
are created by tenant admins through UIs, not by load. If any of them ever
comes from an import path, it inherits the export/import doctrine (declared
caps + truncation).

## How to re-run

```sh
bash scripts/loadtest.sh seed    # 100k tickets / 16k CIs (Day-12 harness)
bash scripts/perf_audit.sh       # top-up bulk data, then the 20-query battery
```

Expect `seed` to take a few minutes the first time (FTS triggers run per row on
~60k comments; one statement's WAL is a few GB — keep an eye on disk headroom,
this box once filled the volume mid-run and Postgres recovered from WAL exactly
as designed).
