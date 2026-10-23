package repo

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/shaneburrell/quikticket/internal/db"
)

// Routing-domain errors.
var (
	ErrGroupNotFound = errors.New("routing: group not found")
	ErrQueueNotFound = errors.New("routing: queue not found")
	ErrRuleNotFound  = errors.New("routing: rule not found")
)

// Group is a team that owns queues and receives routed work. Strategy decides who
// inside the group gets the next routed ticket; on_call carries the v1 rotation.
type Group struct {
	ID          string          `json:"id"`
	Name        string          `json:"name"`
	Description string          `json:"description"`
	Strategy    string          `json:"strategy"`
	OnCall      json.RawMessage `json:"on_call"`
	IsActive    bool            `json:"is_active"`
	MemberCount int             `json:"member_count"`
	LeadName    string          `json:"lead_name,omitempty"`
	OpenTickets int64           `json:"open_tickets"`
}

// GroupMember is a user inside a group, with the display fields an inbox UI needs.
type GroupMember struct {
	UserID      string `json:"user_id"`
	Email       string `json:"email"`
	Name        string `json:"name"`
	MemberRole  string `json:"member_role"`
	OpenTickets int64  `json:"open_tickets"`
}

// Queue is a work bucket tied to a group. OpenCount is computed in the listing only.
type Queue struct {
	ID          string `json:"id"`
	Name        string `json:"name"`
	Description string `json:"description"`
	GroupID     string `json:"group_id,omitempty"`
	GroupName   string `json:"group_name,omitempty"`
	IsActive    bool   `json:"is_active"`
	Restricted  bool   `json:"restricted"`
	Sort        int    `json:"sort"`
	OpenCount   int64  `json:"open_count"`
}

// RoutingRule is one ordered rule: conditions gate it, actions describe the work.
type RoutingRule struct {
	ID          string          `json:"id"`
	Name        string          `json:"name"`
	Description string          `json:"description"`
	Sort        int             `json:"sort"`
	IsActive    bool            `json:"is_active"`
	StopOnMatch bool            `json:"stop_on_match"`
	Conditions  json.RawMessage `json:"conditions"`
	Actions     json.RawMessage `json:"actions"`
}

// AutomationRule is a post-create or scheduled rule evaluated against existing tickets.
type AutomationRule struct {
	ID          string          `json:"id"`
	TenantID    string          `json:"tenant_id,omitempty"`
	Name        string          `json:"name"`
	Description string          `json:"description"`
	Trigger     string          `json:"trigger"` // ticket_updated | comment_added | status_changed | schedule_hourly
	Sort        int             `json:"sort"`
	IsActive    bool            `json:"is_active"`
	StopOnMatch bool            `json:"stop_on_match"`
	Conditions  json.RawMessage `json:"conditions"`
	Actions     json.RawMessage `json:"actions"`
	CreatedAt   time.Time       `json:"created_at"`
	UpdatedAt   time.Time       `json:"updated_at"`
}

// RuleExecution records one rule evaluation step against a ticket for explainability.
type RuleExecution struct {
	ID        string          `json:"id"`
	TicketID  string          `json:"ticket_id"`
	Phase     string          `json:"phase"`
	RuleID    *string         `json:"rule_id,omitempty"`
	RuleName  string          `json:"rule_name"`
	Matched   bool            `json:"matched"`
	Reason    string          `json:"reason,omitempty"`
	Applied   json.RawMessage `json:"applied"`
	CreatedAt time.Time       `json:"created_at"`
}

// Routing owns all SQL for groups, queues, and routing rules (see AGENTS.md).
type Routing struct {
	Q db.Querier
}

// NewRouting wraps a pool or transaction.
func NewRouting(q db.Querier) *Routing { return &Routing{Q: q} }

// ---------------------------------------------------------------------------
// Groups
// ---------------------------------------------------------------------------

const groupCols = `g.id, g.name, g.description, g.strategy, g.on_call, g.is_active,
	(SELECT count(*) FROM group_members m WHERE m.group_id = g.id),
	coalesce((SELECT u.display_name FROM group_members m JOIN users u ON u.id = m.user_id
	          WHERE m.group_id = g.id AND m.member_role = 'lead' LIMIT 1), '')`

// ListGroups returns every group with a live count of open tickets it owns.
func (r *Routing) ListGroups(ctx context.Context, tenantID string) ([]Group, error) {
	rows, err := r.Q.Query(ctx, fmt.Sprintf(`
		SELECT %s,
		       (SELECT count(*) FROM tickets t
		        JOIN ticket_statuses st ON st.ticket_type_id = t.ticket_type_id AND st.name = t.status
		        WHERE t.group_id = g.id AND st.category IN ('open','pending'))
		FROM groups g WHERE g.tenant_id = $1 ORDER BY lower(g.name)`, groupCols), tenantID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []Group{}
	for rows.Next() {
		var g Group
		if err := rows.Scan(&g.ID, &g.Name, &g.Description, &g.Strategy, &g.OnCall,
			&g.IsActive, &g.MemberCount, &g.LeadName, &g.OpenTickets); err != nil {
			return nil, err
		}
		out = append(out, g)
	}
	return out, rows.Err()
}

// GetGroup resolves a group by id or name.
func (r *Routing) GetGroup(ctx context.Context, tenantID, idOrName string) (Group, error) {
	var g Group
	err := r.Q.QueryRow(ctx, fmt.Sprintf(`
		SELECT %s,
		       (SELECT count(*) FROM tickets t
		        JOIN ticket_statuses st ON st.ticket_type_id = t.ticket_type_id AND st.name = t.status
		        WHERE t.group_id = g.id AND st.category IN ('open','pending'))
		FROM groups g WHERE g.tenant_id = $1 AND (g.id::text = $2 OR g.name = $2::citext)`, groupCols),
		tenantID, idOrName).
		Scan(&g.ID, &g.Name, &g.Description, &g.Strategy, &g.OnCall,
			&g.IsActive, &g.MemberCount, &g.LeadName, &g.OpenTickets)
	if db.IsNotFound(err) {
		return g, ErrGroupNotFound
	}
	return g, err
}

// UpsertGroup creates or replaces a group by name (admin API and seeds share this).
func (r *Routing) UpsertGroup(ctx context.Context, tenantID, name, description, strategy string, onCall json.RawMessage, active bool) (Group, error) {
	if strategy == "" {
		strategy = "round_robin"
	}
	if len(onCall) == 0 {
		onCall = json.RawMessage(`{}`)
	}
	var id string
	err := r.Q.QueryRow(ctx, `
		INSERT INTO groups (tenant_id, name, description, strategy, on_call, is_active)
		VALUES ($1, $2, $3, $4, $5, $6)
		ON CONFLICT (tenant_id, name) DO UPDATE
		SET description = EXCLUDED.description,
		    strategy    = EXCLUDED.strategy,
		    on_call     = EXCLUDED.on_call,
		    is_active   = EXCLUDED.is_active
		RETURNING id`,
		tenantID, name, description, strategy, onCall, active).Scan(&id)
	if err != nil {
		return Group{}, err
	}
	return r.GetGroup(ctx, tenantID, id)
}

// ListGroupMembers lists a group's users with their current open load.
func (r *Routing) ListGroupMembers(ctx context.Context, tenantID, groupID string) ([]GroupMember, error) {
	rows, err := r.Q.Query(ctx, `
		SELECT m.user_id, u.email, u.display_name, m.member_role,
		       (SELECT count(*) FROM tickets t
		        JOIN ticket_statuses st ON st.ticket_type_id = t.ticket_type_id AND st.name = t.status
		        WHERE t.assignee_id = m.user_id AND st.category IN ('open','pending'))
		FROM group_members m JOIN users u ON u.id = m.user_id AND u.is_active
		WHERE m.tenant_id = $1 AND m.group_id = $2
		ORDER BY m.member_role = 'lead' DESC, lower(u.display_name)`, tenantID, groupID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []GroupMember{}
	for rows.Next() {
		var m GroupMember
		if err := rows.Scan(&m.UserID, &m.Email, &m.Name, &m.MemberRole, &m.OpenTickets); err != nil {
			return nil, err
		}
		out = append(out, m)
	}
	return out, rows.Err()
}

// SetGroupMembers replaces the whole membership list; roles is user→"lead"|"member".
// Every id must be an active member of the tenant, not merely a users row.
// That check runs before the delete, so a foreign id is not inserted and does
// not clear the roster that is already stored.
func (r *Routing) SetGroupMembers(ctx context.Context, tenantID, groupID string, roles map[string]string) error {
	for userID := range roles {
		if _, err := NewTickets(r.Q).UserIDInTenant(ctx, tenantID, userID); err != nil {
			if strings.Contains(err.Error(), "not an active member of this tenant") {
				return fmt.Errorf("routing: user %s is not an active member of this tenant", userID)
			}
			return fmt.Errorf("routing: user %s: %w", userID, err)
		}
	}
	if _, err := r.Q.Exec(ctx, `DELETE FROM group_members WHERE tenant_id = $1 AND group_id = $2`, tenantID, groupID); err != nil {
		return err
	}
	for userID, role := range roles {
		if role != "lead" {
			role = "member"
		}
		if _, err := r.Q.Exec(ctx, `
			INSERT INTO group_members (tenant_id, group_id, user_id, member_role)
			VALUES ($1, $2, $3::uuid, $4)`, tenantID, groupID, userID, role); err != nil {
			return err
		}
	}
	return nil
}

// memberCandidate is one eligible assignee inside a group.
type memberCandidate struct {
	UserID      string
	OpenTickets int64
}

// groupMembers is the shared iterator for the assignment strategies; deterministic
// order (by user id) is what makes round-robin reproducible.
func (r *Routing) groupMembers(ctx context.Context, tenantID, groupID string) ([]memberCandidate, error) {
	rows, err := r.Q.Query(ctx, `
		SELECT m.user_id,
		       (SELECT count(*) FROM tickets t
		        JOIN ticket_statuses st ON st.ticket_type_id = t.ticket_type_id AND st.name = t.status
		        WHERE t.assignee_id = m.user_id AND t.tenant_id = m.tenant_id
		          AND st.category IN ('open','pending'))
		FROM group_members m JOIN users u ON u.id = m.user_id AND u.is_active
		WHERE m.tenant_id = $1 AND m.group_id = $2
		ORDER BY m.user_id`, tenantID, groupID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []memberCandidate
	for rows.Next() {
		var c memberCandidate
		if err := rows.Scan(&c.UserID, &c.OpenTickets); err != nil {
			return nil, err
		}
		out = append(out, c)
	}
	return out, rows.Err()
}

// TakeRoundRobin advances the group's counter (row-locked, so concurrent routing
// interleaves instead of piling on one person) and returns who is next.
func (r *Routing) TakeRoundRobin(ctx context.Context, tenantID, groupID string) (string, error) {
	var counter int64
	err := r.Q.QueryRow(ctx, `
		UPDATE groups SET rr_counter = rr_counter + 1 WHERE tenant_id = $1 AND id = $2 RETURNING rr_counter`, tenantID, groupID).Scan(&counter)
	if db.IsNotFound(err) {
		return "", ErrGroupNotFound
	}
	if err != nil {
		return "", err
	}
	members, err := r.groupMembers(ctx, tenantID, groupID)
	if err != nil || len(members) == 0 {
		return "", err
	}
	return members[int(counter%int64(len(members)))].UserID, nil
}

// PeekRoundRobin predicts TakeRoundRobin's next result without advancing the
// group's counter. It is used by the routing simulator.
func (r *Routing) PeekRoundRobin(ctx context.Context, tenantID, groupID string) (string, error) {
	var counter int64
	err := r.Q.QueryRow(ctx, `SELECT rr_counter FROM groups WHERE tenant_id = $1 AND id = $2`, tenantID, groupID).Scan(&counter)
	if db.IsNotFound(err) {
		return "", ErrGroupNotFound
	}
	if err != nil {
		return "", err
	}
	members, err := r.groupMembers(ctx, tenantID, groupID)
	if err != nil || len(members) == 0 {
		return "", err
	}
	return members[int((counter+1)%int64(len(members)))].UserID, nil
}

// LeastLoadedMember picks whoever has the fewest open assigned tickets; ties break
// by user id so the choice is deterministic and testable.
func (r *Routing) LeastLoadedMember(ctx context.Context, tenantID, groupID string) (string, error) {
	members, err := r.groupMembers(ctx, tenantID, groupID)
	if err != nil || len(members) == 0 {
		return "", err
	}
	best := members[0]
	for _, m := range members[1:] {
		if m.OpenTickets < best.OpenTickets {
			best = m
		}
	}
	return best.UserID, nil
}

// GroupLead returns the group's lead, if any.
func (r *Routing) GroupLead(ctx context.Context, tenantID, groupID string) (string, error) {
	var userID string
	err := r.Q.QueryRow(ctx, `
		SELECT m.user_id FROM group_members m JOIN users u ON u.id = m.user_id AND u.is_active
		WHERE m.tenant_id = $1 AND m.group_id = $2 AND m.member_role = 'lead' LIMIT 1`, tenantID, groupID).Scan(&userID)
	if db.IsNotFound(err) {
		return "", nil
	}
	return userID, err
}

// GroupOnCall loads the rotation blob and strategy for a group.
func (r *Routing) GroupOnCall(ctx context.Context, tenantID, groupID string) (json.RawMessage, error) {
	var raw json.RawMessage
	err := r.Q.QueryRow(ctx, `SELECT on_call FROM groups WHERE tenant_id = $1 AND id = $2`, tenantID, groupID).Scan(&raw)
	if db.IsNotFound(err) {
		return nil, ErrGroupNotFound
	}
	return raw, err
}

// UserGroupIDs answers "which groups does this user belong to", the basis of
// "my inbox" and queue visibility.
func (r *Routing) UserGroupIDs(ctx context.Context, tenantID, userID string) ([]string, error) {
	rows, err := r.Q.Query(ctx,
		`SELECT group_id FROM group_members WHERE tenant_id = $1 AND user_id = $2::uuid`, tenantID, userID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []string{}
	for rows.Next() {
		var s string
		if err := rows.Scan(&s); err != nil {
			return nil, err
		}
		out = append(out, s)
	}
	return out, rows.Err()
}

// MemberOf reports whether the user is in the group (used to gate queue inboxes).
func (r *Routing) MemberOf(ctx context.Context, tenantID, groupID, userID string) (bool, error) {
	var ok bool
	err := r.Q.QueryRow(ctx,
		`SELECT EXISTS(SELECT 1 FROM group_members WHERE tenant_id = $1 AND group_id = $2 AND user_id = $3::uuid)`,
		tenantID, groupID, userID).Scan(&ok)
	return ok, err
}

// ---------------------------------------------------------------------------
// Queues
// ---------------------------------------------------------------------------

// ListQueues lists queues with owning group and open work counts.
func (r *Routing) ListQueues(ctx context.Context, tenantID string) ([]Queue, error) {
	rows, err := r.Q.Query(ctx, `
		SELECT q.id, q.name, q.description, coalesce(q.group_id::text, ''), coalesce(g.name, ''),
		       q.is_active, q.restricted, q.sort,
		       (SELECT count(*) FROM tickets t
		        JOIN ticket_statuses st ON st.ticket_type_id = t.ticket_type_id AND st.name = t.status
		        WHERE t.queue_id = q.id AND st.category IN ('open','pending'))
		FROM queues q LEFT JOIN groups g ON g.id = q.group_id
		WHERE q.tenant_id = $1
		ORDER BY q.sort, lower(q.name)`, tenantID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []Queue{}
	for rows.Next() {
		var q Queue
		if err := rows.Scan(&q.ID, &q.Name, &q.Description, &q.GroupID, &q.GroupName,
			&q.IsActive, &q.Restricted, &q.Sort, &q.OpenCount); err != nil {
			return nil, err
		}
		out = append(out, q)
	}
	return out, rows.Err()
}

// ResolveQueue finds a queue by id or name.
func (r *Routing) ResolveQueue(ctx context.Context, tenantID, idOrName string) (Queue, error) {
	var q Queue
	err := r.Q.QueryRow(ctx, `
		SELECT q.id, q.name, q.description, coalesce(q.group_id::text, ''), coalesce(g.name, ''),
		       q.is_active, q.restricted, q.sort, 0
		FROM queues q LEFT JOIN groups g ON g.id = q.group_id
		WHERE q.tenant_id = $1 AND (q.id::text = $2 OR q.name = $2::citext)`, tenantID, idOrName).
		Scan(&q.ID, &q.Name, &q.Description, &q.GroupID, &q.GroupName, &q.IsActive, &q.Restricted, &q.Sort, &q.OpenCount)
	if db.IsNotFound(err) {
		return q, ErrQueueNotFound
	}
	return q, err
}

// UpsertQueue creates or updates a queue by name.
func (r *Routing) UpsertQueue(ctx context.Context, tenantID, name, description, groupID string, sort int, active bool, restricted ...bool) (Queue, error) {
	var gid any
	if groupID != "" {
		gid = groupID
	}
	rest := false
	if len(restricted) > 0 {
		rest = restricted[0]
	}
	var id string
	err := r.Q.QueryRow(ctx, `
		INSERT INTO queues (tenant_id, name, description, group_id, sort, is_active, restricted)
		VALUES ($1, $2, $3, NULLIF($4, '')::uuid, $5, $6, $7)
		ON CONFLICT (tenant_id, name) DO UPDATE
		SET description = EXCLUDED.description,
		    group_id    = EXCLUDED.group_id,
		    sort        = EXCLUDED.sort,
		    is_active   = EXCLUDED.is_active,
		    restricted  = EXCLUDED.restricted
		RETURNING id`, tenantID, name, description, gid, sort, active, rest).Scan(&id)
	if err != nil {
		return Queue{}, err
	}
	return r.ResolveQueue(ctx, tenantID, id)
}

// DeleteQueue removes a queue; tickets keep working with the queue column nulled.
func (r *Routing) DeleteQueue(ctx context.Context, tenantID, id string) error {
	tag, err := r.Q.Exec(ctx, `DELETE FROM queues WHERE tenant_id = $1 AND id::text = $2`, tenantID, id)
	if err != nil {
		return err
	}
	if tag.RowsAffected() == 0 {
		return ErrQueueNotFound
	}
	return nil
}

// ---------------------------------------------------------------------------
// Rules
// ---------------------------------------------------------------------------

// ListRoutingRules returns the ordered rulebook.
func (r *Routing) ListRoutingRules(ctx context.Context, tenantID string) ([]RoutingRule, error) {
	rows, err := r.Q.Query(ctx, `
		SELECT id, name, description, sort, is_active, stop_on_match, conditions, actions
		FROM routing_rules WHERE tenant_id = $1 ORDER BY sort, lower(name)`, tenantID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []RoutingRule{}
	for rows.Next() {
		var rule RoutingRule
		if err := rows.Scan(&rule.ID, &rule.Name, &rule.Description, &rule.Sort,
			&rule.IsActive, &rule.StopOnMatch, &rule.Conditions, &rule.Actions); err != nil {
			return nil, err
		}
		out = append(out, rule)
	}
	return out, rows.Err()
}

// UpsertRoutingRule creates or replaces a rule by name.
func (r *Routing) UpsertRoutingRule(ctx context.Context, tenantID string, rule RoutingRule) (RoutingRule, error) {
	conds, acts := rule.Conditions, rule.Actions
	if len(conds) == 0 {
		conds = json.RawMessage(`[]`)
	}
	if len(acts) == 0 {
		acts = json.RawMessage(`{}`)
	}
	if strings.TrimSpace(rule.Name) == "" {
		return RoutingRule{}, fmt.Errorf("routing: rule name is required")
	}
	var id string
	err := r.Q.QueryRow(ctx, `
		INSERT INTO routing_rules (tenant_id, name, description, sort, is_active, stop_on_match, conditions, actions)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8)
		ON CONFLICT (tenant_id, name) DO UPDATE
		SET description   = EXCLUDED.description,
		    sort          = EXCLUDED.sort,
		    is_active     = EXCLUDED.is_active,
		    stop_on_match = EXCLUDED.stop_on_match,
		    conditions    = EXCLUDED.conditions,
		    actions       = EXCLUDED.actions
		RETURNING id`,
		tenantID, rule.Name, rule.Description, rule.Sort, rule.IsActive, rule.StopOnMatch, conds, acts).Scan(&id)
	if err != nil {
		return RoutingRule{}, err
	}
	rule.ID = id
	rule.Conditions, rule.Actions = conds, acts
	return rule, nil
}

// DeleteRoutingRule removes one rule.
func (r *Routing) DeleteRoutingRule(ctx context.Context, tenantID, id string) error {
	tag, err := r.Q.Exec(ctx, `DELETE FROM routing_rules WHERE tenant_id = $1 AND id::text = $2`, tenantID, id)
	if err != nil {
		return err
	}
	if tag.RowsAffected() == 0 {
		return ErrRuleNotFound
	}
	return nil
}

// ---------------------------------------------------------------------------
// Applying a decision to a ticket
// ---------------------------------------------------------------------------

// RouteTicketArgs carries everything a matched rule wants to stamp on a ticket.
// Empty/nil fields are left alone — rules compose instead of clobbering.
type RouteTicketArgs struct {
	TenantID   string
	TicketID   string
	QueueID    *string
	GroupID    *string
	AssigneeID *string
	Priority   string
	Category   string
	Custom     map[string]any
	ActorName  string
	Via        string
}

// RouteTicket applies a routing decision in one statement and records it on the
// timeline. Returns true when anything actually changed.
func (r *Routing) RouteTicket(ctx context.Context, in RouteTicketArgs) (bool, error) {
	var sets []string
	var args []any
	push := func(expr string, v any) {
		args = append(args, v)
		sets = append(sets, fmt.Sprintf(expr, len(args)))
	}
	customMerge := false
	if in.QueueID != nil {
		push("queue_id = $%d::uuid", *in.QueueID)
	}
	if in.GroupID != nil {
		push("group_id = $%d::uuid", *in.GroupID)
	}
	if in.AssigneeID != nil {
		// Keep an assignee that is already set. Routing fills an empty slot;
		// it does not take a ticket away from the person working it.
		push("assignee_id = CASE WHEN assignee_id IS NULL THEN $%d::uuid ELSE assignee_id END", *in.AssigneeID)
	}
	if in.Priority != "" {
		push("priority = $%d", in.Priority)
	}
	if in.Category != "" {
		push("category = $%d", in.Category)
	}
	if len(in.Custom) > 0 {
		customMerge = true
		args = append(args, mustJSONRaw(in.Custom))
	}
	if len(sets) == 0 && !customMerge {
		return false, nil
	}
	if customMerge {
		sets = append(sets, fmt.Sprintf("custom_fields = coalesce(custom_fields,'{}'::jsonb) || $%d::jsonb", len(args)))
	}
	args = append(args, in.TenantID, in.TicketID)
	_, err := r.Q.Exec(ctx, fmt.Sprintf(
		"UPDATE tickets SET %s WHERE tenant_id = $%d AND id = $%d::uuid",
		strings.Join(sets, ", "), len(args)-1, len(args)), args...)
	if err != nil {
		return false, err
	}

	details, _ := json.Marshal(map[string]any{
		"queue": in.QueueID != nil, "group": in.GroupID != nil,
		"assignee": deref(in.AssigneeID), "priority": in.Priority, "category": in.Category,
	})
	if _, err := r.Q.Exec(ctx, `
		INSERT INTO ticket_activities
		    (tenant_id, ticket_id, actor_id, actor_email, via, action, field, old_value, new_value, payload)
		VALUES ($1, $2, NULL, $3, $4, 'routed', '', '', 'routing rules', $5::jsonb)`,
		in.TenantID, in.TicketID, in.ActorName, in.Via, string(details)); err != nil {
		return false, err
	}
	if in.AssigneeID != nil && *in.AssigneeID != "" {
		// The assignee becomes a participant so "their queue" and watch-based
		// notification both find them without extra joins.
		if _, err := r.Q.Exec(ctx, `
			INSERT INTO ticket_participants (tenant_id, ticket_id, user_id, role)
			VALUES ($1, $2, $3::uuid, 'participant')
			ON CONFLICT (ticket_id, user_id) DO NOTHING`,
			in.TenantID, in.TicketID, *in.AssigneeID); err != nil {
			return false, err
		}
	}
	return true, nil
}

func deref(s *string) string {
	if s == nil {
		return ""
	}
	return *s
}

func mustJSONRaw(m map[string]any) json.RawMessage {
	b, err := json.Marshal(m)
	if err != nil {
		return json.RawMessage(`{}`)
	}
	return b
}

// ---------------------------------------------------------------------------
// Automation rules & Rule execution traces
// ---------------------------------------------------------------------------

// ListAutomationRules lists the tenant's automation rules ordered by sort then name.
func (r *Routing) ListAutomationRules(ctx context.Context, tenantID, trigger string) ([]AutomationRule, error) {
	rows, err := r.Q.Query(ctx, `
		SELECT id::text, tenant_id::text, name, description, trigger, sort, is_active, stop_on_match,
		       conditions, actions, created_at, updated_at
		FROM automation_rules
		WHERE tenant_id = $1::uuid AND ($2 = '' OR trigger = $2)
		ORDER BY sort, lower(name)`, tenantID, trigger)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []AutomationRule{}
	for rows.Next() {
		var rule AutomationRule
		if err := rows.Scan(&rule.ID, &rule.TenantID, &rule.Name, &rule.Description, &rule.Trigger,
			&rule.Sort, &rule.IsActive, &rule.StopOnMatch, &rule.Conditions, &rule.Actions,
			&rule.CreatedAt, &rule.UpdatedAt); err != nil {
			return nil, err
		}
		out = append(out, rule)
	}
	return out, rows.Err()
}

// UpsertAutomationRule creates or updates an automation rule by (tenant_id, name).
func (r *Routing) UpsertAutomationRule(ctx context.Context, tenantID string, rule AutomationRule) (AutomationRule, error) {
	conds, acts := rule.Conditions, rule.Actions
	if len(conds) == 0 {
		conds = json.RawMessage(`[]`)
	}
	if len(acts) == 0 {
		acts = json.RawMessage(`{}`)
	}
	if strings.TrimSpace(rule.Name) == "" {
		return AutomationRule{}, fmt.Errorf("routing: automation rule name is required")
	}
	var out AutomationRule
	err := r.Q.QueryRow(ctx, `
		INSERT INTO automation_rules (tenant_id, name, description, trigger, sort, is_active, stop_on_match, conditions, actions)
		VALUES ($1::uuid, $2, $3, $4, $5, $6, $7, $8, $9)
		ON CONFLICT (tenant_id, name) DO UPDATE
		SET description   = EXCLUDED.description,
		    trigger       = EXCLUDED.trigger,
		    sort          = EXCLUDED.sort,
		    is_active     = EXCLUDED.is_active,
		    stop_on_match = EXCLUDED.stop_on_match,
		    conditions    = EXCLUDED.conditions,
		    actions       = EXCLUDED.actions,
		    updated_at    = clock_timestamp()
		RETURNING id::text, tenant_id::text, name, description, trigger, sort, is_active, stop_on_match,
		          conditions, actions, created_at, updated_at`,
		tenantID, rule.Name, rule.Description, rule.Trigger, rule.Sort, rule.IsActive, rule.StopOnMatch, conds, acts).
		Scan(&out.ID, &out.TenantID, &out.Name, &out.Description, &out.Trigger,
			&out.Sort, &out.IsActive, &out.StopOnMatch, &out.Conditions, &out.Actions,
			&out.CreatedAt, &out.UpdatedAt)
	return out, err
}

// DeleteAutomationRule deletes an automation rule by id or name.
func (r *Routing) DeleteAutomationRule(ctx context.Context, tenantID, idOrName string) error {
	tag, err := r.Q.Exec(ctx, `
		DELETE FROM automation_rules
		WHERE tenant_id = $1::uuid AND (id::text = $2 OR name = $2::citext)`, tenantID, idOrName)
	if err != nil {
		return err
	}
	if tag.RowsAffected() == 0 {
		return ErrRuleNotFound
	}
	return nil
}

// RecordAutomationRun claims (rule_id, ticket_id, ticket_version) so the same rule
// never fires twice on the same ticket version (loop prevention). Returns true when
// newly claimed, false when already executed on this version.
func (r *Routing) RecordAutomationRun(ctx context.Context, tenantID, ruleID, ticketID string, ticketVersion int) (bool, error) {
	tag, err := r.Q.Exec(ctx, `
		INSERT INTO automation_runs (tenant_id, rule_id, ticket_id, ticket_version)
		VALUES ($1::uuid, $2::uuid, $3::uuid, $4)
		ON CONFLICT (rule_id, ticket_id, ticket_version) DO NOTHING`,
		tenantID, ruleID, ticketID, ticketVersion)
	if err != nil {
		return false, err
	}
	return tag.RowsAffected() > 0, nil
}

// InsertRuleExecution logs one rule evaluation step against a ticket.
func (r *Routing) InsertRuleExecution(ctx context.Context, tenantID string, ex RuleExecution) error {
	applied := ex.Applied
	if len(applied) == 0 {
		applied = json.RawMessage(`{}`)
	}
	var ruleID any
	if ex.RuleID != nil && *ex.RuleID != "" {
		ruleID = *ex.RuleID
	}
	_, err := r.Q.Exec(ctx, `
		INSERT INTO rule_executions (tenant_id, ticket_id, phase, rule_id, rule_name, matched, reason, applied)
		VALUES ($1::uuid, $2::uuid, $3, $4::uuid, $5, $6, $7, $8::jsonb)`,
		tenantID, ex.TicketID, ex.Phase, ruleID, ex.RuleName, ex.Matched, ex.Reason, applied)
	return err
}

// ListRuleExecutions returns rule evaluation traces for a ticket, oldest first.
func (r *Routing) ListRuleExecutions(ctx context.Context, tenantID, ticketID string) ([]RuleExecution, error) {
	rows, err := r.Q.Query(ctx, `
		SELECT id::text, ticket_id::text, phase, rule_id::text, rule_name, matched, reason, applied, created_at
		FROM rule_executions
		WHERE tenant_id = $1::uuid AND ticket_id = $2::uuid
		ORDER BY created_at, id`, tenantID, ticketID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []RuleExecution{}
	for rows.Next() {
		var ex RuleExecution
		if err := rows.Scan(&ex.ID, &ex.TicketID, &ex.Phase, &ex.RuleID, &ex.RuleName,
			&ex.Matched, &ex.Reason, &ex.Applied, &ex.CreatedAt); err != nil {
			return nil, err
		}
		out = append(out, ex)
	}
	return out, rows.Err()
}

// TenantsWithHourlyAutomations lists tenants that have an active hourly rule.
// The worker calls this outside a tenant transaction; RLS is not bound.
func (r *Routing) TenantsWithHourlyAutomations(ctx context.Context) ([]string, error) {
	rows, err := r.Q.Query(ctx, `
		SELECT DISTINCT tenant_id::text
		FROM automation_rules
		WHERE is_active AND trigger = 'schedule_hourly'`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		out = append(out, id)
	}
	return out, rows.Err()
}
