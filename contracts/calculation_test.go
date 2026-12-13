package contracts

import (
	"encoding/json"
	"slices"
	"strings"
	"testing"
)

func TestRelationCalculationOperationsAndConditionShape(t *testing.T) {
	field := Property{ID: "result", DataType: "decimal", Precision: 38, Scale: 3, ReadOnly: true, Nullable: true,
		Calculation: &Calculation{Strategy: "virtual", Expression: CalculationExpression{Relation: &CalculationRelation{
			LinkID: NewID(), Direction: "out", NeighborSchemaID: NewID(), Where: &Expression{Op: "eq", Field: "flag", Value: json.RawMessage(`true`)},
		}}}}
	schema := &Schema{Mode: "schema_2_db", StorageLayout: "single", Properties: []Property{field}}
	expression := &schema.Properties[0].Calculation.Expression
	for _, op := range []string{"count", "sum", "avg", "min", "max"} {
		expression.Op, expression.Relation.FieldID = op, ""
		if op != "count" {
			expression.Relation.FieldID = "amount"
		}
		if err := ValidateCalculations(schema); err != nil {
			t.Fatalf("valid %s rejected: %v", op, err)
		}
	}
	for _, change := range []func(){
		func() { expression.Op = "median" },
		func() { expression.Op, expression.Relation.FieldID = "count", "amount" },
		func() { expression.Op, expression.Relation.FieldID = "avg", "" },
		func() { expression.Relation.Where.Parameter = "unbound" },
		func() { expression.Relation.Where.Value = json.RawMessage(`{"nested":true}`) },
	} {
		expression.Op, expression.Relation.FieldID = "avg", "amount"
		expression.Relation.Where = &Expression{Op: "eq", Field: "flag", Value: json.RawMessage(`true`)}
		change()
		if err := ValidateCalculations(schema); err == nil {
			t.Fatal("invalid relation calculation accepted")
		}
	}
}

func TestCalculationConditionsTypesAndStableReferences(t *testing.T) {
	schema := &Schema{Properties: []Property{
		{ID: "amount", DataType: "decimal", Precision: 21, Scale: 3},
		{ID: "count", DataType: "int64"}, {ID: "flag", DataType: "boolean"},
		{ID: "text", DataType: "longtext"}, {ID: "file", DataType: "string", FileKind: "file"},
		{ID: "calculated", DataType: "decimal", Calculation: &Calculation{}},
		{ID: "retired", DataType: "string", Deprecated: true},
		{ID: "choice", DataType: "string", EnumID: "enum", EnumETag: "current", EnumValues: []EnumValue{{Code: "old", Deprecated: true}}},
	}}
	where := &Expression{Op: "and", Args: []Expression{
		{Op: "gt", Field: "amount", Value: json.RawMessage(`"9007199254740993.001"`)},
		{Op: "not", Args: []Expression{{Op: "isNull", Field: "count"}}},
		{Op: "in", Field: "choice", Value: json.RawMessage(`["old"]`)},
		{Op: "isNotNull", Field: "amount"},
	}}
	ids, err := CalculationConditionFields(schema, where, true)
	if err != nil || !slices.Equal(ids, []string{"amount", "count", "choice"}) {
		t.Fatalf("stable references = %v, %v", ids, err)
	}
	for _, e := range []Expression{
		{Op: "gt", Field: "amount", Value: json.RawMessage(`9007199254740993.001`)},
		{Op: "eq", Field: "amount", Value: json.RawMessage(`"9007199254740993.0001"`)},
		{Op: "eq", Field: "count", Value: json.RawMessage(`"9223372036854775808"`)},
		{Op: "eq", Field: "amount", Value: json.RawMessage(`null`)},
		{Op: "gt", Field: "flag", Value: json.RawMessage(`true`)},
		{Op: "in", Field: "flag", Value: json.RawMessage(`["true"]`)},
		{Op: "eq", Field: "text", Value: json.RawMessage(`"x"`)},
		{Op: "isNull", Field: "file"}, {Op: "isNull", Field: "calculated"},
		{Op: "isNull", Field: "retired"}, {Op: "isNull", Field: "missing"},
		{Op: "eq", Field: "choice", Value: json.RawMessage(`"unknown"`)},
		{Op: "lt", Field: "choice", Value: json.RawMessage(`"old"`)},
		{Op: "isNull", Field: "amount", Value: json.RawMessage(`null`)},
		{Op: "isNull", Field: "amount", Parameter: "x"},
		{Op: "isNull", Field: "amount", ValueRef: &PermissionValueRef{}},
		{Op: "and", Args: []Expression{}},
		{Op: "not", Args: []Expression{{Op: "isNull", Field: "amount"}, {Op: "isNull", Field: "flag"}}},
		{Op: "eq", Field: "flag", Value: json.RawMessage(`true`), Args: []Expression{{}}},
	} {
		if _, err := CalculationConditionFields(schema, &e, true); err == nil {
			t.Fatalf("invalid condition accepted: %+v", e)
		}
	}
	if ids, err := CalculationConditionFields(schema, nil, true); err != nil || len(ids) != 0 {
		t.Fatal("omitted condition should remain compatible")
	}
}

func TestCalculationConditionBudgets(t *testing.T) {
	leaf := Expression{Op: "isNull", Field: "field"}
	for _, count := range []int{63, 64} {
		e := &Expression{Op: "and", Args: make([]Expression, count)}
		for i := range e.Args {
			e.Args[i] = leaf
		}
		_, err := CalculationConditionFields(nil, e, false)
		if (err == nil) != (count == 63) {
			t.Fatalf("%d nodes accepted=%v", count+1, err == nil)
		}
	}
	deep := leaf
	for depth := 1; depth <= 5; depth++ {
		deep = Expression{Op: "not", Args: []Expression{deep}}
		_, err := CalculationConditionFields(nil, &deep, false)
		if (err == nil) != (depth <= 4) {
			t.Fatalf("depth %d accepted=%v", depth, err == nil)
		}
	}
	for _, size := range []int{20, 21} {
		e := &Expression{Op: "in", Field: "field", Value: json.RawMessage(`[` + strings.TrimSuffix(strings.Repeat(`"x",`, size), ",") + `]`)}
		_, err := CalculationConditionFields(nil, e, false)
		if (err == nil) != (size <= 20) {
			t.Fatalf("set size %d accepted=%v", size, err == nil)
		}
	}
}
