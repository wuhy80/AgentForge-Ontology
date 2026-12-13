package metadata

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/wuhy80/AgentForge-Ontology/contracts"
)

const (
	lifecycleDraft  = "1a1a1111-1111-4111-8111-111111111111"
	lifecycleReview = "2b2b2222-2222-4222-8222-222222222222"
	lifecycleDone   = "3c3c3333-3333-4333-8333-333333333333"
	lifecycleSubmit = "4d4d4444-4444-4444-8444-444444444444"
	lifecycleFinish = "5e5e5555-5555-4555-8555-555555555555"
)

func lifecycleSchema() contracts.Definition {
	d := validSchema()
	d.Schema.Lifecycle = &contracts.SchemaLifecycle{InitialStageID: lifecycleDraft,
		Stages: []contracts.LifecycleStage{{ID: lifecycleDraft, Name: "草稿"}, {ID: lifecycleReview, Name: "审核中"}, {ID: lifecycleDone, Name: "已完成"}},
		Transitions: []contracts.LifecycleTransition{
			{ID: lifecycleSubmit, Name: "提交审核", From: lifecycleDraft, To: lifecycleReview},
			{ID: lifecycleFinish, Name: "归档", From: lifecycleReview, To: lifecycleDone},
		}}
	return d
}

func TestLifecycleComputeDeclaration(t *testing.T) {
	d := lifecycleSchema()
	d.Schema.Lifecycle.Stages[1].ComputeFunctionID = strings.ToUpper(lifecycleDone)
	if err := canonicalDefinition(&d, false); err != nil {
		t.Fatal(err)
	}
	if ids := dependencyIDs(d); len(ids) != 1 || ids[0] != lifecycleDone {
		t.Fatalf("unexpected lifecycle dependency: %v", ids)
	}
	target := executableFunction()
	target.Function.Input = nil
	if err := validateLifecycleFunction(target); err != nil {
		t.Fatal(err)
	}
	target.Function.Input = []contracts.Property{{Name: "输入", DataType: "string"}}
	if validateLifecycleFunction(target) == nil {
		t.Fatal("stage accepted a function requiring input")
	}
	target.Function.Input[0].ID = "parameter"
	fields := []contracts.Property{{ID: "field", DataType: "string"}}
	inputs := map[string]string{"parameter": "field"}
	if err := validateLifecycleStageFunction(target, fields, inputs); err != nil {
		t.Fatal(err)
	}
	fields[0].Nullable = true
	if validateLifecycleStageFunction(target, fields, inputs) == nil {
		t.Fatal("stage bound a nullable field to a non-nullable parameter")
	}
}

func TestLifecycleMutationComputeDeclaration(t *testing.T) {
	d := lifecycleSchema()
	stages := d.Schema.Lifecycle.Stages
	stages[0].ComputeOnCreate = true
	if canonicalLifecycle(d.Schema) == nil {
		t.Fatal("creation trigger accepted without a function")
	}
	stages[0].ComputeFunctionID = lifecycleDone
	stages[1].ComputeFunctionID, stages[1].ComputeOnUpdate = lifecycleDone, true
	if err := canonicalLifecycle(d.Schema); err != nil {
		t.Fatal(err)
	}
	stages[1].ComputeOnCreate = true
	if canonicalLifecycle(d.Schema) == nil {
		t.Fatal("creation trigger accepted outside the initial stage")
	}
}

func TestPublishedStageApprovalKeepsItsRouting(t *testing.T) {
	old := lifecycleSchema()
	returnID := contracts.NewID()
	old.Schema.Lifecycle.Transitions = append(old.Schema.Lifecycle.Transitions,
		contracts.LifecycleTransition{ID: returnID, From: lifecycleReview, To: lifecycleDraft, Name: "退回"})
	old.Schema.Lifecycle.Stages[1].Approval = &contracts.LifecycleApproval{
		Assignee: contracts.NewID(), ApproveTransitionID: lifecycleFinish, ReturnTransitionID: returnID,
	}
	if err := canonicalLifecycle(old.Schema); err != nil {
		t.Fatal(err)
	}
	next := withoutDisplayMetadata(old)
	next.Schema.Lifecycle.Transitions[2].Name = "退回草稿"
	if err := compatibleUpdate(old, next); err != nil {
		t.Fatal(err)
	}
	next.Schema.Lifecycle.Transitions[2].To = lifecycleDone
	if err := compatibleUpdate(old, next); err == nil {
		t.Fatal("published approval accepted a different transition target")
	}
	next.Schema.Lifecycle.Stages[1].Approval.ApproveTransitionID = lifecycleSubmit
	if err := canonicalLifecycle(next.Schema); err == nil {
		t.Fatal("approval accepted a transition starting in another stage")
	}
}

func TestStageApprovalSelectorsAndModes(t *testing.T) {
	for _, kind := range []string{"account", "role", "group"} {
		d := lifecycleSchema()
		back := contracts.NewID()
		d.Schema.Lifecycle.Transitions = append(d.Schema.Lifecycle.Transitions, contracts.LifecycleTransition{ID: back, Name: "退回", From: lifecycleReview, To: lifecycleDraft})
		approval := &contracts.LifecycleApproval{Mode: "all", ApproveTransitionID: lifecycleFinish, ReturnTransitionID: back}
		switch kind {
		case "account":
			approval.Assignee = contracts.NewID()
		case "role":
			approval.AssigneeRoleID = contracts.NewID()
		case "group":
			approval.AssigneeUserGroupID = contracts.NewID()
		}
		d.Schema.Lifecycle.Stages[1].Approval = approval
		if err := canonicalLifecycle(d.Schema); err != nil {
			t.Fatalf("%s: %v", kind, err)
		}
		next := withoutDisplayMetadata(d)
		next.Schema.Lifecycle.Stages[1].Approval.Mode = "any"
		if err := compatibleUpdate(d, next); err == nil {
			t.Fatal("published decision mode changed")
		}
		approval.AssigneeRoleID = contracts.NewID()
		approval.AssigneeUserGroupID = contracts.NewID()
		if err := canonicalLifecycle(d.Schema); err == nil {
			t.Fatal("combined selectors accepted")
		}
	}
}

func TestStageApprovalReminderPlan(t *testing.T) {
	makeDefinition := func() contracts.Definition {
		d := lifecycleSchema()
		back := contracts.NewID()
		d.Schema.Lifecycle.Transitions = append(d.Schema.Lifecycle.Transitions, contracts.LifecycleTransition{ID: back, Name: "退回", From: lifecycleReview, To: lifecycleDraft})
		d.Schema.Lifecycle.Stages[1].Approval = &contracts.LifecycleApproval{Assignee: contracts.NewID(), ApproveTransitionID: lifecycleFinish, ReturnTransitionID: back}
		return d
	}
	for _, plan := range [][3]int{{0, 0, 0}, {5, 0, 1}, {60, 60, 3}, {10080, 10080, 20}} {
		d := makeDefinition()
		a := d.Schema.Lifecycle.Stages[1].Approval
		a.ReminderAfterMinutes, a.ReminderEveryMinutes, a.ReminderLimit = plan[0], plan[1], plan[2]
		if err := canonicalLifecycle(d.Schema); err != nil {
			t.Fatalf("valid plan %v: %v", plan, err)
		}
	}
	for _, plan := range [][3]int{{5, 0, 0}, {0, 5, 1}, {4, 5, 1}, {5, 4, 2}, {5, 5, 21}, {10081, 5, 1}, {5, 10081, 2}, {5, 0, 2}, {5, 5, -1}} {
		d := makeDefinition()
		a := d.Schema.Lifecycle.Stages[1].Approval
		a.ReminderAfterMinutes, a.ReminderEveryMinutes, a.ReminderLimit = plan[0], plan[1], plan[2]
		if canonicalLifecycle(d.Schema) == nil {
			t.Fatalf("invalid plan accepted: %v", plan)
		}
	}
	old := makeDefinition()
	next := withoutDisplayMetadata(old)
	next.Schema.Lifecycle.Stages[1].Approval.ReminderAfterMinutes = 60
	next.Schema.Lifecycle.Stages[1].Approval.ReminderEveryMinutes = 60
	next.Schema.Lifecycle.Stages[1].Approval.ReminderLimit = 3
	if err := compatibleUpdate(old, next); err != nil {
		t.Fatalf("future reminder plan rejected: %v", err)
	}
}

func TestLifecycleKeepsStableIDsAndNormalizesNames(t *testing.T) {
	d := lifecycleSchema()
	d.Schema.Lifecycle.Stages[1].NotifyAccountIDs = []string{strings.ToUpper(lifecycleDone), lifecycleDraft}
	d.Schema.Lifecycle.Stages[1].Name = " 审核中 "
	d.Schema.Lifecycle.Transitions[0].Name = "提交 审核"
	if err := canonicalDefinition(&d, false); err != nil {
		t.Fatalf("lifecycle rejected: %v", err)
	}
	l := d.Schema.Lifecycle
	if l.Stages[1].Name != "审核中" || l.Transitions[0].Name != "提交 审核" {
		t.Fatalf("lifecycle not normalized: %+v", l)
	}
	if ids := l.Stages[1].NotifyAccountIDs; len(ids) != 2 || ids[0] != lifecycleDraft || ids[1] != lifecycleDone {
		t.Fatalf("stage recipients were not canonicalized: %v", ids)
	}
	if l.Stages[0].ID != lifecycleDraft || l.Transitions[1].ID != lifecycleFinish {
		t.Fatal("canonicalization rewrote stable IDs")
	}
}

func TestLifecycleRejectsUnsupportedDeclarations(t *testing.T) {
	cases := map[string]func(*contracts.SchemaLifecycle){
		"invalid notification account": func(l *contracts.SchemaLifecycle) {
			l.Stages[0].NotifyAccountIDs = []string{"invalid"}
		},
		"duplicate notification account": func(l *contracts.SchemaLifecycle) {
			l.Stages[0].NotifyAccountIDs = []string{lifecycleDone, strings.ToUpper(lifecycleDone)}
		},
		"too many notification accounts": func(l *contracts.SchemaLifecycle) {
			for range contracts.MaxLifecycleStageRecipients + 1 {
				l.Stages[0].NotifyAccountIDs = append(l.Stages[0].NotifyAccountIDs, contracts.NewID())
			}
		},
		"no stages": func(l *contracts.SchemaLifecycle) { l.Stages = nil },
		"too many stages": func(l *contracts.SchemaLifecycle) {
			for i := 0; i <= contracts.MaxLifecycleStages; i++ {
				l.Stages = append(l.Stages, contracts.LifecycleStage{ID: contracts.NewID(), Name: "补充阶段" + strings.Repeat("甲", i)})
			}
		},
		"unknown initial": func(l *contracts.SchemaLifecycle) { l.InitialStageID = lifecycleFinish },
		"duplicate name":  func(l *contracts.SchemaLifecycle) { l.Stages[1].Name = " 草稿 " },
		"empty stage id":  func(l *contracts.SchemaLifecycle) { l.Stages[1].ID = "" },
		"bad stage id":    func(l *contracts.SchemaLifecycle) { l.Stages[1].ID = "stage-2" },
		"long stage name": func(l *contracts.SchemaLifecycle) {
			l.Stages[1].Name = strings.Repeat("状", contracts.MaxLifecycleNameRunes+1)
		},
		"unknown target":  func(l *contracts.SchemaLifecycle) { l.Transitions[1].To = contracts.NewID() },
		"self transition": func(l *contracts.SchemaLifecycle) { l.Transitions[1].To = l.Transitions[1].From },
		"duplicate move":  func(l *contracts.SchemaLifecycle) { l.Transitions[1].Name = "提交审核" },
		"too many moves": func(l *contracts.SchemaLifecycle) {
			for i := 0; i <= contracts.MaxLifecycleTransitions; i++ {
				l.Transitions = append(l.Transitions, contracts.LifecycleTransition{ID: contracts.NewID(), Name: "流转" + strings.Repeat("甲", i), From: lifecycleReview, To: lifecycleDone})
			}
		},
	}
	for name, mutate := range cases {
		t.Run(name, func(t *testing.T) {
			d := lifecycleSchema()
			mutate(d.Schema.Lifecycle)
			if err := canonicalDefinition(&d, false); err == nil {
				t.Fatal("unsupported lifecycle accepted")
			}
		})
	}
}

func TestLifecycleIsRejectedOnExternalMappings(t *testing.T) {
	d := lifecycleSchema()
	d.Schema.Mode = "db_2_schema"
	d.Schema.StorageBinding = &contracts.StorageBinding{DataSourceID: lifecycleDraft, Table: "devices"}
	if err := canonicalDefinition(&d, false); err == nil || !strings.Contains(err.Error(), "生命周期") {
		t.Fatalf("mapped schema accepted a platform lifecycle: %v", err)
	}
}

func copyDefinition(d contracts.Definition) contracts.Definition {
	raw, _ := json.Marshal(d)
	var out contracts.Definition
	_ = json.Unmarshal(raw, &out)
	return out
}

func TestLifecycleEditsNeedNoMigrationWhileStructureStillDoes(t *testing.T) {
	old := lifecycleSchema()
	edited := copyDefinition(old)
	edited.Description = "补充说明"
	edited.Schema.Lifecycle.Stages[2].Name = "已归档"
	edited.Schema.Lifecycle.Transitions = edited.Schema.Lifecycle.Transitions[:1]
	if err := compatibleUpdate(old, edited); err != nil {
		t.Fatalf("lifecycle edit demanded a migration: %v", err)
	}
	structural := copyDefinition(old)
	structural.Schema.Properties[0].DataType = "int64"
	if err := compatibleUpdate(old, structural); err == nil {
		t.Fatal("field type change bypassed migration")
	}
}
