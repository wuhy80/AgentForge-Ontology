package modelclient

import (
	"encoding/json"
	"strings"
)

func anthropicInput(input map[string]json.RawMessage) (map[string]json.RawMessage, error) {
	bad := func() (map[string]json.RawMessage, error) {
		return nil, failure(422, "invalid_model_request", "Anthropic兼容请求只支持文本对话及明确的生成参数")
	}
	for key := range input {
		switch key {
		case "model", "messages", "max_tokens", "temperature", "stream", "response_format":
		default:
			return bad()
		}
	}
	var messages []map[string]json.RawMessage
	if json.Unmarshal(input["messages"], &messages) != nil || len(messages) < 1 || len(messages) > 128 {
		return bad()
	}
	var system []string
	conversation := []map[string]string{}
	for _, message := range messages {
		if len(message) != 2 {
			return bad()
		}
		var role, content string
		if json.Unmarshal(message["role"], &role) != nil || json.Unmarshal(message["content"], &content) != nil || strings.TrimSpace(content) == "" {
			return bad()
		}
		switch role {
		case "system":
			system = append(system, content)
		case "user", "assistant":
			conversation = append(conversation, map[string]string{"role": role, "content": content})
		default:
			return bad()
		}
	}
	if len(conversation) == 0 {
		return bad()
	}
	maxTokens := 1024
	if value, ok := input["max_tokens"]; ok && (json.Unmarshal(value, &maxTokens) != nil || maxTokens < 1 || maxTokens > 65536) {
		return bad()
	}
	out := map[string]json.RawMessage{"model": input["model"], "stream": json.RawMessage("false")}
	out["messages"], _ = json.Marshal(conversation)
	out["max_tokens"], _ = json.Marshal(maxTokens)
	if len(system) > 0 {
		out["system"], _ = json.Marshal(strings.Join(system, "\n\n"))
	}
	if value, ok := input["temperature"]; ok {
		var temperature float64
		if json.Unmarshal(value, &temperature) != nil || temperature < 0 || temperature > 1 {
			return bad()
		}
		out["temperature"] = value
	}
	return out, nil
}

func anthropicOutput(raw []byte, model string) ([]byte, error) {
	bad := func() ([]byte, error) {
		return nil, failure(502, "invalid_model_response", "模型未返回完整文本回答，请重试或查看检索结果")
	}
	var envelope map[string]json.RawMessage
	if json.Unmarshal(raw, &envelope) != nil || envelope["tool_calls"] != nil || envelope["tool_use"] != nil {
		return bad()
	}
	var response struct {
		ID         string `json:"id"`
		Type       string `json:"type"`
		Role       string `json:"role"`
		StopReason string `json:"stop_reason"`
		Content    []struct {
			Type string  `json:"type"`
			Text *string `json:"text"`
		} `json:"content"`
	}
	if decodeOne(raw, &response) != nil || response.Type != "message" || response.Role != "assistant" || response.StopReason != "end_turn" || len(response.Content) == 0 {
		return bad()
	}
	var content strings.Builder
	for _, block := range response.Content {
		if block.Type != "text" || block.Text == nil {
			return bad()
		}
		content.WriteString(*block.Text)
	}
	if strings.TrimSpace(content.String()) == "" {
		return bad()
	}
	return json.Marshal(map[string]any{
		"id": response.ID, "object": "chat.completion", "model": model,
		"choices": []any{map[string]any{"index": 0, "finish_reason": "stop", "message": map[string]string{"role": "assistant", "content": content.String()}}},
	})
}
