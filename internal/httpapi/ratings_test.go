package httpapi

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
)

// Day 10 CSAT + reports contract: only the requester rates (agents are told
// so explicitly), scores are 1..5, the average reflects the latest score, and
// the dashboard summary is staff-only (tickets:read_all keeps requesters out
// of tenant-wide aggregates).
func TestTicketRatingsAndReportSummary(t *testing.T) {
	th := newTicketHarness(t)
	agentHdr, agentCK := th.session(t, th.agentEmail, th.agentPW)
	reqHdr, reqCK := th.session(t, th.reqEmail, th.reqPW)

	rec := th.h.do(http.MethodPost, "/api/v1/tickets",
		map[string]any{"type": "incident", "title": "vpn keeps dropping", "description": "drops every few minutes"},
		reqHdr, reqCK...)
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

	rate := func(hdr map[string]string, ck []*http.Cookie, body map[string]any) *httptest.ResponseRecorder {
		return th.h.do(http.MethodPost, "/api/v1/tickets/"+tk.ID+"/rating", body, hdr, ck...)
	}

	// An agent is not the requester: named refusal, not a silent 404.
	if rec := rate(agentHdr, agentCK, map[string]any{"score": 5}); rec.Result().StatusCode != http.StatusForbidden {
		t.Fatalf("agent rate: %d %s", rec.Result().StatusCode, rec.Body.String())
	}

	// Garbage score is a 400, not a stored nonsense value.
	if rec := rate(reqHdr, reqCK, map[string]any{"score": 6}); rec.Result().StatusCode != http.StatusBadRequest {
		t.Fatalf("score 6: %d", rec.Result().StatusCode)
	}

	// The requester rates their own ticket.
	if rec := rate(reqHdr, reqCK, map[string]any{"score": 4, "comment": "fixed fast"}); rec.Result().StatusCode != http.StatusCreated {
		t.Fatalf("requester rate: %d %s", rec.Result().StatusCode, rec.Body.String())
	}
	// Re-rating replaces rather than averaging the person's two moods.
	if rec := rate(reqHdr, reqCK, map[string]any{"score": 2, "comment": "recurred"}); rec.Result().StatusCode != http.StatusCreated {
		t.Fatalf("re-rate: %d", rec.Result().StatusCode)
	}

	rec = th.h.do(http.MethodGet, "/api/v1/tickets/"+tk.ID+"/rating", nil, reqHdr, reqCK...)
	var view struct {
		Your *struct {
			Score int `json:"score"`
		} `json:"your"`
		Avg   float64 `json:"average"`
		Count int     `json:"count"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &view); err != nil {
		t.Fatal(err)
	}
	if view.Your == nil || view.Your.Score != 2 || view.Count != 1 {
		t.Errorf("rating view = %+v, want your.score 2, count 1", view)
	}

	// Summary: requester has no read_all → 403; agent sees the world.
	if rec := th.h.do(http.MethodGet, "/api/v1/reports/summary", nil, reqHdr, reqCK...); rec.Result().StatusCode != http.StatusForbidden {
		t.Fatalf("requester summary: %d", rec.Result().StatusCode)
	}
	rec = th.h.do(http.MethodGet, "/api/v1/reports/summary?days=7", nil, agentHdr, agentCK...)
	if rec.Result().StatusCode != http.StatusOK {
		t.Fatalf("agent summary: %d %s", rec.Result().StatusCode, rec.Body.String())
	}
	var sum struct {
		WindowDays int `json:"window_days"`
		Tickets    struct {
			Created int `json:"created"`
			Backlog int `json:"backlog"`
		} `json:"tickets"`
		CSAT struct {
			Average float64 `json:"average"`
			Count   int     `json:"count"`
		} `json:"csat"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &sum); err != nil {
		t.Fatal(err)
	}
	if sum.WindowDays != 7 || sum.Tickets.Created < 1 || sum.Tickets.Backlog < 1 {
		t.Errorf("summary tickets = %+v", sum)
	}
	if sum.CSAT.Count < 1 || sum.CSAT.Average == 0 {
		t.Errorf("summary csat = %+v, want the rating we just stored", sum.CSAT)
	}
}
