package oncall

// On-call service tests: the answer the routing engine trusts. Override
// beats schedule beats rotation; validation refuses nonsense before it can
// page the wrong person.

import (
	"context"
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
	"github.com/shaneburrell/quikticket/internal/routing"
	"github.com/shaneburrell/quikticket/internal/tenant"
)

type oenv struct {
	t        *testing.T
	pool     *pgxpool.Pool
	svc      *Service
	groupID  string
	users    map[string]string
	tenantID string
}

func newOenv(t *testing.T) *oenv {
	t.Helper()
	dsn := os.Getenv("QUIK_DATABASE_URL")
	if dsn == "" {
		t.Skip("QUIK_DATABASE_URL not set; run `docker compose up -d db` for database tests")
	}
	cfg, err := config.Load()
	if err != nil {
		t.Fatal(err)
	}
	cfg.LogLevel = "error"
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))

	ctx := context.Background()
	if err := db.Migrate(ctx, cfg, "up"); err != nil {
		t.Fatalf("migrate: %v", err)
	}
	pool, err := db.Open(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)

	suffix := uuid.NewString()[:10]
	var tenantID string
	if err := pool.QueryRow(ctx,
		`INSERT INTO tenants (slug, name, ticket_prefix) VALUES ($1, $2, 'OCL') RETURNING id`,
		"oc"+suffix, "Oncall "+suffix).Scan(&tenantID); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_, _ = pool.Exec(context.Background(), `DELETE FROM tenants WHERE id = $1`, tenantID)
	})

	routingSvc := routing.New(cfg, pool, logger)
	e := &oenv{t: t, pool: pool, tenantID: tenantID, users: map[string]string{}}
	role := func(name string) string {
		var id string
		if err := pool.QueryRow(ctx, `
			INSERT INTO users (email, display_name, password_hash) VALUES ($1, $2, 'x') RETURNING id`,
			name+"-"+suffix+"@example.test", name+" user").Scan(&id); err != nil {
			t.Fatal(err)
		}
		if _, err := pool.Exec(ctx, `INSERT INTO memberships (tenant_id, user_id, role) VALUES ($1,$2,$3)`,
			tenantID, id, name); err != nil {
			t.Fatal(err)
		}
		e.users[name] = id
		return id
	}
	admin := role("admin")
	role("agent")
	role("requester")

	actx := e.as("admin")
	d, err := routingSvc.UpsertGroup(actx, "rotary", routing.GroupInput{
		OnCall: []byte(`{"users":["` + e.users["agent"] + `"],"rotate":"weekly","anchor":"2026-01-05"}`),
	})
	if err != nil {
		t.Fatal(err)
	}
	e.groupID = d.ID
	e.svc = New(cfg, pool, logger, routingSvc)
	_ = admin
	return e
}

func (e *oenv) as(role string) context.Context {
	e.t.Helper()
	actor := tenant.Actor{UserID: e.users[role], TenantID: e.tenantID, Role: role,
		Email: role + "@example.test", Name: role, Via: "test"}
	ctx := tenant.WithActor(context.Background(), actor)
	ctx = authz.WithGrant(ctx, authz.GrantFor(actor, nil))
	return db.WithTenant(ctx, e.tenantID)
}

func (e *oenv) now() repo.OncallNow {
	e.t.Helper()
	rows, err := e.svc.Now(e.as("admin"))
	if err != nil {
		e.t.Fatal(err)
	}
	for _, r := range rows {
		if r.GroupID == e.groupID {
			return r
		}
	}
	e.t.Fatalf("group %s not in now rows: %+v", e.groupID, rows)
	return repo.OncallNow{}
}

func TestOncallRotationFallback(t *testing.T) {
	e := newOenv(t)
	// manager role has routing:read in the default matrix; the v1 rotation
	// must answer with the agent when no shift covers now.
	row := e.now()
	if row.Source != "rotation" {
		t.Fatalf("v1 rotation must answer: %+v", row)
	}
	if row.UserID != e.users["agent"] {
		t.Fatalf("rotation user: %+v", row)
	}
}

func TestOncallShiftBeatsRotation(t *testing.T) {
	e := newOenv(t)
	ctx := e.as("admin")
	now := time.Now().UTC()

	if _, err := e.svc.Create(ctx, ShiftInput{
		Group: "rotary", User: e.users["agent"],
		StartsAt: now.Add(-time.Hour), EndsAt: now.Add(time.Hour),
	}); err != nil {
		t.Fatal(err)
	}
	if row := e.now(); row.Source != "schedule" {
		t.Fatalf("shift must beat rotation: %+v", row)
	}
	// A second covering window owned by an override flips the answer.
	if _, err := e.svc.Create(ctx, ShiftInput{
		Group: "rotary", User: e.users["admin"],
		StartsAt: now.Add(-30 * time.Minute), EndsAt: now.Add(30 * time.Minute), Kind: "override",
	}); err != nil {
		t.Fatal(err)
	}
	if row := e.now(); row.Source != "override" || row.UserID != e.users["admin"] {
		t.Fatalf("override must win: %+v", row)
	}
}

func TestLaterOverrideBeatsEarlierOverride(t *testing.T) {
	e := newOenv(t)
	ctx := e.as("admin")
	now := time.Now().UTC()

	// A week-long override is covered by a narrower override that started later.
	// A schedule that started even later must not beat either override.
	if _, err := e.svc.Create(ctx, ShiftInput{
		Group: "rotary", User: e.users["agent"], Kind: "override",
		StartsAt: now.Add(-6 * 24 * time.Hour), EndsAt: now.Add(24 * time.Hour),
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := e.svc.Create(ctx, ShiftInput{
		Group: "rotary", User: e.users["admin"], Kind: "override",
		StartsAt: now.Add(-time.Hour), EndsAt: now.Add(2 * time.Hour),
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := e.svc.Create(ctx, ShiftInput{
		Group: "rotary", User: e.users["requester"], Kind: "schedule",
		StartsAt: now.Add(-time.Minute), EndsAt: now.Add(time.Hour),
	}); err != nil {
		t.Fatal(err)
	}

	row := e.now()
	if row.Source != "override" || row.UserID != e.users["admin"] {
		t.Fatalf("later override must win over the earlier override and the schedule: %+v", row)
	}
	uid, err := repo.NewOncall(e.pool).AssignedOncallUser(context.Background(), e.tenantID, e.groupID, now)
	if err != nil {
		t.Fatal(err)
	}
	if uid != e.users["admin"] {
		t.Fatalf("AssignedOncallUser = %s, want later override %s", uid, e.users["admin"])
	}
}

func TestOncallValidationAndAuthz(t *testing.T) {
	e := newOenv(t)
	ctx := e.as("admin")
	now := time.Now().UTC()

	if _, err := e.svc.Create(ctx, ShiftInput{Group: "rotary", User: e.users["agent"],
		StartsAt: now, EndsAt: now.Add(-time.Hour)}); err == nil {
		t.Fatal("backwards window must fail")
	}
	if _, err := e.svc.Create(ctx, ShiftInput{Group: "rotary", User: "ghost@example.test",
		StartsAt: now, EndsAt: now.Add(time.Hour)}); err == nil {
		t.Fatal("unknown user must fail")
	}
	if _, err := e.svc.Create(ctx, ShiftInput{Group: "no-such-group", User: e.users["agent"],
		StartsAt: now, EndsAt: now.Add(time.Hour)}); err == nil {
		t.Fatal("unknown group must fail")
	}
	if _, err := e.svc.Create(ctx, ShiftInput{Group: "rotary", User: e.users["agent"],
		StartsAt: now, EndsAt: now.Add(31 * 24 * time.Hour)}); err == nil {
		t.Fatal("month-long shift must fail")
	}
	shift, err := e.svc.Create(ctx, ShiftInput{Group: "rotary", User: e.users["agent"],
		StartsAt: now, EndsAt: now.Add(time.Hour)})
	if err != nil {
		t.Fatal(err)
	}
	if err := e.svc.Delete(e.as("agent"), shift.ID); err == nil {
		t.Fatal("agent lacks routing:manage — delete must fail")
	}
	if err := e.svc.Delete(ctx, shift.ID); err != nil {
		t.Fatal(err)
	}
	if err := e.svc.Delete(ctx, shift.ID); err == nil {
		t.Fatal("second delete must report not-found")
	}
	if _, err := e.svc.Now(e.as("requester")); err == nil {
		t.Fatal("requester must be denied the on-call board")
	}
}

func TestOncallExpand(t *testing.T) {
	e := newOenv(t)
	ctx := e.as("admin")

	if _, err := e.svc.Expand(ctx, ExpandInput{Group: "rotary", Weekday: "mon",
		Start: "09:00", Hours: 24, Weeks: 0, Users: []string{e.users["agent"]}}); err == nil {
		t.Fatal("weeks must be 1..26")
	}
	shifts, err := e.svc.Expand(ctx, ExpandInput{Group: "rotary", Weekday: "mon",
		Start: "09:00", Hours: 24, Weeks: 3, Users: []string{e.users["agent"], e.users["admin"]}})
	if err != nil {
		t.Fatal(err)
	}
	if len(shifts) != 3 {
		t.Fatalf("3 weeks → 3 shifts: %d", len(shifts))
	}
	if shifts[0].UserID != e.users["agent"] || shifts[1].UserID != e.users["admin"] ||
		shifts[2].UserID != e.users["agent"] {
		t.Fatalf("users must rotate weekly: %+v", shifts)
	}
	if !shifts[1].StartsAt.After(shifts[0].StartsAt) {
		t.Fatal("shifts must march forward a week at a time")
	}
	// Explicit window: the third week lands past the default 14-day horizon.
	list, err := e.svc.List(ctx, "rotary", time.Now().UTC().AddDate(0, 0, -1), time.Now().UTC().AddDate(0, 0, 40))
	if err != nil {
		t.Fatal(err)
	}
	if len(list) != 3 {
		t.Fatalf("list must show the rota: %d", len(list))
	}
}
