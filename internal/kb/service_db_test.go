package kb

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"os"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/shaneburrell/quikticket/internal/ai"
	"github.com/shaneburrell/quikticket/internal/authz"
	"github.com/shaneburrell/quikticket/internal/config"
	"github.com/shaneburrell/quikticket/internal/db"
	"github.com/shaneburrell/quikticket/internal/features"
	"github.com/shaneburrell/quikticket/internal/tenant"
)

type env struct {
	t        *testing.T
	pool     *pgxpool.Pool
	cfg      *config.Config
	kb       *Service
	tenantID string
	users    map[string]string
}

func newEnv(t *testing.T) *env {
	t.Helper()
	dsn := os.Getenv("QUIK_DATABASE_URL")
	if dsn == "" {
		t.Skip("QUIK_DATABASE_URL not set; run `docker compose up -d db` for database tests")
	}
	t.Setenv("QUIK_DATABASE_URL", dsn)

	cfg, err := config.Load()
	if err != nil {
		t.Fatal(err)
	}
	cfg.LogLevel = "error"
	cfg.Storage.Driver = "local"
	cfg.Storage.Dir = t.TempDir()
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))

	ctx := context.Background()
	if err := db.Migrate(ctx, cfg, "up"); err != nil {
		t.Fatalf("migrate: %v", err)
	}
	pool, err := db.Open(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	if err := db.Wait(ctx, pool); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)

	suffix := uuid.NewString()[:10]
	var tenantID string
	if err := pool.QueryRow(ctx,
		`INSERT INTO tenants (slug, name, ticket_prefix) VALUES ($1, $2, 'REQ') RETURNING id`,
		"kb"+suffix, "KB "+suffix).Scan(&tenantID); err != nil {
		t.Fatalf("create tenant: %v", err)
	}
	t.Cleanup(func() {
		_, _ = pool.Exec(context.Background(), `DELETE FROM tenants WHERE id = $1`, tenantID)
	})

	e := &env{t: t, pool: pool, cfg: cfg, tenantID: tenantID, users: map[string]string{}}
	for _, role := range []string{"admin", "manager", "agent", "requester"} {
		var id string
		email := role + "-" + suffix + "@example.test"
		if err := pool.QueryRow(ctx, `
			INSERT INTO users (email, display_name, password_hash) VALUES ($1, $2, 'x')
			RETURNING id`, email, role+" user").Scan(&id); err != nil {
			t.Fatalf("create user %s: %v", role, err)
		}
		if _, err := pool.Exec(ctx,
			`INSERT INTO memberships (tenant_id, user_id, role) VALUES ($1,$2,$3)`, tenantID, id, role); err != nil {
			t.Fatalf("membership: %v", err)
		}
		e.users[role] = id
	}

	e.kb = New(cfg, pool, logger)
	return e
}

func (e *env) as(role string) context.Context {
	e.t.Helper()
	actor := tenant.Actor{UserID: e.users[role], TenantID: e.tenantID, Role: role,
		Email: role + "@example.test", Name: role, Via: "test"}
	ctx := tenant.WithActor(context.Background(), actor)
	ctx = authz.WithGrant(ctx, authz.GrantFor(actor, nil))
	return db.WithTenant(ctx, e.tenantID)
}

func (e *env) seedSpaceArticle(t *testing.T) string {
	t.Helper()
	if _, err := e.kb.UpsertSpace(e.as("admin"), "IT Handbooks", "", false); err != nil {
		t.Fatal(err)
	}
	art, err := e.kb.CreateArticle(e.as("admin"), ArticleInput{
		Space: "IT Handbooks",
		Title: "Reset your password in self-service",
		Body: "If you cannot login because your password expired, choose Forgot password " +
			"on the login page and verify with your authenticator app.",
		TicketTypes: []string{"incident"},
	})
	if err != nil {
		t.Fatal(err)
	}
	return art.Number
}

// The full review walk: draft→in_review is author's right (kb:write), but
// approve/publish belong to kb:publish holders — an agent cannot wave their
// own article through.
func TestArticleWorkflow(t *testing.T) {
	e := newEnv(t)
	num := e.seedSpaceArticle(t)

	if _, err := e.kb.Transition(e.as("agent"), num, "in_review"); err != nil {
		t.Fatal(err)
	}
	if _, err := e.kb.Transition(e.as("agent"), num, "approved"); err == nil {
		t.Fatal("an agent must not approve an article")
	}
	// illegal jumps are state errors, not permission errors
	if _, err := e.kb.Transition(e.as("admin"), num, "published"); !errors.Is(err, ErrState) {
		t.Fatalf("in_review→published should be illegal: %v", err)
	}
	if _, err := e.kb.Transition(e.as("admin"), num, "approved"); err != nil {
		t.Fatal(err)
	}
	art, err := e.kb.Transition(e.as("admin"), num, "published")
	if err != nil || art.State != "published" || art.PublishedAt == nil {
		t.Fatalf("publish: %v %+v", err, art)
	}
	// published → draft for rework is allowed and preserves the number
	back, err := e.kb.Transition(e.as("admin"), num, "draft")
	if err != nil || back.State != "draft" {
		t.Fatalf("rework: %v %+v", err, back)
	}
}

// Requesters only see published articles — in Get and in Search alike.
func TestVisibility(t *testing.T) {
	e := newEnv(t)
	num := e.seedSpaceArticle(t)

	if _, err := e.kb.Get(e.as("requester"), num); !errors.Is(err, ErrNotFound) {
		t.Fatalf("draft must be invisible to requesters: %v", err)
	}
	_, total, err := e.kb.Search(e.as("requester"), SearchFilter{Q: "password"})
	if err != nil || total != 0 {
		t.Fatalf("draft must not show in requester search: %v %d", err, total)
	}
	for _, to := range []string{"in_review", "approved", "published"} {
		if _, err := e.kb.Transition(e.as("admin"), num, to); err != nil {
			t.Fatal(err)
		}
	}
	art, err := e.kb.Get(e.as("requester"), num)
	if err != nil || art.State != "published" {
		t.Fatalf("published must be visible: %v", err)
	}
}

// The acceptance line, keyword-only (no LLM configured in tests): a "cannot
// login" query surfaces the password article.
func TestSearchFindsPasswordArticle(t *testing.T) {
	e := newEnv(t)
	num := e.seedSpaceArticle(t)
	for _, to := range []string{"in_review", "approved", "published"} {
		if _, err := e.kb.Transition(e.as("admin"), num, to); err != nil {
			t.Fatal(err)
		}
	}
	arts, total, err := e.kb.Search(e.as("requester"), SearchFilter{Q: "cannot login password expired"})
	if err != nil || total == 0 || arts[0].Number != num {
		t.Fatalf("FTS should hit the article: %v %d %+v", err, total, arts)
	}
	// semantic=true without a wired AI layer must not break anything
	arts, _, err = e.kb.Search(e.as("requester"), SearchFilter{Q: "cannot login", Semantic: true})
	if err != nil {
		t.Fatalf("semantic flag without AI: %v", err)
	}
}

// Views count on published reads, votes record, and editing a published
// article bumps the version with history behind it.
func TestViewsVotesVersions(t *testing.T) {
	e := newEnv(t)
	num := e.seedSpaceArticle(t)
	for _, to := range []string{"in_review", "approved", "published"} {
		if _, err := e.kb.Transition(e.as("admin"), num, to); err != nil {
			t.Fatal(err)
		}
	}
	art, err := e.kb.Get(e.as("requester"), num)
	if err != nil || art.Views != 1 {
		t.Fatalf("view should count: %v %+v", err, art)
	}
	if _, err := e.kb.Get(e.as("requester"), num); err != nil {
		t.Fatal(err)
	}
	if err := e.kb.Vote(e.as("requester"), num, true); err != nil {
		t.Fatal(err)
	}
	art, _ = e.kb.Get(e.as("admin"), num)
	if art.Views != 3 || art.HelpfulYes != 1 {
		t.Fatalf("stats: %+v", art)
	}
	upd, err := e.kb.UpdateArticle(e.as("agent"), num, ArticleInput{
		Body: "Updated: also mention recovery codes.", ChangeNote: "recovery codes"})
	if err != nil || upd.Version != 2 || upd.State != "in_review" {
		t.Fatalf("published edit returns to review: %v %+v", err, upd)
	}
	for _, to := range []string{"approved", "published"} {
		if _, err := e.kb.Transition(e.as("admin"), num, to); err != nil {
			t.Fatal(err)
		}
	}
	vers, err := e.kb.Versions(e.as("agent"), num)
	if err != nil || len(vers) != 2 {
		t.Fatalf("version history: %v %+v", err, vers)
	}

	// Per-voter rollup (the counter used to be a bare increment): repeated
	// identical votes must not inflate, and a flip moves one unit.
	for i := 0; i < 2; i++ {
		if err := e.kb.Vote(e.as("requester"), num, true); err != nil {
			t.Fatal(err)
		}
	}
	art, _ = e.kb.Get(e.as("admin"), num)
	if art.HelpfulYes != 1 {
		t.Fatalf("repeated votes inflated the count: %+v", art)
	}
	if err := e.kb.Vote(e.as("agent"), num, true); err != nil {
		t.Fatal(err)
	}
	if err := e.kb.Vote(e.as("requester"), num, false); err != nil {
		t.Fatal(err) // flip: requester's yes becomes a no
	}
	art, _ = e.kb.Get(e.as("admin"), num)
	if art.HelpfulYes != 1 || art.HelpfulNo != 1 {
		t.Fatalf("flip must move one unit: want yes=1 no=1, got yes=%d no=%d", art.HelpfulYes, art.HelpfulNo)
	}
}

// The dead-link report catches published articles pointing at deleted CIs.
func TestDeadLinks(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	var ciTypeID string
	if err := e.pool.QueryRow(ctx, `
		INSERT INTO ci_types (tenant_id, name, class) VALUES ($1, 'test-type', 'other') RETURNING id`,
		e.tenantID).Scan(&ciTypeID); err != nil {
		t.Fatal(err)
	}
	var ciID string
	if err := e.pool.QueryRow(ctx, `
		INSERT INTO configuration_items (tenant_id, ci_type_id, name) VALUES ($1,$2,'doomed-server')
		RETURNING id`, e.tenantID, ciTypeID).Scan(&ciID); err != nil {
		t.Fatal(err)
	}
	if _, err := e.kb.UpsertSpace(e.as("admin"), "Ops", "", false); err != nil {
		t.Fatal(err)
	}
	art, err := e.kb.CreateArticle(e.as("admin"), ArticleInput{
		Space: "Ops", Title: "Doomed server runbook", Body: "Restart it gently.",
		CIs: []string{"doomed-server"},
	})
	if err != nil {
		t.Fatal(err)
	}
	for _, to := range []string{"in_review", "approved", "published"} {
		if _, err := e.kb.Transition(e.as("admin"), art.Number, to); err != nil {
			t.Fatal(err)
		}
	}
	// unknown CI names are refused up front
	if _, err := e.kb.CreateArticle(e.as("admin"), ArticleInput{
		Space: "Ops", Title: "Bad ref", CIs: []string{"no-such-ci"}}); !errors.Is(err, ErrInvalid) {
		t.Fatalf("unknown CI should be refused: %v", err)
	}
	rows, err := e.kb.DeadLinks(e.as("admin"))
	if err != nil || len(rows) != 0 {
		t.Fatalf("nothing dead yet: %v %+v", err, rows)
	}
	if _, err := e.pool.Exec(ctx, `DELETE FROM configuration_items WHERE id = $1`, ciID); err != nil {
		t.Fatal(err)
	}
	rows, err = e.kb.DeadLinks(e.as("admin"))
	if err != nil || len(rows) != 1 {
		t.Fatalf("expected one dead article: %v %+v", err, rows)
	}
	// staff-only report
	if _, err := e.kb.DeadLinks(e.as("requester")); err == nil {
		t.Fatal("requesters must not read the dead-link report")
	}
}

// A private space hides from readers without kb:write but not from staff.
func TestPrivateSpace(t *testing.T) {
	e := newEnv(t)
	if _, err := e.kb.UpsertSpace(e.as("admin"), "Secret Plans", "", true); err != nil {
		t.Fatal(err)
	}
	if _, err := e.kb.UpsertSpace(e.as("admin"), "Open Space", "", false); err != nil {
		t.Fatal(err)
	}
	spaces, err := e.kb.ListSpaces(e.as("requester"))
	if err != nil {
		t.Fatal(err)
	}
	for _, s := range spaces {
		if s.Name == "Secret Plans" {
			t.Fatal("private space leaked to a requester")
		}
	}
	spaces, err = e.kb.ListSpaces(e.as("agent"))
	if err != nil {
		t.Fatal(err)
	}
	found := false
	for _, s := range spaces {
		if s.Name == "Secret Plans" {
			found = true
		}
	}
	if !found {
		t.Fatal("staff should see the private space")
	}
}

func publish(t *testing.T, e *env, number string) {
	t.Helper()
	for _, to := range []string{"in_review", "approved", "published"} {
		if _, err := e.kb.Transition(e.as("admin"), number, to); err != nil {
			t.Fatal(err)
		}
	}
}

// stubSemantic is a Semantic that never touches a model.
type stubSemantic struct {
	hits []ai.Hit
	err  error
}

func (s stubSemantic) SemanticArticles(context.Context, string, int) ([]ai.Hit, error) {
	return s.hits, s.err
}

// A published article in a private space is invisible to kb:read and visible
// to kb:write, on a direct fetch and in search. Semantic hydration cannot
// put it back for a requester.
func TestPrivateArticleHiddenFromRequester(t *testing.T) {
	e := newEnv(t)
	if _, err := e.kb.UpsertSpace(e.as("admin"), "Secret Plans", "", true); err != nil {
		t.Fatal(err)
	}
	if _, err := e.kb.UpsertSpace(e.as("admin"), "Open Space", "", false); err != nil {
		t.Fatal(err)
	}
	secret, err := e.kb.CreateArticle(e.as("admin"), ArticleInput{
		Space: "Secret Plans", Title: "Covert xylophone rollback",
		Body: "The covert xylophone rollback procedure.",
	})
	if err != nil {
		t.Fatal(err)
	}
	public, err := e.kb.CreateArticle(e.as("admin"), ArticleInput{
		Space: "Open Space", Title: "Public xylophone rollback checklist",
		Body: "The public xylophone rollback checklist.",
	})
	if err != nil {
		t.Fatal(err)
	}
	publish(t, e, secret.Number)
	publish(t, e, public.Number)

	for _, ref := range []string{secret.Number, secret.ID} {
		if _, err := e.kb.Get(e.as("requester"), ref); !errors.Is(err, ErrNotFound) {
			t.Fatalf("private article Get %s leaked to requester: %v", ref, err)
		}
	}
	got, err := e.kb.Get(e.as("agent"), secret.Number)
	if err != nil || got.Number != secret.Number {
		t.Fatalf("writer should read the private article: %v %+v", err, got)
	}
	if _, err := e.kb.Versions(e.as("requester"), secret.Number); !errors.Is(err, ErrNotFound) {
		t.Fatalf("private article versions leaked: %v", err)
	}
	if vers, err := e.kb.Versions(e.as("agent"), secret.Number); err != nil || len(vers) == 0 {
		t.Fatalf("writer should see private article versions: %v %+v", err, vers)
	}

	arts, _, err := e.kb.Search(e.as("requester"), SearchFilter{Q: "xylophone"})
	if err != nil {
		t.Fatal(err)
	}
	for _, a := range arts {
		if a.Number == secret.Number {
			t.Fatalf("private article leaked in requester search: %+v", arts)
		}
	}
	if len(arts) != 1 || arts[0].Number != public.Number {
		t.Fatalf("requester search should keep the public article: %+v", arts)
	}
	arts, _, err = e.kb.Search(e.as("agent"), SearchFilter{Q: "xylophone"})
	if err != nil {
		t.Fatal(err)
	}
	seenSecret := false
	for _, a := range arts {
		if a.Number == secret.Number {
			seenSecret = true
		}
	}
	if !seenSecret {
		t.Fatalf("writer search should include the private article: %+v", arts)
	}

	sug, err := e.kb.SuggestForText(e.as("requester"), "xylophone rollback", 5)
	if err != nil {
		t.Fatal(err)
	}
	for _, a := range sug {
		if a.Number == secret.Number {
			t.Fatalf("suggest leaked the private article: %+v", sug)
		}
	}
	sug, err = e.kb.SuggestForText(e.as("agent"), "xylophone rollback", 5)
	if err != nil {
		t.Fatal(err)
	}
	seenSecret = false
	for _, a := range sug {
		if a.Number == secret.Number {
			seenSecret = true
		}
	}
	if !seenSecret {
		t.Fatalf("writer suggest should include the private article: %+v", sug)
	}

	// A semantic hit for the private article must still be dropped for a
	// requester, and kept for a writer, even when keyword search cannot see it.
	e.kb.SetAI(stubSemantic{hits: []ai.Hit{{ID: secret.ID, Title: secret.Title, Score: 1}}})
	arts, _, err = e.kb.Search(e.as("requester"), SearchFilter{Q: "not-in-the-article-zzz", Semantic: true})
	if err != nil {
		t.Fatal(err)
	}
	for _, a := range arts {
		if a.Number == secret.Number {
			t.Fatalf("semantic hydration leaked the private article: %+v", arts)
		}
	}
	if len(arts) != 0 {
		t.Fatalf("nonsense query should not hydrate a hidden article: %+v", arts)
	}
	arts, _, err = e.kb.Search(e.as("agent"), SearchFilter{Q: "not-in-the-article-zzz", Semantic: true})
	if err != nil || len(arts) != 1 || arts[0].Number != secret.Number {
		t.Fatalf("writer semantic hydration should keep the private article: %v %+v", err, arts)
	}
}

// Draft history is not public. A requester gets the same not-found Get uses;
// once the article is published the history is readable.
func TestDraftVersionsHiddenFromRequester(t *testing.T) {
	e := newEnv(t)
	num := e.seedSpaceArticle(t)
	if _, err := e.kb.Versions(e.as("requester"), num); !errors.Is(err, ErrNotFound) {
		t.Fatalf("draft versions must be not-found for a requester: %v", err)
	}
	vers, err := e.kb.Versions(e.as("agent"), num)
	if err != nil || len(vers) == 0 {
		t.Fatalf("writer should see draft versions: %v %+v", err, vers)
	}
	publish(t, e, num)
	vers, err = e.kb.Versions(e.as("requester"), num)
	if err != nil || len(vers) == 0 {
		t.Fatalf("published history should be visible: %v %+v", err, vers)
	}
}

// ai_suggestions off stops suggest (and semantic search) instead of quietly
// degrading to keyword. Any other semantic error still falls through.
func TestSuggestForTextFeatureGate(t *testing.T) {
	e := newEnv(t)
	num := e.seedSpaceArticle(t)
	publish(t, e, num)

	e.kb.SetAI(stubSemantic{err: features.ErrFeatureDisabled})
	if _, err := e.kb.SuggestForText(e.as("requester"), "cannot login password expired", 3); !errors.Is(err, features.ErrFeatureDisabled) {
		t.Fatalf("suggest must return the feature-disabled error, got %v", err)
	}
	if _, _, err := e.kb.Search(e.as("requester"), SearchFilter{Q: "password", Semantic: true}); !errors.Is(err, features.ErrFeatureDisabled) {
		t.Fatalf("semantic search must return the feature-disabled error, got %v", err)
	}

	e.kb.SetAI(stubSemantic{err: errors.New("model down")})
	arts, err := e.kb.SuggestForText(e.as("requester"), "cannot login password expired", 3)
	if err != nil || len(arts) == 0 || arts[0].Number != num {
		t.Fatalf("suggest should fall through to keyword: %v %+v", err, arts)
	}
	found, _, err := e.kb.Search(e.as("requester"), SearchFilter{Q: "cannot login password expired", Semantic: true})
	if err != nil || len(found) == 0 || found[0].Number != num {
		t.Fatalf("search should fall through to keyword: %v %+v", err, found)
	}

	e.kb.SetAI(stubSemantic{}) // empty hits, no error
	arts, err = e.kb.SuggestForText(e.as("requester"), "cannot login password expired", 3)
	if err != nil || len(arts) == 0 || arts[0].Number != num {
		t.Fatalf("empty semantic hits should fall through: %v %+v", err, arts)
	}
}

// Votes follow the read rule: a requester cannot vote on (or probe) a
// published article in a private space.
func TestVoteRespectsPrivateSpace(t *testing.T) {
	e := newEnv(t)
	if _, err := e.kb.UpsertSpace(e.as("admin"), "Secret Plans", "", true); err != nil {
		t.Fatal(err)
	}
	secret, err := e.kb.CreateArticle(e.as("admin"), ArticleInput{Space: "Secret Plans", Title: "Hidden runbook", Body: "x"})
	if err != nil {
		t.Fatal(err)
	}
	publish(t, e, secret.Number)
	if err := e.kb.Vote(e.as("requester"), secret.Number, true); !errors.Is(err, ErrNotFound) {
		t.Fatalf("requester vote on private article: %v, want ErrNotFound", err)
	}
	if err := e.kb.Vote(e.as("agent"), secret.Number, true); err != nil {
		t.Fatalf("writer vote on private article: %v", err)
	}
}

func TestReviewDueMustBeADate(t *testing.T) {
	e := newEnv(t)
	if _, err := e.kb.UpsertSpace(e.as("admin"), "Docs", "", false); err != nil {
		t.Fatal(err)
	}
	if _, err := e.kb.CreateArticle(e.as("agent"), ArticleInput{Space: "Docs", Title: "Bad date", ReviewDue: "next tuesday"}); !errors.Is(err, ErrInvalid) {
		t.Fatalf("create with bad review_due: %v, want ErrInvalid", err)
	}
	art, err := e.kb.CreateArticle(e.as("agent"), ArticleInput{Space: "Docs", Title: "Good date", ReviewDue: "2027-01-31"})
	if err != nil {
		t.Fatalf("create with good review_due: %v", err)
	}
	if _, err := e.kb.UpdateArticle(e.as("agent"), art.Number, ArticleInput{ReviewDue: "2027-02-30"}); !errors.Is(err, ErrInvalid) {
		t.Fatalf("update with impossible review_due: %v, want ErrInvalid", err)
	}
}
