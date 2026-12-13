package data

import (
	"context"
	"fmt"
	"math"
	"time"

	"github.com/wuhy80/AgentForge-Ontology/libs/platform/modelclient"
)

// ModelEndpoint is trusted server configuration, never accepted from a public
// request. Its URL identifies an OpenAI-compatible embeddings/chat service.
type ModelEndpoint struct {
	Provider string
	BaseURL  string
	Model    string
	APIKey   string
	Revision string
}

type SemanticConfig struct {
	Embedding ModelEndpoint
	Answer    ModelEndpoint
}

// SemanticConfigFromEnv enables only explicitly configured model services.
func SemanticConfigFromEnv(getenv func(string) string) (*SemanticConfig, error) {
	cfg := &SemanticConfig{
		Embedding: ModelEndpoint{Provider: getenv("ONTOLOGY_EMBEDDING_PROVIDER"), BaseURL: getenv("ONTOLOGY_EMBEDDING_BASE_URL"), Model: getenv("ONTOLOGY_EMBEDDING_MODEL"), APIKey: getenv("ONTOLOGY_EMBEDDING_API_KEY"), Revision: getenv("ONTOLOGY_EMBEDDING_REVISION")},
		Answer:    ModelEndpoint{Provider: getenv("ONTOLOGY_KNOWLEDGE_PROVIDER"), BaseURL: getenv("ONTOLOGY_KNOWLEDGE_BASE_URL"), Model: getenv("ONTOLOGY_KNOWLEDGE_MODEL"), APIKey: getenv("ONTOLOGY_KNOWLEDGE_API_KEY")},
	}
	if cfg.Embedding == (ModelEndpoint{}) && cfg.Answer == (ModelEndpoint{}) {
		return nil, nil
	}
	if err := modelclient.Validate(modelConfig(cfg.Embedding), "embedding"); err != nil {
		return nil, fmt.Errorf("语义检索模型配置无效: %w", err)
	}
	if cfg.Answer != (ModelEndpoint{}) {
		if err := validateModelEndpoint(cfg.Answer); err != nil {
			return nil, fmt.Errorf("知识问答模型配置无效: %w", err)
		}
	}
	return cfg, nil
}

func validateModelEndpoint(endpoint ModelEndpoint) error {
	return modelclient.Validate(modelConfig(endpoint), "chat")
}

func modelConfig(endpoint ModelEndpoint) modelclient.Config {
	return modelclient.Config{Provider: endpoint.Provider, BaseURL: endpoint.BaseURL, Model: endpoint.Model, APIKey: endpoint.APIKey, Revision: endpoint.Revision}
}

func (h *handler) modelJSON(ctx context.Context, endpoint ModelEndpoint, path string, input, output any) error {
	requestCtx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	if err := modelclient.JSON(requestCtx, h.client, modelConfig(endpoint), path, input, output); err != nil {
		if value, ok := err.(*modelclient.Error); ok {
			return problem(value.Status, value.Code, value.Message)
		}
		return problem(503, "model_unavailable", "模型服务暂不可用，请稍后重试或使用普通检索")
	}
	return nil
}

func normalizeEmbedding(vector []float64) ([]float64, error) {
	if len(vector) < 2 || len(vector) > 4096 {
		return nil, problem(502, "invalid_embedding", "模型向量维度无效")
	}
	var norm float64
	for _, value := range vector {
		if math.IsNaN(value) || math.IsInf(value, 0) {
			return nil, problem(502, "invalid_embedding", "模型向量包含非法数值")
		}
		norm += value * value
	}
	if norm == 0 || math.IsInf(norm, 0) {
		return nil, problem(502, "invalid_embedding", "模型向量无法归一化")
	}
	out := make([]float64, len(vector))
	for i, value := range vector {
		out[i] = value / math.Sqrt(norm)
	}
	return out, nil
}

func (h *handler) embedTexts(ctx context.Context, texts []string) ([][]float64, error) {
	var response struct {
		Data []struct {
			Index     *int      `json:"index"`
			Embedding []float64 `json:"embedding"`
		} `json:"data"`
	}
	err := h.modelJSON(ctx, h.cfg.Semantic.Embedding, "/embeddings", map[string]any{"model": h.cfg.Semantic.Embedding.Model, "input": texts, "encoding_format": "float"}, &response)
	if err != nil {
		return nil, err
	}
	if len(response.Data) != len(texts) {
		return nil, problem(502, "invalid_embedding", "模型返回向量数量不一致")
	}
	out := make([][]float64, len(texts))
	for _, item := range response.Data {
		if item.Index == nil || *item.Index < 0 || *item.Index >= len(texts) || out[*item.Index] != nil {
			return nil, problem(502, "invalid_embedding", "模型返回向量顺序无效")
		}
		out[*item.Index], err = normalizeEmbedding(item.Embedding)
		if err != nil {
			return nil, err
		}
	}
	for _, vector := range out {
		if len(vector) != len(out[0]) {
			return nil, problem(502, "invalid_embedding", "模型返回向量维度不一致")
		}
	}
	return out, nil
}
