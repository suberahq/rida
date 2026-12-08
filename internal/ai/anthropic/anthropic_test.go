package anthropic

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/anthropics/anthropic-sdk-go/v2/option"

	"github.com/suberahq/rida/internal/ai"
)

func TestChatSendsToolsAndReadsToolUse(t *testing.T) {
	var sent map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		_ = json.Unmarshal(b, &sent)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"id":"msg_1","type":"message","role":"assistant","model":"claude-opus-5-5",
			"content":[{"type":"text","text":"Checking."},{"type":"tool_use","id":"tu_1","name":"describe","input":{"tables":["orders"]}}],
			"stop_reason":"tool_use","usage":{"input_tokens":300,"output_tokens":20}}`))
	}))
	defer srv.Close()

	c, err := New(ai.Config{Kind: ai.KindAnthropic, APIKey: "k", BaseURL: srv.URL}, option.WithMaxRetries(0))
	if err != nil {
		t.Fatal(err)
	}
	resp, err := c.Chat(context.Background(), ai.Request{
		System:   "be brief",
		Messages: []ai.Message{{Role: ai.RoleUser, Text: "why?"}},
		Tools: []ai.Tool{{Name: "describe", Description: "d", Schema: map[string]any{
			"type": "object", "properties": map[string]any{"tables": map[string]any{"type": "array"}}, "required": []string{"tables"},
		}}},
	})
	if err != nil {
		t.Fatal(err)
	}
	if sent["model"] != DefaultModel || sent["fallbacks"] != "default" || len(sent["tools"].([]any)) != 1 {
		t.Errorf("sent %v", sent)
	}
	if resp.Stop != ai.StopToolUse || resp.Message.Text != "Checking." || len(resp.Message.ToolCalls) != 1 ||
		!strings.Contains(string(resp.Message.ToolCalls[0].Input), "orders") || resp.Usage.InputTokens != 300 || resp.Message.Native == nil {
		t.Errorf("reply %+v", resp)
	}

	// The assistant turn goes back as Anthropic wrote it.
	if _, err := c.Chat(context.Background(), ai.Request{Messages: []ai.Message{
		{Role: ai.RoleUser, Text: "why?"}, resp.Message,
		{Role: ai.RoleUser, ToolResults: []ai.ToolResult{{CallID: "tu_1", Content: "orders(id int)"}}},
	}}); err != nil {
		t.Fatal(err)
	}
	msgs := sent["messages"].([]any)
	if len(msgs) != 3 || !strings.Contains(mustJSON(msgs[1]), `"tu_1"`) || !strings.Contains(mustJSON(msgs[2]), `"tool_result"`) {
		t.Errorf("history %s", mustJSON(msgs))
	}
}

func TestRefusedKey(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusUnauthorized)
		_, _ = w.Write([]byte(`{"type":"error","error":{"type":"authentication_error","message":"invalid x-api-key"}}`))
	}))
	defer srv.Close()
	c, _ := New(ai.Config{APIKey: "k", BaseURL: srv.URL}, option.WithMaxRetries(0))
	if _, err := c.Models(context.Background()); err == nil || err.Error() != "Anthropic refused the API key" {
		t.Errorf("err = %v", err)
	}
}

func mustJSON(v any) string {
	b, _ := json.Marshal(v)
	return string(b)
}
