package routing

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/shaneburrell/quikticket/internal/authz"
	"github.com/shaneburrell/quikticket/internal/config"
	"github.com/shaneburrell/quikticket/internal/db"
	"github.com/shaneburrell/quikticket/internal/repo"
	"github.com/shaneburrell/quikticket/internal/tenant"
	"github.com/shaneburrell/quikticket/internal/tickets"
)

// Service owns groups, queues, and routing rules. REST and MCP call these same
// methods; authz is checked here so a forgotten transport check cannot widen access.
type Service struct {
	cfg  *config.Config
	pool *pgxpool.Pool
	log  *slog.Logger
	clk  func() time.Time
	// transitions applies automation status actions through the ticket workflow.
	// Nil until tickets.SetRouter binds this service back to the ticket service.
	transitions ticketTransitioner
}

// ticketTransitioner is the ticket workflow, implemented by tickets.Service.
type ticketTransitioner interface {
	SystemTransition(ctx context.Context, idOrNumber string, in tickets.TransitionInput) (repo.Ticket, tickets.TransitionView, error)
}

// BindTicketTransitions wires status actions to the ticket workflow. The
// parameter is any so tickets.SetRouter can pass itself without an import cycle.
func (s *Service) BindTicketTransitions(t any) {
	if tr, ok := t.(ticketTransitioner); ok {
		s.transitions = tr
	}
}

// New builds the routing service.
func New(cfg *config.Config, pool *pgxpool.Pool, logger *slog.Logger) *Service {
	return &Service{cfg: cfg, pool: pool, log: logger.With("component", "routing"), clk: time.Now}
}

func (s *Service) repo(ctx context.Context) *repo.Routing {
	return repo.NewRouting(db.QuerierFrom(ctx, s.pool))
}

var errNoActor = errors.New("routing: no actor on context")

func actorFrom(ctx context.Context) (tenant.Actor, error) {
	a, ok := tenant.FromContext(ctx)
	if !ok {
		return a, errNoActor
	}
	return a, nil
}

// ---------------------------------------------------------------------------
// Groups
// ---------------------------------------------------------------------------

// ListGroups returns all groups with workload counts.
func (s *Service) ListGroups(ctx context.Context) ([]repo.Group, error) {
	a, err := actorFrom(ctx)
	if err != nil {
		return nil, err
	}
	if err := authz.Require(ctx, authz.RoutingRead); err != nil {
		return nil, err
	}
	return s.repo(ctx).ListGroups(ctx, a.TenantID)
}

// GroupDetail is a group plus its members — the workload view in one call.
type GroupDetail struct {
	repo.Group
	Members []repo.GroupMember `json:"members"`
}

// GetGroup loads one group (by id or name) with its members.
func (s *Service) GetGroup(ctx context.Context, idOrName string) (GroupDetail, error) {
	a, err := actorFrom(ctx)
	if err != nil {
		return GroupDetail{}, err
	}
	if err := authz.Require(ctx, authz.RoutingRead); err != nil {
		return GroupDetail{}, err
	}
	g, err := s.repo(ctx).GetGroup(ctx, a.TenantID, idOrName)
	if err != nil {
		return GroupDetail{}, err
	}
	members, err := s.repo(ctx).ListGroupMembers(ctx, a.TenantID, g.ID)
	if err != nil {
		return GroupDetail{}, err
	}
	return GroupDetail{Group: g, Members: members}, nil
}

// MemberSpec names one user and its group role.
type MemberSpec struct {
	UserID string `json:"user_id"`
	Role   string `json:"role,omitempty"` // "lead" or empty for member
}

// GroupInput is the admin upsert payload.
type GroupInput struct {
	Description string          `json:"description"`
	Strategy    string          `json:"strategy,omitempty"`
	OnCall      json.RawMessage `json:"on_call,omitempty"`
	IsActive    *bool           `json:"is_active,omitempty"`
	Members     []MemberSpec    `json:"members,omitempty"`
}

// UpsertGroup creates or updates a group; members, when present, replace the roster.
func (s *Service) UpsertGroup(ctx context.Context, name string, in GroupInput) (GroupDetail, error) {
	a, err := actorFrom(ctx)
	if err != nil {
		return GroupDetail{}, err
	}
	if err := authz.Require(ctx, authz.RoutingManage); err != nil {
		return GroupDetail{}, err
	}
	name = strings.TrimSpace(name)
	if len(name) < 2 {
		return GroupDetail{}, fmt.Errorf("routing: group name must be at least 2 characters: %w", ErrInvalid)
	}
	switch in.Strategy {
	case "", "manual", "round_robin", "least_loaded", "on_call":
	default:
		return GroupDetail{}, fmt.Errorf("routing: strategy must be manual|round_robin|least_loaded|on_call: %w", ErrInvalid)
	}
	if err := s.validateOnCall(ctx, a.TenantID, in.OnCall); err != nil {
		return GroupDetail{}, err
	}
	// Membership is required before SetGroupMembers inserts. A user row that
	// is not in this tenant is ErrInvalid and is not stored.
	var roles map[string]string
	if in.Members != nil {
		roles, err = s.memberRoles(ctx, a.TenantID, in.Members)
		if err != nil {
			return GroupDetail{}, err
		}
	}
	active := true
	if in.IsActive != nil {
		active = *in.IsActive
	}
	var g repo.Group
	err = db.RunInTenantTx(ctx, s.pool, a.TenantID, func(ctx context.Context, q db.Querier) error {
		rr := repo.NewRouting(q)
		var uerr error
		g, uerr = rr.UpsertGroup(ctx, a.TenantID, name, in.Description, in.Strategy, in.OnCall, active)
		if uerr != nil {
			return uerr
		}
		if in.Members == nil {
			return nil
		}
		if uerr = rr.SetGroupMembers(ctx, a.TenantID, g.ID, roles); uerr != nil {
			return fmt.Errorf("routing: members: %w", uerr)
		}
		return nil
	})
	if err != nil {
		return GroupDetail{}, err
	}
	return s.GetGroupAdmin(ctx, a, g.ID)
}

// GetGroupAdmin is GetGroup without the read-permission re-check (callers already passed manage).
func (s *Service) GetGroupAdmin(ctx context.Context, a tenant.Actor, id string) (GroupDetail, error) {
	g, err := s.repo(ctx).GetGroup(ctx, a.TenantID, id)
	if err != nil {
		return GroupDetail{}, err
	}
	members, err := s.repo(ctx).ListGroupMembers(ctx, a.TenantID, g.ID)
	if err != nil {
		return GroupDetail{}, err
	}
	return GroupDetail{Group: g, Members: members}, nil
}

// ReplaceMembers swaps a group's roster in one call.
func (s *Service) ReplaceMembers(ctx context.Context, groupKey string, members []MemberSpec) (GroupDetail, error) {
	a, err := actorFrom(ctx)
	if err != nil {
		return GroupDetail{}, err
	}
	if err := authz.Require(ctx, authz.RoutingManage); err != nil {
		return GroupDetail{}, err
	}
	g, err := s.repo(ctx).GetGroup(ctx, a.TenantID, groupKey)
	if err != nil {
		return GroupDetail{}, err
	}
	roles, err := s.memberRoles(ctx, a.TenantID, members)
	if err != nil {
		return GroupDetail{}, err
	}
	err = db.RunInTenantTx(ctx, s.pool, a.TenantID, func(ctx context.Context, q db.Querier) error {
		if uerr := repo.NewRouting(q).SetGroupMembers(ctx, a.TenantID, g.ID, roles); uerr != nil {
			return fmt.Errorf("routing: members: %w", uerr)
		}
		return nil
	})
	if err != nil {
		return GroupDetail{}, err
	}
	return s.GetGroupAdmin(ctx, a, g.ID)
}

// validateOnCall rejects a rotation that names anyone outside the tenant.
// An empty blob is the "no rotation" default and is stored as-is.
func (s *Service) validateOnCall(ctx context.Context, tenantID string, raw json.RawMessage) error {
	if len(raw) == 0 {
		return nil
	}
	var probe OnCall
	if err := json.Unmarshal(raw, &probe); err != nil {
		return fmt.Errorf("routing: on_call must be {\"users\":[…],\"rotate\":\"daily|weekly\",\"anchor\":\"YYYY-MM-DD\"}: %w", ErrInvalid)
	}
	if probe.Rotate != "" && probe.Rotate != "daily" && probe.Rotate != "weekly" {
		return fmt.Errorf("routing: on_call.rotate must be daily or weekly: %w", ErrInvalid)
	}
	for _, uid := range probe.Users {
		if err := s.requireMember(ctx, tenantID, uid); err != nil {
			return err
		}
	}
	return nil
}

// memberRoles checks every user is an active member of the tenant, then
// returns the user→role map SetGroupMembers inserts.
func (s *Service) memberRoles(ctx context.Context, tenantID string, members []MemberSpec) (map[string]string, error) {
	roles := map[string]string{}
	for _, m := range members {
		uid := strings.TrimSpace(m.UserID)
		if uid == "" {
			continue
		}
		if err := s.requireMember(ctx, tenantID, uid); err != nil {
			return nil, err
		}
		roles[uid] = m.Role
	}
	return roles, nil
}

// requireMember rejects an id that is not an active member of the tenant.
func (s *Service) requireMember(ctx context.Context, tenantID, userID string) error {
	userID = strings.TrimSpace(userID)
	if userID == "" {
		return fmt.Errorf("routing: user id is required: %w", ErrInvalid)
	}
	ok, err := s.tenantMember(ctx, tenantID, userID)
	if err != nil {
		return fmt.Errorf("routing: user %s: %w", userID, err)
	}
	if !ok {
		return fmt.Errorf("routing: user %s is not an active member of this tenant: %w", userID, ErrInvalid)
	}
	return nil
}

// tenantMember reports whether userID is an active member of the tenant.
// A miss is (false, nil) so assign-time callers can skip a previously stored
// id instead of failing the ticket. Any other store error is returned.
func (s *Service) tenantMember(ctx context.Context, tenantID, userID string) (bool, error) {
	userID = strings.TrimSpace(userID)
	if userID == "" {
		return false, nil
	}
	_, err := repo.NewTickets(db.QuerierFrom(ctx, s.pool)).UserIDInTenant(ctx, tenantID, userID)
	if err == nil {
		return true, nil
	}
	if notTenantMember(err) {
		return false, nil
	}
	return false, err
}

// notTenantMember is the UserIDInTenant miss. That helper replaces
// pgx.ErrNoRows with a fresh error, so the sentence is the signal.
func notTenantMember(err error) bool {
	return err != nil && strings.Contains(err.Error(), "not an active member of this tenant")
}

// strategyNeedsGroup reports whether this assign action reads the group
// (its strategy, roster, or rotation). keep does not.
func strategyNeedsGroup(strategy string) bool {
	switch strategy {
	case "group_strategy", "lead", "round_robin", "least_loaded", "on_call":
		return true
	default:
		return false
	}
}

// Workload returns every group with its members and their open load: the screen a
// manager opens to decide who gets the next big thing.
func (s *Service) Workload(ctx context.Context) ([]GroupDetail, error) {
	a, err := actorFrom(ctx)
	if err != nil {
		return nil, err
	}
	if err := authz.Require(ctx, authz.RoutingRead); err != nil {
		return nil, err
	}
	groups, err := s.repo(ctx).ListGroups(ctx, a.TenantID)
	if err != nil {
		return nil, err
	}
	out := make([]GroupDetail, 0, len(groups))
	for _, g := range groups {
		members, err := s.repo(ctx).ListGroupMembers(ctx, a.TenantID, g.ID)
		if err != nil {
			return nil, err
		}
		out = append(out, GroupDetail{Group: g, Members: members})
	}
	return out, nil
}

// ---------------------------------------------------------------------------
// Queues
// ---------------------------------------------------------------------------

// ListQueues returns the tenant's queues with open counts.
func (s *Service) ListQueues(ctx context.Context) ([]repo.Queue, error) {
	a, err := actorFrom(ctx)
	if err != nil {
		return nil, err
	}
	if err := authz.Require(ctx, authz.RoutingRead); err != nil {
		return nil, err
	}
	return s.repo(ctx).ListQueues(ctx, a.TenantID)
}

// QueueInput is the admin upsert payload for a queue.
type QueueInput struct {
	Description string `json:"description"`
	Group       string `json:"group,omitempty"`
	Sort        int    `json:"sort,omitempty"`
	IsActive    *bool  `json:"is_active,omitempty"`
	Restricted  *bool  `json:"restricted,omitempty"`
}

// UpsertQueue creates or updates a queue by name.
func (s *Service) UpsertQueue(ctx context.Context, name string, in QueueInput) (repo.Queue, error) {
	a, err := actorFrom(ctx)
	if err != nil {
		return repo.Queue{}, err
	}
	if err := authz.Require(ctx, authz.RoutingManage); err != nil {
		return repo.Queue{}, err
	}
	name = strings.TrimSpace(name)
	if len(name) < 2 {
		return repo.Queue{}, fmt.Errorf("routing: queue name must be at least 2 characters: %w", ErrInvalid)
	}
	groupID := ""
	if in.Group != "" {
		g, err := s.repo(ctx).GetGroup(ctx, a.TenantID, in.Group)
		if err != nil {
			return repo.Queue{}, fmt.Errorf("routing: owning group: %w", err)
		}
		groupID = g.ID
	}
	active := true
	if in.IsActive != nil {
		active = *in.IsActive
	}
	restricted := false
	if in.Restricted != nil {
		restricted = *in.Restricted
	}
	if in.Sort == 0 {
		in.Sort = 100
	}
	var out repo.Queue
	err = db.RunInTenantTx(ctx, s.pool, a.TenantID, func(ctx context.Context, q db.Querier) error {
		var uerr error
		out, uerr = repo.NewRouting(q).UpsertQueue(ctx, a.TenantID, name, in.Description, groupID, in.Sort, active, restricted)
		return uerr
	})
	return out, err
}

// DeleteQueue removes a queue.
func (s *Service) DeleteQueue(ctx context.Context, id string) error {
	a, err := actorFrom(ctx)
	if err != nil {
		return err
	}
	if err := authz.Require(ctx, authz.RoutingManage); err != nil {
		return err
	}
	return db.RunInTenantTx(ctx, s.pool, a.TenantID, func(ctx context.Context, q db.Querier) error {
		return repo.NewRouting(q).DeleteQueue(ctx, a.TenantID, id)
	})
}

// ---------------------------------------------------------------------------
// Rules
// ---------------------------------------------------------------------------

// ListRules returns the rulebook in evaluation order.
func (s *Service) ListRules(ctx context.Context) ([]repo.RoutingRule, error) {
	a, err := actorFrom(ctx)
	if err != nil {
		return nil, err
	}
	if err := authz.Require(ctx, authz.RoutingRead); err != nil {
		return nil, err
	}
	return s.repo(ctx).ListRoutingRules(ctx, a.TenantID)
}

// RuleInput is the admin upsert payload for a rule.
type RuleInput struct {
	Description string          `json:"description"`
	Sort        int             `json:"sort,omitempty"`
	IsActive    *bool           `json:"is_active,omitempty"`
	StopOnMatch *bool           `json:"stop_on_match,omitempty"`
	Conditions  json.RawMessage `json:"conditions,omitempty"`
	Actions     Actions         `json:"actions"`
}

// UpsertRule creates or replaces a rule, validating conditions and actions first —
// a rule that can never match is a bug the admin should hear about immediately.
func (s *Service) UpsertRule(ctx context.Context, name string, in RuleInput) (repo.RoutingRule, error) {
	a, err := actorFrom(ctx)
	if err != nil {
		return repo.RoutingRule{}, err
	}
	if err := authz.Require(ctx, authz.RoutingManage); err != nil {
		return repo.RoutingRule{}, err
	}
	name = strings.TrimSpace(name)
	if len(name) < 2 {
		return repo.RoutingRule{}, fmt.Errorf("routing: rule name must be at least 2 characters: %w", ErrInvalid)
	}
	conds, err := tickets.ParseConditions(in.Conditions)
	if err != nil {
		return repo.RoutingRule{}, fmt.Errorf("routing: %w: %w", ErrInvalid, err)
	}
	if err := tickets.ValidateConditions(conds); err != nil {
		return repo.RoutingRule{}, fmt.Errorf("routing: %w: %w", ErrInvalid, err)
	}
	if err := ValidateActions(in.Actions); err != nil {
		return repo.RoutingRule{}, fmt.Errorf("%w: %s", ErrInvalid, err)
	}
	active := true
	if in.IsActive != nil {
		active = *in.IsActive
	}
	stop := true
	if in.StopOnMatch != nil {
		stop = *in.StopOnMatch
	}
	if in.Sort == 0 {
		in.Sort = 100
	}
	var out repo.RoutingRule
	err = db.RunInTenantTx(ctx, s.pool, a.TenantID, func(ctx context.Context, q db.Querier) error {
		var uerr error
		out, uerr = repo.NewRouting(q).UpsertRoutingRule(ctx, a.TenantID, repo.RoutingRule{
			Name: name, Description: in.Description, Sort: in.Sort, IsActive: active,
			StopOnMatch: stop,
			Conditions:  tickets.MarshalConditions(conds),
			Actions:     MarshalActions(in.Actions),
		})
		return uerr
	})
	return out, err
}

// DeleteRule removes one rule.
func (s *Service) DeleteRule(ctx context.Context, id string) error {
	a, err := actorFrom(ctx)
	if err != nil {
		return err
	}
	if err := authz.Require(ctx, authz.RoutingManage); err != nil {
		return err
	}
	return db.RunInTenantTx(ctx, s.pool, a.TenantID, func(ctx context.Context, q db.Querier) error {
		return repo.NewRouting(q).DeleteRoutingRule(ctx, a.TenantID, id)
	})
}

// ErrInvalid marks input failures handlers should answer with 400.
var ErrInvalid = errors.New("routing: invalid input")

// ---------------------------------------------------------------------------
// The engine, wired into ticket create
// ---------------------------------------------------------------------------

// ApplyOnCreate runs the rulebook over a freshly created ticket and stamps whatever
// matched: queue, group, assignee, priority, category, custom fields. Rules evaluate
// in sort order; a rule with stop_on_match ends the pass. Runs inside the create
// transaction via the querier on ctx, so a ticket is never visible half-routed.
func (s *Service) ApplyOnCreate(ctx context.Context, tkt repo.Ticket) (repo.Ticket, error) {
	a, err := actorFrom(ctx)
	if err != nil {
		a = tenant.Actor{Email: "routing@system"} // system pass (re-route jobs)
	}
	r := s.repo(ctx)
	rules, err := r.ListRoutingRules(ctx, a.TenantID)
	if err != nil {
		return tkt, err
	}
	if len(rules) == 0 {
		return tkt, nil
	}

	snap := SnapshotAt(tkt, s.clk())
	args := repo.RouteTicketArgs{TenantID: a.TenantID, TicketID: tkt.ID, Via: viaName(a), ActorName: "routing engine"}
	// Conditions may reference queue/group set by earlier rules; mutate the snapshot
	// as actions land so later rules see the same state a human would.
	apply := func(key, val string) { snap.Ticket[key] = val }
	var sides []createSide

	for _, rule := range rules {
		if !rule.IsActive {
			continue
		}
		ruleID := rule.ID
		conds := tickets.UnmarshalConditions(rule.Conditions)
		if why, ok := tickets.CheckConditions(conds, snap); !ok {
			s.log.Debug("routing rule not matched", "rule", rule.Name, "ticket", tkt.Number, "why", why)
			_ = r.InsertRuleExecution(ctx, a.TenantID, repo.RuleExecution{
				TicketID: tkt.ID, Phase: "routing", RuleID: &ruleID, RuleName: rule.Name,
				Matched: false, Reason: why, Applied: json.RawMessage(`{}`),
			})
			continue
		}
		act := ParseActions(rule.Actions)
		appliedChanges := map[string]any{}

		if act.Queue != "" && args.QueueID == nil {
			if q, err := r.ResolveQueue(ctx, a.TenantID, act.Queue); err == nil && q.IsActive {
				id := q.ID
				args.QueueID = &id
				apply("queue_id", q.ID)
				appliedChanges["queue"] = q.Name
			}
		}
		var group *repo.Group
		// The first group wins. A later rule may assign inside it, but must
		// not move the ticket to a different group.
		if act.Group != "" && args.GroupID == nil {
			if g, err := r.GetGroup(ctx, a.TenantID, act.Group); err == nil && g.IsActive {
				group = &g
				gid := g.ID
				args.GroupID = &gid
				apply("group_id", g.ID)
				appliedChanges["group"] = g.Name
			}
		}

		rawAssign := strings.ToLower(strings.TrimSpace(act.Assign))
		// group is per iteration. When an earlier rule already chose the
		// group, reload that id so an explicit assign action can use it.
		if group == nil && args.GroupID != nil && strategyNeedsGroup(rawAssign) {
			if g, err := r.GetGroup(ctx, a.TenantID, *args.GroupID); err == nil && g.IsActive {
				group = &g
			}
		}
		if group == nil && tkt.GroupID != "" && strategyNeedsGroup(rawAssign) {
			if g, err := r.GetGroup(ctx, a.TenantID, tkt.GroupID); err == nil && g.IsActive {
				group = &g
			}
		}
		groupStrategy := ""
		if group != nil {
			groupStrategy = group.Strategy
		}
		strategy, runAssign := AssignStrategy(act.Assign, groupStrategy)
		// An existing assignee is left alone, and a rule with no assign action
		// does not adopt the group's strategy.
		if runAssign && args.AssigneeID == nil && !AssigneeSet(tkt.AssigneeID) {
			userID := ""
			var err error
			switch strategy {
			case "lead":
				if group != nil {
					userID, err = r.GroupLead(ctx, a.TenantID, group.ID)
				}
			case "round_robin":
				if group != nil {
					userID, err = r.TakeRoundRobin(ctx, a.TenantID, group.ID)
				}
			case "least_loaded":
				if group != nil {
					userID, err = r.LeastLoadedMember(ctx, a.TenantID, group.ID)
				}
			case "on_call":
				if group != nil {
					// A scheduled shift (override first) beats the v1 rotation.
					// A covering user who is not in this tenant is skipped, the
					// same as no shift, so the rotation can still answer.
					shiftID, _ := repo.NewOncall(db.QuerierFrom(ctx, s.pool)).
						AssignedOncallUser(ctx, a.TenantID, group.ID, s.clk())
					if shiftID != "" {
						ok, merr := s.tenantMember(ctx, a.TenantID, shiftID)
						if merr != nil {
							err = merr
						} else if ok {
							userID = shiftID
						}
					}
					if userID == "" && err == nil {
						raw, e := r.GroupOnCall(ctx, a.TenantID, group.ID)
						if e != nil {
							err = e
						} else {
							userID = CurrentOnCall(raw, s.clk())
						}
					}
				}
			}
			if err != nil {
				return tkt, fmt.Errorf("routing: rule %q: %w", rule.Name, err)
			}
			userID = strings.TrimSpace(userID)
			if userID != "" {
				// A previously stored id that is not a tenant member is skipped.
				// Assigning it would either stamp another tenant's user or 500
				// on a uuid cast inside RouteTicket.
				ok, merr := s.tenantMember(ctx, a.TenantID, userID)
				if merr != nil {
					return tkt, fmt.Errorf("routing: rule %q: %w", rule.Name, merr)
				}
				if ok {
					args.AssigneeID = &userID
					apply("assignee_id", userID)
					appliedChanges["assignee_id"] = userID
				}
			}
		}

		if act.Priority != "" && args.Priority == "" && !strings.EqualFold(act.Priority, tkt.Priority) {
			args.Priority = strings.ToLower(act.Priority)
			apply("priority", args.Priority)
			appliedChanges["priority"] = args.Priority
		}
		if act.Category != "" && args.Category == "" {
			args.Category = act.Category
			apply("category", act.Category)
			appliedChanges["category"] = act.Category
		}
		if len(act.Fields) > 0 && args.Custom == nil {
			args.Custom = act.Fields
			if snap.Custom == nil {
				snap.Custom = map[string]any{}
			}
			for k, v := range act.Fields {
				snap.Custom[k] = v
			}
			appliedChanges["fields"] = act.Fields
		}

		if act.Status != "" || len(act.AddTags) > 0 || strings.TrimSpace(act.Comment) != "" {
			sides = append(sides, createSide{
				Status:  act.Status,
				Comment: strings.TrimSpace(act.Comment),
				Tags:    act.AddTags,
			})
		}

		appliedJSON, _ := json.Marshal(appliedChanges)
		_ = r.InsertRuleExecution(ctx, a.TenantID, repo.RuleExecution{
			TicketID: tkt.ID, Phase: "routing", RuleID: &ruleID, RuleName: rule.Name,
			Matched: true, Reason: "matched", Applied: appliedJSON,
		})

		if rule.StopOnMatch {
			break
		}
	}

	changed, err := r.RouteTicket(ctx, args)
	if err != nil {
		return tkt, err
	}
	if changed {
		reloaded, err := repo.NewTickets(db.QuerierFrom(ctx, s.pool)).GetTicket(ctx, a.TenantID, tkt.ID, "")
		if err != nil {
			return tkt, err
		}
		tkt = reloaded
	}
	return s.applyCreateSides(ctx, a, tkt, sides)
}

type createSide struct {
	Status  string
	Comment string
	Tags    []string
}

// applyCreateSides runs status, tag, and comment actions that RouteTicket does
// not own. Status goes through the ticket workflow so resolved_at, activity,
// and SLA stay consistent. A status or tag action with no transitioner is an
// error rather than a silent no-op.
func (s *Service) applyCreateSides(ctx context.Context, a tenant.Actor, tkt repo.Ticket, sides []createSide) (repo.Ticket, error) {
	if len(sides) == 0 {
		return tkt, nil
	}
	tRepo := repo.NewTickets(db.QuerierFrom(ctx, s.pool))
	for _, side := range sides {
		if len(side.Tags) > 0 {
			merged := mergeTags(tkt.Tags, side.Tags)
			updated, err := tRepo.UpdateTicket(ctx, a.TenantID, tkt.ID, map[string]any{"tags": merged})
			if err != nil {
				return tkt, err
			}
			tkt = updated
		}
		comment := strings.TrimSpace(side.Comment)
		status := strings.TrimSpace(side.Status)
		if status != "" && !strings.EqualFold(status, tkt.Status) {
			if s.transitions == nil {
				return tkt, fmt.Errorf("routing: status action requires the ticket workflow")
			}
			moved, _, err := s.transitions.SystemTransition(ctx, tkt.ID, tickets.TransitionInput{
				To: status, Comment: comment, Visibility: "public",
			})
			if err != nil {
				return tkt, err
			}
			tkt = moved
			continue
		}
		if comment != "" {
			if _, err := tRepo.AddComment(ctx, a.TenantID, tkt.ID, a.UserID, comment, "public", "comment", a.Email); err != nil {
				return tkt, err
			}
		}
	}
	return tkt, nil
}

func viaName(a tenant.Actor) string {
	if a.Via == "" {
		return "system"
	}
	return a.Via
}
