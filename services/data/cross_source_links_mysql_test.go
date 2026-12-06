package data

import (
	"os"
	"strings"
	"testing"

	c "github.com/wuhy80/AgentForge-Ontology/contracts"
)

func TestMySQLCrossSourceLinkNavigation(t *testing.T) {
	dsn := os.Getenv("MYSQL_SOURCE_TEST_DSN")
	if dsn == "" {
		t.Skip("set MYSQL_SOURCE_TEST_DSN to a separate source for cross-source navigation")
	}
	f := newMappedIntegrationFixture(t, "mysql", dsn)
	suffix := strings.ReplaceAll(c.NewID(), "-", "")[:10]
	left, right, edges := "cross_left_"+suffix, "cross_right_"+suffix, "cross_edges_"+suffix
	for i, table := range []string{left, right} {
		f.createTable(i, table, "tenant VARCHAR(128) NOT NULL,id BIGINT NOT NULL,label VARCHAR(30) NOT NULL,PRIMARY KEY(tenant,id)")
	}
	f.createTable(1, edges, "tenant VARCHAR(128) NOT NULL,l BIGINT NOT NULL,r BIGINT NOT NULL,PRIMARY KEY(tenant,l,r),KEY reverse_key(tenant,r,l)")
	f.exec(0, "INSERT INTO "+f.qualified(0, left)+" VALUES (?,1,'root')", f.tenant)
	f.exec(1, "INSERT INTO "+f.qualified(1, right)+" VALUES (?,2,'first'),(?,3,'second')", f.tenant, f.tenant)
	f.exec(1, "INSERT INTO "+f.qualified(1, edges)+" VALUES (?,1,2),(?,1,3),(?,1,99)", f.tenant, f.tenant, f.tenant)
	models := make([]c.Definition, 2)
	for i, table := range []string{left, right} {
		namespace, _ := sourceNamespace(f.sources[i], "")
		models[i] = c.Definition{ID: c.NewID(), TenantID: f.tenant, CategoryID: c.NewID(), GroupID: c.NewID(), Kind: c.KindSchema, Name: table,
			Schema: &c.Schema{Mode: "db_2_schema", StorageLayout: "single", StorageBinding: &c.StorageBinding{
				DataSourceID: f.sources[i].ID, Namespace: namespace, Table: table, IDColumn: "id", TenantColumn: "tenant"},
				Properties: []c.Property{{ID: c.NewID(), Name: "名称", DataType: "string", Required: true,
					Mapping: &c.PropertyMapping{DataSourceID: f.sources[i].ID, Column: "label"}}}}}
		publishRowDefinition(t, f, models[i])
	}
	link := c.Definition{ID: c.NewID(), TenantID: f.tenant, Kind: c.KindLink, Name: "跨来源关联", Link: &c.Link{
		SourceSchemaID: models[0].ID, TargetSchemaID: models[1].ID, ForwardName: "正向", ReverseName: "反向", Cardinality: "N:M", OnDelete: "restrict",
		StorageBinding: &c.LinkStorageBinding{Mode: "junction", DataSourceID: f.sources[1].ID, Table: edges, SourceColumn: "l", TargetColumn: "r", TenantColumn: "tenant"}}}
	preview := f.request("POST", "/internal/publications/preview", c.PrepareRequest{Definition: link}, true)
	if preview.Code != 200 || strings.Contains(preview.Body.String(), "CREATE TABLE") {
		t.Fatalf("cross-source preview: %d %s", preview.Code, preview.Body)
	}
	publishRowDefinition(t, f, link)
	q := c.QuerySpec{From: c.Source{SchemaID: models[1].ID}, Via: &c.LinkTraversal{LinkID: link.ID, Direction: "out", InstanceID: "1"},
		Select: []string{models[1].Schema.Properties[0].ID}, Page: c.Page{Limit: 1}}
	first := f.query(q, 200)
	if len(first.Data) != 1 || first.Data[0].ID != "2" || first.NextCursor == "" {
		t.Fatalf("first page: %+v", first)
	}
	q.Page.Cursor = first.NextCursor
	second := f.query(q, 200)
	if len(second.Data) != 1 || second.Data[0].ID != "3" || second.HasMore {
		t.Fatalf("second page: %+v", second)
	}
	f.exec(1, "DELETE FROM "+f.qualified(1, edges)+" WHERE tenant=? AND r=99", f.tenant)
	f.query(q, 422)
	q.From.SchemaID, q.Via.Direction, q.Via.InstanceID = models[0].ID, "in", "2"
	q.Select, q.Page.Cursor = []string{models[0].Schema.Properties[0].ID}, ""
	if reverse := f.query(q, 200); len(reverse.Data) != 1 || reverse.Data[0].ID != "1" {
		t.Fatalf("reverse: %+v", reverse)
	}
	f.authorize = func(request c.AuthorizationRequest) c.Decision {
		decision := f.decision
		if request.Operation == "instance.query" && request.ResourceID == models[0].ID {
			decision.RowFilter = &c.Expression{Op: "eq", Field: models[0].Schema.Properties[0].ID, Value: raw("hidden")}
		}
		return decision
	}
	if hidden := f.query(q, 200); len(hidden.Data) != 0 {
		t.Fatalf("cross-source target row authorization leaked: %+v", hidden)
	}
}
