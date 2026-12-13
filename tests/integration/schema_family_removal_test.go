package integration_test

import (
	"context"
	"database/sql"
	"encoding/json"
	"slices"
	"strconv"
	"testing"

	c "github.com/wuhy80/AgentForge-Ontology/contracts"
)

func verifySchemaFamilyRemoval(t *testing.T, ctx context.Context, db *sql.DB, faults *familyReceiptTransport, admin *publicSecurityHTTP, meta, base, tenant, password string, login func(string, string) *publicSecurityHTTP, publish func(c.Definition) c.CurrentDefinition) {
	t.Helper()
	keep, gone := c.NewID(), c.NewID()
	root := publish(c.Definition{Kind: c.KindSchema, Name: "族移除根", Schema: &c.Schema{Mode: "schema_2_db", StorageLayout: "single", Abstract: true, Properties: []c.Property{{ID: keep, Name: "保留内容", DataType: "string", Nullable: true}, {ID: gone, Name: "旧内容", DataType: "string", Nullable: true}}}})
	child := publish(c.Definition{Kind: c.KindSchema, Name: "族移除子", Schema: &c.Schema{Mode: "schema_2_db", StorageLayout: "single", BaseSchemaRef: &c.SchemaReference{ID: root.Definition.ID}}})
	grand := publish(c.Definition{Kind: c.KindSchema, Name: "族移除孙", Schema: &c.Schema{Mode: "schema_2_db", StorageLayout: "single", BaseSchemaRef: &c.SchemaReference{ID: child.Definition.ID}}})
	models := []c.CurrentDefinition{root, child, grand}
	rows := map[string]c.Instance{}
	revisions := map[string]string{}
	for _, model := range models[1:] {
		var row c.Instance
		admin.request("POST", base+"/data/schemas/"+model.Definition.ID+"/instances", c.WriteRequest{IdempotencyKey: c.NewID(), Values: map[string]json.RawMessage{keep: raw("保留原值🙂"), gone: raw("历史旧值")}}, nil, 201, &row)
		rows[model.Definition.ID] = row
		var history c.RecordHistoryPage
		admin.request("GET", base+"/data/schemas/"+model.Definition.ID+"/instances/"+row.ID+"/history", nil, nil, 200, &history)
		if len(history.Data) != 1 {
			t.Fatal("missing creation history")
		}
		revisions[model.Definition.ID] = history.Data[0].ID
	}
	clone := func(d c.Definition) c.Definition {
		raw, _ := json.Marshal(d)
		var out c.Definition
		_ = json.Unmarshal(raw, &out)
		return out
	}
	rootPath := meta + "/metadata/definitions/" + root.Definition.ID
	retiring := clone(root.Definition)
	retiring.Schema.Properties[1].Deprecated = true
	headers := admin.request("PUT", rootPath+"/draft", retiring, map[string]string{"If-Match": strconv.Quote(root.ETag)}, 200, nil)
	match := map[string]string{"If-Match": headers.Get("ETag")}
	// A saved binding on the last descendant must block the entire retirement.
	var saved c.SavedQuery
	admin.request("POST", base+"/data/saved-queries", c.SavedQueryInput{Name: "孙类退役引用", Source: c.SavedQuerySource{Kind: "visual"}, Query: c.QuerySpec{From: c.Source{SchemaID: grand.Definition.ID}, Select: []string{gone}, Page: c.Page{Limit: 10}}}, nil, 201, &saved)
	admin.request("POST", rootPath+"/family-preview", nil, match, 422, nil)
	admin.request("DELETE", base+"/data/saved-queries/"+saved.ID, nil, map[string]string{"If-Match": strconv.Quote(saved.ETag)}, 204, nil)
	var preview c.SchemaFamilyPreview
	admin.request("POST", rootPath+"/family-preview", nil, match, 200, &preview)
	if preview.ChangeKind != c.SchemaFamilyRetirementV1 || len(preview.Members) != 3 {
		t.Fatal("retirement plan missed the complete subtree")
	}
	for _, m := range preview.Members {
		if len(m.Statements) != 0 {
			t.Fatal("retirement planned DDL")
		}
	}
	admin.request("POST", rootPath+"/family-publish", c.SchemaFamilyPublishRequest{PlanETag: preview.ETag}, match, 200, nil)
	for _, model := range models[1:] {
		before := rows[model.Definition.ID]
		var row c.Instance
		admin.request("GET", base+"/data/schemas/"+model.Definition.ID+"/instances/"+before.ID, nil, nil, 200, &row)
		if row.ETag != before.ETag || string(row.Values[gone]) != string(before.Values[gone]) {
			t.Fatal("retirement changed a business row or its existing readable value")
		}
	}
	var current c.CurrentDefinition
	admin.request("GET", rootPath, nil, nil, 200, &current)
	removal := clone(current.Definition)
	removal.Schema.Properties = removal.Schema.Properties[:1]
	removal.Schema.DroppedFieldIDs = append(removal.Schema.DroppedFieldIDs, gone)
	headers = admin.request("PUT", rootPath+"/draft", removal, map[string]string{"If-Match": strconv.Quote(current.ETag)}, 200, nil)
	match = map[string]string{"If-Match": headers.Get("ETag")}
	// Definitions can be managed by this user, but the final concrete member
	// lacks full-record field patch permission. The abstract root grant is not enough.
	var role c.Role
	admin.request("POST", meta+"/metadata/admin/roles", c.RoleInput{Name: "族移除缺孙类修改权"}, nil, 201, &role)
	admin.request("POST", meta+"/metadata/admin/users", c.UserInput{Username: "family-removal-limited", DisplayName: "族移除管理员", Password: password, Enabled: true, RoleIDs: []string{role.ID}}, nil, 201, nil)
	var policy c.PolicyRecord
	admin.request("GET", meta+"/metadata/admin/policy", nil, nil, 200, &policy)
	for _, model := range models {
		for _, op := range []string{"definition.read", "definition.edit", "definition.publish"} {
			policy.Current.Rules = append(policy.Current.Rules, c.PermissionRule{ID: c.NewID(), RoleID: role.ID, Effect: "allow", Operation: op, ResourceID: model.Definition.ID})
		}
		if model.Definition.ID != grand.Definition.ID {
			policy.Current.Rules = append(policy.Current.Rules, c.PermissionRule{ID: c.NewID(), RoleID: role.ID, Effect: "allow", Operation: "instance.patch", ResourceID: model.Definition.ID, ReadFields: []string{"*"}, WriteFields: []string{"*"}})
		}
	}
	policyHeaders := admin.request("PUT", meta+"/metadata/admin/policy", policy.Current, map[string]string{"If-Match": strconv.Quote(policy.ETag)}, 200, nil)
	admin.request("POST", meta+"/metadata/admin/policy/publish", nil, map[string]string{"If-Match": policyHeaders.Get("ETag")}, 200, nil)
	limited := login(tenant, "family-removal-limited")
	limited.t = t
	limited.request("POST", rootPath+"/family-preview", nil, match, 403, nil)
	admin.request("POST", rootPath+"/family-preview", nil, match, 200, &preview)
	if preview.ChangeKind != c.SchemaFamilyRemovalV1 {
		t.Fatal("removal did not use its separate operation kind")
	}
	faults.losePrepare.Store(true)
	var interrupted struct {
		Publication c.SchemaFamilyPublication `json:"publication"`
	}
	admin.request("POST", rootPath+"/family-publish", c.SchemaFamilyPublishRequest{PlanETag: preview.ETag}, match, 503, &interrupted)
	if interrupted.Publication.ID == "" {
		t.Fatal("physical removal lost its recovery identity")
	}
	admin.request("GET", rootPath, nil, nil, 200, &current)
	if !slices.ContainsFunc(current.Definition.Schema.Properties, func(p c.Property) bool { return p.ID == gone && p.Deprecated }) {
		t.Fatal("uncommitted removal switched the root before the entire family")
	}
	op := meta + "/metadata/schema-family-publications/" + interrupted.Publication.ID + "/resume"
	opMatch := map[string]string{"If-Match": strconv.Quote(preview.ETag)}
	admin.request("POST", op, nil, opMatch, 200, nil)
	for _, model := range models {
		var after c.CurrentDefinition
		admin.request("GET", meta+"/metadata/definitions/"+model.Definition.ID, nil, nil, 200, &after)
		if slices.ContainsFunc(after.Definition.Schema.Properties, func(p c.Property) bool { return p.ID == gone }) {
			t.Fatal("removed inherited property remained live")
		}
		if model.Definition.ID != root.Definition.ID && !slices.ContainsFunc(after.Definition.Schema.InheritedDroppedFields, func(item c.InheritedDroppedField) bool {
			return item.FieldID == gone && item.InheritedFrom == root.Definition.ID
		}) {
			t.Fatal("descendant lost original tombstone provenance")
		}
	}
	for schema, before := range rows {
		instancePath := base + "/data/schemas/" + schema + "/instances/" + before.ID
		var after c.Instance
		admin.request("GET", instancePath, nil, nil, 200, &after)
		if after.ETag == before.ETag || string(after.Values[keep]) != string(before.Values[keep]) || after.Values[gone] != nil {
			t.Fatal("removal corrupted remaining values or did not rotate ETag")
		}
		rows[schema] = after
		var detail c.RecordHistoryDetail
		admin.request("GET", instancePath+"/history/"+revisions[schema], nil, nil, 200, &detail)
		if slices.ContainsFunc(detail.Fields, func(p c.Property) bool { return p.ID == gone }) || slices.ContainsFunc(detail.Changes, func(v c.RecordHistoryFieldChange) bool { return v.FieldID == gone }) {
			t.Fatal("removed value leaked through history")
		}
		admin.request("POST", instancePath+"/history/"+revisions[schema]+"/restore", c.RecordHistoryRestoreRequest{FieldIDs: []string{gone}, IdempotencyKey: c.NewID()}, map[string]string{"If-Match": strconv.Quote(after.ETag)}, 422, nil)
	}
	admin.request("POST", op, nil, opMatch, 200, nil)
	for schema, before := range rows {
		var after c.Instance
		admin.request("GET", base+"/data/schemas/"+schema+"/instances/"+before.ID, nil, nil, 200, &after)
		if after.ETag != before.ETag {
			t.Fatal("removal replay rotated ETag twice")
		}
	}
	// A fresh subtype inherits the permanent reservation without performing a
	// local deletion. Reusing the old ID cannot resurrect the dropped property.
	newChild := publish(c.Definition{Kind: c.KindSchema, Name: "移除后新子类", Schema: &c.Schema{Mode: "schema_2_db", StorageLayout: "single", BaseSchemaRef: &c.SchemaReference{ID: root.Definition.ID}}})
	if !slices.ContainsFunc(newChild.Definition.Schema.InheritedDroppedFields, func(item c.InheritedDroppedField) bool {
		return item.FieldID == gone && item.InheritedFrom == root.Definition.ID
	}) {
		t.Fatal("new subtype omitted the inherited tombstone")
	}
	bad := clone(newChild.Definition)
	bad.Schema.Properties = append(bad.Schema.Properties, c.Property{ID: gone, Name: "试图复用旧标识", DataType: "string", Nullable: true})
	admin.request("PUT", meta+"/metadata/definitions/"+newChild.Definition.ID+"/draft", bad, map[string]string{"If-Match": strconv.Quote(newChild.ETag)}, 422, nil)
	// Deletion/recreation history can restore only remaining current fields.
	schema := child.Definition.ID
	row := rows[schema]
	instancePath := base + "/data/schemas/" + schema + "/instances/" + row.ID
	admin.request("DELETE", instancePath, nil, map[string]string{"If-Match": strconv.Quote(row.ETag)}, 204, nil)
	admin.request("POST", instancePath+"/history/"+revisions[schema]+"/restore", c.RecordHistoryRestoreRequest{FieldIDs: []string{gone}, IdempotencyKey: c.NewID()}, map[string]string{"If-None-Match": "*"}, 422, nil)
	var restored c.RecordHistoryRestoreResult
	admin.request("POST", instancePath+"/history/"+revisions[schema]+"/restore", c.RecordHistoryRestoreRequest{FieldIDs: []string{keep}, IdempotencyKey: c.NewID()}, map[string]string{"If-None-Match": "*"}, 200, &restored)
	if !restored.Recreated || restored.Instance.Values[gone] != nil || string(restored.Instance.Values[keep]) != `"保留原值🙂"` {
		t.Fatal("history recreation revived the removed field")
	}
	var histories int
	if err := db.QueryRowContext(ctx, "SELECT COUNT(*) FROM af_data_record_history WHERE tenant_id=? AND schema_id=? AND entity_id=?", tenant, schema, row.ID).Scan(&histories); err != nil || histories < 3 {
		t.Fatal("physical drop erased independent history evidence")
	}
}
