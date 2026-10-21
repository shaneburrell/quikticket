package mcpsrv

import (
	"context"
	"encoding/json"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/shaneburrell/quikticket/internal/repo"
	"github.com/shaneburrell/quikticket/internal/tickets"
)

// registerWorkflowTools adds the ticket-workflow editor writes. They call the
// same tickets.Service methods as POST /ticket-workflow/*.
func registerWorkflowTools(s *mcp.Server, deps Deps) {
	if deps.Workflow == nil {
		return
	}
	addWorkflowTools(s, deps, deps.Workflow)
}

type workflowStatusOut struct {
	ID        string `json:"id"`
	Name      string `json:"name"`
	Label     string `json:"label"`
	Category  string `json:"category"`
	IsDefault bool   `json:"is_default"`
	IsFinal   bool   `json:"is_final"`
}

type workflowFieldOut struct {
	ID               string   `json:"id"`
	Key              string   `json:"key"`
	Label            string   `json:"label"`
	Kind             string   `json:"kind"`
	Options          []string `json:"options"`
	RequiredOnCreate bool     `json:"required_on_create"`
	ShowInList       bool     `json:"show_in_list"`
}

type workflowTransitionOut struct {
	ID              string   `json:"id"`
	From            string   `json:"from_status"`
	To              string   `json:"to_status"`
	Permission      string   `json:"permission"`
	CommentRequired bool     `json:"comment_required"`
	RequiredFields  []string `json:"required_fields"`
}

type savedViewOut struct {
	ID          string         `json:"id"`
	OwnerID     string         `json:"owner_id"`
	Name        string         `json:"name"`
	Domain      string         `json:"domain"`
	QueryParams map[string]any `json:"query_params"`
	Columns     []string       `json:"columns"`
	ViewMode    string         `json:"view_mode"`
	IsShared    bool           `json:"is_shared"`
	Created     bool           `json:"created,omitempty"`
}

type savedViewsOut struct {
	Views []savedViewOut `json:"views"`
}

type deletedOut struct {
	Deleted bool `json:"deleted"`
}

func addWorkflowTools(s *mcp.Server, deps Deps, svc WorkflowService) {
	mcp.AddTool(s, &mcp.Tool{
		Name: "workflow_status_add",
		Description: "Add a ticket status on one type, optionally making it the create default " +
			"or a final state. Requires admin:*.",
		Annotations: &mcp.ToolAnnotations{Title: "Add workflow status"},
	}, func(ctx context.Context, req *mcp.CallToolRequest, in struct {
		Type      string `json:"type" jsonschema:"ticket type name, for example incident"`
		Name      string `json:"name" jsonschema:"status slug, lowercase letters, digits, underscore or hyphen"`
		Category  string `json:"category" jsonschema:"open, pending, resolved, closed, or canceled"`
		IsDefault bool   `json:"is_default,omitempty" jsonschema:"make this the type's default status"`
		IsFinal   bool   `json:"is_final,omitempty" jsonschema:"mark this as a terminal status"`
	}) (*mcp.CallToolResult, workflowStatusOut, error) {
		c, err := deps.caller(ctx, req)
		if err != nil {
			return nil, workflowStatusOut{}, err
		}
		st, err := svc.AddWorkflowStatus(c.Context(ctx), tickets.WorkflowStatusInput{
			Type: in.Type, Name: in.Name, Category: in.Category,
			IsDefault: in.IsDefault, IsFinal: in.IsFinal,
		})
		if err != nil {
			return toolErrorOut(errText(err)), workflowStatusOut{}, nil
		}
		return nil, workflowStatusOut{
			ID: st.ID, Name: st.Name, Label: st.Label, Category: st.Category,
			IsDefault: st.IsDefault, IsFinal: st.IsFinal,
		}, nil
	})

	mcp.AddTool(s, &mcp.Tool{
		Name: "workflow_field_add",
		Description: "Add a text or select field on one ticket type, with optional create/list flags. " +
			"Requires admin:*.",
		Annotations: &mcp.ToolAnnotations{Title: "Add workflow field"},
	}, func(ctx context.Context, req *mcp.CallToolRequest, in struct {
		Type             string   `json:"type" jsonschema:"ticket type name, for example incident"`
		Key              string   `json:"key" jsonschema:"field key, lowercase letters, digits, underscore"`
		Label            string   `json:"label" jsonschema:"label shown on the form"`
		Options          []string `json:"options,omitempty" jsonschema:"non-empty values make this a select field"`
		RequiredOnCreate bool     `json:"required_on_create,omitempty"`
		ShowInList       bool     `json:"show_in_list,omitempty"`
	}) (*mcp.CallToolResult, workflowFieldOut, error) {
		c, err := deps.caller(ctx, req)
		if err != nil {
			return nil, workflowFieldOut{}, err
		}
		f, err := svc.AddWorkflowField(c.Context(ctx), tickets.WorkflowFieldInput{
			Type: in.Type, Key: in.Key, Label: in.Label, Options: in.Options,
			RequiredOnCreate: in.RequiredOnCreate, ShowInList: in.ShowInList,
		})
		if err != nil {
			return toolErrorOut(errText(err)), workflowFieldOut{}, nil
		}
		return nil, workflowFieldOut{
			ID: f.ID, Key: f.Key, Label: f.Label, Kind: f.Kind, Options: f.Options,
			RequiredOnCreate: f.RequiredOnCreate, ShowInList: f.ShowInList,
		}, nil
	})

	mcp.AddTool(s, &mcp.Tool{
		Name: "workflow_transition_add",
		Description: "Add one transition between statuses that already exist on a ticket type. " +
			"Does not rewrite seeded edges. Requires admin:*.",
		Annotations: &mcp.ToolAnnotations{Title: "Add workflow transition"},
	}, func(ctx context.Context, req *mcp.CallToolRequest, in struct {
		Type            string   `json:"type" jsonschema:"ticket type name, for example incident"`
		From            string   `json:"from" jsonschema:"existing status name"`
		To              string   `json:"to" jsonschema:"existing status name"`
		Permission      string   `json:"permission,omitempty" jsonschema:"permission required to use this edge; defaults to tickets:transition"`
		CommentRequired bool     `json:"comment_required,omitempty"`
		RequiredFields  []string `json:"required_fields,omitempty"`
	}) (*mcp.CallToolResult, workflowTransitionOut, error) {
		c, err := deps.caller(ctx, req)
		if err != nil {
			return nil, workflowTransitionOut{}, err
		}
		tr, err := svc.AddWorkflowTransition(c.Context(ctx), tickets.WorkflowTransitionInput{
			Type: in.Type, From: in.From, To: in.To, Permission: in.Permission,
			CommentRequired: in.CommentRequired, RequiredFields: in.RequiredFields,
		})
		if err != nil {
			return toolErrorOut(errText(err)), workflowTransitionOut{}, nil
		}
		return nil, workflowTransitionOut{
			ID: tr.ID, From: tr.From, To: tr.To, Permission: tr.Permission,
			CommentRequired: tr.CommentRequired, RequiredFields: tr.RequiredFields,
		}, nil
	})

	mcp.AddTool(s, &mcp.Tool{
		Name:        "workflow_status_delete",
		Description: "Delete a non-default workflow status by id or unambiguous name. Requires admin:* and confirm=true.",
		Annotations: &mcp.ToolAnnotations{Title: "Delete workflow status", DestructiveHint: boolPtr(true)},
	}, func(ctx context.Context, req *mcp.CallToolRequest, in struct {
		Key     string `json:"key" jsonschema:"status id or tenant-unique name"`
		Confirm bool   `json:"confirm,omitempty" jsonschema:"must be true"`
	}) (*mcp.CallToolResult, deletedOut, error) {
		c, err := deps.caller(ctx, req)
		if err != nil {
			return nil, deletedOut{}, err
		}
		if !in.Confirm {
			return toolErrorOut("pass confirm=true to delete a workflow status"), deletedOut{}, nil
		}
		if err := svc.DeleteStatus(c.Context(ctx), in.Key); err != nil {
			return toolErrorOut(errText(err)), deletedOut{}, nil
		}
		return nil, deletedOut{Deleted: true}, nil
	})

	mcp.AddTool(s, &mcp.Tool{
		Name:        "workflow_field_delete",
		Description: "Delete one custom field from a ticket type. Requires admin:* and confirm=true.",
		Annotations: &mcp.ToolAnnotations{Title: "Delete workflow field", DestructiveHint: boolPtr(true)},
	}, func(ctx context.Context, req *mcp.CallToolRequest, in struct {
		Type    string `json:"type" jsonschema:"ticket type name"`
		Key     string `json:"key" jsonschema:"field key"`
		Confirm bool   `json:"confirm,omitempty" jsonschema:"must be true"`
	}) (*mcp.CallToolResult, deletedOut, error) {
		c, err := deps.caller(ctx, req)
		if err != nil {
			return nil, deletedOut{}, err
		}
		if !in.Confirm {
			return toolErrorOut("pass confirm=true to delete a workflow field"), deletedOut{}, nil
		}
		if err := svc.DeleteField(c.Context(ctx), in.Type, in.Key); err != nil {
			return toolErrorOut(errText(err)), deletedOut{}, nil
		}
		return nil, deletedOut{Deleted: true}, nil
	})

	mcp.AddTool(s, &mcp.Tool{
		Name:        "workflow_transition_delete",
		Description: "Delete one exact transition from a ticket type. Requires admin:* and confirm=true.",
		Annotations: &mcp.ToolAnnotations{Title: "Delete workflow transition", DestructiveHint: boolPtr(true)},
	}, func(ctx context.Context, req *mcp.CallToolRequest, in struct {
		Type    string `json:"type" jsonschema:"ticket type name"`
		From    string `json:"from" jsonschema:"source status name"`
		To      string `json:"to" jsonschema:"target status name"`
		Confirm bool   `json:"confirm,omitempty" jsonschema:"must be true"`
	}) (*mcp.CallToolResult, deletedOut, error) {
		c, err := deps.caller(ctx, req)
		if err != nil {
			return nil, deletedOut{}, err
		}
		if !in.Confirm {
			return toolErrorOut("pass confirm=true to delete a workflow transition"), deletedOut{}, nil
		}
		if err := svc.DeleteTransition(c.Context(ctx), in.Type, in.From, in.To); err != nil {
			return toolErrorOut(errText(err)), deletedOut{}, nil
		}
		return nil, deletedOut{Deleted: true}, nil
	})

	mcp.AddTool(s, &mcp.Tool{
		Name:        "saved_views_list",
		Description: "List the caller's saved views and views shared in the same tenant and domain.",
		Annotations: &mcp.ToolAnnotations{Title: "List saved views", ReadOnlyHint: true},
	}, func(ctx context.Context, req *mcp.CallToolRequest, in struct {
		Domain string `json:"domain,omitempty" jsonschema:"view domain; defaults to tickets"`
	}) (*mcp.CallToolResult, savedViewsOut, error) {
		c, err := deps.caller(ctx, req)
		if err != nil {
			return nil, savedViewsOut{}, err
		}
		views, err := svc.ListSavedViews(c.Context(ctx), in.Domain)
		if err != nil {
			return toolErrorOut(errText(err)), savedViewsOut{}, nil
		}
		out := savedViewsOut{Views: make([]savedViewOut, 0, len(views))}
		for _, view := range views {
			out.Views = append(out.Views, toSavedViewOut(view))
		}
		return nil, out, nil
	})

	mcp.AddTool(s, &mcp.Tool{
		Name:        "saved_view_save",
		Description: "Create or replace one of the caller's saved ticket views.",
		Annotations: &mcp.ToolAnnotations{Title: "Save ticket view", IdempotentHint: true},
	}, func(ctx context.Context, req *mcp.CallToolRequest, in struct {
		Name        string         `json:"name"`
		Domain      string         `json:"domain,omitempty"`
		QueryParams map[string]any `json:"query_params,omitempty"`
		Columns     []string       `json:"columns,omitempty"`
		ViewMode    string         `json:"view_mode,omitempty"`
		IsShared    bool           `json:"is_shared,omitempty"`
	}) (*mcp.CallToolResult, savedViewOut, error) {
		c, err := deps.caller(ctx, req)
		if err != nil {
			return nil, savedViewOut{}, err
		}
		params, _ := json.Marshal(in.QueryParams)
		view, err := svc.SaveView(c.Context(ctx), tickets.SaveViewInput{
			Name: in.Name, Domain: in.Domain, QueryParams: params, Columns: in.Columns,
			ViewMode: in.ViewMode, IsShared: in.IsShared,
		})
		if err != nil {
			return toolErrorOut(errText(err)), savedViewOut{}, nil
		}
		return nil, toSavedViewOut(view), nil
	})

	mcp.AddTool(s, &mcp.Tool{
		Name:        "saved_view_delete",
		Description: "Delete an own saved view by id or tickets-domain name. Shared views owned by another user need tickets:update or admin:*. Requires confirm=true.",
		Annotations: &mcp.ToolAnnotations{Title: "Delete saved view", DestructiveHint: boolPtr(true)},
	}, func(ctx context.Context, req *mcp.CallToolRequest, in struct {
		ID      string `json:"id" jsonschema:"saved view id or own tickets-domain name"`
		Confirm bool   `json:"confirm,omitempty" jsonschema:"must be true"`
	}) (*mcp.CallToolResult, deletedOut, error) {
		c, err := deps.caller(ctx, req)
		if err != nil {
			return nil, deletedOut{}, err
		}
		if !in.Confirm {
			return toolErrorOut("pass confirm=true to delete a saved view"), deletedOut{}, nil
		}
		if err := svc.DeleteSavedView(c.Context(ctx), in.ID); err != nil {
			return toolErrorOut(errText(err)), deletedOut{}, nil
		}
		return nil, deletedOut{Deleted: true}, nil
	})
}

func toSavedViewOut(view repo.SavedView) savedViewOut {
	params := map[string]any{}
	_ = json.Unmarshal(view.QueryParams, &params)
	if view.Columns == nil {
		view.Columns = []string{}
	}
	return savedViewOut{
		ID: view.ID, OwnerID: view.OwnerID, Name: view.Name, Domain: view.Domain,
		QueryParams: params, Columns: view.Columns, ViewMode: view.ViewMode,
		IsShared: view.IsShared, Created: view.Created,
	}
}
