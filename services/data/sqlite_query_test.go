package data

import (
	"database/sql"
	"encoding/json"
	"path/filepath"
	"strings"
	"testing"

	c "github.com/wuhy80/AgentForge-Ontology/contracts"
)

func TestSQLiteMappedPublicationQuery(t *testing.T) {
	for _, platform := range []string{"postgresql", "mysql"} {
		t.Run(platform, func(t *testing.T) { testSQLiteMappedQuery(t, newMappedRegistryFixture(t, platform)) })
	}
}

func testSQLiteMappedQuery(t *testing.T, f *mappedIntegrationFixture) {
	path := filepath.Join(t.TempDir(), "private.db")
	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	_, err = db.Exec(`CREATE TABLE notes(id INTEGER PRIMARY KEY, title TEXT NOT NULL, score INT NOT NULL) STRICT;
 INSERT INTO notes VALUES(9007199254740993,'Alpha',7),(9007199254740994,'Another',7),(3,'alpha',8),(4,'Also',2)`)
	if err != nil {
		t.Fatal(err)
	}
	rawConfig, _ := json.Marshal([]sqliteSource{{ID: "notes", Name: "笔记", Path: path, Tenant: f.tenant, AllowMapping: true}})
	f.config.SQLiteSources, err = ParseSQLiteSources(string(rawConfig))
	if err != nil {
		t.Fatal(err)
	}
	f.app = NewHandler(f.config)
	for _, path := range []string{"/data/sources?view=select", "/data/sources/sqlite:notes/tables", "/data/sources/sqlite:notes/tables/notes"} {
		w := f.request("GET", path, nil, false)
		if w.Code != 200 || !strings.Contains(w.Body.String(), "notes") || strings.Contains(w.Body.String(), "private.db") {
			t.Fatalf("catalog %d %s", w.Code, w.Body)
		}
	}
	const source = "sqlite:notes"
	title, score := c.NewID(), c.NewID()
	d := c.Definition{ID: c.NewID(), TenantID: f.tenant, CategoryID: c.NewID(), GroupID: c.NewID(), Kind: c.KindSchema, Name: "笔记", Schema: &c.Schema{Mode: "db_2_schema", StorageLayout: "single", StorageBinding: &c.StorageBinding{DataSourceID: source, Namespace: "main", Table: "notes", IDColumn: "id"}, Properties: []c.Property{
		{ID: title, Name: "标题", DataType: "text", Required: true, ReadOnly: true, Mapping: &c.PropertyMapping{DataSourceID: source, Namespace: "main", Table: "notes", Column: "title"}},
		{ID: score, Name: "分数", DataType: "int64", Required: true, ReadOnly: true, Mapping: &c.PropertyMapping{DataSourceID: source, Namespace: "main", Table: "notes", Column: "score"}},
	}}}
	op := c.NewID()
	if w := f.prepare(d, "", op); w.Code != 200 {
		t.Fatalf("prepare: %d %s", w.Code, w.Body)
	}
	f.activate(d, op)
	testSQLiteAggregate(t, f, d, db)
	f.decision.ReadFields = []string{title}
	f.decision.RowFilter = &c.Expression{Op: "gte", Field: score, Value: raw("7")}
	q := c.QuerySpec{From: c.Source{SchemaID: d.ID}, Select: []string{title}, Where: &c.Expression{Op: "startsWith", Field: title, Value: raw("A")}, Page: c.Page{Limit: 1}}
	if w := f.request("POST", "/data/query/bind", q, false); w.Code != 200 || strings.Contains(w.Body.String(), "sqlite:notes") {
		t.Fatalf("logical binding: %d %s", w.Code, w.Body)
	}
	first := f.query(q, 200)
	if len(first.Data) != 1 || first.Data[0].ID != "9007199254740993" || !first.HasMore || first.NextCursor == "" || len(first.Data[0].Values) != 1 {
		t.Fatal("first page lost identity or projection")
	}
	q.Page.Cursor = first.NextCursor
	second := f.query(q, 200)
	if len(second.Data) != 1 || second.Data[0].ID != "9007199254740994" || second.HasMore {
		t.Fatal("second page, prefix or row authorization failed")
	}
	f.decision.State = "changed"
	f.query(q, 422)
	q.Page.Cursor = ""
	q.Select = []string{score}
	f.query(q, 403)
	f.decision.ReadFields = []string{"*"}
	q.OrderBy = []c.Order{{Field: score, Direction: "desc"}}
	if page := f.query(q, 200); len(page.Data) != 1 || string(page.Data[0].Values[score]) != `"7"` {
		t.Fatal("integer projection or sort failed")
	}
	q.OrderBy = nil
	q.Select = []string{title}
	q.Where = nil
	if _, err = db.Exec("UPDATE notes SET title=? WHERE id=3", strings.Repeat("a", c.MaxTextBytes+1)); err != nil {
		t.Fatal(err)
	}
	f.query(q, 409)
	if _, err = db.Exec("ALTER TABLE notes RENAME COLUMN title TO caption"); err != nil {
		t.Fatal(err)
	}
	f.query(q, 409)
}

func TestSQLiteMappingOptIn(t *testing.T) {
	path := makeSQLiteSample(t)
	config, _ := json.Marshal([]sqliteSource{{ID: "test", Name: "测试", Tenant: "tenant", Path: path}})
	reg, err := ParseSQLiteSources(string(config))
	if err != nil {
		t.Fatal(err)
	}
	h := &handler{cfg: Config{SQLiteSources: reg}}
	if _, _, err = h.openSource(t.Context(), "tenant", "sqlite:test"); err == nil {
		t.Fatal("preview-only source allowed mapping")
	}
	reg.sources[0].AllowMapping = true
	if _, _, err = h.openSource(t.Context(), "other", "sqlite:test"); err == nil {
		t.Fatal("cross-tenant source allowed mapping")
	}
	d := c.Definition{Schema: &c.Schema{StorageBinding: &c.StorageBinding{DataSourceID: "sqlite:test"}, Mode: "schema_2_db"}}
	if _, err = h.mappedTablesForWrite(t.Context(), d); err == nil {
		t.Fatal("allowed SQLite write")
	}
	if err = validateMappedDefinition(d); err == nil {
		t.Fatal("allowed forward mapping")
	}
}
