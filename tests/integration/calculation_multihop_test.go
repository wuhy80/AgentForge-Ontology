package integration_test

import (
	"encoding/json"
	"slices"
	"testing"

	c "github.com/wuhy80/AgentForge-Ontology/contracts"
)

// This fixture uses a diamond and a reverse second step. A terminal reached
// through two visible intermediate rows must contribute once, while every
// traversed model and Link still requires the caller's own current authority.
func verifyMultiHopCalculation(t *testing.T, admin, foreign *publicSecurityHTTP, meta, base, tenant, password string,
	login func(string, string) *publicSecurityHTTP, publish func(c.Definition) c.CurrentDefinition) {
	name, middleName, middleStatus, middleVisibility := c.NewID(), c.NewID(), c.NewID(), c.NewID()
	amount, endVisibility := c.NewID(), c.NewID()
	model := func(label string, fields []c.Property) c.CurrentDefinition {
		return publish(c.Definition{Kind: c.KindSchema, Name: label, Schema: &c.Schema{Mode: "schema_2_db", StorageLayout: "single", Properties: fields}})
	}
	root := model("多跳汇总对象", []c.Property{{ID: name, Name: "名称", DataType: "string"}})
	middle := model("多跳中间对象", []c.Property{{ID: middleName, Name: "名称", DataType: "string"},
		{ID: middleStatus, Name: "处理状态", DataType: "string"}, {ID: middleVisibility, Name: "中间可见范围", DataType: "string"}})
	end := model("多跳终点对象", []c.Property{{ID: amount, Name: "金额", DataType: "decimal", Precision: 24, Scale: 2, Nullable: true},
		{ID: endVisibility, Name: "终点可见范围", DataType: "string"}})
	link := func(label, source, target string) c.CurrentDefinition {
		return publish(c.Definition{Kind: c.KindLink, Name: label, Link: &c.Link{SourceSchemaID: source, TargetSchemaID: target,
			ForwardName: "关联目标", ReverseName: "关联来源", Cardinality: "N:M", OnDelete: "restrict", StorageBinding: &c.LinkStorageBinding{Mode: "managed"}}})
	}
	rid, mid, eid := root.Definition.ID, middle.Definition.ID, end.Definition.ID
	first := link("多跳一级关系", rid, mid)
	second := link("多跳反向终点关系", eid, mid)
	path := []c.CalculationRelationStep{{LinkID: first.Definition.ID, Direction: "out", NeighborSchemaID: mid},
		{LinkID: second.Definition.ID, Direction: "in", NeighborSchemaID: eid}}
	count, average, minimum, maximum := c.NewID(), c.NewID(), c.NewID(), c.NewID()
	selectedCount, selectedAverage, thirdCount, fourthCount := c.NewID(), c.NewID(), c.NewID(), c.NewID()
	property := func(id, label, op, field string, steps []c.CalculationRelationStep) c.Property {
		return c.Property{ID: id, Name: label, DataType: "decimal", Precision: 30, Scale: 2, ReadOnly: true, Nullable: true,
			Calculation: &c.Calculation{Strategy: "virtual", Expression: c.CalculationExpression{Op: op,
				Relation: &c.CalculationRelation{FieldID: field, Path: steps}}}}
	}
	selectedPath := slices.Clone(path)
	selectedPath[0].Where = &c.Expression{Op: "eq", Field: middleStatus, Value: raw("selected")}
	selectedNumericPath := slices.Clone(selectedPath)
	selectedNumericPath[1].Where = &c.Expression{Op: "gt", Field: amount, Value: raw("0.00")}
	threeSteps := append(slices.Clone(path), c.CalculationRelationStep{LinkID: second.Definition.ID, Direction: "out", NeighborSchemaID: mid})
	fourSteps := append(slices.Clone(threeSteps), path[1])
	root.Definition.Schema.Properties = append(root.Definition.Schema.Properties,
		property(count, "去重终点数量", "count", "", path), property(average, "终点平均金额", "avg", amount, path),
		property(minimum, "终点最小金额", "min", amount, path), property(maximum, "终点最大金额", "max", amount, path),
		property(selectedCount, "条件终点数量", "count", "", selectedPath), property(selectedAverage, "条件终点平均金额", "avg", amount, selectedNumericPath),
		property(thirdCount, "三跳对象数量", "count", "", threeSteps), property(fourthCount, "四跳终点数量", "count", "", fourSteps))
	definitionPath := func(id string) string { return meta + "/metadata/definitions/" + id }
	match := func(etag string) map[string]string { return map[string]string{"If-Match": `"` + etag + `"`} }
	h := admin.request("PUT", definitionPath(rid)+"/draft", root.Definition, match(root.ETag), 200, nil)
	admin.request("POST", definitionPath(rid)+"/publish", nil, map[string]string{"If-Match": h.Get("ETag")}, 200, nil)
	insert := func(schema string, values map[string]json.RawMessage) string {
		var row c.Instance
		admin.request("POST", base+"/data/schemas/"+schema+"/instances", c.WriteRequest{IdempotencyKey: c.NewID(), Values: values}, nil, 201, &row)
		return row.ID
	}
	parent := insert(rid, map[string]json.RawMessage{name: raw("多路径根对象")})
	other := insert(rid, map[string]json.RawMessage{name: raw("单分支根对象")})
	empty := insert(rid, map[string]json.RawMessage{name: raw("无关联根对象")})
	makeMiddle := func(label, status, visibility string) string {
		return insert(mid, map[string]json.RawMessage{middleName: raw(label), middleStatus: raw(status), middleVisibility: raw(visibility)})
	}
	a, b, hidden := makeMiddle("路径甲", "selected", "visible"), makeMiddle("路径乙", "other", "visible"), makeMiddle("隐藏路径", "selected", "hidden")
	edge := func(linkID, source, target string) {
		admin.request("POST", base+"/data/links/"+linkID+"/instances", c.LinkWriteRequest{SourceID: source, TargetID: target}, nil, 201, nil)
	}
	for _, target := range []string{a, b, hidden} {
		edge(first.Definition.ID, parent, target)
	}
	edge(first.Definition.ID, other, b)
	makeEnd := func(value json.RawMessage, visibility string, targets ...string) {
		id := insert(eid, map[string]json.RawMessage{amount: value, endVisibility: raw(visibility)})
		for _, target := range targets {
			edge(second.Definition.ID, id, target)
		}
	}
	makeEnd(raw("9007199254740993.01"), "visible", a, b)
	makeEnd(raw("0.02"), "visible", a)
	makeEnd(json.RawMessage("null"), "visible", b)
	makeEnd(raw("9.00"), "visible", hidden)
	makeEnd(raw("100.00"), "hidden", b)
	instancePath := func(id string) string { return base + "/data/schemas/" + rid + "/instances/" + id }
	check := func(browser *publicSecurityHTTP, id string, want map[string]string) c.Instance {
		var row c.Instance
		browser.request("GET", instancePath(id), nil, nil, 200, &row)
		for field, expected := range want {
			if string(row.Values[field]) != expected {
				t.Fatalf("multihop value %s: got %s want %s", field, row.Values[field], expected)
			}
		}
		return row
	}
	check(admin, parent, map[string]string{count: `"5.00"`, average: `"2251799813685275.51"`, minimum: `"0.02"`, maximum: `"9007199254740993.01"`, thirdCount: `"3.00"`, fourthCount: `"5.00"`})
	check(admin, empty, map[string]string{count: `"0.00"`, average: "null", minimum: "null", maximum: "null", selectedCount: `"0.00"`, selectedAverage: "null", thirdCount: `"0.00"`, fourthCount: `"0.00"`})
	foreign.request("GET", instancePath(parent), nil, nil, 404, nil)
	var role c.Role
	admin.request("POST", meta+"/metadata/admin/roles", c.RoleInput{Name: "多跳汇总读者"}, nil, 201, &role)
	admin.request("POST", meta+"/metadata/admin/users", c.UserInput{Username: "multihop-reader", DisplayName: "多跳汇总读者", Password: password, Enabled: true, RoleIDs: []string{role.ID}}, nil, 201, nil)
	var policy c.PolicyRecord
	admin.request("GET", meta+"/metadata/admin/policy", nil, nil, 200, &policy)
	rule := func(operation, id string) c.PermissionRule {
		return c.PermissionRule{ID: c.NewID(), RoleID: role.ID, Effect: "allow", Operation: operation, ResourceID: id}
	}
	for _, id := range []string{rid, mid, eid, first.Definition.ID, second.Definition.ID} {
		policy.Current.Rules = append(policy.Current.Rules, rule("definition.read", id))
	}
	for _, operation := range []string{"instance.read", "instance.query"} {
		rootRule := rule(operation, rid)
		rootRule.ReadFields = []string{"*"}
		policy.Current.Rules = append(policy.Current.Rules, rootRule)
	}
	middleRule := rule("instance.query", mid)
	middleRule.ReadFields = []string{middleName, middleVisibility}
	middleRule.RowFilter = &c.Expression{Op: "eq", Field: middleVisibility, Value: raw("visible")}
	endRule := rule("instance.query", eid)
	endRule.ReadFields = []string{amount}
	endRule.RowFilter = &c.Expression{Op: "eq", Field: endVisibility, Value: raw("visible")}
	secondRule := rule("link.query", second.Definition.ID)
	policy.Current.Rules = append(policy.Current.Rules, middleRule, endRule, rule("link.query", first.Definition.ID), secondRule)
	savePolicy := func() {
		h := admin.request("PUT", meta+"/metadata/admin/policy", policy.Current, match(policy.ETag), 200, nil)
		admin.request("POST", meta+"/metadata/admin/policy/publish", nil, map[string]string{"If-Match": h.Get("ETag")}, 200, nil)
		admin.request("GET", meta+"/metadata/admin/policy", nil, nil, 200, &policy)
	}
	reader := func() *publicSecurityHTTP { client := login(tenant, "multihop-reader"); client.t = t; return client }
	savePolicy()
	limited := reader()
	visible := check(limited, parent, map[string]string{count: `"3.00"`, average: `"4503599627370496.52"`, minimum: `"0.02"`, maximum: `"9007199254740993.01"`, thirdCount: `"2.00"`, fourthCount: `"3.00"`})
	if _, ok := visible.Values[selectedCount]; ok {
		t.Fatal("intermediate predicate disclosed protected input")
	}
	if _, ok := visible.Values[selectedAverage]; ok {
		t.Fatal("intermediate predicate disclosed protected average")
	}
	check(limited, other, map[string]string{count: `"2.00"`, average: `"9007199254740993.01"`, fourthCount: `"3.00"`})
	conditional := c.QuerySpec{From: c.Source{SchemaID: rid}, Select: []string{selectedCount, selectedAverage}, Page: c.Page{Limit: 10}}
	limited.request("POST", base+"/data/query", conditional, nil, 403, nil)
	limited.request("POST", base+"/data/query/bind", conditional, nil, 403, nil)
	query := c.QuerySpec{From: c.Source{SchemaID: rid}, Select: []string{count, average, fourthCount}, Page: c.Page{Limit: 1}}
	page := func(browser *publicSecurityHTTP) c.QueryResult {
		var result c.QueryResult
		browser.request("POST", base+"/data/query", query, nil, 200, &result)
		return result
	}
	firstPage := page(limited)
	if !firstPage.HasMore || firstPage.NextCursor == "" {
		t.Fatal("multihop projection lost continuation")
	}
	seen := map[string]bool{}
	for result := firstPage; ; result = page(limited) {
		if len(result.Data) != 1 || seen[result.Data[0].ID] {
			t.Fatal("multihop pagination repeated or omitted root")
		}
		row := result.Data[0]
		seen[row.ID] = true
		if row.ID == parent && string(row.Values[average]) != `"4503599627370496.52"` {
			t.Fatal("multihop query differs from detail")
		}
		if !result.HasMore {
			break
		}
		query.Page.Cursor = result.NextCursor
	}
	if len(seen) != 3 {
		t.Fatal("multihop pagination lost an empty root")
	}
	query.Page.Cursor = ""
	limited.request("POST", base+"/data/query/bind", query, nil, 200, nil)
	var sqlResult c.OntologySQLResult
	limited.request("POST", base+"/data/query/ontology-sql", c.OntologySQLRequest{Text: `SELECT "去重终点数量", "终点平均金额" FROM "模型演进"."多跳汇总对象" WHERE "名称" = '多路径根对象' LIMIT 10`}, nil, 200, &sqlResult)
	if len(sqlResult.Data) != 1 || string(sqlResult.Data[0].Values[average]) != `"4503599627370496.52"` {
		t.Fatal("OntologySQL did not reuse the authorized multi-hop projection")
	}
	savedPlan := query
	savedPlan.Where = &c.Expression{Op: "eq", Field: name, Value: raw("多路径根对象")}
	var saved c.SavedQuery
	limited.request("POST", base+"/data/saved-queries", c.SavedQueryInput{Name: "多跳费用统计", Source: c.SavedQuerySource{Kind: "visual"}, Query: savedPlan}, nil, 201, &saved)
	var savedResult c.QueryResult
	limited.request("POST", base+"/data/saved-queries/"+saved.ID+"/execute", c.SavedQueryExecuteRequest{}, nil, 200, &savedResult)
	if len(savedResult.Data) != 1 || string(savedResult.Data[0].Values[count]) != `"3.00"` {
		t.Fatal("saved query did not reuse the multi-hop definition")
	}
	for i := range policy.Current.Rules {
		if policy.Current.Rules[i].ID == middleRule.ID {
			policy.Current.Rules[i].ReadFields = append(policy.Current.Rules[i].ReadFields, middleStatus)
		}
	}
	savePolicy()
	limited = reader()
	query.Page.Cursor = firstPage.NextCursor
	limited.request("POST", base+"/data/query", query, nil, 422, nil)
	query.Page.Cursor = ""
	check(limited, parent, map[string]string{selectedCount: `"2.00"`, selectedAverage: `"4503599627370496.52"`})
	check(limited, other, map[string]string{selectedCount: `"0.00"`, selectedAverage: "null"})
	limited.request("POST", base+"/data/query/bind", conditional, nil, 200, nil)

	// Every intermediate definition participates in the cursor binding, even
	// if only display metadata changes and no field or physical table changes.
	beforeRename := page(limited)
	middle.Definition.Description = "多跳当前定义改变后旧游标须失效"
	h = admin.request("PUT", definitionPath(mid)+"/draft", middle.Definition, match(middle.ETag), 200, nil)
	admin.request("POST", definitionPath(mid)+"/publish", nil, map[string]string{"If-Match": h.Get("ETag")}, 200, nil)
	admin.request("GET", definitionPath(mid), nil, nil, 200, &middle)
	query.Page.Cursor = beforeRename.NextCursor
	limited.request("POST", base+"/data/query", query, nil, 422, nil)
	query.Page.Cursor = ""
	check(limited, parent, map[string]string{count: `"3.00"`, average: `"4503599627370496.52"`})
	var dependencies c.DefinitionDependencyImpact
	admin.request("GET", definitionPath(second.Definition.ID)+"/dependencies", nil, nil, 200, &dependencies)
	found := false
	for _, dependent := range dependencies.Dependents {
		if dependent.Definition.ID == rid && dependent.Definition.View == "current" && slices.Contains(dependent.Reasons, "relation-calculation") {
			found = true
		}
	}
	if !found {
		t.Fatal("later Link did not retain the root's direct calculation dependency")
	}
	middle.Definition.Schema.Properties[1].Deprecated = true
	h = admin.request("PUT", definitionPath(mid)+"/draft", middle.Definition, match(middle.ETag), 200, nil)
	var impact c.PrepareResult
	admin.request("POST", definitionPath(mid)+"/preview", nil, map[string]string{"If-Match": h.Get("ETag")}, 200, &impact)
	if !slices.ContainsFunc(impact.FieldRetirement, func(field c.FieldRetirementImpact) bool { return field.FieldID == middleStatus && field.Calculation }) {
		t.Fatal("intermediate condition field retirement missed calculation dependency")
	}
	admin.request("POST", definitionPath(mid)+"/publish", nil, map[string]string{"If-Match": h.Get("ETag")}, 422, nil)
	end.Definition.Schema.Properties[0].Deprecated = true
	h = admin.request("PUT", definitionPath(eid)+"/draft", end.Definition, match(end.ETag), 200, nil)
	admin.request("POST", definitionPath(eid)+"/preview", nil, map[string]string{"If-Match": h.Get("ETag")}, 200, &impact)
	if !slices.ContainsFunc(impact.FieldRetirement, func(field c.FieldRetirementImpact) bool { return field.FieldID == amount && field.Calculation }) {
		t.Fatal("terminal numeric field retirement missed calculation dependency")
	}
	admin.request("POST", definitionPath(eid)+"/publish", nil, map[string]string{"If-Match": h.Get("ETag")}, 422, nil)
	policy.Current.Rules = slices.DeleteFunc(policy.Current.Rules, func(rule c.PermissionRule) bool { return rule.ID == secondRule.ID })
	savePolicy()
	limited = reader()
	limited.request("POST", base+"/data/query", query, nil, 403, nil)
	limited.request("POST", base+"/data/query/bind", query, nil, 403, nil)
	limited.request("POST", base+"/data/saved-queries/"+saved.ID+"/execute", c.SavedQueryExecuteRequest{}, nil, 403, nil)
	var afterRevocation c.Instance
	limited.request("GET", instancePath(parent), nil, nil, 200, &afterRevocation)
	if len(afterRevocation.Values) != 1 || string(afterRevocation.Values[name]) != `"多路径根对象"` {
		t.Fatal("revoked later Link still disclosed calculated fields")
	}
}
