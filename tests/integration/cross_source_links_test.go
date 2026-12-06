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
	exec(pg, "INSERT INTO "+edge+" VALUES ($1,1,$2),($1,2,$3),($1,3,$2)", tenant, visible, hidden)
	model := func(source c.DataSource, table, name string) c.Definition {
		return publish(c.Definition{Kind: c.KindSchema, Name: name, Schema: &c.Schema{Mode: "db_2_schema", StorageLayout: "single",
			StorageBinding: &c.StorageBinding{DataSourceID: source.ID, Table: table, IDColumn: "id", TenantColumn: "tenant"},
			Properties:     []c.Property{{Name: "名称", DataType: "string", Required: true, Mapping: &c.PropertyMapping{DataSourceID: source.ID, Column: "label"}}}}}).Definition
	}
	root, neighbor := model(mysqlSource, left, "跨源根对象"), model(pgSource, right, "跨源关联对象")
	link := publish(c.Definition{Kind: c.KindLink, Name: "跨源会话验收", Link: &c.Link{SourceSchemaID: root.ID, TargetSchemaID: neighbor.ID, ForwardName: "关联到", ReverseName: "来自", Cardinality: "N:M", OnDelete: "restrict",
		StorageBinding: &c.LinkStorageBinding{Mode: "junction", DataSourceID: pgSource.ID, Table: edge, TenantColumn: "tenant", SourceColumn: "l", TargetColumn: "r"}}}).Definition

	queryURL := dataURL + "/data/query"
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
	for _, id := range []string{root.ID, neighbor.ID, link.ID} {
		policy.Current.Rules = append(policy.Current.Rules, c.PermissionRule{ID: c.NewID(), RoleID: role.ID, Effect: "allow", Operation: "definition.read", ResourceID: id})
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
	via := c.QuerySpec{From: c.Source{SchemaID: neighbor.ID}, Select: []string{neighbor.Schema.Properties[0].ID},
		Via: &c.LinkTraversal{LinkID: link.ID, Direction: "out", InstanceID: "1"}, Page: c.Page{Limit: 10}}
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
	q.Page.Cursor, q.Relation.Operator = cursor, "exists"
	apply(withoutLink)
	reader.request("POST", queryURL, q, nil, 403, nil)
	renewed := login(tenant, "link-reader")
	renewed.t = t
	renewed.request("POST", queryURL, q, nil, 403, nil)
	renewed.request("POST", metaURL+"/metadata/auth/logout", nil, nil, 204, nil)
	renewed.request("POST", queryURL, q, nil, 401, nil)
}
