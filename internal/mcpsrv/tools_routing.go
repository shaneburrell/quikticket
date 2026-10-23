package mcpsrv

import (
	"context"
	"encoding/json"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/shaneburrell/quikticket/internal/notify"
	"github.com/shaneburrell/quikticket/internal/repo"
	"github.com/shaneburrell/quikticket/internal/routing"
	"github.com/shaneburrell/quikticket/internal/tickets"
)

// RoutingService is the slice of the routing module agents may reach. The same
// service the REST routes call, with the same permission checks inside.
type RoutingService interface {
	ListGroups(ctx context.Context) ([]repo.Group, error)
	Workload(ctx context.Context) ([]routing.GroupDetail, error)
	ListQueues(ctx context.Context) ([]repo.Queue, error)
	ListRules(ctx context.Context) ([]repo.RoutingRule, error)
	UpsertRule(ctx context.Context, name string, in routing.RuleInput) (repo.RoutingRule, error)
	DeleteRule(ctx context.Context, id string) error
	ListAutomations(ctx context.Context, trigger string) ([]repo.AutomationRule, error)
	UpsertAutomation(ctx context.Context, in routing.AutomationInput) (repo.AutomationRule, error)
	DeleteAutomation(ctx context.Context, idOrName string) error
	SimulateRouting(ctx context.Context, in routing.SimulateInput) (routing.SimulationResult, error)
	ExplainTicket(ctx context.Context, ticketRef string) (routing.TicketExplanation, error)
}

// NotifyService is the inbox/preferences half of the notify module.
type NotifyService interface {
	Inbox(ctx context.Context, unreadOnly bool, limit int) ([]repo.Notification, int, error)
	MarkRead(ctx context.Context, id string) error
	MarkAllRead(ctx context.Context) (int, error)
	GetPrefs(ctx context.Context) (repo.Prefs, error)
	SetPrefs(ctx context.Context, in notify.PrefsInput) (repo.Prefs, error)
}

// registerRoutingTools exposes groups, queues, and the rulebook. Reading is a
// staff capability; changing rules needs routing:manage, enforced by the service.
func registerRoutingTools(s *mcp.Server, deps Deps) {
	mcp.AddTool(s, &mcp.Tool{
		Name:        "groups_list",
		Description: "Assignment groups with strategy (round_robin, least_loaded, on_call, manual), member counts, and open ticket load. with_members=true returns each member and their current load — that needs routing:read either way.",
		Annotations: &mcp.ToolAnnotations{Title: "List groups", ReadOnlyHint: true},
	}, func(ctx context.Context, req *mcp.CallToolRequest, in struct {
		WithMembers bool `json:"with_members,omitempty" jsonschema:"include each member and their open-ticket count"`
	}) (*mcp.CallToolResult, groupsOut, error) {
		c, err := deps.caller(ctx, req)
		if err != nil {
			return nil, groupsOut{}, err
		}
		cctx := c.Context(ctx)
		out := groupsOut{Groups: []groupView{}}
		if in.WithMembers {
			details, err := deps.Routing.Workload(cctx)
			if err != nil {
				return toolErrorOut(errText(err)), groupsOut{}, nil
			}
			for _, d := range details {
				gv := toGroupView(d.Group)
				gv.Members = d.Members
				out.Groups = append(out.Groups, gv)
			}
			return nil, out, nil
		}
		groups, err := deps.Routing.ListGroups(cctx)
		if err != nil {
			return toolErrorOut(errText(err)), groupsOut{}, nil
		}
		for _, g := range groups {
			out.Groups = append(out.Groups, toGroupView(g))
		}
		return nil, out, nil
	})

	mcp.AddTool(s, &mcp.Tool{
		Name:        "queues_list",
		Description: "Work queues with owning group and open-ticket counts. Tickets land in queues via routing rules.",
		Annotations: &mcp.ToolAnnotations{Title: "List queues", ReadOnlyHint: true},
	}, func(ctx context.Context, req *mcp.CallToolRequest, in struct{}) (*mcp.CallToolResult, queuesOut, error) {
		c, err := deps.caller(ctx, req)
		if err != nil {
			return nil, queuesOut{}, err
		}
		queues, err := deps.Routing.ListQueues(c.Context(ctx))
		if err != nil {
			return toolErrorOut(errText(err)), queuesOut{}, nil
		}
		if queues == nil {
			queues = []repo.Queue{}
		}
		return nil, queuesOut{Queues: queues}, nil
	})

	mcp.AddTool(s, &mcp.Tool{
		Name: "queue_my_inbox",
		Description: "Open tickets in my face: assigned to me or sitting in a queue whose group I belong to. " +
			"Same visibility rules as tickets_search; use tickets_search with queue=<name> or group=<name> for other buckets.",
		Annotations: &mcp.ToolAnnotations{Title: "My inbox", ReadOnlyHint: true},
	}, func(ctx context.Context, req *mcp.CallToolRequest, in struct {
		Limit  int    `json:"limit,omitempty" jsonschema:"page size, default 25"`
		Cursor string `json:"cursor,omitempty" jsonschema:"next_cursor from a previous page"`
	}) (*mcp.CallToolResult, searchOut, error) {
		c, err := deps.caller(ctx, req)
		if err != nil {
			return nil, searchOut{}, err
		}
		if deps.Tickets == nil {
			return toolErrorOut("ticket search is not available in this server"), searchOut{}, nil
		}
		q := url.Values{}
		q.Set("inbox", "true")
		q.Set("open", "true")
		if in.Limit > 0 {
			q.Set("limit", strconv.Itoa(in.Limit))
		}
		if in.Cursor != "" {
			q.Set("cursor", in.Cursor)
		}
		f, err := tickets.ParseFilter(tickets.FilterParams{
			Raw: q, ViewerID: c.Actor.UserID, OwnOnly: tickets.OwnOnlyFor(c.Actor, c.Grant),
		})
		if err != nil {
			return toolErrorOut(err.Error()), searchOut{}, nil
		}
		page, err := deps.Tickets.Search(c.Context(ctx), f)
		if err != nil {
			return toolErrorOut(errText(err)), searchOut{}, nil
		}
		out := searchOut{Count: len(page.Items), NextCursor: page.NextCursor, Sort: page.Sort, Tickets: []ticketSummaryOut{}}
		for _, t := range page.Items {
			out.Tickets = append(out.Tickets, ticketSummary(t))
		}
		return nil, out, nil
	})

	mcp.AddTool(s, &mcp.Tool{
		Name:        "routing_rules_list",
		Description: "The routing rulebook in evaluation order: conditions (workflow-guard shape) and actions per rule.",
		Annotations: &mcp.ToolAnnotations{Title: "List routing rules", ReadOnlyHint: true},
	}, func(ctx context.Context, req *mcp.CallToolRequest, in struct{}) (*mcp.CallToolResult, rulesOut, error) {
		c, err := deps.caller(ctx, req)
		if err != nil {
			return nil, rulesOut{}, err
		}
		rules, err := deps.Routing.ListRules(c.Context(ctx))
		if err != nil {
			return toolErrorOut(errText(err)), rulesOut{}, nil
		}
		out := rulesOut{Rules: make([]ruleView, 0, len(rules))}
		for _, r := range rules {
			out.Rules = append(out.Rules, toRuleView(r))
		}
		return nil, out, nil
	})

	mcp.AddTool(s, &mcp.Tool{
		Name: "routing_rules_upsert",
		Description: "Create or replace a routing rule by name (needs routing:manage). Rules evaluate in sort order; " +
			"a matching rule with stop_on_match ends the pass. Conditions use the guard shape " +
			`[{"field":"priority","op":"in","value":["critical"]}] — fields: type, status, priority, impact, urgency, category, subcategory, source, tags, title, requester_id, assignee_id, custom.<key>. ` +
			`Actions: queue/group by name, assign = group_strategy|round_robin|least_loaded|on_call|lead|keep, priority, category, fields = custom-field merges.`,
		Annotations: &mcp.ToolAnnotations{Title: "Upsert routing rule"},
	}, func(ctx context.Context, req *mcp.CallToolRequest, in ruleUpsertIn) (*mcp.CallToolResult, ruleOut, error) {
		c, err := deps.caller(ctx, req)
		if err != nil {
			return nil, ruleOut{}, err
		}
		conds, err := json.Marshal(in.Conditions)
		if err != nil {
			return toolErrorOut("conditions must be an array of {field, op, value} guards"), ruleOut{}, nil
		}
		rule, err := deps.Routing.UpsertRule(c.Context(ctx), in.Name, routing.RuleInput{
			Description: in.Description, Sort: in.Sort, IsActive: in.IsActive,
			StopOnMatch: in.StopOnMatch, Conditions: conds, Actions: in.Actions,
		})
		if err != nil {
			return toolErrorOut(errText(err)), ruleOut{}, nil
		}
		return nil, ruleOut{Rule: toRuleView(rule)}, nil
	})

	mcp.AddTool(s, &mcp.Tool{
		Name:        "routing_rules_delete",
		Description: "Delete a routing rule by id (needs routing:manage).",
		Annotations: &mcp.ToolAnnotations{Title: "Delete routing rule", DestructiveHint: boolPtr(true)},
	}, func(ctx context.Context, req *mcp.CallToolRequest, in struct {
		ID string `json:"id" jsonschema:"rule id"`
	}) (*mcp.CallToolResult, okOut, error) {
		c, err := deps.caller(ctx, req)
		if err != nil {
			return nil, okOut{}, err
		}
		if err := deps.Routing.DeleteRule(c.Context(ctx), in.ID); err != nil {
			return toolErrorOut(errText(err)), okOut{}, nil
		}
		return nil, okOut{OK: true}, nil
	})

	mcp.AddTool(s, &mcp.Tool{
		Name:        "routing_simulate",
		Description: "Dry-run routing rules against a hypothetical ticket payload without writing to the database or advancing round-robin counters.",
		Annotations: &mcp.ToolAnnotations{Title: "Simulate routing rules", ReadOnlyHint: true},
	}, func(ctx context.Context, req *mcp.CallToolRequest, in routing.SimulateInput) (*mcp.CallToolResult, routing.SimulationResult, error) {
		c, err := deps.caller(ctx, req)
		if err != nil {
			return nil, routing.SimulationResult{}, err
		}
		res, err := deps.Routing.SimulateRouting(c.Context(ctx), in)
		if err != nil {
			return toolErrorOut(errText(err)), routing.SimulationResult{}, nil
		}
		return nil, res, nil
	})

	mcp.AddTool(s, &mcp.Tool{
		Name:        "ticket_explain",
		Description: "Return the rule execution trace (which routing/automation rules matched, which skipped and why, and what actions applied) for a ticket.",
		Annotations: &mcp.ToolAnnotations{Title: "Explain ticket routing & automation", ReadOnlyHint: true},
	}, func(ctx context.Context, req *mcp.CallToolRequest, in struct {
		Ticket string `json:"ticket" jsonschema:"ticket number (INC-1) or UUID"`
	}) (*mcp.CallToolResult, ticketExplainOut, error) {
		c, err := deps.caller(ctx, req)
		if err != nil {
			return nil, ticketExplainOut{}, err
		}
		res, err := deps.Routing.ExplainTicket(c.Context(ctx), in.Ticket)
		if err != nil {
			return toolErrorOut(errText(err)), ticketExplainOut{}, nil
		}
		execs := make([]ruleExecutionView, 0, len(res.Executions))
		for _, ex := range res.Executions {
			execs = append(execs, ruleExecutionView{
				ID: ex.ID, TicketID: ex.TicketID, Phase: ex.Phase, RuleID: ex.RuleID,
				RuleName: ex.RuleName, Matched: ex.Matched, Reason: ex.Reason,
				Applied: decoded(ex.Applied), CreatedAt: ex.CreatedAt,
			})
		}
		return nil, ticketExplainOut{
			TicketID: res.TicketID, Number: res.Number, Queue: res.Queue,
			Group: res.Group, Assignee: res.Assignee, Priority: res.Priority,
			Executions: execs,
		}, nil
	})

	mcp.AddTool(s, &mcp.Tool{
		Name:        "automations_list",
		Description: "List post-create and scheduled automation rules (needs routing:read).",
		Annotations: &mcp.ToolAnnotations{Title: "List automation rules", ReadOnlyHint: true},
	}, func(ctx context.Context, req *mcp.CallToolRequest, in struct {
		Trigger string `json:"trigger,omitempty" jsonschema:"optional trigger filter: ticket_updated | comment_added | status_changed | schedule_hourly"`
	}) (*mcp.CallToolResult, automationsOut, error) {
		c, err := deps.caller(ctx, req)
		if err != nil {
			return nil, automationsOut{}, err
		}
		rules, err := deps.Routing.ListAutomations(c.Context(ctx), in.Trigger)
		if err != nil {
			return toolErrorOut(errText(err)), automationsOut{}, nil
		}
		out := automationsOut{Automations: make([]automationView, 0, len(rules))}
		for _, r := range rules {
			out.Automations = append(out.Automations, toAutomationView(r))
		}
		return nil, out, nil
	})

	mcp.AddTool(s, &mcp.Tool{
		Name:        "automation_upsert",
		Description: "Create or update a post-create or scheduled automation rule (needs routing:manage).",
		Annotations: &mcp.ToolAnnotations{Title: "Upsert automation rule"},
	}, func(ctx context.Context, req *mcp.CallToolRequest, in automationUpsertIn) (*mcp.CallToolResult, automationOut, error) {
		c, err := deps.caller(ctx, req)
		if err != nil {
			return nil, automationOut{}, err
		}
		conds, err := json.Marshal(in.Conditions)
		if err != nil {
			return toolErrorOut("conditions must be an array of {field, op, value} guards"), automationOut{}, nil
		}
		rule, err := deps.Routing.UpsertAutomation(c.Context(ctx), routing.AutomationInput{
			Name: in.Name, Description: in.Description, Trigger: in.Trigger,
			Sort: in.Sort, IsActive: in.IsActive, StopOnMatch: in.StopOnMatch,
			Conditions: conds, Actions: in.Actions,
		})
		if err != nil {
			return toolErrorOut(errText(err)), automationOut{}, nil
		}
		v := toAutomationView(rule)
		return nil, automationOut{Automation: &v}, nil
	})

	mcp.AddTool(s, &mcp.Tool{
		Name:        "automation_delete",
		Description: "Delete an automation rule by id or name (needs routing:manage).",
		Annotations: &mcp.ToolAnnotations{Title: "Delete automation rule", DestructiveHint: boolPtr(true)},
	}, func(ctx context.Context, req *mcp.CallToolRequest, in struct {
		ID string `json:"id" jsonschema:"automation rule id or name"`
	}) (*mcp.CallToolResult, okOut, error) {
		c, err := deps.caller(ctx, req)
		if err != nil {
			return nil, okOut{}, err
		}
		if err := deps.Routing.DeleteAutomation(c.Context(ctx), in.ID); err != nil {
			return toolErrorOut(errText(err)), okOut{}, nil
		}
		return nil, okOut{OK: true}, nil
	})
}

// registerNotifyTools covers the personal inbox: what the bell shows, and how it
// arrives. Everything here is scoped to the calling identity — there is no way to
// read another user's inbox through MCP, by design.
func registerNotifyTools(s *mcp.Server, deps Deps) {
	mcp.AddTool(s, &mcp.Tool{
		Name:        "notifications_list",
		Description: "My notification inbox (newest first) with the unread count behind the bell.",
		Annotations: &mcp.ToolAnnotations{Title: "List my notifications", ReadOnlyHint: true},
	}, func(ctx context.Context, req *mcp.CallToolRequest, in struct {
		UnreadOnly bool `json:"unread_only,omitempty" jsonschema:"only rows that are still unread"`
		Limit      int  `json:"limit,omitempty" jsonschema:"page size, default 25, max 200"`
	}) (*mcp.CallToolResult, inboxOut, error) {
		c, err := deps.caller(ctx, req)
		if err != nil {
			return nil, inboxOut{}, err
		}
		items, unread, err := deps.Notify.Inbox(c.Context(ctx), in.UnreadOnly, in.Limit)
		if err != nil {
			return toolErrorOut(errText(err)), inboxOut{}, nil
		}
		if items == nil {
			items = []repo.Notification{}
		}
		return nil, inboxOut{Items: items, Unread: unread}, nil
	})

	mcp.AddTool(s, &mcp.Tool{
		Name:        "notifications_mark_read",
		Description: "Mark one notification read by id, or the whole inbox read when id is omitted.",
		Annotations: &mcp.ToolAnnotations{Title: "Mark notifications read"},
	}, func(ctx context.Context, req *mcp.CallToolRequest, in struct {
		ID string `json:"id,omitempty" jsonschema:"notification id; empty marks everything read"`
	}) (*mcp.CallToolResult, okOut, error) {
		c, err := deps.caller(ctx, req)
		if err != nil {
			return nil, okOut{}, err
		}
		if strings.TrimSpace(in.ID) == "" {
			n, err := deps.Notify.MarkAllRead(c.Context(ctx))
			if err != nil {
				return toolErrorOut(errText(err)), okOut{}, nil
			}
			return nil, okOut{OK: true, Marked: n}, nil
		}
		if err := deps.Notify.MarkRead(c.Context(ctx), in.ID); err != nil {
			return toolErrorOut(errText(err)), okOut{}, nil
		}
		return nil, okOut{OK: true, Marked: 1}, nil
	})

	mcp.AddTool(s, &mcp.Tool{
		Name:        "notification_preferences_get",
		Description: "My channel preferences: which channels are on, email digest mode (instant|daily|off), and quiet hours.",
		Annotations: &mcp.ToolAnnotations{Title: "Get notification prefs", ReadOnlyHint: true},
	}, func(ctx context.Context, req *mcp.CallToolRequest, in struct{}) (*mcp.CallToolResult, prefsOut, error) {
		c, err := deps.caller(ctx, req)
		if err != nil {
			return nil, prefsOut{}, err
		}
		prefs, err := deps.Notify.GetPrefs(c.Context(ctx))
		if err != nil {
			return toolErrorOut(errText(err)), prefsOut{}, nil
		}
		v := toPrefsView(prefs)
		return nil, prefsOut{Prefs: &v}, nil
	})

	mcp.AddTool(s, &mcp.Tool{
		Name: "notification_preferences_set",
		Description: "Replace my notification preferences. channels: {" + `"in_app":true,"email":true` + "}; " +
			"digest: instant | daily | off (email batching); quiet_hours: {\"start\":\"22:00\",\"end\":\"07:00\",\"tz\":\"Europe/Berlin\"} defers email, never drops it.",
		Annotations: &mcp.ToolAnnotations{Title: "Set notification prefs"},
	}, func(ctx context.Context, req *mcp.CallToolRequest, in prefsSetIn) (*mcp.CallToolResult, prefsOut, error) {
		c, err := deps.caller(ctx, req)
		if err != nil {
			return nil, prefsOut{}, err
		}
		var qh json.RawMessage
		if in.QuietHours != nil {
			raw, err := json.Marshal(in.QuietHours)
			if err != nil {
				return toolErrorOut("quiet_hours must be an object of start/end/tz"), prefsOut{}, nil
			}
			qh = raw
		}
		prefs, err := deps.Notify.SetPrefs(c.Context(ctx), notify.PrefsInput{
			Channels: in.Channels, Digest: in.Digest, QuietHours: qh,
		})
		if err != nil {
			return toolErrorOut(errText(err)), prefsOut{}, nil
		}
		v := toPrefsView(prefs)
		return nil, prefsOut{Prefs: &v}, nil
	})
}

// --- input/output shapes -------------------------------------------------------

type groupsOut struct {
	Groups []groupView `json:"groups" jsonschema:"assignment groups"`
}

type groupView struct {
	ID          string             `json:"id"`
	Name        string             `json:"name"`
	Description string             `json:"description,omitempty"`
	Strategy    string             `json:"strategy"`
	OnCall      any                `json:"on_call"`
	IsActive    bool               `json:"is_active"`
	MemberCount int                `json:"member_count"`
	LeadName    string             `json:"lead_name,omitempty"`
	OpenTickets int64              `json:"open_tickets"`
	Members     []repo.GroupMember `json:"members,omitempty" jsonschema:"present with with_members=true"`
}

func toGroupView(g repo.Group) groupView {
	return groupView{
		ID: g.ID, Name: g.Name, Description: g.Description, Strategy: g.Strategy,
		OnCall: decoded(g.OnCall), IsActive: g.IsActive, MemberCount: g.MemberCount,
		LeadName: g.LeadName, OpenTickets: g.OpenTickets,
	}
}

type queuesOut struct {
	Queues []repo.Queue `json:"queues" jsonschema:"work queues with open counts"`
}

type rulesOut struct {
	Rules []ruleView `json:"rules" jsonschema:"the rulebook in evaluation order"`
}

// ruleView decodes the raw jsonb columns: the MCP SDK validates output against a
// generated schema, and raw bytes would be typed as arrays (learned the hard way
// with custom_fields on Day 3).
type ruleView struct {
	ID          string `json:"id"`
	Name        string `json:"name"`
	Description string `json:"description,omitempty"`
	Sort        int    `json:"sort"`
	IsActive    bool   `json:"is_active"`
	StopOnMatch bool   `json:"stop_on_match"`
	Conditions  any    `json:"conditions"`
	Actions     any    `json:"actions"`
}

func toRuleView(r repo.RoutingRule) ruleView {
	return ruleView{
		ID: r.ID, Name: r.Name, Description: r.Description, Sort: r.Sort,
		IsActive: r.IsActive, StopOnMatch: r.StopOnMatch,
		Conditions: decoded(r.Conditions), Actions: decoded(r.Actions),
	}
}

func decoded(raw []byte) any {
	var v any
	if err := json.Unmarshal(raw, &v); err != nil {
		return nil
	}
	return v
}

// ruleUpsertIn keeps conditions as generic objects: the guard value can be a
// string or a list, and the service validates the real shape.
type ruleUpsertIn struct {
	Name        string           `json:"name" jsonschema:"rule name; upserting an existing name replaces it"`
	Description string           `json:"description,omitempty" jsonschema:"what this rule is for"`
	Sort        int              `json:"sort,omitempty" jsonschema:"evaluation order, lower runs first (default 100)"`
	IsActive    *bool            `json:"is_active,omitempty" jsonschema:"disable without deleting (default true)"`
	StopOnMatch *bool            `json:"stop_on_match,omitempty" jsonschema:"stop evaluating after this rule matches (default true)"`
	Conditions  []map[string]any `json:"conditions,omitempty" jsonschema:"guards that must all hold, e.g. [{\"field\":\"priority\",\"op\":\"in\",\"value\":[\"critical\"]}]"`
	Actions     routing.Actions  `json:"actions" jsonschema:"what to stamp: queue, group, assign, priority, category, fields"`
}

type ruleOut struct {
	Rule ruleView `json:"rule" jsonschema:"the stored rule"`
}

type inboxOut struct {
	Items  []repo.Notification `json:"items" jsonschema:"inbox rows, newest first"`
	Unread int                 `json:"unread" jsonschema:"how many are still unread"`
}

type prefsOut struct {
	// Pointer so the zero value of an error result omits the field entirely
	// instead of failing schema validation with a null object.
	Prefs *prefsView `json:"prefs,omitempty" jsonschema:"channel toggles, digest mode, quiet hours"`
}

type prefsView struct {
	Channels   map[string]bool `json:"channels,omitempty"`
	Digest     string          `json:"digest,omitempty"`
	QuietHours any             `json:"quiet_hours,omitempty"`
	UpdatedAt  time.Time       `json:"updated_at"`
}

func toPrefsView(p repo.Prefs) prefsView {
	return prefsView{Channels: p.Channels, Digest: p.Digest,
		QuietHours: decoded(p.QuietHours), UpdatedAt: p.UpdatedAt}
}

type prefsSetIn struct {
	Channels   map[string]bool `json:"channels,omitempty" jsonschema:"which channels are on: in_app and email"`
	Digest     string          `json:"digest,omitempty" jsonschema:"instant | daily | off"`
	QuietHours map[string]any  `json:"quiet_hours,omitempty" jsonschema:"{start, end, tz} — email waits, never drops"`
}

type okOut struct {
	OK     bool `json:"ok"`
	Marked int  `json:"marked,omitempty" jsonschema:"rows marked read"`
}

func boolPtr(b bool) *bool { return &b }

type automationView struct {
	ID          string    `json:"id"`
	Name        string    `json:"name"`
	Description string    `json:"description,omitempty"`
	Trigger     string    `json:"trigger"`
	Sort        int       `json:"sort"`
	IsActive    bool      `json:"is_active"`
	StopOnMatch bool      `json:"stop_on_match"`
	Conditions  any       `json:"conditions"`
	Actions     any       `json:"actions"`
	CreatedAt   time.Time `json:"created_at"`
	UpdatedAt   time.Time `json:"updated_at"`
}

func toAutomationView(r repo.AutomationRule) automationView {
	return automationView{
		ID: r.ID, Name: r.Name, Description: r.Description, Trigger: r.Trigger,
		Sort: r.Sort, IsActive: r.IsActive, StopOnMatch: r.StopOnMatch,
		Conditions: decoded(r.Conditions), Actions: decoded(r.Actions),
		CreatedAt: r.CreatedAt, UpdatedAt: r.UpdatedAt,
	}
}

type automationsOut struct {
	Automations []automationView `json:"automations" jsonschema:"automation rules"`
}

type automationOut struct {
	Automation *automationView `json:"automation,omitempty" jsonschema:"the stored automation rule"`
}

type automationUpsertIn struct {
	Name        string           `json:"name" jsonschema:"automation rule name"`
	Description string           `json:"description,omitempty" jsonschema:"what this rule does"`
	Trigger     string           `json:"trigger" jsonschema:"ticket_updated | comment_added | status_changed | schedule_hourly"`
	Sort        int              `json:"sort,omitempty" jsonschema:"evaluation order, lower runs first (default 100)"`
	IsActive    *bool            `json:"is_active,omitempty" jsonschema:"active toggle (default true)"`
	StopOnMatch *bool            `json:"stop_on_match,omitempty" jsonschema:"stop evaluating further rules on match (default true)"`
	Conditions  []map[string]any `json:"conditions,omitempty" jsonschema:"guards that must all hold"`
	Actions     routing.Actions  `json:"actions" jsonschema:"actions to perform when matched"`
}

type ruleExecutionView struct {
	ID        string    `json:"id"`
	TicketID  string    `json:"ticket_id"`
	Phase     string    `json:"phase"`
	RuleID    *string   `json:"rule_id,omitempty"`
	RuleName  string    `json:"rule_name"`
	Matched   bool      `json:"matched"`
	Reason    string    `json:"reason,omitempty"`
	Applied   any       `json:"applied"`
	CreatedAt time.Time `json:"created_at"`
}

type ticketExplainOut struct {
	TicketID   string              `json:"ticket_id"`
	Number     string              `json:"number"`
	Queue      string              `json:"queue,omitempty"`
	Group      string              `json:"group,omitempty"`
	Assignee   string              `json:"assignee,omitempty"`
	Priority   string              `json:"priority"`
	Executions []ruleExecutionView `json:"executions"`
}
