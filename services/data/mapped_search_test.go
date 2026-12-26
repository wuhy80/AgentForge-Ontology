package data

import (
	"encoding/json"
	"slices"
	"strings"
	"testing"

	c "github.com/wuhy80/AgentForge-Ontology/contracts"
)

func TestMappedFulltextSearchDispatch(t *testing.T) {
	d, tables := mappedFixture()
	d.Schema.Properties = tables[0].properties
	d.Schema.Indexes = []c.Index{{ID: c.NewID(), Type: "fulltext", FieldIDs: []string{testFieldCode}}}
	if err := validatePostgresMappedSchema(d); err != nil {
		t.Fatalf("single-table mapped search rejected: %v", err)
	}
	invalid := cloneMigrationDefinition(d)
	invalid.Schema.StorageBinding = &c.StorageBinding{}
	assertImportProblem(t, validatePostgresMappedSchema(invalid), "invalid_fulltext_index")
	tables[0].catalog.Columns[0].DataType, tables[0].catalog.Columns[0].DatabaseType = "int64", "bigint"
	grant := allowed()
	grant.RowFilter = &c.Expression{Op: "eq", Field: testFieldDept, Value: raw("D1")}
	model := searchModel{current: c.CurrentDefinition{Definition: d}, decision: grant, fields: searchFields(d, grant), tables: tables[:1]}
	terms := []string{"知识图谱"}
	for _, postgres := range []bool{false, true} {
		statement, args, err := model.compile(postgres, d.TenantID, terms, "2", 2)
		if err != nil {
			t.Fatal(err)
		}
		for _, part := range []string{
			"MATCH(`code`) AGAINST (? IN BOOLEAN MODE)", "FROM `business`.`equipment`",
			"BINARY `tenant`=BINARY ?", "BINARY `department` = ?", "`entity_id`>? ORDER BY `entity_id` LIMIT ?",
		} {
			if !strings.Contains(statement, part) {
				t.Fatalf("missing %s in mapped search: %s", part, statement)
			}
		}
		if !slices.Equal(args, []any{searchPhrase(terms), terms[0], d.TenantID, "D1", searchPhrase(terms), int64(2), 2}) {
			t.Fatalf("unexpected mapped search bindings: %v", args)
		}
	}
	sqlite := &mappedTable{source: c.DataSource{Driver: "sqlite"}}
	for _, unsupported := range [][]*mappedTable{nil, tables, tables[1:], {sqlite}} {
		model.tables = unsupported
		_, _, err := model.compile(true, d.TenantID, terms, "", 1)
		assertImportProblem(t, err, "search_storage_unsupported")
	}
	managed := testDefinition()
	managed.Schema.Indexes = d.Schema.Indexes
	model = searchModel{current: c.CurrentDefinition{Definition: managed}, decision: grant, fields: searchFields(managed, grant)}
	statement, _, err := model.compile(true, managed.TenantID, terms, "", 1)
	if err != nil || !strings.Contains(statement, "public.af_data_bigrams(") || strings.Contains(statement, "?") {
		t.Fatalf("expected managed PostgreSQL search: %s, %v", statement, err)
	}
}

func TestMySQLMappedFulltextReadOnlyAndMixedPagination(t *testing.T) {
	testMappedFulltextReadOnlyAndMixedPagination(t, "mysql")
}

func TestPostgreSQLMappedFulltextReadOnlyAndMixedPagination(t *testing.T) {
	testMappedFulltextReadOnlyAndMixedPagination(t, "postgresql")
}

func testMappedFulltextReadOnlyAndMixedPagination(t *testing.T, platformDriver string) {
	t.Helper()
	dsn := sourceIntegrationDSN("mysql", "MYSQL_TEST_DSN")
	f := newMappedPlatformSourcePair(t, platformDriver, "mysql", dsn, "mysql", dsn)
	table := "search_" + strings.ReplaceAll(c.NewID(), "-", "")[:16]
	f.createTable(0, table, "tenant VARCHAR(128) COLLATE utf8mb4_0900_ai_ci NOT NULL,id BIGINT NOT NULL,title VARCHAR(255) NOT NULL,body LONGTEXT NOT NULL,secret TEXT NOT NULL,PRIMARY KEY(tenant,id)")
	// This DDL belongs only to isolated source fixture setup, never publication.
	conn, restore, err := openSearchConnection(f.ctx, f.dbs[0])
	if err != nil {
		t.Fatal(err)
	}
	for _, column := range []string{"body", "secret"} {
		if _, err = conn.ExecContext(f.ctx, "ALTER TABLE "+f.qualified(0, table)+" ADD FULLTEXT INDEX "+column+"_search ("+column+") WITH PARSER ngram"); err != nil {
			break
		}
	}
	restore()
	if err != nil {
		t.Fatal(err)
	}
	for _, row := range []struct {
		tenant              string
		id                  int
		title, body, secret string
	}{
		{f.tenant, 2, "公开二", "学习知识图谱", ""}, {f.tenant, 10, "公开十", "知识图谱与中文", ""}, {f.tenant, 3, "隐藏", "知识图谱", ""},
		{f.tenant, 4, "私有命中", "普通内容", "知识图谱"}, {strings.ToUpper(f.tenant), 5, "跨租户", "知识图谱", ""},
	} {
		f.exec(0, "INSERT INTO "+f.qualified(0, table)+" (tenant,id,title,body,secret) VALUES (?,?,?,?,?)", row.tenant, row.id, row.title, row.body, row.secret)
	}
	field := func(name, typ string) c.Property {
		return c.Property{ID: c.NewID(), Name: name, DataType: typ, Required: true, Mapping: &c.PropertyMapping{DataSourceID: f.sources[0].ID, Column: map[string]string{"标题": "title", "正文": "body", "内部": "secret"}[name]}}
	}
	title, body, secret := field("标题", "string"), field("正文", "longtext"), field("内部", "text")
	d := c.Definition{ID: c.NewID(), TenantID: f.tenant, CategoryID: c.NewID(), GroupID: c.NewID(), Name: "外部笔记", Kind: c.KindSchema, Schema: &c.Schema{Mode: "db_2_schema", StorageLayout: "single", StorageBinding: &c.StorageBinding{DataSourceID: f.sources[0].ID, Table: table, IDColumn: "id", TenantColumn: "tenant"}, Properties: []c.Property{title, body, secret}}}
	publishRowDefinition(t, f, d)
	before := f.current[d.ID].ETag
	d = cloneMigrationDefinition(d)
	d.Schema.Indexes = []c.Index{{ID: c.NewID(), Name: "全文正文", Type: "fulltext", FieldIDs: []string{body.ID}}, {ID: c.NewID(), Name: "全文内部", Type: "fulltext", FieldIDs: []string{secret.ID}}}
	op := c.NewID()
	prepared := f.prepare(d, before, op)
	if prepared.Code != 200 {
		t.Fatalf("append existing source index: %d %s", prepared.Code, prepared.Body)
	}
	var plan c.PrepareResult
	if json.Unmarshal(prepared.Body.Bytes(), &plan) != nil || len(plan.Statements) != 0 {
		t.Fatal("reverse publication generated source DDL")
	}
	f.activate(d, op)
	rebuild := f.requestETag("POST", "/data/schemas/"+d.ID+"/search-index/rebuild", struct{}{}, false, f.current[d.ID].ETag)
	if rebuild.Code != 422 || mutationDecode[c.Error](t, rebuild).Code != "search_unavailable" {
		t.Fatalf("unexpected mapped index rebuild response: %d %s", rebuild.Code, rebuild.Body)
	}
	f.authorize = func(req c.AuthorizationRequest) c.Decision {
		decision := f.decision
		if req.ResourceID == d.ID && req.Operation == "instance.query" {
			decision.ReadFields = []string{title.ID, body.ID}
			decision.RowFilter = &c.Expression{Op: "ne", Field: title.ID, Value: raw("隐藏")}
		}
		return decision
	}
	defaultBody := c.NewID()
	defaultModel := c.Definition{ID: c.NewID(), TenantID: f.tenant, CategoryID: d.CategoryID, GroupID: d.GroupID, Name: "平台笔记", Kind: c.KindSchema, Schema: &c.Schema{Mode: "schema_2_db", StorageLayout: "single", Properties: []c.Property{{ID: defaultBody, Name: "正文", DataType: "longtext"}}, Indexes: []c.Index{{ID: c.NewID(), Name: "全文正文", Type: "fulltext", FieldIDs: []string{defaultBody}}}}}
	publishRowDefinition(t, f, defaultModel)
	t.Cleanup(func() {
		if _, err := f.engine.DB().Exec(f.platformSQL("DROP TABLE IF EXISTS " + quote(tableName(defaultModel.ID)))); err != nil {
			t.Errorf("clean up managed search table: %v", err)
		}
	})
	created := f.request("POST", "/data/schemas/"+defaultModel.ID+"/instances", c.WriteRequest{IdempotencyKey: c.NewID(), Values: map[string]json.RawMessage{defaultBody: raw("知识图谱平台")}}, false)
	if created.Code != 201 {
		t.Fatalf("default row: %s", created.Body)
	}
	request := c.SearchRequest{Text: "知识图谱", SchemaIDs: []string{d.ID, defaultModel.ID}, Limit: 1, CategoryID: d.CategoryID}
	managedID := mutationDecode[c.Instance](t, created).ID
	type expectedHit struct{ schema, id, field string }
	want := []expectedHit{{d.ID, "2", body.ID}, {d.ID, "10", body.ID}, {defaultModel.ID, managedID, defaultBody}}
	if defaultModel.ID < d.ID {
		want = []expectedHit{want[2], want[0], want[1]}
	}
	var cursor string
	for i, expected := range want {
		response := f.request("POST", "/data/search", request, false)
		if response.Code != 200 {
			t.Fatalf("search: %d %s", response.Code, response.Body)
		}
		var page c.SearchResult
		if err := json.Unmarshal(response.Body.Bytes(), &page); err != nil {
			t.Fatal(err)
		}
		if len(page.Data) != 1 || page.HasMore != (i < len(want)-1) || page.HasMore != (page.NextCursor != "") {
			t.Fatalf("invalid mixed search page %d", i+1)
		}
		hit := page.Data[0]
		if hit.SchemaID != expected.schema || hit.ID != expected.id || len(hit.Fields) != 1 || hit.Fields[0].FieldID != expected.field {
			t.Fatalf("unexpected model, numeric order or field grant on page %d", i+1)
		}
		if i == 0 {
			cursor = page.NextCursor
		}
		request.Cursor = page.NextCursor
	}
	// A changed physical catalog invalidates old continuation, even if logical IDs stay stable.
	f.exec(0, "ALTER TABLE "+f.qualified(0, table)+" ADD INDEX title_lookup (title)")
	request.Cursor = cursor
	if response := f.request("POST", "/data/search", request, false); response.Code != 422 || mutationDecode[c.Error](t, response).Code != "invalid_cursor" {
		t.Fatalf("unexpected stale catalog response: %d %s", response.Code, response.Body)
	}
	request.Cursor = ""
	f.exec(0, "UPDATE "+f.qualified(0, table)+" SET body='已修改' WHERE tenant=? AND id=2", f.tenant)
	f.exec(0, "DELETE FROM "+f.qualified(0, table)+" WHERE tenant=? AND id=10", f.tenant)
	request.SchemaIDs = []string{d.ID}
	if result := f.request("POST", "/data/search", request, false); result.Code != 200 || !strings.Contains(result.Body.String(), `"data":[]`) {
		t.Fatalf("source writes not reflected: %s", result.Body)
	}
	// Source parser drift must not silently switch token semantics.
	f.exec(0, "ALTER TABLE "+f.qualified(0, table)+" DROP INDEX body_search")
	f.exec(0, "ALTER TABLE "+f.qualified(0, table)+" ADD FULLTEXT INDEX body_search (body)")
	if response := f.request("POST", "/data/search", request, false); response.Code != 409 || mutationDecode[c.Error](t, response).Code != "search_index_changed" {
		t.Fatalf("unexpected parser drift response: %d %s", response.Code, response.Body)
	}
}
