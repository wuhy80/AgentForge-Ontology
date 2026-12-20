package data

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync/atomic"
	"testing"

	c "github.com/wuhy80/AgentForge-Ontology/contracts"
)

type semanticModelFixture struct {
	url       string
	inputs    []string
	failed    bool
	before    func()
	embedding func(int, []float64) []float64
}

func newSemanticModelFixture(t *testing.T) *semanticModelFixture {
	f := &semanticModelFixture{}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if f.failed {
			w.WriteHeader(503)
			return
		}
		if f.before != nil {
			f.before()
		}
		if r.URL.Path == "/embeddings" {
			var input struct {
				Input []string `json:"input"`
			}
			if json.NewDecoder(r.Body).Decode(&input) != nil {
				w.WriteHeader(400)
				return
			}
			var rows []any
			for i, text := range input.Input {
				f.inputs = append(f.inputs, text)
				vector := []float64{0, 0, 1}
				if strings.Contains(text, "汽车") || strings.Contains(text, "车辆") || strings.Contains(text, "车子") {
					vector = []float64{1, 0, 0}
				}
				if strings.Contains(text, "香蕉") || strings.Contains(text, "水果") {
					vector = []float64{0, 1, 0}
				}
				if f.embedding != nil {
					vector = f.embedding(len(input.Input), vector)
				}
				rows = append(rows, map[string]any{"index": i, "embedding": vector})
			}
			writeJSON(w, 200, map[string]any{"data": rows})
			return
		}
		if r.URL.Path == "/chat/completions" {
			var input struct {
				Messages []struct {
					Content string `json:"content"`
				} `json:"messages"`
			}
			if json.NewDecoder(r.Body).Decode(&input) != nil || len(input.Messages) < 2 {
				w.WriteHeader(400)
				return
			}
			var payload struct {
				Evidence []struct {
					ID string `json:"id"`
				} `json:"evidence"`
			}
			if json.Unmarshal([]byte(input.Messages[len(input.Messages)-1].Content), &payload) != nil || len(payload.Evidence) == 0 {
				w.WriteHeader(400)
				return
			}
			content, _ := json.Marshal(map[string]any{"answer": "根据资料，应定期检查轮胎。", "citationIds": []string{payload.Evidence[0].ID}, "insufficient": false})
			writeJSON(w, 200, map[string]any{"choices": []any{map[string]any{"finish_reason": "stop", "message": map[string]string{"content": string(content)}}}})
			return
		}
		w.WriteHeader(404)
	}))
	t.Cleanup(server.Close)
	f.url = server.URL
	return f
}

func semanticSchema(t *testing.T, f *savedQueriesFixture) (c.Definition, string, string, string) {
	title, body, private := c.NewID(), c.NewID(), c.NewID()
	d := c.Definition{ID: c.NewID(), TenantID: f.tenant, CategoryID: c.NewID(), Name: "语义条目", Kind: c.KindSchema, Schema: &c.Schema{Mode: "schema_2_db", StorageLayout: "single", Properties: []c.Property{
		{ID: title, Name: "标题", DataType: "string", Nullable: true}, {ID: body, Name: "正文", DataType: "longtext", Nullable: true}, {ID: private, Name: "秘密", DataType: "text", Nullable: true},
	}, Indexes: []c.Index{{ID: c.NewID(), Name: "正文搜索", Type: "fulltext", FieldIDs: []string{body}}, {ID: c.NewID(), Name: "秘密搜索", Type: "fulltext", FieldIDs: []string{private}}}}}
	publishRowDefinition(t, f.mappedIntegrationFixture, d)
	t.Cleanup(func() {
		_, _ = f.engine.DB().Exec("DROP TABLE IF EXISTS " + quote(tableName(d.ID)))
		_, _ = f.engine.DB().Exec("DELETE FROM af_data_semantic_vectors WHERE tenant_id=?", f.tenant)
	})
	return d, title, body, private
}

func TestMySQLSemanticCurrentIndexAuthorizationAndKnowledge(t *testing.T) {
	f := newSavedQueriesFixture(t)
	model := newSemanticModelFixture(t)
	f.config.Semantic = &SemanticConfig{Embedding: ModelEndpoint{BaseURL: model.url, Model: "fixture"}, Answer: ModelEndpoint{BaseURL: model.url, Model: "fixture-chat"}}
	f.app = NewHandler(f.config)
	d, title, body, private := semanticSchema(t, f)
	insert := func(name, text, hidden string) c.Instance {
		return mutationDecode[c.Instance](t, f.own("POST", "/data/schemas/"+d.ID+"/instances", "", c.WriteRequest{IdempotencyKey: c.NewID(), Values: map[string]json.RawMessage{title: raw(name), body: raw(text), private: raw(hidden)}}, 201))
	}
	car := insert("车辆", "汽车保养需要定期检查轮胎。", "私人家庭地址")
	fruit := insert("水果", "香蕉是一种水果。", "私人银行号码")
	_ = insert("隐藏", "汽车秘密记录", "隐藏秘密")
	decision := f.decision
	decision.ReadFields = []string{title, body}
	decision.RowFilter = &c.Expression{Op: "ne", Field: title, Value: raw("隐藏")}
	f.authorize = func(request c.AuthorizationRequest) c.Decision {
		if request.Operation == "instance.query" {
			return decision
		}
		return f.decision
	}
	input := c.SemanticSearchRequest{Text: "车子如何保养？", SchemaIDs: []string{d.ID}, Limit: 10, Mode: "semantic"}
	search := func() c.SemanticSearchResult {
		return mutationDecode[c.SemanticSearchResult](t, f.own("POST", "/data/semantic-search", "", input, 200))
	}
	first := search()
	if len(first.Data) != 2 || first.Data[0].RecordID != car.ID || first.Data[0].FieldID != body || first.Data[0].RecordETag != car.ETag || first.Data[0].Text != "汽车保养需要定期检查轮胎。" {
		t.Fatalf("semantic retrieval incorrect: %+v", first)
	}
	for _, text := range model.inputs {
		if strings.Contains(text, "私人") || strings.Contains(text, "秘密") {
			t.Fatal("hidden content sent to embedding service")
		}
	}
	count := len(model.inputs)
	_ = search()
	if len(model.inputs) != count+1 {
		t.Fatal("unchanged embeddings were recomputed rather than persisted")
	}
	answer := mutationDecode[c.KnowledgeAnswer](t, f.own("POST", "/data/knowledge/ask", "", input, 200))
	if answer.Insufficient || len(answer.Citations) != 1 || answer.Citations[0].RecordID != car.ID || answer.Citations[0].ID != first.Data[0].ID {
		t.Fatal("knowledge did not cite current retrieved evidence")
	}
	// A changed field is re-embedded from current values; stale cached content
	// cannot be returned even though its old vector existed before this write.
	updated := mutationDecode[c.Instance](t, f.own("PATCH", "/data/schemas/"+d.ID+"/instances/"+car.ID, car.ETag, c.WriteRequest{Values: map[string]json.RawMessage{body: raw("更新为水果主题")}}, 200))
	for _, hit := range search().Data {
		if strings.Contains(hit.Text, "轮胎") || hit.RecordID == car.ID && hit.RecordETag != updated.ETag {
			t.Fatal("stale index content or ETag returned")
		}
	}
	f.own("DELETE", "/data/schemas/"+d.ID+"/instances/"+fruit.ID, fruit.ETag, nil, 204)
	if after := search(); len(after.Data) != 1 || after.Data[0].RecordID != car.ID {
		t.Fatal("deleted record remained searchable")
	}
	// Permission removal applies to existing vectors, not just new ingestion.
	decision.ReadFields = []string{title}
	f.own("POST", "/data/semantic-search", "", input, 403)
	decision.ReadFields = []string{title, body}
	decision.RowFilter = &c.Expression{Op: "eq", Field: title, Value: raw("不存在")}
	if empty := search(); len(empty.Data) != 0 {
		t.Fatal("revoked rows returned from cache")
	}
	decision.RowFilter = nil
	other := f.call("POST", "/data/semantic-search", f.tenant+"-other", "saved-owner", "", input)
	if other.Code == 200 {
		t.Fatal("cross-tenant semantic search succeeded")
	}
	model.failed = true
	f.own("POST", "/data/semantic-search", "", input, 503)
	model.failed = false
	// A policy changed while the model was running prevents final delivery.
	model.before = func() { decision.State = "changed-in-flight"; model.before = nil }
	f.own("POST", "/data/semantic-search", "", input, 409)
	model.before = nil
	input.Mode = "hybrid"
	if result := search(); result.Mode != "hybrid" {
		t.Fatal("hybrid mode silently changed")
	}
	path := "/data/schemas/" + d.ID + "/semantic-index/rebuild"
	f.own("POST", path, "old-etag", struct{}{}, 412)
	index := mutationDecode[c.SemanticIndexResult](t, f.own("POST", path, f.current[d.ID].ETag, struct{}{}, 200))
	if index.Scope != "current-authorization" || index.IndexedChunks != 2 {
		t.Fatalf("rebuild coverage incorrect: %+v", index)
	}
	var persisted int
	if err := f.engine.DB().QueryRow("SELECT COUNT(*) FROM af_data_semantic_vectors WHERE tenant_id=?", f.tenant).Scan(&persisted); err != nil || persisted < 2 {
		t.Fatal("vectors not persisted", err)
	}
	f.authorize = nil
	_ = search()
	if err := f.engine.DB().QueryRow("SELECT COUNT(*) FROM af_data_semantic_vectors WHERE tenant_id=? AND entity_id=?", f.tenant, fruit.ID).Scan(&persisted); err != nil || persisted != 0 {
		t.Fatal("complete unfiltered search did not prune deleted record cache", err)
	}
}

func TestMySQLSemanticDimensionAcrossBatchesAndCache(t *testing.T) {
	f := newSavedQueriesFixture(t)
	model := newSemanticModelFixture(t)
	var drift atomic.Bool
	drift.Store(true)
	model.embedding = func(batch int, v []float64) []float64 {
		if batch == 32 && drift.Load() {
			return v[:2]
		}
		return v
	}
	embedding := ModelEndpoint{BaseURL: model.url, Model: "fixture"}
	f.config.Semantic = &SemanticConfig{Embedding: embedding, Answer: ModelEndpoint{BaseURL: model.url, Model: "fixture-chat"}}
	f.app = NewHandler(f.config)
	d, _, body, _ := semanticSchema(t, f)
	// One full batch and one tail chunk, with deterministic ordering.
	text := strings.Repeat("汽车", (semanticChunkSize+31*(semanticChunkSize-semanticOverlap))/2) + "尾"
	if len(splitSemanticText(text)) != 33 {
		t.Fatal("expected exactly 33 chunks")
	}
	insert := "INSERT INTO " + quote(tableName(d.ID)) + " (id,etag,tenant_id," + quote(columnName(body)) + ") VALUES (?,?,?,?)"
	if _, err := f.engine.DB().Exec(insert, c.NewID(), c.NewID(), f.tenant, text); err != nil {
		t.Fatal(err)
	}
	rebuild := "/data/schemas/" + d.ID + "/semantic-index/rebuild"
	etag := f.current[d.ID].ETag
	conflict := func(path, match string, payload any) {
		t.Helper()
		w := f.own("POST", path, match, payload, 409)
		if !strings.Contains(w.Body.String(), "embedding_model_changed") {
			t.Fatalf("unexpected failure: %s", w.Body)
		}
	}
	checkCache := func(count, dimension int) {
		t.Helper()
		var total, compatible int
		err := f.engine.DB().QueryRow("SELECT COUNT(*), SUM(JSON_LENGTH(vector_json)=?) FROM af_data_semantic_vectors WHERE tenant_id=? AND provider_key=?", dimension, f.tenant, semanticProviderKey(f.config.Semantic.Embedding)).Scan(&total, &compatible)
		if err != nil || total != count || compatible != count {
			t.Fatalf("cache total=%d compatible=%d want=%d: %v", total, compatible, count, err)
		}
	}
	conflict(rebuild, etag, struct{}{})
	checkCache(32, 2)
	// Reuse the first 32 chunks, but never persist the incompatible tail.
	conflict(rebuild, etag, struct{}{})
	input := c.SemanticSearchRequest{Text: "车子保养", SchemaIDs: []string{d.ID}, Limit: 1, Mode: "semantic"}
	conflict("/data/semantic-search", "", input)
	input.Mode = "hybrid"
	conflict("/data/semantic-search", "", input)
	conflict("/data/knowledge/ask", "", input)
	checkCache(32, 2)
	if len(model.inputs) != 33+4 {
		t.Fatalf("expected only one retry per tail, got %d embedded texts", len(model.inputs))
	}
	// A new revision isolates the previous cache and rebuilds all chunks.
	drift.Store(false)
	f.config.Semantic.Embedding.Revision = "stable"
	f.app = NewHandler(f.config)
	index := mutationDecode[c.SemanticIndexResult](t, f.own("POST", rebuild, etag, struct{}{}, 200))
	if index.IndexedChunks != 33 {
		t.Fatalf("incomplete rebuild: %+v", index)
	}
	checkCache(33, 3)
	f.own("POST", "/data/knowledge/ask", "", input, 200)
	// Simulate legacy mixed cached vectors. A cache-only rebuild must also fail.
	if _, err := f.engine.DB().Exec("UPDATE af_data_semantic_vectors SET vector_json='[1,0]' WHERE tenant_id=? AND provider_key=? AND chunk_index=32", f.tenant, semanticProviderKey(f.config.Semantic.Embedding)); err != nil {
		t.Fatal(err)
	}
	before := len(model.inputs)
	conflict(rebuild, etag, struct{}{})
	if len(model.inputs) != before {
		t.Fatal("cache-only rebuild called the model")
	}
}

func TestMySQLSemanticRealEmbeddingParaphrase(t *testing.T) {
	endpoint, name := os.Getenv("ONTOLOGY_TEST_EMBEDDING_URL"), os.Getenv("ONTOLOGY_TEST_EMBEDDING_MODEL")
	if endpoint == "" || name == "" {
		t.Skip("real embedding service not configured; model semantics not verified")
	}
	f := newSavedQueriesFixture(t)
	f.config.Semantic = &SemanticConfig{Embedding: ModelEndpoint{BaseURL: endpoint, Model: name}}
	f.app = NewHandler(f.config)
	d, title, body, _ := semanticSchema(t, f)
	for _, text := range []string{"汽车保养需要定期更换机油，检查轮胎压力和制动系统。", "香蕉是热带水果，富含钾元素，适合作为餐间零食。", "数据库事务通过原子性、一致性、隔离性和持久性保证数据正确。"} {
		f.own("POST", "/data/schemas/"+d.ID+"/instances", "", c.WriteRequest{IdempotencyKey: c.NewID(), Values: map[string]json.RawMessage{title: raw("公开"), body: raw(text)}}, 201)
	}
	result := mutationDecode[c.SemanticSearchResult](t, f.own("POST", "/data/semantic-search", "", c.SemanticSearchRequest{Text: "怎样维护我的轿车？", SchemaIDs: []string{d.ID}, Limit: 1, Mode: "semantic"}, 200))
	if len(result.Data) != 1 || !strings.Contains(result.Data[0].Text, "机油") {
		t.Fatal("real model did not rank semantic paraphrase above unrelated documents")
	}
	t.Logf("real embedding model %s retrieved paraphrase, cosine=%.4f", name, result.Data[0].Score)
	// Exercise real tokenizer capacity with a multi-chunk Chinese document;
	// serving an actual 512-token encoder must not truncate source evidence.
	longText := strings.Repeat("汽车保养需要定期检查机油和轮胎。", 45)
	f.own("POST", "/data/schemas/"+d.ID+"/instances", "", c.WriteRequest{IdempotencyKey: c.NewID(), Values: map[string]json.RawMessage{title: raw("长中文资料"), body: raw(longText)}}, 201)
	longResult := mutationDecode[c.SemanticSearchResult](t, f.own("POST", "/data/semantic-search", "", c.SemanticSearchRequest{Text: "怎样维护汽车？", SchemaIDs: []string{d.ID}, Limit: 10, Mode: "semantic"}, 200))
	chunked := false
	for _, hit := range longResult.Data {
		if hit.ChunkIndex > 0 {
			chunked = true
		}
	}
	if !chunked {
		t.Fatal("real encoder did not index the complete multi-chunk Chinese document")
	}
}

func TestMySQLKnowledgeRealModelsAndCurrentCitation(t *testing.T) {
	embeddingURL, embeddingModel := os.Getenv("ONTOLOGY_TEST_EMBEDDING_URL"), os.Getenv("ONTOLOGY_TEST_EMBEDDING_MODEL")
	answerURL, answerModel := os.Getenv("ONTOLOGY_TEST_KNOWLEDGE_URL"), os.Getenv("ONTOLOGY_TEST_KNOWLEDGE_MODEL")
	if embeddingURL == "" || embeddingModel == "" || answerURL == "" || answerModel == "" {
		t.Skip("real embedding/generation services not configured; model answers not verified")
	}
	f := newSavedQueriesFixture(t)
	configured := map[string]string{
		"ONTOLOGY_EMBEDDING_BASE_URL": embeddingURL, "ONTOLOGY_EMBEDDING_MODEL": embeddingModel,
		"ONTOLOGY_EMBEDDING_PROVIDER": os.Getenv("ONTOLOGY_TEST_EMBEDDING_PROVIDER"),
		"ONTOLOGY_EMBEDDING_API_KEY":  os.Getenv("ONTOLOGY_TEST_EMBEDDING_API_KEY"),
		"ONTOLOGY_KNOWLEDGE_BASE_URL": answerURL, "ONTOLOGY_KNOWLEDGE_MODEL": answerModel,
		"ONTOLOGY_KNOWLEDGE_PROVIDER": os.Getenv("ONTOLOGY_TEST_KNOWLEDGE_PROVIDER"),
		"ONTOLOGY_KNOWLEDGE_API_KEY":  os.Getenv("ONTOLOGY_TEST_KNOWLEDGE_API_KEY"),
	}
	var configErr error
	f.config.Semantic, configErr = SemanticConfigFromEnv(func(name string) string { return configured[name] })
	if configErr != nil {
		t.Fatal("real model test configuration invalid")
	}
	f.app = NewHandler(f.config)
	d, title, body, _ := semanticSchema(t, f)
	var car c.Instance
	for _, text := range []string{"汽车保养需要定期更换机油，检查轮胎压力和制动系统。", "香蕉是热带水果，富含钾元素。"} {
		row := mutationDecode[c.Instance](t, f.own("POST", "/data/schemas/"+d.ID+"/instances", "", c.WriteRequest{IdempotencyKey: c.NewID(), Values: map[string]json.RawMessage{title: raw("公开"), body: raw(text)}}, 201))
		if strings.Contains(text, "机油") {
			car = row
		}
	}
	input := c.SemanticSearchRequest{Text: "车辆应如何保养？", SchemaIDs: []string{d.ID}, Limit: 2, Mode: "semantic"}
	answer := mutationDecode[c.KnowledgeAnswer](t, f.own("POST", "/data/knowledge/ask", "", input, 200))
	if answer.Insufficient || len(answer.Citations) == 0 || answer.Citations[0].RecordID != car.ID || answer.Citations[0].RecordETag != car.ETag || !strings.Contains(answer.Answer, "机油") && !strings.Contains(answer.Answer, "轮胎") {
		t.Fatal("real model failed to answer from and cite the current source")
	}
	t.Logf("real knowledge model %s answered with current source citation", answerModel)
	input.Text = "太阳表面的温度是多少？"
	unsupported := mutationDecode[c.KnowledgeAnswer](t, f.own("POST", "/data/knowledge/ask", "", input, 200))
	if !unsupported.Insufficient || len(unsupported.Citations) != 0 {
		t.Fatal("real model answered an unsupported question")
	}
}

func TestMySQLSemanticCompleteDomainBudgetsBeforeModel(t *testing.T) {
	f := newSavedQueriesFixture(t)
	model := newSemanticModelFixture(t)
	f.config.Semantic = &SemanticConfig{Embedding: ModelEndpoint{BaseURL: model.url, Model: "fixture"}}
	f.app = NewHandler(f.config)
	d, _, body, _ := semanticSchema(t, f)
	input := c.SemanticSearchRequest{Text: "完整范围", SchemaIDs: []string{d.ID}, Limit: 1, Mode: "semantic"}
	insert := "INSERT INTO " + quote(tableName(d.ID)) + " (id,etag,tenant_id," + quote(columnName(body)) + ") VALUES (?,?,?,?)"
	rowID := c.NewID()
	if _, err := f.engine.DB().Exec(insert, rowID, c.NewID(), f.tenant, strings.Repeat("x", semanticMaxTextBytes+1)); err != nil {
		t.Fatal("insert oversized isolated text", err)
	}
	f.own("POST", "/data/semantic-search", "", input, 422)
	if len(model.inputs) != 0 {
		t.Fatal("oversized domain was partially sent to model")
	}
	// More than 1024 chunks but less than 2MiB rejects as a complete-domain
	// budget, never a successful first-1024 semantic search.
	if _, err := f.engine.DB().Exec("UPDATE "+quote(tableName(d.ID))+" SET "+quote(columnName(body))+"=? WHERE id=?", strings.Repeat("x", 540000), rowID); err != nil {
		t.Fatal(err)
	}
	f.own("POST", "/data/semantic-search", "", input, 422)
	if len(model.inputs) != 0 {
		t.Fatal("chunk budget leaked partial model input")
	}
	if _, err := f.engine.DB().Exec("DELETE FROM "+quote(tableName(d.ID))+" WHERE tenant_id=?", f.tenant); err != nil {
		t.Fatal(err)
	}
	values, args := make([]string, semanticMaxRows+1), []any{}
	for i := range values {
		values[i] = "(?,?,?,?)"
		args = append(args, c.NewID(), c.NewID(), f.tenant, "row")
	}
	if _, err := f.engine.DB().Exec(strings.TrimSuffix(insert, "(?,?,?,?)")+strings.Join(values, ","), args...); err != nil {
		t.Fatal("insert isolated row domain", err)
	}
	f.own("POST", "/data/semantic-search", "", input, 422)
	if len(model.inputs) != 0 {
		t.Fatal("record budget leaked partial model input")
	}
}
