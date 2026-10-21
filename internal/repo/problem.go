package repo

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/shaneburrell/quikticket/internal/db"
)

// Problem management + major incident SQL (Day 14). All parameterized; every
// table carries tenant_id and rides the tenant_isolation policy — reads run
// parameter-filtered without a GUC (0014 pass-through), writes come through
// the service inside RunInTenantTx.

// --- types ---------------------------------------------------------------------

// Why is one 5-whys step.
type Why struct {
	Question string `json:"question"`
	Answer   string `json:"answer"`
}

type Problem struct {
	ID          string              `json:"id"`
	Number      string              `json:"number"`
	Title       string              `json:"title"`
	Status      string              `json:"status"`
	Severity    string              `json:"severity"`
	Detection   string              `json:"detection_method"`
	Cause       string              `json:"cause"`
	FiveWhys    []Why               `json:"five_whys"`
	Fishbone    map[string][]string `json:"fishbone"`
	KnownErrArt string              `json:"known_error_article_id,omitempty"`
	ChangeRef   string              `json:"change_ref,omitempty"`
	OwnerID     string              `json:"owner_id,omitempty"`
	OwnerName   string              `json:"owner_name,omitempty"`
	CreatedBy   string              `json:"created_by,omitempty"`
	CreatedName string              `json:"created_by_name,omitempty"`
	ResolvedAt  *time.Time          `json:"resolved_at,omitempty"`
	ClosedAt    *time.Time          `json:"closed_at,omitempty"`
	Version     int                 `json:"version"`
	CreatedAt   time.Time           `json:"created_at"`
	UpdatedAt   time.Time           `json:"updated_at"`
	// LinkedTickets fills only on single-record reads (detail views).
	LinkedTickets []ProblemTicket `json:"linked_tickets,omitempty"`
}

type ProblemTicket struct {
	ID     string `json:"id"`
	Number string `json:"number"`
	Title  string `json:"title"`
	Status string `json:"status"`
}

type IncidentDeclaration struct {
	ID              string         `json:"id"`
	TicketID        string         `json:"ticket_id"`
	TicketNumber    string         `json:"ticket_number"`
	TicketTitle     string         `json:"ticket_title"`
	TicketStatus    string         `json:"ticket_status"`
	Severity        string         `json:"severity"`
	ImpactStatement string         `json:"impact_statement"`
	CommanderID     string         `json:"commander_id,omitempty"`
	CommanderName   string         `json:"commander_name,omitempty"`
	DeclaredName    string         `json:"declared_by_name,omitempty"`
	DeclaredAt      time.Time      `json:"declared_at"`
	ResolvedAt      *time.Time     `json:"resolved_at,omitempty"`
	PIRStatus       string         `json:"pir_status"`
	PIRNotes        string         `json:"pir_notes"`
	PIRCompletedAt  *time.Time     `json:"pir_completed_at,omitempty"`
	Version         int            `json:"version"`
	Comms           []IncidentComm `json:"comms,omitempty"` // detail reads only
}

type IncidentComm struct {
	ID       string    `json:"id"`
	Kind     string    `json:"kind"`
	Body     string    `json:"body"`
	Author   string    `json:"author_name,omitempty"`
	PostedAt time.Time `json:"posted_at"`
}

type ProblemFilter struct {
	TenantID string
	Status   string
	Severity string
	Text     string
	Limit    int
}

var (
	ErrProblemNotFound  = errors.New("problem: record not found")
	ErrIncidentNotFound = errors.New("problem: incident declaration not found")
	ErrAlreadyDeclared  = errors.New("problem: ticket already declared a major incident")
	ErrTicketRef        = errors.New("problem: ticket reference not found")
	ErrKBRef            = errors.New("problem: kb article reference not found")
	ErrNotLinked        = errors.New("problem: ticket not linked")
	// ErrIncidentState is a lost resolve or PIR: the row no longer matches
	// the predicate. The service maps it to ErrState and skips the event.
	ErrIncidentState = errors.New("problem: incident state changed")
)

type ProblemRoutes struct{ Q db.Querier }

func NewProblem(q db.Querier) *ProblemRoutes { return &ProblemRoutes{Q: q} }

func nilIfEmpty(s string) any {
	if strings.TrimSpace(s) == "" {
		return nil
	}
	return s
}

const probCols = `p.id::text, p.number, p.title, p.status, p.severity, p.detection_method, p.cause,
	p.five_whys, p.fishbone, COALESCE(p.known_error_article_id::text,''), p.change_ref,
	COALESCE(p.owner_id::text,''), COALESCE(ou.display_name,''), COALESCE(p.created_by::text,''),
	COALESCE(cu.display_name,''), p.resolved_at, p.closed_at, p.version, p.created_at, p.updated_at`

const probFrom = ` FROM problem_records p
	LEFT JOIN users ou ON ou.id = p.owner_id
	LEFT JOIN users cu ON cu.id = p.created_by`

func scanProblem(row interface{ Scan(...any) error }) (Problem, error) {
	var p Problem
	var whys, fish []byte
	err := row.Scan(&p.ID, &p.Number, &p.Title, &p.Status, &p.Severity, &p.Detection, &p.Cause,
		&whys, &fish, &p.KnownErrArt, &p.ChangeRef, &p.OwnerID, &p.OwnerName,
		&p.CreatedBy, &p.CreatedName, &p.ResolvedAt, &p.ClosedAt, &p.Version, &p.CreatedAt, &p.UpdatedAt)
	if err != nil {
		return p, err
	}
	// Decode jsonb into Go types here: the MCP boundary must never see raw
	// json (json.RawMessage fails the SDK output-schema validation).
	p.FiveWhys = []Why{}
	if len(whys) > 0 {
		_ = json.Unmarshal(whys, &p.FiveWhys)
	}
	p.Fishbone = map[string][]string{}
	if len(fish) > 0 {
		_ = json.Unmarshal(fish, &p.Fishbone)
	}
	return p, nil
}

// --- numbering -------------------------------------------------------------------

func (r *ProblemRoutes) NextNumber(ctx context.Context, tenantID string) (string, error) {
	var n int64
	err := r.Q.QueryRow(ctx, `
		INSERT INTO problem_counters (tenant_id, last_value) VALUES ($1, 1001)
		ON CONFLICT (tenant_id) DO UPDATE SET last_value = problem_counters.last_value + 1
		RETURNING last_value`, tenantID).Scan(&n)
	if err != nil {
		return "", err
	}
	return fmt.Sprintf("PROB-%d", n), nil
}

// --- problems --------------------------------------------------------------------

func (r *ProblemRoutes) InsertProblem(ctx context.Context, p *Problem, tenantID, actorID string) error {
	whys, _ := json.Marshal(p.FiveWhys)
	if len(whys) == 0 || string(whys) == "null" {
		whys = []byte(`[]`)
	}
	fish, _ := json.Marshal(p.Fishbone)
	if len(fish) == 0 || string(fish) == "null" {
		fish = []byte(`{}`)
	}
	status := p.Status
	if status == "" {
		status = "new"
	}
	severity := p.Severity
	if severity == "" {
		severity = "medium"
	}
	return r.Q.QueryRow(ctx, `
		INSERT INTO problem_records (tenant_id, number, title, status, severity, detection_method,
			cause, five_whys, fishbone, owner_id, created_by)
		VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9::jsonb,$10,$11)
		RETURNING id::text, version, created_at, updated_at`,
		tenantID, p.Number, p.Title, status, severity,
		p.Detection, p.Cause, whys, string(fish), nilIfEmpty(p.OwnerID), nilIfEmpty(actorID)).
		Scan(&p.ID, &p.Version, &p.CreatedAt, &p.UpdatedAt)
}

// GetProblem resolves by PROB- number or uuid.
// LockProblem pins the problem row (inside a transaction) so mutation
// guards (legal-transition edges, closed-immutability) are evaluated
// against committed state. Measured without it: two transitions from a
// stale base both returned 200, and a five-why landed on a problem the
// racing close had already made immutable.
func (r *ProblemRoutes) LockProblem(ctx context.Context, tenantID, ref string) error {
	_, err := r.Q.Exec(ctx, `SELECT 1 FROM problem_records
		WHERE tenant_id = $1 AND (number = $2 OR id::text = $2) FOR UPDATE`, tenantID, ref)
	return err
}

func (r *ProblemRoutes) GetProblem(ctx context.Context, tenantID, ref string) (Problem, error) {
	row := r.Q.QueryRow(ctx, `SELECT `+probCols+probFrom+`
		WHERE p.tenant_id = $1 AND (p.number = $2 OR p.id::text = $2)`, tenantID, ref)
	p, err := scanProblem(row)
	if err != nil {
		if db.IsNotFound(err) {
			return p, ErrProblemNotFound
		}
		return p, err
	}
	if tks, err := r.ListProblemTickets(ctx, tenantID, p.ID); err == nil {
		p.LinkedTickets = tks
	}
	return p, nil
}

func (r *ProblemRoutes) SearchProblems(ctx context.Context, f ProblemFilter) ([]Problem, int, error) {
	if f.Limit <= 0 || f.Limit > 100 {
		f.Limit = 25
	}
	where := []string{"p.tenant_id = $1"}
	args := []any{f.TenantID}
	add := func(cond string, arg any) {
		args = append(args, arg)
		where = append(where, fmt.Sprintf(cond, len(args)))
	}
	if f.Status != "" {
		add("p.status = $%d", f.Status)
	}
	if f.Severity != "" {
		add("p.severity = $%d", f.Severity)
	}
	if f.Text != "" {
		args = append(args, f.Text)
		// one bound value referenced twice (Sprintf cannot repeat an arg)
		where = append(where, fmt.Sprintf(
			`(p.title ILIKE '%%' || $%d || '%%' OR p.cause ILIKE '%%' || $%d || '%%')`,
			len(args), len(args)))
	}
	cond := strings.Join(where, " AND ")
	var total int
	if err := r.Q.QueryRow(ctx, `SELECT count(*)`+probFrom+` WHERE `+cond, args...).Scan(&total); err != nil {
		return nil, 0, err
	}
	args = append(args, f.Limit)
	rows, err := r.Q.Query(ctx, `SELECT `+probCols+probFrom+` WHERE `+cond+
		fmt.Sprintf(` ORDER BY p.updated_at DESC LIMIT $%d`, len(args)), args...)
	if err != nil {
		return nil, 0, err
	}
	defer rows.Close()
	out := []Problem{}
	for rows.Next() {
		p, err := scanProblem(rows)
		if err != nil {
			return nil, 0, err
		}
		out = append(out, p)
	}
	return out, total, rows.Err()
}

// UpdateProblem applies whichever allowed fields appear in fields (column →
// value); unknown columns are ignored so callers cannot inject names.
func (r *ProblemRoutes) UpdateProblem(ctx context.Context, tenantID, id string, fields map[string]any) (Problem, error) {
	allowed := map[string]bool{
		"title": true, "severity": true, "detection_method": true, "cause": true,
		"change_ref": true, "owner_id": true, "known_error_article_id": true,
	}
	sets := []string{"updated_at = clock_timestamp()", "version = version + 1"}
	args := []any{tenantID, id}
	for col, v := range fields {
		if !allowed[col] {
			continue
		}
		if s, ok := v.(string); ok && (s == "" || s == "none") && (col == "owner_id" || col == "known_error_article_id") {
			v = nil
		}
		args = append(args, v)
		sets = append(sets, fmt.Sprintf("%s = $%d", col, len(args)))
	}
	q := fmt.Sprintf(`UPDATE problem_records p SET %s WHERE p.tenant_id = $1 AND p.id = $2`,
		strings.Join(sets, ", "))
	res, err := r.Q.Exec(ctx, q, args...)
	if err != nil {
		return Problem{}, err
	}
	if res.RowsAffected() == 0 {
		return Problem{}, ErrProblemNotFound
	}
	return r.GetProblem(ctx, tenantID, id)
}

// AppendWhy appends one 5-whys step (jsonb array concat), bumping version.
func (r *ProblemRoutes) AppendWhy(ctx context.Context, tenantID, id string, w Why) (Problem, error) {
	b, _ := json.Marshal([]Why{w})
	res, err := r.Q.Exec(ctx, `
		UPDATE problem_records SET five_whys = five_whys || $3::jsonb,
			updated_at = clock_timestamp(), version = version + 1
		WHERE tenant_id = $1 AND id = $2`, tenantID, id, b)
	if err != nil {
		return Problem{}, err
	}
	if res.RowsAffected() == 0 {
		return Problem{}, ErrProblemNotFound
	}
	return r.GetProblem(ctx, tenantID, id)
}

func (r *ProblemRoutes) SetFishbone(ctx context.Context, tenantID, id string, fish map[string][]string) (Problem, error) {
	if fish == nil {
		fish = map[string][]string{}
	}
	b, _ := json.Marshal(fish)
	res, err := r.Q.Exec(ctx, `
		UPDATE problem_records SET fishbone = $3::jsonb,
			updated_at = clock_timestamp(), version = version + 1
		WHERE tenant_id = $1 AND id = $2`, tenantID, id, b)
	if err != nil {
		return Problem{}, err
	}
	if res.RowsAffected() == 0 {
		return Problem{}, ErrProblemNotFound
	}
	return r.GetProblem(ctx, tenantID, id)
}

// TransitionProblem moves status and stamps resolved/closed times once.
func (r *ProblemRoutes) TransitionProblem(ctx context.Context, tenantID, id, to string) (Problem, error) {
	res, err := r.Q.Exec(ctx, `
		UPDATE problem_records SET status = $3,
			resolved_at = CASE WHEN $3 IN ('fix','known_error','closed')
				THEN COALESCE(resolved_at, clock_timestamp()) ELSE resolved_at END,
			closed_at = CASE WHEN $3 = 'closed'
				THEN COALESCE(closed_at, clock_timestamp()) ELSE closed_at END,
			version = version + 1, updated_at = clock_timestamp()
		WHERE tenant_id = $1 AND id = $2`, tenantID, id, to)
	if err != nil {
		return Problem{}, err
	}
	if res.RowsAffected() == 0 {
		return Problem{}, ErrProblemNotFound
	}
	return r.GetProblem(ctx, tenantID, id)
}

// --- problem ↔ ticket links --------------------------------------------------------

func (r *ProblemRoutes) LinkTicket(ctx context.Context, tenantID, problemID, ticketID string) error {
	_, err := r.Q.Exec(ctx, `
		INSERT INTO problem_ticket_links (tenant_id, problem_id, ticket_id)
		VALUES ($1,$2,$3) ON CONFLICT DO NOTHING`, tenantID, problemID, ticketID)
	return err
}

func (r *ProblemRoutes) UnlinkTicket(ctx context.Context, tenantID, problemID, ticketID string) error {
	res, err := r.Q.Exec(ctx, `
		DELETE FROM problem_ticket_links
		WHERE tenant_id = $1 AND problem_id = $2 AND ticket_id = $3`, tenantID, problemID, ticketID)
	if err != nil {
		return err
	}
	if res.RowsAffected() == 0 {
		return ErrNotLinked
	}
	return nil
}

func (r *ProblemRoutes) ListProblemTickets(ctx context.Context, tenantID, problemID string) ([]ProblemTicket, error) {
	rows, err := r.Q.Query(ctx, `
		SELECT t.id::text, t.number, t.title, t.status
		FROM problem_ticket_links l JOIN tickets t ON t.id = l.ticket_id
		WHERE l.tenant_id = $1 AND l.problem_id = $2
		ORDER BY l.created_at`, tenantID, problemID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []ProblemTicket{}
	for rows.Next() {
		var tk ProblemTicket
		if err := rows.Scan(&tk.ID, &tk.Number, &tk.Title, &tk.Status); err != nil {
			return nil, err
		}
		out = append(out, tk)
	}
	return out, rows.Err()
}

// ResolveTicketID accepts a ticket id or an INC-/REQ-/…- number.
func (r *ProblemRoutes) ResolveTicketID(ctx context.Context, tenantID, ref string) (string, error) {
	var id string
	err := r.Q.QueryRow(ctx, `
		SELECT id::text FROM tickets
		WHERE tenant_id = $1 AND (number = $2 OR id::text = $2)`, tenantID, ref).Scan(&id)
	if db.IsNotFound(err) {
		return "", ErrTicketRef
	}
	return id, err
}

// ResolveKBArticleID accepts a kb article id or KB- number.
func (r *ProblemRoutes) ResolveKBArticleID(ctx context.Context, tenantID, ref string) (string, error) {
	var id string
	err := r.Q.QueryRow(ctx, `
		SELECT id::text FROM kb_articles
		WHERE tenant_id = $1 AND (number = $2 OR id::text = $2)`, tenantID, ref).Scan(&id)
	if db.IsNotFound(err) {
		return "", ErrKBRef
	}
	return id, err
}

// MarkKnownError promotes a KB article to known-error kind. Same tx as the
// problem update (the service wraps both in one RunInTenantTx).
func (r *ProblemRoutes) MarkKnownError(ctx context.Context, tenantID, articleID string) error {
	_, err := r.Q.Exec(ctx, `
		UPDATE kb_articles SET kind = 'known_error', updated_at = clock_timestamp()
		WHERE tenant_id = $1 AND id = $2`, tenantID, articleID)
	return err
}

// --- major incidents ---------------------------------------------------------------

func (r *ProblemRoutes) DeclareIncident(ctx context.Context, tenantID, ticketID, actorID string,
	severity, impact, commanderID string) (IncidentDeclaration, error) {
	res, err := r.Q.Exec(ctx, `
		INSERT INTO incident_declarations (tenant_id, ticket_id, severity, impact_statement,
			commander_id, declared_by)
		VALUES ($1,$2,$3,$4,$5,$6)
		ON CONFLICT (tenant_id, ticket_id) DO NOTHING`,
		tenantID, ticketID, severity, impact, nilIfEmpty(commanderID), nilIfEmpty(actorID))
	if err != nil {
		return IncidentDeclaration{}, err
	}
	if res.RowsAffected() == 0 {
		return IncidentDeclaration{}, ErrAlreadyDeclared
	}
	return r.GetIncident(ctx, tenantID, ticketID)
}

const incCols = `d.id::text, d.ticket_id::text, t.number, t.title, t.status, d.severity,
	d.impact_statement, COALESCE(d.commander_id::text,''), COALESCE(cm.display_name,''),
	COALESCE(db_.display_name,''), d.declared_at, d.resolved_at, d.pir_status, d.pir_notes,
	d.pir_completed_at, d.version`

const incFrom = ` FROM incident_declarations d
	JOIN tickets t ON t.id = d.ticket_id
	LEFT JOIN users cm ON cm.id = d.commander_id
	LEFT JOIN users db_ ON db_.id = d.declared_by`

func scanDecl(row interface{ Scan(...any) error }) (IncidentDeclaration, error) {
	var d IncidentDeclaration
	return d, row.Scan(&d.ID, &d.TicketID, &d.TicketNumber, &d.TicketTitle, &d.TicketStatus,
		&d.Severity, &d.ImpactStatement, &d.CommanderID, &d.CommanderName, &d.DeclaredName,
		&d.DeclaredAt, &d.ResolvedAt, &d.PIRStatus, &d.PIRNotes, &d.PIRCompletedAt, &d.Version)
}

// LockIncident pins the declaration (inside a transaction) so resolve and
// PIR completion judge pir_status / resolved_at against committed state.
func (r *ProblemRoutes) LockIncident(ctx context.Context, tenantID, ref string) error {
	_, err := r.Q.Exec(ctx, `
		SELECT 1 FROM incident_declarations d
		JOIN tickets t ON t.id = d.ticket_id
		WHERE d.tenant_id = $1 AND (d.id::text = $2 OR d.ticket_id::text = $2 OR t.number = $2)
		FOR UPDATE OF d`, tenantID, ref)
	return err
}

// GetIncident resolves by declaration id, ticket id, or ticket number.
func (r *ProblemRoutes) GetIncident(ctx context.Context, tenantID, ref string) (IncidentDeclaration, error) {
	row := r.Q.QueryRow(ctx, `SELECT `+incCols+incFrom+`
		WHERE d.tenant_id = $1 AND (d.id::text = $2 OR d.ticket_id::text = $2 OR t.number = $2)`,
		tenantID, ref)
	d, err := scanDecl(row)
	if err != nil {
		if db.IsNotFound(err) {
			return d, ErrIncidentNotFound
		}
		return d, err
	}
	if comms, err := r.ListComms(ctx, tenantID, d.ID); err == nil {
		d.Comms = comms
	}
	return d, nil
}

func (r *ProblemRoutes) ListIncidents(ctx context.Context, tenantID string, openPIRs bool) ([]IncidentDeclaration, error) {
	where := "d.tenant_id = $1"
	if openPIRs {
		where += " AND d.pir_status = 'pending'"
	}
	rows, err := r.Q.Query(ctx, `SELECT `+incCols+incFrom+` WHERE `+where+
		` ORDER BY d.declared_at DESC LIMIT 100`, tenantID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []IncidentDeclaration{}
	for rows.Next() {
		d, err := scanDecl(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, d)
	}
	return out, rows.Err()
}

func (r *ProblemRoutes) PostComm(ctx context.Context, tenantID, declID, actorID, kind, body string) (IncidentComm, error) {
	var c IncidentComm
	err := r.Q.QueryRow(ctx, `
		INSERT INTO incident_comms (tenant_id, declaration_id, kind, body, author_id)
		VALUES ($1,$2,$3,$4,$5)
		RETURNING id::text, kind, body, posted_at`,
		tenantID, declID, kind, body, nilIfEmpty(actorID)).
		Scan(&c.ID, &c.Kind, &c.Body, &c.PostedAt)
	if err != nil {
		return c, err
	}
	_, err = r.Q.Exec(ctx, `
		UPDATE incident_declarations SET updated_at = clock_timestamp(), version = version + 1
		WHERE tenant_id = $1 AND id = $2`, tenantID, declID)
	return c, err
}

func (r *ProblemRoutes) ListComms(ctx context.Context, tenantID, declID string) ([]IncidentComm, error) {
	rows, err := r.Q.Query(ctx, `
		SELECT c.id::text, c.kind, c.body, COALESCE(u.display_name,''), c.posted_at
		FROM incident_comms c LEFT JOIN users u ON u.id = c.author_id
		WHERE c.tenant_id = $1 AND c.declaration_id = $2 ORDER BY c.posted_at`, tenantID, declID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []IncidentComm{}
	for rows.Next() {
		var c IncidentComm
		if err := rows.Scan(&c.ID, &c.Kind, &c.Body, &c.Author, &c.PostedAt); err != nil {
			return nil, err
		}
		out = append(out, c)
	}
	return out, rows.Err()
}

func (r *ProblemRoutes) ResolveIncident(ctx context.Context, tenantID, declID string) (IncidentDeclaration, error) {
	tag, err := r.Q.Exec(ctx, `
		UPDATE incident_declarations SET resolved_at = clock_timestamp(),
			version = version + 1, updated_at = clock_timestamp()
		WHERE tenant_id = $1 AND id = $2 AND resolved_at IS NULL`, tenantID, declID)
	if err != nil {
		return IncidentDeclaration{}, err
	}
	if tag.RowsAffected() == 0 {
		return IncidentDeclaration{}, ErrIncidentState
	}
	return r.GetIncident(ctx, tenantID, declID)
}

func (r *ProblemRoutes) CompletePIR(ctx context.Context, tenantID, declID, actorID, notes string) (IncidentDeclaration, error) {
	tag, err := r.Q.Exec(ctx, `
		UPDATE incident_declarations SET pir_status = 'complete', pir_notes = $3,
			pir_completed_by = $4, pir_completed_at = clock_timestamp(),
			version = version + 1, updated_at = clock_timestamp()
		WHERE tenant_id = $1 AND id = $2 AND pir_status = 'pending'`, tenantID, declID, notes, nilIfEmpty(actorID))
	if err != nil {
		return IncidentDeclaration{}, err
	}
	if tag.RowsAffected() == 0 {
		return IncidentDeclaration{}, ErrIncidentState
	}
	return r.GetIncident(ctx, tenantID, declID)
}

// --- audiences (pre-computed recipients for outbox payloads) ------------------------

// IncidentAudience: requester, assignee, commander, and "I'm affected too" subscribers — excluding the actor.
func (r *ProblemRoutes) IncidentAudience(ctx context.Context, tenantID, ticketID, declID, exclude string) []string {
	var req, asg, cmdr string
	err := r.Q.QueryRow(ctx, `
		SELECT COALESCE(t.requester_id::text,''), COALESCE(t.assignee_id::text,''),
			COALESCE(d.commander_id::text,'')
		FROM tickets t JOIN incident_declarations d ON d.ticket_id = t.id
		WHERE t.tenant_id = $1 AND t.id = $2 AND d.id = $3`, tenantID, ticketID, declID).
		Scan(&req, &asg, &cmdr)
	if err != nil {
		return nil
	}
	seen := map[string]bool{}
	out := []string{}
	for _, id := range []string{req, asg, cmdr} {
		if id != "" && id != exclude && !seen[id] {
			seen[id] = true
			out = append(out, id)
		}
	}
	if rows, err := r.Q.Query(ctx, `
		SELECT user_id::text FROM incident_subscribers
		WHERE tenant_id = $1 AND ticket_id = $2::uuid`, tenantID, ticketID); err == nil {
		defer rows.Close()
		for rows.Next() {
			var sub string
			if rows.Scan(&sub) == nil && sub != "" && sub != exclude && !seen[sub] {
				seen[sub] = true
				out = append(out, sub)
			}
		}
	}
	return out
}

// ProblemAudience: creator + owner, excluding the actor.
func (r *ProblemRoutes) ProblemAudience(ctx context.Context, tenantID, problemID, exclude string) []string {
	var created, owner string
	err := r.Q.QueryRow(ctx, `
		SELECT COALESCE(created_by::text,''), COALESCE(owner_id::text,'')
		FROM problem_records WHERE tenant_id = $1 AND id = $2`, tenantID, problemID).
		Scan(&created, &owner)
	if err != nil {
		return nil
	}
	seen := map[string]bool{}
	out := []string{}
	for _, id := range []string{created, owner} {
		if id != "" && id != exclude && !seen[id] {
			seen[id] = true
			out = append(out, id)
		}
	}
	return out
}

// UserIDInTenant-like: resolve a user id or email within the tenant.
func (r *ProblemRoutes) ResolveUserRef(ctx context.Context, tenantID, ref string) (string, error) {
	if strings.TrimSpace(ref) == "" {
		return "", nil
	}
	var id string
	err := r.Q.QueryRow(ctx, `
		SELECT u.id::text FROM users u JOIN memberships m ON m.user_id = u.id
		WHERE m.tenant_id = $1 AND (u.id::text = $2 OR lower(u.email) = lower($2))
		LIMIT 1`, tenantID, ref).Scan(&id)
	if db.IsNotFound(err) {
		return "", fmt.Errorf("user %q not found in tenant: %w", ref, ErrIncidentNotFound)
	}
	return id, err
}

// AppendOutbox writes a domain event inside the caller's transaction.
func (r *ProblemRoutes) AppendOutbox(ctx context.Context, tenantID, aggType, aggID, eventType string, payload json.RawMessage) error {
	if len(payload) == 0 {
		payload = json.RawMessage(`{}`)
	}
	_, err := r.Q.Exec(ctx, `
		INSERT INTO outbox_events (tenant_id, aggregate_type, aggregate_id, event_type, payload, headers)
		VALUES ($1,$2,$3,$4,$5,'{}')`, tenantID, aggType, aggID, eventType, payload)
	return err
}

// ---------------------------------------------------------------------------
// Monitoring alerts & Portal outage deflection
// ---------------------------------------------------------------------------

var (
	ErrAlertNotFound = errors.New("problem: monitoring alert not found")
	// ErrAlertState is returned when an alert's status forbids the requested change.
	ErrAlertState = errors.New("problem: monitoring alert state forbids change")
)

// MonitoringAlert is a deduplicated inbound monitoring alert (e.g., Prometheus/Alertmanager, webhook sources).
type MonitoringAlert struct {
	ID           string         `json:"id"`
	Fingerprint  string         `json:"fingerprint"`
	Source       string         `json:"source"`
	Status       string         `json:"status"`
	Severity     string         `json:"severity"`
	Title        string         `json:"title"`
	Description  string         `json:"description,omitempty"`
	CIID         string         `json:"ci_id,omitempty"`
	CIName       string         `json:"ci_name,omitempty"`
	TicketID     string         `json:"ticket_id,omitempty"`
	TicketNumber string         `json:"ticket_number,omitempty"`
	Occurrences  int            `json:"occurrences"`
	Payload      map[string]any `json:"payload,omitempty"`
	FirstSeenAt  time.Time      `json:"first_seen_at"`
	LastSeenAt   time.Time      `json:"last_seen_at"`
	ResolvedAt   *time.Time     `json:"resolved_at,omitempty"`
}

const alertCols = `a.id::text, a.fingerprint, a.source, a.status, a.severity, a.title,
	a.description, COALESCE(a.ci_id::text,''), COALESCE(c.name,''), COALESCE(a.ticket_id::text,''),
	COALESCE(t.number,''), a.occurrences, a.payload, a.first_seen_at, a.last_seen_at, a.resolved_at`

const alertFrom = ` FROM monitoring_alerts a
	LEFT JOIN configuration_items c ON c.id = a.ci_id
	LEFT JOIN tickets t ON t.id = a.ticket_id`

func scanAlert(row interface{ Scan(...any) error }) (MonitoringAlert, error) {
	var a MonitoringAlert
	var raw []byte
	err := row.Scan(&a.ID, &a.Fingerprint, &a.Source, &a.Status, &a.Severity, &a.Title,
		&a.Description, &a.CIID, &a.CIName, &a.TicketID, &a.TicketNumber, &a.Occurrences,
		&raw, &a.FirstSeenAt, &a.LastSeenAt, &a.ResolvedAt)
	if err != nil {
		return a, err
	}
	a.Payload = map[string]any{}
	if len(raw) > 0 {
		_ = json.Unmarshal(raw, &a.Payload)
	}
	return a, nil
}

// GetAlertByFingerprint fetches an existing monitoring alert by (tenant_id, fingerprint).
func (r *ProblemRoutes) GetAlertByFingerprint(ctx context.Context, tenantID, fingerprint string) (MonitoringAlert, error) {
	row := r.Q.QueryRow(ctx, `SELECT `+alertCols+alertFrom+`
		WHERE a.tenant_id = $1::uuid AND a.fingerprint = $2`, tenantID, fingerprint)
	a, err := scanAlert(row)
	if db.IsNotFound(err) {
		return a, ErrAlertNotFound
	}
	return a, err
}

// GetAlert fetches a monitoring alert by id or fingerprint.
func (r *ProblemRoutes) GetAlert(ctx context.Context, tenantID, idOrFingerprint string) (MonitoringAlert, error) {
	row := r.Q.QueryRow(ctx, `SELECT `+alertCols+alertFrom+`
		WHERE a.tenant_id = $1::uuid AND (a.id::text = $2 OR a.fingerprint = $2)`, tenantID, idOrFingerprint)
	a, err := scanAlert(row)
	if db.IsNotFound(err) {
		return a, ErrAlertNotFound
	}
	return a, err
}

// ListAlerts returns monitoring alerts filtered by status ("firing", "acknowledged", "resolved", or "").
func (r *ProblemRoutes) ListAlerts(ctx context.Context, tenantID, status string) ([]MonitoringAlert, error) {
	rows, err := r.Q.Query(ctx, `SELECT `+alertCols+alertFrom+`
		WHERE a.tenant_id = $1::uuid AND ($2 = '' OR a.status = $2)
		ORDER BY a.last_seen_at DESC, a.id DESC LIMIT 200`, tenantID, status)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []MonitoringAlert{}
	for rows.Next() {
		a, err := scanAlert(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, a)
	}
	return out, rows.Err()
}

// UpsertFiringAlert inserts a new firing alert or increments occurrences on an existing one.
func (r *ProblemRoutes) UpsertFiringAlert(ctx context.Context, tenantID string, in MonitoringAlert, rawPayload json.RawMessage) (MonitoringAlert, bool, error) {
	if len(rawPayload) == 0 {
		rawPayload = json.RawMessage(`{}`)
	}
	var id string
	var occurrences int
	err := r.Q.QueryRow(ctx, `
		INSERT INTO monitoring_alerts
		    (tenant_id, fingerprint, source, status, severity, title, description, ci_id, ticket_id, occurrences, payload)
		VALUES ($1::uuid, $2, $3, 'firing', $4, $5, $6, NULLIF($7,'')::uuid, NULLIF($8,'')::uuid, 1, $9::text::jsonb)
		ON CONFLICT (tenant_id, fingerprint) DO UPDATE
		SET occurrences  = monitoring_alerts.occurrences + 1,
		    last_seen_at = clock_timestamp(),
		    severity     = EXCLUDED.severity,
		    title        = EXCLUDED.title,
		    description  = EXCLUDED.description,
		    ci_id        = COALESCE(EXCLUDED.ci_id, monitoring_alerts.ci_id),
		    ticket_id    = COALESCE(monitoring_alerts.ticket_id, EXCLUDED.ticket_id),
		    payload      = EXCLUDED.payload,
		    status       = CASE WHEN monitoring_alerts.status = 'resolved' THEN 'firing' ELSE monitoring_alerts.status END,
		    resolved_at  = CASE WHEN monitoring_alerts.status = 'resolved' THEN NULL ELSE monitoring_alerts.resolved_at END
		RETURNING id::text, occurrences`,
		tenantID, in.Fingerprint, in.Source, in.Severity, in.Title, in.Description,
		in.CIID, in.TicketID, string(rawPayload)).Scan(&id, &occurrences)
	if err != nil {
		return MonitoringAlert{}, false, err
	}
	out, err := r.GetAlert(ctx, tenantID, id)
	return out, occurrences == 1, err
}

// ResolveAlert marks a monitoring alert resolved by fingerprint or id.
func (r *ProblemRoutes) ResolveAlert(ctx context.Context, tenantID, idOrFingerprint string) (MonitoringAlert, error) {
	var id string
	err := r.Q.QueryRow(ctx, `
		UPDATE monitoring_alerts
		SET status = 'resolved', resolved_at = COALESCE(resolved_at, clock_timestamp()), last_seen_at = clock_timestamp()
		WHERE tenant_id = $1::uuid AND (id::text = $2 OR fingerprint = $2)
		RETURNING id::text`, tenantID, idOrFingerprint).Scan(&id)
	if db.IsNotFound(err) {
		return MonitoringAlert{}, ErrAlertNotFound
	}
	if err != nil {
		return MonitoringAlert{}, err
	}
	return r.GetAlert(ctx, tenantID, id)
}

// AcknowledgeAlert transitions a firing alert to acknowledged. Re-acknowledging
// is a no-op; resolved alerts stay resolved and return ErrAlertState.
func (r *ProblemRoutes) AcknowledgeAlert(ctx context.Context, tenantID, idOrFingerprint string) (MonitoringAlert, error) {
	var id string
	err := r.Q.QueryRow(ctx, `
		UPDATE monitoring_alerts
		SET status = 'acknowledged', last_seen_at = clock_timestamp()
		WHERE tenant_id = $1::uuid AND (id::text = $2 OR fingerprint = $2) AND status = 'firing'
		RETURNING id::text`, tenantID, idOrFingerprint).Scan(&id)
	if db.IsNotFound(err) {
		cur, gerr := r.GetAlert(ctx, tenantID, idOrFingerprint)
		if gerr != nil {
			return MonitoringAlert{}, gerr
		}
		if cur.Status == "acknowledged" {
			return cur, nil
		}
		return MonitoringAlert{}, ErrAlertState
	}
	if err != nil {
		return MonitoringAlert{}, err
	}
	return r.GetAlert(ctx, tenantID, id)
}

// TicketStatus returns the status of a ticket in the tenant (ErrTicketRef if absent).
func (r *ProblemRoutes) TicketStatus(ctx context.Context, tenantID, ticketID string) (string, error) {
	var status string
	err := r.Q.QueryRow(ctx, `SELECT status FROM tickets WHERE tenant_id = $1::uuid AND id = $2::uuid`,
		tenantID, ticketID).Scan(&status)
	if db.IsNotFound(err) {
		return "", ErrTicketRef
	}
	return status, err
}

// AttachAlertTicket links a newly created incident ticket to an alert and optionally its CI.
func (r *ProblemRoutes) AttachAlertTicket(ctx context.Context, tenantID, alertID, ticketID, ciID string) error {
	if _, err := r.Q.Exec(ctx, `
		UPDATE monitoring_alerts SET ticket_id = $3::uuid
		WHERE tenant_id = $1::uuid AND id = $2::uuid`, tenantID, alertID, ticketID); err != nil {
		return err
	}
	if ciID != "" {
		if _, err := r.Q.Exec(ctx, `
			INSERT INTO ticket_ci_links (tenant_id, ticket_id, ci_id)
			VALUES ($1::uuid, $2::uuid, $3::uuid)
			ON CONFLICT DO NOTHING`, tenantID, ticketID, ciID); err != nil {
			return fmt.Errorf("problem: link alert ticket to ci: %w", err)
		}
	}
	return nil
}

// AutoCreateIncidentForAlert creates a minimal incident ticket inside the caller's tx
// when a firing alert arrives with no open incident.
func (r *ProblemRoutes) AutoCreateIncidentForAlert(ctx context.Context, tenantID, actorID, title, description, severity string) (string, string, error) {
	var typeID, prefix string
	err := r.Q.QueryRow(ctx, `
		SELECT id::text, prefix FROM ticket_types
		WHERE tenant_id = $1::uuid AND (name = 'incident' OR is_incident = true)
		ORDER BY (name = 'incident') DESC, sort
		LIMIT 1`, tenantID).Scan(&typeID, &prefix)
	if err != nil {
		return "", "", err
	}
	var seq int64
	if err := r.Q.QueryRow(ctx, `
		INSERT INTO ticket_counters (tenant_id, ticket_type_id)
		VALUES ($1::uuid, $2::uuid)
		ON CONFLICT (tenant_id, ticket_type_id)
		DO UPDATE SET last_value = ticket_counters.last_value + 1
		RETURNING last_value`, tenantID, typeID).Scan(&seq); err != nil {
		return "", "", err
	}
	number := fmt.Sprintf("%s-%d", prefix, seq)
	prio := severity
	if prio == "" {
		prio = "high"
	}
	var ticketID string
	err = r.Q.QueryRow(ctx, `
		INSERT INTO tickets
		    (tenant_id, number, ticket_type_id, title, description, status, priority, impact, urgency,
		     requester_id, opened_by, source, tags, custom_fields)
		VALUES ($1::uuid, $2, $3::uuid, $4, $5, 'new', $6, $6, $6,
		        NULLIF($7,'')::uuid, NULLIF($7,'')::uuid, 'api', ARRAY['monitoring','auto-alert'], '{}'::jsonb)
		RETURNING id::text`,
		tenantID, number, typeID, title, description, prio, actorID).Scan(&ticketID)
	return ticketID, number, err
}

// AutoResolveIncidentFromAlert resolves an open incident ticket when its monitoring alert clears.
func (r *ProblemRoutes) AutoResolveIncidentFromAlert(ctx context.Context, tenantID, ticketID, fingerprint string) error {
	tag, err := r.Q.Exec(ctx, `
		UPDATE tickets
		SET status = 'resolved',
		    resolved_at = COALESCE(resolved_at, clock_timestamp()),
		    version = version + 1,
		    updated_at = clock_timestamp()
		WHERE tenant_id = $1::uuid AND id = $2::uuid AND status NOT IN ('resolved', 'closed', 'canceled')`,
		tenantID, ticketID)
	if err != nil || tag.RowsAffected() == 0 {
		return err
	}
	_, err = r.Q.Exec(ctx, `
		INSERT INTO ticket_comments (tenant_id, ticket_id, author_id, author_email, body, visibility, kind)
		VALUES ($1::uuid, $2::uuid, NULL, 'monitoring@system', $3, 'internal', 'comment')`,
		tenantID, ticketID, fmt.Sprintf("Monitoring alert `%s` reported recovery; incident auto-resolved.", fingerprint))
	return err
}

// ResolveCIRef resolves a CI id, sys_id, or name in the tenant.
func (r *ProblemRoutes) ResolveCIRef(ctx context.Context, tenantID, ref string) (string, error) {
	ref = strings.TrimSpace(ref)
	if ref == "" {
		return "", nil
	}
	var id string
	err := r.Q.QueryRow(ctx, `
		SELECT id::text FROM configuration_items
		WHERE tenant_id = $1::uuid AND (id::text = $2 OR sys_id = $2 OR name = $2::citext)
		LIMIT 1`, tenantID, ref).Scan(&id)
	if db.IsNotFound(err) {
		return "", nil
	}
	return id, err
}

// PortalServiceStatus summarizes a business service's health for the self-service portal.
type PortalServiceStatus struct {
	ID           string `json:"id"`
	Name         string `json:"name"`
	Description  string `json:"description,omitempty"`
	Criticality  string `json:"criticality"`
	HealthStatus string `json:"health_status"`
	StatusNote   string `json:"status_note,omitempty"`
}

// PortalIncidentBanner summarizes an active major incident for requester deflection.
type PortalIncidentBanner struct {
	DeclarationID   string    `json:"declaration_id"`
	TicketID        string    `json:"ticket_id"`
	TicketNumber    string    `json:"ticket_number"`
	Title           string    `json:"title"`
	Severity        string    `json:"severity"`
	ImpactStatement string    `json:"impact_statement"`
	AffectedCount   int       `json:"affected_count"`
	ViewerAffected  bool      `json:"viewer_affected"`
	DeclaredAt      time.Time `json:"declared_at"`
}

// PortalStatus is the combined service health + active major incident banner payload.
type PortalStatus struct {
	Services  []PortalServiceStatus  `json:"services"`
	Incidents []PortalIncidentBanner `json:"incidents"`
}

// GetPortalStatus returns active business services with non-operational status or all active
// services plus any unresolved major incident declarations with subscriber counts.
func (r *ProblemRoutes) GetPortalStatus(ctx context.Context, tenantID, viewerID string) (PortalStatus, error) {
	out := PortalStatus{
		Services:  []PortalServiceStatus{},
		Incidents: []PortalIncidentBanner{},
	}
	srows, err := r.Q.Query(ctx, `
		SELECT id::text, name, description, criticality, health_status, status_note
		FROM business_services
		WHERE tenant_id = $1::uuid AND is_active = true
		ORDER BY CASE health_status
			WHEN 'major_outage' THEN 1
			WHEN 'degraded' THEN 2
			WHEN 'maintenance' THEN 3
			ELSE 4
		END, lower(name)`, tenantID)
	if err != nil {
		return out, err
	}
	for srows.Next() {
		var s PortalServiceStatus
		if err := srows.Scan(&s.ID, &s.Name, &s.Description, &s.Criticality, &s.HealthStatus, &s.StatusNote); err != nil {
			srows.Close()
			return out, err
		}
		out.Services = append(out.Services, s)
	}
	srows.Close()
	if err := srows.Err(); err != nil {
		return out, err
	}

	irows, err := r.Q.Query(ctx, `
		SELECT d.id::text, d.ticket_id::text, t.number, t.title, d.severity, d.impact_statement,
		       (SELECT count(*) FROM incident_subscribers s WHERE s.tenant_id = d.tenant_id AND s.ticket_id = d.ticket_id),
		       CASE WHEN $2 = '' THEN false ELSE EXISTS(
		           SELECT 1 FROM incident_subscribers s
		           WHERE s.tenant_id = d.tenant_id AND s.ticket_id = d.ticket_id AND s.user_id = $2::uuid
		       ) END,
		       d.declared_at
		FROM incident_declarations d
		JOIN tickets t ON t.id = d.ticket_id
		WHERE d.tenant_id = $1::uuid AND d.resolved_at IS NULL
		ORDER BY d.declared_at DESC`, tenantID, viewerID)
	if err != nil {
		return out, err
	}
	defer irows.Close()
	for irows.Next() {
		var inc PortalIncidentBanner
		if err := irows.Scan(&inc.DeclarationID, &inc.TicketID, &inc.TicketNumber, &inc.Title,
			&inc.Severity, &inc.ImpactStatement, &inc.AffectedCount, &inc.ViewerAffected, &inc.DeclaredAt); err != nil {
			return out, err
		}
		out.Incidents = append(out.Incidents, inc)
	}
	return out, irows.Err()
}

// MarkIncidentAffected subscribes a user to an active major incident ("I'm affected too (+1)")
// and adds them as a watcher on the underlying ticket so resolution notifications reach them.
// Resolved incidents return ErrIncidentState.
func (r *ProblemRoutes) MarkIncidentAffected(ctx context.Context, tenantID, ref, userID string) (int, error) {
	if err := r.LockIncident(ctx, tenantID, ref); err != nil {
		return 0, err
	}
	decl, err := r.GetIncident(ctx, tenantID, ref)
	if err != nil {
		return 0, err
	}
	if decl.ResolvedAt != nil {
		return 0, ErrIncidentState
	}
	if _, err := r.Q.Exec(ctx, `
		INSERT INTO incident_subscribers (tenant_id, ticket_id, user_id)
		VALUES ($1::uuid, $2::uuid, $3::uuid)
		ON CONFLICT (ticket_id, user_id) DO NOTHING`,
		tenantID, decl.TicketID, userID); err != nil {
		return 0, err
	}
	if _, err := r.Q.Exec(ctx, `
		INSERT INTO ticket_participants (tenant_id, ticket_id, user_id, role)
		VALUES ($1::uuid, $2::uuid, $3::uuid, 'watcher')
		ON CONFLICT (ticket_id, user_id) DO NOTHING`,
		tenantID, decl.TicketID, userID); err != nil {
		return 0, err
	}
	var count int
	err = r.Q.QueryRow(ctx, `
		SELECT count(*) FROM incident_subscribers
		WHERE tenant_id = $1::uuid AND ticket_id = $2::uuid`,
		tenantID, decl.TicketID).Scan(&count)
	return count, err
}
