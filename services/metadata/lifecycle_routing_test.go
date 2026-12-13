package metadata

import (
	c "github.com/wuhy80/AgentForge-Ontology/contracts"
	"testing"
)

func routingDefinition() c.Definition {
	d := lifecycleSchema()
	a, b := c.NewID(), c.NewID()
	d.Schema.Lifecycle.Transitions = append(d.Schema.Lifecycle.Transitions, c.LifecycleTransition{ID: a, Name: "需审核", From: lifecycleReview, To: lifecycleDone}, c.LifecycleTransition{ID: b, Name: "退回", From: lifecycleReview, To: lifecycleDraft})
	d.Schema.Lifecycle.Stages[1].Routing = &c.LifecycleRouting{Branches: []c.LifecycleBranch{{TransitionID: a, When: c.Expression{Op: "eq", Field: d.Schema.Properties[0].ID, Value: []byte(`"需要"`)}}}, DefaultTransitionID: b}
	return d
}

func TestLifecycleRoutingValidation(t *testing.T) {
	d := routingDefinition()
	if err := canonicalLifecycle(d.Schema); err != nil {
		t.Fatal(err)
	}
	for _, change := range []func(*c.Definition){
		func(d *c.Definition) { d.Schema.Lifecycle.InitialStageID = lifecycleReview },
		func(d *c.Definition) { d.Schema.Lifecycle.Stages[1].ComputeFunctionID = c.NewID() },
		func(d *c.Definition) { d.Schema.Lifecycle.Stages[1].Routing.DefaultTransitionID = lifecycleSubmit },
		func(d *c.Definition) {
			d.Schema.Lifecycle.Stages[1].Routing.Branches[0].TransitionID = d.Schema.Lifecycle.Stages[1].Routing.DefaultTransitionID
		},
		func(d *c.Definition) { d.Schema.Lifecycle.Stages[1].Routing.Branches[0].When.Field = "missing" },
		func(d *c.Definition) { d.Schema.Lifecycle.Stages[1].Routing.Branches[0].When.Parameter = "caller" },
		func(d *c.Definition) {
			d.Schema.Lifecycle.Stages[1].Routing.Branches[0].When.Args = []c.Expression{{Op: "eq"}}
		},
	} {
		candidate := routingDefinition()
		change(&candidate)
		if canonicalLifecycle(candidate.Schema) == nil {
			t.Fatal("invalid routing accepted")
		}
	}
	next := withoutDisplayMetadata(d)
	next.Schema.Lifecycle.Stages[1].Routing.Branches[0].When.Value = []byte(`"另外"`)
	if compatibleUpdate(d, next) == nil {
		t.Fatal("published routing mutated")
	}
	next = withoutDisplayMetadata(d)
	next.Schema.Lifecycle.Stages[1].Name = "新名称"
	if err := compatibleUpdate(d, next); err != nil {
		t.Fatal(err)
	}
}

func TestLifecycleRoutingRejectsCyclesAndDeepChains(t *testing.T) {
	for count := 2; count <= 9; count++ {
		d := routingDefinition()
		l := d.Schema.Lifecycle
		previous := lifecycleReview
		for i := 1; i < count; i++ {
			id, a, b := c.NewID(), c.NewID(), c.NewID()
			l.Stages = append(l.Stages, c.LifecycleStage{ID: id, Name: id, Routing: &c.LifecycleRouting{Branches: []c.LifecycleBranch{{TransitionID: a, When: l.Stages[1].Routing.Branches[0].When}}, DefaultTransitionID: b}})
			for j := range l.Transitions {
				if l.Transitions[j].From == previous && l.Transitions[j].ID != lifecycleFinish {
					l.Transitions[j].To = id
				}
			}
			l.Transitions = append(l.Transitions, c.LifecycleTransition{ID: a, Name: a, From: id, To: lifecycleDone}, c.LifecycleTransition{ID: b, Name: b, From: id, To: lifecycleDraft})
			previous = id
		}
		err := canonicalLifecycle(d.Schema)
		if (err == nil) != (count <= 8) {
			t.Fatalf("chain %d accepted=%v", count, err == nil)
		}
		for i := range l.Transitions {
			if l.Transitions[i].From == previous {
				l.Transitions[i].To = lifecycleReview
			}
		}
		if canonicalLifecycle(d.Schema) == nil {
			t.Fatal("cycle accepted")
		}
	}
}
