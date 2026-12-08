// Package openai is an ai.Client for endpoints that speak OpenAI's chat
// completions: OpenAI itself, Ollama, and company gateways.
package openai

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"

	"github.com/suberahq/rida/internal/ai"
)

// Where each kind is when no base URL is given.
const (
	OpenAIURL = "https://api.openai.com/v1"
	OllamaURL = "http://localhost:11434/v1"
)

// maxBody caps how much of a reply is read.
const maxBody = 16 << 20

// Client calls /chat/completions.
type Client struct {
	http    *http.Client
	baseURL string
	key     string
	model   string
	name    string
}

// New returns a client for cfg. Ollama needs no key.
func New(cfg ai.Config, hc *http.Client) (*Client, error) {
	if hc == nil {
		hc = http.DefaultClient
	}
	c := &Client{http: hc, baseURL: strings.TrimRight(cfg.BaseURL, "/"), key: cfg.APIKey, model: cfg.Model}
	switch cfg.Kind {
	case ai.KindOpenAI:
		c.name = "OpenAI"
		if c.baseURL == "" {
			c.baseURL = OpenAIURL
		}
		if c.key == "" {
			return nil, errors.New("an OpenAI API key is needed")
		}
	case ai.KindOllama:
		c.name = "Ollama"
		if c.baseURL == "" {
			c.baseURL = OllamaURL
		}
	case ai.KindCompatible:
		c.name = "The endpoint"
		if c.baseURL == "" {
			return nil, errors.New("the endpoint's URL is needed")
		}
	default:
		return nil, ai.ErrUnknownKind
	}
	return c, nil
}

type wireCall struct {
	ID       string `json:"id"`
	Type     string `json:"type"`
	Function struct {
		Name      string `json:"name"`
		Arguments string `json:"arguments"`
	} `json:"function"`
}

type wireMessage struct {
	Role       string     `json:"role"`
	Content    *string    `json:"content"`
	ToolCalls  []wireCall `json:"tool_calls,omitempty"`
	ToolCallID string     `json:"tool_call_id,omitempty"`
}

type wireTool struct {
	Type     string `json:"type"`
	Function struct {
		Name        string         `json:"name"`
		Description string         `json:"description"`
		Parameters  map[string]any `json:"parameters"`
	} `json:"function"`
}

type wireRequest struct {
	Model    string        `json:"model"`
	Messages []wireMessage `json:"messages"`
	Tools    []wireTool    `json:"tools,omitempty"`
	Stream   bool          `json:"stream"`
}

type wireResponse struct {
	Choices []struct {
		Message      wireMessage `json:"message"`
		FinishReason string      `json:"finish_reason"`
	} `json:"choices"`
	Usage struct {
		PromptTokens     int `json:"prompt_tokens"`
		CompletionTokens int `json:"completion_tokens"`
	} `json:"usage"`
}

func text(s string) *string { return &s }

// Chat sends req and waits for the reply.
func (c *Client) Chat(ctx context.Context, req ai.Request) (ai.Response, error) {
	model := req.Model
	if model == "" {
		model = c.model
	}
	if model == "" {
		return ai.Response{}, errors.New("choose a model for this provider")
	}
	body := wireRequest{Model: model}
	if req.System != "" {
		body.Messages = append(body.Messages, wireMessage{Role: "system", Content: text(req.System)})
	}
	for _, m := range req.Messages {
		if m.Role == ai.RoleAssistant {
			w := wireMessage{Role: "assistant"}
			if m.Text != "" || len(m.ToolCalls) == 0 {
				w.Content = text(m.Text)
			}
			for _, call := range m.ToolCalls {
				var wc wireCall
				wc.ID, wc.Type = call.ID, "function"
				wc.Function.Name, wc.Function.Arguments = call.Name, string(call.Input)
				w.ToolCalls = append(w.ToolCalls, wc)
			}
			body.Messages = append(body.Messages, w)
			continue
		}
		for _, r := range m.ToolResults {
			content := r.Content
			if r.IsError {
				content = "Error: " + content
			}
			body.Messages = append(body.Messages, wireMessage{Role: "tool", ToolCallID: r.CallID, Content: text(content)})
		}
		if m.Text != "" {
			body.Messages = append(body.Messages, wireMessage{Role: "user", Content: text(m.Text)})
		}
	}
	for _, t := range req.Tools {
		var wt wireTool
		wt.Type = "function"
		wt.Function.Name, wt.Function.Description, wt.Function.Parameters = t.Name, t.Description, t.Schema
		body.Tools = append(body.Tools, wt)
	}
	var resp wireResponse
	if err := c.do(ctx, http.MethodPost, "/chat/completions", body, &resp); err != nil {
		return ai.Response{}, err
	}
	if len(resp.Choices) == 0 {
		return ai.Response{}, fmt.Errorf("%s sent no reply", c.name)
	}
	choice := resp.Choices[0]
	out := ai.Response{
		Message: ai.Message{Role: ai.RoleAssistant},
		Usage:   ai.Usage{InputTokens: resp.Usage.PromptTokens, OutputTokens: resp.Usage.CompletionTokens},
	}
	if choice.Message.Content != nil {
		out.Message.Text = *choice.Message.Content
	}
	for i, wc := range choice.Message.ToolCalls {
		id := wc.ID
		if id == "" {
			// Some local servers leave ids out; the turn still needs them.
			id = fmt.Sprintf("call_%d", i)
		}
		args := wc.Function.Arguments
		if strings.TrimSpace(args) == "" {
			args = "{}"
		}
		out.Message.ToolCalls = append(out.Message.ToolCalls, ai.ToolCall{ID: id, Name: wc.Function.Name, Input: json.RawMessage(args)})
	}
	switch {
	case len(out.Message.ToolCalls) > 0:
		out.Stop = ai.StopToolUse
	case choice.FinishReason == "length":
		out.Stop = ai.StopMaxTokens
	case choice.FinishReason == "content_filter":
		out.Stop = ai.StopRefusal
	default:
		out.Stop = ai.StopEnd
	}
	return out, nil
}

// Models lists the models the endpoint offers.
func (c *Client) Models(ctx context.Context) ([]string, error) {
	var resp struct {
		Data []struct {
			ID string `json:"id"`
		} `json:"data"`
	}
	if err := c.do(ctx, http.MethodGet, "/models", nil, &resp); err != nil {
		return nil, err
	}
	ids := make([]string, 0, len(resp.Data))
	for _, m := range resp.Data {
		ids = append(ids, m.ID)
	}
	return ids, nil
}

func (c *Client) do(ctx context.Context, method, path string, in, out any) error {
	var body io.Reader
	if in != nil {
		b, err := json.Marshal(in)
		if err != nil {
			return err
		}
		body = bytes.NewReader(b)
	}
	req, err := http.NewRequestWithContext(ctx, method, c.baseURL+path, body)
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	if c.key != "" {
		req.Header.Set("Authorization", "Bearer "+c.key)
	}
	resp, err := c.http.Do(req)
	if err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		return fmt.Errorf("could not reach %s at %s", strings.ToLower(c.name[:1])+c.name[1:], c.baseURL)
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(io.LimitReader(resp.Body, maxBody))
	if err != nil {
		return err
	}
	if resp.StatusCode/100 != 2 {
		return c.statusError(resp.StatusCode, data)
	}
	if err := json.Unmarshal(data, out); err != nil {
		return fmt.Errorf("%s sent a reply Rida could not read", c.name)
	}
	return nil
}

// statusError says what a failed status means, with the server's own
// message when it gives one.
func (c *Client) statusError(code int, data []byte) error {
	var e struct {
		Error struct {
			Message string `json:"message"`
		} `json:"error"`
	}
	msg := ""
	if json.Unmarshal(data, &e) == nil {
		msg = e.Error.Message
	}
	switch code {
	case http.StatusUnauthorized, http.StatusForbidden:
		return fmt.Errorf("%s refused the API key", c.name)
	case http.StatusTooManyRequests:
		return fmt.Errorf("%s is limiting requests; try again shortly", c.name)
	}
	if msg != "" {
		return fmt.Errorf("%s answered %d: %s", c.name, code, msg)
	}
	return fmt.Errorf("%s answered %d", c.name, code)
}
