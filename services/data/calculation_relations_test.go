package data

import (
	"context"
	"errors"
	"testing"

	c "github.com/wuhy80/AgentForge-Ontology/contracts"
)

func TestRelationCalculationConditionAuthorization(t *testing.T) {
	f := newTransactionLinkFixture(t)
	field := c.Property{ID: c.NewID(), Name: "可见金额平均", DataType: "decimal", Nullable: true, ReadOnly: true, Precision: 24, Scale: 3,
		Calculation: &c.Calculation{Strategy: "virtual", Expression: c.CalculationExpression{Op: "avg", Relation: &c.CalculationRelation{
			LinkID: f.link.Definition.ID, Direction: "out", NeighborSchemaID: f.target.Definition.ID, FieldID: testFieldPrice,
			Where: &c.Expression{Op: "and", Args: []c.Expression{{Op: "gt", Field: testFieldPrice, Value: raw("1.001")}, {Op: "eq", Field: testFieldDept, Value: raw("visible")}}},
		}}}}
	base := f.authorize
	f.authorize = func(r c.AuthorizationRequest) c.Decision {
		d := base(r)
		if r.Operation == "instance.query" && r.ResourceID == f.target.Definition.ID {
			d.ReadFields = []string{testFieldPrice}
		}
		return d
	}
	_, err := f.h.planRelationCalculations(context.Background(), f.p, f.source, []c.Property{field}, false)
	var failure *apiError
	if !errors.As(err, &failure) || failure.status != 403 {
		t.Fatalf("hidden condition accepted in projection: %v", err)
	}
	plans, err := f.h.planRelationCalculations(context.Background(), f.p, f.source, []c.Property{field}, true)
	if err != nil || len(plans) != 0 {
		t.Fatalf("implicit detail did not hide protected result: %v", err)
	}
	f.authorize = base
	plans, err = f.h.planRelationCalculations(context.Background(), f.p, f.source, []c.Property{field}, false)
	if err != nil || len(plans) != 1 {
		t.Fatalf("authorized condition rejected: %v", err)
	}
	before := rollupDecision(base(c.AuthorizationRequest{}), plans)
	f.authorize = func(r c.AuthorizationRequest) c.Decision {
		d := base(r)
		if r.Operation == "instance.query" {
			d.State = "changed"
		}
		return d
	}
	if err = f.h.recheckRollups(context.Background(), f.p, plans); !errors.As(err, &failure) || failure.status != 409 {
		t.Fatalf("revoked aggregate scope accepted: %v", err)
	}
	after, err := f.h.planRelationCalculations(context.Background(), f.p, f.source, []c.Property{field}, false)
	if err != nil || before.State == rollupDecision(base(c.AuthorizationRequest{}), after).State {
		t.Fatal("aggregate authorization change did not change cursor binding")
	}
}

func TestRelationCalculationRejectsUnsupportedConditionAndInput(t *testing.T) {
	for _, name := range []string{"parameter", "deep", "alias", "calculated", "retired", "operator"} {
		t.Run(name, func(t *testing.T) {
			f := newTransactionLinkFixture(t)
			ref := &c.CalculationRelation{LinkID: f.link.Definition.ID, Direction: "out", NeighborSchemaID: f.target.Definition.ID, FieldID: testFieldPrice,
				Where: &c.Expression{Op: "eq", Field: testFieldCode, Value: raw("A")}}
			switch name {
			case "parameter":
				ref.Where.Parameter = "unsafe"
			case "deep":
				for range 6 {
					ref.Where = &c.Expression{Op: "not", Args: []c.Expression{*ref.Where}}
				}
			case "alias":
				ref.Where.Field = "设备编码"
			case "calculated":
				f.target.Definition.Schema.Properties[1].Calculation = &c.Calculation{Strategy: "virtual"}
				f.definitions[f.target.Definition.ID] = f.target
			case "retired":
				f.target.Definition.Schema.Properties[0].Deprecated = true
				f.definitions[f.target.Definition.ID] = f.target
			case "operator":
				ref.Where.Op = "startsWith"
			}
			field := c.Property{ID: c.NewID(), Calculation: &c.Calculation{Strategy: "virtual", Expression: c.CalculationExpression{Op: "sum", Relation: ref}}}
			if _, err := f.h.planRelationCalculations(context.Background(), f.p, f.source, []c.Property{field}, false); err == nil {
				t.Fatal("unsupported condition or operand accepted")
			}
		})
	}
}

func TestCalculationPathRequiresEveryHop(t *testing.T) {
	for _, denied := range []string{"link", "middle-definition", "middle-query", "final-query"} {
		t.Run(denied, func(t *testing.T) {
			f := newTransactionLinkFixture(t)
			field := c.Property{ID: c.NewID(), Calculation: &c.Calculation{Strategy: "virtual", Expression: c.CalculationExpression{Op: "count", Relation: &c.CalculationRelation{Path: []c.CalculationRelationStep{
				{LinkID: f.link.Definition.ID, Direction: "out", NeighborSchemaID: f.target.Definition.ID},
				{LinkID: f.link.Definition.ID, Direction: "in", NeighborSchemaID: f.source.Definition.ID},
			}}}}}
			base := f.authorize
			f.authorize = func(r c.AuthorizationRequest) c.Decision {
				d := base(r)
				if denied == "link" && r.Operation == "link.query" ||
					denied == "middle-definition" && r.Operation == "definition.read" && r.ResourceID == f.target.Definition.ID ||
					denied == "middle-query" && r.Operation == "instance.query" && r.ResourceID == f.target.Definition.ID ||
					denied == "final-query" && r.Operation == "instance.query" && r.ResourceID == f.source.Definition.ID {
					d.Allow = false
				}
				return d
			}
			_, err := f.h.planRelationCalculations(context.Background(), f.p, f.source, []c.Property{field}, false)
			var failure *apiError
			if !errors.As(err, &failure) || failure.status != 403 {
				t.Fatalf("missing %s authority accepted: %v", denied, err)
			}
			plans, err := f.h.planRelationCalculations(context.Background(), f.p, f.source, []c.Property{field}, true)
			if err != nil || len(plans) != 0 {
				t.Fatalf("implicit multi-hop result exposed: %v", err)
			}
		})
	}
}
