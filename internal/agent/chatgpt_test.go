// powered by dsh - https://github.com/deepseek-ai/deepseek-harness

package agent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/lizhao903/pm-workspace/internal/domain"
)

type oauthTestTransport func(*http.Request) (*http.Response, error)

func (f oauthTestTransport) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestChatGPTResponsesOAuthAndToolTurn(t *testing.T) {
	var requests int
	var rejected string
	c := &chatGPTChat{
		providerID: "chatgpt",
		token: func(_ context.Context, id, prior string) (string, error) {
			if id != "chatgpt" {
				t.Fatalf("provider ID = %q", id)
			}
			if prior != "" {
				rejected = prior
			}
			if rejected != "" {
				return "renewed", nil
			}
			return "original", nil
		},
		client: &http.Client{Transport: oauthTestTransport(func(r *http.Request) (*http.Response, error) {
			requests++
			if r.URL.String() != chatGPTResponsesURL || r.Method != "POST" {
				t.Fatalf("request = %s %s", r.Method, r.URL)
			}
			if requests == 1 {
				return &http.Response{StatusCode: 401, Body: io.NopCloser(strings.NewReader(""))}, nil
			}
			if r.Header.Get("Authorization") != "Bearer renewed" {
				t.Fatal("request lacks refreshed ChatGPT token")
			}
			var body struct {
				Model  string
				Store  bool
				Stream bool
				Input  []map[string]any
				Tools  []map[string]any
			}
			if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
				t.Fatal(err)
			}
			if body.Model != "gpt-fake" || body.Store || !body.Stream || len(body.Tools) != 1 || body.Tools[0]["type"] != "namespace" {
				t.Fatalf("invalid Responses request: %+v", body)
			}
			if len(body.Input) < 2 || body.Input[0]["role"] != "developer" || body.Input[1]["role"] != domain.RoleUser {
				t.Fatalf("invalid message roles: %+v", body.Input)
			}
			if requests == 2 {
				return responseEvents(
					`{"type":"response.completed","response":{"output":[{"type":"reasoning","encrypted_content":"encrypted"},{"type":"function_call","namespace":"workbench","call_id":"call_1","name":"find_task","arguments":"{}"}]}}`,
				), nil
			}
			if len(body.Input) != 5 || body.Input[2]["type"] != "reasoning" || body.Input[3]["call_id"] != "call_1" ||
				body.Input[4]["type"] != "function_call_output" || body.Input[4]["output"] != "task found" {
				t.Fatalf("tool continuation input: %+v", body.Input)
			}
			return responseEvents(
				`{"type":"response.output_text.delta","delta":"found"}`,
				`{"type":"response.completed","response":{"output":[]}}`,
			), nil
		})},
	}
	req := Request{Model: "gpt-fake",
		Messages: []Message{{Role: RoleSystem, Content: "Follow the workbench instructions"}, {Role: domain.RoleUser, Content: "Find my task"}},
		Tools:    []ToolDef{{Name: "find_task", Parameters: map[string]any{"type": "object"}}},
	}
	var events []Event
	on := func(e Event) { events = append(events, e) }
	if err := c.Stream(context.Background(), req, on); err != nil {
		t.Fatal(err)
	}
	if requests != 2 || rejected != "original" || len(events) != 2 || events[1].Call.Name != "find_task" {
		t.Fatalf("tool turn = %v, %d requests", events, requests)
	}
	req.Messages = append(req.Messages,
		Message{Role: domain.RoleAssistant, Thinking: []json.RawMessage{events[0].Raw}, ToolCalls: []ToolCall{events[1].Call}},
		Message{Role: domain.RoleTool, ToolCallID: "call_1", Content: "task found"},
	)
	events = nil
	if err := c.Stream(context.Background(), req, on); err != nil {
		t.Fatal(err)
	}
	if len(events) != 1 || events[0].Text != "found" {
		t.Fatalf("text events = %v", events)
	}
}

func TestChatGPTResponsesUsageLimitAfterDelta(t *testing.T) {
	response := responseEvents(
		`{"type":"response.output_text.delta","delta":"partial"}`,
		`{"type":"response.failed","response":{"error":{"code":"subscription_sharing_usage_limit_exceeded"}}}`,
	)
	defer response.Body.Close()
	var events []Event
	err := readChatGPTStream(response.Body, func(e Event) { events = append(events, e) })
	if !errors.Is(err, errChatGPTUsageLimit) || len(events) != 1 || events[0].Text != "partial" {
		t.Fatalf("usage-limited stream = %v, %v", events, err)
	}
}

func responseEvents(events ...string) *http.Response {
	var body strings.Builder
	for _, e := range events {
		fmt.Fprintf(&body, "data: %s\n\n", e)
	}
	return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(body.String()))}
}
