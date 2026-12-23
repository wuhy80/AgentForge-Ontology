package data

import (
	"net/http/httptest"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"

	c "github.com/wuhy80/AgentForge-Ontology/contracts"
)

func newStageApprovalFixture(t *testing.T, driver string, approval c.LifecycleApproval) *mutationFixture {
	t.Helper()
	return newPlatformMutationFixture(t, driver, func(d *c.Definition) {
		l := lifecycleDeclaration()
		approval.ApproveTransitionID, approval.ReturnTransitionID = lifecycleFinishMove, c.NewID()
		l.Transitions = append(l.Transitions, c.LifecycleTransition{ID: approval.ReturnTransitionID, Name: "退回", From: lifecycleReviewStage, To: lifecycleDraftStage})
		l.Stages[1].Approval = &approval
		d.Schema.Lifecycle = l
	})
}

// Publish each membership change together with its identity-service state.
func (f *mutationFixture) mockApprovalCandidates(users ...string) func(...string) {
	approval := f.current.Definition.Schema.Lifecycle.Stages[1].Approval
	want := c.ApprovalCandidateRequest{TenantID: f.p.TenantID, ExcludeUserID: f.p.Subject,
		RoleID: approval.AssigneeRoleID, UserGroupID: approval.AssigneeUserGroupID}
	var pool atomic.Pointer[c.ApprovalCandidates]
	set := func(ids ...string) {
		pool.Store(&c.ApprovalCandidates{UserIDs: ids, State: digest(ids)})
	}
	set(users...)
	f.approvalCandidates = func(input c.ApprovalCandidateRequest) (c.ApprovalCandidates, int) {
		if input != want {
			f.t.Error("approval selector or original submitter changed")
		}
		return *pool.Load(), 200
	}
	return set
}

func (f *mutationFixture) approvalTask(record string) c.StageApprovalTask {
	f.t.Helper()
	tasks := f.lifecycle(record, 200).Approvals
	if len(tasks) != 1 {
		f.t.Fatalf("got %d stage approval tasks, want one", len(tasks))
	}
	return tasks[0]
}

type approvalAttempt struct {
	subject, method, path, etag string
	body                        any
}

// Race two independent principals or operations. Return the success first.
func raceStageApprovals(f *mutationFixture, a, b approvalAttempt) (*httptest.ResponseRecorder, *httptest.ResponseRecorder) {
	f.t.Helper()
	start := make(chan struct{})
	results := make(chan *httptest.ResponseRecorder, 2)
	for _, op := range []approvalAttempt{a, b} {
		client := managedMutationTest{t: f.t, d: f.current.Definition, p: f.p, app: independentDataTestHandler(f.core.cfg)}
		client.p.Subject = op.subject
		body := mustMutationJSON(f.t, op.body)
		tag := op.etag
		if tag != "" {
			tag = strconv.Quote(tag)
		}
		go func() {
			<-start
			results <- client.request(op.method, strings.TrimPrefix(op.path, "/instances"), body, tag)
		}()
	}
	close(start)
	first, second := <-results, <-results
	if first.Code > second.Code {
		first, second = second, first
	}
	return first, second
}

func TestMySQLStageApprovalGroups(t *testing.T) {
	testStageApprovalGroups(t, "mysql")
}

func TestPostgreSQLStageApprovalGroups(t *testing.T) {
	testStageApprovalGroups(t, "postgresql")
}

func testStageApprovalGroups(t *testing.T, driver string) {
	for _, mode := range []string{"any", "all"} {
		for _, choice := range []string{"approve", "return"} {
			t.Run(mode+"_"+choice, func(t *testing.T) {
				a, b, selector := c.NewID(), c.NewID(), c.NewID()
				f := newStageApprovalFixture(t, driver, c.LifecycleApproval{AssigneeRoleID: selector, Mode: mode})
				f.mockApprovalCandidates(a, b)
				actor := f.p.Subject
				row := f.create("GROUP")
				path := "/instances/" + row.ID
				f.call("POST", path+"/lifecycle/transitions", lifecycleTransitionBody(lifecycleSubmitMove, ""), "", 204)
				view := f.lifecycle(row.ID, 200)
				if len(view.Approvals) != 1 || view.Approvals[0].Mode != mode || view.Approvals[0].Pending != 2 || view.Approvals[0].CanDecide {
					t.Fatal("submitter group view changed")
				}
				f.p.Subject = b
				bid := f.approvalTask(row.ID).ID
				f.p.Subject = a
				aid := f.approvalTask(row.ID).ID
				f.call("PUT", path+"/approvals/"+aid, map[string]string{"decision": choice, "note": "核对"}, "", 204)
				if mode == "all" && choice == "approve" {
					view = f.lifecycle(row.ID, 200)
					if view.StageID != lifecycleReviewStage || len(view.Approvals) != 1 || view.Approvals[0].Approved != 1 || view.Approvals[0].Pending != 1 || view.Approvals[0].CanDecide {
						t.Fatal("all mode advanced before all decisions")
					}
					f.call("PUT", path+"/approvals/"+aid, map[string]string{"decision": "approve"}, "", 409)
					f.p.Subject = b
					f.call("PUT", path+"/approvals/"+bid, map[string]string{"decision": "approve"}, "", 204)
				} else {
					f.p.Subject = b
					f.call("PUT", path+"/approvals/"+bid, map[string]string{"decision": "approve"}, "", 409)
				}
				f.p.Subject = actor
				view = f.lifecycle(row.ID, 200)
				want := lifecycleDoneStage
				if choice == "return" {
					want = lifecycleDraftStage
				}
				if view.StageID != want || len(view.Approvals) != 0 || len(view.History) != 2 {
					t.Fatal("group did not resolve once")
				}
			})
		}
	}
}

func TestMySQLStageApprovalRechecksEarlierVotes(t *testing.T) {
	testStageApprovalRechecksEarlierVotes(t, "mysql")
}

func TestPostgreSQLStageApprovalRechecksEarlierVotes(t *testing.T) {
	testStageApprovalRechecksEarlierVotes(t, "postgresql")
}

func testStageApprovalRechecksEarlierVotes(t *testing.T, driver string) {
	a, b, group := c.NewID(), c.NewID(), c.NewID()
	f := newStageApprovalFixture(t, driver, c.LifecycleApproval{AssigneeUserGroupID: group, Mode: "all"})
	setMembers := f.mockApprovalCandidates()
	row := f.create("REVOKE-GROUP")
	path := "/instances/" + row.ID
	f.call("POST", path+"/lifecycle/transitions", lifecycleTransitionBody(lifecycleSubmitMove, ""), "", 422)
	if view := f.lifecycle(row.ID, 200); view.StageID != lifecycleDraftStage || len(view.History) != 0 {
		t.Fatal("empty candidate pool partially moved the record")
	}
	setMembers(a, b)
	f.call("POST", path+"/lifecycle/transitions", lifecycleTransitionBody(lifecycleSubmitMove, ""), "", 204)
	f.p.Subject = a
	aid := f.approvalTask(row.ID).ID
	f.call("PUT", path+"/approvals/"+aid, map[string]string{"decision": "approve"}, "", 204)
	setMembers(b)
	f.p.Subject = b
	bid := f.approvalTask(row.ID).ID
	f.call("PUT", path+"/approvals/"+bid, map[string]string{"decision": "approve"}, "", 403)
	if view := f.lifecycle(row.ID, 200); view.StageID != lifecycleReviewStage || len(view.Approvals) != 1 || view.Approvals[0].Pending != 1 {
		t.Fatal("revoked earlier vote allowed delivery")
	}
	setMembers(a, b)
	f.call("PUT", path+"/approvals/"+bid, map[string]string{"decision": "approve"}, "", 204)
	if f.lifecycle(row.ID, 200).StageID != lifecycleDoneStage {
		t.Fatal("restored membership did not resume")
	}
}

func TestMySQLAnyApprovalConcurrentDecisions(t *testing.T) {
	testAnyApprovalConcurrentDecisions(t, "mysql")
}

func TestPostgreSQLAnyApprovalConcurrentDecisions(t *testing.T) {
	testAnyApprovalConcurrentDecisions(t, "postgresql")
}

func testAnyApprovalConcurrentDecisions(t *testing.T, driver string) {
	a, b, role := c.NewID(), c.NewID(), c.NewID()
	f := newStageApprovalFixture(t, driver, c.LifecycleApproval{AssigneeRoleID: role, Mode: "any"})
	f.mockApprovalCandidates(a, b)
	row := f.create("ANY-RACE")
	path := "/instances/" + row.ID
	f.call("POST", path+"/lifecycle/transitions", lifecycleTransitionBody(lifecycleSubmitMove, ""), "", 204)
	approve := map[string]string{"decision": "approve"}
	attempt := func(subject string) approvalAttempt {
		f.p.Subject = subject
		return approvalAttempt{subject, "PUT", path + "/approvals/" + f.approvalTask(row.ID).ID, "", approve}
	}
	first, second := raceStageApprovals(f, attempt(a), attempt(b))
	if first.Code != 204 || second.Code != 409 {
		t.Fatalf("concurrent decisions returned %d and %d", first.Code, second.Code)
	}
	if view := f.lifecycle(row.ID, 200); view.StageID != lifecycleDoneStage || len(view.History) != 2 {
		t.Fatal("or-sign wrote duplicate transitions")
	}
}
