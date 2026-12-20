package integration_test

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"

	c "github.com/wuhy80/AgentForge-Ontology/contracts"
	data "github.com/wuhy80/AgentForge-Ontology/services/data"
)

type semanticInferenceFixture struct {
	config     *data.SemanticConfig
	chatBefore func()
}

// The service is a protocol fixture. Model quality is verified separately with
// ONTOLOGY_TEST_EMBEDDING_URL, never inferred from this deterministic response.
func newSemanticInferenceFixture(t *testing.T) *semanticInferenceFixture {
	f := &semanticInferenceFixture{}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Cookie") != "" || r.Header.Get("X-CSRF-Token") != "" {
			t.Error("user credentials sent to knowledge model")
		}
		w.Header().Set("Content-Type", "application/json")
		if r.URL.Path == "/embeddings" {
			var request struct {
				Input []string `json:"input"`
			}
			if json.NewDecoder(r.Body).Decode(&request) != nil {
				w.WriteHeader(400)
				return
			}
			rows := []any{}
			for i, text := range request.Input {
				if strings.Contains(text, "隐藏秘密") {
					t.Error("unauthorized content sent to embedding model")
				}
				vector := []float64{1, 0, 0}
				if strings.Contains(text, "香蕉") {
					vector = []float64{0, 1, 0}
				}
				rows = append(rows, map[string]any{"index": i, "embedding": vector})
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"data": rows})
			return
		}
		if r.URL.Path == "/chat/completions" {
			var request struct {
				Messages []struct {
					Content string `json:"content"`
				} `json:"messages"`
			}
			if json.NewDecoder(r.Body).Decode(&request) != nil || len(request.Messages) < 2 {
				w.WriteHeader(400)
				return
			}
			var payload struct {
				Evidence []struct {
					ID string `json:"id"`
				} `json:"evidence"`
			}
			if json.Unmarshal([]byte(request.Messages[len(request.Messages)-1].Content), &payload) != nil || len(payload.Evidence) == 0 {
				w.WriteHeader(400)
				return
			}
			if f.chatBefore != nil {
				f.chatBefore()
			}
			content, _ := json.Marshal(map[string]any{"answer": "根据资料，应检查轮胎压力。", "citationIds": []string{payload.Evidence[0].ID}, "insufficient": false})
			_ = json.NewEncoder(w).Encode(map[string]any{"choices": []any{map[string]any{"finish_reason": "stop", "message": map[string]string{"content": string(content)}}}})
			return
		}
		w.WriteHeader(404)
	}))
	t.Cleanup(server.Close)
	f.config = &data.SemanticConfig{Embedding: data.ModelEndpoint{BaseURL: server.URL, Model: "semantic-integration-fixture"}, Answer: data.ModelEndpoint{BaseURL: server.URL, Model: "knowledge-integration-fixture"}}
	return f
}

func verifySemanticSearch(t *testing.T, admin, foreign *publicSecurityHTTP, meta, base, tenant, password string, login func(string, string) *publicSecurityHTTP, publish func(c.Definition) c.CurrentDefinition, inference *semanticInferenceFixture) {
	t.Helper()
	title, text, secret := c.NewID(), c.NewID(), c.NewID()
	model := publish(c.Definition{Kind: c.KindSchema, Name: "语义检索联调条目", Schema: &c.Schema{Mode: "schema_2_db", StorageLayout: "single", Properties: []c.Property{
		{ID: title, Name: "可见范围", DataType: "string"}, {ID: text, Name: "正文", DataType: "text"}, {ID: secret, Name: "秘密资料", DataType: "text"},
	}, Indexes: []c.Index{{ID: c.NewID(), Name: "正文全文", Type: "fulltext", FieldIDs: []string{text}}, {ID: c.NewID(), Name: "秘密全文", Type: "fulltext", FieldIDs: []string{secret}}}}})
	var row c.Instance
	admin.request("POST", base+"/data/schemas/"+model.Definition.ID+"/instances", c.WriteRequest{IdempotencyKey: c.NewID(), Values: map[string]json.RawMessage{title: raw("公开"), text: raw("汽车保养应检查轮胎压力。"), secret: raw("隐藏秘密: 不可发送给模型")}}, nil, 201, &row)
	admin.request("POST", base+"/data/schemas/"+model.Definition.ID+"/instances", c.WriteRequest{IdempotencyKey: c.NewID(), Values: map[string]json.RawMessage{title: raw("隐藏"), text: raw("隐藏秘密: 另一条汽车资料"), secret: raw("隐藏秘密")}}, nil, 201, nil)
	var role c.Role
	admin.request("POST", meta+"/metadata/admin/roles", c.RoleInput{Name: "语义检索受限读者"}, nil, 201, &role)
	admin.request("POST", meta+"/metadata/admin/users", c.UserInput{Username: "semantic-reader", DisplayName: "语义读者", Password: password, Enabled: true, RoleIDs: []string{role.ID}}, nil, 201, nil)
	var policy c.PolicyRecord
	admin.request("GET", meta+"/metadata/admin/policy", nil, nil, 200, &policy)
	policy.Current.Rules = append(policy.Current.Rules, c.PermissionRule{ID: c.NewID(), RoleID: role.ID, Effect: "allow", Operation: "instance.query", ResourceID: model.Definition.ID, ReadFields: []string{title, text}, RowFilter: &c.Expression{Op: "eq", Field: title, Value: raw("公开")}})
	policyHeaders := admin.request("PUT", meta+"/metadata/admin/policy", policy.Current, map[string]string{"If-Match": strconv.Quote(policy.ETag)}, 200, nil)
	admin.request("POST", meta+"/metadata/admin/policy/publish", nil, map[string]string{"If-Match": policyHeaders.Get("ETag")}, 200, nil)
	reader := login(tenant, "semantic-reader")
	reader.t = t
	directoryPath := base + "/data/query/context?limit=1&schemaId=" + model.Definition.ID
	var directory c.QueryContext
	reader.request("GET", directoryPath, nil, nil, 200, &directory)
	if len(directory.Models) != 1 || directory.Models[0].SchemaID != model.Definition.ID || len(directory.Models[0].Fields) != 2 {
		t.Fatal("semantic directory did not reflect the restricted reader's field grants")
	}
	for _, field := range directory.Models[0].Fields {
		if field.ID != title && field.ID != text || field.Searchable != (field.ID == text) || field.SemanticSearchable != (field.ID == text) {
			t.Fatal("unexpected full-text or semantic field eligibility")
		}
	}
	input := c.SemanticSearchRequest{Text: "车辆维护", SchemaIDs: []string{model.Definition.ID}, Limit: 10, Mode: "hybrid"}
	var result c.SemanticSearchResult
	reader.request("POST", base+"/data/semantic-search", input, nil, 200, &result)
	if len(result.Data) != 1 || result.Data[0].RecordID != row.ID || result.Data[0].RecordETag != row.ETag || result.Data[0].FieldID != text || result.Mode != "hybrid" {
		t.Fatal("real row/field authorization did not constrain semantic hits")
	}
	foreign.request("POST", base+"/data/semantic-search", input, nil, 404, nil)
	reader.request("POST", base+"/data/schemas/"+model.Definition.ID+"/semantic-index/rebuild", struct{}{}, map[string]string{"If-Match": strconv.Quote(model.ETag)}, 403, nil)
	var answer c.KnowledgeAnswer
	reader.request("POST", base+"/data/knowledge/ask", input, nil, 200, &answer)
	if answer.Insufficient || len(answer.Citations) != 1 || answer.Citations[0].ID != result.Data[0].ID {
		t.Fatal("knowledge citation changed concrete current source")
	}
	reader.request("POST", base+"/data/semantic-search", input, map[string]string{"X-CSRF-Token": "invalid"}, 403, nil)
	updated := c.Instance{}
	admin.request("PATCH", base+"/data/schemas/"+model.Definition.ID+"/instances/"+row.ID, c.WriteRequest{Values: map[string]json.RawMessage{text: raw("更新后的汽车资料：需要更换机油。")}}, map[string]string{"If-Match": strconv.Quote(row.ETag)}, 200, &updated)
	reader.request("POST", base+"/data/semantic-search", input, nil, 200, &result)
	if len(result.Data) != 1 || result.Data[0].RecordETag != updated.ETag || strings.Contains(result.Data[0].Text, "轮胎") {
		t.Fatal("semantic cache did not follow real record update")
	}
	// Revoke while the model is executing: a valid generated answer must not
	// cross the final real session/OPA authorization check.
	inference.chatBefore = func() {
		admin.request("GET", meta+"/metadata/admin/policy", nil, nil, 200, &policy)
		var rules []c.PermissionRule
		for _, rule := range policy.Current.Rules {
			if rule.RoleID != role.ID {
				rules = append(rules, rule)
			}
		}
		policy.Current.Rules = rules
		headers := admin.request("PUT", meta+"/metadata/admin/policy", policy.Current, map[string]string{"If-Match": strconv.Quote(policy.ETag)}, 200, nil)
		admin.request("POST", meta+"/metadata/admin/policy/publish", nil, map[string]string{"If-Match": headers.Get("ETag")}, 200, nil)
		inference.chatBefore = nil
	}
	reader.request("POST", base+"/data/knowledge/ask", input, nil, 403, nil)
	reader = login(tenant, "semantic-reader")
	reader.t = t
	var revoked c.QueryContext
	reader.request("GET", directoryPath, nil, nil, 200, &revoked)
	if len(revoked.Models) != 0 {
		t.Fatal("revoked semantic model still listed")
	}
	reader.request("POST", base+"/data/semantic-search", input, nil, 403, nil)
}
