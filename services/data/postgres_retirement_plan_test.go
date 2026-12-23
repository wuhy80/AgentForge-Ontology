package data

import (
	"reflect"
	"slices"
	"testing"

	c "github.com/wuhy80/AgentForge-Ontology/contracts"
)

func TestPostgreSQLRetirementPlan(t *testing.T) {
	old := pgDDLTestSchema()
	old.TenantID = "租户'-$1-?"
	old.Schema.Properties[0].Name = `旧"编号`
	old.Schema.Properties = append(old.Schema.Properties, c.Property{ID: c.NewID(), Name: "备注", DataType: "text", Nullable: true})
	old.Schema.Indexes = []c.Index{{ID: c.NewID(), FieldIDs: []string{old.Schema.Properties[1].ID}}}
	old.Schema.DroppedFieldIDs = []string{c.NewID()}

	retired := cloneMigrationDefinition(old)
	fields := retired.Schema.Properties
	fields[0].Deprecated, fields[2].Deprecated = true, true
	removed := cloneMigrationDefinition(retired)
	removed.Schema.Properties = removed.Schema.Properties[1:2]
	// New tombstones need not be in column order. SQL must follow the old definition.
	removed.Schema.DroppedFieldIDs = append(removed.Schema.DroppedFieldIDs, fields[2].ID, fields[0].ID)

	t.Run("restoreDuringAddition", func(t *testing.T) {
		b := cloneMigrationDefinition(retired)
		b.Schema.Properties[0].Deprecated = false
		b.Schema.Properties = append(b.Schema.Properties, c.Property{ID: c.NewID(), Name: "追加", DataType: "text", Nullable: true})
		if _, _, _, err := pgAdditionPlan(retired, b); err == nil {
			t.Fatal("addition silently restored a retired field")
		}
	})
	t.Run("retire", func(t *testing.T) {
		alter, statements, args, err := pgRetirementPlan(old, retired)
		if err != nil || !reflect.DeepEqual(alter, c.SchemaAlteration{}) || len(statements) != 0 || len(args) != 0 {
			t.Fatalf("retirement should only change metadata: %+v, %v, %#v, %v", alter, statements, args, err)
		}
	})
	checkRemoval := func(t *testing.T, a, b c.Definition, dropped []c.Property, clauses string) {
		t.Helper()
		table := "public." + pgManagedIdent(tableName(a.ID))
		want := c.SchemaAlteration{Dropped: dropped}
		sql := []string{
			"ALTER TABLE " + table + " " + clauses,
			"UPDATE " + table + ` SET "etag"=gen_random_uuid()::text WHERE "tenant_id"=$1`,
		}
		for range 2 {
			alter, statements, args, err := pgRetirementPlan(a, b)
			if err != nil || !reflect.DeepEqual(alter, want) || !slices.Equal(statements, sql) ||
				!reflect.DeepEqual(args, [][]any{nil, {a.TenantID}}) {
				t.Fatalf("unexpected removal: %+v, %v, %#v, %v", alter, statements, args, err)
			}
		}
	}
	t.Run("firstRemoval", func(t *testing.T) {
		a := pgDDLTestSchema()
		a.Schema.Properties[1].Deprecated = true
		field := a.Schema.Properties[1]
		b := cloneMigrationDefinition(a)
		familyRemoveField(&b, field.ID)
		checkRemoval(t, a, b, []c.Property{field}, "DROP COLUMN "+pgManagedIdent(columnName(field.ID)))
	})
	t.Run("multipleColumns", func(t *testing.T) {
		checkRemoval(t, retired, removed, []c.Property{fields[0], fields[2]},
			"DROP COLUMN "+pgManagedIdent(columnName(fields[0].ID))+", DROP COLUMN "+pgManagedIdent(columnName(fields[2].ID)))
	})

	checkError := func(t *testing.T, a, b c.Definition, code string) {
		t.Helper()
		alter, statements, args, err := pgRetirementPlan(a, b)
		if api, ok := err.(*apiError); !ok || api.status != 422 || api.code != code ||
			!reflect.DeepEqual(alter, c.SchemaAlteration{}) || len(statements) != 0 || len(args) != 0 {
			t.Fatalf("expected %s without a partial plan: %+v, %v, %#v, %#v", code, alter, statements, args, err)
		}
	}
	t.Run("indexDependency", func(t *testing.T) {
		a := cloneMigrationDefinition(retired)
		a.Schema.Indexes[0].FieldIDs = []string{fields[0].ID}
		b := cloneMigrationDefinition(a)
		familyRemoveField(&b, fields[0].ID)
		checkError(t, a, b, "field_retirement_blocked")
	})
	t.Run("calculationDependency", func(t *testing.T) {
		a := pgDDLTestSchema()
		a.Schema.Properties[1].Deprecated = true
		qty := a.Schema.Properties[1].ID
		a.Schema.Properties = append(a.Schema.Properties, c.Property{
			ID: c.NewID(), Name: "双倍", DataType: "decimal", Precision: 20, ReadOnly: true, Nullable: true,
			Calculation: &c.Calculation{Strategy: "virtual", Expression: c.CalculationExpression{Op: "add",
				Args: []c.CalculationField{{FieldID: qty}, {FieldID: qty}}}},
		})
		b := cloneMigrationDefinition(a)
		familyRemoveField(&b, qty)
		checkError(t, a, b, "field_retirement_blocked")
	})
	t.Run("qualityDependency", func(t *testing.T) {
		a := cloneMigrationDefinition(old)
		a.Schema.QualityRules = []c.DataQualityRule{{ID: c.NewID(), Name: "查重", Kind: "duplicate", FieldIDs: []string{fields[0].ID}}}
		b := cloneMigrationDefinition(a)
		b.Schema.Properties[0].Deprecated = true
		checkError(t, a, b, "field_retirement_blocked")
	})
	reject := func(t *testing.T, a, b c.Definition) {
		t.Helper()
		checkError(t, a, b, "unsupported_migration")
	}
	t.Run("unchanged", func(t *testing.T) { reject(t, old, old) })
	t.Run("restore", func(t *testing.T) { reject(t, retired, old) })
	t.Run("skipRetirement", func(t *testing.T) { reject(t, old, removed) })
	t.Run("changeTenant", func(t *testing.T) {
		next := cloneMigrationDefinition(removed)
		next.TenantID = c.NewID()
		reject(t, retired, next)
	})
	for _, tc := range []struct {
		name string
		edit func(s *c.Schema)
	}{
		{"append", func(s *c.Schema) {
			s.Properties = append(s.Properties, c.Property{ID: c.NewID(), Name: "新增", DataType: "boolean", Nullable: true})
		}},
		{"rename", func(s *c.Schema) { s.Properties[1].Name = "新数量" }},
		{"widen", func(s *c.Schema) { s.Properties[0].DataType = "text" }},
		{"rebind", func(s *c.Schema) { s.Indexes[0].FieldIDs = []string{s.Properties[0].ID} }},
		{"reorder", func(s *c.Schema) { s.Properties[0], s.Properties[2] = s.Properties[2], s.Properties[0] }},
		{"addMark", func(s *c.Schema) { s.DroppedFieldIDs = append(s.DroppedFieldIDs, c.NewID()) }},
	} {
		t.Run("retire/"+tc.name, func(t *testing.T) {
			next := cloneMigrationDefinition(retired)
			tc.edit(next.Schema)
			reject(t, old, next)
		})
	}
	for _, tc := range []struct {
		name string
		edit func(s *c.Schema)
	}{
		{"missingMark", func(s *c.Schema) { s.DroppedFieldIDs = s.DroppedFieldIDs[:2] }},
		{"extraMark", func(s *c.Schema) { s.DroppedFieldIDs = append(s.DroppedFieldIDs, c.NewID()) }},
		{"duplicateMark", func(s *c.Schema) { s.DroppedFieldIDs = append(s.DroppedFieldIDs, fields[0].ID) }},
		{"lostHistory", func(s *c.Schema) { s.DroppedFieldIDs = s.DroppedFieldIDs[1:] }},
		{"reuseID", func(s *c.Schema) { s.Properties[0].ID = s.DroppedFieldIDs[0] }},
		{"retireAnother", func(s *c.Schema) { s.Properties[0].Deprecated = true }},
		{"rename", func(s *c.Schema) { s.Properties[0].Name = "新数量" }},
		{"dropIndex", func(s *c.Schema) { s.Indexes = nil }},
	} {
		t.Run("remove/"+tc.name, func(t *testing.T) {
			next := cloneMigrationDefinition(removed)
			tc.edit(next.Schema)
			reject(t, retired, next)
		})
	}
	for _, tc := range []struct {
		name string
		edit func(s *c.Schema)
	}{
		{"invalidMark", func(s *c.Schema) { s.DroppedFieldIDs[0] = "invalid" }},
		{"reuseID", func(s *c.Schema) { s.DroppedFieldIDs[0] = s.Properties[1].ID }},
		{"abstract", func(s *c.Schema) { s.Abstract = true }},
		{"inheritance", func(s *c.Schema) {
			s.BaseSchemaRef = &c.SchemaReference{ID: c.NewID()}
			s.AncestorIDs = []string{s.BaseSchemaRef.ID}
		}},
		{"mappedTable", func(s *c.Schema) { s.StorageBinding = &c.StorageBinding{} }},
		{"mappedField", func(s *c.Schema) { s.Properties[1].Mapping = &c.PropertyMapping{Column: "qty"} }},
		{"file", func(s *c.Schema) {
			s.Properties = append(s.Properties, c.Property{ID: c.NewID(), Name: "附件", DataType: "longtext", Nullable: true, FileKind: c.FilePropertyAttachment})
		}},
		{"lifecycle", func(s *c.Schema) { s.Lifecycle = &c.SchemaLifecycle{} }},
	} {
		t.Run("schema/"+tc.name, func(t *testing.T) {
			a := cloneMigrationDefinition(old)
			tc.edit(a.Schema)
			b := cloneMigrationDefinition(a)
			b.Schema.Properties[0].Deprecated = true
			reject(t, a, b)
		})
	}
}
