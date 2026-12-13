package contracts

import (
	"encoding/json"
	"reflect"
	"testing"
)

func familyMigrationFixture(t *testing.T) SchemaFamilyMigration {
	t.Helper()
	root := inheritanceDefinition(NewID())
	root.Schema.Abstract = true
	root.Schema.Properties = []Property{{ID: NewID(), Name: "编码", DataType: "string", Nullable: true}}
	child := inheritanceDefinition(NewID())
	child.Schema.BaseSchemaRef = &SchemaReference{ID: root.ID}
	child.Schema.Properties = []Property{{ID: NewID(), Name: "本地备注", DataType: "string", Nullable: true}}
	oldChild, err := CompileSchemaInheritance(child, &root)
	if err != nil {
		t.Fatal(err)
	}
	nextRoot := cloneFamilyDefinition(t, root)
	nextRoot.Schema.Properties = append(nextRoot.Schema.Properties, Property{ID: NewID(), Name: "额定值", DataType: "decimal", Precision: 18, Scale: 3, Nullable: true})
	nextRoot.Schema.Indexes = []Index{{ID: NewID(), Name: "编码索引", FieldIDs: []string{root.Schema.Properties[0].ID}}}
	nextChild, err := CompileSchemaInheritance(child, &nextRoot)
	if err != nil {
		t.Fatal(err)
	}
	m := SchemaFamilyMigration{OperationID: NewID(), RootID: root.ID}
	for _, pair := range [][2]Definition{{root, nextRoot}, {oldChild, nextChild}} {
		m.Members = append(m.Members, SchemaFamilyMigrationMember{OperationID: NewID(), Previous: CurrentDefinition{Definition: pair[0], ETag: familyDigest(pair[0]), Status: "active"}, Definition: pair[1], Digest: familyDigest(pair[1])})
	}
	m.ManifestDigest = SchemaFamilyManifestDigest(m.RootID, m.Members)
	return m
}

func cloneFamilyDefinition(t *testing.T, d Definition) Definition {
	t.Helper()
	raw, _ := json.Marshal(d)
	var copy Definition
	if err := json.Unmarshal(raw, &copy); err != nil {
		t.Fatal(err)
	}
	return copy
}

func TestSchemaFamilyAdditionRetainsProvenanceAndOrdinaryProtection(t *testing.T) {
	m := familyMigrationFixture(t)
	before, _ := json.Marshal(m)
	if err := ValidateSchemaFamilyMigration(m); err != nil {
		t.Fatal(err)
	}
	item := m.Members[1]
	addition, err := ValidateSchemaFamilyAddition(item.Previous.Definition, item.Definition)
	if err != nil || len(addition.Properties) != 1 || addition.Properties[0].InheritedFrom != m.RootID || len(addition.Indexes) != 1 || addition.Indexes[0].InheritedFrom != m.RootID {
		t.Fatalf("lost inherited addition: %+v, %v", addition, err)
	}
	if _, err := ValidateSchemaAddition(item.Previous.Definition, item.Definition); err == nil {
		t.Fatal("ordinary single-model publication accepted inherited additions")
	}
	after, _ := json.Marshal(m)
	if !reflect.DeepEqual(before, after) {
		t.Fatal("validation mutated the fixed manifest")
	}
	m.Members[0], m.Members[1] = m.Members[1], m.Members[0]
	if err := ValidateSchemaFamilyMigration(m); err != nil {
		t.Fatalf("member order changed manifest identity: %v", err)
	}
}

func TestSchemaFamilyMigrationRejectsManifestSubstitution(t *testing.T) {
	for name, change := range map[string]func(*SchemaFamilyMigration){
		"missing root":     func(m *SchemaFamilyMigration) { m.Members = m.Members[1:] },
		"duplicate member": func(m *SchemaFamilyMigration) { m.Members = append(m.Members, m.Members[1]) },
		"reused operation": func(m *SchemaFamilyMigration) { m.Members[1].OperationID = m.OperationID },
		"old digest":       func(m *SchemaFamilyMigration) { m.Members[1].Previous.ETag = "stale" },
		"target digest":    func(m *SchemaFamilyMigration) { m.Members[1].Digest = "stale" },
		"disabled member":  func(m *SchemaFamilyMigration) { m.Members[1].Previous.Status = "disabled" },
		"missing parent": func(m *SchemaFamilyMigration) {
			m.Members[1].Definition.Schema.BaseSchemaRef.ID = NewID()
			m.Members[1].Digest = familyDigest(m.Members[1].Definition)
		},
		"cross tenant": func(m *SchemaFamilyMigration) {
			m.Members[1].Definition.TenantID = "other"
			m.Members[1].Previous.Definition.TenantID = "other"
			m.Members[1].Digest = familyDigest(m.Members[1].Definition)
			m.Members[1].Previous.ETag = familyDigest(m.Members[1].Previous.Definition)
		},
		"forged inheritance": func(m *SchemaFamilyMigration) {
			for i := range m.Members[1].Definition.Schema.Properties {
				p := &m.Members[1].Definition.Schema.Properties[i]
				if p.Name == "额定值" {
					p.InheritedFrom = ""
				}
			}
			m.Members[1].Digest = familyDigest(m.Members[1].Definition)
		},
		"extra descendant declaration": func(m *SchemaFamilyMigration) {
			m.Members[1].Definition.Schema.Properties = append(m.Members[1].Definition.Schema.Properties, Property{ID: NewID(), Name: "夹带本地字段", DataType: "string", Nullable: true})
			m.Members[1].Digest = familyDigest(m.Members[1].Definition)
		},
		"forged root declaration": func(m *SchemaFamilyMigration) {
			m.Members[0].Definition.Schema.Properties[1].InheritedFrom = NewID()
			m.Members[0].Digest = familyDigest(m.Members[0].Definition)
		},
	} {
		t.Run(name, func(t *testing.T) {
			m := familyMigrationFixture(t)
			change(&m)
			m.ManifestDigest = SchemaFamilyManifestDigest(m.RootID, m.Members)
			if err := ValidateSchemaFamilyMigration(m); err == nil {
				t.Fatal("accepted substituted manifest")
			}
		})
	}
}

func TestSchemaFamilyAdditionRejectsExistingChangesAndCopyBackfill(t *testing.T) {
	for name, change := range map[string]func(*Definition){
		"abstract":          func(d *Definition) { d.Schema.Abstract = false },
		"rename field":      func(d *Definition) { d.Schema.Properties[0].Name = "另一个含义" },
		"change constraint": func(d *Definition) { d.Schema.Properties[0].Nullable = false },
		"rename model":      func(d *Definition) { d.Name = "顺带重命名" },
		"runtime config":    func(d *Definition) { d.Schema.Tags = []string{"夹带配置"} },
		"copy backfill": func(d *Definition) {
			d.Schema.Properties[1].BackfillFromFieldID = d.Schema.Properties[0].ID
		},
	} {
		t.Run(name, func(t *testing.T) {
			m := familyMigrationFixture(t)
			old, next := m.Members[0].Previous.Definition, m.Members[0].Definition
			change(&next)
			if _, err := ValidateSchemaFamilyAddition(old, next); err == nil {
				t.Fatal("accepted unsupported family change")
			}
		})
	}
}
