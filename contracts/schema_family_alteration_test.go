package contracts

import "testing"

func familyAlterationFixture(t *testing.T) SchemaFamilyMigration {
	t.Helper()
	root := inheritanceDefinition(NewID())
	x, y := NewID(), NewID()
	root.Schema.Properties = []Property{{ID: x, Name: "数值", DataType: "decimal", Precision: 18, Scale: 3, Nullable: true}, {ID: y, Name: "说明", DataType: "string", Nullable: true}}
	root.Schema.Indexes = []Index{{ID: NewID(), Name: "稳定索引", FieldIDs: []string{x}, Unique: false}}
	child := inheritanceDefinition(NewID())
	child.Schema.BaseSchemaRef = &SchemaReference{ID: root.ID}
	child.Schema.Properties = []Property{{ID: NewID(), Name: "局部", DataType: "string", Nullable: true}}
	previous, err := CompileSchemaInheritance(child, &root)
	if err != nil {
		t.Fatal(err)
	}
	nextRoot := cloneFamilyDefinition(t, root)
	nextRoot.Schema.Properties[0].Precision = 24
	nextRoot.Schema.Indexes[0].FieldIDs = []string{y}
	next, err := CompileSchemaInheritance(child, &nextRoot)
	if err != nil {
		t.Fatal(err)
	}
	m := SchemaFamilyMigration{OperationID: NewID(), RootID: root.ID, ChangeKind: SchemaFamilyAlterationV1}
	for _, pair := range [][2]Definition{{root, nextRoot}, {previous, next}} {
		m.Members = append(m.Members, SchemaFamilyMigrationMember{OperationID: NewID(), Previous: CurrentDefinition{Definition: pair[0], ETag: familyDigest(pair[0]), Status: "active"}, Definition: pair[1], Digest: familyDigest(pair[1])})
	}
	m.ManifestDigest = SchemaFamilyManifestDigest(m.RootID, m.Members, m.ChangeKind)
	return m
}

func TestSchemaFamilyAlterationRetainsOriginsAndExactMode(t *testing.T) {
	m := familyAlterationFixture(t)
	if err := ValidateSchemaFamilyMigration(m); err != nil {
		t.Fatal(err)
	}
	i := m.Members[1]
	plan, err := ValidateSchemaFamilyAlteration(i.Previous.Definition, i.Definition)
	if err != nil || len(plan.Widened) != 1 || len(plan.Rebound) != 1 || plan.Widened[0].InheritedFrom != m.RootID || plan.Rebound[0].InheritedFrom != m.RootID {
		t.Fatalf("bad family alteration: %+v %v", plan, err)
	}
	if _, err := ValidateSchemaAlteration(i.Previous.Definition, i.Definition); err == nil {
		t.Fatal("ordinary alteration changed inherited declarations")
	}
	for _, kind := range []string{"", SchemaFamilyMetadataV1} {
		m.ChangeKind = kind
		m.ManifestDigest = SchemaFamilyManifestDigest(m.RootID, m.Members, kind)
		if ValidateSchemaFamilyMigration(m) == nil {
			t.Fatal("accepted alteration under a different mode")
		}
	}
}

func TestSchemaFamilyAlterationRejectsMixedChanges(t *testing.T) {
	for name, change := range map[string]func(*Definition){
		"shrink":       func(d *Definition) { d.Schema.Properties[0].Precision = 10 },
		"scale":        func(d *Definition) { d.Schema.Properties[0].Scale = 4 },
		"constraint":   func(d *Definition) { d.Schema.Properties[0].Nullable = false },
		"field rename": func(d *Definition) { d.Schema.Properties[0].Name = "不同名称" },
		"index rename": func(d *Definition) { d.Schema.Indexes[0].Name = "不同索引" },
		"unique":       func(d *Definition) { d.Schema.Indexes[0].Unique = true },
		"retire":       func(d *Definition) { d.Schema.Properties[0].Deprecated = true },
		"add": func(d *Definition) {
			d.Schema.Properties = append(d.Schema.Properties, Property{ID: NewID(), Name: "额外", DataType: "string", Nullable: true})
		},
		"drop":       func(d *Definition) { d.Schema.Properties = d.Schema.Properties[1:] },
		"provenance": func(d *Definition) { d.Schema.Properties[0].InheritedFrom = NewID() },
		"runtime":    func(d *Definition) { d.Schema.Tags = []string{"额外"} },
	} {
		t.Run(name, func(t *testing.T) {
			m := familyAlterationFixture(t)
			old, next := m.Members[0].Previous.Definition, m.Members[0].Definition
			change(&next)
			if _, err := ValidateSchemaFamilyAlteration(old, next); err == nil {
				t.Fatal("accepted mixed/unsupported change")
			}
		})
	}
}

func TestSchemaFamilyAlterationRejectsLocalDescendantWidening(t *testing.T) {
	m := familyAlterationFixture(t)
	m.Members[1].Definition.Schema.Properties[2].DataType = "text"
	m.Members[1].Digest = familyDigest(m.Members[1].Definition)
	m.ManifestDigest = SchemaFamilyManifestDigest(m.RootID, m.Members, m.ChangeKind)
	if ValidateSchemaFamilyMigration(m) == nil {
		t.Fatal("accepted unrelated descendant widening")
	}
}
