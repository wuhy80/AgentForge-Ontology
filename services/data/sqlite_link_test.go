package data

import (
	"database/sql"
	"encoding/json"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	c "github.com/wuhy80/AgentForge-Ontology/contracts"
)

func TestSQLiteLinkNavigation(t *testing.T) {
	for _, platform := range []string{"mysql", "postgresql"} {
		t.Run(platform, func(t *testing.T) {
			f := newMappedRegistryFixture(t, platform)
			testSQLiteLinkNavigation(t, f, false)
		})
	}
}
func TestSQLiteLinkWrites(t *testing.T) {
	for _, platform := range []string{"mysql", "postgresql"} {
		t.Run(platform, func(t *testing.T) { testSQLiteLinkNavigation(t, newMappedRegistryFixture(t, platform), true) })
	}
}
func testSQLiteLinkNavigation(t *testing.T, f *mappedIntegrationFixture, writable bool) {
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
	ddl := `CREATE TABLE parents(id INTEGER PRIMARY KEY,title TEXT NOT NULL) STRICT;
 CREATE TABLE children(id INTEGER PRIMARY KEY,title TEXT NOT NULL,parent_id INTEGER REFERENCES parents(id)) STRICT;
 INSERT INTO parents VALUES(1,'a'),(2,'b');
 INSERT INTO children VALUES(9,'hidden',1),(10,'a',1),(11,'b',1),(12,'c',2),(13,'d',NULL)`
	if writable {
		ddl = strings.Replace(ddl, " REFERENCES parents(id)", "", 1)
	}
	_, err = db.Exec(ddl)
	if err != nil {
		t.Fatal(err)
	}
	config, _ := json.Marshal([]sqliteSource{{ID: "links", Name: "关系", Path: path, Tenant: f.tenant, AllowMapping: true, AllowWrites: writable, AllowLinkWrites: writable}})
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
		d := c.Definition{ID: c.NewID(), TenantID: f.tenant, CategoryID: category, GroupID: group, Kind: c.KindSchema, Name: table, Schema: &c.Schema{Mode: "db_2_schema", StorageLayout: "single", StorageBinding: &c.StorageBinding{DataSourceID: source, Namespace: "main", Table: table, IDColumn: "id"}, Properties: []c.Property{{ID: c.NewID(), Name: "标题", DataType: "text", Required: true, ReadOnly: !writable, Mapping: &c.PropertyMapping{DataSourceID: source, Namespace: "main", Table: table, Column: "title"}}}}}
		if writable && table == "children" {
			d.Schema.Properties = append(d.Schema.Properties, c.Property{ID: c.NewID(), Name: "父项", DataType: "int64", Nullable: true, Mapping: &c.PropertyMapping{DataSourceID: source, Namespace: "main", Table: table, Column: "parent_id"}})
		}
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
	if writable {
		testSQLiteChildCreate(t, f, db, parent, child, link)
		return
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
	config, _ := json.Marshal([]sqliteSource{{ID: "links", Tenant: "test", Name: "关系", Path: makeSQLiteSample(t), AllowMapping: true, AllowLinkWrites: true}})
	if _, err := ParseSQLiteSources(string(config)); err == nil {
		t.Fatal("link writes without object writes")
	}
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

func testSQLiteChildCreate(t *testing.T, f *mappedIntegrationFixture, db *sql.DB, parent, child, link c.Definition) {
	title, fk := child.Schema.Properties[0].ID, child.Schema.Properties[1].ID
	base := "/data/schemas/" + child.ID + "/instances"
	create := func(id string, status int) c.Instance {
		t.Helper()
		w := f.request("POST", base, c.WriteRequest{Values: map[string]json.RawMessage{title: raw("new"), fk: raw(id)}, IdempotencyKey: "child-" + id}, false)
		if w.Code != status {
			t.Fatalf("create want %d got %d %s", status, w.Code, w.Body)
		}
		if status >= 400 {
			return c.Instance{}
		}
		return mutationDecode[c.Instance](t, w)
	}
	initModel := func(d c.Definition) {
		t.Helper()
		if e := InitializeMappedWrites(f.ctx, f.config, f.tenant, d.ID); e != nil {
			t.Fatal(e)
		}
	}
	initModel(child)
	create("1", 422)
	initModel(parent)
	create("99", 404)
	denied := true
	f.authorize = func(req c.AuthorizationRequest) c.Decision {
		d := f.decision
		if req.Operation == "link.create" && denied {
			d.Allow = false
		}
		if req.Operation == "instance.read" && req.ResourceID == parent.ID {
			d.RowFilter = &c.Expression{Op: "eq", Field: parent.Schema.Properties[0].ID, Value: raw("a")}
		}
		return d
	}
	create("1", 403)
	denied = false
	create("2", 404)
	stable := f.authorize
	checks := 0
	f.authorize = func(req c.AuthorizationRequest) c.Decision {
		d := stable(req)
		if req.Operation == "link.create" {
			checks++
			if checks == 2 {
				d.State = "revoked"
			}
		}
		return d
	}
	create("1", 409)
	var leftovers int
	if err := db.QueryRow("SELECT (SELECT COUNT(*) FROM children WHERE title='new')+(SELECT COUNT(*) FROM af_source_write_outbox)+(SELECT COUNT(*) FROM af_source_write_receipts)").Scan(&leftovers); err != nil || leftovers != 0 {
		t.Fatal("failed transaction persisted", leftovers, err)
	}
	f.authorize = stable
	row := create("1", 201)
	if create("1", 200).ID != row.ID {
		t.Fatal("duplicate relation")
	}
	var events, created int
	if err := db.QueryRow("SELECT COUNT(*) FROM af_source_write_outbox WHERE event_type='link.created' AND schema_id=? AND json_extract(payload,'$.sourceId')='1' AND json_extract(payload,'$.targetId')=?", link.ID, row.ID).Scan(&events); err != nil || events != 1 {
		t.Fatal("relation event", events, err)
	}
	if err := db.QueryRow("SELECT COUNT(*) FROM children WHERE title='new'").Scan(&created); err != nil || created != 1 {
		t.Fatal("relation rollback", created, err)
	}
	path := base + "/" + row.ID
	patch := func(value json.RawMessage, tag string, status int) c.Instance {
		t.Helper()
		w := f.requestETag("PATCH", path, c.WriteRequest{Values: map[string]json.RawMessage{fk: value}}, false, tag)
		if w.Code != status {
			t.Fatalf("patch want %d got %d %s", status, w.Code, w.Body)
		}
		if status != 200 {
			return c.Instance{}
		}
		return mutationDecode[c.Instance](t, w)
	}
	del := func(path, tag string, status int) {
		t.Helper()
		if w := f.requestETag("DELETE", path, nil, false, tag); w.Code != status {
			t.Fatalf("delete want %d got %d %s", status, w.Code, w.Body)
		}
	}
	del(path, row.ETag, 409)
	patch(raw("2"), row.ETag, 404)
	q := c.QuerySpec{From: c.Source{SchemaID: parent.ID}, Via: &c.LinkTraversal{LinkID: link.ID, Direction: "in", InstanceID: row.ID}, Select: []string{parent.Schema.Properties[0].ID}, Page: c.Page{Limit: 1}}
	if page := f.query(q, 200); len(page.Data) != 1 || page.Data[0].ID != "1" {
		t.Fatal("new relation missing")
	}

	f.authorize = func(req c.AuthorizationRequest) c.Decision {
		d := f.decision
		d.Allow = req.Operation != "link.delete"
		return d
	}
	checkCap := func(allowed bool) {
		t.Helper()
		w := f.request("GET", "/data/schemas/"+child.ID+"/write-capabilities", nil, false)
		if w.Code != 200 {
			t.Fatalf("capabilities %d %s", w.Code, w.Body)
		}
		caps := mutationDecode[c.WriteCapabilities](t, w)
		for _, op := range caps.Operations {
			if op.Name == "update" {
				if !op.Allowed || slices.Contains(op.WriteFields, fk) != allowed {
					t.Fatalf("invalid patch capabilities %#v", op)
				}
				return
			}
		}
		t.Fatal("missing update capability")
	}
	checkCap(false)
	patch(raw("2"), row.ETag, 403)
	f.authorize = func(req c.AuthorizationRequest) c.Decision {
		d := f.decision
		d.Allow = req.Operation != "link.create"
		return d
	}
	patch(raw("2"), row.ETag, 403)
	f.authorize = nil
	checkCap(true)
	patch(raw("99"), row.ETag, 404)
	count := 0
	f.authorize = func(req c.AuthorizationRequest) c.Decision {
		d := f.decision
		if req.Operation == "link.create" {
			count++
			if count == 2 {
				d.State = "changed"
			}
		}
		return d
	}
	patch(raw("2"), row.ETag, 409)
	f.authorize = nil
	changed := patch(raw("2"), row.ETag, 200)
	if page := f.query(q, 200); len(page.Data) != 1 || page.Data[0].ID != "2" {
		t.Fatal("rebind failed")
	}
	patch(raw(nil), row.ETag, 412)
	parentPath := "/data/schemas/" + parent.ID + "/instances/2"
	parentRow := mutationDecode[c.Instance](t, f.request("GET", parentPath, nil, false))
	del(parentPath, parentRow.ETag, 409)
	f.authorize = func(req c.AuthorizationRequest) c.Decision {
		d := f.decision
		if req.ResourceID == child.ID && req.Operation == "instance.read" {
			d.RowFilter = &c.Expression{Op: "eq", Field: fk, Value: raw("2")}
		}
		return d
	}
	patch(raw(nil), changed.ETag, 403)
	f.authorize = nil
	detached := patch(raw(nil), changed.ETag, 200)
	if page := f.query(q, 200); len(page.Data) != 0 {
		t.Fatal("detach failed")
	}
	// All outgoing edges removed. Incoming references still protect the parent.
	del(path, detached.ETag, 204)
	del(parentPath, parentRow.ETag, 409)
	if _, e := db.Exec("INSERT INTO parents(id,title) VALUES (9007199254740993,'free')"); e != nil {
		t.Fatal(e)
	}
	freePath := "/data/schemas/" + parent.ID + "/instances/9007199254740993"
	free := mutationDecode[c.Instance](t, f.request("GET", freePath, nil, false))
	del(freePath, free.ETag, 204)
	if err := db.QueryRow("SELECT COUNT(*) FROM af_source_write_outbox WHERE schema_id=?", link.ID).Scan(&events); err != nil || events != 4 {
		t.Fatal("events after rollback", events, err)
	}
}
