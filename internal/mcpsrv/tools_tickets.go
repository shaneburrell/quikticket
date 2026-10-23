package mcpsrv

import (
	"context"
	"encoding/json"
	"strings"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/shaneburrell/quikticket/internal/authz"
	"github.com/shaneburrell/quikticket/internal/repo"
	"github.com/shaneburrell/quikticket/internal/tenant"
	"github.com/shaneburrell/quikticket/internal/tickets"
)

// Ticket tools. Each one is a thin adapter over the same tickets.Service the REST
// handlers call: same method, same authz, same audit trail. An agent can do exactly what
// its token allows over HTTP and not one thing more.
//
// Domain failures come back as isError results with a readable explanation rather than a
// transport error, because the useful behaviour for a model is to read "from new you may
// go to in_progress or awaiting_approval" and retry, not to give up.
func registerTicketTools(s *mcp.Server, deps Deps) {
	// --- schema -------------------------------------------------------------

	mcp.AddTool(s, &mcp.Tool{
		Name: "ticket_schema",
		Description: "Ticket types with their workflow states, transitions (including required fields " +
			"and guards) and custom fields. Read this before creating or moving anything.",
		Annotations: &mcp.ToolAnnotations{Title: "Ticket schema", ReadOnlyHint: true},
	}, func(ctx context.Context, req *mcp.CallToolRequest, in struct{}) (*mcp.CallToolResult, schemaOut, error) {
		c, err := deps.caller(ctx, req)
		if err != nil {
			return nil, schemaOut{}, err
		}
		schema, err := deps.Tickets.Schema(c.Context(ctx))
		if err != nil {
			return toolErrorOut(errText(err)), schemaOut{}, nil
		}
		out := schemaOut{}
		for _, t := range schema {
			st := schemaTypeOut{
				Name: t.Name, Label: t.Label, Prefix: t.Prefix,
				IsIncident: t.IsIncident, DefaultStatus: t.Default,
				Statuses: []statusOut{}, Transitions: []transitionOut{}, Fields: []fieldOut{},
			}
			for _, s := range t.Statuses {
				st.Statuses = append(st.Statuses, statusOut{Name: s.Name, Label: s.Label, Category: s.Category, Final: s.IsFinal})
			}
			for _, tr := range t.Transitions {
				st.Transitions = append(st.Transitions, transitionOut{
					From: tr.FromStatus, To: tr.ToStatus, Label: tr.Label, Permission: tr.Permission,
					RequiredFields: tr.RequiredFields, CommentRequired: tr.CommentRequired,
				})
			}
			for _, f := range t.Fields {
				st.Fields = append(st.Fields, fieldOut{
					Key: f.Key, Label: f.Label, Kind: f.Kind, Options: optionValues(f),
					Required: f.RequiredOnCreate, Help: f.HelpText,
				})
			}
			out.Types = append(out.Types, st)
		}
		return nil, out, nil
	})

	// --- search / read ------------------------------------------------------

	mcp.AddTool(s, &mcp.Tool{
		Name: "tickets_search",
		Description: "Search and filter tickets. Filters: status, priority, type, tag (lists); q (full " +
			"text across title, description and comments); assignee ('me', 'none' or a user id); " +
			"requester; open=true; created_after/created_before as YYYY-MM-DD; sort " +
			"(created_at|updated_at|number|priority|title); dir asc|desc; limit; cursor from a previous page.",
		Annotations: &mcp.ToolAnnotations{Title: "Search tickets", ReadOnlyHint: true},
	}, func(ctx context.Context, req *mcp.CallToolRequest, in searchIn) (*mcp.CallToolResult, searchOut, error) {
		c, err := deps.caller(ctx, req)
		if err != nil {
			return nil, searchOut{}, err
		}
		f, err := tickets.ParseFilter(tickets.FilterParams{
			Raw:      in.queryValues(),
			ViewerID: c.Actor.UserID,
			OwnOnly:  tickets.OwnOnlyFor(c.Actor, c.Grant),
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
		Name:        "ticket_get",
		Description: "Read one ticket by id or human number (e.g. INC-1002), with its comments, links and the transitions this caller may take next.",
		Annotations: &mcp.ToolAnnotations{Title: "Get ticket", ReadOnlyHint: true},
	}, func(ctx context.Context, req *mcp.CallToolRequest, in ticketRefIn) (*mcp.CallToolResult, ticketDetailOut, error) {
		c, err := deps.caller(ctx, req)
		if err != nil {
			return nil, ticketDetailOut{}, err
		}
		cctx := c.Context(ctx)
		tkt, err := deps.Tickets.Get(cctx, in.ID)
		if err != nil {
			return toolErrorOut(errText(err)), ticketDetailOut{}, nil
		}
		out := ticketDetailOut{
			Ticket: ticketSummary(tkt), Description: tkt.Description,
			Comments: []commentOut{}, Links: []linkOut{}, CanTransitionTo: []transitionStateOut{},
		}
		if len(tkt.CustomFields) > 0 {
			var custom map[string]any
			if err := json.Unmarshal(tkt.CustomFields, &custom); err == nil {
				out.CustomFields = custom
			}
		}
		out.Timeline = map[string]any{
			"created": tkt.CreatedAt, "updated": tkt.UpdatedAt,
			"first_response": tkt.FirstResponseAt, "resolved": tkt.ResolvedAt, "closed": tkt.ClosedAt,
		}
		if comments, err := deps.Tickets.Comments(cctx, tkt.ID); err == nil {
			for _, cm := range comments {
				out.Comments = append(out.Comments, commentOut{
					Author: cm.AuthorName, Visibility: cm.Visibility, Kind: cm.Kind,
					Body: cm.Body, At: cm.CreatedAt,
				})
			}
		}
		if links, err := deps.Tickets.Links(cctx, tkt.ID); err == nil {
			for _, l := range links {
				out.Links = append(out.Links, linkOut{Kind: l.Kind, Number: l.TargetNumber, Title: l.TargetTitle, Status: l.TargetStatus})
			}
		}
		if available, err := deps.Tickets.Transitions(cctx, tkt.ID); err == nil {
			for _, a := range available {
				out.CanTransitionTo = append(out.CanTransitionTo, transitionStateOut{
					To: a.To, Label: a.Label, Allowed: a.Allowed, Reasons: a.Reasons,
					MissingFields: a.Missing, CommentRequired: a.CommentRequired,
				})
			}
		}
		return nil, out, nil
	})

	mcp.AddTool(s, &mcp.Tool{
		Name:        "tickets_my_queue",
		Description: "The caller's open work: assigned to me, opened by me, and (for agents) the unassigned pile.",
		Annotations: &mcp.ToolAnnotations{Title: "My queue", ReadOnlyHint: true},
	}, func(ctx context.Context, req *mcp.CallToolRequest, in queueIn) (*mcp.CallToolResult, queueOut, error) {
		c, err := deps.caller(ctx, req)
		if err != nil {
			return nil, queueOut{}, err
		}
		q, err := deps.Tickets.MyQueue(c.Context(ctx), in.Limit)
		if err != nil {
			return toolErrorOut(errText(err)), queueOut{}, nil
		}
		out := queueOut{OpenForMe: q.OpenForMe}
		out.Assigned = summarize(q.Assigned)
		out.Requested = summarize(q.Requested)
		out.Unassigned = summarize(q.Unassigned)
		return nil, out, nil
	})

	// --- write --------------------------------------------------------------

	mcp.AddTool(s, &mcp.Tool{
		Name: "ticket_create",
		Description: "Open a ticket. `type` and `title` are required; run ticket_schema first for valid " +
			"types and custom-field values. Priority is derived from impact x urgency unless set " +
			"explicitly. `comment` adds an opening note in the same call.",
		Annotations: &mcp.ToolAnnotations{Title: "Create ticket", IdempotentHint: false},
	}, func(ctx context.Context, req *mcp.CallToolRequest, in createIn) (*mcp.CallToolResult, ticketSummaryOut, error) {
		c, err := deps.caller(ctx, req)
		if err != nil {
			return nil, ticketSummaryOut{}, err
		}
		tkt, err := deps.Tickets.Create(c.Context(ctx), tickets.CreateInput{
			Type: in.Type, Title: in.Title, Description: in.Description,
			Impact: in.Impact, Urgency: in.Urgency, Priority: in.Priority,
			Category: in.Category, Subcategory: in.Subcategory, Tags: in.Tags,
			Custom: in.Custom, RequesterID: in.RequesterID, AssigneeID: in.AssigneeID,
			Status: in.Status, Comment: in.Comment, Source: "mcp",
		})
		if err != nil {
			return toolErrorOut(errText(err)), ticketSummaryOut{}, nil
		}
		return nil, ticketSummary(tkt), nil
	})

	mcp.AddTool(s, &mcp.Tool{
		Name: "ticket_update",
		Description: "Change ticket fields (title, description, impact, urgency, priority, category, " +
			"subcategory, tags, assignee_id, custom_fields). Status moves go through ticket_transition. " +
			"Set assignee_id to \"\" to unassign.",
		Annotations: &mcp.ToolAnnotations{Title: "Update ticket", IdempotentHint: true},
	}, func(ctx context.Context, req *mcp.CallToolRequest, in updateIn) (*mcp.CallToolResult, ticketSummaryOut, error) {
		c, err := deps.caller(ctx, req)
		if err != nil {
			return nil, ticketSummaryOut{}, err
		}
		u := tickets.UpdateInput{
			Title: in.Title, Description: in.Description, Impact: in.Impact,
			Urgency: in.Urgency, Priority: in.Priority, Category: in.Category,
			Subcategory: in.Subcategory, Tags: in.Tags, ExpectedVersion: in.ExpectedVersion,
		}
		if in.Custom != nil {
			custom := in.Custom
			u.Custom = &custom
		}
		if in.AssigneeID != nil {
			if *in.AssigneeID == "" {
				u.Unassign = true
			} else {
				aid := *in.AssigneeID
				u.AssigneeID = &aid
			}
		}
		tkt, err := deps.Tickets.Update(c.Context(ctx), in.ID, u)
		if err != nil {
			return toolErrorOut(errText(err)), ticketSummaryOut{}, nil
		}
		return nil, ticketSummary(tkt), nil
	})

	mcp.AddTool(s, &mcp.Tool{
		Name: "ticket_comment_add",
		Description: "Add a reply (visibility public, what the requester sees) or a work note " +
			"(visibility internal, staff only) to a ticket.",
		Annotations: &mcp.ToolAnnotations{Title: "Comment on ticket", IdempotentHint: false},
	}, func(ctx context.Context, req *mcp.CallToolRequest, in commentIn) (*mcp.CallToolResult, commentOut, error) {
		c, err := deps.caller(ctx, req)
		if err != nil {
			return nil, commentOut{}, err
		}
		cm, err := deps.Tickets.AddComment(c.Context(ctx), in.ID, in.Body, in.Visibility, "comment")
		if err != nil {
			return toolErrorOut(errText(err)), commentOut{}, nil
		}
		return nil, commentOut{Author: cm.AuthorName, Visibility: cm.Visibility, Kind: cm.Kind, Body: cm.Body, At: cm.CreatedAt}, nil
	})

	mcp.AddTool(s, &mcp.Tool{
		Name: "ticket_transition",
		Description: "Move a ticket to another status. Read can_transition_to from ticket_get first: some " +
			"moves need a comment, an assignee or custom fields, and those can be passed in `fields` so " +
			"the move and the fill-in happen at once. Moves that resolve or close need confirm:true.",
		Annotations: &mcp.ToolAnnotations{Title: "Transition ticket", IdempotentHint: false},
	}, func(ctx context.Context, req *mcp.CallToolRequest, in transitionIn) (*mcp.CallToolResult, ticketDetailOut, error) {
		c, err := deps.caller(ctx, req)
		if err != nil {
			return nil, ticketDetailOut{}, err
		}
		cctx := c.Context(ctx)
		if !in.Confirm && closingTarget(in.To) {
			available, _ := deps.Tickets.Transitions(cctx, in.ID)
			for _, a := range available {
				if a.To == strings.ToLower(strings.TrimSpace(in.To)) {
					return toolErrorOut("moving to " + a.To + " ends the ticket's life: re-send with confirm:true once you are sure"),
						ticketDetailOut{}, nil
				}
			}
		}
		tkt, view, err := deps.Tickets.Transition(cctx, in.ID, tickets.TransitionInput{
			To: in.To, Comment: in.Comment, Visibility: in.Visibility, Fields: in.Fields,
			ExpectedVersion: in.ExpectedVersion,
		})
		if err != nil {
			return toolErrorOut(errText(err)), ticketDetailOut{}, nil
		}
		return nil, ticketDetailOut{
			Ticket:  ticketSummary(tkt),
			Applied: &transitionStateOut{To: view.To, Label: view.Label, Allowed: true},
		}, nil
	})

	mcp.AddTool(s, &mcp.Tool{
		Name: "ticket_withdraw",
		Description: "Withdraw your own request that is still awaiting approval: it closes the ticket " +
			"without needing staff transition rights, because the caller must be the ticket's requester. " +
			"A comment explaining why is required.",
		Annotations: &mcp.ToolAnnotations{Title: "Withdraw request", IdempotentHint: false},
	}, func(ctx context.Context, req *mcp.CallToolRequest, in withdrawIn) (*mcp.CallToolResult, ticketDetailOut, error) {
		c, err := deps.caller(ctx, req)
		if err != nil {
			return nil, ticketDetailOut{}, err
		}
		tkt, err := deps.Tickets.Withdraw(c.Context(ctx), in.ID, in.Comment)
		if err != nil {
			return toolErrorOut(errText(err)), ticketDetailOut{}, nil
		}
		return nil, ticketDetailOut{Ticket: ticketSummary(tkt)}, nil
	})

	mcp.AddTool(s, &mcp.Tool{
		Name: "ticket_merge",
		Description: "Merge a duplicate ticket (id) into a canonical target ticket (into). " +
			"Copies watchers, attachments, and CIs, cancels the duplicate's active SLA timers, " +
			"posts cross-reference notes on both tickets, and closes the duplicate. Requires tickets:update and tickets:transition.",
		Annotations: &mcp.ToolAnnotations{Title: "Merge duplicate ticket", IdempotentHint: false},
	}, func(ctx context.Context, req *mcp.CallToolRequest, in struct {
		ID     string `json:"id" jsonschema:"duplicate ticket id or number (e.g. INC-1002)"`
		Into   string `json:"into" jsonschema:"target canonical ticket id or number"`
		Reason string `json:"reason,omitempty" jsonschema:"optional explanation for the merge"`
	}) (*mcp.CallToolResult, ticketDetailOut, error) {
		c, err := deps.caller(ctx, req)
		if err != nil {
			return nil, ticketDetailOut{}, err
		}
		tkt, err := deps.Tickets.Merge(c.Context(ctx), in.ID, in.Into, in.Reason)
		if err != nil {
			return toolErrorOut(errText(err)), ticketDetailOut{}, nil
		}
		return nil, ticketDetailOut{Ticket: ticketSummary(tkt)}, nil
	})

	mcp.AddTool(s, &mcp.Tool{
		Name: "ticket_bulk_update",
		Description: "Apply one change to up to 100 tickets (assign, priority, status, add_tags). Every " +
			"ticket is authorized and audited on its own, so a partial success reports per-row results.",
		Annotations: &mcp.ToolAnnotations{Title: "Bulk update tickets", IdempotentHint: true},
	}, func(ctx context.Context, req *mcp.CallToolRequest, in bulkIn) (*mcp.CallToolResult, bulkOut, error) {
		c, err := deps.caller(ctx, req)
		if err != nil {
			return nil, bulkOut{}, err
		}
		res, err := deps.Tickets.Bulk(c.Context(ctx), tickets.BulkInput{
			IDs: in.IDs, AssigneeID: in.AssigneeID, Unassign: in.Unassign,
			Priority: in.Priority, Status: in.Status, Comment: in.Comment, AddTags: in.AddTags,
		})
		if err != nil {
			return toolErrorOut(errText(err)), bulkOut{}, nil
		}
		out := bulkOut{Requested: res.Requested, Succeeded: res.Succeeded, Failed: res.Failed, Items: []bulkItemOut{}}
		for _, item := range res.Items {
			out.Items = append(out.Items, bulkItemOut{ID: item.ID, OK: item.OK, Error: item.Error})
		}
		return nil, out, nil
	})

	type macroView struct {
		ID                string               `json:"id"`
		Name              string               `json:"name"`
		Visibility        string               `json:"visibility"`
		BodyTemplate      string               `json:"body_template"`
		CommentVisibility string               `json:"comment_visibility"`
		Actions           tickets.MacroActions `json:"actions"`
	}
	toMacroView := func(m repo.Macro) macroView {
		var acts tickets.MacroActions
		if len(m.Actions) > 0 {
			_ = json.Unmarshal(m.Actions, &acts)
		}
		return macroView{
			ID:                m.ID,
			Name:              m.Name,
			Visibility:        m.Visibility,
			BodyTemplate:      m.BodyTemplate,
			CommentVisibility: m.CommentVisibility,
			Actions:           acts,
		}
	}

	mcp.AddTool(s, &mcp.Tool{
		Name:        "macros_list",
		Description: "List canned response macros available to the caller (shared + own personal).",
		Annotations: &mcp.ToolAnnotations{Title: "List macros", ReadOnlyHint: true},
	}, func(ctx context.Context, req *mcp.CallToolRequest, _ struct{}) (*mcp.CallToolResult, struct {
		Macros []macroView `json:"macros"`
	}, error) {
		c, err := deps.caller(ctx, req)
		if err != nil {
			return nil, struct {
				Macros []macroView `json:"macros"`
			}{}, err
		}
		rows, err := deps.Tickets.ListMacros(c.Context(ctx))
		if err != nil {
			return toolErrorOut(errText(err)), struct {
				Macros []macroView `json:"macros"`
			}{}, nil
		}
		out := make([]macroView, 0, len(rows))
		for _, r := range rows {
			out = append(out, toMacroView(r))
		}
		return nil, struct {
			Macros []macroView `json:"macros"`
		}{Macros: out}, nil
	})

	mcp.AddTool(s, &mcp.Tool{
		Name:        "macro_upsert",
		Description: "Create or update a canned response macro (supports {{ticket.number}}, {{requester.name}}, {{agent.name}} placeholders and status/priority/tag actions).",
		Annotations: &mcp.ToolAnnotations{Title: "Upsert macro", IdempotentHint: true},
	}, func(ctx context.Context, req *mcp.CallToolRequest, in tickets.MacroInput) (*mcp.CallToolResult, macroView, error) {
		c, err := deps.caller(ctx, req)
		if err != nil {
			return nil, macroView{}, err
		}
		m, err := deps.Tickets.UpsertMacro(c.Context(ctx), in)
		if err != nil {
			return toolErrorOut(errText(err)), macroView{}, nil
		}
		return nil, toMacroView(m), nil
	})

	mcp.AddTool(s, &mcp.Tool{
		Name:        "macro_delete",
		Description: "Delete a canned response macro by ID or name.",
		Annotations: &mcp.ToolAnnotations{Title: "Delete macro", DestructiveHint: boolPtr(true)},
	}, func(ctx context.Context, req *mcp.CallToolRequest, in struct {
		ID string `json:"id" jsonschema:"macro UUID or name"`
	}) (*mcp.CallToolResult, struct {
		Deleted bool `json:"deleted"`
	}, error) {
		c, err := deps.caller(ctx, req)
		if err != nil {
			return nil, struct {
				Deleted bool `json:"deleted"`
			}{}, err
		}
		if err := deps.Tickets.DeleteMacro(c.Context(ctx), in.ID); err != nil {
			return toolErrorOut(errText(err)), struct {
				Deleted bool `json:"deleted"`
			}{}, nil
		}
		return nil, struct {
			Deleted bool `json:"deleted"`
		}{Deleted: true}, nil
	})

	mcp.AddTool(s, &mcp.Tool{
		Name:        "ticket_apply_macro",
		Description: "Render and optionally execute a canned response macro against a ticket (pass dry_run:true to preview rendered text and actions).",
		Annotations: &mcp.ToolAnnotations{Title: "Apply macro to ticket"},
	}, func(ctx context.Context, req *mcp.CallToolRequest, in struct {
		ID     string `json:"id" jsonschema:"ticket UUID or number"`
		Macro  string `json:"macro" jsonschema:"macro UUID or name"`
		DryRun bool   `json:"dry_run,omitempty" jsonschema:"when true, only previews rendered body without mutating"`
	}) (*mcp.CallToolResult, struct {
		MacroName         string               `json:"macro_name"`
		RenderedBody      string               `json:"rendered_body"`
		CommentVisibility string               `json:"comment_visibility"`
		Actions           tickets.MacroActions `json:"actions"`
		DryRun            bool                 `json:"dry_run"`
	}, error) {
		c, err := deps.caller(ctx, req)
		if err != nil {
			return nil, struct {
				MacroName         string               `json:"macro_name"`
				RenderedBody      string               `json:"rendered_body"`
				CommentVisibility string               `json:"comment_visibility"`
				Actions           tickets.MacroActions `json:"actions"`
				DryRun            bool                 `json:"dry_run"`
			}{}, err
		}
		res, err := deps.Tickets.ApplyMacro(c.Context(ctx), in.ID, in.Macro, in.DryRun)
		if err != nil {
			return toolErrorOut(errText(err)), struct {
				MacroName         string               `json:"macro_name"`
				RenderedBody      string               `json:"rendered_body"`
				CommentVisibility string               `json:"comment_visibility"`
				Actions           tickets.MacroActions `json:"actions"`
				DryRun            bool                 `json:"dry_run"`
			}{}, nil
		}
		return nil, struct {
			MacroName         string               `json:"macro_name"`
			RenderedBody      string               `json:"rendered_body"`
			CommentVisibility string               `json:"comment_visibility"`
			Actions           tickets.MacroActions `json:"actions"`
			DryRun            bool                 `json:"dry_run"`
		}{
			MacroName:         res.MacroName,
			RenderedBody:      res.RenderedBody,
			CommentVisibility: res.CommentVisibility,
			Actions:           res.Actions,
			DryRun:            res.DryRun,
		}, nil
	})

	mcp.AddTool(s, &mcp.Tool{
		Name:        "ticket_checklist_list",
		Description: "List checklist items on a ticket.",
		Annotations: &mcp.ToolAnnotations{Title: "List ticket checklist", ReadOnlyHint: true},
	}, func(ctx context.Context, req *mcp.CallToolRequest, in struct {
		ID string `json:"id" jsonschema:"ticket UUID or number"`
	}) (*mcp.CallToolResult, struct {
		Items []repo.ChecklistItem `json:"items"`
	}, error) {
		c, err := deps.caller(ctx, req)
		if err != nil {
			return nil, struct {
				Items []repo.ChecklistItem `json:"items"`
			}{}, err
		}
		items, err := deps.Tickets.ListChecklist(c.Context(ctx), in.ID)
		if err != nil {
			return toolErrorOut(errText(err)), struct {
				Items []repo.ChecklistItem `json:"items"`
			}{}, nil
		}
		if items == nil {
			items = []repo.ChecklistItem{}
		}
		return nil, struct {
			Items []repo.ChecklistItem `json:"items"`
		}{Items: items}, nil
	})

	mcp.AddTool(s, &mcp.Tool{
		Name:        "ticket_checklist_upsert",
		Description: "Add or update a checklist item on a ticket (required items block resolving until checked).",
		Annotations: &mcp.ToolAnnotations{Title: "Upsert ticket checklist item", IdempotentHint: true},
	}, func(ctx context.Context, req *mcp.CallToolRequest, in struct {
		TicketID string `json:"ticket_id" jsonschema:"ticket UUID or number"`
		ItemID   string `json:"item_id,omitempty" jsonschema:"optional checklist item UUID when updating"`
		Title    string `json:"title" jsonschema:"step description"`
		Position int    `json:"position,omitempty" jsonschema:"sort order (default 100)"`
		Required bool   `json:"required,omitempty" jsonschema:"when true, blocks resolving the ticket until completed"`
	}) (*mcp.CallToolResult, repo.ChecklistItem, error) {
		c, err := deps.caller(ctx, req)
		if err != nil {
			return nil, repo.ChecklistItem{}, err
		}
		item, err := deps.Tickets.UpsertChecklistItem(c.Context(ctx), in.TicketID, tickets.ChecklistInput{
			ID:       in.ItemID,
			Title:    in.Title,
			Position: in.Position,
			Required: in.Required,
		})
		if err != nil {
			return toolErrorOut(errText(err)), repo.ChecklistItem{}, nil
		}
		return nil, item, nil
	})

	mcp.AddTool(s, &mcp.Tool{
		Name:        "ticket_checklist_toggle",
		Description: "Mark a ticket checklist item done or undone.",
		Annotations: &mcp.ToolAnnotations{Title: "Toggle ticket checklist item", IdempotentHint: true},
	}, func(ctx context.Context, req *mcp.CallToolRequest, in struct {
		TicketID string `json:"ticket_id" jsonschema:"ticket UUID or number"`
		ItemID   string `json:"item_id" jsonschema:"checklist item UUID"`
		Done     bool   `json:"done" jsonschema:"true to mark complete, false to uncheck"`
	}) (*mcp.CallToolResult, repo.ChecklistItem, error) {
		c, err := deps.caller(ctx, req)
		if err != nil {
			return nil, repo.ChecklistItem{}, err
		}
		item, err := deps.Tickets.ToggleChecklistItem(c.Context(ctx), in.TicketID, in.ItemID, in.Done)
		if err != nil {
			return toolErrorOut(errText(err)), repo.ChecklistItem{}, nil
		}
		return nil, item, nil
	})

	mcp.AddTool(s, &mcp.Tool{
		Name:        "ticket_time_log",
		Description: "Log time spent working on a ticket (1 to 1440 minutes).",
		Annotations: &mcp.ToolAnnotations{Title: "Log ticket work time"},
	}, func(ctx context.Context, req *mcp.CallToolRequest, in struct {
		TicketID string `json:"ticket_id" jsonschema:"ticket UUID or number"`
		Minutes  int    `json:"minutes" jsonschema:"minutes worked (1..1440)"`
		Billable bool   `json:"billable,omitempty" jsonschema:"whether the time is billable"`
		WorkDate string `json:"work_date,omitempty" jsonschema:"YYYY-MM-DD (defaults to today)"`
		Note     string `json:"note,omitempty" jsonschema:"work summary"`
	}) (*mcp.CallToolResult, repo.TimeEntry, error) {
		c, err := deps.caller(ctx, req)
		if err != nil {
			return nil, repo.TimeEntry{}, err
		}
		entry, err := deps.Tickets.LogTime(c.Context(ctx), in.TicketID, tickets.TimeLogInput{
			Minutes:  in.Minutes,
			Billable: in.Billable,
			WorkDate: in.WorkDate,
			Note:     in.Note,
		})
		if err != nil {
			return toolErrorOut(errText(err)), repo.TimeEntry{}, nil
		}
		return nil, entry, nil
	})

	mcp.AddTool(s, &mcp.Tool{
		Name:        "ticket_time_list",
		Description: "List work time entries logged on a ticket.",
		Annotations: &mcp.ToolAnnotations{Title: "List ticket work time", ReadOnlyHint: true},
	}, func(ctx context.Context, req *mcp.CallToolRequest, in struct {
		ID string `json:"id" jsonschema:"ticket UUID or number"`
	}) (*mcp.CallToolResult, struct {
		Entries []repo.TimeEntry `json:"entries"`
	}, error) {
		c, err := deps.caller(ctx, req)
		if err != nil {
			return nil, struct {
				Entries []repo.TimeEntry `json:"entries"`
			}{}, err
		}
		entries, err := deps.Tickets.ListTimeEntries(c.Context(ctx), in.ID)
		if err != nil {
			return toolErrorOut(errText(err)), struct {
				Entries []repo.TimeEntry `json:"entries"`
			}{}, nil
		}
		if entries == nil {
			entries = []repo.TimeEntry{}
		}
		return nil, struct {
			Entries []repo.TimeEntry `json:"entries"`
		}{Entries: entries}, nil
	})

	mcp.AddTool(s, &mcp.Tool{
		Name: "presence_heartbeat",
		Description: "Report that you are viewing or typing on a ticket and get the list of other agents currently on it " +
			"(entries expire after ~45s without a heartbeat).",
		Annotations: &mcp.ToolAnnotations{Title: "Ticket presence heartbeat", IdempotentHint: true},
	}, func(ctx context.Context, req *mcp.CallToolRequest, in struct {
		ID    string `json:"id" jsonschema:"ticket UUID or number"`
		State string `json:"state,omitempty" jsonschema:"viewing (default) or typing"`
	}) (*mcp.CallToolResult, struct {
		Presence []tickets.PresenceEntry `json:"presence"`
	}, error) {
		type out = struct {
			Presence []tickets.PresenceEntry `json:"presence"`
		}
		c, err := deps.caller(ctx, req)
		if err != nil {
			return nil, out{}, err
		}
		viewers, err := deps.Tickets.ReportPresence(c.Context(ctx), in.ID, in.State)
		if err != nil {
			return toolErrorOut(errText(err)), out{}, nil
		}
		if viewers == nil {
			viewers = []tickets.PresenceEntry{}
		}
		return nil, out{Presence: viewers}, nil
	})
}

// Context puts the resolved caller on the context so the service layer's authz checks see
// the same thing the REST middleware provides.
func (i Identity) Context(ctx context.Context) context.Context {
	ctx = tenant.WithActor(ctx, i.Actor)
	ctx = authz.WithGrant(ctx, i.Grant)
	return ctx
}

// toolErrorOut marks a result as an error so the model sees the reason and can adapt.
func toolErrorOut(msg string) *mcp.CallToolResult {
	// No raw SQLSTATE leaks to models: if a service still surfaces a database
	// error verbatim, the client gets an honest generic line instead.
	if strings.Contains(msg, "SQLSTATE") {
		msg = "the server rejected the stored form of this input (invalid characters)"
	}
	return &mcp.CallToolResult{
		Content: []mcp.Content{&mcp.TextContent{Text: "error: " + msg}},
		IsError: true,
	}
}

func summarize(in []repo.Ticket) []ticketSummaryOut {
	out := make([]ticketSummaryOut, 0, len(in))
	for _, t := range in {
		out = append(out, ticketSummary(t))
	}
	return out
}

// optionValues renders a field's options as "value (label)" so an agent can pass either.
func optionValues(f repo.FieldDef) []string {
	var opts []struct {
		Value string `json:"value"`
		Label string `json:"label"`
	}
	if len(f.Options) > 0 {
		_ = json.Unmarshal(f.Options, &opts)
	}
	out := make([]string, 0, len(opts))
	for _, o := range opts {
		if o.Label != "" {
			out = append(out, o.Value+" ("+o.Label+")")
			continue
		}
		out = append(out, o.Value)
	}
	return out
}

// closingTarget is a deliberately cheap heuristic: it only decides whether to ask for
// confirm, and the workflow engine still has the final say.
func closingTarget(to string) bool {
	t := strings.ToLower(to)
	return strings.Contains(t, "clos") || strings.Contains(t, "cancel") ||
		strings.Contains(t, "resolv") || strings.Contains(t, "fulfil")
}

func ticketSummary(t repo.Ticket) ticketSummaryOut {
	return ticketSummaryOut{
		ID: t.ID, Number: t.Number, Type: t.TypeName, Title: t.Title, Status: t.Status,
		Priority: t.Priority, Impact: t.Impact, Urgency: t.Urgency,
		Requester: t.RequesterName, Assignee: t.AssigneeName, Tags: t.Tags,
		Category: t.Category, Queue: t.QueueName, Group: t.GroupName,
		CreatedAt: t.CreatedAt, UpdatedAt: t.UpdatedAt,
	}
}
