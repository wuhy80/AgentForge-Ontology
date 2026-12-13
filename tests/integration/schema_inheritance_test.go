package integration_test

import (
	"encoding/json"
	"slices"
	"strconv"
	"testing"

	c "github.com/wuhy80/AgentForge-Ontology/contracts"
)

func verifySchemaInheritance(t *testing.T, admin, foreign *publicSecurityHTTP, meta, base, tenant, password string, login func(string, string) *publicSecurityHTTP, publish func(c.Definition) c.CurrentDefinition) {
	t.Helper()
	name, amount, local := c.NewID(), c.NewID(), c.NewID()
	parent := publish(c.Definition{Kind: c.KindSchema, Name: "继承验收基类", Schema: &c.Schema{Abstract: true, Mode: "schema_2_db", StorageLayout: "single", Properties: []c.Property{{ID: name, Name: "编码", DataType: "string", Required: true}, {ID: amount, Name: "金额", DataType: "decimal", Precision: 24, Scale: 2, Nullable: true}}, Indexes: []c.Index{{ID: c.NewID(), Name: "具体类型内编码唯一", Unique: true, FieldIDs: []string{name}}}}})
	childA := publish(c.Definition{Kind: c.KindSchema, Name: "继承验收子类甲", Schema: &c.Schema{BaseSchemaRef: &c.SchemaReference{ID: parent.Definition.ID}, Mode: "schema_2_db", StorageLayout: "single", Properties: []c.Property{{ID: local, Name: "备注", DataType: "string", Nullable: true}}}})
	childB := publish(c.Definition{Kind: c.KindSchema, Name: "继承验收子类乙", Schema: &c.Schema{BaseSchemaRef: &c.SchemaReference{ID: parent.Definition.ID}, Mode: "schema_2_db", StorageLayout: "single", Properties: []c.Property{}}})
	for _, child := range []c.CurrentDefinition{childA, childB} {
		if !slices.Contains(child.Definition.Schema.AncestorIDs, parent.Definition.ID) {
			t.Fatal("inheritance ancestry missing")
		}
		field, ok := findInheritedField(child.Definition.Schema.Properties, name)
		if !ok || field.InheritedFrom != parent.Definition.ID || field.DataType != "string" {
			t.Fatal("inherited field identity or provenance changed")
		}
	}
	insert := func(model c.CurrentDefinition, value string) c.Instance {
		var out c.Instance
		admin.request("POST", base+"/data/schemas/"+model.Definition.ID+"/instances", c.WriteRequest{IdempotencyKey: c.NewID(), Values: map[string]json.RawMessage{name: raw("同一编码"), amount: raw(value)}}, nil, 201, &out)
		if out.SchemaID != model.Definition.ID {
			t.Fatal("instance lost concrete type")
		}
		return out
	}
	a, b := insert(childA, "10.00"), insert(childB, "2.50")
	admin.request("POST", base+"/data/schemas/"+parent.Definition.ID+"/instances", c.WriteRequest{IdempotencyKey: c.NewID(), Values: map[string]json.RawMessage{name: raw("不得创建父实体")}}, nil, 422, nil)
	query := c.QuerySpec{From: c.Source{SchemaID: parent.Definition.ID}, Select: []string{name, amount}, Page: c.Page{Limit: 1}, OrderBy: []c.Order{{Field: amount, Direction: "asc"}}}
	var result c.QueryResult
	admin.request("POST", base+"/data/query", query, nil, 200, &result)
	if len(result.Data) != 0 {
		t.Fatal("exact abstract query included child entities")
	}
	query.IncludeSubtypes = true
	admin.request("POST", base+"/data/query", query, nil, 200, &result)
	if len(result.Data) != 1 || result.Data[0].ID != b.ID || result.Data[0].SchemaID != childB.Definition.ID || !result.HasMore {
		t.Fatal("global subtype sort/page or concrete identity incorrect")
	}
	query.Page.Cursor = result.NextCursor
	admin.request("POST", base+"/data/query", query, nil, 200, &result)
	if len(result.Data) != 1 || result.Data[0].ID != a.ID || result.Data[0].SchemaID != childA.Definition.ID || result.HasMore {
		t.Fatal("subtype continuation lost a concrete row")
	}
	query.Page.Cursor = ""
	foreign.request("POST", base+"/data/query", query, nil, 404, nil)
	var binding c.QueryBinding
	admin.request("POST", base+"/data/query/bind", query, nil, 200, &binding)
	if !binding.Query.IncludeSubtypes {
		t.Fatal("binding silently removed type expansion")
	}
	var saved c.SavedQuery
	admin.request("POST", base+"/data/saved-queries", c.SavedQueryInput{Name: "继承族查询", Source: c.SavedQuerySource{Kind: "visual"}, Query: binding.Query}, nil, 201, &saved)
	admin.request("POST", base+"/data/saved-queries/"+saved.ID+"/execute", c.SavedQueryExecuteRequest{}, nil, 200, &result)
	if len(result.Data) != 1 || result.Data[0].SchemaID != childB.Definition.ID {
		t.Fatal("saved query lost type expansion")
	}
	aggregate := query
	aggregate.Select = nil
	aggregate.OrderBy = nil
	aggregate.Page = c.Page{Limit: 10}
	aggregate.Aggregate = &c.AggregateQuery{Measures: []c.AggregateMeasure{{ID: "mSum", Op: "sum", Field: amount}}}
	admin.request("POST", base+"/data/query", aggregate, nil, 200, &result)
	if len(result.AggregateRows) != 1 || string(result.AggregateRows[0].Values["mSum"]) != `"12.50"` {
		t.Fatalf("subtype aggregate lost precision or types: %+v", result.AggregateRows)
	}
	// Creating on a child writes inherited business fields normally.
	admin.request("PATCH", base+"/data/schemas/"+childA.Definition.ID+"/instances/"+a.ID, map[string]any{"values": map[string]json.RawMessage{amount: raw("11.25")}}, map[string]string{"If-Match": strconv.Quote(a.ETag)}, 200, &a)
	if string(a.Values[amount]) != `"11.25"` {
		t.Fatal("inherited field was mistaken for instance-readonly")
	}
	// Query rights are checked for each concrete class, never inherited from parent.
	var role c.Role
	admin.request("POST", meta+"/metadata/admin/roles", c.RoleInput{Name: "继承查询验收角色"}, nil, 201, &role)
	admin.request("POST", meta+"/metadata/admin/users", c.UserInput{Username: "inheritance-reader", DisplayName: "继承查询用户", Password: password, Enabled: true, RoleIDs: []string{role.ID}}, nil, 201, nil)
	var policy c.PolicyRecord
	admin.request("GET", meta+"/metadata/admin/policy", nil, nil, 200, &policy)
	for _, id := range []string{parent.Definition.ID, childA.Definition.ID} {
		policy.Current.Rules = append(policy.Current.Rules, c.PermissionRule{ID: c.NewID(), RoleID: role.ID, Effect: "allow", Operation: "instance.query", ResourceID: id, ReadFields: []string{"*"}})
	}
	savePolicy := func() {
		headers := admin.request("PUT", meta+"/metadata/admin/policy", policy.Current, map[string]string{"If-Match": strconv.Quote(policy.ETag)}, 200, nil)
		admin.request("POST", meta+"/metadata/admin/policy/publish", nil, map[string]string{"If-Match": headers.Get("ETag")}, 200, nil)
		admin.request("GET", meta+"/metadata/admin/policy", nil, nil, 200, &policy)
	}
	savePolicy()
	reader := login(tenant, "inheritance-reader")
	reader.t = t
	query.Page.Limit = 10
	reader.request("POST", base+"/data/query", query, nil, 200, &result)
	if len(result.Data) != 1 || result.Data[0].SchemaID != childA.Definition.ID {
		t.Fatal("parent grant broadened concrete child access")
	}
	policy.Current.Rules = slices.DeleteFunc(policy.Current.Rules, func(rule c.PermissionRule) bool {
		return rule.RoleID == role.ID && rule.ResourceID == childA.Definition.ID
	})
	savePolicy()
	revoked := login(tenant, "inheritance-reader")
	revoked.t = t
	revoked.request("POST", base+"/data/query", query, nil, 200, &result)
	if len(result.Data) != 0 {
		t.Fatal("revoked concrete type remained visible")
	}
	// A parent's changed structure must not leave published children using old fields.
	encoded, _ := json.Marshal(parent.Definition)
	var changed c.Definition
	_ = json.Unmarshal(encoded, &changed)
	changed.Schema.Properties = append(changed.Schema.Properties, c.Property{ID: c.NewID(), Name: "族迁移字段", DataType: "string", Nullable: true})
	parentURL := meta + "/metadata/definitions/" + parent.Definition.ID
	headers := admin.request("PUT", parentURL+"/draft", changed, map[string]string{"If-Match": strconv.Quote(parent.ETag)}, 200, nil)
	admin.request("POST", parentURL+"/preview", nil, nil, 422, nil)
	admin.request("POST", parentURL+"/publish", nil, map[string]string{"If-Match": headers.Get("ETag")}, 422, nil)
	var stillCurrent c.CurrentDefinition
	admin.request("GET", parentURL, nil, nil, 200, &stillCurrent)
	if stillCurrent.ETag != parent.ETag {
		t.Fatal("uncoordinated parent change was published")
	}
}

func findInheritedField(fields []c.Property, id string) (c.Property, bool) {
	for _, field := range fields {
		if field.ID == id {
			return field, true
		}
	}
	return c.Property{}, false
}
