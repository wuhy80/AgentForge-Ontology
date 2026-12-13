package integration_test

import (
	"encoding/json"
	"strconv"
	"testing"

	c "github.com/wuhy80/AgentForge-Ontology/contracts"
)

func verifyFulltextSearch(t *testing.T, admin, foreign *publicSecurityHTTP, meta, base, tenant, password string, login func(string, string) *publicSecurityHTTP, publish func(c.Definition) c.CurrentDefinition) {
	title, body, secret := c.NewID(), c.NewID(), c.NewID()
	makeModel := func(name string) c.CurrentDefinition {
		return publish(c.Definition{Kind: c.KindSchema, Name: name, Schema: &c.Schema{Mode: "schema_2_db", StorageLayout: "single", Properties: []c.Property{
			{ID: title, Name: "标题", DataType: "string"}, {ID: body, Name: "正文", DataType: "longtext"}, {ID: secret, Name: "内部内容", DataType: "text", Nullable: true},
		}, Indexes: []c.Index{{ID: c.NewID(), Name: "正文全文", Type: "fulltext", FieldIDs: []string{body}}, {ID: c.NewID(), Name: "内部全文", Type: "fulltext", FieldIDs: []string{secret}}}}})
	}
	first, second := makeModel("检索笔记"), makeModel("检索资料")
	insert := func(model c.CurrentDefinition, name, content, internal string) string {
		var row c.Instance
		admin.request("POST", base+"/data/schemas/"+model.Definition.ID+"/instances", c.WriteRequest{IdempotencyKey: c.NewID(), Values: map[string]json.RawMessage{title: raw(name), body: raw(content), secret: raw(internal)}}, nil, 201, &row)
		return row.ID
	}
	visible := map[string]bool{insert(first, "公开笔记", "中文知识图谱帮助 <script>", ""): true, insert(second, "公开资料", "知识图谱应用", ""): true}
	insert(first, "隐藏记录", "知识图谱内部", "")
	insert(second, "只命中内部字段", "普通内容", "知识图谱")
	var role c.Role
	admin.request("POST", meta+"/metadata/admin/roles", c.RoleInput{Name: "全文检索读者"}, nil, 201, &role)
	admin.request("POST", meta+"/metadata/admin/users", c.UserInput{Username: "search-reader", DisplayName: "检索读者", Password: password, Enabled: true, RoleIDs: []string{role.ID}}, nil, 201, nil)
	var policy c.PolicyRecord
	admin.request("GET", meta+"/metadata/admin/policy", nil, nil, 200, &policy)
	for _, model := range []c.CurrentDefinition{first, second} {
		policy.Current.Rules = append(policy.Current.Rules, c.PermissionRule{ID: c.NewID(), RoleID: role.ID, Effect: "allow", Operation: "instance.query", ResourceID: model.Definition.ID, ReadFields: []string{title, body}, RowFilter: &c.Expression{Op: "ne", Field: title, Value: raw("隐藏记录")}})
	}
	save := func() {
		headers := admin.request("PUT", meta+"/metadata/admin/policy", policy.Current, map[string]string{"If-Match": strconv.Quote(policy.ETag)}, 200, &policy)
		admin.request("POST", meta+"/metadata/admin/policy/publish", nil, map[string]string{"If-Match": headers.Get("ETag")}, 200, &policy)
	}
	save()
	reader := login(tenant, "search-reader")
	reader.t = t
	request := c.SearchRequest{Text: "知识图谱", SchemaIDs: []string{first.Definition.ID, second.Definition.ID}, CategoryID: first.Definition.CategoryID, Limit: 1}
	var page c.SearchResult
	headers := reader.request("POST", base+"/data/search", request, nil, 200, &page)
	if len(page.Data) != 1 || !page.HasMore || headers.Get("Cache-Control") != "no-store" {
		t.Fatal("expected private paginated search")
	}
	cursor := page.NextCursor
	for {
		for _, hit := range page.Data {
			if !visible[hit.ID] || len(hit.Fields) != 1 || hit.Fields[0].FieldID != body {
				t.Fatal("search disclosed unreadable record or field")
			}
			delete(visible, hit.ID)
		}
		if !page.HasMore {
			break
		}
		request.Cursor = page.NextCursor
		reader.request("POST", base+"/data/search", request, nil, 200, &page)
	}
	if len(visible) != 0 {
		t.Fatal("cross-model continuation skipped visible records")
	}
	request.Cursor = ""
	request.CategoryID = c.NewID()
	reader.request("POST", base+"/data/search", request, nil, 422, nil)
	request.CategoryID = first.Definition.CategoryID
	foreign.request("POST", base+"/data/search", request, nil, 404, nil)
	path := base + "/data/schemas/" + first.Definition.ID + "/search-index/rebuild"
	reader.request("POST", path, map[string]any{}, map[string]string{"If-Match": strconv.Quote(first.ETag)}, 403, nil)
	admin.request("POST", path, map[string]any{}, map[string]string{"If-Match": strconv.Quote(first.ETag)}, 200, nil)
	for i := range policy.Current.Rules {
		if policy.Current.Rules[i].RoleID == role.ID {
			policy.Current.Rules[i].Effect = "deny"
			policy.Current.Rules[i].ReadFields = nil
			policy.Current.Rules[i].RowFilter = nil
		}
	}
	save()
	request.Cursor = cursor
	reader.request("POST", base+"/data/search", request, nil, 403, nil)
	request.Cursor = ""
	reader.request("POST", base+"/data/search", request, nil, 403, nil)
}
