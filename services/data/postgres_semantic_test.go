package data

import (
	"context"
	"encoding/json"
	"net/http/httptest"
	"os"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	c "github.com/wuhy80/AgentForge-Ontology/contracts"
)

const (
	pgSemanticSearch = "/data/semantic-search"
	pgSemanticAsk    = "/data/knowledge/ask"
)

func pgSemanticRebuild(id string) string {
	return "/data/schemas/" + id + "/semantic-index/rebuild"
}

type pgSemanticFixture struct {
	*fulltextFixture
	fake        *semanticModelFixture
	config      SemanticConfig
	denyPublish atomic.Bool
}

func newPGSemanticFixture(t *testing.T) *pgSemanticFixture {
	t.Helper()
	f := &pgSemanticFixture{}
	f.fulltextFixture = newFulltextFixture(t, "postgresql", func(cfg *Config) {
		f.fake = newSemanticModelFixture(t)
		f.config = SemanticConfig{
			Embedding: ModelEndpoint{BaseURL: f.fake.url, Model: "fixture"},
			Answer:    ModelEndpoint{BaseURL: f.fake.url, Model: "fixture-chat"},
		}
		cfg.Semantic = &f.config
		auth := cfg.Authorizer
		cfg.Authorizer = authorizerFunc(func(ctx context.Context, p c.Principal, req c.AuthorizationRequest) (c.Decision, error) {
			if req.Operation == "definition.publish" && f.denyPublish.Load() {
				return c.Decision{}, nil
			}
			return auth.Authorize(ctx, p, req)
		})
	})
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		if _, err := f.engine.DB().ExecContext(ctx, "DELETE FROM public.af_data_semantic_vectors WHERE tenant_id=$1", f.tenant); err != nil {
			t.Errorf("clean up semantic vectors: %T", err)
		}
	})
	return f
}

func (f *fulltextFixture) semanticPost(path, etag string, body any, status int) *httptest.ResponseRecorder {
	f.t.Helper()
	w := f.call("POST", path, body, etag, status)
	if w.Header().Get("Cache-Control") != "no-store" {
		f.t.Fatalf("cacheable response from %s", path)
	}
	return w
}

func (f *fulltextFixture) rejectSemantic(path, etag string, body any, status int, code string) {
	f.t.Helper()
	w := f.semanticPost(path, etag, body, status)
	failure := mutationDecode[struct {
		c.Error
		Data, Answer, Citations, IndexedChunks json.RawMessage
	}](f.t, w)
	if failure.Code != code || failure.Data != nil || failure.Answer != nil || failure.Citations != nil || failure.IndexedChunks != nil {
		f.t.Fatalf("%s: expected %s without partial results, got %q", path, code, failure.Code)
	}
}

func (f *fulltextFixture) rejectSemanticReads(req c.SemanticSearchRequest, status int, code string) {
	f.t.Helper()
	for _, mode := range []string{"semantic", "hybrid"} {
		req.Mode = mode
		for _, path := range []string{pgSemanticSearch, pgSemanticAsk} {
			f.rejectSemantic(path, "", req, status, code)
		}
	}
}

func (f *pgSemanticFixture) retrieve(req c.SemanticSearchRequest) c.SemanticSearchResult {
	f.t.Helper()
	result := mutationDecode[c.SemanticSearchResult](f.t, f.semanticPost(pgSemanticSearch, "", req, 200))
	if result.Mode != req.Mode || len(result.Data) > req.Limit {
		f.t.Fatal("semantic search changed mode or exceeded the requested limit")
	}
	return result
}

func (f *pgSemanticFixture) ask(req c.SemanticSearchRequest) c.KnowledgeAnswer {
	f.t.Helper()
	return mutationDecode[c.KnowledgeAnswer](f.t, f.semanticPost(pgSemanticAsk, "", req, 200))
}

func (f *pgSemanticFixture) rebuild(m fulltextModel, chunks int) {
	f.t.Helper()
	w := f.semanticPost(pgSemanticRebuild(m.ID), digest(m.Definition), struct{}{}, 200)
	result := mutationDecode[c.SemanticIndexResult](f.t, w)
	if result.SchemaID != m.ID || result.Scope != "current-authorization" || result.IndexedChunks != chunks {
		f.t.Fatalf("unexpected rebuild scope or count: got %d chunks, want %d", result.IndexedChunks, chunks)
	}
}

func (f *pgSemanticFixture) checkCache(m fulltextModel, count, dimension int) {
	f.t.Helper()
	var total, compatible int
	err := f.engine.DB().QueryRowContext(f.t.Context(), `SELECT count(*), count(*) FILTER (WHERE jsonb_array_length(vector_json::jsonb)=$4)
		FROM public.af_data_semantic_vectors WHERE tenant_id=$1 AND schema_id=$2 AND provider_key=$3`,
		f.tenant, m.ID, semanticProviderKey(f.config.Embedding), dimension).Scan(&total, &compatible)
	if err != nil || total != count || compatible != count {
		f.t.Fatalf("cached %d vectors, %d with dimension %d, want %d: %T", total, compatible, dimension, count, err)
	}
}

func TestPostgreSQLSemanticSearchHybridAndKnowledge(t *testing.T) {
	f := newPGSemanticFixture(t)
	m := f.model(c.NewID(), "知识条目")
	f.publishModel(m.Definition, "")
	const carText, fruitText = "汽车保养需要定期检查轮胎。", "香蕉 banana 是水果。"
	car := f.insert(m, "车辆", carText, "私人备注")
	fruit := f.insert(m, "水果", fruitText, nil)
	f.insert(m, "隐藏", "汽车隐藏记录", nil)
	other := managedReadFixture{engine: f.engine, d: m.Definition}
	other.insert(t, c.NewID(), car.ID, map[string]any{m.title: "车辆", m.body: "其他租户的汽车"})

	// Filtering uses an unreadable title. Only the two visible bodies may
	// reach the model, even with an identical record ID in another tenant.
	grant := c.Decision{Allow: true, State: "reader", ReadFields: []string{m.body},
		RowFilter: &c.Expression{Op: "ne", Field: m.title, Value: raw("隐藏")}}
	f.query = func(string) c.Decision { return grant }
	req := c.SemanticSearchRequest{Text: "车子 banana", SchemaIDs: []string{m.ID}, CategoryID: m.CategoryID, Limit: 1, Mode: "semantic"}
	first := f.retrieve(req)
	if len(first.Data) != 1 || !first.HasMore {
		t.Fatal("top one should leave another authorized chunk")
	}
	hit := first.Data[0]
	if hit.ID == "" || hit.SchemaID != m.ID || hit.SchemaName != m.Name || hit.RecordID != car.ID || hit.RecordETag != car.ETag ||
		hit.FieldID != m.body || hit.FieldName != "正文" || hit.ChunkIndex != 0 || hit.Text != carText || hit.Score != 1 {
		t.Fatal("semantic search did not identify the current car evidence")
	}
	if len(f.fake.inputs) != 3 || !slices.Contains(f.fake.inputs, carText) || !slices.Contains(f.fake.inputs, fruitText) || !slices.Contains(f.fake.inputs, req.Text) {
		t.Fatal("model did not receive exactly the authorized bodies and question")
	}
	f.checkCache(m, 2, 3)

	// The vector favors the car, while only the fruit matches a lexical term.
	req.Mode, req.Limit = "hybrid", 10
	mixed := f.retrieve(req)
	if len(mixed.Data) != 2 || mixed.HasMore || mixed.Data[0].RecordID != fruit.ID || mixed.Data[0].Text != fruitText ||
		mixed.Data[1].ID != hit.ID || mixed.Data[0].Score <= mixed.Data[1].Score {
		t.Fatal("hybrid ranking did not incorporate lexical evidence in the same authorized domain")
	}
	req.Text = "车子如何保养？"
	answer := f.ask(req)
	if answer.Insufficient || !strings.Contains(answer.Answer, "轮胎") || len(answer.Citations) != 1 {
		t.Fatal("missing grounded answer")
	}
	citation := answer.Citations[0]
	if citation.ID != hit.ID || citation.RecordID != car.ID || citation.RecordETag != car.ETag || citation.SchemaID != m.ID ||
		citation.FieldID != m.body || citation.Text != carText {
		t.Fatal("citation did not map back to the current authorized chunk")
	}
	f.rebuild(m, 2)
	if !slices.Equal(f.fake.inputs[3:], []string{"车子 banana", req.Text}) {
		t.Fatal("hybrid search, knowledge or warm rebuild re-embedded cached documents")
	}

	grant.RowFilter = &c.Expression{Op: "eq", Field: m.title, Value: raw("不存在")}
	if empty := f.retrieve(req); len(empty.Data) != 0 || empty.HasMore {
		t.Fatal("row revocation did not remove cached hits")
	}
	if empty := f.ask(req); !empty.Insufficient || len(empty.Citations) != 0 {
		t.Fatal("empty authorized domain returned citations")
	}
	grant.ReadFields = []string{m.title}
	f.rejectSemanticReads(req, 403, "semantic_fields_unavailable")
	f.rejectSemantic(pgSemanticRebuild(m.ID), digest(m.Definition), struct{}{}, 403, "semantic_fields_unavailable")
	f.checkCache(m, 2, 3)
}

func TestPostgreSQLSemanticCacheUpdateAndPruning(t *testing.T) {
	f := newPGSemanticFixture(t)
	m := f.model(c.NewID(), "缓存更新")
	f.publishModel(m.Definition, "")
	row := f.insert(m, "保留", "香蕉是水果", "私人备注")
	deleted := f.insert(m, "删除", "水果图鉴", nil)
	other := managedReadFixture{engine: f.engine, d: m.Definition}
	other.insert(t, c.NewID(), deleted.ID, map[string]any{m.title: "其他租户", m.body: "水果图鉴"})
	f.rebuild(m, 3)
	f.checkCache(m, 3, 3)

	path := "/data/schemas/" + m.ID + "/instances/"
	const replacement = "汽车保养要检查轮胎"
	patch := c.WriteRequest{Values: map[string]json.RawMessage{m.body: raw(replacement)}}
	updated := mutationDecode[c.Instance](t, f.call("PATCH", path+row.ID, patch, row.ETag, 200))
	f.call("DELETE", path+deleted.ID, nil, deleted.ETag, 204)
	// Seed an obsolete field on the live record independently of the deleted row.
	_, err := f.engine.DB().ExecContext(t.Context(), `INSERT INTO public.af_data_semantic_vectors
		(tenant_id,schema_id,entity_id,field_id,chunk_index,provider_key,content_hash,vector_json)
		SELECT tenant_id,schema_id,entity_id,$4,chunk_index,provider_key,content_hash,vector_json
		FROM public.af_data_semantic_vectors WHERE tenant_id=$1 AND schema_id=$2 AND field_id=$3`,
		f.tenant, m.ID, m.private, c.NewID())
	if err != nil {
		t.Fatalf("seed obsolete field: %T", err)
	}

	grant := c.Decision{Allow: true, State: "limited", ReadFields: []string{m.body}}
	f.query = func(string) c.Decision { return grant }
	req := c.SemanticSearchRequest{Text: "车子保养", SchemaIDs: []string{m.ID}, Limit: 10, Mode: "semantic"}
	before := len(f.fake.inputs)
	result := f.retrieve(req)
	if updated.ETag == row.ETag || len(result.Data) != 1 || result.Data[0].RecordID != row.ID || result.Data[0].RecordETag != updated.ETag ||
		result.Data[0].Text != replacement || result.Data[0].Score != 1 {
		t.Fatal("updated body, embedding or ETag was stale, or deleted evidence survived")
	}
	answer := f.ask(req)
	if answer.Insufficient || !slices.Equal(answer.Citations, result.Data) ||
		!slices.Equal(f.fake.inputs[before:], []string{replacement, req.Text, req.Text}) {
		t.Fatal("answer did not reuse the updated vector and cite the current evidence")
	}
	f.checkCache(m, 4, 3)
	grant.ReadFields = []string{"*"}
	grant.RowFilter = &c.Expression{Op: "eq", Field: m.title, Value: raw("保留")}
	f.rebuild(m, 2)
	f.checkCache(m, 4, 3)

	// Only a complete scan may prune both obsolete keys. The deleted ID
	// still exists under another tenant and must not keep our vector alive.
	f.query = nil
	before = len(f.fake.inputs)
	f.rebuild(m, 2)
	f.checkCache(m, 2, 3)
	f.rebuild(m, 2)
	if len(f.fake.inputs) != before {
		t.Fatal("pruning discarded a current vector")
	}
}

func TestPostgreSQLSemanticRebuildAndRevocation(t *testing.T) {
	f := newPGSemanticFixture(t)
	m := f.model(c.NewID(), "重建授权")
	initial := f.publishModel(m.Definition, "")
	f.insert(m, "车辆", "汽车保养需要检查轮胎", "未授权备注")
	m.Definition = cloneMigrationDefinition(m.Definition)
	m.Schema.Indexes = append(m.Schema.Indexes, c.Index{ID: c.NewID(), Name: "标题全文", Type: "fulltext", FieldIDs: []string{m.title}})
	current := f.publishModel(m.Definition, initial.Digest)
	path := pgSemanticRebuild(m.ID)
	var changed atomic.Bool
	f.query = func(string) c.Decision {
		grant := c.Decision{Allow: true, State: "reader", ReadFields: []string{m.body}}
		if changed.Load() {
			grant.State = "revoked"
			grant.ReadFields = []string{m.title}
		}
		return grant
	}
	for _, etag := range []string{"", initial.Digest} {
		f.rejectSemantic(path, etag, struct{}{}, 412, "etag_mismatch")
	}
	f.denyPublish.Store(true)
	f.rejectSemantic(path, current.Digest, struct{}{}, 403, "forbidden")
	if len(f.fake.inputs) != 0 {
		t.Fatal("invalid rebuild reached the model")
	}
	f.checkCache(m, 0, 3)
	f.denyPublish.Store(false)
	f.fake.before = func() { f.denyPublish.Store(true) }
	f.rejectSemantic(path, current.Digest, struct{}{}, 403, "forbidden")
	f.fake.before = nil
	f.denyPublish.Store(false)
	f.rebuild(m, 1)
	f.checkCache(m, 1, 3)

	req := c.SemanticSearchRequest{Text: "车子如何保养", SchemaIDs: []string{m.ID}, Limit: 1, Mode: "hybrid"}
	f.fake.before = func() { changed.Store(true) }
	f.rejectSemantic(pgSemanticSearch, "", req, 409, "authorization_changed")
	changed.Store(false)
	// With warm documents, the second call is generation. Revoke access to
	// the body after retrieval and ensure no finished answer is delivered.
	var calls atomic.Int32
	f.fake.before = func() {
		if calls.Add(1) == 2 {
			changed.Store(true)
		}
	}
	f.rejectSemantic(pgSemanticAsk, "", req, 409, "authorization_changed")
	f.fake.before = nil
	f.query = func(string) c.Decision { return c.Decision{} }
	f.rejectSemanticReads(req, 403, "forbidden")
	f.rejectSemantic(path, current.Digest, struct{}{}, 403, "forbidden")
	if calls.Load() != 2 {
		t.Fatal("authorization change did not occur during generation")
	}
}

func TestPostgreSQLSemanticUnconfigured(t *testing.T) {
	f := newPGFulltextFixture(t)
	m := f.model(c.NewID(), "未配置语义")
	f.publishModel(m.Definition, "")
	req := c.SemanticSearchRequest{Text: "知识检索", SchemaIDs: []string{m.ID}, Limit: 1}
	f.rejectSemanticReads(req, 503, "semantic_unconfigured")
	f.rejectSemantic(pgSemanticRebuild(m.ID), digest(m.Definition), struct{}{}, 503, "semantic_unconfigured")
}

func TestPostgreSQLSemanticModelFailure(t *testing.T) {
	f := newPGSemanticFixture(t)
	m := f.model(c.NewID(), "模型故障")
	f.publishModel(m.Definition, "")
	row := f.insert(m, "公开", "汽车保养", nil)
	req := c.SemanticSearchRequest{Text: "汽车保养", SchemaIDs: []string{m.ID}, Limit: 1, Mode: "hybrid"}
	// An exact keyword match must not hide an unavailable embedding model.
	f.fake.failed = true
	f.rejectSemanticReads(req, 503, "model_unavailable")
	f.rejectSemantic(pgSemanticRebuild(m.ID), digest(m.Definition), struct{}{}, 503, "model_unavailable")
	f.checkCache(m, 0, 3)
	f.fake.failed = false
	f.config.Answer = ModelEndpoint{}
	f.rejectSemantic(pgSemanticAsk, "", req, 503, "knowledge_unconfigured")
	if got := f.retrieve(req); len(got.Data) != 1 || got.Data[0].RecordID != row.ID {
		t.Fatal("embedding-only configuration did not restore retrieval")
	}
}

func TestPostgreSQLSemanticRejectsExternalStorage(t *testing.T) {
	f := newPGSemanticFixture(t)
	m := f.model(c.NewID(), "托管笔记")
	f.publishModel(m.Definition, "")
	f.insert(m, "公开", "可检索的知识", nil)

	// Supply only authoritative metadata. A mapped definition must fail
	// before resolving any external source, even alongside a valid model.
	ext := f.model(m.CategoryID, "外部笔记")
	source := c.NewID()
	ext.Schema.Mode = "db_2_schema"
	ext.Schema.StorageBinding = &c.StorageBinding{DataSourceID: source, Table: "notes", IDColumn: "id", TenantColumn: "tenant"}
	ext.Schema.Properties = []c.Property{{ID: ext.body, Name: "正文", DataType: "longtext", Required: true,
		Mapping: &c.PropertyMapping{DataSourceID: source, Column: "body"}}}
	ext.Schema.Indexes = ext.Schema.Indexes[:1]
	f.setCurrent(ext.Definition, "active")
	for _, ids := range [][]string{{ext.ID}, {m.ID, ext.ID}} {
		req := c.SemanticSearchRequest{Text: "知识检索", SchemaIDs: ids, CategoryID: m.CategoryID, Limit: 1}
		f.rejectSemanticReads(req, 422, "semantic_storage_unsupported")
	}
	f.rejectSemantic(pgSemanticRebuild(ext.ID), digest(ext.Definition), struct{}{}, 422, "semantic_storage_unsupported")
	if len(f.fake.inputs) != 0 {
		t.Fatal("unsupported selection was partially embedded")
	}
	f.checkCache(m, 0, 3)
}

func TestPostgreSQLSemanticMissingIndex(t *testing.T) {
	f := newPGSemanticFixture(t)
	m := f.model(c.NewID(), "索引漂移")
	f.publishModel(m.Definition, "")
	f.insert(m, "知识", "知识图谱", nil)
	f.rebuild(m, 1)
	spec, err := postgresManagedTable(m.Definition)
	if err != nil {
		t.Fatal(err)
	}
	i := slices.IndexFunc(spec.indexes, func(index pgManagedIndex) bool {
		return index.fulltext && slices.Equal(index.columns, []string{columnName(m.body)})
	})
	if i < 0 {
		t.Fatal("no body GIN index in the managed schema")
	}
	if _, err := f.engine.DB().ExecContext(t.Context(), "DROP INDEX public."+pgManagedIdent(spec.indexes[i].name)); err != nil {
		t.Fatalf("drop fixture index: %T", err)
	}
	before := len(f.fake.inputs)
	req := c.SemanticSearchRequest{Text: "知识图谱", SchemaIDs: []string{m.ID}, Limit: 1}
	f.rejectSemanticReads(req, 409, "search_index_changed")
	f.rejectSemantic(pgSemanticRebuild(m.ID), digest(m.Definition), struct{}{}, 409, "search_index_changed")
	if len(f.fake.inputs) != before {
		t.Fatal("warm cache bypassed the missing index")
	}
}

func TestPostgreSQLSemanticDimensionAcrossBatchesAndCache(t *testing.T) {
	f := newPGSemanticFixture(t)
	m := f.model(c.NewID(), "分批重建")
	f.publishModel(m.Definition, "")
	// A full batch followed by one overlapping tail. Every chunk contains
	// 汽车, so both the 2D and 3D versions have a nonzero norm.
	text := strings.Repeat("汽车", (semanticChunkSize+31*(semanticChunkSize-semanticOverlap))/2) + "尾"
	if len(splitSemanticText(text)) != 33 {
		t.Fatal("expected exactly 33 fixture chunks")
	}
	f.insert(m, "车辆", text, nil)
	path, etag := pgSemanticRebuild(m.ID), digest(m.Definition)
	var calls atomic.Int32
	f.fake.embedding = func(_ int, v []float64) []float64 {
		if calls.Add(1) == 1 {
			return v[:2]
		}
		return v
	}
	f.rejectSemantic(path, etag, struct{}{}, 502, "invalid_embedding")
	f.checkCache(m, 0, 3)

	f.fake.embedding = func(batch int, v []float64) []float64 {
		if batch == 32 {
			return v[:2]
		}
		return v
	}
	f.rejectSemantic(path, etag, struct{}{}, 409, "embedding_model_changed")
	f.checkCache(m, 32, 2)
	before := len(f.fake.inputs)
	f.rejectSemantic(path, etag, struct{}{}, 409, "embedding_model_changed")
	req := c.SemanticSearchRequest{Text: "车辆保养", SchemaIDs: []string{m.ID}, Limit: 1, Mode: "semantic"}
	f.rejectSemanticReads(req, 409, "embedding_model_changed")
	if len(f.fake.inputs)-before != 5 {
		t.Fatal("each retry should embed only the incompatible tail")
	}
	f.checkCache(m, 32, 2)

	// A different revision must rebuild all chunks under a separate key.
	f.fake.embedding = nil
	f.config.Embedding.Revision = "stable"
	before = len(f.fake.inputs)
	f.rebuild(m, 33)
	f.checkCache(m, 33, 3)
	if len(f.fake.inputs)-before != 33 {
		t.Fatal("new revision reused old embeddings")
	}
	if result := f.retrieve(req); len(result.Data) != 1 || !result.HasMore {
		t.Fatal("stable revision did not restore search")
	}
	f.fake.embedding = func(_ int, v []float64) []float64 { return v[:2] }
	f.rejectSemanticReads(req, 409, "embedding_model_changed")
	f.fake.embedding = nil

	// Cache-only rebuilds must also detect mixed historical dimensions.
	if _, err := f.engine.DB().ExecContext(t.Context(), `UPDATE public.af_data_semantic_vectors SET vector_json='[1,0]'
		WHERE tenant_id=$1 AND schema_id=$2 AND provider_key=$3 AND chunk_index=32`,
		f.tenant, m.ID, semanticProviderKey(f.config.Embedding)); err != nil {
		t.Fatalf("seed incompatible cached dimension: %T", err)
	}
	before = len(f.fake.inputs)
	f.rejectSemantic(path, etag, struct{}{}, 409, "embedding_model_changed")
	f.rejectSemanticReads(req, 409, "embedding_model_changed")
	if len(f.fake.inputs) != before {
		t.Fatal("mixed cached dimensions reached the model")
	}
}

func TestPostgreSQLSemanticCompleteDomainBudgets(t *testing.T) {
	if os.Getenv("DATA_POSTGRES_MANAGED_TEST_DSN") == "" {
		t.Skip("set DATA_POSTGRES_MANAGED_TEST_DSN for an isolated Data platform database")
	}
	for _, budget := range []string{"rows", "chunks", "bytes"} {
		t.Run(budget, func(t *testing.T) {
			f := newPGSemanticFixture(t)
			category := c.NewID()
			a, b := f.model(category, "首个模型"), f.model(category, "第二模型")
			if a.ID > b.ID {
				a, b = b, a
			}
			f.publishModel(a.Definition, "")
			f.publishModel(b.Definition, "")
			first := f.insert(a, "公开", "汽车", nil)
			// Each model fits separately. Even limit=1 cannot bypass the
			// cumulative budget by returning the first model's result.
			seed := managedReadFixture{engine: f.engine, d: b.Definition}
			switch budget {
			case "rows":
				table := "public." + pgManagedIdent(tableName(b.ID))
				_, err := f.engine.DB().ExecContext(t.Context(), "INSERT INTO "+table+" (tenant_id,id,etag,"+
					pgManagedIdent(columnName(b.title))+","+pgManagedIdent(columnName(b.body))+
					") SELECT $1,i::text,'etag','受限','内容' FROM generate_series(1,$2::integer) i", f.tenant, semanticMaxRows)
				if err != nil {
					t.Fatalf("seed row budget: %T", err)
				}
			case "chunks":
				size := semanticChunkSize + (semanticMaxChunks-1)*(semanticChunkSize-semanticOverlap)
				seed.insert(t, f.tenant, c.NewID(), map[string]any{b.title: "受限", b.body: strings.Repeat("x", size)})
			case "bytes":
				// Unicode whitespace counts in octets but produces no chunks.
				padding := strings.Repeat("\u3000", semanticMaxTextBytes/3)
				seed.insert(t, f.tenant, c.NewID(), map[string]any{b.title: "受限", b.body: padding})
			}
			req := c.SemanticSearchRequest{Text: "车辆", SchemaIDs: []string{a.ID, b.ID}, CategoryID: category, Limit: 1, Mode: "hybrid"}
			f.rejectSemanticReads(req, 422, "semantic_budget")
			// Overflow b alone as well, so the rebuild route is covered.
			f.insert(b, "受限", "汽车", nil)
			f.rejectSemantic(pgSemanticRebuild(b.ID), digest(b.Definition), struct{}{}, 422, "semantic_budget")
			if len(f.fake.inputs) != 0 {
				t.Fatal("over-budget request sent partial model input")
			}
			f.checkCache(a, 0, 3)
			f.checkCache(b, 0, 3)

			// Only authorized rows consume the budget.
			f.query = func(id string) c.Decision {
				grant := c.Decision{Allow: true, State: "reader", ReadFields: []string{"*"}}
				if id == b.ID {
					grant.RowFilter = &c.Expression{Op: "eq", Field: b.title, Value: raw("公开")}
				}
				return grant
			}
			if got := f.retrieve(req); len(got.Data) != 1 || got.HasMore || got.Data[0].RecordID != first.ID {
				t.Fatal("hidden rows counted against the authorized domain")
			}
		})
	}
}
