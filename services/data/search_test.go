package data

import (
	"encoding/json"
	"strings"
	"testing"

	c "github.com/wuhy80/AgentForge-Ontology/contracts"
)

func TestSearchTokensAndFragments(t *testing.T) {
	for _, bad := range []string{"a", "中", "!!!", strings.Repeat("字", 129), "一 二", "aa bb cc dd ee ff gg hh ii"} {
		if _, err := searchTokens(bad); err == nil {
			t.Fatalf("accepted invalid search: %q", bad)
		}
	}
	terms, err := searchTokens("知识图谱 + ontology")
	if err != nil || len(terms) != 2 || searchPhrase(terms) != `+"知识图谱" +"ontology"` {
		t.Fatal("terms changed")
	}
	parts := searchFragments("<script>知识图谱</script>", terms)
	if len(parts) != 3 || parts[0].Text != "<script>" || !parts[1].Match || parts[2].Text != "</script>" {
		t.Fatal("fragments changed content")
	}
}

func TestMySQLFulltextPublicationSearchAndAuthorization(t *testing.T) {
	f := newSavedQueriesFixture(t)
	title, body, private := c.NewID(), c.NewID(), c.NewID()
	schema := c.Definition{ID: c.NewID(), TenantID: f.tenant, CategoryID: c.NewID(), GroupID: c.NewID(), Name: "知识条目", Kind: c.KindSchema, Schema: &c.Schema{
		Mode: "schema_2_db", StorageLayout: "single", Properties: []c.Property{
			{ID: title, Name: "标题", DataType: "string"},
			{ID: body, Name: "正文", DataType: "longtext", Nullable: true},
			{ID: private, Name: "私有", DataType: "text", Nullable: true},
		}, Indexes: []c.Index{{ID: c.NewID(), Name: "正文全文", Type: "fulltext", FieldIDs: []string{body}}, {ID: c.NewID(), Name: "私有全文", Type: "fulltext", FieldIDs: []string{private}}}}}
	publishRowDefinition(t, f.mappedIntegrationFixture, schema)
	t.Cleanup(func() { _, _ = f.engine.DB().Exec("DROP TABLE IF EXISTS " + quote(tableName(schema.ID))) })
	insert := func(name, text, secret string) c.Instance {
		w := f.own("POST", "/data/schemas/"+schema.ID+"/instances", "", c.WriteRequest{IdempotencyKey: c.NewID(), Values: map[string]json.RawMessage{title: raw(name), body: raw(text), private: raw(secret)}}, 201)
		return mutationDecode[c.Instance](t, w)
	}
	a := insert("公开A", "知识图谱 the ontology <script>", "")
	b := insert("公开B", "学习知识图谱与智能体。", "")
	hidden := insert("隐藏", "知识图谱不公开", "")
	secret := insert("仅私有命中", "普通内容", "知识图谱")
	req := c.SearchRequest{Text: "知识图谱", SchemaIDs: []string{schema.ID}, Limit: 1, CategoryID: schema.CategoryID}
	search := func() c.SearchResult {
		return mutationDecode[c.SearchResult](t, f.own("POST", "/data/search", "", req, 200))
	}
	f.authorize = func(r c.AuthorizationRequest) c.Decision {
		d := f.decision
		if r.ResourceID == schema.ID && r.Operation == "instance.query" {
			d.ReadFields = []string{title, body}
			d.RowFilter = &c.Expression{Op: "ne", Field: title, Value: raw("隐藏")}
		}
		return d
	}
	got := map[string]bool{}
	first := search()
	if !first.HasMore || len(first.Data) != 1 {
		t.Fatalf("first page wrong: %+v", first)
	}
	got[first.Data[0].ID] = true
	req.Cursor = first.NextCursor
	second := search()
	if second.HasMore || len(second.Data) != 1 {
		t.Fatalf("second page wrong: %+v", second)
	}
	got[second.Data[0].ID] = true
	if !got[a.ID] || !got[b.ID] || got[hidden.ID] || got[secret.ID] {
		t.Fatal("row or field grant leaked")
	}
	for _, hit := range append(first.Data, second.Data...) {
		if len(hit.Fields) != 1 || hit.Fields[0].FieldID != body {
			t.Fatal("hidden field exposed")
		}
		found := false
		for _, fragment := range hit.Fields[0].Fragments {
			found = found || fragment.Match
		}
		if !found {
			t.Fatal("highlight missing")
		}
	}
	req.Cursor = ""
	req.Text = "the ontology"
	if result := search(); len(result.Data) != 1 || result.Data[0].ID != a.ID {
		t.Fatal("English words or stopword setting changed")
	}
	req.Text = "知识图谱"
	// Normal writes synchronously maintain the native index.
	f.own("PATCH", "/data/schemas/"+schema.ID+"/instances/"+a.ID, a.ETag, c.WriteRequest{Values: map[string]json.RawMessage{body: raw("已经更新为别的内容")}}, 200)
	if result := search(); len(result.Data) != 1 || result.Data[0].ID != b.ID {
		t.Fatal("update not visible to fulltext")
	}
	f.own("DELETE", "/data/schemas/"+schema.ID+"/instances/"+b.ID, b.ETag, nil, 204)
	if result := search(); len(result.Data) != 0 {
		t.Fatal("deleted hit retained")
	}
	req.Cursor = first.NextCursor
	f.authorize = func(r c.AuthorizationRequest) c.Decision {
		d := f.decision
		if r.ResourceID == schema.ID && r.Operation == "instance.query" {
			d.ReadFields = []string{private}
		}
		return d
	}
	f.own("POST", "/data/search", "", req, 422)
	req.Cursor = ""
	result := search()
	if len(result.Data) != 1 || result.Data[0].ID != secret.ID {
		t.Fatal("changed field grant not applied")
	}
	// Append a new fulltext index to an existing model through recovery-aware publication.
	old := schema
	schema.Schema = &c.Schema{}
	*schema.Schema = *old.Schema
	schema.Schema.Indexes = append(append([]c.Index{}, old.Schema.Indexes...), c.Index{ID: c.NewID(), Name: "标题全文", Type: "fulltext", FieldIDs: []string{title}})
	op := c.NewID()
	response := f.prepare(schema, f.current[schema.ID].ETag, op)
	if response.Code != 200 {
		t.Fatalf("append fulltext: %d %s", response.Code, response.Body)
	}
	f.activate(schema, op)
	if err := verifyTable(f.ctx, f.engine.DB(), schema); err != nil {
		t.Fatal(err)
	}
	f.authorize = func(r c.AuthorizationRequest) c.Decision {
		d := f.decision
		if r.ResourceID == schema.ID && r.Operation == "instance.query" {
			d.ReadFields = []string{title}
		}
		return d
	}
	req.Text = "公开"
	result = search()
	if len(result.Data) != 1 || result.Data[0].ID != a.ID {
		t.Fatal("appended index not searchable")
	}
}

func TestMySQLFulltextRebuildAndResume(t *testing.T) {
	f := newSavedQueriesFixture(t)
	d := f.definition
	// Add an index to an existing string field.
	d.Schema.Indexes = append(d.Schema.Indexes, c.Index{ID: c.NewID(), Name: "状态全文", Type: "fulltext", FieldIDs: []string{d.Schema.Properties[1].ID}})
	op := c.NewID()
	response := f.prepare(d, f.current[d.ID].ETag, op)
	if response.Code != 200 {
		t.Fatalf("append: %s", response.Body)
	}
	f.activate(d, op)
	path := "/data/schemas/" + d.ID + "/search-index/rebuild"
	f.own("POST", path, "stale", map[string]any{}, 412)
	current := f.current[d.ID]
	f.own("POST", path, current.ETag, map[string]any{}, 200)
	// Fail the final outbox write after the physical rebuild. The gate must stay
	// closed until the same operation is retried successfully.
	trigger := physical("ft_fail_", c.NewID())
	statement := "CREATE TRIGGER " + quote(trigger) + " BEFORE INSERT ON af_data_outbox FOR EACH ROW BEGIN IF NEW.tenant_id='" + f.tenant + "' AND NEW.event_type='search.rebuilt' THEN SIGNAL SQLSTATE '45000' SET MESSAGE_TEXT='injected rebuild completion failure'; END IF; END"
	if _, err := f.engine.DB().Exec(statement); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _, _ = f.engine.DB().Exec("DROP TRIGGER IF EXISTS " + quote(trigger)) })
	f.own("POST", path, current.ETag, map[string]any{}, 503)
	var paused string
	if err := f.engine.DB().QueryRow("SELECT status FROM af_data_gates WHERE tenant_id=? AND definition_id=?", f.tenant, d.ID).Scan(&paused); err != nil || paused != "reindexing" {
		t.Fatal("failed rebuild reopened the gate")
	}
	f.own("POST", "/data/search", "", c.SearchRequest{Text: "状态", SchemaIDs: []string{d.ID}, Limit: 1}, 409)
	if _, err := f.engine.DB().Exec("DROP TRIGGER " + quote(trigger)); err != nil {
		t.Fatal(err)
	}
	f.own("POST", path, current.ETag, map[string]any{}, 200)
	var state string
	if err := f.engine.DB().QueryRow("SELECT status FROM af_data_gates WHERE tenant_id=? AND definition_id=?", f.tenant, d.ID).Scan(&state); err != nil || state != "ready" {
		t.Fatal("rebuild did not reopen reads")
	}
}
