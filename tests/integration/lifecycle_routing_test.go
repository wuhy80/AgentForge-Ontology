package integration_test

import (
	"encoding/json"
	"strconv"
	"testing"

	c "github.com/wuhy80/AgentForge-Ontology/contracts"
)

func verifyConditionalLifecycle(t *testing.T, admin *publicSecurityHTTP, meta, base, tenant, password string, login func(string, string) *publicSecurityHTTP, publish func(c.Definition) c.CurrentDefinition) {
	var clerkRole, reviewRole c.Role
	var clerkUser, reviewUser c.User
	admin.request("POST", meta+"/metadata/admin/roles", c.RoleInput{Name: "分支提交人"}, nil, 201, &clerkRole)
	admin.request("POST", meta+"/metadata/admin/roles", c.RoleInput{Name: "分支审批人"}, nil, 201, &reviewRole)
	admin.request("POST", meta+"/metadata/admin/users", c.UserInput{Username: "routing-clerk", DisplayName: "分支提交人", Password: password, Enabled: true, RoleIDs: []string{clerkRole.ID}}, nil, 201, &clerkUser)
	admin.request("POST", meta+"/metadata/admin/users", c.UserInput{Username: "routing-reviewer", DisplayName: "分支审批人", Password: password, Enabled: true, RoleIDs: []string{reviewRole.ID}}, nil, 201, &reviewUser)
	amount, title := c.NewID(), c.NewID()
	start, check, next, review, done := c.NewID(), c.NewID(), c.NewID(), c.NewID(), c.NewID()
	submit, high, normal, pass, back, finish, otherwise := c.NewID(), c.NewID(), c.NewID(), c.NewID(), c.NewID(), c.NewID(), c.NewID()
	model := publish(c.Definition{Kind: c.KindSchema, Name: "条件审批模型", Schema: &c.Schema{Mode: "schema_2_db", StorageLayout: "single", Properties: []c.Property{{ID: title, Name: "标题", DataType: "string"}, {ID: amount, Name: "金额", DataType: "decimal", Precision: 21, Scale: 3}}, Lifecycle: &c.SchemaLifecycle{InitialStageID: start, Stages: []c.LifecycleStage{
		{ID: start, Name: "草稿"}, {ID: check, Name: "金额判断", Routing: &c.LifecycleRouting{Branches: []c.LifecycleBranch{{TransitionID: high, When: c.Expression{Op: "gt", Field: amount, Value: raw("9007199254740993.001")}}}, DefaultTransitionID: normal}},
		{ID: next, Name: "二级判断", Routing: &c.LifecycleRouting{Branches: []c.LifecycleBranch{{TransitionID: finish, When: c.Expression{Op: "isNotNull", Field: title}}}, DefaultTransitionID: otherwise}},
		{ID: review, Name: "审核", Approval: &c.LifecycleApproval{Assignee: reviewUser.ID, ApproveTransitionID: pass, ReturnTransitionID: back}}, {ID: done, Name: "完成"},
	}, Transitions: []c.LifecycleTransition{{ID: submit, Name: "提交", From: start, To: check}, {ID: high, Name: "高额审批", From: check, To: review}, {ID: normal, Name: "一般处理", From: check, To: next}, {ID: pass, Name: "通过", From: review, To: next}, {ID: back, Name: "退回", From: review, To: start}, {ID: finish, Name: "结束", From: next, To: done}, {ID: otherwise, Name: "默认结束", From: next, To: done}}}}})
	id := model.Definition.ID
	var policy c.PolicyRecord
	admin.request("GET", meta+"/metadata/admin/policy", nil, nil, 200, &policy)
	readIndex := len(policy.Current.Rules)
	policy.Current.Rules = append(policy.Current.Rules, c.PermissionRule{ID: c.NewID(), RoleID: clerkRole.ID, Effect: "allow", Operation: "instance.read", ResourceID: id, ReadFields: []string{title}})
	for _, pair := range []struct{ role, op string }{{clerkRole.ID, "instance.patch"}, {reviewRole.ID, "instance.patch"}, {reviewRole.ID, "instance.read"}} {
		policy.Current.Rules = append(policy.Current.Rules, c.PermissionRule{ID: c.NewID(), RoleID: pair.role, Effect: "allow", Operation: pair.op, ResourceID: id, ReadFields: []string{"*"}, WriteFields: []string{"*"}})
	}
	savePolicy := func() {
		headers := admin.request("PUT", meta+"/metadata/admin/policy", policy.Current, map[string]string{"If-Match": strconv.Quote(policy.ETag)}, 200, &policy)
		admin.request("POST", meta+"/metadata/admin/policy/publish", nil, map[string]string{"If-Match": headers.Get("ETag")}, 200, &policy)
	}
	savePolicy()
	clerk, reviewer := login(tenant, clerkUser.Username), login(tenant, reviewUser.Username)
	clerk.t, reviewer.t = t, t
	var row c.Instance
	admin.request("POST", base+"/data/schemas/"+id+"/instances", c.WriteRequest{IdempotencyKey: c.NewID(), Values: map[string]json.RawMessage{title: raw("高额申请"), amount: raw("9007199254740993.002")}}, nil, 201, &row)
	path := base + "/data/schemas/" + id + "/instances/" + row.ID
	clerk.request("POST", path+"/lifecycle/transitions", map[string]string{"transitionId": submit}, nil, 403, nil)
	var view c.RecordLifecycle
	admin.request("GET", path+"/lifecycle", nil, nil, 200, &view)
	if view.StageID != start || len(view.History) != 0 {
		t.Fatal("hidden field routing committed")
	}
	policy.Current.Rules[readIndex].ReadFields = []string{"*"}
	savePolicy()
	clerk.request("POST", path+"/lifecycle/transitions", map[string]string{"transitionId": submit}, nil, 204, nil)
	reviewer.request("GET", path+"/lifecycle", nil, nil, 200, &view)
	if view.StageID != review || len(view.Approvals) != 1 || len(view.History) != 2 || !view.History[0].Automatic {
		t.Fatal("first branch did not create approval")
	}
	reviewer.request("PUT", path+"/approvals/"+view.Approvals[0].ID, map[string]string{"decision": "approve"}, nil, 204, nil)
	admin.request("GET", path+"/lifecycle", nil, nil, 200, &view)
	if view.StageID != done || len(view.History) != 4 || !view.History[0].Automatic {
		t.Fatal("approval did not follow second conditional stage")
	}
	admin.request("DELETE", path, nil, map[string]string{"If-Match": strconv.Quote(row.ETag)}, 204, nil)
	admin.request("POST", base+"/data/schemas/"+id+"/instances", c.WriteRequest{IdempotencyKey: c.NewID(), Values: map[string]json.RawMessage{title: raw("普通申请"), amount: raw("9007199254740993.001")}}, nil, 201, &row)
	path = base + "/data/schemas/" + id + "/instances/" + row.ID
	clerk.request("POST", path+"/lifecycle/transitions", map[string]string{"transitionId": submit}, nil, 204, nil)
	admin.request("GET", path+"/lifecycle", nil, nil, 200, &view)
	if view.StageID != done || len(view.History) != 3 {
		t.Fatal("default multi-hop route failed")
	}
	admin.request("DELETE", path, nil, map[string]string{"If-Match": strconv.Quote(row.ETag)}, 204, nil)
}
