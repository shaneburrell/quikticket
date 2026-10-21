package repo

import (
	"context"
	"encoding/json"
	"errors"
	"time"

	"github.com/shaneburrell/quikticket/internal/db"
)

// ErrSavedViewNotFound means no visible saved view matched the supplied id or name.
var ErrSavedViewNotFound = errors.New("tickets: saved view not found")

// SavedView is a reusable set of list filters and presentation preferences.
type SavedView struct {
	ID          string          `json:"id"`
	OwnerID     string          `json:"owner_id"`
	Name        string          `json:"name"`
	Domain      string          `json:"domain"`
	QueryParams json.RawMessage `json:"query_params"`
	Columns     []string        `json:"columns"`
	ViewMode    string          `json:"view_mode"`
	IsShared    bool            `json:"is_shared"`
	CreatedAt   time.Time       `json:"created_at"`
	UpdatedAt   time.Time       `json:"updated_at"`
	Created     bool            `json:"-"`
}

const savedViewColumns = `
	id::text, owner_id::text, name, domain, query_params, columns, view_mode,
	is_shared, created_at, updated_at`

// ListSavedViews returns the caller's views and views shared by another user.
func (r *Tickets) ListSavedViews(ctx context.Context, tenantID, ownerID, domain string) ([]SavedView, error) {
	rows, err := r.Q.Query(ctx, `
		SELECT `+savedViewColumns+`
		FROM saved_views
		WHERE tenant_id = $1 AND domain = $2
		  AND (owner_id = $3::uuid OR is_shared)
		ORDER BY (owner_id = $3::uuid) DESC, lower(name), created_at`, tenantID, domain, ownerID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	out := []SavedView{}
	for rows.Next() {
		var view SavedView
		if err := scanSavedView(rows.Scan, &view); err != nil {
			return nil, err
		}
		out = append(out, view)
	}
	return out, rows.Err()
}

// UpsertSavedView stores one owner-scoped view. Created distinguishes POST's 201
// response from replacement of an existing (domain, owner, name) row.
func (r *Tickets) UpsertSavedView(ctx context.Context, tenantID, ownerID string, view SavedView) (SavedView, error) {
	var out SavedView
	err := r.Q.QueryRow(ctx, `
		INSERT INTO saved_views (
			tenant_id, owner_id, name, domain, query_params, columns, view_mode, is_shared
		) VALUES ($1, $2::uuid, $3, $4, $5, $6, $7, $8)
		ON CONFLICT (tenant_id, domain, owner_id, name) DO UPDATE SET
			query_params = EXCLUDED.query_params,
			columns = EXCLUDED.columns,
			view_mode = EXCLUDED.view_mode,
			is_shared = EXCLUDED.is_shared,
			updated_at = clock_timestamp()
		RETURNING `+savedViewColumns+`, (xmax = 0)`,
		tenantID, ownerID, view.Name, view.Domain, view.QueryParams, view.Columns,
		view.ViewMode, view.IsShared).
		Scan(&out.ID, &out.OwnerID, &out.Name, &out.Domain, &out.QueryParams,
			&out.Columns, &out.ViewMode, &out.IsShared, &out.CreatedAt, &out.UpdatedAt,
			&out.Created)
	return out, err
}

// SavedViewForDelete resolves an id visible to the caller, or the caller's own
// tickets-domain view by name. Private views owned by somebody else stay invisible.
func (r *Tickets) SavedViewForDelete(ctx context.Context, tenantID, ownerID, idOrName string) (SavedView, error) {
	var out SavedView
	err := r.Q.QueryRow(ctx, `
		SELECT `+savedViewColumns+`
		FROM saved_views
		WHERE tenant_id = $1
		  AND (owner_id = $2::uuid OR is_shared)
		  AND (
			id::text = $3
			OR (owner_id = $2::uuid AND domain = 'tickets' AND name = $3)
		  )
		ORDER BY (id::text = $3) DESC
		LIMIT 1`, tenantID, ownerID, idOrName).
		Scan(&out.ID, &out.OwnerID, &out.Name, &out.Domain, &out.QueryParams,
			&out.Columns, &out.ViewMode, &out.IsShared, &out.CreatedAt, &out.UpdatedAt)
	if db.IsNotFound(err) {
		return SavedView{}, ErrSavedViewNotFound
	}
	return out, err
}

// DeleteSavedView removes one already-resolved view.
func (r *Tickets) DeleteSavedView(ctx context.Context, tenantID, id string) error {
	tag, err := r.Q.Exec(ctx, `DELETE FROM saved_views WHERE tenant_id = $1 AND id::text = $2`, tenantID, id)
	if err != nil {
		return err
	}
	if tag.RowsAffected() == 0 {
		return ErrSavedViewNotFound
	}
	return nil
}

func scanSavedView(scan func(dest ...any) error, view *SavedView) error {
	return scan(&view.ID, &view.OwnerID, &view.Name, &view.Domain, &view.QueryParams,
		&view.Columns, &view.ViewMode, &view.IsShared, &view.CreatedAt, &view.UpdatedAt)
}
