package repo

import (
	"context"
	"errors"
	"time"

	"github.com/shaneburrell/quikticket/internal/db"
)

// ErrOncallNotFound distinguishes "that shift is gone" from a store failure.
var ErrOncallNotFound = errors.New("oncall: shift not found")

// OncallShift is one scheduled (or override) window for a group.
type OncallShift struct {
	ID       string    `json:"id"`
	GroupID  string    `json:"group_id"`
	UserID   string    `json:"user_id"`
	UserName string    `json:"user_name"`
	StartsAt time.Time `json:"starts_at"`
	EndsAt   time.Time `json:"ends_at"`
	Kind     string    `json:"kind"` // schedule | override
	Note     string    `json:"note,omitempty"`
}

// OncallNow answers "who holds the phone for this group right now". Source is
// override|shift when a shift covers `at`, rotation when only the v1
// groups.on_call arithmetic applies, none when nobody is reachable.
type OncallNow struct {
	GroupID   string `json:"group_id"`
	GroupKey  string `json:"group_key"`
	GroupName string `json:"group_name"`
	UserID    string `json:"user_id,omitempty"`
	UserName  string `json:"user_name,omitempty"`
	Source    string `json:"source"`
	EndsAt    string `json:"ends_at,omitempty"`
}

// OncallRoutes: on-call shift SQL (Day 14).
type OncallRoutes struct{ Q db.Querier }

// NewOncall builds the on-call store.
func NewOncall(q db.Querier) *OncallRoutes { return &OncallRoutes{Q: q} }

const oncallCols = `s.id::text, s.group_id::text, s.user_id::text,
	COALESCE(NULLIF(u.display_name, ''), u.email),
	s.starts_at, s.ends_at, s.kind, s.note`

const oncallFrom = ` FROM on_call_shifts s JOIN users u ON u.id = s.user_id`

func scanOncall(row interface{ Scan(...any) error }) (OncallShift, error) {
	var o OncallShift
	err := row.Scan(&o.ID, &o.GroupID, &o.UserID, &o.UserName,
		&o.StartsAt, &o.EndsAt, &o.Kind, &o.Note)
	return o, err
}

// ResolveUser accepts a user id or email within the tenant and returns the
// id plus a display name. Membership is required: an account that is not in
// this tenant cannot hold this tenant's phone.
// TenantTimezone is the IANA zone stored on the tenant. An empty value means
// the caller should keep UTC.
func (r *OncallRoutes) TenantTimezone(ctx context.Context, tenantID string) (string, error) {
	var tz string
	err := r.Q.QueryRow(ctx, `SELECT timezone FROM tenants WHERE id = $1::uuid`, tenantID).Scan(&tz)
	return tz, err
}

func (r *OncallRoutes) ResolveUser(ctx context.Context, tenantID, ref string) (string, string, error) {
	var id, name string
	err := r.Q.QueryRow(ctx, `
		SELECT u.id::text, COALESCE(NULLIF(u.display_name, ''), u.email)
		FROM users u JOIN memberships m ON m.user_id = u.id AND m.tenant_id = $1
		WHERE u.id::text = $2 OR lower(u.email) = lower($2)`, tenantID, ref).
		Scan(&id, &name)
	return id, name, err
}

// OncallUserByID is the display-name lookup for rotation fallbacks.
func (r *OncallRoutes) OncallUserByID(ctx context.Context, tenantID, userID string) (string, error) {
	var name string
	err := r.Q.QueryRow(ctx, `
		SELECT COALESCE(NULLIF(u.display_name, ''), u.email)
		FROM users u JOIN memberships m ON m.user_id = u.id AND m.tenant_id = $1
		WHERE u.id = $2::uuid`, tenantID, userID).Scan(&name)
	return name, err
}

// InsertOncall stores one shift.
func (r *OncallRoutes) InsertOncall(ctx context.Context, tenantID, groupID, userID string, startsAt, endsAt time.Time, kind, note, createdBy string) (OncallShift, error) {
	row := r.Q.QueryRow(ctx, `
		INSERT INTO on_call_shifts (tenant_id, group_id, user_id, starts_at, ends_at, kind, note, created_by)
		VALUES ($1, $2::uuid, $3::uuid, $4, $5, $6, $7, NULLIF($8,'')::uuid)
		RETURNING id::text`,
		tenantID, groupID, userID, startsAt, endsAt, kind, note, createdBy)
	var id string
	if err := row.Scan(&id); err != nil {
		return OncallShift{}, err
	}
	return r.GetOncall(ctx, tenantID, id)
}

// GetOncall fetches one shift by id.
func (r *OncallRoutes) GetOncall(ctx context.Context, tenantID, id string) (OncallShift, error) {
	row := r.Q.QueryRow(ctx, `SELECT `+oncallCols+oncallFrom+`
		WHERE s.tenant_id = $1 AND s.id = $2::uuid`, tenantID, id)
	o, err := scanOncall(row)
	if db.IsNotFound(err) {
		return o, ErrOncallNotFound
	}
	return o, err
}

// ListOncall lists shifts overlapping [from, to), optionally one group.
// groupID arrives as untyped SQL NULL when absent; because an empty string
// never reaches the parameter, the single ::uuid cast cannot raise 22P02 and
// the uuid IS NULL arm behaves without any OR short-circuit assumption.
func (r *OncallRoutes) ListOncall(ctx context.Context, tenantID, groupID string, from, to time.Time) ([]OncallShift, error) {
	var gid any
	if groupID != "" {
		gid = groupID
	}
	rows, err := r.Q.Query(ctx, `SELECT `+oncallCols+oncallFrom+`
		WHERE s.tenant_id = $1 AND s.starts_at < $3 AND s.ends_at > $2
		  AND ($4::uuid IS NULL OR s.group_id = $4::uuid)
		ORDER BY s.starts_at, (s.kind = 'override') DESC LIMIT 200`,
		tenantID, from, to, gid)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []OncallShift
	for rows.Next() {
		o, err := scanOncall(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, o)
	}
	return out, rows.Err()
}

// DeleteOncall removes one shift.
func (r *OncallRoutes) DeleteOncall(ctx context.Context, tenantID, id string) error {
	tag, err := r.Q.Exec(ctx, `DELETE FROM on_call_shifts WHERE tenant_id = $1 AND id::text = $2`, tenantID, id)
	if err != nil {
		return err
	}
	if tag.RowsAffected() == 0 {
		return ErrOncallNotFound
	}
	return nil
}

// AssignedOncallUser returns the user whose shift covers `at` for the group.
// Override beats schedule. Among covering rows of that winning kind, the
// latest starts_at wins (the shift that took over); created_at breaks ties.
// Empty string means no shift — the caller decides what fallback (the v1
// rotation) applies. One cheap indexed query because the routing engine runs
// it inside every on_call assignment.
func (r *OncallRoutes) AssignedOncallUser(ctx context.Context, tenantID, groupID string, at time.Time) (string, error) {
	var uid string
	err := r.Q.QueryRow(ctx, `
		SELECT user_id::text FROM on_call_shifts
		WHERE tenant_id = $1 AND group_id = $2::uuid AND starts_at <= $3 AND ends_at > $3
		ORDER BY (kind = 'override') DESC, starts_at DESC, created_at DESC
		LIMIT 1`, tenantID, groupID, at).Scan(&uid)
	if db.IsNotFound(err) {
		return "", nil
	}
	return uid, err
}

// OnOncallNow fetches the covering shift for one group. Same precedence as
// AssignedOncallUser: override beats schedule, then the latest starts_at.
func (r *OncallRoutes) OnOncallNow(ctx context.Context, tenantID, groupID string, at time.Time) (OncallShift, bool, error) {
	row := r.Q.QueryRow(ctx, `SELECT `+oncallCols+oncallFrom+`
		WHERE s.tenant_id = $1 AND s.group_id = $2::uuid AND s.starts_at <= $3 AND s.ends_at > $3
		ORDER BY (s.kind = 'override') DESC, s.starts_at DESC, s.created_at DESC
		LIMIT 1`, tenantID, groupID, at)
	o, err := scanOncall(row)
	if db.IsNotFound(err) {
		return OncallShift{}, false, nil
	}
	return o, err == nil, err
}
