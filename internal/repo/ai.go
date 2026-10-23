package repo

import (
	"context"
	"fmt"
	"strings"

	"github.com/shaneburrell/quikticket/internal/db"
)

// AI memory: the embedding store (polymorphic ai_embeddings) plus the keyword
// engines that keep triage/search useful with no LLM configured. Vector params
// travel as '[1,2,...]' text cast to ::vector — no new driver dependency.

// VecText renders a float32 slice as a pgvector literal.
func VecText(v []float32) string {
	var b strings.Builder
	b.WriteByte('[')
	for i, f := range v {
		if i > 0 {
			b.WriteByte(',')
		}
		fmt.Fprintf(&b, "%g", f)
	}
	b.WriteByte(']')
	return b.String()
}

type AIRoutes struct{ Q db.Querier }

func NewAI(q db.Querier) *AIRoutes { return &AIRoutes{Q: q} }

// --- embedding inventory ----------------------------------------------------------

// EmbedDims is the pgvector width of ai_embeddings.embedding.
const EmbedDims = 1536

// TicketEmbedQueue lists tickets in a non-closed status category whose text
// changed after the stored vector (or that have no vector yet). A recorded
// embed failure newer than the ticket is skipped until the ticket changes.
// The body is title plus description, the same composite hashed on upsert.
func (r *AIRoutes) TicketEmbedQueue(ctx context.Context, tenantID, model string, limit int) ([]TicketVecRow, error) {
	rows, err := r.Q.Query(ctx, `
		SELECT t.id::text, t.number,
		       t.title || E'\n' || left(coalesce(t.description, ''), 4000) AS body
		FROM tickets t
		JOIN ticket_statuses st
		  ON st.tenant_id = t.tenant_id
		 AND st.ticket_type_id = t.ticket_type_id
		 AND st.name = t.status
		WHERE t.tenant_id = $1
		  AND st.category <> 'closed'
		  AND st.category <> 'canceled'
		  AND NOT EXISTS (
		      SELECT 1 FROM ai_embeddings e
		      WHERE e.tenant_id = t.tenant_id AND e.entity_id = t.id
		        AND e.entity_type = 'ticket' AND e.model = $2
		        AND e.updated_at >= t.updated_at)
		  AND NOT EXISTS (
		      SELECT 1 FROM ai_embed_failures f
		      WHERE f.tenant_id = t.tenant_id AND f.entity_id = t.id
		        AND f.entity_type = 'ticket' AND f.model = $2
		        AND f.updated_at >= t.updated_at)
		ORDER BY t.updated_at LIMIT $3`, tenantID, model, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []TicketVecRow
	for rows.Next() {
		var t TicketVecRow
		if err := rows.Scan(&t.ID, &t.Number, &t.Body); err != nil {
			return nil, err
		}
		out = append(out, t)
	}
	return out, rows.Err()
}

type TicketVecRow struct {
	ID     string
	Number string
	Body   string
}

func (r *AIRoutes) UpsertEmbedding(ctx context.Context, tenantID, entityType, entityID, model string, vec []float32, contentHash string) error {
	if len(vec) != EmbedDims {
		return fmt.Errorf("ai: embedding dims %d, want %d", len(vec), EmbedDims)
	}
	_, err := r.Q.Exec(ctx, `
		INSERT INTO ai_embeddings (tenant_id, entity_type, entity_id, model, dims, content_hash, embedding)
		VALUES ($1, $2, $3, $4, $5, $6, $7::vector)
		ON CONFLICT (tenant_id, entity_type, entity_id, model) DO UPDATE
		SET dims = EXCLUDED.dims, content_hash = EXCLUDED.content_hash,
		    embedding = EXCLUDED.embedding, updated_at = clock_timestamp()`,
		tenantID, entityType, entityID, model, len(vec), contentHash, VecText(vec))
	return err
}

// RecordEmbedFailure remembers a per-entity embed error so the next tick
// skips it until the source row is updated.
func (r *AIRoutes) RecordEmbedFailure(ctx context.Context, tenantID, entityType, entityID, model, errmsg string) error {
	if errmsg == "" {
		errmsg = "embed failed"
	}
	_, err := r.Q.Exec(ctx, `
		INSERT INTO ai_embed_failures (tenant_id, entity_type, entity_id, model, last_error, attempts)
		VALUES ($1, $2, $3::uuid, $4, $5, 1)
		ON CONFLICT (tenant_id, entity_type, entity_id, model) DO UPDATE
		SET last_error = EXCLUDED.last_error,
		    attempts = ai_embed_failures.attempts + 1,
		    updated_at = clock_timestamp()`,
		tenantID, entityType, entityID, model, errmsg)
	return err
}

// ClearEmbedFailure drops a recorded failure after a successful upsert.
func (r *AIRoutes) ClearEmbedFailure(ctx context.Context, tenantID, entityType, entityID, model string) error {
	_, err := r.Q.Exec(ctx, `
		DELETE FROM ai_embed_failures
		WHERE tenant_id = $1 AND entity_type = $2 AND entity_id = $3::uuid AND model = $4`,
		tenantID, entityType, entityID, model)
	return err
}

// PruneEmbeddings drops vectors for tickets in a closed or canceled status
// category, or articles that fell out of the published state.
func (r *AIRoutes) PruneEmbeddings(ctx context.Context, tenantID string) (int, error) {
	res, err := r.Q.Exec(ctx, `
		DELETE FROM ai_embeddings e
		WHERE e.tenant_id = $1 AND (
			(e.entity_type = 'ticket' AND NOT EXISTS (
				SELECT 1 FROM tickets t
				JOIN ticket_statuses st
				  ON st.tenant_id = t.tenant_id
				 AND st.ticket_type_id = t.ticket_type_id
				 AND st.name = t.status
				WHERE t.id = e.entity_id AND t.tenant_id = e.tenant_id
				  AND st.category <> 'closed' AND st.category <> 'canceled'))
			OR (e.entity_type = 'kb_article' AND NOT EXISTS (
				SELECT 1 FROM kb_articles a
				WHERE a.id = e.entity_id AND a.tenant_id = e.tenant_id AND a.state = 'published')))`, tenantID)
	if err != nil {
		return 0, err
	}
	return int(res.RowsAffected()), nil
}

// --- semantic search ----------------------------------------------------------------

type VecHit struct {
	ID    string  `json:"id"`
	Title string  `json:"title"`
	Extra string  `json:"extra,omitempty"`
	Score float64 `json:"score"`
}

// VectorTickets ranks open tickets against a query vector (cosine).
// viewerID, when set, limits hits to tickets that user could open (requester,
// assignee, or watcher — the same predicate as TicketFilter.ParticipantID).
// Empty means staff with tickets:read_all.
func (r *AIRoutes) VectorTickets(ctx context.Context, tenantID, model string, vec []float32, excludeID, viewerID string, k int) ([]VecHit, error) {
	where := `e.tenant_id = $1 AND e.entity_type = 'ticket' AND e.model = $2
		  AND t.status <> 'closed' AND ($4 = '' OR t.id::text <> $4)`
	args := []any{tenantID, model, VecText(vec), excludeID, k}
	if viewerID != "" {
		where += participantClause
		args = append(args, viewerID)
	}
	rows, err := r.Q.Query(ctx, `
		SELECT t.id::text, t.number || ': ' || t.title, t.status,
		       1 - (e.embedding <=> $3::vector) AS score
		FROM ai_embeddings e
		JOIN tickets t ON t.id = e.entity_id AND t.tenant_id = e.tenant_id
		WHERE `+where+`
		ORDER BY e.embedding <=> $3::vector LIMIT $5`, args...)
	if err != nil {
		return nil, err
	}
	return scanHits(rows)
}

// VectorArticles ranks published KB articles against a query vector.
// includePrivate keeps articles that live in a private space; readers without
// kb:write pass false so those rows are excluded in SQL.
func (r *AIRoutes) VectorArticles(ctx context.Context, tenantID, model string, vec []float32, k int, includePrivate bool) ([]VecHit, error) {
	rows, err := r.Q.Query(ctx, `
		SELECT a.id::text, a.number || ': ' || a.title, a.slug,
		       1 - (e.embedding <=> $3::vector) AS score
		FROM ai_embeddings e
		JOIN kb_articles a ON a.id = e.entity_id AND a.tenant_id = e.tenant_id
		JOIN kb_spaces s ON s.id = a.space_id AND s.tenant_id = a.tenant_id
		WHERE e.tenant_id = $1 AND e.entity_type = 'kb_article' AND e.model = $2
		  AND a.state = 'published'
		  AND ($5 OR NOT s.is_private)
		ORDER BY e.embedding <=> $3::vector LIMIT $4`,
		tenantID, model, VecText(vec), k, includePrivate)
	if err != nil {
		return nil, err
	}
	return scanHits(rows)
}

func scanHits(rows interface {
	Next() bool
	Scan(...any) error
	Err() error
	Close()
}) ([]VecHit, error) {
	defer rows.Close()
	var out []VecHit
	for rows.Next() {
		var h VecHit
		if err := rows.Scan(&h.ID, &h.Title, &h.Extra, &h.Score); err != nil {
			return nil, err
		}
		out = append(out, h)
	}
	return out, rows.Err()
}

// --- keyword engines (the no-LLM world) ----------------------------------------------

// participantClause is TicketFilter.ParticipantID: the viewer opened the
// ticket or follows it (requester, assignee, and watcher all land in
// ticket_participants; requester_id covers the owner even before that row).
// $6 is the viewer slot both similarity queries share.
const participantClause = ` AND (t.requester_id = $6::uuid OR EXISTS (
		SELECT 1 FROM ticket_participants p WHERE p.ticket_id = t.id AND p.user_id = $6::uuid))`

// SimilarTicketsKeyword finds tickets whose title/description look alike,
// using pg_trgm on the title plus FTS. The score is a blend; ≥ 0.85 is the
// "likely duplicate" bar the triage tool reports.
//
// viewerID empty means staff (tickets:read_all): match title, search_vector,
// and comment_vector across every open ticket. A non-empty viewer is not
// staff: hits are limited to tickets they could open, and comment_vector is
// left out of the match so internal notes cannot steer the ranking.
func (r *AIRoutes) SimilarTicketsKeyword(ctx context.Context, tenantID, title, tsquery, excludeID, viewerID string, k int) ([]VecHit, error) {
	matchVec := `t.search_vector || t.comment_vector || t.internal_comment_vector`
	where := `t.tenant_id = $1 AND t.status <> 'closed'
		  AND ($3 = '' OR t.id::text <> $3)`
	args := []any{tenantID, title, excludeID, tsquery, k}
	if viewerID != "" {
		matchVec = `t.search_vector || t.comment_vector`
		where += participantClause
		args = append(args, viewerID)
	}
	rows, err := r.Q.Query(ctx, `
		SELECT t.id::text, t.number || ': ' || t.title, t.status,
		       GREATEST(
		           similarity(t.title, $2),
		           ts_rank(`+matchVec+`, to_tsquery('simple', $4))
		       ) AS score
		FROM tickets t
		WHERE `+where+`
		  AND (similarity(t.title, $2) > 0.25
		       OR `+matchVec+` @@ to_tsquery('simple', $4))
		ORDER BY score DESC LIMIT $5`, args...)
	if err != nil {
		return nil, err
	}
	return scanHits(rows)
}

// TitleTokens turns a ticket title into an OR-tsquery body ("vpn | keeps |
// dropping"). 'simple' never stems, so an AND query over an exact title has
// miserable recall for near-duplicates; OR + ts_rank gets the twins to the
// top without dragging in the whole registry.
func TitleTokens(title string) string {
	clean := strings.ToLower(title)
	fields := strings.FieldsFunc(clean, func(r rune) bool {
		return !(r >= 'a' && r <= 'z' || r >= '0' && r <= '9')
	})
	var keep []string
	for _, f := range fields {
		if len(f) >= 3 {
			keep = append(keep, f)
		}
	}
	return strings.Join(keep, " | ")
}

// SearchArticlesKeyword is the KB fallback for semantic article search: FTS
// rank over published articles. includePrivate keeps private-space rows for
// kb:write; readers pass false.
func (r *AIRoutes) SearchArticlesKeyword(ctx context.Context, tenantID, q string, k int, includePrivate bool) ([]VecHit, error) {
	rows, err := r.Q.Query(ctx, `
		SELECT a.id::text, a.number || ': ' || a.title, a.slug,
		       ts_rank(a.search_vector, plainto_tsquery('english', $2)) AS score
		FROM kb_articles a
		JOIN kb_spaces s ON s.id = a.space_id AND s.tenant_id = a.tenant_id
		WHERE a.tenant_id = $1 AND a.state = 'published'
		  AND ($4 OR NOT s.is_private)
		  AND a.search_vector @@ plainto_tsquery('english', $2)
		ORDER BY score DESC LIMIT $3`, tenantID, q, k, includePrivate)
	if err != nil {
		return nil, err
	}
	return scanHits(rows)
}

// TriageVocabulary is a compact snapshot the keyword classifier matches against:
// enabled ticket types and their categories, plus CI names for grounding.
type TriageVocabulary struct {
	TicketTypes  []string `json:"ticket_types"`
	CINames      []string `json:"ci_names"`
	KBCategories []string `json:"kb_categories"`
}

func (r *AIRoutes) Vocabulary(ctx context.Context, tenantID string) (TriageVocabulary, error) {
	var v TriageVocabulary
	rows, err := r.Q.Query(ctx, `
		SELECT name FROM ticket_types WHERE tenant_id = $1 AND is_active ORDER BY sort`, tenantID)
	if err != nil {
		return v, err
	}
	for rows.Next() {
		var s string
		if err := rows.Scan(&s); err != nil {
			rows.Close()
			return v, err
		}
		v.TicketTypes = append(v.TicketTypes, s)
	}
	rows.Close()

	rows, err = r.Q.Query(ctx, `
		SELECT name FROM configuration_items WHERE tenant_id = $1 ORDER BY name LIMIT 500`, tenantID)
	if err != nil {
		return v, err
	}
	for rows.Next() {
		var s string
		if err := rows.Scan(&s); err != nil {
			rows.Close()
			return v, err
		}
		v.CINames = append(v.CINames, s)
	}
	rows.Close()

	rows, err = r.Q.Query(ctx, `
		SELECT DISTINCT name FROM kb_spaces WHERE tenant_id = $1 ORDER BY name`, tenantID)
	if err != nil {
		return v, err
	}
	for rows.Next() {
		var s string
		if err := rows.Scan(&s); err != nil {
			rows.Close()
			return v, err
		}
		v.KBCategories = append(v.KBCategories, s)
	}
	rows.Close()
	return v, nil
}

// TicketFullText assembles the summarization source text: title, description,
// and the tail of the comment thread. includeInternal matches ListComments:
// callers without tickets:assign only see public rows, so an internal note
// cannot land in a summary.
func (r *AIRoutes) TicketFullText(ctx context.Context, tenantID, ticketID string, includeInternal bool) (title, body string, comments []string, err error) {
	var desc *string
	if err = r.Q.QueryRow(ctx, `
		SELECT title, description FROM tickets WHERE tenant_id = $1 AND id::text = $2`,
		tenantID, ticketID).Scan(&title, &desc); err != nil {
		return "", "", nil, err
	}
	if desc != nil {
		body = *desc
	}
	rows, err := r.Q.Query(ctx, `
		SELECT u.display_name || ': ' || left(c.body, 500)
		FROM ticket_comments c JOIN users u ON u.id = c.author_id
		WHERE c.tenant_id = $1 AND c.ticket_id::text = $2
		  AND ($3 OR c.visibility = 'public')
		ORDER BY c.created_at DESC LIMIT 8`, tenantID, ticketID, includeInternal)
	if err != nil {
		return "", "", nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var s string
		if err := rows.Scan(&s); err != nil {
			return "", "", nil, err
		}
		comments = append(comments, s)
	}
	return title, body, comments, rows.Err()
}

// TicketLite is the minimal ticket read the AI engines need.
type TicketLite struct {
	ID          string `json:"id"`
	Number      string `json:"number"`
	Type        string `json:"type"`
	Title       string `json:"title"`
	Status      string `json:"status"`
	Priority    string `json:"priority"`
	Description string `json:"description"`
}

func (r *AIRoutes) TicketLite(ctx context.Context, tenantID, ref string) (TicketLite, error) {
	var t TicketLite
	err := r.Q.QueryRow(ctx, `
		SELECT t.id::text, t.number, ty.name, t.title, t.status, t.priority, t.description
		FROM tickets t JOIN ticket_types ty ON ty.id = t.ticket_type_id
		WHERE t.tenant_id = $1 AND (t.id::text = $2 OR t.number = $2)`, tenantID, ref).
		Scan(&t.ID, &t.Number, &t.Type, &t.Title, &t.Status, &t.Priority, &t.Description)
	return t, err
}

// LogTriage records one suggestion for auditability.
func (r *AIRoutes) LogTriage(ctx context.Context, tenantID, ticketID, askedBy, engine string, suggestion []byte) error {
	var actor any
	if askedBy != "" {
		actor = askedBy
	}
	_, err := r.Q.Exec(ctx, `
		INSERT INTO ai_triage_log (tenant_id, ticket_id, asked_by, engine, suggestion)
		VALUES ($1, $2, NULLIF($3, '')::uuid, $4, $5)`,
		tenantID, ticketID, actor, engine, suggestion)
	return err
}

// TenantIDs lists every tenant (the AI ingest worker iterates them all).
func (r *AIRoutes) TenantIDs(ctx context.Context) ([]string, error) {
	rows, err := r.Q.Query(ctx, `SELECT id::text FROM tenants ORDER BY created_at`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		out = append(out, id)
	}
	return out, rows.Err()
}
