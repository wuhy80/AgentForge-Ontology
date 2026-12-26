package data

import (
	"reflect"
	"slices"
	"testing"

	c "github.com/wuhy80/AgentForge-Ontology/contracts"
)

func TestPostgreSQLAlterationPlanWidening(t *testing.T) {
	for _, tc := range []struct {
		from, to string
		physical string
	}{
		{"string", "text", `text COLLATE "C"`},
		{"string", "longtext", `text COLLATE "C"`},
		{"text", "longtext", ""},
		{"decimal", "decimal", "numeric(38,4)"},
	} {
		t.Run(tc.from+"-"+tc.to, func(t *testing.T) {
			old := pgDDLTestSchema()
			old.TenantID = "租户'-$1-?"
			field := &old.Schema.Properties[0]
			field.DataType, field.Name = tc.from, `原列"名`
			field.Default = raw("默认值'; --")
			if tc.from == "decimal" {
				field.Precision, field.Scale, field.Default = 18, 4, raw("12345678901234.5000")
			} else {
				old.Schema.Indexes = []c.Index{{ID: c.NewID(), Type: "fulltext", FieldIDs: []string{field.ID}}}
			}
			next := cloneMigrationDefinition(old)
			target := &next.Schema.Properties[0]
			target.DataType, target.Name = tc.to, `新列"名`
			if tc.to == "decimal" {
				target.Precision = 38
			}
			alter, statements, args, err := pgAlterationPlan(old, next)
			want := c.SchemaAlteration{Widened: []c.Property{*target}}
			if err != nil || !reflect.DeepEqual(alter, want) {
				t.Fatalf("unexpected widening: %+v, %v", alter, err)
			}
			table := "public." + pgManagedIdent(tableName(old.ID))
			var sql []string
			var bindings [][]any
			if tc.physical != "" {
				sql = append(sql, "ALTER TABLE "+table+" ALTER COLUMN "+pgManagedIdent(columnName(field.ID))+" TYPE "+tc.physical)
				bindings = append(bindings, nil)
			}
			sql = append(sql, "UPDATE "+table+` SET "etag"=gen_random_uuid()::text WHERE "tenant_id"=$1`)
			bindings = append(bindings, []any{old.TenantID})
			if !slices.Equal(statements, sql) || !reflect.DeepEqual(args, bindings) {
				t.Fatalf("unexpected SQL or tenant binding: %v, %#v", statements, args)
			}
		})
	}
}

func TestPostgreSQLAlterationPlanRebound(t *testing.T) {
	old := pgDDLTestSchema()
	code, qty := old.Schema.Properties[0].ID, old.Schema.Properties[1].ID
	note := c.Property{ID: c.NewID(), Name: "备注", DataType: "text", Nullable: true}
	old.Schema.Properties = append(old.Schema.Properties, note)
	old.Schema.Indexes = []c.Index{
		{ID: c.NewID(), FieldIDs: []string{code}},
		{ID: c.NewID(), FieldIDs: []string{code, qty}},
		{ID: c.NewID(), FieldIDs: []string{qty, code}, Unique: true},
		{ID: c.NewID(), Type: "fulltext", FieldIDs: []string{code}},
	}
	next := cloneMigrationDefinition(old)
	indexes := next.Schema.Indexes
	indexes[0].FieldIDs = []string{qty}
	indexes[1].Name = "仅改显示名"
	indexes[2].Name, indexes[2].FieldIDs = `唯一"索引`, []string{code, qty}
	indexes[3].FieldIDs = []string{note.ID}
	before, after := checkPGManagedDDL(t, old), checkPGManagedDDL(t, next)
	ddl := after.statements()
	alter, statements, args, err := pgAlterationPlan(old, next)
	want := []string{
		"DROP INDEX public." + pgManagedIdent(before.indexes[1].name),
		"DROP INDEX public." + pgManagedIdent(before.indexes[3].name),
		"DROP INDEX public." + pgManagedIdent(before.indexes[4].name),
		ddl[1], ddl[3], ddl[4],
	}
	if err != nil || !reflect.DeepEqual(alter, c.SchemaAlteration{Rebound: []c.Index{indexes[0], indexes[2], indexes[3]}}) ||
		!slices.Equal(statements, want) || !reflect.DeepEqual(args, make([][]any, len(want))) {
		t.Fatalf("expected only the three index replacements without an ETag update: %v, %#v, %v", statements, args, err)
	}
}

func TestPostgreSQLAlterationPlanCombined(t *testing.T) {
	old := pgDDLTestSchema()
	code, qty := old.Schema.Properties[0].ID, old.Schema.Properties[1].ID
	price := c.Property{ID: c.NewID(), Name: "单价", DataType: "decimal", Precision: 12, Scale: 2, Nullable: true}
	virtual := c.Property{ID: c.NewID(), Name: "双倍", DataType: "decimal", Precision: 20, ReadOnly: true, Nullable: true,
		Calculation: &c.Calculation{Strategy: "virtual", Expression: c.CalculationExpression{Op: "add",
			Args: []c.CalculationField{{FieldID: qty}, {FieldID: qty}}}}}
	old.Schema.Properties = append(old.Schema.Properties, virtual, price)
	old.Schema.Indexes = []c.Index{
		{ID: c.NewID(), FieldIDs: []string{price.ID}},
		{ID: c.NewID(), FieldIDs: []string{code}, Unique: true},
	}
	next := cloneMigrationDefinition(old)
	fields := next.Schema.Properties
	fields[0].DataType, fields[3].Precision = "longtext", 30
	next.Schema.Indexes[1].FieldIDs = []string{qty, price.ID}
	before, after := checkPGManagedDDL(t, old), checkPGManagedDDL(t, next)
	table := "public." + pgManagedIdent(after.name)
	want := []string{
		"DROP INDEX public." + pgManagedIdent(before.indexes[2].name),
		"ALTER TABLE " + table + " ALTER COLUMN " + pgManagedIdent(columnName(code)) + ` TYPE text COLLATE "C", ALTER COLUMN ` +
			pgManagedIdent(columnName(price.ID)) + " TYPE numeric(30,2)",
		after.statements()[2],
		"UPDATE " + table + ` SET "etag"=gen_random_uuid()::text WHERE "tenant_id"=$1`,
	}
	expected := c.SchemaAlteration{Widened: []c.Property{fields[0], fields[3]}, Rebound: []c.Index{next.Schema.Indexes[1]}}
	for range 2 {
		alter, statements, args, err := pgAlterationPlan(old, next)
		if err != nil || !reflect.DeepEqual(alter, expected) || !slices.Equal(statements, want) ||
			!reflect.DeepEqual(args, [][]any{nil, nil, nil, {old.TenantID}}) {
			t.Fatalf("unexpected combined alteration: %+v, %v, %#v, %v", alter, statements, args, err)
		}
	}
}

func TestPostgreSQLAlterationPlanRejections(t *testing.T) {
	for _, tc := range []struct {
		name string
		edit func(a, b *c.Schema)
	}{
		{"unchanged", func(a, b *c.Schema) { b.Properties[0].DataType = "string" }},
		{"retire", func(a, b *c.Schema) { b.Properties[0].Deprecated = true }},
		{"restore", func(a, b *c.Schema) { a.Properties[1].Deprecated = true }},
		{"dropRetired", func(a, b *c.Schema) {
			a.Properties[2].Deprecated = true
			b.DroppedFieldIDs = []string{a.Properties[2].ID}
			b.Properties = b.Properties[:2]
		}},
		{"reorderFields", func(a, b *c.Schema) { b.Properties[1], b.Properties[2] = b.Properties[2], b.Properties[1] }},
		{"reorderIndexes", func(a, b *c.Schema) { b.Indexes[0], b.Indexes[1] = b.Indexes[1], b.Indexes[0] }},
		{"addField", func(a, b *c.Schema) {
			b.Properties = append(b.Properties, c.Property{ID: c.NewID(), Name: "新列", DataType: "boolean", Nullable: true})
		}},
		{"addIndex", func(a, b *c.Schema) {
			b.Indexes = append(b.Indexes, c.Index{ID: c.NewID(), FieldIDs: []string{b.Properties[2].ID}})
		}},
		{"dropIndex", func(a, b *c.Schema) { b.Indexes = b.Indexes[:1] }},
		{"replaceIndexID", func(a, b *c.Schema) { b.Indexes[0].ID = c.NewID() }},
		{"changeUnique", func(a, b *c.Schema) { b.Indexes[0].Unique = true }},
		{"indexOnText", func(a, b *c.Schema) { b.Indexes[0].FieldIDs = []string{b.Properties[0].ID} }},
		{"unboundOldIndex", func(a, b *c.Schema) { a.Indexes[0].FieldIDs = []string{a.Properties[1].Name} }},
		{"unboundNewIndex", func(a, b *c.Schema) { b.Indexes[0].FieldIDs = []string{b.Properties[1].Name} }},
		{"changeDefault", func(a, b *c.Schema) { b.Properties[0].Default = raw("新值") }},
		{"changeNullable", func(a, b *c.Schema) { b.Properties[0].Nullable = true }},
		{"narrowText", func(a, b *c.Schema) { a.Properties[0].DataType = "longtext" }},
		{"scale", func(a, b *c.Schema) { b.Properties[2].Precision, b.Properties[2].Scale = 20, 3 }},
		{"shrink", func(a, b *c.Schema) { b.Properties[2].Precision = 10 }},
		{"overflow", func(a, b *c.Schema) { b.Properties[2].Precision = 39 }},
		{"enum", func(a, b *c.Schema) { a.Properties[0].EnumID = c.NewID() }},
		{"btreeToFulltext", func(a, b *c.Schema) {
			a.Indexes[0].FieldIDs = []string{a.Properties[0].ID}
			b.Indexes[0].Type, b.Indexes[0].FieldIDs = "fulltext", []string{b.Properties[0].ID}
		}},
		{"fulltextToBtree", func(a, b *c.Schema) {
			a.Indexes[0].Type, a.Indexes[0].FieldIDs = "fulltext", []string{a.Properties[0].ID}
		}},
		{"fulltextToNumber", func(a, b *c.Schema) {
			a.Indexes[0].Type, a.Indexes[0].FieldIDs = "fulltext", []string{a.Properties[0].ID}
			b.Indexes[0].Type = "fulltext"
		}},
		{"file", func(a, b *c.Schema) {
			file := c.Property{ID: c.NewID(), Name: "附件", DataType: "longtext", Nullable: true, FileKind: c.FilePropertyAttachment}
			a.Properties, b.Properties = append(a.Properties, file), append(b.Properties, file)
		}},
		{"mapped", func(a, b *c.Schema) { a.StorageBinding, b.StorageBinding = &c.StorageBinding{}, &c.StorageBinding{} }},
		{"abstract", func(a, b *c.Schema) { b.Abstract = true }},
		{"lifecycle", func(a, b *c.Schema) { b.Lifecycle = &c.SchemaLifecycle{} }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			old := pgDDLTestSchema()
			old.Schema.Properties = append(old.Schema.Properties, c.Property{ID: c.NewID(), Name: "单价", DataType: "decimal", Precision: 12, Scale: 2})
			qty := old.Schema.Properties[1].ID
			old.Schema.Indexes = []c.Index{
				{ID: c.NewID(), FieldIDs: []string{qty}},
				{ID: c.NewID(), FieldIDs: []string{qty}, Unique: true},
			}
			next := cloneMigrationDefinition(old)
			next.Schema.Properties[0].DataType = "text"
			tc.edit(old.Schema, next.Schema)
			alter, statements, args, err := pgAlterationPlan(old, next)
			if api, ok := err.(*apiError); !ok || api.status != 422 || !reflect.DeepEqual(alter, c.SchemaAlteration{}) ||
				len(statements) != 0 || len(args) != 0 {
				t.Fatalf("expected rejection without a partial plan: %+v, %v, %#v, %v", alter, statements, args, err)
			}
		})
	}
}
