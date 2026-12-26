package data

import (
	"database/sql"
	"encoding/json"
	"fmt"
	"path/filepath"
	"strings"
	"testing"

	c "github.com/wuhy80/AgentForge-Ontology/contracts"
)

func TestSQLiteMappedWrites(t *testing.T) {
	for _, platform := range []string{"postgresql", "mysql"} {
		t.Run(platform, func(t *testing.T) { testSQLiteMappedWrites(t, newMappedRegistryFixture(t, platform)) })
	}
}

func testSQLiteMappedWrites(t *testing.T, f *mappedIntegrationFixture) {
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
	rawConfig, _ := json.Marshal([]sqliteSource{{ID: "notes", Name: "笔记", Path: path, Tenant: f.tenant, AllowMapping: true, AllowWrites: true}})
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
		{ID: title, Name: "标题", DataType: "text", Required: true, Mapping: &c.PropertyMapping{DataSourceID: source, Namespace: "main", Table: "notes", Column: "title"}},
		{ID: score, Name: "分数", DataType: "int64", Required: true, Mapping: &c.PropertyMapping{DataSourceID: source, Namespace: "main", Table: "notes", Column: "score"}},
	}}}
	op := c.NewID()
	if w := f.prepare(d, "", op); w.Code != 200 {
		t.Fatalf("prepare: %d %s", w.Code, w.Body)
	}
	f.activate(d, op)
	base := "/data/schemas/" + d.ID + "/instances"
	req := c.WriteRequest{Values: map[string]json.RawMessage{title: raw("New"), score: raw("12")}, IdempotencyKey: "sqlite-new"}
	check := func(method, path string, body any, etag string, status int) c.Instance {
		t.Helper()
		w := f.requestETag(method, path, body, false, etag)
		if w.Code != status {
			t.Fatalf("%s want %d got %d %s", method, status, w.Code, w.Body)
		}
		var row c.Instance
		if status == 201 || status == 200 {
			if json.Unmarshal(w.Body.Bytes(), &row) != nil || !validWriteID(true, row.ID) || row.ETag == "" {
				t.Fatal("invalid write result", w.Body.String())
			}
		}
		return row
	}
	check("POST", base, req, "", 422)
	if ok, e := sqliteControlsPresent(f.ctx, db); e != nil || ok {
		t.Fatal("implicit controls", e)
	}
	for range 2 {
		if e := InitializeMappedWrites(f.ctx, f.config, f.tenant, d.ID); e != nil {
			t.Fatal(e)
		}
	}
	f.decision.WriteFields = []string{title}
	check("POST", base, req, "", 403)
	f.decision.WriteFields = []string{"*"}
	first := check("POST", base, req, "", 201)
	if check("POST", base, req, "", 200).ID != first.ID {
		t.Fatal("replayed create changed identity")
	}
	page := f.query(c.QuerySpec{From: c.Source{SchemaID: d.ID}, Select: []string{score}, Where: &c.Expression{Op: "eq", Field: score, Value: raw("12")}, Page: c.Page{Limit: 10}}, 200)
	if len(page.Data) != 1 || page.Data[0].ETag != first.ETag || len(page.Data[0].Values) != 1 {
		t.Fatal("partial projection lost full-row stamp")
	}
	pathID := base + "/" + first.ID
	if check("GET", pathID, nil, "", 200).ETag != first.ETag {
		t.Fatal("different read tag")
	}
	patch := c.WriteRequest{Values: map[string]json.RawMessage{score: raw("13")}}
	second := check("PATCH", pathID, patch, first.ETag, 200)
	check("DELETE", pathID, nil, first.ETag, 412)
	if _, err = db.Exec("CREATE TRIGGER changed AFTER DELETE ON notes BEGIN SELECT 1; END"); err != nil {
		t.Fatal(err)
	}
	check("DELETE", pathID, nil, second.ETag, 422)
	if _, err = db.Exec("DROP TRIGGER changed"); err != nil {
		t.Fatal(err)
	}
	check("DELETE", pathID, nil, second.ETag, 204)
	h := newDataHandler(f.config)
	rollback := fmt.Errorf("abort write")
	e := h.withMappedMutationStore(f.ctx, c.Principal{TenantID: f.tenant, Subject: "mapped-reader"}, f.current[d.ID], func(store mutationStore) error {
		if e := store.Insert(f.ctx, first); e != nil {
			return e
		}
		return rollback
	})
	if e != rollback {
		t.Fatal(e)
	}
	check("GET", pathID, nil, "", 404)
	var count int
	if err = db.QueryRow("SELECT COUNT(*) FROM af_source_write_outbox").Scan(&count); err != nil || count != 3 {
		t.Fatal(count, err)
	}
}
