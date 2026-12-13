package data

import (
	"net/http/httptest"
	"strings"
	"testing"

	c "github.com/wuhy80/AgentForge-Ontology/contracts"
	"github.com/wuhy80/AgentForge-Ontology/libs/platform"
)

func TestMySQLStageApprovalGroups(t *testing.T) {
	for _, mode := range []string{"any", "all"} {
		for _, choice := range []string{"approve", "return"} {
			t.Run(mode+"_"+choice, func(t *testing.T) {
				a, b, selector := c.NewID(), c.NewID(), c.NewID()
				f := newMutationFixture(t, func(d *c.Definition) {
					l := lifecycleDeclaration()
					ret := c.NewID()
					l.Transitions = append(l.Transitions, c.LifecycleTransition{ID: ret, Name: "退回", From: lifecycleReviewStage, To: lifecycleDraftStage})
					l.Stages[1].Approval = &c.LifecycleApproval{AssigneeRoleID: selector, Mode: mode, ApproveTransitionID: lifecycleFinishMove, ReturnTransitionID: ret}
					d.Schema.Lifecycle = l
				})
				f.approvalCandidates = func(input c.ApprovalCandidateRequest) (c.ApprovalCandidates, int) {
					if input.RoleID != selector || input.ExcludeUserID == "" {
						t.Fatal("selector context lost")
					}
					return c.ApprovalCandidates{UserIDs: []string{a, b}, State: "group-initial"}, 200
				}
				actor := f.p.Subject
				row := f.create("GROUP")
				path := "/instances/" + row.ID
				f.call("POST", path+"/lifecycle/transitions", lifecycleTransitionBody(lifecycleSubmitMove, ""), "", 204)
				view := f.lifecycle(row.ID, 200)
				if len(view.Approvals) != 1 || view.Approvals[0].Pending != 2 || view.Approvals[0].CanDecide {
					t.Fatal("submitter group view changed")
				}
				f.p.Subject = b
				bid := f.lifecycle(row.ID, 200).Approvals[0].ID
				f.p.Subject = a
				aid := f.lifecycle(row.ID, 200).Approvals[0].ID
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
				if view.StageID != want || len(view.Approvals) != 0 {
					t.Fatal("group did not resolve once")
				}
			})
		}
	}
}

func TestMySQLStageApprovalRechecksEarlierVotes(t *testing.T) {
	a, b, group := c.NewID(), c.NewID(), c.NewID()
	f := newMutationFixture(t, func(d *c.Definition) {
		l := lifecycleDeclaration()
		ret := c.NewID()
		l.Transitions = append(l.Transitions, c.LifecycleTransition{ID: ret, Name: "退回", From: lifecycleReviewStage, To: lifecycleDraftStage})
		l.Stages[1].Approval = &c.LifecycleApproval{AssigneeUserGroupID: group, Mode: "all", ApproveTransitionID: lifecycleFinishMove, ReturnTransitionID: ret}
		d.Schema.Lifecycle = l
	})
	members := []string{}
	f.approvalCandidates = func(input c.ApprovalCandidateRequest) (c.ApprovalCandidates, int) {
		if input.UserGroupID != group {
			t.Fatal("wrong group")
		}
		return c.ApprovalCandidates{UserIDs: members, State: digest(members)}, 200
	}
	row := f.create("REVOKE-GROUP")
	path := "/instances/" + row.ID
	f.call("POST", path+"/lifecycle/transitions", lifecycleTransitionBody(lifecycleSubmitMove, ""), "", 422)
	if view := f.lifecycle(row.ID, 200); view.StageID != lifecycleDraftStage || len(view.History) != 0 {
		t.Fatal("empty candidate pool partially moved the record")
	}
	members = []string{a, b}
	f.call("POST", path+"/lifecycle/transitions", lifecycleTransitionBody(lifecycleSubmitMove, ""), "", 204)
	f.p.Subject = a
	aid := f.lifecycle(row.ID, 200).Approvals[0].ID
	f.call("PUT", path+"/approvals/"+aid, map[string]string{"decision": "approve"}, "", 204)
	members = []string{b}
	f.p.Subject = b
	bid := f.lifecycle(row.ID, 200).Approvals[0].ID
	f.call("PUT", path+"/approvals/"+bid, map[string]string{"decision": "approve"}, "", 403)
	if view := f.lifecycle(row.ID, 200); view.StageID != lifecycleReviewStage || view.Approvals[0].Pending != 1 {
		t.Fatal("revoked earlier vote allowed delivery")
	}
	members = []string{a, b}
	f.call("PUT", path+"/approvals/"+bid, map[string]string{"decision": "approve"}, "", 204)
	if f.lifecycle(row.ID, 200).StageID != lifecycleDoneStage {
		t.Fatal("restored membership did not resume")
	}
}

func TestMySQLAnyApprovalConcurrentDecisions(t *testing.T) {
	a, b, role := c.NewID(), c.NewID(), c.NewID()
	f := newMutationFixture(t, func(d *c.Definition) {
		l := lifecycleDeclaration()
		ret := c.NewID()
		l.Transitions = append(l.Transitions, c.LifecycleTransition{ID: ret, Name: "退回", From: lifecycleReviewStage, To: lifecycleDraftStage})
		l.Stages[1].Approval = &c.LifecycleApproval{AssigneeRoleID: role, Mode: "any", ApproveTransitionID: lifecycleFinishMove, ReturnTransitionID: ret}
		d.Schema.Lifecycle = l
	})
	f.approvalCandidates = func(c.ApprovalCandidateRequest) (c.ApprovalCandidates, int) {
		return c.ApprovalCandidates{UserIDs: []string{a, b}, State: "stable"}, 200
	}
	row := f.create("ANY-RACE")
	path := "/instances/" + row.ID
	f.call("POST", path+"/lifecycle/transitions", lifecycleTransitionBody(lifecycleSubmitMove, ""), "", 204)
	tasks := map[string]string{}
	for _, who := range []string{a, b} {
		f.p.Subject = who
		tasks[who] = f.lifecycle(row.ID, 200).Approvals[0].ID
	}
	statuses := make(chan int, 2)
	for _, who := range []string{a, b} {
		p := f.p
		p.Subject = who
		go func() {
			req := httptest.NewRequest("PUT", "/data/schemas/"+row.SchemaID+path+"/approvals/"+tasks[p.Subject], strings.NewReader(`{"decision":"approve"}`))
			res := httptest.NewRecorder()
			f.handler.ServeHTTP(res, req.WithContext(platform.WithPrincipal(req.Context(), p)))
			statuses <- res.Code
		}()
	}
	counts := map[int]int{}
	for range 2 {
		counts[<-statuses]++
	}
	if counts[204] != 1 || counts[409] != 1 {
		t.Fatalf("or-sign allowed duplicate delivery: %v", counts)
	}
	if view := f.lifecycle(row.ID, 200); view.StageID != lifecycleDoneStage || len(view.History) != 2 {
		t.Fatal("or-sign wrote duplicate transitions")
	}
}
