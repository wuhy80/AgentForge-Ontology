package data

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	c "github.com/wuhy80/AgentForge-Ontology/contracts"
	"github.com/wuhy80/AgentForge-Ontology/libs/platform"
)

func TestSemanticEligibility(t *testing.T) {
	for _, schema := range []*c.Schema{
		nil,
		{Mode: "schema_2_db", StorageLayout: "single", StorageBinding: &c.StorageBinding{}},
		{Mode: "db_2_schema", StorageLayout: "single"},
		{Mode: "schema_2_db", StorageLayout: "partitioned"},
	} {
		if semanticStorageEligible(schema) {
			t.Errorf("unsupported semantic storage: %+v", schema)
		}
	}
	for _, field := range []c.Property{
		{DataType: "text", Deprecated: true},
		{DataType: "text", Calculation: &c.Calculation{}},
		{DataType: "text", FileKind: c.FilePropertyAttachment},
	} {
		if semanticFieldEligible(field) {
			t.Errorf("unsupported semantic field: %+v", field)
		}
	}
}

func TestSemanticQueryContextFieldJSON(t *testing.T) {
	d := c.Definition{Schema: &c.Schema{
		Mode: "schema_2_db", StorageLayout: "single",
		Properties: []c.Property{{ID: "body", DataType: "text"}, {ID: "title", DataType: "string"}},
		Indexes:    []c.Index{{Type: "fulltext", FieldIDs: []string{"body"}}},
	}}
	for id, want := range map[string]bool{"body": true, "title": false} {
		model := queryContextModel(d, c.Decision{Allow: true, ReadFields: []string{id}}, "知识库")
		if len(model.Fields) != 1 || model.Fields[0].ID != id || model.Fields[0].SemanticSearchable != want {
			t.Fatalf("unexpected visible fields: %+v", model.Fields)
		}
		encoded, err := json.Marshal(model.Fields[0])
		if err != nil || strings.Contains(string(encoded), `"semanticSearchable"`) != want {
			t.Fatalf("unexpected semanticSearchable encoding: %s (%v)", encoded, err)
		}
	}
}

func semanticExternalSchema(t *testing.T, f *mappedIntegrationFixture, category string) c.Definition {
	t.Helper()
	table := physical("semantic_ext_", c.NewID())
	f.createTable(0, table, "tenant VARCHAR(128) NOT NULL, id BIGINT NOT NULL, body LONGTEXT NOT NULL, PRIMARY KEY(tenant,id)")
	conn, restore, err := openSearchConnection(f.ctx, f.dbs[0])
	if err != nil {
		t.Fatal(err)
	}
	_, err = conn.ExecContext(f.ctx, "ALTER TABLE "+f.qualified(0, table)+" ADD FULLTEXT INDEX body_search (body) WITH PARSER ngram")
	restore()
	if err != nil {
		t.Fatal(err)
	}
	f.exec(0, "INSERT INTO "+f.qualified(0, table)+" (tenant,id,body) VALUES (?,?,?)", f.tenant, 1, "外部知识图谱")
	source, body := f.sources[0].ID, c.NewID()
	d := c.Definition{
		ID: c.NewID(), TenantID: f.tenant, CategoryID: category, GroupID: c.NewID(), Kind: c.KindSchema, Name: "外部笔记",
		Schema: &c.Schema{
			Mode: "db_2_schema", StorageLayout: "single",
			StorageBinding: &c.StorageBinding{DataSourceID: source, Table: table, IDColumn: "id", TenantColumn: "tenant"},
			Properties:     []c.Property{{ID: body, Name: "正文", DataType: "longtext", Required: true, Mapping: &c.PropertyMapping{DataSourceID: source, Column: "body"}}},
			Indexes:        []c.Index{{ID: c.NewID(), Name: "正文全文", Type: "fulltext", FieldIDs: []string{body}}},
		},
	}
	publishRowDefinition(t, f, d)
	return d
}

func TestMySQLSemanticQueryContextEligibility(t *testing.T) {
	f := newSavedQueriesFixture(t)
	managed, title, body, private := semanticSchema(t, f)
	external := semanticExternalSchema(t, f.mappedIntegrationFixture, managed.CategoryID)
	externalBody := external.Schema.Properties[0].ID
	f.authorize = func(req c.AuthorizationRequest) c.Decision {
		grant := f.decision
		if req.Operation == "instance.query" && req.ResourceID == managed.ID {
			grant.ReadFields = []string{title, body}
		}
		return grant
	}

	// The directory and the final authorization check use the same field grants.
	metadata := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !serveBusinessDirectoryFixture(t, w, r, []c.Definition{managed, external}, func(d c.Definition) c.Decision {
			return f.authorize(c.AuthorizationRequest{Operation: "instance.query", ResourceID: d.ID})
		}) {
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(metadata.Close)
	cfg := f.config
	cfg.MetadataURL = metadata.URL
	directory := NewHandler(cfg)
	readContext := func(query string) c.QueryContext {
		t.Helper()
		r := httptest.NewRequest("GET", "/data/query/context?"+query, nil)
		r.AddCookie(&http.Cookie{Name: platform.SessionCookieName, Value: strings.Repeat("s", 64)})
		r = r.WithContext(platform.WithPrincipal(f.ctx, c.Principal{TenantID: f.tenant, Subject: "saved-owner"}))
		w := httptest.NewRecorder()
		directory.ServeHTTP(w, r)
		if w.Code != 200 || strings.Contains(w.Body.String(), private) || strings.Contains(w.Body.String(), "秘密") {
			t.Fatalf("unexpected directory response: %d %s", w.Code, w.Body)
		}
		return mutationDecode[c.QueryContext](t, w)
	}

	mixed := readContext("categoryId=" + managed.CategoryID)
	fields := map[string]c.QueryContextField{}
	for _, model := range mixed.Models {
		for _, field := range model.Fields {
			fields[field.ID] = field
		}
	}
	if len(mixed.Models) != 2 || len(fields) != 3 {
		t.Fatalf("unexpected mixed directory: %+v", mixed)
	}
	checkField := func(id string, searchable, semantic bool) {
		t.Helper()
		field, ok := fields[id]
		if !ok || field.Searchable != searchable || field.SemanticSearchable != semantic {
			t.Fatalf("field %s: expected searchable=%t semanticSearchable=%t, got %+v", id, searchable, semantic, field)
		}
	}
	checkField(title, false, false)
	checkField(body, true, true)
	checkField(externalBody, true, false)
	only := readContext("schemaId=" + external.ID)
	if len(only.Models) != 1 || only.Models[0].SchemaID != external.ID || len(only.Models[0].Fields) != 1 ||
		!only.Models[0].Fields[0].Searchable || only.Models[0].Fields[0].SemanticSearchable {
		t.Fatalf("external-only directory must retain full-text search only: %+v", only)
	}
	if hidden := readContext("search=秘密"); len(hidden.Models) != 0 {
		t.Fatal("an unreadable indexed field made its model discoverable")
	}

	search := c.SearchRequest{Text: "知识图谱", SchemaIDs: []string{external.ID}, Limit: 5}
	hits := mutationDecode[c.SearchResult](t, f.own("POST", "/data/search", "", search, 200))
	if len(hits.Data) != 1 || hits.Data[0].SchemaID != external.ID {
		t.Fatal("external full-text index was not usable")
	}
	model := newSemanticModelFixture(t)
	f.config.Semantic = &SemanticConfig{Embedding: ModelEndpoint{BaseURL: model.url, Model: "fixture"}, Answer: ModelEndpoint{BaseURL: model.url, Model: "fixture-chat"}}
	f.app = NewHandler(f.config)
	for _, ids := range [][]string{{external.ID}, {managed.ID, external.ID}} {
		for _, mode := range []string{"semantic", "hybrid"} {
			input := c.SemanticSearchRequest{Text: search.Text, SchemaIDs: ids, Limit: 5, Mode: mode}
			for _, path := range []string{"/data/semantic-search", "/data/knowledge/ask"} {
				failure := mutationDecode[c.Error](t, f.own("POST", path, "", input, 422))
				if failure.Code != "semantic_storage_unsupported" {
					t.Fatalf("%s %s %v: unexpected rejection %s", path, mode, ids, failure.Code)
				}
			}
		}
	}
	if len(model.inputs) != 0 {
		t.Fatal("external semantic request reached the embedding model")
	}
}
