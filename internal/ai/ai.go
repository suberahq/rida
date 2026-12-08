// Package ai is Rida's interface to language models. A provider (Anthropic,
// an OpenAI-compatible endpoint, a model on this computer) implements
// Client; the rest of Rida speaks only these types, so another provider or
// SDK can be added without changing it.
package ai

import (
	"context"
	"encoding/json"
	"errors"
)

// Role is who wrote a message.
type Role string

const (
	RoleUser      Role = "user"
	RoleAssistant Role = "assistant"
)

// ToolCall is the model asking to run a tool.
type ToolCall struct {
	ID    string          `json:"id"`
	Name  string          `json:"name"`
	Input json.RawMessage `json:"input"`
}

// ToolResult answers a ToolCall.
type ToolResult struct {
	CallID  string `json:"callId"`
	Content string `json:"content"`
	IsError bool   `json:"isError"`
}

// Message is one turn. A user turn has Text or ToolResults; an assistant
// turn has Text and ToolCalls.
type Message struct {
	Role        Role         `json:"role"`
	Text        string       `json:"text,omitempty"`
	ToolCalls   []ToolCall   `json:"toolCalls,omitempty"`
	ToolResults []ToolResult `json:"toolResults,omitempty"`
	// Native is the provider's own form of an assistant turn, sent back
	// unchanged to the provider that wrote it: some models need to see
	// their earlier reasoning again. Other providers ignore it.
	Native any `json:"-"`
}

// Tool is a function the model may call. Schema is a JSON Schema object
// for its input.
type Tool struct {
	Name        string         `json:"name"`
	Description string         `json:"description"`
	Schema      map[string]any `json:"schema"`
}

// Request is one call to a model.
type Request struct {
	Model    string
	System   string
	Messages []Message
	Tools    []Tool
	// MaxTokens caps the reply; zero leaves it to the provider.
	MaxTokens int
}

// Stop is why the model stopped.
type Stop string

const (
	StopEnd       Stop = "end"
	StopToolUse   Stop = "toolUse"
	StopMaxTokens Stop = "maxTokens"
	// StopRefusal means the provider declined to answer.
	StopRefusal Stop = "refusal"
)

// Usage is what a call cost, in tokens.
type Usage struct {
	InputTokens  int `json:"inputTokens"`
	OutputTokens int `json:"outputTokens"`
}

// Response is the model's reply.
type Response struct {
	Message Message
	Stop    Stop
	Usage   Usage
}

// Client talks to one provider.
type Client interface {
	// Chat sends a request and waits for the whole reply.
	Chat(ctx context.Context, req Request) (Response, error)
	// Models lists the models the provider offers; it doubles as a check
	// that the provider can be reached with the key given.
	Models(ctx context.Context) ([]string, error)
}

// Kind is a provider's protocol and where it runs.
type Kind string

const (
	KindAnthropic Kind = "anthropic"
	KindOpenAI    Kind = "openai"
	// KindOllama is Ollama, usually on this computer.
	KindOllama Kind = "ollama"
	// KindCompatible is any endpoint speaking OpenAI's chat completions,
	// such as a company gateway.
	KindCompatible Kind = "compatible"
)

// Config says how to reach a provider.
type Config struct {
	Kind    Kind
	BaseURL string
	APIKey  string
	Model   string
}

// ErrUnknownKind is returned for a provider kind Rida has no client for.
var ErrUnknownKind = errors.New("no client for this kind of provider")
