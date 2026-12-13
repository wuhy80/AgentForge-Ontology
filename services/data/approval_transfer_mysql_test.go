package data

import (
	"encoding/json"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"

	c "github.com/wuhy80/AgentForge-Ontology/contracts"
	"github.com/wuhy80/AgentForge-Ontology/libs/platform"
)

func TestMySQLApprovalTransferReceiptsAndAudit(t *testing.T) {
	a, b, next, role := c.NewID(), c.NewID(), c.NewID(), c.NewID()
	f := newMutationFixture(t, func(d *c.Definition) {
		l := lifecycleDeclaration()
		ret := c.NewID()
		l.Transitions = append(l.Transitions, c.LifecycleTransition{ID: ret, Name: "退回", From: lifecycleReviewStage, To: lifecycleDraftStage})
		l.Stages[1].Approval = &c.LifecycleApproval{AssigneeRoleID: role, Mode: "all", ApproveTransitionID: lifecycleFinishMove, ReturnTransitionID: ret}
		d.Schema.Lifecycle = l
	})
	members := []string{a, b}
	f.approvalCandidates = func(c.ApprovalCandidateRequest) (c.ApprovalCandidates, int) {
		return c.ApprovalCandidates{UserIDs: members, State: digest(members)}, 200
	}
	row := f.create("TRANSFER")
	path := "/instances/" + row.ID
	f.call("POST", path+"/lifecycle/transitions", lifecycleTransitionBody(lifecycleSubmitMove, ""), "", 204)
	f.p.Subject = a
	task := f.lifecycle(row.ID, 200).Approvals[0]
	endpoint := path + "/approvals/" + task.ID + "/transfer"
	request := c.ApprovalTransferRequest{Assignee: next, Note: "工作安排调整", IdempotencyKey: c.NewID()}
	f.call("POST", endpoint, request, "", 428)
	f.call("POST", endpoint, request, task.ETag, 403)
	duplicate := request
	duplicate.Assignee = b
	f.call("POST", endpoint, duplicate, task.ETag, 409)
	members = append(members, next)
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
	current := f.lifecycle(row.ID, 200).Approvals[0]
	back := c.ApprovalTransferRequest{Assignee: a, Note: "交回原办理人", IdempotencyKey: c.NewID()}
	second := mutationDecode[c.ApprovalTransferResult](t, f.call("POST", endpoint, back, current.ETag, 200))
	f.p.Subject = a
	request.IdempotencyKey = c.NewID()
	f.call("POST", endpoint, request, task.ETag, 412)
	// Failing the audit insert must roll the assignment and revision back.
	trigger := physical("transfer_fail_", c.NewID())
	_, err := f.engine.DB().Exec("CREATE TRIGGER " + quote(trigger) + " BEFORE INSERT ON af_data_approval_transfers FOR EACH ROW BEGIN IF NEW.tenant_id='" + f.p.TenantID + "' THEN SIGNAL SQLSTATE '45000' SET MESSAGE_TEXT='injected audit failure'; END IF; END")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _, _ = f.engine.DB().Exec("DROP TRIGGER IF EXISTS " + quote(trigger)) })
	f.call("POST", endpoint, request, second.ETag, 500)
	if latest := f.lifecycle(row.ID, 200).Approvals[0]; !latest.CanDecide || latest.ETag != second.ETag {
		t.Fatal("failed audit did not roll back transfer")
	}
	if _, err = f.engine.DB().Exec("DROP TRIGGER " + quote(trigger)); err != nil {
		t.Fatal(err)
	}
	f.call("POST", endpoint, request, second.ETag, 200)
	events := mutationDecode[struct{ Data []c.ApprovalTransferEvent }](t, f.call("GET", path+"/approvals/"+task.ID+"/transfers", nil, "", 200))
	if len(events.Data) != 3 {
		t.Fatalf("replay duplicated audit: %d", len(events.Data))
	}
	f.p.Subject = c.NewID()
	f.call("GET", path+"/approvals/"+task.ID+"/transfers", nil, "", 404)
	f.p.Subject = next
	current = f.lifecycle(row.ID, 200).Approvals[0]
	spare := c.NewID()
	members = append(members, spare)
	type raceResult struct {
		status int
		result c.ApprovalTransferResult
	}
	results := make(chan raceResult, 2)
	p := f.p
	for _, target := range []string{a, spare} {
		go func() {
			body, _ := json.Marshal(c.ApprovalTransferRequest{Assignee: target, Note: "并发安排", IdempotencyKey: c.NewID()})
			req := httptest.NewRequest("POST", "/data/schemas/"+row.SchemaID+endpoint, strings.NewReader(string(body)))
			req.Header.Set("If-Match", strconv.Quote(current.ETag))
			res := httptest.NewRecorder()
			f.handler.ServeHTTP(res, req.WithContext(platform.WithPrincipal(req.Context(), p)))
			var receipt c.ApprovalTransferResult
			_ = json.Unmarshal(res.Body.Bytes(), &receipt)
			results <- raceResult{res.Code, receipt}
		}()
	}
	statuses := map[int]int{}
	var winner c.ApprovalTransferResult
	for range 2 {
		result := <-results
		statuses[result.status]++
		if result.status == 200 {
			winner = result.result
		}
	}
	if statuses[200] != 1 || statuses[404] != 1 {
		t.Fatalf("concurrent transfer outcomes: %v", statuses)
	}
	f.p.Subject = winner.Assignee
	f.call("PUT", path+"/approvals/"+task.ID, map[string]string{"decision": "approve"}, "", 204)
	f.p.Subject = b
	other := f.lifecycle(row.ID, 200).Approvals[0]
	f.call("PUT", path+"/approvals/"+other.ID, map[string]string{"decision": "approve"}, "", 204)
	if view := f.lifecycle(row.ID, 200); view.StageID != lifecycleDoneStage {
		t.Fatal("transferred seat did not participate in consensus")
	}
	// Normal record deletion removes its transfer history via the approval FK.
	f.call("DELETE", path, nil, row.ETag, 204)
	var count int
	if err = f.engine.DB().QueryRow("SELECT COUNT(*) FROM af_data_approval_transfers WHERE tenant_id=? AND approval_id=?", f.p.TenantID, task.ID).Scan(&count); err != nil || count != 0 {
		t.Fatal("deleted record retained transfer history")
	}
}
