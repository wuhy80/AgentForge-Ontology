// Package modelclient adapts explicitly configured chat and embedding services.
// It owns no user identity, credentials store, conversation, or model actions.
package modelclient

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"net/url"
	"strings"
	"time"
	"unicode"
)

const (
	OpenAICompatible    = "openai-compatible"
	AnthropicCompatible = "anthropic-compatible"
	DeepSeek            = "deepseek"
	OpenCodeGo          = "opencode-go"
	MaxRequestBytes     = 1 << 20
	MaxResponseBytes    = 8 << 20
	MaxDuration         = 25 * time.Second
)

type Config struct {
	Provider string
	BaseURL  string
	Model    string
	APIKey   string
	Revision string
}

// Error is safe for a public response. It never includes service addresses,
// upstream bodies, keys, request input, or the underlying transport error.
type Error struct {
	Status  int
	Code    string
	Message string
}

func (e *Error) Error() string { return e.Message }
func failure(status int, code, message string) error {
	return &Error{Status: status, Code: code, Message: message}
}

func hasControl(value string) bool {
	return strings.IndexFunc(value, unicode.IsControl) >= 0
}

func resolved(config Config, purpose string) (Config, error) {
	bad := func() (Config, error) {
		return Config{}, failure(422, "invalid_model_config", "模型提供商、服务地址或模型配置无效")
	}
	if config.Provider == "" {
		config.Provider = OpenAICompatible
	}
	switch config.Provider {
	case DeepSeek:
		if config.BaseURL == "" {
			config.BaseURL = "https://api.deepseek.com"
		}
	case OpenCodeGo:
		if config.BaseURL == "" {
			config.BaseURL = "https://opencode.ai/inference/go/openai/v1"
		}
	case OpenAICompatible, AnthropicCompatible:
	default:
		return bad()
	}
	if purpose != "chat" && purpose != "embedding" {
		return bad()
	}
	if config.Model == "" || len(config.Model) > 128 || strings.TrimSpace(config.Model) != config.Model || hasControl(config.Model) ||
		len(config.Revision) > 128 || hasControl(config.Revision) || len(config.APIKey) > 8192 || hasControl(config.APIKey) || strings.TrimSpace(config.APIKey) != config.APIKey ||
		len(config.BaseURL) > 2048 || hasControl(config.BaseURL) || strings.TrimSpace(config.BaseURL) != config.BaseURL {
		return bad()
	}
	u, err := url.Parse(config.BaseURL)
	if err != nil || u.Host == "" || u.Hostname() == "" || u.User != nil || u.RawQuery != "" || u.ForceQuery || strings.Contains(config.BaseURL, "#") || u.Opaque != "" || u.RawPath != "" {
		return bad()
	}
	loopback := strings.EqualFold(u.Hostname(), "localhost")
	if ip := net.ParseIP(u.Hostname()); ip != nil {
		loopback = ip.IsLoopback()
	}
	if u.Scheme != "https" && !(u.Scheme == "http" && loopback) {
		return bad()
	}
	config.BaseURL = strings.TrimRight(config.BaseURL, "/")
	// Preserve the previously supported custom OpenAI URL for this exact
	// OpenCode endpoint. No other external host receives provider-specific headers.
	if config.Provider == OpenAICompatible && strings.EqualFold(u.Host, "opencode.ai") && u.Scheme == "https" && strings.TrimRight(u.Path, "/") == "/inference/go/openai/v1" {
		config.Provider = OpenCodeGo
	}
	if purpose == "embedding" && config.Provider != OpenAICompatible {
		return Config{}, failure(422, "model_purpose_unsupported", "当前模型提供商仅支持对话，请为向量配置OpenAI兼容嵌入服务")
	}
	return config, nil
}

// Validate checks trusted operator configuration without making a request.
// Supported purposes are chat and embedding; the latter is intentionally
// restricted to an explicitly configured OpenAI-compatible embedding service.
func Validate(config Config, purpose string) error { _, err := resolved(config, purpose); return err }

func decodeOne(raw []byte, output any) error {
	if output == nil {
		return failure(502, "invalid_model_response", "模型服务响应格式无效")
	}
	var object map[string]json.RawMessage
	if json.Unmarshal(raw, &object) != nil || object == nil || object["error"] != nil {
		return failure(502, "invalid_model_response", "模型服务响应格式无效")
	}
	decoder := json.NewDecoder(bytes.NewReader(raw))
	if decoder.Decode(output) != nil || decoder.Decode(new(any)) != io.EOF {
		return failure(502, "invalid_model_response", "模型服务响应无效或包含额外内容")
	}
	return nil
}

// JSON accepts standard OpenAI-compatible input/output for precisely two paths.
// Anthropic messages are adapted internally. The selected operator model is
// authoritative, and caller-owned input/client are never modified.
func JSON(ctx context.Context, httpClient *http.Client, config Config, path string, input, output any) error {
	purpose := "chat"
	if path == "/embeddings" {
		purpose = "embedding"
	} else if path != "/chat/completions" {
		return failure(422, "invalid_model_path", "模型请求路径不受支持")
	}
	config, err := resolved(config, purpose)
	if err != nil {
		return err
	}
	raw, err := json.Marshal(input)
	if err != nil || len(raw) > MaxRequestBytes {
		return failure(422, "model_request_budget", "模型输入格式无效或超过预算")
	}
	var body map[string]json.RawMessage
	if json.Unmarshal(raw, &body) != nil || body == nil {
		return failure(422, "invalid_model_request", "模型输入必须为JSON对象")
	}
	body["model"], _ = json.Marshal(config.Model)
	if purpose == "chat" {
		if value, ok := body["stream"]; ok && string(value) != "false" {
			return failure(422, "invalid_model_request", "模型请求仅支持完整非流式响应")
		}
		body["stream"] = json.RawMessage("false")
	}
	if config.Provider == AnthropicCompatible {
		body, err = anthropicInput(body)
		if err != nil {
			return err
		}
		path = "/messages"
	}
	raw, err = json.Marshal(body)
	if err != nil || len(raw) > MaxRequestBytes {
		return failure(422, "model_request_budget", "模型输入超过预算")
	}
	ctx, cancel := context.WithTimeout(ctx, MaxDuration)
	defer cancel()
	request, err := http.NewRequestWithContext(ctx, http.MethodPost, config.BaseURL+path, bytes.NewReader(raw))
	if err != nil {
		return failure(503, "model_unavailable", "模型服务暂不可用")
	}
	request.Header.Set("Content-Type", "application/json")
	request.Header.Set("Accept", "application/json")
	request.Header.Set("User-Agent", "AgentForge-Ontology/0.1")
	if config.Provider == AnthropicCompatible {
		request.Header.Set("anthropic-version", "2023-06-01")
		if config.APIKey != "" {
			request.Header.Set("x-api-key", config.APIKey)
		}
	} else if config.APIKey != "" {
		request.Header.Set("Authorization", "Bearer "+config.APIKey)
	}
	if config.Provider == OpenCodeGo {
		var session [16]byte
		if _, err := rand.Read(session[:]); err != nil {
			return failure(503, "model_unavailable", "无法准备模型请求")
		}
		request.Header.Set("x-opencode-client", "ontology")
		request.Header.Set("x-opencode-session", hex.EncodeToString(session[:]))
	}
	client := http.Client{}
	if httpClient != nil {
		client = *httpClient
	}
	client.Jar = nil
	client.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	if client.Timeout <= 0 || client.Timeout > MaxDuration {
		client.Timeout = MaxDuration
	}
	response, err := client.Do(request)
	if err != nil {
		return failure(503, "model_unavailable", "模型服务暂不可用或请求已超时")
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusOK {
		return failure(503, "model_unavailable", "模型服务拒绝或未完成请求")
	}
	raw, err = io.ReadAll(io.LimitReader(response.Body, MaxResponseBytes+1))
	if err != nil || len(raw) > MaxResponseBytes {
		return failure(502, "invalid_model_response", "模型服务响应无效或超过预算")
	}
	if config.Provider == AnthropicCompatible {
		raw, err = anthropicOutput(raw, config.Model)
		if err != nil {
			return err
		}
	}
	return decodeOne(raw, output)
}
