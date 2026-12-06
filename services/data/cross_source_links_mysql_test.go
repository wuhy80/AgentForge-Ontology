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
	testCrossSourceNavigation(t, f, 1, "int64", "int64")
}

func TestCrossSourceNavigationKeyTypes(t *testing.T) {
	for _, tc := range []struct {
		name, firstDriver, firstDSN, secondDriver, secondDSN, leftKind, rightKind string
		edgeOwner                                                                 int
	}{
		{"two_mysql_uuid", "mysql", "MYSQL_TEST_DSN", "mysql", "MYSQL_SOURCE_TEST_DSN", "uuid", "uuid", 0},
		{"mysql_edges", "mysql", "MYSQL_TEST_DSN", "postgresql", "POSTGRES_SOURCE_TEST_DSN", "int64", "uuid", 0},
		{"postgres_edges", "mysql", "MYSQL_TEST_DSN", "postgresql", "POSTGRES_SOURCE_TEST_DSN", "uuid", "int64", 1},
		{"two_postgres_uuid", "postgresql", "POSTGRES_SOURCE_TEST_DSN", "postgresql", "POSTGRES_SECOND_SOURCE_TEST_DSN", "uuid", "uuid", 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newMappedSourcePair(t, tc.firstDriver, os.Getenv(tc.firstDSN), tc.secondDriver, os.Getenv(tc.secondDSN))
			testCrossSourceNavigation(t, f, tc.edgeOwner, tc.leftKind, tc.rightKind)
		})
	}
}

func crossTestKeyColumn(kind, driver string) string {
	if kind == "int64" {
		return "BIGINT"
	}
	if driver == "postgresql" {
		return "UUID"
	}
	return "CHAR(36)"
}

func testCrossSourceNavigation(t *testing.T, f *mappedIntegrationFixture, edgeOwner int, leftKind, rightKind string) {
	t.Helper()
	suffix := strings.ReplaceAll(c.NewID(), "-", "")[:10]
	left, right, edges := "cross_left_"+suffix, "cross_right_"+suffix, "cross_edges_"+suffix
	kinds := []string{leftKind, rightKind}
	for i, table := range []string{left, right} {
		f.createTable(i, table, "tenant VARCHAR(128) NOT NULL,id "+crossTestKeyColumn(kinds[i], f.sources[i].Driver)+" NOT NULL,label VARCHAR(30) NOT NULL,PRIMARY KEY(tenant,id)")
	}
	edgeDriver := f.sources[edgeOwner].Driver
	edgeTable := f.qualified(edgeOwner, edges)
	f.createTable(edgeOwner, edges, "tenant VARCHAR(128) NOT NULL,l "+crossTestKeyColumn(leftKind, edgeDriver)+" NOT NULL,r "+crossTestKeyColumn(rightKind, edgeDriver)+" NOT NULL,PRIMARY KEY(tenant,l,r)")
	root, firstID, secondID, missing := "-9007199254740993", "9007199254740993", "9007199254740994", "99"
	if leftKind == "uuid" {
		root = "abcdef12-0000-4000-8000-000000000001"
	}
	if rightKind == "uuid" {
		firstID, secondID, missing = "abcdef12-0000-4000-8000-000000000002", "abcdef12-0000-4000-8000-000000000003", c.NewID()
	}
	f.exec(0, "INSERT INTO "+f.qualified(0, left)+" VALUES (?,?,'root')", f.tenant, root)
	f.exec(1, "INSERT INTO "+f.qualified(1, right)+" VALUES (?,?,'first'),(?,?,'second')", f.tenant, firstID, f.tenant, secondID)
	f.exec(edgeOwner, "INSERT INTO "+edgeTable+" VALUES (?,?,?),(?,?,?),(?,?,?)", f.tenant, root, firstID, f.tenant, root, secondID, f.tenant, root, missing)
	models := make([]c.Definition, 2)
	for i, table := range []string{left, right} {
		namespace, _ := sourceNamespace(f.sources[i], "")
		models[i] = c.Definition{ID: c.NewID(), TenantID: f.tenant, CategoryID: c.NewID(), GroupID: c.NewID(), Kind: c.KindSchema, Name: table,
			Schema: &c.Schema{Mode: "db_2_schema", StorageLayout: "single", StorageBinding: &c.StorageBinding{
				DataSourceID: f.sources[i].ID, Namespace: namespace, Table: table, IDColumn: "id", TenantColumn: "tenant"},
				Properties: []c.Property{{ID: c.NewID(), Name: "名称", DataType: "string", Required: true,
					Mapping: &c.PropertyMapping{DataSourceID: f.sources[i].ID, Column: "label"}}}}}
		if kinds[i] == "uuid" && f.sources[i].Driver == "mysql" {
			models[i].Schema.Properties = append(models[i].Schema.Properties, c.Property{ID: c.NewID(), Name: "标识", DataType: "uuid", Required: true,
				Mapping: &c.PropertyMapping{DataSourceID: f.sources[i].ID, Column: "id"}})
		}
		publishRowDefinition(t, f, models[i])
	}
	link := c.Definition{ID: c.NewID(), TenantID: f.tenant, Kind: c.KindLink, Name: "跨来源关联", Link: &c.Link{
		SourceSchemaID: models[0].ID, TargetSchemaID: models[1].ID, ForwardName: "正向", ReverseName: "反向", Cardinality: "N:M", OnDelete: "restrict",
		StorageBinding: &c.LinkStorageBinding{Mode: "junction", DataSourceID: f.sources[edgeOwner].ID, Table: edges, SourceColumn: "l", TargetColumn: "r", TenantColumn: "tenant"}}}
	noIndex := f.request("POST", "/internal/publications/preview", c.PrepareRequest{Definition: link}, true)
	if noIndex.Code != 422 || !strings.Contains(noIndex.Body.String(), "link_lookup_index_required") {
		t.Fatalf("missing reverse index: %d %s", noIndex.Code, noIndex.Body)
	}
	f.exec(edgeOwner, "CREATE INDEX reverse_"+suffix+" ON "+edgeTable+"(tenant,r,l)")
	preview := f.request("POST", "/internal/publications/preview", c.PrepareRequest{Definition: link}, true)
	if preview.Code != 200 || strings.Contains(preview.Body.String(), "CREATE TABLE") {
		t.Fatalf("cross-source preview: %d %s", preview.Code, preview.Body)
	}
	publishRowDefinition(t, f, link)
	q := c.QuerySpec{From: c.Source{SchemaID: models[1].ID}, Via: &c.LinkTraversal{LinkID: link.ID, Direction: "out", InstanceID: root},
		Select: []string{models[1].Schema.Properties[0].ID}, Page: c.Page{Limit: 1}}
	first := f.query(q, 200)
	if len(first.Data) != 1 || first.Data[0].ID != firstID || first.NextCursor == "" {
		t.Fatalf("first page: %+v", first)
	}
	q.Page.Cursor = first.NextCursor
	second := f.query(q, 200)
	if len(second.Data) != 1 || second.Data[0].ID != secondID || second.HasMore {
		t.Fatalf("second page: %+v", second)
	}
	f.exec(edgeOwner, "DELETE FROM "+edgeTable+" WHERE tenant=? AND r=?", f.tenant, missing)
	f.query(q, 422)
	q.Page.Cursor = ""
	if edgeDriver == "mysql" && rightKind == "uuid" {
		f.exec(edgeOwner, "INSERT INTO "+edgeTable+" VALUES (?,?,?)", f.tenant, root, strings.ToUpper(missing))
		f.query(q, 409)
		f.exec(edgeOwner, "DELETE FROM "+edgeTable+" WHERE tenant=? AND r=?", f.tenant, strings.ToUpper(missing))
	}
	if leftKind == "uuid" {
		q.Via.InstanceID = strings.ToUpper(root)
		f.query(q, 422)
	}
	q.From.SchemaID, q.Via.Direction, q.Via.InstanceID = models[0].ID, "in", firstID
	q.Select, q.Page.Cursor = []string{models[0].Schema.Properties[0].ID}, ""
	if reverse := f.query(q, 200); len(reverse.Data) != 1 || reverse.Data[0].ID != root {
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
