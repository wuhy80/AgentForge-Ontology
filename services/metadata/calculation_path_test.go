package metadata

import (
	"reflect"
	"sort"
	"testing"

	c "github.com/wuhy80/AgentForge-Ontology/contracts"
)

func TestCalculationPathDependencyAndRetirementReferences(t *testing.T) {
	r := &c.CalculationRelation{FieldID: "final-amount", Path: []c.CalculationRelationStep{
		{LinkID: "first", NeighborSchemaID: "middle", Where: &c.Expression{Op: "isNull", Field: "middle-condition"}},
		{LinkID: "second", NeighborSchemaID: "final", Where: &c.Expression{Op: "isNull", Field: "final-condition"}},
		{LinkID: "second", NeighborSchemaID: "middle", Where: &c.Expression{Op: "isNotNull", Field: "another-middle-condition"}},
		{LinkID: "second", NeighborSchemaID: "final"},
	}}
	d := c.Definition{ID: "source", Schema: &c.Schema{Properties: []c.Property{{Calculation: &c.Calculation{Expression: c.CalculationExpression{Relation: r}}}}}}
	ids := dependencyIDs(d)
	sort.Strings(ids)
	if !reflect.DeepEqual(ids, []string{"first", "second"}) {
		t.Fatalf("path dependencies missing or duplicated: %v", ids)
	}
	reasons := definitionReferenceReasons(d)
	if len(reasons) != 2 || !reflect.DeepEqual(reasons["first"], []string{"relation-calculation"}) || !reflect.DeepEqual(reasons["second"], []string{"relation-calculation"}) {
		t.Fatalf("path reference reasons missing: %v", reasons)
	}
	entries := []impactDefinition{{d: d}, {d: d}}
	for _, item := range []struct {
		id   string
		want map[string]bool
	}{
		{"middle", map[string]bool{"middle-condition": true, "another-middle-condition": true}},
		{"final", map[string]bool{"final-amount": true, "final-condition": true}},
		{"unrelated", map[string]bool{}},
	} {
		refs, err := calculationRetirementReferences(c.Definition{ID: item.id}, entries)
		if err != nil || !reflect.DeepEqual(refs, item.want) {
			t.Fatalf("retirement references for %s: %v %v", item.id, refs, err)
		}
	}
	r.Path[0].Where.Parameter = "bad"
	if _, err := calculationRetirementReferences(c.Definition{ID: "middle"}, entries); err == nil {
		t.Fatal("invalid intermediate condition ignored during retirement")
	}
}
