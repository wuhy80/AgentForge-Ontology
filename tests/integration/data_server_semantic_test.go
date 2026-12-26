package integration_test

import (
	"encoding/json"
	"net/url"
	"strings"
	"testing"

	c "github.com/wuhy80/AgentForge-Ontology/contracts"
)

// Only the restarted Data process gets model configuration. The shared
// httptest fixture rejects user credentials and embeddings of 隐藏秘密.
func dataServerSemanticEnv(t *testing.T) []string {
	t.Helper()
	cfg := newSemanticInferenceFixture(t).config
	for _, endpoint := range []string{cfg.Embedding.BaseURL, cfg.Answer.BaseURL} {
		address, ok := strings.CutPrefix(endpoint, "http://")
		if !ok || !metadataProcessAddress(address) {
			t.Fatal("expected a loopback model fixture")
		}
	}
	return []string{
		"ONTOLOGY_EMBEDDING_PROVIDER=openai-compatible",
		"ONTOLOGY_EMBEDDING_BASE_URL=" + cfg.Embedding.BaseURL,
		"ONTOLOGY_EMBEDDING_MODEL=" + cfg.Embedding.Model,
		"ONTOLOGY_KNOWLEDGE_PROVIDER=openai-compatible",
		"ONTOLOGY_KNOWLEDGE_BASE_URL=" + cfg.Answer.BaseURL,
		"ONTOLOGY_KNOWLEDGE_MODEL=" + cfg.Answer.Model,
	}
}

func verifyDataServerSemantic(t *testing.T, admin, data, reader metadataProcessBrowser, roleID string,
	publish func(string, *c.Schema) c.CurrentDefinition) c.SemanticSearchRequest {
	scope, body, private := c.NewID(), c.NewID(), c.NewID()
	model := publish("运输手册", &c.Schema{Properties: []c.Property{
		{ID: scope, Name: "可见范围", DataType: "string", Required: true},
		{ID: body, Name: "正文", DataType: "text", Required: true},
		{ID: private, Name: "内部备注", DataType: "text", Nullable: true},
	}, Indexes: []c.Index{
		{ID: c.NewID(), Name: "正文全文", Type: "fulltext", FieldIDs: []string{body}},
		{ID: c.NewID(), Name: "备注全文", Type: "fulltext", FieldIDs: []string{private}},
	}})
	id := model.Definition.ID
	schema := "/data/schemas/" + url.PathEscape(id)
	insert := func(visibility, text, note string) c.Instance {
		t.Helper()
		values := map[string]json.RawMessage{scope: raw(visibility), body: raw(text)}
		if note != "" {
			values[private] = raw(note)
		}
		var row c.Instance
		data.call("POST", schema+"/instances", c.WriteRequest{IdempotencyKey: c.NewID(), Values: values}, 201, &row)
		if row.ID == "" || row.ETag == "" || row.SchemaID != id {
			t.Fatal("invalid semantic test record")
		}
		for field, value := range values {
			if string(row.Values[field]) != string(value) {
				t.Fatal("semantic test record did not retain the supplied fields")
			}
		}
		return row
	}

	// Populate one cold chunk before adding the restricted data. The admin
	// is allowed to index every row and field, unlike the reader below.
	tires := insert("公开", "运输香蕉前应检查轮胎压力。", "")
	rebuild := schema + "/semantic-index/rebuild"
	var mismatch c.Error
	data.withIfMatch(tires.ETag).call("POST", rebuild, struct{}{}, 412, &mismatch)
	if mismatch.Code != "etag_mismatch" {
		t.Fatal("unexpected rejection for a record ETag on semantic rebuild")
	}
	var index c.SemanticIndexResult
	data.callIfMatch("POST", rebuild, model.ETag, struct{}{}, &index)
	if index.SchemaID != id || index.IndexedChunks != 1 || index.Scope != "current-authorization" {
		t.Fatal("unexpected semantic rebuild coverage")
	}
	oil := insert("公开", "车辆保养需要定期更换机油。", "隐藏秘密：轮胎压力内部备注")
	insert("内部", "隐藏秘密：轮胎压力内部记录", "")

	input := c.SemanticSearchRequest{SchemaIDs: []string{id}, CategoryID: model.Definition.CategoryID,
		Text: "轮胎压力", Mode: "semantic", Limit: 2}
	reader.call("POST", "/data/semantic-search", input, 403, nil)
	var policy, draft c.PolicyRecord
	admin.call("GET", "/metadata/admin/policy", nil, 200, &policy)
	policy.Current.Rules = append(policy.Current.Rules, c.PermissionRule{
		ID: c.NewID(), RoleID: roleID, Effect: "allow", Operation: "instance.query", ResourceID: id,
		ReadFields: []string{scope, body}, RowFilter: &c.Expression{Op: "eq", Field: scope, Value: raw("公开")},
	})
	admin.callIfMatch("PUT", "/metadata/admin/policy", policy.ETag, policy.Current, &draft)
	admin.callIfMatch("POST", "/metadata/admin/policy/publish", draft.ETag, nil, nil)
	reader.withIfMatch(model.ETag).call("POST", rebuild, struct{}{}, 403, nil)
	withoutCSRF := reader
	withoutCSRF.csrf = ""
	withoutCSRF.call("POST", "/data/semantic-search", input, 403, nil)

	var directory c.QueryContext
	reader.call("GET", "/data/query/context?limit=1&schemaId="+url.QueryEscape(id), nil, 200, &directory)
	if len(directory.Models) != 1 || directory.Models[0].SchemaID != id || len(directory.Models[0].Fields) != 2 ||
		directory.Models[0].Fields[0].ID == directory.Models[0].Fields[1].ID {
		t.Fatal("unexpected authorized semantic directory")
	}
	for _, field := range directory.Models[0].Fields {
		if field.ID != scope && field.ID != body || field.Searchable != (field.ID == body) || field.SemanticSearchable != (field.ID == body) {
			t.Fatal("unexpected authorized full-text or semantic field")
		}
	}
	var keyword c.SearchResult
	reader.call("POST", "/data/search", c.SearchRequest{SchemaIDs: input.SchemaIDs, CategoryID: input.CategoryID,
		Text: input.Text, Limit: input.Limit}, 200, &keyword)
	if keyword.HasMore || len(keyword.Data) != 1 || keyword.Data[0].SchemaID != id || keyword.Data[0].ID != tires.ID ||
		len(keyword.Data[0].Fields) != 1 || keyword.Data[0].Fields[0].FieldID != body {
		t.Fatal("full-text search did not respect the reader's row and field grants")
	}

	// The fixture gives 香蕉 an orthogonal vector. Only the tire entry
	// matches the keywords, so hybrid fusion must reverse the vector order.
	search := func(first, second c.Instance) c.SemanticHit {
		t.Helper()
		var result c.SemanticSearchResult
		reader.call("POST", "/data/semantic-search", input, 200, &result)
		if result.Mode != input.Mode || result.HasMore || len(result.Data) != 2 {
			t.Fatalf("unexpected %s search mode or authorized scope", input.Mode)
		}
		for i, row := range []c.Instance{first, second} {
			hit := result.Data[i]
			if hit.ID == "" || hit.SchemaID != id || hit.FieldID != body || hit.RecordID != row.ID ||
				hit.RecordETag != row.ETag || hit.ChunkIndex != 0 || string(raw(hit.Text)) != string(row.Values[body]) {
				t.Fatalf("unexpected %s evidence at rank %d", input.Mode, i+1)
			}
		}
		return result.Data[0]
	}
	search(oil, tires)
	input.Mode = "hybrid"
	first := search(tires, oil)
	var updated c.Instance
	revised := raw("装载香蕉后应检查轮胎压力和胎纹。")
	data.callIfMatch("PATCH", schema+"/instances/"+url.PathEscape(tires.ID), tires.ETag,
		c.WriteRequest{Values: map[string]json.RawMessage{body: revised}}, &updated)
	if updated.ID != tires.ID || updated.ETag == "" || updated.ETag == tires.ETag || string(updated.Values[body]) != string(revised) {
		t.Fatal("semantic test record was not updated")
	}
	current := search(updated, oil)
	if current.ID == first.ID {
		t.Fatal("semantic evidence did not follow the record update")
	}
	var answer c.KnowledgeAnswer
	reader.call("POST", "/data/knowledge/ask", input, 200, &answer)
	if answer.Insufficient || !strings.Contains(answer.Answer, "轮胎压力") || len(answer.Citations) != 1 || answer.Citations[0] != current {
		t.Fatal("knowledge answer did not cite the current authorized hybrid hit")
	}
	return input
}
