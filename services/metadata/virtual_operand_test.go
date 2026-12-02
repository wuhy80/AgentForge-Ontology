package metadata

import (
	"encoding/json"
	"testing"

	c "github.com/wuhy80/AgentForge-Ontology/contracts"
)

func TestPublishedVirtualFieldCanSwitchOperands(t *testing.T) {
	old := validSchema()
	old.Schema.Properties = append(old.Schema.Properties,
		c.Property{ID: "left", Name: "旧金额", DataType: "int64"},
		c.Property{ID: "right", Name: "新金额", DataType: "int64"},
		c.Property{ID: "result", Name: "总金额", DataType: "decimal", Nullable: true, ReadOnly: true, Precision: 24,
			Calculation: &c.Calculation{Strategy: "virtual", Expression: c.CalculationExpression{
				Op: "add", Args: []c.CalculationField{{FieldID: "left"}, {FieldID: "left"}},
			}}},
	)
	raw, err := json.Marshal(old)
	if err != nil {
		t.Fatal(err)
	}
	var next c.Definition
	if err := json.Unmarshal(raw, &next); err != nil {
		t.Fatal(err)
	}
	calculated := &next.Schema.Properties[3]
	calculated.Calculation.Expression.Args[0].FieldID = "right"
	if err := c.ValidateCalculations(next.Schema); err != nil {
		t.Fatal(err)
	}
	if err := compatibleUpdate(old, next); err != nil {
		t.Fatal(err)
	}
	calculated.Calculation.Expression.Op = "multiply"
	if err := compatibleUpdate(old, next); err == nil {
		t.Fatal("published virtual field accepted a changed operation")
	}
	calculated.Calculation.Expression.Op = "add"
	calculated.Calculation.Expression.Args[0].FieldID = "result"
	if err := c.ValidateCalculations(next.Schema); err == nil {
		t.Fatal("virtual formula accepted itself as an operand")
	}
}
