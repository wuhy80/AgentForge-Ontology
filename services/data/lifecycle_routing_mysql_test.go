package data

import (
	"bytes"
	"encoding/json"
	"net/http/httptest"
	"testing"

	c "github.com/wuhy80/AgentForge-Ontology/contracts"
	"github.com/wuhy80/AgentForge-Ontology/libs/platform"
)

func TestMySQLLifecycleRoutingPrecisionDefaultAndRollback(t *testing.T) {
	testLifecycleRoutingPrecisionDefaultAndRollback(t, "mysql")
}

func TestPostgreSQLLifecycleRoutingPrecisionDefaultAndRollback(t *testing.T) {
	testLifecycleRoutingPrecisionDefaultAndRollback(t, "postgresql")
}

func testLifecycleRoutingPrecisionDefaultAndRollback(t *testing.T, driver string) {
	judge, high, normal, second, final := c.NewID(), c.NewID(), c.NewID(), c.NewID(), c.NewID()
	goHigh, goNormal, goFinal, goDefault := c.NewID(), c.NewID(), c.NewID(), c.NewID()
	assignee := c.NewID()
	f := newPlatformMutationFixture(t, driver, func(d *c.Definition) {
		d.Schema.Properties[1].Precision = 21
		d.Schema.Properties[1].Scale = 3
		l := lifecycleDeclaration()
		l.Transitions[0].To = judge
		l.Stages = append(l.Stages, c.LifecycleStage{ID: judge, Name: "金额判断", Routing: &c.LifecycleRouting{Branches: []c.LifecycleBranch{{TransitionID: goHigh, When: c.Expression{Op: "and", Args: []c.Expression{{Op: "gt", Field: testFieldPrice, Value: raw("9007199254740993.001")}, {Op: "or", Args: []c.Expression{{Op: "eq", Field: testFieldDept, Value: raw("D1")}, {Op: "in", Field: testFieldDept, Value: raw([]string{"D2", "D3"})}}}}}}}, DefaultTransitionID: goNormal}}, c.LifecycleStage{ID: high, Name: "高额审核", Approval: &c.LifecycleApproval{Assignee: assignee, ApproveTransitionID: second, ReturnTransitionID: normal}}, c.LifecycleStage{ID: final, Name: "二次判断", Routing: &c.LifecycleRouting{Branches: []c.LifecycleBranch{{TransitionID: goFinal, When: c.Expression{Op: "eq", Field: testFieldDept, Value: raw("D1")}}}, DefaultTransitionID: goDefault}})
		l.Transitions = append(l.Transitions, c.LifecycleTransition{ID: goHigh, Name: "高额", From: judge, To: high}, c.LifecycleTransition{ID: goNormal, Name: "普通", From: judge, To: lifecycleDoneStage}, c.LifecycleTransition{ID: second, Name: "通过到二次判断", From: high, To: final}, c.LifecycleTransition{ID: normal, Name: "退回", From: high, To: lifecycleDraftStage}, c.LifecycleTransition{ID: goFinal, Name: "完成", From: final, To: lifecycleDoneStage}, c.LifecycleTransition{ID: goDefault, Name: "复核", From: final, To: lifecycleReviewStage})
		d.Schema.Lifecycle = l
	})
	create := func(code, price string) c.Instance {
		return mutationDecode[c.Instance](t, f.call("POST", "/instances", c.WriteRequest{IdempotencyKey: c.NewID(), Values: map[string]json.RawMessage{testFieldCode: raw(code), testFieldDept: raw("D1"), testFieldPrice: raw(price)}}, "", 201))
	}
	checkEffects := func(row c.Instance, approvals, transitions int) {
		t.Helper()
		db := managedMutationTest{t: t, db: f.engine.DB(), postgres: f.core.platformPostgres()}
		const tasks = "SELECT COUNT(*) FROM af_data_record_approvals WHERE " + lifecycleStageScope
		const events = "SELECT COUNT(*) FROM af_data_outbox WHERE " + lifecycleStageScope + " AND event_type=?"
		if got := db.count(tasks, f.p.TenantID, row.SchemaID, row.ID); got != approvals {
			t.Fatalf("got %d approval rows, want %d", got, approvals)
		}
		if got := db.count(events, f.p.TenantID, row.SchemaID, row.ID, c.LifecycleTransitioned); got != transitions {
			t.Fatalf("got %d transition events, want %d", got, transitions)
		}
	}
	row := create("ROUTE-HIGH", "9007199254740993.002")
	path := "/instances/" + row.ID
	f.call("POST", path+"/lifecycle/transitions", lifecycleTransitionBody(lifecycleSubmitMove, "提交"), "", 204)
	view := f.lifecycle(row.ID, 200)
	if view.StageID != high || len(view.History) != 2 || view.History[0].TransitionID != goHigh || !view.History[0].Automatic || view.History[0].Note != "" {
		t.Fatalf("route history: %+v", view)
	}
	old := f.p.Subject
	f.p.Subject = assignee
	tasks := f.lifecycle(row.ID, 200).Approvals
	if len(tasks) != 1 || !tasks[0].CanDecide || tasks[0].ETag == "" {
		t.Fatal("high-value branch did not create one actionable approval")
	}
	task := tasks[0]
	approvalPath := path + "/approvals/" + task.ID
	approve := map[string]string{"decision": "approve"}
	// The decision is written before the second branch checks department access.
	f.policy["instance.read"] = c.Decision{Allow: true, ReadFields: []string{testFieldCode, testFieldPrice}, State: "hidden-department"}
	rejected := f.call("PUT", approvalPath, approve, task.ETag, 403)
	delete(f.policy, "instance.read")
	if mutationDecode[c.Error](t, rejected).Code != "forbidden_field" {
		t.Fatal("expected the second branch to reject the unreadable department")
	}
	after := f.lifecycle(row.ID, 200)
	if after.StageID != high || len(after.History) != 2 || after.History[0].ID != view.History[0].ID || after.History[1].ID != view.History[1].ID ||
		len(after.Approvals) != 1 || after.Approvals[0].ID != task.ID || after.Approvals[0].ETag != task.ETag ||
		!after.Approvals[0].CanDecide || after.Approvals[0].Pending != 1 {
		t.Fatal("rejected second branch changed the approval or committed history")
	}
	checkEffects(row, 1, 2)
	f.call("PUT", approvalPath, approve, task.ETag, 204)
	if view = f.lifecycle(row.ID, 200); view.StageID != lifecycleDoneStage || len(view.Approvals) != 0 || len(view.History) != 4 ||
		view.History[0].TransitionID != goFinal || !view.History[0].Automatic || view.History[1].TransitionID != second {
		t.Fatal("approval routing did not reach final stage")
	}
	checkEffects(row, 1, 4)
	f.p.Subject = old
	row = create("ROUTE-EQUAL", "9007199254740993.001")
	f.call("POST", "/instances/"+row.ID+"/lifecycle/transitions", lifecycleTransitionBody(lifecycleSubmitMove, ""), "", 204)
	if f.lifecycle(row.ID, 200).StageID != lifecycleDoneStage {
		t.Fatal("exact decimal boundary chose wrong branch")
	}
	row = create("ROUTE-HIDDEN", "9007199254740993.003")
	path = "/instances/" + row.ID
	f.policy["instance.read"] = c.Decision{Allow: true, ReadFields: []string{testFieldCode}, State: "hidden"}
	f.call("POST", path+"/lifecycle/transitions", lifecycleTransitionBody(lifecycleSubmitMove, ""), "", 403)
	delete(f.policy, "instance.read")
	if f.lifecycle(row.ID, 200).StageID != lifecycleDraftStage {
		t.Fatal("hidden field routed record")
	}
	f.policy["instance.patch"] = c.Decision{Allow: false}
	f.call("POST", path+"/lifecycle/transitions", lifecycleTransitionBody(lifecycleSubmitMove, ""), "", 403)
	delete(f.policy, "instance.patch")
	// A failed task insert must roll back both transitions and their outbox events.
	restore := f.failApprovalInserts("af_data_record_approvals")
	f.call("POST", path+"/lifecycle/transitions", lifecycleTransitionBody(lifecycleSubmitMove, ""), "", 500)
	restore()
	view = f.lifecycle(row.ID, 200)
	if view.StageID != lifecycleDraftStage || len(view.History) != 0 || len(view.Approvals) != 0 {
		t.Fatal("failed route persisted intermediate state")
	}
	checkEffects(row, 0, 0)
	f.call("POST", path+"/lifecycle/transitions", lifecycleTransitionBody(lifecycleSubmitMove, ""), "", 204)
	view = f.lifecycle(row.ID, 200)
	if view.StageID != high || len(view.History) != 2 || len(view.Approvals) != 1 || view.Approvals[0].Pending != 1 {
		t.Fatal("retry did not reach high-value approval exactly once")
	}
	checkEffects(row, 1, 2)
	// A null comparison is unknown/false; the default handles the missing value.
	row = f.create("ROUTE-NULL")
	f.call("POST", "/instances/"+row.ID+"/lifecycle/transitions", lifecycleTransitionBody(lifecycleSubmitMove, ""), "", 204)
	if f.lifecycle(row.ID, 200).StageID != lifecycleDoneStage {
		t.Fatal("null comparison did not select default")
	}
	row = f.create("CONCURRENT")
	p := f.p
	statuses := make(chan int, 2)
	start := make(chan struct{})
	for range 2 {
		app := independentDataTestHandler(f.core.cfg)
		go func() {
			body, _ := json.Marshal(map[string]string{"transitionId": lifecycleSubmitMove})
			r := httptest.NewRequest("POST", "/data/schemas/"+row.SchemaID+"/instances/"+row.ID+"/lifecycle/transitions", bytes.NewReader(body))
			w := httptest.NewRecorder()
			<-start
			app.ServeHTTP(w, r.WithContext(platform.WithPrincipal(r.Context(), p)))
			statuses <- w.Code
		}()
	}
	close(start)
	counts := map[int]int{}
	for range 2 {
		counts[<-statuses]++
	}
	if counts[204] != 1 || counts[409] != 1 {
		t.Fatalf("concurrent route: %v", counts)
	}
	if len(f.lifecycle(row.ID, 200).History) != 2 {
		t.Fatal("concurrent route duplicated history")
	}
}

func TestMySQLLifecycleRoutingOrderedMultiHopAndCycle(t *testing.T) {
	x, y, z, a, b, c1, d1, e, f1 := c.NewID(), c.NewID(), c.NewID(), c.NewID(), c.NewID(), c.NewID(), c.NewID(), c.NewID(), c.NewID()
	f := newMutationFixture(t, func(d *c.Definition) {
		l := lifecycleDeclaration()
		l.Transitions[0].To = x
		predicate := c.Expression{Op: "eq", Field: testFieldDept, Value: raw("D1")}
		l.Stages = append(l.Stages, c.LifecycleStage{ID: x, Name: "一级", Routing: &c.LifecycleRouting{Branches: []c.LifecycleBranch{{TransitionID: a, When: predicate}, {TransitionID: b, When: predicate}}, DefaultTransitionID: c1}}, c.LifecycleStage{ID: y, Name: "二级", Routing: &c.LifecycleRouting{Branches: []c.LifecycleBranch{{TransitionID: d1, When: predicate}}, DefaultTransitionID: e}}, c.LifecycleStage{ID: z, Name: "三级", Routing: &c.LifecycleRouting{Branches: []c.LifecycleBranch{{TransitionID: f1, When: predicate}}, DefaultTransitionID: c.NewID()}})
		lastDefault := l.Stages[len(l.Stages)-1].Routing.DefaultTransitionID
		l.Transitions = append(l.Transitions, c.LifecycleTransition{ID: a, Name: a, From: x, To: y}, c.LifecycleTransition{ID: b, Name: b, From: x, To: lifecycleReviewStage}, c.LifecycleTransition{ID: c1, Name: c1, From: x, To: lifecycleDoneStage}, c.LifecycleTransition{ID: d1, Name: d1, From: y, To: z}, c.LifecycleTransition{ID: e, Name: e, From: y, To: lifecycleDoneStage}, c.LifecycleTransition{ID: f1, Name: f1, From: z, To: lifecycleDoneStage}, c.LifecycleTransition{ID: lastDefault, Name: lastDefault, From: z, To: lifecycleReviewStage})
		d.Schema.Lifecycle = l
	})
	row := f.create("MULTIHOP")
	path := "/instances/" + row.ID
	// Even a later branch must not inspect a field hidden from this caller.
	f.current.Definition.Schema.Lifecycle.Stages[3].Routing.Branches[1].When = c.Expression{Op: "isNull", Field: testFieldPrice}
	f.policy["instance.read"] = c.Decision{Allow: true, ReadFields: []string{testFieldCode, testFieldDept}, State: "later-hidden"}
	f.call("POST", path+"/lifecycle/transitions", lifecycleTransitionBody(lifecycleSubmitMove, ""), "", 403)
	delete(f.policy, "instance.read")
	f.current.Definition.Schema.Lifecycle.Stages[3].Routing.Branches[1].When = c.Expression{Op: "eq", Field: testFieldDept, Value: raw("D1")}
	f.call("POST", path+"/lifecycle/transitions", lifecycleTransitionBody(lifecycleSubmitMove, ""), "", 204)
	view := f.lifecycle(row.ID, 200)
	if view.StageID != lifecycleDoneStage || len(view.History) != 4 {
		t.Fatalf("multi-hop route: %+v", view)
	}
	for _, run := range view.History {
		if run.TransitionID == b {
			t.Fatal("later matching branch won")
		}
	}
	row = f.create("CYCLE")
	path = "/instances/" + row.ID
	for i := range f.current.Definition.Schema.Lifecycle.Transitions {
		if f.current.Definition.Schema.Lifecycle.Transitions[i].ID == f1 {
			f.current.Definition.Schema.Lifecycle.Transitions[i].To = x
		}
	}
	f.call("POST", path+"/lifecycle/transitions", lifecycleTransitionBody(lifecycleSubmitMove, ""), "", 422)
	if view = f.lifecycle(row.ID, 200); view.StageID != lifecycleDraftStage || len(view.History) != 0 {
		t.Fatal("cycle partially committed")
	}
}
