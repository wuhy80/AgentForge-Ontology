package metadata

import (
	"encoding/json"
	"testing"

	c "github.com/wuhy80/AgentForge-Ontology/contracts"
)

func TestCalculationLinkFieldsAndConditionalRetirement(t *testing.T) {
	schema := &c.Schema{Mode: "schema_2_db", StorageLayout: "single", Properties: []c.Property{
		{ID: "amount", DataType: "decimal", Precision: 21, Scale: 3},
		{ID: "choice", DataType: "string", EnumID: "enum", EnumETag: "current", EnumValues: []c.EnumValue{{Code: "old", Deprecated: true}}},
		{ID: "retired", DataType: "string", Deprecated: true},
	}}
	relation := &c.CalculationRelation{FieldID: "amount", Where: &c.Expression{Op: "eq", Field: "choice", Value: json.RawMessage(`"old"`)}}
	if err := validateCalculationLinkFields(schema, relation); err != nil {
		t.Fatal("numeric input and readable historic code rejected", err)
	}
	for _, e := range []c.Expression{
		{Op: "isNull", Field: "retired"},
		{Op: "eq", Field: "choice", Value: json.RawMessage(`"unknown"`)},
		{Op: "eq", Field: "amount", Value: json.RawMessage(`1.001`)},
	} {
		relation.Where = &e
		if err := validateCalculationLinkFields(schema, relation); err == nil {
			t.Fatalf("invalid neighbor condition accepted: %+v", e)
		}
	}
	relation.Where = nil
	relation.FieldID = "choice"
	if err := validateCalculationLinkFields(schema, relation); err == nil {
		t.Fatal("non numeric aggregate input accepted")
	}
	relation.FieldID = ""
	schema.StorageBinding = &c.StorageBinding{}
	if err := validateCalculationLinkFields(schema, relation); err == nil {
		t.Fatal("mapped neighbor accepted")
	}

	property := func(neighbor, amount, condition string) c.Property {
		return c.Property{Calculation: &c.Calculation{Expression: c.CalculationExpression{Relation: &c.CalculationRelation{
			NeighborSchemaID: neighbor, FieldID: amount, Where: &c.Expression{Op: "and", Args: []c.Expression{{Op: "isNull", Field: condition}}},
		}}}}
	}
	next := c.Definition{ID: "target", Schema: &c.Schema{Properties: []c.Property{property("target", "own-amount", "own-condition")}}}
	entries := []impactDefinition{
		{d: c.Definition{ID: "other", Schema: &c.Schema{Properties: []c.Property{property("target", "amount", "condition"), property("unrelated", "unrelated", "unrelated")}}}},
		{d: c.Definition{ID: "target", Schema: &c.Schema{Properties: []c.Property{property("target", "replaced", "replaced")}}}},
	}
	refs, err := calculationRetirementReferences(next, entries)
	if err != nil || len(refs) != 4 || !refs["amount"] || !refs["condition"] || !refs["own-amount"] || !refs["own-condition"] || refs["replaced"] || refs["unrelated"] {
		t.Fatalf("unexpected retirement references: %v, %v", refs, err)
	}
	entries[0].d.Schema.Properties[0].Calculation.Expression.Relation.Where.Parameter = "invalid"
	if _, err := calculationRetirementReferences(next, entries); err == nil {
		t.Fatal("invalid persisted condition allowed retirement scan to proceed")
	}
}
