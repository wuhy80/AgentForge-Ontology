package contracts

import "testing"

func TestFulltextIndexRestrictions(t *testing.T) {
	field := Property{ID: NewID(), DataType: "longtext"}
	s := Schema{Mode: "schema_2_db", StorageLayout: "single", Properties: []Property{field}, Indexes: []Index{{ID: NewID(), Type: "fulltext", FieldIDs: []string{field.ID}}}}
	if err := ValidateFulltextIndexes(&s); err != nil {
		t.Fatal(err)
	}
	for _, alter := range []func(*Schema){
		func(s *Schema) { s.StorageBinding = &StorageBinding{} },
		func(s *Schema) { s.Indexes[0].Unique = true },
		func(s *Schema) { s.Indexes[0].Type = "unknown" },
		func(s *Schema) { s.Indexes[0].FieldIDs = append(s.Indexes[0].FieldIDs, NewID()) },
		func(s *Schema) { s.Properties[0].DataType = "decimal" },
	} {
		copy := s
		copy.Indexes = append([]Index{}, s.Indexes...)
		copy.Properties = append([]Property{}, s.Properties...)
		alter(&copy)
		if ValidateFulltextIndexes(&copy) == nil {
			t.Fatal("unsupported fulltext accepted")
		}
	}
}

func TestFulltextCannotChangeExistingIndexType(t *testing.T) {
	id := NewID()
	old := Definition{ID: NewID(), TenantID: "tenant", CategoryID: NewID(), GroupID: NewID(), Kind: KindSchema, Schema: &Schema{
		Mode: "schema_2_db", StorageLayout: "single", Properties: []Property{{ID: id, DataType: "string"}},
		Indexes: []Index{{ID: NewID(), FieldIDs: []string{id}}},
	}}
	next := old
	next.Schema = &Schema{}
	*next.Schema = *old.Schema
	next.Schema.Indexes = append([]Index{}, old.Schema.Indexes...)
	next.Schema.Indexes[0].Type = "fulltext"
	next.Schema.Properties = append([]Property{}, old.Schema.Properties...)
	next.Schema.Properties[0].DataType = "longtext"
	if _, err := ValidateSchemaAlteration(old, next); err == nil {
		t.Fatal("widening must not silently replace an existing index type")
	}
}
