package data

import (
	"context"
	"testing"
	"time"

	c "github.com/wuhy80/AgentForge-Ontology/contracts"
)

func autoReminderFixture(t *testing.T, limit int) (*mutationFixture, c.Instance, string, string) {
	t.Helper()
	assignee := c.NewID()
	f := newMutationFixture(t, func(d *c.Definition) {
		l := lifecycleDeclaration()
		back := c.NewID()
		l.Transitions = append(l.Transitions, c.LifecycleTransition{ID: back, Name: "退回", From: lifecycleReviewStage, To: lifecycleDraftStage})
		l.Stages[1].Approval = &c.LifecycleApproval{Assignee: assignee, ApproveTransitionID: lifecycleFinishMove, ReturnTransitionID: back, ReminderAfterMinutes: 5, ReminderEveryMinutes: 5, ReminderLimit: limit}
		d.Schema.Lifecycle = l
	})
	row := f.create("AUTO")
	f.call("POST", "/instances/"+row.ID+"/lifecycle/transitions", lifecycleTransitionBody(lifecycleSubmitMove, ""), "", 204)
	task := f.lifecycle(row.ID, 200).Approvals[0]
	return f, row, task.ID, assignee
}

func dueAutoReminder(t *testing.T, f *mutationFixture) {
	t.Helper()
	if _, err := f.engine.DB().Exec("UPDATE af_data_approval_reminder_jobs SET next_at=UTC_TIMESTAMP(6)-INTERVAL 1 SECOND WHERE tenant_id=?", f.p.TenantID); err != nil {
		t.Fatal(err)
	}
}
func autoReminderCounts(t *testing.T, f *mutationFixture) (state string, sent int, failure string) {
	t.Helper()
	if err := f.engine.DB().QueryRow("SELECT state,sent,last_failure FROM af_data_approval_reminder_jobs WHERE tenant_id=?", f.p.TenantID).Scan(&state, &sent, &failure); err != nil {
		t.Fatal(err)
	}
	return
}

func TestMySQLAutoApprovalReminderConcurrentLimitAndFrozenPlan(t *testing.T) {
	f, _, id, _ := autoReminderFixture(t, 2)
	if err := f.core.autoApprovalReminderBatch(context.Background()); err != nil {
		t.Fatal(err)
	}
	if _, sent, _ := autoReminderCounts(t, f); sent != 0 {
		t.Fatal("reminder sent before deadline")
	}
	// A publication may alter future plans; the current task keeps its limit.
	f.current.Definition.Schema.Lifecycle.Stages[1].Approval.ReminderLimit = 20
	dueAutoReminder(t, f)
	other := &handler{cfg: f.core.cfg, client: f.core.client}
	done := make(chan error, 2)
	for _, worker := range []*handler{f.core, other} {
		go func() { done <- worker.autoApprovalReminderBatch(context.Background()) }()
	}
	for range 2 {
		if err := <-done; err != nil {
			t.Fatal(err)
		}
	}
	if state, sent, _ := autoReminderCounts(t, f); state != "active" || sent != 1 {
		t.Fatalf("duplicate auto reminder: %s %d", state, sent)
	}
	dueAutoReminder(t, f)
	if err := other.autoApprovalReminderBatch(context.Background()); err != nil {
		t.Fatal(err)
	}
	if _, sent, _ := autoReminderCounts(t, f); sent != 1 {
		t.Fatal("manual/automatic cooldown bypassed")
	}
	if _, err := f.engine.DB().Exec("UPDATE af_data_approval_reminders SET created_at=created_at-INTERVAL 6 MINUTE WHERE tenant_id=? AND approval_id=?", f.p.TenantID, id); err != nil {
		t.Fatal(err)
	}
	dueAutoReminder(t, f)
	if err := other.autoApprovalReminderBatch(context.Background()); err != nil {
		t.Fatal(err)
	}
	if state, sent, _ := autoReminderCounts(t, f); state != "completed" || sent != 2 {
		t.Fatalf("frozen limit lost: %s %d", state, sent)
	}
	var count int
	if err := f.engine.DB().QueryRow("SELECT COUNT(*) FROM af_data_approval_reminders WHERE tenant_id=?", f.p.TenantID).Scan(&count); err != nil || count != 2 {
		t.Fatal("automatic receipt count incorrect")
	}
}

func TestMySQLAutoApprovalReminderFailureStopAndDelegate(t *testing.T) {
	f, row, id, assignee := autoReminderFixture(t, 3)
	submitter := f.p.Subject
	dueAutoReminder(t, f)
	f.policy["instance.read"] = c.Decision{Allow: false}
	if err := f.core.autoApprovalReminderBatch(context.Background()); err != nil {
		t.Fatal(err)
	}
	if state, sent, failure := autoReminderCounts(t, f); state != "active" || sent != 0 || failure != "authorization_denied" {
		t.Fatalf("revocation delivery: %s %d %s", state, sent, failure)
	}
	delete(f.policy, "instance.read")
	delegate := c.NewID()
	f.p.Subject = assignee
	task := f.lifecycle(row.ID, 200).Approvals[0]
	f.call("POST", "/instances/"+row.ID+"/approvals/"+id+"/delegations", c.ApprovalDelegationRequest{Operation: "grant", DelegateID: delegate, ExpiresAt: time.Now().UTC().Add(time.Hour).Format(time.RFC3339), Note: "代办", IdempotencyKey: c.NewID()}, task.ETag, 200)
	f.p.Subject = submitter
	dueAutoReminder(t, f)
	if err := f.core.autoApprovalReminderBatch(context.Background()); err != nil {
		t.Fatal(err)
	}
	var recipient string
	if err := f.engine.DB().QueryRow("SELECT assignee FROM af_data_approval_reminders WHERE tenant_id=?", f.p.TenantID).Scan(&recipient); err != nil || recipient != delegate {
		t.Fatal("active delegate not reminded")
	}
	view := f.lifecycle(row.ID, 200).Approvals[0]
	path := "/instances/" + row.ID + "/approvals/" + id + "/reminders/stop"
	f.p.Subject = assignee
	f.call("POST", path, nil, view.ETag, 404)
	f.p.Subject = submitter
	f.call("POST", path, nil, "old", 412)
	f.call("POST", path, nil, view.ETag, 204)
	f.call("POST", path, nil, view.ETag, 204)
	dueAutoReminder(t, f)
	if err := f.core.autoApprovalReminderBatch(context.Background()); err != nil {
		t.Fatal(err)
	}
	if state, sent, _ := autoReminderCounts(t, f); state != "stopped" || sent != 1 {
		t.Fatalf("stopped job delivered: %s %d", state, sent)
	}
	// Even without access to the target, the retry envelope expires and stops.
	if _, err := f.engine.DB().Exec("UPDATE af_data_approval_reminder_jobs SET state='active',ends_at=UTC_TIMESTAMP(6)-INTERVAL 1 SECOND,next_at=UTC_TIMESTAMP(6)-INTERVAL 1 SECOND WHERE tenant_id=?", f.p.TenantID); err != nil {
		t.Fatal(err)
	}
	f.policy["instance.read"] = c.Decision{Allow: false}
	if err := f.core.autoApprovalReminderBatch(context.Background()); err != nil {
		t.Fatal(err)
	}
	if state, sent, _ := autoReminderCounts(t, f); state != "expired" || sent != 1 {
		t.Fatal("expired authorization retry continued")
	}
}

func TestMySQLAutoApprovalReminderAnySignFinishesRemainingJobs(t *testing.T) {
	a, b, role := c.NewID(), c.NewID(), c.NewID()
	f := newMutationFixture(t, func(d *c.Definition) {
		l := lifecycleDeclaration()
		back := c.NewID()
		l.Transitions = append(l.Transitions, c.LifecycleTransition{ID: back, Name: "退回", From: lifecycleReviewStage, To: lifecycleDraftStage})
		l.Stages[1].Approval = &c.LifecycleApproval{AssigneeRoleID: role, Mode: "any", ApproveTransitionID: lifecycleFinishMove, ReturnTransitionID: back, ReminderAfterMinutes: 5, ReminderEveryMinutes: 5, ReminderLimit: 3}
		d.Schema.Lifecycle = l
	})
	f.approvalCandidates = func(c.ApprovalCandidateRequest) (c.ApprovalCandidates, int) {
		return c.ApprovalCandidates{UserIDs: []string{a, b}, State: "stable"}, 200
	}
	row := f.create("AUTO-ANY")
	path := "/instances/" + row.ID
	f.call("POST", path+"/lifecycle/transitions", lifecycleTransitionBody(lifecycleSubmitMove, ""), "", 204)
	f.p.Subject = a
	task := f.lifecycle(row.ID, 200).Approvals[0]
	f.call("PUT", path+"/approvals/"+task.ID, map[string]string{"decision": "approve"}, task.ETag, 204)
	var count int
	if err := f.engine.DB().QueryRow("SELECT COUNT(*) FROM af_data_approval_reminder_jobs WHERE tenant_id=? AND state='completed'", f.p.TenantID).Scan(&count); err != nil || count != 2 {
		t.Fatal("cancelled seats retained automatic reminders")
	}
}

func TestMySQLAutoApprovalReminderAtomicFailureAndCompletedTask(t *testing.T) {
	f, row, _, assignee := autoReminderFixture(t, 3)
	dueAutoReminder(t, f)
	trigger := physical("auto_notice_fail_", c.NewID())
	if _, err := f.engine.DB().Exec("CREATE TRIGGER " + quote(trigger) + " BEFORE INSERT ON af_data_record_notices FOR EACH ROW BEGIN IF NEW.tenant_id='" + f.p.TenantID + "' AND NEW.kind='approval_reminder' THEN SIGNAL SQLSTATE '45000' SET MESSAGE_TEXT='injected reminder failure'; END IF; END"); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _, _ = f.engine.DB().Exec("DROP TRIGGER IF EXISTS " + quote(trigger)) })
	if err := f.core.autoApprovalReminderBatch(context.Background()); err != nil {
		t.Fatal(err)
	}
	if _, sent, failure := autoReminderCounts(t, f); sent != 0 || failure != "delivery_failed" {
		t.Fatal("failed notification consumed an attempt")
	}
	var count int
	if err := f.engine.DB().QueryRow("SELECT COUNT(*) FROM af_data_approval_reminders WHERE tenant_id=?", f.p.TenantID).Scan(&count); err != nil || count != 0 {
		t.Fatal("failed delivery retained receipt")
	}
	if _, err := f.engine.DB().Exec("DROP TRIGGER " + quote(trigger)); err != nil {
		t.Fatal(err)
	}
	f.p.Subject = assignee
	task := f.lifecycle(row.ID, 200).Approvals[0]
	f.call("PUT", "/instances/"+row.ID+"/approvals/"+task.ID, map[string]string{"decision": "approve"}, task.ETag, 204)
	if state, _, _ := autoReminderCounts(t, f); state != "completed" {
		t.Fatal("resolved task kept automatic reminders")
	}
	f.call("DELETE", "/instances/"+row.ID, nil, row.ETag, 204)
	if err := f.engine.DB().QueryRow("SELECT COUNT(*) FROM af_data_approval_reminder_jobs WHERE tenant_id=?", f.p.TenantID).Scan(&count); err != nil || count != 0 {
		t.Fatal("deleted record retained reminder job")
	}
}
