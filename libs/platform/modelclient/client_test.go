package modelclient

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"net/url"
	"os"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

type transportFunc func(*http.Request) (*http.Response, error)

func (f transportFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func completion() string {
	return `{"choices":[{"finish_reason":"stop","message":{"content":"complete"}}]}`
}
func chat() map[string]any {
	return map[string]any{"model": "request-cannot-select-a-different-model", "messages": []map[string]string{{"role": "system", "content": "trusted system"}, {"role": "user", "content": "question"}}, "max_tokens": 300, "temperature": 0, "response_format": map[string]string{"type": "json_object"}}
}
func safeError(t *testing.T, err error, status int) *Error {
	t.Helper()
	var typed *Error
	if !errors.As(err, &typed) || typed.Status != status || typed.Code == "" || typed.Message == "" {
		t.Fatalf("expected safe status %d, got %T %v", status, err, err)
	}
	for _, forbidden := range []string{"secret-key", "secret-body", "secret-host", "127.0.0.1"} {
		if strings.Contains(err.Error(), forbidden) {
			t.Fatal("unsafe model error")
		}
	}
	return typed
}

func TestValidateProviderAndPurpose(t *testing.T) {
	for _, provider := range []string{"", OpenAICompatible, AnthropicCompatible, DeepSeek, OpenCodeGo} {
		config := Config{Provider: provider, BaseURL: "http://127.0.0.1:12000/v1", Model: "configured-model"}
		if err := Validate(config, "chat"); err != nil {
			t.Fatal(provider, err)
		}
		err := Validate(config, "embedding")
		if provider == "" || provider == OpenAICompatible {
			if err != nil {
				t.Fatal(err)
			}
		} else if safeError(t, err, 422).Code != "model_purpose_unsupported" {
			t.Fatal("incorrect purpose error")
		}
	}
	for _, provider := range []string{DeepSeek, OpenCodeGo} {
		if Validate(Config{Provider: provider, Model: "chat-model"}, "chat") != nil {
			t.Fatal("provider default rejected")
		}
	}
	for name, config := range map[string]Config{
		"unknown":     {Provider: "arbitrary", BaseURL: "https://secret-host", Model: "m"},
		"missing URL": {Model: "m"}, "anthropic missing URL": {Provider: AnthropicCompatible, Model: "m"},
		"credentials": {BaseURL: "https://username:secret-key@secret-host", Model: "m"},
		"query":       {BaseURL: "https://secret-host?q=secret-key", Model: "m"}, "empty query": {BaseURL: "https://secret-host?", Model: "m"},
		"fragment": {BaseURL: "https://secret-host#secret-key", Model: "m"}, "empty fragment": {BaseURL: "https://secret-host#", Model: "m"},
		"plaintext external": {BaseURL: "http://secret-host", Model: "m"}, "missing host": {BaseURL: "https:///path", Model: "m"},
		"invalid port": {BaseURL: "https://secret-host:noport", Model: "m"}, "scheme": {BaseURL: "file:///private", Model: "m"},
		"key newline":   {BaseURL: "https://secret-host", Model: "m", APIKey: "secret-key\r\n"},
		"key too long":  {BaseURL: "https://secret-host", Model: "m", APIKey: strings.Repeat("x", 8193)},
		"model newline": {BaseURL: "https://secret-host", Model: "m\n"}, "revision newline": {BaseURL: "https://secret-host", Model: "m", Revision: "r\n"},
	} {
		t.Run(name, func(t *testing.T) { safeError(t, Validate(config, "chat"), 422) })
	}
	if Validate(Config{BaseURL: "http://[::1]:8888/v1", Model: "m"}, "embedding") != nil {
		t.Fatal("IPv6 loopback rejected")
	}
	safeError(t, Validate(Config{BaseURL: "https://opencode.ai/inference/go/openai/v1", Model: "m"}, "embedding"), 422)
	safeError(t, Validate(Config{BaseURL: "https://example.test/v1", Model: "m"}, "unknown"), 422)
}

func TestCompatibleProvidersHeadersDefaultsAndLegacyOpenCode(t *testing.T) {
	for _, fixture := range []struct {
		name, provider, address, host, path string
		openCode                            bool
	}{
		{"openai", OpenAICompatible, "https://example.test/v1", "example.test", "/v1/chat/completions", false},
		{"deepseek", DeepSeek, "", "api.deepseek.com", "/chat/completions", false},
		{"opencode", OpenCodeGo, "", "opencode.ai", "/inference/go/openai/v1/chat/completions", true},
		{"legacy exact", "", "https://opencode.ai/inference/go/openai/v1/", "opencode.ai", "/inference/go/openai/v1/chat/completions", true},
		{"other opencode path", "", "https://opencode.ai/another/v1", "opencode.ai", "/another/v1/chat/completions", false},
		{"subdomain not special", "", "https://evil.opencode.ai/inference/go/openai/v1", "evil.opencode.ai", "/inference/go/openai/v1/chat/completions", false},
	} {
		t.Run(fixture.name, func(t *testing.T) {
			var sessionIDs []string
			client := &http.Client{Transport: transportFunc(func(r *http.Request) (*http.Response, error) {
				if r.URL.Host != fixture.host || r.URL.Path != fixture.path {
					t.Fatal("incorrect operator URL")
				}
				if r.Header.Get("Authorization") != "Bearer secret-key" || r.Header.Get("User-Agent") != "AgentForge-Ontology/0.1" {
					t.Fatal("missing provider authentication or user-agent")
				}
				if r.Header.Get("Cookie") != "" || r.Header.Get("X-CSRF-Token") != "" {
					t.Fatal("user session leaked")
				}
				var body map[string]any
				if json.NewDecoder(r.Body).Decode(&body) != nil || body["model"] != "configured-model" || body["stream"] != false {
					t.Fatal("operator model or nonstreaming contract ignored")
				}
				if fixture.openCode {
					if r.Header.Get("x-opencode-client") != "ontology" || len(r.Header.Get("x-opencode-session")) != 32 {
						t.Fatal("OpenCode session headers missing")
					}
					sessionIDs = append(sessionIDs, r.Header.Get("x-opencode-session"))
				} else if r.Header.Get("x-opencode-session") != "" || r.Header.Get("x-opencode-client") != "" {
					t.Fatal("special headers sent to unrelated provider")
				}
				return &http.Response{StatusCode: 200, Header: http.Header{}, Body: io.NopCloser(strings.NewReader(completion()))}, nil
			})}
			input := chat()
			before, _ := json.Marshal(input)
			for i := 0; i < 2; i++ {
				var output map[string]any
				if err := JSON(context.Background(), client, Config{Provider: fixture.provider, BaseURL: fixture.address, Model: "configured-model", APIKey: "secret-key"}, "/chat/completions", input, &output); err != nil {
					t.Fatal(err)
				}
				if len(output) != 1 {
					t.Fatal("standard response changed")
				}
			}
			after, _ := json.Marshal(input)
			if string(before) != string(after) {
				t.Fatal("mutated caller input")
			}
			if len(sessionIDs) == 2 && sessionIDs[0] == sessionIDs[1] {
				t.Fatal("OpenCode request reused a session identifier")
			}
		})
	}
}

func TestAnthropicTextMapping(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/messages" || r.Header.Get("x-api-key") != "secret-key" || r.Header.Get("anthropic-version") != "2023-06-01" || r.Header.Get("Authorization") != "" {
			t.Error("wrong Anthropic request")
		}
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		if body["system"] != "one\n\ntwo" || body["stream"] != false || body["response_format"] != nil || body["max_tokens"] != float64(300) || body["temperature"] != float64(0) {
			t.Error("incorrect Anthropic body mapping")
		}
		messages := body["messages"].([]any)
		if len(messages) != 3 || messages[1].(map[string]any)["role"] != "assistant" {
			t.Error("conversation lost")
		}
		_, _ = io.WriteString(w, `{"id":"a1","type":"message","role":"assistant","stop_reason":"end_turn","content":[{"type":"text","text":"{\"answer\":"},{"type":"text","text":"\"完成\"}"}]}`)
	}))
	defer server.Close()
	input := chat()
	input["messages"] = []map[string]string{{"role": "system", "content": "one"}, {"role": "user", "content": "q1"}, {"role": "assistant", "content": "a1"}, {"role": "system", "content": "two"}, {"role": "user", "content": "q2"}}
	var output struct {
		Choices []struct {
			FinishReason string `json:"finish_reason"`
			Message      struct{ Role, Content string }
		}
	}
	if err := JSON(context.Background(), server.Client(), Config{Provider: AnthropicCompatible, BaseURL: server.URL + "/v1", Model: "claude", APIKey: "secret-key"}, "/chat/completions", input, &output); err != nil {
		t.Fatal(err)
	}
	if len(output.Choices) != 1 || output.Choices[0].FinishReason != "stop" || output.Choices[0].Message.Content != `{"answer":"完成"}` {
		t.Fatal("Anthropic response not normalized")
	}
}

func TestAnthropicRejectsIncompleteOrNonText(t *testing.T) {
	for name, body := range map[string]string{
		"truncation":   `{"type":"message","role":"assistant","stop_reason":"max_tokens","content":[{"type":"text","text":"partial"}]}`,
		"tool":         `{"type":"message","role":"assistant","stop_reason":"tool_use","content":[{"type":"tool_use","name":"act"}]}`,
		"tool calls":   `{"type":"message","role":"assistant","stop_reason":"end_turn","tool_calls":[],"content":[{"type":"text","text":"x"}]}`,
		"nontext":      `{"type":"message","role":"assistant","stop_reason":"end_turn","content":[{"type":"image","text":"x"}]}`,
		"missing text": `{"type":"message","role":"assistant","stop_reason":"end_turn","content":[{"type":"text"}]}`,
		"empty":        `{"type":"message","role":"assistant","stop_reason":"end_turn","content":[]}`,
		"wrong role":   `{"type":"message","role":"user","stop_reason":"end_turn","content":[{"type":"text","text":"x"}]}`,
		"concatenated": `{"type":"message","role":"assistant","stop_reason":"end_turn","content":[{"type":"text","text":"x"}]} {"secret":"secret-body"}`,
		"error":        `{"type":"error","error":{"message":"secret-key secret-body"}}`,
	} {
		t.Run(name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { _, _ = io.WriteString(w, body) }))
			defer server.Close()
			var out any
			safeError(t, JSON(context.Background(), server.Client(), Config{Provider: AnthropicCompatible, BaseURL: server.URL, Model: "m"}, "/chat/completions", chat(), &out), 502)
		})
	}
	for _, modify := range []func(map[string]any){
		func(m map[string]any) { m["tools"] = []any{} }, func(m map[string]any) { m["max_tokens"] = 0 }, func(m map[string]any) { m["temperature"] = 2 },
		func(m map[string]any) { m["messages"] = []map[string]any{{"role": "tool", "content": "x"}} },
		func(m map[string]any) {
			m["messages"] = []map[string]any{{"role": "assistant", "content": "x", "tool_calls": []any{}}}
		},
		func(m map[string]any) { m["messages"] = []map[string]any{{"role": "user", "content": []any{}}} },
	} {
		input := chat()
		modify(input)
		var out any
		safeError(t, JSON(context.Background(), nil, Config{Provider: AnthropicCompatible, BaseURL: "http://127.0.0.1:1", Model: "m"}, "/chat/completions", input, &out), 422)
	}
}

func TestHTTPBoundaryAndBudgets(t *testing.T) {
	var targetHits atomic.Int32
	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		targetHits.Add(1)
		_, _ = io.WriteString(w, completion())
	}))
	defer target.Close()
	redirect := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, target.URL, http.StatusTemporaryRedirect)
	}))
	defer redirect.Close()
	client := redirect.Client()
	jar, _ := cookiejar.New(nil)
	parsed, _ := url.Parse(redirect.URL)
	jar.SetCookies(parsed, []*http.Cookie{{Name: "ontology_session", Value: "secret-key"}})
	client.Jar = jar
	var out any
	safeError(t, JSON(context.Background(), client, Config{BaseURL: redirect.URL, Model: "m", APIKey: "secret-key"}, "/chat/completions", chat(), &out), 503)
	if targetHits.Load() != 0 || client.Jar != jar {
		t.Fatal("redirect followed or caller client mutated")
	}
	for name, body := range map[string]string{"multi": `{} {}`, "truncated": `{"choices":`, "null": `null`, "array": `[]`, "error": `{"error":"secret-body secret-key"}`, "oversized": strings.Repeat("x", MaxResponseBytes+1)} {
		t.Run(name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { _, _ = io.WriteString(w, body) }))
			defer server.Close()
			safeError(t, JSON(context.Background(), server.Client(), Config{BaseURL: server.URL, Model: "m"}, "/chat/completions", chat(), &out), 502)
		})
	}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		select {
		case <-r.Context().Done():
		case <-time.After(time.Second):
		}
		_, _ = io.WriteString(w, completion())
	}))
	defer server.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Millisecond)
	defer cancel()
	start := time.Now()
	safeError(t, JSON(ctx, server.Client(), Config{BaseURL: server.URL, Model: "m"}, "/chat/completions", chat(), &out), 503)
	if time.Since(start) > 500*time.Millisecond {
		t.Fatal("caller deadline ignored")
	}
	var requests atomic.Int32
	local := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		if r.Header.Get("Cookie") != "" {
			t.Error("cookie jar leaked")
		}
		_, _ = io.WriteString(w, `{"data":[{"index":0,"embedding":[1,0]}]}`)
	}))
	defer local.Close()
	embedClient := local.Client()
	embedClient.Jar = jar
	localURL, _ := url.Parse(local.URL)
	jar.SetCookies(localURL, []*http.Cookie{{Name: "session", Value: "secret-key"}})
	if JSON(context.Background(), embedClient, Config{BaseURL: local.URL, Model: "embed"}, "/embeddings", map[string]any{"input": []string{"text"}}, &out) != nil {
		t.Fatal("embedding request failed")
	}
	for _, provider := range []string{DeepSeek, OpenCodeGo, AnthropicCompatible} {
		safeError(t, JSON(context.Background(), embedClient, Config{Provider: provider, BaseURL: local.URL, Model: "m"}, "/embeddings", map[string]any{}, &out), 422)
	}
	for _, path := range []string{"/messages", "/chat/completions?x=1", "/../models"} {
		safeError(t, JSON(context.Background(), embedClient, Config{BaseURL: local.URL, Model: "m"}, path, map[string]any{}, &out), 422)
	}
	input := chat()
	input["large"] = strings.Repeat("x", MaxRequestBytes)
	safeError(t, JSON(context.Background(), embedClient, Config{BaseURL: local.URL, Model: "m"}, "/chat/completions", input, &out), 422)
	input = chat()
	input["stream"] = true
	safeError(t, JSON(context.Background(), embedClient, Config{BaseURL: local.URL, Model: "m"}, "/chat/completions", input, &out), 422)
	if requests.Load() != 1 {
		t.Fatal("unsupported provider/path/input sent a request")
	}
}

func TestProviderErrorsAndTransportDeadlineAreSafe(t *testing.T) {
	for _, status := range []int{400, 401, 403, 429, 500, 503} {
		client := &http.Client{Transport: transportFunc(func(r *http.Request) (*http.Response, error) {
			deadline, ok := r.Context().Deadline()
			if !ok || time.Until(deadline) > MaxDuration || time.Until(deadline) < 24*time.Second {
				t.Error("bounded model deadline missing")
			}
			return &http.Response{StatusCode: status, Header: http.Header{}, Body: io.NopCloser(strings.NewReader("secret-body secret-key"))}, nil
		}), Timeout: time.Hour}
		var out any
		safeError(t, JSON(context.Background(), client, Config{BaseURL: "https://secret-host/v1", Model: "m", APIKey: "secret-key"}, "/chat/completions", chat(), &out), 503)
		if client.Timeout != time.Hour {
			t.Fatal("caller timeout mutated")
		}
	}
	client := &http.Client{Transport: transportFunc(func(*http.Request) (*http.Response, error) { return nil, errors.New("secret-host secret-key") })}
	var out any
	safeError(t, JSON(context.Background(), client, Config{BaseURL: "https://secret-host/v1", Model: "m"}, "/chat/completions", chat(), &out), 503)
}

// Opt in only with explicitly supplied credentials. Never reads user profiles.
func TestLiveOpenCodeProvider(t *testing.T) {
	key, model := os.Getenv("MODELCLIENT_TEST_OPENCODE_KEY"), os.Getenv("MODELCLIENT_TEST_OPENCODE_MODEL")
	if key == "" || model == "" {
		t.Skip("set MODELCLIENT_TEST_OPENCODE_KEY and MODELCLIENT_TEST_OPENCODE_MODEL")
	}
	var output struct {
		Choices []struct {
			FinishReason string `json:"finish_reason"`
			Message      struct{ Content string }
		}
	}
	input := chat()
	input["messages"] = []map[string]string{{"role": "user", "content": "只输出 OK"}}
	if err := JSON(context.Background(), nil, Config{Provider: OpenCodeGo, Model: model, APIKey: key}, "/chat/completions", input, &output); err != nil {
		t.Fatal("live provider request failed (details redacted)")
	}
	if len(output.Choices) != 1 || output.Choices[0].FinishReason != "stop" || !strings.Contains(output.Choices[0].Message.Content, "OK") {
		t.Fatal("live provider response incomplete (body redacted)")
	}
}
