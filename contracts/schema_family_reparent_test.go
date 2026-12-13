package contracts

import (
	"reflect"
	"testing"
)

func familyReparentFixture(t *testing.T) SchemaFamilyMigration {
	t.Helper()
	oldParent := inheritanceDefinition(NewID())
	oldParent.Schema.Properties = []Property{{ID: NewID(), Name: "旧父内容", DataType: "string", Nullable: true}, {ID: NewID(), Name: "旧父金额", DataType: "decimal", Precision: 24, Scale: 3, Nullable: true}}
	oldParent.Schema.DroppedFieldIDs = []string{NewID()}
	oldParent.Schema.Indexes = []Index{{ID: NewID(), Name: "旧父索引", FieldIDs: []string{oldParent.Schema.Properties[0].ID}}}
	newParent := inheritanceDefinition(NewID())
	newParent.Schema.Properties = []Property{{ID: NewID(), Name: "新父默认", DataType: "string", Default: []byte(`"共同默认"`)}}
	newParent.Schema.DroppedFieldIDs = []string{NewID()}
	newParent.Schema.Indexes = []Index{{ID: NewID(), Name: "新父索引", FieldIDs: []string{newParent.Schema.Properties[0].ID}}}
	rootLocal := inheritanceDefinition(NewID())
	rootLocal.Schema.BaseSchemaRef = &SchemaReference{ID: oldParent.ID}
	rootLocal.Schema.Properties = []Property{{ID: NewID(), Name: "本地内容", DataType: "string", Nullable: true}}
	root, err := CompileSchemaInheritance(rootLocal, &oldParent)
	if err != nil {
		t.Fatal(err)
	}
	childLocal := inheritanceDefinition(NewID())
	childLocal.Schema.BaseSchemaRef = &SchemaReference{ID: root.ID}
	childLocal.Schema.Properties = []Property{{ID: NewID(), Name: "子本地", DataType: "string", Nullable: true}}
	child, err := CompileSchemaInheritance(childLocal, &root)
	if err != nil {
		t.Fatal(err)
	}
	grandLocal := inheritanceDefinition(NewID())
	grandLocal.Schema.BaseSchemaRef = &SchemaReference{ID: child.ID}
	grand, err := CompileSchemaInheritance(grandLocal, &child)
	if err != nil {
		t.Fatal(err)
	}
	requested := LocalSchemaDeclarations(root)
	requested.Schema.BaseSchemaRef = &SchemaReference{ID: newParent.ID}
	targetRoot, err := CompileSchemaReparent(root, requested, &newParent)
	if err != nil {
		t.Fatal(err)
	}
	targetChild, err := CompileSchemaInheritance(childLocal, &targetRoot)
	if err != nil {
		t.Fatal(err)
	}
	targetGrand, err := CompileSchemaInheritance(grandLocal, &targetChild)
	if err != nil {
		t.Fatal(err)
	}
	m := SchemaFamilyMigration{OperationID: NewID(), RootID: root.ID, ChangeKind: SchemaFamilyReparentV1}
	for _, pair := range [][2]Definition{{root, targetRoot}, {child, targetChild}, {grand, targetGrand}} {
		m.Members = append(m.Members, SchemaFamilyMigrationMember{OperationID: NewID(), Previous: CurrentDefinition{Definition: pair[0], ETag: familyDigest(pair[0]), Status: "active"}, Definition: pair[1], Digest: familyDigest(pair[1])})
	}
	for _, d := range []Definition{oldParent, newParent} {
		m.Context = append(m.Context, CurrentDefinition{Definition: d, ETag: familyDigest(d), Status: "active"})
	}
	SortSchemaFamilyContext(m.Context)
	m.ManifestDigest = SchemaFamilyMigrationDigest(m)
	return m
}

func TestSchemaFamilyReparentPreservesFieldsIndexesAndPermanentOrigins(t *testing.T) {
	m := familyReparentFixture(t)
	if err := ValidateSchemaFamilyMigration(m); err != nil {
		t.Fatal(err)
	}
	root := m.Members[0]
	for _, member := range m.Members {
		if len(member.Definition.Schema.Properties) != len(member.Previous.Definition.Schema.Properties)+1 || len(member.Definition.Schema.RetainedDeclarations) != 4 {
			t.Fatalf("missing retained fields/index/tombstone %+v", member.Definition.Schema)
		}
		if err := ValidateRetainedDeclarations(member.Definition.ID, member.Definition.Schema); err != nil {
			t.Fatal(err)
		}
		for _, mark := range member.Definition.Schema.RetainedDeclarations {
			if mark.RetainedBy != root.Definition.ID || mark.DeclaredBy != root.Previous.Definition.Schema.BaseSchemaRef.ID {
				t.Fatal("original source was rewritten")
			}
		}
	}
	newLocal := inheritanceDefinition(NewID())
	newLocal.Schema.BaseSchemaRef = &SchemaReference{ID: root.Definition.ID}
	fresh, err := CompileSchemaInheritance(newLocal, &root.Definition)
	if err != nil || ValidateRetainedDeclarations(fresh.ID, fresh.Schema) != nil {
		t.Fatal("fresh subtype rejected retained ancestry", err)
	}
	if len(fresh.Schema.RetainedDeclarations) != 4 || len(EffectiveDroppedFieldIDs(fresh.Schema)) != 2 {
		t.Fatal("fresh subtype lost historical reservations")
	}
	for _, mark := range fresh.Schema.RetainedDeclarations {
		if mark.Kind == "droppedField" {
			fresh.Schema.Properties = append(fresh.Schema.Properties, Property{ID: mark.ID, Name: "复用旧删除", DataType: "string", Nullable: true})
			if _, err := CompileSchemaInheritance(fresh, &root.Definition); err == nil {
				t.Fatal("retained tombstone could be reused")
			}
			break
		}
	}
	request := LocalSchemaDeclarations(root.Definition)
	request.Schema.RetainedDeclarations, request.Schema.Properties, request.Schema.Indexes = nil, nil, nil
	for _, p := range root.Definition.Schema.Properties {
		if p.InheritedFrom == "" {
			request.Schema.Properties = append(request.Schema.Properties, p)
		}
	}
	if err := RestoreOwnedRetainedDeclarations(&root.Definition, &request); err != nil {
		t.Fatal(err)
	}
	var parent *Definition
	for _, context := range m.Context {
		if context.Definition.ID == root.Definition.Schema.BaseSchemaRef.ID {
			d := context.Definition
			parent = &d
		}
	}
	roundtrip, err := CompileSchemaInheritance(request, parent)
	if err != nil || !reflect.DeepEqual(roundtrip, root.Definition) {
		t.Fatal("normal save could not omit owned retained metadata", err)
	}
}

func TestSchemaFamilyReparentRejectsForgedContextAndRetention(t *testing.T) {
	for name, mutate := range map[string]func(*SchemaFamilyMigration){
		"missing context":     func(m *SchemaFamilyMigration) { m.Context = m.Context[:1] },
		"fake context digest": func(m *SchemaFamilyMigration) { m.Context[0].ETag = "changed" },
		"lost retained tombstone": func(m *SchemaFamilyMigration) {
			for i, mark := range m.Members[0].Definition.Schema.RetainedDeclarations {
				if mark.Kind == "droppedField" {
					m.Members[0].Definition.Schema.RetainedDeclarations = append(m.Members[0].Definition.Schema.RetainedDeclarations[:i], m.Members[0].Definition.Schema.RetainedDeclarations[i+1:]...)
					break
				}
			}
		},
		"fake original source": func(m *SchemaFamilyMigration) {
			m.Members[0].Definition.Schema.RetainedDeclarations[0].DeclaredBy = NewID()
		},
		"local promotion": func(m *SchemaFamilyMigration) {
			m.Members[0].Definition.Schema.Properties[len(m.Members[0].Definition.Schema.Properties)-1].InheritedFrom = ""
		},
		"drop old field": func(m *SchemaFamilyMigration) {
			m.Members[0].Definition.Schema.Properties = m.Members[0].Definition.Schema.Properties[:2]
		},
		"change local": func(m *SchemaFamilyMigration) {
			m.Members[1].Definition.Schema.Properties[len(m.Members[1].Definition.Schema.Properties)-1].Name = "偷偷改名"
		},
		"old kind": func(m *SchemaFamilyMigration) { m.ChangeKind = SchemaFamilyMetadataV1 },
	} {
		t.Run(name, func(t *testing.T) {
			m := familyReparentFixture(t)
			mutate(&m)
			for i := range m.Members {
				m.Members[i].Digest = familyDigest(m.Members[i].Definition)
			}
			m.ManifestDigest = SchemaFamilyMigrationDigest(m)
			if ValidateSchemaFamilyMigration(m) == nil {
				t.Fatal("accepted forged reparent proof")
			}
		})
	}
}

func TestSchemaReparentRepeatedChangesPreservePriorReservations(t *testing.T) {
	m := familyReparentFixture(t)
	current := m.Members[0].Definition
	oldParentID := m.Members[0].Previous.Definition.Schema.BaseSchemaRef.ID
	var oldParent Definition
	for _, context := range m.Context {
		if context.Definition.ID == oldParentID {
			oldParent = context.Definition
		}
	}
	input := func(d Definition, parent *Definition) Definition {
		out := cloneFamilyDefinition(t, d)
		out.Schema.BaseSchemaRef = nil
		if parent != nil {
			out.Schema.BaseSchemaRef = &SchemaReference{ID: parent.ID}
		}
		out.Schema.AncestorIDs, out.Schema.InheritedDroppedFields, out.Schema.RetainedDeclarations = nil, nil, nil
		out.Schema.Properties, out.Schema.Indexes = nil, nil
		for _, p := range d.Schema.Properties {
			if p.InheritedFrom == "" {
				out.Schema.Properties = append(out.Schema.Properties, p)
			}
		}
		for _, index := range d.Schema.Indexes {
			if index.InheritedFrom == "" {
				out.Schema.Indexes = append(out.Schema.Indexes, index)
			}
		}
		return out
	}
	returned, err := CompileSchemaReparent(current, input(current, &oldParent), &oldParent)
	if err != nil {
		t.Fatal("returning to old branch failed", err)
	}
	if len(EffectiveDroppedFieldIDs(returned.Schema)) != 2 {
		t.Fatal("returning forgot new ancestor tombstone")
	}
	detached, err := CompileSchemaReparent(returned, input(returned, nil), nil)
	if err != nil {
		t.Fatal("controlled removal of base failed", err)
	}
	if detached.Schema.BaseSchemaRef != nil || len(detached.Schema.InheritedDroppedFields) != 0 || len(EffectiveDroppedFieldIDs(detached.Schema)) != 2 || len(detached.Schema.Properties) != len(current.Schema.Properties) {
		t.Fatal("detaching forgot fields or either historical permanent reservation")
	}
	if err := ValidateRetainedDeclarations(detached.ID, detached.Schema); err != nil {
		t.Fatal(err)
	}
	for _, original := range current.Schema.Properties {
		found := false
		for _, preserved := range detached.Schema.Properties {
			found = found || reflect.DeepEqual(original, preserved)
		}
		if !found {
			t.Fatal("repeat reparent changed original source declaration")
		}
	}
}
