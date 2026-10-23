package mcpsrv

import (
	"context"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/shaneburrell/quikticket/internal/change"
	"github.com/shaneburrell/quikticket/internal/repo"
)

// ChangeService is the change/approval half of the machine surface — same
// service methods, same permission checks as REST.
type ChangeService interface {
	Create(ctx context.Context, in change.CreateInput) (repo.Change, error)
	Get(ctx context.Context, ref string) (repo.Change, error)
	Search(ctx context.Context, f repo.ChangeFilter) ([]repo.Change, int, error)
	Transition(ctx context.Context, ref string, in change.TransitionInput) (repo.Change, error)
	Submit(ctx context.Context, ref string) (repo.Change, error)
	Update(ctx context.Context, ref string, in change.UpdateInput) (repo.Change, error)
	Decide(ctx context.Context, ref string, approve bool, comment string) (repo.ApprovalRequest, string, error)
	Approvals(ctx context.Context, ref string) (repo.ApprovalRequest, error)
	Conflicts(ctx context.Context, ref string) (repo.ChangeConflict, error)
	ListModels(ctx context.Context) ([]repo.ChangeModel, error)
	MyApprovals(ctx context.Context) ([]change.MyApproval, error)
	ListFreezes(ctx context.Context) ([]repo.ChangeFreezeWindow, error)
	UpsertFreeze(ctx context.Context, in change.FreezeInput) (repo.ChangeFreezeWindow, error)
	DeleteFreeze(ctx context.Context, idOrName string) error
}

func registerChangeTools(s *mcp.Server, deps Deps) {
	mcp.AddTool(s, &mcp.Tool{
		Name: "change_create",
		Description: "Open a change record (needs change:create). kind: normal|standard|emergency; " +
			"risk low|moderate|high; impact critical|high|medium|low. ci names the primary " +
			"configuration item, ci_scope adds more. standard needs a change_models_list template. " +
			"State starts at draft; implementation_plan and backout_plan are required before submit.",
		Annotations: &mcp.ToolAnnotations{Title: "Create change"},
	}, func(ctx context.Context, req *mcp.CallToolRequest, in changeCreateIn) (*mcp.CallToolResult, changeView, error) {
		c, err := deps.caller(ctx, req)
		if err != nil {
			return nil, changeView{}, err
		}
		created, err := deps.Change.Create(c.Context(ctx), change.CreateInput{
			ShortDescription: in.ShortDescription, Description: in.Description, Kind: in.Kind,
			Risk: in.Risk, Impact: in.Impact, CI: in.CI, Model: in.Model, Release: in.Release,
			Owner: in.Owner, ScheduledStart: parseRFC3339(in.ScheduledStart), ScheduledEnd: parseRFC3339(in.ScheduledEnd),
			ImplPlan: in.ImplPlan, BackoutPlan: in.BackoutPlan, CIs: in.CIScope,
		})
		if err != nil {
			return toolErrorOut(errText(err)), changeView{}, nil
		}
		return nil, toChangeView(created), nil
	})

	mcp.AddTool(s, &mcp.Tool{
		Name: "change_get",
		Description: "One change by number (CHG-1001) or id: state, risk/impact, window, plans, " +
			"tasks, last conflict report. Requires change:read.",
		Annotations: &mcp.ToolAnnotations{Title: "Get change", ReadOnlyHint: true},
	}, func(ctx context.Context, req *mcp.CallToolRequest, in struct {
		Ref string `json:"ref" jsonschema:"change number or id"`
	}) (*mcp.CallToolResult, changeView, error) {
		c, err := deps.caller(ctx, req)
		if err != nil {
			return nil, changeView{}, err
		}
		ch, err := deps.Change.Get(c.Context(ctx), in.Ref)
		if err != nil {
			return toolErrorOut(errText(err)), changeView{}, nil
		}
		return nil, toChangeView(ch), nil
	})

	mcp.AddTool(s, &mcp.Tool{
		Name:        "change_search",
		Description: "List changes with filters: state (draft|assess|schedule|approve|implement|verify|review|closed|cancelled), kind, risk, ci, free-text q. Requires change:read.",
		Annotations: &mcp.ToolAnnotations{Title: "Search changes", ReadOnlyHint: true},
	}, func(ctx context.Context, req *mcp.CallToolRequest, in struct {
		Q      string `json:"q,omitempty"`
		State  string `json:"state,omitempty"`
		Kind   string `json:"kind,omitempty"`
		Risk   string `json:"risk,omitempty"`
		CI     string `json:"ci,omitempty"`
		Limit  int    `json:"limit,omitempty"`
		Offset int    `json:"offset,omitempty" jsonschema:"rows to skip; pair with limit to page"`
	}) (*mcp.CallToolResult, changeSearchOut, error) {
		c, err := deps.caller(ctx, req)
		if err != nil {
			return nil, changeSearchOut{}, err
		}
		cs, total, err := deps.Change.Search(c.Context(ctx), repo.ChangeFilter{
			Q: in.Q, State: in.State, Kind: in.Kind, Risk: in.Risk, CI: in.CI, Limit: in.Limit, Offset: in.Offset,
		})
		if err != nil {
			return toolErrorOut(errText(err)), changeSearchOut{}, nil
		}
		out := changeSearchOut{Total: total, Changes: []changeView{}}
		for _, ch := range cs {
			out.Changes = append(out.Changes, toChangeView(ch))
		}
		return nil, out, nil
	})

	mcp.AddTool(s, &mcp.Tool{
		Name: "change_transition",
		Description: "Move a change along draft→assess→schedule→approve→implement→verify→review→closed " +
			"(needs change:create; implement needs change:implement and an approved request). " +
			"to=schedule needs scheduled_start/end (UTC RFC3339) and runs the conflict scan; " +
			"to=closed needs notes (post-implementation review). to=cancel cancels (approvals voided).",
		Annotations: &mcp.ToolAnnotations{Title: "Transition change"},
	}, func(ctx context.Context, req *mcp.CallToolRequest, in struct {
		Change         string `json:"change" jsonschema:"change number or id"`
		To             string `json:"to" jsonschema:"target state, or cancel"`
		ScheduledStart string `json:"scheduled_start,omitempty"`
		ScheduledEnd   string `json:"scheduled_end,omitempty"`
		Notes          string `json:"notes,omitempty"`
	}) (*mcp.CallToolResult, changeView, error) {
		c, err := deps.caller(ctx, req)
		if err != nil {
			return nil, changeView{}, err
		}
		to := in.To
		if to == "cancel" {
			to = "cancelled"
		}
		ch, err := deps.Change.Transition(c.Context(ctx), in.Change, change.TransitionInput{
			To: to, ScheduledStart: parseRFC3339(in.ScheduledStart),
			ScheduledEnd: parseRFC3339(in.ScheduledEnd), Notes: in.Notes,
		})
		if err != nil {
			return toolErrorOut(errText(err)), changeView{}, nil
		}
		return nil, toChangeView(ch), nil
	})

	mcp.AddTool(s, &mcp.Tool{
		Name: "change_submit_for_approval",
		Description: "assess → approve with the approval request the risk × impact matrix builds: " +
			"impact critical or risk high = service owner then manager (2 approvals); emergency = " +
			"one manager step due in 2h; pre-approved standard models skip approvals entirely. " +
			"Plans are mandatory. Needs change:create.",
		Annotations: &mcp.ToolAnnotations{Title: "Submit change for approval"},
	}, func(ctx context.Context, req *mcp.CallToolRequest, in struct {
		Change string `json:"change" jsonschema:"change number or id"`
	}) (*mcp.CallToolResult, changeView, error) {
		c, err := deps.caller(ctx, req)
		if err != nil {
			return nil, changeView{}, err
		}
		ch, err := deps.Change.Submit(c.Context(ctx), in.Change)
		if err != nil {
			return toolErrorOut(errText(err)), changeView{}, nil
		}
		return nil, toChangeView(ch), nil
	})

	decide := func(ctx context.Context, req *mcp.CallToolRequest, in decideIn) (*mcp.CallToolResult, approvalOut, error) {
		c, err := deps.caller(ctx, req)
		if err != nil {
			return nil, approvalOut{}, err
		}
		areq, outcome, err := deps.Change.Decide(c.Context(ctx), in.Change, true, in.Comment)
		if err != nil {
			return toolErrorOut(errText(err)), approvalOut{}, nil
		}
		return nil, approvalOut{Request: toApprovalView(areq), Outcome: outcome}, nil
	}
	reject := func(ctx context.Context, req *mcp.CallToolRequest, in decideIn) (*mcp.CallToolResult, approvalOut, error) {
		c, err := deps.caller(ctx, req)
		if err != nil {
			return nil, approvalOut{}, err
		}
		areq, outcome, err := deps.Change.Decide(c.Context(ctx), in.Change, false, in.Comment)
		if err != nil {
			return toolErrorOut(errText(err)), approvalOut{}, nil
		}
		return nil, approvalOut{Request: toApprovalView(areq), Outcome: outcome}, nil
	}

	mcp.AddTool(s, &mcp.Tool{
		Name: "change_approve",
		Description: "Approve the active approval step on a change. Only the active step's candidate " +
			"(named user or member of the approver role) may call this. Rejection on any step " +
			"rejects the whole request (veto model).",
		Annotations: &mcp.ToolAnnotations{Title: "Approve change step"},
	}, decide)

	mcp.AddTool(s, &mcp.Tool{
		Name: "change_reject",
		Description: "Reject the active approval step on a change — vetoes the whole request and " +
			"the change drops back to assess. Only the step's candidate may call this.",
		Annotations: &mcp.ToolAnnotations{Title: "Reject change step"},
	}, reject)

	mcp.AddTool(s, &mcp.Tool{
		Name: "change_schedule",
		Description: "Set/replace the implementation window (UTC RFC3339) and run conflict detection " +
			"against CI maintenance windows and overlapping changes. Allowed from draft/assess/approve/schedule states. Needs change:create.",
		Annotations: &mcp.ToolAnnotations{Title: "Schedule change"},
	}, func(ctx context.Context, req *mcp.CallToolRequest, in struct {
		Change         string `json:"change"`
		ScheduledStart string `json:"scheduled_start"`
		ScheduledEnd   string `json:"scheduled_end"`
	}) (*mcp.CallToolResult, changeView, error) {
		c, err := deps.caller(ctx, req)
		if err != nil {
			return nil, changeView{}, err
		}
		_, err = deps.Change.Update(c.Context(ctx), in.Change, change.UpdateInput{
			ScheduledStart: parseRFC3339(in.ScheduledStart), ScheduledEnd: parseRFC3339(in.ScheduledEnd),
		})
		if err == nil {
			_, err = deps.Change.Conflicts(c.Context(ctx), in.Change)
		}
		if err != nil {
			return toolErrorOut(errText(err)), changeView{}, nil
		}
		ch, err := deps.Change.Get(c.Context(ctx), in.Change)
		if err != nil {
			return toolErrorOut(errText(err)), changeView{}, nil
		}
		return nil, toChangeView(ch), nil
	})

	mcp.AddTool(s, &mcp.Tool{
		Name: "change_conflicts",
		Description: "Fresh conflict scan for a scheduled change: maintenance windows (one hop of CI " +
			"neighbours included: a window on the host shadows a change on the VM) and overlapping " +
			"changes. Requires change:read.",
		Annotations: &mcp.ToolAnnotations{Title: "Change conflicts", ReadOnlyHint: true},
	}, func(ctx context.Context, req *mcp.CallToolRequest, in struct {
		Change string `json:"change"`
	}) (*mcp.CallToolResult, conflictOut, error) {
		c, err := deps.caller(ctx, req)
		if err != nil {
			return nil, conflictOut{}, err
		}
		rep, err := deps.Change.Conflicts(c.Context(ctx), in.Change)
		if err != nil {
			return toolErrorOut(errText(err)), conflictOut{}, nil
		}
		if rep.Windows == nil {
			rep.Windows = []repo.ConflictWindow{}
		}
		if rep.Freezes == nil {
			rep.Freezes = []repo.ChangeFreezeWindow{}
		}
		if rep.Overlapping == nil {
			rep.Overlapping = []struct {
				Number       string     `json:"number"`
				ShortDesc    string     `json:"short_description"`
				State        string     `json:"state"`
				ScheduledEnd *time.Time `json:"scheduled_end,omitempty"`
			}{}
		}
		return nil, conflictOut(rep), nil
	})

	mcp.AddTool(s, &mcp.Tool{
		Name: "change_models_list",
		Description: "Standard-change templates: pre-approved steps, risk cap, max window. " +
			"Requires change:read.",
		Annotations: &mcp.ToolAnnotations{Title: "List change models", ReadOnlyHint: true},
	}, func(ctx context.Context, req *mcp.CallToolRequest, in struct{}) (*mcp.CallToolResult, modelsOut, error) {
		c, err := deps.caller(ctx, req)
		if err != nil {
			return nil, modelsOut{}, err
		}
		ms, err := deps.Change.ListModels(c.Context(ctx))
		if err != nil {
			return toolErrorOut(errText(err)), modelsOut{}, nil
		}
		out := modelsOut{Models: []modelView{}}
		for _, m := range ms {
			out.Models = append(out.Models, modelView{
				Name: m.Name, Description: m.Description, RiskCap: m.RiskCap,
				MaxDurMins: m.MaxDurMins, NeedsApproval: m.NeedsAppr, IsActive: m.IsActive,
				Tasks: decoded(m.Tasks),
			})
		}
		return nil, out, nil
	})

	mcp.AddTool(s, &mcp.Tool{
		Name: "approvals_pending",
		Description: "Open approval steps waiting on the caller (any signed-in user): subject " +
			"includes the change number, due_at shows the escalation deadline.",
		Annotations: &mcp.ToolAnnotations{Title: "My pending approvals", ReadOnlyHint: true},
	}, func(ctx context.Context, req *mcp.CallToolRequest, in struct{}) (*mcp.CallToolResult, approvalsOut, error) {
		c, err := deps.caller(ctx, req)
		if err != nil {
			return nil, approvalsOut{}, err
		}
		items, err := deps.Change.MyApprovals(c.Context(ctx))
		if err != nil {
			return toolErrorOut(errText(err)), approvalsOut{}, nil
		}
		out := approvalsOut{Approvals: items}
		if items == nil {
			out.Approvals = []change.MyApproval{}
		}
		return nil, out, nil
	})

	mcp.AddTool(s, &mcp.Tool{
		Name:        "change_freezes_list",
		Description: "List global or service-scoped change freeze / blackout windows. Requires change:read.",
		Annotations: &mcp.ToolAnnotations{Title: "List change freeze windows", ReadOnlyHint: true},
	}, func(ctx context.Context, req *mcp.CallToolRequest, in struct{}) (*mcp.CallToolResult, struct {
		Freezes []repo.ChangeFreezeWindow `json:"freezes"`
	}, error) {
		c, err := deps.caller(ctx, req)
		if err != nil {
			return nil, struct {
				Freezes []repo.ChangeFreezeWindow `json:"freezes"`
			}{}, err
		}
		fs, err := deps.Change.ListFreezes(c.Context(ctx))
		if err != nil {
			return toolErrorOut(errText(err)), struct {
				Freezes []repo.ChangeFreezeWindow `json:"freezes"`
			}{}, nil
		}
		return nil, struct {
			Freezes []repo.ChangeFreezeWindow `json:"freezes"`
		}{Freezes: fs}, nil
	})

	mcp.AddTool(s, &mcp.Tool{
		Name: "change_freeze_upsert",
		Description: "Create or update a change freeze / blackout window by name (needs change:approve). " +
			"enforcement: block (refuses normal/standard changes during window while allowing emergency) or warn.",
		Annotations: &mcp.ToolAnnotations{Title: "Upsert change freeze window"},
	}, func(ctx context.Context, req *mcp.CallToolRequest, in struct {
		Name         string `json:"name"`
		Reason       string `json:"reason,omitempty"`
		StartsAt     string `json:"starts_at" jsonschema:"RFC3339 UTC"`
		EndsAt       string `json:"ends_at" jsonschema:"RFC3339 UTC"`
		ScopeService string `json:"scope_service,omitempty"`
		Enforcement  string `json:"enforcement,omitempty"`
	}) (*mcp.CallToolResult, repo.ChangeFreezeWindow, error) {
		c, err := deps.caller(ctx, req)
		if err != nil {
			return nil, repo.ChangeFreezeWindow{}, err
		}
		start, end := parseRFC3339(in.StartsAt), parseRFC3339(in.EndsAt)
		var st, et time.Time
		if start != nil {
			st = *start
		}
		if end != nil {
			et = *end
		}
		f, err := deps.Change.UpsertFreeze(c.Context(ctx), change.FreezeInput{
			Name: in.Name, Reason: in.Reason, StartsAt: st, EndsAt: et,
			ScopeService: in.ScopeService, Enforcement: in.Enforcement,
		})
		if err != nil {
			return toolErrorOut(errText(err)), repo.ChangeFreezeWindow{}, nil
		}
		return nil, f, nil
	})

	mcp.AddTool(s, &mcp.Tool{
		Name:        "change_freeze_delete",
		Description: "Delete a change freeze window by id or name (needs change:approve).",
		Annotations: &mcp.ToolAnnotations{Title: "Delete change freeze window"},
	}, func(ctx context.Context, req *mcp.CallToolRequest, in struct {
		ID string `json:"id" jsonschema:"freeze window id or name"`
	}) (*mcp.CallToolResult, struct {
		Deleted bool `json:"deleted"`
	}, error) {
		c, err := deps.caller(ctx, req)
		if err != nil {
			return nil, struct {
				Deleted bool `json:"deleted"`
			}{}, err
		}
		if err := deps.Change.DeleteFreeze(c.Context(ctx), in.ID); err != nil {
			return toolErrorOut(errText(err)), struct {
				Deleted bool `json:"deleted"`
			}{}, nil
		}
		return nil, struct {
			Deleted bool `json:"deleted"`
		}{Deleted: true}, nil
	})
}

// --- views + inputs ---------------------------------------------------------------

type decideIn struct {
	Change  string `json:"change" jsonschema:"change number or id"`
	Comment string `json:"comment,omitempty"`
}

type changeCreateIn struct {
	ShortDescription string   `json:"short_description"`
	Description      string   `json:"description,omitempty"`
	Kind             string   `json:"kind,omitempty" jsonschema:"normal|standard|emergency, default normal"`
	Risk             string   `json:"risk,omitempty" jsonschema:"low|moderate|high"`
	Impact           string   `json:"impact,omitempty" jsonschema:"critical|high|medium|low"`
	CI               string   `json:"ci,omitempty" jsonschema:"primary CI name/id/sys_id"`
	CIScope          []string `json:"ci_scope,omitempty" jsonschema:"additional affected CIs"`
	Model            string   `json:"model,omitempty" jsonschema:"standard template name"`
	Release          string   `json:"release,omitempty"`
	Owner            string   `json:"owner,omitempty" jsonschema:"user id"`
	ScheduledStart   string   `json:"scheduled_start,omitempty" jsonschema:"RFC3339 UTC"`
	ScheduledEnd     string   `json:"scheduled_end,omitempty" jsonschema:"RFC3339 UTC"`
	ImplPlan         string   `json:"implementation_plan,omitempty"`
	BackoutPlan      string   `json:"backout_plan,omitempty"`
}

type changeView struct {
	ID          string `json:"id"`
	Number      string `json:"number"`
	ShortDesc   string `json:"short_description"`
	Kind        string `json:"kind"`
	State       string `json:"state"`
	Risk        string `json:"risk"`
	Impact      string `json:"impact"`
	CIName      string `json:"ci_name,omitempty"`
	ModelName   string `json:"model_name,omitempty"`
	ReleaseName string `json:"release_name,omitempty"`
	OwnerName   string `json:"owner_name,omitempty"`
	SchedStart  string `json:"scheduled_start,omitempty"`
	SchedEnd    string `json:"scheduled_end,omitempty"`
	Tasks       any    `json:"tasks"`
	Conflicts   any    `json:"conflict_report"`
	ImplPlan    string `json:"implementation_plan,omitempty"`
	BackoutPlan string `json:"backout_plan,omitempty"`
	StateDetail string `json:"next_actions"`
}

func toChangeView(c repo.Change) changeView {
	return changeView{ID: c.ID, Number: c.Number, ShortDesc: c.ShortDesc, Kind: c.Kind,
		State: c.State, Risk: c.Risk, Impact: c.Impact, CIName: c.CIName,
		ModelName: c.ModelName, ReleaseName: c.ReleaseName, OwnerName: c.OwnerName,
		SchedStart: fmtTime(c.SchedStart), SchedEnd: fmtTime(c.SchedEnd),
		Tasks: decoded(c.Tasks), Conflicts: decoded(c.Conflicts),
		ImplPlan: c.ImplPlan, BackoutPlan: c.BackoutPlan,
		StateDetail: nextActionsHint(c.State)}
}

func nextActionsHint(state string) string {
	switch state {
	case "draft":
		return "add plans, then change_transition to assess"
	case "assess":
		return "change_submit_for_approval (plans required), optionally schedule first"
	case "schedule":
		return "change_submit_for_approval"
	case "approve":
		return "approvers decide via change_approve/change_reject"
	case "implement":
		return "execute the plan, then transition to verify"
	case "verify":
		return "confirm outcome, then transition to review"
	case "review":
		return "close with review notes"
	default:
		return ""
	}
}

type approvalStepView struct {
	StepNo  int    `json:"step_no"`
	Label   string `json:"label"`
	Kind    string `json:"kind"`
	Ref     string `json:"ref"`
	Quorum  int    `json:"quorum"`
	State   string `json:"state"`
	DueAt   string `json:"due_at,omitempty"`
	Note    string `json:"note,omitempty"`
	Decided string `json:"decided_at,omitempty"`
}

type approvalView struct {
	ID      string             `json:"id"`
	State   string             `json:"state"`
	Subject string             `json:"subject"`
	Steps   []approvalStepView `json:"steps"`
}

func toApprovalView(a repo.ApprovalRequest) approvalView {
	v := approvalView{ID: a.ID, State: a.State, Subject: a.Subject, Steps: []approvalStepView{}}
	for _, st := range a.Steps {
		v.Steps = append(v.Steps, approvalStepView{
			StepNo: st.StepNo, Label: st.Label, Kind: st.ApproverKind, Ref: st.ApproverRef,
			Quorum: st.Quorum, State: st.State, DueAt: fmtTime(st.DueAt), Note: st.Note,
			Decided: fmtTime(st.DecidedAt),
		})
	}
	return v
}

type approvalOut struct {
	Request approvalView `json:"request"`
	Outcome string       `json:"outcome"`
}

type conflictOut struct {
	Windows     []repo.ConflictWindow     `json:"windows"`
	Freezes     []repo.ChangeFreezeWindow `json:"freezes"`
	Overlapping []struct {
		Number       string     `json:"number"`
		ShortDesc    string     `json:"short_description"`
		State        string     `json:"state"`
		ScheduledEnd *time.Time `json:"scheduled_end,omitempty"`
	} `json:"changes"`
}

type changeSearchOut struct {
	Changes []changeView `json:"changes"`
	Total   int          `json:"total"`
}

type modelView struct {
	Name          string `json:"name"`
	Description   string `json:"description,omitempty"`
	RiskCap       string `json:"risk_cap"`
	MaxDurMins    int    `json:"max_duration_mins"`
	NeedsApproval bool   `json:"requires_approval"`
	IsActive      bool   `json:"is_active"`
	Tasks         any    `json:"tasks"`
}

type modelsOut struct {
	Models []modelView `json:"models"`
}

type approvalsOut struct {
	Approvals []change.MyApproval `json:"approvals"`
}

// parseRFC3339 tolerates empty strings (→ nil) so optional schedule fields stay optional.
func parseRFC3339(v string) *time.Time {
	if v == "" {
		return nil
	}
	t, err := time.Parse(time.RFC3339, v)
	if err != nil {
		return nil
	}
	return &t
}
