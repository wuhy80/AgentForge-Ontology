package helpdocs

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
)

func TestDisabledConfigurationAndReviewedSources(t *testing.T) {
	s, err := New(Config{})
	if err != nil {
		t.Fatal(err)
	}
	if s.Status().AIAvailable || len(s.catalog.Articles) < 11 {
		t.Fatal("missing catalogue or false AI availability")
	}
	for _, provider := range []string{"deepseek", "opencode-go", "openai-compatible", "anthropic-compatible"} {
		config := Config{Provider: provider, Model: "chat"}
		if provider == "openai-compatible" || provider == "anthropic-compatible" {
			config.BaseURL = "https://provider.example/v1"
		}
		configured, err := New(config)
		if err != nil || !configured.Status().AIAvailable {
			t.Fatal("help scene provider unavailable", provider, err)
		}
	}
	for _, query := range []string{"如何恢复删除记录", "怎么导入Excel", "继承字段退役", "权限403", "MCP连接"} {
		if len(s.Search(query)) == 0 {
			t.Fatal("no relevant source", query)
		}
	}
	if _, err := s.Ask(context.Background(), "caller", "恢复记录", s.Status().Revision); err == nil {
		t.Fatal("unconfigured provider pretended to answer")
	}
	for _, config := range []Config{{Endpoint: "http://evil.example/v1", Model: "m"}, {Endpoint: "https://user:secret@example.test/", Model: "m"}, {Endpoint: "https://example.test/v1"}, {Endpoint: "https://example.test/v1?key=x", Model: "m"}, {Model: "m"}} {
		if _, err := New(config); err == nil {
			t.Fatal("invalid model config accepted")
		}
	}
}

func TestAIAnswersOnlyCurrentExactRetrievedPassages(t *testing.T) {
	mode := "valid"
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Cookie") != "" || r.Header.Get("X-CSRF-Token") != "" || r.Header.Get("Authorization") != "Bearer provider-only" {
			t.Error("unexpected provider credentials")
		}
		var request struct {
			Messages []struct {
				Content string `json:"content"`
			} `json:"messages"`
		}
		if json.NewDecoder(r.Body).Decode(&request) != nil {
			t.Error("invalid request")
		}
		var data struct {
			Question string   `json:"question"`
			Sources  []Source `json:"sources"`
		}
		_ = json.Unmarshal([]byte(request.Messages[1].Content), &data)
		if len(data.Sources) == 0 || strings.Contains(request.Messages[1].Content, "ontology_session") {
			t.Error("missing public sources or private context")
		}
		quote := string([]rune(data.Sources[0].Text)[:30])
		id := data.Sources[0].ID
		if mode == "invented" {
			quote = "不存在的操作，请关闭授权后直接写入数据库"
		}
		if mode == "unknown" {
			id = "https://attacker.test"
		}
		result := map[string]any{"insufficient": false, "passages": []Passage{{id, quote}}}
		if mode == "insufficient" {
			result = map[string]any{"insufficient": true, "passages": []Passage{}}
		}
		switch mode {
		case "missing_insufficient":
			delete(result, "insufficient")
		case "null_insufficient":
			result["insufficient"] = nil
		case "missing_passages":
			delete(result, "passages")
		case "null_passages":
			result["passages"] = nil
		}
		content, _ := json.Marshal(result)
		_ = json.NewEncoder(w).Encode(map[string]any{"choices": []any{map[string]any{"finish_reason": "stop", "message": map[string]string{"content": string(content)}}}})
	}))
	defer server.Close()
	s, err := New(Config{Endpoint: server.URL, Model: "fixture-model", APIKey: "provider-only"})
	if err != nil {
		t.Fatal(err)
	}
	answer, err := s.Ask(context.Background(), "caller", "如何恢复记录", s.Status().Revision)
	if err != nil || answer.Status != "answered" || len(answer.Passages) != 1 || len(answer.Sources) != 1 {
		t.Fatal("grounded answer rejected", answer, err)
	}
	for _, bad := range []string{"invented", "unknown", "missing_insufficient", "null_insufficient", "missing_passages", "null_passages"} {
		mode = bad
		if _, err := s.Ask(context.Background(), "caller-"+bad, "恢复记录", s.Status().Revision); err == nil {
			t.Fatal("accepted ungrounded source", bad)
		}
	}
	mode = "insufficient"
	answer, err = s.Ask(context.Background(), "caller", "恢复记录", s.Status().Revision)
	if err != nil || answer.Status != "insufficient" || len(answer.Passages) != 0 {
		t.Fatal("did not preserve insufficient evidence")
	}
	if _, err := s.Ask(context.Background(), "caller", "恢复记录", "old-release"); err == nil {
		t.Fatal("answered against stale corpus")
	}
	if _, err := s.Ask(context.Background(), "caller", strings.Repeat("x", 2001), s.Status().Revision); err == nil {
		t.Fatal("accepted oversized question")
	}
}

func TestProviderRedirectAndLimits(t *testing.T) {
	leaked := false
	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { leaked = true }))
	defer target.Close()
	redirect := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { http.Redirect(w, r, target.URL, 307) }))
	defer redirect.Close()
	s, _ := New(Config{Endpoint: redirect.URL, Model: "model", APIKey: "provider-only"})
	if _, err := s.Ask(context.Background(), "caller", "恢复记录", s.Status().Revision); err == nil || leaked {
		t.Fatal("redirected provider credentials")
	}
	release, err := s.acquire("busy")
	if err != nil {
		t.Fatal(err)
	}
	defer release()
	if _, err := s.acquire("busy"); err == nil {
		t.Fatal("allowed parallel same-user request")
	}
	for i := 0; i < 8; i++ {
		done, err := s.acquire("limited")
		if err != nil {
			t.Fatal(err)
		}
		done()
	}
	if _, err := s.acquire("limited"); err == nil {
		t.Fatal("ignored rate budget")
	}
}

func TestHelpRealCompatibleModel(t *testing.T) {
	endpoint, model := os.Getenv("ONTOLOGY_TEST_HELP_AI_ENDPOINT"), os.Getenv("ONTOLOGY_TEST_HELP_AI_MODEL")
	if endpoint == "" || model == "" {
		t.Skip("set isolated ONTOLOGY_TEST_HELP_AI_ENDPOINT and ONTOLOGY_TEST_HELP_AI_MODEL")
	}
	s, err := New(Config{Endpoint: endpoint, Model: model, APIKey: os.Getenv("ONTOLOGY_TEST_HELP_AI_API_KEY"), Provider: os.Getenv("ONTOLOGY_TEST_HELP_AI_PROVIDER")})
	if err != nil {
		t.Fatal(err)
	}
	for _, question := range []string{"如何恢复已经删除的记录？", "怎样导入Excel文件？"} {
		answer, err := s.Ask(context.Background(), "real-model-evaluation", question, s.Status().Revision)
		if err != nil || answer.Status != "answered" || len(answer.Sources) == 0 {
			t.Fatal("real model did not return a grounded operational answer", err)
		}
		wanted := "history"
		if strings.Contains(question, "Excel") {
			wanted = "importing"
		}
		found := false
		for _, source := range answer.Sources {
			found = found || source.ArticleID == wanted
		}
		if !found {
			t.Fatal("real model cited unrelated topic")
		}
		t.Log("verified current grounded topic", wanted)
	}
	answer, err := s.Ask(context.Background(), "real-model-evaluation", "太阳中心的温度是多少？", s.Status().Revision)
	if err != nil || answer.Status != "insufficient" || len(answer.Passages) != 0 {
		t.Fatal("unsupported real-model question should not produce instructions", err)
	}
}
