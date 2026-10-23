package httpapi

import (
	"encoding/json"
	"errors"
	"net/http"

	"github.com/go-chi/chi/v5"

	"github.com/shaneburrell/quikticket/internal/catalog"
	"github.com/shaneburrell/quikticket/internal/repo"
)

// writeCatalogError maps catalog-domain errors onto problem+json, sharing the
// shape of writeChangeError (candidate refusals are 403, state is 409).
func writeCatalogError(w http.ResponseWriter, r *http.Request, err error) bool {
	switch {
	case errors.Is(err, catalog.ErrInvalid):
		writeProblem(w, r, http.StatusBadRequest, "invalid_input", err.Error())
	case errors.Is(err, catalog.ErrNotFound):
		writeProblem(w, r, http.StatusNotFound, "not_found", err.Error())
	case errors.Is(err, catalog.ErrDenied):
		writeProblem(w, r, http.StatusForbidden, "not_entitled", err.Error())
	case errors.Is(err, repo.ErrNotCandidate):
		writeProblem(w, r, http.StatusForbidden, "not_approver", err.Error())
	case errors.Is(err, catalog.ErrState):
		writeProblem(w, r, http.StatusConflict, "state_conflict", err.Error())
	default:
		return writeCommonError(w, r, err)
	}
	return true
}

func failCatalog(w http.ResponseWriter, r *http.Request, s *Server, err error) {
	if !writeCatalogError(w, r, err) {
		s.serverError(w, r, err)
	}
}

// --- browsing (items + categories management) --------------------------------------

func (s *Server) handleCatalogBrowse(w http.ResponseWriter, r *http.Request) {
	cats, items, err := s.Catalog.Browse(r.Context())
	if err != nil {
		failCatalog(w, r, s, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"categories": cats, "items": items})
}

func (s *Server) handleCatalogCategoryUpsert(w http.ResponseWriter, r *http.Request) {
	var in struct {
		Description string `json:"description"`
		Icon        string `json:"icon"`
		SortOrder   int    `json:"sort_order"`
	}
	if !decodeJSON(w, r, &in) {
		return
	}
	id, err := s.Catalog.UpsertCategory(r.Context(), chi.URLParam(r, "name"), in.Description, in.Icon, in.SortOrder)
	if err != nil {
		failCatalog(w, r, s, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"id": id})
}

func (s *Server) handleCatalogCategoryDelete(w http.ResponseWriter, r *http.Request) {
	name := chi.URLParam(r, "name")
	if err := s.Catalog.DeleteCategoryByName(r.Context(), name); err != nil {
		failCatalog(w, r, s, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"deleted": name})
}

type catalogItemBody struct {
	Category     string          `json:"category"`
	Description  string          `json:"description"`
	Icon         string          `json:"icon"`
	FormSchema   json.RawMessage `json:"form_schema"`
	PriceCents   int64           `json:"price_cents"`
	CostCenter   string          `json:"cost_center"`
	Entitlements json.RawMessage `json:"entitlements"`
	Fulfillment  json.RawMessage `json:"fulfillment"`
	Generates    string          `json:"generates"`
	GenConfig    json.RawMessage `json:"generate_config"`
	ApprovalReq  *bool           `json:"approval_required"`
	IsActive     *bool           `json:"is_active"`
}

func (s *Server) handleCatalogItemUpsert(w http.ResponseWriter, r *http.Request) {
	var body catalogItemBody
	if !decodeJSON(w, r, &body) {
		return
	}
	in := catalog.ItemInput{
		Category: body.Category, Description: body.Description, Icon: body.Icon,
		FormSchema: body.FormSchema, PriceCents: body.PriceCents, CostCenter: body.CostCenter,
		Entitlements: body.Entitlements, Fulfillment: body.Fulfillment,
		Generates: body.Generates, GenConfig: body.GenConfig,
		ApprovalReq: body.ApprovalReq, IsActive: body.IsActive,
	}
	id, err := s.Catalog.UpsertItem(r.Context(), chi.URLParam(r, "name"), in)
	if err != nil {
		failCatalog(w, r, s, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"id": id})
}

func (s *Server) handleCatalogItemDelete(w http.ResponseWriter, r *http.Request) {
	if err := s.Catalog.DeleteItem(r.Context(), chi.URLParam(r, "name")); err != nil {
		failCatalog(w, r, s, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"deleted": chi.URLParam(r, "name")})
}

// --- orders ---------------------------------------------------------------------

func (s *Server) handleCatalogOrder(w http.ResponseWriter, r *http.Request) {
	var in catalog.OrderInput
	if !decodeJSON(w, r, &in) {
		return
	}
	o, err := s.Catalog.Order(r.Context(), in)
	if err != nil {
		failCatalog(w, r, s, err)
		return
	}
	writeJSON(w, http.StatusCreated, o)
}

func (s *Server) handleCatalogOrderSearch(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	limit, ok := queryInt(w, r, "limit")
	if !ok {
		return
	}
	offset, ok := queryInt(w, r, "offset")
	if !ok {
		return
	}
	f := catalog.OrderFilter{State: q.Get("state"), Mine: q.Get("mine") == "true", Limit: limit, Offst: offset}
	orders, total, err := s.Catalog.Search(r.Context(), f)
	if err != nil {
		failCatalog(w, r, s, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"orders": orders, "total": total})
}

func (s *Server) handleCatalogOrderGet(w http.ResponseWriter, r *http.Request) {
	o, err := s.Catalog.Get(r.Context(), chi.URLParam(r, "ref"))
	if err != nil {
		failCatalog(w, r, s, err)
		return
	}
	writeJSON(w, http.StatusOK, o)
}

func (s *Server) handleCatalogOrderAudit(w http.ResponseWriter, r *http.Request) {
	rows, err := s.Catalog.Audit(r.Context(), chi.URLParam(r, "ref"))
	if err != nil {
		failCatalog(w, r, s, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"audit": rows})
}

func (s *Server) handleCatalogDecision(approve bool) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			Comment string `json:"comment"`
		}
		if r.ContentLength > 0 {
			if !decodeJSON(w, r, &body) {
				return
			}
		}
		o, outcome, err := s.Catalog.Decide(r.Context(), chi.URLParam(r, "ref"), approve, body.Comment)
		if err != nil {
			failCatalog(w, r, s, err)
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"order": o, "outcome": outcome})
	}
}

func (s *Server) handleCatalogOrderCancel(w http.ResponseWriter, r *http.Request) {
	o, err := s.Catalog.Cancel(r.Context(), chi.URLParam(r, "ref"))
	if err != nil {
		failCatalog(w, r, s, err)
		return
	}
	writeJSON(w, http.StatusOK, o)
}
