package mcpsrv

import (
	"context"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/shaneburrell/quikticket/internal/ai"
)

// AIService is the AI assist half of the machine surface. Every tool answers
// even without an LLM: the keyword engines are real engines, not stubs.
type AIService interface {
	Triage(ctx context.Context, ref string) (ai.TriageSuggestion, error)
	SimilarTickets(ctx context.Context, ref string, k int) ([]ai.Hit, error)
	Summarize(ctx context.Context, ref string) (map[string]any, error)
	Available() bool
	EmbedModel() string
}

func registerAITools(s *mcp.Server, deps Deps) {
	mcp.AddTool(s, &mcp.Tool{
		Name: "ai_status",
		Description: "Is an LLM configured, and which embedding model is in use? " +
			"Everything works without one — this tool only reports which engine is answering.",
		Annotations: &mcp.ToolAnnotations{Title: "AI status", ReadOnlyHint: true},
	}, func(ctx context.Context, req *mcp.CallToolRequest, in struct{}) (*mcp.CallToolResult, aiStatusOut, error) {
		if _, err := deps.caller(ctx, req); err != nil {
			return nil, aiStatusOut{}, err
		}
		return nil, aiStatusOut{Available: deps.AI.Available(), EmbedModel: deps.AI.EmbedModel()}, nil
	})

	mcp.AddTool(s, &mcp.Tool{
		Name: "ai_triage",
		Description: "Classify a ticket: suggested type, category, CI and priority plus likely " +
			"duplicates (score >= 0.85 flagged in `duplicate`). Uses the LLM when configured, " +
			"a transparent keyword classifier otherwise. Suggestions only — nothing is applied. Requires tickets:read.",
		Annotations: &mcp.ToolAnnotations{Title: "Triage ticket", ReadOnlyHint: true},
	}, func(ctx context.Context, req *mcp.CallToolRequest, in struct {
		Ticket string `json:"ticket" jsonschema:"ticket id or number"`
	}) (*mcp.CallToolResult, aiTriageOut, error) {
		c, err := deps.caller(ctx, req)
		if err != nil {
			return nil, aiTriageOut{}, err
		}
		sug, err := deps.AI.Triage(c.Context(ctx), in.Ticket)
		if err != nil {
			return toolErrorOut(errText(err)), aiTriageOut{}, nil
		}
		out := aiTriageOut{
			Engine: sug.Engine, Type: sug.Type, Category: sug.Category, CI: sug.CI,
			Priority: sug.Priority, Reason: sug.Reason, Confidence: sug.Confidence,
			Duplicates: hitViews(sug.Duplicates),
		}
		if sug.Duplicate != nil {
			h := hitView(*sug.Duplicate)
			out.Duplicate = &h
		}
		return nil, out, nil
	})

	mcp.AddTool(s, &mcp.Tool{
		Name: "ai_similar_tickets",
		Description: "Tickets that look like this one — the dedupe check before filing or to find " +
			"the existing thread. Vector search when configured, trigram+FTS otherwise. Requires tickets:read.",
		Annotations: &mcp.ToolAnnotations{Title: "Similar tickets", ReadOnlyHint: true},
	}, func(ctx context.Context, req *mcp.CallToolRequest, in struct {
		Ticket string `json:"ticket"`
		Limit  int    `json:"limit,omitempty"`
	}) (*mcp.CallToolResult, aiHitsOut, error) {
		c, err := deps.caller(ctx, req)
		if err != nil {
			return nil, aiHitsOut{}, err
		}
		if in.Limit <= 0 {
			in.Limit = 5
		}
		hits, err := deps.AI.SimilarTickets(c.Context(ctx), in.Ticket, in.Limit)
		if err != nil {
			return toolErrorOut(errText(err)), aiHitsOut{}, nil
		}
		return nil, aiHitsOut{Similar: hitViews(hits)}, nil
	})

	mcp.AddTool(s, &mcp.Tool{
		Name: "ai_summarize",
		Description: "Handover summary of a ticket thread: status, blockers, next action. LLM bullets " +
			"when configured, an extractive digest otherwise. Requires tickets:read.",
		Annotations: &mcp.ToolAnnotations{Title: "Summarize ticket", ReadOnlyHint: true},
	}, func(ctx context.Context, req *mcp.CallToolRequest, in struct {
		Ticket string `json:"ticket"`
	}) (*mcp.CallToolResult, aiSummaryOut, error) {
		c, err := deps.caller(ctx, req)
		if err != nil {
			return nil, aiSummaryOut{}, err
		}
		res, err := deps.AI.Summarize(c.Context(ctx), in.Ticket)
		if err != nil {
			return toolErrorOut(errText(err)), aiSummaryOut{}, nil
		}
		out := aiSummaryOut{Ticket: asString(res["ticket"]), Engine: asString(res["engine"]), Summary: asString(res["summary"])}
		return nil, out, nil
	})
}

// --- views -------------------------------------------------------------------

type aiStatusOut struct {
	Available  bool   `json:"available"`
	EmbedModel string `json:"embed_model"`
}

type aiHitView struct {
	ID    string  `json:"id"`
	Title string  `json:"title"`
	Extra string  `json:"extra,omitempty"`
	Score float64 `json:"score"`
}

type aiTriageOut struct {
	Engine     string      `json:"engine"`
	Type       string      `json:"type,omitempty"`
	Category   string      `json:"category,omitempty"`
	CI         string      `json:"ci,omitempty"`
	Priority   string      `json:"priority,omitempty"`
	Reason     string      `json:"reason,omitempty"`
	Duplicate  *aiHitView  `json:"duplicate,omitempty"`
	Duplicates []aiHitView `json:"duplicates"`
	Confidence float64     `json:"confidence"`
}

type aiHitsOut struct {
	Similar []aiHitView `json:"similar"`
}

type aiSummaryOut struct {
	Ticket  string `json:"ticket"`
	Engine  string `json:"engine"`
	Summary string `json:"summary"`
}

func hitViews(in []ai.Hit) []aiHitView {
	out := make([]aiHitView, 0, len(in))
	for _, h := range in {
		out = append(out, hitView(h))
	}
	return out
}

func hitView(h ai.Hit) aiHitView {
	return aiHitView{ID: h.ID, Title: h.Title, Extra: h.Extra, Score: h.Score}
}

func asString(v any) string {
	if s, ok := v.(string); ok {
		return s
	}
	return ""
}
