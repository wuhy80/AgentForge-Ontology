package metadata

import (
	"testing"

	c "github.com/wuhy80/AgentForge-Ontology/contracts"
)

func TestPublishedWriteFieldMigration(t *testing.T) {
	old := writingFunction()
	old.Function.DataWrite[0].FieldBindings = map[string]string{"script-key": "first"}
	model := validSchema()
	model.ID = old.Function.DataWrite[0].SchemaID
	model.TenantID = old.TenantID
	model.Schema.Properties = []c.Property{{ID: "first", DataType: "string"}, {ID: "second", DataType: "string"}, {ID: "amount", DataType: "decimal"}, {ID: "retired", DataType: "string", Deprecated: true}}
	next := writingFunction()
	next.Function.DataWrite[0].FieldBindings = map[string]string{"script-key": "second"}
	if err := compatibleUpdate(old, next); err != nil {
		t.Fatal(err)
	}
	verify := func(target string, valid bool) {
		next.Function.DataWrite[0].FieldBindings = map[string]string{"script-key": target}
		err := validateDataWriteTarget(next, model, next.Function.DataWrite[0], old.Function)
		if (err == nil) != valid {
			t.Fatalf("field %q validity %v: %v", target, valid, err)
		}
	}
	verify("second", true)
	verify("retired", false)
	verify("amount", false)
	verify("missing", false)
	for _, bindings := range []map[string]string{nil, {"script-key": "second", "new-key": "amount"}} {
		next.Function.DataWrite[0].FieldBindings = bindings
		if compatibleUpdate(old, next) == nil {
			t.Fatal("expanded script scope accepted")
		}
	}
}
