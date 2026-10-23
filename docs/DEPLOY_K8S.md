# Deploying quikticket on Kubernetes

One Helm chart (`charts/quikticket`) serves every environment. Prod, staging
and per-PR ephemeral namespaces differ only by values file; the same images
that CI builds are what runs.

## Prerequisites (cluster-wide, installed once)

| Component | Why | Install |
|---|---|---|
| Ingress controller (Traefik/NGINX) | public edge | cluster-specific |
| cert-manager | TLS via `ClusterIssuer` | https://cert-manager.io |
| CloudNativePG operator | Postgres for prod/staging/ephemeral | `kubectl apply --server-side --force-conflicts -f https://github.com/cloudnative-pg/cloudnative-pg/releases/download/v1.30.1/cnpg-1.30.1.yaml` (server-side + force-conflicts: CRDs exceed the client annotation limit) |
| CNPG image catalog (extensions) | PG 18 + **pgvector** — the migrations' `CREATE EXTENSION vector` needs it | `kubectl apply --server-side -f https://raw.githubusercontent.com/cloudnative-pg/artifacts/refs/heads/main/image-catalogs-extensions/catalog-minimal-trixie.yaml` |
| ArgoCD | GitOps reconciler | https://argo-cd.readthedocs.io |
| external-secrets (prod/staging) | the chart consumes `secret.existingSecret`, never embeds secrets | https://external-secrets.io |

The chart's Cluster references `imageCatalogRef: postgresql-minimal-trixie`
(k8s ≥ 1.35 ImageVolume mounts for extensions). That catalog publishes
**pgvector** as an image-volume extension. `pg_trgm` and `citext` ship in the
Postgres image (contrib); listing them under `spec.postgresql.extensions`
makes CNPG look for catalog images that are not there. Initdb runs
`CREATE EXTENSION` for **vector, pg_trgm, and citext** (`postInitApplicationSQL`)
— mounted extensions are not `TRUSTED`, so the app role cannot create them —
and `CREATE ROLE quikticket_app WITH NOLOGIN` and **no password**. The chart
does not commit a password for that role; nothing in Kubernetes logs in as
it (the RLS migration expects the role to exist; the initdb owner has no
CREATEROLE). Honest note: `spec.managed.roles` on CNPG 1.30 rendered fine but
silently never reconciled on our cluster, so the chart does not rely on it.

The app itself needs no Kubernetes API access: the ServiceAccount is rendered
with `automountServiceAccountToken: false` and no RBAC — least privilege
taken literally.

## The secret contract

Required keys in one Secret:

```
QUIK_DATABASE_URL   # postgres://…@<cluster>-rw:5432/quikticket?sslmode=verify-full
QUIK_SESSION_SECRET # ≥32 bytes of entropy, per environment
```

`QUIK_DATABASE_URL` is the **direct CloudNativePG `-rw` service**. Worker
leadership is a session advisory lock and the API's SSE hub runs `LISTEN` on
the same pool the queries use. A transaction-mode pooler breaks both. The
pooler (`<cluster>-pool`) is not the app DSN. The chart can store an optional
`QUIK_DATABASE_POOL_URL` for a future query-only client; `pooler.appUsesPool`
stays false until the binary has a second DSN for `LISTEN`.

Production DSNs use `sslmode=verify-full` and the CNPG CA (the cluster's
`<cluster>-ca` secret, key `ca.crt`, as `sslrootcert`). Kind and ephemeral
scripts use `sslmode=require` (encrypted, CA not pinned). Do not use
`sslmode=disable` on a cluster DSN.

Optional keys, mounted only when present (`optional: true` against
`secret.existingSecret`, so a Secret that lacks them still starts):

```
QUIK_SMTP_HOST QUIK_SMTP_PORT QUIK_SMTP_USERNAME QUIK_SMTP_PASSWORD QUIK_SMTP_FROM
QUIK_OIDC_CLIENT_SECRET
QUIK_LLM_API_KEY
QUIK_S3_ACCESS_KEY QUIK_S3_SECRET_KEY
QUIK_EMAILIN_PASSWORD
```

S3 bucket, region, and endpoint stay on the ConfigMap. Prod/staging:
external-secrets owns the Secret. Dev/kind: `secret.create=true` renders it
from values (never commit those values, and never do this in a shared
cluster). The app role `quikticket_app` is `NOLOGIN` with no password in git.

`scripts/kind-up.sh` and `scripts/ephemeral.sh` build the DSN from the
operator-minted owner secret (`<cluster>-<owner>`) and the `-rw` service.

## Environments

```sh
helm upgrade --install qt charts/quikticket -n qt-staging -f charts/quikticket/values-staging.yaml --create-namespace
helm upgrade --install qt charts/quikticket -n qt-prod     -f charts/quikticket/values-prod.yaml     --create-namespace
```

- **staging**: 2 PG instances, backups on, letsencrypt-staging. The pooler
  exists and is not the app DSN.
- **prod**: 3 PG instances, S3 attachments, backups to object store (CNPG
  Barman), hpa 3→10. Image tags are Chart.appVersion unless a release sets
  `image.tag` / `webImage.tag` to the git tag CI published. Do not deploy
  `:latest`. CI's image job (main and `v*` tags) fails on Trivy CRITICAL and
  reports HIGH. `QUIK_TRUSTED_PROXIES` is the ingress pod CIDR so RealIP and
  per-IP rate limits see the client. API pods do not also run the worker.
- **TLS**: with `ingress.tls.enabled` the Ingress renders `secretName` plus a
  `cert-manager.io/cluster-issuer` annotation from `ingress.tls.clusterIssuer`;
  cert-manager then issues and renews that Secret. The ClusterIssuer itself is
  cluster ops (see Prerequisites).
- Postgres comes from the `postgresql-minimal-trixie` catalog at major 18
  (compose pins the same server minor: 18.6). `tcp_keepalives_idle=5
  interval=2 count=3` is set on the CNPG cluster — same reason as compose
  (RUNBOOK: Worker failover): worker leadership is a session-scoped advisory
  lock and a SIGKILLed worker's ghost backend must die in ~11 s, not ~2 h.

## Migrations

The api runs with `QUIK_AUTO_MIGRATE=false`; a helm hook Job (`pre-install,
pre-upgrade`, weight -5) runs `quikticket migrate` before new pods start, so
rolling deploys never race schema changes. That Job reads `QUIK_ENV` from a
ConfigMap that is itself a hook at weight -10, plus a hook ServiceAccount.
The ConfigMap the Deployments mount stays a normal release object so upgrades
still own it.

A same-release install that also creates the CloudNativePG Cluster cannot
use that hook: pre-install hooks run before the Cluster exists.
`deploy/argocd/apps/environments.yaml` encodes the two-pass (the same order
as `scripts/ephemeral.sh`):

1. Application `quikticket-<env>-db` (`install=database`, sync-wave 0) creates
   the Cluster, pooler, and backup. It does not render the migrate Job.
2. Application `quikticket-<env>` (`install=app`, sync-wave 1) installs the
   workloads and runs the migrate hook once the database Application is
   Healthy. The Job retries while Postgres is still accepting its first
   connections.

`migrations.enabled=false` remains the switch for a one-release bootstrap
pass (what the scripts do on pass 1, with replicas at zero). The Secret is
itself a hook at weight -10: hooks run before regular resources, so migrate
would otherwise still see a missing DSN (found the hard way on kind).

## RLS semantics (`app.tenant_id`)

Since migration 0014 the `tenant_isolation` policy is an **enforcement
backstop**, not the front line:

- a statement whose session has `app.tenant_id` set (`db.RunInTenantTx` —
  every write path, and anything that runs inside a tenant tx) is strictly
  bound: rows of another tenant are invisible and writes to another tenant
  are rejected, even if the SQL has a parameter bug;
- a statement with no tenant GUC (parameter-filtered reads, deliberate
  cross-tenant worker sweeps like the SLA/outbox claims) passes through —
  isolation there is the repo's parameter discipline, which repo/REST/MCP
  suites cover.

Compose never surfaced the difference because its DB role is a postgres
superuser (BYPASSRLS ⇒ policies are never evaluated). The CNPG app role is
not, so kind was the first honest RLS run — and the strict pre-0014 policy
failed every unbound read there. `internal/db/rls_test.go` pins both halves.

**Pooler caveat:** the chart still renders CNPG pgbouncer in `transaction`
mode, and the app does not use it. Session advisory locks (worker leader) and
`LISTEN` (SSE) require the `-rw` service. `max_connections` is sized so
`api replicas × QUIK_DB_MAX_CONNS` plus worker replicas × the same pool, plus
the pooler's server-side `default_pool_size`, stays under the limit. The
numbers are in the values files. If a query-only client is ever pointed at
the pooler, only transaction-scoped `SET LOCAL` / `set_config(..., true)` is
safe — a session-scoped `SET` would leak a tenant onto the next
transaction. `db.RunInTenantTx` only ever uses the LOCAL form.

## Demo seeding

`quikticket seed` in Kubernetes runs as the **CNPG superuser**
(`enableSuperuserAccess: true`, secret `<cluster>-superuser`) so seeding is
independent of RLS semantics entirely — with the 0014 backstop an unbound
owner seed would also pass, but pinning it to the superuser keeps the seed
correct no matter how the policies evolve. Nothing the API or worker does
gets elevated: they always connect as the RLS-bound owner. Ephemeral
namespaces enable this; prod leaves `superuserAccess: false` because demo
data has no business in prod.

## Ephemeral per-PR namespaces

```sh
scripts/ephemeral.sh create 42     # ns qt-pr-42, host qt-pr-42.ephemeral.…, own DB + seed
scripts/ephemeral.sh destroy 42    # immediate teardown
```

This is a **manual** operator command. CI does not call it: GitHub Actions
has no cluster credentials, and the workflow does not store a kubeconfig.
An operator with `kubectl` and `helm` runs create and destroy.

Each ephemeral namespace stamps `qt.io/expire-at` (default 72 h) and runs an
in-cluster TTL CronJob that self-destructs the namespace at the deadline —
a forgotten PR cannot outlive its TTL even if nobody calls destroy. The TTL
ClusterRole can `get` and `delete` only the release namespace
(`resourceNames`), not every namespace in the cluster. Subdomain-per-PR
(wildcard DNS), not path routing: the app is not path-prefix-aware.

## GitOps

`deploy/argocd/` is the root of trust: app-of-apps → staging/prod
Applications tracking this repo's chart. Merge = deploy. Each environment is
two Applications (`install=database` at sync-wave 0, `install=app` at
sync-wave 1) so migrations do not run before Postgres exists. Prod pins
both Applications to `targetRevision: v1.1.0` — promoting is a one-line PR
on each, and that PR is the review. Set `image.tag` and `webImage.tag` in
the values file to the same git tag when you cut the release; an empty tag
uses Chart.appVersion, not `:latest`. Ephemeral per-PR namespaces are not
created by CI. An operator runs `scripts/ephemeral.sh`, and the in-cluster
TTL CronJob deletes the namespace when `qt.io/expire-at` passes.

## Local validation (kind)

```sh
scripts/kind-up.sh     # cluster + CNPG operator + chart + seed + scripts/smoke.sh
scripts/kind-down.sh
```

On hosts where docker needs a group (this dev box), the scripts wrap docker
calls in `sg docker`. Note CI builds with a `docker-container` buildx
builder — registry cache export is not supported by the plain docker driver
(the first CI run found this the honest way). The web image build passes
`PUBLIC_WEB_TRUSTED_ORIGINS` (chart value `web.trustedOrigins`). Kit bakes
that into `kit.csrf.trustedOrigins`; a runtime env does not change it.
`kind-up.sh` passes the plain-HTTP origins it will actually post to.

Two traps the scripts now defuse, both learned the hard way:

- Local images keep one tag (`:kind`), so `kind load` swaps bytes under an
  unchanged pod template and running pods keep executing the old binary —
  `kind-up`/`ephemeral` force a `rollout restart` after every upgrade.
- Smoke uses dedicated PF ports (18090/13000, ephemeral +100) and asserts the
  `Forwarding from` bind lines: the very first "green" kind smoke was compose
  on 8090/3000 answering through a port collision. Trust only bound ports.

## Backup / restore (in-cluster)

CloudNativePG Barman is the production backup. ScheduledBackup (barman object
store) daily at 02:15/02:30 prod/staging, 30-day retention. Restore is CNPG
point-in-time recovery (`bootstrap.recovery.recoveryTarget` / `recoverAt`
from the barman object store) — see CloudNativePG recovery docs. Do not cron
`scripts/backup.sh` as the primary; that script is the compose/local dump.

The database backup does not include attachment objects. Those live in the
S3 bucket (`config.storage.s3`) and have to be restored from the bucket's own
versioning or replication. A database PITR without the matching objects
leaves attachment links dangling.

The compose restore drill (`scripts/restore-drill.sh`) stays the behavioral
contract for the local stack: post-restore the API must boot, migrate clean,
and the demo login must work.

## NetworkPolicy map

Default-deny (both directions) per namespace, then:

| From | To | Ports |
|---|---|---|
| any | api / web pods | service port (TLS terminates upstream) |
| web | api | 8080 (SSR hops) |
| api, worker, migrate | CNPG pods (`-rw`, not the pooler, for the app DSN) | 5432 |
| monitoring namespace | api metrics port | 9090 (not the world; `metrics.scrapeNamespace`) |
| api, worker | internet | 80/443 (webhooks, S3; SSRF guard is the app-side layer) |
| ttl | API server | 6443/443 |
| all | kube-dns | 53 |
