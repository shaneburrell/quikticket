package repo

import (
	"context"
	"encoding/json"
	"fmt"
)

// Default ticket workflow. This is the out-of-the-box configuration a fresh tenant gets:
// three types, their states, the edges between them and a couple of custom fields.
//
// It lives in the repository (not the seed script) because both the seeder and the tests
// need exactly this data, and "exactly this" must not drift between them. Tenants are free
// to edit or delete any of it afterwards: the workflow is data, read from these tables at
// request time.

type WorkflowType struct {
	name, label, prefix, desc string
	incident                  bool
	sort                      int
	statuses                  []WorkflowStatus
	transitions               []WorkflowTransition
}

type WorkflowStatus struct {
	name, label, category string
	isDefault, isFinal    bool
	sort                  int
}

type WorkflowTransition struct {
	from, to, label string
	required        []string
	needComment     bool
	sort            int
}

// DefaultTicketTypes is the shipped workflow.
func DefaultTicketTypes() []WorkflowType {
	resolve := []string{"assignee_id", "custom.resolution_code"}
	return []WorkflowType{
		{
			name: "incident", label: "Incident", prefix: "INC", sort: 10, incident: true,
			desc: "Something is broken or degraded",
			statuses: []WorkflowStatus{
				{"new", "New", "open", true, false, 10},
				{"in_progress", "In progress", "open", false, false, 20},
				{"pending", "Pending", "pending", false, false, 30},
				{"resolved", "Resolved", "resolved", false, true, 40},
				{"closed", "Closed", "closed", false, true, 50},
			},
			transitions: []WorkflowTransition{
				{"new", "in_progress", "Start work", nil, false, 10},
				{"in_progress", "pending", "Set pending", nil, true, 20},
				{"pending", "in_progress", "Resume", nil, false, 30},
				{"in_progress", "resolved", "Resolve", resolve, true, 40},
				{"pending", "resolved", "Resolve", resolve, true, 50},
				{"resolved", "closed", "Close", nil, true, 60},
				{"resolved", "in_progress", "Reopen", nil, true, 70},
			},
		},
		{
			name: "service_request", label: "Service request", prefix: "REQ", sort: 20,
			desc: "Something the user needs delivered",
			statuses: []WorkflowStatus{
				{"new", "New", "open", true, false, 10},
				{"awaiting_approval", "Awaiting approval", "pending", false, false, 20},
				{"in_progress", "In progress", "open", false, false, 30},
				{"resolved", "Fulfilled", "resolved", false, true, 40},
				{"closed", "Closed", "closed", false, true, 50},
			},
			transitions: []WorkflowTransition{
				{"new", "awaiting_approval", "Send for approval", nil, false, 10},
				{"new", "in_progress", "Start work", nil, false, 15},
				{"awaiting_approval", "in_progress", "Approve and proceed", nil, true, 20},
				{"awaiting_approval", "closed", "Reject", nil, true, 30},
				{"in_progress", "resolved", "Fulfil", []string{"assignee_id"}, true, 40},
				{"resolved", "closed", "Close", nil, true, 50},
			},
		},
		{
			name: "problem", label: "Problem", prefix: "PRB", sort: 30, incident: true,
			desc: "Root cause behind one or more incidents",
			statuses: []WorkflowStatus{
				{"new", "New", "open", true, false, 10},
				{"analyze", "Analyzing", "open", false, false, 20},
				{"planning", "Planning fix", "open", false, false, 30},
				{"resolved", "Resolved", "resolved", false, true, 40},
				{"closed", "Closed", "closed", false, true, 50},
			},
			transitions: []WorkflowTransition{
				{"new", "analyze", "Analyze", nil, false, 10},
				{"analyze", "planning", "Plan fix", nil, true, 20},
				{"planning", "resolved", "Resolve", []string{"custom.resolution_code"}, true, 30},
				{"analyze", "new", "Back to new", nil, false, 40},
				{"resolved", "closed", "Close", nil, true, 50},
			},
		},
	}
}

// InstallDefaultWorkflow writes the shipped workflow for one tenant. Idempotent: existing
// rows keep their values, so it never overwrites a tenant's own edits.
func (r *Tickets) InstallDefaultWorkflow(ctx context.Context, tenantID string) error {
	for _, t := range DefaultTicketTypes() {
		var typeID string
		err := r.Q.QueryRow(ctx, `
			INSERT INTO ticket_types (tenant_id, name, label, prefix, description, is_incident, sort)
			VALUES ($1,$2,$3,$4,$5,$6,$7)
			ON CONFLICT (tenant_id, name) DO UPDATE SET label = EXCLUDED.label
			RETURNING id`,
			tenantID, t.name, t.label, t.prefix, t.desc, t.incident, t.sort).Scan(&typeID)
		if err != nil {
			return fmt.Errorf("workflow type %s: %w", t.name, err)
		}
		for _, st := range t.statuses {
			if _, err := r.Q.Exec(ctx, `
				INSERT INTO ticket_statuses (tenant_id, ticket_type_id, name, label, category, is_default, is_final, sort)
				VALUES ($1,$2,$3,$4,$5,$6,$7,$8)
				ON CONFLICT (tenant_id, ticket_type_id, name)
				DO UPDATE SET label = EXCLUDED.label, category = EXCLUDED.category`,
				tenantID, typeID, st.name, st.label, st.category, st.isDefault, st.isFinal, st.sort); err != nil {
				return fmt.Errorf("workflow status %s/%s: %w", t.name, st.name, err)
			}
		}
		for _, tr := range t.transitions {
			required := tr.required
			if required == nil {
				required = []string{}
			}
			if _, err := r.Q.Exec(ctx, `
				INSERT INTO ticket_transitions
					(tenant_id, ticket_type_id, from_status, to_status, label, required_fields, comment_required, sort)
				VALUES ($1,$2,$3,$4,$5,$6,$7,$8)
				ON CONFLICT (tenant_id, ticket_type_id, from_status, to_status)
				DO UPDATE SET label = EXCLUDED.label, required_fields = EXCLUDED.required_fields,
				              comment_required = EXCLUDED.comment_required`,
				tenantID, typeID, tr.from, tr.to, tr.label, required, tr.needComment, tr.sort); err != nil {
				return fmt.Errorf("workflow transition %s/%s→%s: %w", t.name, tr.from, tr.to, err)
			}
		}
	}

	resolutionOptions, err := json.Marshal([]map[string]string{
		{"value": "fully_resolved", "label": "Fully resolved"},
		{"value": "user_error", "label": "User error"},
		{"value": "no_longer_occurred", "label": "No longer occurred"},
		{"value": "duplicate", "label": "Duplicate"},
		{"value": "deferred", "label": "Deferred"},
	})
	if err != nil {
		return err
	}
	siteOptions, err := json.Marshal([]map[string]string{
		{"value": "emea", "label": "EMEA"},
		{"value": "apac", "label": "APAC"},
		{"value": "americas", "label": "Americas"},
	})
	if err != nil {
		return err
	}
	fields := []struct {
		typeName        string
		key, label, kid string
		options         json.RawMessage
		help            string
	}{
		{"", "site", "Site", "select", siteOptions, "Which office or region this affects"},
		{"incident", "resolution_code", "Resolution code", "select", resolutionOptions, "Why this is considered resolved"},
		{"incident", "affected_service", "Affected service", "text", nil, "The service or system involved"},
		{"service_request", "requested_for", "Requested for", "date", nil, "When the user needs it"},
		{"service_request", "justification", "Business justification", "textarea", nil, ""},
	}
	for _, f := range fields {
		var typeArg any
		if f.typeName != "" {
			if tt, err := r.ResolveTicketType(ctx, tenantID, f.typeName); err == nil {
				typeArg = tt.ID
			}
		}
		opts := f.options
		if opts == nil {
			opts = json.RawMessage(`[]`)
		}
		if _, err := r.Q.Exec(ctx, `
			INSERT INTO ticket_fields (tenant_id, ticket_type_id, key, label, kind, options, help_text)
			VALUES ($1,$2,$3,$4,$5,$6,$7)
			ON CONFLICT DO NOTHING`,
			tenantID, typeArg, f.key, f.label, f.kid, opts, f.help); err != nil {
			return fmt.Errorf("workflow field %s: %w", f.key, err)
		}
	}
	return nil
}

// InstallBuiltinRoles writes the five shipped roles for a tenant. Names are what the
// permission matrix in internal/authz resolves, so the rows stay tiny.
func (r *Tickets) InstallBuiltinRoles(ctx context.Context, tenantID string) error {
	_, err := r.Q.Exec(ctx, `
		INSERT INTO roles (tenant_id, name, description, is_builtin)
		SELECT $1, r.name, r.description, true
		FROM (VALUES
			('admin',     'Full control of the tenant'),
			('manager',   'Agents plus reporting, SLA and workflow configuration'),
			('agent',     'Work queues, tickets, CI and knowledge'),
			('requester', 'Raise and follow up on their own requests'),
			('readonly',  'Read everything, change nothing')
		) AS r(name, description)
		ON CONFLICT (tenant_id, name) DO NOTHING`, tenantID)
	return err
}
