package mcpsrv

import (
	"context"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/shaneburrell/quikticket/internal/oncall"
	"github.com/shaneburrell/quikticket/internal/repo"
)

// registerOncallTools: the on-call surface mirrors the REST routes exactly —
// routing:read to look, routing:manage to change.
func registerOncallTools(s *mcp.Server, deps Deps) {
	mcp.AddTool(s, &mcp.Tool{
		Name: "oncall_now",
		Description: "Who is on call for each active group right now. Source says where the answer came from: " +
			"override (a covering override shift), schedule (a planned shift), rotation (the v1 groups rotation " +
			"arithmetic) or none. Requires routing:read.",
		Annotations: &mcp.ToolAnnotations{Title: "Who is on call", ReadOnlyHint: true},
	}, func(ctx context.Context, req *mcp.CallToolRequest, in struct{}) (*mcp.CallToolResult, oncallNowOut, error) {
		c, err := deps.caller(ctx, req)
		if err != nil {
			return nil, oncallNowOut{}, err
		}
		rows, err := deps.Oncall.Now(c.Context(ctx))
		if err != nil {
			return toolErrorOut(errText(err)), oncallNowOut{}, nil
		}
		if rows == nil {
			rows = []repo.OncallNow{}
		}
		return nil, oncallNowOut{Groups: rows}, nil
	})

	mcp.AddTool(s, &mcp.Tool{
		Name: "oncall_shift_create",
		Description: "Schedule an on-call shift (needs routing:manage): group (name or id), user (id or email), " +
			"starts_at/ends_at RFC3339, kind schedule|override (overrides win when windows collide), optional note. " +
			"Shifts up to 30 days long.",
		Annotations: &mcp.ToolAnnotations{Title: "Create on-call shift"},
	}, func(ctx context.Context, req *mcp.CallToolRequest, in struct {
		Group    string `json:"group"`
		User     string `json:"user"`
		StartsAt string `json:"starts_at" jsonschema:"RFC3339"`
		EndsAt   string `json:"ends_at" jsonschema:"RFC3339"`
		Kind     string `json:"kind,omitempty"`
		Note     string `json:"note,omitempty"`
	}) (*mcp.CallToolResult, repo.OncallShift, error) {
		c, err := deps.caller(ctx, req)
		if err != nil {
			return nil, repo.OncallShift{}, err
		}
		start, err := time.Parse(time.RFC3339, in.StartsAt)
		if err != nil {
			return toolErrorOut("starts_at must be RFC3339"), repo.OncallShift{}, nil
		}
		end, err := time.Parse(time.RFC3339, in.EndsAt)
		if err != nil {
			return toolErrorOut("ends_at must be RFC3339"), repo.OncallShift{}, nil
		}
		shift, err := deps.Oncall.Create(c.Context(ctx), oncall.ShiftInput{
			Group: in.Group, User: in.User, StartsAt: start, EndsAt: end, Kind: in.Kind, Note: in.Note,
		})
		if err != nil {
			return toolErrorOut(errText(err)), repo.OncallShift{}, nil
		}
		return nil, shift, nil
	})

	mcp.AddTool(s, &mcp.Tool{
		Name:        "oncall_shift_delete",
		Description: "Delete an on-call shift by id (needs routing:manage). confirm=true required.",
		Annotations: &mcp.ToolAnnotations{Title: "Delete on-call shift", DestructiveHint: boolPtr(true)},
	}, func(ctx context.Context, req *mcp.CallToolRequest, in struct {
		ID      string `json:"id"`
		Confirm bool   `json:"confirm,omitempty"`
	}) (*mcp.CallToolResult, okOut, error) {
		c, err := deps.caller(ctx, req)
		if err != nil {
			return nil, okOut{}, err
		}
		if !in.Confirm {
			return toolErrorOut("pass confirm=true to delete a shift"), okOut{}, nil
		}
		if err := deps.Oncall.Delete(c.Context(ctx), in.ID); err != nil {
			return toolErrorOut(errText(err)), okOut{}, nil
		}
		return nil, okOut{OK: true}, nil
	})

	mcp.AddTool(s, &mcp.Tool{
		Name: "oncall_rota_expand",
		Description: "Generate a weekly on-call rota as concrete shifts (needs routing:manage): the weekday (mon…sun) " +
			"at HH:MM UTC, duration hours, weeks 1..26, and users rotating week by week (round-robin). The next " +
			"occurrence of the weekday starts the series; everything is stored as plain shifts you can list and delete.",
		Annotations: &mcp.ToolAnnotations{Title: "Expand weekly rota"},
	}, func(ctx context.Context, req *mcp.CallToolRequest, in struct {
		Group   string   `json:"group"`
		Weekday string   `json:"weekday"`
		Start   string   `json:"start" jsonschema:"HH:MM UTC"`
		Hours   int      `json:"hours"`
		Weeks   int      `json:"weeks"`
		Users   []string `json:"users"`
	}) (*mcp.CallToolResult, oncallExpandOut, error) {
		c, err := deps.caller(ctx, req)
		if err != nil {
			return nil, oncallExpandOut{}, err
		}
		shifts, err := deps.Oncall.Expand(c.Context(ctx), oncall.ExpandInput{
			Group: in.Group, Weekday: in.Weekday, Start: in.Start, Hours: in.Hours, Weeks: in.Weeks, Users: in.Users,
		})
		if err != nil {
			return toolErrorOut(errText(err)), oncallExpandOut{}, nil
		}
		if shifts == nil {
			shifts = []repo.OncallShift{}
		}
		return nil, oncallExpandOut{Count: len(shifts), Shifts: shifts}, nil
	})
}

type oncallNowOut struct {
	Groups []repo.OncallNow `json:"groups"`
}

type oncallExpandOut struct {
	Count  int                `json:"count"`
	Shifts []repo.OncallShift `json:"shifts"`
}
