package ai

// Internal tests for the LLM-enabled world: the keyword fallback has its own
// external-package suite (service_db_test.go); this file injects a fake
// Provider to exercise the embedding pipeline (EmbedOnce / Ingest /
// embedTenant / embedChunks), the LLM triage path with its hallucination
// guards, and the OpenAI-compatible HTTP client against an httptest server.

import (
	"context"
	"encoding/json"
	"errors"
	"hash/fnv"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/shaneburrell/quikticket/internal/authz"
	"github.com/shaneburrell/quikticket/internal/config"
	"github.com/shaneburrell/quikticket/internal/db"
	"github.com/shaneburrell/quikticket/internal/repo"
	"github.com/shaneburrell/quikticket/internal/tenant"
	"github.com/shaneburrell/quikticket/internal/tickets"
)

// fakeProv is a deterministic in-process Provider: embeddings are derived
// from an fnv hash of the text (no network), chat replies are scripted.
type fakeProv struct {
	batches   [][]string // every Embed call's inputs, in order
	chatReply string
	chatErr   error
	prompts   []string // every Chat call's user prompt
	dims      int      // 0 means the column width (1536)
}

func (p *fakeProv) Embed(_ context.Context, texts []string) ([][]float32, error) {
	batch := append([]string(nil), texts...)
	p.batches = append(p.batches, batch)
	out := make([][]float32, len(texts))
	for i, s := range texts {
		h := fnv.New64a()
		_, _ = h.Write([]byte(s))
		seed := h.Sum64()
		n := p.dims
		if n == 0 {
			n = 1536
		}
		v := make([]float32, n)
		for j := range v {
			v[j] = float32(seed%997) / 997
			seed = seed*6364136223846793005 + 1442695040888963407
		}
		out[i] = v
	}
	return out, nil
}

func (p *fakeProv) Chat(_ context.Context, _, prompt string) (string, error) {
	p.prompts = append(p.prompts, prompt)
	if p.chatErr != nil {
		return "", p.chatErr
	}
	return p.chatReply, nil
}

func (p *fakeProv) EmbedModel() string { return "fake-embed" }
func (p *fakeProv) ChatModel() string  { return "fake-chat" }

type provEnv struct {
	t        *testing.T
	pool     *pgxpool.Pool
	svc      *Service
	tickets  *tickets.Service
	prov     *fakeProv
	tenantID string
	users    map[string]string
}

func newProvEnv(t *testing.T) *provEnv {
	t.Helper()
	dsn := os.Getenv("QUIK_DATABASE_URL")
	if dsn == "" {
		t.Skip("QUIK_DATABASE_URL not set; run `docker compose up -d db` for database tests")
	}
	cfg, err := config.Load()
	if err != nil {
		t.Fatal(err)
	}
	cfg.LogLevel = "error"
	cfg.LLM.Enabled = false // New() must not build a provider; we inject the fake
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))

	ctx := context.Background()
	if err := db.Migrate(ctx, cfg, "up"); err != nil {
		t.Fatalf("migrate: %v", err)
	}
	pool, err := db.Open(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)

	suffix := uuid.NewString()[:10]
	var tenantID string
	if err := pool.QueryRow(ctx,
		`INSERT INTO tenants (slug, name, ticket_prefix) VALUES ($1, $2, 'REQ') RETURNING id`,
		"aip"+suffix, "AI Prov "+suffix).Scan(&tenantID); err != nil {
		t.Fatalf("create tenant: %v", err)
	}
	t.Cleanup(func() {
		_, _ = pool.Exec(context.Background(), `DELETE FROM ai_embeddings WHERE model IN ('fake-embed','fake-chat')`)
		_, _ = pool.Exec(context.Background(), `DELETE FROM tenants WHERE id = $1`, tenantID)
	})
	if err := repo.NewTickets(pool).InstallDefaultWorkflow(ctx, tenantID); err != nil {
		t.Fatalf("default workflow: %v", err)
	}

	e := &provEnv{t: t, pool: pool, tenantID: tenantID, users: map[string]string{}, prov: &fakeProv{}}
	for _, role := range []string{"admin", "agent", "requester"} {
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

	e.svc = New(cfg, pool, logger)
	e.svc.prov = e.prov // the one thing New() refuses to do without config
	e.tickets = tickets.New(cfg, pool, logger)
	e.svc.SetTickets(e.tickets)
	return e
}

func (e *provEnv) as(role string) context.Context {
	e.t.Helper()
	actor := tenant.Actor{UserID: e.users[role], TenantID: e.tenantID, Role: role,
		Email: role + "@example.test", Name: role, Via: "test"}
	ctx := tenant.WithActor(context.Background(), actor)
	ctx = authz.WithGrant(ctx, authz.GrantFor(actor, nil))
	return db.WithTenant(ctx, e.tenantID)
}

func (e *provEnv) ticket(typ, title, desc string) string {
	e.t.Helper()
	tk, err := e.tickets.Create(e.as("agent"), tickets.CreateInput{Type: typ, Title: title, Description: desc})
	if err != nil {
		e.t.Fatalf("create ticket: %v", err)
	}
	return tk.Number
}

// publishedArticle plants a published article directly — kb cannot be
// imported from inside package ai (kb → ai is a real dependency).
func (e *provEnv) publishedArticle() {
	e.t.Helper()
	var spaceID string
	if err := e.pool.QueryRow(context.Background(),
		`INSERT INTO kb_spaces (tenant_id, name) VALUES ($1, 'IT') RETURNING id`, e.tenantID).Scan(&spaceID); err != nil {
		e.t.Fatal(err)
	}
	if _, err := e.pool.Exec(context.Background(), `
		INSERT INTO kb_articles (tenant_id, space_id, number, slug, title, body, state, published_at)
		VALUES ($1, $2, 'KB-9001', 'vpn-reconnect', 'VPN reconnect runbook',
		        'When the VPN drops: reconnect, then flush DNS.', 'published', now())`,
		e.tenantID, spaceID); err != nil {
		e.t.Fatal(err)
	}
}

func (e *provEnv) countRows(q string, args ...any) int {
	e.t.Helper()
	var n int
	if err := e.pool.QueryRow(context.Background(), q, args...).Scan(&n); err != nil {
		e.t.Fatal(err)
	}
	return n
}

// The embedding pipeline: initial pass, idempotent re-run, re-queue after an
// edit, ≤32-input batching, and the EmbedOnce/Ingest tenant sweeps.
func TestEmbedPipelineWithProvider(t *testing.T) {
	e := newProvEnv(t)
	e.ticket("incident", "VPN keeps dropping", "the client vpn disconnects every few minutes")
	e.ticket("incident", "VPN keeps dropping at night", "vpn drops overnight on the office uplink")
	e.publishedArticle()

	nt, na, err := e.svc.embedTenant(context.Background(), e.tenantID, 50)
	if err != nil {
		t.Fatal(err)
	}
	if nt != 2 || na != 1 {
		t.Fatalf("expected 2 tickets + 1 article embedded, got %d/%d", nt, na)
	}
	if got := e.countRows(`SELECT count(*) FROM ai_embeddings WHERE tenant_id = $1 AND model = 'fake-embed'`, e.tenantID); got != 3 {
		t.Fatalf("expected 3 stored vectors, got %d", got)
	}
	// dims are recorded and must match what the fake produced
	if got := e.countRows(`SELECT count(*) FROM ai_embeddings WHERE tenant_id = $1 AND dims = 1536`, e.tenantID); got != 3 {
		t.Fatalf("vectors stored with wrong dims: %d", got)
	}

	// content unchanged → hash matches → cheap no-op
	e.prov.batches = nil
	nt, na, err = e.svc.embedTenant(context.Background(), e.tenantID, 50)
	if err != nil {
		t.Fatal(err)
	}
	if nt != 0 || na != 0 || len(e.prov.batches) != 0 {
		t.Fatalf("re-run must not call the provider: %d/%d batches=%d", nt, na, len(e.prov.batches))
	}

	// edited text re-queues exactly that ticket
	if _, err := e.pool.Exec(context.Background(),
		`UPDATE tickets SET description = description || ' and now it also leaks memory'
		 WHERE tenant_id = $1 AND title = 'VPN keeps dropping'`, e.tenantID); err != nil {
		t.Fatal(err)
	}
	nt, na, err = e.svc.embedTenant(context.Background(), e.tenantID, 50)
	if err != nil {
		t.Fatal(err)
	}
	if nt != 1 || na != 0 {
		t.Fatalf("edit must re-queue one ticket, got %d/%d", nt, na)
	}

	// batching: 35 more tickets → provider sees batches of at most 32
	for i := 0; i < 35; i++ {
		e.ticket("incident", "Load-style incident", "disk latency spike on the shared volume")
	}
	e.prov.batches = nil
	nt, _, err = e.svc.embedTenant(context.Background(), e.tenantID, 50)
	if err != nil {
		t.Fatal(err)
	}
	var texts int
	for _, b := range e.prov.batches {
		if len(b) > 32 {
			t.Fatalf("batch of %d exceeds the 32-input limit", len(b))
		}
		texts += len(b)
	}
	if texts != nt {
		t.Fatalf("provider saw %d texts but %d tickets were embedded", texts, nt)
	}
	if nt != 35 {
		t.Fatalf("expected 35 fresh tickets embedded, got %d", nt)
	}

	// EmbedOnce sweeps every tenant without failing; Ingest reports totals.
	if err := e.svc.EmbedOnce(context.Background()); err != nil {
		t.Fatal(err)
	}
	m, err := e.svc.Ingest(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if m["tenants"] < 1 {
		t.Fatalf("ingest must sweep tenants: %v", m)
	}
}

// An embedding-less service (provider nil) must stay inert, not panic:
// EmbedOnce is a silent no-op and Ingest refuses loudly.
func TestEmbedWithoutProviderIsInert(t *testing.T) {
	e := newProvEnv(t)
	e.svc.prov = nil
	if err := e.svc.EmbedOnce(context.Background()); err != nil {
		t.Fatalf("EmbedOnce without provider must be a no-op: %v", err)
	}
	if _, err := e.svc.Ingest(context.Background()); !errors.Is(err, errNoLLM) {
		t.Fatalf("Ingest without provider must return errNoLLM, got %v", err)
	}
}

// triageLLM accepts well-formed JSON and strips hallucinated vocabulary;
// a broken provider falls back to the keyword engine instead of failing.
func TestTriageLLMPath(t *testing.T) {
	e := newProvEnv(t)
	num := e.ticket("incident", "VPN drops every few minutes", "the office vpn flap disconnects laptops all day")

	e.prov.chatReply = `Sure! {"type": "spaceship", "category": "network", "ci": "",
		"priority": "banana", "reason": "vpn flapping", "confidence": 0.82} hope that helps`
	sug, err := e.svc.Triage(e.as("agent"), num)
	if err != nil {
		t.Fatal(err)
	}
	if sug.Engine != "llm" {
		t.Fatalf("expected llm engine, got %s", sug.Engine)
	}
	if sug.Type != "" || sug.Priority != "" {
		t.Fatalf("hallucinated type/priority must be stripped: %+v", sug)
	}
	if sug.Category != "network" || sug.Reason != "vpn flapping" {
		t.Fatalf("valid fields dropped: %+v", sug)
	}
	if sug.Confidence < 0.81 || sug.Confidence > 0.83 {
		t.Fatalf("confidence should come from the model: %v", sug.Confidence)
	}

	e.prov.chatReply = `{"type": "incident", "category": "network", "ci": "", "priority": "high", "reason": "vpn flapping", "confidence": 0.9}`
	sug, err = e.svc.Triage(e.as("agent"), num)
	if err != nil {
		t.Fatal(err)
	}
	if sug.Type != "incident" || sug.Priority != "high" {
		t.Fatalf("valid vocabulary must pass through: %+v", sug)
	}

	// provider down → keyword fallback still answers
	e.prov.chatErr = errors.New("provider down")
	sug, err = e.svc.Triage(e.as("agent"), num)
	if err != nil {
		t.Fatalf("triage must survive a dead provider: %v", err)
	}
	if sug.Engine != "keywords" {
		t.Fatalf("expected keyword fallback, got %s", sug.Engine)
	}
	// garbage without JSON also falls back (no json block found path)
	e.prov.chatErr = nil
	e.prov.chatReply = "I cannot help with that."
	sug, err = e.svc.Triage(e.as("agent"), num)
	if err != nil {
		t.Fatal(err)
	}
	if sug.Engine != "keywords" {
		t.Fatalf("non-JSON reply must fall back, got %s", sug.Engine)
	}
}

// The OpenAI-compatible client against a scripted endpoint: request shapes,
// auth header, index reassembly, and the error texts operators will see.
func TestOpenAIProviderHTTP(t *testing.T) {
	var gotAuth string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotAuth = r.Header.Get("Authorization")
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/v1/embeddings":
			var in struct {
				Model      string   `json:"model"`
				Input      []string `json:"input"`
				Dimensions int      `json:"dimensions"`
			}
			_ = json.NewDecoder(r.Body).Decode(&in)
			if in.Dimensions != 1536 || len(in.Input) == 0 {
				http.Error(w, `{"error":"bad request"}`, http.StatusBadRequest)
				return
			}
			// reverse index order to prove the client reassembles by Index
			resp := map[string]any{"data": []any{}}
			data := make([]any, 0, len(in.Input))
			for i := range in.Input {
				data = append([]any{map[string]any{
					"index":     i,
					"embedding": []float32{float32(i), 0.5, 0.25},
				}}, data...)
			}
			resp["data"] = data
			_ = json.NewEncoder(w).Encode(resp)
		case "/v1/chat/completions":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"choices": []any{map[string]any{"message": map[string]string{"content": "triage: incident/high"}}},
			})
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	p := &openAI{base: srv.URL + "/v1", key: "sk-test", chat: "gpt-chat", embed: "gpt-embed", client: srv.Client()}
	if p.EmbedModel() != "gpt-embed" || p.ChatModel() != "gpt-chat" {
		t.Fatal("model accessors must echo config")
	}

	vecs, err := p.Embed(context.Background(), []string{"alpha", "beta"})
	if err != nil {
		t.Fatal(err)
	}
	if len(vecs) != 2 || len(vecs[0]) != 3 || vecs[0][0] != 0 || vecs[1][0] != 1 {
		t.Fatalf("embeddings not reassembled by index: %v", vecs)
	}
	if gotAuth != "Bearer sk-test" {
		t.Fatalf("api key not sent: %q", gotAuth)
	}

	out, err := p.Chat(context.Background(), "sys", "user")
	if err != nil {
		t.Fatal(err)
	}
	if out != "triage: incident/high" {
		t.Fatalf("chat content not extracted: %q", out)
	}

	// HTTP errors carry method + status + truncated body
	boom := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
		_, _ = w.Write([]byte(strings.Repeat("kaboom ", 100)))
	}))
	defer boom.Close()
	bad := &openAI{base: boom.URL, key: "", chat: "c", embed: "e", client: boom.Client()}
	_, err = bad.Embed(context.Background(), []string{"x"})
	if err == nil || !strings.Contains(err.Error(), "HTTP 500") || !strings.Contains(err.Error(), "…") {
		t.Fatalf("error should name the status and truncate the body: %v", err)
	}

	// empty data array → per-input complaint
	empty := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`{"data":[]}`))
	}))
	defer empty.Close()
	ep := &openAI{base: empty.URL, client: empty.Client()}
	if _, err := ep.Embed(context.Background(), []string{"x"}); err == nil ||
		!strings.Contains(err.Error(), "missing embedding for input 0") {
		t.Fatalf("missing embedding must error: %v", err)
	}
	if _, err := ep.Chat(context.Background(), "s", "u"); err == nil ||
		!strings.Contains(err.Error(), "empty chat completion") {
		t.Fatalf("empty choices must error: %v", err)
	}

	if got := truncate("hello", 10); got != "hello" {
		t.Fatalf("short strings pass through: %q", got)
	}
	if got := truncate("hello world", 5); got != "hello…" {
		t.Fatalf("truncate: %q", got)
	}
}

// tenantOffGate turns ai_suggestions off for exactly one tenant.
type tenantOffGate struct{ off string }

func (g tenantOffGate) Enabled(ctx context.Context, _ string) bool {
	a, ok := tenant.FromContext(ctx)
	return !ok || a.TenantID != g.off
}

// A tenant that switched AI off never has its text sent to the provider by
// the background embed sweep or the ingest backfill.
func TestEmbedSweepHonorsTenantGate(t *testing.T) {
	e := newProvEnv(t)
	e.ticket("incident", "Gated tenant secret ticket", "zebra-quokka-"+e.tenantID)
	e.svc.SetGate(tenantOffGate{off: e.tenantID})

	e.prov.batches = nil
	if err := e.svc.EmbedOnce(context.Background()); err != nil {
		t.Fatal(err)
	}
	m, err := e.svc.Ingest(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if m["skipped"] < 1 {
		t.Fatalf("ingest must report the gated tenant as skipped: %v", m)
	}
	for _, b := range e.prov.batches {
		for _, text := range b {
			if strings.Contains(text, "zebra-quokka-"+e.tenantID) {
				t.Fatalf("gated tenant text reached the provider: %q", text)
			}
		}
	}
	if got := e.countRows(`SELECT count(*) FROM ai_embeddings WHERE tenant_id = $1`, e.tenantID); got != 0 {
		t.Fatalf("gated tenant got %d embeddings", got)
	}
}

// CI names are CMDB data: a requester's triage neither sends them to the
// model nor gets one back.
func TestTriageHidesCIsWithoutCMDBRead(t *testing.T) {
	e := newProvEnv(t)
	ctx := context.Background()
	var typeID string
	if err := e.pool.QueryRow(ctx, `
		INSERT INTO ci_types (tenant_id, name, class) VALUES ($1, 'Network Device', 'network') RETURNING id`,
		e.tenantID).Scan(&typeID); err != nil {
		t.Fatal(err)
	}
	if _, err := e.pool.Exec(ctx, `
		INSERT INTO configuration_items (tenant_id, ci_type_id, name) VALUES ($1, $2, 'vpn-concentrator-east')`,
		e.tenantID, typeID); err != nil {
		t.Fatal(err)
	}
	tk, err := e.tickets.Create(e.as("requester"), tickets.CreateInput{
		Type: "incident", Title: "VPN concentrator east is down", Description: "vpn concentrator east unreachable"})
	if err != nil {
		t.Fatal(err)
	}
	e.prov.chatReply = `{"type": "incident", "ci": "vpn-concentrator-east", "priority": "high", "reason": "vpn", "confidence": 0.9}`

	e.prov.prompts = nil
	sug, err := e.svc.Triage(e.as("requester"), tk.Number)
	if err != nil {
		t.Fatal(err)
	}
	if sug.CI != "" {
		t.Fatalf("requester triage leaked CI %q", sug.CI)
	}
	for _, p := range e.prov.prompts {
		if strings.Contains(p, "vpn-concentrator-east") {
			t.Fatalf("CI names sent to the model for a requester: %q", p)
		}
	}
	// keyword path too
	e.prov.chatErr = errors.New("down")
	if sug, err = e.svc.Triage(e.as("requester"), tk.Number); err != nil || sug.CI != "" {
		t.Fatalf("keyword triage for requester: %v %+v", err, sug)
	}
	e.prov.chatErr = nil

	e.prov.prompts = nil
	sug, err = e.svc.Triage(e.as("agent"), tk.Number)
	if err != nil {
		t.Fatal(err)
	}
	if sug.CI != "vpn-concentrator-east" {
		t.Fatalf("agent triage should suggest the CI: %+v", sug)
	}
	if len(e.prov.prompts) == 0 || !strings.Contains(e.prov.prompts[0], "vpn-concentrator-east") {
		t.Fatalf("agent prompt should carry CI vocabulary: %v", e.prov.prompts)
	}
}

func TestEmbedRejectsWrongDimension(t *testing.T) {
	e := newProvEnv(t)
	e.ticket("incident", "short vector", "this ticket must not be stored")
	e.prov.dims = 3
	nt, na, err := e.svc.embedTenant(context.Background(), e.tenantID, 10)
	if err != nil {
		t.Fatal(err)
	}
	if nt != 0 || na != 0 {
		t.Fatalf("stored %d/%d embeddings for a short vector", nt, na)
	}
	if got := e.countRows(`SELECT count(*) FROM ai_embeddings WHERE tenant_id = $1`, e.tenantID); got != 0 {
		t.Fatalf("embeddings stored: %d", got)
	}
	if got := e.countRows(`SELECT count(*) FROM ai_embed_failures WHERE tenant_id = $1`, e.tenantID); got != 1 {
		t.Fatalf("failure rows: %d", got)
	}
	calls := len(e.prov.batches)
	if _, _, err := e.svc.embedTenant(context.Background(), e.tenantID, 10); err != nil {
		t.Fatal(err)
	}
	if len(e.prov.batches) != calls {
		t.Fatalf("failed ticket was embedded again: batches %d -> %d", calls, len(e.prov.batches))
	}
}
