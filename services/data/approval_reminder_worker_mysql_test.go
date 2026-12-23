package data

import (
	"os"
	"testing"
	"time"

	c "github.com/wuhy80/AgentForge-Ontology/contracts"
)

func autoReminderFixture(t *testing.T, driver string, limit int) (*mutationFixture, c.Instance, string, string) {
	t.Helper()
	if os.Getenv("DATA_TEST_APPROVAL_REMINDER") != "1" {
		t.Skip("requires a disposable platform with no other reminder jobs")
	}
	assignee := c.NewID()
	f := newStageApprovalFixture(t, driver, c.LifecycleApproval{
		Assignee: assignee, ReminderAfterMinutes: 5, ReminderEveryMinutes: 5, ReminderLimit: limit,
	})
	row := f.create("AUTO")
	f.call("POST", "/instances/"+row.ID+"/lifecycle/transitions", lifecycleTransitionBody(lifecycleSubmitMove, ""), "", 204)
	task := f.approvalTask(row.ID)
	return f, row, task.ID, assignee
}

func dueAutoReminder(t *testing.T, f *mutationFixture, id string) {
	t.Helper()
	const update = "UPDATE af_data_approval_reminder_jobs SET next_at=? WHERE tenant_id=? AND approval_id=?"
	at := reminderTestNow(t, f).Add(-time.Second)
	result, err := f.engine.DB().ExecContext(t.Context(), f.core.managedSQL(update), at, f.p.TenantID, id)
	if err != nil {
		t.Fatal(err)
	}
	if n, err := result.RowsAffected(); err != nil || n != 1 {
		t.Fatal("expected a single automatic reminder job")
	}
}

type reminderJobSnapshot struct {
	state, failure, key string
	sent                int
	revision            int64
	next                time.Time
}

func readReminderJob(t *testing.T, f *mutationFixture, id string) reminderJobSnapshot {
	t.Helper()
	const query = `SELECT state,last_failure,request_key,sent,revision,next_at
		FROM af_data_approval_reminder_jobs WHERE tenant_id=? AND approval_id=?`
	var job reminderJobSnapshot
	if err := f.engine.DB().QueryRowContext(t.Context(), f.core.managedSQL(query), f.p.TenantID, id).
		Scan(&job.state, &job.failure, &job.key, &job.sent, &job.revision, &job.next); err != nil {
		t.Fatal(err)
	}
	return job
}

func runReminderBatch(t *testing.T, worker *handler) {
	t.Helper()
	if err := worker.autoApprovalReminderBatch(t.Context()); err != nil {
		t.Fatal(err)
	}
}

func TestMySQLAutoApprovalReminderConcurrentLimitAndFrozenPlan(t *testing.T) {
	testAutoApprovalReminderConcurrentLimitAndFrozenPlan(t, "mysql")
}

func TestPostgreSQLAutoApprovalReminderConcurrentLimitAndFrozenPlan(t *testing.T) {
	testAutoApprovalReminderConcurrentLimitAndFrozenPlan(t, "postgresql")
}

func testAutoApprovalReminderConcurrentLimitAndFrozenPlan(t *testing.T, driver string) {
	f, _, id, _ := autoReminderFixture(t, driver, 2)
	runReminderBatch(t, f.core)
	if job := readReminderJob(t, f, id); job.sent != 0 || !job.next.After(reminderTestNow(t, f)) {
		t.Fatal("reminder sent before deadline")
	}
	// A publication may alter future plans; the current task keeps its limit.
	f.current.Definition.Schema.Lifecycle.Stages[1].Approval.ReminderLimit = 20
	dueAutoReminder(t, f, id)
	other := &handler{cfg: f.core.cfg, client: f.core.client}
	ctx := t.Context()
	done := make(chan error, 2)
	for _, worker := range []*handler{f.core, other} {
		go func() { done <- worker.autoApprovalReminderBatch(ctx) }()
	}
	for range 2 {
		if err := <-done; err != nil {
			t.Error(err)
		}
	}
	first := readReminderJob(t, f, id)
	if first.state != "active" || first.sent != 1 || first.failure != "" {
		t.Fatalf("unexpected concurrent delivery: %s %d %s", first.state, first.sent, first.failure)
	}
	checkReminderDeliveries(t, f, 1)
	dueAutoReminder(t, f, id)
	runReminderBatch(t, other)
	if job := readReminderJob(t, f, id); job.sent != 1 || job.key != first.key || job.failure != "" || !job.next.After(reminderTestNow(t, f)) {
		t.Fatal("cooldown did not defer the next automatic reminder")
	}
	checkReminderDeliveries(t, f, 1)
	elapseReminderCooldown(t, f, id)
	dueAutoReminder(t, f, id)
	runReminderBatch(t, other)
	if job := readReminderJob(t, f, id); job.state != "completed" || job.sent != 2 {
		t.Fatalf("frozen limit lost: %s %d", job.state, job.sent)
	}
	checkReminderDeliveries(t, f, 2)
}

func TestMySQLAutoApprovalReminderFailureStopAndDelegate(t *testing.T) {
	testAutoApprovalReminderFailureStopAndDelegate(t, "mysql")
}

func TestPostgreSQLAutoApprovalReminderFailureStopAndDelegate(t *testing.T) {
	testAutoApprovalReminderFailureStopAndDelegate(t, "postgresql")
}

func testAutoApprovalReminderFailureStopAndDelegate(t *testing.T, driver string) {
	f, row, id, assignee := autoReminderFixture(t, driver, 3)
	submitter := f.p.Subject
	dueAutoReminder(t, f, id)
	initial := readReminderJob(t, f, id)
	f.policy["instance.read"] = c.Decision{Allow: false}
	before := reminderTestNow(t, f)
	runReminderBatch(t, f.core)
	after := reminderTestNow(t, f)
	denied := readReminderJob(t, f, id)
	if denied.state != "active" || denied.sent != 0 || denied.failure != "authorization_denied" || denied.key != initial.key {
		t.Fatalf("revocation delivery: %s %d %s", denied.state, denied.sent, denied.failure)
	}
	if denied.next.Before(before.Add(5*time.Minute)) || denied.next.After(after.Add(5*time.Minute)) {
		t.Fatal("authorization retry was not scheduled five minutes from the database clock")
	}
	checkReminderDeliveries(t, f, 0)
	delete(f.policy, "instance.read")
	// Restoring access must not bypass the persisted retry deadline.
	runReminderBatch(t, f.core)
	if job := readReminderJob(t, f, id); job.revision != denied.revision || !job.next.Equal(denied.next) {
		t.Fatal("worker retried before the scheduled time")
	}
	checkReminderDeliveries(t, f, 0)
	list := mutationDecode[struct{ Data []recordApproval }](t, f.call("GET", "/instances/"+row.ID+"/approvals", nil, "", 200)).Data
	if len(list) != 1 || list[0].ID != id || list[0].AutoReminder == nil {
		t.Fatal("approval list omitted the deferred reminder")
	}
	plan := list[0].AutoReminder
	next, err := time.Parse(time.RFC3339Nano, plan.NextAt)
	if err != nil || !next.Equal(denied.next) || plan.Status != "active" || !plan.CanStop ||
		plan.Sent != 0 || plan.Limit != 3 || plan.FailureCode != denied.failure {
		t.Fatal("approval list did not reflect the deferred reminder")
	}
	delegate := c.NewID()
	f.p.Subject = assignee
	task := f.approvalTask(row.ID)
	f.call("POST", "/instances/"+row.ID+"/approvals/"+id+"/delegations", c.ApprovalDelegationRequest{
		Operation: "grant", DelegateID: delegate, ExpiresAt: reminderTestNow(t, f).Add(time.Hour).Format(time.RFC3339),
		Note: "代办", IdempotencyKey: c.NewID(),
	}, task.ETag, 200)
	f.p.Subject = submitter
	dueAutoReminder(t, f, id)
	runReminderBatch(t, f.core)
	if job := readReminderJob(t, f, id); job.state != "active" || job.sent != 1 || job.failure != "" || job.key == denied.key {
		t.Fatal("successful retry did not advance the plan and clear its failure")
	}
	checkReminderDeliveries(t, f, 1)
	const delivered = `SELECT r.assignee,n.subject_id FROM af_data_approval_reminders r
		JOIN af_data_record_notices n ON n.tenant_id=r.tenant_id AND n.schema_id=r.schema_id
			AND n.entity_id=r.entity_id AND n.id=r.notice_id AND n.kind=?
		WHERE r.tenant_id=? AND r.approval_id=? AND r.id=?`
	var recipient, notified string
	if err := f.engine.DB().QueryRowContext(t.Context(), f.core.managedSQL(delivered),
		approvalReminderNoticeKind, f.p.TenantID, id, denied.key).Scan(&recipient, &notified); err != nil {
		t.Fatal(err)
	}
	if recipient != delegate || notified != delegate {
		t.Fatal("retry did not reach the current delegate")
	}
	view := f.approvalTask(row.ID)
	path := "/instances/" + row.ID + "/approvals/" + id + "/reminders/stop"
	f.p.Subject = assignee
	f.call("POST", path, nil, view.ETag, 404)
	f.p.Subject = submitter
	f.call("POST", path, nil, "old", 412)
	f.call("POST", path, nil, view.ETag, 204)
	f.call("POST", path, nil, view.ETag, 204)
	dueAutoReminder(t, f, id)
	runReminderBatch(t, f.core)
	if job := readReminderJob(t, f, id); job.state != "stopped" || job.sent != 1 {
		t.Fatalf("stopped job delivered: %s %d", job.state, job.sent)
	}
	checkReminderDeliveries(t, f, 1)
	// Expiry must work both inside the delivery transaction and after denied access.
	const expire = `UPDATE af_data_approval_reminder_jobs SET state='active',ends_at=?,next_at=?,last_failure=''
		WHERE tenant_id=? AND approval_id=?`
	for _, revoked := range []bool{false, true} {
		if revoked {
			f.policy["instance.read"] = c.Decision{Allow: false}
		}
		past := reminderTestNow(t, f).Add(-time.Second)
		if _, err := f.engine.DB().ExecContext(t.Context(), f.core.managedSQL(expire), past, past, f.p.TenantID, id); err != nil {
			t.Fatal(err)
		}
		runReminderBatch(t, f.core)
		job := readReminderJob(t, f, id)
		if job.state != "expired" || job.sent != 1 || (!revoked && job.failure != "") {
			t.Fatalf("expiry with access revoked=%t: %s %d %s", revoked, job.state, job.sent, job.failure)
		}
		checkReminderDeliveries(t, f, 1)
	}
}

func TestMySQLAutoApprovalReminderAnySignFinishesRemainingJobs(t *testing.T) {
	testAutoApprovalReminderAnySignFinishesRemainingJobs(t, "mysql")
}

func TestPostgreSQLAutoApprovalReminderAnySignFinishesRemainingJobs(t *testing.T) {
	testAutoApprovalReminderAnySignFinishesRemainingJobs(t, "postgresql")
}

func testAutoApprovalReminderAnySignFinishesRemainingJobs(t *testing.T, driver string) {
	a, b, role := c.NewID(), c.NewID(), c.NewID()
	f := newStageApprovalFixture(t, driver, c.LifecycleApproval{
		AssigneeRoleID: role, Mode: "any", ReminderAfterMinutes: 5, ReminderEveryMinutes: 5, ReminderLimit: 3,
	})
	f.mockApprovalCandidates(a, b)
	row := f.create("AUTO-ANY")
	path := "/instances/" + row.ID
	f.call("POST", path+"/lifecycle/transitions", lifecycleTransitionBody(lifecycleSubmitMove, ""), "", 204)
	f.p.Subject = a
	task := f.approvalTask(row.ID)
	f.call("PUT", path+"/approvals/"+task.ID, map[string]string{"decision": "approve"}, task.ETag, 204)
	var count int
	const completed = "SELECT COUNT(*) FROM af_data_approval_reminder_jobs WHERE " + commentScope + " AND state='completed'"
	if err := f.engine.DB().QueryRowContext(t.Context(), f.core.managedSQL(completed), f.p.TenantID, row.SchemaID, row.ID).Scan(&count); err != nil {
		t.Fatal(err)
	}
	if count != 2 {
		t.Fatal("cancelled seats retained automatic reminders")
	}
	checkReminderDeliveries(t, f, 0)
}

func TestMySQLAutoApprovalReminderAtomicFailureAndCompletedTask(t *testing.T) {
	testAutoApprovalReminderAtomicFailureAndCompletedTask(t, "mysql")
}

func TestPostgreSQLAutoApprovalReminderAtomicFailureAndCompletedTask(t *testing.T) {
	testAutoApprovalReminderAtomicFailureAndCompletedTask(t, "postgresql")
}

func testAutoApprovalReminderAtomicFailureAndCompletedTask(t *testing.T, driver string) {
	f, row, id, assignee := autoReminderFixture(t, driver, 3)
	dueAutoReminder(t, f, id)
	restore := f.failApprovalInserts("af_data_record_notices")
	runReminderBatch(t, f.core)
	restore()
	if job := readReminderJob(t, f, id); job.state != "active" || job.sent != 0 || job.failure != "delivery_failed" {
		t.Fatal("failed notification consumed an attempt")
	}
	checkReminderDeliveries(t, f, 0)
	f.p.Subject = assignee
	task := f.approvalTask(row.ID)
	f.call("PUT", "/instances/"+row.ID+"/approvals/"+task.ID, map[string]string{"decision": "approve"}, task.ETag, 204)
	if job := readReminderJob(t, f, id); job.state != "completed" || job.sent != 0 {
		t.Fatal("resolved task kept automatic reminders")
	}
	f.call("DELETE", "/instances/"+row.ID, nil, row.ETag, 204)
	const remaining = "SELECT COUNT(*) FROM af_data_approval_reminder_jobs WHERE tenant_id=?"
	var count int
	if err := f.engine.DB().QueryRowContext(t.Context(), f.core.managedSQL(remaining), f.p.TenantID).Scan(&count); err != nil {
		t.Fatal(err)
	}
	if count != 0 {
		t.Fatal("deleted record retained reminder job")
	}
}
