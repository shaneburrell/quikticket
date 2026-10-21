package mcpsrv

import (
	"context"
	"encoding/json"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/shaneburrell/quikticket/internal/repo"
	"github.com/shaneburrell/quikticket/internal/sla"
)

// SLAService is the SLA half of the machine surface: same services, same
// permission checks as REST (sla:read to look, sla:configure to change).
type SLAService interface {
	ListPolicies(ctx context.Context) ([]repo.SLAPolicyRow, error)
	UpsertPolicy(ctx context.Context, name string, in sla.PolicyInput) (string, error)
	DeletePolicy(ctx context.Context, id string) error
	ListCalendars(ctx context.Context) ([]repo.SLACalendarRow, error)
	UpsertCalendar(ctx context.Context, name string, in sla.CalendarInput) (string, error)
	DeleteCalendar(ctx context.Context, id string) error
	TicketSLA(ctx context.Context, ticketRef string) ([]sla.TimerView, error)
	Report(ctx context.Context, days int) (*sla.Report, error)
}

func registerSLATools(s *mcp.Server, deps Deps) {
	mcp.AddTool(s, &mcp.Tool{
		Name: "sla_status",
		Description: "SLA timers on one ticket (accepts id or number): each phase's state " +
			"(running/paused/completed), minutes remaining, due time, breach stamps. " +
			"Requires sla:read.",
		Annotations: &mcp.ToolAnnotations{Title: "Ticket SLA status", ReadOnlyHint: true},
	}, func(ctx context.Context, req *mcp.CallToolRequest, in struct {
		Ticket string `json:"ticket" jsonschema:"ticket id or number"`
	}) (*mcp.CallToolResult, slaStatusOut, error) {
		c, err := deps.caller(ctx, req)
		if err != nil {
			return nil, slaStatusOut{}, err
		}
		timers, err := deps.SLA.TicketSLA(c.Context(ctx), in.Ticket)
		if err != nil {
			return toolErrorOut(errText(err)), slaStatusOut{}, nil
		}
		return nil, slaStatusOut{Ticket: in.Ticket, Timers: timers}, nil
	})

	mcp.AddTool(s, &mcp.Tool{
		Name:        "sla_policies_list",
		Description: "SLA policies in evaluation order: guard conditions, calendar (empty means 24x7), and the first_response/first_fix/resolution minute targets. First matching active policy owns a ticket's timers.",
		Annotations: &mcp.ToolAnnotations{Title: "List SLA policies", ReadOnlyHint: true},
	}, func(ctx context.Context, req *mcp.CallToolRequest, in struct{}) (*mcp.CallToolResult, policiesOut, error) {
		c, err := deps.caller(ctx, req)
		if err != nil {
			return nil, policiesOut{}, err
		}
		rows, err := deps.SLA.ListPolicies(c.Context(ctx))
		if err != nil {
			return toolErrorOut(errText(err)), policiesOut{}, nil
		}
		out := policiesOut{Policies: []policyView{}}
		for _, p := range rows {
			out.Policies = append(out.Policies, toPolicyView(p))
		}
		return nil, out, nil
	})

	mcp.AddTool(s, &mcp.Tool{
		Name: "sla_policies_upsert",
		Description: "Create or replace an SLA policy (needs sla:configure). At least one of " +
			"first_response_minutes / first_fix_minutes / resolution_minutes is required. " +
			"calendar names an sla_calendars_list entry ('' = 24x7). Conditions use the guard " +
			"shape, e.g. [{\"field\":\"priority\",\"op\":\"in\",\"value\":[\"critical\"]}]. Existing tickets " +
			"keep their timers; run `quikticket sla recompute` after bulk edits.",
		Annotations: &mcp.ToolAnnotations{Title: "Upsert SLA policy"},
	}, func(ctx context.Context, req *mcp.CallToolRequest, in policyIn) (*mcp.CallToolResult, policyIDOut, error) {
		c, err := deps.caller(ctx, req)
		if err != nil {
			return nil, policyIDOut{}, err
		}
		conds, err := json.Marshal(in.Conditions)
		if err != nil {
			return toolErrorOut("conditions must be a list of guard objects"), policyIDOut{}, nil
		}
		id, err := deps.SLA.UpsertPolicy(c.Context(ctx), in.Name, sla.PolicyInput{
			Description: in.Description, Sort: in.Sort, IsActive: in.IsActive,
			Conditions: conds, Calendar: in.Calendar,
			FirstResponseMins: in.FirstResponseMinutes, FirstFixMins: in.FirstFixMinutes,
			ResolutionMins: in.ResolutionMinutes, WarnPercent: in.WarnPercent,
			PauseStatuses: in.PauseStatuses, EscalateGroup: in.EscalateGroup,
			EscalatePriority: in.EscalatePriority,
		})
		if err != nil {
			return toolErrorOut(errText(err)), policyIDOut{}, nil
		}
		return nil, policyIDOut{ID: id, Name: in.Name}, nil
	})

	mcp.AddTool(s, &mcp.Tool{
		Name:        "sla_policies_delete",
		Description: "Delete an SLA policy by id (needs sla:configure). Its running timers are removed; history in sla events stays. confirm=true required.",
		Annotations: &mcp.ToolAnnotations{Title: "Delete SLA policy", DestructiveHint: boolPtr(true)},
	}, func(ctx context.Context, req *mcp.CallToolRequest, in struct {
		ID      string `json:"id" jsonschema:"policy id from sla_policies_list"`
		Confirm bool   `json:"confirm,omitempty" jsonschema:"must be true"`
	}) (*mcp.CallToolResult, okOut, error) {
		c, err := deps.caller(ctx, req)
		if err != nil {
			return nil, okOut{}, err
		}
		if !in.Confirm {
			return toolErrorOut("pass confirm=true to delete a policy"), okOut{}, nil
		}
		if err := deps.SLA.DeletePolicy(c.Context(ctx), in.ID); err != nil {
			return toolErrorOut(errText(err)), okOut{}, nil
		}
		return nil, okOut{OK: true}, nil
	})

	mcp.AddTool(s, &mcp.Tool{
		Name:        "sla_calendars_list",
		Description: "Working-hours calendars: timezone, weekday hour windows, and day exceptions (off = holiday, work = opened rest day). Policies without a calendar run 24x7.",
		Annotations: &mcp.ToolAnnotations{Title: "List SLA calendars", ReadOnlyHint: true},
	}, func(ctx context.Context, req *mcp.CallToolRequest, in struct{}) (*mcp.CallToolResult, calendarsOut, error) {
		c, err := deps.caller(ctx, req)
		if err != nil {
			return nil, calendarsOut{}, err
		}
		rows, err := deps.SLA.ListCalendars(c.Context(ctx))
		if err != nil {
			return toolErrorOut(errText(err)), calendarsOut{}, nil
		}
		out := calendarsOut{Calendars: []calendarView{}}
		for _, r := range rows {
			out.Calendars = append(out.Calendars, toCalendarView(r))
		}
		return nil, out, nil
	})

	mcp.AddTool(s, &mcp.Tool{
		Name: "sla_calendar_upsert",
		Description: "Create or replace a working-hours calendar (needs sla:configure). " +
			"hours maps lowercase weekdays to windows, e.g. {\"mon\":[{\"start\":\"08:00\",\"end\":\"17:00\"}]}; " +
			"a weekday absent from the map is a rest day. exceptions override single days: " +
			"kind \"off\" closes a working day (holiday), \"work\" opens a rest day and may carry its own " +
			"DayHours-shaped hours map. Replacing a calendar takes effect for new timers immediately; " +
			"policies pointing at it are validated at use.",
		Annotations: &mcp.ToolAnnotations{Title: "Upsert SLA calendar"},
	}, func(ctx context.Context, req *mcp.CallToolRequest, in calendarIn) (*mcp.CallToolResult, calendarIDOut, error) {
		c, err := deps.caller(ctx, req)
		if err != nil {
			return nil, calendarIDOut{}, err
		}
		hours, err := json.Marshal(in.Hours)
		if err != nil {
			return toolErrorOut("hours must be weekday keys mapping to {start,end} windows"), calendarIDOut{}, nil
		}
		var excs []repo.CalendarDay
		for _, e := range in.Exceptions {
			day := repo.CalendarDay{Day: e.Day, Name: e.Name, Kind: e.Kind}
			if e.Kind == "" {
				day.Kind = "off"
			}
			if len(e.Hours) > 0 {
				raw, err := json.Marshal(e.Hours)
				if err != nil {
					return toolErrorOut("exception hours must be a weekday map of windows"), calendarIDOut{}, nil
				}
				day.Hours = raw
			}
			excs = append(excs, day)
		}
		id, err := deps.SLA.UpsertCalendar(c.Context(ctx), in.Name, sla.CalendarInput{
			Description: in.Description, Timezone: in.Timezone,
			Hours: hours, Exceptions: excs, IsActive: in.IsActive,
		})
		if err != nil {
			return toolErrorOut(errText(err)), calendarIDOut{}, nil
		}
		return nil, calendarIDOut{ID: id, Name: in.Name}, nil
	})

	mcp.AddTool(s, &mcp.Tool{
		Name:        "sla_calendar_delete",
		Description: "Delete an SLA calendar by id (needs sla:configure). Policies that named it fall back to 24x7 timers. confirm=true required.",
		Annotations: &mcp.ToolAnnotations{Title: "Delete SLA calendar", DestructiveHint: boolPtr(true)},
	}, func(ctx context.Context, req *mcp.CallToolRequest, in struct {
		ID      string `json:"id" jsonschema:"calendar id from sla_calendars_list"`
		Confirm bool   `json:"confirm,omitempty" jsonschema:"must be true"`
	}) (*mcp.CallToolResult, okOut, error) {
		c, err := deps.caller(ctx, req)
		if err != nil {
			return nil, okOut{}, err
		}
		if !in.Confirm {
			return toolErrorOut("pass confirm=true to delete a calendar"), okOut{}, nil
		}
		if err := deps.SLA.DeleteCalendar(c.Context(ctx), in.ID); err != nil {
			return toolErrorOut(errText(err)), okOut{}, nil
		}
		return nil, okOut{OK: true}, nil
	})

	mcp.AddTool(s, &mcp.Tool{
		Name:        "sla_report",
		Description: "SLA attainment for the trailing window (days, default 7): attainment %, on-time vs late completions, currently breached and at-risk timers, aging buckets, and top breach reasons by policy+phase. Needs sla:read.",
		Annotations: &mcp.ToolAnnotations{Title: "SLA report", ReadOnlyHint: true},
	}, func(ctx context.Context, req *mcp.CallToolRequest, in struct {
		Days int `json:"days,omitempty" jsonschema:"window in days, default 7"`
	}) (*mcp.CallToolResult, sla.Report, error) {
		c, err := deps.caller(ctx, req)
		if err != nil {
			return nil, sla.Report{}, err
		}
		report, err := deps.SLA.Report(c.Context(ctx), in.Days)
		if err != nil {
			return toolErrorOut(errText(err)), sla.Report{}, nil
		}
		return nil, *report, nil
	})
}

// --- views ---------------------------------------------------------------------
// jsonb columns decode into `any`: raw json.RawMessage in an output struct would
// fail the SDK's output-schema validation (learned the hard way on Day 4).

type slaStatusOut struct {
	Ticket string          `json:"ticket"`
	Timers []sla.TimerView `json:"timers"`
}

type policiesOut struct {
	Policies []policyView `json:"policies"`
}

type policyView struct {
	ID                string   `json:"id"`
	Name              string   `json:"name"`
	Description       string   `json:"description,omitempty"`
	Sort              int      `json:"sort"`
	IsActive          bool     `json:"is_active"`
	Conditions        any      `json:"conditions"`
	Calendar          string   `json:"calendar,omitempty"`
	FirstResponseMins *int     `json:"first_response_minutes,omitempty"`
	FirstFixMins      *int     `json:"first_fix_minutes,omitempty"`
	ResolutionMins    *int     `json:"resolution_minutes,omitempty"`
	WarnPercent       int      `json:"warn_percent"`
	PauseStatuses     []string `json:"pause_statuses"`
	EscalateGroup     string   `json:"escalate_group,omitempty"`
	EscalatePriority  string   `json:"escalate_priority,omitempty"`
}

func toPolicyView(p repo.SLAPolicyRow) policyView {
	pause := p.PauseStatuses
	if pause == nil {
		pause = []string{}
	}
	return policyView{
		ID: p.ID, Name: p.Name, Description: p.Description, Sort: p.Sort,
		IsActive: p.IsActive, Conditions: decoded(p.Conditions), Calendar: p.CalendarName,
		FirstResponseMins: p.FirstResponseMins, FirstFixMins: p.FirstFixMins,
		ResolutionMins: p.ResolutionMins, WarnPercent: p.WarnPercent,
		PauseStatuses: pause, EscalateGroup: p.EscalateGroup,
		EscalatePriority: p.EscalatePriority,
	}
}

type policyIDOut struct {
	ID   string `json:"id"`
	Name string `json:"name"`
}

type policyIn struct {
	Name                 string           `json:"name" jsonschema:"policy name (unique per tenant)"`
	Description          string           `json:"description,omitempty"`
	Sort                 int              `json:"sort,omitempty" jsonschema:"evaluation order, lowest wins first"`
	IsActive             *bool            `json:"is_active,omitempty"`
	Conditions           []map[string]any `json:"conditions,omitempty" jsonschema:"guard conditions, all must hold"`
	Calendar             string           `json:"calendar,omitempty" jsonschema:"calendar name; empty means 24x7"`
	FirstResponseMinutes *int             `json:"first_response_minutes,omitempty"`
	FirstFixMinutes      *int             `json:"first_fix_minutes,omitempty"`
	ResolutionMinutes    *int             `json:"resolution_minutes,omitempty"`
	WarnPercent          *int             `json:"warn_percent,omitempty" jsonschema:"breach warning threshold, 1..99, default 75"`
	PauseStatuses        []string         `json:"pause_statuses,omitempty" jsonschema:"extra status names that pause timers (pending category always pauses)"`
	EscalateGroup        string           `json:"escalate_group,omitempty" jsonschema:"group to reassign to on breach"`
	EscalatePriority     string           `json:"escalate_priority,omitempty" jsonschema:"priority to bump to on breach"`
}

type calendarsOut struct {
	Calendars []calendarView `json:"calendars"`
}

type calendarIDOut struct {
	ID   string `json:"id"`
	Name string `json:"name"`
}

// dayWindowIn mirrors the wire shape the SLA parser expects (HH:MM strings).
type dayWindowIn struct {
	Start string `json:"start" jsonschema:"HH:MM local time"`
	End   string `json:"end" jsonschema:"HH:MM local time"`
}

type calendarIn struct {
	Name        string                   `json:"name" jsonschema:"calendar name (unique per tenant)"`
	Description string                   `json:"description,omitempty"`
	Timezone    string                   `json:"timezone,omitempty" jsonschema:"IANA zone, default UTC"`
	Hours       map[string][]dayWindowIn `json:"hours" jsonschema:"lowercase weekday keys (mon…sun) to working windows; absent days are rest days"`
	Exceptions  []calendarExceptionIn    `json:"exceptions,omitempty"`
	IsActive    *bool                    `json:"is_active,omitempty"`
}

type calendarExceptionIn struct {
	Day   string         `json:"day" jsonschema:"YYYY-MM-DD"`
	Name  string         `json:"name,omitempty"`
	Kind  string         `json:"kind,omitempty" jsonschema:"off (default, holiday) or work (opened rest day)"`
	Hours map[string]any `json:"hours,omitempty" jsonschema:"DayHours-shaped weekday map for kind=work days"`
}

type calendarView struct {
	ID          string `json:"id"`
	Name        string `json:"name"`
	Description string `json:"description,omitempty"`
	Timezone    string `json:"timezone"`
	Hours       any    `json:"hours"`
	IsActive    bool   `json:"is_active"`
	Exceptions  any    `json:"exceptions"`
}

func toCalendarView(r repo.SLACalendarRow) calendarView {
	excs := []any{}
	for _, e := range r.Exceptions {
		item := map[string]any{"day": e.Day, "name": e.Name, "kind": e.Kind}
		if len(e.Hours) > 0 {
			item["hours"] = decoded(e.Hours)
		}
		excs = append(excs, item)
	}
	return calendarView{ID: r.ID, Name: r.Name, Description: r.Description,
		Timezone: r.Timezone, Hours: decoded(r.Hours), IsActive: r.IsActive,
		Exceptions: excs}
}
