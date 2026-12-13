package contracts

import (
	"encoding/json"
	"strings"
	"testing"
)

func calculationPathSchema(length int) *Schema {
	r := &CalculationRelation{FieldID: "final-amount"}
	r.Path = make([]CalculationRelationStep, length)
	for i := range r.Path {
		r.Path[i] = CalculationRelationStep{LinkID: NewID(), Direction: "out", NeighborSchemaID: NewID(), Where: &Expression{Op: "isNotNull", Field: "flag"}}
	}
	return &Schema{Mode: "schema_2_db", StorageLayout: "single", Properties: []Property{{
		ID: "total", Name: "路径汇总", DataType: "decimal", Precision: 30, Scale: 3, Nullable: true, ReadOnly: true,
		Calculation: &Calculation{Strategy: "virtual", Expression: CalculationExpression{Op: "sum", Relation: r}},
	}}}
}

func TestCalculationPathShapeAndCompatibility(t *testing.T) {
	for length := 2; length <= MaxCalculationRelationHops; length++ {
		s := calculationPathSchema(length)
		r := s.Properties[0].Calculation.Expression.Relation
		if err := ValidateCalculations(s); err != nil {
			t.Fatalf("%d-hop path rejected: %v", length, err)
		}
		if len(r.Steps()) != length {
			t.Fatal("path steps lost")
		}
		b, _ := json.Marshal(r)
		if strings.Contains(string(b), `"linkId":""`) || strings.Contains(string(b), `"direction":""`) || strings.Contains(string(b), `"neighborSchemaId":""`) {
			t.Fatal("path encoding unexpectedly carried a legacy locator")
		}
		var restored CalculationRelation
		if err := json.Unmarshal(b, &restored); err != nil || restored.ValidatePath() != nil || len(restored.Steps()) != length {
			t.Fatalf("path round trip failed: %s %v", b, err)
		}
	}
	legacy := CalculationRelation{LinkID: NewID(), Direction: "in", NeighborSchemaID: NewID(), Where: &Expression{Op: "isNull", Field: "flag"}}
	if legacy.ValidatePath() != nil || len(legacy.Steps()) != 1 || legacy.Steps()[0].Where != legacy.Where {
		t.Fatal("legacy single-hop encoding changed")
	}
	// A repeated Link is finite because the full path, never recursion, controls
	// traversal. Metadata additionally checks each actual endpoint and direction.
	s := calculationPathSchema(4)
	r := s.Properties[0].Calculation.Expression.Relation
	r.Path[1] = r.Path[0]
	if err := ValidateCalculations(s); err != nil {
		t.Fatal("finite repeated Link rejected", err)
	}
	for _, op := range []string{"count", "sum", "avg", "min", "max"} {
		s.Properties[0].Calculation.Expression.Op = op
		r.FieldID = "final-amount"
		if op == "count" {
			r.FieldID = ""
		}
		if err := ValidateCalculations(s); err != nil {
			t.Fatalf("%s path rejected: %v", op, err)
		}
	}
}

func TestCalculationPathRejectsAmbiguityAndBudgets(t *testing.T) {
	for name, mutate := range map[string]func(*CalculationRelation){
		"empty":        func(r *CalculationRelation) { r.Path = []CalculationRelationStep{} },
		"one":          func(r *CalculationRelation) { r.Path = r.Path[:1] },
		"five":         func(r *CalculationRelation) { r.Path = append(r.Path, r.Path[:2]...) },
		"legacy-link":  func(r *CalculationRelation) { r.LinkID = NewID() },
		"legacy-dir":   func(r *CalculationRelation) { r.Direction = "out" },
		"legacy-model": func(r *CalculationRelation) { r.NeighborSchemaID = NewID() },
		"legacy-where": func(r *CalculationRelation) { r.Where = &Expression{Op: "isNull", Field: "flag"} },
		"direction":    func(r *CalculationRelation) { r.Path[1].Direction = "both" },
		"link":         func(r *CalculationRelation) { r.Path[1].LinkID = "missing" },
		"model":        func(r *CalculationRelation) { r.Path[1].NeighborSchemaID = "missing" },
		"condition":    func(r *CalculationRelation) { r.Path[1].Where.Parameter = "unbound" },
	} {
		t.Run(name, func(t *testing.T) {
			s := calculationPathSchema(3)
			mutate(s.Properties[0].Calculation.Expression.Relation)
			if err := ValidateCalculations(s); err == nil {
				t.Fatal("invalid path accepted")
			}
		})
	}
}
