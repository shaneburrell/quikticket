package tickets

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strings"

	"github.com/jackc/pgx/v5/pgconn"

	"github.com/shaneburrell/quikticket/internal/authz"
	"github.com/shaneburrell/quikticket/internal/db"
	"github.com/shaneburrell/quikticket/internal/repo"
)

// Workflow editor writes. Rows land in the tables migration 0003 already
// created (ticket_statuses, ticket_fields, ticket_transitions).

// Checks copied from migration 0003 so a bad name is a 400, not a 23514.
var (
	workflowStatusName  = regexp.MustCompile(`^[a-z0-9][a-z0-9_-]{1,39}$`)
	workflowFieldKey    = regexp.MustCompile(`^[a-z][a-z0-9_]{1,39}$`)
	ErrWorkflowNotFound = errors.New("workflow row not found")
)

// AddStatusInput is one new state. Name is a slug (spaces become underscores);
// category is open, pending, resolved, closed, or canceled.
type AddStatusInput struct {
	Type      string
	Name      string
	Category  string
	IsDefault bool
	IsFinal   bool
}

// WorkflowStatusInput is retained for existing callers.
type WorkflowStatusInput = AddStatusInput

// AddFieldInput is one text or select field on a single ticket type.
type AddFieldInput struct {
	Type             string
	Key              string
	Label            string
	Options          []string
	RequiredOnCreate bool
	ShowInList       bool
}

// WorkflowFieldInput is retained for existing callers.
type WorkflowFieldInput = AddFieldInput

// AddedField is the row the editor just inserted.
type AddedField struct {
	ID               string   `json:"id"`
	Key              string   `json:"key"`
	Label            string   `json:"label"`
	Kind             string   `json:"kind"`
	Options          []string `json:"options"`
	RequiredOnCreate bool     `json:"required_on_create"`
	ShowInList       bool     `json:"show_in_list"`
}

// AddTransitionInput is one new edge between statuses that already exist
// on the type. From and To are status names.
type AddTransitionInput struct {
	Type            string
	From            string
	To              string
	Permission      string
	CommentRequired bool
	RequiredFields  []string
}

// WorkflowTransitionInput is retained for existing callers.
type WorkflowTransitionInput = AddTransitionInput

// AddedTransition is the edge the editor just inserted.
type AddedTransition struct {
	ID              string   `json:"id"`
	From            string   `json:"from_status"`
	To              string   `json:"to_status"`
	Label           string   `json:"label"`
	Permission      string   `json:"permission"`
	CommentRequired bool     `json:"comment_required"`
	RequiredFields  []string `json:"required_fields"`
}

// AddWorkflowStatus inserts a status. Terminal categories are marked final;
// IsDefault may deliberately move the type's create default.
func (s *Service) AddWorkflowStatus(ctx context.Context, in WorkflowStatusInput) (repo.Status, error) {
	if err := authz.Require(ctx, authz.AdminAll); err != nil {
		return repo.Status{}, err
	}
	a, _, err := actorFrom(ctx)
	if err != nil {
		return repo.Status{}, err
	}
	typeName, name, category, err := prepareStatus(in)
	if err != nil {
		return repo.Status{}, err
	}
	label := workflowStatusLabel(name)
	final := in.IsFinal || terminalStatusCategory(category)

	var out repo.Status
	err = db.RunInTenantTx(ctx, s.pool, a.TenantID, func(ctx context.Context, q db.Querier) error {
		r := repo.NewTickets(q)
		typ, err := r.ResolveTicketType(ctx, a.TenantID, typeName)
		if err != nil {
			return err
		}
		out, err = r.InsertWorkflowStatusRich(ctx, a.TenantID, typ.ID, name, label, category, in.IsDefault, final)
		if err != nil {
			return workflowWriteErr(err)
		}
		payload, err := json.Marshal(map[string]any{
			"ticket_type": typ.Name,
			"name":        out.Name,
			"category":    out.Category,
			"is_default":  out.IsDefault,
			"is_final":    out.IsFinal,
		})
		if err != nil {
			return err
		}
		return r.AppendOutbox(ctx, repo.OutboxEvent{
			TenantID:      a.TenantID,
			AggregateType: "ticket_type",
			AggregateID:   typ.ID,
			EventType:     "workflow.status_added",
			Payload:       payload,
		})
	})
	return out, err
}

// AddWorkflowField inserts a text/select field scoped to one ticket type.
func (s *Service) AddWorkflowField(ctx context.Context, in WorkflowFieldInput) (AddedField, error) {
	if err := authz.Require(ctx, authz.AdminAll); err != nil {
		return AddedField{}, err
	}
	a, _, err := actorFrom(ctx)
	if err != nil {
		return AddedField{}, err
	}
	typeName, key, label, err := prepareField(in)
	if err != nil {
		return AddedField{}, err
	}
	options, err := normalizeWorkflowOptions(in.Options)
	if err != nil {
		return AddedField{}, err
	}
	var out AddedField
	err = db.RunInTenantTx(ctx, s.pool, a.TenantID, func(ctx context.Context, q db.Querier) error {
		r := repo.NewTickets(q)
		typ, err := r.ResolveTicketType(ctx, a.TenantID, typeName)
		if err != nil {
			return err
		}
		taken, err := r.WorkflowFieldKeyTaken(ctx, a.TenantID, typ.ID, key)
		if err != nil {
			return err
		}
		if taken {
			return fmt.Errorf("%w: field %q already exists on this type", ErrInvalid, key)
		}
		id, err := r.InsertWorkflowFieldRich(ctx, a.TenantID, typ.ID, key, label, options, in.RequiredOnCreate, in.ShowInList)
		if err != nil {
			return workflowWriteErr(err)
		}
		kind := "text"
		if len(options) > 0 {
			kind = "select"
		}
		out = AddedField{
			ID: id, Key: key, Label: label, Kind: kind, Options: options,
			RequiredOnCreate: in.RequiredOnCreate, ShowInList: in.ShowInList,
		}
		payload, err := json.Marshal(map[string]any{
			"ticket_type":        typ.Name,
			"key":                key,
			"label":              label,
			"options":            options,
			"required_on_create": in.RequiredOnCreate,
			"show_in_list":       in.ShowInList,
		})
		if err != nil {
			return err
		}
		return r.AppendOutbox(ctx, repo.OutboxEvent{
			TenantID:      a.TenantID,
			AggregateType: "ticket_type",
			AggregateID:   typ.ID,
			EventType:     "workflow.field_added",
			Payload:       payload,
		})
	})
	return out, err
}

// AddWorkflowTransition inserts an edge between two statuses of one type.
// Both ends must already exist; a dangling name would never be reachable
// because tickets can only sit in a real status.
func (s *Service) AddWorkflowTransition(ctx context.Context, in WorkflowTransitionInput) (AddedTransition, error) {
	if err := authz.Require(ctx, authz.AdminAll); err != nil {
		return AddedTransition{}, err
	}
	a, _, err := actorFrom(ctx)
	if err != nil {
		return AddedTransition{}, err
	}
	typeName, from, to, err := prepareTransition(in)
	if err != nil {
		return AddedTransition{}, err
	}
	permission, err := normalizeTransitionPermission(in.Permission)
	if err != nil {
		return AddedTransition{}, err
	}
	var out AddedTransition
	err = db.RunInTenantTx(ctx, s.pool, a.TenantID, func(ctx context.Context, q db.Querier) error {
		r := repo.NewTickets(q)
		typ, err := r.ResolveTicketType(ctx, a.TenantID, typeName)
		if err != nil {
			return err
		}
		defs, err := r.Fields(ctx, a.TenantID, typ.ID)
		if err != nil {
			return err
		}
		requiredFields, err := canonicalRequiredFields(in.RequiredFields, defs)
		if err != nil {
			return err
		}
		if _, err := r.Status(ctx, a.TenantID, typ.ID, from); err != nil {
			if errors.Is(err, repo.ErrTicketNotFound) {
				return fmt.Errorf("%w: status %q is not on this type", ErrInvalid, from)
			}
			return err
		}
		toSt, err := r.Status(ctx, a.TenantID, typ.ID, to)
		if err != nil {
			if errors.Is(err, repo.ErrTicketNotFound) {
				return fmt.Errorf("%w: status %q is not on this type", ErrInvalid, to)
			}
			return err
		}
		label := "Move to " + toSt.Label
		id, err := r.InsertWorkflowTransitionRich(ctx, a.TenantID, typ.ID, from, to, label,
			permission, in.CommentRequired, requiredFields)
		if err != nil {
			return workflowWriteErr(err)
		}
		out = AddedTransition{
			ID: id, From: from, To: to, Label: label, Permission: permission,
			CommentRequired: in.CommentRequired, RequiredFields: requiredFields,
		}
		payload, err := json.Marshal(map[string]any{
			"ticket_type":      typ.Name,
			"from":             from,
			"to":               to,
			"permission":       permission,
			"comment_required": in.CommentRequired,
			"required_fields":  requiredFields,
		})
		if err != nil {
			return err
		}
		return r.AppendOutbox(ctx, repo.OutboxEvent{
			TenantID:      a.TenantID,
			AggregateType: "ticket_type",
			AggregateID:   typ.ID,
			EventType:     "workflow.transition_added",
			Payload:       payload,
		})
	})
	return out, err
}

// AddStatus is the concise workflow-editor name; AddWorkflowStatus remains for
// backwards compatibility.
func (s *Service) AddStatus(ctx context.Context, in AddStatusInput) (repo.Status, error) {
	return s.AddWorkflowStatus(ctx, in)
}

// AddField is the concise workflow-editor name.
func (s *Service) AddField(ctx context.Context, in AddFieldInput) (AddedField, error) {
	return s.AddWorkflowField(ctx, in)
}

// AddTransition is the concise workflow-editor name.
func (s *Service) AddTransition(ctx context.Context, in AddTransitionInput) (AddedTransition, error) {
	return s.AddWorkflowTransition(ctx, in)
}

// DeleteStatus removes one non-default status by id or by a tenant-unique name.
func (s *Service) DeleteStatus(ctx context.Context, idOrName string) error {
	if err := authz.Require(ctx, authz.AdminAll); err != nil {
		return err
	}
	a, _, err := actorFrom(ctx)
	if err != nil {
		return err
	}
	idOrName = strings.ToLower(strings.TrimSpace(idOrName))
	if idOrName == "" {
		return fmt.Errorf("%w: status id or name is required", ErrInvalid)
	}
	return db.RunInTenantTx(ctx, s.pool, a.TenantID, func(ctx context.Context, q db.Querier) error {
		r := repo.NewTickets(q)
		status, typeID, err := r.WorkflowStatusForDelete(ctx, a.TenantID, idOrName)
		switch {
		case errors.Is(err, repo.ErrWorkflowAmbiguous):
			return fmt.Errorf("%w: status name exists on more than one type; delete by id", ErrInvalid)
		case errors.Is(err, repo.ErrTicketNotFound):
			return ErrWorkflowNotFound
		case err != nil:
			return err
		}
		if status.IsDefault {
			return fmt.Errorf("%w: the default status cannot be deleted", ErrInvalid)
		}
		if err := r.DeleteStatus(ctx, a.TenantID, typeID, status.ID, status.Name); err != nil {
			if errors.Is(err, repo.ErrTicketNotFound) {
				return ErrWorkflowNotFound
			}
			return workflowWriteErr(err)
		}
		payload, err := json.Marshal(map[string]string{"id": status.ID, "name": status.Name})
		if err != nil {
			return err
		}
		return r.AppendOutbox(ctx, repo.OutboxEvent{
			TenantID: a.TenantID, AggregateType: "ticket_type", AggregateID: typeID,
			EventType: "workflow.status_deleted", Payload: payload,
		})
	})
}

// DeleteField removes a type-scoped custom field by key.
func (s *Service) DeleteField(ctx context.Context, typeName, key string) error {
	if err := authz.Require(ctx, authz.AdminAll); err != nil {
		return err
	}
	a, _, err := actorFrom(ctx)
	if err != nil {
		return err
	}
	typeName, err = normalizeWorkflowType(typeName)
	if err != nil {
		return err
	}
	key, err = normalizeWorkflowToken(key, true)
	if err != nil {
		return err
	}
	return db.RunInTenantTx(ctx, s.pool, a.TenantID, func(ctx context.Context, q db.Querier) error {
		r := repo.NewTickets(q)
		typ, err := r.ResolveTicketType(ctx, a.TenantID, typeName)
		if err != nil {
			return err
		}
		if err := r.DeleteField(ctx, a.TenantID, typ.ID, key); err != nil {
			if errors.Is(err, repo.ErrTicketNotFound) {
				return ErrWorkflowNotFound
			}
			return workflowWriteErr(err)
		}
		payload, err := json.Marshal(map[string]string{"ticket_type": typ.Name, "key": key})
		if err != nil {
			return err
		}
		return r.AppendOutbox(ctx, repo.OutboxEvent{
			TenantID: a.TenantID, AggregateType: "ticket_type", AggregateID: typ.ID,
			EventType: "workflow.field_deleted", Payload: payload,
		})
	})
}

// DeleteTransition removes one exact edge from a ticket type.
func (s *Service) DeleteTransition(ctx context.Context, typeName, from, to string) error {
	if err := authz.Require(ctx, authz.AdminAll); err != nil {
		return err
	}
	a, _, err := actorFrom(ctx)
	if err != nil {
		return err
	}
	typeName, from, to, err = prepareTransition(AddTransitionInput{Type: typeName, From: from, To: to})
	if err != nil {
		return err
	}
	return db.RunInTenantTx(ctx, s.pool, a.TenantID, func(ctx context.Context, q db.Querier) error {
		r := repo.NewTickets(q)
		typ, err := r.ResolveTicketType(ctx, a.TenantID, typeName)
		if err != nil {
			return err
		}
		if err := r.DeleteTransition(ctx, a.TenantID, typ.ID, from, to); err != nil {
			if errors.Is(err, repo.ErrTicketNotFound) {
				return ErrWorkflowNotFound
			}
			return workflowWriteErr(err)
		}
		payload, err := json.Marshal(map[string]string{
			"ticket_type": typ.Name, "from": from, "to": to,
		})
		if err != nil {
			return err
		}
		return r.AppendOutbox(ctx, repo.OutboxEvent{
			TenantID: a.TenantID, AggregateType: "ticket_type", AggregateID: typ.ID,
			EventType: "workflow.transition_deleted", Payload: payload,
		})
	})
}

func prepareStatus(in WorkflowStatusInput) (typeName, name, category string, err error) {
	typeName, err = normalizeWorkflowType(in.Type)
	if err != nil {
		return "", "", "", err
	}
	name, err = normalizeWorkflowToken(in.Name, false)
	if err != nil {
		return "", "", "", err
	}
	category, err = normalizeWorkflowCategory(in.Category)
	if err != nil {
		return "", "", "", err
	}
	return typeName, name, category, nil
}

func prepareField(in WorkflowFieldInput) (typeName, key, label string, err error) {
	typeName, err = normalizeWorkflowType(in.Type)
	if err != nil {
		return "", "", "", err
	}
	key, err = normalizeWorkflowToken(in.Key, true)
	if err != nil {
		return "", "", "", err
	}
	label = strings.TrimSpace(in.Label)
	if label == "" {
		return "", "", "", fmt.Errorf("%w: field label is required", ErrInvalid)
	}
	if len([]rune(label)) > 200 {
		return "", "", "", fmt.Errorf("%w: field label must be 200 characters or fewer", ErrInvalid)
	}
	return typeName, key, label, nil
}

func prepareTransition(in WorkflowTransitionInput) (typeName, from, to string, err error) {
	typeName, err = normalizeWorkflowType(in.Type)
	if err != nil {
		return "", "", "", err
	}
	from, err = normalizeWorkflowToken(in.From, false)
	if err != nil {
		return "", "", "", fmt.Errorf("%w: from status: %s", ErrInvalid, errMsg(err))
	}
	to, err = normalizeWorkflowToken(in.To, false)
	if err != nil {
		return "", "", "", fmt.Errorf("%w: to status: %s", ErrInvalid, errMsg(err))
	}
	if from == to {
		return "", "", "", fmt.Errorf("%w: a transition cannot start and end on the same status", ErrInvalid)
	}
	return typeName, from, to, nil
}

func normalizeWorkflowOptions(raw []string) ([]string, error) {
	options := make([]string, 0, len(raw))
	seen := map[string]bool{}
	for _, value := range raw {
		value = strings.TrimSpace(value)
		if value == "" {
			return nil, fmt.Errorf("%w: field options must not be blank", ErrInvalid)
		}
		if len([]rune(value)) > 200 {
			return nil, fmt.Errorf("%w: field options must be 200 characters or fewer", ErrInvalid)
		}
		if !seen[value] {
			seen[value] = true
			options = append(options, value)
		}
	}
	if options == nil {
		options = []string{}
	}
	return options, nil
}

// normalizeTransitionPermission defaults to tickets:transition and rejects any
// string authz does not know: an unknown permission is granted to nobody but
// wildcard holders, which silently locks the edge for every other role.
func normalizeTransitionPermission(raw string) (string, error) {
	permission := strings.ToLower(strings.TrimSpace(raw))
	if permission == "" {
		return authz.TicketsTransition, nil
	}
	if !slices.Contains(authz.All(), permission) {
		return "", fmt.Errorf("%w: unknown transition permission %q", ErrInvalid, raw)
	}
	return permission, nil
}

// canonicalRequiredFields rewrites required_fields into the names the runtime
// resolves. Ticket columns stay bare ("assignee" becomes "assignee_id"); a bare
// key naming a custom field on the type becomes "custom.<key>". An explicit
// "custom.<key>" is kept even when the type does not define it, because the
// transition can still collect it as a string (the seeded resolution_code edge
// on service requests relies on this). Anything else would be a guard no
// ticket could ever satisfy, so it is rejected.
func canonicalRequiredFields(raw []string, defs []repo.FieldDef) ([]string, error) {
	defined := make(map[string]bool, len(defs))
	for _, d := range defs {
		defined[d.Key] = true
	}
	out := make([]string, 0, len(raw))
	seen := map[string]bool{}
	for _, entry := range raw {
		name := strings.ToLower(strings.TrimSpace(entry))
		rest, explicit := strings.CutPrefix(name, "custom.")
		var canonical string
		switch {
		case explicit:
			key, err := normalizeWorkflowToken(rest, true)
			if err != nil {
				return nil, fmt.Errorf("%w: required field %q is invalid", ErrInvalid, entry)
			}
			canonical = "custom." + key
		case guardColumns[name] != "":
			canonical = guardColumns[name]
		default:
			key, err := normalizeWorkflowToken(name, true)
			if err != nil || !defined[key] {
				return nil, fmt.Errorf("%w: required field %q is neither a ticket column nor a custom field on this type", ErrInvalid, entry)
			}
			canonical = "custom." + key
		}
		if !seen[canonical] {
			seen[canonical] = true
			out = append(out, canonical)
		}
	}
	return out, nil
}

func errMsg(err error) string {
	s := err.Error()
	if i := strings.LastIndex(s, ": "); i >= 0 {
		return s[i+2:]
	}
	return s
}

func normalizeWorkflowType(raw string) (string, error) {
	t := strings.ToLower(strings.TrimSpace(raw))
	if t == "" {
		return "", fmt.Errorf("%w: ticket type is required", ErrInvalid)
	}
	return t, nil
}

// normalizeWorkflowToken lowercases and turns spaces into underscores.
// fieldKey also turns hyphens into underscores, because ticket_fields.key
// rejects them while ticket_statuses.name allows them.
func normalizeWorkflowToken(raw string, fieldKey bool) (string, error) {
	s := strings.ToLower(strings.TrimSpace(raw))
	s = strings.Join(strings.Fields(s), "_")
	if fieldKey {
		s = strings.ReplaceAll(s, "-", "_")
	}
	if fieldKey {
		if !workflowFieldKey.MatchString(s) {
			return "", fmt.Errorf("%w: field key must be 2–40 characters, start with a letter, and use only lowercase letters, digits, and underscores", ErrInvalid)
		}
		return s, nil
	}
	if !workflowStatusName.MatchString(s) {
		return "", fmt.Errorf("%w: status name must be 2–40 characters, start with a letter or digit, and use only lowercase letters, digits, underscores, and hyphens", ErrInvalid)
	}
	return s, nil
}

func normalizeWorkflowCategory(raw string) (string, error) {
	c := strings.ToLower(strings.TrimSpace(raw))
	switch c {
	case "open", "pending", "resolved", "closed", "canceled":
		return c, nil
	default:
		return "", fmt.Errorf("%w: category must be open, pending, resolved, closed, or canceled", ErrInvalid)
	}
}

func workflowStatusLabel(name string) string {
	s := strings.NewReplacer("_", " ", "-", " ").Replace(name)
	if s == "" {
		return name
	}
	return strings.ToUpper(s[:1]) + s[1:]
}

func workflowWriteErr(err error) error {
	if err == nil {
		return nil
	}
	if db.IsUnique(err) {
		return fmt.Errorf("%w: that row already exists on this ticket type", ErrInvalid)
	}
	if db.IsBadText(err) {
		return fmt.Errorf("%w: text contains characters that cannot be stored", ErrInvalid)
	}
	var pgErr *pgconn.PgError
	if errors.As(err, &pgErr) {
		switch pgErr.Code {
		case "23514":
			return fmt.Errorf("%w: workflow row was rejected by a check constraint", ErrInvalid)
		case "23503":
			return fmt.Errorf("%w: workflow row is still in use", ErrInvalid)
		}
	}
	return err
}
