package cmdb

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"os"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/shaneburrell/quikticket/internal/authz"
	"github.com/shaneburrell/quikticket/internal/config"
	"github.com/shaneburrell/quikticket/internal/db"
	"github.com/shaneburrell/quikticket/internal/repo"
	"github.com/shaneburrell/quikticket/internal/tenant"
	"github.com/shaneburrell/quikticket/internal/tickets"
)

// env is one isolated tenant with the CMDB service wired the way the CLI wires
// production, plus a tickets service for the ticket↔CI journey.
type env struct {
	t        *testing.T
	pool     *pgxpool.Pool
	cfg      *config.Config
	cmdb     *Service
	tickets  *tickets.Service
	tenantID string
	users    map[string]string
}

func newEnv(t *testing.T) *env {
	t.Helper()
	dsn := os.Getenv("QUIK_DATABASE_URL")
	if dsn == "" {
		t.Skip("QUIK_DATABASE_URL not set; run `docker compose up -d db` for database tests")
	}
	t.Setenv("QUIK_DATABASE_URL", dsn)

	cfg, err := config.Load()
	if err != nil {
		t.Fatal(err)
	}
	cfg.LogLevel = "error"
	cfg.Storage.Driver = "local"
	cfg.Storage.Dir = t.TempDir()
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))

	ctx := context.Background()
	if err := db.Migrate(ctx, cfg, "up"); err != nil {
		t.Fatalf("migrate: %v", err)
	}
	pool, err := db.Open(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	if err := db.Wait(ctx, pool); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)

	suffix := uuid.NewString()[:10]
	var tenantID string
	if err := pool.QueryRow(ctx,
		`INSERT INTO tenants (slug, name, ticket_prefix) VALUES ($1, $2, 'CMD') RETURNING id`,
		"cm"+suffix, "CMDB "+suffix).Scan(&tenantID); err != nil {
		t.Fatalf("create tenant: %v", err)
	}
	t.Cleanup(func() {
		_, _ = pool.Exec(context.Background(), `DELETE FROM tenants WHERE id = $1`, tenantID)
	})

	e := &env{t: t, pool: pool, cfg: cfg, tenantID: tenantID, users: map[string]string{}}
	for _, role := range []string{"admin", "manager", "agent", "requester"} {
		var id string
		email := role + "-" + suffix + "@example.test"
		if err := pool.QueryRow(ctx, `
			INSERT INTO users (email, display_name, password_hash) VALUES ($1, $2, 'x')
			RETURNING id`, email, role+" user").Scan(&id); err != nil {
			t.Fatalf("create user %s: %v", role, err)
		}
		if _, err := pool.Exec(ctx,
			`INSERT INTO memberships (tenant_id, user_id, role) VALUES ($1,$2,$3)`, tenantID, id, role); err != nil {
			t.Fatalf("create membership: %v", err)
		}
		e.users[role] = id
	}
	if err := repo.NewTickets(pool).InstallDefaultWorkflow(ctx, tenantID); err != nil {
		t.Fatalf("install workflow: %v", err)
	}

	e.cmdb = New(cfg, pool, logger)
	e.tickets = tickets.New(cfg, pool, logger)
	return e
}

func (e *env) as(role string) context.Context {
	e.t.Helper()
	id := e.users[role]
	actor := tenant.Actor{UserID: id, TenantID: e.tenantID, Role: role,
		Email: role + "@example.test", Name: role, Via: "test"}
	ctx := tenant.WithActor(context.Background(), actor)
	return authz.WithGrant(ctx, authz.GrantFor(actor, nil))
}

func sptr(s string) *string { return &s }

// buildPortalWorld models the Day-6 acceptance scenario:
// Customer Portal → portal-app → postgres-primary (plus auth-svc, a replica,
// hosts, and one soft connects_to edge).
func buildPortalWorld(t *testing.T, e *env) {
	t.Helper()
	ctx := e.as("admin")
	for _, ty := range []struct{ name, class string }{
		{"Service", "service"}, {"Application", "application"}, {"Database", "database"},
		{"Server", "hardware"}, {"Network Device", "network"},
	} {
		if _, err := e.cmdb.UpsertType(ctx, ty.name, TypeInput{Class: ty.class}); err != nil {
			t.Fatalf("type %s: %v", ty.name, err)
		}
	}
	cis := []struct{ name, typ, crit string }{
		{"Customer Portal", "Service", "critical"},
		{"portal-app", "Application", "critical"},
		{"auth-svc", "Application", "high"},
		{"postgres-primary", "Database", "critical"},
		{"postgres-replica", "Database", "high"},
		{"web-01", "Server", "high"},
		{"db-host01", "Server", "critical"},
		{"edge-router", "Network Device", "medium"},
	}
	for _, c := range cis {
		if _, err := e.cmdb.Create(ctx, c.name, CIInput{Type: c.typ, Criticality: sptr(c.crit)}); err != nil {
			t.Fatalf("ci %s: %v", c.name, err)
		}
	}
	rels := [][3]string{
		{"postgres-primary", "runs_on", "db-host01"},
		{"postgres-replica", "depends_on", "postgres-primary"},
		{"portal-app", "runs_on", "web-01"},
		{"portal-app", "depends_on", "postgres-primary"},
		{"Customer Portal", "depends_on", "portal-app"},
		{"Customer Portal", "depends_on", "auth-svc"},
		{"auth-svc", "depends_on", "postgres-primary"},
		{"db-host01", "connects_to", "edge-router"},
	}
	for _, r := range rels {
		if _, err := e.cmdb.AddRelationship(ctx, RelationshipInput{Source: r[0], Relation: r[1], Target: r[2]}); err != nil {
			t.Fatalf("rel %s %s %s: %v", r[0], r[1], r[2], err)
		}
	}
}

// namesByDepth groups an impact result for assertions.
func namesByDepth(rows []repo.ImpactRow) map[int]map[string]bool {
	out := map[int]map[string]bool{}
	for _, r := range rows {
		if out[r.Depth] == nil {
			out[r.Depth] = map[string]bool{}
		}
		out[r.Depth][r.Name] = r.Hard
	}
	return out
}

// --- tests ---------------------------------------------------------------------

// The Day-6 acceptance line: "what breaks if postgres-primary dies?" must
// answer the direct consumers at depth 1 and the business service at depth 2,
// and must NOT list things that merely host or tolerate it.
func TestImpactBlastRadius(t *testing.T) {
	e := newEnv(t)
	buildPortalWorld(t, e)
	ctx := e.as("admin")

	rows, err := e.cmdb.Impact(ctx, "postgres-primary", "", 0)
	if err != nil {
		t.Fatal(err)
	}
	byDepth := namesByDepth(rows)
	if len(byDepth) == 0 {
		t.Fatal("empty blast radius")
	}
	want1 := map[string]bool{"postgres-replica": true, "portal-app": true, "auth-svc": true}
	if len(byDepth[1]) != len(want1) {
		t.Fatalf("depth 1 = %v, want %v", byDepth[1], want1)
	}
	for n := range byDepth[1] {
		if !want1[n] {
			t.Fatalf("unexpected depth-1 impact %q", n)
		}
	}
	want2 := map[string]bool{"Customer Portal": true}
	if len(byDepth[2]) != len(want2) {
		t.Fatalf("depth 2 = %v, want %v", byDepth[2], want2)
	}
	for n := range want2 {
		if !byDepth[2][n] {
			t.Fatalf("depth 2 missing %q: %v", n, byDepth[2])
		}
	}
	// Nothing may claim db-host01 (it hosts postgres, not the reverse) and
	// every hard row must be labelled "breaks".
	for _, r := range rows {
		if r.Name == "db-host01" || r.Name == "web-01" || r.Name == "edge-router" {
			t.Fatalf("host %q must not appear in postgres blast radius", r.Name)
		}
		if !r.Hard || r.Breaks != "breaks" {
			t.Fatalf("row %q should be a hard break: %+v", r.Name, r)
		}
	}

	// dependencies direction: postgres-primary needs db-host01 (hard, d1) and,
	// transitively, the WAN router db-host01 connects through (soft, d2).
	deps, err := e.cmdb.Impact(ctx, "postgres-primary", "dependencies", 0)
	if err != nil {
		t.Fatal(err)
	}
	if len(deps) != 2 || deps[0].Name != "db-host01" || !deps[0].Hard ||
		deps[1].Name != "edge-router" || deps[1].Breaks != "degraded" {
		t.Fatalf("dependencies = %+v, want db-host01 hard then edge-router degraded", deps)
	}

	// the both-direction map from the host reaches back up to the database.
	full, err := e.cmdb.Impact(ctx, "db-host01", "both", 0)
	if err != nil {
		t.Fatal(err)
	}
	up := false
	for _, r := range full {
		if r.Name == "postgres-primary" {
			up = true
		}
	}
	if !up {
		t.Fatalf("both-map from db-host01 must include postgres-primary: %+v", full)
	}

	// soft edges surface as degraded, never breaks: edge-router death degrades
	// db-host01 (connects_to), and everything above it stays out (a WAN cut
	// does not stop the portal, it slows it).
	soft, err := e.cmdb.Impact(ctx, "edge-router", "impacts", 0)
	if err != nil {
		t.Fatal(err)
	}
	if len(soft) == 0 {
		t.Fatal("edge-router blast radius empty")
	}
	dbh := false
	for _, r := range soft {
		if r.Name == "db-host01" {
			dbh = true
			if r.Hard || r.Breaks != "degraded" {
				t.Fatalf("db-host01 via connects_to must be degraded, got %+v", r)
			}
		}
		if r.Name == "postgres-primary" || r.Name == "Customer Portal" {
			t.Fatalf("soft edge must not cascade into %q as impacted: %+v", r.Name, r)
		}
	}
	if !dbh {
		t.Fatalf("db-host01 missing from edge-router impacts: %+v", soft)
	}
}

func TestCycleGuardAndIdempotentRels(t *testing.T) {
	e := newEnv(t)
	buildPortalWorld(t, e)
	ctx := e.as("admin")

	// portal-app already (transitively) depends on postgres-primary, so closing
	// the loop back must be rejected.
	_, err := e.cmdb.AddRelationship(ctx, RelationshipInput{
		Source: "postgres-primary", Relation: "depends_on", Target: "portal-app"})
	if !errors.Is(err, ErrCycle) {
		t.Fatalf("want ErrCycle, got %v", err)
	}
	// Re-adding the same edge is an idempotent no-op, not an error.
	before := e.count(`SELECT count(*) FROM ci_relationships WHERE tenant_id = $1`, e.tenantID)
	if _, err := e.cmdb.AddRelationship(ctx, RelationshipInput{
		Source: "portal-app", Relation: "depends_on", Target: "postgres-primary"}); err != nil {
		t.Fatalf("idempotent re-add: %v", err)
	}
	if after := e.count(`SELECT count(*) FROM ci_relationships WHERE tenant_id = $1`, e.tenantID); after != before {
		t.Fatalf("re-add created a duplicate edge: %d -> %d", before, after)
	}
	// self-relation rejected
	if _, err := e.cmdb.AddRelationship(ctx, RelationshipInput{
		Source: "web-01", Relation: "depends_on", Target: "web-01"}); !errors.Is(err, ErrInvalid) {
		t.Fatalf("self relation: want ErrInvalid, got %v", err)
	}
}

func TestCIValidationSearchAndPatch(t *testing.T) {
	e := newEnv(t)
	ctx := e.as("admin")
	if _, err := e.cmdb.UpsertType(ctx, "Server", TypeInput{Class: "hardware"}); err != nil {
		t.Fatal(err)
	}

	// unknown type names the known ones back to the agent
	_, err := e.cmdb.Create(ctx, "ghost", CIInput{Type: "Nope"})
	if !errors.Is(err, ErrInvalid) {
		t.Fatalf("unknown type: want ErrInvalid, got %v", err)
	}
	id, err := e.cmdb.Create(ctx, "cache-01", CIInput{
		Type: "Server", Criticality: sptr("low"),
		Attributes: json.RawMessage(`{"ip":"10.0.0.9"}`), SysID: sptr("SN-42"),
	})
	if err != nil {
		t.Fatal(err)
	}
	// duplicate name is a conflict surfaced as invalid input
	if _, err := e.cmdb.Create(ctx, "cache-01", CIInput{Type: "Server"}); !errors.Is(err, ErrInvalid) {
		t.Fatalf("duplicate name: want ErrInvalid, got %v", err)
	}
	// lookups work by name, id and sys_id alike — the three ways anyone refers to a box
	for _, ref := range []string{"cache-01", id, "SN-42"} {
		got, err := e.cmdb.Get(ctx, ref)
		if err != nil || got.ID != id {
			t.Fatalf("get by %s: %v", ref, err)
		}
	}
	// bad enum rejected
	bad := "melted"
	if _, err := e.cmdb.Update(ctx, "cache-01", CIInput{Status: &bad}); !errors.Is(err, ErrInvalid) {
		t.Fatalf("bad status: want ErrInvalid, got %v", err)
	}
	// patch merges: attributes replace wholesale, name stays
	updated, err := e.cmdb.Update(ctx, "cache-01", CIInput{
		Status: sptr("in_maintenance"), Attributes: json.RawMessage(`{"ip":"10.0.0.9","rack":"B3"}`)})
	if err != nil {
		t.Fatal(err)
	}
	if updated.Status != "in_maintenance" {
		t.Fatalf("status not patched: %+v", updated)
	}
	var attrs map[string]any
	if err := json.Unmarshal(updated.Attributes, &attrs); err != nil || attrs["rack"] != "B3" {
		t.Fatalf("attributes not patched: %s", updated.Attributes)
	}
	// search filters
	hits, total, err := e.cmdb.Search(ctx, Filters{Q: "cache"})
	if err != nil || total != 1 || hits[0].Name != "cache-01" {
		t.Fatalf("search: %v / %d", err, total)
	}
	if _, total, err := e.cmdb.Search(ctx, Filters{Class: "database"}); err != nil || total != 0 {
		t.Fatalf("class filter: %v / %d", err, total)
	}
	if _, total, err := e.cmdb.Search(ctx, Filters{Criticality: "low"}); err != nil || total != 1 {
		t.Fatalf("crit filter: %v / %d", err, total)
	}
}

func TestDiscoveryUpsertReconcileMerge(t *testing.T) {
	e := newEnv(t)
	ctx := e.as("admin")
	if _, err := e.cmdb.UpsertType(ctx, "Server", TypeInput{Class: "hardware"}); err != nil {
		t.Fatal(err)
	}
	if _, err := e.cmdb.UpsertType(ctx, "Load balancer", TypeInput{Class: "network"}); err != nil {
		t.Fatal(err)
	}

	rep, err := e.cmdb.SubmitInventory(ctx, []InventoryItem{
		{SysID: "agent-1", Name: "box-01", Type: "Server", Attributes: json.RawMessage(`{"os":"ubuntu24"}`)},
		{SysID: "agent-2", Name: "box-02", Class: "network"},
		{SysID: "", Name: "no-sysid"},
		{SysID: "agent-4", Name: "box-04", Type: "imaginary"},
	})
	if err != nil {
		t.Fatal(err)
	}
	if rep.Created != 2 || rep.Updated != 0 || len(rep.Errors) != 2 {
		t.Fatalf("report = %+v, want 2 created, 2 errors", rep)
	}
	// second batch: one update (attributes merge), one name collision on a
	// different sys_id which must be reported, not silently overwritten.
	rep, err = e.cmdb.SubmitInventory(ctx, []InventoryItem{
		{SysID: "agent-1", Name: "box-01", Type: "Server", Attributes: json.RawMessage(`{"cpu":"8"}`)},
		{SysID: "agent-9", Name: "box-01", Type: "Server"},
	})
	if err != nil {
		t.Fatal(err)
	}
	if rep.Updated != 1 || rep.Created != 0 || len(rep.Errors) != 1 {
		t.Fatalf("second report = %+v", rep)
	}
	ci, err := e.cmdb.Get(ctx, "agent-1")
	if err != nil {
		t.Fatal(err)
	}
	var attrs map[string]any
	_ = json.Unmarshal(ci.Attributes, &attrs)
	if attrs["os"] == nil || attrs["cpu"] == nil {
		t.Fatalf("discovery attributes must merge, got %s", ci.Attributes)
	}
	if ci.Source != "discovery" || ci.LastSeenAt == nil {
		t.Fatalf("discovery bookkeeping missing: %+v", ci)
	}

	// reconciliation: box-02 goes stale when its last_seen slips past the window
	e.mustExec(`UPDATE configuration_items SET last_seen_at = clock_timestamp() - interval '3 days'
		WHERE tenant_id = $1 AND sys_id = 'agent-2'`, e.tenantID)
	stale, err := e.cmdb.Reconciliation(ctx, 24)
	if err != nil {
		t.Fatal(err)
	}
	if len(stale) != 1 || stale[0].Name != "box-02" {
		t.Fatalf("stale = %+v, want only box-02", stale)
	}

	// duplicate merge: a discovered box turns out to be the manual one.
	if _, err := e.cmdb.Create(ctx, "lb-01", CIInput{Type: "Load balancer"}); err != nil {
		t.Fatal(err)
	}
	if _, err := e.cmdb.AddRelationship(ctx, RelationshipInput{
		Source: "box-01", Relation: "connects_to", Target: "lb-01"}); err != nil {
		t.Fatal(err)
	}
	if _, err := e.cmdb.Create(ctx, "lb-clone", CIInput{Type: "Load balancer"}); err != nil {
		t.Fatal(err)
	}
	if err := e.cmdb.Merge(ctx, "lb-clone", "lb-01"); err != nil {
		t.Fatalf("merge: %v", err)
	}
	if _, err := e.cmdb.Get(ctx, "lb-clone"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("merged CI must be gone, got %v", err)
	}
	// the edge re-pointed at the survivor
	rels, err := e.cmdb.Relationships(ctx, "lb-01")
	if err != nil {
		t.Fatal(err)
	}
	found := false
	for _, r := range rels {
		if r.SourceName == "box-01" && r.TargetName == "lb-01" && r.Relation == "connects_to" {
			found = true
		}
	}
	if !found {
		t.Fatalf("merge did not re-point relationships: %+v", rels)
	}
}

func TestWindowsAndAssets(t *testing.T) {
	e := newEnv(t)
	buildPortalWorld(t, e)
	ctx := e.as("admin")

	now := time.Now().UTC()
	if _, err := e.cmdb.UpsertWindow(ctx, "db patch", WindowInput{
		StartAt: now.Add(-time.Hour), EndAt: now.Add(time.Hour),
		CIs: []string{"db-host01"},
	}); err != nil {
		t.Fatal(err)
	}
	// postgres-primary is not itself scoped, but it runs_on db-host01 → shadowed.
	wins, err := e.cmdb.ActiveWindows(ctx, "postgres-primary")
	if err != nil {
		t.Fatal(err)
	}
	if len(wins) != 1 || wins[0].Name != "db patch" {
		t.Fatalf("active windows on postgres-primary = %+v", wins)
	}
	if wins2, _ := e.cmdb.ActiveWindows(ctx, "edge-router"); len(wins2) != 0 {
		t.Fatalf("edge-router should have no window, got %+v", wins2)
	}
	// end-before-start rejected
	if _, err := e.cmdb.UpsertWindow(ctx, "broken", WindowInput{
		StartAt: now, EndAt: now.Add(-time.Hour)}); !errors.Is(err, ErrInvalid) {
		t.Fatalf("bad window: want ErrInvalid, got %v", err)
	}

	// contract → asset referencing it + a CI, license under contract
	if _, err := e.cmdb.UpsertContract(ctx, "CT-1", ContractInput{
		Title: "Dell support", Vendor: "Dell", Kind: "support", Value: 100}); err != nil {
		t.Fatal(err)
	}
	if _, err := e.cmdb.UpsertAsset(ctx, "AST-1", AssetInput{
		Name: "R760", CI: "db-host01", Contract: "CT-1", Status: "deployed", Cost: 8000}); err != nil {
		t.Fatal(err)
	}
	if _, err := e.cmdb.UpsertAsset(ctx, "AST-2", AssetInput{Name: "ghost link", CI: "nope"}); !errors.Is(err, ErrInvalid) {
		t.Fatalf("asset unknown ci: want ErrInvalid, got %v", err)
	}
	assets, total, err := e.cmdb.SearchAssets(ctx, "R76", "", "", 0, 0)
	if err != nil || total != 1 || assets[0].CIName != "db-host01" || assets[0].ContractNumber != "CT-1" {
		t.Fatalf("asset search: %v %+v", err, assets)
	}
	if _, err := e.cmdb.UpsertLicense(ctx, "WinSrv", LicenseInput{
		Kind: "per_core", Seats: 8, UsedSeats: 2, Contract: "CT-1"}); err != nil {
		t.Fatal(err)
	}
	if _, err := e.cmdb.UpsertLicense(ctx, "Over", LicenseInput{Seats: 1, UsedSeats: 2}); !errors.Is(err, ErrInvalid) {
		t.Fatalf("over-used license: want ErrInvalid, got %v", err)
	}
}

func TestTicketCILinks(t *testing.T) {
	e := newEnv(t)
	buildPortalWorld(t, e)
	admin := e.as("admin")
	tkt, err := e.tickets.Create(e.as("requester"), tickets.CreateInput{
		Type: "incident", Title: "Database is unreachable", Priority: "critical",
		RequesterID: e.users["requester"],
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := e.cmdb.LinkTicket(admin, tkt.Number, "postgres-primary"); err != nil {
		t.Fatal(err)
	}
	cis, err := e.cmdb.TicketCIs(e.as("agent"), tkt.Number)
	if err != nil || len(cis) != 1 || cis[0].Name != "postgres-primary" {
		t.Fatalf("ticket cis: %v %+v", err, cis)
	}
	ts, err := e.cmdb.CITickets(admin, "postgres-primary")
	if err != nil || len(ts) != 1 || ts[0].Number != tkt.Number {
		t.Fatalf("ci tickets: %v %+v", err, ts)
	}
	if err := e.cmdb.UnlinkTicket(admin, tkt.Number, "postgres-primary"); err != nil {
		t.Fatal(err)
	}
	if cis, _ := e.cmdb.TicketCIs(e.as("agent"), tkt.Number); len(cis) != 0 {
		t.Fatalf("unlink failed: %+v", cis)
	}
}

func TestCMDBAuthz(t *testing.T) {
	e := newEnv(t)
	buildPortalWorld(t, e)

	// requester has no cmdb:read at all
	if _, _, err := e.cmdb.Search(e.as("requester"), Filters{}); !errors.As(err, new(authz.ErrDenied)) {
		t.Fatalf("requester search: want denial, got %v", err)
	}
	// agent may read and write the registry but never impersonate a discovery agent
	if _, _, err := e.cmdb.Search(e.as("agent"), Filters{}); err != nil {
		t.Fatalf("agent read: %v", err)
	}
	if _, err := e.cmdb.SubmitInventory(e.as("agent"), []InventoryItem{{SysID: "x", Name: "x", Type: "Server"}}); !errors.As(err, new(authz.ErrDenied)) {
		t.Fatalf("agent discovery: want denial, got %v", err)
	}
	// manager carries cmdb:sync
	if _, err := e.cmdb.SubmitInventory(e.as("manager"), []InventoryItem{
		{SysID: "mgr-1", Name: "mgr-box", Type: "Server"}}); err != nil {
		t.Fatalf("manager discovery: %v", err)
	}
	// second tenant cannot see the first tenant's world
	if _, err := e.cmdb.Get(e.asCrossTenant(), "Customer Portal"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("cross-tenant leak: %v", err)
	}
}

// asCrossTenant returns a context whose actor belongs to a *different* tenant
// than the CMDB world built in this env — tenant scoping must outvote its
// admin role.
func (e *env) asCrossTenant() context.Context {
	e.t.Helper()
	suffix := uuid.NewString()[:8]
	ctx := context.Background()
	var otherTenant, otherUser string
	if err := e.pool.QueryRow(ctx,
		`INSERT INTO tenants (slug, name, ticket_prefix) VALUES ($1,$2,'X') RETURNING id`,
		"x"+suffix, "cross"+suffix).Scan(&otherTenant); err != nil {
		e.t.Fatal(err)
	}
	e.t.Cleanup(func() {
		_, _ = e.pool.Exec(context.Background(), `DELETE FROM tenants WHERE id = $1`, otherTenant)
	})
	if err := e.pool.QueryRow(ctx,
		`INSERT INTO users (email, display_name, password_hash) VALUES ($1,$2,'x') RETURNING id`,
		"cross-"+suffix+"@example.test", "cross").Scan(&otherUser); err != nil {
		e.t.Fatal(err)
	}
	if _, err := e.pool.Exec(ctx, `INSERT INTO memberships (tenant_id, user_id, role) VALUES ($1,$2,'admin')`,
		otherTenant, otherUser); err != nil {
		e.t.Fatal(err)
	}
	actor := tenant.Actor{UserID: otherUser, TenantID: otherTenant, Role: "admin",
		Email: "cross@example.test", Name: "cross", Via: "test"}
	ctx = tenant.WithActor(ctx, actor)
	return authz.WithGrant(ctx, authz.GrantFor(actor, nil))
}

func (e *env) mustExec(sql string, args ...any) {
	e.t.Helper()
	if _, err := e.pool.Exec(context.Background(), sql, args...); err != nil {
		e.t.Fatalf("exec: %v", err)
	}
}

func (e *env) count(sql string, args ...any) int {
	e.t.Helper()
	var n int
	if err := e.pool.QueryRow(context.Background(), sql, args...).Scan(&n); err != nil {
		e.t.Fatalf("count: %v", err)
	}
	return n
}

// Opposite-direction merges used to both succeed and delete BOTH CIs: each
// merge's target was the other's tombstoned source (measured live: A→B ||
// B→A left neither CI retrievable). The rows now lock in id order and the
// loser re-validates against a consumed ref — exactly one merge wins.
func TestMutualMergeSingleWinner(t *testing.T) {
	e := newEnv(t)
	ctx := e.as("admin")
	if _, err := e.cmdb.UpsertType(ctx, "App", TypeInput{Class: "application"}); err != nil {
		t.Fatal(err)
	}
	a, err := e.cmdb.Create(ctx, "mutual-A", CIInput{Type: "App"})
	if err != nil {
		t.Fatal(err)
	}
	b, err := e.cmdb.Create(ctx, "mutual-B", CIInput{Type: "App"})
	if err != nil {
		t.Fatal(err)
	}
	start := make(chan struct{})
	type out struct {
		err error
		dir string
	}
	ch := make(chan out, 2)
	go func() {
		<-start
		ch <- out{e.cmdb.Merge(ctx, a, b), "A->B"}
	}()
	go func() {
		<-start
		ch <- out{e.cmdb.Merge(ctx, b, a), "B->A"}
	}()
	close(start)
	x, y := <-ch, <-ch
	if (x.err == nil) == (y.err == nil) {
		t.Fatalf("exactly one merge must win: %s=%v %s=%v", x.dir, x.err, y.dir, y.err)
	}
}

// Merging a CI that is already an endpoint of a hard edge used to rewrite
// that edge into a self-loop and abort on CHECK (source_id <> target_id).
// The survivor must also inherit change scope and freeze-window membership,
// which otherwise cascade or keep the deleted id.
func TestMergeDirectEdgeAndChangeScope(t *testing.T) {
	e := newEnv(t)
	ctx := e.as("admin")
	if _, err := e.cmdb.UpsertType(ctx, "Server", TypeInput{Class: "hardware"}); err != nil {
		t.Fatal(err)
	}
	survivor, err := e.cmdb.Create(ctx, "merge-survivor", CIInput{Type: "Server"})
	if err != nil {
		t.Fatal(err)
	}
	dup, err := e.cmdb.Create(ctx, "merge-dup", CIInput{Type: "Server"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := e.cmdb.Create(ctx, "merge-client", CIInput{Type: "Server"}); err != nil {
		t.Fatal(err)
	}
	if _, err := e.cmdb.AddRelationship(ctx, RelationshipInput{
		Source: "merge-client", Relation: "depends_on", Target: "merge-dup"}); err != nil {
		t.Fatal(err)
	}
	if _, err := e.cmdb.AddRelationship(ctx, RelationshipInput{
		Source: "merge-dup", Relation: "depends_on", Target: "merge-survivor"}); err != nil {
		t.Fatal(err)
	}

	var changeID string
	if err := e.pool.QueryRow(context.Background(), `
		INSERT INTO changes (tenant_id, number, short_description, ci_id)
		VALUES ($1, $2, 'repoint host', $3) RETURNING id`,
		e.tenantID, "CHG-"+uuid.NewString()[:8], dup).Scan(&changeID); err != nil {
		t.Fatal(err)
	}
	if _, err := e.pool.Exec(context.Background(), `
		INSERT INTO change_ci_links (tenant_id, change_id, ci_id) VALUES ($1, $2, $3)`,
		e.tenantID, changeID, dup); err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC()
	if _, err := e.cmdb.UpsertWindow(ctx, "freeze-dup", WindowInput{
		StartAt: now, EndAt: now.Add(time.Hour), CIs: []string{"merge-dup"},
	}); err != nil {
		t.Fatal(err)
	}

	if err := e.cmdb.Merge(ctx, "merge-dup", "merge-survivor"); err != nil {
		t.Fatalf("merge of a directly related CI: %v", err)
	}
	if _, err := e.cmdb.Get(ctx, "merge-dup"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("merged source still present: %v", err)
	}
	if n := e.count(`SELECT count(*) FROM ci_relationships WHERE tenant_id = $1 AND source_id = target_id`, e.tenantID); n != 0 {
		t.Fatalf("self-loop edges left behind: %d", n)
	}
	rels, err := e.cmdb.Relationships(ctx, "merge-survivor")
	if err != nil {
		t.Fatal(err)
	}
	kept := false
	for _, rel := range rels {
		if rel.SourceID == rel.TargetID {
			t.Fatalf("self-loop on survivor: %+v", rel)
		}
		if rel.SourceName == "merge-client" && rel.Relation == "depends_on" && rel.TargetName == "merge-survivor" {
			kept = true
		}
	}
	if !kept {
		t.Fatalf("client edge was not re-pointed: %+v", rels)
	}

	var gotCI string
	if err := e.pool.QueryRow(context.Background(), `SELECT ci_id::text FROM changes WHERE id = $1`, changeID).Scan(&gotCI); err != nil {
		t.Fatal(err)
	}
	if gotCI != survivor {
		t.Fatalf("changes.ci_id = %s, want survivor %s", gotCI, survivor)
	}
	var linkCI string
	if err := e.pool.QueryRow(context.Background(), `
		SELECT ci_id::text FROM change_ci_links WHERE change_id = $1`, changeID).Scan(&linkCI); err != nil {
		t.Fatal(err)
	}
	if linkCI != survivor {
		t.Fatalf("change_ci_links.ci_id = %s, want survivor %s", linkCI, survivor)
	}
	var windowIDs []string
	if err := e.pool.QueryRow(context.Background(), `
		SELECT ci_ids FROM maintenance_windows WHERE tenant_id = $1 AND name = 'freeze-dup'`,
		e.tenantID).Scan(&windowIDs); err != nil {
		t.Fatal(err)
	}
	if len(windowIDs) != 1 || windowIDs[0] != survivor {
		t.Fatalf("window ci_ids = %v, want [%s]", windowIDs, survivor)
	}
}

// A depends_on B depends_on C. Folding A into C plants C depends_on B depends_on C,
// which AddRelationship would reject. The merge must fail and keep A.
func TestMergeHardCycleRejected(t *testing.T) {
	e := newEnv(t)
	ctx := e.as("admin")
	if _, err := e.cmdb.UpsertType(ctx, "Server", TypeInput{Class: "hardware"}); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"cycle-a", "cycle-b", "cycle-c"} {
		if _, err := e.cmdb.Create(ctx, name, CIInput{Type: "Server"}); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := e.cmdb.AddRelationship(ctx, RelationshipInput{
		Source: "cycle-a", Relation: "depends_on", Target: "cycle-b"}); err != nil {
		t.Fatal(err)
	}
	if _, err := e.cmdb.AddRelationship(ctx, RelationshipInput{
		Source: "cycle-b", Relation: "depends_on", Target: "cycle-c"}); err != nil {
		t.Fatal(err)
	}
	if err := e.cmdb.Merge(ctx, "cycle-a", "cycle-c"); !errors.Is(err, ErrCycle) {
		t.Fatalf("indirect hard cycle: %v, want ErrCycle", err)
	}
	if _, err := e.cmdb.Get(ctx, "cycle-a"); err != nil {
		t.Fatalf("cycle rejection deleted the source: %v", err)
	}
	if _, err := e.cmdb.Get(ctx, "cycle-c"); err != nil {
		t.Fatalf("cycle rejection deleted the target: %v", err)
	}
}

// An omitted discovery status used to be filled in as "operational" before the
// upsert, so a retired CI came back to life. An explicit status may still move.
func TestDiscoveryOmittedStatusKeepsRetired(t *testing.T) {
	e := newEnv(t)
	ctx := e.as("admin")
	if _, err := e.cmdb.UpsertType(ctx, "Server", TypeInput{Class: "hardware"}); err != nil {
		t.Fatal(err)
	}
	if _, err := e.cmdb.UpsertType(ctx, "Database", TypeInput{Class: "database"}); err != nil {
		t.Fatal(err)
	}
	if _, err := e.cmdb.Create(ctx, "old-db", CIInput{
		Type: "Database", SysID: sptr("disc-retired"),
		Status: sptr("retired"), Criticality: sptr("critical"),
	}); err != nil {
		t.Fatal(err)
	}
	rep, err := e.cmdb.SubmitInventory(ctx, []InventoryItem{{SysID: "disc-retired"}})
	if err != nil {
		t.Fatal(err)
	}
	if rep.Updated != 1 || rep.Created != 0 || len(rep.Errors) != 0 {
		t.Fatalf("omitted payload report = %+v", rep)
	}
	ci, err := e.cmdb.Get(ctx, "disc-retired")
	if err != nil {
		t.Fatal(err)
	}
	if ci.Status != "retired" || ci.Criticality != "critical" || ci.TypeName != "Database" || ci.Name != "old-db" {
		t.Fatalf("omitted discovery fields overwrote the CI: %+v", ci)
	}
	if ci.Source != "discovery" {
		t.Fatalf("discovery source = %q", ci.Source)
	}
	rep, err = e.cmdb.SubmitInventory(ctx, []InventoryItem{{
		SysID: "disc-retired", Status: "in_maintenance",
	}})
	if err != nil {
		t.Fatal(err)
	}
	if rep.Updated != 1 || len(rep.Errors) != 0 {
		t.Fatalf("explicit status report = %+v", rep)
	}
	ci, err = e.cmdb.Get(ctx, "disc-retired")
	if err != nil {
		t.Fatal(err)
	}
	if ci.Status != "in_maintenance" || ci.Name != "old-db" || ci.TypeName != "Database" || ci.Criticality != "critical" {
		t.Fatalf("explicit status did not apply cleanly: %+v", ci)
	}
}

func TestJunkCIOwnerIsInvalid(t *testing.T) {
	e := newEnv(t)
	ctx := e.as("admin")
	if _, err := e.cmdb.UpsertType(ctx, "Server", TypeInput{Class: "hardware"}); err != nil {
		t.Fatal(err)
	}
	if _, err := e.cmdb.Create(ctx, "owned", CIInput{Type: "Server"}); err != nil {
		t.Fatal(err)
	}
	bad := "not-a-uuid"
	if _, err := e.cmdb.Update(ctx, "owned", CIInput{OwnerID: &bad}); !errors.Is(err, ErrInvalid) {
		t.Fatalf("junk owner_id: %v", err)
	}
	if _, err := e.cmdb.Create(ctx, "bad-owner", CIInput{Type: "Server", OwnerID: &bad}); !errors.Is(err, ErrInvalid) {
		t.Fatalf("create junk owner_id: %v", err)
	}
	empty := ""
	if _, err := e.cmdb.Update(ctx, "owned", CIInput{OwnerID: &empty}); err != nil {
		t.Fatalf("clear owner: %v", err)
	}
	if _, _, err := e.cmdb.Search(ctx, Filters{OwnerID: bad}); !errors.Is(err, ErrInvalid) {
		t.Fatalf("search junk owner_id: %v", err)
	}
}

// Junk (non-UUID) ids can only mean "no such row"; the repo queries cast
// $2::uuid, so the driver used to answer 22P02 and the endpoint 500'd —
// where an absent uuid answered 404.
func TestJunkIDDeletesAreNotFound(t *testing.T) {
	e := newEnv(t)
	ctx := e.as("admin")
	dels := map[string]func(context.Context, string) error{
		"type":         e.cmdb.DeleteType,
		"service":      e.cmdb.DeleteService,
		"window":       e.cmdb.DeleteWindow,
		"asset":        e.cmdb.DeleteAsset,
		"contract":     e.cmdb.DeleteContract,
		"license":      e.cmdb.DeleteLicense,
		"relationship": e.cmdb.DeleteRelationship,
	}
	for name, fn := range dels {
		for _, id := range []string{"no-such", "7", "01a135ee-0000-7000-8000-000000000000"} {
			if err := fn(ctx, id); !errors.Is(err, ErrNotFound) {
				t.Fatalf("delete %s %q: %v, want ErrNotFound", name, id, err)
			}
		}
	}
}

func TestAssetCustodyLifecycleAndCrossTenantAssignedToGuard(t *testing.T) {
	e := newEnv(t)
	ctx := e.as("admin")

	if _, err := e.cmdb.UpsertAsset(ctx, "LAP-CUSTODY-1", AssetInput{
		Name:   "MacBook Pro 16",
		Status: "procured",
	}); err != nil {
		t.Fatalf("UpsertAsset: %v", err)
	}

	// Cross-tenant or non-existent user must be rejected on UpsertAsset and CheckoutAsset
	ghostUser := uuid.NewString()
	if _, err := e.cmdb.UpsertAsset(ctx, "LAP-CUSTODY-1", AssetInput{
		Name:       "MacBook Pro 16",
		AssignedTo: ghostUser,
	}); !errors.Is(err, ErrInvalid) {
		t.Fatalf("expected ErrInvalid for non-member assigned_to, got %v", err)
	}
	if _, err := e.cmdb.CheckoutAsset(ctx, "LAP-CUSTODY-1", AssetCheckoutInput{
		User: ghostUser,
	}); !errors.Is(err, ErrInvalid) {
		t.Fatalf("expected ErrInvalid for non-member checkout user, got %v", err)
	}

	// Checkout to valid tenant member
	memberID := e.users["agent"]
	evOut, err := e.cmdb.CheckoutAsset(ctx, "LAP-CUSTODY-1", AssetCheckoutInput{
		User:      memberID,
		Condition: "new",
		Note:      "New hire onboarding",
	})
	if err != nil {
		t.Fatalf("CheckoutAsset: %v", err)
	}
	if evOut.Action != "checkout" || evOut.UserID != memberID {
		t.Fatalf("unexpected custody event after checkout: %+v", evOut)
	}

	// Checkin back to stock
	evIn, err := e.cmdb.CheckinAsset(ctx, "LAP-CUSTODY-1", AssetCheckinInput{
		Status:    "procured",
		Condition: "good",
		Note:      "Returned on transfer",
	})
	if err != nil {
		t.Fatalf("CheckinAsset: %v", err)
	}
	if evIn.Action != "checkin" {
		t.Fatalf("unexpected custody event after checkin: %+v", evIn)
	}

	// Custody log has both entries in reverse chronological order
	custody, err := e.cmdb.ListAssetCustody(ctx, "LAP-CUSTODY-1")
	if err != nil {
		t.Fatalf("ListAssetCustody: %v", err)
	}
	if len(custody) != 2 || custody[0].Action != "checkin" || custody[1].Action != "checkout" {
		t.Fatalf("unexpected custody log: %+v", custody)
	}
}

// Customer Portal reaches postgres-primary through portal-app and auth-svc;
// the blast radius must list it once.
func TestImpactDedupesDiamond(t *testing.T) {
	e := newEnv(t)
	buildPortalWorld(t, e)
	ctx := e.as("admin")
	for _, dir := range []string{"impacts", "both"} {
		rows, err := e.cmdb.Impact(ctx, "postgres-primary", dir, 0)
		if err != nil {
			t.Fatal(err)
		}
		seen := map[string]bool{}
		for _, r := range rows {
			if seen[r.ID] {
				t.Fatalf("%s: CI %q listed twice: %+v", dir, r.Name, rows)
			}
			seen[r.ID] = true
		}
		if dir == "impacts" && !seen[ciID(t, e, "Customer Portal")] {
			t.Fatalf("Customer Portal missing from blast radius: %+v", rows)
		}
	}
}

func ciID(t *testing.T, e *env, name string) string {
	t.Helper()
	ci, err := e.cmdb.Get(e.as("admin"), name)
	if err != nil {
		t.Fatal(err)
	}
	return ci.ID
}

func TestAssetCustodyStateGuards(t *testing.T) {
	e := newEnv(t)
	ctx := e.as("admin")
	if _, err := e.cmdb.UpsertAsset(ctx, "LAP-GUARD-1", AssetInput{Name: "ThinkPad"}); err != nil {
		t.Fatal(err)
	}
	// checking in something that is not out is refused
	if _, err := e.cmdb.CheckinAsset(ctx, "LAP-GUARD-1", AssetCheckinInput{}); !errors.Is(err, ErrInvalid) {
		t.Fatalf("checkin of stock asset: %v, want ErrInvalid", err)
	}
	if _, err := e.cmdb.CheckoutAsset(ctx, "LAP-GUARD-1", AssetCheckoutInput{User: e.users["agent"]}); err != nil {
		t.Fatalf("checkout: %v", err)
	}
	// double checkout is refused
	if _, err := e.cmdb.CheckoutAsset(ctx, "LAP-GUARD-1", AssetCheckoutInput{User: e.users["manager"]}); !errors.Is(err, ErrInvalid) {
		t.Fatalf("double checkout: %v, want ErrInvalid", err)
	}
	// a routine metadata edit keeps the custody state
	if _, err := e.cmdb.UpsertAsset(ctx, "LAP-GUARD-1", AssetInput{Name: "ThinkPad T14", Notes: "new battery"}); err != nil {
		t.Fatalf("metadata edit: %v", err)
	}
	got, err := repo.NewCMDB(e.pool).GetAsset(context.Background(), e.tenantID, "LAP-GUARD-1")
	if err != nil {
		t.Fatal(err)
	}
	if got.Status != "deployed" || got.AssignedTo != e.users["agent"] || got.Name != "ThinkPad T14" {
		t.Fatalf("metadata edit wiped custody: %+v", got)
	}
	// "deployed" is not a checkin target
	if _, err := e.cmdb.CheckinAsset(ctx, "LAP-GUARD-1", AssetCheckinInput{Status: "deployed"}); !errors.Is(err, ErrInvalid) {
		t.Fatalf("checkin to deployed: %v, want ErrInvalid", err)
	}
	if _, err := e.cmdb.CheckinAsset(ctx, "LAP-GUARD-1", AssetCheckinInput{Status: "retired"}); err != nil {
		t.Fatalf("retire on checkin: %v", err)
	}
	// retired assets cannot go back out
	if _, err := e.cmdb.CheckoutAsset(ctx, "LAP-GUARD-1", AssetCheckoutInput{User: e.users["agent"]}); !errors.Is(err, ErrInvalid) {
		t.Fatalf("checkout retired: %v, want ErrInvalid", err)
	}
	if _, err := e.cmdb.CheckoutAsset(ctx, "NO-SUCH-TAG", AssetCheckoutInput{User: e.users["agent"]}); !errors.Is(err, ErrNotFound) {
		t.Fatalf("checkout missing: %v, want ErrNotFound", err)
	}
}

func TestCheckinLogsPreviousHolder(t *testing.T) {
	e := newEnv(t)
	ctx := e.as("admin")
	if _, err := e.cmdb.UpsertAsset(ctx, "LAP-HOLDER-1", AssetInput{Name: "MacBook"}); err != nil {
		t.Fatal(err)
	}
	if _, err := e.cmdb.CheckoutAsset(ctx, "LAP-HOLDER-1", AssetCheckoutInput{User: e.users["agent"]}); err != nil {
		t.Fatalf("checkout: %v", err)
	}
	ev, err := e.cmdb.CheckinAsset(ctx, "LAP-HOLDER-1", AssetCheckinInput{Condition: "good"})
	if err != nil {
		t.Fatalf("checkin: %v", err)
	}
	if ev.UserID != e.users["agent"] || ev.Action != "checkin" {
		t.Fatalf("checkin event should name the returning holder: %+v", ev)
	}
	got, err := repo.NewCMDB(e.pool).GetAsset(context.Background(), e.tenantID, "LAP-HOLDER-1")
	if err != nil {
		t.Fatal(err)
	}
	if got.AssignedTo != "" || got.Status != "procured" {
		t.Fatalf("checkin should clear custody: %+v", got)
	}
}

// A service-scoped freeze must not outlive its service: the FK nulls the
// scope on delete, and a NULL scope is a tenant-wide freeze.
func TestDeleteServiceDropsScopedFreeze(t *testing.T) {
	e := newEnv(t)
	ctx := e.as("admin")
	if _, err := e.cmdb.UpsertType(ctx, "Server", TypeInput{Class: "hardware"}); err != nil {
		t.Fatal(err)
	}
	if _, err := e.cmdb.Create(ctx, "payroll-app", CIInput{Type: "Server"}); err != nil {
		t.Fatal(err)
	}
	svcID, err := e.cmdb.UpsertService(ctx, "Payroll", ServiceInput{CI: "payroll-app"})
	if err != nil {
		t.Fatalf("UpsertService: %v", err)
	}
	e.mustExec(`INSERT INTO change_freeze_windows (tenant_id, name, starts_at, ends_at, scope_service_id, enforcement)
		VALUES ($1, 'payroll close', now(), now() + interval '1 day', $2, 'block')`, e.tenantID, svcID)
	e.mustExec(`INSERT INTO change_freeze_windows (tenant_id, name, starts_at, ends_at, enforcement)
		VALUES ($1, 'global', now(), now() + interval '1 day', 'warn')`, e.tenantID)
	if err := e.cmdb.DeleteService(ctx, svcID); err != nil {
		t.Fatalf("DeleteService: %v", err)
	}
	if n := e.count(`SELECT count(*) FROM change_freeze_windows WHERE tenant_id = $1 AND name = 'payroll close'`, e.tenantID); n != 0 {
		t.Fatalf("scoped freeze survived its service (%d rows) and became global", n)
	}
	if n := e.count(`SELECT count(*) FROM change_freeze_windows WHERE tenant_id = $1 AND name = 'global'`, e.tenantID); n != 1 {
		t.Fatalf("global freeze should be untouched, got %d", n)
	}
}
