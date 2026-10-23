package repo

import (
	"context"
	"fmt"
	"time"

	"github.com/shaneburrell/quikticket/internal/db"
)

// Knowledge base: spaces, versioned articles with a review workflow, view
// counts and helpful votes. Search is FTS here; the AI layer layers vectors on
// top of the same rows (ai_embeddings).

type KBRoutes struct{ Q db.Querier }

func NewKB(q db.Querier) *KBRoutes { return &KBRoutes{Q: q} }

// --- spaces ---------------------------------------------------------------------

type KBSpace struct {
	ID           string `json:"id"`
	Name         string `json:"name"`
	Description  string `json:"description"`
	IsPrivate    bool   `json:"is_private"`
	ArticleCount int    `json:"article_count"`
}

func (r *KBRoutes) UpsertSpace(ctx context.Context, tenantID, name, desc string, private bool) (string, error) {
	var id string
	err := r.Q.QueryRow(ctx, `
		INSERT INTO kb_spaces (tenant_id, name, description, is_private)
		VALUES ($1, $2, $3, $4)
		ON CONFLICT (tenant_id, name) DO UPDATE
		SET description = EXCLUDED.description, is_private = EXCLUDED.is_private
		RETURNING id::text`, tenantID, name, desc, private).Scan(&id)
	return id, err
}

// ListSpaces hides private spaces unless the caller may write KB (staff).
func (r *KBRoutes) ListSpaces(ctx context.Context, tenantID string, includePrivate bool) ([]KBSpace, error) {
	rows, err := r.Q.Query(ctx, `
		SELECT s.id::text, s.name, s.description, s.is_private,
		       count(a.id) FILTER (WHERE a.state = 'published')
		FROM kb_spaces s
		LEFT JOIN kb_articles a ON a.space_id = s.id
		WHERE s.tenant_id = $1 AND ($2 OR NOT s.is_private)
		GROUP BY s.id ORDER BY s.name LIMIT 200`, tenantID, includePrivate)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []KBSpace
	for rows.Next() {
		var s KBSpace
		if err := rows.Scan(&s.ID, &s.Name, &s.Description, &s.IsPrivate, &s.ArticleCount); err != nil {
			return nil, err
		}
		out = append(out, s)
	}
	return out, rows.Err()
}

func (r *KBRoutes) GetSpace(ctx context.Context, tenantID, ref string) (KBSpace, error) {
	var s KBSpace
	err := r.Q.QueryRow(ctx, `
		SELECT id::text, name, description, is_private, 0
		FROM kb_spaces WHERE tenant_id = $1 AND (id::text = $2 OR name = $2)`, tenantID, ref).
		Scan(&s.ID, &s.Name, &s.Description, &s.IsPrivate, &s.ArticleCount)
	return s, err
}

// --- articles ---------------------------------------------------------------------

type KBArticle struct {
	ID        string `json:"id"`
	SpaceID   string `json:"space_id"`
	SpaceName string `json:"space_name,omitempty"`
	// IsPrivate mirrors kb_spaces.is_private so a direct fetch can apply the
	// same rule as search. Omitted from JSON when the space is public.
	IsPrivate bool   `json:"is_private,omitempty"`
	Number    string `json:"number"`
	Slug      string `json:"slug"`
	Title     string `json:"title"`
	Body      string `json:"body"`
	State     string `json:"state"`
	// Kind separates known errors (promoted by the problem domain) from
	// ordinary articles; the same list/search surfaces show both.
	Kind        string     `json:"kind"`
	Version     int        `json:"version"`
	Author      string     `json:"author,omitempty"`
	PublishedAt *time.Time `json:"published_at,omitempty"`
	ReviewDue   *string    `json:"review_due,omitempty"`
	Views       int        `json:"views"`
	HelpfulYes  int        `json:"helpful_yes"`
	HelpfulNo   int        `json:"helpful_no"`
	CIIDs       []string   `json:"ci_ids"`
	TicketTypes []string   `json:"ticket_types"`
	UpdatedAt   time.Time  `json:"updated_at"`
}

const kbCols = `a.id::text, a.space_id::text, s.name, a.number, a.slug, a.title, a.body, a.state,
	a.kind,
	a.version, COALESCE(u.display_name, ''), a.published_at, a.review_due::text,
	a.views, a.helpful_yes, a.helpful_no, a.ci_ids, a.ticket_types, a.updated_at,
	s.is_private`

func scanKB(row interface{ Scan(...any) error }) (KBArticle, error) {
	var a KBArticle
	err := row.Scan(&a.ID, &a.SpaceID, &a.SpaceName, &a.Number, &a.Slug, &a.Title, &a.Body,
		&a.State, &a.Kind, &a.Version, &a.Author, &a.PublishedAt, &a.ReviewDue,
		&a.Views, &a.HelpfulYes, &a.HelpfulNo, &a.CIIDs, &a.TicketTypes, &a.UpdatedAt,
		&a.IsPrivate)
	if a.CIIDs == nil {
		a.CIIDs = []string{}
	}
	if a.TicketTypes == nil {
		a.TicketTypes = []string{}
	}
	return a, err
}

func (r *KBRoutes) NextKBNumber(ctx context.Context, tenantID string) (string, error) {
	var n int64
	err := r.Q.QueryRow(ctx, `
		INSERT INTO kb_counters (tenant_id, last_number) VALUES ($1, 1001)
		ON CONFLICT (tenant_id) DO UPDATE SET last_number = kb_counters.last_number + 1
		RETURNING last_number::bigint`, tenantID).Scan(&n)
	if err != nil {
		return "", err
	}
	return fmt.Sprintf("KB-%d", n), nil
}

type KBArticleInput struct {
	SpaceID     string
	Slug        string
	Number      string
	Title       string
	Body        string
	CIIDs       []string
	TicketTypes []string
	ReviewDue   string // yyyy-mm-dd or ""
}

func (r *KBRoutes) CreateArticle(ctx context.Context, tenantID, authorID string, in KBArticleInput) (string, error) {
	if in.CIIDs == nil {
		in.CIIDs = []string{}
	}
	if in.TicketTypes == nil {
		in.TicketTypes = []string{}
	}
	var id string
	err := r.Q.QueryRow(ctx, `
		INSERT INTO kb_articles (tenant_id, space_id, number, slug, title, body, author_id,
		    ci_ids, ticket_types, review_due)
		VALUES ($1, $2, $3, $4, $5, $6, NULLIF($7, '')::uuid, $8, $9, NULLIF($10, '')::date)
		RETURNING id::text`,
		tenantID, in.SpaceID, in.Number, in.Slug, in.Title, in.Body, authorID,
		in.CIIDs, in.TicketTypes, in.ReviewDue).Scan(&id)
	if err != nil {
		return "", err
	}
	return id, r.StoreVersion(ctx, tenantID, id, 1, in.Title, in.Body, authorID, "initial")
}

func (r *KBRoutes) GetArticle(ctx context.Context, tenantID, ref string) (KBArticle, error) {
	row := r.Q.QueryRow(ctx, `SELECT `+kbCols+`
		FROM kb_articles a JOIN kb_spaces s ON s.id = a.space_id
		LEFT JOIN users u ON u.id = a.author_id
		WHERE a.tenant_id = $1 AND (a.id::text = $2 OR a.number = $2 OR a.slug = $2)`, tenantID, ref)
	return scanKB(row)
}

type KBFilter struct {
	Space  string
	Q      string
	CI     string // CI id or name: articles related to this CI
	Limit  int
	Offset int
	// IncludePrivate keeps articles that live in a private space. The service
	// sets it for kb:write; everyone else is filtered in SQL so search cannot
	// bypass the same rule Get enforces.
	IncludePrivate bool
}

// SearchArticles ranks with ts_rank over the trigger-maintained vector plus a
// title ILIKE safety net. states controls which workflow states are visible to
// the caller (the service decides). Private spaces are excluded unless
// IncludePrivate is set.
func (r *KBRoutes) SearchArticles(ctx context.Context, tenantID string, f KBFilter, states []string) ([]KBArticle, int, error) {
	where := `a.tenant_id = $1 AND a.state = ANY($2) AND ($3 OR NOT s.is_private)`
	args := []any{tenantID, states, f.IncludePrivate}
	n, qpos := 3, 0
	if f.Space != "" {
		n++
		where += fmt.Sprintf(` AND (s.name = $%d OR s.id::text = $%d)`, n, n)
		args = append(args, f.Space)
	}
	if f.Q != "" {
		n++
		qpos = n
		where += fmt.Sprintf(` AND (a.search_vector @@ plainto_tsquery('english', $%d) OR a.title ILIKE '%%'||$%d||'%%')`, n, n)
		args = append(args, f.Q)
	}
	if f.CI != "" {
		n++
		where += fmt.Sprintf(` AND (EXISTS (SELECT 1 FROM unnest(a.ci_ids) cid WHERE cid::text = $%d)
			OR EXISTS (SELECT 1 FROM configuration_items c WHERE c.id = ANY(a.ci_ids)
			           AND (c.name = $%d OR c.id::text = $%d)))`, n, n, n)
		args = append(args, f.CI)
	}

	var total int
	if err := r.Q.QueryRow(ctx, `SELECT count(*)
		FROM kb_articles a JOIN kb_spaces s ON s.id = a.space_id
		WHERE `+where, args...).Scan(&total); err != nil {
		return nil, 0, err
	}

	// the rank term may only reference the tsquery parameter when one exists;
	// an empty-q browse sorts purely by recency
	rankSel := `0::float8 AS rank`
	if qpos > 0 {
		rankSel = fmt.Sprintf(`ts_rank(a.search_vector, plainto_tsquery('english', $%d)) AS rank`, qpos)
	}
	args = append(args, f.Limit, f.Offset)
	rows, err := r.Q.Query(ctx, `SELECT `+kbCols+`,
		`+rankSel+`
		FROM kb_articles a JOIN kb_spaces s ON s.id = a.space_id
		LEFT JOIN users u ON u.id = a.author_id
		WHERE `+where+`
		ORDER BY rank DESC, a.updated_at DESC
		LIMIT $`+fmt.Sprint(len(args)-1)+` OFFSET $`+fmt.Sprint(len(args)), args...)
	if err != nil {
		return nil, 0, err
	}
	defer rows.Close()
	var out []KBArticle
	for rows.Next() {
		var a KBArticle
		var rank float32
		if err := rows.Scan(&a.ID, &a.SpaceID, &a.SpaceName, &a.Number, &a.Slug, &a.Title, &a.Body,
			&a.State, &a.Kind, &a.Version, &a.Author, &a.PublishedAt, &a.ReviewDue,
			&a.Views, &a.HelpfulYes, &a.HelpfulNo, &a.CIIDs, &a.TicketTypes, &a.UpdatedAt,
			&a.IsPrivate, &rank); err != nil {
			return nil, 0, err
		}
		out = append(out, a)
	}
	if out == nil {
		out = []KBArticle{}
	}
	return out, total, rows.Err()
}

func (r *KBRoutes) UpdateArticle(ctx context.Context, tenantID, id string, sets map[string]any) (KBArticle, error) {
	var args []any
	sql := "UPDATE kb_articles SET updated_at = clock_timestamp()"
	i := 3
	for k, v := range sets {
		sql += fmt.Sprintf(", %s = $%d", k, i)
		args = append(args, v)
		i++
	}
	sql += ` WHERE tenant_id = $1 AND id::text = $2`
	if _, err := r.Q.Exec(ctx, sql, append([]any{tenantID, id}, args...)...); err != nil {
		return KBArticle{}, err
	}
	return r.GetArticle(ctx, tenantID, id)
}

func (r *KBRoutes) StoreVersion(ctx context.Context, tenantID, articleID string, version int, title, body, actorID, note string) error {
	var actor any
	if actorID != "" {
		actor = actorID
	}
	_, err := r.Q.Exec(ctx, `
		INSERT INTO kb_article_versions (tenant_id, article_id, version, title, body, changed_by, change_note)
		VALUES ($1, $2, $3, $4, $5, NULLIF($6, '')::uuid, $7)
		ON CONFLICT (article_id, version) DO NOTHING`,
		tenantID, articleID, version, title, body, actor, note)
	return err
}

func (r *KBRoutes) ArticleVersions(ctx context.Context, tenantID, articleID string) ([]map[string]any, error) {
	rows, err := r.Q.Query(ctx, `
		SELECT v.version, v.title, COALESCE(u.display_name, ''), v.change_note, v.created_at
		FROM kb_article_versions v LEFT JOIN users u ON u.id = v.changed_by
		WHERE v.tenant_id = $1 AND v.article_id::text = $2 ORDER BY v.version DESC LIMIT 200`, tenantID, articleID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []map[string]any
	for rows.Next() {
		var ver int
		var title, by, note string
		var at time.Time
		if err := rows.Scan(&ver, &title, &by, &note, &at); err != nil {
			return nil, err
		}
		out = append(out, map[string]any{"version": ver, "title": title, "changed_by": by,
			"change_note": note, "created_at": at})
	}
	return out, rows.Err()
}

func (r *KBRoutes) RecordView(ctx context.Context, tenantID, articleID, viewerID string) error {
	var v any
	if viewerID != "" {
		v = viewerID
	}
	if _, err := r.Q.Exec(ctx, `
		INSERT INTO kb_views (tenant_id, article_id, viewer_id) VALUES ($1, $2, $3)`, tenantID, articleID, v); err != nil {
		return err
	}
	// the counter on the article is what lists and search cards show
	_, err := r.Q.Exec(ctx, `
		UPDATE kb_articles SET views = views + 1 WHERE tenant_id = $1 AND id::text = $2`, tenantID, articleID)
	return err
}

// Vote records one voter's verdict on an article. The article row is locked
// first so concurrent votes on one article serialize (and every lock order in
// this package takes the article before its vote rows). A first vote moves the
// rollup by one; repeating the same verdict changes nothing; flipping moves
// one unit between the columns instead of inflating both — the counter's
// per-unit meaning is now "one voter", guaranteed by kb_votes' PK.
func (r *KBRoutes) Vote(ctx context.Context, tenantID, articleID, userID string, helpful bool) error {
	if _, err := r.Q.Exec(ctx, `SELECT 1 FROM kb_articles WHERE tenant_id = $1 AND id = $2::uuid FOR UPDATE`,
		tenantID, articleID); err != nil {
		return err
	}
	var prev bool
	err := r.Q.QueryRow(ctx, `SELECT helpful FROM kb_votes
		WHERE tenant_id = $1 AND article_id = $2::uuid AND user_id = $3::uuid`,
		tenantID, articleID, userID).Scan(&prev)
	fresh := err != nil
	if err != nil && !db.IsNotFound(err) {
		return err
	}
	if !fresh && prev == helpful {
		return nil // same verdict: the voter already counted
	}
	if _, err := r.Q.Exec(ctx, `
		INSERT INTO kb_votes (tenant_id, article_id, user_id, helpful)
		VALUES ($1, $2::uuid, $3::uuid, $4)
		ON CONFLICT (tenant_id, article_id, user_id)
		DO UPDATE SET helpful = EXCLUDED.helpful, updated_at = clock_timestamp()`,
		tenantID, articleID, userID, helpful); err != nil {
		return err
	}
	if fresh {
		col := "helpful_no"
		if helpful {
			col = "helpful_yes"
		}
		_, err = r.Q.Exec(ctx, `UPDATE kb_articles SET `+col+` = `+col+` + 1
			WHERE tenant_id = $1 AND id = $2::uuid`, tenantID, articleID)
		return err
	}
	// A flip: move the voter's single unit between columns.
	_, err = r.Q.Exec(ctx, `UPDATE kb_articles
		SET helpful_yes = helpful_yes + CASE WHEN $3 THEN 1 ELSE -1 END,
		    helpful_no  = helpful_no  + CASE WHEN $3 THEN -1 ELSE 1 END
		WHERE tenant_id = $1 AND id = $2::uuid`, tenantID, articleID, helpful)
	return err
}

// DeadLinks reports published articles whose ci_ids reference CIs that no
// longer exist — the KB's rot detector.
func (r *KBRoutes) DeadLinks(ctx context.Context, tenantID string) ([]map[string]any, error) {
	rows, err := r.Q.Query(ctx, `
		SELECT a.number, a.title, a.id::text, count(*) FILTER (WHERE c.id IS NULL) AS dead
		FROM kb_articles a
		JOIN LATERAL unnest(a.ci_ids) AS cid ON TRUE
		LEFT JOIN configuration_items c ON c.id = cid AND c.tenant_id = a.tenant_id
		WHERE a.tenant_id = $1 AND a.state = 'published'
		GROUP BY a.number, a.title, a.id
		HAVING count(*) FILTER (WHERE c.id IS NULL) > 0
		ORDER BY a.number LIMIT 200`, tenantID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []map[string]any
	for rows.Next() {
		var number, title, id string
		var dead int
		if err := rows.Scan(&number, &title, &id, &dead); err != nil {
			return nil, err
		}
		out = append(out, map[string]any{"number": number, "title": title, "article_id": id,
			"dead_ci_refs": dead})
	}
	return out, rows.Err()
}

// ArticleEmbedBatch lists published articles whose current content hash is
// not yet in ai_embeddings for the model — the AI worker's queue.
func (r *KBRoutes) ArticleEmbedBatch(ctx context.Context, tenantID, model string, limit int) ([]KBArticle, error) {
	rows, err := r.Q.Query(ctx, `
		SELECT `+kbCols+`
		FROM kb_articles a JOIN kb_spaces s ON s.id = a.space_id
		LEFT JOIN users u ON u.id = a.author_id
		WHERE a.tenant_id = $1 AND a.state = 'published'
		  AND NOT EXISTS (SELECT 1 FROM ai_embeddings e
		      WHERE e.entity_id = a.id AND e.entity_type = 'kb_article' AND e.model = $2
		        AND e.content_hash = md5(a.title || E'\n' || a.body))
		ORDER BY a.updated_at LIMIT $3`, tenantID, model, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []KBArticle
	for rows.Next() {
		a, err := scanKB(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, a)
	}
	return out, rows.Err()
}
