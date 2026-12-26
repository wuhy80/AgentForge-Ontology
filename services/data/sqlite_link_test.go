package data

import (
	"database/sql"
	"encoding/json"
	"path/filepath"
	"testing"

	c "github.com/wuhy80/AgentForge-Ontology/contracts"
)

func TestSQLiteLinkNavigation(t *testing.T) {
	for _, platform := range []string{"mysql", "postgresql"} {
		t.Run(platform, func(t *testing.T) { testSQLiteLinkNavigation(t, newMappedRegistryFixture(t, platform)) })
	}
}
func testSQLiteLinkNavigation(t *testing.T, f *mappedIntegrationFixture) {
	t.Cleanup(func() {
		if _, err := f.engine.DB().Exec(newDataHandler(f.config).platformBind("DELETE FROM af_data_outbox WHERE tenant_id=?"), f.tenant); err != nil {
			t.Error(err)
		}
	})
	path := filepath.Join(t.TempDir(), "links.db")
	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	_, err = db.Exec(`CREATE TABLE parents(id INTEGER PRIMARY KEY,title TEXT NOT NULL) STRICT;
 CREATE TABLE children(id INTEGER PRIMARY KEY,title TEXT NOT NULL,parent_id INTEGER REFERENCES parents(id)) STRICT;
 INSERT INTO parents VALUES(1,'a'),(2,'b');
 INSERT INTO children VALUES(9,'hidden',1),(10,'a',1),(11,'b',1),(12,'c',2),(13,'d',NULL)`)
	if err != nil {
		t.Fatal(err)
	}
	config, _ := json.Marshal([]sqliteSource{{ID: "links", Name: "关系", Path: path, Tenant: f.tenant, AllowMapping: true}})
	f.config.SQLiteSources, err = ParseSQLiteSources(string(config))
	if err != nil {
		t.Fatal(err)
	}
	f.app = NewHandler(f.config)
	const source = "sqlite:links"
	category, group := c.NewID(), c.NewID()
	publish := func(d c.Definition) {
		t.Helper()
		op := c.NewID()
		if w := f.prepare(d, "", op); w.Code != 200 {
			t.Fatalf("prepare %s: %d %s", d.Kind, w.Code, w.Body)
		}
		f.activate(d, op)
	}
	model := func(table string) c.Definition {
		d := c.Definition{ID: c.NewID(), TenantID: f.tenant, CategoryID: category, GroupID: group, Kind: c.KindSchema, Name: table, Schema: &c.Schema{Mode: "db_2_schema", StorageLayout: "single", StorageBinding: &c.StorageBinding{DataSourceID: source, Namespace: "main", Table: table, IDColumn: "id"}, Properties: []c.Property{{ID: c.NewID(), Name: "标题", DataType: "text", Required: true, ReadOnly: true, Mapping: &c.PropertyMapping{DataSourceID: source, Namespace: "main", Table: table, Column: "title"}}}}}
		publish(d)
		return d
	}
	parent, child := model("parents"), model("children")
	link := c.Definition{ID: c.NewID(), TenantID: f.tenant, CategoryID: category, GroupID: group, Kind: c.KindLink, Name: "父子关系", Link: &c.Link{SourceSchemaID: parent.ID, TargetSchemaID: child.ID, ForwardName: "子项", ReverseName: "父项", Cardinality: "1:N", OnDelete: "restrict", StorageBinding: &c.LinkStorageBinding{Mode: "foreign_key", DataSourceID: source, ForeignKeySide: "target", ForeignKeyColumn: "parent_id"}}}
	if w := f.request("POST", "/internal/publications/preview", c.PrepareRequest{Definition: link}, true); w.Code != 200 {
		t.Fatalf("preview: %d %s", w.Code, w.Body)
	}
	publish(link)
	link.Name = "父子关系新名称"
	op := c.NewID()
	prev := f.current[link.ID].ETag
	for range 2 {
		if w := f.prepare(link, prev, op); w.Code != 200 {
			t.Fatalf("rename: %d %s", w.Code, w.Body)
		}
	}
	f.activate(link, op)
	if w := f.request("POST", "/data/links/"+link.ID+"/instances", c.LinkWriteRequest{SourceID: c.NewID(), TargetID: c.NewID()}, false); w.Code != 422 || mutationDecode[c.Error](t, w).Code != "mapped_link_writes_unsupported" {
		t.Fatalf("write: %d %s", w.Code, w.Body)
	}
	field := child.Schema.Properties[0].ID
	f.authorize = func(req c.AuthorizationRequest) c.Decision {
		decision := f.decision
		if req.Kind != c.KindLink && req.Operation != "definition.read" && req.ResourceID == child.ID {
			decision.RowFilter = &c.Expression{Op: "ne", Field: field, Value: raw("hidden")}
		}
		return decision
	}
	q := c.QuerySpec{From: c.Source{SchemaID: child.ID}, Via: &c.LinkTraversal{LinkID: link.ID, Direction: "out", InstanceID: "1"}, Select: []string{field}, Page: c.Page{Limit: 1}}
	first := f.query(q, 200)
	if len(first.Data) != 1 || first.Data[0].ID != "10" || !first.HasMore || first.NextCursor == "" {
		t.Fatal("incorrect first page")
	}
	q.Page.Cursor = first.NextCursor
	second := f.query(q, 200)
	if len(second.Data) != 1 || second.Data[0].ID != "11" || second.HasMore {
		t.Fatal("incorrect second page")
	}
	q.Page.Cursor = ""
	q.From.SchemaID = parent.ID
	q.Select = []string{parent.Schema.Properties[0].ID}
	q.Via.Direction = "in"
	q.Via.InstanceID = "9"
	f.query(q, 404)
	q.Via.InstanceID = "10"
	if result := f.query(q, 200); len(result.Data) != 1 || result.Data[0].ID != "1" {
		t.Fatal("reverse lookup failed")
	}
	h := newDataHandler(f.config)
	plan, err := h.planLink(f.ctx, link)
	if err != nil {
		t.Fatal(err)
	}
	defer plan.close()
	plan.targetTables[0].source.ETag = "stale"
	if err := h.lockLinkSources(f.ctx, nil, f.tenant, false, plan); err == nil {
		t.Fatal("accepted stale target registration")
	}
	plan.targetTables[0].source.ETag = plan.sourceTables[0].source.ETag
	if err := h.lockLinkSources(f.ctx, nil, "other", true, plan); err == nil {
		t.Fatal("accepted wrong tenant")
	}
	f.config.SQLiteSources.sources[0].AllowWrites = true
	f.app = NewHandler(f.config)
	f.query(q, 422)
}

func TestSQLiteLinkSources(t *testing.T) {
	from, to := &c.StorageBinding{DataSourceID: "sqlite:a"}, &c.StorageBinding{DataSourceID: "sqlite:b"}
	link := &c.LinkStorageBinding{Mode: "foreign_key", DataSourceID: from.DataSourceID}
	if validateLinkSources(link, from, to) == nil {
		t.Fatal("allowed cross-file foreign key")
	}
	link.Mode = "junction"
	link.DataSourceID = c.NewID()
	to.DataSourceID = link.DataSourceID
	if validateLinkSources(link, from, to) == nil {
		t.Fatal("allowed external junction into SQLite")
	}
}
