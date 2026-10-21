# Contributing to quikticket

Thank you for your interest in contributing to `quikticket`. This document
covers the local development setup, architectural invariants every change must
satisfy, and the Contributor License Agreement (CLA) and trademark terms that
apply to all contributions.

---

## Development Setup

### Prerequisites

- Docker 29+ and Docker Compose v2.40+
- Go 1.27+
- Node.js 22.17+ (24 LTS recommended)

### Local Stack & Test Loop

```sh
make up                  # start db, api (:8090), worker, web (:3000)
make smoke               # end-to-end health, auth, workflow, and MCP checks
make ci                  # fmt-check, vet, lint, web-check, test-race, build
cd web && npm run check  # svelte-check + TypeScript validation
```

Before submitting a pull request or merge request:

1. `gofmt -l .` must produce empty output (`make fmt-check`).
2. `make vet` and `make test-race` must pass cleanly.
3. If frontend routes or components were modified, `cd web && npm run check`
   must report 0 errors.
4. If the OpenAPI specification (`internal/openapi/openapi.yaml`) was modified,
   run `make openapi-lint` and `make openapi-gen`.
5. If an MCP tool was added or modified, update `internal/mcpsrv/parity.go`,
   the permission guard table in `internal/mcpsrv/guard.go`, and regenerate
   `internal/mcpsrv/testdata/tools_golden.json` with
   `UPDATE_GOLDEN=1 go test ./internal/mcpsrv -run TestMCPToolSchemaGolden`.

---

## Architectural Non-Negotiables

Every contribution must uphold these invariants (see [docs/ARCHITECTURE.md](docs/ARCHITECTURE.md)):

1. **Tenant Isolation**: Every business table carries `tenant_id`. Reads filter
   by it; mutations run inside `db.RunInTenantTx` so `app.tenant_id` is bound
   for PostgreSQL Row-Level Security (RLS). Any new table requires a matching
   `tenant_isolation` policy or an explicit exclusion justification in
   `internal/db/rls_test.go`.
2. **Single Authorization Path**: Permissions are resolved in `internal/authz`
   and enforced inside domain service methods, never in HTTP handlers alone.
   REST and MCP call the exact same service methods.
3. **All SQL in `internal/repo`**: No raw SQL in HTTP handlers, MCP tools, or
   domain services. Every query is parameterized via `pgx/v5`.
4. **In-Transaction Outbox Events**: Mutations write to `outbox_events` inside
   the same database transaction.
5. **Deterministic Time**: Domain services accept an injected `clock.Clock`
   rather than calling `time.Now()` directly.
6. **Additive & Reversible Migrations**: Both `quikticket migrate up` and
   `quikticket migrate down` must succeed cleanly.
7. **REST ↔ MCP Parity**: Every user-visible capability ships with its MCP tool
   counterpart and declared REST twin in `internal/mcpsrv/parity.go`.

### Commit Style

- Use short imperative subject lines prefixed with the domain
  (e.g., `tickets: guard checklist items before resolve`).
- Explain the *why* in the commit body.

---

## Contributor License Agreement (CLA)

By submitting a Contribution (including pull requests, merge requests, patches,
documentation, or any other code or material) to `quikticket`, you agree to the
following terms on behalf of yourself and, if you are submitting on behalf of an
employer or other legal entity, on behalf of that entity:

1. **Definitions**:
   - **"Project Owner"** means **Shane Burrell** and any legal successor or
     assignee designated by Shane Burrell.
   - **"Contribution"** means any original work of authorship, including any
     modifications or additions to existing work, intentionally submitted by
     you to the Project Owner for inclusion in `quikticket`.

2. **Grant of Copyright License**:
   You hereby grant to the Project Owner and to recipients of software
   distributed by the Project Owner a perpetual, worldwide, non-exclusive,
   no-charge, royalty-free, irrevocable copyright license to reproduce, prepare
   derivative works of, publicly display, publicly perform, **sublicense**, and
   distribute your Contributions and such derivative works under the current
   open-source license (GNU AGPLv3) **as well as under any other open-source,
   source-available, or proprietary/commercial license** chosen by the Project
   Owner.

3. **Grant of Patent License**:
   You hereby grant to the Project Owner and to recipients of software
   distributed by the Project Owner a perpetual, worldwide, non-exclusive,
   no-charge, royalty-free, irrevocable (except as stated in this section)
   patent license to make, have made, use, offer to sell, sell, import, and
   otherwise transfer your Contribution, where such license applies only to
   those patent claims licensable by you that are necessarily infringed by your
   Contribution(s) alone or by combination of your Contribution(s) with the
   project to which such Contribution(s) were submitted.

4. **Representations**:
   You represent that you are legally entitled to grant the above licenses, that
   each of your Contributions is your original creation, and that if your
   employer(s) have rights to intellectual property that you create that
   includes your Contributions, you have received permission to make
   Contributions on behalf of that employer or your employer has waived such
   rights for your Contributions to `quikticket`.

---

## Trademark & Brand Policy

The `quikticket` name, wordmark, logos, and associated branding are the
exclusive property of **Shane Burrell** (the Project Owner). The GNU Affero
General Public License v3.0 (AGPLv3) does **not** grant any rights to use the
`quikticket` trademarks, service marks, or trade names, except as required for
reasonable and customary use in describing the origin of the software.

Forks, modified distributions, or commercial offerings not explicitly authorized
in writing by the Project Owner must remove or replace the `quikticket` branding
and may not represent themselves as official `quikticket` releases or services.
For commercial licensing or partnership inquiries, please contact the Project
Owner directly.
