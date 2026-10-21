// Package ai is quikticket's AI layer: an OpenAI-compatible provider client
// (embeddings + chat) plus the engines built on top — semantic search, triage
// suggestions, dedupe hints and summarization. Every engine has a real
// keyword/trigram fallback so the product never requires an LLM: the plan's
// acceptance line "semantic search returns correct articles with no LLM key
// present" is a first-class path, not a stub.
package ai

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/shaneburrell/quikticket/internal/config"
)

// Provider talks to an OpenAI-compatible endpoint. Only the two shapes
// quikticket needs are implemented: embeddings and single-turn chat.
type Provider interface {
	// Embed returns one vector per input text, order preserved.
	Embed(ctx context.Context, texts []string) ([][]float32, error)
	// Chat completes one system+user exchange; temperature is left to the server.
	Chat(ctx context.Context, system, user string) (string, error)
	// EmbedModel / ChatModel identify the pinned models for hash scoping + logs.
	EmbedModel() string
	ChatModel() string
}

// NewProvider builds the HTTP provider from config. Returns nil when the LLM
// is not configured — services must treat a nil provider as "keyword world".
func NewProvider(cfg *config.Config) Provider {
	if !cfg.LLM.Enabled {
		return nil
	}
	return &openAI{
		base:   strings.TrimRight(cfg.LLM.BaseURL, "/"),
		key:    cfg.LLM.APIKey,
		chat:   cfg.LLM.Model,
		embed:  cfg.LLM.EmbedModel,
		client: &http.Client{Timeout: 90 * time.Second},
	}
}

type openAI struct {
	base, key, chat, embed string
	client                 *http.Client
}

func (p *openAI) EmbedModel() string { return p.embed }
func (p *openAI) ChatModel() string  { return p.chat }

func (p *openAI) post(ctx context.Context, path string, body, out any) error {
	raw, err := json.Marshal(body)
	if err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, p.base+path, bytes.NewReader(raw))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	if p.key != "" {
		req.Header.Set("Authorization", "Bearer "+p.key)
	}
	res, err := p.client.Do(req)
	if err != nil {
		return fmt.Errorf("ai provider: %s: %w", path, err)
	}
	defer res.Body.Close()
	text, _ := io.ReadAll(io.LimitReader(res.Body, 8<<20))
	if res.StatusCode/100 != 2 {
		return fmt.Errorf("ai provider: %s: HTTP %d: %s", path, res.StatusCode, truncate(string(text), 300))
	}
	return json.Unmarshal(text, out)
}

func (p *openAI) Embed(ctx context.Context, texts []string) ([][]float32, error) {
	var res struct {
		Data []struct {
			Embedding []float32 `json:"embedding"`
			Index     int       `json:"index"`
		} `json:"data"`
	}
	if err := p.post(ctx, "/embeddings", map[string]any{
		"model": p.embed, "input": texts, "dimensions": 1536,
	}, &res); err != nil {
		return nil, err
	}
	out := make([][]float32, len(texts))
	for _, d := range res.Data {
		if d.Index < len(out) {
			out[d.Index] = d.Embedding
		}
	}
	for i, v := range out {
		if len(v) == 0 {
			return nil, fmt.Errorf("ai provider: missing embedding for input %d", i)
		}
	}
	return out, nil
}

func (p *openAI) Chat(ctx context.Context, system, user string) (string, error) {
	var res struct {
		Choices []struct {
			Message struct {
				Content string `json:"content"`
			} `json:"message"`
		} `json:"choices"`
	}
	if err := p.post(ctx, "/chat/completions", map[string]any{
		"model": p.chat,
		"messages": []map[string]string{
			{"role": "system", "content": system},
			{"role": "user", "content": user},
		},
	}, &res); err != nil {
		return "", err
	}
	if len(res.Choices) == 0 {
		return "", fmt.Errorf("ai provider: empty chat completion")
	}
	return res.Choices[0].Message.Content, nil
}

func truncate(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[:n] + "…"
}
