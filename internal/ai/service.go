package ai

import (
	"context"
	"crypto/md5"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"regexp"
	"strings"
	"sync"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/shaneburrell/quikticket/internal/authz"
	"github.com/shaneburrell/quikticket/internal/clock"
	"github.com/shaneburrell/quikticket/internal/config"
	"github.com/shaneburrell/quikticket/internal/db"
	"github.com/shaneburrell/quikticket/internal/features"
	"github.com/shaneburrell/quikticket/internal/repo"
	"github.com/shaneburrell/quikticket/internal/tenant"
)

// Service is the AI layer: semantic search, triage, dedupe and summaries,
// with every engine able to run keyword-only when no provider is configured.
type Service struct {
	cfg    *config.Config
	pool   *pgxpool.Pool
	logger *slog.Logger
	prov   Provider
	// tickets is the visibility oracle (nil-safe): triage/similar/summary must not
	// leak a ticket the caller could not open in the tickets UI.
	tickets TicketReader
	// gate is the per-tenant feature-flag seam (nil-safe). nil means every
	// AI feature is on; the CLI wires a features.Service here so a tenant that
	// flips ai_suggestions off gets a clean refusal at every AI entry point.
	gate   FeatureGate
	clk    clock.Clock
	budget *aiBudget
}

// aiBudget counts provider calls per tenant inside a rolling hour.
type aiBudget struct {
	mu   sync.Mutex
	hits map[string][]time.Time
}

// FeatureGate is the narrow read the AI service needs from the feature
// system, so it never depends on the whole features package (mirrors the
// TicketReader and kb Semantic seams).
type FeatureGate interface {
	Enabled(ctx context.Context, key string) bool
}

// SetGate installs the feature gate (the CLI does this at startup).
func (s *Service) SetGate(g FeatureGate) { s.gate = g }

// aiAllowed refuses every AI entry point when the tenant has flipped
// ai_suggestions off. Nil gate means the feature system is not wired, which
// is the same as "on" — a test or single-binary run is never feature-starved.
func (s *Service) aiAllowed(ctx context.Context) error {
	if s.gate != nil && !s.gate.Enabled(ctx, features.AISuggestions) {
		return features.ErrFeatureDisabled
	}
	return nil
}

// tenantAllowed is aiAllowed for background passes that run without an actor
// (the embed worker and the ingest CLI): no tenant text reaches the provider
// once that tenant has turned ai_suggestions off.
func (s *Service) tenantAllowed(ctx context.Context, tenantID string) bool {
	if s.gate == nil {
		return true
	}
	sys := tenant.System("ai-embed")
	sys.TenantID = tenantID
	return s.gate.Enabled(tenant.WithActor(ctx, sys), features.AISuggestions)
}

// TicketReader is the slice of the tickets service the AI layer needs to
// honor ticket visibility (requesters only see their own).
type TicketReader interface {
	Get(ctx context.Context, ref string) (repo.Ticket, error)
}

// SetTickets wires the visibility oracle (the CLI does this at startup).
func (s *Service) SetTickets(t TicketReader) { s.tickets = t }

// visible refuses refs the caller may not read through the tickets service.
func (s *Service) visible(ctx context.Context, ref string) error {
	if s.tickets == nil {
		return nil
	}
	_, err := s.tickets.Get(ctx, ref)
	return err
}

// similarityViewer is the user id similar-ticket queries must scope to, or ""
// for staff (tickets:read_all). The repo treats a non-empty id as "not staff":
// hits stay on tickets that person could open, and the keyword path matches
// title and search_vector only so comment_vector's internal notes stay out.
func similarityViewer(ctx context.Context, userID string) string {
	if authz.Can(ctx, authz.TicketsReadAll) {
		return ""
	}
	return userID
}

func New(cfg *config.Config, pool *pgxpool.Pool, logger *slog.Logger) *Service {
	return &Service{
		cfg: cfg, pool: pool, logger: logger, prov: NewProvider(cfg),
		clk:    clock.Real{},
		budget: &aiBudget{hits: map[string][]time.Time{}},
	}
}

func (s *Service) aiNow() time.Time {
	if s.clk == nil {
		return time.Now().UTC()
	}
	return s.clk.Now()
}

func (s *Service) requestsPerHour() int {
	if s.cfg != nil && s.cfg.LLM.RequestsPerHour > 0 {
		return s.cfg.LLM.RequestsPerHour
	}
	return 240
}

func (s *Service) embedCap(requested int) int {
	capN := 40
	if s.cfg != nil && s.cfg.LLM.EmbedPerTick > 0 {
		capN = s.cfg.LLM.EmbedPerTick
	}
	if requested <= 0 || requested > capN {
		return capN
	}
	return requested
}

func (s *Service) budgetCount(tenantID string) int {
	if s.budget == nil {
		return 0
	}
	now := s.aiNow()
	window := now.Add(-time.Hour)
	s.budget.mu.Lock()
	defer s.budget.mu.Unlock()
	prev := append([]time.Time(nil), s.budget.hits[tenantID]...)
	kept := make([]time.Time, 0, len(prev))
	for _, t := range prev {
		if t.After(window) {
			kept = append(kept, t)
		}
	}
	s.budget.hits[tenantID] = kept
	return len(kept)
}

// takeAI records one provider call. False means the tenant is over its hourly budget.
func (s *Service) takeAI(tenantID string) bool {
	if s.budget == nil {
		s.budget = &aiBudget{hits: map[string][]time.Time{}}
	}
	now := s.aiNow()
	window := now.Add(-time.Hour)
	limit := s.requestsPerHour()
	s.budget.mu.Lock()
	defer s.budget.mu.Unlock()
	prev := s.budget.hits[tenantID]
	kept := make([]time.Time, 0, len(prev)+1)
	for _, t := range prev {
		if t.After(window) {
			kept = append(kept, t)
		}
	}
	if len(kept) >= limit {
		s.budget.hits[tenantID] = kept
		return false
	}
	s.budget.hits[tenantID] = append(kept, now)
	return true
}

var errAIBudget = errors.New("ai: tenant request budget exhausted")

// Available reports whether an LLM provider is configured. False is normal:
// the keyword engines cover every feature, just less prettily.
func (s *Service) Available() bool { return s.prov != nil }

// EmbedModel is exposed for status output.
func (s *Service) EmbedModel() string {
	if s.prov == nil {
		return "none (keyword engines)"
	}
	return s.prov.EmbedModel()
}

var errNoLLM = errors.New("ai: no LLM provider configured")

// ErrNotFound is an unknown (or other-tenant) ticket reference.
var ErrNotFound = errors.New("ai: not found")

// ticketErr turns a TicketLite miss into ErrNotFound (pgx.ErrNoRows stays in
// the chain) so an unknown ref is a 404, not a 500.
func ticketErr(ref string, err error) error {
	if db.IsNotFound(err) {
		return fmt.Errorf("ai: ticket %s: %w: %w", ref, ErrNotFound, err)
	}
	return fmt.Errorf("ai: ticket %s: %w", ref, err)
}

func actorFrom(ctx context.Context) (tenant.Actor, error) {
	a, ok := tenant.FromContext(ctx)
	if !ok || a.TenantID == "" {
		return a, errors.New("ai: actor required")
	}
	return a, nil
}

func tsquery(title string) string { return repo.TitleTokens(title) }

func hashText(s string) string {
	h := md5.Sum([]byte(s))
	return hex.EncodeToString(h[:])
}

// --- embedding maintenance ----------------------------------------------------------

// EmbedOnce is the worker job: push newly created/changed tickets and
// published KB articles through the provider, and prune stale vectors.
// Without a provider it is a no-op (nothing to keep warm).
func (s *Service) EmbedOnce(ctx context.Context) error {
	if s.prov == nil {
		return nil
	}
	ids, err := repo.NewAI(s.pool).TenantIDs(ctx)
	if err != nil {
		return fmt.Errorf("ai: list tenants: %w", err)
	}
	for _, tid := range ids {
		if !s.tenantAllowed(ctx, tid) {
			continue
		}
		if _, _, err := s.embedTenant(ctx, tid, 40); err != nil {
			s.logger.Warn("ai: embed pass failed", "tenant", tid, "err", err)
		}
	}
	return nil
}

// Ingest backfills embeddings (CLI: `quikticket ai ingest`), one big pass.
func (s *Service) Ingest(ctx context.Context) (map[string]int, error) {
	if s.prov == nil {
		return nil, errNoLLM
	}
	ids, err := repo.NewAI(s.pool).TenantIDs(ctx)
	if err != nil {
		return nil, err
	}
	var tickets, articles, failed, skipped int
	for _, tid := range ids {
		if !s.tenantAllowed(ctx, tid) {
			skipped++
			continue
		}
		t, a, err := s.embedTenant(ctx, tid, 500)
		if err != nil {
			// One bad tenant (provider hiccup, or a tenant row removed mid-pass)
			// must not abort the whole backfill — the operator wants totals plus
			// a failure count, not a dead ingest. Same policy as EmbedOnce.
			s.logger.Warn("ai: ingest pass failed for tenant", "tenant", tid, "err", err)
			failed++
			continue
		}
		tickets += t
		articles += a
	}
	return map[string]int{"tenants": len(ids), "tickets": tickets, "articles": articles, "failed": failed, "skipped": skipped}, nil
}

// embedTenant embeds bounded batches for one tenant. Provider calls happen
// before the transaction opens (no network inside a tx); the tx only writes
// vectors. Hashes are computed identically here and in the queue SQL, so a
// re-run is a cheap no-op.
func (s *Service) embedTenant(ctx context.Context, tenantID string, limit int) (int, int, error) {
	limit = s.embedCap(limit)
	if s.budgetCount(tenantID) >= s.requestsPerHour() {
		s.logger.Warn("ai: tenant over hourly request budget", "tenant", tenantID)
		return 0, 0, nil
	}
	model := s.prov.EmbedModel()
	tix, err := repo.NewAI(s.pool).TicketEmbedQueue(ctx, tenantID, model, limit)
	if err != nil {
		return 0, 0, err
	}
	arts, err := repo.NewKB(s.pool).ArticleEmbedBatch(ctx, tenantID, model, limit)
	if err != nil {
		return 0, 0, err
	}
	if len(tix) == 0 && len(arts) == 0 {
		return 0, 0, nil
	}

	texts := make([]string, len(tix))
	for i, t := range tix {
		texts[i] = t.Body
	}
	atexts := make([]string, len(arts))
	for i, a := range arts {
		atexts[i] = a.Title + "\n" + a.Body
	}
	tvecs, terrs := s.embedEach(ctx, tenantID, texts)
	avecs, aerrs := s.embedEach(ctx, tenantID, atexts)

	var nt, na int
	err = db.RunInTenantTx(ctx, s.pool, tenantID, func(ctx context.Context, q db.Querier) error {
		ar := repo.NewAI(q)
		for i, t := range tix {
			if terrs[i] != nil {
				if errors.Is(terrs[i], errAIBudget) {
					continue
				}
				if err := ar.RecordEmbedFailure(ctx, tenantID, "ticket", t.ID, model, terrs[i].Error()); err != nil {
					return err
				}
				s.logger.Warn("ai: ticket embed skipped", "tenant", tenantID, "ticket", t.ID, "err", terrs[i])
				continue
			}
			if err := ar.UpsertEmbedding(ctx, tenantID, "ticket", t.ID, model, tvecs[i], hashText(t.Body)); err != nil {
				return err
			}
			if err := ar.ClearEmbedFailure(ctx, tenantID, "ticket", t.ID, model); err != nil {
				return err
			}
			nt++
		}
		for i, a := range arts {
			if aerrs[i] != nil {
				if errors.Is(aerrs[i], errAIBudget) {
					continue
				}
				if err := ar.RecordEmbedFailure(ctx, tenantID, "kb_article", a.ID, model, aerrs[i].Error()); err != nil {
					return err
				}
				s.logger.Warn("ai: article embed skipped", "tenant", tenantID, "article", a.ID, "err", aerrs[i])
				continue
			}
			if err := ar.UpsertEmbedding(ctx, tenantID, "kb_article", a.ID, model, avecs[i], hashText(atexts[i])); err != nil {
				return err
			}
			if err := ar.ClearEmbedFailure(ctx, tenantID, "kb_article", a.ID, model); err != nil {
				return err
			}
			na++
		}
		if _, err := ar.PruneEmbeddings(ctx, tenantID); err != nil {
			s.logger.Warn("ai: prune failed", "tenant", tenantID, "err", err)
		}
		return nil
	})
	return nt, na, err
}

// embedEach returns one vector or error per input. A batch failure falls
// back to single calls so one bad ticket does not block the rest of the tenant.
func (s *Service) embedEach(ctx context.Context, tenantID string, texts []string) ([][]float32, []error) {
	out := make([][]float32, len(texts))
	errs := make([]error, len(texts))
	if len(texts) == 0 {
		return out, errs
	}
	vecs, err := s.embedChunks(ctx, tenantID, texts)
	if err == nil && len(vecs) == len(texts) {
		for i, v := range vecs {
			if len(v) != repo.EmbedDims {
				errs[i] = fmt.Errorf("ai: embedding dims %d, want %d", len(v), repo.EmbedDims)
				continue
			}
			out[i] = v
		}
		return out, errs
	}
	if err != nil && !errors.Is(err, errAIBudget) {
		s.logger.Warn("ai: embed batch failed; retrying per item", "tenant", tenantID, "err", err)
	}
	for i, text := range texts {
		if !s.takeAI(tenantID) {
			errs[i] = errAIBudget
			continue
		}
		v, e := s.prov.Embed(ctx, []string{text})
		if e != nil {
			errs[i] = e
			continue
		}
		if len(v) != 1 || len(v[0]) != repo.EmbedDims {
			n := 0
			if len(v) == 1 {
				n = len(v[0])
			}
			errs[i] = fmt.Errorf("ai: embedding dims %d, want %d", n, repo.EmbedDims)
			continue
		}
		out[i] = v[0]
	}
	return out, errs
}

// embedChunks keeps a single HTTP call per ≤ 32 inputs (providers differ on
// batch limits; small batches are the safe common denominator).
func (s *Service) embedChunks(ctx context.Context, tenantID string, texts []string) ([][]float32, error) {
	var out [][]float32
	for start := 0; start < len(texts); start += 32 {
		if !s.takeAI(tenantID) {
			return nil, errAIBudget
		}
		end := min(start+32, len(texts))
		vecs, err := s.prov.Embed(ctx, texts[start:end])
		if err != nil {
			return nil, err
		}
		out = append(out, vecs...)
	}
	return out, nil
}

// --- search ----------------------------------------------------------------------

// Hit is one search result: entity id, display title and a 0..1 score.
type Hit struct {
	ID    string  `json:"id"`
	Title string  `json:"title"`
	Extra string  `json:"extra,omitempty"`
	Score float64 `json:"score"`
}

// SemanticArticles answers a natural-language query against published KB
// articles: vector search when possible, FTS always unioned in so keyword
// hits are never lost. This is the acceptance path that must work with no LLM.
func (s *Service) SemanticArticles(ctx context.Context, query string, k int) ([]Hit, error) {
	a, err := actorFrom(ctx)
	if err != nil {
		return nil, err
	}
	if err := authz.Require(ctx, authz.KBRead); err != nil {
		return nil, err
	}
	if err := s.aiAllowed(ctx); err != nil {
		return nil, err
	}
	if k <= 0 || k > 20 {
		k = 5
	}
	includePrivate := authz.Can(ctx, authz.KBWrite)
	out := make([]Hit, 0, k*2)
	seen := map[string]bool{}
	ar := repo.NewAI(s.pool)
	if s.prov != nil && s.takeAI(a.TenantID) {
		vecs, err := s.prov.Embed(ctx, []string{query})
		if err != nil {
			s.logger.Warn("ai: query embed failed, keyword only", "err", err)
		} else if hits, err := ar.VectorArticles(ctx, a.TenantID, s.prov.EmbedModel(), vecs[0], k, includePrivate); err == nil {
			for _, h := range hits {
				seen[h.ID] = true
				out = append(out, Hit{ID: h.ID, Title: h.Title, Extra: h.Extra, Score: h.Score})
			}
		}
	}
	kw, err := ar.SearchArticlesKeyword(ctx, a.TenantID, query, k, includePrivate)
	if err != nil {
		return nil, err
	}
	for _, h := range kw {
		if !seen[h.ID] {
			out = append(out, Hit{ID: h.ID, Title: h.Title, Extra: h.Extra, Score: h.Score * 0.9})
		}
	}
	if len(out) > k {
		out = out[:k]
	}
	if out == nil {
		out = []Hit{}
	}
	return out, nil
}

// SimilarTickets answers "has anyone reported this?" — vector or trigram,
// same ticket excluded.
func (s *Service) SimilarTickets(ctx context.Context, ref string, k int) ([]Hit, error) {
	a, err := actorFrom(ctx)
	if err != nil {
		return nil, err
	}
	if err := authz.Require(ctx, authz.TicketsRead); err != nil {
		return nil, err
	}
	if err := s.aiAllowed(ctx); err != nil {
		return nil, err
	}
	if k <= 0 || k > 20 {
		k = 5
	}
	ar := repo.NewAI(s.pool)
	tk, err := ar.TicketLite(ctx, a.TenantID, ref)
	if err != nil {
		return nil, ticketErr(ref, err)
	}
	if err := s.visible(ctx, tk.ID); err != nil {
		return nil, err
	}
	viewer := similarityViewer(ctx, a.UserID)
	if s.prov != nil && s.takeAI(a.TenantID) {
		vecs, err := s.prov.Embed(ctx, []string{tk.Title + "\n" + tk.Description})
		if err == nil {
			if hits, verr := ar.VectorTickets(ctx, a.TenantID, s.prov.EmbedModel(), vecs[0], tk.ID, viewer, k); verr == nil && len(hits) > 0 {
				return toHits(hits), nil
			}
		}
	}
	hits, err := ar.SimilarTicketsKeyword(ctx, a.TenantID, tk.Title, tsquery(tk.Title), tk.ID, viewer, k)
	if err != nil {
		return nil, err
	}
	return toHits(hits), nil
}

func toHits(in []repo.VecHit) []Hit {
	out := make([]Hit, 0, len(in))
	for _, h := range in {
		out = append(out, Hit{ID: h.ID, Title: h.Title, Extra: h.Extra, Score: h.Score})
	}
	return out
}

// --- triage ----------------------------------------------------------------------

// TriageSuggestion is what an intake agent sees: a proposed type/category/CI/
// priority, plus duplicate candidates. Duplicate scores >= 0.85 are flagged.
type TriageSuggestion struct {
	Engine     string  `json:"engine"`
	Type       string  `json:"type,omitempty"`
	Category   string  `json:"category,omitempty"`
	CI         string  `json:"ci,omitempty"`
	Priority   string  `json:"priority,omitempty"`
	Reason     string  `json:"reason,omitempty"`
	Duplicate  *Hit    `json:"duplicate,omitempty"`
	Duplicates []Hit   `json:"duplicates"`
	Confidence float64 `json:"confidence"`
}

// Triage inspects a ticket and proposes how it should be classified. With an
// LLM it asks the model (JSON in, JSON out); without one, a transparent
// keyword classifier runs over the tenant's own vocabulary.
func (s *Service) Triage(ctx context.Context, ref string) (TriageSuggestion, error) {
	a, err := actorFrom(ctx)
	if err != nil {
		return TriageSuggestion{}, err
	}
	if err := authz.Require(ctx, authz.TicketsRead); err != nil {
		return TriageSuggestion{}, err
	}
	if err := s.aiAllowed(ctx); err != nil {
		return TriageSuggestion{}, err
	}
	ar := repo.NewAI(s.pool)
	tk, err := ar.TicketLite(ctx, a.TenantID, ref)
	if err != nil {
		return TriageSuggestion{}, ticketErr(ref, err)
	}
	if err := s.visible(ctx, tk.ID); err != nil {
		return TriageSuggestion{}, err
	}
	text := tk.Title + "\n" + tk.Description
	dupes, derr := ar.SimilarTicketsKeyword(ctx, a.TenantID, tk.Title, tsquery(tk.Title), tk.ID, similarityViewer(ctx, a.UserID), 5)
	if derr != nil {
		s.logger.Warn("ai: dedupe pass failed", "err", derr)
	}
	dupHits := dedupeHits(toHits(dupes))

	// CI names are CMDB data: callers without cmdb:read neither send them to
	// the model nor get one back as a suggestion.
	showCIs := authz.Can(ctx, authz.CMDBRead)
	var out TriageSuggestion
	if s.prov != nil && !s.takeAI(a.TenantID) {
		s.logger.Warn("ai: triage over hourly request budget; keyword fallback", "tenant", a.TenantID)
	} else if s.prov != nil {
		if sug, lerr := s.triageLLM(ctx, ar, a.TenantID, tk, dupes, showCIs); lerr == nil {
			out = sug
		} else {
			s.logger.Warn("ai: llm triage failed, keyword fallback", "err", lerr)
		}
	}
	if out.Engine == "" {
		out = s.triageKeyword(ctx, text, ar, a.TenantID, dupHits, showCIs)
	}
	if !showCIs {
		out.CI = ""
	}
	out.Duplicates = dupHits
	if len(dupHits) > 0 && dupHits[0].Score >= 0.85 {
		d := dupHits[0]
		out.Duplicate = &d
		if out.Reason == "" {
			out.Reason = "near-duplicate of an open ticket — consider linking instead of filing"
			out.Confidence = max(out.Confidence, dupHits[0].Score)
		}
	}
	if out.Duplicates == nil {
		out.Duplicates = []Hit{}
	}
	b, _ := json.Marshal(out)
	err = db.RunInTenantTx(ctx, s.pool, a.TenantID, func(ctx context.Context, q db.Querier) error {
		return repo.NewAI(q).LogTriage(ctx, a.TenantID, tk.ID, a.UserID, out.Engine, b)
	})
	if err != nil {
		s.logger.Warn("ai: triage log failed", "err", err)
	}
	return out, nil
}

func (s *Service) triageLLM(ctx context.Context, ar *repo.AIRoutes, tenantID string, tk repo.TicketLite, dupes []repo.VecHit, showCIs bool) (TriageSuggestion, error) {
	vocab, err := ar.Vocabulary(ctx, tenantID)
	if err != nil {
		return TriageSuggestion{}, err
	}
	if !showCIs {
		vocab.CINames = nil
	}
	dupLines := ""
	for _, d := range dupes {
		dupLines += fmt.Sprintf("- %s (score %.2f)\n", d.Title, d.Score)
	}
	prompt := fmt.Sprintf(`Ticket #%s (%s)
Title: %s
Description: %s

Known ticket types: %s
Known configuration items: %s
Known KB categories: %s
Similar open tickets:
%s

Reply with ONLY a JSON object: {"type": one of the ticket types, "category": short label or "",
"ci": best matching CI name or "", "priority": one of critical|high|medium|low,
"reason": one short sentence, "confidence": 0..1}. No prose.`,
		tk.Number, tk.Type, tk.Title, truncate(tk.Description, 1500),
		strings.Join(vocab.TicketTypes, ", "), orNone(strings.Join(vocab.CINames, ", ")),
		strings.Join(vocab.KBCategories, ", "), orNone(dupLines))

	raw, err := s.prov.Chat(ctx, "You are an ITSM triage engine. Reply with JSON only.", prompt)
	if err != nil {
		return TriageSuggestion{}, err
	}
	m := jsonBlock.FindString(raw)
	if m == "" {
		return TriageSuggestion{}, fmt.Errorf("ai: no json in llm reply")
	}
	var m2 map[string]any
	if err := json.Unmarshal([]byte(m), &m2); err != nil {
		return TriageSuggestion{}, err
	}
	sug := TriageSuggestion{Engine: "llm", Confidence: 0.7}
	str := func(k string) string {
		if v, ok := m2[k].(string); ok {
			return strings.TrimSpace(v)
		}
		return ""
	}
	sug.Type, sug.Category, sug.CI = str("type"), str("category"), str("ci")
	sug.Priority = strings.ToLower(str("priority"))
	sug.Reason = str("reason")
	if v, ok := m2["confidence"].(float64); ok && v > 0 {
		sug.Confidence = v
	}
	// reject hallucinated types or priorities
	if sug.Type != "" && !containsFold(vocab.TicketTypes, sug.Type) {
		sug.Type = ""
	}
	switch sug.Priority {
	case "critical", "high", "medium", "low":
	default:
		sug.Priority = ""
	}
	return sug, nil
}

var jsonBlock = regexp.MustCompile(`\{[\s\S]*\}`)

func orNone(s string) string {
	if strings.TrimSpace(s) == "" {
		return "none"
	}
	return s
}

func containsFold(list []string, want string) bool {
	for _, s := range list {
		if strings.EqualFold(s, want) {
			return true
		}
	}
	return false
}

// Keyword classifier wordlists over the tenant's real vocabulary.
var incidentWords = []string{"down", "outage", "broken", "error", "fail", "cannot", "can't", "not working", "offline", "unreachable", "slow", "crash", "timeout", "refus", "unable"}
var requestWords = []string{"request", "need", "want", "new ", "access", "install", "onboard", "reset", "add ", "upgrade", "renew", "order", "license"}
var problemWords = []string{"recurring", "root cause", "repeated", "keeps happening", "multiple incidents", "post-mortem", "postmortem", "trend"}
var urgentWords = []string{"urgent", "asap", "critical", "production", "outage", "all users", "everyone", "emergency", "whole site", "customer impacting"}
var lowWords = []string{"whenever", "no rush", "non-urgent", "low priority", "someday", "cosmetic"}

func hitCount(text string, words []string) int {
	n := 0
	lower := strings.ToLower(text)
	for _, w := range words {
		if strings.Contains(lower, w) {
			n++
		}
	}
	return n
}

func (s *Service) triageKeyword(ctx context.Context, text string, ar *repo.AIRoutes, tenantID string, dupHits []Hit, showCIs bool) TriageSuggestion {
	sug := TriageSuggestion{Engine: "keywords", Confidence: 0.35}
	i, r, p := hitCount(text, incidentWords), hitCount(text, requestWords), hitCount(text, problemWords)
	best, score := "", 0
	switch {
	case i >= r && i > p && i > 0:
		best, score = "incident", i
	case r > i && r > p:
		best, score = "service_request", r
	case p > 0:
		best, score = "problem", p
	}
	if best != "" {
		// only trust the label when the tenant actually has that type
		if vocab, err := ar.Vocabulary(ctx, tenantID); err == nil && containsFold(vocab.TicketTypes, best) {
			sug.Type = best
			if score >= 2 {
				sug.Confidence = 0.55
			}
		}
	}
	// CI: a multi-token CI name whose distinctive tokens all appear in the text
	if vocab, err := ar.Vocabulary(ctx, tenantID); err == nil && showCIs {
		lower := strings.ToLower(text)
		for _, ci := range vocab.CINames {
			toks := strings.FieldsFunc(strings.ToLower(ci), func(r rune) bool { return r == '-' || r == '_' || r == '.' })
			if len(toks) < 2 {
				continue
			}
			all := true
			for _, t := range toks {
				if len(t) >= 4 && !strings.Contains(lower, t) {
					all = false
					break
				}
			}
			if all {
				sug.CI = ci
				break
			}
		}
	}
	switch {
	case hitCount(text, urgentWords) >= 2:
		sug.Priority = "critical"
	case hitCount(text, urgentWords) == 1:
		sug.Priority = "high"
	case hitCount(text, lowWords) > 0:
		sug.Priority = "low"
	}
	return sug
}

func dedupeHits(in []Hit) []Hit {
	seen := map[string]bool{}
	var out []Hit
	for _, h := range in {
		if !seen[h.ID] {
			seen[h.ID] = true
			out = append(out, h)
		}
	}
	return out
}

// --- summary ----------------------------------------------------------------------

// Summarize compresses the ticket thread. LLM when available, extractive
// digest otherwise (still useful — an agent gets the state of play in 5s).
func (s *Service) Summarize(ctx context.Context, ref string) (map[string]any, error) {
	a, err := actorFrom(ctx)
	if err != nil {
		return nil, err
	}
	if err := authz.Require(ctx, authz.TicketsRead); err != nil {
		return nil, err
	}
	if err := s.aiAllowed(ctx); err != nil {
		return nil, err
	}
	ar := repo.NewAI(s.pool)
	tk, err := ar.TicketLite(ctx, a.TenantID, ref)
	if err != nil {
		return nil, ticketErr(ref, err)
	}
	if err := s.visible(ctx, tk.ID); err != nil {
		return nil, err
	}
	_, _, comments, err := ar.TicketFullText(ctx, a.TenantID, tk.ID, authz.Can(ctx, authz.TicketsAssign))
	if err != nil {
		return nil, err
	}
	out := map[string]any{"ticket": tk.Number, "engine": "extract"}
	if s.prov != nil && s.takeAI(a.TenantID) {
		var sb strings.Builder
		fmt.Fprintf(&sb, "Ticket %s (%s, %s, priority %s)\n", tk.Number, tk.Type, tk.Status, tk.Priority)
		fmt.Fprintf(&sb, "Title: %s\nDescription: %s\n", tk.Title, truncate(tk.Description, 1500))
		for i := len(comments) - 1; i >= 0; i-- {
			fmt.Fprintf(&sb, "%s\n", comments[i])
		}
		if sum, err := s.prov.Chat(ctx,
			"Summarize this ITSM ticket for a handover in at most 5 bullet points: status, blockers, next action.",
			sb.String()); err == nil {
			out["engine"] = "llm"
			out["summary"] = sum
			return out, nil
		}
	}
	lines := []string{
		fmt.Sprintf("%s — %s, priority %s, status %s", tk.Number, tk.Title, tk.Priority, tk.Status),
	}
	if len(comments) > 0 {
		lines = append(lines, "Latest activity:")
		for i := 0; i < len(comments) && i < 4; i++ {
			lines = append(lines, "- "+comments[i])
		}
	} else {
		lines = append(lines, "No comments yet.")
	}
	out["summary"] = strings.Join(lines, "\n")
	return out, nil
}
