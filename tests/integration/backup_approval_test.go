package integration_test

import (
	"encoding/json"
	"reflect"
	"strconv"
	"testing"

	c "github.com/wuhy80/AgentForge-Ontology/contracts"
)

// Keep only public evidence and replay inputs, never the original sessions.
type backupApprovalCase struct {
	path, username, firstETag string
	approve, done             string
	frozen                    c.RecordLifecycle
	tasks                     []backupApprovalEntry
	reminder                  c.ApprovalReminderRequest
	receipt                   c.ApprovalReminderResult
}

type backupApprovalEntry struct {
	ID, ETag, Assignee, SubmittedBy, SubmittedAt string
	State, Note, DecidedBy, DecidedAt            string
	CanDecide                                    bool
}

func backupApprovalView(client *executionHTTP, path string) (c.RecordLifecycle, []backupApprovalEntry) {
	var view c.RecordLifecycle
	var page struct{ Data []backupApprovalEntry }
	client.request("GET", path+"/lifecycle", nil, nil, 200, &view)
	client.request("GET", path+"/approvals", nil, nil, 200, &page)
	return view, page.Data
}

func backupApprovalMatch(etag string) map[string]string {
	return map[string]string{"If-Match": strconv.Quote(etag)}
}

const backupReturnNote = "请补充核对说明"

func freezeBackupApproval(t *testing.T, before *backupServices, admin *executionHTTP, tenant, password string, publish func(c.Definition) c.CurrentDefinition) backupApprovalCase {
	t.Helper()
	meta := before.meta.URL + "/metadata"
	var session c.Session
	admin.request("GET", meta+"/auth/session", nil, nil, 200, &session)
	var role c.Role
	var user c.User
	admin.request("POST", meta+"/admin/roles", c.RoleInput{Name: "还原演练审批"}, nil, 201, &role)
	admin.request("POST", meta+"/admin/users", c.UserInput{Username: "backup-approver", DisplayName: "还原演练审批员",
		Password: password, Enabled: true, RoleIDs: []string{role.ID}}, nil, 201, &user)

	title, draft, review, done := c.NewID(), c.NewID(), c.NewID(), c.NewID()
	submit, approve, back := c.NewID(), c.NewID(), c.NewID()
	model := publish(c.Definition{Kind: c.KindSchema, Name: "备份审批申请", Schema: &c.Schema{
		Mode: "schema_2_db", StorageLayout: "single",
		Properties: []c.Property{{ID: title, Name: "标题", DataType: "string", Required: true}},
		Lifecycle: &c.SchemaLifecycle{InitialStageID: draft,
			Stages: []c.LifecycleStage{
				{ID: draft, Name: "草稿"},
				{ID: review, Name: "待审", Approval: &c.LifecycleApproval{Assignee: user.ID, ApproveTransitionID: approve, ReturnTransitionID: back}},
				{ID: done, Name: "完成"},
			},
			Transitions: []c.LifecycleTransition{
				{ID: submit, Name: "提交", From: draft, To: review},
				{ID: back, Name: "退回", From: review, To: draft},
				{ID: approve, Name: "通过", From: review, To: done},
			},
		},
	}})
	schema := model.Definition.ID
	var policy c.PolicyRecord
	policyURL := meta + "/admin/policy"
	admin.request("GET", policyURL, nil, nil, 200, &policy)
	for _, op := range []string{"instance.read", "instance.patch"} {
		policy.Current.Rules = append(policy.Current.Rules, c.PermissionRule{ID: c.NewID(), RoleID: role.ID, Effect: "allow",
			Operation: op, ResourceID: schema, ReadFields: []string{title}, WriteFields: []string{title}})
	}
	header := admin.request("PUT", policyURL, policy.Current, backupApprovalMatch(policy.ETag), 200, nil)
	admin.request("POST", policyURL+"/publish", nil, map[string]string{"If-Match": header.Get("ETag")}, 200, nil)
	reviewer := before.login(tenant, user.Username, password)
	collection := "/data/schemas/" + schema + "/instances"
	var row c.Instance
	admin.request("POST", before.data.URL+collection, c.WriteRequest{IdempotencyKey: c.NewID(),
		Values: map[string]json.RawMessage{title: raw("合成审批申请")}}, nil, 201, &row)
	a := backupApprovalCase{path: collection + "/" + row.ID, username: user.Username, approve: approve, done: done}
	path := before.data.URL + a.path
	send := func(note string) {
		admin.request("POST", path+"/lifecycle/transitions", map[string]string{"transitionId": submit, "note": note}, nil, 204, nil)
	}
	send("首次提交")
	first, tasks := backupApprovalView(reviewer, path)
	if first.StageID != review || len(first.Approvals) != 1 || len(tasks) != 1 || tasks[0].ID == "" || tasks[0].ETag == "" ||
		tasks[0].State != "pending" || !tasks[0].CanDecide || tasks[0].ID != first.Approvals[0].ID || tasks[0].ETag != first.Approvals[0].ETag {
		t.Fatal("first submission did not create one actionable approval")
	}
	a.firstETag = tasks[0].ETag
	reviewer.request("PUT", path+"/approvals/"+tasks[0].ID, map[string]string{"decision": "return", "note": backupReturnNote}, backupApprovalMatch(a.firstETag), 204, nil)
	send("补充说明后重新提交")
	a.frozen, a.tasks = backupApprovalView(reviewer, path)
	if !a.frozen.Persisted || a.frozen.StageUnknown || a.frozen.StageID != review || len(a.frozen.Available) != 0 ||
		len(a.frozen.Approvals) != 1 || len(a.tasks) != 2 || a.frozen.Truncated || len(a.frozen.History) != 3 {
		t.Fatal("resubmission did not freeze one pending task and three transitions")
	}
	pending, returned := a.tasks[0], a.tasks[1]
	task := a.frozen.Approvals[0]
	if pending.ID == "" || pending.ID == returned.ID || pending.ETag == "" || task.ID != pending.ID || task.ETag != pending.ETag ||
		!task.CanDecide || task.Pending != 1 || task.Approved != 0 || pending.State != "pending" || !pending.CanDecide ||
		pending.DecidedBy != "" || pending.DecidedAt != "" || pending.Note != "" ||
		returned.ID != tasks[0].ID || returned.ETag == a.firstETag || returned.SubmittedAt != tasks[0].SubmittedAt ||
		returned.State != "returned" || returned.CanDecide || returned.DecidedBy != user.ID || returned.DecidedAt == "" || returned.Note != backupReturnNote {
		t.Fatal("returned and pending approval rounds were not distinct")
	}
	for _, entry := range a.tasks {
		if entry.SubmittedBy != session.User.ID || entry.Assignee != user.ID || entry.SubmittedAt == "" || entry.ETag == "" {
			t.Fatal("approval participant or submission evidence missing")
		}
	}
	seen := map[string]bool{}
	for i, expected := range []c.LifecycleRun{
		{TransitionID: submit, From: draft, To: review, Note: "补充说明后重新提交"},
		{TransitionID: back, From: review, To: draft, Note: backupReturnNote},
		{TransitionID: submit, From: draft, To: review, Note: "首次提交"},
	} {
		run := a.frozen.History[i]
		if run.ID == "" || seen[run.ID] || run.At == "" || run.TransitionID != expected.TransitionID || run.From != expected.From ||
			run.To != expected.To || run.Note != expected.Note || run.Automatic || run.Compute != nil || run.NotificationFailed {
			t.Fatalf("incorrect frozen approval transition at position %d", i)
		}
		seen[run.ID] = true
	}
	// Decisions are conditional writes. Reminders have independently replayable receipts.
	a.reminder = c.ApprovalReminderRequest{IdempotencyKey: c.NewID()}
	admin.request("POST", path+"/approvals/"+pending.ID+"/remind", a.reminder, backupApprovalMatch(pending.ETag), 200, &a.receipt)
	if a.receipt.ID == "" || a.receipt.ApprovalID != pending.ID || a.receipt.At == "" || a.receipt.NextAllowedAt == "" {
		t.Fatal("missing pending approval reminder receipt")
	}
	return a
}

func (a backupApprovalCase) verify(t *testing.T, after *backupServices, fresh, reader, foreign *executionHTTP, tenant, password string) {
	t.Helper()
	reviewer := after.login(tenant, a.username, password)
	path := after.data.URL + a.path
	pending, returned := a.tasks[0], a.tasks[1]
	target := path + "/approvals/" + pending.ID
	match := backupApprovalMatch(pending.ETag)
	decision := map[string]string{"decision": "approve", "note": "恢复后核对通过"}
	for _, suffix := range []string{"/lifecycle", "/approvals"} {
		reader.request("GET", path+suffix, nil, nil, 403, nil)
		foreign.request("GET", path+suffix, nil, nil, 404, nil)
	}
	reader.request("PUT", target, decision, match, 403, nil)
	foreign.request("PUT", target, decision, match, 404, nil)
	fresh.request("PUT", target, decision, match, 404, nil)
	submitter, entries := backupApprovalView(fresh, path)
	if len(submitter.Approvals) != 1 || submitter.Approvals[0].CanDecide || submitter.Approvals[0].ID != pending.ID ||
		len(entries) != 2 || entries[0].CanDecide || entries[0].ID != pending.ID || entries[1] != returned {
		t.Fatal("restored submitter lost history or gained decision rights")
	}
	checkPending := func() {
		t.Helper()
		view, tasks := backupApprovalView(reviewer, path)
		if !reflect.DeepEqual(view, a.frozen) || !reflect.DeepEqual(tasks, a.tasks) {
			t.Fatal("restored approval history, participants, revisions or pending rights changed")
		}
	}
	checkPending()
	reject := func(client *executionHTTP, method, url string, body any, headers map[string]string, status int, code string) {
		t.Helper()
		var failure c.Error
		client.request(method, url, body, headers, status, &failure)
		if failure.Code != code {
			t.Fatalf("expected approval rejection %s", code)
		}
	}
	replayReminder := func() {
		t.Helper()
		var receipt c.ApprovalReminderResult
		fresh.request("POST", target+"/remind", a.reminder, match, 200, &receipt)
		if receipt != a.receipt {
			t.Fatal("restored reminder replay changed receipt")
		}
		var inbox c.RecordNoticePage
		reviewer.request("GET", after.data.URL+"/data/inbox/notifications", nil, nil, 200, &inbox)
		count := 0
		for _, notice := range inbox.Data {
			if notice.Kind == "approval_reminder" {
				count++
				if notice.ID != receipt.ID || a.path != "/data/schemas/"+notice.SchemaID+"/instances/"+notice.RecordID {
					t.Fatal("replayed reminder changed notification identity")
				}
			}
		}
		if count != 1 || inbox.NextCursor != "" {
			t.Fatal("restored reminder missing or duplicated")
		}
	}
	replayReminder()
	reject(fresh, "POST", target+"/remind", a.reminder, backupApprovalMatch(a.firstETag), 409, "idempotency_conflict")
	reject(fresh, "POST", path+"/lifecycle/transitions", map[string]string{"transitionId": a.approve}, nil, 409, "lifecycle_approval_required")
	resubmit := map[string]string{"transitionId": a.frozen.History[0].TransitionID, "note": a.frozen.History[0].Note}
	reject(fresh, "POST", path+"/lifecycle/transitions", resubmit, nil, 409, "lifecycle_stage_mismatch")
	reject(reviewer, "PUT", path+"/approvals/"+returned.ID, map[string]string{"decision": "return", "note": backupReturnNote}, backupApprovalMatch(a.firstETag), 412, "precondition_failed")
	reject(reviewer, "PUT", target, decision, backupApprovalMatch(a.firstETag), 412, "precondition_failed")
	checkPending()

	reviewer.request("PUT", target, decision, match, 204, nil)
	completed, tasks := backupApprovalView(reviewer, path)
	if completed.StageID != a.done || len(completed.Approvals) != 0 || len(completed.Available) != 0 || completed.Truncated ||
		len(completed.History) != 4 || !reflect.DeepEqual(completed.History[1:], a.frozen.History) || len(tasks) != 2 || tasks[1] != returned {
		t.Fatal("approval did not append exactly one transition while preserving the returned round")
	}
	last, approved := completed.History[0], tasks[0]
	if last.ID == "" || last.At == "" || last.From != a.frozen.StageID || last.To != a.done || last.TransitionID != a.approve ||
		last.Note != decision["note"] || last.Compute != nil || last.Automatic || approved.ID != pending.ID || approved.ETag == "" ||
		approved.ETag == pending.ETag || approved.SubmittedAt != pending.SubmittedAt || approved.SubmittedBy != pending.SubmittedBy ||
		approved.Assignee != pending.Assignee || approved.DecidedBy != pending.Assignee || approved.DecidedAt == "" ||
		approved.State != "approved" || approved.CanDecide || approved.Note != last.Note {
		t.Fatal("restored approval decision did not preserve identity or record its actual reviewer")
	}
	reject(reviewer, "PUT", target, decision, match, 412, "precondition_failed")
	reject(reviewer, "PUT", target, decision, nil, 409, "approval_resolved")
	replayReminder()
	final, entries := backupApprovalView(fresh, path)
	if !reflect.DeepEqual(final, completed) || !reflect.DeepEqual(entries, tasks) {
		t.Fatal("decision replay changed the completed approval or its history")
	}
}
