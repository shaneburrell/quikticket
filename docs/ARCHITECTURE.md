# quikticket Architecture

## Summary

quikticket is one Go module producing one static binary (`quikticket`) with
subcommands, one PostgreSQL 18 database (pgvector), and one SvelteKit server-rendered
frontend. A single Go process can serve the REST API, the MCP server, and background
work; roles are selected by subcommand/env so Kubernetes can scale them separately.

```
                    ┌───────────────┐        ┌──────────────────────────────┐
  Browser ────────▶ │  web (Svelte) │ ─────▶ │  api (Go)                    │
  AI agent ──MCP──▶ │  adapter-node │ /api   │  ├ /api/v1/**  REST          │
  CLI ─────────────▶ └───────────────┘       │  ├ /mcp       MCP (HTTP)     │
                                             │  ├ /metrics   Prometheus     │
                                             │  └ /healthz /readyz          │
                                             └──────────┬───────────────────┘
                                                        │ pgx (pool)
                                             ┌──────────▼───────────────────┐
                                             │ PostgreSQL 18 + pgvector     │
                                             │  FTS (tsvector/GIN), RLS,    │
                                             │  LISTEN/NOTIFY, outbox       │
                                             └──────────────────────────────┘
   worker (same binary, `quikticket worker`) ── drains outbox, SLA timers,
   delivery retries, digests; leader-elected with pg_advisory_lock.
```

## Repository layout

```
cmd/quikticket/          one main, subcommand dispatch (serve|worker|mcp|migrate|seed|tenant|doctor|probe)
internal/
  config/                QUIK_* env → typed Config (validated at boot)
  version/               version/commit/date via -ldflags
  clock/                 injectable time source for deterministic tests
  db/                    pool, migrations (embed), tx + tenant helpers
  db/migrations/         goose SQL
  repo/                  typed repositories: only place SQL lives
  authn/                 sessions, argon2id, API tokens, lockout, invites
  authz/                 permission resolver + Grant (used by REST + MCP)
  tenant/                actor (user+tenant+role) + request-scoped context
  tickets/               workflow engine, guard DSL, filter DSL, business rules
  routing/               groups, queues, routing rules, assignment strategies
  sla/                   business calendars, policy matching, timer engine + worker tick
  cmdb/                  CI types, relationship graph (blast radius), assets, discovery
  change/                ITIL state machine + generic approval engine (Day-8 reuses it)
  catalog/               request catalog: forms, entitlements, orders → approval → fulfillment
  kb/                    knowledge base: spaces, versioned articles, review workflow, FTS
  ai/                    provider (OpenAI-compatible) + engines with keyword fallbacks
  notify/                inbox fan-out, digests, email/webhook delivery, SSE
  problem/               RCA (5-whys/fishbone), major-incident declarations + comms, PIR, known-error links
  audit/                 tamper-evident hash-chained audit trail (verify + CSV export)
  oncall/                rotation expansion, shift coverage queries (on_call_shifts)
  emailin/               IMAP inbound: message-id ledger (idempotency), parse, ticket create
  reports/               overview rollups + agent scorecards (deterministic clock)
  imports/               CSV bulk import (users→invites, tickets) through the existing services
  export/                whole-tenant GDPR bundle (40 slices, declared caps + masking)
  features/              feature flags: code registry + per-tenant overrides, gated at services
  onboarding/            live setup checklist (computed from counts, never stored)
  storage/               attachment driver interface (local now, S3 later)
  httpapi/               chi router, middleware, handlers, problem+json, SSE
  mcpsrv/                MCP server: one tool file per domain, same services as REST
  worker/                leader-elected background loop (pluggable jobs)
  seed/                  demo tenant, users, workflow, groups/queues/rules, tickets, CMDB,
                         changes, catalog items, KB articles (each guard: skip if present)
  cli/ logging/          flag wiring, slog setup
web/                     SvelteKit 3 app (adapter-node), Tailwind 4, daisyUI 5
docs/                    architecture, API, MCP, admin, security, and operations docs
docker-compose.yml       local stack (api, worker, web, db, optional Adminer)
```

Rules:
- `repo` owns SQL; `service` owns rules + transactions; `httpapi`/`mcp` own
  transport only. Handlers never import `pgx` directly.
- Domain services take `*tenant.Actor` and call `authz` before mutating.
- Nothing outside `internal/db` opens a transaction.

## Identity & multi-tenancy

- `tenants` → `memberships` (user, tenant, role) → `roles`. A role's permission set is a
  `text[]` on the row and is resolved in `internal/authz`, so adding a permission is a
  code change, not a migration. An empty `roles.permissions` means "use the built-in
  default set for that role name"; a non-empty list *replaces* the defaults (custom roles).
- Sessions are random tokens stored only as `sha256`, HttpOnly + SameSite=Lax, with a
  separate double-submit CSRF token; passwords are argon2id with rehash-on-parameter-
  upgrade and per-account lockout (`auth_attempts`, `auth_audit`).
- Bearer API tokens (`qt_…`, hashed at rest) carry scopes that **narrow** the owning
  user's role: `Grant.narrowed` keeps a scope only if the role already grants it, and a
  scope list that matches nothing grants nothing. Revocation and expiry are checked per
  request, so revoking is immediate.
- Both resolve to the same `tenant.Actor`, and one `authz.Grant` answers
  "may this caller do X?" for REST and MCP alike.
- One Postgres schema for all tenants. Repositories filter every query by `tenant_id`,
  and `db.RunInTenantTx` sets `app.tenant_id` for the transaction so that the RLS
  policies switched on in Day 11 enforce the same boundary in the database itself.
- Tenant id travels in the session or token, never in a URL or body.

## Tickets & workflow

- Workflow is data, not code: `ticket_types` (prefix, incident flag), `ticket_statuses`
  (category open/pending/resolved/closed, final), `ticket_transitions` (permission,
  required fields, condition DSL, comment_required), `ticket_fields` (dynamic custom
  fields per type). `repo.InstallDefaultWorkflow` seeds the shipped workflow and is the
  single source used by both `seed` and the tests; tenants override rows per type.
- The status column can only move through `tickets.Service.Transition`, which re-checks
  the matrix (role permission, conditions, required fields — answered via `fields` in
  the same call), auto-stamps `resolved_at/by`/`closed_at/by`, and never trusts the
  client's view of the current state: writes carry `version` (optimistic lock → 409).
- Priority is derived from impact × urgency with a standard ITIL 4×4 grid computed in Go;
  tenants override the grid in `tenants.settings->'priority_matrix'`.
- Visibility is one rule in one place: staff hold `tickets:read_all` and browse the
  tenant (except for tickets in `restricted` queues, which require group membership,
  assignment, or requester ownership); everyone else is own-only (opened by me or
  watching), and a miss reads as 404 so ticket ids cannot be probed. Bulk operations
  re-enter the same single-row path, so per-row authz and workflow guards apply; results
  are per-row.
- Comments carry visibility (public | internal; work notes are staff-only and indexed in a
  separate `internal_comment_vector` tsvector so requesters without `tickets:assign` can
  never probe internal notes via full-text search), activities are append-only, and every
  mutation emits `ticket.*` outbox events in-transaction. Public replies from a requester
  on a `pending` or `resolved` ticket automatically reopen the ticket to `in_progress` and
  resume SLA timers.
- Duplicate tickets can be merged atomically via `tickets.Merge`: primary and secondary
  rows are locked in deterministic UUID order, comments and attachments are copied with
  provenance, watchers/participants/tags/CIs are unioned, active secondary SLA timers are
  cancelled, `merged_into_id` + `duplicate_of` links are stamped, and future inbound email
  replies redirect to the surviving primary ticket.
- Agent collaboration & productivity: live presence heartbeats (`viewing` / `typing`)
  broadcast over SSE alongside optional `ExpectedVersion` / `LastCommentID` comment
  collision guards (`409 collision_detected`); shared and personal macros interpolate
  `{{ticket.*}}` variables and apply field actions; per-ticket checklists block transitions
  to `resolved` while required items remain incomplete; work-log time entries roll into
  agent scorecards.
- Attachments go through `internal/storage` (driver interface; local volume now, S3
  later), content-addressed keys `tenant/ticket/sha-name`, 25 MiB cap, downloads
  authorized through the parent ticket.

## Routing & notifications

- A routing rule is `{sort, conditions[], actions, stop_on_match}`. Conditions are the
  same guard DSL as workflow transitions (`tickets.CheckConditions` over a
  `tickets.Snapshot`), so agents learn one language for "when". Actions stamp queue,
  group, assign strategy (`round_robin | least_loaded | lead | on_call |
  group_strategy`), priority, category and custom-field merges.
- Rules run **inside** the ticket create transaction through a `tickets.RoutingHook`
  interface (`Service.SetRouter`): `internal/routing` imports `internal/tickets`, never
  the other way, and the routing engine's activity row (`routed`) lands with the ticket.
  Round-robin fairness comes from a `rr_counter` column updated under `FOR UPDATE`;
  on-call is an anchored rotation (`weekly`/`daily`) evaluated from the group's
  `on_call` jsonb (with concrete `on_call_shifts` taking precedence). Rules evaluate in
  `sort` order and each match mutates the snapshot, so later rules see what earlier ones
  did — like a human dispatcher would.
- **Automations & explainability**: `automation_rules` extend the rule engine to
  `on_update` events and `scheduled` worker sweeps (`automation.tick`), guarded by max
  recursion depth (3), an `automation_runs` idempotency ledger, and condition-negation
  checks so rules cannot loop indefinitely. Every routing and automation pass records a
  structured trace in `rule_executions`, powering per-ticket explainability
  (`GET /tickets/{id}/explain`) and dry-run routing simulation (`POST /routing/simulate`).
- Fan-out: the worker's `notify.Consumer` claims outbox events (`FOR UPDATE SKIP
  LOCKED`), and per event resolves recipients (watchers + requester + assignee, minus
  the actor; internal comments notify nobody), inserts `notifications` rows and, in
  the same tx, `pg_notify('qt_inbox', …)`. Delivery rows for email/webhook are
  denormalized copies (`title/body/link`), so an email-only user needs no inbox row.
- Delivery: `net/smtp` (implicit-TLS 465 or STARTTLS), per-user prefs
  (`channels`, digest `instant | daily | off`, quiet hours with tz — defers via
  `next_attempt_at`, never drops), HMAC-SHA256 signed webhooks
  (`X-Quik-Signature: sha256=…`), exponential backoff and a dead state after 12
  attempts. No SMTP configured ⇒ rows honestly marked `skipped`.
- SSE: `/api/v1/events/stream` keeps one `LISTEN qt_inbox` per connection, forwards
  only frames for the calling user, and heartbeats every 20s. The route bypasses gzip
  and the global request timeout. Multiple api replicas are fine: every one hears the
  NOTIFY on its own connection.
- Inbound email (`notify.ParseInbound`, stdlib only) parses multipart mail to
  `{from, subject, body}` — the create-ticket payload for the Day 8 mailbox gateway.

## SLA engine

The SLA engine lives in `internal/sla` and hooks into tickets the same way routing does:
`tickets.Service.SetSLA(hook)` with the hook running **inside** the ticket transaction
(`OnTicketCreate`, `OnTicketEvent` for comments/transitions/field edits), so a ticket is
never visible without its timers and a rolled-back mutation rolls back its timer writes.
`internal/sla` imports `internal/tickets` (for the guard DSL and snapshot), never the
reverse.

Key decision: **timers do not count**. A timer row stores its anchor, the target budget,
and `due_at` computed by `Calendar.Advance(anchor, target)` — walking weekday working
intervals, day exceptions (holidays `off`, opened rest days `work`) and the calendar's
timezone in Go, where it is unit-testable (weekends, lunch splits, DST crossings).
The worker tick therefore only compares clocks: warnings for `warn_at <= now`, breaches
for `due_at <= now`, both claimed `FOR UPDATE SKIP LOCKED` with one-shot WHERE-guarded
stamps, so any number of replicas (or a crash mid-tick) can neither miss nor double-fire.
Pause freezes the calendar-time budget between now and `due_at` (`Calendar.Between`);
resume re-anchors from now with that budget — exact on any calendar, no drift, no
backfill job.

Policy matching reuses the workflow guard DSL against the same ticket snapshot routing
uses; first active match (by sort) that defines ≥1 target owns all three phases. Field
edits that pull a ticket into a stricter policy add that policy's missing timers
re-anchored at the event. `quikticket sla recompute` (and `POST /sla/recalc`) rebuild
open tickets' timers from the current policy set after bulk edits, seeding an
already-satisfied first_response completed at its historical stamp.

Breaches react in a single tenant transaction: guarded `breached_at` stamp, optional
auto-escalation (`escalate_group` reassign + `escalate_priority` bump written through
the ticket columns with an `sla_escalated` activity), an `sla_events` audit row, and an
`sla.breached` outbox event the notify consumer fans out to assignee, requester and the
escalated team. Warning events (`sla.warned`) fire while there is still time to act.

## CMDB

`internal/cmdb` owns the service registry: CIs, the relationship graph, business
services, maintenance windows and the asset ledger, all behind the three permissions
`cmdb:read` / `cmdb:write` / `cmdb:sync`.

Direction convention is the load-bearing decision: an edge `source relation target`
reads forward ("portal-app depends_on postgres-primary"), and the blast-radius query
walks edges **backwards** from a failing CI. Hard relations (`depends_on`, `runs_on`,
`hosted_by`) propagate "breaks"; `connects_to` marks "degraded" and propagation stops
at a soft hop — a WAN cut degrades its direct neighbour, it does not take the portal
down. The walk is one recursive CTE per direction with a `path` cycle guard; because
Postgres allows exactly one recursive scan per recursive term, the both-directions map
unions its two traversals inside a `LATERAL`. Structural inserts run a reachability
check first (is the source already reachable from the target over hard edges?) and
reject cycles before they exist.

Discovery reconciles by `sys_id`: an upsert that merges `attributes` jsonb (`||`),
records `source='discovery'` + `last_seen_at`, counts created vs updated via the
`xmax=0` trick, and turns a name-collision with a *different* sys_id into a per-row
error instead of a silent overwrite — the reconciliation report is then "discovered
CIs nobody has re-reported within N hours". The merge tool folds a duplicate CI into
its survivor in one tenant transaction: relationships, ticket links, change scopes,
freeze-window memberships, business-service and asset pointers re-point, and the loser
vanishes. Hardware/software assets also support explicit `checkout` and `checkin`
transitions backed by an immutable `asset_custody_log` (validating tenant membership),
alongside vendor contracts and software license seat allocations.

The seed models the acceptance scenario (Customer Portal → portal-app/auth-svc →
postgres-primary → hosts, with lb + WAN edges), so a fresh compose boot can answer
"what breaks if postgres-primary dies?" through MCP, REST and the web graph alike.

## Change management

`internal/change` runs the ITIL state machine and the approval engine behind four
permissions: `change:read` / `change:create` / `change:approve` / `change:implement`.
The state machine (`draft → assess → schedule → approve → implement → verify → review →
closed`, plus `cancelled`) is encoded in code, not tenant rows, because the transitions
are safety properties: submit needs plans, implement needs an approved request (or a
pre-approved standard model), close needs a review note. Cancelling voids any open
approval so a dead change can never be approved later.

The approval engine (`approval_requests` / `_steps` / `_decisions`) is generic and
**entity-typed** — `entity_type='change'` today, the Day-8 request catalog reuses it
verbatim. A step's candidate is a named user *or* a role, expanded to members only at
decision time (so adding a manager tomorrow unblocks a step waiting on `manager` today).
Steps are sequential with a quorum; a single rejection vetoes the whole request and drops
the change back to `assess` for rework. If the requester is a step's sole candidate it
auto-skips — self-approval is impossible without a second human, and the demo tenant's
lone manager still gets honest quorum math. The worker's tick escalates any active step
past `due_at` up a one-shot ladder (CI owner's manager, else admin), stamped by
`escalated_at` so it fires once, and emits `approval.escalated`.

The approval matrix is fixed: emergency → one manager step on a 2h clock; critical impact
or high risk → service-owner step (the CI's or its business service's `owner_id`, else a
manager) then a change-manager step; moderate impact + high risk → one manager step on
48h; otherwise a peer review by an agent. Standard changes are the pre-approved fast
lane: a `change_model` supplies the plans and tasks and skips approvals entirely, subject
to its risk cap so a low-risk template can't smuggle a high-risk change.

Conflict detection runs on the schedule transition: the change's CI set is expanded one
hop in both directions over `ci_relationships` and matched against maintenance windows
and other scheduled changes sharing a CI. Findings are stored as a `conflict_report`
jsonb snapshot and re-scanned on demand; they inform, they never block. In addition,
**change freeze windows** (`change_freeze_windows`, either global across the tenant or
scoped to specific CIs/business services) are checked on `Submit`, `Update`, and
`implement`: `block`-mode freezes reject normal and standard changes during blackout
periods while allowing `emergency` changes through. Change numbering
uses a dedicated `change_counters` row (`CHG-1001+`) to stay gap-free under concurrency,
and every mutation writes an outbox event whose payload is pre-computed and flat
(`{change_id, number, title, recipients[]}`) so `fanoutChange` never re-reads the change
tables — the notifier stays a pure fan-out with no schema coupling.

The seed lands the acceptance shape directly: four changes covering a critical-service
change waiting on two approvals (service owner first), a high-risk DB change scheduled
into the seeded maintenance window (so its conflict is already flagged), an emergency on
the fast path, and a standard change already auto-approved through its model.

## Request catalog, KB, AI

`internal/catalog` treats ordering as a small saga inside one transaction: `Order`
validates each line against the item's JSON-Schema-subset (`validateFormData` — required,
types, enums; errors wrap `ErrInvalid` so REST answers 400), creates the parent REQ
ticket, and either gates on an approval request (one `manager` role step; the engine is
the Day-7 one with `entity_type='catalog_order'`, so `/approvals/pending` and the whole
decision/escalation story come free) or fulfills immediately. A sole manager ordering an
approval-required item auto-skips their own step (same rule as changes). `fulfill`
materializes the task list: one child ticket per stamped task, linked `parent_of` to the
REQ; `generate='change'` items call `change.Create` against their pre-approved model and
fall back to a plain ticket if the change guards refuse — an order must never die because
a change template is strict. Outbox payloads carry pre-computed recipient lists, so
`fanoutCatalog` never re-reads catalog tables inside the consumer.

`internal/kb` encodes the review walk as a map from state to permitted targets, each
target carrying its permission: `kb:write` moves `draft → in_review` (and back from any
state for rework), `kb:publish` performs `approve/publish/archive`. Versioning is
write-only history — every insert/update bumps `version` and copies the row into
`kb_article_versions`; the article keeps only the live body. Views increment on reads of
*published* articles only, and the row counter is re-read after the insert so the returned
numbers are the persisted ones. Dead links are computed, not stored: published articles
whose `ci_ids` no longer resolve.

`internal/ai` is one `Provider` interface (embeddings + chat) behind a plain-HTTP
OpenAI-compatible implementation — deliberately no SDK dependency — plus engines that
each branch on `provider != nil`. Vectors cross the wire as `'[...]'::vector` text to
avoid a pgvector type registration. The visibility rule for AI is inherited, not
reimplemented: `Service.SetTickets(tickets.Get)` installs a visibility oracle, so triage
of a hidden ticket fails exactly as opening it would (requesters get 404, the honest
answer for own-only tickets). `kb` imports `ai` (never the reverse) to feed
`SemanticArticles` — union of vector hits and FTS hits (FTS scored ×0.9 so an exact
vector neighbor never loses to a fuzzy word match), deduped by article id.

Order/KB/AI permissions follow the same single matrix: `catalog:read` (everyone,
requesters self-scoped in `Search`), `catalog:order` (staff + requesters),
`catalog:manage` (admin/manager), `kb:read/write/publish`. Deciding on an order is
candidate-gated like a change — `repo.ErrNotCandidate` → 403, not 409 — and a decided
order re-decided is `ErrState` → 409.

## Problem management, alerting, CSAT, on-call (Day 13 & Waves 1–5)

- `problem` owns RCA records (`problem_records`: cause, `five_whys` jsonb, fishbone,
  known-error article link) with its own state machine (new → assess → investigate →
  fix → known_error/closed) and `problem_ticket_links` to the cause tickets. A
  **major incident is a declaration on an incident ticket**, not a parallel object:
  `incident_declarations` + a timestamped `incident_comms` log; the post-incident
  review rides the same record, and a known error can surface as a KB article. Active
  major incidents and degraded `business_services` power the requester portal outage
  banner (`GET /portal/status`) with one-click `"I'm affected too (+1)"` deflection
  (`incident_subscribers`).
- **Monitoring alert deduplication**: inbound alerts (`POST /alerts/webhook` or
  `/alerts/ingest`) deduplicate by `(tenant_id, source, fingerprint)` in
  `monitoring_alerts`, incrementing `occurrences` and `last_seen_at` on repeat firing,
  linking or creating a single incident, and auto-resolving when a `resolved` signal
  arrives.
- **CSAT & time tracking**: `ticket_ratings` (score 1–5 + comment) attach to
  resolved/closed tickets, REST and MCP twins alike. `reports` aggregates per-agent
  **scorecards** (resolved, open now, avg first-response / resolution, SLA breaches,
  average rating, `minutes_logged`, `billable_minutes`) through a deterministic clock so
  tests pin the arithmetic.
- `oncall` stores concrete `on_call_shifts` per group; the rota expander materializes
  coverage forward (`oncall_rota_expand`), and "who is on call" answers from the shift
  window, not from live human guessing.
- **Email-in (IMAP)**: `emailin` polls the mailbox writing every Message-ID to the
  `email_ingestions` ledger first — that row is the idempotency key (crash-safe re-
  polls) and the audit of what arrived and which ticket it became (`ticket_id`, or
  `status='failed'` + error so a poison message cannot wedge the mailbox). Inbound replies
  thread onto existing tickets via `In-Reply-To`/`References` headers or `[INC-123]`
  subject tokens (following `merged_into_id` when merged), strip quoted history, enroll
  CC'd tenant members as watchers, and attach MIME files. New threads are created through
  `tickets.Create` with `source='email'`, never by direct SQL.

## Tenant bulk operations & configuration (Day 14)

- `imports` owns **no SQL**: CSV rows land through the existing services — user rows
  become *invitations* (a spreadsheet must never mint an account; the human sets
  their own password at `/accept-invite`), ticket rows go through `tickets.Create`
  with `source='import'`. Every import is dry-runnable with per-row verdicts and a
  500-row cap; the REST endpoints take a raw `text/csv` body so curl, the web form,
  and the MCP tool are byte-identical.
- `export` answers "give me everything this tenant owns" (GDPR / exit): 40 declared
  single-table slices, a 5k-per-table cap with a `truncated[]` declaration, masking
  that declares itself (`sanitized[]`), and honest exclusions (sessions, tokens, the
  audit trail — which has its own verified CSV — and AI embeddings).
- `onboarding` computes its checklist from COUNT probes on every call — there is no
  "wizard completed" row anywhere, so the answer cannot drift from reality.
- `features` keeps the registry of togglable flags **in code** (reviewable diff, same
  doctrine as the authz matrix) and stores only per-tenant overrides; flags are
  consulted inside the gated services (`ai_suggestions` refuses at every AI entry
  point, so REST and MCP refuse identically), and an unknown key is refused, never
  persisted.

## Data conventions

- PKs `uuid` generated by `uuidv7()` (Postgres 18) → time-ordered, index-friendly.
- Human keys (`INC-1042`, `CHG-12`, `CI-889`) via per-tenant sequences, stored and
  indexed for lookup.
- `created_at`/`updated_at` `timestamptz` with triggers; `version integer` for
  optimistic concurrency on mutable aggregates.
- `jsonb` only for genuinely dynamic data (custom fields, CI attributes, form answers)
  with GIN indexes where queried.
- Enum-ish columns are Postgres `text` + check constraints or native enums where the set
  is truly closed; workflow states are data so admins can extend them.

## Events & realtime

- Mutating services insert into `outbox_events` in the same transaction (event type,
  payload jsonb, tenant, aggregate id). Delivery is pull-based: the worker polls on
  `QUIK_WORKER_INTERVAL` and claims batches `FOR UPDATE SKIP LOCKED` — Postgres is the
  queue, no broker to run.
- The same worker tick runs the pluggable jobs (outbox fan-out, email/webhook delivery,
  digests, SLA warning/breach passes). Leader election is a
  `pg_advisory_lock`, so any replica count is safe.
- Browser realtime rides `pg_notify('qt_inbox', …)` issued next to each inbox insert:
  SSE handlers (`/api/v1/events/stream`) listen once per connection and filter frames
  to the calling user. Stateless-safe: any api replica can serve any user's stream.

## Search & AI

- Relational filters compiled from a small, validated filter DSL (never string concat):
  `internal/tickets/filter.go` parses the same query values for REST and MCP, and the
  repository (`SearchTickets`) compiles them to parameterized SQL with keyset cursors.
- Full text: `search_vector` and `comment_vector` tsvectors maintained by triggers —
  a generated column is impossible because `array_to_string` is STABLE — + GIN on each;
  ticket queries match `(search_vector || comment_vector) @@ websearch_to_tsquery
  ('simple', $1)` so multi-language tenants do not silently miss matches on a stopword
  dictionary. KB articles use the **english** dictionary (articles are authored prose,
  stemming wins); every query must match its column's dictionary — mixing them is how
  "cannot login" searches return nothing while the rows look obviously right.
- Semantic: embeddings live in one polymorphic store, `ai_embeddings` (tenant, entity
  kind + id, model, 1536-d `vector` + HNSW cosine index, `content_hash`), so a ticket
  and a KB article share a queue and an unchanged row is never re-embedded. The worker
  tick and `quikticket ai ingest` fill it; `ai_status` reports whether a provider is
  configured. **Every AI engine has a keyword twin** and uses it whenever no provider is
  wired: dedupe is trigram similarity `or` an **OR**-joined tsquery (the `simple` dict
  never stems, so AND-ing an entire title has miserable near-duplicate recall — OR +
  `ts_rank` ranks the twins top), triage is a transparent keyword classifier over the
  tenant's own vocabulary, summaries are extractive. That is not a demo trick: it is
  the tested, shipped fallback path (the entire AI test suite runs with no provider).

## API design

- `/api/v1/...`, JSON, `problem+json` errors, cursor pagination (`?cursor=&limit=`),
  `Idempotency-Key`, `ETag`/`If-Match` on aggregates, sparse fieldsets later.
- `Idempotency-Key` claims live in Postgres (`idempotency_keys`): the first request's
  response (≤64 KiB) is replayed for a duplicate key; an in-flight duplicate gets
  `409 request_in_progress`; 5xx results are released, never cached.
- Conditional writes: tickets serve `ETag: W/"vN"`; `If-Match` accepts `4` or
  `W/"v4"` — stale is `412 precondition_failed`, garbage is `400` (a typo'd
  precondition must not silently disable optimistic locking).
- Rate limits are per-process token buckets (per principal, per IP, per MCP caller —
  Redis is the K8s-day swap), plus a hard body cap. Documented per-instance.
- OpenAPI 3.1 (`internal/openapi/openapi.yaml`) is hand-maintained and validated in
  CI, served at `/api/v1/openapi.yaml`, and is the source of truth for the generated
  TS types (`web/src/lib/api/schema.d.ts`, `make openapi-gen`).

## MCP surface

- Endpoint `/mcp` (Streamable HTTP) with the same auth as REST; `quikticket mcp --stdio`
  for local desktop clients.
- Tools mirror the service layer exactly, so REST parity tests prove no tool can do
  something the token would not allow over REST.
- `tools/list` mirrors the caller's grants: the guard middleware keeps a lower-bound
  map of tool → permission and hides anything the token cannot execute. Lower-bound
  by design — hiding a callable tool would be the parity break; a guess that is too
  loose still fails at the service's own `authz.Require`.
- Resources: `qt://queues`, `qt://schema/tickets`, `qt://tickets/{ref}`,
  `qt://cmdb/ci/{ref}` — read paths through the same services, so visibility is
  identical to the matching tools.
- Prompts (`triage_checklist`, `post_incident_review`, `change_review`) embed live
  ticket/change briefings, so the agent gets context, not a blank template.
- Tool annotations mark read-only vs destructive; destructive tools require explicit
  `confirm: true`. Confirmations are argument-based rather than server-initiated
  elicitation on purpose: every client supports a flag, while elicitation fails
  silently where unsupported.
- Every `tools/call` is audited into `mcp_tool_calls` (tenant, actor, tool, ok,
  duration, error text) and rate-limited per caller. Argument payloads are not
  stored — the audit trail is operational data, not a ticket-content duplicate.

## Security

Argon2id passwords (OWASP-calibrated), argon2id-hashed token secrets are compared
constant-time, CSRF double-submit for cookie auth, strict CSP, HSTS in k8s, least-privilege
DB role for the app (no DDL at runtime; migrations use a separate role), outbound webhook
SSRF guards, concurrent-session cap, immutable hash-chained audit log. Password reset,
OIDC authorization-code SSO, and TOTP MFA (with replay protection) ship built-in behind
operator flags (`QUIK_PASSWORD_RESET`, `QUIK_OIDC_ENABLED`, `QUIK_MFA_ENABLED`), default
off until configured. See [docs/SECURITY.md](SECURITY.md) for the complete control matrix.

## Kubernetes model

- One namespace per environment: `qt-prod`, `qt-staging`, `qt-pr-<n>` (ephemeral).
- Deployments: `api` (HPA), `worker` (1–2 replicas, advisory-lock leader), `web`.
- Migrations as Helm pre-upgrade hook Job with its own DB role; `helm --wait`,
  automatic rollback on failure.
- Postgres via CloudNativePG (or managed PG), PgBouncer in transaction mode with
  statement timeout care, WAL-G backups.
- Ephemeral namespaces: one command/CI job creates namespace + dedicated DB + migrations
  + seed (fixture mode), smoke test, TTL teardown job removes it.
- Images: distroless, non-root, `readOnlyRootFilesystem`, distroless `ca-certificates`
  for outbound SMTP/LLM calls, seccomp RuntimeDefault, default-deny NetworkPolicy.
