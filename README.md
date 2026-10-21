# quikticket

An AI-first ITSM and enterprise service management platform, built as a single Go
service + PostgreSQL 18 + SvelteKit, with a first-class
[Model Context Protocol](https://modelcontextprotocol.io) surface so AI agents work the
same helpdesk humans do — with the same permissions and the same audit trail.

> Status: **v1.1.0** — the full enterprise ITSM suite is live:
> identity (sessions, scoped API tokens, optional OIDC SSO, TOTP MFA, password reset),
> tickets with a configurable workflow engine, atomic merge, live agent presence, macros,
> checklists, and time tracking, routing/queues + event/schedule automations with dry-run
> simulation and rule explainability, a real-time notification engine (in-app + email +
> webhooks + threaded IMAP email-in), an SLA engine with business calendars, a CMDB
> (typed CIs, relationship graph with blast-radius analysis, business services, ITAM asset
> custody ledger, software license allocations, discovery + reconciliation), change
> management (ITIL state machine, approval engine, conflict detection, freeze windows,
> models), problem management with major incidents, monitoring alert deduplication, and
> portal outage deflection, a request catalog, a versioned knowledge base, on-call rotas,
> CSAT scorecards, bulk import/export, onboarding and feature flags — plus an AI layer that
> degrades gracefully to keyword engines — all running end to end over REST, **147 MCP
> tools**, and web, with **no LLM key required**. Release notes: [docs/CHANGELOG.md](docs/CHANGELOG.md).

## UI tour

<table>
<tr>
<td width="50%"><img src="docs/screenshots/03-tickets.png" alt="Ticket queue with saved views, filters and bulk select" title="Ticket queue"></td>
<td width="50%"><img src="docs/screenshots/05-ticket.png" alt="Ticket detail with activity timeline, transitions and AI assist" title="Ticket detail"></td>
</tr>
<tr>
<td><img src="docs/screenshots/10-cmdb-graph.png" alt="CI relationship graph and blast radius" title="CMDB blast radius"></td>
<td><img src="docs/screenshots/15-reports.png" alt="Operations report with SLA, backlog and CSAT charts" title="Operations report"></td>
</tr>
</table>

Full tour with captions: [docs/SCREENSHOTS.md](docs/SCREENSHOTS.md) — every
image regenerates from the running Compose stack with
`cd web && node scripts/screenshots.mjs`.

## Why

Legacy enterprise service desks are powerful but heavy: browser automation, brittle REST
glue, and per-seat licensing are how teams integrate them with AI today. `quikticket`
inverts that: the MCP server is a first-class interface sharing the exact same service
and authorization layer as REST, the data model is one Postgres schema per deployment
(with tenant-scoped row-level security), and deployments are compact enough to run an
ephemeral Kubernetes namespace per pull request.

## Stack

| Layer | Choice |
|---|---|
| API + MCP + worker | Go 1.27, `chi`, `pgx/v5`, `goose` migrations, `modelcontextprotocol/go-sdk` v1.8 (spec 2026-07-28) |
| Database | PostgreSQL 18 (`pgvector/pgvector:pg18`), FTS + GIN, `uuidv7()`, RLS, `LISTEN/NOTIFY` |
| Web | SvelteKit 3 + Svelte 5 (runes) + Tailwind 4 + daisyUI 5, `adapter-node` |
| Local runtime | Docker Compose (api, worker, web, db, mailpit, optional Adminer) |
| Production | Kubernetes namespaces via Helm (prod, staging, ephemeral per PR) |

## Quick start

```sh
cp .env.example .env          # optional: every default already works locally
docker compose up --build -d
```

Then:

| URL | What |
|---|---|
| http://localhost:3000 | SvelteKit app (sign in, overview, admin → API tokens) |
| http://localhost:8090/healthz | liveness |
| http://localhost:8090/readyz | readiness (Postgres) |
| http://localhost:8090/version | build info |
| http://localhost:8090/metrics | Prometheus |
| http://localhost:8090/mcp | MCP Streamable HTTP endpoint |
| http://localhost:8090/api/v1/openapi.yaml | OpenAPI 3.1 contract for every endpoint |
| http://localhost:8081 | Adminer (start with `docker compose --profile tools up -d dbui`) |

Smoke test everything at once:

```sh
make smoke
```

Tear down (including data): `make clean`.

## Without Docker

```sh
make build                      # bin/quikticket
make run                        # expects the compose DB on localhost:5433
bin/quikticket doctor           # config + connectivity + seed status
bin/quikticket migrate up
bin/quikticket seed
```

## Accounts and sign-in

Compose seeds a `demo` tenant with four users (password `ChangeMe!23`, override with
`QUIK_BOOTSTRAP_*_PASSWORD` in `.env`):

| User | Role | Can do |
|---|---|---|
| `admin@demo.local` | admin | everything, including minting API tokens |
| `manager@demo.local` | manager | reporting, SLA/workflow config, the CAB seat — approves changes |
| `agent@demo.local` | agent | work tickets, CMDB, knowledge |
| `requester@demo.local` | requester | raise and follow their own tickets |

Sign in at http://localhost:3000/login. Sessions are HttpOnly cookies with a separate
double-submit CSRF token; `internal/authz` resolves role → permissions once per request
and REST and MCP share that single path. Optional identity flows — password reset
(`QUIK_PASSWORD_RESET`), OIDC authorization-code login (`QUIK_OIDC_ENABLED`), and TOTP
multi-factor authentication with replay protection (`QUIK_MFA_ENABLED`) — ship built-in
and can be enabled via environment variables. Role details, including custom role
overrides, live in [docs/ARCHITECTURE.md](docs/ARCHITECTURE.md).

API tokens (for MCP, scripts, and integrations) are minted at **Admin → API tokens** in
the web UI or with `POST /api/v1/tokens`. They look like `qt_<secret>`, are stored only
as an argon2id hash, record last use, can expire, and carry scopes that *narrow* — never
widen — the owning user's role. Revoking takes effect on the next request.

## Tickets, collaboration & agent productivity

Three workflow types ship enabled (incident `INC-`, service_request `REQ-`,
problem `PRB-`), each with states, guarded transitions and custom fields — all
tenant-editable rows (and editable live via `/api/v1/ticket-workflow/*`), not hardcoded.
Priority comes from an ITIL impact × urgency matrix (also tenant-configurable via
`tenants.settings`). Requests follow the workflow (there is no way to bypass guards),
carry optimistic locking (`version` / `If-Match`, HTTP 409/412 on lost updates), public
replies + internal work notes (indexed in isolated FTS vectors so requesters can never
probe internal notes), an immutable timeline, links, watchers, and attachments (25 MiB,
content-addressed storage driver).

Customer replies on `pending` or `resolved` tickets automatically reopen the ticket to
`in_progress` and resume SLA timers. Duplicate tickets can be atomically folded via
`POST /api/v1/tickets/{id}/merge` (preserving comments, attachments, watchers, CIs, and
redirecting future email thread replies). Live agent presence (`viewing` / `typing` over
SSE) and optimistic comment collision guards (`expected_version` / `last_comment_id` →
`409 collision_detected`) prevent double-replies. Agents also get shared and personal
**macros** with safe `{{ticket.*}}` variable interpolation, required **checklists** that
gate resolution until completed, **time tracking** (`minutes_logged` / `billable_minutes`
rolled into scorecards), and server-backed **saved views**.

Staff (`tickets:read_all`) see every ticket (unless a ticket sits in a `restricted`
queue, which limits visibility to group members, assignee, and requester); requesters see
only their own — a foreign id reads as 404, never 403, so ids cannot be probed.

| Endpoint | |
|---|---|
| `GET /api/v1/ticket-schema` · `POST/DELETE /api/v1/ticket-workflow/*` | types, statuses, transitions, fields, and live workflow CRUD |
| `GET /api/v1/tickets` | filter + search DSL: `q`, `status`, `priority`, `type`, `tag`, `assignee=me\|none`, `requester`, `open`, date ranges, `sort` (incl. `sla_due`)/`dir`, keyset `cursor` |
| `POST /api/v1/tickets` | create (optional opening comment, tags, custom fields, `Idempotency-Key`) |
| `GET/PATCH /api/v1/tickets/{id}` | read (with `can_transition_to`) / patch with optimistic lock |
| `GET /api/v1/tickets/{id}/transitions` · `POST .../transition` · `POST .../withdraw` | inspect moves, guarded transition, or requester withdrawal |
| `POST /api/v1/tickets/{id}/merge` | atomic duplicate merge with comment/attachment/watcher provenance |
| `POST /api/v1/tickets/{id}/comments` · `POST .../presence` | public reply or internal work note (with collision guard) + live presence heartbeat |
| `GET/POST /api/v1/tickets/{id}/checklist` · `PATCH .../checklist/{item}` | task checklists (incomplete required items block `resolved`) |
| `GET/POST /api/v1/tickets/{id}/time` | agent work-log and billable time entries |
| `GET/POST/DELETE /api/v1/macros` · `POST /api/v1/tickets/{id}/macro` | shared/personal macros with variable interpolation and dry-run preview |
| `GET/POST/DELETE /api/v1/saved-views` | server-backed saved filter views |
| `GET /api/v1/tickets/{id}/activities` · `GET .../explain` | audit timeline + structured routing/SLA/automation rule execution trace |
| `POST /api/v1/tickets/bulk` · `GET /api/v1/tickets/queue` | bulk operations (≤100 ids, per-row verdicts) + personal queue buckets |
| `POST/GET /api/v1/tickets/{id}/attachments` · `GET /api/v1/attachments/{id}` | raw-body upload, list, download |

## Routing, automations & notifications

Work finds its owner: ordered **routing rules** evaluate a ticket snapshot against the
same guard DSL the workflow uses, then stamp queue, owning group, assignee (round-robin,
least-loaded, group lead, or anchored on-call rotation), priority, category and custom
fields. Rules run inside the create transaction — a routed ticket is committed routed,
with no reconciler lag. Beyond create-time routing, **automation rules** (`on_update` and
`scheduled` worker sweeps) run lifecycle actions with mandatory loop guards (max depth 3,
`automation_runs` idempotency ledger, and condition negation checks). Admins can dry-run
any payload via `POST /api/v1/routing/simulate` and inspect why a ticket was routed or
escalated via `GET /api/v1/tickets/{id}/explain`.

| Endpoint | |
|---|---|
| `GET/POST/PUT /api/v1/groups` · `GET /api/v1/groups/workload` | teams, members, per-person open load |
| `GET/PUT/DELETE /api/v1/queues/{name}` | work queues (including `restricted` access control) with live open counts |
| `GET/POST/PUT/DELETE /api/v1/routing-rules` · `POST /api/v1/routing/simulate` | create-time rulebook + dry-run routing simulator |
| `GET/POST/DELETE /api/v1/automations` | `on_update` and `scheduled` automation rules with loop-safe execution traces |
| `GET/PUT /api/v1/webhooks` | outbound HMAC-signed, Slack, and Microsoft Teams webhook endpoints |
| `GET /api/v1/notifications` · `POST /api/v1/notifications/{id}/read` · `.../read-all` | the personal inbox |
| `GET/PUT /api/v1/notifications/prefs` | channels, digest rhythm, quiet hours, per-event mutes |
| `GET /api/v1/events/stream` | SSE: live inbox, entity invalidation, and agent presence (`LISTEN` on Postgres) |

Every ticket event fans out to watchers, requester and assignee (never the actor themself),
lands in the in-app inbox, and rides the channels each user chose: instant email, one
daily digest, quiet hours that defer but never drop, and HMAC-SHA256 signed webhooks.
Outbound emails carry deterministic `Message-ID` and `References` headers; the `emailin`
IMAP gateway threads replies back onto existing tickets via `In-Reply-To`, `References`,
or `[INC-123]` subject tokens (following `merged_into_id` when merged), strips quoted
history, enrolls CC'd tenant members as watchers, ingests MIME attachments, and records
every message in the `email_ingestions` ledger.

## SLA

Deadlines are data, not promises. **Policies** carry the same guard DSL as routing rules
plus three targets — first response, first fix, resolution — in minutes, optionally on a
**business calendar** (working hours per weekday, timezone-aware, with holiday `off` and
opened-rest-day `work` exceptions). The first active policy that matches a ticket owns its
timers; a timer stores an anchor and a calendar-advanced `due_at` rather than counting, so
a worker crash cannot make it drift. A `pending` status (or any status a policy names)
pauses the timer by freezing the calendar-time budget; resuming re-anchors from now,
keeping pause/resume exact across weekends, lunch breaks, and DST transitions. Escalating
a ticket's priority (`P3 → P1`) supersedes active timers and recalculates due dates from
`created_at` minus paused time on the new policy's calendar.

| Endpoint | |
|---|---|
| `GET/PUT/DELETE /api/v1/sla/policies/{name}` | the policy book, evaluation order included |
| `GET/PUT/DELETE /api/v1/sla/calendars/{name}` | working hours + day exceptions |
| `GET /api/v1/tickets/{id}/sla` | live timers for one ticket: state, remaining, breach stamps |
| `GET /api/v1/sla/timers` | the live board: running timers, breached first |
| `GET /api/v1/sla/report` | attainment %, breach reasons, aging buckets |
| `POST /api/v1/sla/recalc` | rebuild timers for open tickets after policy edits (also `quikticket sla recompute`) |

## CMDB & IT Asset Management (ITAM)

The registry is a graph: **configuration items** (typed by `ci_types` — fixed classes,
tenant-owned taxonomy, optional `parent_id` hierarchy) connected by five kinds of
relationship, read forward: `web-01 runs_on db-host01`, `portal-app depends_on postgres-primary`.
**Blast radius** walks those edges backwards: ask "what breaks if postgres-primary dies?"
and the answer is every CI structurally resting on it (depth 1 consumers, then their
consumers), with `connects_to` showing up as *degraded* rather than *broken* and never
cascading past a soft hop. Business services hang off the graph as the revenue-shaped
roots, carrying owner, criticality and an SLA policy; maintenance windows scope per CI
and shadow everything depending on it. The ITAM ledger (assets with check-out/check-in
custody history, contracts, and software licenses with seat allocations) tracks hardware
and software lifecycle state, custody audit trails, and cost.

| Endpoint | |
|---|---|
| `GET/PUT/DELETE /api/v1/cmdb/types/{name}` | the taxonomy: type names + classes |
| `GET/POST /api/v1/cmdb/cis` · `GET/PATCH/DELETE /api/v1/cmdb/cis/{ref}` | the registry; `{ref}` is name, id or sys_id |
| `POST /api/v1/cmdb/relationships` · `DELETE .../relationships/{id}` | graph edges; structural cycles are rejected |
| `GET /api/v1/cmdb/impact/{ref}?direction=impacts` | the blast radius: depth, via, breaks/degraded |
| `GET /api/v1/cmdb/graph` · `/cmdb/services` | full bounded map + business services |
| `PUT/DELETE /api/v1/cmdb/windows/{name}` · `GET /cmdb/cis/{ref}/windows` | maintenance plan + "what shadows this CI now" |
| `PUT /api/v1/cmdb/assets/{tag}` · `POST .../checkout` · `POST .../checkin` · `GET .../custody` | asset ledger + custody chain |
| `PUT /api/v1/cmdb/contracts/{number}` · `PUT /api/v1/cmdb/licenses/{name}` | vendor contracts + software license seat tracking |
| `POST /api/v1/discovery/inventory` · `GET /discovery/reconciliation` | agent upserts by `sys_id` (`cmdb:sync`), stale-CI report |
| `POST /api/v1/cmdb/cis/{ref}/merge` | duplicate merge: edges, links, services, changes, and assets re-point at the survivor |
| `GET/POST/DELETE /api/v1/tickets/{id}/cis` | incident ↔ CI, powering "what tickets hurt this box" |

## Change management

A change is an ITIL state machine — `draft → assess → schedule → approve → implement →
verify → review → closed` (plus `cancelled`) — where guards enforce safety: a change
can't be **submitted** without an implementation and backout plan, can't **implement**
without an approved request (or a pre-approved standard model), and can't **close**
without a post-implementation review note. Approval requests are a generic, entity-typed
engine — sequential steps, a candidate is a named user **or** a role (expanded to members
at decision time), any single rejection vetoes the whole request, and self-approval is
prevented when other candidates exist (while auto-skipping if the requester is a step's
sole candidate).

Scheduling runs a **conflict scan** across the CMDB graph (1 hop in both directions) for
overlapping maintenance windows and scheduled changes, and checks **change freeze
windows** (`change_freeze_windows`, either tenant-wide or CI/service-scoped) which can
warn or block normal/standard changes during blackout periods while allowing emergency
changes through.

| Endpoint | |
|---|---|
| `GET/POST /api/v1/changes` · `GET/PATCH/DELETE /api/v1/changes/{ref}` | the register; `{ref}` is a `CHG-` number or id |
| `POST /api/v1/changes/{ref}/submit` | assess/schedule → approve, building the approval steps |
| `POST /api/v1/changes/{ref}/transition` | move the state machine (`{to}`, plus schedule window / review notes) |
| `POST /api/v1/changes/{ref}/approve` · `/reject` | decide the active step (candidates only; reject vetoes) |
| `GET /api/v1/changes/{ref}/approvals` · `/conflicts` · `/audit` | the paper trail |
| `GET /api/v1/approvals/pending` | the signed-in user's CAB queue (steps awaiting them) |
| `GET/POST/DELETE /api/v1/change-freezes` | global or CI-scoped change freeze blackout windows |
| `GET/PUT/DELETE /api/v1/change-models/{name}` · `/releases/{name}` | standard templates (risk caps) + release trains |

## Problem management, major incidents & alert deduplication

Problems (`PRB-`) track root-cause analysis (`new → assess → investigate → fix →
known_error → closed`) with structured **5-Whys** and **Fishbone** diagrams, linked
incidents, and promotion to **Known Error** KB articles. Major incidents are declared on
incident tickets with a dedicated commander, a timestamped stakeholder/public comms log,
and a post-incident review (PIR).

Inbound monitoring webhooks (`POST /api/v1/alerts/webhook` or `/api/v1/alerts/ingest`)
deduplicate alert storms by `(tenant_id, source, fingerprint)` — incrementing occurrence
counts, linking or opening a single incident, and auto-resolving when a clear signal
arrives. Active major incidents and degraded business services surface on `/portal` as a
live outage banner (`GET /api/v1/portal/status`) with a one-click **"I'm affected too
(+1)"** deflection button (`POST /api/v1/incidents/{ref}/affected`).

| Endpoint | |
|---|---|
| `GET/POST/PATCH /api/v1/problems[/{ref}]` | problem register, RCA fields, guarded state transitions |
| `POST /api/v1/problems/{ref}/whys` · `PUT .../fishbone` · `PUT .../known-error` | 5-Whys, Fishbone diagram, Known Error KB link |
| `GET/POST /api/v1/incidents` · `POST /api/v1/incidents/{ref}/{comms,resolve,pir,affected}` | major incident declarations, comms log, PIR, requester "+1 affected" |
| `GET /api/v1/alerts` · `POST /api/v1/alerts/{ingest,webhook}` · `POST /api/v1/alerts/{id}/acknowledge` | monitoring alert deduplication & auto-resolve |
| `GET /api/v1/portal/status` | live service health & active outage banner for the requester portal |

## Request catalog

The catalog is where requesters shop: `catalog_items` carry a **JSON Schema subset** as
their intake form (strings, enums, numbers, booleans — validated server-side), an
entitlement list (`role`/`group`/`manager` grants; empty means everyone), a price, and a
fulfillment task template. An order is a cart of lines with a shared business reason
(`ORD-1001+`) and reuses the approval engine when any line requires approval. Fulfillment
materializes one child ticket per task linked `parent_of` to the parent REQ ticket (or
generates a change from a `change_model`).

| Endpoint | |
|---|---|
| `GET /api/v1/catalog` | categories + items, each with an `entitled` flag for the caller |
| `PUT/DELETE /api/v1/catalog/categories/{name}` · `/items/{name}` | merchandising (`catalog:manage`) |
| `POST /api/v1/catalog/orders` | `{reason, items:[{item, quantity, form_data}]}` |
| `GET /api/v1/catalog/orders[/{ref}]` · `?mine=true` | search + detail (`ORD-` number or id) |
| `POST /api/v1/catalog/orders/{ref}/approve` · `/reject` · `/cancel` | decision (candidates only) and withdrawal |
| `GET /api/v1/catalog/orders/{ref}/audit` | order history |

## Knowledge base

`kb_spaces` hold versioned articles with an ITIL review workflow —
`draft → in_review → approved → published → archived` — where `kb:write` gets you to
`in_review` and only `kb:publish` holders wave articles through. Every edit records a
version (title, body, editor, change note); views and one-per-user helpfulness votes
accumulate on the article. Search is full-text (english dictionary) plus optional
semantic ranking when AI is configured; private spaces are staff-only, and requesters see
published articles in public spaces only.

| Endpoint | |
|---|---|
| `GET/PUT /api/v1/kb/spaces[/{name}]` | list + create/update spaces |
| `GET /api/v1/kb/articles` | `q`, `space`, `ci`, `semantic=true` filters |
| `POST/PATCH /api/v1/kb/articles[/{ref}]` | create + edit (each edit = new version) |
| `POST /api/v1/kb/articles/{ref}/transition` | the workflow walk (`{to: in_review\|approved\|published\|archived\|draft}`) |
| `GET .../versions` · `POST .../vote` · `GET /kb/dead-links` · `GET /kb/suggest?text=` | history, feedback, hygiene, "resolve with this article" |

## AI assist

An OpenAI-compatible endpoint (`QUIK_LLM_BASE_URL` + `QUIK_LLM_API_KEY`) turns the AI
layer on: embeddings (`text-embedding-3-small`, 1536-d, pgvector HNSW) and chat
(`gpt-5-mini`) via plain HTTP — no SDK dependency. A worker tick embeds tickets and
published articles whose `content_hash` changed; `quikticket ai ingest` backfills.

**Everything works with no LLM key configured.** Every engine has a transparent keyword
twin: dedupe via trigram similarity **or** an OR-tsquery over the title, keyword triage
over the tenant's own vocabulary, and extractive summaries. `ai_status` reports honestly
which engine is active, and the `ai_suggestions` feature flag acts as a per-tenant kill
switch across REST, MCP, and background embedding jobs.

| Endpoint | |
|---|---|
| `GET /api/v1/ai/status` | provider availability + engines in use |
| `GET /api/v1/ai/triage/{ticket}` | type/category/CI/priority suggestions + duplicate hint (read-only — suggestions, never applied) |
| `GET /api/v1/ai/similar/{ticket}` | nearest tickets (vector when configured, keyword otherwise) |
| `GET /api/v1/ai/summary/{ticket}` | the state of play in one paragraph (respects internal-note visibility) |

## MCP

The MCP endpoint speaks Streamable HTTP (protocol `2026-07-28`, stateful sessions) and
shares the REST permission model: a tool call runs the same service method with the same
`authz.Require` check, so an agent can never do more over MCP than over REST.

Point any MCP client at it. With a token (recommended, and required when
`QUIK_MCP_REQUIRE_TOKEN=true`):

```json
{
  "mcpServers": {
    "quikticket": {
      "url": "http://localhost:8090/mcp",
      "headers": { "Authorization": "Bearer qt_...." }
    }
  }
}
```

Desktop clients that only speak stdio get the same tools over a pipe:

```sh
bin/quikticket mcp --stdio --token qt_...     # or QUIK_MCP_TOKEN=qt_...
```

**147 tools** cover every domain: tickets (including merge, withdraw, macros, checklists,
time tracking, presence, explainability, and saved views), workflow authoring, queues,
routing simulation, automations, notifications, SLA, CMDB, ITAM asset custody and
licenses, change/CAB and freeze windows, problems, major incidents, monitoring alerts and
portal status, the service catalog, the knowledge base, on-call, reports and scorecards,
audit verification, bulk import/export, onboarding, feature flags, and AI helpers. Moves
that end a ticket's life (resolve/close/cancel/fulfil) require `confirm: true`, bulk caps
at 100 ids with per-row results, and there is no ticket delete: an agent must not be able
to erase history. `tools/list` shows only what the presented token can actually execute,
and every call is rate-limited and audited. Beyond tools the server offers **resources**
(`qt://queues`, `qt://schema/tickets`, `qt://tickets/{ref}`, `qt://cmdb/ci/{ref}`) and
**prompts** with live briefings baked in (`triage_checklist`, `post_incident_review`,
`change_review`). Full guide: [docs/MCP.md](docs/MCP.md).

## Layout

```
cmd/quikticket        one binary: serve | worker | mcp | migrate | seed | tenant | sla | ai | doctor | probe
internal/
  config              QUIK_* environment config
  db                  pool + embedded goose migrations + tx/tenant helpers
  repo                all SQL lives here
  authn               argon2id passwords, login lockout, sessions, API tokens, invites, reset, OIDC, TOTP MFA
  authz               the one permission model (roles → permissions → scopes) REST + MCP share
  tickets             ticket domain: workflow engine, merge, macros, checklists, time logs, presence, filters
  routing             groups, queues, routing rulebook, automations, dry-run simulator, assignment strategies
  sla                 business calendars, policy matching, timer engine, escalation
  cmdb                CI graph, blast-radius analysis, discovery, ITAM asset custody, contracts, licenses
  change              ITIL state machine, generic approval engine, conflict scan, freeze windows
  problem             problem RCA (5-whys/fishbone), major incidents, alert deduplication, portal status
  catalog             request catalog, JSON-Schema forms, entitlements, fulfillment
  kb                  versioned knowledge base, review workflow, FTS + semantic search
  ai                  OpenAI-compatible provider + deterministic keyword twins
  notify              inbox, digests, quiet hours, email/webhook delivery, SSE hub, inbound parse
  emailin             threaded IMAP poller + Message-ID idempotency ledger
  oncall              rotations + shift coverage
  reports             operational summary + agent scorecards
  audit               tamper-evident SHA-256 hash chain + CSV export
  imports / export    CSV bulk import (dry-runnable) + 40-slice GDPR tenant export
  onboarding          live count-driven setup checklist
  features            code-registered feature flags with per-tenant overrides
  httpapi             chi router, middleware, handlers, problem+json, Prometheus
  mcpsrv              147 MCP tools (Streamable HTTP + stdio), parity map, guard matrix
  worker              background jobs, Postgres advisory-lock leader
  seed                demo tenant + rich sample dataset
web/                  SvelteKit 3 frontend (Svelte 5 runes, Tailwind 4, daisyUI 5)
docs/                 ARCHITECTURE, MCP, API, ADMIN, SECURITY, PERF, LOAD,
                      RUNBOOK, DEPLOY_K8S, CHANGELOG, SCREENSHOTS, PLAN
charts/quikticket     Helm chart (prod/staging/ephemeral namespaces)
```

## Configuration

All configuration is environment-driven (`QUIK_*`); see [.env.example](.env.example).
The binary refuses to start in `QUIK_ENV=prod` with a development session secret or a
non-HTTPS public URL.

## Development

```sh
make help          # list all targets
make ci            # fmt, vet, lint, web-check, test -race, build
make web-dev       # Vite dev server (proxies /api and /mcp to :8090)
make psql          # psql inside the database container
```

## Documentation

- [docs/ARCHITECTURE.md](docs/ARCHITECTURE.md) — system design, data model, and domain invariants
- [docs/MCP.md](docs/MCP.md) — the 147-tool agent surface and its parity contract
- [docs/API.md](docs/API.md) — REST conventions, auth, pagination, endpoint map
- [docs/ADMIN.md](docs/ADMIN.md) — operator + first-admin guide
- [docs/SECURITY.md](docs/SECURITY.md) — security architecture, controls, and reporting
- [docs/PERF.md](docs/PERF.md) / [docs/LOAD.md](docs/LOAD.md) — measured query plans and load ladder
- [docs/RUNBOOK.md](docs/RUNBOOK.md) / [docs/DEPLOY_K8S.md](docs/DEPLOY_K8S.md) — day-2 operations and Kubernetes deployment
- [docs/SCREENSHOTS.md](docs/SCREENSHOTS.md) — UI tour (regenerable from the compose stack)
- [docs/CHANGELOG.md](docs/CHANGELOG.md) — release notes
- [CONTRIBUTING.md](CONTRIBUTING.md) — contributor workflow, CLA, and trademark policy
- [CODE_OF_CONDUCT.md](CODE_OF_CONDUCT.md) — community standards

## License

Licensed under the **GNU Affero General Public License v3.0 (AGPL-3.0-only)** — see
[LICENSE](LICENSE).

All contributions are subject to the Contributor License Agreement (CLA) and Trademark
Policy in [CONTRIBUTING.md](CONTRIBUTING.md). Commercial licensing (for proprietary
deployments or managed SaaS offerings without AGPLv3 source-disclosure obligations) is
available from the copyright holder (`Shane Burrell`) upon request.
