package openai

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/suberahq/rida/internal/ai"
)

func TestChatRoundTripsToolCalls(t *testing.T) {
	var got wireRequest
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/chat/completions" || r.Header.Get("Authorization") != "Bearer k" {
			t.Errorf("request %s, auth %q", r.URL.Path, r.Header.Get("Authorization"))
		}
		_ = json.NewDecoder(r.Body).Decode(&got)
		_, _ = w.Write([]byte(`{"choices":[{"message":{"role":"assistant","content":null,"tool_calls":[{"id":"c2","type":"function","function":{"name":"describe","arguments":"{\"tables\":[\"orders\"]}"}}]},"finish_reason":"tool_calls"}],"usage":{"prompt_tokens":120,"completion_tokens":9}}`))
	}))
	defer srv.Close()

	c, err := New(ai.Config{Kind: ai.KindCompatible, BaseURL: srv.URL + "/v1/", APIKey: "k", Model: "m"}, srv.Client())
	if err != nil {
		t.Fatal(err)
	}
	resp, err := c.Chat(context.Background(), ai.Request{
		System: "be brief",
		Messages: []ai.Message{
			{Role: ai.RoleUser, Text: "why?"},
			{Role: ai.RoleAssistant, ToolCalls: []ai.ToolCall{{ID: "c1", Name: "list_tables", Input: json.RawMessage(`{}`)}}},
			{Role: ai.RoleUser, ToolResults: []ai.ToolResult{{CallID: "c1", Content: "orders"}}},
		},
		Tools: []ai.Tool{{Name: "describe", Description: "d", Schema: map[string]any{"type": "object"}}},
	})
	if err != nil {
		t.Fatal(err)
	}
	roles := []string{}
	for _, m := range got.Messages {
		roles = append(roles, m.Role)
	}
	if strings.Join(roles, ",") != "system,user,assistant,tool" || got.Messages[3].ToolCallID != "c1" || got.Model != "m" || len(got.Tools) != 1 {
		t.Errorf("sent %+v", got)
	}
	if resp.Stop != ai.StopToolUse || len(resp.Message.ToolCalls) != 1 || resp.Message.ToolCalls[0].Name != "describe" ||
		string(resp.Message.ToolCalls[0].Input) != `{"tables":["orders"]}` || resp.Usage.InputTokens != 120 {
		t.Errorf("reply %+v", resp)
	}
}

func TestStatusErrors(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusUnauthorized)
		_, _ = w.Write([]byte(`{"error":{"message":"bad key sk-123"}}`))
	}))
	defer srv.Close()
	c, _ := New(ai.Config{Kind: ai.KindOpenAI, BaseURL: srv.URL, APIKey: "sk-123"}, srv.Client())
	_, err := c.Models(context.Background())
	if err == nil || err.Error() != "OpenAI refused the API key" {
		t.Errorf("err = %v", err)
	}
	if _, err := New(ai.Config{Kind: ai.KindOpenAI}, nil); err == nil {
		t.Error("OpenAI without a key")
	}
}
