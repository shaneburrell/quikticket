# AGENTS.md — quikticket

Tool-agnostic guidance for coding agents (OpenCode, Cursor, Claude Code, quikagent…)
working in this repo. Read [docs/ARCHITECTURE.md](docs/ARCHITECTURE.md) and
[CONTRIBUTING.md](CONTRIBUTING.md) before starting.

## What this project is

AI-first ITSM platform. Go 1.27 API + MCP server + worker
in one binary, PostgreSQL 18 + pgvector, SvelteKit 3 frontend. Local dev is Docker
Compose; production is Kubernetes namespaces (prod/staging). Per-PR ephemeral
namespaces are manual (`scripts/ephemeral.sh`); CI does not create them.

## Commands

```sh
make help            # all targets
make build           # bin/quikticket
make test            # go test ./...
make test-race       # go test -race ./...
make vet lint        # static checks
make ci              # everything CI runs
make up / down / clean
make smoke           # curl health/version/stats/web
cd web && npm run dev / check / build
```

Before claiming a change works: `make vet`, `make test`, and if UI touched
`cd web && npm run check`. Never commit a failing `gofmt -l .`.

## Non-negotiables

1. **Tenant isolation.** Every business table has `tenant_id`. Reads filter by it;
   writes go through `db.RunInTenantTx` so `app.tenant_id` is set for RLS. A new table
   without `tenant_id` needs an explicit justification in the PR body.
2. **One authz path.** Permissions are resolved in `internal/authz` and checked inside
   service methods, not in handlers. REST and MCP call the same service method, so the
   same token can never do more over MCP than over REST.
3. **All SQL in `internal/repo`.** No SQL in handlers/services. Parameterize everything.
4. **Events in-transaction.** Mutations write to `outbox_events` in the same tx.
5. **Deterministic time.** Services take a `clock.Clock`; never call `time.Now()` in
   business logic that tests need to control.
6. **Migrations are additive and reversible.** `make migrate` then `quikticket migrate down`
   must both work against a fresh DB. No destructive changes without a data migration.
7. **MCP parity.** Any user-visible capability adds the equivalent MCP tool the same day.
8. **Env-only config.** Add new settings to `internal/config` + `.env.example` together.
9. **No new dependencies without a reason in the commit message** and a check that they
   are stable (no `-beta`/`-rc`).

## Layout conventions

- `internal/<domain>` holds service + types; `internal/repo/<domain>.go` holds its SQL.
- HTTP handlers stay thin: decode → authorize → service → encode. Errors use
  `httpapi` problem helpers so clients always get `application/problem+json`.
- MCP tools live in `internal/mcpsrv/tools_<domain>.go`, one file per domain, each tool a
  few lines that delegate to a service method.
- SvelteKit routes go in `web/src/routes/<area>`; shared components in
  `web/src/lib/components`; API access through `web/src/lib/api/` (generated from
  OpenAPI once Day 9 lands).

## Form actions

Server actions must use `actionFail` from `#lib/server/api` (not an HTTP 200 `{ error }`
return) so `use:enhance` keeps what the user typed. Read the CSRF token with `csrfFrom`
from that same module, and wire mutating forms with `enhanceForm` from `#lib/enhance`.
GET filter forms stay plain.

## Testing expectations

- Service logic: table-driven unit tests with a fake clock.
- Repositories: real Postgres (compose DB or CI service); no sqlite substitutes.
- HTTP: handler tests via `httptest` against the real router.
- MCP: `internal/mcpsrv` tests connect an in-process MCP client and assert on tool
  results and permission denials.
- User journeys: Playwright in `web/e2e`.

## Style

- `gofmt` + `goimports`, exported symbols documented, package comments present.
- Errors wrapped with context: `fmt.Errorf("tickets: transition: %w", err)`.
- No global mutable state; wire dependencies in `internal/cli`.
- Frontend: Svelte 5 runes only (`$state`, `$derived`, `$effect`), no legacy stores for
  new code. Tailwind utility classes over bespoke CSS.

## Things that will bite you

- Postgres 18 features are fair game (`uuidv7()`, async I/O). Do not assume 17 syntax.
- Any new identity path (login, token, invite, service credential) must fill
  `Actor.TenantID` — an empty one sails through authz and then detonates every
  tenant-scoped query as `tenant_id = ''::uuid`. `TestTokenScopesAndPermissions`
  guards the token path; copy its shape for new paths.
- Search vectors (`ticket_search_vector`, comment vector) are trigger-maintained, not
  generated columns: `array_to_string` is STABLE and generation expressions demand
  IMMUTABLE. Keep `refresh_ticket_search_vector()` in sync when adding searchable columns.
- A pgx parameter used as both `citext` and `text` in one statement fails with
  "inconsistent types deduced"; add an explicit `::text` cast at one site.
- **Postgres allows exactly one scan of the recursive table per recursive term.**
  Two sibling `UNION ALL` arms that each `FROM walk` fail with 42P19 even though each
  arm alone is legal (the left-associative parse hides the second scan inside the
  "non-recursive" left operand). Union the arms inside a `LATERAL` sub-select instead —
  see `bothSQL` in `internal/repo/cmdb.go`. And when composing SQL from column-list
  constants, one of the two sides must carry the separating space (`ciCols+ciFrom`
  rendered `updated_atFROM` once; the DB error was a syntax error at `c`).
- In plpgsql DELETE triggers, branch on `TG_OP` before touching `NEW` (it does not exist).
- **Postgres does not guarantee short-circuit evaluation for `AND`/`OR`.** A guard like
  `x IS NULL OR dirty_text::uuid = x` still evaluates the cast and raises 22P02. Use
  `CASE WHEN … THEN … ELSE … END`, which is specified to evaluate arguments in order —
  the `tenant_isolation` policy in migration 0014 depends on this.
- goose needs `-- +goose StatementBegin/End` around any function/DO block.
- `db.RunInTenantTx` binds the tx to the ctx it hands you, so nested service calls that
  build repos with `db.QuerierFrom(ctx, pool)` enlist automatically. If you add a tx
  helper, keep that binding — a service that grabs the pool instead writes on a second
  connection that cannot see the uncommitted rows (Day 4 routing FK-violated exactly this way).
- pgx sends a Go `nil` slice as SQL `NULL`, not an empty array. `text[] NOT NULL`
  columns (e.g. token scopes) need `[]string{}` normalization in the service layer.
- An argument you pass but the query never references fails with 42P18 "could not
  determine data type of parameter" — Postgres cannot infer the type of an unused `$n`.
  Renumber parameters when removing one from the middle (the conflict-window query once
  died only *inside* a tx, so the visible error was the misleading 25P02 from the next
  statement, and the real one was swallowed by a `logger.Warn`).
- MCP SDK output-schema traps: `json.RawMessage` fields validate as `null|array`, so
  raw jsonb payloads fail validation — convert to decoded `any` views at the tool
  boundary (`toRuleView` et al.). And `omitempty` collections vanish from empty
  results: `json.Unmarshal` into a **reused** test struct keeps the previous values,
  so assert on fresh variables in mcpsrv tests.
- The SSE route is exempt from the gzip + 60s-timeout middleware in `NewRouter`;
  compression buffers frames away and a deadline kills long-lived streams. If you add
  streaming endpoints, add them to that exemption.
- Kit 3 has no typed `$env/static/*`/`$env/dynamic/*` modules in this setup; server code
  reads `process.env` directly and compose sets runtime env (`PUBLIC_API_URL`), no rebuild.
- `docker compose build` caches `go.sum`: after dependency changes rebuild with
  `docker compose build --no-cache api`.
- **Database tests must never run migrations against the developer database.**
  `internal/db/db_test.go` builds a `qt_migrate_test` scratch database and asserts
  `current_database()` before doing anything destructive. An earlier version of that
  helper silently kept the original database name and wiped dev data with `migrate down`.
  Keep that assertion when touching migration tests, and give every new destructive test a
  guard of the same shape.
- The distroless image has no shell, so health checks call `quikticket probe`.
- **SvelteKit 3 breaking changes** (this repo uses Kit 3 + Vite 8 + rolldown):
  - `$lib` is removed. Import shared code as `#lib/...` (mapped in `web/package.json`
    `imports`) and keep the matching `paths` block in `web/tsconfig.json`.
  - The adapter is configured in `vite.config.ts` (`sveltekit({ adapter })`); there is no
    `svelte.config.js`.
  - Load types are `PageServerLoad` / `LayoutServerLoad` / `PageData` etc. from `./$types`;
    the old `Load` / `LayoutLoad` aliases no longer exist.
  - Route modules may only export Kit's own keys (`load`, `actions`, `prerender`, `ssr`,
    …). A stray `export const helpers = …` in `+page.server.ts` fails the build with an
    opaque `SvelteKit error: invalid_export`; put shared constants in `#lib`.
  - `./$types` exports `PageData` and `ActionData` — not Kit 1/2's `LoaderData` or `Form`.
  - `openapi-typescript@7` peer-requires TypeScript ^5 while Kit 3 wants ^6. Re-evaluate
    when generating the typed client (Day 9).
  - **adapter-node assumes `https`** when it derives its own origin, so over plain HTTP
    Kit rejects every form POST with `Cross-site POST form submissions are forbidden`
    (403). Local Compose fixes this by baking the plain origin into the image via
    `PUBLIC_WEB_TRUSTED_ORIGINS` → `kit.csrf.trustedOrigins` (`web/vite.config.ts`);
    TLS deployments leave it empty.
  - A page cannot mix a default action with named actions. Login uses `?/login`
    because `?/logout` lives on the same route.
- Keep `docker compose up --build` working from a clean clone: it is the primary smoke
  test for humans and CI.

## Git / GitHub

- Remote `origin` is `github.com/shaneburrell/quikticket`.
- Short imperative subject lines (`tickets: add bulk transition`), body explains why.
