# quikticket RUNBOOK

Operations guide for the compose stack (local/dev) with notes for the
Kubernetes target. Day 11 additions: RLS, audit trail, security controls,
backup + restore drill all get their own sections below.

## The stack at a glance

One Go binary (`quikticket`) plays three roles — `serve` (API + MCP + SSE),
`worker` (outbox consumer, SLA ticks, retention jobs), `mcp` (stdio for
desktop clients). Postgres 18 (+pgvector) holds everything; the SvelteKit web
app is a thin server-rendered frontend over the REST API.

```sh
make up                # build + start db, api, worker, web (http://localhost:3000, API :8090)
make down              # stop; -v via `make clean` wipes the DB volume
make smoke             # 170+ live checks against the running stack
make logs              # tail compose logs
sg docker -c "docker compose ps"            # this host needs the docker group
sg docker -c "docker compose exec db psql -U quikticket quikticket"
```

Demo tenant `demo`: admin/agent/requester/manager@demo.local, password
`ChangeMe!23` (override with `QUIK_BOOTSTRAP_ADMIN_PASSWORD` before first seed).

## Security controls you should know exist

| Control | Where | Tunable via |
|---|---|---|
| Row-level security | every tenant table (migration 0011/0012) has a `tenant_isolation` policy keyed on the `app.tenant_id` GUC | none — enforced structurally |
| RLS runtime role | role `quikticket_app` (NOBYPASSRLS) exists; a superuser connection bypasses policies, so the cutover below is what makes RLS guard reads too | DSN choice |
| Tamper-evident audit | `audit_log` hash chain, append-only trigger, verify endpoint + admin tab + `audit_verify` MCP tool | `QUIK_AUDIT_RETENTION_DAYS` (365 default, 0 = forever) |
| SSRF guard (outbound webhooks) | dial-time IP vetting + upsert validation (`internal/notify/ssrf.go`) | `QUIK_WEBHOOK_ALLOW_PRIVATE` (compose: true, prod: false) |
| Concurrent sessions | login revokes the user's oldest sessions beyond the cap | `QUIK_AUTH_MAX_SESSIONS` (5 default, 0 = unlimited) |
| Brute force lockout | `auth_attempts`, escalating lockout per tenant+email | fixed policy in `internal/authn` |
| Headers | API: CSP `default-src 'none'`, nosniff, frame-deny, HSTS when public URL is https. Web: CSP via `hooks.server.ts`, theme bootstrap externalized to `/theme.js` | none |
| Dependency vulns | `make vuln` locally; `go:vuln` CI job (govulncheck, reachable-code aware) | go.mod toolchain pin |

**If chain verification ever reports `valid: false`** (admin → Audit tab →
Verify chain, or `POST /api/v1/audit/verify`): treat it as a security
incident. `first_bad_seq` pinpoints where history diverges. A purge receipt
(`audit_purges`) explains legitimate gaps; a mismatch with no receipt means
someone touched `audit_log` directly — freeze DB write access, snapshot the
database, and compare against your last backup's chain state before trusting
anything after that seq.

### RLS cutover (making the guard cover reads, not just writes)

The app currently connects as the schema owner (superuser in dev), which
Postgres exempts from RLS even when FORCE'd. The policies are live and proven
(`internal/db/rls_test.go` SET-ROLEs into `quikticket_app` and proves a
forgotten WHERE returns zero rows). To make the whole app live under them:

1. Point the runtime DSN at `postgres://quikticket_app:<pw>@…/quikticket`
   (migrations keep running as the owner — separate admin DSN).
2. Today's known gap: most reads filter with `WHERE tenant_id=$1` but do not
   run inside `RunInTenantTx`, so the GUC is unset and RLS would return
   nothing for them. Cutover therefore pairs with moving reads onto
   `RunInTenantTx` (or an explicit per-request GUC) — the migration grants
   already cover SELECT/INSERT/UPDATE/DELETE on the protected tables.
3. After the switch, `make smoke` is the regression net; a missed path fails
   closed (empty results), it cannot leak.

## Backups

Production backups are CloudNativePG Barman, configured on the chart
(`postgres.cnpg.backup`, ScheduledBackup). That is the path to restore.
`scripts/backup.sh` is the compose/local dump only — do not cron it as the
primary for Kubernetes.

```sh
scripts/backup.sh [outdir]     # compose only; default ./backups; keeps the newest 14 dumps
```

`pg_dump -Fc --no-owner` (custom format: parallel + selective restore), with a
`sha256sum` sidecar and a restore-TOC sanity read immediately after each dump.

Kubernetes restore is CNPG point-in-time recovery from the barman object
store (`bootstrap.recovery` / `recoverAt`). See docs/DEPLOY_K8S.md. Attachment
objects are not in that backup: they live in the S3 bucket and come back from
the bucket's own versioning or replication. A database PITR without them
leaves attachment links dangling.

## Restore drill

A backup you never restored is a rumor.

```sh
scripts/restore-drill.sh       # works against the running compose stack
```

It dumps the live DB, restores into a scratch database, asserts goose version
+ row counts for tickets/users/comments/audit_log/changes/CIs, boots the
real API against the copy on :8099, logs in as the demo admin over HTTP,
then drops the scratch DB. Expected output ends with `restore drill PASSED`.
Run it after every schema migration roll-forward, at minimum monthly.

Manual full restore (different machine / after disaster):

```sh
docker compose up -d db
docker compose exec db psql -U postgres -c 'DROP DATABASE IF EXISTS quikticket;'   # or drop+create as the app role
docker compose exec db createdb -U quikticket quikticket
zstd -d quikticket-20261012.dump.zst -c | docker compose exec -T db pg_restore -U quikticket -d quikticket --no-owner
docker compose up -d && make smoke
```

## Rotating secrets

Anything that reads config from env is rotatable without code changes. Rotate
by editing `.env` (or the K8s Secret + `kubectl rollout restart`), then
rolling the affected deployment:

| Secret | Env var | Effect of rotation |
|---|---|---|
| Session signing key | `QUIK_SESSION_SECRET` | every session cookie dies → everyone re-logins (sessions are HMAC'd with it). Do this after a suspected cookie leak |
| DB password | role passwords + `QUIK_DATABASE_URL` | `ALTER ROLE … PASSWORD`; restart api/worker to pick up the new DSN; goose/backup connections update their DSNs |
| SMTP creds | `QUIK_SMTP_*` | worker restart only |
| LLM key | `QUIK_LLM_*` | api + worker restart; AI features fail-closed until then |
| Bootstrap admin pw | `QUIK_BOOTSTRAP_ADMIN_PASSWORD` | seed only — change the demo admin's password through the UI/`users` API instead after first boot |
| API tokens | admin → API tokens (or `POST /api/v1/tokens`) | mint new → migrate consumers → revoke old (revocation is instant, both REST and MCP check every call) |
| Webhook signing secrets | edit the endpoint (`PUT /api/v1/webhooks/…`) | receiver must switch verification keys in step |

There is no automated rotation yet; calendar it (90 days max) and record
what-when-who in the audit trail by doing rotations with an admin session.

## Log search examples

Structured JSON logs; `request_id` ties HTTP log lines to the `X-Request-Id`
returned to clients (and problem+json payloads).

```sh
docker compose logs api --since 1h | jq 'select(.level=="ERROR")'
docker compose logs worker | jq 'select(.msg | test("purge|consumer"))'
# one bad request end-to-end:
docker compose logs api worker | jq -c 'select(.request_id=="<id>")'
```

At scale: ship stdout to Loki (`docker compose` → promtail sidecar; K8s →
Promtail DaemonSet) and put Grafana on top. Out of scope for the MVP stack —
`/metrics` (Prometheus text format) is the integration point; point any
scraper there. Useful series already in: request counters/durations, queue
depth from `quikticket` stats endpoint.

## Audit retention

The worker self-throttles a retention pass hourly: rows older than
`QUIK_AUDIT_RETENTION_DAYS` are deleted inside each tenant's transaction, and
each purge records the newest deleted row's hash as the chain's new anchor,
so verification stays honest across purges. `0` means keep forever — then
disk is your retention policy.

## Migrations

```sh
make migrate                                     # compose db
./bin/quikticket migrate status                  # what's applied
./bin/quikticket migrate down                    # exactly one step back (goose contract)
```

Migrations run as the DB owner. `make test` proves up/down/up against a
scratch DB (`qt_migrate_test`) — never against your data.

## Worker failover

Worker leadership is a session-scoped Postgres advisory lock: exactly one
worker ticks jobs, and a successor takes over when the leader's *connection*
dies. A clean stop releases the lock immediately; a SIGKILLed worker relies
on Postgres noticing the dead TCP, so the compose db runs with
`tcp_keepalives_idle=5 interval=2 count=3` (≈11 s to reclaim leadership —
verified by `scripts/chaos-drill.sh`). Keep these GUCs (or equivalent
CloudNativePG params) in production: with stock 2 h keepalives a killed
worker's ghost backend can strand the queue until its socket times out.
