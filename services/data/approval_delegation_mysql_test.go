package data

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http/httptest"
	"strconv"
	"sync/atomic"
	"testing"
	"time"

	c "github.com/wuhy80/AgentForge-Ontology/contracts"
	"github.com/wuhy80/AgentForge-Ontology/libs/platform"
)

func TestMySQLApprovalDelegationVotesAndRevocation(t *testing.T) {
	a, b, delegate, role := c.NewID(), c.NewID(), c.NewID(), c.NewID()
	f := newMutationFixture(t, func(d *c.Definition) {
		l := lifecycleDeclaration()
		back := c.NewID()
		l.Transitions = append(l.Transitions, c.LifecycleTransition{ID: back, Name: "退回", From: lifecycleReviewStage, To: lifecycleDraftStage})
		l.Stages[1].Approval = &c.LifecycleApproval{AssigneeRoleID: role, Mode: "all", ApproveTransitionID: lifecycleFinishMove, ReturnTransitionID: back}
		d.Schema.Lifecycle = l
	})
	f.approvalCandidates = func(c.ApprovalCandidateRequest) (c.ApprovalCandidates, int) {
		return c.ApprovalCandidates{UserIDs: []string{a, b}, State: "members"}, 200
	}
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
	task := f.lifecycle(row.ID, 200).Approvals[0]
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
	view := f.lifecycle(row.ID, 200).Approvals[0]
	if view.CanDecide || !view.CanRevokeDelegation || view.DelegateID != delegate {
		t.Fatalf("original assignee view: %+v", view)
	}
	f.call("PUT", path+"/approvals/"+task.ID, map[string]string{"decision": "approve"}, first.ETag, 409)
	f.p.Subject = delegate
	view = f.lifecycle(row.ID, 200).Approvals[0]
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
	other := f.lifecycle(row.ID, 200).Approvals[0]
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
	if err := f.engine.DB().QueryRow("SELECT COUNT(*) FROM af_data_approval_delegations WHERE tenant_id=?", f.p.TenantID).Scan(&count); err != nil || count != 0 {
		t.Fatal("delegation trace not deleted")
	}
}

func TestMySQLApprovalDelegationExpiryAtomicityAndReminder(t *testing.T) {
	a, delegate := c.NewID(), c.NewID()
	f := newMutationFixture(t, func(d *c.Definition) {
		l := lifecycleDeclaration()
		back := c.NewID()
		l.Transitions = append(l.Transitions, c.LifecycleTransition{ID: back, Name: "退回", From: lifecycleReviewStage, To: lifecycleDraftStage})
		l.Stages[1].Approval = &c.LifecycleApproval{Assignee: a, ApproveTransitionID: lifecycleFinishMove, ReturnTransitionID: back}
		d.Schema.Lifecycle = l
	})
	submitter := f.p.Subject
	row := f.create("DELEGATE-EXPIRY")
	path := "/instances/" + row.ID
	f.call("POST", path+"/lifecycle/transitions", lifecycleTransitionBody(lifecycleSubmitMove, ""), "", 204)
	f.p.Subject = a
	task := f.lifecycle(row.ID, 200).Approvals[0]
	endpoint := path + "/approvals/" + task.ID + "/delegations"
	input := c.ApprovalDelegationRequest{Operation: "grant", DelegateID: delegate, ExpiresAt: time.Now().UTC().Add(time.Hour).Format(time.RFC3339), Note: "委托", IdempotencyKey: c.NewID()}
	trigger := physical("delegation_fail_", c.NewID())
	if _, err := f.engine.DB().Exec("CREATE TRIGGER " + quote(trigger) + " BEFORE INSERT ON af_data_approval_delegations FOR EACH ROW BEGIN IF NEW.tenant_id='" + f.p.TenantID + "' THEN SIGNAL SQLSTATE '45000' SET MESSAGE_TEXT='injected delegation failure'; END IF; END"); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _, _ = f.engine.DB().Exec("DROP TRIGGER IF EXISTS " + quote(trigger)) })
	f.call("POST", endpoint, input, task.ETag, 500)
	if current := f.lifecycle(row.ID, 200).Approvals[0]; current.ETag != task.ETag || !current.CanDecide {
		t.Fatal("audit failure changed assignment")
	}
	if _, err := f.engine.DB().Exec("DROP TRIGGER " + quote(trigger)); err != nil {
		t.Fatal(err)
	}
	granted := mutationDecode[c.ApprovalDelegationResult](t, f.call("POST", endpoint, input, task.ETag, 200))
	f.p.Subject = submitter
	reminder := mutationDecode[c.ApprovalReminderResult](t, f.call("POST", path+"/approvals/"+task.ID+"/remind", c.ApprovalReminderRequest{IdempotencyKey: c.NewID()}, granted.ETag, 200))
	var recipient string
	if err := f.engine.DB().QueryRow("SELECT subject_id FROM af_data_record_notices WHERE tenant_id=? AND id=?", f.p.TenantID, reminder.ID).Scan(&recipient); err != nil || recipient != delegate {
		t.Fatal("reminder did not reach active delegate")
	}
	// Simulate expiry without a wall-clock wait.
	if _, err := f.engine.DB().Exec("UPDATE af_data_record_approvals SET lifecycle_binding=JSON_SET(lifecycle_binding,'$.delegation.until',?) WHERE tenant_id=? AND id=?", time.Now().UTC().Add(-time.Minute).Format(time.RFC3339), f.p.TenantID, task.ID); err != nil {
		t.Fatal(err)
	}
	f.p.Subject = delegate
	f.call("PUT", path+"/approvals/"+task.ID, map[string]string{"decision": "approve"}, granted.ETag, 404)
	f.p.Subject = a
	if !f.lifecycle(row.ID, 200).Approvals[0].CanDecide {
		t.Fatal("expired delegation did not return to original assignee")
	}
	// Revoke and decide contend on the same record lock; only one can apply.
	p := f.p
	statuses := make(chan int, 2)
	for _, operation := range []string{"revoke", "approve"} {
		go func() {
			method, url := "POST", "/data/schemas/"+row.SchemaID+endpoint
			var body any = c.ApprovalDelegationRequest{Operation: "revoke", Note: "到期清理", IdempotencyKey: c.NewID()}
			if operation == "approve" {
				method, url = "PUT", "/data/schemas/"+row.SchemaID+path+"/approvals/"+task.ID
				body = map[string]string{"decision": "approve"}
			}
			raw, _ := json.Marshal(body)
			r := httptest.NewRequest(method, url, bytes.NewReader(raw))
			r.Header.Set("If-Match", strconv.Quote(granted.ETag))
			w := httptest.NewRecorder()
			f.handler.ServeHTTP(w, r.WithContext(platform.WithPrincipal(r.Context(), p)))
			statuses <- w.Code
		}()
	}
	counts := map[int]int{}
	for range 2 {
		counts[<-statuses]++
	}
	if counts[200]+counts[204] != 1 || counts[409]+counts[412] != 1 {
		t.Fatalf("conflicting delegation/decision: %v", counts)
	}
}
