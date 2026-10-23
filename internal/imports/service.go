// Package imports is the bulk-ingest seam: CSV in, per-row verdicts out.
// It owns no SQL and no writes of its own — every row lands through the same
// service methods a human uses (invites, tickets.Create), so bulk and
// interactive can never drift in what they allow. Every import is dry-runnable
// first, because the honest answer to "what will this do to my tenant?" is
// "run it once and read the report".
package imports

import (
	"context"
	"crypto/sha256"
	"encoding/csv"
	"encoding/hex"
	"fmt"
	"io"
	"strings"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/shaneburrell/quikticket/internal/authn"
	"github.com/shaneburrell/quikticket/internal/authz"
	"github.com/shaneburrell/quikticket/internal/clock"
	"github.com/shaneburrell/quikticket/internal/config"
	"github.com/shaneburrell/quikticket/internal/db"
	"github.com/shaneburrell/quikticket/internal/repo"
	"github.com/shaneburrell/quikticket/internal/tenant"
	"github.com/shaneburrell/quikticket/internal/tickets"
)

const (
	maxRows    = 500
	inviteTTL  = 7 * 24 * time.Hour
	maxCellLen = 4000
)

// Row is one CSV line's verdict; Line is 1-based against the source text so
// people can Ctrl+F it.
type Row struct {
	Line   int    `json:"line"`
	Key    string `json:"key"`
	Status string `json:"status"` // invited | would_invite | skipped | created | would_create | failed
	Detail string `json:"detail,omitempty"`
	// InviteLink is the paste-able accept path, same shape as the interactive
	// invite. Present only when an invite was stored. Dry runs omit it, and
	// the secret is not written to logs.
	InviteLink string `json:"invite_link,omitempty"`
}

// Report summarizes one import run.
type Report struct {
	DryRun  bool   `json:"dry_run"`
	Total   int    `json:"total"`
	WouldDo int    `json:"would_do"`
	Did     int    `json:"did"`
	Skipped int    `json:"skipped"`
	Failed  int    `json:"failed"`
	Rows    []Row  `json:"rows"`
	Note    string `json:"note,omitempty"`
}

func (r *Report) add(row Row, did, would, skip, fail *int) {
	r.Rows = append(r.Rows, row)
	switch row.Status {
	case "invited", "created":
		*did++
	case "would_invite", "would_create":
		*would++
	case "skipped":
		*skip++
	default:
		*fail++
	}
	r.Total++
}

// Service runs imports as the calling actor: a manager importing tickets is
// bound by exactly the ticket permissions they hold.
type Service struct {
	cfg     *config.Config
	pool    *pgxpool.Pool
	tickets *tickets.Service
	clk     clock.Clock
}

// New wires the importer onto the same tickets service the API uses.
func New(cfg *config.Config, pool *pgxpool.Pool, ticketSvc *tickets.Service) *Service {
	return &Service{cfg: cfg, pool: pool, tickets: ticketSvc, clk: clock.Real{}}
}

func (s *Service) now() time.Time {
	if s.clk == nil {
		return clock.Real{}.Now()
	}
	return s.clk.Now()
}

func csvRows(data io.Reader) ([]([]string), error) {
	c := csv.NewReader(data)
	c.FieldsPerRecord = -1 // per-row width checked with the header instead
	c.TrimLeadingSpace = true
	rows, err := c.ReadAll()
	if err == io.ErrUnexpectedEOF || err == csv.ErrFieldCount {
		err = nil // ReadAll already aggregated; keep going with what parsed
	}
	if err != nil {
		return nil, fmt.Errorf("imports: not valid CSV: %w", err)
	}
	if len(rows) == 0 {
		return nil, fmt.Errorf("imports: empty CSV")
	}
	if len(rows) > maxRows+1 {
		return nil, fmt.Errorf("imports: too many rows (max %d, got %d)", maxRows, len(rows)-1)
	}
	return rows, nil
}

// header maps column name -> index (case-insensitive); returns error when a
// required column is missing.
func header(row []string, required ...string) (map[string]int, error) {
	h := map[string]int{}
	for i, name := range row {
		h[strings.ToLower(strings.TrimSpace(name))] = i
	}
	for _, r := range required {
		if _, ok := h[r]; !ok {
			return nil, fmt.Errorf("imports: CSV header must contain a %q column", r)
		}
	}
	return h, nil
}

func cell(row []string, h map[string]int, name string) string {
	i, ok := h[name]
	if !ok || i >= len(row) {
		return ""
	}
	v := strings.TrimSpace(row[i])
	r := []rune(v)
	if len(r) > maxCellLen {
		return string(r[:maxCellLen])
	}
	return v
}

// ---------------------------------------------------------------------------
// Users: CSV → invitations (never accounts — passwordless accounts out of a
// CSV would hand out identities; the invite keeps the human in the loop).
// ---------------------------------------------------------------------------

// ImportUsers invites every row of email,name,role CSV. Existing members and
// pending invites are skipped, never re-invited over.
func (s *Service) ImportUsers(ctx context.Context, data io.Reader, dryRun bool) (Report, error) {
	a, ok := tenant.FromContext(ctx)
	if !ok {
		return Report{}, fmt.Errorf("imports: no actor on context: %w", authz.ErrDenied{})
	}
	if err := authz.Require(ctx, authz.UserInvite); err != nil {
		return Report{}, err
	}
	rep := Report{DryRun: dryRun, Note: "users are invited, never created; a CSV cannot set anyone's password"}
	rows, err := csvRows(data)
	if err != nil {
		return rep, err
	}
	h, err := header(rows[0], "email")
	if err != nil {
		return rep, err
	}
	grant, ok := authz.GrantFrom(ctx)
	if !ok {
		return Report{}, fmt.Errorf("imports: no grant on context: %w", authz.ErrDenied{})
	}
	ident := repo.NewIdentity(s.pool)
	for i, row := range rows[1:] {
		line := i + 2 // header was line 1
		email := strings.ToLower(cell(row, h, "email"))
		role := strings.ToLower(cell(row, h, "role"))
		if role == "" {
			role = string(tenant.RoleRequester)
		}
		key := email
		if key == "" {
			key = strings.Join(row, ",")
		}
		switch {
		case !strings.Contains(email, "@") || strings.Count(email, "@") > 1:
			rep.add(Row{Line: line, Key: key, Status: "failed", Detail: "not an email"},
				&rep.Did, &rep.WouldDo, &rep.Skipped, &rep.Failed)
			continue
		case !isKnownRole(role):
			rep.add(Row{Line: line, Key: key, Status: "failed", Detail: "unknown role: " + role},
				&rep.Did, &rep.WouldDo, &rep.Skipped, &rep.Failed)
			continue
		case !authn.CanGrantRole(grant, role):
			rep.add(Row{Line: line, Key: key, Status: "failed", Detail: "role exceeds your permissions"},
				&rep.Did, &rep.WouldDo, &rep.Skipped, &rep.Failed)
			continue
		}
		state, err := ident.InviteStatus(ctx, a.TenantID, email)
		if err != nil {
			rep.add(Row{Line: line, Key: key, Status: "failed", Detail: err.Error()},
				&rep.Did, &rep.WouldDo, &rep.Skipped, &rep.Failed)
			continue
		}
		switch state {
		case "member":
			rep.add(Row{Line: line, Key: key, Status: "skipped", Detail: "already a member"},
				&rep.Did, &rep.WouldDo, &rep.Skipped, &rep.Failed)
			continue
		case "pending":
			rep.add(Row{Line: line, Key: key, Status: "skipped", Detail: "invite already pending"},
				&rep.Did, &rep.WouldDo, &rep.Skipped, &rep.Failed)
			continue
		}
		if dryRun {
			rep.add(Row{Line: line, Key: key, Status: "would_invite", Detail: "role " + role},
				&rep.Did, &rep.WouldDo, &rep.Skipped, &rep.Failed)
			continue
		}
		secret, err := authn.NewToken(32)
		if err != nil {
			rep.add(Row{Line: line, Key: key, Status: "failed", Detail: "token: " + err.Error()},
				&rep.Did, &rep.WouldDo, &rep.Skipped, &rep.Failed)
			continue
		}
		if _, err := ident.CreateInvite(ctx, a.TenantID, email, role,
			authn.HashToken(secret), a.UserID, s.now().Add(inviteTTL)); err != nil {
			rep.add(Row{Line: line, Key: key, Status: "failed", Detail: err.Error()},
				&rep.Did, &rep.WouldDo, &rep.Skipped, &rep.Failed)
			continue
		}
		rep.add(Row{Line: line, Key: key, Status: "invited", Detail: "role " + role,
			InviteLink: "/accept-invite?token=" + secret},
			&rep.Did, &rep.WouldDo, &rep.Skipped, &rep.Failed)
	}
	return rep, nil
}

// ---------------------------------------------------------------------------
// Tickets: CSV → tickets.Create (source 'import'), one honest verdict per row.
// ---------------------------------------------------------------------------

// ImportTickets files title,type,priority,description,requester CSV rows.
// A row naming a requester by email must match an existing member — the
// importer will not invent people (that is ImportUsers' job).
func (s *Service) ImportTickets(ctx context.Context, data io.Reader, dryRun bool) (Report, error) {
	a, ok := tenant.FromContext(ctx)
	if !ok {
		return Report{}, fmt.Errorf("imports: no actor on context: %w", authz.ErrDenied{})
	}
	if err := authz.Require(ctx, authz.TicketsCreate); err != nil {
		return Report{}, err
	}
	rep := Report{DryRun: dryRun, Note: "rows become tickets through the same service the UI uses: workflow, routing and SLA all apply"}
	rows, err := csvRows(data)
	if err != nil {
		return rep, err
	}
	h, err := header(rows[0], "title")
	if err != nil {
		return rep, err
	}
	ident := repo.NewIdentity(s.pool)
	knownTypes := map[string]bool{}
	if err := db.RunInTenantTx(ctx, s.pool, a.TenantID, func(ctx context.Context, q db.Querier) error {
		types, err := repo.NewTickets(q).TicketTypes(ctx, a.TenantID, true)
		if err != nil {
			return err
		}
		for _, t := range types {
			knownTypes[strings.ToLower(t.Name)] = true
		}
		return nil
	}); err != nil {
		return rep, fmt.Errorf("imports: ticket types: %w", err)
	}
	for i, row := range rows[1:] {
		line := i + 2
		title := cell(row, h, "title")
		typ := strings.ToLower(cell(row, h, "type"))
		if typ == "" {
			typ = "incident"
		}
		reqEmail := strings.ToLower(cell(row, h, "requester"))
		desc := cell(row, h, "description")
		if n := len([]rune(title)); n < 3 || n > tickets.MaxTitleLength {
			detail := "empty title"
			if title != "" {
				detail = fmt.Sprintf("title must be 3-%d characters", tickets.MaxTitleLength)
			}
			rep.add(Row{Line: line, Key: strings.Join(row, ","), Status: "failed", Detail: detail},
				&rep.Did, &rep.WouldDo, &rep.Skipped, &rep.Failed)
			continue
		}
		if !knownTypes[typ] {
			rep.add(Row{Line: line, Key: title, Status: "failed", Detail: "unknown type: " + typ},
				&rep.Did, &rep.WouldDo, &rep.Skipped, &rep.Failed)
			continue
		}
		in := tickets.CreateInput{
			Type:        typ,
			Title:       title,
			Description: desc,
			Priority:    strings.ToLower(cell(row, h, "priority")),
			Category:    cell(row, h, "category"),
			Source:      "import",
			Tags:        []string{importTag(row, h, typ, title, reqEmail, desc)},
		}
		if in.Priority != "" && !validPriority(in.Priority) {
			rep.add(Row{Line: line, Key: title, Status: "failed", Detail: "unknown priority: " + in.Priority},
				&rep.Did, &rep.WouldDo, &rep.Skipped, &rep.Failed)
			continue
		}
		if reqEmail != "" {
			uid, err := ident.UserIDByEmailInTenant(ctx, a.TenantID, reqEmail)
			if err != nil {
				rep.add(Row{Line: line, Key: title, Status: "failed",
					Detail: "no member with email " + reqEmail + " (import people first)"},
					&rep.Did, &rep.WouldDo, &rep.Skipped, &rep.Failed)
				continue
			}
			in.RequesterID = uid
		}
		found, err := s.importedTicket(ctx, a.TenantID, in.Tags[0])
		if err != nil {
			rep.add(Row{Line: line, Key: title, Status: "failed", Detail: err.Error()},
				&rep.Did, &rep.WouldDo, &rep.Skipped, &rep.Failed)
			continue
		}
		if found {
			rep.add(Row{Line: line, Key: title, Status: "skipped", Detail: "already imported"},
				&rep.Did, &rep.WouldDo, &rep.Skipped, &rep.Failed)
			continue
		}
		if dryRun {
			rep.add(Row{Line: line, Key: title, Status: "would_create", Detail: typ},
				&rep.Did, &rep.WouldDo, &rep.Skipped, &rep.Failed)
			continue
		}
		tkt, err := s.tickets.Create(ctx, in)
		if err != nil {
			rep.add(Row{Line: line, Key: title, Status: "failed", Detail: err.Error()},
				&rep.Did, &rep.WouldDo, &rep.Skipped, &rep.Failed)
			continue
		}
		rep.add(Row{Line: line, Key: title, Status: "created", Detail: tkt.Number},
			&rep.Did, &rep.WouldDo, &rep.Skipped, &rep.Failed)
	}
	return rep, nil
}

func isKnownRole(role string) bool {
	for _, r := range authz.Roles() {
		if string(r) == role {
			return true
		}
	}
	return false
}

func validPriority(p string) bool {
	switch p {
	case "critical", "high", "medium", "low":
		return true
	}
	return false
}

// importTag is a stable identity for one CSV row. An external_id or id column
// wins; otherwise the tag is a hash of the fields that define the ticket.
func importTag(row []string, h map[string]int, typ, title, requester, description string) string {
	key := cell(row, h, "external_id")
	if key == "" {
		key = cell(row, h, "id")
	}
	if key == "" {
		key = typ + "\n" + title + "\n" + requester + "\n" + description
	}
	sum := sha256.Sum256([]byte(key))
	return "import-" + hex.EncodeToString(sum[:8])
}

func (s *Service) importedTicket(ctx context.Context, tenantID, tag string) (bool, error) {
	var n int
	err := db.RunInTenantTx(ctx, s.pool, tenantID, func(ctx context.Context, q db.Querier) error {
		found, _, _, err := repo.NewTickets(q).SearchTickets(ctx, repo.TicketFilter{
			TenantID: tenantID, Tags: []string{tag}, Limit: 1,
		})
		n = len(found)
		return err
	})
	return n > 0, err
}
