# Security

quikticket is multi-tenant SaaS-shaped software where the same binary serves
REST, MCP (AI agents), and background work — so the security model is stated in
one sentence: **every identity resolves to one `tenant.Actor`, every data path
resolves through one authz check inside the service layer, and Postgres enforces
tenant isolation a second time underneath.**

This document states what is actually implemented (each claim is tested or
drilled somewhere named inline). What is *not* built is listed at the bottom —
it is just as true, and pretending otherwise is how products get breached twice.

## Identity & authentication

- **Passwords**: argon2id (OWASP-calibrated parameters), with parameter-upgrade
  detection (`NeedsRehash` rehashes on next successful login). Minimum 10
  characters (enforced wherever a password is set — invitation acceptance).
  Login returns one sentinel (`invalid_credentials`) whether the account, the
  membership, or the password was wrong.
- **Failed-login lockout**: N failures lock the account for
  `QUIK_LOCKOUT_MINUTES` (default 15; tested in authn tests).
- **Sessions**: `qt_session` cookie is HttpOnly + SameSite=Lax with a hard
  concurrent-session cap (`QUIK_AUTH_MAX_SESSIONS` — oldest evicted, and the
  eviction is *audited*).
- **CSRF**: double-submit — a JS-readable `qt_csrf` cookie must match the
  `X-CSRF-Token` header on every unsafe method. The web app (Kit 3) layers its
  own CSRF on top; plain-HTTP dev stacks pin trusted origins explicitly rather
  than disabling checks.
- **API tokens** (`qt_…`): shown once, stored only as argon2id hashes,
  compared constant-time. Scopes can only **narrow** the owning user's role —
  a scope that matches nothing grants nothing. Revocation is immediate (checked
  per request), expiry supported, and `POST /oauth/introspect` (RFC-7662-style)
  lets external tooling ask "is this token alive and what can it do".
- **Invitations are the only account-creation path** — there is no signup form,
  and the CSV import deliberately mints invitations rather than accounts, so a
  spreadsheet can never create an identity whose password someone else typed.
- **Password reset ships behind `QUIK_PASSWORD_RESET`** (default off): request
  responses do not reveal whether an email exists, reset tokens are hashed,
  expire after one hour, are single-use, and successful confirmation revokes
  existing sessions.
- **OIDC authorization-code login ships behind `QUIK_OIDC_ENABLED`** (default
  off) plus `QUIK_OIDC_*` provider settings. It requires a verified email and
  only opens a session for an existing account; it never provisions a user.
- **TOTP MFA ships behind `QUIK_MFA_ENABLED`** (default off): a user stages and
  confirms an authenticator before password login requires a valid code.
  Replacing an active factor requires the current password or current TOTP.

## Authorization

One path, in `internal/authz`, consulted **inside service methods** — not in
handlers or middleware alone — so REST, MCP tools, the worker, and the web BFF
cannot diverge (AGENTS.md non-negotiable #2). Roles resolve to a permission
matrix (`ticket:read`, `sla:manage`, `tenant:export`, `feature:manage`, …);
guard checks return `permission_denied` identically on both transports —
proven by the MCP guards matrix that permission-walls every tool as a weak
role, and by `permissions_check` being the machine-readable twin.

`tools/list` filters by a lower-bound tool→permission map: an agent only sees
tools its token could plausibly execute. It is deliberately lower-bound — a
mistake hides a callable tool but never exposes an unauthorized one, because
the service-side `authz.Require` still fires on call.

## Multi-tenancy

- Every business table carries `tenant_id`; repositories filter by it on every
  read, and writes run inside `db.RunInTenantTx`, which sets the
  `app.tenant_id` GUC for the transaction.
- **Postgres RLS fails closed.** `quikticket_app` is `NOBYPASSRLS` and
  `NOLOGIN` (a credential and `LOGIN` come from deploy config, never from
  migration SQL). `tenant_isolation` is `FORCE`'d on tenant tables, including
  `groups` and `group_members`. When `app.tenant_id` is unset or empty the
  policy is `FALSE` — no rows — and a set GUC is strict equality. The
  predicate is `CASE WHEN … END`, not `AND`/`OR`, because Postgres does not
  short-circuit boolean operators and an empty GUC must not be cast to uuid.
  The table owner has a separate permissive policy so migrations still run.
  Cross-tenant jobs use `quikticket_worker` (`NOLOGIN`, `BYPASSRLS`, or a
  policy exception when the attribute cannot be set). That role is not
  granted to `quikticket_app`. Plumbing tables that resolve a tenant before
  any GUC exists stay excluded, each with a written justification.
  `rls_test.go` proves an unset GUC and a wrong tenant both return 0 rows,
  and a drift-guard test fails CI if a new tenant table lacks a policy or
  an exclusion note.

## Data protection

- Passwords and API-token credentials are hashes at rest (argon2id); password
  reset and invitation tokens are stored only as hashes. TOTP shared secrets
  and webhook signing secrets must remain recoverable at runtime, so operators
  must encrypt the database at rest; tenant exports omit them (webhooks expose
  only `has_secret`).
- **Tenant export masks and declares**: `GET /export/tenant` refuses to carry
  sessions, tokens, or webhook secrets, and the payload itself lists what was
  truncated (`truncated[]`) or sanitized (`sanitized[]`) — the doc cannot
  drift from the bytes.
- **Audit trail is tamper-evident**: per-tenant sha256 hash chain with a head
  table and purge receipts; DB triggers refuse UPDATE and un-sanctioned
  DELETE; `POST /audit/verify` recomputes the whole chain and reconciles
  survivors + receipts against the head, so tail truncation is caught too.
  Retention deletes are logged as signed receipts (`audit_purges`).
- MCP tool calls are audited (caller, tool, success, duration, error) but
  argument payloads are deliberately **not** stored — operational telemetry,
  not a second copy of customer data.

## Network & transport

- CSP: API responses run `default-src 'none'`; the web app uses Kit nonce-mode
  CSP; HSTS where TLS terminates (k8s ingress config).
- Rate limiting: per-process token buckets per principal, per IP, and per MCP
  caller (`QUIK_MCP_CALLS_PER_SEC`/burst), plus a hard request-body cap.
  Per-process is honest scope: multi-replica coordination via Redis is backlog.
- **Outbound webhook SSRF guard**: dial-time IP vetting blocks loopback,
  RFC1918, CGNAT, link-local, and cloud-metadata endpoints; the dev escape
  hatch (`QUIK_WEBHOOK_ALLOW_PRIVATE`, used by compose's test sink) must be
  unset in production. Outbound generic webhooks are HMAC-signed.
- The compose stack ships Mailpit so dev traffic never reaches real inboxes.

## Injection & input

All SQL is parameterized pgx, confined to `internal/repo` (AGENTS.md
non-negotiable #3). The filter/query DSL is *data*, compiled to parameterized
predicates, and has been fuzzed (payload shelf × injection knobs, tables
asserted intact afterward) rather than merely reviewed. The search paths bind
`websearch_to_tsquery` user text as a parameter — operators in a search box
are tokens, not syntax.

Exports and responses carry user text defanged: the audit CSV export prefixes
cells that start with `= + - @ TAB CR` with an apostrophe (spreadsheet formula
injection — the `=HYPERLINK(...)` ticket-title-into-admin's-Excel attack — is
neutralized on write, smoke-checked); attachment downloads never answer as
`text/html` regardless of the content type supplied at upload, and always set
`X-Content-Type-Options: nosniff`; JSON bodies containing NUL characters are
refused at the decode boundary (400) because Postgres cannot store them.

## Supply chain & runtime

- `govulncheck ./...` gates every CI run (reachable-vuln aware, not a version
  nag). Trivy image scans run on pushes to `main` and on `v*` tags: CRITICAL
  fails the image job, HIGH is reported and does not fail it. `npm audit
  --audit-level=high` fails the web job on high and critical. The image job
  also attaches a buildx SBOM and provenance, and signs with cosign when
  `COSIGN_PRIVATE_KEY` is configured (the step skips with a message when the
  secret is absent, so a fork without it still passes). `packages:write` is
  limited to that image job. Go/npm dependency pins are latest-stable only —
  **no -beta/-rc ever shipped** in this codebase.
- Containers are distroless (no shell, no package manager); images run
  non-root; runtime DB role has no DDL rights — migrations run as a separate
  role, and migrations are reversible with a tested down-staircase.
- Health probes use the in-binary `quikticket probe` because the image has no
  curl to be tricked by.

## Deliberate limits (true today)

- Password reset, OIDC, and TOTP MFA are implemented but operator-gated and
  default off (`QUIK_PASSWORD_RESET`, `QUIK_OIDC_ENABLED`,
  `QUIK_MFA_ENABLED`). TOTP recovery codes and administrator-enforced
  enrollment are not implemented.
- Rate limits and idempotency state are per-process, not cluster-wide.
- Live notifications (SSE) are capped per process at `QUIK_SSE_MAX_STREAMS`
  (default 10): every stream pins a database connection, so the cap keeps a
  flood of tabs — or a retry-happy client — from starving the query pool.
  Streams over the cap get `503 + Retry-After`; EventSource reconnects by
  itself.
- Attachments live on local disk (driver interface exists; encrypted-at-rest
  storage is an operator/deployment concern).
- AI features: when a provider is configured, ticket text is sent to that
  external provider (documented data flow), and embeddings are stored
  server-side. Per-tenant kill switch: the `ai_suggestions` flag refuses at
  every AI entry point on both transports.
- The demo seed credentials (`admin@demo.local` / `ChangeMe!23`) exist only
  in seeded dev/demo stacks — `seed` is never part of a production deploy.

## Reporting

Found a vulnerability? Open a **confidential** security issue or advisory on the
project repository, or contact the maintainer (`Shane Burrell`) directly. Please do
not open public issues for live exploits. Supported versions: latest release; the
security documentation for older tags is whatever shipped with them (see
[CHANGELOG.md](CHANGELOG.md)).
