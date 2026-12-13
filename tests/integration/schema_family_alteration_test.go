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

func verifySchemaFamilyAlteration(t *testing.T, ctx context.Context, db *sql.DB, faults *familyReceiptTransport, admin *publicSecurityHTTP, meta, base, tenant string, publish func(c.Definition) c.CurrentDefinition) {
	t.Helper()
	code, match, note, amount := c.NewID(), c.NewID(), c.NewID(), c.NewID()
	root := publish(c.Definition{Kind: c.KindSchema, Name: "族结构根", Schema: &c.Schema{Abstract: true, Mode: "schema_2_db", StorageLayout: "single", Properties: []c.Property{
		{ID: code, Name: "编号", DataType: "string", Required: true}, {ID: match, Name: "匹配码", DataType: "string", Nullable: true}, {ID: note, Name: "说明", DataType: "string", Nullable: true}, {ID: amount, Name: "金额", DataType: "decimal", Precision: 18, Scale: 3, Nullable: true},
	}, Indexes: []c.Index{{ID: c.NewID(), Name: "唯一业务键", FieldIDs: []string{code}, Unique: true}}}})
	child := publish(c.Definition{Kind: c.KindSchema, Name: "族结构子", Schema: &c.Schema{BaseSchemaRef: &c.SchemaReference{ID: root.Definition.ID}, Mode: "schema_2_db", StorageLayout: "single"}})
	grand := publish(c.Definition{Kind: c.KindSchema, Name: "族结构孙", Schema: &c.Schema{BaseSchemaRef: &c.SchemaReference{ID: child.Definition.ID}, Mode: "schema_2_db", StorageLayout: "single"}})
	rows := map[string][]c.Instance{}
	for _, model := range []c.CurrentDefinition{child, grand} {
		for i := range 2 {
			label := "标记" + strconv.Itoa(i)
			if model.Definition.ID == grand.Definition.ID {
				label = "冲突标记"
			}
			var row c.Instance
			admin.request("POST", base+"/data/schemas/"+model.Definition.ID+"/instances", c.WriteRequest{IdempotencyKey: c.NewID(), Values: map[string]json.RawMessage{code: raw("编号" + strconv.Itoa(i)), match: raw(label), note: raw("中文与🙂保持"), amount: raw("900719925474099.125")}}, nil, 201, &row)
			rows[model.Definition.ID] = append(rows[model.Definition.ID], row)
		}
	}
	path := meta + "/metadata/definitions/" + root.Definition.ID
	t.Log("alteration checking descendant-only unique conflict")
	rawDefinition, _ := json.Marshal(root.Definition)
	var target c.Definition
	_ = json.Unmarshal(rawDefinition, &target)
	target.Schema.Properties[2].DataType = "longtext"
	target.Schema.Properties[3].Precision = 24
	target.Schema.Indexes[0].FieldIDs = []string{match}
	headers := admin.request("PUT", path+"/draft", target, map[string]string{"If-Match": strconv.Quote(root.ETag)}, 200, nil)
	draftMatch := map[string]string{"If-Match": headers.Get("ETag")}
	// A conflict confined to the last descendant rejects the entire plan.
	admin.request("POST", path+"/family-preview", nil, draftMatch, 422, nil)
	for _, model := range []c.CurrentDefinition{root, child, grand} {
		var status string
		if err := db.QueryRowContext(ctx, "SELECT status FROM af_data_gates WHERE tenant_id=? AND definition_id=?", tenant, model.Definition.ID).Scan(&status); err != nil || status != "ready" {
			t.Fatal("preflight conflict partially closed the family")
		}
	}
	last := rows[grand.Definition.ID][1]
	admin.request("PATCH", base+"/data/schemas/"+grand.Definition.ID+"/instances/"+last.ID, c.WriteRequest{Values: map[string]json.RawMessage{match: raw("修复的唯一标记")}}, map[string]string{"If-Match": strconv.Quote(last.ETag)}, 200, &last)
	rows[grand.Definition.ID][1] = last
	// Saved templates bind the changed field independently of current visibility.
	var saved c.SavedQuery
	t.Log("alteration checking saved-query field dependency")
	admin.request("POST", base+"/data/saved-queries", c.SavedQueryInput{Name: "孙类扩型引用", Source: c.SavedQuerySource{Kind: "visual"}, Query: c.QuerySpec{From: c.Source{SchemaID: grand.Definition.ID}, Select: []string{amount}, Page: c.Page{Limit: 10}}}, nil, 201, &saved)
	admin.request("POST", path+"/family-preview", nil, draftMatch, 422, nil)
	admin.request("DELETE", base+"/data/saved-queries/"+saved.ID, nil, map[string]string{"If-Match": strconv.Quote(saved.ETag)}, 204, nil)
	var preview c.SchemaFamilyPreview
	t.Log("alteration obtaining the cleared family plan")
	admin.request("POST", path+"/family-preview", nil, draftMatch, 200, &preview)
	if preview.ChangeKind != c.SchemaFamilyAlterationV1 || len(preview.Members) != 3 {
		t.Fatal("alteration did not bind the complete subtree")
	}
	for _, member := range preview.Members {
		if len(member.Statements) == 0 {
			t.Fatal("alteration omitted its physical plan")
		}
	}
	var role c.Role
	admin.request("POST", meta+"/metadata/admin/roles", c.RoleInput{Name: "在途孙类字段策略角色"}, nil, 201, &role)
	var policy c.PolicyRecord
	admin.request("GET", meta+"/metadata/admin/policy", nil, nil, 200, &policy)
	faults.losePrepare.Store(true)
	t.Log("alteration preparing physical changes and losing the receipt")
	var interrupted struct {
		Publication c.SchemaFamilyPublication `json:"publication"`
	}
	admin.request("POST", path+"/family-publish", c.SchemaFamilyPublishRequest{PlanETag: preview.ETag}, draftMatch, 503, &interrupted)
	if interrupted.Publication.ID == "" {
		t.Fatal("alteration lost its recovery identity")
	}
	policy.Current.Rules = append(policy.Current.Rules, c.PermissionRule{ID: c.NewID(), RoleID: role.ID, Effect: "allow", Operation: "instance.read", ResourceID: grand.Definition.ID, ReadFields: []string{amount}})
	var denied c.Error
	t.Log("alteration checking new descendant policy admission")
	admin.request("PUT", meta+"/metadata/admin/policy", policy.Current, map[string]string{"If-Match": strconv.Quote(policy.ETag)}, 409, &denied)
	if denied.Code != "field_retirement_in_progress" {
		t.Fatal("new descendant field policy bypassed the in-progress family")
	}
	operationPath := meta + "/metadata/schema-family-publications/" + interrupted.Publication.ID + "/resume"
	resumeMatch := map[string]string{"If-Match": strconv.Quote(preview.ETag)}
	admin.request("POST", operationPath, nil, resumeMatch, 200, nil)
	t.Log("alteration checking widened values and receipt replay")
	newETags := map[string]string{}
	for schema, items := range rows {
		for _, before := range items {
			var after c.Instance
			admin.request("GET", base+"/data/schemas/"+schema+"/instances/"+before.ID, nil, nil, 200, &after)
			if after.ETag == before.ETag || string(after.Values[amount]) != `"900719925474099.125"` || string(after.Values[note]) != string(before.Values[note]) {
				t.Fatal("widening changed original values or failed to rotate the row ETag")
			}
			newETags[schema+":"+after.ID] = after.ETag
		}
	}
	admin.request("POST", operationPath, nil, resumeMatch, 200, nil)
	for schema, items := range rows {
		for _, before := range items {
			var after c.Instance
			admin.request("GET", base+"/data/schemas/"+schema+"/instances/"+before.ID, nil, nil, 200, &after)
			if after.ETag != newETags[schema+":"+after.ID] {
				t.Fatal("alteration replay refreshed row ETags twice")
			}
		}
	}
	// A subsequent index-only change does not write or rotate business rows.
	var current c.CurrentDefinition
	t.Log("alteration checking a subsequent index-only change")
	admin.request("GET", path, nil, nil, 200, &current)
	current.Definition.Schema.Indexes[0].FieldIDs = []string{code}
	headers = admin.request("PUT", path+"/draft", current.Definition, map[string]string{"If-Match": strconv.Quote(current.ETag)}, 200, nil)
	draftMatch = map[string]string{"If-Match": headers.Get("ETag")}
	admin.request("POST", path+"/family-preview", nil, draftMatch, 200, &preview)
	admin.request("POST", path+"/family-publish", c.SchemaFamilyPublishRequest{PlanETag: preview.ETag}, draftMatch, 200, nil)
	for schema, items := range rows {
		for _, before := range items {
			var after c.Instance
			admin.request("GET", base+"/data/schemas/"+schema+"/instances/"+before.ID, nil, nil, 200, &after)
			if after.ETag != newETags[schema+":"+after.ID] {
				t.Fatal("index rebinding rotated a business row ETag")
			}
		}
	}
	first := rows[child.Definition.ID][0]
	var updated c.Instance
	admin.request("PATCH", base+"/data/schemas/"+child.Definition.ID+"/instances/"+first.ID, c.WriteRequest{Values: map[string]json.RawMessage{note: raw(strings.Repeat("宽字段🙂", 100)), amount: raw("9007199254740993.125")}}, map[string]string{"If-Match": strconv.Quote(newETags[child.Definition.ID+":"+first.ID])}, 200, &updated)
	if string(updated.Values[amount]) != `"9007199254740993.125"` {
		t.Fatal("widened decimal did not accept the larger exact value")
	}
}
