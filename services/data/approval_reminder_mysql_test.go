package data

import (
	"net/http/httptest"
	"strconv"
	"testing"
	"time"

	c "github.com/wuhy80/AgentForge-Ontology/contracts"
	"github.com/wuhy80/AgentForge-Ontology/libs/platform"
)

// Move fixture deadlines relative to the same database clock as the worker.
func reminderTestNow(t *testing.T, f *mutationFixture) time.Time {
	t.Helper()
	var now time.Time
	if err := f.engine.DB().QueryRowContext(t.Context(), "SELECT "+f.core.platformNow()).Scan(&now); err != nil {
		t.Fatal(err)
	}
	return now.UTC()
}

func elapseReminderCooldown(t *testing.T, f *mutationFixture, approvalID string) {
	t.Helper()
	const update = "UPDATE af_data_approval_reminders SET created_at=? WHERE tenant_id=? AND approval_id=?"
	at := reminderTestNow(t, f).Add(-6 * time.Minute)
	result, err := f.engine.DB().ExecContext(t.Context(), f.core.managedSQL(update), at, f.p.TenantID, approvalID)
	if err != nil {
		t.Fatal(err)
	}
	if n, err := result.RowsAffected(); err != nil || n != 1 {
		t.Fatal("expected one reminder receipt to move outside the cooldown")
	}
}

func checkReminderDeliveries(t *testing.T, f *mutationFixture, want int) {
	t.Helper()
	const query = `SELECT (SELECT COUNT(*) FROM af_data_approval_reminders WHERE tenant_id=?),
		(SELECT COUNT(*) FROM af_data_record_notices WHERE tenant_id=? AND kind=?)`
	var receipts, notices int
	if err := f.engine.DB().QueryRowContext(t.Context(), f.core.managedSQL(query),
		f.p.TenantID, f.p.TenantID, approvalReminderNoticeKind).Scan(&receipts, &notices); err != nil {
		t.Fatal(err)
	}
	if receipts != want || notices != want {
		t.Fatalf("reminder receipts=%d notices=%d, want %d each", receipts, notices, want)
	}
}

func TestMySQLApprovalReminderReceiptCooldownAndPermissions(t *testing.T) {
	testApprovalReminderReceiptCooldownAndPermissions(t, "mysql")
}

func TestPostgreSQLApprovalReminderReceiptCooldownAndPermissions(t *testing.T) {
	testApprovalReminderReceiptCooldownAndPermissions(t, "postgresql")
}

func testApprovalReminderReceiptCooldownAndPermissions(t *testing.T, driver string) {
	a, b, role := c.NewID(), c.NewID(), c.NewID()
	f := newStageApprovalFixture(t, driver, c.LifecycleApproval{AssigneeRoleID: role, Mode: "all"})
	setMembers := f.mockApprovalCandidates(a, b)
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
	if first != replay || first.ID == "" || first.ApprovalID != task.ID {
		t.Fatalf("reminder receipt not stable: %+v %+v", first, replay)
	}
	at, err := time.Parse(time.RFC3339Nano, first.At)
	if err != nil {
		t.Fatal(err)
	}
	next, err := time.Parse(time.RFC3339Nano, first.NextAllowedAt)
	if err != nil || next.Sub(at) != 5*time.Minute {
		t.Fatal("invalid reminder cooldown deadline")
	}
	// A receipt is replayable only while the submitter still has record access.
	f.policy["instance.patch"] = c.Decision{Allow: false}
	f.call("POST", endpoint, request, task.ETag, 403)
	delete(f.policy, "instance.patch")
	if restored := mutationDecode[c.ApprovalReminderResult](t, f.call("POST", endpoint, request, task.ETag, 200)); restored != first {
		t.Fatal("restoring access changed the reminder receipt")
	}
	checkReminderDeliveries(t, f, 1)
	f.call("POST", endpoint, request, "changed", 409)
	request.IdempotencyKey = c.NewID()
	limited := f.call("POST", endpoint, request, task.ETag, 429)
	if retry, err := strconv.Atoi(limited.Header().Get("Retry-After")); err != nil || retry < 1 || retry > 300 {
		t.Fatal("invalid cooldown retry time")
	}
	cooling := false
	for _, item := range list() {
		if item.ID == task.ID {
			cooling = !item.CanRemind && item.RemindAfter != nil && item.RemindAfter.Equal(next)
		} else if !item.CanRemind || item.RemindAfter != nil {
			t.Fatal("reminder cooldown leaked to another seat")
		}
	}
	if !cooling {
		t.Fatal("cooldown absent or incorrect in approval list")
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
	elapseReminderCooldown(t, f, task.ID)
	restore := f.failApprovalInserts("af_data_record_notices")
	f.call("POST", endpoint, request, task.ETag, 500)
	restore()
	checkReminderDeliveries(t, f, 1)
	setMembers()
	f.call("POST", endpoint, request, task.ETag, 403)
	setMembers(a, b)
	f.policy["instance.patch"] = c.Decision{Allow: false}
	f.call("POST", endpoint, request, task.ETag, 403)
	delete(f.policy, "instance.patch")
	// Concurrent distinct requests share one persisted cooldown.
	remind := func() approvalAttempt {
		return approvalAttempt{owner, "POST", endpoint, task.ETag, c.ApprovalReminderRequest{IdempotencyKey: c.NewID()}}
	}
	accepted, rejected := raceStageApprovals(f, remind(), remind())
	if accepted.Code != 200 || rejected.Code != 429 {
		t.Fatalf("concurrent reminders: %d and %d", accepted.Code, rejected.Code)
	}
	checkReminderDeliveries(t, f, 2)
	f.p.Subject = task.Assignee
	f.call("PUT", path+"/approvals/"+task.ID, map[string]string{"decision": "approve"}, "", 204)
	f.p.Subject = owner
	f.call("POST", endpoint, c.ApprovalReminderRequest{IdempotencyKey: c.NewID()}, task.ETag, 409)
	f.call("DELETE", path, nil, row.ETag, 204)
	checkReminderDeliveries(t, f, 0)
}

func TestMySQLFixedStageApprovalReminder(t *testing.T) {
	testFixedStageApprovalReminder(t, "mysql")
}

func TestPostgreSQLFixedStageApprovalReminder(t *testing.T) {
	testFixedStageApprovalReminder(t, "postgresql")
}

func testFixedStageApprovalReminder(t *testing.T, driver string) {
	f := newStageApprovalFixture(t, driver, c.LifecycleApproval{Assignee: c.NewID()})
	row := f.create("FIXED-REMINDER")
	path := "/instances/" + row.ID
	f.call("POST", path+"/lifecycle/transitions", lifecycleTransitionBody(lifecycleSubmitMove, ""), "", 204)
	task := f.approvalTask(row.ID)
	f.call("POST", path+"/approvals/"+task.ID+"/remind", c.ApprovalReminderRequest{IdempotencyKey: c.NewID()}, task.ETag, 200)
	checkReminderDeliveries(t, f, 1)
}
