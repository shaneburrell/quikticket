# quikticket as an MCP server

quikticket is AI-first: every MCP tool has a matching REST operation, mounted
in the API process at **`/mcp`** (Streamable HTTP) and available on stdio via
`quikticket mcp --stdio --token <qt_…>` for desktop clients. Same services,
same grants, same audit trail — a token can never do more over MCP than over
REST.

## Authentication

Every request carries an API token: `Authorization: Bearer qt_…`.
Mint one in the web UI (Admin → Tokens) or with curl:

```sh
curl -sS -b cookies.jar -H "X-CSRF-Token: $csrf" -X POST $API/api/v1/tokens \
  -H 'Content-Type: application/json' \
  -d '{"name":"claude","scopes":["tickets:read","tickets:create","kb:read"],"expires_in":"720h"}'
```

Tokens are scoped with the same permission strings the REST API documents
(`GET /api/v1/openapi.yaml`, or `permissions_check` over MCP). A token with no
scopes inherits its role's full grant set. In dev mode, an MCP client may
connect anonymously (`QUIK_MCP_REQUIRE_TOKEN=false`); production refuses.

The server advertises its OAuth protection metadata at
`/.well-known/oauth-protected-resource` and answers RFC 7662-style introspection
at `POST /api/v1/oauth/introspect`.

Password reset, OIDC login, and TOTP MFA are shipped browser/REST identity
flows behind operator flags (`QUIK_PASSWORD_RESET`, `QUIK_OIDC_ENABLED`,
`QUIK_MFA_ENABLED`), all default off. They are not MCP tools because they
establish or recover the human identity that mints an MCP token; once minted,
the token follows the same grants described above.

## What the server offers

* **Tools (147)** — tickets (incl. requester-side `ticket_withdraw`, atomic `ticket_merge`,
  `presence_heartbeat`, `macro_*` / `ticket_apply_macro`, `ticket_checklist_*`,
  `ticket_time_*`, `ticket_explain`, and `saved_view_*`), workflow authoring (`workflow_*`),
  queues, routing simulation (`routing_simulate`), automations (`automation_*`), SLA,
  CMDB + ITAM asset custody (`asset_checkout`, `asset_checkin`, `asset_custody_list`,
  `contract_*`, `license_*`, `ci_merge`), change + approvals + freeze windows
  (`change_freeze_*`), problem management, major incidents + portal deflection
  (`incident_mark_affected`, `service_status_list`), monitoring alert deduplication
  (`alerts_list`, `alert_ingest`, `alert_acknowledge`), service catalog, knowledge base,
  on-call, AI helpers, notifications, reports + scorecards, audit, bulk import
  (`users_import`, `tickets_import`), whole-tenant export (`tenant_export`), onboarding
  (`onboarding_status`) and feature flags (`features_list`, `features_set`). Each tool's
  `annotations` mark read-only / destructive behavior; destructive operations require an
  explicit `confirm: true` argument (portable across clients — we deliberately do not
  depend on server-initiated elicitation).
* **Scope-mirrored visibility** — `tools/list` returns only the tools the
  caller's token can actually execute. What an agent sees is what it can do.
* **Resources** — stable context in one fetch: `qt://queues`,
  `qt://schema/tickets`, and templates `qt://tickets/{ref}`,
  `qt://cmdb/ci/{ref}`.
* **Prompts** — worked rituals with live context embedded: `triage_checklist`,
  `post_incident_review`, `change_review`.
* **Audit** — every `tools/call` writes a `mcp_tool_calls` row (caller, tool,
  success, duration, error detail) and is rate-limited per caller
  (`QUIK_MCP_CALLS_PER_SEC` / `QUIK_MCP_CALL_BURST`).

## The parity contract (how tool/REST twins stay true)

The claim on line 1 is not aspirational — these tests hold it:

1. **Every tool declares its REST twin** (`parity.go`, e.g. `"ticket_get":
   "GET /tickets/{ref}"`). A tool registered without a declared counterpart
   fails CI — the day a capability lands, the twin lands.
2. **No stale entries**: parity.go may not map tools that are no longer
   registered, so the map cannot drift into fiction.
3. **Every declared twin exists on the live chi router** — a tool pointing at
   a renamed or deleted REST path is caught by walking the real router
   (`chi.Walk`), so the agent surface can never advertise a capability the
   API no longer has.
4. **`testdata/tools_golden.json`** pins the full surface — names,
   descriptions, input/output schemas. Any schema change breaks CI until
   someone consciously regenerates it:
   `UPDATE_GOLDEN=1 go test ./internal/mcpsrv -run TestMCPToolSchemaGolden`.
5. **The guards matrix** runs *every* tool as admin (all must execute) and
   permission-walls them as weaker roles, so a tool can never silently lose
   its gate — `toolPermissions` additionally filters `tools/list` so tokens
   never see tools they cannot execute.

`GET /api/v1/openapi.yaml` is the REST twin: each endpoint's summary names its
MCP tool equivalent.

## Client configs

### OpenCode

```jsonc
// opencode.json (project) or ~/.config/opencode/opencode.json
{
  "mcp": {
    "quikticket": {
      "type": "remote",
      "url": "http://localhost:8090/mcp",
      "headers": { "Authorization": "Bearer qt_…" }
    }
  }
}
```

### Claude Desktop

```jsonc
// claude_desktop_config.json — stdio via a built binary
{
  "mcpServers": {
    "quikticket": {
      "command": "/path/to/quikticket",
      "args": ["mcp", "--stdio", "--token", "qt_…"],
      "env": { "QUIK_DATABASE_URL": "postgres://…", "QUIK_LOG_LEVEL": "error" }
    }
  }
}
```

Claude Desktop also accepts the remote form (`"url": "http://localhost:8090/mcp"`)
in builds that support remote servers; stdio is the portable choice.

### Cursor

```jsonc
// .cursor/mcp.json
{
  "mcpServers": {
    "quikticket": {
      "url": "http://localhost:8090/mcp",
      "headers": { "Authorization": "Bearer qt_…" }
    }
  }
}
```

## Trying it by hand

`scripts/mcp-demo.sh <token>` walks the full protocol over curl:
initialize → `tools/list` → create a ticket → read the
`qt://tickets/{ref}` resource → run the `triage_checklist` prompt.
Point your own client at `http://localhost:8090/mcp` afterwards.

## Troubleshooting

* `invalid_session` / 401 on `/mcp` — token revoked, expired, or missing the
  scope; re-mint and check `whoami`.
* A tool you expect is missing from `tools/list` — that is the point: mint a
  token whose scopes include its permission (`permissions_check` tells you
  what you hold).
* stdio clients: logs go to stderr; `--token` failures exit non-zero with a
  clear message before the protocol starts.
