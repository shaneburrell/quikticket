package tickets

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"strings"

	"github.com/shaneburrell/quikticket/internal/authz"
	"github.com/shaneburrell/quikticket/internal/db"
	"github.com/shaneburrell/quikticket/internal/repo"
)

// ErrSavedViewNotFound is returned when the caller cannot see the requested view.
var ErrSavedViewNotFound = errors.New("saved view not found")

var savedViewDomain = regexp.MustCompile(`^[a-z][a-z0-9_-]{0,39}$`)

// SaveViewInput is the reusable query and presentation state for one ticket list.
type SaveViewInput struct {
	Name        string          `json:"name"`
	Domain      string          `json:"domain,omitempty"`
	QueryParams json.RawMessage `json:"query_params,omitempty"`
	Columns     []string        `json:"columns,omitempty"`
	ViewMode    string          `json:"view_mode,omitempty"`
	IsShared    bool            `json:"is_shared,omitempty"`
}

// ListSavedViews returns the caller's own views plus shared views in the domain.
func (s *Service) ListSavedViews(ctx context.Context, domain string) ([]repo.SavedView, error) {
	a, _, err := actorFrom(ctx)
	if err != nil {
		return nil, err
	}
	if err := authz.Require(ctx, authz.TicketsRead); err != nil {
		return nil, err
	}
	domain, err = normalizeSavedViewDomain(domain)
	if err != nil {
		return nil, err
	}
	return s.repo(ctx).ListSavedViews(ctx, a.TenantID, a.UserID, domain)
}

// SaveView creates or replaces the caller's view with the same domain and name.
func (s *Service) SaveView(ctx context.Context, in SaveViewInput) (repo.SavedView, error) {
	a, _, err := actorFrom(ctx)
	if err != nil {
		return repo.SavedView{}, err
	}
	if err := authz.Require(ctx, authz.TicketsRead); err != nil {
		return repo.SavedView{}, err
	}
	view, err := prepareSavedView(in)
	if err != nil {
		return repo.SavedView{}, err
	}

	var out repo.SavedView
	err = db.RunInTenantTx(ctx, s.pool, a.TenantID, func(ctx context.Context, q db.Querier) error {
		r := repo.NewTickets(q)
		out, err = r.UpsertSavedView(ctx, a.TenantID, a.UserID, view)
		if err != nil {
			return err
		}
		payload, err := json.Marshal(map[string]any{
			"id": out.ID, "name": out.Name, "domain": out.Domain, "is_shared": out.IsShared,
		})
		if err != nil {
			return err
		}
		return r.AppendOutbox(ctx, repo.OutboxEvent{
			TenantID: a.TenantID, AggregateType: "saved_view", AggregateID: out.ID,
			EventType: "saved_view.saved", Payload: payload,
		})
	})
	return out, err
}

// DeleteSavedView removes an own view. A shared view owned by somebody else may
// only be removed by a caller with tickets:update or admin:*.
func (s *Service) DeleteSavedView(ctx context.Context, idOrName string) error {
	a, grant, err := actorFrom(ctx)
	if err != nil {
		return err
	}
	if err := authz.Require(ctx, authz.TicketsRead); err != nil {
		return err
	}
	idOrName = strings.TrimSpace(idOrName)
	if idOrName == "" {
		return fmt.Errorf("%w: saved view id or name is required", ErrInvalid)
	}

	return db.RunInTenantTx(ctx, s.pool, a.TenantID, func(ctx context.Context, q db.Querier) error {
		r := repo.NewTickets(q)
		view, err := r.SavedViewForDelete(ctx, a.TenantID, a.UserID, idOrName)
		if errors.Is(err, repo.ErrSavedViewNotFound) {
			return ErrSavedViewNotFound
		}
		if err != nil {
			return err
		}
		if view.OwnerID != a.UserID &&
			!grant.Allows(authz.TicketsUpdate) && !grant.Allows(authz.AdminAll) {
			return fmt.Errorf("%w: deleting another user's shared view needs %s", authz.ErrDenied{}, authz.TicketsUpdate)
		}
		if err := r.DeleteSavedView(ctx, a.TenantID, view.ID); err != nil {
			if errors.Is(err, repo.ErrSavedViewNotFound) {
				return ErrSavedViewNotFound
			}
			return err
		}
		payload, err := json.Marshal(map[string]string{
			"id": view.ID, "name": view.Name, "domain": view.Domain,
		})
		if err != nil {
			return err
		}
		return r.AppendOutbox(ctx, repo.OutboxEvent{
			TenantID: a.TenantID, AggregateType: "saved_view", AggregateID: view.ID,
			EventType: "saved_view.deleted", Payload: payload,
		})
	})
}

func prepareSavedView(in SaveViewInput) (repo.SavedView, error) {
	name := strings.TrimSpace(in.Name)
	if name == "" {
		return repo.SavedView{}, fmt.Errorf("%w: saved view name is required", ErrInvalid)
	}
	if len([]rune(name)) > 120 {
		return repo.SavedView{}, fmt.Errorf("%w: saved view name must be 120 characters or fewer", ErrInvalid)
	}
	domain, err := normalizeSavedViewDomain(in.Domain)
	if err != nil {
		return repo.SavedView{}, err
	}
	mode := strings.ToLower(strings.TrimSpace(in.ViewMode))
	if mode == "" {
		mode = "list"
	}
	if !savedViewDomain.MatchString(mode) {
		return repo.SavedView{}, fmt.Errorf("%w: invalid saved view mode", ErrInvalid)
	}

	params := in.QueryParams
	if len(params) == 0 || string(params) == "null" {
		params = json.RawMessage(`{}`)
	}
	var obj map[string]any
	if err := json.Unmarshal(params, &obj); err != nil || obj == nil {
		return repo.SavedView{}, fmt.Errorf("%w: query_params must be a JSON object", ErrInvalid)
	}
	params, err = json.Marshal(obj)
	if err != nil {
		return repo.SavedView{}, fmt.Errorf("%w: invalid query_params", ErrInvalid)
	}

	columns := make([]string, 0, len(in.Columns))
	seen := map[string]bool{}
	for _, raw := range in.Columns {
		column := strings.TrimSpace(raw)
		if column == "" || seen[column] {
			continue
		}
		seen[column] = true
		columns = append(columns, column)
	}
	// Keep this non-nil: pgx sends a nil Go slice as SQL NULL.
	if columns == nil {
		columns = []string{}
	}
	return repo.SavedView{
		Name: name, Domain: domain, QueryParams: params, Columns: columns,
		ViewMode: mode, IsShared: in.IsShared,
	}, nil
}

func normalizeSavedViewDomain(raw string) (string, error) {
	domain := strings.ToLower(strings.TrimSpace(raw))
	if domain == "" {
		domain = "tickets"
	}
	if !savedViewDomain.MatchString(domain) {
		return "", fmt.Errorf("%w: invalid saved view domain", ErrInvalid)
	}
	return domain, nil
}
