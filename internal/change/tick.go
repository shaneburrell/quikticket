package change

import (
	"context"
	"encoding/json"
	"fmt"
	"time"

	"github.com/shaneburrell/quikticket/internal/db"
	"github.com/shaneburrell/quikticket/internal/repo"
)

// TickOnce escalates approval steps nobody decided before their due time.
// One worker holds the leader lock (worker package), and every escalation is
// additionally guarded by escalated_at IS NULL, so replays and replicas are
// both safe. The ladder: user step → its escalate_role; role step steps one
// level up (manager → admin); the new window is another 4 hours.
func (s *Service) TickOnce(ctx context.Context) error {
	const pageSize = 200
	var after time.Time
	var afterID string
	for {
		page, err := repo.NewChange(s.pool).ListTenantIDs(ctx, after, afterID, pageSize)
		if err != nil {
			return fmt.Errorf("change: list tenants: %w", err)
		}
		if len(page) == 0 {
			return nil
		}
		for _, t := range page {
			if err := s.escalateTenant(ctx, t.ID); err != nil {
				s.logger.Error("change escalation pass failed", "tenant", t.ID, "err", err)
			}
		}
		last := page[len(page)-1]
		after, afterID = last.CreatedAt, last.ID
		if len(page) < pageSize {
			return nil
		}
	}
}

func (s *Service) escalateTenant(ctx context.Context, tenantID string) error {
	steps, err := s.repo(ctx).DueEscalations(ctx, tenantID, 25)
	if err != nil {
		return fmt.Errorf("change: due steps: %w", err)
	}
	for _, st := range steps {
		kind, ref := escalateTo(st)
		var escalated bool
		err := db.RunInTenantTx(ctx, s.pool, tenantID, func(ctx context.Context, q db.Querier) error {
			r := repo.NewChange(q)
			ok, err := r.EscalateStep(ctx, st.ID, kind, ref, 240)
			if err != nil || !ok {
				return err
			}
			escalated = true
			changeID, number, subject, err := r.ApprovalSubject(ctx, st.RequestID)
			if err != nil {
				return fmt.Errorf("change: approval subject: %w", err)
			}
			if changeID != "" {
				if err := r.AuditChange(ctx, tenantID, changeID, "", "approval:escalated",
					mustJSON(map[string]any{"step": st.Label, "to": kind + ":" + ref})); err != nil {
					return err
				}
			}
			recipients, err := escalateRecipients(ctx, r, tenantID, kind, ref)
			if err != nil {
				return err
			}
			if number == "" {
				number = subject
			}
			payload, err := json.Marshal(map[string]any{
				"change_id": changeID, "number": number, "title": st.Label,
				"detail":     "approval step escalated to " + kind + ":" + ref,
				"recipients": recipients,
			})
			if err != nil {
				return err
			}
			return r.InsertOutbox(ctx, tenantID, "approval", st.RequestID, "approval.escalated", payload)
		})
		if err != nil {
			s.logger.Error("escalate step", "step", st.ID, "err", err)
			continue
		}
		if escalated {
			s.logger.Info("approval step escalated", "request", st.RequestID, "step_no", st.StepNo,
				"to", kind+":"+ref)
		}
	}
	return nil
}

func escalateTo(st repo.ApprovalStep) (string, string) {
	if st.ApproverKind == "user" {
		return "role", st.EscalateRole
	}
	if st.ApproverRef == "manager" {
		return "role", "admin"
	}
	return "role", "manager"
}

func escalateRecipients(ctx context.Context, r *repo.ChangeRoutes, tenantID, kind, ref string) ([]string, error) {
	if kind == "role" {
		return r.RoleMembers(ctx, tenantID, ref)
	}
	return []string{ref}, nil
}
