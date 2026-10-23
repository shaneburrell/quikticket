package httpapi

import (
	"errors"
	"net/http"
	"strconv"

	"github.com/go-chi/chi/v5"

	"github.com/shaneburrell/quikticket/internal/authz"
	"github.com/shaneburrell/quikticket/internal/cmdb"
)

// writeCMDBError maps cmdb domain errors onto problem+json — same contract as
// the SLA mapper next door.
func writeCMDBError(w http.ResponseWriter, r *http.Request, err error) bool {
	var denied authz.ErrDenied
	switch {
	case errors.As(err, &denied):
		writeProblem(w, r, http.StatusForbidden, "permission_denied", err.Error())
	case errors.Is(err, cmdb.ErrInvalid), errors.Is(err, cmdb.ErrCycle):
		writeProblem(w, r, http.StatusBadRequest, "invalid_input", err.Error())
	case errors.Is(err, cmdb.ErrNotFound):
		writeProblem(w, r, http.StatusNotFound, "not_found", err.Error())
	case errors.Is(err, cmdb.ErrNoActor):
		writeProblem(w, r, http.StatusUnauthorized, "unauthenticated", "sign in first")
	default:
		return false
	}
	return true
}

func failCMDB(w http.ResponseWriter, r *http.Request, s *Server, err error) {
	if !writeCMDBError(w, r, err) {
		s.serverError(w, r, err)
	}
}

// --- ci types ------------------------------------------------------------------

func (s *Server) handleCITypesList(w http.ResponseWriter, r *http.Request) {
	types, err := s.CMDB.ListTypes(r.Context())
	if err != nil {
		failCMDB(w, r, s, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"types": types})
}

func (s *Server) handleCITypeUpsert(w http.ResponseWriter, r *http.Request) {
	var in cmdb.TypeInput
	if !decodeJSON(w, r, &in) {
		return
	}
	id, err := s.CMDB.UpsertType(r.Context(), chi.URLParam(r, "name"), in)
	if err != nil {
		failCMDB(w, r, s, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"id": id})
}

func (s *Server) handleCITypeDelete(w http.ResponseWriter, r *http.Request) {
	if err := s.CMDB.DeleteType(r.Context(), chi.URLParam(r, "id")); err != nil {
		failCMDB(w, r, s, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// --- configuration items ---------------------------------------------------------

func (s *Server) handleCISearch(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	limit, ok := queryInt(w, r, "limit")
	if !ok {
		return
	}
	offset, ok := queryInt(w, r, "offset")
	if !ok {
		return
	}
	owner, err := ownerFilter(q.Get("owner"), s.actorID(r))
	if err != nil {
		writeProblem(w, r, http.StatusBadRequest, "invalid_filter", err.Error())
		return
	}
	cis, total, err := s.CMDB.Search(r.Context(), cmdb.Filters{
		Q: q.Get("q"), Class: q.Get("class"), Type: q.Get("type"),
		Status: q.Get("status"), Criticality: q.Get("criticality"),
		OwnerID: owner, Source: q.Get("source"),
		Limit: limit, Offset: offset,
	})
	if err != nil {
		failCMDB(w, r, s, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"cis": cis, "total": total})
}

func (s *Server) handleCIGet(w http.ResponseWriter, r *http.Request) {
	ci, err := s.CMDB.Get(r.Context(), chi.URLParam(r, "ref"))
	if err != nil {
		failCMDB(w, r, s, err)
		return
	}
	writeJSON(w, http.StatusOK, ci)
}

func (s *Server) handleCICreate(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Name string `json:"name"`
		cmdb.CIInput
	}
	if !decodeJSON(w, r, &body) {
		return
	}
	id, err := s.CMDB.Create(r.Context(), body.Name, body.CIInput)
	if err != nil {
		failCMDB(w, r, s, err)
		return
	}
	writeJSON(w, http.StatusCreated, map[string]any{"id": id})
}

func (s *Server) handleCIUpdate(w http.ResponseWriter, r *http.Request) {
	var in cmdb.CIInput
	if !decodeJSON(w, r, &in) {
		return
	}
	ci, err := s.CMDB.Update(r.Context(), chi.URLParam(r, "ref"), in)
	if err != nil {
		failCMDB(w, r, s, err)
		return
	}
	writeJSON(w, http.StatusOK, ci)
}

func (s *Server) handleCIDelete(w http.ResponseWriter, r *http.Request) {
	if err := s.CMDB.Delete(r.Context(), chi.URLParam(r, "ref")); err != nil {
		failCMDB(w, r, s, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (s *Server) handleCIMerge(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Into string `json:"into"`
	}
	if !decodeJSON(w, r, &body) {
		return
	}
	if err := s.CMDB.Merge(r.Context(), chi.URLParam(r, "ref"), body.Into); err != nil {
		failCMDB(w, r, s, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// --- relationships + impact --------------------------------------------------------

func (s *Server) handleCIRelationships(w http.ResponseWriter, r *http.Request) {
	rels, err := s.CMDB.Relationships(r.Context(), chi.URLParam(r, "ref"))
	if err != nil {
		failCMDB(w, r, s, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"relationships": rels})
}

func (s *Server) handleRelationshipAdd(w http.ResponseWriter, r *http.Request) {
	var in cmdb.RelationshipInput
	if !decodeJSON(w, r, &in) {
		return
	}
	id, err := s.CMDB.AddRelationship(r.Context(), in)
	if err != nil {
		failCMDB(w, r, s, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"id": id})
}

func (s *Server) handleRelationshipDelete(w http.ResponseWriter, r *http.Request) {
	if err := s.CMDB.DeleteRelationship(r.Context(), chi.URLParam(r, "id")); err != nil {
		failCMDB(w, r, s, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (s *Server) handleCIImpact(w http.ResponseWriter, r *http.Request) {
	depth, _ := strconv.Atoi(r.URL.Query().Get("depth"))
	rows, err := s.CMDB.Impact(r.Context(), chi.URLParam(r, "ref"),
		r.URL.Query().Get("direction"), depth)
	if err != nil {
		failCMDB(w, r, s, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"impacts": rows, "total": len(rows)})
}

func (s *Server) handleCMDBGraph(w http.ResponseWriter, r *http.Request) {
	g, err := s.CMDB.Graph(r.Context())
	if err != nil {
		failCMDB(w, r, s, err)
		return
	}
	writeJSON(w, http.StatusOK, g)
}

// --- business services ---------------------------------------------------------------

func (s *Server) handleServicesList(w http.ResponseWriter, r *http.Request) {
	svcs, err := s.CMDB.ListServices(r.Context())
	if err != nil {
		failCMDB(w, r, s, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"services": svcs})
}

func (s *Server) handleServiceUpsert(w http.ResponseWriter, r *http.Request) {
	var in cmdb.ServiceInput
	if !decodeJSON(w, r, &in) {
		return
	}
	id, err := s.CMDB.UpsertService(r.Context(), chi.URLParam(r, "name"), in)
	if err != nil {
		failCMDB(w, r, s, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"id": id})
}

func (s *Server) handleServiceDelete(w http.ResponseWriter, r *http.Request) {
	if err := s.CMDB.DeleteService(r.Context(), chi.URLParam(r, "id")); err != nil {
		failCMDB(w, r, s, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// --- maintenance windows -----------------------------------------------------------------

func (s *Server) handleWindowsList(w http.ResponseWriter, r *http.Request) {
	wins, err := s.CMDB.ListWindows(r.Context())
	if err != nil {
		failCMDB(w, r, s, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"windows": wins})
}

func (s *Server) handleWindowUpsert(w http.ResponseWriter, r *http.Request) {
	var in cmdb.WindowInput
	if !decodeJSON(w, r, &in) {
		return
	}
	id, err := s.CMDB.UpsertWindow(r.Context(), chi.URLParam(r, "name"), in)
	if err != nil {
		failCMDB(w, r, s, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"id": id})
}

func (s *Server) handleWindowDelete(w http.ResponseWriter, r *http.Request) {
	if err := s.CMDB.DeleteWindow(r.Context(), chi.URLParam(r, "id")); err != nil {
		failCMDB(w, r, s, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (s *Server) handleCIActiveWindows(w http.ResponseWriter, r *http.Request) {
	wins, err := s.CMDB.ActiveWindows(r.Context(), chi.URLParam(r, "ref"))
	if err != nil {
		failCMDB(w, r, s, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"windows": wins})
}

// --- assets / contracts / licenses -----------------------------------------------------------

func (s *Server) handleAssetsSearch(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	limit, ok := queryInt(w, r, "limit")
	if !ok {
		return
	}
	offset, ok := queryInt(w, r, "offset")
	if !ok {
		return
	}
	assets, total, err := s.CMDB.SearchAssets(r.Context(), q.Get("q"), q.Get("status"), q.Get("class"), limit, offset)
	if err != nil {
		failCMDB(w, r, s, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"assets": assets, "total": total})
}

func (s *Server) handleAssetUpsert(w http.ResponseWriter, r *http.Request) {
	var in cmdb.AssetInput
	if !decodeJSON(w, r, &in) {
		return
	}
	id, err := s.CMDB.UpsertAsset(r.Context(), chi.URLParam(r, "tag"), in)
	if err != nil {
		failCMDB(w, r, s, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"id": id})
}

func (s *Server) handleAssetDelete(w http.ResponseWriter, r *http.Request) {
	if err := s.CMDB.DeleteAsset(r.Context(), chi.URLParam(r, "id")); err != nil {
		failCMDB(w, r, s, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (s *Server) handleAssetCheckout(w http.ResponseWriter, r *http.Request) {
	var in cmdb.AssetCheckoutInput
	if !decodeJSON(w, r, &in) {
		return
	}
	ev, err := s.CMDB.CheckoutAsset(r.Context(), chi.URLParam(r, "tag"), in)
	if err != nil {
		failCMDB(w, r, s, err)
		return
	}
	writeJSON(w, http.StatusOK, ev)
}

func (s *Server) handleAssetCheckin(w http.ResponseWriter, r *http.Request) {
	var in cmdb.AssetCheckinInput
	if r.ContentLength > 0 {
		if !decodeJSON(w, r, &in) {
			return
		}
	}
	ev, err := s.CMDB.CheckinAsset(r.Context(), chi.URLParam(r, "tag"), in)
	if err != nil {
		failCMDB(w, r, s, err)
		return
	}
	writeJSON(w, http.StatusOK, ev)
}

func (s *Server) handleAssetCustodyList(w http.ResponseWriter, r *http.Request) {
	items, err := s.CMDB.ListAssetCustody(r.Context(), chi.URLParam(r, "tag"))
	if err != nil {
		failCMDB(w, r, s, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"custody": items})
}

func (s *Server) handleContractsList(w http.ResponseWriter, r *http.Request) {
	cs, err := s.CMDB.ListContracts(r.Context())
	if err != nil {
		failCMDB(w, r, s, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"contracts": cs})
}

func (s *Server) handleContractUpsert(w http.ResponseWriter, r *http.Request) {
	var in cmdb.ContractInput
	if !decodeJSON(w, r, &in) {
		return
	}
	id, err := s.CMDB.UpsertContract(r.Context(), chi.URLParam(r, "number"), in)
	if err != nil {
		failCMDB(w, r, s, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"id": id})
}

func (s *Server) handleContractDelete(w http.ResponseWriter, r *http.Request) {
	if err := s.CMDB.DeleteContract(r.Context(), chi.URLParam(r, "id")); err != nil {
		failCMDB(w, r, s, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (s *Server) handleLicensesList(w http.ResponseWriter, r *http.Request) {
	ls, err := s.CMDB.ListLicenses(r.Context())
	if err != nil {
		failCMDB(w, r, s, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"licenses": ls})
}

func (s *Server) handleLicenseUpsert(w http.ResponseWriter, r *http.Request) {
	var in cmdb.LicenseInput
	if !decodeJSON(w, r, &in) {
		return
	}
	id, err := s.CMDB.UpsertLicense(r.Context(), chi.URLParam(r, "name"), in)
	if err != nil {
		failCMDB(w, r, s, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"id": id})
}

func (s *Server) handleLicenseDelete(w http.ResponseWriter, r *http.Request) {
	if err := s.CMDB.DeleteLicense(r.Context(), chi.URLParam(r, "id")); err != nil {
		failCMDB(w, r, s, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// --- discovery --------------------------------------------------------------------------------

func (s *Server) handleDiscoveryInventory(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Items []cmdb.InventoryItem `json:"items"`
	}
	if !decodeJSON(w, r, &body) {
		return
	}
	rep, err := s.CMDB.SubmitInventory(r.Context(), body.Items)
	if err != nil {
		failCMDB(w, r, s, err)
		return
	}
	writeJSON(w, http.StatusOK, rep)
}

func (s *Server) handleDiscoveryReconciliation(w http.ResponseWriter, r *http.Request) {
	hours, _ := strconv.Atoi(r.URL.Query().Get("stale_hours"))
	cis, err := s.CMDB.Reconciliation(r.Context(), hours)
	if err != nil {
		failCMDB(w, r, s, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"stale": cis, "total": len(cis)})
}

// --- ticket ↔ ci -------------------------------------------------------------------------------

func (s *Server) handleTicketCIsList(w http.ResponseWriter, r *http.Request) {
	cis, err := s.CMDB.TicketCIs(r.Context(), chi.URLParam(r, "id"))
	if err != nil {
		failCMDB(w, r, s, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"cis": cis})
}

func (s *Server) handleTicketCILink(w http.ResponseWriter, r *http.Request) {
	var body struct {
		CI string `json:"ci"`
	}
	if !decodeJSON(w, r, &body) {
		return
	}
	if err := s.CMDB.LinkTicket(r.Context(), chi.URLParam(r, "id"), body.CI); err != nil {
		failCMDB(w, r, s, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (s *Server) handleTicketCIUnlink(w http.ResponseWriter, r *http.Request) {
	if err := s.CMDB.UnlinkTicket(r.Context(), chi.URLParam(r, "id"), chi.URLParam(r, "ciref")); err != nil {
		failCMDB(w, r, s, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (s *Server) handleCITickets(w http.ResponseWriter, r *http.Request) {
	ts, err := s.CMDB.CITickets(r.Context(), chi.URLParam(r, "ref"))
	if err != nil {
		failCMDB(w, r, s, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"tickets": ts})
}
