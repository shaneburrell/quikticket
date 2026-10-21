package change

import (
	"context"
	"encoding/json"
	"fmt"

	"github.com/shaneburrell/quikticket/internal/db"
	"github.com/shaneburrell/quikticket/internal/repo"
)

// TickOnce escalates approval steps nobody decided before their due time.
// One worker holds the leader lock (worker package), and every escalation is
// additionally guarded by escalated_at IS NULL, so replays and replicas are
// both safe. The ladder: user step → its escalate_role; role step steps one
// level up (manager → admin); the new window is another 4 hours.
func (s *Service) TickOnce(ctx context.Context) error {
	rows, err := s.pool.Query(ctx, `SELECT id::text FROM tenants ORDER BY created_at LIMIT 200`)
	if err != nil {
		return fmt.Errorf("change: list tenants: %w", err)
	}
	var tenants []string
	for rows.Next() {
		var t string
		if err := rows.Scan(&t); err != nil {
			rows.Close()
			return err
		}
		tenants = append(tenants, t)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return err
	}
	for _, tenantID := range tenants {
		if err := s.escalateTenant(ctx, tenantID); err != nil {
			s.logger.Error("change escalation pass failed", "tenant", tenantID, "err", err)
		}
	}
	return nil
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
			// audit rides the change row when the entity is a change
			var changeID, number string
			_ = q.QueryRow(ctx, `
				SELECT a.entity_id::text, COALESCE(c.number::text, '')
				FROM approval_requests a
				LEFT JOIN changes c ON c.id = a.entity_id
				WHERE a.id = $1::uuid AND a.entity_type = 'change'`, st.RequestID).Scan(&changeID, &number)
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
				_ = q.QueryRow(ctx, `SELECT subject FROM approval_requests WHERE id = $1::uuid`,
					st.RequestID).Scan(&number)
			}
			payload, _ := json.Marshal(map[string]any{
				"change_id": changeID, "number": number, "title": st.Label,
				"detail":     "approval step escalated to " + kind + ":" + ref,
				"recipients": recipients,
			})
			_, err = q.Exec(ctx, `
				INSERT INTO outbox_events (tenant_id, aggregate_type, aggregate_id, event_type, payload, headers)
				VALUES ($1, 'approval', $2, 'approval.escalated', $3, '{}'::jsonb)`,
				tenantID, st.RequestID, payload)
			return err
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
