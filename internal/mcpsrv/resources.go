package mcpsrv

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// Resources and prompts are the second half of "AI-first": tools let an agent
// act, resources let it read stable context in one fetch, and prompts give it
// a worked procedure for the moments humans have rituals for (triage, post
// incident, CAB). Everything here rides the same Identity, services, and
// authz checks as the tools — a resource cannot leak what a tool call could
// not read.

func registerResources(d Deps, s *mcp.Server) {
	jsonRes := func(uri, name, desc string, h mcp.ResourceHandler) {
		s.AddResource(&mcp.Resource{
			URI: uri, Name: name, Description: desc, MIMEType: "application/json",
		}, h)
	}

	if d.Routing != nil {
		jsonRes("qt://queues", "queues",
			"All queues with open counts — where work lands and what is backed up.",
			func(ctx context.Context, req *mcp.ReadResourceRequest) (*mcp.ReadResourceResult, error) {
				c, err := d.identityBearer(ctx, bearerFromRequest(req))
				if err != nil {
					return nil, err
				}
				queues, err := d.Routing.ListQueues(c.Context(ctx))
				if err != nil {
					return nil, err
				}
				return jsonResource("qt://queues", queues), nil
			})
	}

	if d.Tickets != nil {
		jsonRes("qt://schema/tickets", "ticket schema",
			"Ticket types, workflow states and transitions, and the custom-field contract.",
			func(ctx context.Context, req *mcp.ReadResourceRequest) (*mcp.ReadResourceResult, error) {
				c, err := d.identityBearer(ctx, bearerFromRequest(req))
				if err != nil {
					return nil, err
				}
				schema, err := d.Tickets.Schema(c.Context(ctx))
				if err != nil {
					return nil, err
				}
				return jsonResource("qt://schema/tickets", schema), nil
			})

		s.AddResourceTemplate(
			&mcp.ResourceTemplate{
				URITemplate: "qt://tickets/{ref}", Name: "ticket detail",
				Description: "Full ticket: fields, timeline, comments, links. ref = INC-123 or id.",
				MIMEType:    "application/json",
			},
			func(ctx context.Context, req *mcp.ReadResourceRequest) (*mcp.ReadResourceResult, error) {
				c, err := d.identityBearer(ctx, bearerFromRequest(req))
				if err != nil {
					return nil, err
				}
				ref := strings.TrimPrefix(req.Params.URI, "qt://tickets/")
				cctx := c.Context(ctx)
				tkt, err := d.Tickets.Get(cctx, ref)
				if err != nil {
					return nil, err
				}
				out := map[string]any{"ticket": tkt}
				if comments, err := d.Tickets.Comments(cctx, tkt.ID); err == nil {
					out["comments"] = comments
				}
				if links, err := d.Tickets.Links(cctx, tkt.ID); err == nil {
					out["links"] = links
				}
				if allowed, err := d.Tickets.Transitions(cctx, tkt.ID); err == nil {
					out["transitions"] = allowed
				}
				return jsonResource(req.Params.URI, out), nil
			})
	}

	if d.CMDB != nil {
		s.AddResourceTemplate(
			&mcp.ResourceTemplate{
				URITemplate: "qt://cmdb/ci/{ref}", Name: "configuration item",
				Description: "One CI with its attributes. ref = name, sys_id, or id.",
				MIMEType:    "application/json",
			},
			func(ctx context.Context, req *mcp.ReadResourceRequest) (*mcp.ReadResourceResult, error) {
				c, err := d.identityBearer(ctx, bearerFromRequest(req))
				if err != nil {
					return nil, err
				}
				ref := strings.TrimPrefix(req.Params.URI, "qt://cmdb/ci/")
				ci, err := d.CMDB.Get(c.Context(ctx), ref)
				if err != nil {
					return nil, err
				}
				return jsonResource(req.Params.URI, ci), nil
			})
	}

	registerPrompts(d, s)
}

func jsonResource(uri string, v any) *mcp.ReadResourceResult {
	data, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		data = []byte(fmt.Sprintf(`{"error":%q}`, err.Error()))
	}
	return &mcp.ReadResourceResult{Contents: []*mcp.ResourceContents{
		{URI: uri, MIMEType: "application/json", Text: string(data)},
	}}
}

// registerPrompts ships the three rituals: fresh-ticket triage, post-incident
// review, and CAB change review. The prompt embeds live ticket/change context
// when the caller's grants allow reading it, so an agent receives a briefing,
// not a Mad Libs template.
func registerPrompts(d Deps, s *mcp.Server) {
	if d.Tickets != nil {
		s.AddPrompt(&mcp.Prompt{
			Name:        "triage_checklist",
			Description: "Walk a new ticket through triage: classify, assess impact, find duplicates, set priority — with the ticket embedded.",
			Arguments:   []*mcp.PromptArgument{{Name: "ticket", Description: "ticket id or number", Required: true}},
		}, func(ctx context.Context, req *mcp.GetPromptRequest) (*mcp.GetPromptResult, error) {
			c, err := d.identityBearer(ctx, bearerFromRequest(req))
			if err != nil {
				return nil, err
			}
			brief := ticketBrief(ctx, d, c, req.Params.Arguments["ticket"])
			return promptResult(
				"You are the triage desk of an ITSM team. Work the checklist below against the ticket briefing; "+
					"recommend values, do not apply them. Checklist:\n"+
					"1. Classify: correct type, category, and subcategory for what the user actually described.\n"+
					"2. Assess impact (how many users/systems) and urgency (business clock), then set priority from the matrix, not gut feel.\n"+
					"3. Search for duplicates and related open tickets; link rather than multiply.\n"+
					"4. Check affected CIs — an outage on a critical service outranks a single-user annoyance.\n"+
					"5. Verify SLA is running and the window is realistic; escalate if the first-response timer is at risk.\n"+
					"6. Route: right queue and assignee; add anything the assignee must know as a work note.\n\n"+
					"Ticket briefing:\n"+brief,
				"Triage this ticket and reply with your recommended classification, priority, duplicate findings, and routing.",
			), nil
		})

		s.AddPrompt(&mcp.Prompt{
			Name:        "post_incident_review",
			Description: "Draft a blameless post-incident review from a resolved ticket's timeline and comments.",
			Arguments:   []*mcp.PromptArgument{{Name: "ticket", Description: "ticket id or number", Required: true}},
		}, func(ctx context.Context, req *mcp.GetPromptRequest) (*mcp.GetPromptResult, error) {
			c, err := d.identityBearer(ctx, bearerFromRequest(req))
			if err != nil {
				return nil, err
			}
			brief := ticketBrief(ctx, d, c, req.Params.Arguments["ticket"])
			return promptResult(
				"You write blameless post-incident reviews. Using the ticket briefing (fields, timeline, comments), draft a review with these sections:\n"+
					"Summary (one paragraph, user-facing), Impact (who/what suffered and for how long, from the timeline), "+
					"Timeline of events (timestamps from the record, not guessed), Root cause and Trigger (distinguish them; say what is unknown), "+
					"What went well, What went badly, Action items (owner + due date proposals, preventive not heroic).\n"+
					"Where the record is silent, mark it UNKNOWN and list the gap as an action item.\n\n"+
					"Ticket briefing:\n"+brief,
				"Draft the post-incident review for this ticket.",
			), nil
		})
	}

	if d.Change != nil {
		s.AddPrompt(&mcp.Prompt{
			Name:        "change_review",
			Description: "CAB-ready review of a change request: risk, plans, conflicts, blast radius — with the change embedded.",
			Arguments:   []*mcp.PromptArgument{{Name: "change", Description: "change id or number", Required: true}},
		}, func(ctx context.Context, req *mcp.GetPromptRequest) (*mcp.GetPromptResult, error) {
			c, err := d.identityBearer(ctx, bearerFromRequest(req))
			if err != nil {
				return nil, err
			}
			brief := "Change briefing unavailable (missing or not readable with this token)."
			if ref := req.Params.Arguments["change"]; ref != "" {
				if chg, err := d.Change.Get(c.Context(ctx), ref); err == nil {
					if data, err := json.MarshalIndent(chg, "", "  "); err == nil {
						brief = string(data)
					}
				}
			}
			return promptResult(
				"You are preparing a change-advisory-board review. Assess the change briefing against:\n"+
					"1. Risk vs. the stated risk level — is the plan actually consistent with low/medium/high?\n"+
					"2. Implementation and backout plans: concrete, tested, reversible? Name the weakest step.\n"+
					"3. Schedule: window vs. business criticality of the affected CIs; flag holiday/on-call hazards.\n"+
					"4. Conflicts: other changes or maintenance windows touching the same CIs.\n"+
					"5. Affected parties: who must be notified, and has it been done?\n"+
					"End with a one-line recommendation: APPROVE, APPROVE WITH CONDITIONS (list them), or REJECT (why).\n\n"+
					"Change briefing:\n"+brief,
				"Write the CAB review for this change.",
			), nil
		})
	}
}

// ticketBrief renders the same JSON an agent would see via ticket_get, for
// embedding into a prompt. Read failures degrade gracefully — the procedure
// still stands; only the embedded context is missing.
func ticketBrief(ctx context.Context, d Deps, c Identity, ref string) string {
	if ref == "" {
		return "No ticket reference supplied."
	}
	cctx := c.Context(ctx)
	tkt, err := d.Tickets.Get(cctx, ref)
	if err != nil {
		return fmt.Sprintf("Ticket %s unavailable (%v).", ref, err)
	}
	brief := map[string]any{"ticket": tkt}
	if comments, err := d.Tickets.Comments(cctx, tkt.ID); err == nil {
		brief["comments"] = comments
	}
	data, err := json.MarshalIndent(brief, "", "  ")
	if err != nil {
		return fmt.Sprintf("Ticket %s: %s — details unavailable.", ref, tkt.Title)
	}
	return string(data)
}

func promptResult(system, user string) *mcp.GetPromptResult {
	return &mcp.GetPromptResult{Messages: []*mcp.PromptMessage{
		{Role: mcp.Role("user"), Content: &mcp.TextContent{Text: system}},
		{Role: mcp.Role("assistant"), Content: &mcp.TextContent{Text: "Understood — I will work that procedure against the briefing."}},
		{Role: mcp.Role("user"), Content: &mcp.TextContent{Text: user}},
	}}
}
