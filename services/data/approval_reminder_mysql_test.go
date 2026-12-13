package data

import (
	"bytes"
	"encoding/json"
	"net/http/httptest"
	"strconv"
	"testing"

	c "github.com/wuhy80/AgentForge-Ontology/contracts"
	"github.com/wuhy80/AgentForge-Ontology/libs/platform"
)

func TestMySQLApprovalReminderReceiptCooldownAndPermissions(t *testing.T) {
	a, b, role := c.NewID(), c.NewID(), c.NewID()
	f := newMutationFixture(t, func(d *c.Definition) {
		l := lifecycleDeclaration()
		back := c.NewID()
		l.Transitions = append(l.Transitions, c.LifecycleTransition{ID: back, Name: "退回", From: lifecycleReviewStage, To: lifecycleDraftStage})
		l.Stages[1].Approval = &c.LifecycleApproval{AssigneeRoleID: role, Mode: "all", ApproveTransitionID: lifecycleFinishMove, ReturnTransitionID: back}
		d.Schema.Lifecycle = l
	})
	members := []string{a, b}
	f.approvalCandidates = func(c.ApprovalCandidateRequest) (c.ApprovalCandidates, int) {
		return c.ApprovalCandidates{UserIDs: members, State: digest(members)}, 200
	}
	owner := f.p.Subject
	row := f.create("REMINDER")
	path := "/instances/" + row.ID
	f.call("POST", path+"/lifecycle/transitions", lifecycleTransitionBody(lifecycleSubmitMove, ""), "", 204)
	list := func() []recordApproval {
		return mutationDecode[struct{ Data []recordApproval }](t, f.call("GET", path+"/approvals", nil, "", 200)).Data
	}
	tasks := list()
	if len(tasks) != 2 || !tasks[0].CanRemind || !tasks[1].CanRemind {
		t.Fatalf("submitter cannot remind pending tasks: %+v", tasks)
	}
	task := tasks[0]
	endpoint := path + "/approvals/" + task.ID + "/remind"
	request := c.ApprovalReminderRequest{IdempotencyKey: c.NewID()}
	f.call("POST", endpoint, request, "", 428)
	f.call("POST", endpoint, request, "old", 412)
	f.p.Subject = task.Assignee
	f.call("POST", endpoint, request, task.ETag, 404)
	f.p.Subject = owner
	first := mutationDecode[c.ApprovalReminderResult](t, f.call("POST", endpoint, request, task.ETag, 200))
	replay := mutationDecode[c.ApprovalReminderResult](t, f.call("POST", endpoint, request, task.ETag, 200))
	if first != replay || first.ID == "" || first.At == first.NextAllowedAt {
		t.Fatalf("reminder receipt not stable: %+v %+v", first, replay)
	}
	f.call("POST", endpoint, request, "changed", 409)
	request.IdempotencyKey = c.NewID()
	limited := f.call("POST", endpoint, request, task.ETag, 429)
	if limited.Header().Get("Retry-After") == "" {
		t.Fatal("cooldown response has no retry time")
	}
	for _, item := range list() {
		if item.ID == task.ID && (item.CanRemind || item.RemindAfter == nil) {
			t.Fatal("cooldown absent from approval list")
		}
	}
	// Notification read and idempotent mark-read reuse the existing authorized inbox.
	inbox := func(method, suffix string, status int) c.RecordNoticePage {
		r := httptest.NewRequest(method, "/data/inbox/notifications"+suffix, nil)
		w := httptest.NewRecorder()
		f.handler.ServeHTTP(w, r.WithContext(platform.WithPrincipal(r.Context(), f.p)))
		if w.Code != status {
			t.Fatalf("inbox %s: %d want %d", method, w.Code, status)
		}
		if method == "GET" {
			return mutationDecode[c.RecordNoticePage](t, w)
		}
		return c.RecordNoticePage{}
	}
	f.p.Subject = task.Assignee
	found := 0
	for _, notice := range inbox("GET", "", 200).Data {
		if notice.Kind == approvalReminderNoticeKind && notice.ID == first.ID {
			found++
		}
	}
	if found != 1 {
		t.Fatal("receipt replay duplicated or lost reminder")
	}
	mark := "/approval_reminder/" + row.SchemaID + "/" + row.ID + "/" + first.ID
	inbox("PUT", mark, 204)
	inbox("PUT", mark, 204)
	f.policy["instance.read"] = c.Decision{Allow: false}
	if len(inbox("GET", "", 200).Data) != 0 {
		t.Fatal("revoked recipient sees reminders")
	}
	inbox("PUT", mark, 403)
	delete(f.policy, "instance.read")
	f.p.Subject = owner
	// A failed notification insert rolls back the durable cooldown and receipt.
	if _, err := f.engine.DB().Exec("UPDATE af_data_approval_reminders SET created_at=DATE_SUB(created_at,INTERVAL 6 MINUTE) WHERE tenant_id=?", f.p.TenantID); err != nil {
		t.Fatal(err)
	}
	trigger := physical("reminder_fail_", c.NewID())
	if _, err := f.engine.DB().Exec("CREATE TRIGGER " + quote(trigger) + " BEFORE INSERT ON af_data_record_notices FOR EACH ROW BEGIN IF NEW.tenant_id='" + f.p.TenantID + "' AND NEW.kind='approval_reminder' THEN SIGNAL SQLSTATE '45000' SET MESSAGE_TEXT='injected reminder failure'; END IF; END"); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _, _ = f.engine.DB().Exec("DROP TRIGGER IF EXISTS " + quote(trigger)) })
	f.call("POST", endpoint, request, task.ETag, 500)
	if _, err := f.engine.DB().Exec("DROP TRIGGER " + quote(trigger)); err != nil {
		t.Fatal(err)
	}
	members = nil
	f.call("POST", endpoint, request, task.ETag, 403)
	members = []string{a, b}
	f.policy["instance.patch"] = c.Decision{Allow: false}
	f.call("POST", endpoint, request, task.ETag, 403)
	delete(f.policy, "instance.patch")
	// Concurrent distinct requests share one persisted cooldown.
	statuses := make(chan int, 2)
	p := f.p
	for range 2 {
		go func() {
			body, _ := json.Marshal(c.ApprovalReminderRequest{IdempotencyKey: c.NewID()})
			r := httptest.NewRequest("POST", "/data/schemas/"+row.SchemaID+endpoint, bytes.NewReader(body))
			r.Header.Set("If-Match", strconv.Quote(task.ETag))
			w := httptest.NewRecorder()
			f.handler.ServeHTTP(w, r.WithContext(platform.WithPrincipal(r.Context(), p)))
			statuses <- w.Code
		}()
	}
	counts := map[int]int{}
	for range 2 {
		counts[<-statuses]++
	}
	if counts[200] != 1 || counts[429] != 1 {
		t.Fatalf("concurrent reminders: %v", counts)
	}
	f.p.Subject = task.Assignee
	f.call("PUT", path+"/approvals/"+task.ID, map[string]string{"decision": "approve"}, "", 204)
	f.p.Subject = owner
	f.call("POST", endpoint, c.ApprovalReminderRequest{IdempotencyKey: c.NewID()}, task.ETag, 409)
	f.call("DELETE", path, nil, row.ETag, 204)
	var remaining int
	if err := f.engine.DB().QueryRow("SELECT COUNT(*) FROM af_data_approval_reminders WHERE tenant_id=?", f.p.TenantID).Scan(&remaining); err != nil || remaining != 0 {
		t.Fatal("deleted record retains reminder receipts")
	}
}

func TestMySQLFixedStageApprovalReminder(t *testing.T) {
	assignee := c.NewID()
	f := newMutationFixture(t, func(d *c.Definition) {
		l := lifecycleDeclaration()
		back := c.NewID()
		l.Transitions = append(l.Transitions, c.LifecycleTransition{ID: back, Name: "退回", From: lifecycleReviewStage, To: lifecycleDraftStage})
		l.Stages[1].Approval = &c.LifecycleApproval{Assignee: assignee, ApproveTransitionID: lifecycleFinishMove, ReturnTransitionID: back}
		d.Schema.Lifecycle = l
	})
	row := f.create("FIXED-REMINDER")
	path := "/instances/" + row.ID
	f.call("POST", path+"/lifecycle/transitions", lifecycleTransitionBody(lifecycleSubmitMove, ""), "", 204)
	task := f.lifecycle(row.ID, 200).Approvals[0]
	f.call("POST", path+"/approvals/"+task.ID+"/remind", c.ApprovalReminderRequest{IdempotencyKey: c.NewID()}, task.ETag, 200)
}
