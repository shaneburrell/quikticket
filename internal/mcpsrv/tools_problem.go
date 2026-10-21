package mcpsrv

import (
	"context"
	"encoding/json"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/shaneburrell/quikticket/internal/problem"
	"github.com/shaneburrell/quikticket/internal/repo"
)

// ProblemService is the problem-management + major-incident half of the
// machine surface — the same service methods REST uses, same permission
// checks inside.
type ProblemService interface {
	Create(ctx context.Context, in problem.CreateInput) (repo.Problem, error)
	Get(ctx context.Context, ref string) (repo.Problem, error)
	Search(ctx context.Context, status, severity, text string, limit int) ([]repo.Problem, int, error)
	Update(ctx context.Context, ref string, in problem.UpdateInput) (repo.Problem, error)
	AddWhy(ctx context.Context, ref string, w repo.Why) (repo.Problem, error)
	SetFishbone(ctx context.Context, ref string, fish map[string][]string) (repo.Problem, error)
	Transition(ctx context.Context, ref string, in problem.TransitionInput) (repo.Problem, error)
	LinkTicket(ctx context.Context, ref, ticket string) (repo.Problem, error)
	UnlinkTicket(ctx context.Context, ref, ticket string) (repo.Problem, error)
	AttachKnownError(ctx context.Context, ref, article string) (repo.Problem, error)
	Declare(ctx context.Context, in problem.DeclareInput) (repo.IncidentDeclaration, error)
	GetIncident(ctx context.Context, ref string) (repo.IncidentDeclaration, error)
	ListIncidents(ctx context.Context, openPIRs bool) ([]repo.IncidentDeclaration, error)
	PostComm(ctx context.Context, ref string, in problem.CommInput) (repo.IncidentDeclaration, error)
	ResolveIncident(ctx context.Context, ref string) (repo.IncidentDeclaration, error)
	CompletePIR(ctx context.Context, ref, notes string) (repo.IncidentDeclaration, error)
	ListAlerts(ctx context.Context, status string) ([]repo.MonitoringAlert, error)
	IngestAlert(ctx context.Context, in problem.AlertIngestInput) (repo.MonitoringAlert, error)
	AcknowledgeAlert(ctx context.Context, idOrFingerprint string) (repo.MonitoringAlert, error)
	PortalStatus(ctx context.Context) (repo.PortalStatus, error)
	MarkIncidentAffected(ctx context.Context, ref string) (int, error)
}

// repo.Problem / repo.IncidentDeclaration decode their jsonb into Go types
// in the repo scan, so they go straight to the MCP boundary (no RawMessage
// output-schema traps).

type problemSearchOut struct {
	Total    int            `json:"total"`
	Problems []repo.Problem `json:"problems"`
}

type incidentListOut struct {
	Total     int                        `json:"total"`
	Incidents []repo.IncidentDeclaration `json:"incidents"`
}

func registerProblemTools(s *mcp.Server, deps Deps) {
	mcp.AddTool(s, &mcp.Tool{
		Name: "problem_create",
		Description: "Open a problem record (needs problem:write). title required; severity " +
			"critical|high|medium|low (default medium); tickets lists ticket numbers/ids to " +
			"link; owner is a user id or email. State starts at 'new'.",
		Annotations: &mcp.ToolAnnotations{Title: "Create problem"},
	}, func(ctx context.Context, req *mcp.CallToolRequest, in problem.CreateInput) (*mcp.CallToolResult, repo.Problem, error) {
		c, err := deps.caller(ctx, req)
		if err != nil {
			return nil, repo.Problem{}, err
		}
		p, err := deps.Problem.Create(c.Context(ctx), in)
		if err != nil {
			return toolErrorOut(errText(err)), repo.Problem{}, nil
		}
		return nil, p, nil
	})

	mcp.AddTool(s, &mcp.Tool{
		Name:        "problem_search",
		Description: "List problems with filters: status (new|assess|investigate|fix|known_error|closed), severity, free-text q (title/cause). Requires problem:read.",
		Annotations: &mcp.ToolAnnotations{Title: "Search problems", ReadOnlyHint: true},
	}, func(ctx context.Context, req *mcp.CallToolRequest, in struct {
		Status   string `json:"status,omitempty"`
		Severity string `json:"severity,omitempty"`
		Q        string `json:"q,omitempty"`
		Limit    int    `json:"limit,omitempty"`
	}) (*mcp.CallToolResult, problemSearchOut, error) {
		c, err := deps.caller(ctx, req)
		if err != nil {
			return nil, problemSearchOut{}, err
		}
		ps, total, err := deps.Problem.Search(c.Context(ctx), in.Status, in.Severity, in.Q, in.Limit)
		if err != nil {
			return toolErrorOut(errText(err)), problemSearchOut{}, nil
		}
		return nil, problemSearchOut{Total: total, Problems: ps}, nil
	})

	mcp.AddTool(s, &mcp.Tool{
		Name:        "problem_get",
		Description: "Read one problem by PROB- number or id: RCA evidence (five_whys, fishbone), linked tickets, known-error article id.",
		Annotations: &mcp.ToolAnnotations{Title: "Get problem", ReadOnlyHint: true},
	}, func(ctx context.Context, req *mcp.CallToolRequest, in struct {
		Ref string `json:"ref"`
	}) (*mcp.CallToolResult, repo.Problem, error) {
		c, err := deps.caller(ctx, req)
		if err != nil {
			return nil, repo.Problem{}, err
		}
		p, err := deps.Problem.Get(c.Context(ctx), in.Ref)
		if err != nil {
			return toolErrorOut(errText(err)), repo.Problem{}, nil
		}
		return nil, p, nil
	})

	mcp.AddTool(s, &mcp.Tool{
		Name:        "problem_update",
		Description: "Patch problem fields (needs problem:write): title, severity, detection_method, cause, change_ref, owner (empty string clears). Closed problems are immutable.",
		Annotations: &mcp.ToolAnnotations{Title: "Update problem"},
	}, func(ctx context.Context, req *mcp.CallToolRequest, in struct {
		Ref       string  `json:"ref"`
		Title     *string `json:"title,omitempty"`
		Severity  *string `json:"severity,omitempty"`
		Detection *string `json:"detection_method,omitempty"`
		Cause     *string `json:"cause,omitempty"`
		ChangeRef *string `json:"change_ref,omitempty"`
		Owner     *string `json:"owner,omitempty"`
	}) (*mcp.CallToolResult, repo.Problem, error) {
		c, err := deps.caller(ctx, req)
		if err != nil {
			return nil, repo.Problem{}, err
		}
		p, err := deps.Problem.Update(c.Context(ctx), in.Ref, problem.UpdateInput{
			Title: in.Title, Severity: in.Severity, Detection: in.Detection,
			Cause: in.Cause, ChangeRef: in.ChangeRef, Owner: in.Owner,
		})
		if err != nil {
			return toolErrorOut(errText(err)), repo.Problem{}, nil
		}
		return nil, p, nil
	})

	mcp.AddTool(s, &mcp.Tool{
		Name: "problem_transition",
		Description: "Move a problem: new→assess→investigate→fix→known_error→closed (back-steps " +
			"allowed). Guards: fix needs cause documented; known_error needs a linked KB article " +
			"(problem_attach_known_error); closing needs the cause written (even 'none found').",
		Annotations: &mcp.ToolAnnotations{Title: "Transition problem"},
	}, func(ctx context.Context, req *mcp.CallToolRequest, in struct {
		Ref string `json:"ref"`
		To  string `json:"to"`
	}) (*mcp.CallToolResult, repo.Problem, error) {
		c, err := deps.caller(ctx, req)
		if err != nil {
			return nil, repo.Problem{}, err
		}
		p, err := deps.Problem.Transition(c.Context(ctx), in.Ref, problem.TransitionInput{To: in.To})
		if err != nil {
			return toolErrorOut(errText(err)), repo.Problem{}, nil
		}
		return nil, p, nil
	})

	mcp.AddTool(s, &mcp.Tool{
		Name:        "problem_add_why",
		Description: "Append one 5-whys step (question + answer) to a problem's RCA trail. The '5' is a guideline, not a cap.",
		Annotations: &mcp.ToolAnnotations{Title: "Add 5-whys step"},
	}, func(ctx context.Context, req *mcp.CallToolRequest, in struct {
		Ref      string `json:"ref"`
		Question string `json:"question"`
		Answer   string `json:"answer"`
	}) (*mcp.CallToolResult, repo.Problem, error) {
		c, err := deps.caller(ctx, req)
		if err != nil {
			return nil, repo.Problem{}, err
		}
		p, err := deps.Problem.AddWhy(c.Context(ctx), in.Ref, repo.Why{Question: in.Question, Answer: in.Answer})
		if err != nil {
			return toolErrorOut(errText(err)), repo.Problem{}, nil
		}
		return nil, p, nil
	})

	mcp.AddTool(s, &mcp.Tool{
		Name:        "problem_set_fishbone",
		Description: "Replace the fishbone diagram: categories maps each category (people, process, technology, environment, data, measurement…) to its list of causes. Every category needs ≥1 cause.",
		Annotations: &mcp.ToolAnnotations{Title: "Set fishbone"},
	}, func(ctx context.Context, req *mcp.CallToolRequest, in struct {
		Ref        string              `json:"ref"`
		Categories map[string][]string `json:"categories"`
	}) (*mcp.CallToolResult, repo.Problem, error) {
		c, err := deps.caller(ctx, req)
		if err != nil {
			return nil, repo.Problem{}, err
		}
		p, err := deps.Problem.SetFishbone(c.Context(ctx), in.Ref, in.Categories)
		if err != nil {
			return toolErrorOut(errText(err)), repo.Problem{}, nil
		}
		return nil, p, nil
	})

	mcp.AddTool(s, &mcp.Tool{
		Name:        "problem_link_ticket",
		Description: "Link a ticket (number or id) as a symptom/instance of this problem.",
		Annotations: &mcp.ToolAnnotations{Title: "Link ticket to problem"},
	}, func(ctx context.Context, req *mcp.CallToolRequest, in struct {
		Ref    string `json:"ref"`
		Ticket string `json:"ticket"`
	}) (*mcp.CallToolResult, repo.Problem, error) {
		c, err := deps.caller(ctx, req)
		if err != nil {
			return nil, repo.Problem{}, err
		}
		p, err := deps.Problem.LinkTicket(c.Context(ctx), in.Ref, in.Ticket)
		if err != nil {
			return toolErrorOut(errText(err)), repo.Problem{}, nil
		}
		return nil, p, nil
	})

	mcp.AddTool(s, &mcp.Tool{
		Name:        "problem_unlink_ticket",
		Description: "Remove a ticket link from a problem.",
		Annotations: &mcp.ToolAnnotations{Title: "Unlink ticket from problem"},
	}, func(ctx context.Context, req *mcp.CallToolRequest, in struct {
		Ref    string `json:"ref"`
		Ticket string `json:"ticket"`
	}) (*mcp.CallToolResult, repo.Problem, error) {
		c, err := deps.caller(ctx, req)
		if err != nil {
			return nil, repo.Problem{}, err
		}
		p, err := deps.Problem.UnlinkTicket(c.Context(ctx), in.Ref, in.Ticket)
		if err != nil {
			return toolErrorOut(errText(err)), repo.Problem{}, nil
		}
		return nil, p, nil
	})

	mcp.AddTool(s, &mcp.Tool{
		Name: "problem_attach_known_error",
		Description: "Link a KB article (KB- number or id) as this problem's known error and promote " +
			"the article's kind to known_error. Required before transitioning to 'known_error'.",
		Annotations: &mcp.ToolAnnotations{Title: "Attach known error"},
	}, func(ctx context.Context, req *mcp.CallToolRequest, in struct {
		Ref     string `json:"ref"`
		Article string `json:"article"`
	}) (*mcp.CallToolResult, repo.Problem, error) {
		c, err := deps.caller(ctx, req)
		if err != nil {
			return nil, repo.Problem{}, err
		}
		p, err := deps.Problem.AttachKnownError(c.Context(ctx), in.Ref, in.Article)
		if err != nil {
			return toolErrorOut(errText(err)), repo.Problem{}, nil
		}
		return nil, p, nil
	})

	mcp.AddTool(s, &mcp.Tool{
		Name: "incident_declare",
		Description: "Declare an incident ticket a major incident (needs incident:declare): severity " +
			"critical|high|medium|low, optional impact_statement and commander (user id/email, " +
			"defaults to the caller). One declaration per ticket; the PIR starts pending.",
		Annotations: &mcp.ToolAnnotations{Title: "Declare major incident"},
	}, func(ctx context.Context, req *mcp.CallToolRequest, in problem.DeclareInput) (*mcp.CallToolResult, repo.IncidentDeclaration, error) {
		c, err := deps.caller(ctx, req)
		if err != nil {
			return nil, repo.IncidentDeclaration{}, err
		}
		d, err := deps.Problem.Declare(c.Context(ctx), in)
		if err != nil {
			return toolErrorOut(errText(err)), repo.IncidentDeclaration{}, nil
		}
		return nil, d, nil
	})

	mcp.AddTool(s, &mcp.Tool{
		Name:        "incident_list",
		Description: "List major-incident declarations (newest first). Set pir_open true to see only declarations whose post-incident review is still pending.",
		Annotations: &mcp.ToolAnnotations{Title: "List major incidents", ReadOnlyHint: true},
	}, func(ctx context.Context, req *mcp.CallToolRequest, in struct {
		PirOpen bool `json:"pir_open,omitempty"`
	}) (*mcp.CallToolResult, incidentListOut, error) {
		c, err := deps.caller(ctx, req)
		if err != nil {
			return nil, incidentListOut{}, err
		}
		ds, err := deps.Problem.ListIncidents(c.Context(ctx), in.PirOpen)
		if err != nil {
			return toolErrorOut(errText(err)), incidentListOut{}, nil
		}
		return nil, incidentListOut{Total: len(ds), Incidents: ds}, nil
	})

	mcp.AddTool(s, &mcp.Tool{
		Name:        "incident_get",
		Description: "Read a major-incident declaration by ticket number/id or declaration id, including the full comms log and PIR state.",
		Annotations: &mcp.ToolAnnotations{Title: "Get major incident", ReadOnlyHint: true},
	}, func(ctx context.Context, req *mcp.CallToolRequest, in struct {
		Ref string `json:"ref"`
	}) (*mcp.CallToolResult, repo.IncidentDeclaration, error) {
		c, err := deps.caller(ctx, req)
		if err != nil {
			return nil, repo.IncidentDeclaration{}, err
		}
		d, err := deps.Problem.GetIncident(c.Context(ctx), in.Ref)
		if err != nil {
			return toolErrorOut(errText(err)), repo.IncidentDeclaration{}, nil
		}
		return nil, d, nil
	})

	mcp.AddTool(s, &mcp.Tool{
		Name:        "incident_post_comm",
		Description: "Post a stakeholder update on a major incident (needs incident:declare). kind: internal|stakeholder|public (default stakeholder). Requester, assignee and commander get notified.",
		Annotations: &mcp.ToolAnnotations{Title: "Post incident comms"},
	}, func(ctx context.Context, req *mcp.CallToolRequest, in struct {
		Ref  string `json:"ref"`
		Kind string `json:"kind,omitempty"`
		Body string `json:"body"`
	}) (*mcp.CallToolResult, repo.IncidentDeclaration, error) {
		c, err := deps.caller(ctx, req)
		if err != nil {
			return nil, repo.IncidentDeclaration{}, err
		}
		d, err := deps.Problem.PostComm(c.Context(ctx), in.Ref, problem.CommInput{Kind: in.Kind, Body: in.Body})
		if err != nil {
			return toolErrorOut(errText(err)), repo.IncidentDeclaration{}, nil
		}
		return nil, d, nil
	})

	mcp.AddTool(s, &mcp.Tool{
		Name:        "incident_resolve",
		Description: "Mark a major incident resolved (service restored). The PIR stays pending until incident_complete_pir records the review.",
		Annotations: &mcp.ToolAnnotations{Title: "Resolve major incident"},
	}, func(ctx context.Context, req *mcp.CallToolRequest, in struct {
		Ref string `json:"ref"`
	}) (*mcp.CallToolResult, repo.IncidentDeclaration, error) {
		c, err := deps.caller(ctx, req)
		if err != nil {
			return nil, repo.IncidentDeclaration{}, err
		}
		d, err := deps.Problem.ResolveIncident(c.Context(ctx), in.Ref)
		if err != nil {
			return toolErrorOut(errText(err)), repo.IncidentDeclaration{}, nil
		}
		return nil, d, nil
	})

	mcp.AddTool(s, &mcp.Tool{
		Name:        "incident_complete_pir",
		Description: "Close out the post-incident review (needs notes). Once complete it cannot be re-opened.",
		Annotations: &mcp.ToolAnnotations{Title: "Complete post-incident review"},
	}, func(ctx context.Context, req *mcp.CallToolRequest, in struct {
		Ref   string `json:"ref"`
		Notes string `json:"notes"`
	}) (*mcp.CallToolResult, repo.IncidentDeclaration, error) {
		c, err := deps.caller(ctx, req)
		if err != nil {
			return nil, repo.IncidentDeclaration{}, err
		}
		d, err := deps.Problem.CompletePIR(c.Context(ctx), in.Ref, in.Notes)
		if err != nil {
			return toolErrorOut(errText(err)), repo.IncidentDeclaration{}, nil
		}
		return nil, d, nil
	})

	mcp.AddTool(s, &mcp.Tool{
		Name: "incident_mark_affected",
		Description: "Subscribe the caller to an active major incident ('I am affected too (+1)') " +
			"and add them as a watcher on the underlying incident ticket without creating a duplicate ticket.",
		Annotations: &mcp.ToolAnnotations{Title: "Mark affected by incident"},
	}, func(ctx context.Context, req *mcp.CallToolRequest, in struct {
		Ref string `json:"ref" jsonschema:"incident declaration id or ticket number"`
	}) (*mcp.CallToolResult, struct {
		AffectedCount int `json:"affected_count"`
	}, error) {
		c, err := deps.caller(ctx, req)
		if err != nil {
			return nil, struct {
				AffectedCount int `json:"affected_count"`
			}{}, err
		}
		cnt, err := deps.Problem.MarkIncidentAffected(c.Context(ctx), in.Ref)
		if err != nil {
			return toolErrorOut(errText(err)), struct {
				AffectedCount int `json:"affected_count"`
			}{}, nil
		}
		return nil, struct {
			AffectedCount int `json:"affected_count"`
		}{AffectedCount: cnt}, nil
	})

	mcp.AddTool(s, &mcp.Tool{
		Name: "service_status_list",
		Description: "Return business service health statuses (operational|degraded|major_outage|maintenance) " +
			"and active major incident banners for portal outage deflection.",
		Annotations: &mcp.ToolAnnotations{Title: "List service status", ReadOnlyHint: true},
	}, func(ctx context.Context, req *mcp.CallToolRequest, in struct{}) (*mcp.CallToolResult, repo.PortalStatus, error) {
		c, err := deps.caller(ctx, req)
		if err != nil {
			return nil, repo.PortalStatus{}, err
		}
		st, err := deps.Problem.PortalStatus(c.Context(ctx))
		if err != nil {
			return toolErrorOut(errText(err)), repo.PortalStatus{}, nil
		}
		return nil, st, nil
	})

	mcp.AddTool(s, &mcp.Tool{
		Name:        "alerts_list",
		Description: "List deduplicated inbound monitoring alerts (optional status filter: firing|acknowledged|resolved). Requires problem:read.",
		Annotations: &mcp.ToolAnnotations{Title: "List monitoring alerts", ReadOnlyHint: true},
	}, func(ctx context.Context, req *mcp.CallToolRequest, in struct {
		Status string `json:"status,omitempty"`
	}) (*mcp.CallToolResult, struct {
		Total  int                    `json:"total"`
		Alerts []repo.MonitoringAlert `json:"alerts"`
	}, error) {
		c, err := deps.caller(ctx, req)
		if err != nil {
			return nil, struct {
				Total  int                    `json:"total"`
				Alerts []repo.MonitoringAlert `json:"alerts"`
			}{}, err
		}
		items, err := deps.Problem.ListAlerts(c.Context(ctx), in.Status)
		if err != nil {
			return toolErrorOut(errText(err)), struct {
				Total  int                    `json:"total"`
				Alerts []repo.MonitoringAlert `json:"alerts"`
			}{}, nil
		}
		return nil, struct {
			Total  int                    `json:"total"`
			Alerts []repo.MonitoringAlert `json:"alerts"`
		}{Total: len(items), Alerts: items}, nil
	})

	mcp.AddTool(s, &mcp.Tool{
		Name: "alert_ingest",
		Description: "Ingest an inbound monitoring alert deduplicated by fingerprint (needs problem:write). " +
			"status=firing opens or increments the alert and links an incident ticket; status=resolved auto-resolves the alert and its incident.",
		Annotations: &mcp.ToolAnnotations{Title: "Ingest monitoring alert"},
	}, func(ctx context.Context, req *mcp.CallToolRequest, in struct {
		Fingerprint string         `json:"fingerprint"`
		Source      string         `json:"source,omitempty"`
		Status      string         `json:"status,omitempty"`
		Severity    string         `json:"severity,omitempty"`
		Title       string         `json:"title,omitempty"`
		Description string         `json:"description,omitempty"`
		CI          string         `json:"ci,omitempty"`
		Payload     map[string]any `json:"payload,omitempty"`
	}) (*mcp.CallToolResult, repo.MonitoringAlert, error) {
		c, err := deps.caller(ctx, req)
		if err != nil {
			return nil, repo.MonitoringAlert{}, err
		}
		var raw json.RawMessage
		if in.Payload != nil {
			raw, _ = json.Marshal(in.Payload)
		}
		out, err := deps.Problem.IngestAlert(c.Context(ctx), problem.AlertIngestInput{
			Fingerprint: in.Fingerprint, Source: in.Source, Status: in.Status,
			Severity: in.Severity, Title: in.Title, Description: in.Description,
			CI: in.CI, Payload: raw,
		})
		if err != nil {
			return toolErrorOut(errText(err)), repo.MonitoringAlert{}, nil
		}
		return nil, out, nil
	})

	mcp.AddTool(s, &mcp.Tool{
		Name:        "alert_acknowledge",
		Description: "Acknowledge a firing monitoring alert by id or fingerprint (needs problem:write).",
		Annotations: &mcp.ToolAnnotations{Title: "Acknowledge monitoring alert"},
	}, func(ctx context.Context, req *mcp.CallToolRequest, in struct {
		ID string `json:"id" jsonschema:"alert id or fingerprint"`
	}) (*mcp.CallToolResult, repo.MonitoringAlert, error) {
		c, err := deps.caller(ctx, req)
		if err != nil {
			return nil, repo.MonitoringAlert{}, err
		}
		out, err := deps.Problem.AcknowledgeAlert(c.Context(ctx), in.ID)
		if err != nil {
			return toolErrorOut(errText(err)), repo.MonitoringAlert{}, nil
		}
		return nil, out, nil
	})
}
