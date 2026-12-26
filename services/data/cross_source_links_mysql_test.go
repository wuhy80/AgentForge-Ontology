package data

import (
	"os"
	"strconv"
	"strings"
	"testing"

	c "github.com/wuhy80/AgentForge-Ontology/contracts"
)

func TestMySQLCrossSourceLinkNavigation(t *testing.T) {
	runCrossSourceLinkNavigation(t, "mysql")
}

func TestPostgreSQLCrossSourceLinkNavigation(t *testing.T) {
	runCrossSourceLinkNavigation(t, "postgresql")
}

func runCrossSourceLinkNavigation(t *testing.T, platformDriver string) {
	t.Helper()
	f := newMappedPlatformSourcePair(t, platformDriver, "mysql", os.Getenv("MYSQL_TEST_DSN"), "mysql", os.Getenv("MYSQL_SOURCE_TEST_DSN"))
	testCrossSourceNavigation(t, f, 1, "int64", "int64")
}

func TestCrossSourceNavigationKeyTypes(t *testing.T) {
	runCrossSourceNavigationKeyTypes(t, "mysql")
}

func TestPostgreSQLCrossSourceNavigationKeyTypes(t *testing.T) {
	runCrossSourceNavigationKeyTypes(t, "postgresql")
}

func runCrossSourceNavigationKeyTypes(t *testing.T, platformDriver string) {
	t.Helper()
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
			f := newMappedPlatformSourcePair(t, platformDriver, tc.firstDriver, os.Getenv(tc.firstDSN), tc.secondDriver, os.Getenv(tc.secondDSN))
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
		extra := ""
		if i == 1 {
			extra = ",amount DECIMAL(22,4),observed TIMESTAMP(6),flag BOOLEAN,parent_id " + crossTestKeyColumn(rightKind, f.sources[i].Driver)
		}
		f.createTable(i, table, "tenant VARCHAR(128) NOT NULL,id "+crossTestKeyColumn(kinds[i], f.sources[i].Driver)+" NOT NULL,label VARCHAR(30) NOT NULL"+extra+",PRIMARY KEY(tenant,id)")
	}
	edgeDriver := f.sources[edgeOwner].Driver
	edgeTable := f.qualified(edgeOwner, edges)
	f.createTable(edgeOwner, edges, "tenant VARCHAR(128) NOT NULL,l "+crossTestKeyColumn(leftKind, edgeDriver)+" NOT NULL,r "+crossTestKeyColumn(rightKind, edgeDriver)+" NOT NULL,PRIMARY KEY(tenant,l,r)")
	root, firstID, secondID, missing := "-9007199254740993", "9007199254740993", "9007199254740994", "99"
	if leftKind == "uuid" {
		root = "abcdef12-0000-4000-8000-000000000001"
	}
	if rightKind == "uuid" {
		firstID, secondID, missing = "abcdef12-0000-4000-8000-000000000002", "abcdef12-0000-4000-8000-000000000003", "abcdef12-0000-4000-8000-000000000099"
	}
	f.exec(0, "INSERT INTO "+f.qualified(0, left)+" VALUES (?,?,'root')", f.tenant, root)
	f.exec(1, "INSERT INTO "+f.qualified(1, right)+" (tenant,id,label,amount,observed,flag,parent_id) VALUES (?,?,'first',9007199254740993.0010,'2026-11-15 12:00:00.123456',TRUE,NULL),(?,?,'second',0.0002,NULL,FALSE,?)", f.tenant, firstID, f.tenant, secondID, firstID)
	if rightKind == "uuid" && f.sources[1].Driver == "mysql" {
		// Default case-insensitive collation must not turn this dangling edge
		// into a match for a different byte representation of the identity.
		f.exec(1, "INSERT INTO "+f.qualified(1, right)+" (tenant,id,label) VALUES (?,?,'other case')", f.tenant, strings.ToUpper(missing))
	}
	f.exec(edgeOwner, "INSERT INTO "+edgeTable+" VALUES (?,?,?),(?,?,?),(?,?,?)", f.tenant, root, firstID, f.tenant, root, secondID, f.tenant, root, missing)
	models := make([]c.Definition, 2)
	for i, table := range []string{left, right} {
		namespace, _ := sourceNamespace(f.sources[i], "")
		models[i] = c.Definition{ID: c.NewID(), TenantID: f.tenant, CategoryID: c.NewID(), GroupID: c.NewID(), Kind: c.KindSchema, Name: table,
			Schema: &c.Schema{Mode: "db_2_schema", StorageLayout: "single", StorageBinding: &c.StorageBinding{
				DataSourceID: f.sources[i].ID, Namespace: namespace, Table: table, IDColumn: "id", TenantColumn: "tenant"},
				Properties: []c.Property{{ID: c.NewID(), Name: "名称", DataType: "string", Required: true,
					Mapping: &c.PropertyMapping{DataSourceID: f.sources[i].ID, Column: "label"}}}}}
		if i == 1 {
			models[i].Schema.Properties = append(models[i].Schema.Properties,
				c.Property{ID: c.NewID(), Name: "金额", DataType: "decimal", Precision: 22, Scale: 4, Nullable: true, Mapping: &c.PropertyMapping{DataSourceID: f.sources[i].ID, Column: "amount"}},
				c.Property{ID: c.NewID(), Name: "时间", DataType: "timestamp", Nullable: true, Mapping: &c.PropertyMapping{DataSourceID: f.sources[i].ID, Column: "observed"}},
				c.Property{ID: c.NewID(), Name: "标志", DataType: "boolean", Nullable: true, Mapping: &c.PropertyMapping{DataSourceID: f.sources[i].ID, Column: "flag"}})
		}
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
	if edgeDriver == "mysql" {
		f.exec(edgeOwner, "CREATE INDEX inactive_"+suffix+" ON "+edgeTable+"(tenant,r) INVISIBLE")
	} else {
		// A failed concurrent build leaves an invalid index in the PostgreSQL catalog.
		temporaryRoot := "-5"
		if leftKind == "uuid" {
			temporaryRoot = c.NewID()
		}
		f.exec(edgeOwner, "INSERT INTO "+edgeTable+" VALUES (?,?,?)", f.tenant, temporaryRoot, firstID)
		if _, err := f.dbs[edgeOwner].ExecContext(f.ctx, "CREATE UNIQUE INDEX CONCURRENTLY inactive_"+suffix+" ON "+edgeTable+"(tenant,r)"); err == nil {
			t.Fatal("expected a duplicate to prevent the unique index build")
		}
		f.exec(edgeOwner, "DELETE FROM "+edgeTable+" WHERE tenant=? AND l=?", f.tenant, temporaryRoot)
	}
	namespace, _ := sourceNamespace(f.sources[edgeOwner], "")
	catalog, err := readSourceTable(f.ctx, f.dbs[edgeOwner], f.sources[edgeOwner], namespace, edges)
	if err != nil {
		t.Fatal(err)
	}
	disabled := false
	for _, idx := range catalog.Indexes {
		if idx.Name == "inactive_"+suffix {
			disabled = idx.LookupDisabled
		}
	}
	if !disabled {
		t.Fatal("unavailable reverse index missing from the catalog or advertised as usable")
	}
	unavailable := f.request("POST", "/internal/publications/preview", c.PrepareRequest{Definition: link}, true)
	if unavailable.Code != 422 || !strings.Contains(unavailable.Body.String(), "link_lookup_index_required") {
		t.Fatalf("unavailable reverse index: %d %s", unavailable.Code, unavailable.Body)
	}
	f.exec(edgeOwner, "CREATE INDEX reverse_"+suffix+" ON "+edgeTable+"(tenant,r,l)")
	preview := f.request("POST", "/internal/publications/preview", c.PrepareRequest{Definition: link}, true)
	if preview.Code != 200 || strings.Contains(preview.Body.String(), "CREATE TABLE") {
		t.Fatalf("cross-source preview: %d %s", preview.Code, preview.Body)
	}
	publishRowDefinition(t, f, link)
	q := c.QuerySpec{From: c.Source{SchemaID: models[1].ID}, Via: &c.LinkTraversal{LinkID: link.ID, Direction: "out", InstanceID: root},
		Select: []string{models[1].Schema.Properties[0].ID}, Page: c.Page{Limit: 1}}
	if edgeDriver == "mysql" {
		f.exec(edgeOwner, "ALTER TABLE "+edgeTable+" ALTER INDEX reverse_"+suffix+" INVISIBLE")
	} else {
		f.exec(edgeOwner, "DROP INDEX "+f.qualified(edgeOwner, "reverse_"+suffix))
	}
	drift := f.request("POST", "/data/query", q, false)
	if drift.Code != 422 || !strings.Contains(drift.Body.String(), "link_lookup_index_required") {
		t.Fatalf("runtime reverse index drift: %d %s", drift.Code, drift.Body)
	}
	if edgeDriver == "mysql" {
		f.exec(edgeOwner, "ALTER TABLE "+edgeTable+" ALTER INDEX reverse_"+suffix+" VISIBLE")
	} else {
		f.exec(edgeOwner, "DROP INDEX "+f.qualified(edgeOwner, "inactive_"+suffix))
		f.exec(edgeOwner, "CREATE INDEX reverse_"+suffix+" ON "+edgeTable+"(tenant,r,l)")
	}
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
	if rightKind == "uuid" && f.sources[1].Driver == "mysql" {
		f.exec(1, "DELETE FROM "+f.qualified(1, right)+" WHERE tenant=? AND id=?", f.tenant, strings.ToUpper(missing))
	}
	f.query(q, 422)
	verifyCrossSourceRows(t, f, models, link, edgeOwner, edgeTable, root, firstID, secondID)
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
	f.authorize = nil
	field := models[0].Schema.Properties[0].ID
	q = c.QuerySpec{From: c.Source{SchemaID: models[1].ID}, Select: []string{models[1].Schema.Properties[0].ID}, Page: c.Page{Limit: 1},
		Relation: &c.RelationFilter{LinkID: link.ID, Direction: "in", Operator: "exists", Where: &c.Expression{Op: "eq", Field: field, Value: raw("root")}}}
	first = f.query(q, 200)
	if len(first.Data) != 1 || first.Data[0].ID != firstID || first.NextCursor == "" {
		t.Fatalf("reverse existence filter: %+v", first)
	}
	q.Page.Cursor = first.NextCursor
	if page := f.query(q, 200); len(page.Data) != 1 || page.Data[0].ID != secondID || page.HasMore {
		t.Fatalf("existence continuation: %+v", page)
	}
	f.exec(edgeOwner, "DELETE FROM "+edgeTable+" WHERE tenant=? AND r=?", f.tenant, secondID)
	f.query(q, 422)
	// A lookalike tenant edge and a dangling neighbor must not hide the root
	// from NOT EXISTS, even if the MySQL tenant column is case-insensitive.
	f.exec(edgeOwner, "INSERT INTO "+edgeTable+" VALUES (?,?,?)", strings.ToUpper(f.tenant), root, secondID)
	dangling := "-42"
	if leftKind == "uuid" {
		dangling = c.NewID()
	}
	f.exec(edgeOwner, "INSERT INTO "+edgeTable+" VALUES (?,?,?)", f.tenant, dangling, secondID)
	q.Relation.Operator, q.Page.Cursor = "not_exists", ""
	if absent := f.query(q, 200); len(absent.Data) != 1 || absent.Data[0].ID != secondID || absent.HasMore {
		t.Fatalf("tenant-scoped NOT EXISTS: %+v", absent)
	}
	q.Relation.Operator, q.Relation.Direction, q.Relation.Where = "exists", "out", nil
	q.From.SchemaID, q.Select = models[0].ID, []string{field}
	if forward := f.query(q, 200); len(forward.Data) != 1 || forward.Data[0].ID != root {
		t.Fatalf("forward existence filter: %+v", forward)
	}
	f.authorize = func(request c.AuthorizationRequest) c.Decision {
		decision := f.decision
		if request.Operation == "instance.query" && request.ResourceID == models[1].ID {
			decision.RowFilter = &c.Expression{Op: "eq", Field: models[1].Schema.Properties[0].ID, Value: raw("second")}
		}
		return decision
	}
	if hidden := f.query(q, 200); len(hidden.Data) != 0 {
		t.Fatalf("hidden neighbor matched: %+v", hidden)
	}
	q.Relation.Operator = "not_exists"
	if hidden := f.query(q, 200); len(hidden.Data) != 1 || hidden.Data[0].ID != root {
		t.Fatalf("hidden neighbor affected absence: %+v", hidden)
	}
	if leftKind == "uuid" && rightKind == "int64" && f.engine.Capabilities().Driver == "postgresql" {
		checkPostgresCrossSourceVersions(t, f, q, models, link, root)
	} else if leftKind == "uuid" && rightKind == "int64" {
		checks := 0
		f.authorize = func(request c.AuthorizationRequest) c.Decision {
			if request.Operation == "instance.query" && request.ResourceID == models[1].ID {
				checks++
				if checks == 2 {
					f.changePlatformRow(t, "UPDATE af_data_sources SET etag=? WHERE tenant_id=? AND id=?", c.NewID(), f.tenant, f.sources[1].ID)
				}
			}
			return f.decision
		}
		response := f.request("POST", "/data/query", q, false)
		if response.Code != 409 || !strings.Contains(response.Body.String(), "source_changed") {
			t.Fatalf("source changed during delivery: %d %s", response.Code, response.Body)
		}
	}
	if leftKind == "int64" && rightKind == "int64" {
		args := make([]any, 0, 3*crossSourceLinkKeyLimit)
		for i := range crossSourceLinkKeyLimit {
			args = append(args, f.tenant, root, strconv.Itoa(1000+i))
		}
		f.exec(edgeOwner, "INSERT INTO "+edgeTable+" VALUES "+strings.TrimSuffix(strings.Repeat("(?,?,?),", crossSourceLinkKeyLimit), ","), args...)
		response := f.request("POST", "/data/query", q, false)
		if response.Code != 422 || !strings.Contains(response.Body.String(), "cross_source_link_budget") {
			t.Fatalf("partial NOT EXISTS across budget: %d %s", response.Code, response.Body)
		}
	}
}

// A PostgreSQL read holds both registrations through the final authorization
// check. A synchronous UPDATE from that callback would wait on its own request.
// Check contention without waiting, then change each registration separately
// between opening the catalogs and taking the locks.
func checkPostgresCrossSourceVersions(t *testing.T, f *mappedIntegrationFixture, q c.QuerySpec, models []c.Definition, link c.Definition, root string) {
	t.Helper()
	checks := 0
	var codes []string
	f.authorize = func(request c.AuthorizationRequest) c.Decision {
		if request.Operation == "instance.query" && request.ResourceID == models[1].ID {
			checks++
			if checks == 2 {
				for _, source := range f.sources {
					var id string
					err := f.platformRow("SELECT id FROM af_data_sources WHERE tenant_id=? AND id=? FOR UPDATE NOWAIT", f.tenant, source.ID).Scan(&id)
					codes = append(codes, postgresErrorCode(err))
				}
			}
		}
		return f.decision
	}
	if got := f.query(q, 200); len(got.Data) != 0 || len(codes) != 2 || codes[0] != "55P03" || codes[1] != "55P03" {
		t.Fatalf("expected both source registrations locked through delivery, got %v", codes)
	}
	via := c.QuerySpec{From: c.Source{SchemaID: models[1].ID}, Via: &c.LinkTraversal{LinkID: link.ID, Direction: "out", InstanceID: root},
		Select: []string{models[1].Schema.Properties[0].ID}, Page: c.Page{Limit: 1}}
	const update = "UPDATE af_data_sources SET etag=? WHERE tenant_id=? AND id=?"
	for i, source := range f.sources {
		changed := false
		f.authorize = func(request c.AuthorizationRequest) c.Decision {
			if !changed && request.Operation == "instance.read" && request.ResourceID == models[0].ID {
				f.changePlatformRow(t, update, c.NewID(), f.tenant, source.ID)
				changed = true
			}
			return f.decision
		}
		response := f.request("POST", "/data/query", via, false)
		if !changed || response.Code != 409 || mutationDecode[c.Error](t, response).Code != "source_changed" {
			t.Fatalf("stale source %d: HTTP %d", i, response.Code)
		}
		f.changePlatformRow(t, update, source.ETag, f.tenant, source.ID)
	}
	f.authorize = nil
	f.query(via, 200)
}
