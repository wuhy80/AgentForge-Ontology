package data

import (
	"context"
	"encoding/json"
	"math"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	c "github.com/wuhy80/AgentForge-Ontology/contracts"
)

func semanticTestHit(id, text string) c.SemanticHit { return c.SemanticHit{ID: id, Text: text} }

func TestSemanticModelConfigurationAndStrictResponses(t *testing.T) {
	for _, endpoint := range []ModelEndpoint{
		{BaseURL: "http://example.com/v1", Model: "model"},
		{BaseURL: "https://user:password@example.com", Model: "model"},
		{BaseURL: "https://example.com?v=secret", Model: "model"},
		{BaseURL: "https://example.com", Model: ""},
	} {
		if validateModelEndpoint(endpoint) == nil {
			t.Fatal("accepted unsafe or incomplete model endpoint")
		}
	}
	if cfg, err := SemanticConfigFromEnv(func(string) string { return "" }); err != nil || cfg != nil {
		t.Fatal("unconfigured semantics enabled")
	}
	for _, provider := range []string{"deepseek", "opencode-go", "openai-compatible", "anthropic-compatible"} {
		values := map[string]string{"ONTOLOGY_EMBEDDING_PROVIDER": "openai-compatible", "ONTOLOGY_EMBEDDING_BASE_URL": "http://127.0.0.1:29315/v1", "ONTOLOGY_EMBEDDING_MODEL": "embedding", "ONTOLOGY_KNOWLEDGE_PROVIDER": provider, "ONTOLOGY_KNOWLEDGE_MODEL": "chat"}
		if provider == "openai-compatible" || provider == "anthropic-compatible" {
			values["ONTOLOGY_KNOWLEDGE_BASE_URL"] = "https://provider.example/v1"
		}
		cfg, err := SemanticConfigFromEnv(func(name string) string { return values[name] })
		if err != nil || cfg.Answer.Provider != provider {
			t.Fatal("scene provider configuration not preserved", provider, err)
		}
		values["ONTOLOGY_EMBEDDING_PROVIDER"] = "anthropic-compatible"
		if _, err := SemanticConfigFromEnv(func(name string) string { return values[name] }); err == nil {
			t.Fatal("chat-only provider accepted as embedding")
		}
	}
	if _, err := SemanticConfigFromEnv(func(name string) string {
		if name == "ONTOLOGY_KNOWLEDGE_MODEL" {
			return "chat"
		}
		return ""
	}); err == nil {
		t.Fatal("chat enabled without embeddings")
	}
	for _, vector := range [][]float64{{0, 0}, {1}, {math.Inf(1), 0}, {math.NaN(), 1}} {
		if _, err := normalizeEmbedding(vector); err == nil {
			t.Fatal("invalid vector accepted")
		}
	}
	mode := "valid"
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer model-test-secret" || r.Header.Get("Cookie") != "" || r.Header.Get("X-CSRF-Token") != "" {
			t.Error("model credentials or user context incorrect")
		}
		switch mode {
		case "valid":
			writeJSON(w, 200, map[string]any{"data": []any{map[string]any{"index": 1, "embedding": []float64{0, 2}}, map[string]any{"index": 0, "embedding": []float64{3, 0}}}})
		case "duplicate":
			writeJSON(w, 200, map[string]any{"data": []any{map[string]any{"index": 0, "embedding": []float64{1, 0}}, map[string]any{"index": 0, "embedding": []float64{0, 1}}}})
		case "count":
			writeJSON(w, 200, map[string]any{"data": []any{}})
		case "missing_index", "null_index":
			item := map[string]any{"embedding": []float64{1, 0}}
			if mode == "null_index" {
				item["index"] = nil
			}
			writeJSON(w, 200, map[string]any{"data": []any{item, map[string]any{"index": 1, "embedding": []float64{0, 1}}}})
		case "error":
			w.WriteHeader(401)
			_, _ = w.Write([]byte("model-test-secret private upstream body"))
		case "redirect":
			http.Redirect(w, r, "/secret", 307)
		}
	}))
	defer server.Close()
	h := &handler{client: server.Client(), cfg: Config{Semantic: &SemanticConfig{Embedding: ModelEndpoint{BaseURL: server.URL, Model: "test", APIKey: "model-test-secret"}}}}
	vectors, err := h.embedTexts(context.Background(), []string{"first", "second"})
	if err != nil || vectors[0][0] != 1 || vectors[1][1] != 1 {
		t.Fatal("embedding order or normalization lost", err)
	}
	for _, invalid := range []string{"duplicate", "count", "missing_index", "null_index", "error", "redirect"} {
		mode = invalid
		if _, err = h.embedTexts(context.Background(), []string{"first", "second"}); err == nil || strings.Contains(err.Error(), "model-test-secret") || strings.Contains(err.Error(), "private upstream") {
			t.Fatal("invalid model response accepted or leaked")
		}
	}
}

func TestSemanticChunksAndHybridRanking(t *testing.T) {
	text := strings.Repeat("知识🙂", 500)
	parts := splitSemanticText(text)
	if len(parts) != 5 || len([]rune(parts[0])) != semanticChunkSize || !strings.HasSuffix(parts[0], string([]rune(parts[1])[:semanticOverlap])) {
		t.Fatal("unicode overlap changed")
	}
	if len(splitSemanticText("   ")) != 0 {
		t.Fatal("empty chunk indexed")
	}
	chunks := []semanticChunk{{hit: semanticTestHit("a", "汽车保养"), vector: []float64{1, 0}}, {hit: semanticTestHit("b", "banana 香蕉"), vector: []float64{0, 1}}}
	semantic, err := rankSemantic(chunks, []float64{0.8, 0.6}, "banana", "semantic", 1)
	if err != nil || len(semantic.Data) != 1 || semantic.Data[0].ID != "a" || !semantic.HasMore {
		t.Fatal("vector retrieval not used")
	}
	hybrid, err := rankSemantic(chunks, []float64{0.8, 0.6}, "banana", "hybrid", 2)
	if err != nil || hybrid.Data[0].ID != "b" {
		t.Fatal("lexical evidence did not participate in hybrid rank")
	}
	if _, err = rankSemantic(chunks, []float64{1, 0, 0}, "汽车", "semantic", 1); err == nil {
		t.Fatal("mixed model dimensions accepted")
	}
}

func TestKnowledgeAnswerRequiresKnownCurrentCitations(t *testing.T) {
	mode := "valid"
	hit := semanticTestHit("citation-1", "汽车保养要定期检查轮胎。")
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		if json.NewDecoder(r.Body).Decode(&body) != nil || body["tools"] != nil {
			t.Error("knowledge unexpectedly enabled tools")
		}
		content := `{"answer":"应定期检查轮胎。","citationIds":["S1"],"insufficient":false}`
		switch mode {
		case "unknown":
			content = `{"answer":"秘密数据","citationIds":["not-provided"],"insufficient":false}`
		case "empty":
			content = `{"answer":"未经证实的答案","citationIds":[],"insufficient":false}`
		case "extra":
			content += `{"answer":"extra"}`
		case "missing_insufficient":
			content = `{"answer":"应定期检查轮胎。","citationIds":["S1"]}`
		case "null_insufficient":
			content = `{"answer":"应定期检查轮胎。","citationIds":["S1"],"insufficient":null}`
		case "missing_citations":
			content = `{"answer":"当前资料不足。","insufficient":true}`
		case "null_citations":
			content = `{"answer":"当前资料不足。","citationIds":null,"insufficient":true}`
		}
		writeJSON(w, 200, map[string]any{"choices": []any{map[string]any{"finish_reason": "stop", "message": map[string]string{"content": content}}}})
	}))
	defer server.Close()
	h := &handler{client: server.Client(), cfg: Config{Semantic: &SemanticConfig{Answer: ModelEndpoint{BaseURL: server.URL, Model: "test"}}}}
	out, err := h.generateKnowledge(context.Background(), "如何保养车辆？", []c.SemanticHit{hit})
	if err != nil || out.Insufficient || len(out.Citations) != 1 || out.Citations[0].Text != hit.Text {
		t.Fatal("citation not tied to evidence", err)
	}
	mode = "empty"
	if out, err = h.generateKnowledge(context.Background(), "问题", []c.SemanticHit{hit}); err != nil || !out.Insufficient || strings.Contains(out.Answer, "未经证实") {
		t.Fatal("unsupported answer returned")
	}
	for _, invalid := range []string{"unknown", "extra", "missing_insufficient", "null_insufficient", "missing_citations", "null_citations"} {
		mode = invalid
		if _, err = h.generateKnowledge(context.Background(), "问题", []c.SemanticHit{hit}); err == nil {
			t.Fatal("invalid citation/answer accepted")
		}
	}
}
