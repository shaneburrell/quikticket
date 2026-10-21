# quikticket REST API

Base path `/api/v1`. JSON in, JSON out; errors are `application/problem+json`.
The machine-readable contract is **`GET /api/v1/openapi.yaml`** (OpenAPI 3.1,
hand-maintained, schema-validated in CI) — and every endpoint summary names its
MCP tool twin when one exists. The parity rule guarantees every MCP tool's
declared REST operation exists on the live router.

## Getting a real contract into your code

```sh
make openapi-gen     # regenerates web/src/lib/api/schema.d.ts from the spec
```

Clients should treat openapi.yaml as truth and this document as the map.

## Authentication

Two first-class identities, both resolving to the same `tenant.Actor` and the
same `authz.Grant` — a token can never do more than the session it came from:

| how | who uses it | notes |
|---|---|---|
| `Cookie: qt_session=…` | browser (via the web app) | HttpOnly, SameSite=Lax; **double-submit CSRF**: every unsafe method needs `X-CSRF-Token` matching the `qt_csrf` cookie |
| `Authorization: Bearer qt_…` | scripts, agents, MCP | minted at `POST /tokens` (or Admin → Tokens); scopes **narrow** the owning user's role — scopes matching nothing grant nothing; revocation is immediate (checked per request) |

Public endpoints: `POST /auth/login`, `POST /auth/invite/accept`, `GET
/whoami` (answers with role, permissions, scopes — the cheapest "what am I?"
call), `GET /version`, `/healthz`, `/readyz`, `/.well-known/oauth-protected-resource`.

Optional identity flows are implemented and default off. Password reset uses
`POST /auth/password/reset/{request,confirm}` behind
`QUIK_PASSWORD_RESET`; OIDC authorization-code login uses
`GET /auth/oidc/{start,callback}` behind `QUIK_OIDC_ENABLED` plus the
`QUIK_OIDC_*` provider settings; TOTP enrollment uses
`POST /me/mfa/{enroll,confirm}` behind `QUIK_MFA_ENABLED`, after which
`POST /auth/login` requires `mfa_code` for that user. Disabled flows return
404 rather than advertising unavailable identity paths.

## Response conventions

- **Errors** are RFC 7807 problem+json: `{type, title, status, detail, code,
  instance}` with a short machine `code` (`permission_denied`,
  `feature_disabled`, `invalid_input`, `state_conflict`, `not_found`,
  `precondition_failed`, `rate_limited`, …). Never a bare HTML 500.
- **Concurrency**: tickets serve `ETag: W/"vN"`; send `If-Match: W/"v4"` (or
  `4`) on writes — stale is `412 precondition_failed`, malformed is `400`.
- **Idempotency**: `Idempotency-Key` on ticket create (and other POSTs that
  opt in) — the first response (≤64 KiB) is replayed for a duplicate key; a
  concurrent duplicate gets `409 request_in_progress`.
- **Rate limits**: token buckets per principal/IP/MCP caller with a hard body
  cap; `429` + `Retry-After`. Limits are per-process by design (see RUNBOOK).
- **Realtime**: `GET /events/stream` (SSE) pushes inbox/ticket events for the
  caller; exempt from gzip/timeout middleware like any streaming route.

## Pagination doctrine

- **Tickets** use **keyset cursors**: `?limit=25&sort=updated_at&dir=desc&cursor=<value>,<id>`
  — the response's `next_cursor` is opaque to you but is literally the sort
  tuple; no offset drift when rows move between pages. Default 25, cap 200.
- Comment bodies are capped at 64 KiB (`400 invalid_request` beyond);
  attachments at 25 MiB. No field can grow a row unboundedly.
- Offset-style lists (changes, CMDB, problems, orders, …) all clamp the same
  way in the repo layer: bad/missing limit ⇒ small default, hard cap. No
  endpoint can return an unbounded result set; measured plans in
  [PERF.md](PERF.md).

## Endpoint map

Everything below lives under `/api/v1`. `M:` names the MCP tool twin when one
exists (the full 147-tool mapping lives in `internal/mcpsrv/parity.go`).

| area | surface | notes |
|---|---|---|
| tickets | `GET/POST /tickets`, `GET/PATCH/DELETE /tickets/{id}`, `POST /tickets/{id}/transition`, `POST /tickets/{id}/withdraw` (the requester's own close edge — no staff permission), `GET /tickets/{id}/transitions`, `POST /tickets/{id}/merge`, `POST /tickets/bulk`, comments, `POST /tickets/{id}/presence`, checklists (`GET/POST /tickets/{id}/checklist`, `PATCH .../checklist/{item}`), time entries (`GET/POST /tickets/{id}/time`), `GET /tickets/{id}/explain`, attachments, participants, watchers, links, CI links, `GET/POST /tickets/{id}/rating`, `GET /tickets/{id}/sla`, `/activities` | workflow engine + guard DSL; `POST /tickets` honors `Idempotency-Key`; atomic duplicate `merge`; live agent presence + `409 collision_detected` comment guard; bulk reports per-row verdicts (`M: ticket_merge`, `presence_heartbeat`, `ticket_checklist_*`, `ticket_time_*`, `ticket_explain`, `ticket_bulk_update`) |
| workflow, macros & views | `GET /ticket-schema`, `POST/DELETE /ticket-workflow/{statuses,fields,transitions}`, `GET/POST/DELETE /macros`, `POST /tickets/{id}/macro`, `GET/POST/DELETE /saved-views` | live workflow editor, shared/personal macros with `{{ticket.*}}` interpolation, server-backed saved views (`M: workflow_*`, `macro_*`, `ticket_apply_macro`, `saved_view_*`) |
| queues, routing & automations | `GET /tickets/queue`, `GET/POST/PUT/DELETE /queues`, `/groups`, `/routing-rules`, `POST /routing/simulate`, `GET/POST/DELETE /automations`, `GET /groups/workload` | assignment strategies (`round_robin`, `least_loaded`, `on_call`, `lead`), restricted queues, dry-run routing simulator, and loop-safe `on_update`/`scheduled` automations (`M: queue_my_inbox`, `routing_simulate`, `automation_*`) |
| SLA | `GET/PUT/DELETE /sla/calendars[/{name}]`, `GET/PUT/DELETE /sla/policies[/{name}]`, `GET /sla/timers`, `GET /sla/report`, `POST /sla/recalc` | business calendars + exceptions; timers are the engine's state (`M: sla_*`) |
| CMDB & discovery | `GET/POST/PATCH/DELETE /cmdb/cis[/{ref}]`, `POST /cmdb/cis/{ref}/merge`, `/cmdb/relationships`, `GET /cmdb/graph`, `GET /cmdb/impact/{ref}`, `/cmdb/cis/{ref}/{windows,tickets,relationships}`, CI types, services, maintenance windows, `POST /discovery/inventory`, `GET /discovery/reconciliation` | blast radius answers `GET /cmdb/impact/{ref}`; duplicate CI merge re-points graph + links (`M: ci_impact_analysis`, `ci_merge`, `discovery_submit`) |
| ITAM (assets, contracts, licenses) | `GET/PUT/DELETE /cmdb/assets[/{tag}]`, `POST /cmdb/assets/{tag}/{checkout,checkin}`, `GET /cmdb/assets/{tag}/custody`, `GET/PUT /cmdb/contracts[/{number}]`, `GET/PUT /cmdb/licenses[/{name}]` | trigram-backed asset search, check-out/check-in custody chain, vendor contracts, software license seat tracking (`M: assets_search`, `asset_upsert`, `asset_checkout`, `asset_checkin`, `asset_custody_list`, `contract_*`, `license_*`) |
| change & freeze windows | `GET/POST/PATCH/DELETE /changes[/{ref}]`, `POST /changes/{ref}/{submit,transition,approve,reject}`, `GET /changes/{ref}/{approvals,audit,cis,conflicts}`, `GET/POST/DELETE /change-freezes`, change models, releases | approval engine + conflict windows + global/CI-scoped change freeze blackout windows (`M: change_*`, `change_freeze_*`) |
| problems, incidents & alerts | `GET/POST/PATCH /problems[/{ref}]`, `POST /problems/{ref}/{whys,transitions,tickets}`, `PUT /problems/{ref}/{fishbone,known-error}`, `GET/POST /incidents`, `POST /incidents/{ref}/{comms,pir,resolve,affected}`, `GET /portal/status`, `GET /alerts`, `POST /alerts/{ingest,webhook}`, `POST /alerts/{id}/acknowledge` | 5-Whys & Fishbone RCA, Known Error KB promotion, major-incident comms log + PIR, inbound alert deduplication, `/portal` outage banner + "+1 affected" deflection (`M: problem_*`, `incident_*`, `alert_*`, `service_status_list`) |
| catalog | `GET /catalog`, categories/items PUT/DELETE, `POST /catalog/orders`, `POST /catalog/orders/{ref}/{approve,reject,cancel}`, `GET /catalog/orders[/{ref}[/audit]]` | form-schema-validated orders; each order owns a request ticket that follows its fate (approved → in progress, rejected/cancelled → closed) (`M: catalog_*`) |
| KB | `GET/POST/PATCH /kb/articles[/{ref}]`, `POST /kb/articles/{ref}/{transition,vote}`, versions, spaces, `GET /kb/suggest`, `GET /kb/dead-links` | suggest = FTS + semantic; degrades to keyword when AI is off; votes are one-per-voter (re-voting is a no-op, flipping moves the vote) (`M: kb_*`) |
| AI | `GET /ai/{status,triage/{ref},similar/{ref},summary/{ref},articles}` | keyword engines when no provider; **all four refuse 403 `feature_disabled` if the tenant flips `ai_suggestions` off** |
| on-call | `GET /oncall/{now,shifts}`, `POST /oncall/shifts`, `POST /oncall/expand`, `DELETE /oncall/shifts/{id}` | rota expansion materializes shifts (`M: oncall_*`) |
| notifications | `GET /notifications`, `POST /notifications/{id}/read`, `POST /notifications/read-all`, `GET/PUT /notifications/prefs` | inbox + digest prefs (`M: notifications_*`) |
| people & access | login/invite, password reset, OIDC, `GET/PATCH /me/profile`, password/session management, TOTP MFA, avatars, `GET /auth/roles`, `GET /auth/permissions`, `GET/POST/DELETE /tokens`, `POST /oauth/introspect` | reset/OIDC/MFA are operator-gated and default off; invites remain the only account-creation path (`M: profile_update`, `password_change`, `permissions_check`) |
| bulk import | `POST /imports/users`, `POST /imports/tickets` (raw `text/csv` body, `?dry_run=1`) | users → **invitations only**; per-row verdicts (`M: users_import`, `tickets_import`) |
| export | `GET /export/tenant` (`?download=1`), `GET /audit/export` | declared caps + masking in the payload (`M: tenant_export`) |
| onboarding | `GET /onboarding/status` | live checklist from counts (`M: onboarding_status`) |
| features | `GET /features` (any signed-in caller), `PUT /features/{key}` (`feature:manage`) | registry in code, overrides in DB (`M: features_list`, `features_set`) |
| audit | `GET /audit`, `POST /audit/verify` | hash-chained; verify recomputes the tenant chain (`M: audit_search`, `audit_verify`) |
| webhooks | `GET/POST/PUT/DELETE /webhooks` | outbound platforms: generic (HMAC-signed), slack, msteams |
| reports | `GET /reports/summary`, `GET /reports/scorecards` | deterministic aggregates (`M: reports_*`) |
| email-in | `GET /email/ingestions` | the ledger: what arrived, what it became, or why it failed; auto-replies (RFC 3834) are dropped before the ledger so vacation responders cannot loop, and notifications send `Auto-Submitted: auto-replied` + `Precedence: bulk` so other systems' guards drop ours (`M: email_ingestions`) |

## Errors worth knowing (codes)

| code | status | when |
|---|---|---|
| `permission_denied` | 403 | the single authz path said no (same answer over MCP) |
| `feature_disabled` | 403 | tenant flag off (`ai_suggestions`) — the service refuses, not the route |
| `invalid_input` | 400 | validation (guard DSL, form schemas, unknown flag keys) |
| `state_conflict` | 409 | workflow transition not allowed from current state |
| `precondition_failed` | 412 | `If-Match` version is stale |
| `not_found` | 404 | never distinguishes "hidden by visibility" from "missing" for own-scoped reads |
| `rate_limited` | 429 | token bucket empty; back off per `Retry-After` |
| `request_in_progress` | 409 | duplicate `Idempotency-Key` while the first is in flight |
