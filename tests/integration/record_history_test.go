package integration_test

import (
	"encoding/json"
	"net/url"
	"slices"
	"testing"

	c "github.com/wuhy80/AgentForge-Ontology/contracts"
)

func verifyRecordHistory(t *testing.T, admin, foreign *publicSecurityHTTP, meta, base, tenant, password string,
	login func(string, string) *publicSecurityHTTP, publish func(c.Definition) c.CurrentDefinition) {
	title, amount, visibility, secret := c.NewID(), c.NewID(), c.NewID(), c.NewID()
	model := publish(c.Definition{Kind: c.KindSchema, Name: "变更历史对象", Schema: &c.Schema{Mode: "schema_2_db", StorageLayout: "single", Properties: []c.Property{
		{ID: title, Name: "标题", DataType: "string", Required: true},
		{ID: amount, Name: "金额", DataType: "decimal", Precision: 24, Scale: 3, Nullable: true},
		{ID: visibility, Name: "可见范围", DataType: "string", Required: true},
		{ID: secret, Name: "受限备注", DataType: "string", Nullable: true},
	}}})
	schema := model.Definition.ID
	instances := base + "/data/schemas/" + schema + "/instances"
	var initial c.Instance
	admin.request("POST", instances, c.WriteRequest{IdempotencyKey: c.NewID(), Values: map[string]json.RawMessage{
		title: raw("初始标题"), amount: raw("9007199254740993.001"), visibility: raw("public"), secret: raw("只能管理者读取"),
	}}, nil, 201, &initial)
	instancePath := instances + "/" + initial.ID
	historyPath := instancePath + "/history"
	match := func(etag string) map[string]string { return map[string]string{"If-Match": `"` + etag + `"`} }
	var created c.RecordHistoryPage
	admin.request("GET", historyPath, nil, nil, 200, &created)
	if len(created.Data) != 1 || created.Data[0].Operation != c.RecordHistoryCreate || created.Data[0].ActorID == "" {
		t.Fatal("instance creation did not produce one attributable history entry")
	}
	creationID := created.Data[0].ID
	var changed c.Instance
	admin.request("PATCH", instancePath, c.WriteRequest{Values: map[string]json.RawMessage{
		title: raw("修改标题"), amount: raw("0.002"), secret: raw("变更后的受限备注"),
	}}, match(initial.ETag), 200, &changed)
	var unrestricted c.RecordHistoryPage
	admin.request("GET", historyPath, nil, nil, 200, &unrestricted)
	if len(unrestricted.Data) != 2 || unrestricted.Data[0].Operation != c.RecordHistoryUpdate {
		t.Fatal("updated instance did not create a second history entry")
	}
	updateID := unrestricted.Data[0].ID
	foreign.request("GET", historyPath, nil, nil, 404, nil)
	foreign.request("GET", historyPath+"/"+creationID, nil, nil, 404, nil)

	var role c.Role
	admin.request("POST", meta+"/metadata/admin/roles", c.RoleInput{Name: "历史恢复角色"}, nil, 201, &role)
	var readerUser c.User
	admin.request("POST", meta+"/metadata/admin/users", c.UserInput{Username: "history-reader", DisplayName: "历史读者", Password: password, Enabled: true, RoleIDs: []string{role.ID}}, nil, 201, &readerUser)
	visible := &c.Expression{Op: "eq", Field: visibility, Value: raw("public")}
	readFields := []string{title, amount, visibility}
	rule := func(operation string) c.PermissionRule {
		return c.PermissionRule{ID: c.NewID(), RoleID: role.ID, Effect: "allow", Operation: operation, ResourceID: schema,
			ReadFields: slices.Clone(readFields), WriteFields: slices.Clone(readFields)}
	}
	read, patch, create := rule("instance.read"), rule("instance.patch"), rule("instance.create")
	read.RowFilter = visible
	patch.RowFilter, patch.NewRowFilter = visible, visible
	create.NewRowFilter = visible
	var policy c.PolicyRecord
	admin.request("GET", meta+"/metadata/admin/policy", nil, nil, 200, &policy)
	policy.Current.Rules = append(policy.Current.Rules, read, patch, create)
	savePolicy := func() {
		headers := admin.request("PUT", meta+"/metadata/admin/policy", policy.Current, match(policy.ETag), 200, nil)
		admin.request("POST", meta+"/metadata/admin/policy/publish", nil, map[string]string{"If-Match": headers.Get("ETag")}, 200, nil)
		admin.request("GET", meta+"/metadata/admin/policy", nil, nil, 200, &policy)
	}
	savePolicy()
	reader := login(tenant, "history-reader")
	var page c.RecordHistoryPage
	reader.request("GET", historyPath+"?limit=1", nil, nil, 200, &page)
	if len(page.Data) != 1 || !page.HasMore || page.NextCursor == "" || slices.Contains(page.Data[0].ChangedFieldIDs, secret) {
		t.Fatal("history pagination or field projection is incorrect")
	}
	oldCursor := page.NextCursor
	var secondPage c.RecordHistoryPage
	reader.request("GET", historyPath+"?limit=1&cursor="+url.QueryEscape(oldCursor), nil, nil, 200, &secondPage)
	if len(secondPage.Data) != 1 || secondPage.Data[0].ID == page.Data[0].ID || secondPage.HasMore {
		t.Fatal("history continuation repeated or lost revisions")
	}
	var detail c.RecordHistoryDetail
	reader.request("GET", historyPath+"/"+updateID, nil, nil, 200, &detail)
	var priceChange *c.RecordHistoryFieldChange
	for i := range detail.Changes {
		if detail.Changes[i].FieldID == secret {
			t.Fatal("restricted field leaked in history diff")
		}
		if detail.Changes[i].FieldID == amount {
			priceChange = &detail.Changes[i]
		}
	}
	if priceChange == nil || string(priceChange.Before) != `"9007199254740993.001"` || string(priceChange.After) != `"0.002"` ||
		slices.ContainsFunc(detail.Fields, func(field c.Property) bool { return field.ID == secret }) {
		t.Fatal("history failed to retain exact values or project its field catalog")
	}
	reader.request("GET", historyPath+"/"+creationID, nil, nil, 200, &detail)
	if detail.Deleted || detail.CurrentETag != changed.ETag || !slices.ContainsFunc(detail.RestoreChanges, func(change c.RecordHistoryFieldChange) bool {
		return change.FieldID == amount && change.Restorable && string(change.After) == `"9007199254740993.001"`
	}) {
		t.Fatal("history restore preview does not describe the current record")
	}
	intent := c.RecordHistoryRestoreRequest{FieldIDs: []string{amount}, IdempotencyKey: c.NewID()}
	var restored c.RecordHistoryRestoreResult
	reader.request("POST", historyPath+"/"+creationID+"/restore", intent, match(detail.CurrentETag), 200, &restored)
	if restored.Replayed || restored.Recreated || restored.Instance.ID != initial.ID || string(restored.Instance.Values[amount]) != `"9007199254740993.001"` || string(restored.Instance.Values[title]) != `"修改标题"` || restored.RestoredRevisionID != creationID {
		t.Fatal("selected history field was not restored")
	}
	var replay c.RecordHistoryRestoreResult
	reader.request("POST", historyPath+"/"+creationID+"/restore", intent, match(detail.CurrentETag), 200, &replay)
	if !replay.Replayed || replay.Instance.ETag != restored.Instance.ETag {
		t.Fatal("history restore replay repeated the write")
	}
	var afterRestore c.RecordHistoryPage
	reader.request("GET", historyPath, nil, nil, 200, &afterRestore)
	if len(afterRestore.Data) != 3 || afterRestore.Data[0].Operation != c.RecordHistoryRestore || afterRestore.Data[0].RestoredFrom != creationID || afterRestore.Data[0].ActorID != readerUser.ID {
		t.Fatal("restore did not preserve one attributable audit entry")
	}
	reader.request("GET", historyPath+"?limit=1&cursor="+url.QueryEscape(oldCursor), nil, nil, 422, nil)
	conflict := c.RecordHistoryRestoreRequest{FieldIDs: []string{amount}, IdempotencyKey: c.NewID()}
	reader.request("POST", historyPath+"/"+creationID+"/restore", conflict, match(changed.ETag), 412, nil)
	mutated := intent
	mutated.FieldIDs = []string{title}
	reader.request("POST", historyPath+"/"+creationID+"/restore", mutated, match(detail.CurrentETag), 409, nil)
	reader.request("POST", historyPath+"/"+creationID+"/restore", c.RecordHistoryRestoreRequest{FieldIDs: []string{secret}, IdempotencyKey: c.NewID()}, match(restored.Instance.ETag), 403, nil)
	reader.request("POST", historyPath+"/"+creationID+"/restore", conflict, nil, 428, nil)

	// Current row visibility is required, and each historical before/after pair
	// must independently remain visible under the current row predicate.
	var hidden c.Instance
	admin.request("PATCH", instancePath, c.WriteRequest{Values: map[string]json.RawMessage{visibility: raw("private"), amount: raw("42.000")}}, match(restored.Instance.ETag), 200, &hidden)
	var hiddenPage c.RecordHistoryPage
	admin.request("GET", historyPath, nil, nil, 200, &hiddenPage)
	hiddenRevision := hiddenPage.Data[0].ID
	reader.request("GET", historyPath, nil, nil, 404, nil)
	var publicAgain c.Instance
	admin.request("PATCH", instancePath, c.WriteRequest{Values: map[string]json.RawMessage{visibility: raw("public"), amount: json.RawMessage("null")}}, match(hidden.ETag), 200, &publicAgain)
	var returned c.RecordHistoryPage
	admin.request("GET", historyPath, nil, nil, 200, &returned)
	var nullDetail c.RecordHistoryDetail
	admin.request("GET", historyPath+"/"+returned.Data[0].ID, nil, nil, 200, &nullDetail)
	if !slices.ContainsFunc(nullDetail.Changes, func(change c.RecordHistoryFieldChange) bool {
		return change.FieldID == amount && string(change.After) == "null"
	}) {
		t.Fatal("history changed an explicit NULL into an absent field")
	}
	reader.request("GET", historyPath+"/"+returned.Data[0].ID, nil, nil, 404, nil)
	reader.request("GET", historyPath+"/"+hiddenRevision, nil, nil, 404, nil)
	reader.request("GET", historyPath, nil, nil, 200, &page)
	if slices.ContainsFunc(page.Data, func(entry c.RecordHistoryEntry) bool { return entry.ID == hiddenRevision }) {
		t.Fatal("invisible historical row was listed")
	}

	admin.request("DELETE", instancePath, nil, match(publicAgain.ETag), 204, nil)
	reader.request("GET", instancePath, nil, nil, 404, nil)
	page = c.RecordHistoryPage{}
	reader.request("GET", historyPath, nil, nil, 200, &page)
	if !page.Deleted || len(page.Data) == 0 || page.Data[0].Operation != c.RecordHistoryDelete || page.CurrentETag != "" {
		t.Fatal("authorized deletion history was not retained")
	}
	var deletion c.RecordHistoryDetail
	reader.request("GET", historyPath+"/"+page.Data[0].ID, nil, nil, 200, &deletion)
	if !slices.ContainsFunc(deletion.Changes, func(change c.RecordHistoryFieldChange) bool {
		return change.FieldID == amount && string(change.Before) == "null" && len(change.After) == 0
	}) {
		t.Fatal("deletion history did not distinguish NULL from a missing after-state")
	}
	detail = c.RecordHistoryDetail{}
	reader.request("GET", historyPath+"/"+creationID, nil, nil, 200, &detail)
	if !detail.Deleted || detail.CurrentETag != "" {
		t.Fatal("deleted record restore preview has an update precondition")
	}
	createIntent := c.RecordHistoryRestoreRequest{FieldIDs: []string{title, amount, visibility}, IdempotencyKey: c.NewID()}
	reader.request("POST", historyPath+"/"+creationID+"/restore", createIntent, map[string]string{"If-None-Match": "*"}, 200, &restored)
	if !restored.Recreated || restored.Replayed || restored.Instance.ID != initial.ID || string(restored.Instance.Values[amount]) != `"9007199254740993.001"` {
		t.Fatal("deleted record was not recreated with its stable identity")
	}
	reader.request("POST", historyPath+"/"+creationID+"/restore", createIntent, map[string]string{"If-None-Match": "*"}, 200, &replay)
	if !replay.Replayed || !replay.Recreated || replay.Instance.ETag != restored.Instance.ETag {
		t.Fatal("recreated record restore replay repeated the write")
	}
	var final c.Instance
	admin.request("GET", instancePath, nil, nil, 200, &final)
	if string(final.Values[secret]) != "null" || string(final.Values[title]) != `"初始标题"` {
		t.Fatal("restore recreated unselected or hidden fields")
	}
	policy.Current.Rules = slices.DeleteFunc(policy.Current.Rules, func(rule c.PermissionRule) bool { return rule.ID == read.ID })
	savePolicy()
	reader = login(tenant, "history-reader")
	reader.request("GET", historyPath, nil, nil, 403, nil)
	reader.request("POST", historyPath+"/"+creationID+"/restore", conflict, match(final.ETag), 403, nil)
}
