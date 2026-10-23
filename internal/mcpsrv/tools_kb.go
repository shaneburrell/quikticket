package mcpsrv

import (
	"context"
	"strings"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/shaneburrell/quikticket/internal/kb"
	"github.com/shaneburrell/quikticket/internal/repo"
)

// KBService is the knowledge-base half of the machine surface.
type KBService interface {
	Search(ctx context.Context, f kb.SearchFilter) ([]repo.KBArticle, int, error)
	Get(ctx context.Context, ref string) (repo.KBArticle, error)
	CreateArticle(ctx context.Context, in kb.ArticleInput) (repo.KBArticle, error)
	UpdateArticle(ctx context.Context, ref string, in kb.ArticleInput) (repo.KBArticle, error)
	Transition(ctx context.Context, ref, to string) (repo.KBArticle, error)
	Vote(ctx context.Context, ref string, helpful bool) error
	SuggestForText(ctx context.Context, text string, k int) ([]repo.KBArticle, error)
	ListSpaces(ctx context.Context) ([]repo.KBSpace, error)
	UpsertSpace(ctx context.Context, name, desc string, private bool) (string, error)
}

func registerKBTools(s *mcp.Server, deps Deps) {
	mcp.AddTool(s, &mcp.Tool{
		Name: "kb_space",
		Description: "Create or update a KB space (description, private flag). Articles live in " +
			"a space, so create one before kb_upsert. Requires kb:write.",
		Annotations: &mcp.ToolAnnotations{Title: "Create KB space"},
	}, func(ctx context.Context, req *mcp.CallToolRequest, in struct {
		Name        string `json:"name"`
		Description string `json:"description,omitempty"`
		Private     bool   `json:"private,omitempty"`
	}) (*mcp.CallToolResult, okOut, error) {
		c, err := deps.caller(ctx, req)
		if err != nil {
			return nil, okOut{}, err
		}
		if _, err := deps.KB.UpsertSpace(c.Context(ctx), in.Name, in.Description, in.Private); err != nil {
			return toolErrorOut(errText(err)), okOut{}, nil
		}
		return nil, okOut{OK: true}, nil
	})

	mcp.AddTool(s, &mcp.Tool{
		Name: "kb_search",
		Description: "Search knowledge base articles: free-text q (FTS; with an AI provider " +
			"semantic=true ranks by meaning), optional space and ci filters. Staff also see " +
			"unpublished states. Requires kb:read.",
		Annotations: &mcp.ToolAnnotations{Title: "Search KB", ReadOnlyHint: true},
	}, func(ctx context.Context, req *mcp.CallToolRequest, in struct {
		Q        string `json:"q,omitempty"`
		Space    string `json:"space,omitempty"`
		CI       string `json:"ci,omitempty"`
		Semantic bool   `json:"semantic,omitempty"`
		Limit    int    `json:"limit,omitempty"`
		Offset   int    `json:"offset,omitempty" jsonschema:"rows to skip; pair with limit to page"`
	}) (*mcp.CallToolResult, kbSearchOut, error) {
		c, err := deps.caller(ctx, req)
		if err != nil {
			return nil, kbSearchOut{}, err
		}
		arts, total, err := deps.KB.Search(c.Context(ctx), kb.SearchFilter{
			Q: in.Q, Space: in.Space, CI: in.CI, Semantic: in.Semantic, Limit: in.Limit, Offst: in.Offset,
		})
		if err != nil {
			return toolErrorOut(errText(err)), kbSearchOut{}, nil
		}
		out := kbSearchOut{Total: total, Articles: []kbArticleView{}}
		for _, a := range arts {
			out.Articles = append(out.Articles, kbView(a, false))
		}
		return nil, out, nil
	})

	mcp.AddTool(s, &mcp.Tool{
		Name:        "kb_get",
		Description: "One article in full (markdown body, versions count, related CIs, stats). Records a view. Requires kb:read.",
		Annotations: &mcp.ToolAnnotations{Title: "Read KB article", ReadOnlyHint: true},
	}, func(ctx context.Context, req *mcp.CallToolRequest, in struct {
		Article string `json:"article" jsonschema:"KB- number, slug, or id"`
	}) (*mcp.CallToolResult, kbArticleOut, error) {
		c, err := deps.caller(ctx, req)
		if err != nil {
			return nil, kbArticleOut{}, err
		}
		a, err := deps.KB.Get(c.Context(ctx), in.Article)
		if err != nil {
			return toolErrorOut(errText(err)), kbArticleOut{}, nil
		}
		return nil, kbArticleOut{Article: kbView(a, true)}, nil
	})

	mcp.AddTool(s, &mcp.Tool{
		Name: "kb_upsert",
		Description: "Create (omit article) or edit (article=KB- ref) an article in review workflow. " +
			"cis are CI names; ticket_types list which kinds the article serves. Drafts need no approval to save; " +
			"publishing needs kb:publish via kb_publish. Requires kb:write.",
		Annotations: &mcp.ToolAnnotations{Title: "Write KB article"},
	}, func(ctx context.Context, req *mcp.CallToolRequest, in struct {
		Article     string   `json:"article,omitempty" jsonschema:"existing KB- ref to edit; empty creates"`
		Space       string   `json:"space,omitempty"`
		Title       string   `json:"title"`
		Body        string   `json:"body,omitempty"`
		CIs         []string `json:"cis,omitempty"`
		TicketTypes []string `json:"ticket_types,omitempty"`
		ChangeNote  string   `json:"change_note,omitempty"`
	}) (*mcp.CallToolResult, kbArticleOut, error) {
		c, err := deps.caller(ctx, req)
		if err != nil {
			return nil, kbArticleOut{}, err
		}
		input := kb.ArticleInput{Space: in.Space, Title: in.Title, Body: in.Body,
			CIs: in.CIs, TicketTypes: in.TicketTypes, ChangeNote: in.ChangeNote}
		var (
			a    repo.KBArticle
			err2 error
		)
		if strings.TrimSpace(in.Article) == "" {
			a, err2 = deps.KB.CreateArticle(c.Context(ctx), input)
		} else {
			a, err2 = deps.KB.UpdateArticle(c.Context(ctx), in.Article, input)
		}
		if err2 != nil {
			return toolErrorOut(errText(err2)), kbArticleOut{}, nil
		}
		return nil, kbArticleOut{Article: kbView(a, true)}, nil
	})

	mcp.AddTool(s, &mcp.Tool{
		Name: "kb_publish",
		Description: "Walk the review workflow: draft→in_review→approved→published→archived " +
			"(→draft sends it back for rework). approve/publish need kb:publish; submit needs kb:write. " +
			"Publishing makes the article searchable by everyone and queues it for embedding.",
		Annotations: &mcp.ToolAnnotations{Title: "Publish / move KB article"},
	}, func(ctx context.Context, req *mcp.CallToolRequest, in struct {
		Article string `json:"article"`
		To      string `json:"to" jsonschema:"in_review|approved|published|draft|archived"`
	}) (*mcp.CallToolResult, kbArticleOut, error) {
		c, err := deps.caller(ctx, req)
		if err != nil {
			return nil, kbArticleOut{}, err
		}
		a, err := deps.KB.Transition(c.Context(ctx), in.Article, in.To)
		if err != nil {
			return toolErrorOut(errText(err)), kbArticleOut{}, nil
		}
		return nil, kbArticleOut{Article: kbView(a, false)}, nil
	})

	mcp.AddTool(s, &mcp.Tool{
		Name: "kb_suggest",
		Description: "Articles that would solve this text (ticket title+description works). " +
			"Semantic ranking when configured, FTS otherwise. Requires kb:read.",
		Annotations: &mcp.ToolAnnotations{Title: "Suggest articles", ReadOnlyHint: true},
	}, func(ctx context.Context, req *mcp.CallToolRequest, in struct {
		Text  string `json:"text"`
		Limit int    `json:"limit,omitempty"`
	}) (*mcp.CallToolResult, kbSearchOut, error) {
		c, err := deps.caller(ctx, req)
		if err != nil {
			return nil, kbSearchOut{}, err
		}
		arts, err := deps.KB.SuggestForText(c.Context(ctx), in.Text, in.Limit)
		if err != nil {
			return toolErrorOut(errText(err)), kbSearchOut{}, nil
		}
		out := kbSearchOut{Total: len(arts), Articles: []kbArticleView{}}
		for _, a := range arts {
			out.Articles = append(out.Articles, kbView(a, false))
		}
		return nil, out, nil
	})
}

// --- views -------------------------------------------------------------------

type kbSearchOut struct {
	Articles []kbArticleView `json:"articles"`
	Total    int             `json:"total"`
}

type kbArticleView struct {
	Number      string   `json:"number"`
	Slug        string   `json:"slug"`
	Space       string   `json:"space,omitempty"`
	Title       string   `json:"title"`
	Body        string   `json:"body,omitempty"`
	State       string   `json:"state"`
	Version     int      `json:"version"`
	Author      string   `json:"author,omitempty"`
	Views       int      `json:"views"`
	HelpfulYes  int      `json:"helpful_yes"`
	HelpfulNo   int      `json:"helpful_no"`
	CIs         []string `json:"ci_ids"`
	TicketTypes []string `json:"ticket_types"`
	PublishedAt string   `json:"published_at,omitempty"`
	UpdatedAt   string   `json:"updated_at"`
}

type kbArticleOut struct {
	Article kbArticleView `json:"article"`
}

func kbView(a repo.KBArticle, withBody bool) kbArticleView {
	v := kbArticleView{
		Number: a.Number, Slug: a.Slug, Space: a.SpaceName, Title: a.Title,
		State: a.State, Version: a.Version, Author: a.Author,
		Views: a.Views, HelpfulYes: a.HelpfulYes, HelpfulNo: a.HelpfulNo,
		CIs: a.CIIDs, TicketTypes: a.TicketTypes, UpdatedAt: fmtTime(&a.UpdatedAt),
	}
	if v.CIs == nil {
		v.CIs = []string{}
	}
	if v.TicketTypes == nil {
		v.TicketTypes = []string{}
	}
	if withBody {
		v.Body = a.Body
	}
	if a.PublishedAt != nil {
		v.PublishedAt = fmtTime(a.PublishedAt)
	}
	return v
}
