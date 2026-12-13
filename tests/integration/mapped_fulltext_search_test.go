package integration_test

import (
	"context"
	"database/sql"
	"encoding/json"
	"strconv"
	"strings"
	"testing"

	c "github.com/wuhy80/AgentForge-Ontology/contracts"
)

func verifyMappedFulltextSearch(t *testing.T, ctx context.Context, db *sql.DB, admin, foreign *publicSecurityHTTP, meta, base, tenant, password string, input c.DataSourceInput, login func(string, string) *publicSecurityHTTP, publish func(c.Definition) c.CurrentDefinition) {
	table := "http_search_" + strings.ReplaceAll(c.NewID(), "-", "")[:16]
	conn, err := db.Conn(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	if _, err = conn.ExecContext(ctx, "CREATE TABLE "+table+" (tenant VARCHAR(128) NOT NULL,id BIGINT NOT NULL,title VARCHAR(255) NOT NULL,body LONGTEXT NOT NULL,secret LONGTEXT NOT NULL,PRIMARY KEY(tenant,id)) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4"); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _, _ = db.Exec("DROP TABLE IF EXISTS " + table) })
	var stopwords bool
	if err = conn.QueryRowContext(ctx, "SELECT @@SESSION.innodb_ft_enable_stopword").Scan(&stopwords); err != nil {
		t.Fatal(err)
	}
	if _, err = conn.ExecContext(ctx, "SET SESSION innodb_ft_enable_stopword=OFF"); err != nil {
		t.Fatal(err)
	}
	for _, column := range []string{"body", "secret"} {
		if _, err = conn.ExecContext(ctx, "ALTER TABLE "+table+" ADD FULLTEXT "+column+"_search ("+column+") WITH PARSER ngram"); err != nil {
			t.Fatal(err)
		}
	}
	if _, err = conn.ExecContext(ctx, "SET SESSION innodb_ft_enable_stopword=?", stopwords); err != nil {
		t.Fatal(err)
	}
	for _, row := range []struct {
		id                  int
		title, body, secret string
	}{{2, "公开", "知识图谱资料", ""}, {10, "隐藏", "知识图谱隐藏", ""}, {20, "仅私有字段", "普通内容", "知识图谱"}} {
		if _, err = db.ExecContext(ctx, "INSERT INTO "+table+" (tenant,id,title,body,secret) VALUES (?,?,?,?,?)", tenant, row.id, row.title, row.body, row.secret); err != nil {
			t.Fatal(err)
		}
	}
	input.Name = "全文检索隔离来源"
	var source c.DataSource
	admin.request("POST", base+"/data/sources", input, nil, 201, &source)
	title, body, secret := c.NewID(), c.NewID(), c.NewID()
	model := publish(c.Definition{Kind: c.KindSchema, Name: "外部检索笔记", Schema: &c.Schema{Mode: "db_2_schema", StorageLayout: "single", StorageBinding: &c.StorageBinding{DataSourceID: source.ID, Table: table, IDColumn: "id", TenantColumn: "tenant"}, Properties: []c.Property{
		{ID: title, Name: "标题", DataType: "string", Required: true, Mapping: &c.PropertyMapping{DataSourceID: source.ID, Column: "title"}},
		{ID: body, Name: "正文", DataType: "longtext", Required: true, Mapping: &c.PropertyMapping{DataSourceID: source.ID, Column: "body"}},
		{ID: secret, Name: "内部", DataType: "longtext", Required: true, Mapping: &c.PropertyMapping{DataSourceID: source.ID, Column: "secret"}},
	}, Indexes: []c.Index{{ID: c.NewID(), Name: "正文全文", Type: "fulltext", FieldIDs: []string{body}}, {ID: c.NewID(), Name: "内部全文", Type: "fulltext", FieldIDs: []string{secret}}}}})
	var role c.Role
	admin.request("POST", meta+"/metadata/admin/roles", c.RoleInput{Name: "外部全文读者"}, nil, 201, &role)
	admin.request("POST", meta+"/metadata/admin/users", c.UserInput{Username: "mapped-search-reader", DisplayName: "外部读者", Enabled: true, Password: password, RoleIDs: []string{role.ID}}, nil, 201, nil)
	var policy c.PolicyRecord
	admin.request("GET", meta+"/metadata/admin/policy", nil, nil, 200, &policy)
	rule := c.PermissionRule{ID: c.NewID(), RoleID: role.ID, Effect: "allow", Operation: "instance.query", ResourceID: model.Definition.ID, ReadFields: []string{title, body}, RowFilter: &c.Expression{Op: "ne", Field: title, Value: json.RawMessage(`"隐藏"`)}}
	policy.Current.Rules = append(policy.Current.Rules, rule)
	save := func() {
		headers := admin.request("PUT", meta+"/metadata/admin/policy", policy.Current, map[string]string{"If-Match": strconv.Quote(policy.ETag)}, 200, &policy)
		admin.request("POST", meta+"/metadata/admin/policy/publish", nil, map[string]string{"If-Match": headers.Get("ETag")}, 200, &policy)
	}
	save()
	reader := login(tenant, "mapped-search-reader")
	reader.t = t
	req := c.SearchRequest{Text: "知识图谱", SchemaIDs: []string{model.Definition.ID}, Limit: 10, CategoryID: model.Definition.CategoryID}
	var result c.SearchResult
	reader.request("POST", base+"/data/search", req, nil, 200, &result)
	if len(result.Data) != 1 || result.Data[0].ID != "2" || len(result.Data[0].Fields) != 1 || result.Data[0].Fields[0].FieldID != body {
		t.Fatal("mapped search disclosed hidden records or fields")
	}
	foreign.request("POST", base+"/data/search", req, nil, 404, nil)
	admin.request("POST", base+"/data/schemas/"+model.Definition.ID+"/search-index/rebuild", map[string]any{}, map[string]string{"If-Match": strconv.Quote(model.ETag)}, 422, nil)
	policy.Current.Rules[len(policy.Current.Rules)-1] = c.PermissionRule{ID: rule.ID, RoleID: role.ID, Effect: "deny", Operation: "instance.query", ResourceID: model.Definition.ID}
	save()
	reader.request("POST", base+"/data/search", req, nil, 403, nil)
}
