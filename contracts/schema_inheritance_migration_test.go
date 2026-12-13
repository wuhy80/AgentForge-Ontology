package contracts

import (
	"encoding/json"
	"testing"
)

func TestSingleSchemaMigrationCannotChangeInheritance(t *testing.T) {
	base := NewID()
	old := Definition{ID: NewID(), TenantID: "tenant", Kind: KindSchema, Schema: &Schema{Mode: "schema_2_db", StorageLayout: "single", BaseSchemaRef: &SchemaReference{ID: base}, AncestorIDs: []string{base}, Properties: []Property{{ID: NewID(), Name: "父属性", DataType: "string", Nullable: true, InheritedFrom: base}}}}
	for _, change := range []func(*Schema){func(s *Schema) { s.Abstract = true }, func(s *Schema) { s.BaseSchemaRef = nil }, func(s *Schema) { s.AncestorIDs = nil }, func(s *Schema) { s.Properties[0].InheritedFrom = "" }, func(s *Schema) { s.Properties[0].Name = "覆盖名称" }} {
		raw, _ := json.Marshal(old)
		var next Definition
		_ = json.Unmarshal(raw, &next)
		change(next.Schema)
		next.Schema.Properties = append(next.Schema.Properties, Property{ID: NewID(), Name: "新增", DataType: "string", Nullable: true})
		if _, err := ValidateSchemaAddition(old, next); err == nil {
			t.Fatal("single-model addition changed inheritance")
		}
		if SameSchemaInheritance(old.Schema, next.Schema) {
			t.Fatal("inheritance comparison accepted change")
		}
	}
}
