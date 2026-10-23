package problem

import (
	"context"
	"io"
	"log/slog"
	"testing"

	"github.com/shaneburrell/quikticket/internal/config"
	"github.com/shaneburrell/quikticket/internal/repo"
	"github.com/shaneburrell/quikticket/internal/tenant"
	"github.com/shaneburrell/quikticket/internal/tickets"
)

type fakeTickets struct {
	created tickets.CreateInput
	moved   []tickets.TransitionInput
}

func (f *fakeTickets) Create(_ context.Context, in tickets.CreateInput) (repo.Ticket, error) {
	f.created = in
	return repo.Ticket{ID: "tid", Number: "INC-1001", Status: "triage", StatusCategory: "open"}, nil
}

func (f *fakeTickets) Transition(_ context.Context, _ string, in tickets.TransitionInput) (repo.Ticket, tickets.TransitionView, error) {
	f.moved = append(f.moved, in)
	return repo.Ticket{ID: "tid", Status: in.To}, tickets.TransitionView{To: in.To}, nil
}

func TestOpenAlertTicketUsesService(t *testing.T) {
	f := &fakeTickets{}
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	s := New(&config.Config{}, nil, logger)
	s.SetTickets(f)
	a := tenant.Actor{UserID: "user-1", TenantID: "tenant-1", Email: "ops@example.test", Name: "Ops"}
	tkt, err := s.openAlertTicket(context.Background(), a, "Disk nearly full", "volume at 95%", "high")
	if err != nil {
		t.Fatal(err)
	}
	if tkt.Number != "INC-1001" {
		t.Fatalf("ticket: %+v", tkt)
	}
	if f.created.Type != "incident" || f.created.Title != "Disk nearly full" || f.created.Status != "" {
		t.Fatalf("create input must go through the service without a hardcoded status: %+v", f.created)
	}
	if f.created.Priority != "high" || f.created.Source != "api" {
		t.Fatalf("create input: %+v", f.created)
	}
}

func TestPathToCategoryUsesCategoryNotName(t *testing.T) {
	statuses := []repo.Status{
		{Name: "triage", Category: "open", Sort: 1},
		{Name: "working", Category: "open", Sort: 2},
		{Name: "done", Category: "resolved", Sort: 3},
	}
	edges := []repo.Transition{
		{FromStatus: "triage", ToStatus: "working"},
		{FromStatus: "working", ToStatus: "done", RequiredFields: []string{"assignee_id", "custom.resolution_code"}},
	}
	path, ok := pathToCategory(edges, statuses, "triage", "resolved")
	if !ok || len(path) != 2 || path[1].ToStatus != "done" {
		t.Fatalf("path: ok=%v %+v", ok, path)
	}
	fields := fieldsForEdge(path[1], "user-1")
	if fields["assignee_id"] != "user-1" {
		t.Fatalf("fields: %+v", fields)
	}
}
