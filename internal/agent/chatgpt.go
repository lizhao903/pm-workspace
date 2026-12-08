// powered by dsh - https://github.com/deepseek-ai/deepseek-harness

package agent

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"

	"github.com/lizhao903/pm-workspace/internal/domain"
)

const chatGPTResponsesURL = "https://api.openai.com/v1/responses"
const workbenchToolNamespace = "workbench"

type ChatGPTToken func(ctx context.Context, providerID, rejectedToken string) (string, error)

type chatGPTChat struct {
	providerID string
	token      ChatGPTToken
	client     *http.Client
}

var chatGPTStreamClient = &http.Client{
	Transport:     streamClient.Transport,
	CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
}

func NewChatGPT(providerID string, token ChatGPTToken) Chat {
	return &chatGPTChat{providerID: providerID, token: token, client: chatGPTStreamClient}
}

func (c *chatGPTChat) Stream(ctx context.Context, req Request, on func(Event)) error {
	body := map[string]any{
		"model": req.Model, "input": chatGPTInput(req.Messages), "stream": true, "store": false,
	}
	if len(req.Tools) > 0 {
		functions := make([]map[string]any, 0, len(req.Tools))
		for _, tool := range req.Tools {
			functions = append(functions, map[string]any{
				"type": "function", "name": tool.Name, "description": tool.Description,
				"parameters": tool.Parameters, "strict": false,
			})
		}
		body["tools"] = []map[string]any{{
			"type": "namespace", "name": workbenchToolNamespace, "description": "工作台 Agent 工具", "tools": functions,
		}}
	}

	level := thinkingLevel(req.Thinking)
	var effort []bodyPatch
	switch level {
	case domain.ThinkingOff:
		effort = []bodyPatch{{"reasoning": map[string]string{"effort": "none"}}}
	case domain.ThinkingLow, domain.ThinkingMedium, domain.ThinkingHigh:
		effort = []bodyPatch{{"reasoning": map[string]string{"effort": level}}}
	}
	return streamThinking(domain.ProviderChatGPT, req.Model, level, body, effort,
		func(body map[string]any, on func(Event)) error { return c.post(ctx, body, on) }, on)
}

func chatGPTInput(messages []Message) []any {
	input := make([]any, 0, len(messages))
	for _, m := range messages {
		if m.Role == domain.RoleTool {
			input = append(input, map[string]any{
				"type": "function_call_output", "call_id": m.ToolCallID, "output": m.Content,
			})
			continue
		}
		for _, item := range m.Thinking {
			if isChatGPTReasoning(item) {
				input = append(input, item)
			}
		}
		if m.Content != "" || len(m.ToolCalls) == 0 {
			role := m.Role
			if role == RoleSystem {
				role = "developer"
			}
			input = append(input, map[string]any{"role": role, "content": m.Content})
		}
		for _, call := range m.ToolCalls {
			input = append(input, map[string]any{
				"type": "function_call", "call_id": call.ID, "name": call.Name, "namespace": workbenchToolNamespace, "arguments": call.Args,
			})
		}
	}
	return input
}

var errChatGPTUnauthorized = errors.New("ChatGPT 登录已失效，请在模型服务商中重新登录")

func (c *chatGPTChat) post(ctx context.Context, body map[string]any, on func(Event)) error {
	if c.token == nil {
		return errChatGPTUnauthorized
	}
	data, err := json.Marshal(body)
	if err != nil {
		return fmt.Errorf("编码 ChatGPT 请求失败: %w", err)
	}
	token, err := c.token(ctx, c.providerID, "")
	if err != nil {
		return err
	}
	err = c.send(ctx, data, token, on)
	if !errors.Is(err, errChatGPTUnauthorized) {
		return err
	}
	token, err = c.token(ctx, c.providerID, token)
	if err != nil {
		return err
	}
	return c.send(ctx, data, token, on)
}

func (c *chatGPTChat) send(ctx context.Context, payload []byte, token string, on func(Event)) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, chatGPTResponsesURL, bytes.NewReader(payload))
	if err != nil {
		return errors.New("无法发起 ChatGPT 模型请求")
	}
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Accept", "text/event-stream")
	req.Header.Set("Content-Type", "application/json")
	resp, err := c.client.Do(req)
	if err != nil {
		return transportError(ctx, err)
	}
	defer resp.Body.Close()
	switch resp.StatusCode {
	case http.StatusOK:
		return readChatGPTStream(resp.Body, on)
	case http.StatusUnauthorized:
		return errChatGPTUnauthorized
	case http.StatusPaymentRequired, http.StatusTooManyRequests:
		return errChatGPTUsageLimit
	case http.StatusForbidden:
		return fmt.Errorf("ChatGPT 账号或工作区未开放此模型或功能")
	case http.StatusNotFound:
		return fmt.Errorf("当前 ChatGPT 账号不能使用该模型，请测试连接并选择可用模型")
	default:
		return upstreamError(resp.StatusCode)
	}
}

type chatGPTOutputItem struct {
	Type      string
	CallID    string `json:"call_id"`
	Name      string
	Namespace string
	Arguments string
}

var errChatGPTUsageLimit = errors.New("ChatGPT 订阅用量或请求频率已达限制，请查看 ChatGPT 用量")

func readChatGPTStream(body io.Reader, on func(Event)) error {
	sc := bufio.NewScanner(body)
	sc.Buffer(make([]byte, 0, 64<<10), 4<<20)
	var data strings.Builder
	for sc.Scan() {
		line := sc.Text()
		if field, value, ok := strings.Cut(line, ":"); ok && field == "data" {
			if data.Len() > 0 {
				data.WriteByte('\n')
			}
			data.WriteString(strings.TrimPrefix(value, " "))
		}
		if line != "" || data.Len() == 0 {
			continue
		}
		done, err := chatGPTEvent(data.String(), on)
		if done || err != nil {
			return err
		}
		data.Reset()
	}
	if err := sc.Err(); err != nil {
		return errors.New("读取 ChatGPT 回复时连接中断")
	}
	if data.Len() > 0 {
		if done, err := chatGPTEvent(data.String(), on); done || err != nil {
			return err
		}
	}
	return errors.New("ChatGPT 回复流提前结束")
}

func chatGPTEvent(data string, on func(Event)) (bool, error) {
	if data == "[DONE]" {
		return false, nil
	}
	var e struct {
		Type     string
		Delta    string
		Code     string
		Response struct {
			Output []json.RawMessage
			Error  struct{ Code string }
		}
	}
	if json.Unmarshal([]byte(data), &e) != nil {
		return false, errors.New("ChatGPT 返回了无法解析的流式事件")
	}
	switch e.Type {
	case "response.output_text.delta", "response.refusal.delta":
		if e.Delta != "" {
			on(Event{Kind: EventDelta, Text: e.Delta})
		}
	case "response.completed":
		for _, raw := range e.Response.Output {
			if isChatGPTReasoning(raw) {
				on(Event{Kind: EventThinkingBlock, Raw: raw})
				continue
			}
			var item chatGPTOutputItem
			if err := json.Unmarshal(raw, &item); err != nil {
				return false, errors.New("ChatGPT 返回了无法解析的输出")
			}
			if item.Type == "function_call" && item.CallID != "" && item.Name != "" &&
				(item.Namespace == "" || item.Namespace == workbenchToolNamespace) {
				on(Event{Kind: EventToolCall, Call: ToolCall{
					ID: item.CallID, Name: strings.TrimPrefix(item.Name, workbenchToolNamespace+"."), Args: item.Arguments,
				}})
			}
		}
		return true, nil
	case "response.failed", "response.incomplete", "error":
		code := e.Code
		if code == "" {
			code = e.Response.Error.Code
		}
		// After a stream starts, report the failure without automatically replaying any text or tool calls.
		switch code {
		case "subscription_sharing_usage_limit_exceeded":
			return false, errChatGPTUsageLimit
		case "subscription_sharing_usage_unavailable", "subscription_sharing_user_unavailable":
			return false, errors.New("暂时无法确认 ChatGPT 订阅用量或账号状态，请稍后重试")
		default:
			return false, errors.New("ChatGPT 未能完成回复，请稍后重试")
		}
	}
	return false, nil
}

// Stateless Responses calls can continue reasoning around the Agent's tool turns.
func isChatGPTReasoning(item json.RawMessage) bool {
	var reasoning struct {
		Type             string
		EncryptedContent string `json:"encrypted_content"`
	}
	return json.Unmarshal(item, &reasoning) == nil && reasoning.Type == "reasoning" && reasoning.EncryptedContent != ""
}
