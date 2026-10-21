// Package onboarding answers one question for the person standing at the
// front of a fresh tenant: "what is left to set up?" The checklist is
// derived from live counts on every call — there is no completion flag to
// forget to flip, so the answer cannot go stale or lie.
package onboarding

import (
	"context"
	"strconv"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/shaneburrell/quikticket/internal/authz"
	"github.com/shaneburrell/quikticket/internal/repo"
	"github.com/shaneburrell/quikticket/internal/tenant"
)

// Service builds onboarding checklists.
type Service struct{ pool *pgxpool.Pool }

// New wires the onboarding service onto the shared pool.
func New(pool *pgxpool.Pool) *Service { return &Service{pool: pool} }

// Item is one checklist line: what it is, whether reality says it is done,
// and where in the product to go do it.
type Item struct {
	Key      string `json:"key"`
	Label    string `json:"label"`
	Done     bool   `json:"done"`
	Optional bool   `json:"optional"`
	Detail   string `json:"detail"`
	Route    string `json:"route,omitempty"`
}

// Status is the wizard's whole payload.
type Status struct {
	Tenant   string `json:"tenant"`
	Items    []Item `json:"items"`
	Complete bool   `json:"complete"`
}

// Status derives the checklist for the caller's tenant. Gated like the
// invite flow (user:invite): onboarding is what the person who brings
// others in does, and the payload is counts and flags — no row contents.
func (s *Service) Status(ctx context.Context) (*Status, error) {
	a, ok := tenant.FromContext(ctx)
	if !ok {
		return nil, authz.ErrDenied{}
	}
	if err := authz.Require(ctx, authz.UserInvite); err != nil {
		return nil, err
	}
	raw, err := repo.NewOnboard(s.pool).Status(ctx, a.TenantID)
	if err != nil {
		return nil, err
	}
	c := raw.Counts
	items := []Item{
		{Key: "people", Label: "Invite the team", Done: c["members"] > 1 || c["pending_invites"] > 0,
			Detail: memberDetail(c), Route: "/onboarding"},
		{Key: "queues", Label: "Create at least one routing group or queue", Done: c["groups"] > 0,
			Detail: plural(c["groups"], "routing group") + " configured", Route: "/admin"},
		{Key: "sla", Label: "Set up SLA calendars and policies", Done: c["calendars"] > 0 && c["policies"] > 0,
			Detail: plural(c["calendars"], "calendar") + ", " + plural(c["policies"], "policy"), Route: "/sla"},
		{Key: "catalog", Label: "Publish a service catalog item", Optional: true, Done: c["catalog_items"] > 0,
			Detail: plural(c["catalog_items"], "catalog item"), Route: "/catalog"},
		{Key: "knowledge", Label: "Publish a knowledge article", Optional: true, Done: c["kb_articles"] > 0,
			Detail: plural(c["kb_articles"], "published article"), Route: "/kb"},
		{Key: "oncall", Label: "Schedule on-call coverage", Optional: true, Done: c["on_call_shifts"] > 0,
			Detail: plural(c["on_call_shifts"], "shift"), Route: "/oncall"},
	}
	complete := true
	for _, it := range items {
		if !it.Optional && !it.Done {
			complete = false
		}
	}
	return &Status{Tenant: raw.TenantName, Items: items, Complete: complete}, nil
}

func memberDetail(c map[string]int) string {
	d := plural(c["members"], "member")
	if c["pending_invites"] > 0 {
		d += ", " + plural(c["pending_invites"], "pending invite")
	}
	return d
}

func plural(n int, word string) string {
	if n == 1 {
		return "1 " + word
	}
	return strconv.Itoa(n) + " " + word + "s"
}
