package contracts

import (
	"reflect"
	"testing"
)

func familyMetadataFixture(t *testing.T) SchemaFamilyMigration {
	t.Helper()
	root := inheritanceDefinition(NewID())
	x, y, z, total := NewID(), NewID(), NewID(), NewID()
	root.Schema.Properties = []Property{
		{ID: x, Name: "甲", DataType: "decimal", Precision: 10, Scale: 2, Nullable: true},
		{ID: y, Name: "乙", DataType: "decimal", Precision: 10, Scale: 2, Nullable: true},
		{ID: z, Name: "丙", DataType: "decimal", Precision: 10, Scale: 2, Nullable: true},
		{ID: total, Name: "合计", DataType: "decimal", Precision: 24, Scale: 2, Nullable: true, ReadOnly: true,
			Calculation: &Calculation{Strategy: "virtual", Expression: CalculationExpression{Op: "add", Args: []CalculationField{{FieldID: x}, {FieldID: y}}}}},
	}
	root.Schema.Indexes = []Index{{ID: NewID(), Name: "甲索引", FieldIDs: []string{x}}}
	child := inheritanceDefinition(NewID())
	child.Schema.BaseSchemaRef = &SchemaReference{ID: root.ID}
	child.Schema.Properties = []Property{{ID: NewID(), Name: "本地声明", DataType: "string", Nullable: true}}
	oldChild, err := CompileSchemaInheritance(child, &root)
	if err != nil {
		t.Fatal(err)
	}
	nextRoot := cloneFamilyDefinition(t, root)
	nextRoot.Schema.Properties[0].Name = "统一甲名称"
	nextRoot.Schema.Properties[3].Calculation.Expression.Args[1].FieldID = z
	nextRoot.Schema.Indexes[0].Name = "统一索引名称"
	nextChild, err := CompileSchemaInheritance(child, &nextRoot)
	if err != nil {
		t.Fatal(err)
	}
	m := SchemaFamilyMigration{OperationID: NewID(), RootID: root.ID, ChangeKind: SchemaFamilyMetadataV1}
	for _, pair := range [][2]Definition{{root, nextRoot}, {oldChild, nextChild}} {
		m.Members = append(m.Members, SchemaFamilyMigrationMember{OperationID: NewID(), Previous: CurrentDefinition{Definition: pair[0], ETag: familyDigest(pair[0]), Status: "active"}, Definition: pair[1], Digest: familyDigest(pair[1])})
	}
	m.ManifestDigest = SchemaFamilyManifestDigest(m.RootID, m.Members, m.ChangeKind)
	return m
}

func TestSchemaFamilyMetadataPreservesIdentityAndAdditionEncoding(t *testing.T) {
	m := familyMetadataFixture(t)
	copy := cloneFamilyDefinition(t, m.Members[1].Definition)
	if err := ValidateSchemaFamilyMigration(m); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(copy, m.Members[1].Definition) {
		t.Fatal("validation mutated effective metadata")
	}
	if m.ManifestDigest == SchemaFamilyManifestDigest(m.RootID, m.Members) {
		t.Fatal("metadata kind is not bound to the manifest")
	}
	addition := familyMigrationFixture(t)
	if SchemaFamilyManifestDigest(addition.RootID, addition.Members) != SchemaFamilyManifestDigest(addition.RootID, addition.Members, "") {
		t.Fatal("legacy addition digest changed")
	}
	if err := ValidateSchemaFamilyMigration(addition); err != nil {
		t.Fatal(err)
	}
}

func TestSchemaFamilyMetadataRejectsStructuralAndUnrelatedChanges(t *testing.T) {
	for name, change := range map[string]func(*Definition){
		"stored formula":      func(d *Definition) { d.Schema.Properties[3].Calculation.Strategy = "stored_sync" },
		"arithmetic operator": func(d *Definition) { d.Schema.Properties[3].Calculation.Expression.Op = "multiply" },
		"formula precision":   func(d *Definition) { d.Schema.Properties[3].Precision = 30 },
		"missing operand":     func(d *Definition) { d.Schema.Properties[3].Calculation.Expression.Args[1].FieldID = NewID() },
		"computed operand": func(d *Definition) {
			d.Schema.Properties[3].Calculation.Expression.Args[1].FieldID = d.Schema.Properties[3].ID
		},
		"constraint":       func(d *Definition) { d.Schema.Properties[0].Nullable = false },
		"type":             func(d *Definition) { d.Schema.Properties[0].Precision = 12 },
		"provenance":       func(d *Definition) { d.Schema.Properties[0].InheritedFrom = NewID() },
		"index binding":    func(d *Definition) { d.Schema.Indexes[0].FieldIDs[0] = d.Schema.Properties[1].ID },
		"index uniqueness": func(d *Definition) { d.Schema.Indexes[0].Unique = true },
		"retirement":       func(d *Definition) { d.Schema.Properties[0].Deprecated = true },
		"runtime":          func(d *Definition) { d.Schema.Abstract = true },
		"addition": func(d *Definition) {
			d.Schema.Properties = append(d.Schema.Properties, Property{ID: NewID(), Name: "新增", DataType: "string", Nullable: true})
		},
	} {
		t.Run(name, func(t *testing.T) {
			m := familyMetadataFixture(t)
			old, next := m.Members[0].Previous.Definition, m.Members[0].Definition
			change(&next)
			if err := ValidateSchemaFamilyMetadata(old, next); err == nil {
				t.Fatal("accepted unsupported metadata change")
			}
		})
	}
}

func TestSchemaFamilyMetadataRejectsDescendantLocalChangesAndUnknownKind(t *testing.T) {
	for _, kind := range []string{SchemaFamilyMetadataV1, "unknown"} {
		m := familyMetadataFixture(t)
		m.ChangeKind = kind
		if kind == SchemaFamilyMetadataV1 {
			m.Members[1].Definition.Schema.Properties[4].Name = "夹带局部改名"
			m.Members[1].Digest = familyDigest(m.Members[1].Definition)
		}
		m.ManifestDigest = SchemaFamilyManifestDigest(m.RootID, m.Members, m.ChangeKind)
		if err := ValidateSchemaFamilyMigration(m); err == nil {
			t.Fatal("accepted unknown mode or unrelated descendant metadata")
		}
	}
}
