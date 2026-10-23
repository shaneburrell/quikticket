package problem

import (
	"context"
	"fmt"
	"time"

	"github.com/shaneburrell/quikticket/internal/authz"
	"github.com/shaneburrell/quikticket/internal/repo"
	"github.com/shaneburrell/quikticket/internal/tenant"
	"github.com/shaneburrell/quikticket/internal/tickets"
)

// alertDampening is how long a fingerprint may flap before a new incident is
// opened. The alert row already stores resolved_at, so the window does not
// need its own column.
const alertDampening = 30 * time.Minute

func (s *Service) withinAlertDampening(prev repo.MonitoringAlert) bool {
	if prev.ID == "" || prev.Status != "resolved" || prev.ResolvedAt == nil || prev.TicketID == "" {
		return false
	}
	return s.now().Sub(prev.ResolvedAt.UTC()) <= alertDampening
}

// withSystemActor is the ingesting user, scoped to their tenant, acting as
// the monitoring automation. Via is system and the grant is the admin set so
// workflow moves are not blocked by the caller's ticket permissions. The
// parent context (and its transaction) is preserved.
func withSystemActor(ctx context.Context, a tenant.Actor) context.Context {
	sys := tenant.Actor{
		UserID:   a.UserID,
		Email:    a.Email,
		Name:     a.Name,
		TenantID: a.TenantID,
		Tenant:   a.Tenant,
		Role:     tenant.RoleAdmin,
		Via:      "system",
	}
	ctx = tenant.WithActor(ctx, sys)
	return authz.WithGrant(ctx, authz.GrantFor(sys, nil))
}

func (s *Service) openAlertTicket(ctx context.Context, a tenant.Actor, title, description, severity string) (repo.Ticket, error) {
	// Status is left empty so tickets.Service picks the type's default, which
	// is the open-category status — not a hardcoded name.
	tkt, err := s.ticketSvc().Create(withSystemActor(ctx, a), tickets.CreateInput{
		Type:        "incident",
		Title:       title,
		Description: description,
		Impact:      severity,
		Urgency:     severity,
		Priority:    severity,
		Tags:        []string{"monitoring", "auto-alert"},
		Source:      "api",
	})
	if err != nil {
		return repo.Ticket{}, fmt.Errorf("problem: open alert incident: %w", err)
	}
	return tkt, nil
}

func (s *Service) resolveAlertTicket(ctx context.Context, a tenant.Actor, ticketID, fingerprint string) error {
	note := fmt.Sprintf("Monitoring alert `%s` reported recovery; incident auto-resolved.", fingerprint)
	return s.moveTicketToCategory(ctx, a, ticketID, "resolved", note, true)
}

func (s *Service) ticketCategory(ctx context.Context, tenantID, ticketID string) (string, error) {
	tr := repo.NewTickets(s.repo(ctx).Q)
	tkt, err := tr.GetTicket(ctx, tenantID, ticketID, "")
	if err != nil {
		return "", err
	}
	statuses, err := tr.Statuses(ctx, tenantID, tkt.TicketTypeID)
	if err != nil {
		return "", err
	}
	return statusCategory(statuses, tkt.Status), nil
}

func (s *Service) reopenAlertTicket(ctx context.Context, a tenant.Actor, ticketID, fingerprint string) error {
	note := fmt.Sprintf("Monitoring alert `%s` fired again inside the dampening window; incident reopened.", fingerprint)
	return s.moveTicketToCategory(ctx, a, ticketID, "open", note, false)
}

// moveTicketToCategory walks the ticket's own workflow to a status in
// category. Already-terminal tickets are left alone on resolve. The status
// name comes from the category, never from a hardcoded label.
func (s *Service) moveTicketToCategory(ctx context.Context, a tenant.Actor, ticketID, category, note string, skipTerminal bool) error {
	tr := repo.NewTickets(s.repo(ctx).Q)
	tkt, err := tr.GetTicket(ctx, a.TenantID, ticketID, "")
	if err != nil {
		return fmt.Errorf("problem: alert ticket %s: %w", ticketID, err)
	}
	statuses, err := tr.Statuses(ctx, a.TenantID, tkt.TicketTypeID)
	if err != nil {
		return err
	}
	curCat := statusCategory(statuses, tkt.Status)
	if skipTerminal && (curCat == "resolved" || curCat == "closed" || curCat == "canceled") {
		return nil
	}
	if curCat == category {
		return nil
	}
	edges, err := tr.Transitions(ctx, a.TenantID, tkt.TicketTypeID)
	if err != nil {
		return err
	}
	path, ok := pathToCategory(edges, statuses, tkt.Status, category)
	if !ok {
		return fmt.Errorf("problem: no workflow path from %s to a %s status", tkt.Status, category)
	}
	sys := withSystemActor(ctx, a)
	for _, edge := range path {
		in := tickets.TransitionInput{
			To:         edge.ToStatus,
			Comment:    note,
			Visibility: "public",
			Fields:     fieldsForEdge(edge, a.UserID),
		}
		if _, _, err := s.ticketSvc().Transition(sys, ticketID, in); err != nil {
			return fmt.Errorf("problem: alert ticket %s → %s: %w", edge.FromStatus, edge.ToStatus, err)
		}
	}
	return nil
}

func statusCategory(statuses []repo.Status, name string) string {
	for _, st := range statuses {
		if st.Name == name {
			return st.Category
		}
	}
	return ""
}

func pathToCategory(edges []repo.Transition, statuses []repo.Status, from, category string) ([]repo.Transition, bool) {
	if statusCategory(statuses, from) == category {
		return nil, true
	}
	type node struct {
		status string
		path   []repo.Transition
	}
	queue := []node{{status: from}}
	seen := map[string]bool{from: true}
	for len(queue) > 0 {
		cur := queue[0]
		queue = queue[1:]
		for _, edge := range edges {
			if edge.FromStatus != cur.status || seen[edge.ToStatus] {
				continue
			}
			next := append(append([]repo.Transition{}, cur.path...), edge)
			if statusCategory(statuses, edge.ToStatus) == category {
				return next, true
			}
			seen[edge.ToStatus] = true
			queue = append(queue, node{status: edge.ToStatus, path: next})
		}
	}
	return nil, false
}

func fieldsForEdge(edge repo.Transition, actorID string) map[string]any {
	if len(edge.RequiredFields) == 0 {
		return nil
	}
	fields := map[string]any{}
	custom := map[string]any{}
	for _, f := range edge.RequiredFields {
		switch f {
		case "assignee_id":
			if actorID != "" {
				fields["assignee_id"] = actorID
			}
		case "custom.resolution_code":
			custom["resolution_code"] = "no_longer_occurred"
		}
	}
	if len(custom) > 0 {
		fields["custom"] = custom
	}
	if len(fields) == 0 {
		return nil
	}
	return fields
}
