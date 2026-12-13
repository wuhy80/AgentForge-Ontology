package integration_test

import (
	"encoding/json"
	"slices"
	"strconv"
	"testing"

	c "github.com/wuhy80/AgentForge-Ontology/contracts"
)

func verifySchemaFamilyCopy(t *testing.T, faults *familyReceiptTransport, admin *publicSecurityHTTP, meta, base, tenant, password string, login func(string, string) *publicSecurityHTTP, publish func(c.Definition) c.CurrentDefinition) {
	t.Helper()
	text, amount, copiedText, copiedAmount := c.NewID(), c.NewID(), c.NewID(), c.NewID()
	root := publish(c.Definition{Kind: c.KindSchema, Name: "族复制根", Schema: &c.Schema{Abstract: true, Mode: "schema_2_db", StorageLayout: "single", Properties: []c.Property{{ID: text, Name: "原说明", DataType: "string", Nullable: true}, {ID: amount, Name: "原金额", DataType: "decimal", Precision: 30, Scale: 3, Nullable: true}}}})
	child := publish(c.Definition{Kind: c.KindSchema, Name: "族复制子", Schema: &c.Schema{Mode: "schema_2_db", StorageLayout: "single", BaseSchemaRef: &c.SchemaReference{ID: root.Definition.ID}}})
	grand := publish(c.Definition{Kind: c.KindSchema, Name: "族复制孙", Schema: &c.Schema{Mode: "schema_2_db", StorageLayout: "single", BaseSchemaRef: &c.SchemaReference{ID: child.Definition.ID}}})
	models := []c.CurrentDefinition{root, child, grand}
	rows := map[string]c.Instance{}
	for i, model := range models[1:] {
		var row c.Instance
		values := map[string]json.RawMessage{text: raw("本表中文🙂" + strconv.Itoa(i)), amount: raw("9007199254740993.001")}
		if i == 1 {
			values[amount] = json.RawMessage("null")
		}
		admin.request("POST", base+"/data/schemas/"+model.Definition.ID+"/instances", c.WriteRequest{IdempotencyKey: c.NewID(), Values: values}, nil, 201, &row)
		rows[model.Definition.ID] = row
	}
	query := c.QuerySpec{From: c.Source{SchemaID: root.Definition.ID}, IncludeSubtypes: true, Select: []string{text}, Page: c.Page{Limit: 1}}
	var oldPage c.QueryResult
	admin.request("POST", base+"/data/query", query, nil, 200, &oldPage)
	if !oldPage.HasMore {
		t.Fatal("copy fixture needs an old continuation")
	}
	var role c.Role
	admin.request("POST", meta+"/metadata/admin/roles", c.RoleInput{Name: "族复制缺来源读权"}, nil, 201, &role)
	admin.request("POST", meta+"/metadata/admin/users", c.UserInput{Username: "family-copy-limited", DisplayName: "族复制管理员", Password: password, Enabled: true, RoleIDs: []string{role.ID}}, nil, 201, nil)
	var policy c.PolicyRecord
	admin.request("GET", meta+"/metadata/admin/policy", nil, nil, 200, &policy)
	for _, model := range models {
		for _, operation := range []string{"definition.read", "definition.edit", "definition.publish"} {
			policy.Current.Rules = append(policy.Current.Rules, c.PermissionRule{ID: c.NewID(), RoleID: role.ID, Effect: "allow", Operation: operation, ResourceID: model.Definition.ID})
		}
		read := []string{text, amount}
		if model.Definition.ID == grand.Definition.ID {
			read = []string{text}
		}
		policy.Current.Rules = append(policy.Current.Rules, c.PermissionRule{ID: c.NewID(), RoleID: role.ID, Effect: "allow", Operation: "instance.read", ResourceID: model.Definition.ID, ReadFields: read})
	}
	policyHeaders := admin.request("PUT", meta+"/metadata/admin/policy", policy.Current, map[string]string{"If-Match": strconv.Quote(policy.ETag)}, 200, nil)
	admin.request("POST", meta+"/metadata/admin/policy/publish", nil, map[string]string{"If-Match": policyHeaders.Get("ETag")}, 200, nil)
	limited := login(tenant, "family-copy-limited")
	limited.t = t
	path := meta + "/metadata/definitions/" + root.Definition.ID
	candidate := root.Definition
	candidate.Schema = &c.Schema{Abstract: true, Mode: "schema_2_db", StorageLayout: "single", Properties: append([]c.Property(nil), root.Definition.Schema.Properties...)}
	candidate.Schema.Properties = append(candidate.Schema.Properties, c.Property{ID: copiedText, Name: "复制说明", DataType: "string", Nullable: true, BackfillFromFieldID: text}, c.Property{ID: copiedAmount, Name: "复制金额", DataType: "decimal", Precision: 30, Scale: 3, Nullable: true, BackfillFromFieldID: amount})
	headers := admin.request("PUT", path+"/draft", candidate, map[string]string{"If-Match": strconv.Quote(root.ETag)}, 200, nil)
	match := map[string]string{"If-Match": headers.Get("ETag")}
	limited.request("POST", path+"/family-preview", nil, match, 403, nil)
	var preview c.SchemaFamilyPreview
	admin.request("POST", path+"/family-preview", nil, match, 200, &preview)
	if preview.ChangeKind != c.SchemaFamilyCopyV1 || len(preview.Members) != 3 {
		t.Fatal("copy did not bind all concrete members and abstract root")
	}
	for _, member := range preview.Members {
		if len(member.Statements) != 3 {
			t.Fatal("copy preview omitted columns or data copy")
		}
	}
	faults.losePrepare.Store(true)
	var interrupted struct {
		Publication c.SchemaFamilyPublication `json:"publication"`
	}
	admin.request("POST", path+"/family-publish", c.SchemaFamilyPublishRequest{PlanETag: preview.ETag}, match, 503, &interrupted)
	if interrupted.Publication.ID == "" {
		t.Fatal("committed copy lost original recovery identity")
	}
	var unchanged c.CurrentDefinition
	admin.request("GET", path, nil, nil, 200, &unchanged)
	if unchanged.ETag != root.ETag {
		t.Fatal("root current changed before prepared acknowledgement")
	}
	op := meta + "/metadata/schema-family-publications/" + interrupted.Publication.ID + "/resume"
	opMatch := map[string]string{"If-Match": strconv.Quote(preview.ETag)}
	admin.request("POST", op, nil, opMatch, 200, nil)
	for _, model := range models {
		var current c.CurrentDefinition
		admin.request("GET", meta+"/metadata/definitions/"+model.Definition.ID, nil, nil, 200, &current)
		if model.Definition.ID != root.Definition.ID && slices.ContainsFunc(current.Definition.Schema.Properties, func(p c.Property) bool { return p.BackfillFromFieldID != "" }) {
			t.Fatal("copy instructions became persistent inherited rules")
		}
		if model.Definition.ID == root.Definition.ID {
			root = current
			continue
		}
		before := rows[model.Definition.ID]
		var after c.Instance
		admin.request("GET", base+"/data/schemas/"+model.Definition.ID+"/instances/"+before.ID, nil, nil, 200, &after)
		if after.ETag == before.ETag || string(after.Values[copiedText]) != string(before.Values[text]) || string(after.Values[copiedAmount]) != string(before.Values[amount]) {
			t.Fatal("copy corrupted source identity, NULL, exact value or ETag")
		}
		rows[model.Definition.ID] = after
	}
	admin.request("POST", op, nil, opMatch, 200, nil)
	for schema, before := range rows {
		var after c.Instance
		admin.request("GET", base+"/data/schemas/"+schema+"/instances/"+before.ID, nil, nil, 200, &after)
		if after.ETag != before.ETag || string(after.Values[copiedText]) != string(before.Values[copiedText]) || string(after.Values[copiedAmount]) != string(before.Values[copiedAmount]) {
			t.Fatal("copy replay changed an already completed record")
		}
	}
	query.Page.Cursor = oldPage.NextCursor
	admin.request("POST", base+"/data/query", query, nil, 422, nil)
	newChild := publish(c.Definition{Kind: c.KindSchema, Name: "族复制后新类型", Schema: &c.Schema{Mode: "schema_2_db", StorageLayout: "single", BaseSchemaRef: &c.SchemaReference{ID: root.Definition.ID}}})
	var fresh c.Instance
	admin.request("POST", base+"/data/schemas/"+newChild.Definition.ID+"/instances", c.WriteRequest{IdempotencyKey: c.NewID(), Values: map[string]json.RawMessage{text: raw("后来创建"), amount: raw("3.003")}}, nil, 201, &fresh)
	if string(fresh.Values[copiedText]) != "null" || string(fresh.Values[copiedAmount]) != "null" {
		t.Fatal("a new record unexpectedly reran old family copy commands")
	}
}
