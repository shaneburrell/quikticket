// Package catalog is the request catalog: browseable products with a JSON
// Schema intake form, entitlement checks, multi-item orders gated by the
// generic approval engine (entity_type='catalog_order'), and fulfillment that
// materialises child tickets (or draft changes) under a parent REQ ticket.
package catalog

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"math"
	"strings"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/shaneburrell/quikticket/internal/authz"
	"github.com/shaneburrell/quikticket/internal/change"
	"github.com/shaneburrell/quikticket/internal/clock"
	"github.com/shaneburrell/quikticket/internal/config"
	"github.com/shaneburrell/quikticket/internal/db"
	"github.com/shaneburrell/quikticket/internal/repo"
	"github.com/shaneburrell/quikticket/internal/tenant"
	"github.com/shaneburrell/quikticket/internal/tickets"
)

// Errors follow the house vocabulary: ErrDenied already carries "permission
// denied: requires X" via authz; these are the domain-specific refusals.
var (
	ErrNotFound = errors.New("catalog: not found")
	ErrState    = errors.New("catalog: invalid state")
	ErrInvalid  = errors.New("catalog: invalid input")
	ErrDenied   = errors.New("catalog: not entitled")
)

// Tickets is the slice of the tickets service the catalog needs — an
// interface so tests can watch exactly what fulfillment produces.
type Tickets interface {
	Create(ctx context.Context, in tickets.CreateInput) (repo.Ticket, error)
	AddLink(ctx context.Context, fromID, toID, kind string) error
	Transition(ctx context.Context, ref string, in tickets.TransitionInput) (repo.Ticket, tickets.TransitionView, error)
	Withdraw(ctx context.Context, ref, comment string) (repo.Ticket, error)
}

// Changes is the slice of the change service used by change-generating items.
type Changes interface {
	Create(ctx context.Context, in change.CreateInput) (repo.Change, error)
}

type Service struct {
	cfg     *config.Config
	pool    *pgxpool.Pool
	logger  *slog.Logger
	tickets Tickets
	changes Changes
	clock   clock.Clock
}

func New(cfg *config.Config, pool *pgxpool.Pool, logger *slog.Logger, ts Tickets, cs Changes) *Service {
	return &Service{cfg: cfg, pool: pool, logger: logger, tickets: ts, changes: cs, clock: clock.Real{}}
}

// WithClock swaps the service clock (tests); a nil clock restores the real one.
func (s *Service) WithClock(c clock.Clock) *Service {
	s.clock = c
	return s
}

func (s *Service) now() time.Time {
	if s.clock == nil {
		return clock.Real{}.Now()
	}
	return s.clock.Now()
}

func actorFrom(ctx context.Context) (tenant.Actor, error) {
	a, ok := tenant.FromContext(ctx)
	if !ok || a.TenantID == "" {
		return a, errors.New("catalog: actor required")
	}
	return a, nil
}

func (s *Service) repo(ctx context.Context) *repo.CatalogRoutes {
	return repo.NewCatalog(db.QuerierFrom(ctx, s.pool))
}

// --- categories & items (staff) ----------------------------------------------------

func (s *Service) UpsertCategory(ctx context.Context, name, desc, icon string, sort int) (string, error) {
	if err := authz.Require(ctx, authz.CatalogManage); err != nil {
		return "", err
	}
	a, err := actorFrom(ctx)
	if err != nil {
		return "", err
	}
	if strings.TrimSpace(name) == "" {
		return "", ErrInvalid
	}
	var id string
	err = db.RunInTenantTx(ctx, s.pool, a.TenantID, func(ctx context.Context, q db.Querier) error {
		var err error
		id, err = repo.NewCatalog(q).UpsertCategory(ctx, a.TenantID, name, desc, icon, sort)
		return err
	})
	return id, err
}

func (s *Service) DeleteCategory(ctx context.Context, id string) error {
	if err := authz.Require(ctx, authz.CatalogManage); err != nil {
		return err
	}
	a, err := actorFrom(ctx)
	if err != nil {
		return err
	}
	return db.RunInTenantTx(ctx, s.pool, a.TenantID, func(ctx context.Context, q db.Querier) error {
		return repo.NewCatalog(q).DeleteCategory(ctx, a.TenantID, id)
	})
}

// DeleteCategoryByName addresses a category the way the UI sees it.
func (s *Service) DeleteCategoryByName(ctx context.Context, name string) error {
	if err := authz.Require(ctx, authz.CatalogManage); err != nil {
		return err
	}
	a, err := actorFrom(ctx)
	if err != nil {
		return err
	}
	return db.RunInTenantTx(ctx, s.pool, a.TenantID, func(ctx context.Context, q db.Querier) error {
		id, err := repo.NewCatalog(q).GetCategoryByName(ctx, a.TenantID, name)
		if err != nil {
			return mapNotFound(err)
		}
		return repo.NewCatalog(q).DeleteCategory(ctx, a.TenantID, id)
	})
}

func (s *Service) ListCategories(ctx context.Context) ([]repo.CatalogCategory, error) {
	if err := authz.Require(ctx, authz.CatalogRead); err != nil {
		return nil, err
	}
	a, err := actorFrom(ctx)
	if err != nil {
		return nil, err
	}
	cs, err := s.repo(ctx).ListCategories(ctx, a.TenantID)
	if cs == nil {
		cs = []repo.CatalogCategory{}
	}
	return cs, err
}

type ItemInput struct {
	Category     string // name, resolved when present
	Description  string
	Icon         string
	FormSchema   json.RawMessage
	PriceCents   int64
	CostCenter   string
	Entitlements json.RawMessage
	Fulfillment  json.RawMessage
	Generates    string
	GenConfig    json.RawMessage
	ApprovalReq  *bool
	IsActive     *bool
}

func (s *Service) UpsertItem(ctx context.Context, name string, in ItemInput) (string, error) {
	if err := authz.Require(ctx, authz.CatalogManage); err != nil {
		return "", err
	}
	a, err := actorFrom(ctx)
	if err != nil {
		return "", err
	}
	if strings.TrimSpace(name) == "" {
		return "", ErrInvalid
	}
	if _, err := parseEntitlements(in.Entitlements); err != nil {
		return "", err
	}
	gen := orStr(in.Generates, "ticket")
	switch gen {
	case "", "ticket", "change":
	default:
		return "", fmt.Errorf("catalog: generates %q: %w", gen, ErrInvalid)
	}
	if len(in.FormSchema) > 0 {
		if err := validateSchemaShape(in.FormSchema); err != nil {
			return "", err
		}
	}
	var id string
	err = db.RunInTenantTx(ctx, s.pool, a.TenantID, func(ctx context.Context, q db.Querier) error {
		r := repo.NewCatalog(q)
		catID := ""
		if strings.TrimSpace(in.Category) != "" {
			c, err := r.GetCategoryByName(ctx, a.TenantID, in.Category)
			if err != nil {
				return fmt.Errorf("catalog: unknown category %q: %w", in.Category, ErrInvalid)
			}
			catID = c
		}
		item := repo.CatalogItem{
			Name: name, Description: in.Description, Icon: in.Icon,
			FormSchema: in.FormSchema, PriceCents: in.PriceCents, CostCenter: in.CostCenter,
			Entitlements: in.Entitlements, Fulfillment: in.Fulfillment,
			Generates: gen, GenConfig: in.GenConfig,
			ApprovalReq: in.ApprovalReq == nil || *in.ApprovalReq,
			IsActive:    in.IsActive == nil || *in.IsActive,
		}
		var err error
		id, err = r.UpsertItem(ctx, a.TenantID, item, catID)
		return err
	})
	return id, err
}

func (s *Service) DeleteItem(ctx context.Context, ref string) error {
	if err := authz.Require(ctx, authz.CatalogManage); err != nil {
		return err
	}
	a, err := actorFrom(ctx)
	if err != nil {
		return err
	}
	return db.RunInTenantTx(ctx, s.pool, a.TenantID, func(ctx context.Context, q db.Querier) error {
		r := repo.NewCatalog(q)
		it, err := r.GetItem(ctx, a.TenantID, ref)
		if err != nil {
			return mapNotFound(err)
		}
		return r.DeleteItem(ctx, a.TenantID, it.ID)
	})
}

// Browse is the shopper's view: active items, with Entitled telling the UI
// whether this actor may order each one.
type BrowseItem struct {
	repo.CatalogItem
	Entitled bool `json:"entitled"`
}

func (s *Service) Browse(ctx context.Context) ([]repo.CatalogCategory, []BrowseItem, error) {
	if err := authz.Require(ctx, authz.CatalogRead); err != nil {
		return nil, nil, err
	}
	a, err := actorFrom(ctx)
	if err != nil {
		return nil, nil, err
	}
	r := s.repo(ctx)
	cats, err := r.ListCategories(ctx, a.TenantID)
	if err != nil {
		return nil, nil, err
	}
	items, err := r.ListItems(ctx, a.TenantID, true)
	if err != nil {
		return nil, nil, err
	}
	groups := s.actorGroups(ctx, a)
	bi := make([]BrowseItem, 0, len(items))
	for _, it := range items {
		bi = append(bi, BrowseItem{CatalogItem: it, Entitled: entitled(it.Entitlements, a, groups)})
	}
	if cats == nil {
		cats = []repo.CatalogCategory{}
	}
	return cats, bi, nil
}

// --- ordering ---------------------------------------------------------------------

type OrderLine struct {
	Item     string          `json:"item"` // name or id
	Quantity int             `json:"quantity"`
	FormData json.RawMessage `json:"form_data"`
}

type OrderInput struct {
	Reason string      `json:"reason"`
	Items  []OrderLine `json:"items"`
}

// maxLineQuantity bounds one order line so price × quantity stays far from overflow.
const maxLineQuantity = 1000

func (s *Service) Order(ctx context.Context, in OrderInput) (repo.CatalogOrder, error) {
	if err := authz.Require(ctx, authz.CatalogOrder); err != nil {
		return repo.CatalogOrder{}, err
	}
	a, err := actorFrom(ctx)
	if err != nil {
		return repo.CatalogOrder{}, err
	}
	if len(in.Items) == 0 || len(in.Items) > 20 {
		return repo.CatalogOrder{}, fmt.Errorf("catalog: 1..20 lines per order: %w", ErrInvalid)
	}
	groups := s.actorGroups(ctx, a)

	var out repo.CatalogOrder
	err = db.RunInTenantTx(ctx, s.pool, a.TenantID, func(ctx context.Context, q db.Querier) error {
		r := repo.NewCatalog(q)
		number, err := r.NextOrderNumber(ctx, a.TenantID)
		if err != nil {
			return err
		}
		var cin repo.OrderInput
		cin.Number, cin.RequesterID, cin.Reason = number, a.UserID, in.Reason
		needApproval := false
		for _, line := range in.Items {
			it, err := r.GetItem(ctx, a.TenantID, line.Item)
			if err != nil {
				return fmt.Errorf("catalog: item %q: %w", line.Item, ErrNotFound)
			}
			if !it.IsActive {
				return fmt.Errorf("catalog: %s is retired: %w", it.Name, ErrState)
			}
			if !entitled(it.Entitlements, a, groups) {
				return fmt.Errorf("catalog: %s is not entitled to you: %w", it.Name, ErrDenied)
			}
			qty := line.Quantity
			if qty <= 0 {
				qty = 1
			}
			if qty > maxLineQuantity {
				return fmt.Errorf("catalog: %s quantity must be at most %d: %w", it.Name, maxLineQuantity, ErrInvalid)
			}
			if it.PriceCents > 0 && it.PriceCents > (math.MaxInt64-cin.CostCents)/int64(qty) {
				return fmt.Errorf("catalog: order total overflows: %w", ErrInvalid)
			}
			form := line.FormData
			if err := validateFormData(it.FormSchema, form); err != nil {
				return fmt.Errorf("catalog: %s: %w", it.Name, err)
			}
			tasks := stampTasks(it.Fulfillment)
			if it.ApprovalReq {
				needApproval = true
			}
			cin.CostCents += it.PriceCents * int64(qty)
			li := repo.OrderItemInput{ItemID: it.ID, Name: it.Name, Quantity: qty,
				FormData: orJSON(form, "{}"), Tasks: tasks}
			cin.Items = append(cin.Items, li)
		}
		cin.NeedApproval = needApproval
		orderID, err := r.CreateOrder(ctx, a.TenantID, cin)
		if err != nil {
			return err
		}
		if err := r.AuditOrder(ctx, a.TenantID, orderID, a.UserID, "created", nil); err != nil {
			return err
		}
		if needApproval {
			reqID, err := repo.NewChange(q).CreateApprovalRequest(ctx, a.TenantID, "catalog_order", orderID,
				truncateRunes(number+": "+first(in.Reason, first(cin.Items[0].Name, "request")), 120),
				"sequential", a.UserID, []repo.StepInput{{
					StepNo: 1, Label: "Manager approval", ApproverKind: "role", ApproverRef: "manager",
					Quorum: 1, DueMins: 24 * 60, EscalateRole: "admin",
				}})
			if err != nil {
				return err
			}
			_ = reqID
			// self-approval guard: a manager ordering on their own desk skips the step
			steps, err := repo.NewChange(q).StepsFor(ctx, a.TenantID, reqID)
			if err == nil && len(steps) == 1 && steps[0].State == "active" {
				if members, err := repo.NewChange(q).RoleMembers(ctx, a.TenantID, "manager"); err == nil &&
					len(members) == 1 && members[0] == a.UserID {
					if err := repo.NewChange(q).SkipStep(ctx, steps[0].ID, "requester is the only manager"); err != nil {
						return err
					}
					if state, err := repo.NewChange(q).ResolveStepAfterDecision(ctx, a.TenantID, reqID); err == nil &&
						state == "approved" {
						needApproval = false
						if o2, err := r.UpdateOrder(ctx, a.TenantID, orderID, map[string]any{"state": "fulfillment"}); err == nil {
							out = o2
						}
					}
				}
			}
		}
		if fresh, err := r.GetOrder(ctx, a.TenantID, orderID); err != nil {
			return err
		} else {
			out = fresh
		}
		out.Items = cinViews(cin.Items)
		if err := emitOrder(ctx, q, a.TenantID, out, "catalog.order_requested"); err != nil {
			return err
		}
		// Parent REQ before fulfillment. Creating it afterwards meant fulfill()
		// ran with an empty RequestTicketID (child tasks were never linked)
		// and the ticket was then left in awaiting_approval even when the
		// order had already been fulfilled.
		if s.tickets != nil {
			tkt, err := s.tickets.Create(ctx, tickets.CreateInput{
				Type:        "service_request",
				Title:       truncateRunes(first(in.Reason, "Catalog order "+number), 200),
				Description: orderSummary(number, cin.Items),
				Tags:        []string{"catalog", number},
				RequesterID: a.UserID,
				// The workflow graph has a dedicated state for exactly this
				// moment; parking the REQ in "new" left reject/cancel with
				// no legal edge to close it, so rejected requests leaked
				// live tickets onto the agent queue. The instant path moves
				// it off this state once fulfillment has run.
				Status: "awaiting_approval",
			})
			if err != nil {
				s.logger.Warn("catalog: parent request ticket failed", "order", number, "err", err)
			} else if err := r.SetOrderTicket(ctx, a.TenantID, orderID, tkt.ID); err != nil {
				return err
			} else {
				out.RequestTicketID = tkt.ID
				out.RequestTicketNum = tkt.Number
			}
		}
		if !needApproval && out.State == "fulfillment" {
			// instant path: no approval was needed (or the sole manager skipped
			// it) — stamp the child work now, against the parent we just attached
			if err := s.fulfill(ctx, q, a, out); err != nil {
				return err
			}
			if fresh, err := r.GetOrder(ctx, a.TenantID, orderID); err == nil {
				fresh.Items = out.Items
				out = fresh
			}
			// Same edge Decide uses ("Approve and proceed" → in_progress).
			// The work is already underway or done; leaving the REQ in
			// awaiting_approval parks a fulfilled order on the approval queue.
			s.moveRequestTicket(ctx, out, tickets.TransitionInput{
				To:      "in_progress",
				Comment: "Order " + out.Number + " proceeded without waiting for approval.",
			})
		}
		return nil
	})
	return out, err
}

func (s *Service) Get(ctx context.Context, ref string) (repo.CatalogOrder, error) {
	if err := authz.Require(ctx, authz.CatalogRead); err != nil {
		return repo.CatalogOrder{}, err
	}
	a, err := actorFrom(ctx)
	if err != nil {
		return repo.CatalogOrder{}, err
	}
	return s.orderVisible(ctx, a, ref)
}

// Pending tells whether the signed-in user still owes a decision on the order.
func (s *Service) Audit(ctx context.Context, ref string) ([]repo.CatalogAuditRow, error) {
	if err := authz.Require(ctx, authz.CatalogRead); err != nil {
		return nil, err
	}
	a, err := actorFrom(ctx)
	if err != nil {
		return nil, err
	}
	o, err := s.orderVisible(ctx, a, ref)
	if err != nil {
		return nil, err
	}
	rows, err := s.repo(ctx).OrderAudit(ctx, a.TenantID, o.ID)
	if rows == nil {
		rows = []repo.CatalogAuditRow{}
	}
	return rows, err
}

type OrderFilter struct {
	State string
	Mine  bool
	Limit int
	Offst int
}

func (s *Service) Search(ctx context.Context, f OrderFilter) ([]repo.CatalogOrder, int, error) {
	if err := authz.Require(ctx, authz.CatalogRead); err != nil {
		return nil, 0, err
	}
	a, err := actorFrom(ctx)
	if err != nil {
		return nil, 0, err
	}
	rf := repo.OrderFilter{State: f.State, Limit: clamp(f.Limit, 1, 100, 25), Offset: max(f.Offst, 0)}
	// requesters only ever see their own orders
	if !authz.Can(ctx, authz.CatalogManage) || f.Mine {
		rf.Requester = a.UserID
	}
	return s.repo(ctx).SearchOrders(ctx, a.TenantID, rf)
}

// orderVisible loads one order under the same requester scope Search uses.
// Without catalog:manage the caller only sees their own. Hiding someone
// else's order is not-found, not a 403, so a probe cannot tell a missing
// number from an order they are not allowed to read. Audit uses this too:
// history for an order Get would hide is history they must not see.
func (s *Service) orderVisible(ctx context.Context, a tenant.Actor, ref string) (repo.CatalogOrder, error) {
	o, err := s.repo(ctx).GetOrder(ctx, a.TenantID, ref)
	if err != nil {
		return repo.CatalogOrder{}, mapNotFound(err)
	}
	if !authz.Can(ctx, authz.CatalogManage) && o.RequesterID != a.UserID {
		return repo.CatalogOrder{}, ErrNotFound
	}
	return o, nil
}

// Decide records the manager's verdict on a pending order (candidate-gated,
// like change approvals) and, on approval, runs fulfillment in this tx.
func (s *Service) Decide(ctx context.Context, ref string, approve bool, comment string) (repo.CatalogOrder, string, error) {
	if err := authz.Require(ctx, authz.CatalogRead); err != nil {
		return repo.CatalogOrder{}, "", err
	}
	a, err := actorFrom(ctx)
	if err != nil {
		return repo.CatalogOrder{}, "", err
	}
	var out repo.CatalogOrder
	var outcome string
	err = db.RunInTenantTx(ctx, s.pool, a.TenantID, func(ctx context.Context, q db.Querier) error {
		r := repo.NewCatalog(q)
		ar := repo.NewChange(q)
		// Pin the order before anything reads it: two concurrent decisions
		// used to both pass the state guard, and the loser then replayed the
		// winner's outcome — including a second fulfillment. The lock comes
		// first so the read below sees the committed state of whoever locked
		// before us.
		if err := r.LockOrder(ctx, a.TenantID, ref); err != nil {
			return mapNotFound(err)
		}
		o, err := r.GetOrder(ctx, a.TenantID, ref)
		if err != nil {
			return mapNotFound(err)
		}
		if o.State != "pending_approval" {
			return fmt.Errorf("catalog: %s is %s, not awaiting approval: %w", o.Number, o.State, ErrState)
		}
		// An order is only approvable while its parent request is still
		// alive. Measured: withdrawing the REQ ticket directly (or closing
		// it as staff) left the order pending, and approving it anyway
		// fulfilled the order — task tickets spawned for a request its
		// owner had withdrawn. Rejection stays allowed: closing the order
		// is the honest cleanup for a request that no longer stands.
		if approve && o.RequestTicketID != "" {
			tkt, terr := repo.NewTickets(q).GetTicket(ctx, a.TenantID, o.RequestTicketID, "")
			if terr == nil && tkt.Status == "closed" {
				return fmt.Errorf("catalog: %s's request %s was closed without cancelling the order: %w",
					o.Number, tkt.Number, ErrState)
			}
			if terr != nil && !errors.Is(terr, repo.ErrTicketNotFound) {
				return terr
			}
		}
		req, err := ar.ActiveApprovalFor(ctx, a.TenantID, "catalog_order", o.ID)
		if err != nil {
			return fmt.Errorf("catalog: %s has no live approval: %w", o.Number, ErrState)
		}
		var stepID string
		for _, st := range req.Steps {
			if st.State == "active" {
				stepID = st.ID
				break
			}
		}
		if stepID == "" {
			return fmt.Errorf("catalog: no active step: %w", ErrState)
		}
		ok, err := ar.IsCandidate(ctx, a.TenantID, stepID, a.UserID)
		if err != nil {
			return err
		}
		if !ok {
			return fmt.Errorf("catalog: this approval belongs to another approver: %w", repo.ErrNotCandidate)
		}
		// Self-approval guard, matching change.Decide: the requester may
		// approve only a step on which they are the sole candidate. Admins
		// may override.
		if approve && req.RequestedBy == a.UserID && !authz.Can(ctx, authz.AdminAll) {
			var step repo.ApprovalStep
			for _, st := range req.Steps {
				if st.State == "active" {
					step = st
					break
				}
			}
			cands, err := catalogCandidates(ctx, ar, a.TenantID, step)
			if err != nil {
				return err
			}
			for _, cand := range cands {
				if cand != a.UserID {
					return fmt.Errorf("catalog: the requester cannot approve their own order while other approvers are eligible: %w",
						repo.ErrNotCandidate)
				}
			}
		}
		decision := "rejected"
		if approve {
			decision = "approved"
		}
		if err := ar.RecordDecision(ctx, a.TenantID, stepID, a.UserID, decision, comment); err != nil {
			return err
		}
		state, err := ar.ResolveStepAfterDecision(ctx, a.TenantID, req.ID)
		if err != nil {
			return err
		}
		outcome = state
		switch state {
		case "approved":
			o, err = r.UpdateOrder(ctx, a.TenantID, o.ID, map[string]any{"state": "fulfillment", "approved_at": s.now()})
			if err != nil {
				return err
			}
			// Move the parent request along its own workflow before the
			// fulfilment paperwork: the graph labels this edge "Approve and
			// proceed" for exactly this moment.
			s.moveRequestTicket(ctx, o, tickets.TransitionInput{
				To:      "in_progress",
				Comment: strings.TrimSpace("Order " + o.Number + " approved. " + comment),
			})
			if err := r.AuditOrder(ctx, a.TenantID, o.ID, a.UserID, "approved", jsonRaw(map[string]any{"comment": comment})); err != nil {
				return err
			}
			if err := emitOrderTo(ctx, q, a.TenantID, o, "catalog.order_approved", []string{o.RequesterID}); err != nil {
				return err
			}
			if err := s.fulfill(ctx, q, a, o); err != nil {
				return err
			}
			out, err = r.GetOrder(ctx, a.TenantID, o.ID)
			return err
		case "rejected":
			o, err = r.UpdateOrder(ctx, a.TenantID, o.ID, map[string]any{"state": "rejected"})
			if err != nil {
				return err
			}
			s.moveRequestTicket(ctx, o, tickets.TransitionInput{
				To:      "closed",
				Comment: strings.TrimSpace("Order " + o.Number + " rejected. " + comment),
			})
			if err := r.AuditOrder(ctx, a.TenantID, o.ID, a.UserID, "rejected", jsonRaw(map[string]any{"comment": comment})); err != nil {
				return err
			}
			out = o
			return emitOrderTo(ctx, q, a.TenantID, o, "catalog.order_rejected", []string{o.RequesterID})
		}
		// still pending (quorum not met — single step today, defensive anyway)
		out = o
		return nil
	})
	return out, outcome, err
}

func catalogCandidates(ctx context.Context, r *repo.ChangeRoutes, tenantID string, st repo.ApprovalStep) ([]string, error) {
	if st.ApproverKind == "user" {
		return []string{st.ApproverRef}, nil
	}
	return r.RoleMembers(ctx, tenantID, st.ApproverRef)
}

// moveRequestTicket walks the parent request ticket along its own workflow
// when the order decides. Ticket bookkeeping is subordinate to the order
// decision: if the ticket cannot move (already closed by hand, say) the
// decision stands and the failure is logged, never swallowed silently.
func (s *Service) moveRequestTicket(ctx context.Context, o repo.CatalogOrder, in tickets.TransitionInput) {
	if s.tickets == nil || o.RequestTicketID == "" {
		return
	}
	// The orderer is often a requester, who may place the order but does not
	// hold tickets:transition. The move is the order's paperwork, not a
	// general ticket edit, so it runs with the bookkeeping grant.
	if _, _, err := s.tickets.Transition(withRequestBookkeeping(ctx), o.RequestTicketID, in); err != nil {
		s.logger.Warn("catalog: request ticket move failed", "order", o.Number, "to", in.To, "err", err)
	}
}

// closeRequestTicket retires the parent REQ when its order is cancelled.
// Staff close an awaiting_approval request through the Reject edge; the
// requester uses Withdraw, because they have no tickets:transition. An order
// cancelled from fulfillment has usually already moved that ticket to
// in_progress, which has no edge to closed — Fulfil (it requires an
// assignee) then Close is the shipped path onto a final status.
func (s *Service) closeRequestTicket(ctx context.Context, o repo.CatalogOrder, comment string) {
	if s.tickets == nil || o.RequestTicketID == "" {
		return
	}
	var err error
	if authz.Can(ctx, authz.TicketsTransition) {
		_, _, err = s.tickets.Transition(ctx, o.RequestTicketID, tickets.TransitionInput{To: "closed", Comment: comment})
	} else {
		_, err = s.tickets.Withdraw(ctx, o.RequestTicketID, comment)
	}
	if err == nil {
		return
	}
	who := o.RequesterID
	if who == "" {
		if a, aerr := actorFrom(ctx); aerr == nil {
			who = a.UserID
		}
	}
	bctx := withRequestBookkeeping(ctx)
	if _, _, err = s.tickets.Transition(bctx, o.RequestTicketID, tickets.TransitionInput{
		To:      "resolved",
		Comment: comment,
		Fields:  map[string]any{"assignee_id": who},
	}); err != nil {
		s.logger.Warn("catalog: request ticket cancel-close failed", "order", o.Number, "err", err)
		return
	}
	if _, _, err = s.tickets.Transition(bctx, o.RequestTicketID, tickets.TransitionInput{
		To: "closed", Comment: comment,
	}); err != nil {
		s.logger.Warn("catalog: request ticket cancel-close failed", "order", o.Number, "err", err)
	}
}

// withRequestBookkeeping returns a context that can link and transition the
// order's own request ticket. Placing an order only requires catalog:order;
// the requester role does not hold tickets:update, tickets:transition, or
// tickets:assign (the Fulfil edge demands an assignee), and a catalog:order
// token's scopes would keep a widened permission list from applying. The
// actor is unchanged. Callers must use the result only for that order's
// paperwork, never for an arbitrary ticket.
func withRequestBookkeeping(ctx context.Context) context.Context {
	need := []string{authz.TicketsUpdate, authz.TicketsTransition, authz.TicketsAssign}
	if authz.Can(ctx, need[0]) && authz.Can(ctx, need[1]) && authz.Can(ctx, need[2]) {
		return ctx
	}
	g, ok := authz.GrantFrom(ctx)
	if !ok {
		return ctx
	}
	perms := make([]string, len(g.Permissions), len(g.Permissions)+len(need))
	copy(perms, g.Permissions)
	for _, p := range need {
		if !g.Allows(p) {
			perms = append(perms, p)
		}
	}
	g.Permissions = perms
	g.Scopes = nil
	return authz.WithGrant(ctx, g)
}

// Cancel is the requester's way out of a pending order.
func (s *Service) Cancel(ctx context.Context, ref string) (repo.CatalogOrder, error) {
	if err := authz.Require(ctx, authz.CatalogOrder); err != nil {
		return repo.CatalogOrder{}, err
	}
	a, err := actorFrom(ctx)
	if err != nil {
		return repo.CatalogOrder{}, err
	}
	var out repo.CatalogOrder
	err = db.RunInTenantTx(ctx, s.pool, a.TenantID, func(ctx context.Context, q db.Querier) error {
		r := repo.NewCatalog(q)
		if err := r.LockOrder(ctx, a.TenantID, ref); err != nil {
			return mapNotFound(err)
		}
		o, err := r.GetOrder(ctx, a.TenantID, ref)
		if err != nil {
			return mapNotFound(err)
		}
		preState := o.State
		if o.RequesterID != a.UserID && !authz.Can(ctx, authz.CatalogManage) {
			return fmt.Errorf("catalog: only the requester may cancel: %w", ErrDenied)
		}
		if o.State != "pending_approval" && o.State != "fulfillment" {
			return fmt.Errorf("catalog: %s is %s: %w", o.Number, o.State, ErrState)
		}
		if err := repo.NewChange(q).CancelApprovalsFor(ctx, a.TenantID, "catalog_order", o.ID); err != nil {
			return err
		}
		out, err = r.UpdateOrder(ctx, a.TenantID, o.ID, map[string]any{"state": "cancelled"})
		if err != nil {
			return err
		}
		if err := r.AuditOrder(ctx, a.TenantID, o.ID, a.UserID, "cancelled", nil); err != nil {
			return err
		}
		// The parent request ticket must not outlive the order that made it.
		// Pending orders are still awaiting_approval (staff reject, requester
		// withdraws). Fulfillment has usually already walked that ticket to
		// in_progress, which has no straight edge to closed.
		if (preState == "pending_approval" || preState == "fulfillment") && o.RequestTicketID != "" && s.tickets != nil {
			s.closeRequestTicket(ctx, o, "Order "+o.Number+" cancelled.")
		}
		return nil
	})
	return out, err
}

// --- fulfillment -------------------------------------------------------------------

// fulfill materialises each line: child tickets per stamped task (linked to
// the parent REQ), or a draft change from the model when configured and the
// requester may raise changes. generates is exclusive — a line that opened a
// change does not also open a ticket. Runs inside the approval transaction.
func (s *Service) fulfill(ctx context.Context, q db.Querier, a tenant.Actor, o repo.CatalogOrder) error {
	r := repo.NewCatalog(q)
	items, err := r.OrderItems(ctx, a.TenantID, o.ID)
	if err != nil {
		return err
	}
	mgrs, _ := r.ManagerUsers(ctx, a.TenantID)
	var childTickets []string
	for i, li := range items {
		item, ierr := r.GetItem(ctx, a.TenantID, first(li.ItemID, li.ItemName, ""))
		gen := "ticket"
		var genCfg json.RawMessage
		if ierr == nil {
			gen = item.Generates
			genCfg = item.GenConfig
		}
		var tasks []map[string]any
		_ = json.Unmarshal(li.Tasks, &tasks)
		if len(tasks) == 0 {
			tasks = []map[string]any{{"desc": "Fulfil: " + li.ItemName, "done": false}}
		}
		for j := range tasks {
			desc, _ := tasks[j]["desc"].(string)
			ticketID := ""
			// A successful change is the whole fulfillment for this task.
			// Ticket creation is the fallback only when generation was
			// attempted and failed (cerr != nil), or when the line does not
			// generate a change at all.
			changeCreated := false
			if gen == "change" && s.changes != nil {
				if num, cerr := s.createDraftChange(ctx, a, genCfg, o, li, desc); cerr == nil {
					tasks[j]["change"] = num
					changeCreated = true
				} else {
					s.logger.Warn("catalog: change generation failed, ticket fallback", "err", cerr)
				}
			}
			if changeCreated {
				continue
			}
			if s.tickets == nil {
				return fmt.Errorf("catalog: ticket service unavailable for %q: %w", li.ItemName, ErrState)
			}
			title := fmt.Sprintf("%s: %s (%s)", o.Number, first(desc, li.ItemName, "fulfil"), li.ItemName)
			if len(tasks) > 1 {
				title = fmt.Sprintf("%s task %d/%d: %s", o.Number, j+1, len(tasks), first(desc, li.ItemName, "fulfil"))
			}
			// The child belongs to whoever ordered, not to the approving
			// manager running fulfill from Decide; naming another user as
			// requester needs tickets:assign, hence the bookkeeping grant.
			tkt, terr := s.tickets.Create(withRequestBookkeeping(ctx), tickets.CreateInput{
				Type:        orStr(genConfigStr(genCfg, "ticket_type"), "service_request"),
				Title:       truncateRunes(title, 200),
				Description: fmt.Sprintf("Fulfils %s line %d (%s x%d).\nRequester reason: %s\nForm: %s", o.Number, i+1, li.ItemName, li.Quantity, o.Reason, string(li.FormData)),
				Tags:        []string{"catalog", o.Number},
				RequesterID: first(o.RequesterID, a.UserID),
			})
			if terr != nil {
				s.logger.Warn("catalog: child ticket failed", "order", o.Number, "line", li.ItemName, "err", terr)
				return fmt.Errorf("catalog: create child ticket for %q: %w", li.ItemName, terr)
			}
			ticketID = tkt.ID
			childTickets = append(childTickets, tkt.Number)
			if o.RequestTicketID != "" {
				if err := s.tickets.AddLink(withRequestBookkeeping(ctx), o.RequestTicketID, tkt.ID, "parent_of"); err != nil {
					s.logger.Warn("catalog: link child failed", "order", o.Number, "line", li.ItemName, "err", err)
					return fmt.Errorf("catalog: link child ticket for %q: %w", li.ItemName, err)
				}
			}
			if ticketID != "" {
				tasks[j]["ticket"] = ticketID
			}
		}
		raw, _ := json.Marshal(tasks)
		if err := r.StampItemTasks(ctx, a.TenantID, li.ID, raw, "fulfilled"); err != nil {
			return err
		}
	}
	updates := map[string]any{"state": "fulfilled", "fulfilled_at": s.now()}
	if _, err := r.UpdateOrder(ctx, a.TenantID, o.ID, updates); err != nil {
		return err
	}
	if err := r.AuditOrder(ctx, a.TenantID, o.ID, a.UserID, "fulfilled", jsonRaw(map[string]any{"children": childTickets})); err != nil {
		return err
	}
	return emitOrderTo(ctx, q, a.TenantID, o, "catalog.order_fulfilled",
		dedupeIDs(append([]string{o.RequesterID}, mgrs...)))
}

func (s *Service) createDraftChange(ctx context.Context, a tenant.Actor, cfg json.RawMessage, o repo.CatalogOrder, li repo.CatalogOrderItem, task string) (string, error) {
	model := genConfigStr(cfg, "change_model")
	if model == "" {
		return "", ErrInvalid
	}
	// The change service defaults risk to moderate, which a low-capped
	// standard model rejects; low fits under every cap.
	c, err := s.changes.Create(ctx, change.CreateInput{
		ShortDescription: fmt.Sprintf("%s: %s", o.Number, truncateRunes(first(task, li.ItemName, "change"), 120)),
		Description:      fmt.Sprintf("Generated from catalog order %s (reason: %s)", o.Number, o.Reason),
		Kind:             "standard",
		Risk:             "low",
		Model:            model,
	})
	if err != nil {
		return "", err
	}
	return c.Number, nil
}

// --- helpers ----------------------------------------------------------------------

// actorGroups returns the actor's group names; on error it returns nil, so
// group entitlements deny rather than widen.
func (s *Service) actorGroups(ctx context.Context, a tenant.Actor) []string {
	groups, err := s.repo(ctx).UserGroupNames(ctx, a.TenantID, a.UserID)
	if err != nil {
		return nil
	}
	return groups
}

type entitlementEntry struct {
	Kind string `json:"kind"`
	Ref  string `json:"ref"`
}

// parseEntitlements validates the persisted contract. Missing, null, or an
// empty array means everyone; every non-empty value must be an array of known
// entitlement objects. Callers evaluating stored data treat any error as a
// denial, while UpsertItem rejects the malformed value before it reaches DB.
func parseEntitlements(raw json.RawMessage) ([]entitlementEntry, error) {
	text := strings.TrimSpace(string(raw))
	if text == "" || text == "null" {
		return nil, nil
	}
	if !strings.HasPrefix(text, "[") {
		return nil, fmt.Errorf("catalog: entitlements must be a JSON array: %w", ErrInvalid)
	}
	var ents []entitlementEntry
	if err := json.Unmarshal(raw, &ents); err != nil {
		return nil, fmt.Errorf("catalog: entitlements must be a JSON array: %w", ErrInvalid)
	}
	for i := range ents {
		ents[i].Kind = strings.ToLower(strings.TrimSpace(ents[i].Kind))
		ents[i].Ref = strings.TrimSpace(ents[i].Ref)
		switch ents[i].Kind {
		case "role", "group":
			if ents[i].Ref == "" {
				return nil, fmt.Errorf("catalog: entitlement %d requires ref: %w", i, ErrInvalid)
			}
		case "manager":
		default:
			return nil, fmt.Errorf("catalog: entitlement %d has unknown kind %q: %w", i, ents[i].Kind, ErrInvalid)
		}
	}
	return ents, nil
}

// entitled: empty list = everyone; role/group/manager entries OR together.
// "manager" kind means the actor holds manager or admin. Malformed persisted
// data denies everyone rather than accidentally widening access.
func entitled(raw json.RawMessage, a tenant.Actor, groups []string) bool {
	ents, err := parseEntitlements(raw)
	if err != nil {
		return false
	}
	if len(ents) == 0 {
		return true
	}
	for _, e := range ents {
		switch e.Kind {
		case "role":
			if strings.EqualFold(a.Role, e.Ref) {
				return true
			}
		case "group":
			for _, g := range groups {
				if strings.EqualFold(g, e.Ref) {
					return true
				}
			}
		case "manager":
			if a.Role == "manager" || a.Role == "admin" {
				return true
			}
		}
	}
	return false
}

// validateFormData enforces the JSON Schema subset the catalog supports:
// object with typed properties, required list, string enums.
func validateFormData(schema, data json.RawMessage) error {
	if len(schema) == 0 || string(schema) == "{}" {
		return nil
	}
	var s struct {
		Type       string                     `json:"type"`
		Properties map[string]json.RawMessage `json:"properties"`
		Required   []string                   `json:"required"`
	}
	if err := json.Unmarshal(schema, &s); err != nil {
		return fmt.Errorf("bad form schema: %w", ErrInvalid)
	}
	var values map[string]any
	if len(data) == 0 {
		values = map[string]any{}
	} else if err := json.Unmarshal(data, &values); err != nil {
		return fmt.Errorf("form data must be an object: %w", ErrInvalid)
	}
	for _, req := range s.Required {
		v, ok := values[req]
		if !ok || v == nil || v == "" {
			return fmt.Errorf("field %q is required: %w", req, ErrInvalid)
		}
	}
	for name, rawProp := range s.Properties {
		v, present := values[name]
		if !present || v == nil {
			continue
		}
		var prop struct {
			Type string   `json:"type"`
			Enum []string `json:"enum"`
		}
		_ = json.Unmarshal(rawProp, &prop)
		switch prop.Type {
		case "string", "":
			sv, ok := v.(string)
			if !ok {
				return fmt.Errorf("field %q must be a string: %w", name, ErrInvalid)
			}
			if len(prop.Enum) > 0 {
				found := false
				for _, e := range prop.Enum {
					if e == sv {
						found = true
					}
				}
				if !found {
					return fmt.Errorf("field %q must be one of %s: %w", name, strings.Join(prop.Enum, ", "), ErrInvalid)
				}
			}
		case "number", "integer":
			if _, ok := v.(float64); !ok {
				return fmt.Errorf("field %q must be a number: %w", name, ErrInvalid)
			}
		case "boolean":
			if _, ok := v.(bool); !ok {
				return fmt.Errorf("field %q must be a boolean: %w", name, ErrInvalid)
			}
		case "array":
			if _, ok := v.([]any); !ok {
				return fmt.Errorf("field %q must be an array: %w", name, ErrInvalid)
			}
		}
	}
	return nil
}

func validateSchemaShape(raw json.RawMessage) error {
	var m map[string]any
	if err := json.Unmarshal(raw, &m); err != nil {
		return fmt.Errorf("catalog: form_schema must be a JSON object: %w", ErrInvalid)
	}
	if t, ok := m["type"].(string); ok && t != "object" {
		return fmt.Errorf("catalog: form_schema type must be object: %w", ErrInvalid)
	}
	return nil
}

// stampTasks converts the item's fulfillment template [{desc, group?, due_hours?}]
// into per-order tasks [{desc, done:false}].
func stampTasks(raw json.RawMessage) json.RawMessage {
	var tpl []struct {
		Desc string `json:"desc"`
	}
	if err := json.Unmarshal(raw, &tpl); err != nil || len(tpl) == 0 {
		return json.RawMessage("[]")
	}
	out := make([]map[string]any, 0, len(tpl))
	for _, t := range tpl {
		out = append(out, map[string]any{"desc": t.Desc, "done": false})
	}
	b, _ := json.Marshal(out)
	return b
}

func genConfigStr(cfg json.RawMessage, key string) string {
	var m map[string]any
	if err := json.Unmarshal(cfg, &m); err != nil {
		return ""
	}
	if v, ok := m[key].(string); ok {
		return v
	}
	return ""
}

func orderSummary(number string, items []repo.OrderItemInput) string {
	var b strings.Builder
	fmt.Fprintf(&b, "Catalog order %s\n", number)
	for _, li := range items {
		fmt.Fprintf(&b, "- %s x%d  %s\n", li.Name, li.Quantity, string(orJSON(li.FormData, "{}")))
	}
	return b.String()
}

func cinViews(items []repo.OrderItemInput) []repo.CatalogOrderItem {
	out := make([]repo.CatalogOrderItem, 0, len(items))
	for _, li := range items {
		out = append(out, repo.CatalogOrderItem{ItemID: li.ItemID, ItemName: li.Name,
			Quantity: li.Quantity, FormData: li.FormData, Tasks: li.Tasks, State: "open"})
	}
	return out
}

func emitOrder(ctx context.Context, q db.Querier, tenantID string, o repo.CatalogOrder, event string) error {
	mgrs, _ := repo.NewCatalog(q).ManagerUsers(ctx, tenantID)
	return emitOrderTo(ctx, q, tenantID, o, event, mgrs)
}

func emitOrderTo(ctx context.Context, q db.Querier, tenantID string, o repo.CatalogOrder, event string, recips []string) error {
	if recips == nil {
		recips = []string{}
	}
	if len(recips) == 0 {
		recips = []string{}
	}
	payload, _ := json.Marshal(map[string]any{
		"order_id":   o.ID,
		"number":     o.Number,
		"title":      first(o.Reason, o.Number, "catalog order"),
		"detail":     fmt.Sprintf("%d line(s), cost %d", len(o.Items), o.CostCents),
		"recipients": recips,
	})
	return repo.NewCatalog(q).AppendOrderOutbox(ctx, tenantID, o.ID, event, payload)
}

func mapNotFound(err error) error {
	if errors.Is(err, repo.ErrCatalogNotFound) || db.IsNotFound(err) {
		return ErrNotFound
	}
	return err
}

func first(vals ...string) string {
	for _, v := range vals {
		if strings.TrimSpace(v) != "" {
			return v
		}
	}
	return ""
}

func orStr(v, def string) string {
	return first(v, def)
}

func orJSON(v json.RawMessage, def string) json.RawMessage {
	if len(v) == 0 || string(v) == "null" {
		return json.RawMessage(def)
	}
	return v
}

func jsonRaw(v any) json.RawMessage {
	b, _ := json.Marshal(v)
	return b
}

func dedupeIDs(in []string) []string {
	seen := map[string]bool{}
	var out []string
	for _, s := range in {
		if s != "" && !seen[s] {
			seen[s] = true
			out = append(out, s)
		}
	}
	return out
}

func clamp(v, lo, hi, def int) int {
	if v <= 0 {
		return def
	}
	return min(max(v, lo), hi)
}

func truncateRunes(s string, n int) string {
	r := []rune(s)
	if len(r) <= n {
		return s
	}
	return string(r[:n-1]) + "…"
}
