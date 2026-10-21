package repo

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
)

// ErrWorkflowAmbiguous means a status name exists on more than one ticket type.
var ErrWorkflowAmbiguous = errors.New("tickets: workflow key is ambiguous")

// InsertWorkflowStatus retains the original insert contract for existing callers.
func (r *Tickets) InsertWorkflowStatus(ctx context.Context, tenantID, typeID, name, label, category string, isFinal bool) (Status, error) {
	return r.InsertWorkflowStatusRich(ctx, tenantID, typeID, name, label, category, false, isFinal)
}

// InsertWorkflowStatusRich adds one state to a ticket type. When it is the new
// default, every previous default on that type is cleared in the same transaction.
func (r *Tickets) InsertWorkflowStatusRich(ctx context.Context, tenantID, typeID, name, label, category string, isDefault, isFinal bool) (Status, error) {
	var s Status
	err := r.Q.QueryRow(ctx, `
		INSERT INTO ticket_statuses
			(tenant_id, ticket_type_id, name, label, category, is_default, is_final, sort)
		VALUES (
			$1, $2, $3, $4, $5, $6, $7,
			coalesce((SELECT max(sort) FROM ticket_statuses
			          WHERE tenant_id = $1 AND ticket_type_id = $2), 0) + 10
		)
		RETURNING id::text, name, label, category, is_default, is_final, sort`,
		tenantID, typeID, name, label, category, isDefault, isFinal).
		Scan(&s.ID, &s.Name, &s.Label, &s.Category, &s.IsDefault, &s.IsFinal, &s.Sort)
	if err != nil {
		return Status{}, fmt.Errorf("workflow status %s: %w", name, err)
	}
	if isDefault {
		if _, err := r.Q.Exec(ctx, `
			UPDATE ticket_statuses SET is_default = false, updated_at = clock_timestamp()
			WHERE tenant_id = $1 AND ticket_type_id = $2 AND id <> $3::uuid AND is_default`,
			tenantID, typeID, s.ID); err != nil {
			return Status{}, fmt.Errorf("workflow status %s default: %w", name, err)
		}
	}
	return s, nil
}

// WorkflowFieldKeyTaken reports whether key is already defined for this type or
// as a tenant-wide field. Both show up together on the type, so a second row
// with the same key would make the catalog ambiguous.
func (r *Tickets) WorkflowFieldKeyTaken(ctx context.Context, tenantID, typeID, key string) (bool, error) {
	var taken bool
	err := r.Q.QueryRow(ctx, `
		SELECT EXISTS (
			SELECT 1 FROM ticket_fields
			WHERE tenant_id = $1 AND key = $2
			  AND (ticket_type_id IS NULL OR ticket_type_id = $3)
		)`, tenantID, key, typeID).Scan(&taken)
	if err != nil {
		return false, fmt.Errorf("workflow field %s: %w", key, err)
	}
	return taken, nil
}

// InsertWorkflowField retains the original optional-text contract.
func (r *Tickets) InsertWorkflowField(ctx context.Context, tenantID, typeID, key, label string) (string, error) {
	return r.InsertWorkflowFieldRich(ctx, tenantID, typeID, key, label, []string{}, false, false)
}

// workflowOption is the canonical ticket_fields.options entry, the same
// {"value","label"} shape the seeded select fields use.
type workflowOption struct {
	Value string `json:"value"`
	Label string `json:"label"`
}

// WorkflowOptionsJSON renders editor options as the stored ticket_fields.options
// document: [{"value":v,"label":v}], the shape field validation and the MCP
// schema renderer read.
func WorkflowOptionsJSON(options []string) (json.RawMessage, error) {
	entries := make([]workflowOption, 0, len(options))
	for _, o := range options {
		entries = append(entries, workflowOption{Value: o, Label: o})
	}
	return json.Marshal(entries)
}

// InsertWorkflowFieldRich adds a text or select field on one ticket type.
func (r *Tickets) InsertWorkflowFieldRich(ctx context.Context, tenantID, typeID, key, label string, options []string, requiredOnCreate, showInList bool) (string, error) {
	rawOptions, err := WorkflowOptionsJSON(options)
	if err != nil {
		return "", fmt.Errorf("workflow field %s options: %w", key, err)
	}
	kind := "text"
	if len(options) > 0 {
		kind = "select"
	}
	var id string
	err = r.Q.QueryRow(ctx, `
		INSERT INTO ticket_fields (
			tenant_id, ticket_type_id, key, label, kind, options, help_text,
			required_on_create, show_in_list, is_active, sort
		) VALUES (
			$1, $2, $3, $4, $5, $6, '',
			$7, $8, true,
			coalesce((SELECT max(sort) FROM ticket_fields
			          WHERE tenant_id = $1
			            AND (ticket_type_id IS NULL OR ticket_type_id = $2)), 0) + 10
		)
		RETURNING id::text`,
		tenantID, typeID, key, label, kind, rawOptions, requiredOnCreate, showInList).Scan(&id)
	if err != nil {
		return "", fmt.Errorf("workflow field %s: %w", key, err)
	}
	return id, nil
}

// InsertWorkflowTransition retains the original default-guard contract.
func (r *Tickets) InsertWorkflowTransition(ctx context.Context, tenantID, typeID, from, to, label string) (string, error) {
	return r.InsertWorkflowTransitionRich(ctx, tenantID, typeID, from, to, label,
		"tickets:transition", false, []string{})
}

// InsertWorkflowTransitionRich adds one fully configured edge.
func (r *Tickets) InsertWorkflowTransitionRich(ctx context.Context, tenantID, typeID, from, to, label, permission string, commentRequired bool, requiredFields []string) (string, error) {
	var id string
	err := r.Q.QueryRow(ctx, `
		INSERT INTO ticket_transitions (
			tenant_id, ticket_type_id, from_status, to_status, label,
			permission, required_fields, conditions, comment_required, sort
		) VALUES (
			$1, $2, $3, $4, $5,
			$6, $7, '{}'::jsonb, $8,
			coalesce((SELECT max(sort) FROM ticket_transitions
			          WHERE tenant_id = $1 AND ticket_type_id = $2), 0) + 10
		)
		RETURNING id::text`,
		tenantID, typeID, from, to, label, permission, requiredFields, commentRequired).Scan(&id)
	if err != nil {
		return "", fmt.Errorf("workflow transition %s→%s: %w", from, to, err)
	}
	return id, nil
}

// WorkflowStatusForDelete resolves a status id, or a name only when that name is
// unambiguous across the tenant's ticket types.
func (r *Tickets) WorkflowStatusForDelete(ctx context.Context, tenantID, idOrName string) (Status, string, error) {
	rows, err := r.Q.Query(ctx, `
		SELECT id::text, ticket_type_id::text, name, label, category, is_default, is_final, sort
		FROM ticket_statuses
		WHERE tenant_id = $1 AND (id::text = $2 OR name = $2)
		ORDER BY (id::text = $2) DESC
		LIMIT 2`, tenantID, idOrName)
	if err != nil {
		return Status{}, "", err
	}
	defer rows.Close()

	var matches []struct {
		status Status
		typeID string
	}
	for rows.Next() {
		var match struct {
			status Status
			typeID string
		}
		if err := rows.Scan(&match.status.ID, &match.typeID, &match.status.Name,
			&match.status.Label, &match.status.Category, &match.status.IsDefault,
			&match.status.IsFinal, &match.status.Sort); err != nil {
			return Status{}, "", err
		}
		matches = append(matches, match)
	}
	if err := rows.Err(); err != nil {
		return Status{}, "", err
	}
	if len(matches) == 0 {
		return Status{}, "", ErrTicketNotFound
	}
	if len(matches) > 1 && matches[0].status.ID != idOrName {
		return Status{}, "", ErrWorkflowAmbiguous
	}
	return matches[0].status, matches[0].typeID, nil
}

// DeleteStatus removes the status and all edges touching it. The tickets FK still
// refuses deletion while any ticket currently uses the state.
func (r *Tickets) DeleteStatus(ctx context.Context, tenantID, typeID, id, name string) error {
	if _, err := r.Q.Exec(ctx, `
		DELETE FROM ticket_transitions
		WHERE tenant_id = $1 AND ticket_type_id = $2
		  AND (from_status = $3 OR to_status = $3)`, tenantID, typeID, name); err != nil {
		return err
	}
	tag, err := r.Q.Exec(ctx, `
		DELETE FROM ticket_statuses
		WHERE tenant_id = $1 AND ticket_type_id = $2 AND id::text = $3`, tenantID, typeID, id)
	if err != nil {
		return err
	}
	if tag.RowsAffected() == 0 {
		return ErrTicketNotFound
	}
	return nil
}

// DeleteField removes one type-scoped field by id or key.
func (r *Tickets) DeleteField(ctx context.Context, tenantID, typeID, idOrKey string) error {
	tag, err := r.Q.Exec(ctx, `
		DELETE FROM ticket_fields
		WHERE tenant_id = $1 AND ticket_type_id = $2 AND (id::text = $3 OR key = $3)`,
		tenantID, typeID, idOrKey)
	if err != nil {
		return err
	}
	if tag.RowsAffected() == 0 {
		return ErrTicketNotFound
	}
	return nil
}

// DeleteTransition removes one exact edge.
func (r *Tickets) DeleteTransition(ctx context.Context, tenantID, typeID, from, to string) error {
	tag, err := r.Q.Exec(ctx, `
		DELETE FROM ticket_transitions
		WHERE tenant_id = $1 AND ticket_type_id = $2 AND from_status = $3 AND to_status = $4`,
		tenantID, typeID, from, to)
	if err != nil {
		return err
	}
	if tag.RowsAffected() == 0 {
		return ErrTicketNotFound
	}
	return nil
}
