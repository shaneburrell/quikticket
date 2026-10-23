package tickets

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"path"
	"regexp"
	"strings"
	"sync"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/shaneburrell/quikticket/internal/audit"
	"github.com/shaneburrell/quikticket/internal/authz"
	"github.com/shaneburrell/quikticket/internal/clock"
	"github.com/shaneburrell/quikticket/internal/config"
	"github.com/shaneburrell/quikticket/internal/db"
	"github.com/shaneburrell/quikticket/internal/repo"
	"github.com/shaneburrell/quikticket/internal/storage"
	"github.com/shaneburrell/quikticket/internal/tenant"
)

// Domain errors. The HTTP layer maps these to problem+json codes and the MCP layer
// renders them as tool errors, so both surfaces say the same thing.
var (
	ErrNotFound          = errors.New("ticket not found")
	ErrInvalid           = errors.New("invalid request")
	ErrTransition        = errors.New("transition not allowed")
	ErrVersionConflict   = errors.New("ticket was modified by someone else")
	ErrCollisionDetected = errors.New("another reply was posted while you were composing")
	ErrClosed            = errors.New("ticket is closed")
	ErrNoStorage         = errors.New("attachments are not configured")
)

// MaxTitleLength matches the check constraint in the migration; both exist because the
// API message should be friendlier than a constraint violation.
const MaxTitleLength = 300

// MaxCommentBytes bounds a comment so one writer cannot bloat a ticket
// beyond what any human would type; 64 KiB is generous and enforceable.
const MaxCommentBytes = 64 << 10

// MaxDescriptionBytes caps the opening description at the same size as a comment.
const MaxDescriptionBytes = 64 << 10

// MaxCategoryRunes caps category and subcategory labels.
const MaxCategoryRunes = 80

// MaxCustomFields, MaxCustomBytes, and MaxCustomValueBytes keep a custom-field
// document from becoming an unbounded blob.
const (
	MaxCustomFields     = 40
	MaxCustomBytes      = 32 << 10
	MaxCustomValueBytes = 8 << 10
)

// Service implements the ticket module. REST and MCP both call these methods; every
// exported method authorizes itself, so no transport can bypass a rule (AGENTS rule 2).
type Service struct {
	cfg   *config.Config
	pool  *pgxpool.Pool
	log   *slog.Logger
	clk   clock.Clock
	store storage.Driver
	// router applies tenant routing rules inside the create transaction. Nil means
	// routing is simply not installed (unit tests, minimal deployments).
	router RoutingHook
	// sla keeps SLA timers in step with ticket life events, in-transaction.
	sla SLAHook
	// auditor, when set, appends governance trail rows inside the same
	// transaction as the mutation. Nil just means auditing is not installed.
	auditor *audit.Service

	presenceMu sync.Mutex
	presence   map[string]map[string]PresenceEntry
}

// PresenceEntry tracks an agent viewing or composing a reply on a ticket.
type PresenceEntry struct {
	UserID    string    `json:"user_id"`
	Name      string    `json:"name"`
	State     string    `json:"state"` // "viewing" | "typing"
	UpdatedAt time.Time `json:"updated_at"`
}

// CommentOptions carries optional optimistic-concurrency guards for AddComment.
type CommentOptions struct {
	ExpectedVersion *int
	LastCommentID   string
}

// SLAEvent describes a ticket moment the SLA engine cares about.
type SLAEvent struct {
	Kind              string // "transition" or "comment"
	Visibility        string // comment only: public | internal
	AuthorIsRequester bool   // the person who acted is the ticket's requester
	// FromCategory is the status category before a transition. Leaving a
	// final category re-seeds completed SLA timers.
	FromCategory string
}

// SLAHook is the SLA engine's seat at the ticket table: same no-cycle trick as
// RoutingHook — the sla package imports tickets, never the reverse.
type SLAHook interface {
	OnTicketCreate(ctx context.Context, tkt repo.Ticket) error
	OnTicketEvent(ctx context.Context, tkt repo.Ticket, ev SLAEvent) error
}

// SetSLA installs the SLA hook. Call before serving traffic.
func (s *Service) SetSLA(h SLAHook) { s.sla = h }

// RoutingHook lets the routing module stamp queue/group/assignee on a fresh ticket
// and evaluate post-create automation rules without the ticket package importing the
// routing package (no import cycle, and the hook runs in the caller's transaction).
type RoutingHook interface {
	ApplyOnCreate(ctx context.Context, tkt repo.Ticket) (repo.Ticket, error)
	ApplyOnUpdate(ctx context.Context, tkt repo.Ticket, trigger string) (repo.Ticket, error)
}

// SetRouter installs the routing hook. Call before serving traffic.
// Routing status actions need the ticket workflow; the hook binds itself
// back when it implements BindTicketTransitions.
func (s *Service) SetRouter(h RoutingHook) {
	s.router = h
	if b, ok := h.(interface{ BindTicketTransitions(any) }); ok {
		b.BindTicketTransitions(s)
	}
}

// New builds the ticket service.
func New(cfg *config.Config, pool *pgxpool.Pool, logger *slog.Logger) *Service {
	s := &Service{cfg: cfg, pool: pool, log: logger, clk: clock.Real{}}
	d, err := storage.Open(cfg)
	if err != nil {
		// S3 must stop the process. A nil store would keep serving and fail
		// every upload with ErrNoStorage. New's signature stays the same so
		// cli and the other callers do not change.
		if strings.EqualFold(cfg.Storage.Driver, "s3") {
			if logger != nil {
				logger.Error("tickets: attachment storage", "err", err)
			}
			panic(fmt.Errorf("tickets: attachment storage: %w", err))
		}
		if cfg.Storage.Driver == "local" && cfg.Storage.Dir != "" {
			logger.Warn("tickets: attachment storage unavailable", "err", err)
		}
		return s
	}
	s.store = d
	return s
}

// WithClock swaps the clock (tests).
func (s *Service) WithClock(c clock.Clock) *Service { s.clk = c; return s }

// WithStorage swaps the attachment driver (tests, S3 in Kubernetes).
func (s *Service) WithStorage(d storage.Driver) *Service { s.store = d; return s }

// WithAudit installs the governance trail logger (nil-safe at call sites).
func (s *Service) WithAudit(a *audit.Service) *Service { s.auditor = a; return s }

// Storage reports the configured attachment driver, if any.
func (s *Service) Storage() storage.Driver { return s.store }

func (s *Service) repo(ctx context.Context) *repo.Tickets {
	return repo.NewTickets(db.QuerierFrom(ctx, s.pool))
}

// actorFrom pulls the actor and grant the transport put on ctx.
func actorFrom(ctx context.Context) (tenant.Actor, authz.Grant, error) {
	a, ok := tenant.FromContext(ctx)
	if !ok {
		return a, authz.Grant{}, fmt.Errorf("tickets: no actor on context: %w", authz.ErrDenied{})
	}
	g, ok := authz.GrantFrom(ctx)
	if !ok {
		g = authz.GrantFor(a, nil)
	}
	return a, g, nil
}

func ticketViewers(a tenant.Actor, g authz.Grant) (ownOnly, restricted string) {
	if OwnOnlyFor(a, g) {
		ownOnly = a.UserID
	}
	if !g.Allows(authz.RoutingManage) && a.UserID != "" {
		restricted = a.UserID
	}
	return ownOnly, restricted
}

func canMutateTicket(ctx context.Context, r *repo.Tickets, tkt repo.Ticket, a tenant.Actor, g authz.Grant) (bool, error) {
	if g.Allows(authz.TicketsCreate) || g.Allows(authz.TicketsUpdate) {
		return true, nil
	}
	if (tkt.RequesterID != nil && *tkt.RequesterID == a.UserID) ||
		(tkt.AssigneeID != nil && *tkt.AssigneeID == a.UserID) {
		return true, nil
	}
	if a.UserID == "" {
		return false, nil
	}
	return r.IsTicketParticipant(ctx, a.TenantID, tkt.ID, a.UserID)
}

// ---------------------------------------------------------------------------
// Schema (types, workflow, fields)
// ---------------------------------------------------------------------------

// SchemaType is one ticket type with its full workflow, which is what an agent needs
// before it can safely act: "what can I move this to, and what does that require?".
type SchemaType struct {
	repo.TicketType
	Statuses    []repo.Status     `json:"statuses"`
	Transitions []repo.Transition `json:"transitions"`
	Fields      []repo.FieldDef   `json:"fields"`
	Default     string            `json:"default_status"`
}

// Schema returns the tenant's ticket configuration.
func (s *Service) Schema(ctx context.Context) ([]SchemaType, error) {
	a, _, err := actorFrom(ctx)
	if err != nil {
		return nil, err
	}
	if err := authz.Require(ctx, authz.TicketsRead); err != nil {
		return nil, err
	}
	types, err := s.repo(ctx).TicketTypes(ctx, a.TenantID, true)
	if err != nil {
		return nil, err
	}
	out := make([]SchemaType, 0, len(types))
	for _, t := range types {
		statuses, err := s.repo(ctx).Statuses(ctx, a.TenantID, t.ID)
		if err != nil {
			return nil, err
		}
		transitions, err := s.repo(ctx).Transitions(ctx, a.TenantID, t.ID)
		if err != nil {
			return nil, err
		}
		fields, err := s.repo(ctx).Fields(ctx, a.TenantID, t.ID)
		if err != nil {
			return nil, err
		}
		def := ""
		for _, st := range statuses {
			if st.IsDefault {
				def = st.Name
			}
		}
		if def == "" && len(statuses) > 0 {
			def = statuses[0].Name
		}
		out = append(out, SchemaType{TicketType: t, Statuses: statuses, Transitions: transitions, Fields: fields, Default: def})
	}
	return out, nil
}

// ---------------------------------------------------------------------------
// Create
// ---------------------------------------------------------------------------

// CreateInput is the validated-on-the-way-in create payload. RequesterID and AssigneeID
// are user ids; empty means "the caller" and "unassigned" respectively.
type CreateInput struct {
	Type        string
	Title       string
	Description string
	Impact      string
	Urgency     string
	Priority    string
	Category    string
	Subcategory string
	Tags        []string
	Custom      map[string]any
	RequesterID string
	AssigneeID  string
	Status      string
	Source      string
	DueAt       *time.Time
	Comment     string
	Watchers    []string
}

var sources = map[string]bool{
	"portal": true, "email": true, "api": true, "mcp": true, "phone": true, "chat": true, "import": true,
}

// Create opens a ticket. The human number, initial status and priority (unless given
// explicitly) are all derived here so callers cannot get them inconsistent.
func (s *Service) Create(ctx context.Context, in CreateInput) (repo.Ticket, error) {
	a, g, err := actorFrom(ctx)
	if err != nil {
		return repo.Ticket{}, err
	}
	if err := authz.Require(ctx, authz.TicketsCreate); err != nil {
		return repo.Ticket{}, err
	}
	var out repo.Ticket

	err = db.RunInTenantTx(ctx, s.pool, a.TenantID, func(ctx context.Context, q db.Querier) error {
		r := repo.NewTickets(q)

		title := strings.TrimSpace(in.Title)
		if r := []rune(title); len(r) < 3 || len(r) > MaxTitleLength {
			return fmt.Errorf("%w: title must be 3-%d characters", ErrInvalid, MaxTitleLength)
		}
		if len(in.Description) > MaxDescriptionBytes {
			return fmt.Errorf("%w: description exceeds %d bytes", ErrInvalid, MaxDescriptionBytes)
		}
		if err := validateLabel("category", in.Category); err != nil {
			return err
		}
		if err := validateLabel("subcategory", in.Subcategory); err != nil {
			return err
		}
		if in.DueAt != nil {
			if err := validateDueAt(s.clk.Now(), *in.DueAt); err != nil {
				return err
			}
		}
		if body := strings.TrimSpace(in.Comment); len(body) > MaxCommentBytes {
			return fmt.Errorf("%w: comment body exceeds %d bytes", ErrInvalid, MaxCommentBytes)
		}
		typeName := strings.ToLower(strings.TrimSpace(in.Type))
		if typeName == "" {
			return fmt.Errorf("%w: type is required (see /api/v1/ticket-schema)", ErrInvalid)
		}
		typ, err := r.ResolveTicketType(ctx, a.TenantID, typeName)
		if err != nil {
			return err
		}
		if !typ.IsActive {
			return fmt.Errorf("%w: ticket type %q is disabled", ErrInvalid, typ.Name)
		}

		statuses, err := r.Statuses(ctx, a.TenantID, typ.ID)
		if err != nil {
			return err
		}
		defaultStatus := ""
		for _, st := range statuses {
			if st.IsDefault {
				defaultStatus = st.Name
			}
		}
		status := strings.ToLower(strings.TrimSpace(in.Status))
		if status == "" {
			status = defaultStatus
			if status == "" && len(statuses) > 0 {
				status = statuses[0].Name
			}
		}
		if status == "" {
			return fmt.Errorf("%w: type %q has no statuses", ErrInvalid, typ.Name)
		}
		st, err := r.Status(ctx, a.TenantID, typ.ID, status)
		if err != nil {
			return fmt.Errorf("%w: unknown status %q for type %q", ErrInvalid, status, typ.Name)
		}
		// Terminal categories never stamp resolved_at/closed_at on insert, so a
		// ticket born already resolved would be a lie. Non-terminal initials
		// (awaiting_approval and the rest) stay legal; the type default is
		// used only when the caller did not name a status.
		if terminalStatusCategory(st.Category) {
			return fmt.Errorf("%w: cannot create a ticket in a %s status", ErrInvalid, st.Category)
		}
		if err := requesterStatusAllowed(g, in.Status, defaultStatus, st.Category); err != nil {
			return err
		}

		impact := orDefault(in.Impact, string(Medium))
		urgency := orDefault(in.Urgency, string(Medium))
		if !ValidLevel(impact) || !ValidLevel(urgency) {
			return fmt.Errorf("%w: impact and urgency must be one of %s", ErrInvalid, strings.Join(Levels, "|"))
		}
		priority := strings.ToLower(strings.TrimSpace(in.Priority))
		if priority == "" {
			matrix := ParseMatrix(mustJSON(r, ctx, a.TenantID))
			priority = string(matrix.Compute(Level(impact), Level(urgency)))
		} else if !ValidLevel(priority) {
			return fmt.Errorf("%w: priority must be one of %s", ErrInvalid, strings.Join(Levels, "|"))
		}

		source := orDefault(in.Source, "api")
		if a.Via == "mcp" && in.Source == "" {
			source = "mcp"
		}
		if !sources[source] {
			return fmt.Errorf("%w: unknown source %q", ErrInvalid, source)
		}

		requester := a.UserID
		if in.RequesterID != "" && in.RequesterID != a.UserID {
			if !g.Allows(authz.TicketsAssign) {
				return fmt.Errorf("%w: opening a ticket for someone else needs %s", authz.ErrDenied{}, authz.TicketsAssign)
			}
			requester = in.RequesterID
		}
		if _, err := r.UserIDInTenant(ctx, a.TenantID, requester); err != nil {
			return fmt.Errorf("%w: %s", ErrInvalid, err)
		}
		assignee := ""
		if in.AssigneeID != "" {
			if !g.Allows(authz.TicketsAssign) {
				return fmt.Errorf("%w: assigning needs %s", authz.ErrDenied{}, authz.TicketsAssign)
			}
			if _, err := r.UserIDInTenant(ctx, a.TenantID, in.AssigneeID); err != nil {
				return fmt.Errorf("%w: %s", ErrInvalid, err)
			}
			assignee = in.AssigneeID
		}
		watchers := make([]string, 0, len(in.Watchers))
		for _, w := range in.Watchers {
			if w == "" || w == requester || w == assignee {
				continue
			}
			if _, err := r.UserIDInTenant(ctx, a.TenantID, w); err != nil {
				return fmt.Errorf("%w: watcher %s is not in this tenant", ErrInvalid, w)
			}
			watchers = append(watchers, w)
		}

		fields, err := r.Fields(ctx, a.TenantID, typ.ID)
		if err != nil {
			return err
		}
		custom, err := normalizeCustom(fields, in.Custom, true)
		if err != nil {
			return err
		}

		number, err := r.NextTicketNumber(ctx, a.TenantID, typ.ID, typ.Prefix)
		if err != nil {
			return err
		}
		customJSON, err := json.Marshal(custom)
		if err != nil {
			return err
		}
		tkt, err := r.InsertTicket(ctx, repo.InsertTicketArgs{
			TenantID: a.TenantID, TicketTypeID: typ.ID, Number: number, Status: status,
			Title: title, Description: in.Description, Impact: impact, Urgency: urgency,
			Priority: priority, Category: strings.TrimSpace(in.Category),
			Subcategory: strings.TrimSpace(in.Subcategory), Tags: cleanTags(in.Tags),
			CustomFields: customJSON, RequesterID: strPtr(requester), AssigneeID: strPtr(assignee),
			OpenedBy: strPtr(a.UserID), Source: source, DueAt: in.DueAt, Participants: watchers,
		})
		if err != nil {
			return err
		}

		if s.router != nil {
			routed, err := s.router.ApplyOnCreate(ctx, tkt)
			if err != nil {
				return err
			}
			tkt = routed
		}
		if s.sla != nil {
			if err := s.sla.OnTicketCreate(ctx, tkt); err != nil {
				return err
			}
		}

		if err := r.AddActivity(ctx, a.TenantID, tkt.ID, a.UserID, a.Email, via(ctx),
			"created", "", "", number, nil); err != nil {
			return err
		}
		if body := strings.TrimSpace(in.Comment); body != "" {
			if _, err := r.AddComment(ctx, a.TenantID, tkt.ID, a.UserID, body, "public", "comment", a.Email); err != nil {
				return err
			}
			if err := r.AddActivity(ctx, a.TenantID, tkt.ID, a.UserID, a.Email, via(ctx),
				"commented", "", "", "first", nil); err != nil {
				return err
			}
		}
		createdAssignee := ""
		if tkt.AssigneeID != nil {
			createdAssignee = *tkt.AssigneeID
		}
		if err := r.AppendOutbox(ctx, repo.OutboxEvent{
			TenantID: a.TenantID, AggregateType: "ticket", AggregateID: tkt.ID,
			EventType: "ticket.created",
			Payload: eventPayload(map[string]any{
				"number": tkt.Number, "type": typ.Name, "status": tkt.Status,
				"priority": tkt.Priority, "actor": a.UserID, "assignee_id": createdAssignee,
			}),
		}); err != nil {
			return err
		}
		out = tkt
		return nil
	})
	if err != nil {
		return repo.Ticket{}, badText(err)
	}
	return out, nil
}

// badText converts Postgres' rejection of unrepresentable input text (U+0000,
// invalid encoding) into the invalid-input sentinel, so REST answers 400 and
// MCP clients get a usable message instead of a raw SQLSTATE.
func badText(err error) error {
	if db.IsBadText(err) {
		return fmt.Errorf("tickets: text contains characters that cannot be stored: %w", ErrInvalid)
	}
	return err
}

// mustJSON reads the tenant priority matrix, degrading to "no override" on error.
func mustJSON(r *repo.Tickets, ctx context.Context, tenantID string) json.RawMessage {
	raw, err := r.PriorityMatrix(ctx, tenantID)
	if err != nil {
		return nil
	}
	return raw
}

// ---------------------------------------------------------------------------
// Read
// ---------------------------------------------------------------------------

// Get loads one ticket by id or number, honouring requester visibility rules.
func (s *Service) Get(ctx context.Context, idOrNumber string) (repo.Ticket, error) {
	a, g, err := actorFrom(ctx)
	if err != nil {
		return repo.Ticket{}, err
	}
	if err := authz.Require(ctx, authz.TicketsRead); err != nil {
		return repo.Ticket{}, err
	}
	ownOnly, restricted := ticketViewers(a, g)
	t, err := s.repo(ctx).GetTicketVisible(ctx, a.TenantID, idOrNumber, ownOnly, restricted)
	if errors.Is(err, repo.ErrTicketNotFound) {
		return t, ErrNotFound
	}
	return t, err
}

// Page is one page of search results plus the keyset cursor to continue from.
type Page struct {
	Items      []repo.Ticket `json:"items"`
	NextCursor string        `json:"next_cursor,omitempty"`
	HasMore    bool          `json:"has_more"`
	Sort       string        `json:"sort"`
	Descending bool          `json:"descending"`
}

// Search runs the compiled filter. The caller's visibility scope is applied here, never
// by the transport, so a forgotten parameter cannot widen access.
func (s *Service) Search(ctx context.Context, f repo.TicketFilter) (Page, error) {
	a, g, err := actorFrom(ctx)
	if err != nil {
		return Page{}, err
	}
	if err := authz.Require(ctx, authz.TicketsRead); err != nil {
		return Page{}, err
	}
	f.TenantID = a.TenantID
	f.IncludeInternal = g.Allows(authz.TicketsAssign)
	if !g.Allows(authz.RoutingManage) && a.UserID != "" {
		f.RestrictedViewerID = a.UserID
	}
	if OwnOnlyFor(a, g) && f.ParticipantID == "" {
		f.ParticipantID = a.UserID
	}
	items, nextValue, nextID, err := s.repo(ctx).SearchTickets(ctx, f)
	if err != nil {
		return Page{}, err
	}
	page := Page{Items: items, Sort: f.Sort, Descending: f.Desc, HasMore: nextID != ""}
	if nextID != "" {
		page.NextCursor = EncodeCursor(Cursor{Value: nextValue, ID: nextID})
	}
	return page, nil
}

// Queue is "what should I look at", the first screen an agent opens and the entry point
// for an autonomous agent polling for work.
type Queue struct {
	Assigned   []repo.Ticket `json:"assigned"`
	Requested  []repo.Ticket `json:"requested"`
	Unassigned []repo.Ticket `json:"unassigned"`
	OpenForMe  int64         `json:"open_for_me"`
}

// MyQueue returns the caller's open work: assigned to me, opened by me, and —
// only when the grant may read the whole queue — the unassigned pile.
func (s *Service) MyQueue(ctx context.Context, limit int) (Queue, error) {
	a, g, err := actorFrom(ctx)
	if err != nil {
		return Queue{}, err
	}
	if err := authz.Require(ctx, authz.TicketsRead); err != nil {
		return Queue{}, err
	}
	if limit <= 0 || limit > MaxLimit {
		limit = DefaultLimit
	}
	base := repo.TicketFilter{TenantID: a.TenantID, OpenOnly: true, Limit: limit, Sort: "priority", Desc: false}
	if !g.Allows(authz.RoutingManage) && a.UserID != "" {
		base.RestrictedViewerID = a.UserID
	}

	assigned, _, _, err := s.repo(ctx).SearchTickets(ctx, base.WithAssignee(a.UserID))
	if err != nil {
		return Queue{}, err
	}
	requested, _, _, err := s.repo(ctx).SearchTickets(ctx, base.WithRequester(a.UserID))
	if err != nil {
		return Queue{}, err
	}
	q := Queue{Assigned: assigned, Requested: requested}
	// WithUnassigned clears ParticipantID. Search already refuses that widening
	// for own-only callers; the queue must do the same or a requester with
	// only tickets:read sees every unassigned ticket in the tenant.
	if queueShowsUnassigned(g) {
		unassigned, _, _, err := s.repo(ctx).SearchTickets(ctx, base.WithUnassigned())
		if err == nil {
			q.Unassigned = unassigned
		}
	}
	if n, err := s.repo(ctx).CountOpenFor(ctx, a.TenantID, a.UserID); err == nil {
		q.OpenForMe = n
	}
	return q, nil
}

// queueShowsUnassigned is the same line Search draws with OwnOnlyFor: the
// unassigned bucket is staff-only (tickets:read_all).
func queueShowsUnassigned(g authz.Grant) bool {
	return g.Allows(authz.TicketsReadAll)
}

// ---------------------------------------------------------------------------
// Update
// ---------------------------------------------------------------------------

// UpdateInput carries only the fields to change. Nil pointers mean "leave alone".
// Status is deliberately absent: workflows go through Transition.
type UpdateInput struct {
	Title           *string
	Description     *string
	Impact          *string
	Urgency         *string
	Priority        *string
	Category        *string
	Subcategory     *string
	Tags            *[]string
	Custom          *map[string]any
	AssigneeID      *string
	Unassign        bool
	RequesterID     *string
	DueAt           *time.Time
	ClearDueAt      bool
	ExpectedVersion *int
}

// Update patches a ticket, recomputing priority when impact/urgency change without an
// explicit priority, and refuses to move status directly (that is what the workflow is for).
func (s *Service) Update(ctx context.Context, idOrNumber string, in UpdateInput) (repo.Ticket, error) {
	a, g, err := actorFrom(ctx)
	if err != nil {
		return repo.Ticket{}, err
	}
	if err := authz.Require(ctx, authz.TicketsUpdate); err != nil {
		return repo.Ticket{}, err
	}
	var out repo.Ticket
	err = db.RunInTenantTx(ctx, s.pool, a.TenantID, func(ctx context.Context, q db.Querier) error {
		r := repo.NewTickets(q)
		ownOnly, restricted := ticketViewers(a, g)
		tkt, err := r.GetTicketForUpdate(ctx, a.TenantID, idOrNumber, ownOnly, restricted)
		if errors.Is(err, repo.ErrTicketNotFound) {
			return ErrNotFound
		} else if err != nil {
			return err
		}
		if in.ExpectedVersion != nil && *in.ExpectedVersion != tkt.Version {
			return fmt.Errorf("%w: server is at version %d, you sent %d", ErrVersionConflict, tkt.Version, *in.ExpectedVersion)
		}
		if tkt.StatusCategory == "closed" || tkt.StatusCategory == "canceled" {
			return fmt.Errorf("%w: %s tickets are read-only", ErrClosed, tkt.StatusCategory)
		}

		patch := map[string]any{}
		changes := map[string][2]string{}
		setStr := func(col string, val *string) error {
			if val == nil {
				return nil
			}
			v := strings.TrimSpace(*val)
			if col == "title" {
				if r := []rune(v); len(r) < 3 || len(r) > MaxTitleLength {
					return fmt.Errorf("%w: title must be 3-%d characters", ErrInvalid, MaxTitleLength)
				}
			}
			if col == "description" && len(v) > MaxDescriptionBytes {
				return fmt.Errorf("%w: description exceeds %d bytes", ErrInvalid, MaxDescriptionBytes)
			}
			if col == "category" || col == "subcategory" {
				if err := validateLabel(col, v); err != nil {
					return err
				}
			}
			patch[col] = v
			changes[col] = [2]string{currentOf(tkt, col), v}
			return nil
		}
		if err := setStr("title", in.Title); err != nil {
			return err
		}
		if err := setStr("description", in.Description); err != nil {
			return err
		}
		if err := setStr("category", in.Category); err != nil {
			return err
		}
		if err := setStr("subcategory", in.Subcategory); err != nil {
			return err
		}
		for col, val := range map[string]*string{"impact": in.Impact, "urgency": in.Urgency, "priority": in.Priority} {
			if val == nil {
				continue
			}
			v := strings.ToLower(strings.TrimSpace(*val))
			if !ValidLevel(v) {
				return fmt.Errorf("%w: %s must be one of %s", ErrInvalid, col, strings.Join(Levels, "|"))
			}
			patch[col] = v
			changes[col] = [2]string{currentOf(tkt, col), v}
		}
		if in.Tags != nil {
			tags := cleanTags(*in.Tags)
			patch["tags"] = tags
			changes["tags"] = [2]string{strings.Join(tkt.Tags, ","), strings.Join(tags, ",")}
		}
		if in.ClearDueAt {
			patch["due_at"] = nil
			prev := ""
			if tkt.DueAt != nil {
				prev = tkt.DueAt.Format(time.RFC3339)
			}
			changes["due_at"] = [2]string{prev, ""}
		} else if in.DueAt != nil {
			if err := validateDueAt(s.clk.Now(), *in.DueAt); err != nil {
				return err
			}
			patch["due_at"] = *in.DueAt
			changes["due_at"] = [2]string{"", in.DueAt.Format(time.RFC3339)}
		}

		if in.AssigneeID != nil || in.Unassign {
			if !g.Allows(authz.TicketsAssign) {
				return fmt.Errorf("%w: assigning needs %s", authz.ErrDenied{}, authz.TicketsAssign)
			}
			if in.Unassign {
				patch["assignee_id"] = nil
				changes["assignee_id"] = [2]string{deref(tkt.AssigneeID), ""}
			} else {
				if _, err := r.UserIDInTenant(ctx, a.TenantID, *in.AssigneeID); err != nil {
					return fmt.Errorf("%w: %s", ErrInvalid, err)
				}
				patch["assignee_id"] = *in.AssigneeID
				changes["assignee_id"] = [2]string{deref(tkt.AssigneeID), *in.AssigneeID}
			}
		}
		if in.RequesterID != nil {
			if !g.Allows(authz.TicketsAssign) {
				return fmt.Errorf("%w: reassigning the requester needs %s", authz.ErrDenied{}, authz.TicketsAssign)
			}
			if _, err := r.UserIDInTenant(ctx, a.TenantID, *in.RequesterID); err != nil {
				return fmt.Errorf("%w: %s", ErrInvalid, err)
			}
			patch["requester_id"] = *in.RequesterID
			changes["requester_id"] = [2]string{deref(tkt.RequesterID), *in.RequesterID}
		}

		if in.Custom != nil {
			fields, err := r.Fields(ctx, a.TenantID, tkt.TicketTypeID)
			if err != nil {
				return err
			}
			b, err := mergeTicketCustom(fields, tkt.CustomFields, *in.Custom, nil)
			if err != nil {
				return err
			}
			patch["custom_fields"] = b
			changes["custom_fields"] = [2]string{string(tkt.CustomFields), string(b)}
		}

		// Impact/urgency moved and the caller did not name a priority: keep the matrix
		// authoritative rather than letting the two drift apart. The recomputation reads
		// the values in this patch (falling back to the stored ones), never the stale row.
		_, hasPrio := patch["priority"]
		_, impactMoved := patch["impact"]
		_, urgencyMoved := patch["urgency"]
		if !hasPrio && (impactMoved || urgencyMoved) {
			impact, urgency := currentOf(tkt, "impact"), currentOf(tkt, "urgency")
			if v, ok := patch["impact"].(string); ok {
				impact = v
			}
			if v, ok := patch["urgency"].(string); ok {
				urgency = v
			}
			matrix := ParseMatrix(mustJSON(r, ctx, a.TenantID))
			prio := matrix.Compute(Level(impact), Level(urgency))
			patch["priority"] = string(prio)
			changes["priority"] = [2]string{tkt.Priority, string(prio)}
		}

		if len(patch) == 0 {
			return fmt.Errorf("%w: nothing to change", ErrInvalid)
		}
		updated, err := r.UpdateTicket(ctx, a.TenantID, tkt.ID, patch)
		if err != nil {
			return err
		}
		if in.AssigneeID != nil && !in.Unassign && strings.TrimSpace(*in.AssigneeID) != "" {
			if err := r.AddTicketParticipant(ctx, a.TenantID, tkt.ID, *in.AssigneeID, "participant"); err != nil {
				return err
			}
		}
		if in.RequesterID != nil && strings.TrimSpace(*in.RequesterID) != "" {
			if err := r.AddTicketParticipant(ctx, a.TenantID, tkt.ID, *in.RequesterID, "requester"); err != nil {
				return err
			}
		}
		for _, col := range sortedKeys(changes) {
			pair := changes[col]
			if pair[0] == pair[1] {
				continue
			}
			if err := r.AddActivity(ctx, a.TenantID, tkt.ID, a.UserID, a.Email, via(ctx),
				"updated", col, pair[0], pair[1], nil); err != nil {
				return err
			}
		}
		updAssignee := ""
		if updated.AssigneeID != nil {
			updAssignee = *updated.AssigneeID
		}
		if err := r.AppendOutbox(ctx, repo.OutboxEvent{
			TenantID: a.TenantID, AggregateType: "ticket", AggregateID: tkt.ID,
			EventType: "ticket.updated",
			Payload: eventPayload(map[string]any{
				"number": tkt.Number, "fields": sortedKeys(changes),
				"actor": a.UserID, "assignee_id": updAssignee,
			}),
		}); err != nil {
			return err
		}
		if s.sla != nil {
			// Field edits (priority bumps above all) can pull a ticket into a
			// different policy; the engine only starts missing timers on "update".
			ev := SLAEvent{Kind: "update", AuthorIsRequester: tkt.RequesterID != nil && *tkt.RequesterID == a.UserID}
			if err := s.sla.OnTicketEvent(ctx, updated, ev); err != nil {
				return err
			}
		}
		if s.router != nil {
			automated, err := s.router.ApplyOnUpdate(ctx, updated, "ticket_updated")
			if err != nil {
				return err
			}
			updated = automated
		}
		out = updated
		return nil
	})
	if err != nil {
		return repo.Ticket{}, badText(err)
	}
	return out, nil
}

// ---------------------------------------------------------------------------
// Workflow
// ---------------------------------------------------------------------------

// TransitionView is one workflow edge plus whether *this caller* may take it right now,
// and why not. Agents rely on this to self-correct instead of guessing.
type TransitionView struct {
	To              string   `json:"to"`
	Label           string   `json:"label"`
	Permission      string   `json:"permission"`
	Allowed         bool     `json:"allowed"`
	CommentRequired bool     `json:"comment_required"`
	RequiredFields  []string `json:"required_fields,omitempty"`
	Missing         []string `json:"missing_fields,omitempty"`
	Reasons         []string `json:"reasons,omitempty"`
}

// Transitions lists what can be done to this ticket from where it is now.
func (s *Service) Transitions(ctx context.Context, idOrNumber string) ([]TransitionView, error) {
	a, g, err := actorFrom(ctx)
	if err != nil {
		return nil, err
	}
	if err := authz.Require(ctx, authz.TicketsRead); err != nil {
		return nil, err
	}
	ownOnly, restricted := ticketViewers(a, g)
	tkt, err := s.repo(ctx).GetTicketVisible(ctx, a.TenantID, idOrNumber, ownOnly, restricted)
	if errors.Is(err, repo.ErrTicketNotFound) {
		return nil, ErrNotFound
	} else if err != nil {
		return nil, err
	}
	return s.transitionsFor(ctx, tkt)
}

// TransitionsFor computes the moves for a ticket the caller already resolved
// through Get/Transitions semantics: the fetch enforced visibility, the grant
// is re-checked here, and only the one remaining edges query runs. Handlers
// that assemble a ticket page use this instead of re-fetching the row per
// sub-resource.
func (s *Service) TransitionsFor(ctx context.Context, tkt repo.Ticket) ([]TransitionView, error) {
	return s.transitionsFor(ctx, tkt)
}

func (s *Service) transitionsFor(ctx context.Context, tkt repo.Ticket) ([]TransitionView, error) {
	a, g, err := actorFrom(ctx)
	if err != nil {
		return nil, err
	}
	if err := authz.Require(ctx, authz.TicketsRead); err != nil {
		return nil, err
	}
	edges, err := s.repo(ctx).Transitions(ctx, a.TenantID, tkt.TicketTypeID)
	if err != nil {
		return nil, err
	}
	reqOpen, _ := s.repo(ctx).RequiredChecklistOpenCount(ctx, a.TenantID, tkt.ID)
	statuses, _ := s.repo(ctx).Statuses(ctx, a.TenantID, tkt.TicketTypeID)
	statusCategory := map[string]string{}
	for _, st := range statuses {
		statusCategory[st.Name] = st.Category
	}
	var out []TransitionView
	for _, e := range edges {
		if e.FromStatus != tkt.Status {
			continue
		}
		v := TransitionView{
			To: e.ToStatus, Label: e.Label, Permission: e.Permission,
			CommentRequired: e.CommentRequired, RequiredFields: e.RequiredFields,
		}
		var reasons []string
		if !g.Allows(e.Permission) {
			reasons = append(reasons, "requires "+e.Permission)
		}
		snap := snapshotOf(tkt)
		snap.Ticket["checklist.required_open"] = fmt.Sprintf("%d", reqOpen)
		if missing := MissingFields(e.RequiredFields, snap); len(missing) > 0 {
			v.Missing = missing
			reasons = append(reasons, "missing "+strings.Join(missing, ", "))
		}
		if why, ok := CheckConditions(UnmarshalConditions(e.Conditions), snap); !ok {
			reasons = append(reasons, why)
		}
		if reqOpen > 0 && statusCategory[e.ToStatus] == "resolved" {
			reasons = append(reasons, fmt.Sprintf("%d required checklist item(s) must be completed before resolving", reqOpen))
		}
		v.Reasons = reasons
		v.Allowed = len(reasons) == 0
		out = append(out, v)
	}
	return out, nil
}

// TransitionInput is a workflow move, optionally with the fields the transition demands
// and a required explanation.
type TransitionInput struct {
	To              string
	Comment         string
	Visibility      string // public (default) or internal
	Fields          map[string]any
	ExpectedVersion *int
}

type transitionOpts struct {
	system           bool
	commentSatisfied bool
}

type transitionOptKey struct{}
type automationDepthKey struct{}

func automationDepth(ctx context.Context) int {
	n, _ := ctx.Value(automationDepthKey{}).(int)
	return n
}

func transitionOpt(ctx context.Context) transitionOpts {
	opt, _ := ctx.Value(transitionOptKey{}).(transitionOpts)
	return opt
}

// SystemTransition is the workflow path for routing automations. It skips the
// caller's permission check and does not re-enter routing, so a status action
// cannot recurse. SLA, activity, and resolved/closed stamps still run.
func (s *Service) SystemTransition(ctx context.Context, idOrNumber string, in TransitionInput) (repo.Ticket, TransitionView, error) {
	ctx = context.WithValue(ctx, transitionOptKey{}, transitionOpts{system: true})
	ctx = context.WithValue(ctx, automationDepthKey{}, automationDepth(ctx)+1)
	return s.Transition(ctx, idOrNumber, in)
}

// Transition moves a ticket along its workflow. Fields supplied with the move are
// applied first, which is how a "resolve" form that also captures a resolution code
// works in one round trip.
func (s *Service) Transition(ctx context.Context, idOrNumber string, in TransitionInput) (repo.Ticket, TransitionView, error) {
	a, g, err := actorFrom(ctx)
	if err != nil {
		return repo.Ticket{}, TransitionView{}, err
	}
	to := strings.ToLower(strings.TrimSpace(in.To))
	if to == "" {
		return repo.Ticket{}, TransitionView{}, fmt.Errorf("%w: 'to' is required", ErrInvalid)
	}
	comment := strings.TrimSpace(in.Comment)
	if len(comment) > MaxCommentBytes {
		return repo.Ticket{}, TransitionView{}, fmt.Errorf("%w: comment body exceeds %d bytes", ErrInvalid, MaxCommentBytes)
	}
	visIn := strings.TrimSpace(in.Visibility)
	if visIn != "" && visIn != "public" && visIn != "internal" {
		return repo.Ticket{}, TransitionView{}, fmt.Errorf("%w: visibility must be public or internal", ErrInvalid)
	}
	opt := transitionOpt(ctx)
	var out repo.Ticket
	var view TransitionView

	err = db.RunInTenantTx(ctx, s.pool, a.TenantID, func(ctx context.Context, q db.Querier) error {
		r := repo.NewTickets(q)
		ownOnly, restricted := ticketViewers(a, g)
		tkt, err := r.GetTicketForUpdate(ctx, a.TenantID, idOrNumber, ownOnly, restricted)
		if errors.Is(err, repo.ErrTicketNotFound) {
			return ErrNotFound
		} else if err != nil {
			return err
		}
		if in.ExpectedVersion != nil && *in.ExpectedVersion != tkt.Version {
			return fmt.Errorf("%w: server is at version %d, you sent %d", ErrVersionConflict, tkt.Version, *in.ExpectedVersion)
		}

		edges, err := r.Transitions(ctx, a.TenantID, tkt.TicketTypeID)
		if err != nil {
			return err
		}
		var edge *repo.Transition
		for i := range edges {
			if edges[i].FromStatus == tkt.Status && edges[i].ToStatus == to {
				edge = &edges[i]
				break
			}
		}
		if edge == nil {
			available := make([]string, 0, len(edges))
			for _, e := range edges {
				if e.FromStatus == tkt.Status {
					available = append(available, e.ToStatus)
				}
			}
			return fmt.Errorf("%w: %s → %s is not a defined move (from %q you may go to [%s])",
				ErrTransition, tkt.Status, to, tkt.Status, strings.Join(available, ", "))
		}
		perm := edge.Permission
		if perm == "" {
			perm = authz.TicketsTransition
		}
		view = TransitionView{To: to, Label: edge.Label, Permission: perm, CommentRequired: edge.CommentRequired}
		if !opt.system && !g.Allows(perm) {
			return fmt.Errorf("%w: %s requires %s", authz.ErrDenied{}, view.Label, perm)
		}

		patch := map[string]any{}
		from := tkt
		if len(in.Fields) > 0 {
			extra, err := transitionFields(in.Fields)
			if err != nil {
				return err
			}
			for k, v := range extra.cols {
				patch[k] = v
			}
			if extra.assigneeSet {
				// Same rule as Update: setting or clearing the assignee needs
				// tickets:assign, and a non-empty id must be a member. users is
				// global, so a foreign id would otherwise satisfy the FK.
				if !g.Allows(authz.TicketsAssign) {
					return fmt.Errorf("%w: assigning needs %s", authz.ErrDenied{}, authz.TicketsAssign)
				}
				if extra.assignee == "" {
					patch["assignee_id"] = nil
				} else {
					if _, err := r.UserIDInTenant(ctx, a.TenantID, extra.assignee); err != nil {
						return fmt.Errorf("%w: %s", ErrInvalid, err)
					}
					patch["assignee_id"] = extra.assignee
				}
			}
			if extra.hasCustom {
				// A resolve form sends only the fields it collected. Merge them
				// into the stored document; replacing the column drops every
				// other custom value.
				defs, err := r.Fields(ctx, a.TenantID, tkt.TicketTypeID)
				if err != nil {
					return err
				}
				b, err := mergeTicketCustom(defs, tkt.CustomFields, extra.custom, edge.RequiredFields)
				if err != nil {
					return err
				}
				patch["custom_fields"] = b
			}
		}
		if len(patch) > 0 {
			if updated, err := r.UpdateTicket(ctx, a.TenantID, tkt.ID, patch); err != nil {
				return err
			} else {
				tkt = updated
			}
		}

		reqOpen, err := r.RequiredChecklistOpenCount(ctx, a.TenantID, tkt.ID)
		if err != nil {
			return err
		}
		snap := snapshotOf(tkt)
		snap.Ticket["checklist.required_open"] = fmt.Sprintf("%d", reqOpen)
		if missing := MissingFields(edge.RequiredFields, snap); len(missing) > 0 {
			return fmt.Errorf("%w: %s needs %s", ErrTransition, edge.Label, strings.Join(missing, ", "))
		}
		if why, ok := CheckConditions(UnmarshalConditions(edge.Conditions), snap); !ok {
			return fmt.Errorf("%w: %s: %s", ErrTransition, edge.Label, why)
		}
		if edge.CommentRequired && !opt.commentSatisfied && comment == "" {
			return fmt.Errorf("%w: %s requires a comment explaining the move", ErrTransition, edge.Label)
		}

		target, err := r.Status(ctx, a.TenantID, tkt.TicketTypeID, to)
		if err != nil {
			return err
		}
		if target.Category == "resolved" && reqOpen > 0 {
			return fmt.Errorf("%w: %s: %d required checklist item(s) must be completed before resolving", ErrTransition, edge.Label, reqOpen)
		}
		final := map[string]any{"status": to}
		switch target.Category {
		case "resolved":
			if tkt.ResolvedAt == nil {
				final["resolved_at"] = s.clk.Now()
				final["resolved_by"] = a.UserID
			}
		case "closed", "canceled":
			if tkt.ClosedAt == nil {
				final["closed_at"] = s.clk.Now()
				final["closed_by"] = a.UserID
			}
		case "open", "pending":
			if tkt.ResolvedAt != nil {
				final["resolved_at"] = nil
				final["resolved_by"] = nil
			}
			if tkt.ClosedAt != nil {
				final["closed_at"] = nil
				final["closed_by"] = nil
			}
		}
		updated, err := r.UpdateTicket(ctx, a.TenantID, tkt.ID, final)
		if err != nil {
			return err
		}
		authorIsRequester := from.RequesterID != nil && *from.RequesterID == a.UserID
		if !authorIsRequester && from.FirstResponseAt == nil {
			now := s.clk.Now()
			stamped, err := r.UpdateTicket(ctx, a.TenantID, tkt.ID, map[string]any{"first_response_at": now})
			if err != nil {
				return err
			}
			updated = stamped
		}

		if body := comment; body != "" {
			vis := orDefault(in.Visibility, "public")
			kind := "comment"
			if vis == "internal" {
				kind = "work_note"
				if !g.Allows(authz.TicketsAssign) {
					return fmt.Errorf("%w: internal notes need %s", authz.ErrDenied{}, authz.TicketsAssign)
				}
			}
			if _, err := r.AddComment(ctx, a.TenantID, tkt.ID, a.UserID, body, vis, kind, a.Email); err != nil {
				return err
			}
		}
		if err := r.AddActivity(ctx, a.TenantID, tkt.ID, a.UserID, a.Email, via(ctx),
			"transitioned", "status", from.Status, to,
			eventPayload(map[string]any{"label": edge.Label})); err != nil {
			return err
		}
		if err := r.AppendOutbox(ctx, repo.OutboxEvent{
			TenantID: a.TenantID, AggregateType: "ticket", AggregateID: tkt.ID,
			EventType: "ticket.transitioned",
			Payload: eventPayload(map[string]any{
				"number": tkt.Number, "from": from.Status, "to": to,
				"label": edge.Label, "actor": a.UserID,
			}),
		}); err != nil {
			return err
		}
		if s.sla != nil {
			ev := SLAEvent{
				Kind: "transition", AuthorIsRequester: authorIsRequester,
				FromCategory: from.StatusCategory,
			}
			if err := s.sla.OnTicketEvent(ctx, updated, ev); err != nil {
				return err
			}
		}
		if s.router != nil && automationDepth(ctx) == 0 {
			automated, err := s.router.ApplyOnUpdate(ctx, updated, "status_changed")
			if err != nil {
				return err
			}
			updated = automated
		}
		if s.auditor != nil {
			// Governance trail: transitions are the moves auditors ask about.
			// In-tx, so a rolled-back move leaves no phantom entry and a failed
			// entry rolls back the move.
			if err := s.auditor.Log(ctx, "ticket.transition", "ticket", tkt.Number,
				fmt.Sprintf("%s → %s", from.Status, to),
				map[string]any{"label": edge.Label, "ticket_id": tkt.ID}); err != nil {
				return err
			}
		}
		view.Allowed = true
		out = updated
		return nil
	})
	if err != nil {
		return repo.Ticket{}, view, badText(err)
	}
	return out, view, nil
}

// ---------------------------------------------------------------------------
// Comments, timeline, links, watching
// ---------------------------------------------------------------------------

// AddComment appends a reply (public) or work note (internal) to the conversation.
func (s *Service) AddComment(ctx context.Context, idOrNumber, body, visibility, kind string, opts ...CommentOptions) (repo.Comment, error) {
	a, g, err := actorFrom(ctx)
	if err != nil {
		return repo.Comment{}, err
	}
	if err := authz.Require(ctx, authz.TicketsRead); err != nil {
		return repo.Comment{}, err
	}
	var opt CommentOptions
	if len(opts) > 0 {
		opt = opts[0]
	}
	body = strings.TrimSpace(body)
	if body == "" {
		return repo.Comment{}, fmt.Errorf("%w: comment body is required", ErrInvalid)
	}
	if len(body) > MaxCommentBytes {
		return repo.Comment{}, fmt.Errorf("%w: comment body exceeds %d bytes", ErrInvalid, MaxCommentBytes)
	}
	vis := orDefault(visibility, "public")
	if vis != "public" && vis != "internal" {
		return repo.Comment{}, fmt.Errorf("%w: visibility must be public or internal", ErrInvalid)
	}
	k := orDefault(kind, "comment")
	if k != "comment" && k != "work_note" {
		return repo.Comment{}, fmt.Errorf("%w: kind must be comment or work_note", ErrInvalid)
	}
	if k == "work_note" && vis == "public" {
		return repo.Comment{}, fmt.Errorf("%w: work notes must be internal", ErrInvalid)
	}
	if (vis == "internal" || k == "work_note") && !g.Allows(authz.TicketsAssign) {
		return repo.Comment{}, fmt.Errorf("%w: internal notes need %s", authz.ErrDenied{}, authz.TicketsAssign)
	}

	var out repo.Comment
	err = db.RunInTenantTx(ctx, s.pool, a.TenantID, func(ctx context.Context, q db.Querier) error {
		r := repo.NewTickets(q)
		ownOnly, restricted := ticketViewers(a, g)
		// First the visibility check through the normal read path (a requester may only
		// comment on their own tickets), then the lock for the write itself.
		if _, err := r.GetTicketVisible(ctx, a.TenantID, idOrNumber, ownOnly, restricted); errors.Is(err, repo.ErrTicketNotFound) {
			return ErrNotFound
		} else if err != nil {
			return err
		}
		tkt, err := r.GetTicketForUpdate(ctx, a.TenantID, idOrNumber, ownOnly, restricted)
		if errors.Is(err, repo.ErrTicketNotFound) {
			return ErrNotFound
		} else if err != nil {
			return err
		}
		canMutate, err := canMutateTicket(ctx, r, tkt, a, g)
		if err != nil {
			return err
		}
		if !canMutate {
			return fmt.Errorf("%w: commenting requires ticket ownership, assignment, or a write permission", authz.ErrDenied{})
		}
		if opt.ExpectedVersion != nil && tkt.Version != *opt.ExpectedVersion {
			return fmt.Errorf("%w: ticket is at version %d, expected %d", ErrCollisionDetected, tkt.Version, *opt.ExpectedVersion)
		}
		if strings.TrimSpace(opt.LastCommentID) != "" {
			latestID, err := r.LatestCommentID(ctx, a.TenantID, tkt.ID, g.Allows(authz.TicketsAssign))
			if err != nil {
				return err
			}
			if latestID != "" && latestID != strings.TrimSpace(opt.LastCommentID) {
				return fmt.Errorf("%w: a newer comment (%s) arrived since %s", ErrCollisionDetected, latestID, opt.LastCommentID)
			}
		}
		if vis == "public" && (tkt.StatusCategory == "closed" || tkt.StatusCategory == "canceled") {
			return fmt.Errorf("%w: reopen the ticket before replying", ErrClosed)
		}
		c, err := r.AddComment(ctx, a.TenantID, tkt.ID, a.UserID, body, vis, k, a.Email)
		if err != nil {
			return err
		}
		authorIsRequester := tkt.RequesterID != nil && *tkt.RequesterID == a.UserID
		// Staff public replies and staff transitions share the SLA first-response
		// definition: anyone who is not the requester.
		if vis == "public" && !authorIsRequester && tkt.FirstResponseAt == nil {
			now := s.clk.Now()
			if _, err := r.UpdateTicket(ctx, a.TenantID, tkt.ID, map[string]any{"first_response_at": now}); err != nil {
				return err
			}
		}
		isRequesterReply := vis == "public" && (authorIsRequester || !g.Allows(authz.TicketsAssign))
		// A customer reply on a pending or resolved ticket follows the workflow
		// back to an open status so SLA and routing see a real transition.
		if isRequesterReply && (tkt.StatusCategory == "pending" || tkt.StatusCategory == "resolved") && tkt.Status != "awaiting_approval" {
			statuses, err := r.Statuses(ctx, a.TenantID, tkt.TicketTypeID)
			if err != nil {
				return err
			}
			edges, err := r.Transitions(ctx, a.TenantID, tkt.TicketTypeID)
			if err != nil {
				return err
			}
			if target := pickReopenStatus(edges, tkt.Status, statuses); target != "" {
				reopenCtx := context.WithValue(ctx, transitionOptKey{}, transitionOpts{system: true, commentSatisfied: true})
				moved, _, terr := s.Transition(reopenCtx, tkt.ID, TransitionInput{To: target})
				if terr != nil && !errors.Is(terr, ErrTransition) && !errors.Is(terr, ErrClosed) {
					return terr
				}
				if terr == nil {
					tkt = moved
				}
			}
		}
		if err := r.AddActivity(ctx, a.TenantID, tkt.ID, a.UserID, a.Email, via(ctx),
			"commented", vis, "", truncate(body, 200), nil); err != nil {
			return err
		}
		if err := r.AppendOutbox(ctx, repo.OutboxEvent{
			TenantID: a.TenantID, AggregateType: "ticket", AggregateID: tkt.ID,
			EventType: "ticket.commented",
			Payload: eventPayload(map[string]any{
				"number": tkt.Number, "visibility": vis, "kind": k, "actor": a.UserID,
			}),
		}); err != nil {
			return err
		}
		if s.sla != nil && vis == "public" {
			ev := SLAEvent{Kind: "comment", Visibility: vis, AuthorIsRequester: authorIsRequester}
			if err := s.sla.OnTicketEvent(ctx, tkt, ev); err != nil {
				return err
			}
		}
		if s.router != nil {
			if _, err := s.router.ApplyOnUpdate(ctx, tkt, "comment_added"); err != nil {
				return err
			}
		}
		out = c
		return nil
	})
	return out, badText(err)
}

// Comments returns the conversation; internal notes appear only for staff.
func (s *Service) Comments(ctx context.Context, idOrNumber string) ([]repo.Comment, error) {
	tkt, err := s.Get(ctx, idOrNumber)
	if err != nil {
		return nil, err
	}
	return s.CommentsFor(ctx, tkt)
}

// CommentsFor lists comments on a ticket the caller already resolved; the
// read permission is checked here even though the fetch enforced visibility.
func (s *Service) CommentsFor(ctx context.Context, tkt repo.Ticket) ([]repo.Comment, error) {
	if err := authz.Require(ctx, authz.TicketsRead); err != nil {
		return nil, err
	}
	a, ok := tenant.FromContext(ctx)
	if !ok {
		return nil, fmt.Errorf("tickets: no actor on context: %w", authz.ErrDenied{})
	}
	g, _ := authz.GrantFrom(ctx)
	return s.repo(ctx).ListComments(ctx, a.TenantID, tkt.ID, g.Allows(authz.TicketsAssign), 200)
}

// Timeline returns the immutable activity log. Internal comment bodies are
// stored on the activity row; callers who cannot read work notes still see
// that a note was added, but not its text.
func (s *Service) Timeline(ctx context.Context, idOrNumber string) ([]repo.Activity, error) {
	tkt, err := s.Get(ctx, idOrNumber)
	if err != nil {
		return nil, err
	}
	a, ok := tenant.FromContext(ctx)
	if !ok {
		return nil, fmt.Errorf("tickets: no actor on context: %w", authz.ErrDenied{})
	}
	acts, err := s.repo(ctx).ListActivities(ctx, a.TenantID, tkt.ID, 500)
	if err != nil {
		return nil, err
	}
	g, _ := authz.GrantFrom(ctx)
	return redactInternalTimeline(acts, g.Allows(authz.TicketsAssign)), nil
}

// redactInternalTimeline blanks the body snippet of an internal comment when
// the caller lacks tickets:assign. Comments() already omits those rows; the
// timeline must not put the same text back in new_value.
func redactInternalTimeline(acts []repo.Activity, canReadInternal bool) []repo.Activity {
	if canReadInternal || len(acts) == 0 {
		return acts
	}
	out := make([]repo.Activity, len(acts))
	copy(out, acts)
	for i := range out {
		if out[i].Action == "commented" && out[i].Field == "internal" {
			out[i].NewValue = ""
		}
	}
	return out
}

// terminalStatusCategory is true for workflow categories that end a ticket.
// Create rejects them; pending and open (including awaiting_approval) are not
// terminal.
func terminalStatusCategory(category string) bool {
	switch category {
	case "resolved", "closed", "canceled":
		return true
	default:
		return false
	}
}

func eventPayload(v any) json.RawMessage {
	b, err := json.Marshal(v)
	if err != nil {
		return json.RawMessage(`{}`)
	}
	return b
}

func validateLabel(name, value string) error {
	if len([]rune(strings.TrimSpace(value))) > MaxCategoryRunes {
		return fmt.Errorf("%w: %s exceeds %d characters", ErrInvalid, name, MaxCategoryRunes)
	}
	return nil
}

func validateDueAt(now, due time.Time) error {
	if due.IsZero() {
		return fmt.Errorf("%w: due_at is not a valid time", ErrInvalid)
	}
	earliest := time.Date(2000, 1, 1, 0, 0, 0, 0, time.UTC)
	if due.Before(earliest) || due.After(now.AddDate(10, 0, 0)) {
		return fmt.Errorf("%w: due_at is out of range", ErrInvalid)
	}
	return nil
}

// requesterStatusAllowed lets catalog orders use a pending status while
// refusing an arbitrary open status from someone who cannot update tickets.
func requesterStatusAllowed(g authz.Grant, requested, defaultName, category string) error {
	if g.Allows(authz.TicketsUpdate) || g.Allows(authz.TicketsTransition) {
		return nil
	}
	requested = strings.ToLower(strings.TrimSpace(requested))
	if requested == "" || requested == strings.ToLower(strings.TrimSpace(defaultName)) {
		return nil
	}
	if category == "pending" {
		return nil
	}
	return fmt.Errorf("%w: requesters cannot choose the initial status", ErrInvalid)
}

func pickReopenStatus(edges []repo.Transition, from string, statuses []repo.Status) string {
	open := map[string]bool{}
	for _, st := range statuses {
		if st.Category == "open" {
			open[st.Name] = true
		}
	}
	var first string
	for _, e := range edges {
		if e.FromStatus != from || !open[e.ToStatus] {
			continue
		}
		if e.ToStatus == "in_progress" {
			return e.ToStatus
		}
		if first == "" {
			first = e.ToStatus
		}
	}
	return first
}

// LinkKinds are the relationship names clients may use.
var LinkKinds = []string{"parent_of", "child_of", "related_to", "duplicate_of", "caused_by"}

// AddLink relates two tickets after checking both are visible to the caller.
func (s *Service) AddLink(ctx context.Context, fromID, toID, kind string) error {
	a, g, err := actorFrom(ctx)
	if err != nil {
		return err
	}
	if err := authz.Require(ctx, authz.TicketsUpdate); err != nil {
		return err
	}
	if !contains(LinkKinds, kind) {
		return fmt.Errorf("%w: kind must be one of %s", ErrInvalid, strings.Join(LinkKinds, ", "))
	}
	src, err := s.Get(ctx, fromID)
	if err != nil {
		return err
	}
	dst, err := s.Get(ctx, toID)
	if err != nil {
		return err
	}
	if src.ID == dst.ID {
		return fmt.Errorf("%w: a ticket cannot link to itself", ErrInvalid)
	}
	_ = g
	return db.RunInTenantTx(ctx, s.pool, a.TenantID, func(ctx context.Context, q db.Querier) error {
		r := repo.NewTickets(q)
		if err := r.AddLink(ctx, a.TenantID, src.ID, dst.ID, kind, a.UserID); err != nil {
			if errors.Is(err, repo.ErrTicketNotFound) {
				return ErrNotFound
			}
			if errors.Is(err, repo.ErrLinkExists) {
				// A second parent_of/duplicate_of for the same ticket: the
				// constraint is real, but the client deserves prose, not 500.
				return fmt.Errorf("%w: a ticket has at most one %s target; remove the existing link first", ErrInvalid, kind)
			}
			return err
		}
		if err := r.AddActivity(ctx, a.TenantID, src.ID, a.UserID, a.Email, via(ctx),
			"linked", kind, "", dst.Number, nil); err != nil {
			return err
		}
		return r.AppendOutbox(ctx, repo.OutboxEvent{
			TenantID: a.TenantID, AggregateType: "ticket", AggregateID: src.ID,
			EventType: "ticket.linked",
			Payload: eventPayload(map[string]any{
				"number": src.Number, "kind": kind, "target": dst.Number,
			}),
		})
	})
}

// RemoveLink deletes a relationship.
func (s *Service) RemoveLink(ctx context.Context, linkID string) error {
	a, _, err := actorFrom(ctx)
	if err != nil {
		return err
	}
	if err := authz.Require(ctx, authz.TicketsUpdate); err != nil {
		return err
	}
	return db.RunInTenantTx(ctx, s.pool, a.TenantID, func(ctx context.Context, q db.Querier) error {
		r := repo.NewTickets(q)
		sourceID, targetID, kind, err := r.RemoveLink(ctx, a.TenantID, linkID)
		if errors.Is(err, repo.ErrTicketNotFound) {
			return ErrNotFound
		}
		if err != nil {
			return err
		}
		return r.AppendOutbox(ctx, repo.OutboxEvent{
			TenantID: a.TenantID, AggregateType: "ticket", AggregateID: sourceID,
			EventType: "ticket.unlinked",
			Payload: eventPayload(map[string]any{
				"source_id": sourceID, "target_id": targetID, "kind": kind, "actor": a.UserID,
			}),
		})
	})
}

// Links lists relationships from this ticket's point of view.
func (s *Service) Links(ctx context.Context, idOrNumber string) ([]repo.Link, error) {
	tkt, err := s.Get(ctx, idOrNumber)
	if err != nil {
		return nil, err
	}
	return s.LinksFor(ctx, tkt)
}

// LinksFor lists links on a ticket the caller already resolved. Visibility was
// enforced by the fetch; the read permission is still checked here so no
// caller can reach sub-resource data without it.
func (s *Service) LinksFor(ctx context.Context, tkt repo.Ticket) ([]repo.Link, error) {
	a, _, err := actorFrom(ctx)
	if err != nil {
		return nil, err
	}
	if err := authz.Require(ctx, authz.TicketsRead); err != nil {
		return nil, err
	}
	return s.repo(ctx).ListLinks(ctx, a.TenantID, tkt.ID)
}

// Watch starts (or keeps) the caller following a ticket.
func (s *Service) Watch(ctx context.Context, idOrNumber string) error {
	a, _, err := actorFrom(ctx)
	if err != nil {
		return err
	}
	if err := authz.Require(ctx, authz.TicketsRead); err != nil {
		return err
	}
	tkt, err := s.Get(ctx, idOrNumber)
	if err != nil {
		return err
	}
	return db.RunInTenantTx(ctx, s.pool, a.TenantID, func(ctx context.Context, q db.Querier) error {
		r := repo.NewTickets(q)
		if err := r.WatchTicket(ctx, a.TenantID, tkt.ID, a.UserID); err != nil {
			return err
		}
		return r.AppendOutbox(ctx, repo.OutboxEvent{
			TenantID: a.TenantID, AggregateType: "ticket", AggregateID: tkt.ID,
			EventType: "ticket.watched",
			Payload: eventPayload(map[string]any{
				"number": tkt.Number, "actor": a.UserID, "user_id": a.UserID,
			}),
		})
	})
}

// Unwatch stops following a ticket.
func (s *Service) Unwatch(ctx context.Context, idOrNumber string) error {
	a, _, err := actorFrom(ctx)
	if err != nil {
		return err
	}
	if err := authz.Require(ctx, authz.TicketsRead); err != nil {
		return err
	}
	tkt, err := s.Get(ctx, idOrNumber)
	if err != nil {
		return err
	}
	return db.RunInTenantTx(ctx, s.pool, a.TenantID, func(ctx context.Context, q db.Querier) error {
		r := repo.NewTickets(q)
		if err := r.UnwatchTicket(ctx, a.TenantID, tkt.ID, a.UserID); err != nil {
			return err
		}
		return r.AppendOutbox(ctx, repo.OutboxEvent{
			TenantID: a.TenantID, AggregateType: "ticket", AggregateID: tkt.ID,
			EventType: "ticket.unwatched",
			Payload: eventPayload(map[string]any{
				"number": tkt.Number, "actor": a.UserID, "user_id": a.UserID,
			}),
		})
	})
}

// Participants lists who follows a ticket.
func (s *Service) Participants(ctx context.Context, idOrNumber string) ([]repo.Participant, error) {
	tkt, err := s.Get(ctx, idOrNumber)
	if err != nil {
		return nil, err
	}
	a, ok := tenant.FromContext(ctx)
	if !ok {
		return nil, fmt.Errorf("tickets: no actor on context: %w", authz.ErrDenied{})
	}
	if err := authz.Require(ctx, authz.TicketsRead); err != nil {
		return nil, err
	}
	return s.repo(ctx).ListParticipants(ctx, a.TenantID, tkt.ID)
}

// Delete removes a ticket outright. Kept separate from closing: closing is a workflow
// move, deleting is an admin cleanup of junk.
func (s *Service) Delete(ctx context.Context, idOrNumber string) (repo.Ticket, error) {
	a, g, err := actorFrom(ctx)
	if err != nil {
		return repo.Ticket{}, err
	}
	if err := authz.Require(ctx, authz.TicketsDelete); err != nil {
		return repo.Ticket{}, err
	}
	var out repo.Ticket
	err = db.RunInTenantTx(ctx, s.pool, a.TenantID, func(ctx context.Context, q db.Querier) error {
		r := repo.NewTickets(q)
		ownOnly, restricted := ticketViewers(a, g)
		tkt, err := r.GetTicketForUpdate(ctx, a.TenantID, idOrNumber, ownOnly, restricted)
		if errors.Is(err, repo.ErrTicketNotFound) {
			return ErrNotFound
		} else if err != nil {
			return err
		}
		if err := r.AppendOutbox(ctx, repo.OutboxEvent{
			TenantID: a.TenantID, AggregateType: "ticket", AggregateID: tkt.ID,
			EventType: "ticket.deleted",
			Payload:   eventPayload(map[string]any{"number": tkt.Number, "title": tkt.Title}),
		}); err != nil {
			return err
		}
		if err := r.DeleteTicket(ctx, a.TenantID, tkt.ID); err != nil {
			return err
		}
		out = tkt
		return nil
	})
	return out, err
}

// Merge folds a duplicate source ticket into a canonical target ticket inside
// one transaction: locks both rows in ascending UUID order, copies watchers,
// attachments, and CIs, posts cross-reference notes on both timelines, cancels
// the source ticket's running/paused SLA timers, and marks the source closed
// with merged_into_id pointing at the target.
func (s *Service) Merge(ctx context.Context, sourceRef, targetRef, reason string) (repo.Ticket, error) {
	a, g, err := actorFrom(ctx)
	if err != nil {
		return repo.Ticket{}, err
	}
	if err := authz.Require(ctx, authz.TicketsUpdate); err != nil {
		return repo.Ticket{}, err
	}
	if err := authz.Require(ctx, authz.TicketsTransition); err != nil {
		return repo.Ticket{}, err
	}
	sourceRef = strings.TrimSpace(sourceRef)
	targetRef = strings.TrimSpace(targetRef)
	if sourceRef == "" || targetRef == "" {
		return repo.Ticket{}, fmt.Errorf("%w: source and into ticket references are required", ErrInvalid)
	}

	var out repo.Ticket
	err = db.RunInTenantTx(ctx, s.pool, a.TenantID, func(ctx context.Context, q db.Querier) error {
		r := repo.NewTickets(q)
		ownOnly, restricted := ticketViewers(a, g)
		srcPeek, err := r.GetTicketVisible(ctx, a.TenantID, sourceRef, ownOnly, restricted)
		if errors.Is(err, repo.ErrTicketNotFound) {
			return ErrNotFound
		} else if err != nil {
			return err
		}
		tgtPeek, err := r.GetTicketVisible(ctx, a.TenantID, targetRef, ownOnly, restricted)
		if errors.Is(err, repo.ErrTicketNotFound) {
			return ErrNotFound
		} else if err != nil {
			return err
		}
		if srcPeek.ID == tgtPeek.ID {
			return fmt.Errorf("%w: cannot merge a ticket into itself", ErrInvalid)
		}
		if srcPeek.MergedIntoID != nil {
			return fmt.Errorf("%w: %s is already merged", ErrClosed, srcPeek.Number)
		}
		if tgtPeek.MergedIntoID != nil {
			return fmt.Errorf("%w: target %s was itself merged into another ticket", ErrInvalid, tgtPeek.Number)
		}

		// Lock in deterministic UUID order to prevent AB/BA deadlocks.
		firstID, secondID := srcPeek.ID, tgtPeek.ID
		if firstID > secondID {
			firstID, secondID = secondID, firstID
		}
		if _, err := r.GetTicketForUpdate(ctx, a.TenantID, firstID, ownOnly, restricted); err != nil {
			if errors.Is(err, repo.ErrTicketNotFound) {
				return ErrNotFound
			}
			return err
		}
		if _, err := r.GetTicketForUpdate(ctx, a.TenantID, secondID, ownOnly, restricted); err != nil {
			if errors.Is(err, repo.ErrTicketNotFound) {
				return ErrNotFound
			}
			return err
		}
		src, err := r.GetTicketVisible(ctx, a.TenantID, srcPeek.ID, ownOnly, restricted)
		if err != nil {
			return err
		}
		tgt, err := r.GetTicketVisible(ctx, a.TenantID, tgtPeek.ID, ownOnly, restricted)
		if err != nil {
			return err
		}
		if tgt.StatusCategory == "resolved" || tgt.StatusCategory == "closed" || tgt.StatusCategory == "canceled" || strings.EqualFold(tgt.Status, "merged") {
			return fmt.Errorf("%w: target %s is already terminal", ErrInvalid, tgt.Number)
		}

		statuses, err := r.Statuses(ctx, a.TenantID, src.TicketTypeID)
		if err != nil {
			return err
		}
		closedStatus := "closed"
		for _, st := range statuses {
			if st.Category == "closed" || st.Category == "canceled" {
				closedStatus = st.Name
				break
			}
			if st.IsFinal {
				closedStatus = st.Name
			}
		}

		now := s.clk.Now().UTC()
		if err := r.MergeTicketTransfers(ctx, a.TenantID, src.ID, tgt.ID, closedStatus, a.UserID, now); err != nil {
			return err
		}

		note := strings.TrimSpace(reason)
		srcNote := fmt.Sprintf("Merged into %s.", tgt.Number)
		tgtNote := fmt.Sprintf("Merged duplicate %s (%s) into this ticket.", src.Number, src.Title)
		if note != "" {
			srcNote += " Reason: " + note
			tgtNote += " Reason: " + note
		}
		if strings.TrimSpace(src.Description) != "" {
			tgtNote += "\n\n---\n**" + src.Number + " description:**\n" + src.Description
		}
		if _, err := r.AddComment(ctx, a.TenantID, src.ID, a.UserID, srcNote, "public", "comment", a.Email); err != nil {
			return err
		}
		if _, err := r.AddComment(ctx, a.TenantID, tgt.ID, a.UserID, tgtNote, "internal", "work_note", a.Email); err != nil {
			return err
		}
		if err := r.AddActivity(ctx, a.TenantID, src.ID, a.UserID, a.Email, via(ctx),
			"merged_into", "merged_into_id", src.Status, tgt.Number, nil); err != nil {
			return err
		}
		if err := r.AddActivity(ctx, a.TenantID, tgt.ID, a.UserID, a.Email, via(ctx),
			"merged_from", "duplicate", "", src.Number, nil); err != nil {
			return err
		}
		if err := r.AppendOutbox(ctx, repo.OutboxEvent{
			TenantID: a.TenantID, AggregateType: "ticket", AggregateID: tgt.ID,
			EventType: "ticket.merged",
			Payload: eventPayload(map[string]any{
				"source_id": src.ID, "source_number": src.Number, "source_title": src.Title,
				"target_id": tgt.ID, "target_number": tgt.Number, "target_title": tgt.Title,
				"number": tgt.Number, "title": tgt.Title, "actor": a.UserID,
				"requester_id": deref(src.RequesterID), "assignee_id": deref(src.AssigneeID),
				"target_requester_id": deref(tgt.RequesterID), "target_assignee_id": deref(tgt.AssigneeID),
			}),
		}); err != nil {
			return err
		}
		out, err = r.GetTicketVisible(ctx, a.TenantID, tgt.ID, ownOnly, restricted)
		return err
	})
	return out, badText(err)
}

// ReportPresence records that the current agent is viewing or typing on a ticket
// and returns the active peer list (excluding expired entries > 45s old).
func (s *Service) ReportPresence(ctx context.Context, idOrNumber, state string) ([]PresenceEntry, error) {
	a, _, err := actorFrom(ctx)
	if err != nil {
		return nil, err
	}
	if err := authz.Require(ctx, authz.TicketsRead); err != nil {
		return nil, err
	}
	tkt, err := s.Get(ctx, idOrNumber)
	if err != nil {
		return nil, err
	}
	if state != "typing" {
		state = "viewing"
	}
	now := s.clk.Now().UTC()
	key := a.TenantID + ":" + tkt.ID

	s.presenceMu.Lock()
	if s.presence == nil {
		s.presence = map[string]map[string]PresenceEntry{}
	}
	room, ok := s.presence[key]
	if !ok {
		room = map[string]PresenceEntry{}
		s.presence[key] = room
	}
	name := a.Name
	if name == "" {
		name = a.Email
	}
	room[a.UserID] = PresenceEntry{
		UserID:    a.UserID,
		Name:      name,
		State:     state,
		UpdatedAt: now,
	}
	out := collectActivePresenceLocked(room, now)
	if len(room) == 0 {
		delete(s.presence, key)
	}
	s.presenceMu.Unlock()
	return out, nil
}

// ListPresence returns the active agents viewing or typing on a ticket.
func (s *Service) ListPresence(ctx context.Context, idOrNumber string) ([]PresenceEntry, error) {
	a, _, err := actorFrom(ctx)
	if err != nil {
		return nil, err
	}
	if err := authz.Require(ctx, authz.TicketsRead); err != nil {
		return nil, err
	}
	tkt, err := s.Get(ctx, idOrNumber)
	if err != nil {
		return nil, err
	}
	now := s.clk.Now().UTC()
	key := a.TenantID + ":" + tkt.ID

	s.presenceMu.Lock()
	room := s.presence[key]
	out := collectActivePresenceLocked(room, now)
	if len(room) == 0 {
		delete(s.presence, key)
	}
	s.presenceMu.Unlock()
	return out, nil
}

func collectActivePresenceLocked(room map[string]PresenceEntry, now time.Time) []PresenceEntry {
	out := []PresenceEntry{}
	for uid, entry := range room {
		if now.Sub(entry.UpdatedAt) > 45*time.Second {
			delete(room, uid)
			continue
		}
		out = append(out, entry)
	}
	return out
}

// ---------------------------------------------------------------------------
// Bulk operations
// ---------------------------------------------------------------------------

// BulkInput applies one change to many tickets. Each ticket is authorized and audited
// on its own, and one rejection does not undo the others.
type BulkInput struct {
	IDs        []string
	AssigneeID string
	Unassign   bool
	Priority   string
	Status     string
	Comment    string
	AddTags    []string
}

// BulkResultItem is the outcome for one ticket.
type BulkResultItem struct {
	ID     string `json:"id"`
	Number string `json:"number,omitempty"`
	OK     bool   `json:"ok"`
	Error  string `json:"error,omitempty"`
}

// BulkResult reports per-ticket outcomes.
type BulkResult struct {
	Requested int              `json:"requested"`
	Succeeded int              `json:"succeeded"`
	Failed    int              `json:"failed"`
	Items     []BulkResultItem `json:"items"`
}

// Bulk runs the requested change over each id.
func (s *Service) Bulk(ctx context.Context, in BulkInput) (BulkResult, error) {
	a, g, err := actorFrom(ctx)
	if err != nil {
		return BulkResult{}, err
	}
	if len(in.IDs) == 0 {
		return BulkResult{}, fmt.Errorf("%w: ids is required", ErrInvalid)
	}
	if len(in.IDs) > 100 {
		return BulkResult{}, fmt.Errorf("%w: bulk is limited to 100 tickets per call", ErrInvalid)
	}
	if in.AssigneeID == "" && !in.Unassign && in.Priority == "" && in.Status == "" && len(in.AddTags) == 0 {
		return BulkResult{}, fmt.Errorf("%w: nothing requested (set assignee_id, unassign, priority, status or add_tags)", ErrInvalid)
	}

	res := BulkResult{Requested: len(in.IDs), Items: make([]BulkResultItem, 0, len(in.IDs))}
	for _, id := range in.IDs {
		item := BulkResultItem{ID: id}
		var err error

		// Status goes through the workflow engine even in bulk: a bulk close must satisfy
		// the same guards as a single close, or bulk becomes the back door around workflow.
		if in.Status != "" {
			_, _, err = s.Transition(ctx, id, TransitionInput{To: in.Status, Comment: in.Comment})
		}
		if err == nil && (in.AssigneeID != "" || in.Unassign) {
			patch := UpdateInput{Unassign: in.Unassign}
			if in.AssigneeID != "" {
				aid := in.AssigneeID
				patch.AssigneeID = &aid
			}
			_, err = s.Update(ctx, id, patch)
		}
		if err == nil && in.Priority != "" {
			prio := in.Priority
			_, err = s.Update(ctx, id, UpdateInput{Priority: &prio})
		}
		if err == nil && len(in.AddTags) > 0 {
			err = s.addTags(ctx, id, in.AddTags)
		}

		switch {
		case err == nil:
			item.OK = true
			res.Succeeded++
		case isExpectedFailure(err):
			// Reported per row rather than as a request failure: partial success is the
			// normal, useful answer for a bulk edit.
			item.Error = err.Error()
			res.Failed++
		default:
			s.log.Error("bulk ticket update failed", "err", err, "ticket", id, "actor", a.UserID, "role", g.Role)
			item.Error = "internal error"
			res.Failed++
		}
		res.Items = append(res.Items, item)
	}
	return res, nil
}

// isExpectedFailure distinguishes "the caller asked for something not allowed here"
// (a per-row answer) from "the server had a problem" (worth an error log).
func isExpectedFailure(err error) bool {
	var denied authz.ErrDenied
	switch {
	case errors.As(err, &denied):
		return true
	case errors.Is(err, ErrNotFound), errors.Is(err, ErrInvalid),
		errors.Is(err, ErrTransition), errors.Is(err, ErrClosed),
		errors.Is(err, ErrVersionConflict):
		return true
	}
	return false
}

func (s *Service) addTags(ctx context.Context, idOrNumber string, tags []string) error {
	tkt, err := s.Get(ctx, idOrNumber)
	if err != nil {
		return err
	}
	merged := cleanTags(append(append([]string{}, tkt.Tags...), tags...))
	_, err = s.Update(ctx, tkt.ID, UpdateInput{Tags: &merged})
	return err
}

// ---------------------------------------------------------------------------
// Attachments
// ---------------------------------------------------------------------------

// MaxAttachmentBytes bounds an upload so a rogue client cannot fill the disk.
const MaxAttachmentBytes = 25 << 20

var unsafeName = regexp.MustCompile(`[^A-Za-z0-9._-]+`)

// PutAttachment stores a file on a ticket for staff or an involved participant.
func (s *Service) PutAttachment(ctx context.Context, idOrNumber, fileName, contentType string, body io.Reader) (repo.Attachment, error) {
	a, g, err := actorFrom(ctx)
	if err != nil {
		return repo.Attachment{}, err
	}
	if s.store == nil {
		return repo.Attachment{}, ErrNoStorage
	}
	if err := authz.Require(ctx, authz.TicketsRead); err != nil {
		return repo.Attachment{}, err
	}
	tkt, err := s.Get(ctx, idOrNumber)
	if err != nil {
		return repo.Attachment{}, err
	}
	canMutate, err := canMutateTicket(ctx, s.repo(ctx), tkt, a, g)
	if err != nil {
		return repo.Attachment{}, err
	}
	if !canMutate {
		return repo.Attachment{}, fmt.Errorf("%w: attaching files requires ticket ownership, assignment, or a write permission", authz.ErrDenied{})
	}
	name := path.Base(strings.TrimSpace(fileName))
	if name == "." || name == "/" || name == "" {
		return repo.Attachment{}, fmt.Errorf("%w: file_name is required", ErrInvalid)
	}
	safe := unsafeName.ReplaceAllString(name, "_")
	if safe == "" || safe == "." {
		safe = "attachment"
	}

	// Cap the read before buffering so a huge body never lands in memory.
	buf, err := io.ReadAll(io.LimitReader(body, MaxAttachmentBytes+1))
	if err != nil {
		return repo.Attachment{}, err
	}
	if int64(len(buf)) > MaxAttachmentBytes {
		return repo.Attachment{}, fmt.Errorf("%w: attachment exceeds %d bytes", ErrInvalid, MaxAttachmentBytes)
	}
	digest := sha256.Sum256(buf)
	sum := hex.EncodeToString(digest[:])
	key := fmt.Sprintf("%s/%s/%s-%s", a.TenantID, tkt.ID, sum[:16], safe)
	if contentType == "" {
		contentType = "application/octet-stream"
	}

	n, err := s.store.Put(ctx, key, bytes.NewReader(buf))
	if err != nil {
		return repo.Attachment{}, err
	}
	var att repo.Attachment
	err = db.RunInTenantTx(ctx, s.pool, a.TenantID, func(ctx context.Context, q db.Querier) error {
		r := repo.NewTickets(q)
		row, err := r.InsertAttachment(ctx, repo.Attachment{
			FileName: safe, ContentType: contentType, SizeBytes: n, SHA256: sum, StorageKey: key,
		}, a.TenantID, tkt.ID, a.UserID)
		if err != nil {
			return err
		}
		att = row
		return r.AddActivity(ctx, a.TenantID, tkt.ID, a.UserID, a.Email, via(ctx),
			"attachment", "", "", safe, eventPayload(map[string]any{"bytes": n}))
	})
	if err != nil {
		_ = s.store.Delete(ctx, key)
		return repo.Attachment{}, err
	}
	return att, nil
}

// OpenAttachment returns a reader for a file, after checking the caller may see the ticket.
func (s *Service) OpenAttachment(ctx context.Context, id string) (repo.Attachment, io.ReadCloser, error) {
	a, _, err := actorFrom(ctx)
	if err != nil {
		return repo.Attachment{}, nil, err
	}
	if err := authz.Require(ctx, authz.TicketsRead); err != nil {
		return repo.Attachment{}, nil, err
	}
	if s.store == nil {
		return repo.Attachment{}, nil, ErrNoStorage
	}
	att, err := s.repo(ctx).Attachment(ctx, a.TenantID, id)
	if errors.Is(err, repo.ErrAttachmentAbsent) {
		return att, nil, ErrNotFound
	} else if err != nil {
		return att, nil, err
	}
	if _, err := s.Get(ctx, att.TicketID); err != nil {
		return att, nil, err
	}
	rc, err := s.store.Open(ctx, att.StorageKey)
	if errors.Is(err, storage.ErrMissing) {
		return att, nil, ErrNotFound
	}
	return att, rc, err
}

// Attachments lists the files on a ticket.
func (s *Service) Attachments(ctx context.Context, idOrNumber string) ([]repo.Attachment, error) {
	tkt, err := s.Get(ctx, idOrNumber)
	if err != nil {
		return nil, err
	}
	return s.AttachmentsFor(ctx, tkt)
}

// AttachmentsFor lists attachments on a ticket the caller already resolved.
func (s *Service) AttachmentsFor(ctx context.Context, tkt repo.Ticket) ([]repo.Attachment, error) {
	if err := authz.Require(ctx, authz.TicketsRead); err != nil {
		return nil, err
	}
	a, ok := tenant.FromContext(ctx)
	if !ok {
		return nil, fmt.Errorf("tickets: no actor on context: %w", authz.ErrDenied{})
	}
	return s.repo(ctx).ListAttachments(ctx, a.TenantID, tkt.ID)
}

// ---------------------------------------------------------------------------
// helpers
// ---------------------------------------------------------------------------

// Withdraw is the requester's own close edge for a request that never left
// approval: it needs no tickets:transition because it is hard-scoped to the
// ticket's own requester and to the awaiting_approval state (the state has
// no other exit except Approve and Reject, both staff actions). Catalog
// cancellation uses it so a withdrawn request never leaves a live ticket
// behind — measured before: every rejected or cancelled catalog order leaked
// an open ticket onto the agent queue. The recorded history mirrors a real
// transition so consumers (notifications, timeline) see one consistent shape.
func (s *Service) Withdraw(ctx context.Context, idOrNumber, comment string) (repo.Ticket, error) {
	if err := authz.Require(ctx, authz.TicketsCreate); err != nil {
		return repo.Ticket{}, err
	}
	a, g, err := actorFrom(ctx)
	if err != nil {
		return repo.Ticket{}, err
	}
	body := strings.TrimSpace(comment)
	if body == "" {
		return repo.Ticket{}, fmt.Errorf("%w: withdraw requires a comment explaining why", ErrInvalid)
	}
	var out repo.Ticket
	err = db.RunInTenantTx(ctx, s.pool, a.TenantID, func(ctx context.Context, q db.Querier) error {
		r := repo.NewTickets(q)
		ownOnly, restricted := ticketViewers(a, g)
		tkt, err := r.GetTicketForUpdate(ctx, a.TenantID, idOrNumber, ownOnly, restricted)
		if errors.Is(err, repo.ErrTicketNotFound) {
			return ErrNotFound
		} else if err != nil {
			return err
		}
		if tkt.RequesterID == nil || *tkt.RequesterID != a.UserID {
			return fmt.Errorf("%w: only the requester can withdraw this ticket", authz.ErrDenied{})
		}
		if tkt.Status != "awaiting_approval" {
			return fmt.Errorf("%w: %s is %s; only a request awaiting approval can be withdrawn",
				ErrTransition, tkt.Number, tkt.Status)
		}
		if _, err := r.Status(ctx, a.TenantID, tkt.TicketTypeID, "closed"); err != nil {
			return err // the type must actually have a closed status
		}
		updated, err := r.UpdateTicket(ctx, a.TenantID, tkt.ID, map[string]any{
			"status": "closed", "closed_at": s.clk.Now(), "closed_by": a.UserID,
		})
		if err != nil {
			return err
		}
		if s.sla != nil {
			if err := s.sla.OnTicketEvent(ctx, updated, SLAEvent{
				Kind: "transition", AuthorIsRequester: true, FromCategory: tkt.StatusCategory,
			}); err != nil {
				return err
			}
		}
		if _, err := r.AddComment(ctx, a.TenantID, tkt.ID, a.UserID, body, "public", "comment", a.Email); err != nil {
			return err
		}
		if err := r.AddActivity(ctx, a.TenantID, tkt.ID, a.UserID, a.Email, via(ctx),
			"transitioned", "status", tkt.Status, "closed",
			json.RawMessage(`{"label":"Withdrawn by requester"}`)); err != nil {
			return err
		}
		if s.auditor != nil {
			// Same governance contract as a real transition: state moves are
			// what auditors ask about, in-tx so rollback leaves no phantom.
			if err := s.auditor.Log(ctx, "ticket.transition", "ticket", tkt.Number,
				fmt.Sprintf("%s → closed", tkt.Status),
				map[string]any{"label": "Withdrawn by requester", "ticket_id": tkt.ID}); err != nil {
				return err
			}
		}
		if err := r.AppendOutbox(ctx, repo.OutboxEvent{
			TenantID: a.TenantID, AggregateType: "ticket", AggregateID: tkt.ID,
			EventType: "ticket.transitioned",
			Payload: eventPayload(map[string]any{
				"number": tkt.Number, "from": tkt.Status, "to": "closed",
				"label": "Withdrawn by requester", "actor": a.UserID,
			}),
		}); err != nil {
			return err
		}
		out = updated
		return nil
	})
	return out, err
}

func via(ctx context.Context) string {
	if a, ok := tenant.FromContext(ctx); ok && a.Via != "" {
		return a.Via
	}
	return "api"
}

func orDefault(v, def string) string {
	if s := strings.TrimSpace(v); s != "" {
		return s
	}
	return def
}

func strPtr(s string) *string {
	if s == "" {
		return nil
	}
	return &s
}

func toAny(v any) *string {
	if s, ok := v.(string); ok && s != "" {
		return &s
	}
	return nil
}

func deref(s *string) string {
	if s == nil {
		return ""
	}
	return *s
}

func truncate(s string, n int) string {
	r := []rune(s)
	if len(r) <= n {
		return s
	}
	return string(r[:n]) + "…"
}

func cleanTags(in []string) []string {
	seen := map[string]bool{}
	out := make([]string, 0, len(in))
	for _, t := range in {
		t = strings.ToLower(strings.TrimSpace(t))
		if t == "" || seen[t] {
			continue
		}
		seen[t] = true
		out = append(out, t)
	}
	return out
}

func currentOf(t repo.Ticket, col string) string {
	switch col {
	case "title":
		return t.Title
	case "description":
		return t.Description
	case "impact":
		return t.Impact
	case "urgency":
		return t.Urgency
	case "priority":
		return t.Priority
	case "category":
		return t.Category
	case "subcategory":
		return t.Subcategory
	case "assignee_id":
		return deref(t.AssigneeID)
	case "requester_id":
		return deref(t.RequesterID)
	}
	return ""
}

func sortedKeys(m map[string][2]string) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	// Stable ordering keeps the timeline (and tests) deterministic.
	sortStrings(out)
	return out
}

func sortStrings(s []string) {
	for i := 1; i < len(s); i++ {
		for j := i; j > 0 && s[j] < s[j-1]; j-- {
			s[j], s[j-1] = s[j-1], s[j]
		}
	}
}

func snapshotOf(t repo.Ticket) Snapshot {
	custom := map[string]any{}
	if len(t.CustomFields) > 0 {
		_ = json.Unmarshal(t.CustomFields, &custom)
	}
	return Snapshot{
		Ticket: map[string]string{
			"status": t.Status, "priority": t.Priority, "impact": t.Impact, "urgency": t.Urgency,
			"category": t.Category, "subcategory": t.Subcategory, "type": t.TypeName,
			"assignee_id": deref(t.AssigneeID), "requester_id": deref(t.RequesterID),
			"source": t.Source, "title": t.Title, "description": t.Description,
			"tags": strings.Join(t.Tags, ","),
		},
		Custom: custom,
	}
}

// transitionFieldPatch is a transition's column updates with assignee and custom
// held aside. Assignee needs a permission and a membership check; custom must
// be merged into the stored document rather than written over it.
type transitionFieldPatch struct {
	cols        map[string]any
	custom      map[string]any
	hasCustom   bool
	assigneeSet bool
	assignee    string
}

// transitionFields maps the fields accepted alongside a transition onto columns.
// A non-string assignee_id is invalid: treating it as "" used to clear the
// assignee with no error.
func transitionFields(in map[string]any) (transitionFieldPatch, error) {
	out := transitionFieldPatch{cols: map[string]any{}}
	for k, v := range in {
		switch k {
		case "assignee_id":
			s, ok := v.(string)
			if !ok {
				return transitionFieldPatch{}, fmt.Errorf("%w: assignee_id must be a string", ErrInvalid)
			}
			out.assigneeSet = true
			out.assignee = s
		case "priority", "impact", "urgency", "category", "subcategory":
			s, _ := v.(string)
			if !ValidLevel(s) && (k == "priority" || k == "impact" || k == "urgency") {
				return transitionFieldPatch{}, fmt.Errorf("%w: %s must be one of %s", ErrInvalid, k, strings.Join(Levels, "|"))
			}
			out.cols[k] = s
		case "due_at":
			s, _ := v.(string)
			t, err := ParseTime(s)
			if err != nil {
				return transitionFieldPatch{}, fmt.Errorf("%w: due_at: %w", ErrInvalid, err)
			}
			out.cols["due_at"] = t
		case "custom":
			m, ok := v.(map[string]any)
			if !ok {
				return transitionFieldPatch{}, fmt.Errorf("%w: custom must be an object", ErrInvalid)
			}
			out.hasCustom = true
			out.custom = m
		default:
			return transitionFieldPatch{}, fmt.Errorf("%w: fields.%s cannot be set during a transition", ErrInvalid, k)
		}
	}
	return out, nil
}
