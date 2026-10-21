# Changelog

All notable changes to quikticket are documented here. The format follows
[Keep a Changelog](https://keepachangelog.com/en/1.1.0/), and the project
adheres to [Semantic Versioning](https://semver.org/spec/v2.0.0.html).

## [Unreleased]

### Added

- **Open-source governance & licensing (`AGPL-3.0-only` + CLA)**: transitioned
  `LICENSE` to the GNU Affero General Public License v3.0, added
  [CONTRIBUTING.md](../CONTRIBUTING.md) with the Contributor License Agreement
  (CLA) and Trademark Policy, and added
  [CODE_OF_CONDUCT.md](../CODE_OF_CONDUCT.md).
- **Waves 1–5 Enterprise ITSM & Reliability Suite (147 MCP tools)**:
  - **Ticket merge, presence & productivity (`0027`–`0029`)**: isolated public vs.
    internal comment FTS vectors (`comment_vector` vs. `internal_comment_vector`);
    requester replies on `pending`/`resolved` auto-reopen to `in_progress` and
    resume SLA timers; priority escalations supersede active SLA timers and
    re-anchor; multi-header IMAP reply threading (`In-Reply-To`, `References`,
    `[INC-n]`), CC watcher intake, and MIME attachments; atomic `tickets.Merge`
    (`POST /tickets/{id}/merge` + `ticket_merge`); live agent presence heartbeats
    over SSE (`POST /tickets/{id}/presence` + `presence_heartbeat`) and comment
    collision detection (`409 collision_detected`); shared and personal macros
    with variable interpolation (`macro_*`, `ticket_apply_macro`); ticket
    checklists gating `resolved` transitions (`ticket_checklist_*`); and agent
    work-log time tracking (`ticket_time_*`) rolled into scorecards.
  - **Automations, routing simulation & explainability (`0030`)**: `on_update`
    and `scheduled` automation rules with loop-prevention ledger
    (`automation_runs`, max depth 3, condition negation checks), structured rule
    execution traces (`GET /tickets/{id}/explain` + `ticket_explain`), dry-run
    routing simulator (`POST /routing/simulate` + `routing_simulate`),
    restricted queues (`queues.restricted`), `sort=sla_due`, and visual
    `ConditionBuilder.svelte`.
  - **Monitoring alert deduplication, portal outage deflection, change freezes &
    ITAM custody (`0031`)**: inbound monitoring alert deduplication and
    auto-resolve (`POST /alerts/webhook`, `alerts_list`, `alert_ingest`,
    `alert_acknowledge`); requester portal live service-health and active major-
    incident banner (`GET /portal/status`, `service_status_list`) with one-click
    `"I'm affected too (+1)"` deflection (`POST /incidents/{ref}/affected`,
    `incident_mark_affected`); global and CI-scoped change freeze windows
    (`change_freeze_*`) blocking normal/standard changes while allowing
    emergency changes; and ITAM asset checkout/checkin custody chain
    (`asset_checkout`, `asset_checkin`, `asset_custody_list`) plus contract and
    software license management (`contract_*`, `license_*`).
  - **Identity & workflow authoring (`0023`–`0025`)**: operator-gated password
    reset (`QUIK_PASSWORD_RESET`), OIDC authorization-code login
    (`QUIK_OIDC_ENABLED`), TOTP MFA with replay protection (`QUIK_MFA_ENABLED`),
    server-backed saved views (`saved_view_*`), and live ticket workflow CRUD
    (`workflow_*`).

### Fixed

- **Quiet-hours deferrals woke people an hour early on DST nights.** The
  "when does quiet end" hop used +24 real hours to reach the next morning,
  which is not tomorrow's 07:00 on a 25-hour night. Calendar-day math now;
  the fall-back-night test fails on the old code (06:00 vs 07:00).

- **SLA due dates drifted by an hour on DST transition days.** Calendar
  intervals were materialized as midnight-plus-offset, which lies whenever the
  wall clock shifts under the day (fall-back days are 25 real hours, spring
  days 23). A Sunday-night P1 in `America/New_York` was promised 12:30 where
  the calendar said 13:30 — and vice versa in March. Instants are now built
  with the wall-clock constructor; new tests advance across both New York
  transitions, cross a transition-day boundary, and assert `Between` agrees
  with `Advance` on the same axis.
- **A few dozen SSE streams could starve the whole API.** Every
  `/events/stream` connection pins a pool connection for its lifetime;
  30 concurrent streams (one user's tabs, or one EventSource stuck in a
  reconnect loop) left zero connections for real queries — DB-backed requests
  timed out behind them. Concurrent streams are now capped per process
  (`QUIK_SSE_MAX_STREAMS`, default 10): streams over the cap get an honest
  `503 + Retry-After` and the browser reconnects by itself. Verified live:
  during a 24-stream flood exactly 10 hold and 14 are refused while the
  ticket list stays at 200/0.05 s (previously: timeout).
- **Attachment downloads echoed the client's upload content type verbatim** —
  an upload of `evil.png;type=text/html` was served back as `text/html` from
  the API origin. Downloaded content types that browsers would render
  (`text/html` family) are downgraded to `text/plain` at read time, and every
  download now carries `X-Content-Type-Options: nosniff`. Smoke checks both.
- **The audit CSV export was a spreadsheet formula-injection vector**: a
  token name or ticket title starting with `=` (or `+ - @ TAB CR`) would
  evaluate in an admin's Excel the moment they opened the export. Cells with
  those leads are now apostrophe-prefixed on write (OWASP mitigation), with a
  table test and a live smoke round-trip (`=HYPERLINK(evil)` token → export →
  `'=HYPERLINK`).
- **Three query-string shapes returned `500` instead of `400`**: a tampered
  audit cursor (`/audit?cursor=zzz`), a negative offset on the offset-style
  lists (`/cmdb/cis?offset=-3`, `/cmdb/assets`, `/changes`), and
  `?assignee=not-a-uuid` — all reached Postgres as failed `::uuid` or
  `LIMIT/OFFSET` casts. Cursors are validated where limits already were;
  offset-style paging now clamps uniformly in the repo layer (as API.md
  always claimed: bad limit ⇒ default, negative offset ⇒ first page) via a
  tested `clampPage`; uuid-shaped filters are rejected at parse time with a
  table test per surface, and four probes are smoke-checked.
- **A deployment that cannot reach its database lied about why.** With the
  identity store unreachable (pool exhaustion, DB blip), a caller holding a
  valid session was answered `401 session expired, sign in again` — measured
  at 12k+ such fake-401s during one starved window, each one nudging the web
  UI to log people out and hiding the real incident. A lookup that fails for
  reasons other than "no such credential" is now `503 auth_unavailable +
  Retry-After`, proven by a test whose store cannot answer at all.
- **`?owner=` on the changes and CMDB lists was the same uuid-cast bug,
  twice over: junk values 500'd at the `::uuid` cast, and `owner=me` — the
  convention the ticket filters already promised — 500'd too. `owner` now
  follows the tickets rule ("me" resolves to the caller, uuid passes, junk
  is a `400 invalid_filter`), table-tested and smoke-probed.
- **KB helpfulness votes were inflatable**: the endpoint was a bare   counter with no voter tracking — one account pushing five identical votes
  moved `helpful_yes` +5 (measured), and switching a yes to a no incremented
  both columns. Migration 0021 adds `kb_votes` (one row per article+voter);
  a repeated vote is now a no-op, a flip moves one unit, and every counter
  unit above the pre-fix baseline maps to a distinct voter. Pre-fix history
  stays as-is (it cannot be attributed after the fact) — noted in the migration.
- **No response ever carried a `Cache-Control` header** (measured):  personalized ticket/notification JSON and logged-in SSR pages were left  to heuristic caching — one misconfigured shared proxy away from leaking  one user's data to the next. Every `/api/v1` response and every web page  now says `no-store`; the OpenAPI spec deliberately keeps its public  `max-age=60` + ETag (the admin UI promises it), and the middleware order  makes handler-set cache headers win over the default. Header probes are  smoke-checked on both origins.
- **The mail loop that ends in a mailbox outage was one vacation responder
  away**: inbound mail had no auto-reply guard (an `Auto-Submitted:
  auto-replied` message happily opened a ticket) and outbound notices
  identified themselves as human mail. Notification → responder → ticket →
  notification, forever. Inbound now applies RFC 3834 heuristics before the
  ledger (case-insensitive `Auto-Submitted`, `X-Autoreply` family, and
  `Precedence: junk|bulk|auto-*`; `list` stays acceptable), and outbound
  carries `Auto-Submitted: auto-replied` + `Precedence: bulk` so receivers'
  loop guards drop us the same way. Parse table test + a DB test that bites
  on removing the guard (the "Out of office" mail becomes a ticket).
- **A NUL byte in a search box was a free 500**: `?q=%00` (and every
  other text filter) reached Postgres, which rejects NUL and invalid UTF-8
  mid-query — measured 500s on tickets, KB, CMDB and changes search, and
  on path refs like `/tickets/%00`. Such text can never match a stored
  value, so the router now refuses it at the edge with `400 invalid_text`
  (ahead of route auth, so even anonymous junk never reaches SQL) — the
  same citizenship the JSON body already enforced at decode. Overlong and
  truncated UTF-8 (`%c0%80`, `%f0%9f%80`) refused too; percent-legit
  queries (spaces, `+`) prove unharmed.
- **Catalog orders now close the paperwork they create**: each order's parent
  request ticket is created in `awaiting_approval`, moves to `in_progress`
  with approval, and is **closed** on reject or cancel — before, every
  rejected or cancelled order leaked a live `new` ticket onto the agent
  queue (reproduced sequentially, no race needed). Requester cancellation
  closes through a new first-class **withdraw** edge: `POST
  /tickets/{id}/withdraw` + `ticket_withdraw` MCP tool, hard-scoped to the
  ticket's own requester in `awaiting_approval` state (no new role
  permissions — it is an owner action, not a staff action).
  Withdrawals land in the tenant audit log as
  `ticket.transition` entries, exactly like staff moves.
- An order whose request ticket was withdrawn (or closed) can no
  longer be approved: approving a dead request used to fulfill it and
  spawn task tickets anyway. Rejection remains the cleanup path.
- **Approval decisions are serialized**: concurrent approve+reject used to
  let the losing transaction replay the winner's branch — measured, one
  catalog order was fulfilled **twice** (6 task tickets for 3 tasks) while
  the approver whose decision was silently swallowed got a 200. Decisions
  now lock their subject row first, so exactly one acts and the loser gets
  the honest 409 a late sequential decider already earned. Live race before/
  after: [200,200]+6 kids → [200,409]+0-3 kids, consistent order state.
- **The OpenAPI spec was missing 18 routes — whole shipped domains**:
  incidents, problems, on-call, and scorecards had never been written into
  `openapi.yaml`, while it is served live at `/api/v1/openapi.yaml` and
  generates the web client's types. The spec now round-trips clean against
  the router (bidirectional path diff = empty), passes the OpenAPI 3.1
  schema validator, declares every tag its operations use, and
  `schema.d.ts` was regenerated.


- **Concurrent ticket transitions could answer `404 ticket_not_found`.**
  `GetTicketForUpdate` locked through the wide projection (it joins
  `ticket_statuses ON st.name = t.status`); when the losing transaction's
  blocked `FOR UPDATE` re-checked the winner's committed row, the
  updated-status row no longer matched the join under the tenant RLS policies
  and Postgres silently returned zero rows — a plain double-take on one ticket
  read as "does not exist". The lock now runs as a narrow tickets-only
  statement and the row is re-read wide afterwards, so the loser gets the honest
  `422 transition_not_allowed`. Regression test: 20 real two-goroutine races.
- **Concurrent approval decisions returned `500`.** `RecordDecision` absorbed
  the unique violation on `(step_id, actor_id)` by catching the error and
  continuing — but a failed statement aborts the whole Postgres transaction,
  so every following statement died with 25P02. The insert is now
  `ON CONFLICT (step_id, actor_id) DO NOTHING`, making the documented
  "already decided: idempotent" semantics actually true. Regression test races
  approve-vs-approve and approve-vs-reject and still finishes the request.
- **Attachment upload was broken in the shipped Compose stack.** The distroless
  image never created `/var/lib/quikticket`, the named volume initialized
  root-owned, and the nonroot server hit `mkdir …: permission denied` →
  `500` on every upload. Nothing in smoke/e2e had ever sent real attachment
  bytes, so it shipped; smoke now uploads a file, lists it, downloads it, and
  compares SHA bytes on every run. The image creates the directory owned by
  nonroot and the compose volume persists it.
- **A non-uuid attachment id answered `500`** (raw `22P02` from the `::uuid`
  cast). Junk ids now read as `404 not_found` like every other id path; smoke
  asserts it.
- **Notification emails were randomly marked `skipped` on multi-process
  deployments.** Both `serve` and `worker` run the notification consumer and
  claim deliveries with `FOR UPDATE SKIP LOCKED`, but only the worker received
  `QUIK_SMTP_*` in compose — whatever the (correctly unconfigured) API claimed
  was permanently `skipped`. SMTP config moved to the shared env anchor so
  every claiming process shares one mailer truth.
- **A NUL byte in any JSON text field answered `500`** (raw or `\u0000`
  escaped — Postgres cannot store U+0000 and raised `22021` mid-transaction).
  `decodeJSON` now rejects NUL bodies at the boundary with `400 invalid_json`
  (RFC 8259 already calls raw NUL malformed), the tickets service maps `22021`
  to `ErrInvalid` for paths that still reach the database, and MCP tool
  results can no longer leak raw SQLSTATE strings to agents — they get
  "the server rejected the stored form of this input". Found by adversarial
  payload testing over both REST and MCP.

- Human-facing links (invitation emails/CLI prints, notification emails and
  inbox items) pointed at the API origin in Compose, where no HTML routes are
  served — following them returned `404 problem+json`. Compose now sets
  `QUIK_NOTIFY_BASE_URL` to the web origin (the knob already existed in config
  and `.env.example`; single-origin deployments keep inheriting
  `QUIK_PUBLIC_URL`), and `tenant create` prints the acceptance link from the
  same human-link base.
- `tenant create -prefix` implied the value prefixes ticket numbers; numbering
  is per ticket *type* (`INC-1001`, `REQ-…`) per tenant, and `ticket_prefix` is
  export/import metadata. CLI wording and ADMIN.md now state the truth.
- `ai ingest` aborted the whole backfill if a single tenant's pass failed; a
  tenant failing (or vanishing mid-pass) now logs and counts
  `failed` in the totals instead — same policy `EmbedOnce` already used.
  Found by the race-detector suite colliding with cross-package fixture
  cleanup on a fresh database.

### Removed

- **The `?snoozed=true` ticket filter was a door that opened nowhere**: the
  column, filter parse and SQL existed, but no service path, API, MCP tool,
  UI control, test, or doc ever set `snoozed_until` — the filter could only
  ever return empty. Read side removed (a future snooze feature will ship
  the door and its writer the same day; the migration column stays).

### Added

- **Comment bodies now carry a 64 KiB bound** (400 beyond): a
  300 KB comment was measured accepted with no ceiling, an easy
  row-bloat vector. Boundary test in the service suite; documented
  alongside the attachment limit in API.md.

### Changed

- Dependencies to latest stable: chi v5.4.0, goose v3.29.0, daisyUI 5.7.48.
  TypeScript stays at 6.0.3 — Kit 3 and svelte-check peer-cap at `^6`, so 7.0.2
  is not adopted until they support it.
- `scripts/loadtest.sh` pins `grafana/k6:2.3.0` instead of `:latest`.
- Landing page shows a module map instead of the (stale) day-by-day build plan.
- Shared `#lib/badges.ts` / `#lib/time.ts` replace per-page badge-tone maps;
  nav has active-page state (`aria-current`) and hover prefetch; the ticket
  sort header is screen-reader-announced (`aria-sort`); data lists use keyed
  `{#each}`; six unlabeled inputs gained `aria-label`.

### Fixed

- "Similar tickets" links on the ticket detail page pointed at
  `/tickets/undefined`: the frontend type declared a `number` field the API
  never returned (`ai.Hit` ships `id`). Links now route by ticket id.
- Ticket activity timeline: the list used daisyUI's `timeline` component
  without its required `timeline-*` children, which absolutely-positioned
  and clipped the entries. Replaced with a plain flex list; text renders
  fully (spotted while capturing the screenshot set).
- Added the screenshot set (`docs/screenshots/`),
  [docs/SCREENSHOTS.md](SCREENSHOTS.md), and the reproducible capture
  script `web/scripts/screenshots.mjs`.

## [1.0.0] — 2026-10-13

First release.

quikticket is an AI-first ITSM platform:
one Go 1.27 binary serving REST + MCP + worker, PostgreSQL 18 (pgvector),
SvelteKit 3 frontend. Every human-visible capability has an MCP tool twin, and
that parity is test-enforced, not aspirational.

### Core platform

- **Multi-tenancy from row one**: `tenant_id` on every business table, RLS
  backstop (`NOBYPASSRLS` app role, FORCE'd per-table policies, fail-closed
  tests + drift guard), invitations as the only account-creation path.
- **Configurable workflow engine**: per-tenant status/transition graphs with a
  guard-expression DSL; tickets, changes, problems, and catalog orders all
  ride it. ETag/If-Match optimistic locking, idempotent creates
  (`Idempotency-Key`), bulk operations with per-row verdicts, keyset-cursor
  pagination on the hot ticket list (no offset drift).
- **SLA engine**: business calendars + exceptions, policy matching with
  conditions, first-response/first-fix/resolution timers driven by a worker
  tick on a partial index; breach/warning fan-out; SLA reporting + recalc.
- **Routing & notifications**: groups, queues, routing rules, round-robin /
  skill-based assignment; inbox + email + HMAC-signed/slack/msteams webhooks;
  SSE realtime; per-user digest preferences.
- **Tamper-evident audit trail**: per-tenant sha256 hash chain with head +
  purge receipts, DB triggers refusing UPDATE/un-sanctioned DELETE, a verifier
  endpoint, retention purge jobs, CSV export.

### ITIL domains

- **CMDB**: CI types, typed relationship graph with blast-radius answers
  (`/cmdb/impact/{ref}`), recursive graph walk, services, maintenance windows,
  contracts, licenses, discovery reconciliation, and an asset inventory
  (tags/serials/status).
- **Change management**: full state machine (draft→assess→schedule→approve→
  implement→verify→review→closed/cancelled), multi-step approvals with
  delegation, conflict detection against maintenance windows, models &
  releases.
- **Problem management**: RCA fields (5-whys, fishbone, cause), known-error →
  KB links, major-incident declarations on incident tickets with a
  timestamped comms log and post-incident review.
- **Service catalog**: form-schema-driven request items, entitlements, orders
  through approval into fulfillment.
- **Knowledge base**: spaces, versioned articles with a review workflow,
  votes, dead-link sweep, FTS + semantic search with degradation to keyword
  when AI is off.
- **On-call**: rotations materialized into concrete shifts, "who is on call
  now", out-of-hours awareness for SLA clocks.
- **CSAT & scorecards**: ticket ratings plus per-agent aggregates (resolved,
  first-response/resolution averages, breaches, ratings) on a deterministic
  clock.
- **Email-in (IMAP)**: Message-ID ledger as idempotency key and audit,
  ticket creation through the normal service path, quarantine on poison
  messages.

### AI / MCP surface (the point of the product)

- **100 MCP tools** over Streamable HTTP (`/mcp`) and stdio — tickets, queues,
  SLA, CMDB, assets, change + approvals, problems, catalog, KB, AI helpers,
  on-call, notifications, reports, audit, bulk imports, tenant export,
  onboarding, feature flags. Resources (`qt://…`) and worked prompts
  (`triage_checklist`, `change_review`, `post_incident_review`).
- **Parity contract, machine-enforced**: every tool declares its REST twin
  (`parity.go`, verified against the live chi router), the full tool schema
  surface is golden-pinned, and every tool is guard-tested as multiple roles.
  `tools/list` shows only what the caller's token can execute.
- AI helpers (triage, similar tickets, summarize, semantic KB) run against any
  OpenAI-compatible provider with keyword fallbacks when none is configured.

### Bulk ops & configuration (Day 14)

- CSV **imports** (people → invitations only; tickets) with dry-run and
  per-row verdicts, byte-identical via REST and MCP.
- Whole-tenant **export** (GDPR/exit) with declared per-table caps, masking
  declarations, and honest exclusions in the payload itself.
- **Onboarding wizard** computed live from counts — no stored flag can lie.
- **Feature flags**: registry in code, per-tenant overrides in DB, gates
  enforced inside the gated services so REST and MCP refuse identically.

### Frontend

- SvelteKit 3 / Svelte 5 app: queues, ticket workspace (comments, activities,
  SLA panel, attachments, ratings), change/problem/catalog/KB/CMDB/on-call
  areas, admin (roles, workflow editor, calendars, imports, flags, audit +
  verify + exports, tokens/webhooks), onboarding wizard, SSE notification
  inbox.

### Performance & operations

- Load-tested (k6: search p95 < 150 ms at 500 VU on the honest ladder),
  chaos-drilled (worker SIGKILL mid-backlog → DB-proven recovery), backup +
  *restore-drilled*, load-balanced on Kubernetes via Helm (prod/staging/
  ephemeral-per-PR namespaces, kind for local).
- Day-14 `EXPLAIN` audit of the top 20 queries against 119k-ticket volume
  (`docs/PERF.md`, rerunnable `scripts/perf_audit.sh`), which found and fixed
  the citext trigram blind spot (CI search 121 ms → 0.66 ms).
- Observability: Prometheus `/metrics`, structured logs, in-binary health
  probes on distroless images.

### Security

Argon2id passwords + lockout + session caps, constant-time-hashed API tokens
with narrowing scopes, CSRF, CSP + HSTS, RLS, audit hash chain, SSRF-guarded
outbound webhooks, govulncheck + trivy CI gates. See `docs/SECURITY.md`.

### Known limitations (honest list)

- Test coverage ≈66.0% statements; the "every service ≥80%" checklist item is
  knowingly unchecked.
- No MFA, no OIDC SSO (post-MVP backlog at v1.0.0; subsequently shipped in post-GA behind `QUIK_MFA_ENABLED` and `QUIK_OIDC_ENABLED`).
- Rate limiting and idempotency state are per-process (Redis is the named
  swap for multi-replica).
- Slack/Teams webhook platforms are minimal payload shapers, not deep
  integrations.
- Attachments live on local disk behind a driver interface; S3 not shipped.
- Feature flags are per-tenant overrides only — no plan/tier bundles.

[1.1.0]: https://github.com/shaneburrell/quikticket/releases/tag/v1.1.0
[1.0.0]: https://github.com/shaneburrell/quikticket/releases/tag/v1.0.0
