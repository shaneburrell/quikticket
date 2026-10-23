// Package kb is the knowledge base: spaces, versioned articles with a review
// workflow (draft → in_review → approved → published → archived), FTS search
// with optional semantic ranking, view counts and helpful votes. Publishing
// requires kb:publish — that IS the review sign-off; the author writes, the
// publisher approves with their permission, no separate approval engine row
// needed for a document.
package kb

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"regexp"
	"strings"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/shaneburrell/quikticket/internal/ai"
	"github.com/shaneburrell/quikticket/internal/authz"
	"github.com/shaneburrell/quikticket/internal/clock"
	"github.com/shaneburrell/quikticket/internal/config"
	"github.com/shaneburrell/quikticket/internal/db"
	"github.com/shaneburrell/quikticket/internal/features"
	"github.com/shaneburrell/quikticket/internal/repo"
	"github.com/shaneburrell/quikticket/internal/tenant"
)

var (
	ErrNotFound = errors.New("kb: not found")
	ErrState    = errors.New("kb: invalid state transition")
	ErrInvalid  = errors.New("kb: invalid input")
)

// Semantic is the optional AI hook (nil-safe): hybrid ranking for Search and
// article suggestions. The ai service satisfies it; tests use keyword-only.
type Semantic interface {
	SemanticArticles(ctx context.Context, query string, k int) ([]ai.Hit, error)
}

type Service struct {
	cfg    *config.Config
	pool   *pgxpool.Pool
	logger *slog.Logger
	ai     Semantic
	clk    clock.Clock
}

func New(cfg *config.Config, pool *pgxpool.Pool, logger *slog.Logger) *Service {
	return &Service{cfg: cfg, pool: pool, logger: logger, clk: clock.Real{}}
}

func (s *Service) WithClock(c clock.Clock) *Service {
	s.clk = c
	return s
}

func (s *Service) now() time.Time {
	if s.clk == nil {
		return clock.Real{}.Now()
	}
	return s.clk.Now()
}

// SetAI wires the optional semantic layer (CLI does this when ai exists).
func (s *Service) SetAI(a Semantic) { s.ai = a }

func actorFrom(ctx context.Context) (tenant.Actor, error) {
	a, ok := tenant.FromContext(ctx)
	if !ok || a.TenantID == "" {
		return a, errors.New("kb: actor required")
	}
	return a, nil
}

func (s *Service) repo(ctx context.Context) *repo.KBRoutes {
	return repo.NewKB(db.QuerierFrom(ctx, s.pool))
}

// --- spaces -----------------------------------------------------------------------

func (s *Service) UpsertSpace(ctx context.Context, name, desc string, private bool) (string, error) {
	if err := authz.Require(ctx, authz.KBWrite); err != nil {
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
		id, err = repo.NewKB(q).UpsertSpace(ctx, a.TenantID, name, desc, private)
		return err
	})
	return id, err
}

func (s *Service) ListSpaces(ctx context.Context) ([]repo.KBSpace, error) {
	if err := authz.Require(ctx, authz.KBRead); err != nil {
		return nil, err
	}
	a, err := actorFrom(ctx)
	if err != nil {
		return nil, err
	}
	out, err := s.repo(ctx).ListSpaces(ctx, a.TenantID, authz.Can(ctx, authz.KBWrite))
	if out == nil {
		out = []repo.KBSpace{}
	}
	return out, err
}

// --- articles -----------------------------------------------------------------------

type ArticleInput struct {
	Space       string   `json:"space"` // name or id
	Title       string   `json:"title"`
	Body        string   `json:"body"`
	CIs         []string `json:"cis"` // CI names or ids
	TicketTypes []string `json:"ticket_types"`
	ReviewDue   string   `json:"review_due"` // yyyy-mm-dd
	ChangeNote  string   `json:"change_note"`
}

var slugRe = regexp.MustCompile(`[^a-z0-9]+`)

func slugify(s string) string {
	s = strings.ToLower(strings.TrimSpace(s))
	s = slugRe.ReplaceAllString(s, "-")
	return strings.Trim(s, "-")
}

// CreateArticle drafts a new KB- article in the given space.
func (s *Service) CreateArticle(ctx context.Context, in ArticleInput) (repo.KBArticle, error) {
	if err := authz.Require(ctx, authz.KBWrite); err != nil {
		return repo.KBArticle{}, err
	}
	a, err := actorFrom(ctx)
	if err != nil {
		return repo.KBArticle{}, err
	}
	if strings.TrimSpace(in.Title) == "" || strings.TrimSpace(in.Space) == "" {
		return repo.KBArticle{}, fmt.Errorf("kb: title and space are required: %w", ErrInvalid)
	}
	if err := validReviewDue(in.ReviewDue); err != nil {
		return repo.KBArticle{}, err
	}
	var out repo.KBArticle
	err = db.RunInTenantTx(ctx, s.pool, a.TenantID, func(ctx context.Context, q db.Querier) error {
		r := repo.NewKB(q)
		space, err := r.GetSpace(ctx, a.TenantID, in.Space)
		if err != nil {
			return fmt.Errorf("kb: space %q: %w", in.Space, ErrNotFound)
		}
		ciIDs, err := resolveCIs(ctx, q, a.TenantID, in.CIs)
		if err != nil {
			return err
		}
		number, err := r.NextKBNumber(ctx, a.TenantID)
		if err != nil {
			return err
		}
		slug := slugify(in.Title)
		if slug == "" {
			slug = strings.ToLower(number)
		}
		id, err := r.CreateArticle(ctx, a.TenantID, a.UserID, repo.KBArticleInput{
			SpaceID: space.ID, Slug: slug, Number: number, Title: strings.TrimSpace(in.Title),
			Body: in.Body, CIIDs: ciIDs, TicketTypes: in.TicketTypes, ReviewDue: in.ReviewDue,
		})
		if err != nil {
			if strings.Contains(err.Error(), "duplicate key") {
				return fmt.Errorf("kb: slug exists: %w", ErrInvalid)
			}
			return err
		}
		out, err = r.GetArticle(ctx, a.TenantID, id)
		return err
	})
	return out, err
}

// UpdateArticle edits content. Published articles keep their state (an edit
// is stamped as a new version); a reviewer may send published→draft to force
// re-review.
func (s *Service) UpdateArticle(ctx context.Context, ref string, in ArticleInput) (repo.KBArticle, error) {
	if err := authz.Require(ctx, authz.KBWrite); err != nil {
		return repo.KBArticle{}, err
	}
	a, err := actorFrom(ctx)
	if err != nil {
		return repo.KBArticle{}, err
	}
	if err := validReviewDue(in.ReviewDue); err != nil {
		return repo.KBArticle{}, err
	}
	var out repo.KBArticle
	err = db.RunInTenantTx(ctx, s.pool, a.TenantID, func(ctx context.Context, q db.Querier) error {
		r := repo.NewKB(q)
		cur, err := r.GetArticle(ctx, a.TenantID, ref)
		if err != nil {
			return mapNotFound(err)
		}
		if cur.State == "archived" {
			return fmt.Errorf("kb: %s is archived: %w", cur.Number, ErrState)
		}
		sets := map[string]any{}
		if strings.TrimSpace(in.Title) != "" && in.Title != cur.Title {
			sets["title"] = strings.TrimSpace(in.Title)
		}
		if in.Body != "" && in.Body != cur.Body {
			sets["body"] = in.Body
		}
		if in.ReviewDue != "" {
			sets["review_due"] = in.ReviewDue
		}
		if in.CIs != nil {
			ciIDs, err := resolveCIs(ctx, q, a.TenantID, in.CIs)
			if err != nil {
				return err
			}
			sets["ci_ids"] = ciIDs
		}
		if in.TicketTypes != nil {
			sets["ticket_types"] = in.TicketTypes
		}
		contentChanged := false
		if _, ok := sets["title"]; ok {
			contentChanged = true
		}
		if _, ok := sets["body"]; ok {
			contentChanged = true
		}
		if len(sets) == 0 {
			out = cur
			return nil
		}
		if contentChanged {
			sets["version"] = cur.Version + 1
			if cur.State == "published" || cur.State == "approved" {
				sets["state"] = "in_review"
			}
		}
		out, err = r.UpdateArticle(ctx, a.TenantID, cur.ID, sets)
		if err != nil {
			return err
		}
		if contentChanged {
			note := in.ChangeNote
			if note == "" {
				note = "edit"
			}
			return r.StoreVersion(ctx, a.TenantID, cur.ID, out.Version, out.Title, out.Body, a.UserID, note)
		}
		return nil
	})
	return out, err
}

var kbMoves = map[string][]string{
	"draft":     {"in_review", "archived"},
	"in_review": {"approved", "draft", "archived"},
	"approved":  {"published", "draft", "archived"},
	"published": {"archived", "draft"},
	"archived":  {"draft"},
}

// Transition walks the review workflow. Moving OUT of in_review (approve) or
// into published requires kb:publish — the reviewer's sign-off. Writing
// in_review (submitting) only needs kb:write.
func (s *Service) Transition(ctx context.Context, ref, to string) (repo.KBArticle, error) {
	a, err := actorFrom(ctx)
	if err != nil {
		return repo.KBArticle{}, err
	}
	if to == "approved" || to == "published" {
		if err := authz.Require(ctx, authz.KBPublish); err != nil {
			return repo.KBArticle{}, err
		}
	} else if err := authz.Require(ctx, authz.KBWrite); err != nil {
		return repo.KBArticle{}, err
	}
	var out repo.KBArticle
	err = db.RunInTenantTx(ctx, s.pool, a.TenantID, func(ctx context.Context, q db.Querier) error {
		r := repo.NewKB(q)
		cur, err := r.GetArticle(ctx, a.TenantID, ref)
		if err != nil {
			return mapNotFound(err)
		}
		legal := false
		for _, m := range kbMoves[cur.State] {
			if m == to {
				legal = true
			}
		}
		if !legal {
			return fmt.Errorf("kb: %s cannot move %s → %s: %w", cur.Number, cur.State, to, ErrState)
		}
		sets := map[string]any{"state": to}
		if to == "published" {
			sets["published_at"] = s.now()
		}
		out, err = r.UpdateArticle(ctx, a.TenantID, cur.ID, sets)
		return err
	})
	return out, err
}

// articleVisible is the read rule for one article. kb:write sees every state
// and every space. Everyone else sees published articles in public spaces
// only — a private space is treated like an unpublished draft, including on
// a direct fetch that never went through search.
func articleVisible(ctx context.Context, art repo.KBArticle) bool {
	if authz.Can(ctx, authz.KBWrite) {
		return true
	}
	return art.State == "published" && !art.IsPrivate
}

// Get returns one article and records a view (staff drafts are not counted).
func (s *Service) Get(ctx context.Context, ref string) (repo.KBArticle, error) {
	if err := authz.Require(ctx, authz.KBRead); err != nil {
		return repo.KBArticle{}, err
	}
	a, err := actorFrom(ctx)
	if err != nil {
		return repo.KBArticle{}, err
	}
	var out repo.KBArticle
	err = db.RunInTenantTx(ctx, s.pool, a.TenantID, func(ctx context.Context, q db.Querier) error {
		r := repo.NewKB(q)
		art, err := r.GetArticle(ctx, a.TenantID, ref)
		if err != nil {
			return mapNotFound(err)
		}
		if !articleVisible(ctx, art) {
			return ErrNotFound
		}
		if art.State == "published" {
			if err := r.RecordView(ctx, a.TenantID, art.ID, a.UserID); err != nil {
				return err
			}
			// re-read so the returned counters are the persisted ones (a
			// concurrent view would otherwise make art.Views a lie)
			art, err = r.GetArticle(ctx, a.TenantID, art.ID)
			if err != nil {
				return err
			}
		}
		out = art
		return nil
	})
	return out, err
}

func (s *Service) Versions(ctx context.Context, ref string) ([]map[string]any, error) {
	if err := authz.Require(ctx, authz.KBRead); err != nil {
		return nil, err
	}
	a, err := actorFrom(ctx)
	if err != nil {
		return nil, err
	}
	var out []map[string]any
	err = db.RunInTenantTx(ctx, s.pool, a.TenantID, func(ctx context.Context, q db.Querier) error {
		r := repo.NewKB(q)
		art, err := r.GetArticle(ctx, a.TenantID, ref)
		if err != nil {
			return mapNotFound(err)
		}
		// Same rule as Get: a draft or a private-space article has no public
		// history. Title, editor, and change note would otherwise leak.
		if !articleVisible(ctx, art) {
			return ErrNotFound
		}
		out, err = r.ArticleVersions(ctx, a.TenantID, art.ID)
		return err
	})
	if out == nil {
		out = []map[string]any{}
	}
	return out, err
}

// Vote records helpful/not-helpful on a published article.
func (s *Service) Vote(ctx context.Context, ref string, helpful bool) error {
	if err := authz.Require(ctx, authz.KBRead); err != nil {
		return err
	}
	a, err := actorFrom(ctx)
	if err != nil {
		return err
	}
	return db.RunInTenantTx(ctx, s.pool, a.TenantID, func(ctx context.Context, q db.Querier) error {
		r := repo.NewKB(q)
		art, err := r.GetArticle(ctx, a.TenantID, ref)
		if err != nil {
			return mapNotFound(err)
		}
		// Same read rule as Get: votes must not let a reader probe a
		// private-space article's existence.
		if art.State != "published" || !articleVisible(ctx, art) {
			return ErrNotFound
		}
		if err := r.Vote(ctx, a.TenantID, art.ID, a.UserID, helpful); err != nil {
			return err
		}
		_, err = r.GetArticle(ctx, a.TenantID, art.ID)
		return err
	})
}

type SearchFilter struct {
	Space    string
	Q        string
	CI       string
	Semantic bool
	Limit    int
	Offst    int
}

// Search lists articles visible to the caller. Staff see every state; when a
// semantic layer is wired and Q is set with Semantic=true, vector hits lead and
// FTS fills the rest (the ai service handles the union).
func (s *Service) Search(ctx context.Context, f SearchFilter) ([]repo.KBArticle, int, error) {
	if err := authz.Require(ctx, authz.KBRead); err != nil {
		return nil, 0, err
	}
	a, err := actorFrom(ctx)
	if err != nil {
		return nil, 0, err
	}
	states := []string{"published"}
	if authz.Can(ctx, authz.KBWrite) {
		states = []string{"draft", "in_review", "approved", "published", "archived"}
	}
	limit := clamp(f.Limit, 1, 50, 20)
	if f.Semantic && s.ai != nil && strings.TrimSpace(f.Q) != "" {
		hits, err := s.ai.SemanticArticles(ctx, f.Q, limit)
		if errors.Is(err, features.ErrFeatureDisabled) {
			return nil, 0, err
		}
		if err == nil && len(hits) > 0 {
			if out := s.hydrate(ctx, a.TenantID, hits); len(out) > 0 {
				return out, len(out), nil
			}
		}
	}
	return s.repo(ctx).SearchArticles(ctx, a.TenantID, repo.KBFilter{
		Space: f.Space, Q: f.Q, CI: f.CI, Limit: limit, Offset: max(f.Offst, 0),
		IncludePrivate: authz.Can(ctx, authz.KBWrite),
	}, states)
}

// SuggestForText answers "solve this with an article" for arbitrary text
// (a ticket title+body): keyword always, semantic if wired. A disabled
// ai_suggestions flag is returned as-is; any other semantic failure still
// degrades to keyword search.
func (s *Service) SuggestForText(ctx context.Context, text string, k int) ([]repo.KBArticle, error) {
	if k <= 0 || k > 10 {
		k = 3
	}
	if s.ai != nil {
		hits, err := s.ai.SemanticArticles(ctx, text, k)
		if errors.Is(err, features.ErrFeatureDisabled) {
			return nil, err
		}
		if err == nil && len(hits) > 0 {
			if out := s.hydrate(ctx, mustTenant(ctx), hits); len(out) > 0 {
				return out, nil
			}
		}
	}
	arts, _, err := s.repo(ctx).SearchArticles(ctx, mustTenant(ctx), repo.KBFilter{
		Q: text, Limit: k, IncludePrivate: authz.Can(ctx, authz.KBWrite),
	}, []string{"published"})
	return arts, err
}

// hydrate loads semantic hits and drops any article the caller may not read
// (drafts and private spaces). A hit that fails to load is skipped so one
// stale id cannot fail the whole suggestion.
func (s *Service) hydrate(ctx context.Context, tenantID string, hits []ai.Hit) []repo.KBArticle {
	var out []repo.KBArticle
	r := s.repo(ctx)
	for _, h := range hits {
		art, err := r.GetArticle(ctx, tenantID, h.ID)
		if err != nil || !articleVisible(ctx, art) {
			continue
		}
		out = append(out, art)
	}
	return out
}

// DeadLinks is the maintenance report staff act on.
func (s *Service) DeadLinks(ctx context.Context) ([]map[string]any, error) {
	if err := authz.Require(ctx, authz.KBWrite); err != nil {
		return nil, err
	}
	a, err := actorFrom(ctx)
	if err != nil {
		return nil, err
	}
	out, err := s.repo(ctx).DeadLinks(ctx, a.TenantID)
	if out == nil {
		out = []map[string]any{}
	}
	return out, err
}

// --- helpers ------------------------------------------------------------------------

func mustTenant(ctx context.Context) string {
	a, _ := tenant.FromContext(ctx)
	return a.TenantID
}

// resolveCIs accepts CI names or ids and returns ids, refusing unknown ones.
func resolveCIs(ctx context.Context, q db.Querier, tenantID string, refs []string) ([]string, error) {
	if len(refs) == 0 {
		return []string{}, nil
	}
	var out []string
	for _, ref := range refs {
		var id string
		err := q.QueryRow(ctx, `
			SELECT id::text FROM configuration_items
			WHERE tenant_id = $1 AND (name = $2 OR id::text = $2)`, tenantID, ref).Scan(&id)
		if err != nil {
			return nil, fmt.Errorf("kb: unknown CI %q: %w", ref, ErrInvalid)
		}
		out = append(out, id)
	}
	return out, nil
}

// validReviewDue accepts "" (no review date) or a yyyy-mm-dd calendar date.
func validReviewDue(v string) error {
	if v == "" {
		return nil
	}
	if _, err := time.Parse("2006-01-02", v); err != nil {
		return fmt.Errorf("kb: review_due must be YYYY-MM-DD: %w", ErrInvalid)
	}
	return nil
}

func mapNotFound(err error) error {
	if db.IsNotFound(err) || errors.Is(err, ErrNotFound) {
		return ErrNotFound
	}
	return err
}

func clamp(v, lo, hi, def int) int {
	if v <= 0 {
		return def
	}
	return min(max(v, lo), hi)
}
