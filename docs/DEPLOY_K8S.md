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
(k8s ≥ 1.35 ImageVolume mounts for extensions) and runs two superuser
statements at initdb (`postInitApplicationSQL`): `CREATE EXTENSION vector`
— mounted extensions are not `TRUSTED`, so the app role cannot create them —
and `CREATE ROLE quikticket_app WITH NOLOGIN`, the role the RLS migration
expects (the initdb owner has no CREATEROLE; nothing in Kubernetes connects
as it, hence NOLOGIN). Honest note: `spec.managed.roles` on CNPG 1.30
rendered fine but silently never reconciled on our cluster, so the chart
does not rely on it.

The app itself needs no Kubernetes API access: the ServiceAccount is rendered
with `automountServiceAccountToken: false` and no RBAC — least privilege
taken literally.

## The secret contract

Everything sensitive is two keys in one Secret:

```
QUIK_DATABASE_URL   # postgres://… → CNPG -rw service or -pool (pgbouncer)
QUIK_SESSION_SECRET # ≥32 bytes of entropy, per environment
```

Prod/staging: external-secrets owns that object. Dev/kind: `secret.create=true`
renders it from values (never do this in a shared cluster).

When using CloudNativePG, the app DSN comes from the operator-minted secret
for the initdb owner (`<cluster>-<owner>`, e.g. `quikticket-pg-quikticket`)
pointed at `<cluster>-rw` (direct) or `<cluster>-pool` (bundled pgbouncer,
transaction mode in prod). `scripts/kind-up.sh` and `scripts/ephemeral.sh`
resolve both automatically.

## Environments

```sh
helm upgrade --install qt charts/quikticket -n qt-staging -f charts/quikticket/values-staging.yaml --create-namespace
helm upgrade --install qt charts/quikticket -n qt-prod     -f charts/quikticket/values-prod.yaml     --create-namespace
```

- **staging**: 1 CNPG pooler, 2 PG instances, backups on, letsencrypt-staging.
- **prod**: 3 PG instances + pgbouncer pooler, S3 attachments, CRITICAL-only
  image gate upstream, backups to object store, hpa 3→10.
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
pre-upgrade`) runs `quikticket migrate` before new pods start, so rolling
deploys never race schema changes. `migrations.enabled=false` is for the
CNPG-bootstrap pass only. The Secret is itself a low-weight pre-hook: hooks
run before regular resources, so migrate would otherwise still see the
bootstrap placeholder DSN (found the hard way on kind).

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

**Pooler caveat:** with the CNPG pgbouncer in `transaction` mode (prod), only
transaction-scoped `SET LOCAL` / `set_config(..., true)` is safe — a
session-scoped `SET` would leak a tenant onto the next transaction's tenant.
`db.RunInTenantTx` only ever uses the LOCAL form; keep it that way.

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

Each ephemeral namespace stamps `qt.io/expire-at` (default 72 h) and runs an
in-cluster TTL CronJob that self-destructs the namespace at the deadline —
a forgotten PR cannot outlive its TTL even if nobody calls destroy. The TTL
mechanism holds the only namespace-delete RBAC in the chart. Subdomain-per-PR
(wildcard DNS), not path routing: the app is not path-prefix-aware.

## GitOps

`deploy/argocd/` is the root of trust: app-of-apps → staging/prod
Applications tracking this repo's chart. Merge = deploy. Prod pins
`targetRevision: v1.1.0` — promoting is a one-line PR, and that PR is the
review. Ephemeral per-PR preview namespaces are torn down via
`scripts/ephemeral.sh destroy <pr>` or automatically by the in-cluster TTL
CronJob when the namespace expiration timestamp is reached.

## Local validation (kind)

```sh
scripts/kind-up.sh     # cluster + CNPG operator + chart + seed + scripts/smoke.sh
scripts/kind-down.sh
```

On hosts where docker needs a group (this dev box), the scripts wrap docker
calls in `sg docker`. Note CI builds with a `docker-container` buildx
builder — registry cache export is not supported by the plain docker driver
(the first CI run found this the honest way).

Two traps the scripts now defuse, both learned the hard way:

- Local images keep one tag (`:kind`), so `kind load` swaps bytes under an
  unchanged pod template and running pods keep executing the old binary —
  `kind-up`/`ephemeral` force a `rollout restart` after every upgrade.
- Smoke uses dedicated PF ports (18090/13000, ephemeral +100) and asserts the
  `Forwarding from` bind lines: the very first "green" kind smoke was compose
  on 8090/3000 answering through a port collision. Trust only bound ports.

## Backup / restore (in-cluster)

ScheduledBackup (barman object store) daily at 02:15/02:30 prod/staging,
30-day retention. Restore: `cnpg` `initdb.import` or `recoverAt` from
scheduled backup — see CloudNativePG bootstrap/recovery docs; the compose
restore drill (`scripts/restore-drill.sh`) stays the behavioral contract:
post-restore the API must boot, migrate clean, and the demo login must work.

## NetworkPolicy map

Default-deny (both directions) per namespace, then:

| From | To | Ports |
|---|---|---|
| any | api / web pods | service port (TLS terminates upstream) |
| web | api | 8080 (SSR hops) |
| api, worker, migrate | CNPG pods | 5432 |
| api, worker | internet | 80/443 (webhooks, S3; SSRF guard is the app-side layer) |
| ttl | API server | 6443/443 |
| all | kube-dns | 53 |
