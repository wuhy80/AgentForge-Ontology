package integration_test

import (
	"database/sql"
	"net/url"
	"strconv"
	"strings"
	"testing"

	c "github.com/wuhy80/AgentForge-Ontology/contracts"
	"github.com/wuhy80/AgentForge-Ontology/libs/storage"
)

func crossLinkPostgresSource(t *testing.T, dsn string) *c.DataSourceInput {
	t.Helper()
	u, err := url.Parse(dsn)
	if err != nil || u.User == nil || u.Hostname() != "127.0.0.1" || (u.Scheme != "postgres" && u.Scheme != "postgresql") {
		t.Fatal("cross-source fixture requires an isolated loopback PostgreSQL URL")
	}
	port, err := strconv.Atoi(u.Port())
	if err != nil || port < 1 || port > 65535 {
		t.Fatal("invalid isolated PostgreSQL port")
	}
	password, _ := u.User.Password()
	return &c.DataSourceInput{Name: "跨源联调目标", Driver: "postgresql", Host: u.Hostname(), Port: port,
		Database: strings.TrimPrefix(u.Path, "/"), Username: u.User.Username(), Password: &password, TLSMode: "disable", TenantIsolation: "column", Enabled: true}
}

func verifyCrossSourceLinkSessions(t *testing.T, de *storage.Engine, mysqlSource c.DataSource, input c.DataSourceInput, pgDSN, tenant, password, metaURL, dataURL string,
	login func(string, string) *publicSecurityHTTP, publish func(c.Definition) c.CurrentDefinition, outsider *publicSecurityHTTP) {
	t.Helper()
	admin := login(tenant, "admin")
	admin.t = t
	var pgSource c.DataSource
	admin.request("POST", dataURL+"/data/sources", input, nil, 201, &pgSource)
	pg, err := sql.Open("pgx", pgDSN)
	if err != nil {
		t.Fatal("cannot open isolated PostgreSQL source")
	}
	t.Cleanup(func() { _ = pg.Close() })
	exec := func(db *sql.DB, statement string, args ...any) {
		t.Helper()
		if _, err := db.Exec(statement, args...); err != nil {
			t.Fatal(err)
		}
	}
	suffix := strings.ReplaceAll(c.NewID(), "-", "")
	left, right, edge := "qa_left_"+suffix, "qa_right_"+suffix, "qa_edge_"+suffix
	exec(de.DB(), "CREATE TABLE "+left+" (tenant VARCHAR(128) NOT NULL,id BIGINT NOT NULL,label VARCHAR(30) NOT NULL,PRIMARY KEY(tenant,id))")
	t.Cleanup(func() { exec(de.DB(), "DROP TABLE "+left) })
	exec(pg, "CREATE TABLE "+right+" (tenant VARCHAR(128) NOT NULL,id UUID NOT NULL,label VARCHAR(30) NOT NULL,PRIMARY KEY(tenant,id))")
	t.Cleanup(func() { exec(pg, "DROP TABLE "+right) })
	exec(pg, "CREATE TABLE "+edge+" (tenant VARCHAR(128) NOT NULL,l BIGINT NOT NULL,r UUID NOT NULL,PRIMARY KEY(tenant,l,r))")
	t.Cleanup(func() { exec(pg, "DROP TABLE "+edge) })
	exec(pg, "CREATE INDEX qa_reverse_"+suffix+" ON "+edge+" (tenant,r,l)")
	visible, hidden := c.NewID(), c.NewID()
	exec(de.DB(), "INSERT INTO "+left+" VALUES (?,1,'one'),(?,2,'two'),(?,3,'three')", tenant, tenant, tenant)
	exec(pg, "INSERT INTO "+right+" VALUES ($1,$2,'visible'),($1,$3,'hidden')", tenant, visible, hidden)
	exec(pg, "INSERT INTO "+edge+" VALUES ($1,1,$2)", tenant+"-other", visible)
	model := func(source c.DataSource, table, name string) c.Definition {
		return publish(c.Definition{Kind: c.KindSchema, Name: name, Schema: &c.Schema{Mode: "db_2_schema", StorageLayout: "single",
			StorageBinding: &c.StorageBinding{DataSourceID: source.ID, Table: table, IDColumn: "id", TenantColumn: "tenant"},
			Properties:     []c.Property{{Name: "名称", DataType: "string", Required: true, Mapping: &c.PropertyMapping{DataSourceID: source.ID, Column: "label"}}}}}).Definition
	}
	root, neighbor := model(mysqlSource, left, "跨源根对象"), model(pgSource, right, "跨源关联对象")
	current := publish(c.Definition{Kind: c.KindLink, Name: "跨源会话验收", Link: &c.Link{SourceSchemaID: root.ID, TargetSchemaID: neighbor.ID, ForwardName: "关联到", ReverseName: "来自", Cardinality: "N:M", OnDelete: "restrict",
		StorageBinding: &c.LinkStorageBinding{Mode: "junction", DataSourceID: pgSource.ID, Table: edge, TenantColumn: "tenant", SourceColumn: "l", TargetColumn: "r"}}})
	link := current.Definition

	queryURL := dataURL + "/data/query"
	path := metaURL + "/metadata/definitions/" + link.ID
	match := map[string]string{"If-Match": `"` + current.ETag + `"`}
	admin.request("GET", path+"/disable-preview", nil, match, 200, nil)
	exec(pg, "INSERT INTO "+edge+" VALUES ($1,1,$2)", tenant, visible)
	var blocker c.Error
	admin.request("POST", path+"/disable", nil, match, 409, &blocker)
	if blocker.Code != "definition_data_in_use" {
		t.Fatalf("cross-source edge added after preview: %s", blocker.Code)
	}
	exec(pg, "DELETE FROM "+edge+" WHERE tenant=$1", tenant)
	admin.request("POST", path+"/disable", nil, match, 200, nil)
	exec(pg, "INSERT INTO "+edge+" VALUES ($1,1,$2),($1,2,$3),($1,3,$2)", tenant, visible, hidden)
	traversal := c.QuerySpec{From: c.Source{SchemaID: neighbor.ID}, Select: []string{neighbor.Schema.Properties[0].ID},
		Via: &c.LinkTraversal{LinkID: link.ID, Direction: "out", InstanceID: "1"}, Page: c.Page{Limit: 10}}
	admin.request("POST", queryURL, traversal, nil, 409, &blocker)
	if blocker.Code != "definition_unavailable" {
		t.Fatalf("disabled cross-source traversal: %s", blocker.Code)
	}
	admin.request("GET", path+"/restore-preview", nil, match, 200, nil)
	var restored c.CurrentDefinition
	admin.request("POST", path+"/restore", nil, match, 200, &restored)
	if restored.ETag != current.ETag || restored.Status != "active" || restored.Definition.ID != link.ID {
		t.Fatal("restored cross-source link lost its identity")
	}
	var restoredRows c.QueryResult
	admin.request("POST", queryURL, traversal, nil, 200, &restoredRows)
	if len(restoredRows.Data) != 1 || restoredRows.Data[0].ID != visible {
		t.Fatal("restored cross-source binding missed its original target")
	}
	var sqlPage c.OntologySQLResult
	admin.request("POST", queryURL+"/ontology-sql", c.OntologySQLRequest{DefaultCategoryID: root.CategoryID,
		Text: `SELECT "r"."名称" FROM "跨源根对象" AS "r" WHERE NOT EXISTS (SELECT 1 FROM LINK "r"."关联到" WHERE "关联到"."名称" = 'visible')`}, nil, 200, &sqlPage)
	if len(sqlPage.Data) != 1 || sqlPage.Data[0].ID != "2" || sqlPage.Query.Relation == nil || sqlPage.Query.Relation.LinkID != link.ID {
		t.Fatal("cross-source SQL execution returned the wrong root or link binding")
	}

	var role c.Role
	admin.request("POST", metaURL+"/metadata/admin/roles", c.RoleInput{Name: "跨源查询读者"}, nil, 201, &role)
	admin.request("POST", metaURL+"/metadata/admin/users", c.UserInput{Username: "link-reader", Password: password, DisplayName: "跨源读者", Enabled: true, RoleIDs: []string{role.ID}}, nil, 201, nil)
	policyURL := metaURL + "/metadata/admin/policy"
	var policy c.PolicyRecord
	admin.request("GET", policyURL, nil, nil, 200, &policy)
	// Text compilation resolves aliases through the public category and definition
	// directories. Instance and Link query grants below stay resource-specific.
	for _, operation := range []string{"organization.read", "definition.read"} {
		policy.Current.Rules = append(policy.Current.Rules, c.PermissionRule{ID: c.NewID(), RoleID: role.ID, Effect: "allow", Operation: operation, ResourceID: "*"})
	}
	for _, d := range []c.Definition{root, neighbor} {
		for _, op := range []string{"instance.read", "instance.query"} {
			field := d.Schema.Properties[0].ID
			rule := c.PermissionRule{ID: c.NewID(), RoleID: role.ID, Effect: "allow", Operation: op, ResourceID: d.ID, ReadFields: []string{field}}
			if d.ID == neighbor.ID {
				rule.RowFilter = &c.Expression{Field: field, Op: "eq", Value: raw("visible")}
			}
			policy.Current.Rules = append(policy.Current.Rules, rule)
		}
	}
	withoutLink := policy.Current
	policy.Current.Rules = append(policy.Current.Rules, c.PermissionRule{ID: c.NewID(), RoleID: role.ID, Effect: "allow", Operation: "link.query", ResourceID: link.ID})
	apply := func(config c.PermissionPolicy) {
		var latest c.PolicyRecord
		admin.request("GET", policyURL, nil, nil, 200, &latest)
		headers := admin.request("PUT", policyURL, config, map[string]string{"If-Match": `"` + latest.ETag + `"`}, 200, nil)
		admin.request("POST", policyURL+"/publish", nil, map[string]string{"If-Match": headers.Get("ETag")}, 200, nil)
		admin = login(tenant, "admin")
		admin.t = t
	}
	apply(policy.Current)
	reader := login(tenant, "link-reader")
	reader.t = t
	via := traversal
	var navigation c.QueryResult
	reader.request("POST", queryURL, via, nil, 200, &navigation)
	if len(navigation.Data) != 1 || navigation.Data[0].ID != visible {
		t.Fatal("cross-source navigation missed the authorized UUID target")
	}
	via.Via.InstanceID = "2"
	reader.request("POST", queryURL, via, nil, 200, &navigation)
	if len(navigation.Data) != 0 {
		t.Fatal("cross-source navigation returned a hidden UUID target")
	}
	q := c.QuerySpec{From: c.Source{SchemaID: root.ID}, Select: []string{root.Schema.Properties[0].ID}, Relation: &c.RelationFilter{LinkID: link.ID, Direction: "out", Operator: "exists"}, Page: c.Page{Limit: 1}}
	var page c.QueryResult
	reader.request("POST", queryURL, q, nil, 200, &page)
	if len(page.Data) != 1 || page.Data[0].ID != "1" || page.NextCursor == "" {
		t.Fatal("missing authorized first page")
	}
	cursor := page.NextCursor
	q.Page.Cursor = cursor
	reader.request("POST", queryURL, q, nil, 200, &page)
	if len(page.Data) != 1 || page.Data[0].ID != "3" || page.HasMore {
		t.Fatal("wrong authorized continuation")
	}
	q.Page.Cursor, q.Relation.Operator = "", "not_exists"
	reader.request("POST", queryURL, q, nil, 200, &page)
	if len(page.Data) != 1 || page.Data[0].ID != "2" || page.HasMore {
		t.Fatal("hidden neighbor affected absence")
	}
	outsider.request("POST", queryURL, q, nil, 404, nil)
	joinSQL := `SELECT "r"."名称", "n"."名称" FROM "跨源根对象" AS "r" LEFT JOIN LINK "r"."关联到" AS "n" LIMIT 1`
	statement := c.OntologySQLRequest{Text: joinSQL, DefaultCategoryID: root.CategoryID}
	var analysis c.OntologySQLAnalysis
	reader.request("POST", queryURL+"/ontology-sql/analyze", statement, nil, 200, &analysis)
	if len(analysis.Diagnostics) != 0 {
		t.Fatalf("cross-source join analysis: %s (%s)", analysis.Diagnostics[0].Code, analysis.Diagnostics[0].Message)
	}
	var joinPage c.OntologySQLResult
	reader.request("POST", queryURL+"/ontology-sql", statement, nil, 200, &joinPage)
	if !joinPage.RowMode || len(joinPage.Rows) != 1 || !joinPage.HasMore || len(joinPage.Rows[0].Entities) != 2 || joinPage.Rows[0].Entities[1].InstanceID != visible {
		t.Fatal("cross-source SQL join missed the authorized first tuple")
	}
	var bound c.QueryBinding
	reader.request("POST", queryURL+"/bind", joinPage.Query, nil, 200, &bound)
	if bound.Query.Rows == nil || len(bound.Query.Rows.Joins) != 1 || bound.Query.Rows.Joins[0].LinkID != link.ID {
		t.Fatal("cross-source row binding lost the stable edge")
	}
	outsider.request("POST", queryURL, bound.Query, nil, 404, nil)
	sdk := startDataSetSDKScenario(t, reader, reader.client, dataURL, "cross-source-rows", map[string]any{"query": bound.Query})
	var saved c.SavedQuery
	reader.request("POST", dataURL+"/data/saved-queries", c.SavedQueryInput{Name: "跨源关系验收", Source: c.SavedQuerySource{Kind: "ontology-sql", Text: joinSQL, DefaultCategoryID: root.CategoryID}, Query: bound.Query}, nil, 201, &saved)
	runSaved := dataURL + "/data/saved-queries/" + saved.ID + "/execute"
	var firstRow, secondRow c.QueryResult
	reader.request("POST", runSaved, c.SavedQueryExecuteRequest{}, nil, 200, &firstRow)
	if firstRow.NextCursor == "" || len(firstRow.Rows) != 1 || firstRow.Rows[0].ID != joinPage.Rows[0].ID {
		t.Fatal("saved join returned a different first tuple")
	}
	reader.request("POST", runSaved, c.SavedQueryExecuteRequest{Cursor: firstRow.NextCursor}, nil, 200, &secondRow)
	if len(secondRow.Rows) != 1 || len(secondRow.Rows[0].Entities) != 1 || secondRow.Rows[0].Entities[0].InstanceID != "2" || string(secondRow.Rows[0].Values["n1."+neighbor.Schema.Properties[0].ID]) != "null" {
		t.Fatal("hidden neighbor should leave exactly one null-extended row")
	}
	q.Page.Cursor, q.Relation.Operator = cursor, "exists"
	apply(withoutLink)
	sdk.stage("revoked", nil)
	reader.request("POST", queryURL, q, nil, 403, nil)
	renewed := login(tenant, "link-reader")
	renewed.t = t
	renewed.request("POST", queryURL, q, nil, 403, nil)
	renewed.request("POST", queryURL+"/bind", bound.Query, nil, 403, nil)
	renewed.request("POST", queryURL, bound.Query, nil, 403, nil)
	renewed.request("POST", runSaved, c.SavedQueryExecuteRequest{Cursor: firstRow.NextCursor}, nil, 403, nil)
	// Revocation stops execution, but the reader's saved plan still refers to the Link.
	exec(pg, "DELETE FROM "+edge+" WHERE tenant=$1", tenant)
	admin.request("POST", path+"/disable", nil, match, 409, &blocker)
	if blocker.Code != "definition_saved_query_in_use" {
		t.Fatalf("cross-source Link ignored a retained reader template: %s", blocker.Code)
	}
	renewed.request("DELETE", dataURL+"/data/saved-queries/"+saved.ID, nil, map[string]string{"If-Match": `"` + saved.ETag + `"`}, 204, nil)
	renewed.request("POST", metaURL+"/metadata/auth/logout", nil, nil, 204, nil)
	renewed.request("POST", queryURL, q, nil, 401, nil)
	admin.request("POST", path+"/disable", nil, match, 200, nil)
	admin.request("GET", path+"/delete-preview", nil, match, 204, nil)
	exec(pg, "INSERT INTO "+edge+" VALUES ($1,1,$2)", tenant, visible)
	admin.request("DELETE", path, nil, match, 409, &blocker)
	if blocker.Code != "definition_data_in_use" {
		t.Fatalf("cross-source deletion ignored an edge added after preview: %s", blocker.Code)
	}
	exec(pg, "DELETE FROM "+edge+" WHERE tenant=$1", tenant)
	admin.request("DELETE", path, nil, match, 204, nil)
	admin.request("POST", queryURL, traversal, nil, 404, nil)
	var foreignEdges int
	if err := pg.QueryRow("SELECT COUNT(*) FROM "+edge+" WHERE tenant=$1", tenant+"-other").Scan(&foreignEdges); err != nil || foreignEdges != 1 {
		t.Fatalf("logical deletion did not preserve the foreign edge: count=%d err=%v", foreignEdges, err)
	}
}
