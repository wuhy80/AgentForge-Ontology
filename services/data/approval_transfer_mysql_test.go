package data

import (
	"testing"

	c "github.com/wuhy80/AgentForge-Ontology/contracts"
)

func TestMySQLApprovalTransferReceiptsAndAudit(t *testing.T) {
	testApprovalTransferReceiptsAndAudit(t, "mysql")
}

func TestPostgreSQLApprovalTransferReceiptsAndAudit(t *testing.T) {
	testApprovalTransferReceiptsAndAudit(t, "postgresql")
}

func testApprovalTransferReceiptsAndAudit(t *testing.T, driver string) {
	a, b, next, role := c.NewID(), c.NewID(), c.NewID(), c.NewID()
	f := newStageApprovalFixture(t, driver, c.LifecycleApproval{AssigneeRoleID: role, Mode: "all"})
	setMembers := f.mockApprovalCandidates(a, b)
	row := f.create("TRANSFER")
	path := "/instances/" + row.ID
	f.call("POST", path+"/lifecycle/transitions", lifecycleTransitionBody(lifecycleSubmitMove, ""), "", 204)
	f.p.Subject = a
	task := f.approvalTask(row.ID)
	endpoint := path + "/approvals/" + task.ID + "/transfer"
	request := c.ApprovalTransferRequest{Assignee: next, Note: "工作安排调整", IdempotencyKey: c.NewID()}
	f.call("POST", endpoint, request, "", 428)
	f.call("POST", endpoint, request, task.ETag, 403)
	duplicate := request
	duplicate.Assignee = b
	f.call("POST", endpoint, duplicate, task.ETag, 409)
	setMembers(a, b, next)
	first := mutationDecode[c.ApprovalTransferResult](t, f.call("POST", endpoint, request, task.ETag, 200))
	if first.Assignee != next || first.ETag == task.ETag {
		t.Fatal("transfer did not change identity and revision")
	}
	replay := mutationDecode[c.ApprovalTransferResult](t, f.call("POST", endpoint, request, task.ETag, 200))
	if replay != first {
		t.Fatal("lost response replay changed receipt")
	}
	changed := request
	changed.Note = "不同请求"
	f.call("POST", endpoint, changed, task.ETag, 409)
	f.call("PUT", path+"/approvals/"+task.ID, map[string]string{"decision": "approve"}, "", 404)
	oldView := f.lifecycle(row.ID, 200)
	if len(oldView.Approvals) != 1 || oldView.Approvals[0].CanDecide {
		t.Fatal("former assignee retained decision authority")
	}
	f.p.Subject = next
	current := f.approvalTask(row.ID)
	back := c.ApprovalTransferRequest{Assignee: a, Note: "交回原办理人", IdempotencyKey: c.NewID()}
	second := mutationDecode[c.ApprovalTransferResult](t, f.call("POST", endpoint, back, current.ETag, 200))
	f.p.Subject = a
	request.IdempotencyKey = c.NewID()
	f.call("POST", endpoint, request, task.ETag, 412)
	// Failing the audit insert must roll the assignment and revision back.
	restore := f.failApprovalInserts("af_data_approval_transfers")
	f.call("POST", endpoint, request, second.ETag, 500)
	if latest := f.approvalTask(row.ID); !latest.CanDecide || latest.ETag != second.ETag {
		t.Fatal("failed audit did not roll back transfer")
	}
	restore()
	f.call("POST", endpoint, request, second.ETag, 200)
	events := mutationDecode[struct{ Data []c.ApprovalTransferEvent }](t, f.call("GET", path+"/approvals/"+task.ID+"/transfers", nil, "", 200))
	if len(events.Data) != 3 {
		t.Fatalf("replay duplicated audit: %d", len(events.Data))
	}
	f.p.Subject = c.NewID()
	f.call("GET", path+"/approvals/"+task.ID+"/transfers", nil, "", 404)
	f.p.Subject = next
	current = f.approvalTask(row.ID)
	spare := c.NewID()
	setMembers(a, b, next, spare)
	transfer := func(target string) approvalAttempt {
		body := c.ApprovalTransferRequest{Assignee: target, Note: "并发安排", IdempotencyKey: c.NewID()}
		return approvalAttempt{next, "POST", endpoint, current.ETag, body}
	}
	accepted, rejected := raceStageApprovals(f, transfer(a), transfer(spare))
	if accepted.Code != 200 || rejected.Code != 404 {
		t.Fatalf("concurrent transfers returned %d and %d", accepted.Code, rejected.Code)
	}
	winner := mutationDecode[c.ApprovalTransferResult](t, accepted)
	if winner.ApprovalID != task.ID || (winner.Assignee != a && winner.Assignee != spare) || winner.ETag == "" || winner.ETag == current.ETag {
		t.Fatal("concurrent transfer returned an invalid receipt")
	}
	f.p.Subject = winner.Assignee
	f.call("PUT", path+"/approvals/"+task.ID, map[string]string{"decision": "approve"}, "", 204)
	f.p.Subject = b
	other := f.approvalTask(row.ID)
	f.call("PUT", path+"/approvals/"+other.ID, map[string]string{"decision": "approve"}, "", 204)
	if view := f.lifecycle(row.ID, 200); view.StageID != lifecycleDoneStage {
		t.Fatal("transferred seat did not participate in consensus")
	}
	// Normal record deletion removes its transfer history via the approval FK.
	f.call("DELETE", path, nil, row.ETag, 204)
	var count int
	const remaining = "SELECT COUNT(*) FROM af_data_approval_transfers WHERE tenant_id=? AND approval_id=?"
	if err := f.engine.DB().QueryRowContext(t.Context(), f.core.managedSQL(remaining), f.p.TenantID, task.ID).Scan(&count); err != nil || count != 0 {
		t.Fatal("deleted record retained transfer history")
	}
}
