package integration_test

import (
	"context"
	"database/sql"
	"encoding/json"
	"strconv"
	"testing"

	c "github.com/wuhy80/AgentForge-Ontology/contracts"
)

func verifySchemaFamilyMetadata(t *testing.T, ctx context.Context, db *sql.DB, admin *publicSecurityHTTP, meta, base, tenant, password string, login func(string, string) *publicSecurityHTTP, publish func(c.Definition) c.CurrentDefinition) {
	t.Helper()
	x, y, z, total := c.NewID(), c.NewID(), c.NewID(), c.NewID()
	root := publish(c.Definition{Kind: c.KindSchema, Name: "族元数据根", Schema: &c.Schema{Abstract: true, Mode: "schema_2_db", StorageLayout: "single", Properties: []c.Property{
		{ID: x, Name: "输入甲", DataType: "decimal", Precision: 10, Scale: 2, Nullable: true},
		{ID: y, Name: "输入乙", DataType: "decimal", Precision: 10, Scale: 2, Nullable: true},
		{ID: z, Name: "输入丙", DataType: "decimal", Precision: 10, Scale: 2, Nullable: true},
		{ID: total, Name: "虚拟合计", DataType: "decimal", Precision: 24, Scale: 2, Nullable: true, ReadOnly: true, Calculation: &c.Calculation{Strategy: "virtual", Expression: c.CalculationExpression{Op: "add", Args: []c.CalculationField{{FieldID: x}, {FieldID: y}}}}},
	}, Indexes: []c.Index{{ID: c.NewID(), Name: "输入甲索引", FieldIDs: []string{x}}}}})
	child := publish(c.Definition{Kind: c.KindSchema, Name: "族元数据子", Schema: &c.Schema{BaseSchemaRef: &c.SchemaReference{ID: root.Definition.ID}, Mode: "schema_2_db", StorageLayout: "single"}})
	grand := publish(c.Definition{Kind: c.KindSchema, Name: "族元数据孙", Schema: &c.Schema{BaseSchemaRef: &c.SchemaReference{ID: child.Definition.ID}, Mode: "schema_2_db", StorageLayout: "single"}})
	var first c.Instance
	for _, model := range []c.CurrentDefinition{child, grand} {
		var row c.Instance
		admin.request("POST", base+"/data/schemas/"+model.Definition.ID+"/instances", c.WriteRequest{IdempotencyKey: c.NewID(), Values: map[string]json.RawMessage{x: raw("1.25"), y: raw("2.50"), z: raw("4.00")}}, nil, 201, &row)
		if model.Definition.ID == child.Definition.ID {
			first = row
		}
	}
	query := c.QuerySpec{From: c.Source{SchemaID: root.Definition.ID}, IncludeSubtypes: true, Select: []string{total}, Page: c.Page{Limit: 1}}
	var result c.QueryResult
	admin.request("POST", base+"/data/query", query, nil, 200, &result)
	if len(result.Data) != 1 || string(result.Data[0].Values[total]) != `"3.75"` || !result.HasMore {
		t.Fatal("old inherited virtual computation is incorrect")
	}
	oldCursor := result.NextCursor
	var binding c.QueryBinding
	admin.request("POST", base+"/data/query/bind", query, nil, 200, &binding)
	var saved c.SavedQuery
	admin.request("POST", base+"/data/saved-queries", c.SavedQueryInput{Name: "族元数据稳定绑定", Source: c.SavedQuerySource{Kind: "visual"}, Query: binding.Query}, nil, 201, &saved)
	var role c.Role
	admin.request("POST", meta+"/metadata/admin/roles", c.RoleInput{Name: "族公式旧操作数角色"}, nil, 201, &role)
	admin.request("POST", meta+"/metadata/admin/users", c.UserInput{Username: "family-formula-reader", DisplayName: "族公式读者", Password: password, Enabled: true, RoleIDs: []string{role.ID}}, nil, 201, nil)
	var policy c.PolicyRecord
	admin.request("GET", meta+"/metadata/admin/policy", nil, nil, 200, &policy)
	policy.Current.Rules = append(policy.Current.Rules, c.PermissionRule{ID: c.NewID(), RoleID: role.ID, Effect: "allow", Operation: "instance.query", ResourceID: root.Definition.ID, ReadFields: []string{"*"}})
	for _, operation := range []string{"instance.query", "instance.read"} {
		policy.Current.Rules = append(policy.Current.Rules, c.PermissionRule{ID: c.NewID(), RoleID: role.ID, Effect: "allow", Operation: operation, ResourceID: child.Definition.ID, ReadFields: []string{x, y, total}})
	}
	savePolicy := func() {
		headers := admin.request("PUT", meta+"/metadata/admin/policy", policy.Current, map[string]string{"If-Match": strconv.Quote(policy.ETag)}, 200, nil)
		admin.request("POST", meta+"/metadata/admin/policy/publish", nil, map[string]string{"If-Match": headers.Get("ETag")}, 200, nil)
		admin.request("GET", meta+"/metadata/admin/policy", nil, nil, 200, &policy)
	}
	savePolicy()
	reader := login(tenant, "family-formula-reader")
	reader.t = t
	reader.request("POST", base+"/data/query", query, nil, 200, &result)
	if len(result.Data) != 1 || result.Data[0].SchemaID != child.Definition.ID || string(result.Data[0].Values[total]) != `"3.75"` {
		t.Fatal("old operand grant did not authorize the inherited calculation")
	}
	path := meta + "/metadata/definitions/" + root.Definition.ID
	encoded, _ := json.Marshal(root.Definition)
	var target c.Definition
	_ = json.Unmarshal(encoded, &target)
	target.Schema.Properties[0].Name = "统一输入甲"
	target.Schema.Properties[3].Calculation.Expression.Args[1].FieldID = z
	target.Schema.Indexes[0].Name = "统一输入甲索引"
	headers := admin.request("PUT", path+"/draft", target, map[string]string{"If-Match": strconv.Quote(root.ETag)}, 200, nil)
	var preview c.SchemaFamilyPreview
	admin.request("POST", path+"/family-preview", nil, map[string]string{"If-Match": headers.Get("ETag")}, 200, &preview)
	if preview.ChangeKind != c.SchemaFamilyMetadataV1 || len(preview.Members) != 3 {
		t.Fatal("metadata preview did not identify the complete operation kind")
	}
	for _, member := range preview.Members {
		if len(member.Statements) != 0 {
			t.Fatal("metadata-only family operation planned physical statements")
		}
	}
	var completed c.SchemaFamilyPublication
	admin.request("POST", path+"/family-publish", c.SchemaFamilyPublishRequest{PlanETag: preview.ETag}, map[string]string{"If-Match": headers.Get("ETag")}, 200, &completed)
	if completed.Status != "succeeded" || completed.ChangeKind != c.SchemaFamilyMetadataV1 {
		t.Fatal("metadata family publication did not complete")
	}
	for _, previous := range []c.CurrentDefinition{root, child, grand} {
		var current c.CurrentDefinition
		admin.request("GET", meta+"/metadata/definitions/"+previous.Definition.ID, nil, nil, 200, &current)
		if current.Definition.Schema.Properties[0].Name != "统一输入甲" || current.Definition.Schema.Indexes[0].Name != "统一输入甲索引" || current.Definition.Schema.Properties[3].Calculation.Expression.Args[1].FieldID != z {
			t.Fatal("display or virtual operands did not propagate atomically")
		}
	}
	var after c.Instance
	admin.request("GET", base+"/data/schemas/"+child.Definition.ID+"/instances/"+first.ID, nil, nil, 200, &after)
	if after.ID != first.ID || after.ETag != first.ETag || string(after.Values[total]) != `"5.25"` {
		t.Fatal("metadata update changed row identity/ETag or failed to use the new formula")
	}
	var count int
	if err := db.QueryRowContext(ctx, "SELECT COUNT(*) FROM af_data_record_history WHERE tenant_id=? AND schema_id=? AND entity_id=?", tenant, child.Definition.ID, first.ID).Scan(&count); err != nil || count != 1 {
		t.Fatal("metadata publication wrote business history")
	}
	query.Page.Cursor = oldCursor
	admin.request("POST", base+"/data/query", query, nil, 422, nil)
	query.Page.Cursor = ""
	reader.request("POST", base+"/data/query", query, nil, 403, nil)
	admin.request("POST", base+"/data/saved-queries/"+saved.ID+"/execute", c.SavedQueryExecuteRequest{}, nil, 200, &result)
	if len(result.Data) != 1 || string(result.Data[0].Values[total]) != `"5.25"` {
		t.Fatal("stable saved binding did not use the current formula")
	}
	for i := range policy.Current.Rules {
		if rule := &policy.Current.Rules[i]; rule.RoleID == role.ID && rule.ResourceID == child.Definition.ID {
			rule.ReadFields = append(rule.ReadFields, z)
		}
	}
	savePolicy()
	reader = login(tenant, "family-formula-reader")
	reader.t = t
	reader.request("POST", base+"/data/query", query, nil, 200, &result)
	if len(result.Data) != 1 || string(result.Data[0].Values[total]) != `"5.25"` {
		t.Fatal("new operand grant did not restore the current inherited calculation")
	}
}
