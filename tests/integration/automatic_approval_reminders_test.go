package integration_test

import (
	"context"
	"database/sql"
	"encoding/json"
	"strconv"
	"testing"
	"time"

	c "github.com/wuhy80/AgentForge-Ontology/contracts"
	"github.com/wuhy80/AgentForge-Ontology/services/data"
)

func verifyAutomaticApprovalReminders(t *testing.T, admin *publicSecurityHTTP, db *sql.DB, cfg data.Config, meta, base, tenant, password string, login func(string, string) *publicSecurityHTTP, publish func(c.Definition) c.CurrentDefinition) {
	var role c.Role
	var approver c.User
	admin.request("POST", meta+"/metadata/admin/roles", c.RoleInput{Name: "自动催办角色"}, nil, 201, &role)
	admin.request("POST", meta+"/metadata/admin/users", c.UserInput{Username: "auto-reminder-reviewer", DisplayName: "自动催办审批人", Password: password, Enabled: true, RoleIDs: []string{role.ID}}, nil, 201, &approver)
	field, start, review, done, submit, approve, back := c.NewID(), c.NewID(), c.NewID(), c.NewID(), c.NewID(), c.NewID(), c.NewID()
	model := publish(c.Definition{Kind: c.KindSchema, Name: "自动催办对象", Schema: &c.Schema{Mode: "schema_2_db", StorageLayout: "single", Properties: []c.Property{{ID: field, Name: "标题", DataType: "string"}}, Lifecycle: &c.SchemaLifecycle{InitialStageID: start, Stages: []c.LifecycleStage{{ID: start, Name: "草稿"}, {ID: review, Name: "审核", Approval: &c.LifecycleApproval{Assignee: approver.ID, ApproveTransitionID: approve, ReturnTransitionID: back, ReminderAfterMinutes: 5, ReminderEveryMinutes: 5, ReminderLimit: 2}}, {ID: done, Name: "完成"}}, Transitions: []c.LifecycleTransition{{ID: submit, Name: "提交", From: start, To: review}, {ID: approve, Name: "通过", From: review, To: done}, {ID: back, Name: "退回", From: review, To: start}}}}})
	var policy c.PolicyRecord
	admin.request("GET", meta+"/metadata/admin/policy", nil, nil, 200, &policy)
	for _, op := range []string{"instance.read", "instance.patch"} {
		policy.Current.Rules = append(policy.Current.Rules, c.PermissionRule{ID: c.NewID(), RoleID: role.ID, Effect: "allow", Operation: op, ResourceID: model.Definition.ID, ReadFields: []string{"*"}, WriteFields: []string{"*"}})
	}
	headers := admin.request("PUT", meta+"/metadata/admin/policy", policy.Current, map[string]string{"If-Match": strconv.Quote(policy.ETag)}, 200, &policy)
	admin.request("POST", meta+"/metadata/admin/policy/publish", nil, map[string]string{"If-Match": headers.Get("ETag")}, 200, &policy)
	reader := login(tenant, approver.Username)
	reader.t = t
	var row c.Instance
	admin.request("POST", base+"/data/schemas/"+model.Definition.ID+"/instances", c.WriteRequest{IdempotencyKey: c.NewID(), Values: map[string]json.RawMessage{field: raw("提醒验证")}}, nil, 201, &row)
	path := base + "/data/schemas/" + model.Definition.ID + "/instances/" + row.ID
	admin.request("POST", path+"/lifecycle/transitions", map[string]string{"transitionId": submit}, nil, 204, nil)
	var tasks struct {
		Data []struct {
			ID, ETag     string
			AutoReminder *c.ApprovalAutoReminder
		}
	}
	admin.request("GET", path+"/approvals", nil, nil, 200, &tasks)
	if len(tasks.Data) != 1 || tasks.Data[0].AutoReminder == nil || tasks.Data[0].AutoReminder.Limit != 2 {
		t.Fatal("automatic plan missing")
	}
	id := tasks.Data[0].ID
	// Publishing a different plan must preserve existing task schedules.
	candidate := model.Definition
	candidate.Schema.Lifecycle.Stages[1].Approval.ReminderLimit = 1
	candidate.Schema.Lifecycle.Stages[1].Approval.ReminderEveryMinutes = 0
	var draft c.CurrentDefinition
	headers = admin.request("PUT", meta+"/metadata/definitions/"+model.Definition.ID+"/draft", candidate, map[string]string{"If-Match": strconv.Quote(model.ETag)}, 200, &draft)
	admin.request("POST", meta+"/metadata/definitions/"+model.Definition.ID+"/publish", nil, map[string]string{"If-Match": headers.Get("ETag")}, 200, nil)
	if _, err := db.Exec("UPDATE af_data_approval_reminder_jobs SET next_at=UTC_TIMESTAMP(6)-INTERVAL 1 SECOND WHERE tenant_id=? AND approval_id=?", tenant, id); err != nil {
		t.Fatal(err)
	}
	workerCtx, cancel := context.WithCancel(context.Background())
	workerDone := make(chan struct{})
	go func() { defer close(workerDone); data.RunApprovalReminderWorker(workerCtx, cfg) }()
	t.Cleanup(func() { cancel(); <-workerDone })
	deadline := time.Now().Add(75 * time.Second)
	for {
		var sent int
		if err := db.QueryRow("SELECT sent FROM af_data_approval_reminder_jobs WHERE tenant_id=? AND approval_id=?", tenant, id).Scan(&sent); err != nil {
			t.Fatal(err)
		}
		if sent == 1 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("real minute worker did not deliver")
		}
		time.Sleep(200 * time.Millisecond)
	}
	var notices c.RecordNoticePage
	reader.request("GET", base+"/data/inbox/notifications", nil, nil, 200, &notices)
	found := 0
	for _, notice := range notices.Data {
		if notice.Kind == "approval_reminder" && notice.RecordID == row.ID {
			found++
		}
	}
	if found != 1 {
		t.Fatal("automatic reminder not delivered exactly once")
	}
	admin.request("GET", path+"/approvals", nil, nil, 200, &tasks)
	if tasks.Data[0].AutoReminder.Sent != 1 || tasks.Data[0].AutoReminder.Limit != 2 || !tasks.Data[0].AutoReminder.CanStop {
		t.Fatal("existing plan changed during publication")
	}
	stop := path + "/approvals/" + id + "/reminders/stop"
	reader.request("POST", stop, nil, map[string]string{"If-Match": strconv.Quote(tasks.Data[0].ETag)}, 404, nil)
	admin.request("POST", stop, nil, map[string]string{"If-Match": strconv.Quote(tasks.Data[0].ETag)}, 204, nil)
	admin.request("POST", stop, nil, map[string]string{"If-Match": strconv.Quote(tasks.Data[0].ETag)}, 204, nil)
	admin.request("GET", path+"/approvals", nil, nil, 200, &tasks)
	if tasks.Data[0].AutoReminder.Status != "stopped" {
		t.Fatal("automatic reminders did not stop")
	}
	admin.request("DELETE", path, nil, map[string]string{"If-Match": strconv.Quote(row.ETag)}, 204, nil)
}
