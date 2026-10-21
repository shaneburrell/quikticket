package httpapi

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"

	"github.com/shaneburrell/quikticket/internal/repo"
)

// Day 11 governance trail over REST: transitions leave tamper-evident rows,
// managers read them, requesters cannot, the CSV export downloads, and the
// verifier says the chain is intact. (Tamper *detection* itself lives in the
// audit service tests, where the trigger can be poked directly.)
func TestAuditTrailREST(t *testing.T) {
	th := newTicketHarness(t)
	mgrEmail, mgrPW, _ := mkUser(t, th.h, th.tenantIDOr(t), "manager")
	agentHdr, agentCK := th.session(t, th.agentEmail, th.agentPW)
	mgrHdr, mgrCK := th.session(t, mgrEmail, mgrPW)
	reqHdr, reqCK := th.session(t, th.reqEmail, th.reqPW)

	rec := th.h.do(http.MethodPost, "/api/v1/tickets",
		map[string]any{"type": "incident", "title": "audit trail probe"}, agentHdr, agentCK...)
	if rec.Result().StatusCode != http.StatusCreated {
		t.Fatalf("create: %d %s", rec.Result().StatusCode, rec.Body.String())
	}
	var tk struct {
		ID     string `json:"id"`
		Number string `json:"number"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &tk); err != nil {
		t.Fatal(err)
	}
	rec = th.h.do(http.MethodPost, "/api/v1/tickets/"+tk.ID+"/transition",
		map[string]any{"to": "in_progress", "comment": "on it"}, agentHdr, agentCK...)
	if rec.Result().StatusCode != http.StatusOK {
		t.Fatalf("transition: %d %s", rec.Result().StatusCode, rec.Body.String())
	}

	// A requester cannot open the trail.
	if rec := th.h.do(http.MethodGet, "/api/v1/audit", nil, reqHdr, reqCK...); rec.Result().StatusCode != http.StatusForbidden {
		t.Fatalf("requester GET /audit: %d, want 403", rec.Result().StatusCode)
	}

	// The manager sees the transition they are owed, filterable by entity.
	rec = th.h.do(http.MethodGet, "/api/v1/audit?entity=ticket&action=ticket.transition", nil, mgrHdr, mgrCK...)
	if rec.Result().StatusCode != http.StatusOK {
		t.Fatalf("manager GET /audit: %d %s", rec.Result().StatusCode, rec.Body.String())
	}
	var page struct {
		Entries []repo.AuditEntry `json:"entries"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &page); err != nil {
		t.Fatal(err)
	}
	if len(page.Entries) == 0 {
		t.Fatal("ticket transition produced no audit row")
	}
	last := page.Entries[0]
	if last.EntityID != tk.Number {
		t.Errorf("latest entry entity_id = %q, want ticket number %s", last.EntityID, tk.Number)
	}
	if last.Seq < 1 || len(last.RowHash) != 64 {
		t.Errorf("entry seq/hash malformed: %+v", last)
	}

	// The chain verifies.
	rec = th.h.do(http.MethodPost, "/api/v1/audit/verify", map[string]any{}, mgrHdr, mgrCK...)
	if rec.Result().StatusCode != http.StatusOK {
		t.Fatalf("verify: %d %s", rec.Result().StatusCode, rec.Body.String())
	}
	var report struct {
		Valid       bool   `json:"valid"`
		RowsChecked int64  `json:"rows_checked"`
		Reason      string `json:"reason"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &report); err != nil {
		t.Fatal(err)
	}
	if !report.Valid || report.RowsChecked < 1 {
		t.Errorf("verify report = %+v, want valid with rows", report)
	}

	// CSV export streams with the governance header row.
	rec = th.h.do(http.MethodGet, "/api/v1/audit/export?entity=ticket", nil, mgrHdr, mgrCK...)
	if rec.Result().StatusCode != http.StatusOK {
		t.Fatalf("export: %d", rec.Result().StatusCode)
	}
	if ct := rec.Header().Get("Content-Type"); !strings.HasPrefix(ct, "text/csv") {
		t.Errorf("export content-type = %q", ct)
	}
	if !strings.Contains(rec.Body.String(), "ticket.transition") {
		t.Errorf("export body missing transition row: %.200s", rec.Body.String())
	}
}

// tenantIDOr resolves the harness tenant id for mkUser (the harness stores
// the slug, mkUser wants the uuid).
func (th *ticketHarness) tenantIDOr(t *testing.T) string {
	t.Helper()
	var id string
	if err := th.h.pool.QueryRow(t.Context(), `SELECT id FROM tenants WHERE slug = $1`, th.tenant).Scan(&id); err != nil {
		t.Fatal(err)
	}
	return id
}
