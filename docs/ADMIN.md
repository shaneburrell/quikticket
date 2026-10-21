# quikticket Administrator Guide

Who this is for: the person who runs the stack and the first admin inside a
tenant. Operational depth (backups, drills, env vars, K8s) lives in
[RUNBOOK.md](RUNBOOK.md) and [DEPLOY_K8S.md](DEPLOY_K8S.md); this document is
the product-operator tour.

## First tenant on a new install

```sh
docker compose up --build -d        # api :8090, web :3000, db, mailpit, worker
docker compose exec api seed        # demo tenant (optional, dev/demo stacks)
```

For a **real** tenant there is no signup page — accounts are created by
invitation, and the first tenant is bootstrapped by the operator on the
server:

```sh
quikticket tenant create -slug acme -name "Acme Corp" -admin-email it@acme.example -prefix ACM
```

That creates the tenant, its built-in role set and default workflow, and an
**invitation** for the admin email (printed / emailed). `-prefix` records the
tenant's `ticket_prefix` (used by tenant export/import metadata); ticket
numbers themselves carry **per-type prefixes** — the first incident in a fresh
tenant is `INC-1001` regardless of tenant. The human opens `/accept-invite`,
sets their own password (minimum 10 characters, argon2id-stored), and lands on
the **onboarding wizard** — first-admin-only behavior; everyone else goes home.

## The onboarding wizard (`/onboarding`)

A live checklist, not a survey: every item is computed from COUNT probes on
every read, so it cannot lie and there is no "wizard completed" flag anywhere
in the database. Required items: people invited, at least one queue, an SLA
policy (a calendar alone does not light it — the audit test proves that).
Optional: CI types, KB article, on-call rota. The wizard embeds the bulk
import panel, because most tenants have a spreadsheet ready.

## Bulk import (Admin → Import, or the wizard)

Two CSV flows — preview before commit is one round trip (the textarea is
server-valued; the preview echoes the same text back on commit):

- **People CSV** creates **invitations only**, never accounts. Columns:
  `email,display_name,role` (requester/agent/manager/admin). People set their
  own passwords at `/accept-invite`.
- **Ticket CSV** creates real tickets through the normal create path
  (`source='import'`): `title,type,priority,requester_email,body`.

Both support `?dry_run` (the preview button uses it), report per-row verdicts,
and cap at 500 rows. The same endpoints eat raw `text/csv`, so curl and agents
use the identical path — see `scripts/mcp-demo.sh` for the MCP twin
(`users_import`, `tickets_import`).

## Admin UI tabs

`/admin` is tabbed: `roles`, `workflow`, `calendars`, `import`, `flags`,
`audit`, `api`.

| tab | what you do there |
|---|---|
| roles | role list with permission matrix per membership; built-ins are read-only |
| workflow | the ticket workflow editor: statuses, transitions, guard expressions per tenant/type — saved definitions are what the transition engine evaluates |
| calendars | SLA calendars + exceptions, SLA policies (first response / fix / resolution targets and match conditions) |
| import | the CSV panels described above |
| flags | feature flags with live toggles (`PUT /features/{key}`) — see below |
| audit | the hash-chained trail: filter, **Verify chain** (recomputes prev_hash→row_hash across the tenant), CSV export, and the **whole-tenant export** card (JSON bundle, declared 5k-per-table caps and masking in the payload itself) |
| api | token mint/rotate/revoke + webhook endpoints (generic HMAC-signed, slack, msteams) |

## Automations, simulator, freeze windows & alert intake

Beyond `/admin`, day-to-day operational rules and guardrails live in their domain
workbenches:

- **Routing simulator & automations (`/queues`)**:
  - **Dry-run simulator** (`POST /api/v1/routing/simulate`): test a candidate
    ticket payload against the active routing rulebook before saving changes,
    inspecting which rules matched and what queue/group/assignee/priority they
    would stamp.
  - **Automations** (`GET/POST/DELETE /api/v1/automations`): configure
    event-driven (`on_update`) and time-driven (`scheduled`) lifecycle rules
    using the visual `ConditionBuilder`. Loop protection is enforced
    automatically (max recursion depth 3, `automation_runs` idempotency ledger,
    and negation checks).
  - **Restricted queues**: mark sensitive queues (e.g., Security or HR) as
    `restricted` so only members of the owning group, the assignee, or the
    requester can view tickets in that queue.
- **Macros, checklists & saved views (`/tickets`)**:
  - Create shared (`tickets:assign` + `routing:manage`) or personal macros with
    `{{ticket.number}}`, `{{requester.name}}`, and field actions, invoked via
    `/` in the ticket comment composer or `POST /api/v1/tickets/{id}/macro`.
  - Add required checklist items to tickets (`POST /api/v1/tickets/{id}/checklist`)
    to gate `resolved` transitions until every required item is checked off.
- **Change freeze windows (`/changes`)**:
  - Define global (`scope_ci_ids = '{}'`) or CI/service-scoped blackout windows
    (`POST /api/v1/change-freezes`) with `warn` or `block` enforcement. Blocked
    windows reject normal and standard changes during the freeze while allowing
    `emergency` changes through.
- **Monitoring alert webhooks & portal banner (`/incidents` & `/portal`)**:
  - Point Prometheus Alertmanager or monitoring webhooks at
    `POST /api/v1/alerts/webhook` (or `/api/v1/alerts/ingest`): alerts deduplicate
    by `(source, fingerprint)`, increment occurrence counts, link or create a
    single incident, and auto-resolve when a `resolved` status arrives.
  - Active major incidents and degraded business services automatically appear
    on `/portal` (`GET /api/v1/portal/status`) with a one-click **"I'm affected
    too (+1)"** button so employees subscribe to updates instead of opening
    duplicate tickets.
- **Identity flags (`.env` / deployment config)**:
  - Enable password reset (`QUIK_PASSWORD_RESET=true`), OIDC SSO
    (`QUIK_OIDC_ENABLED=true` + `QUIK_OIDC_*`), or TOTP MFA
    (`QUIK_MFA_ENABLED=true`) when your mail relay or identity provider is
    configured.

## Feature flags

The registry of what *can* be toggled lives in code (each flag ships with the
code that reads it — a flag that gates nothing is a bug); the database stores
only per-tenant **overrides**, and an unknown key is refused, never stored.
Today one flag ships: `ai_suggestions`, and it gates for real — the check sits
inside the AI service, so REST and MCP refuse identically with 403
`feature_disabled`, and KB suggest degrades to keyword search automatically.
Any signed-in caller can read flag state (the UI must hide what's off); only
`feature:manage` (admin) can write.

## Invitations, roles, tokens

- **Invitations** are the only account-creation path (UI invite, People CSV,
  or the operator CLI). They carry a role, expire, and are consumed once.
  Pending invites count toward onboarding's "people" item.
- **Roles**: `requester`, `agent`, `manager`, `admin` ship as built-ins with a
  fixed permission matrix; membership role is per tenant. Custom roles extend
  the matrix the same way (see `docs/ARCHITECTURE.md` → Identity).
- **API tokens** (`Admin → API`): mint with a name + scopes; scopes *narrow*
  the owner's role — a scope matching nothing grants nothing. Show-once
  secret, immediate revocation, expiry supported. Tokens are what MCP agents
  use (`Authorization: Bearer qt_…`); the same grant logic answers for
  sessions and tokens everywhere, so `permissions_check` over MCP tells the
  truth about what your token can do.

## Daily-ish operations

- **Backups**: `scripts/backup.sh` (pg_dump + attachments) — restore is
  *drilled*, not assumed: `scripts/restore-drill.sh` proves a backup lands in
  a scratch DB and answers queries (RUNBOOK has the cadence).
- **Audit**: the chain is append-only; `Verify chain` recomputes every
  row hash and reports the first broken link. If a verify ever fails on a
  live tenant, treat it as a security incident, not a UI error.
- **Export/offboarding**: `Admin → audit → tenant bundle` gives the declared
  40-slice JSON export; what's excluded is stated in the payload (sessions,
  tokens, webhook secrets; the audit trail exports separately, verified).
- **Mail**: dev compose ships Mailpit (`:8025`) — nothing sends to the real
  internet. Production points `QUIK_SMTP_*` at a real relay; email is an
  identity transport here (invites, digests, email-in), so treat the relay
    like any credential with rotation.
- **Health**: `/healthz` (process up), `/readyz` (DB + migrations current);
  distroless images have no shell, so container probes call
  `quikticket probe`.

## Known honest gaps

- Per-plan flag bundles / plan tiers are not implemented — flags are per
  tenant overrides only.
- Chat platform webhooks (slack/msteams) are deliberately minimal payload
  shapers, not deep integrations.
- Config-style admin lists (CI types, categories, calendars…) are uncapped by
  design — they are human-scale; see PERF.md pagination audit for the policy.
