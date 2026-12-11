package integration_test

import (
	"encoding/json"
	"testing"

	c "github.com/wuhy80/AgentForge-Ontology/contracts"
)

func verifyRelationCalculation(t *testing.T, admin, foreign *publicSecurityHTTP, meta, base, tenant, password string,
	login func(string, string) *publicSecurityHTTP, publish func(c.Definition) c.CurrentDefinition) {
	name, amount, access := c.NewID(), c.NewID(), c.NewID()
	countID, sumID := c.NewID(), c.NewID()
	model := func(label string, fields []c.Property) c.CurrentDefinition {
		return publish(c.Definition{Kind: c.KindSchema, Name: label, Schema: &c.Schema{Mode: "schema_2_db", StorageLayout: "single", Properties: fields}})
	}
	root := model("汇总对象", []c.Property{{ID: name, Name: "名称", DataType: "string"}})
	neighbor := model("汇总条目", []c.Property{{ID: amount, Name: "金额", DataType: "decimal", Precision: 24, Scale: 2, Nullable: true}, {ID: access, Name: "可见范围", DataType: "string"}})
	rid, nid := root.Definition.ID, neighbor.Definition.ID
	link := publish(c.Definition{Kind: c.KindLink, Name: "汇总成员", Link: &c.Link{SourceSchemaID: nid, TargetSchemaID: rid, ForwardName: "所属对象", ReverseName: "条目", Cardinality: "N:M", OnDelete: "restrict", StorageBinding: &c.LinkStorageBinding{Mode: "managed"}}})
	lid := link.Definition.ID
	calc := func(id, op, field string) c.Property {
		return c.Property{ID: id, Name: map[string]string{"sum": "条目合计", "count": "条目数量"}[op], DataType: "decimal", Precision: 30, Scale: 2, ReadOnly: true, Nullable: true,
			Calculation: &c.Calculation{Strategy: "virtual", Expression: c.CalculationExpression{Op: op, Relation: &c.CalculationRelation{LinkID: lid, Direction: "in", NeighborSchemaID: nid, FieldID: field}}}}
	}
	match := func(etag string) map[string]string { return map[string]string{"If-Match": `"` + etag + `"`} }
	root.Definition.Schema.Properties = append(root.Definition.Schema.Properties, calc(countID, "count", ""), calc(sumID, "sum", amount))
	def := meta + "/metadata/definitions/"
	h := admin.request("PUT", def+rid+"/draft", root.Definition, match(root.ETag), 200, nil)
	admin.request("POST", def+rid+"/publish", nil, map[string]string{"If-Match": h.Get("ETag")}, 200, nil)
	insert := func(schema string, values map[string]json.RawMessage) string {
		var row c.Instance
		admin.request("POST", base+"/data/schemas/"+schema+"/instances", c.WriteRequest{IdempotencyKey: c.NewID(), Values: values}, nil, 201, &row)
		return row.ID
	}
	parent := insert(rid, map[string]json.RawMessage{name: raw("有条目")})
	empty := insert(rid, map[string]json.RawMessage{name: raw("无条目")})
	for _, item := range [][2]string{{"9007199254740993.01", "visible"}, {"0.02", "visible"}, {"99.00", "hidden"}} {
		child := insert(nid, map[string]json.RawMessage{amount: raw(item[0]), access: raw(item[1])})
		admin.request("POST", base+"/data/links/"+lid+"/instances", c.LinkWriteRequest{SourceID: child, TargetID: parent}, nil, 201, nil)
	}
	path := base + "/data/schemas/" + rid + "/instances/"
	check := func(browser *publicSecurityHTTP, id, count, total string) {
		var row c.Instance
		browser.request("GET", path+id, nil, nil, 200, &row)
		if string(row.Values[countID]) != count || string(row.Values[sumID]) != total {
			t.Fatalf("wrong relation values: %s, %s", row.Values[countID], row.Values[sumID])
		}
	}
	check(admin, parent, `"3.00"`, `"9007199254741092.03"`)
	check(admin, empty, `"0.00"`, "null")
	foreign.request("GET", path+parent, nil, nil, 404, nil)
	query := c.QuerySpec{From: c.Source{SchemaID: rid}, Select: []string{sumID, countID}, Page: c.Page{Limit: 1}}
	var role c.Role
	admin.request("POST", meta+"/metadata/admin/roles", c.RoleInput{Name: "汇总查询角色"}, nil, 201, &role)
	admin.request("POST", meta+"/metadata/admin/users", c.UserInput{Username: "rollup-reader", DisplayName: "汇总读者", Password: password, Enabled: true, RoleIDs: []string{role.ID}}, nil, 201, nil)
	var policy c.PolicyRecord
	admin.request("GET", meta+"/metadata/admin/policy", nil, nil, 200, &policy)
	rule := func(op, id string) c.PermissionRule {
		return c.PermissionRule{ID: c.NewID(), RoleID: role.ID, Effect: "allow", Operation: op, ResourceID: id}
	}
	edge := rule("link.query", lid)
	read := rule("instance.read", rid)
	read.ReadFields = []string{"*"}
	list := rule("instance.query", rid)
	list.ReadFields = []string{"*"}
	child := rule("instance.query", nid)
	child.ReadFields = []string{amount}
	child.RowFilter = &c.Expression{Op: "eq", Field: access, Value: raw("visible")}
	policy.Current.Rules = append(policy.Current.Rules, rule("definition.read", rid), rule("definition.read", nid), rule("definition.read", lid), read, list, child, edge)
	savePolicy := func() {
		h := admin.request("PUT", meta+"/metadata/admin/policy", policy.Current, match(policy.ETag), 200, nil)
		admin.request("POST", meta+"/metadata/admin/policy/publish", nil, map[string]string{"If-Match": h.Get("ETag")}, 200, nil)
		admin.request("GET", meta+"/metadata/admin/policy", nil, nil, 200, &policy)
	}
	savePolicy()
	reader := login(tenant, "rollup-reader")
	check(reader, parent, `"2.00"`, `"9007199254740993.03"`)
	page := func() c.QueryResult {
		var result c.QueryResult
		reader.request("POST", base+"/data/query", query, nil, 200, &result)
		return result
	}
	first := page()
	if !first.HasMore || len(first.Data) != 1 {
		t.Fatal("missing rollup continuation")
	}
	query.Page.Cursor = first.NextCursor
	second := page()
	if second.HasMore || len(second.Data) != 1 || second.Data[0].ID == first.Data[0].ID {
		t.Fatal("invalid continuation")
	}
	for _, r := range append(first.Data, second.Data...) {
		if r.ID == parent && string(r.Values[sumID]) != `"9007199254740993.03"` {
			t.Fatal("query computed different rollup from detail")
		}
	}
	query.Page.Cursor = ""
	reader.request("POST", base+"/data/query/bind", query, nil, 200, nil)
	query.OrderBy = []c.Order{{Field: sumID, Direction: "asc"}}
	reader.request("POST", base+"/data/query", query, nil, 422, nil)
	query.OrderBy = nil
	neighbor.Definition.Schema.Properties[0].Deprecated = true
	h = admin.request("PUT", def+nid+"/draft", neighbor.Definition, match(neighbor.ETag), 200, nil)
	var preview c.PrepareResult
	admin.request("POST", def+nid+"/preview", nil, map[string]string{"If-Match": h.Get("ETag")}, 200, &preview)
	if len(preview.FieldRetirement) != 1 || !preview.FieldRetirement[0].Calculation {
		t.Fatal("missing referencing calculation")
	}
	admin.request("POST", def+nid+"/publish", nil, map[string]string{"If-Match": h.Get("ETag")}, 422, nil)
	var remaining []c.PermissionRule
	for _, r := range policy.Current.Rules {
		if r.ID != edge.ID {
			remaining = append(remaining, r)
		}
	}
	policy.Current.Rules = remaining
	savePolicy()
	reader = login(tenant, "rollup-reader")
	reader.request("POST", base+"/data/query", query, nil, 403, nil)
	reader.request("POST", base+"/data/query/bind", query, nil, 403, nil)
	var safe c.Instance
	reader.request("GET", path+parent, nil, nil, 200, &safe)
	if _, ok := safe.Values[sumID]; ok || len(safe.Values) != 1 {
		t.Fatal("revoked relationship disclosed aggregate")
	}
}
