package integration_test

import (
	"encoding/json"
	"strconv"
	"testing"
	"time"

	c "github.com/wuhy80/AgentForge-Ontology/contracts"
)

func verifyGroupStageApprovals(t *testing.T, admin *publicSecurityHTTP, meta, base, tenant, password string, login func(string, string) *publicSecurityHTTP, publish func(c.Definition) c.CurrentDefinition) {
	var role c.Role
	admin.request("POST", meta+"/metadata/admin/roles", c.RoleInput{Name: "会签办理"}, nil, 201, &role)
	users := []c.User{{}, {}}
	for i, name := range []string{"approval-a", "approval-b"} {
		admin.request("POST", meta+"/metadata/admin/users", c.UserInput{Username: name, DisplayName: name, Password: password, Enabled: true}, nil, 201, &users[i])
	}
	var group c.UserGroup
	admin.request("POST", meta+"/metadata/admin/user-groups", c.UserGroupInput{Name: "会签组", Enabled: true, RoleIDs: []string{role.ID}, UserIDs: []string{users[0].ID, users[1].ID}}, nil, 201, &group)
	field, initial, review, done, submit, approve, back := c.NewID(), c.NewID(), c.NewID(), c.NewID(), c.NewID(), c.NewID(), c.NewID()
	model := publish(c.Definition{Kind: c.KindSchema, Name: "用户组会签对象", Schema: &c.Schema{Mode: "schema_2_db", StorageLayout: "single", Properties: []c.Property{{ID: field, Name: "标题", DataType: "string"}}, Lifecycle: &c.SchemaLifecycle{InitialStageID: initial, Stages: []c.LifecycleStage{{ID: initial, Name: "草稿"}, {ID: review, Name: "会签", Approval: &c.LifecycleApproval{AssigneeUserGroupID: group.ID, Mode: "all", ApproveTransitionID: approve, ReturnTransitionID: back}}, {ID: done, Name: "完成"}}, Transitions: []c.LifecycleTransition{{ID: submit, Name: "提交", From: initial, To: review}, {ID: approve, Name: "通过", From: review, To: done}, {ID: back, Name: "退回", From: review, To: initial}}}}})
	id := model.Definition.ID
	var policy c.PolicyRecord
	admin.request("GET", meta+"/metadata/admin/policy", nil, nil, 200, &policy)
	for _, op := range []string{"instance.read", "instance.patch"} {
		policy.Current.Rules = append(policy.Current.Rules, c.PermissionRule{ID: c.NewID(), RoleID: role.ID, Effect: "allow", Operation: op, ResourceID: id, ReadFields: []string{"*"}, WriteFields: []string{"*"}})
	}
	headers := admin.request("PUT", meta+"/metadata/admin/policy", policy.Current, map[string]string{"If-Match": strconv.Quote(policy.ETag)}, 200, &policy)
	admin.request("POST", meta+"/metadata/admin/policy/publish", nil, map[string]string{"If-Match": headers.Get("ETag")}, 200, &policy)
	a, b := login(tenant, "approval-a"), login(tenant, "approval-b")
	a.t, b.t = t, t
	var row c.Instance
	admin.request("POST", base+"/data/schemas/"+id+"/instances", c.WriteRequest{IdempotencyKey: c.NewID(), Values: map[string]json.RawMessage{field: raw("会签记录")}}, nil, 201, &row)
	path := base + "/data/schemas/" + id + "/instances/" + row.ID
	admin.request("POST", path+"/lifecycle/transitions", map[string]string{"transitionId": submit}, nil, 204, nil)
	view := func(client *publicSecurityHTTP) c.RecordLifecycle {
		var result c.RecordLifecycle
		client.request("GET", path+"/lifecycle", nil, nil, 200, &result)
		return result
	}
	first := view(a)
	if len(first.Approvals) != 1 || first.Approvals[0].Pending != 2 {
		t.Fatal("missing group approval tasks")
	}
	reminderRequest := c.ApprovalReminderRequest{IdempotencyKey: c.NewID()}
	reminderPath := path + "/approvals/" + first.Approvals[0].ID + "/remind"
	reminderHeaders := map[string]string{"If-Match": strconv.Quote(first.Approvals[0].ETag)}
	a.request("POST", reminderPath, reminderRequest, reminderHeaders, 404, nil)
	var reminder, replay c.ApprovalReminderResult
	admin.request("POST", reminderPath, reminderRequest, reminderHeaders, 200, &reminder)
	admin.request("POST", reminderPath, reminderRequest, reminderHeaders, 200, &replay)
	if reminder != replay {
		t.Fatal("reminder replay changed receipt")
	}
	admin.request("POST", reminderPath, c.ApprovalReminderRequest{IdempotencyKey: c.NewID()}, reminderHeaders, 429, nil)
	var inbox c.RecordNoticePage
	a.request("GET", base+"/data/inbox/notifications", nil, nil, 200, &inbox)
	found := 0
	for _, notice := range inbox.Data {
		if notice.ID == reminder.ID && notice.Kind == "approval_reminder" {
			found++
		}
	}
	if found != 1 {
		t.Fatal("reminder missing or delivered twice")
	}
	markReminder := base + "/data/inbox/notifications/approval_reminder/" + id + "/" + row.ID + "/" + reminder.ID
	a.request("PUT", markReminder, nil, nil, 204, nil)
	a.request("PUT", markReminder, nil, nil, 204, nil)
	a.request("PUT", path+"/approvals/"+first.Approvals[0].ID, map[string]string{"decision": "approve", "note": "已核对"}, nil, 204, nil)
	if progress := view(b); progress.StageID != review || progress.Approvals[0].Approved != 1 {
		t.Fatal("all mode delivered too early")
	}
	update := func(members []string) {
		admin.request("PUT", meta+"/metadata/admin/user-groups/"+group.ID, c.UserGroupInput{Name: group.Name, Enabled: true, RoleIDs: group.RoleIDs, UserIDs: members}, map[string]string{"If-Match": strconv.Quote(group.ETag)}, 200, &group)
	}
	update([]string{users[1].ID})
	a = login(tenant, "approval-a")
	a.t = t
	a.request("GET", base+"/data/inbox/notifications", nil, nil, 200, &inbox)
	for _, notice := range inbox.Data {
		if notice.ID == reminder.ID {
			t.Fatal("revoked user still sees reminder")
		}
	}
	a.request("PUT", markReminder, nil, nil, 403, nil)
	b = login(tenant, "approval-b")
	b.t = t
	task := view(b).Approvals[0]
	b.request("PUT", path+"/approvals/"+task.ID, map[string]string{"decision": "approve"}, nil, 403, nil)
	if view(admin).StageID != review {
		t.Fatal("withdrawn earlier vote delivered stage")
	}
	update([]string{users[0].ID, users[1].ID})
	b = login(tenant, "approval-b")
	b.t = t
	b.request("PUT", path+"/approvals/"+task.ID, map[string]string{"decision": "approve"}, nil, 204, nil)
	if view(admin).StageID != done {
		t.Fatal("restored group did not finish")
	}
	b.request("PUT", path+"/approvals/"+task.ID, map[string]string{"decision": "approve"}, nil, 409, nil)
	var latest c.Instance
	admin.request("GET", path, nil, nil, 200, &latest)
	admin.request("DELETE", path, nil, map[string]string{"If-Match": strconv.Quote(latest.ETag)}, 204, nil)

	// The same members receive a role through the enabled user group. Resolve
	// that effective role for an independent any-sign round over real HTTP.
	var roleDefinition c.Definition
	rawDefinition, _ := json.Marshal(model.Definition)
	if err := json.Unmarshal(rawDefinition, &roleDefinition); err != nil {
		t.Fatal(err)
	}
	roleDefinition.ID = ""
	roleDefinition.Name = "角色或签对象"
	roleDefinition.Schema.Lifecycle.Stages[1].Approval = &c.LifecycleApproval{AssigneeRoleID: role.ID, Mode: "any", ApproveTransitionID: approve, ReturnTransitionID: back}
	roleModel := publish(roleDefinition)
	for _, op := range []string{"instance.read", "instance.patch"} {
		policy.Current.Rules = append(policy.Current.Rules, c.PermissionRule{ID: c.NewID(), RoleID: role.ID, Effect: "allow", Operation: op, ResourceID: roleModel.Definition.ID, ReadFields: []string{"*"}, WriteFields: []string{"*"}})
	}
	headers = admin.request("PUT", meta+"/metadata/admin/policy", policy.Current, map[string]string{"If-Match": strconv.Quote(policy.ETag)}, 200, &policy)
	admin.request("POST", meta+"/metadata/admin/policy/publish", nil, map[string]string{"If-Match": headers.Get("ETag")}, 200, &policy)
	a, b = login(tenant, "approval-a"), login(tenant, "approval-b")
	a.t, b.t = t, t
	admin.request("POST", base+"/data/schemas/"+roleModel.Definition.ID+"/instances", c.WriteRequest{IdempotencyKey: c.NewID(), Values: map[string]json.RawMessage{field: raw("或签记录")}}, nil, 201, &row)
	path = base + "/data/schemas/" + roleModel.Definition.ID + "/instances/" + row.ID
	admin.request("POST", path+"/lifecycle/transitions", map[string]string{"transitionId": submit}, nil, 204, nil)
	first = view(a)
	other := view(b).Approvals[0]
	if first.Approvals[0].Pending != 2 {
		t.Fatal("effective role selector lost members")
	}
	a.request("PUT", path+"/approvals/"+first.Approvals[0].ID, map[string]string{"decision": "approve"}, nil, 204, nil)
	b.request("PUT", path+"/approvals/"+other.ID, map[string]string{"decision": "approve"}, nil, 409, nil)
	var history struct{ Data []struct{ ID, State string } }
	b.request("GET", path+"/approvals", nil, nil, 200, &history)
	if len(history.Data) != 1 || history.Data[0].State != "cancelled" {
		t.Fatal("remaining any-sign task was not cancelled")
	}
	admin.request("GET", path, nil, nil, 200, &latest)
	admin.request("DELETE", path, nil, map[string]string{"If-Match": strconv.Quote(latest.ETag)}, 204, nil)

	// A new group member can explicitly take over one pending seat without
	// changing the other seats or the frozen round size.
	var replacement c.User
	admin.request("POST", meta+"/metadata/admin/users", c.UserInput{Username: "approval-c", DisplayName: "替补办理人", Password: password, Enabled: true}, nil, 201, &replacement)
	admin.request("POST", base+"/data/schemas/"+roleModel.Definition.ID+"/instances", c.WriteRequest{IdempotencyKey: c.NewID(), Values: map[string]json.RawMessage{field: raw("转派记录")}}, nil, 201, &row)
	path = base + "/data/schemas/" + roleModel.Definition.ID + "/instances/" + row.ID
	admin.request("POST", path+"/lifecycle/transitions", map[string]string{"transitionId": submit}, nil, 204, nil)
	update([]string{users[0].ID, users[1].ID, replacement.ID})
	a = login(tenant, "approval-a")
	a.t = t
	takeover := login(tenant, "approval-c")
	takeover.t = t
	original := view(a).Approvals[0]
	reminderPath = path + "/approvals/" + original.ID + "/remind"
	admin.request("POST", reminderPath, c.ApprovalReminderRequest{IdempotencyKey: c.NewID()}, map[string]string{"If-Match": strconv.Quote(original.ETag)}, 200, nil)
	transferPath := path + "/approvals/" + original.ID + "/transfer"
	request := c.ApprovalTransferRequest{Assignee: replacement.ID, Note: "交接办理", IdempotencyKey: c.NewID()}
	var receipt, replayed c.ApprovalTransferResult
	a.request("POST", transferPath, request, map[string]string{"If-Match": strconv.Quote(original.ETag)}, 200, &receipt)
	a.request("POST", transferPath, request, map[string]string{"If-Match": strconv.Quote(original.ETag)}, 200, &replayed)
	if receipt != replayed {
		t.Fatal("public transfer replay changed receipt")
	}
	admin.request("POST", reminderPath, c.ApprovalReminderRequest{IdempotencyKey: c.NewID()}, map[string]string{"If-Match": strconv.Quote(original.ETag)}, 412, nil)
	admin.request("POST", reminderPath, c.ApprovalReminderRequest{IdempotencyKey: c.NewID()}, map[string]string{"If-Match": strconv.Quote(receipt.ETag)}, 429, nil)
	a.request("PUT", path+"/approvals/"+original.ID, map[string]string{"decision": "approve"}, nil, 404, nil)
	var trace struct{ Data []c.ApprovalTransferEvent }
	a.request("GET", path+"/approvals/"+original.ID+"/transfers", nil, nil, 200, &trace)
	if len(trace.Data) != 1 || trace.Data[0].ToAssignee != replacement.ID {
		t.Fatal("transfer history lost replacement")
	}
	takeover.request("PUT", path+"/approvals/"+original.ID, map[string]string{"decision": "approve"}, nil, 204, nil)
	admin.request("GET", path, nil, nil, 200, &latest)
	admin.request("DELETE", path, nil, map[string]string{"If-Match": strconv.Quote(latest.ETag)}, 204, nil)

	// Delegation retains the original seat while the actual voter can be outside
	// the selected group, provided both accounts have current record permissions.
	update([]string{users[0].ID, users[1].ID})
	var delegateUser c.User
	admin.request("POST", meta+"/metadata/admin/users", c.UserInput{Username: "approval-delegate", DisplayName: "受托办理人", Password: password, Enabled: true, RoleIDs: []string{role.ID}}, nil, 201, &delegateUser)
	a, b = login(tenant, "approval-a"), login(tenant, "approval-b")
	a.t, b.t = t, t
	delegated := login(tenant, "approval-delegate")
	delegated.t = t
	admin.request("POST", base+"/data/schemas/"+id+"/instances", c.WriteRequest{IdempotencyKey: c.NewID(), Values: map[string]json.RawMessage{field: raw("委托会签")}}, nil, 201, &row)
	path = base + "/data/schemas/" + id + "/instances/" + row.ID
	admin.request("POST", path+"/lifecycle/transitions", map[string]string{"transitionId": submit}, nil, 204, nil)
	original = view(a).Approvals[0]
	delegatePath := path + "/approvals/" + original.ID + "/delegations"
	grant := c.ApprovalDelegationRequest{Operation: "grant", DelegateID: delegateUser.ID, ExpiresAt: time.Now().UTC().Add(time.Hour).Format(time.RFC3339), Note: "请代为复核", IdempotencyKey: c.NewID()}
	var granted c.ApprovalDelegationResult
	a.request("POST", delegatePath, grant, map[string]string{"If-Match": strconv.Quote(original.ETag)}, 200, &granted)
	if current := view(delegated); len(current.Approvals) != 1 || !current.Approvals[0].CanDecide || !current.Approvals[0].RequiresDecisionETag {
		t.Fatal("delegated task not visible to actual voter")
	}
	a.request("PUT", path+"/approvals/"+original.ID, map[string]string{"decision": "approve"}, map[string]string{"If-Match": strconv.Quote(granted.ETag)}, 409, nil)
	delegated.request("POST", delegatePath, grant, map[string]string{"If-Match": strconv.Quote(granted.ETag)}, 404, nil)
	delegated.request("PUT", path+"/approvals/"+original.ID, map[string]string{"decision": "approve"}, nil, 428, nil)
	delegated.request("PUT", path+"/approvals/"+original.ID, map[string]string{"decision": "approve", "note": "代办已核对"}, map[string]string{"If-Match": strconv.Quote(granted.ETag)}, 204, nil)
	other = view(b).Approvals[0]
	b.request("PUT", path+"/approvals/"+other.ID, map[string]string{"decision": "approve"}, nil, 204, nil)
	if view(admin).StageID != done {
		t.Fatal("delegated vote did not finish consensus")
	}
	var votes struct {
		Data []struct{ ID, DecidedBy string }
	}
	admin.request("GET", path+"/approvals", nil, nil, 200, &votes)
	foundVote := false
	for _, vote := range votes.Data {
		if vote.ID == original.ID && vote.DecidedBy == delegateUser.ID {
			foundVote = true
		}
	}
	if !foundVote {
		t.Fatal("actual delegate identity not retained")
	}
	admin.request("GET", path, nil, nil, 200, &latest)
	admin.request("DELETE", path, nil, map[string]string{"If-Match": strconv.Quote(latest.ETag)}, 204, nil)
}
