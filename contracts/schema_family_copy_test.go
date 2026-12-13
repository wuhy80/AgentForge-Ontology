package contracts

import (
	"encoding/json"
	"reflect"
	"testing"
)

func familyCopyFixture(t *testing.T) SchemaFamilyMigration {
	t.Helper()
	root := inheritanceDefinition(NewID())
	root.Schema.Abstract = true
	root.Schema.Properties = []Property{{ID: NewID(), Name: "原文", DataType: "string", Nullable: true}, {ID: NewID(), Name: "原精确值", DataType: "decimal", Precision: 30, Scale: 3, Nullable: true}}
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
	nextRoot := cloneFamilyDefinition(t, root)
	for _, source := range root.Schema.Properties {
		target := source
		target.ID, target.Name, target.BackfillFromFieldID = NewID(), source.Name+"复制", source.ID
		nextRoot.Schema.Properties = append(nextRoot.Schema.Properties, target)
	}
	nextChild, err := CompileSchemaInheritance(childLocal, &nextRoot)
	if err != nil {
		t.Fatal(err)
	}
	nextGrand, err := CompileSchemaInheritance(grandLocal, &nextChild)
	if err != nil {
		t.Fatal(err)
	}
	copies := SchemaFamilyCopies(root, nextRoot)
	m := SchemaFamilyMigration{OperationID: NewID(), RootID: root.ID, ChangeKind: SchemaFamilyCopyV1}
	for _, pair := range [][2]Definition{{root, nextRoot}, {child, nextChild}, {grand, nextGrand}} {
		m.Members = append(m.Members, SchemaFamilyMigrationMember{OperationID: NewID(), Previous: CurrentDefinition{Definition: pair[0], ETag: familyDigest(pair[0]), Status: "active"}, Definition: pair[1], Digest: familyDigest(pair[1]), Copies: append([]SchemaFamilyCopy(nil), copies...)})
	}
	m.ManifestDigest = SchemaFamilyManifestDigest(m.RootID, m.Members, m.ChangeKind)
	return m
}

func TestSchemaFamilyCopyUsesPerMemberInstructions(t *testing.T) {
	m := familyCopyFixture(t)
	before, _ := json.Marshal(m)
	if err := ValidateSchemaFamilyMigration(m); err != nil {
		t.Fatal(err)
	}
	for _, member := range m.Members {
		plan, err := ValidateSchemaFamilyCopy(member.Previous.Definition, member.Definition, member.Copies)
		if err != nil || len(plan.Properties) != 2 {
			t.Fatalf("missing copy plan: %+v %v", plan, err)
		}
		for _, target := range plan.Properties {
			if target.BackfillFromFieldID == "" {
				t.Fatal("execution plan lost copy command")
			}
		}
		if member.Definition.ID != m.RootID {
			for _, p := range member.Definition.Schema.Properties {
				if p.BackfillFromFieldID != "" {
					t.Fatal("descendant inherited a permanent copy command")
				}
			}
		}
		if _, err := ValidateSchemaFamilyAddition(member.Previous.Definition, member.Definition); err == nil && member.Definition.ID == m.RootID {
			t.Fatal("copy entered legacy addition protocol")
		}
	}
	after, _ := json.Marshal(m)
	if !reflect.DeepEqual(before, after) {
		t.Fatal("copy validation mutated effective snapshots")
	}
	newChild := inheritanceDefinition(NewID())
	newChild.Schema.BaseSchemaRef = &SchemaReference{ID: m.RootID}
	compiled, err := CompileSchemaInheritance(newChild, &m.Members[0].Definition)
	if err != nil || ValidateSchemaCopies(compiled.Schema, true) != nil {
		t.Fatal("fresh subtype treated old copies as a new copy operation", err)
	}
}

func TestSchemaFamilyCopyRejectsForgedOrIncompleteInstructions(t *testing.T) {
	for name, mutate := range map[string]func(*SchemaFamilyMigration){
		"missing grandson": func(m *SchemaFamilyMigration) { m.Members[2].Copies = nil },
		"other source":     func(m *SchemaFamilyMigration) { m.Members[1].Copies[0].SourceFieldID = NewID() },
		"other target":     func(m *SchemaFamilyMigration) { m.Members[1].Copies[0].TargetFieldID = NewID() },
		"duplicate instruction": func(m *SchemaFamilyMigration) {
			m.Members[1].Copies = append(m.Members[1].Copies, m.Members[1].Copies[0])
		},
		"inherited command": func(m *SchemaFamilyMigration) {
			for i := range m.Members[1].Definition.Schema.Properties {
				p := &m.Members[1].Definition.Schema.Properties[i]
				if p.ID == m.Members[1].Copies[0].TargetFieldID {
					p.BackfillFromFieldID = m.Members[1].Copies[0].SourceFieldID
				}
			}
		},
		"default and copy": func(m *SchemaFamilyMigration) {
			m.Members[0].Definition.Schema.Properties[2].Default = json.RawMessage(`"默认"`)
		},
		"existing target": func(m *SchemaFamilyMigration) {
			for i := range m.Members {
				m.Members[i].Copies[0].TargetFieldID = m.Members[i].Previous.Definition.Schema.Properties[0].ID
			}
		},
		"precision changed": func(m *SchemaFamilyMigration) { m.Members[0].Definition.Schema.Properties[3].Precision = 38 },
		"unknown kind":      func(m *SchemaFamilyMigration) { m.ChangeKind = "copy-v2" },
		"legacy kind":       func(m *SchemaFamilyMigration) { m.ChangeKind = "" },
		"metadata kind":     func(m *SchemaFamilyMigration) { m.ChangeKind = SchemaFamilyMetadataV1 },
	} {
		t.Run(name, func(t *testing.T) {
			m := familyCopyFixture(t)
			mutate(&m)
			for i := range m.Members {
				m.Members[i].Digest = familyDigest(m.Members[i].Definition)
			}
			m.ManifestDigest = SchemaFamilyManifestDigest(m.RootID, m.Members, m.ChangeKind)
			if ValidateSchemaFamilyMigration(m) == nil {
				t.Fatal("accepted malformed copy family")
			}
		})
	}
}
