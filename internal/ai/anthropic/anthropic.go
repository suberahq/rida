// Package anthropic is an ai.Client for Anthropic's Claude models, through
// Anthropic's Go SDK.
package anthropic

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"

	sdk "github.com/anthropics/anthropic-sdk-go/v2"
	"github.com/anthropics/anthropic-sdk-go/v2/option"

	"github.com/suberahq/rida/internal/ai"
)

// DefaultModel is used when the provider names none.
const DefaultModel = "claude-opus-5-5"

// defaultMaxTokens caps a reply when the request does not.
const defaultMaxTokens = 16000

// Client calls the Messages API.
type Client struct {
	api   sdk.Client
	model string
}

// New returns a client for cfg. An empty BaseURL means Anthropic's API.
func New(cfg ai.Config, opts ...option.RequestOption) (*Client, error) {
	if cfg.APIKey == "" {
		return nil, errors.New("an Anthropic API key is needed")
	}
	o := []option.RequestOption{option.WithAPIKey(cfg.APIKey)}
	if cfg.BaseURL != "" {
		o = append(o, option.WithBaseURL(cfg.BaseURL))
	}
	model := cfg.Model
	if model == "" {
		model = DefaultModel
	}
	return &Client{api: sdk.NewClient(append(o, opts...)...), model: model}, nil
}

// Chat sends req. A request the model declines is answered by Anthropic's
// fallback model, when one is offered for it, within the same call.
func (c *Client) Chat(ctx context.Context, req ai.Request) (ai.Response, error) {
	model := req.Model
	if model == "" {
		model = c.model
	}
	maxTokens := req.MaxTokens
	if maxTokens == 0 {
		maxTokens = defaultMaxTokens
	}
	params := sdk.BetaMessageNewParams{
		Model:        model,
		MaxTokens:    int64(maxTokens),
		Messages:     messages(req.Messages),
		Tools:        tools(req.Tools),
		OutputConfig: sdk.BetaOutputConfigParam{Effort: sdk.BetaOutputConfigEffortMedium},
		// The same tools, system prompt and earlier turns go with every
		// step of a task, so caching them saves most of each request.
		CacheControl: sdk.NewBetaCacheControlEphemeralParam(),
		Betas:        []sdk.AnthropicBeta{sdk.AnthropicBetaServerSideFallback2026_07_01},
		Fallbacks:    sdk.BetaFallbacksParamOfDefault(),
	}
	if req.System != "" {
		params.System = []sdk.BetaTextBlockParam{{Text: req.System}}
	}
	resp, err := c.api.Beta.Messages.New(ctx, params)
	if err != nil {
		return ai.Response{}, explain(err)
	}
	out := ai.Response{
		Message: ai.Message{Role: ai.RoleAssistant, Native: resp.ToParam()},
		Usage:   ai.Usage{InputTokens: int(resp.Usage.InputTokens), OutputTokens: int(resp.Usage.OutputTokens)},
	}
	for _, block := range resp.Content {
		switch b := block.AsAny().(type) {
		case sdk.BetaTextBlock:
			out.Message.Text += b.Text
		case sdk.BetaToolUseBlock:
			out.Message.ToolCalls = append(out.Message.ToolCalls, ai.ToolCall{
				ID: b.ID, Name: b.Name, Input: json.RawMessage(b.JSON.Input.Raw()),
			})
		}
	}
	switch resp.StopReason {
	case sdk.BetaStopReasonToolUse:
		out.Stop = ai.StopToolUse
	case sdk.BetaStopReasonMaxTokens:
		out.Stop = ai.StopMaxTokens
	case sdk.BetaStopReasonRefusal:
		out.Stop = ai.StopRefusal
	default:
		out.Stop = ai.StopEnd
	}
	return out, nil
}

// Models lists the models the key may use.
func (c *Client) Models(ctx context.Context) ([]string, error) {
	var ids []string
	pager := c.api.Models.ListAutoPaging(ctx, sdk.ModelListParams{})
	for pager.Next() {
		ids = append(ids, pager.Current().ID)
	}
	if err := pager.Err(); err != nil {
		return nil, explain(err)
	}
	return ids, nil
}

func messages(in []ai.Message) []sdk.BetaMessageParam {
	out := make([]sdk.BetaMessageParam, 0, len(in))
	for _, m := range in {
		if m.Role == ai.RoleAssistant {
			if native, ok := m.Native.(sdk.BetaMessageParam); ok {
				out = append(out, native)
				continue
			}
			var blocks []sdk.BetaContentBlockParamUnion
			if m.Text != "" {
				blocks = append(blocks, sdk.NewBetaTextBlock(m.Text))
			}
			for _, call := range m.ToolCalls {
				blocks = append(blocks, sdk.NewBetaToolUseBlock(call.ID, call.Input, call.Name))
			}
			out = append(out, sdk.BetaMessageParam{OfAssistant: &sdk.BetaAssistantMessageParam{Content: blocks}})
			continue
		}
		var blocks []sdk.BetaContentBlockParamUnion
		for _, r := range m.ToolResults {
			blocks = append(blocks, sdk.NewBetaToolResultBlock(r.CallID, r.Content, r.IsError))
		}
		if m.Text != "" {
			blocks = append(blocks, sdk.NewBetaTextBlock(m.Text))
		}
		out = append(out, sdk.NewBetaUserMessage(blocks...))
	}
	return out
}

func tools(in []ai.Tool) []sdk.BetaToolUnionParam {
	out := make([]sdk.BetaToolUnionParam, 0, len(in))
	for _, t := range in {
		schema := sdk.BetaToolInputSchemaParam{Properties: t.Schema["properties"]}
		if req, ok := t.Schema["required"].([]string); ok {
			schema.Required = req
		}
		tool := sdk.BetaToolParam{Name: t.Name, Description: sdk.String(t.Description), InputSchema: schema}
		out = append(out, sdk.BetaToolUnionParam{OfTool: &tool})
	}
	return out
}

// explain turns an API error into a sentence without the request in it.
func explain(err error) error {
	var apiErr *sdk.Error
	if !errors.As(err, &apiErr) {
		return err
	}
	switch apiErr.StatusCode {
	case http.StatusUnauthorized, http.StatusForbidden:
		return errors.New("Anthropic refused the API key")
	case http.StatusNotFound:
		return errors.New("Anthropic does not offer this model to this key")
	case http.StatusTooManyRequests:
		return errors.New("Anthropic is limiting requests from this key; try again shortly")
	default:
		return fmt.Errorf("Anthropic answered %d: %w", apiErr.StatusCode, err)
	}
}
