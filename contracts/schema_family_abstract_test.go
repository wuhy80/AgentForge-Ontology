package contracts

import "testing"

func familyAbstractFixture(t *testing.T, abstract bool) SchemaFamilyMigration {
	t.Helper()
	m := familyCopyFixture(t)
	m.ChangeKind = SchemaFamilyAbstractV1
	for i := range m.Members {
		item := &m.Members[i]
		item.Copies = nil
		item.Definition = cloneFamilyDefinition(t, item.Previous.Definition)
		if item.Definition.ID == m.RootID {
			item.Previous.Definition.Schema.Abstract = !abstract
			item.Definition.Schema.Abstract = abstract
			item.Previous.ETag = familyDigest(item.Previous.Definition)
		}
		item.Digest = familyDigest(item.Definition)
	}
	m.ManifestDigest = SchemaFamilyManifestDigest(m.RootID, m.Members, m.ChangeKind)
	return m
}

func TestSchemaFamilyAbstractChangesOnlyRootEligibility(t *testing.T) {
	for _, abstract := range []bool{true, false} {
		m := familyAbstractFixture(t, abstract)
		if err := ValidateSchemaFamilyMigration(m); err != nil {
			t.Fatal(err)
		}
		if err := ValidateSchemaFamilyAbstract(m.Members[1].Previous.Definition, m.Members[1].Definition, false); err != nil {
			t.Fatal("unchanged descendant must participate", err)
		}
		if _, err := ValidateSchemaAddition(m.Members[0].Previous.Definition, m.Members[0].Definition); err == nil {
			t.Fatal("ordinary publisher opened abstract changes")
		}
	}
}

func TestSchemaFamilyAbstractRejectsMixedOrDescendantChanges(t *testing.T) {
	for name, mutate := range map[string]func(*SchemaFamilyMigration){
		"no root change": func(m *SchemaFamilyMigration) {
			m.Members[0].Definition.Schema.Abstract = m.Members[0].Previous.Definition.Schema.Abstract
		},
		"descendant change": func(m *SchemaFamilyMigration) {
			m.Members[1].Definition.Schema.Abstract = !m.Members[1].Definition.Schema.Abstract
		},
		"field change": func(m *SchemaFamilyMigration) { m.Members[0].Definition.Schema.Properties[0].Name = "混入改名" },
		"root parent change": func(m *SchemaFamilyMigration) {
			m.Members[0].Definition.Schema.BaseSchemaRef = &SchemaReference{ID: NewID()}
		},
		"empty concrete": func(m *SchemaFamilyMigration) { m.Members[0].Definition.Schema.Properties = nil },
		"old kind":       func(m *SchemaFamilyMigration) { m.ChangeKind = SchemaFamilyMetadataV1 },
	} {
		t.Run(name, func(t *testing.T) {
			m := familyAbstractFixture(t, false)
			mutate(&m)
			for i := range m.Members {
				m.Members[i].Digest = familyDigest(m.Members[i].Definition)
			}
			m.ManifestDigest = SchemaFamilyManifestDigest(m.RootID, m.Members, m.ChangeKind)
			if ValidateSchemaFamilyMigration(m) == nil {
				t.Fatal("accepted mixed abstract migration")
			}
		})
	}
}
