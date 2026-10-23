package routing

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"github.com/shaneburrell/quikticket/internal/authz"
	"github.com/shaneburrell/quikticket/internal/db"
	"github.com/shaneburrell/quikticket/internal/repo"
	"github.com/shaneburrell/quikticket/internal/tenant"
	"github.com/shaneburrell/quikticket/internal/tickets"
)

// AutomationTriggers lists the valid triggers for post-create automation rules.
var AutomationTriggers = []string{
	"ticket_updated",
	"comment_added",
	"status_changed",
	"schedule_hourly",
}

// AutomationInput is the admin upsert payload for an automation rule.
type AutomationInput struct {
	Name        string          `json:"name"`
	Description string          `json:"description"`
	Trigger     string          `json:"trigger"`
	Sort        int             `json:"sort,omitempty"`
	IsActive    *bool           `json:"is_active,omitempty"`
	StopOnMatch *bool           `json:"stop_on_match,omitempty"`
	Conditions  json.RawMessage `json:"conditions,omitempty"`
	Actions     Actions         `json:"actions"`
}

// ListAutomations returns the tenant's automation rules ordered by sort then name.
func (s *Service) ListAutomations(ctx context.Context, trigger string) ([]repo.AutomationRule, error) {
	a, err := actorFrom(ctx)
	if err != nil {
		return nil, err
	}
	if err := authz.Require(ctx, authz.RoutingRead); err != nil {
		return nil, err
	}
	return s.repo(ctx).ListAutomationRules(ctx, a.TenantID, strings.TrimSpace(trigger))
}

// UpsertAutomation creates or updates an automation rule, validating trigger,
// conditions, and actions up front.
func (s *Service) UpsertAutomation(ctx context.Context, in AutomationInput) (repo.AutomationRule, error) {
	a, err := actorFrom(ctx)
	if err != nil {
		return repo.AutomationRule{}, err
	}
	if err := authz.Require(ctx, authz.RoutingManage); err != nil {
		return repo.AutomationRule{}, err
	}
	name := strings.TrimSpace(in.Name)
	if len(name) < 2 {
		return repo.AutomationRule{}, fmt.Errorf("routing: automation name must be at least 2 characters: %w", ErrInvalid)
	}
	trigger := strings.ToLower(strings.TrimSpace(in.Trigger))
	if trigger == "" {
		trigger = "ticket_updated"
	}
	validTrigger := false
	for _, t := range AutomationTriggers {
		if t == trigger {
			validTrigger = true
			break
		}
	}
	if !validTrigger {
		return repo.AutomationRule{}, fmt.Errorf("routing: trigger must be one of %s: %w", strings.Join(AutomationTriggers, "|"), ErrInvalid)
	}
	conds, err := tickets.ParseConditions(in.Conditions)
	if err != nil {
		return repo.AutomationRule{}, fmt.Errorf("routing: %w: %w", ErrInvalid, err)
	}
	if err := tickets.ValidateConditions(conds); err != nil {
		return repo.AutomationRule{}, fmt.Errorf("routing: %w: %w", ErrInvalid, err)
	}
	if err := ValidateActions(in.Actions); err != nil {
		return repo.AutomationRule{}, fmt.Errorf("%w: %s", ErrInvalid, err)
	}
	active := true
	if in.IsActive != nil {
		active = *in.IsActive
	}
	stop := true
	if in.StopOnMatch != nil {
		stop = *in.StopOnMatch
	}
	sort := in.Sort
	if sort == 0 {
		sort = 100
	}
	var out repo.AutomationRule
	err = db.RunInTenantTx(ctx, s.pool, a.TenantID, func(ctx context.Context, q db.Querier) error {
		var uerr error
		out, uerr = repo.NewRouting(q).UpsertAutomationRule(ctx, a.TenantID, repo.AutomationRule{
			Name:        name,
			Description: strings.TrimSpace(in.Description),
			Trigger:     trigger,
			Sort:        sort,
			IsActive:    active,
			StopOnMatch: stop,
			Conditions:  tickets.MarshalConditions(conds),
			Actions:     MarshalActions(in.Actions),
		})
		return uerr
	})
	return out, err
}

// DeleteAutomation deletes an automation rule by id or name.
func (s *Service) DeleteAutomation(ctx context.Context, idOrName string) error {
	a, err := actorFrom(ctx)
	if err != nil {
		return err
	}
	if err := authz.Require(ctx, authz.RoutingManage); err != nil {
		return err
	}
	return db.RunInTenantTx(ctx, s.pool, a.TenantID, func(ctx context.Context, q db.Querier) error {
		return repo.NewRouting(q).DeleteAutomationRule(ctx, a.TenantID, strings.TrimSpace(idOrName))
	})
}

// ApplyOnUpdate evaluates post-create automation rules matching trigger
// ("ticket_updated", "comment_added", "status_changed") inside the caller's tx.
// Each rule is claimed in automation_runs against (rule_id, ticket_id, ticket_version)
// so a rule never re-fires on the same ticket version.
func (s *Service) ApplyOnUpdate(ctx context.Context, tkt repo.Ticket, trigger string) (repo.Ticket, error) {
	a, err := actorFrom(ctx)
	if err != nil || a.TenantID == "" {
		return tkt, nil
	}
	return s.runAutomationsForTicket(ctx, a, tkt, trigger)
}

func (s *Service) runAutomationsForTicket(ctx context.Context, a tenant.Actor, tkt repo.Ticket, trigger string) (repo.Ticket, error) {
	r := s.repo(ctx)
	tRepo := repo.NewTickets(db.QuerierFrom(ctx, s.pool))
	rules, err := r.ListAutomationRules(ctx, a.TenantID, trigger)
	if err != nil || len(rules) == 0 {
		return tkt, err
	}

	snap := SnapshotAt(tkt, s.clk())
	apply := func(key, val string) { snap.Ticket[key] = val }

	for _, rule := range rules {
		if !rule.IsActive {
			continue
		}
		ruleID := rule.ID
		conds := tickets.UnmarshalConditions(rule.Conditions)
		if why, ok := tickets.CheckConditions(conds, snap); !ok {
			_ = r.InsertRuleExecution(ctx, a.TenantID, repo.RuleExecution{
				TicketID: tkt.ID, Phase: "automation", RuleID: &ruleID, RuleName: rule.Name,
				Matched: false, Reason: why, Applied: json.RawMessage(`{}`),
			})
			continue
		}

		// Loop guard: claim (rule_id, ticket_id, ticket_version) before applying.
		claimed, err := r.RecordAutomationRun(ctx, a.TenantID, rule.ID, tkt.ID, tkt.Version)
		if err != nil {
			return tkt, err
		}
		if !claimed {
			_ = r.InsertRuleExecution(ctx, a.TenantID, repo.RuleExecution{
				TicketID: tkt.ID, Phase: "automation", RuleID: &ruleID, RuleName: rule.Name,
				Matched: false, Reason: fmt.Sprintf("skipped: already executed on version %d", tkt.Version),
				Applied: json.RawMessage(`{}`),
			})
			continue
		}

		act := ParseActions(rule.Actions)
		appliedChanges := map[string]any{}
		routeArgs := repo.RouteTicketArgs{
			TenantID:  a.TenantID,
			TicketID:  tkt.ID,
			Via:       "automation",
			ActorName: "automation: " + rule.Name,
		}

		if act.Queue != "" {
			if q, err := r.ResolveQueue(ctx, a.TenantID, act.Queue); err == nil && q.IsActive {
				qid := q.ID
				routeArgs.QueueID = &qid
				apply("queue_id", q.ID)
				appliedChanges["queue"] = q.Name
			}
		}
		var group *repo.Group
		if act.Group != "" {
			if g, err := r.GetGroup(ctx, a.TenantID, act.Group); err == nil && g.IsActive {
				group = &g
				gid := g.ID
				routeArgs.GroupID = &gid
				apply("group_id", g.ID)
				appliedChanges["group"] = g.Name
			}
		}
		rawAssign := strings.ToLower(strings.TrimSpace(act.Assign))
		if group == nil && routeArgs.GroupID != nil && strategyNeedsGroup(rawAssign) {
			if g, err := r.GetGroup(ctx, a.TenantID, *routeArgs.GroupID); err == nil && g.IsActive {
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
		if runAssign && !AssigneeSet(tkt.AssigneeID) {
			userID, err := s.pickGroupAssignee(ctx, a.TenantID, r, group, strategy)
			if err != nil {
				return tkt, err
			}
			if userID != "" {
				routeArgs.AssigneeID = &userID
				apply("assignee_id", userID)
				appliedChanges["assignee_id"] = userID
			}
		}
		if act.Priority != "" && !strings.EqualFold(act.Priority, snap.Ticket["priority"]) {
			routeArgs.Priority = strings.ToLower(act.Priority)
			apply("priority", routeArgs.Priority)
			appliedChanges["priority"] = routeArgs.Priority
		}
		if act.Category != "" {
			routeArgs.Category = act.Category
			apply("category", act.Category)
			appliedChanges["category"] = act.Category
		}
		if len(act.Fields) > 0 {
			routeArgs.Custom = act.Fields
			for k, v := range act.Fields {
				apply("custom."+k, fmt.Sprint(v))
			}
			appliedChanges["fields"] = act.Fields
		}

		if _, err := r.RouteTicket(ctx, routeArgs); err != nil {
			return tkt, err
		}

		patch := map[string]any{}
		commentWithStatus := false
		if act.Status != "" && !strings.EqualFold(act.Status, snap.Ticket["status"]) {
			if s.transitions == nil {
				return tkt, fmt.Errorf("routing: status action requires the ticket workflow")
			}
			moved, _, err := s.transitions.SystemTransition(ctx, tkt.ID, tickets.TransitionInput{
				To:         act.Status,
				Comment:    strings.TrimSpace(act.Comment),
				Visibility: "public",
			})
			if err != nil {
				return tkt, err
			}
			tkt = moved
			apply("status", tkt.Status)
			apply("status_category", tkt.StatusCategory)
			appliedChanges["status"] = tkt.Status
			if strings.TrimSpace(act.Comment) != "" {
				commentWithStatus = true
				appliedChanges["comment"] = strings.TrimSpace(act.Comment)
			}
		}
		if len(act.AddTags) > 0 {
			existing := strings.Split(snap.Ticket["tags"], ",")
			before := mergeTags(existing, nil)
			merged := mergeTags(existing, act.AddTags)
			if len(merged) > len(before) {
				patch["tags"] = merged
				apply("tags", strings.Join(merged, ","))
				appliedChanges["add_tags"] = act.AddTags
			}
		}
		if len(patch) > 0 {
			if updated, err := tRepo.UpdateTicket(ctx, a.TenantID, tkt.ID, patch); err == nil {
				tkt = updated
			}
		}
		if body := strings.TrimSpace(act.Comment); body != "" && !commentWithStatus {
			if _, err := tRepo.AddComment(ctx, a.TenantID, tkt.ID, a.UserID, body, "public", "comment", a.Email); err == nil {
				appliedChanges["comment"] = body
			}
		}

		appliedJSON, _ := json.Marshal(appliedChanges)
		_ = r.InsertRuleExecution(ctx, a.TenantID, repo.RuleExecution{
			TicketID: tkt.ID, Phase: "automation", RuleID: &ruleID, RuleName: rule.Name,
			Matched: true, Reason: "matched (" + trigger + ")", Applied: appliedJSON,
		})

		// Reload so tkt reflects any RouteTicket / UpdateTicket changes.
		if refreshed, err := tRepo.GetTicket(ctx, a.TenantID, tkt.ID, ""); err == nil {
			tkt = refreshed
		}

		if rule.StopOnMatch {
			break
		}
	}
	return tkt, nil
}

func (s *Service) pickGroupAssignee(ctx context.Context, tenantID string, r *repo.Routing, group *repo.Group, strategy string) (string, error) {
	if group == nil {
		return "", nil
	}
	var (
		userID string
		err    error
	)
	switch strategy {
	case "lead":
		userID, err = r.GroupLead(ctx, tenantID, group.ID)
	case "round_robin":
		userID, err = r.TakeRoundRobin(ctx, tenantID, group.ID)
	case "least_loaded":
		userID, err = r.LeastLoadedMember(ctx, tenantID, group.ID)
	case "on_call":
		shiftID, _ := repo.NewOncall(db.QuerierFrom(ctx, s.pool)).
			AssignedOncallUser(ctx, tenantID, group.ID, s.clk())
		if shiftID != "" {
			if ok, merr := s.tenantMember(ctx, tenantID, shiftID); merr != nil {
				err = merr
			} else if ok {
				userID = shiftID
			}
		}
		if userID == "" && err == nil {
			if raw, e := r.GroupOnCall(ctx, tenantID, group.ID); e != nil {
				err = e
			} else {
				userID = CurrentOnCall(raw, s.clk())
			}
		}
	}
	if err != nil {
		return "", err
	}
	userID = strings.TrimSpace(userID)
	if userID == "" {
		return "", nil
	}
	ok, err := s.tenantMember(ctx, tenantID, userID)
	if err != nil || !ok {
		return "", err
	}
	return userID, nil
}

func (s *Service) previewGroupAssignee(ctx context.Context, tenantID string, r *repo.Routing, group *repo.Group, strategy string) (string, error) {
	if group == nil {
		return "", nil
	}
	var (
		userID string
		err    error
	)
	switch strategy {
	case "lead":
		userID, err = r.GroupLead(ctx, tenantID, group.ID)
	case "round_robin":
		userID, err = r.PeekRoundRobin(ctx, tenantID, group.ID)
	case "least_loaded":
		userID, err = r.LeastLoadedMember(ctx, tenantID, group.ID)
	case "on_call":
		shiftID, _ := repo.NewOncall(db.QuerierFrom(ctx, s.pool)).
			AssignedOncallUser(ctx, tenantID, group.ID, s.clk())
		if shiftID != "" {
			if ok, memberErr := s.tenantMember(ctx, tenantID, shiftID); memberErr != nil {
				err = memberErr
			} else if ok {
				userID = shiftID
			}
		}
		if userID == "" && err == nil {
			if raw, loadErr := r.GroupOnCall(ctx, tenantID, group.ID); loadErr != nil {
				err = loadErr
			} else {
				userID = CurrentOnCall(raw, s.clk())
			}
		}
	}
	if err != nil {
		return "", err
	}
	userID = strings.TrimSpace(userID)
	if userID == "" {
		return "", nil
	}
	ok, err := s.tenantMember(ctx, tenantID, userID)
	if err != nil || !ok {
		return "", err
	}
	return userID, nil
}

func mergeTags(a, b []string) []string {
	seen := map[string]bool{}
	out := []string{}
	for _, list := range [][]string{a, b} {
		for _, item := range list {
			t := strings.ToLower(strings.TrimSpace(item))
			if t == "" || seen[t] {
				continue
			}
			seen[t] = true
			out = append(out, t)
		}
	}
	return out
}

// RunScheduledAutomations evaluates active schedule_hourly automation rules
// across open/pending/resolved tickets for all tenants.
func (s *Service) RunScheduledAutomations(ctx context.Context) error {
	tenants, err := s.repo(ctx).TenantsWithHourlyAutomations(ctx)
	if err != nil {
		return err
	}
	for _, tid := range tenants {
		after := ""
		sysActor := tenant.Actor{TenantID: tid, Email: "automation@system", Via: "worker"}
		for {
			ids, err := repo.NewTickets(db.QuerierFrom(ctx, s.pool)).NextScheduledTicketIDs(ctx, tid, after, 100)
			if err != nil {
				s.log.Error("scheduled automation page", "tenant", tid, "err", err)
				break
			}
			if len(ids) == 0 {
				break
			}
			for _, id := range ids {
				after = id
				tctx := tenant.WithActor(ctx, sysActor)
				err := db.RunInTenantTx(tctx, s.pool, tid, func(ctx context.Context, q db.Querier) error {
					tkt, err := repo.NewTickets(q).GetTicket(ctx, tid, id, "")
					if err != nil {
						return err
					}
					if tkt.StatusCategory == "closed" || tkt.StatusCategory == "canceled" {
						return nil
					}
					_, err = s.runAutomationsForTicket(ctx, sysActor, tkt, "schedule_hourly")
					return err
				})
				if err != nil {
					s.log.Error("scheduled automation", "tenant", tid, "ticket", id, "err", err)
				}
			}
			if len(ids) < 100 {
				break
			}
		}
	}
	return nil
}

// RunHourlyAutomations executes one hourly automation pass immediately. Worker
// registration throttles bound calls; direct test and administrative calls do not.
func (s *Service) RunHourlyAutomations(ctx context.Context) error {
	return s.RunScheduledAutomations(ctx)
}

// ---------------------------------------------------------------------------
// Dry-Run Simulator & Ticket Explainability
// ---------------------------------------------------------------------------

// RuleStepTrace is one step in a dry-run simulation or explainability report.
type RuleStepTrace struct {
	Phase       string         `json:"phase"`
	RuleID      string         `json:"rule_id,omitempty"`
	RuleName    string         `json:"rule_name"`
	Matched     bool           `json:"matched"`
	Reason      string         `json:"reason"`
	Applied     map[string]any `json:"applied,omitempty"`
	StopOnMatch bool           `json:"stop_on_match,omitempty"`
}

// SimulationResult shows what routing and SLA would do for a hypothetical ticket
// without mutating database state.
type SimulationResult struct {
	Queue      string          `json:"queue,omitempty"`
	Group      string          `json:"group,omitempty"`
	AssigneeID string          `json:"assignee_id,omitempty"`
	Priority   string          `json:"priority"`
	Category   string          `json:"category,omitempty"`
	Steps      []RuleStepTrace `json:"steps"`
}

// SimulateInput describes a hypothetical ticket payload for dry-run testing.
type SimulateInput struct {
	Type        string         `json:"type"`
	Title       string         `json:"title"`
	Description string         `json:"description,omitempty"`
	Impact      string         `json:"impact,omitempty"`
	Urgency     string         `json:"urgency,omitempty"`
	Priority    string         `json:"priority,omitempty"`
	Category    string         `json:"category,omitempty"`
	Subcategory string         `json:"subcategory,omitempty"`
	Source      string         `json:"source,omitempty"`
	Tags        []string       `json:"tags,omitempty"`
	Custom      map[string]any `json:"custom_fields,omitempty"`
}

// SimulateRouting evaluates routing rules against a hypothetical ticket without
// writing to the database or advancing round-robin counters.
func (s *Service) SimulateRouting(ctx context.Context, in SimulateInput) (SimulationResult, error) {
	a, err := actorFrom(ctx)
	if err != nil {
		return SimulationResult{}, err
	}
	if err := authz.Require(ctx, authz.RoutingRead); err != nil {
		return SimulationResult{}, err
	}
	r := s.repo(ctx)
	rules, err := r.ListRoutingRules(ctx, a.TenantID)
	if err != nil {
		return SimulationResult{}, err
	}

	prio := strings.ToLower(strings.TrimSpace(in.Priority))
	if prio == "" {
		impact := strings.ToLower(strings.TrimSpace(in.Impact))
		if impact == "" {
			impact = "medium"
		}
		urgency := strings.ToLower(strings.TrimSpace(in.Urgency))
		if urgency == "" {
			urgency = "medium"
		}
		raw, _ := repo.NewTickets(db.QuerierFrom(ctx, s.pool)).PriorityMatrix(ctx, a.TenantID)
		prio = string(tickets.ParseMatrix(raw).Compute(tickets.Level(impact), tickets.Level(urgency)))
	}
	typeName := strings.ToLower(strings.TrimSpace(in.Type))
	if typeName == "" {
		typeName = "incident"
	}
	source := strings.ToLower(strings.TrimSpace(in.Source))
	if source == "" {
		source = "portal"
	}
	customJSON, _ := json.Marshal(in.Custom)
	fakeTkt := repo.Ticket{
		TypeName:       typeName,
		Status:         "new",
		StatusCategory: "open",
		Title:          in.Title,
		Description:    in.Description,
		Impact:         in.Impact,
		Urgency:        in.Urgency,
		Priority:       prio,
		Category:       in.Category,
		Subcategory:    in.Subcategory,
		Source:         source,
		Tags:           in.Tags,
		CustomFields:   customJSON,
		CreatedAt:      s.clk(),
		UpdatedAt:      s.clk(),
	}

	snap := SnapshotAt(fakeTkt, s.clk())
	res := SimulationResult{
		Priority: prio,
		Category: in.Category,
		Steps:    []RuleStepTrace{},
	}
	apply := func(key, val string) { snap.Ticket[key] = val }
	var queueSet, groupSet, assigneeSet, prioritySet, categorySet, fieldsSet bool

	for _, rule := range rules {
		if !rule.IsActive {
			res.Steps = append(res.Steps, RuleStepTrace{
				Phase:    "routing",
				RuleID:   rule.ID,
				RuleName: rule.Name,
				Matched:  false,
				Reason:   "rule is inactive",
			})
			continue
		}
		conds := tickets.UnmarshalConditions(rule.Conditions)
		if why, ok := tickets.CheckConditions(conds, snap); !ok {
			res.Steps = append(res.Steps, RuleStepTrace{
				Phase:    "routing",
				RuleID:   rule.ID,
				RuleName: rule.Name,
				Matched:  false,
				Reason:   why,
			})
			continue
		}

		act := ParseActions(rule.Actions)
		applied := map[string]any{}
		if act.Queue != "" && !queueSet {
			if q, err := r.ResolveQueue(ctx, a.TenantID, act.Queue); err == nil && q.IsActive {
				res.Queue = q.Name
				queueSet = true
				apply("queue_id", q.ID)
				applied["queue"] = q.Name
			}
		}
		var group *repo.Group
		if act.Group != "" && !groupSet {
			if g, err := r.GetGroup(ctx, a.TenantID, act.Group); err == nil && g.IsActive {
				group = &g
				res.Group = g.Name
				groupSet = true
				apply("group_id", g.ID)
				applied["group"] = g.Name
			}
		}
		rawAssign := strings.ToLower(strings.TrimSpace(act.Assign))
		if group == nil && snap.Ticket["group_id"] != "" && strategyNeedsGroup(rawAssign) {
			if g, err := r.GetGroup(ctx, a.TenantID, snap.Ticket["group_id"]); err == nil && g.IsActive {
				group = &g
			}
		}
		groupStrategy := ""
		if group != nil {
			groupStrategy = group.Strategy
		}
		strategy, runAssign := AssignStrategy(act.Assign, groupStrategy)
		if runAssign && !assigneeSet && group != nil {
			uid, err := s.previewGroupAssignee(ctx, a.TenantID, r, group, strategy)
			if err != nil {
				return SimulationResult{}, err
			}
			if uid != "" {
				res.AssigneeID = uid
				assigneeSet = true
				apply("assignee_id", uid)
				applied["assignee_id"] = uid
			}
		}
		if act.Priority != "" && !prioritySet && !strings.EqualFold(act.Priority, snap.Ticket["priority"]) {
			res.Priority = strings.ToLower(act.Priority)
			prioritySet = true
			apply("priority", res.Priority)
			applied["priority"] = res.Priority
		}
		if act.Category != "" && !categorySet {
			res.Category = act.Category
			categorySet = true
			apply("category", res.Category)
			applied["category"] = res.Category
		}
		if len(act.Fields) > 0 && !fieldsSet {
			if snap.Custom == nil {
				snap.Custom = map[string]any{}
			}
			for key, value := range act.Fields {
				snap.Custom[key] = value
			}
			fieldsSet = true
			applied["fields"] = act.Fields
		}

		res.Steps = append(res.Steps, RuleStepTrace{
			Phase:       "routing",
			RuleID:      rule.ID,
			RuleName:    rule.Name,
			Matched:     true,
			Reason:      "matched",
			Applied:     applied,
			StopOnMatch: rule.StopOnMatch,
		})
		if rule.StopOnMatch {
			break
		}
	}
	return res, nil
}

// TicketExplanation summarizes how routing, automation, and SLA policies evaluated on a ticket.
type TicketExplanation struct {
	TicketID   string               `json:"ticket_id"`
	Number     string               `json:"number"`
	Queue      string               `json:"queue,omitempty"`
	Group      string               `json:"group,omitempty"`
	Assignee   string               `json:"assignee,omitempty"`
	Priority   string               `json:"priority"`
	Executions []repo.RuleExecution `json:"executions"`
}

// ExplainTicket returns the recorded rule executions (matched and skipped) for a ticket.
func (s *Service) ExplainTicket(ctx context.Context, ticketRef string) (TicketExplanation, error) {
	a, err := actorFrom(ctx)
	if err != nil {
		return TicketExplanation{}, err
	}
	if err := authz.Require(ctx, authz.TicketsRead); err != nil {
		return TicketExplanation{}, err
	}
	g, ok := authz.GrantFrom(ctx)
	if !ok {
		g = authz.GrantFor(a, nil)
	}
	ownOnly := ""
	if tickets.OwnOnlyFor(a, g) {
		ownOnly = a.UserID
	}
	restricted := ""
	if !g.Allows(authz.RoutingManage) && a.UserID != "" {
		restricted = a.UserID
	}
	tRepo := repo.NewTickets(db.QuerierFrom(ctx, s.pool))
	tkt, err := tRepo.GetTicketVisible(ctx, a.TenantID, strings.TrimSpace(ticketRef), ownOnly, restricted)
	if errors.Is(err, repo.ErrTicketNotFound) {
		return TicketExplanation{}, tickets.ErrNotFound
	} else if err != nil {
		return TicketExplanation{}, err
	}
	execs, err := s.repo(ctx).ListRuleExecutions(ctx, a.TenantID, tkt.ID)
	if err != nil {
		return TicketExplanation{}, err
	}
	return TicketExplanation{
		TicketID:   tkt.ID,
		Number:     tkt.Number,
		Queue:      tkt.QueueName,
		Group:      tkt.GroupName,
		Assignee:   tkt.AssigneeName,
		Priority:   tkt.Priority,
		Executions: execs,
	}, nil
}
