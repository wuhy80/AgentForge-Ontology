package contracts

import (
	"encoding/json"
	"reflect"
	"testing"
)

func familyRetirementFixture(t *testing.T, removal bool) SchemaFamilyMigration {
	t.Helper()
	root := inheritanceDefinition(NewID())
	gone, keep := NewID(), NewID()
	root.Schema.Abstract = true
	root.Schema.Properties = []Property{{ID: gone, Name: "待处理", DataType: "string", Nullable: true, Deprecated: removal}, {ID: keep, Name: "保留", DataType: "string", Nullable: true}}
	local := inheritanceDefinition(NewID())
	local.Schema.BaseSchemaRef = &SchemaReference{ID: root.ID}
	local.Schema.DroppedFieldIDs = []string{NewID()}
	local.Schema.Properties = []Property{{ID: NewID(), Name: "子本地", DataType: "string", Nullable: true}}
	child, err := CompileSchemaInheritance(local, &root)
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
	kind := SchemaFamilyRetirementV1
	if removal {
		nextRoot.Schema.Properties = nextRoot.Schema.Properties[1:]
		nextRoot.Schema.DroppedFieldIDs = append(nextRoot.Schema.DroppedFieldIDs, gone)
		kind = SchemaFamilyRemovalV1
	} else {
		nextRoot.Schema.Properties[0].Deprecated = true
	}
	nextChild, err := CompileSchemaInheritance(local, &nextRoot)
	if err != nil {
		t.Fatal(err)
	}
	nextGrand, err := CompileSchemaInheritance(grandLocal, &nextChild)
	if err != nil {
		t.Fatal(err)
	}
	m := SchemaFamilyMigration{OperationID: NewID(), RootID: root.ID, ChangeKind: kind}
	for _, pair := range [][2]Definition{{root, nextRoot}, {child, nextChild}, {grand, nextGrand}} {
		m.Members = append(m.Members, SchemaFamilyMigrationMember{OperationID: NewID(), Previous: CurrentDefinition{Definition: pair[0], ETag: familyDigest(pair[0]), Status: "active"}, Definition: pair[1], Digest: familyDigest(pair[1])})
	}
	m.ManifestDigest = SchemaFamilyManifestDigest(m.RootID, m.Members, m.ChangeKind)
	return m
}

func TestSchemaFamilyTwoPhaseRetirementAndRemoval(t *testing.T) {
	for _, removal := range []bool{false, true} {
		m := familyRetirementFixture(t, removal)
		raw, _ := json.Marshal(m)
		if err := ValidateSchemaFamilyMigration(m); err != nil {
			t.Fatal(err)
		}
		if removal {
			id := m.Members[0].Previous.Definition.Schema.Properties[0].ID
			for _, item := range m.Members[1:] {
				found := false
				for _, mark := range item.Definition.Schema.InheritedDroppedFields {
					found = found || mark.FieldID == id && mark.InheritedFrom == m.RootID
				}
				if !found {
					t.Fatal("original tombstone provenance was lost")
				}
			}
			if _, err := ValidateSchemaAlteration(m.Members[1].Previous.Definition, m.Members[1].Definition); err == nil {
				t.Fatal("ordinary alteration changed inherited tombstones")
			}
		}
		after, _ := json.Marshal(m)
		if !reflect.DeepEqual(raw, after) {
			t.Fatal("validation mutated the manifest")
		}
	}
}

func TestInheritedDroppedFieldsAreDerivedAndPermanent(t *testing.T) {
	m := familyRetirementFixture(t, true)
	parent := m.Members[0].Definition
	id := parent.Schema.DroppedFieldIDs[0]
	newChild := inheritanceDefinition(NewID())
	newChild.Schema.BaseSchemaRef = &SchemaReference{ID: parent.ID}
	compiled, err := CompileSchemaInheritance(newChild, &parent)
	if err != nil {
		t.Fatal(err)
	}
	if err := ValidateSchemaCopies(compiled.Schema, true); err != nil {
		t.Fatalf("new child rejected legitimate inherited tombstone: %v", err)
	}
	replay, err := CompileSchemaInheritance(compiled, &parent)
	if err != nil || !reflect.DeepEqual(replay, compiled) {
		t.Fatal("effective tombstones did not round trip", err)
	}
	for name, change := range map[string]func(*Definition){
		"reuse id": func(d *Definition) {
			d.Schema.Properties = append(d.Schema.Properties, Property{ID: id, Name: "重新使用", DataType: "string", Nullable: true})
		},
		"fake origin": func(d *Definition) {
			d.Schema.InheritedDroppedFields = []InheritedDroppedField{{FieldID: id, InheritedFrom: NewID()}}
		},
		"local claim": func(d *Definition) { d.Schema.InheritedDroppedFields = nil; d.Schema.DroppedFieldIDs = []string{id} },
	} {
		t.Run(name, func(t *testing.T) {
			d := cloneFamilyDefinition(t, compiled)
			change(&d)
			if _, err := CompileSchemaInheritance(d, &parent); err == nil {
				t.Fatal("accepted forged or reused tombstone")
			}
		})
	}
	local := inheritanceDefinition(NewID())
	local.Schema.Properties = []Property{{ID: NewID(), Name: "字段", DataType: "string", Nullable: true}}
	local.Schema.DroppedFieldIDs = []string{NewID()}
	if ValidateSchemaCopies(local.Schema, true) == nil {
		t.Fatal("initial local physical deletion was allowed")
	}
}

func TestSchemaFamilyRemovalRequiresPriorRetirementAndExactTombstones(t *testing.T) {
	for name, change := range map[string]func(*SchemaFamilyMigration){
		"not retired": func(m *SchemaFamilyMigration) {
			m.Members[0].Previous.Definition.Schema.Properties[0].Deprecated = false
			m.Members[0].Previous.ETag = familyDigest(m.Members[0].Previous.Definition)
		},
		"missing mark": func(m *SchemaFamilyMigration) { m.Members[0].Definition.Schema.DroppedFieldIDs = nil },
		"descendant local mark": func(m *SchemaFamilyMigration) {
			s := m.Members[1].Definition.Schema
			for _, item := range s.InheritedDroppedFields {
				if item.InheritedFrom == m.RootID {
					s.DroppedFieldIDs = append(s.DroppedFieldIDs, item.FieldID)
				}
			}
			s.InheritedDroppedFields = nil
		},
		"remove existing mark": func(m *SchemaFamilyMigration) { m.Members[1].Definition.Schema.DroppedFieldIDs = nil },
		"extra mark": func(m *SchemaFamilyMigration) {
			m.Members[0].Definition.Schema.DroppedFieldIDs = append(m.Members[0].Definition.Schema.DroppedFieldIDs, NewID())
		},
	} {
		t.Run(name, func(t *testing.T) {
			m := familyRetirementFixture(t, true)
			change(&m)
			for i := range m.Members {
				m.Members[i].Digest = familyDigest(m.Members[i].Definition)
			}
			m.ManifestDigest = SchemaFamilyManifestDigest(m.RootID, m.Members, m.ChangeKind)
			if ValidateSchemaFamilyMigration(m) == nil {
				t.Fatal("accepted invalid physical removal")
			}
		})
	}
	for _, kind := range []string{"", SchemaFamilyMetadataV1, SchemaFamilyAlterationV1, SchemaFamilyRetirementV1} {
		m := familyRetirementFixture(t, true)
		m.ChangeKind = kind
		m.ManifestDigest = SchemaFamilyManifestDigest(m.RootID, m.Members, kind)
		if ValidateSchemaFamilyMigration(m) == nil {
			t.Fatal("removal disguised as another mode")
		}
	}
}
