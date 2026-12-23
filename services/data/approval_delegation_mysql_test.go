package data

import (
	"context"
	"sync/atomic"
	"testing"
	"time"

	c "github.com/wuhy80/AgentForge-Ontology/contracts"
)

func TestMySQLApprovalDelegationVotesAndRevocation(t *testing.T) {
	testApprovalDelegationVotesAndRevocation(t, "mysql")
}

func TestPostgreSQLApprovalDelegationVotesAndRevocation(t *testing.T) {
	testApprovalDelegationVotesAndRevocation(t, "postgresql")
}

func testApprovalDelegationVotesAndRevocation(t *testing.T, driver string) {
	a, b, delegate, role := c.NewID(), c.NewID(), c.NewID(), c.NewID()
	f := newStageApprovalFixture(t, driver, c.LifecycleApproval{AssigneeRoleID: role, Mode: "all"})
	f.mockApprovalCandidates(a, b)
	var revoked atomic.Bool
	cfg := f.core.cfg
	prior := cfg.Authorizer
	cfg.Authorizer = authorizerFunc(func(ctx context.Context, p c.Principal, req c.AuthorizationRequest) (c.Decision, error) {
		if p.Subject == delegate && revoked.Load() {
			return c.Decision{Allow: false}, nil
		}
		return prior.Authorize(ctx, p, req)
	})
	f.handler = NewHandler(cfg)
	owner := f.p.Subject
	row := f.create("DELEGATION")
	path := "/instances/" + row.ID
	f.call("POST", path+"/lifecycle/transitions", lifecycleTransitionBody(lifecycleSubmitMove, ""), "", 204)
	f.p.Subject = a
	task := f.approvalTask(row.ID)
	if !task.CanDelegate {
		t.Fatal("original assignee cannot delegate")
	}
	endpoint := path + "/approvals/" + task.ID + "/delegations"
	input := c.ApprovalDelegationRequest{Operation: "grant", DelegateID: delegate, ExpiresAt: time.Now().UTC().Add(time.Hour).Format(time.RFC3339), Note: "代为核对", IdempotencyKey: c.NewID()}
	f.call("POST", endpoint, input, "", 428)
	bad := input
	bad.DelegateID = b
	f.call("POST", endpoint, bad, task.ETag, 409)
	bad.DelegateID = owner
	f.call("POST", endpoint, bad, task.ETag, 422)
	bad = input
	bad.ExpiresAt = time.Now().UTC().Add(31 * 24 * time.Hour).Format(time.RFC3339)
	f.call("POST", endpoint, bad, task.ETag, 422)
	f.p.Subject = delegate
	f.call("POST", endpoint, input, task.ETag, 404)
	f.p.Subject = a
	first := mutationDecode[c.ApprovalDelegationResult](t, f.call("POST", endpoint, input, task.ETag, 200))
	if replay := mutationDecode[c.ApprovalDelegationResult](t, f.call("POST", endpoint, input, task.ETag, 200)); replay != first {
		t.Fatal("grant replay changed receipt")
	}
	bad = input
	bad.Note = "另一安排"
	f.call("POST", endpoint, bad, task.ETag, 409)
	view := f.approvalTask(row.ID)
	if view.CanDecide || !view.CanRevokeDelegation || view.DelegateID != delegate {
		t.Fatalf("original assignee view: %+v", view)
	}
	f.call("PUT", path+"/approvals/"+task.ID, map[string]string{"decision": "approve"}, first.ETag, 409)
	f.p.Subject = delegate
	view = f.approvalTask(row.ID)
	if !view.CanDecide || view.CanDelegate || !view.RequiresDecisionETag {
		t.Fatalf("delegate view: %+v", view)
	}
	f.call("PUT", path+"/approvals/"+task.ID, map[string]string{"decision": "approve"}, "", 428)
	f.call("PUT", path+"/approvals/"+task.ID, map[string]string{"decision": "approve"}, task.ETag, 412)
	f.p.Subject = a
	revoke := c.ApprovalDelegationRequest{Operation: "revoke", Note: "收回办理", IdempotencyKey: c.NewID()}
	cleared := mutationDecode[c.ApprovalDelegationResult](t, f.call("POST", endpoint, revoke, first.ETag, 200))
	f.p.Subject = delegate
	f.call("PUT", path+"/approvals/"+task.ID, map[string]string{"decision": "approve"}, first.ETag, 404)
	f.p.Subject = a
	input.IdempotencyKey = c.NewID()
	second := mutationDecode[c.ApprovalDelegationResult](t, f.call("POST", endpoint, input, cleared.ETag, 200))
	// Replaying an earlier revoke cannot silently revoke the new delegation.
	f.call("POST", endpoint, revoke, first.ETag, 200)
	f.p.Subject = delegate
	f.call("PUT", path+"/approvals/"+task.ID, map[string]string{"decision": "approve"}, second.ETag, 204)
	f.p.Subject = b
	other := f.approvalTask(row.ID)
	revoked.Store(true)
	f.call("PUT", path+"/approvals/"+other.ID, map[string]string{"decision": "approve"}, other.ETag, 403)
	revoked.Store(false)
	f.call("PUT", path+"/approvals/"+other.ID, map[string]string{"decision": "approve"}, other.ETag, 204)
	f.p.Subject = a
	listed := mutationDecode[struct{ Data []recordApproval }](t, f.call("GET", path+"/approvals", nil, "", 200))
	if len(listed.Data) != 1 || listed.Data[0].DecidedBy != delegate {
		t.Fatalf("actual approver missing: %+v", listed)
	}
	f.p.Subject = delegate
	trace := mutationDecode[struct{ Data []c.ApprovalDelegationEvent }](t, f.call("GET", endpoint, nil, "", 200))
	if len(trace.Data) != 3 {
		t.Fatalf("delegation trace/replay: %+v", trace)
	}
	f.call("DELETE", path, nil, row.ETag, 204)
	var count int
	const remaining = "SELECT COUNT(*) FROM af_data_approval_delegations WHERE tenant_id=?"
	if err := f.engine.DB().QueryRowContext(t.Context(), f.core.managedSQL(remaining), f.p.TenantID).Scan(&count); err != nil || count != 0 {
		t.Fatal("delegation trace not deleted")
	}
}

func TestMySQLApprovalDelegationExpiryAtomicityAndReminder(t *testing.T) {
	testApprovalDelegationExpiryAtomicityAndReminder(t, "mysql")
}

func TestPostgreSQLApprovalDelegationExpiryAtomicityAndReminder(t *testing.T) {
	testApprovalDelegationExpiryAtomicityAndReminder(t, "postgresql")
}

func testApprovalDelegationExpiryAtomicityAndReminder(t *testing.T, driver string) {
	a, delegate := c.NewID(), c.NewID()
	f := newStageApprovalFixture(t, driver, c.LifecycleApproval{Assignee: a})
	submitter := f.p.Subject
	row := f.create("DELEGATE-EXPIRY")
	path := "/instances/" + row.ID
	f.call("POST", path+"/lifecycle/transitions", lifecycleTransitionBody(lifecycleSubmitMove, ""), "", 204)
	f.p.Subject = a
	task := f.approvalTask(row.ID)
	endpoint := path + "/approvals/" + task.ID + "/delegations"
	input := c.ApprovalDelegationRequest{Operation: "grant", DelegateID: delegate, ExpiresAt: time.Now().UTC().Add(time.Hour).Format(time.RFC3339), Note: "委托", IdempotencyKey: c.NewID()}
	restore := f.failApprovalInserts("af_data_approval_delegations")
	f.call("POST", endpoint, input, task.ETag, 500)
	if current := f.approvalTask(row.ID); current.ETag != task.ETag || !current.CanDecide {
		t.Fatal("audit failure changed assignment")
	}
	restore()
	granted := mutationDecode[c.ApprovalDelegationResult](t, f.call("POST", endpoint, input, task.ETag, 200))
	f.p.Subject = submitter
	reminder := mutationDecode[c.ApprovalReminderResult](t, f.call("POST", path+"/approvals/"+task.ID+"/remind", c.ApprovalReminderRequest{IdempotencyKey: c.NewID()}, granted.ETag, 200))
	var recipient string
	const notice = "SELECT subject_id FROM af_data_record_notices WHERE tenant_id=? AND id=?"
	if err := f.engine.DB().QueryRowContext(t.Context(), f.core.managedSQL(notice), f.p.TenantID, reminder.ID).Scan(&recipient); err != nil || recipient != delegate {
		t.Fatal("reminder did not reach active delegate")
	}
	// Simulate expiry without a wall-clock wait.
	expired := "JSON_SET(lifecycle_binding,'$.delegation.until',?)"
	if driver == "postgresql" {
		expired = "jsonb_set(lifecycle_binding::jsonb,'{delegation,until}',to_jsonb(?::text),false)::json"
	}
	stmt := "UPDATE af_data_record_approvals SET lifecycle_binding=" + expired + " WHERE " + commentScope + " AND id=?"
	until := time.Now().UTC().Add(-time.Minute).Format(time.RFC3339)
	res, err := f.engine.DB().ExecContext(t.Context(), f.core.managedSQL(stmt), until, f.p.TenantID, row.SchemaID, row.ID, task.ID)
	if err != nil {
		t.Fatal(err)
	}
	if n, err := res.RowsAffected(); err != nil || n != 1 {
		t.Fatal("could not expire the delegation for this task")
	}
	f.p.Subject = delegate
	f.call("PUT", path+"/approvals/"+task.ID, map[string]string{"decision": "approve"}, granted.ETag, 404)
	f.p.Subject = a
	if !f.approvalTask(row.ID).CanDecide {
		t.Fatal("expired delegation did not return to original assignee")
	}
	// Revoke and decide contend on the same record lock; only one can apply.
	revoke := c.ApprovalDelegationRequest{Operation: "revoke", Note: "到期清理", IdempotencyKey: c.NewID()}
	accepted, rejected := raceStageApprovals(f,
		approvalAttempt{a, "POST", endpoint, granted.ETag, revoke},
		approvalAttempt{a, "PUT", path + "/approvals/" + task.ID, granted.ETag, map[string]string{"decision": "approve"}},
	)
	if (accepted.Code != 200 && accepted.Code != 204) || (rejected.Code != 409 && rejected.Code != 412) {
		t.Fatalf("conflicting delegation/decision returned %d and %d", accepted.Code, rejected.Code)
	}
	view := f.lifecycle(row.ID, 200)
	if accepted.Code == 200 {
		if view.StageID != lifecycleReviewStage || len(view.History) != 1 || len(view.Approvals) != 1 ||
			view.Approvals[0].DelegateID != "" || !view.Approvals[0].CanDecide {
			t.Fatal("revocation did not leave a pending task for the original assignee")
		}
	} else if view.StageID != lifecycleDoneStage || len(view.History) != 2 || len(view.Approvals) != 0 {
		t.Fatal("approval did not complete the stage exactly once")
	}
}
