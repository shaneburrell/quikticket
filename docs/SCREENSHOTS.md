# UI screenshots

Captured from the Compose demo tenant at 1440×900, light theme.

Regenerate everything with:

```sh
# stack up (web :3000, API :8090), demo tenant seeded
cd web && node scripts/screenshots.mjs   # writes docs/screenshots/*.png
```

The script (`web/scripts/screenshots.mjs`) logs into the running stack as
`admin@demo.local`, walks every area, and gates each shot on the same
hydration flag the e2e suite uses, so nothing is captured mid-hydration.

## Tour

| | |
|---|---|
| ![Landing](screenshots/01-landing.png) | **Landing** (`/`, logged out) — module map and platform overview. |
| ![Overview](screenshots/02-overview.png) | **Overview** — role-aware signed-in workbench. |
| ![Tickets](screenshots/03-tickets.png) | **Ticket queue** — server-backed saved views, full-text/status/priority/type filters, bulk-select, sortable columns (including `sla_due`); the active page is highlighted in the nav. |
| ![Ticket detail](screenshots/05-ticket.png) | **Ticket detail** — activity timeline, live presence, guarded transitions, checklists, time tracking, macros, AI assist (keyword engine, no LLM key), rule explainability trace, possible duplicates, rating. |
| ![Board](screenshots/04-board.png) | **Kanban board** (`?board=1`) — same query, column view with guarded drag-and-drop transitions. |
| ![Queues](screenshots/18-queues.png) | **Queues, routing & automations** (`/queues`) — team workload, restricted queues, dry-run routing simulator, and loop-safe `on_update`/`scheduled` automation rules. |
| ![CMDB](screenshots/09-cmdb.png) | **CMDB & ITAM** — typed CIs, class filter, search, asset check-out/check-in custody chain, contracts, and software licenses. |
| ![Blast radius](screenshots/10-cmdb-graph.png) | **CI graph** — relationship diagram and blast radius: what breaks if this CI dies. |
| ![Changes](screenshots/08-changes.png) | **Changes** — CAB approvals inline, ITIL states, risk chips, conflict scan, and change freeze blackout windows. |
| ![Problems](screenshots/07-problems.png) | **Problems** — 5-Whys, Fishbone RCA pipeline, and Known Error KB promotion. |
| ![Incidents](screenshots/06-incidents.png) | **Major incidents & alerts** — commander, impact-statement comms log, PIR, and deduplicated monitoring alert intake. |
| ![SLA](screenshots/13-sla.png) | **SLA console** — timers, business calendars, policy matching, and breach board. |
| ![On-call](screenshots/14-oncall.png) | **On-call** — who is covered right now, rotas, overrides. |
| ![Reports](screenshots/15-reports.png) | **Reports** — SLA attainment, backlog by priority, CSAT distribution, and agent scorecards (including logged/billable minutes). |
| ![Catalog](screenshots/11-catalog.png) | **Service catalog** — JSON-Schema dynamic forms, entitlements, cart, and order fulfillment. |
| ![Knowledge](screenshots/12-kb.png) | **Knowledge base** — spaces, FTS + semantic search, versioned articles, and review workflow. |
| ![Portal](screenshots/16-portal.png) | **Requester portal** — live service-health & active outage banner (`+1 affected` deflection), KB-first ask box, and request tracking. |
| ![Notifications](screenshots/19-notifications.png) | **Notifications & integrations** (`/notifications`) — real-time SSE inbox, quiet hours, per-event mutes, and HMAC/Slack/Teams webhooks. |
| ![Admin](screenshots/17-admin.png) | **Admin** — roles, live workflow editor, calendars, CSV bulk import, feature flags, tamper-evident audit trail + whole-tenant export, and API tokens. |
