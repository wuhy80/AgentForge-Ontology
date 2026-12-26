package data

import (
	"reflect"
	"slices"
	"strings"
	"testing"

	c "github.com/wuhy80/AgentForge-Ontology/contracts"
)

func TestPostgreSQLAdditionPlanDefaults(t *testing.T) {
	old := pgDDLTestSchema()
	old.TenantID = "租户'-$1"
	next := cloneMigrationDefinition(old)
	const value = "初始'); DROP TABLE secrets; -- ? $1"
	fields := []c.Property{
		{ID: c.NewID(), Name: "名称", DataType: "string", Required: true, Default: raw(value)},
		{ID: c.NewID(), Name: "备注", DataType: "text", Nullable: true},
		{ID: c.NewID(), Name: "引用", DataType: "uuid", Nullable: true, Default: raw(nil)},
		{ID: c.NewID(), Name: "启用", DataType: "boolean", Nullable: true, Default: raw(false)},
		{ID: c.NewID(), Name: "总数", DataType: "int64", Default: raw("9007199254740993")},
		{ID: c.NewID(), Name: "单价", DataType: "decimal", Precision: 20, Scale: 2, Nullable: true, Default: raw("9007199254740993.10")},
		{ID: c.NewID(), Name: "时间", DataType: "timestamp", Nullable: true, Default: raw("2026-01-01T08:00:00.123456+08:00")},
	}
	next.Schema.Properties = append(next.Schema.Properties, fields...)
	addition, statements, bindings, err := pgAdditionPlan(old, next)
	if err != nil || !reflect.DeepEqual(addition.Properties, fields) {
		t.Fatalf("unexpected additions: %v, %v", addition, err)
	}
	table := "public." + pgManagedIdent(tableName(old.ID))
	col := func(i int) string { return pgManagedIdent(columnName(fields[i].ID)) }
	add := "ALTER TABLE " + table + " ADD COLUMN "
	want := []string{
		add + col(0) + ` character varying(255) COLLATE "C"`,
		add + col(1) + ` text COLLATE "C"`,
		add + col(2) + ` character varying(36) COLLATE "C"`,
		add + col(3) + " boolean",
		add + col(4) + " bigint",
		add + col(5) + " numeric(20,2)",
		add + col(6) + " timestamp(6) with time zone",
		"UPDATE " + table + " SET " + col(0) + "=$1," + col(1) + "=$2," + col(2) + "=$3," + col(3) + "=$4," +
			col(4) + "=$5," + col(5) + "=$6," + col(6) + `=$7,"etag"=gen_random_uuid()::text WHERE "tenant_id"=$8`,
		"ALTER TABLE " + table + " ALTER COLUMN " + col(0) + " SET NOT NULL",
		"ALTER TABLE " + table + " ALTER COLUMN " + col(4) + " SET NOT NULL",
	}
	args := make([][]any, len(want))
	args[len(fields)] = []any{value, nil, nil, false, int64(9007199254740993), "9007199254740993.10", "2026-01-01 00:00:00.123456", old.TenantID}
	if !slices.Equal(statements, want) || !reflect.DeepEqual(bindings, args) {
		t.Fatalf("unexpected SQL or bound values: %v, %#v", statements, bindings)
	}
}

func TestPostgreSQLAdditionPlanCopy(t *testing.T) {
	old := pgDDLTestSchema()
	// The source was already retired by a separate change.
	old.Schema.Properties[1].Deprecated = true
	next := cloneMigrationDefinition(old)
	source := old.Schema.Properties[1].ID
	copied := c.Property{ID: c.NewID(), Name: "原数量", DataType: "int64", Nullable: true, BackfillFromFieldID: source}
	field := c.Property{ID: c.NewID(), Name: "标记", DataType: "boolean", Default: raw(true)}
	next.Schema.Properties = append(next.Schema.Properties, copied, field)
	next.Schema.Indexes = []c.Index{{ID: c.NewID(), FieldIDs: []string{copied.ID, field.ID}, Unique: true}}
	addition, statements, bindings, err := pgAdditionPlan(old, next)
	if err != nil || len(addition.Properties) != 2 || len(statements) != 5 || len(bindings) != len(statements) {
		t.Fatalf("unexpected copy plan: %v, %v", statements, err)
	}
	dest := pgManagedIdent(columnName(copied.ID))
	assignment := dest + "=" + pgManagedIdent(columnName(source)) + "," + pgManagedIdent(columnName(field.ID)) + "=$1"
	if !strings.Contains(statements[2], " SET "+assignment+`,"etag"=gen_random_uuid()::text WHERE "tenant_id"=$2`) ||
		!reflect.DeepEqual(bindings[2], []any{true, old.TenantID}) || !strings.HasSuffix(statements[3], " SET NOT NULL") ||
		!strings.HasPrefix(statements[4], "CREATE UNIQUE INDEX ") {
		t.Fatalf("copy consumed an argument or indexed before backfill: %v, %#v", statements, bindings)
	}

	// Retained copy declarations must never run again on later additions.
	later := cloneMigrationDefinition(next)
	later.Schema.Properties = append(later.Schema.Properties, c.Property{ID: c.NewID(), Name: "后续", DataType: "string", Nullable: true})
	addition, statements, bindings, err = pgAdditionPlan(next, later)
	if err != nil || len(addition.Properties) != 1 || len(statements) != 2 || strings.Contains(strings.Join(statements, " "), dest) ||
		!reflect.DeepEqual(bindings, [][]any{nil, {nil, old.TenantID}}) {
		t.Fatalf("unexpected subsequent addition: %v, %#v, %v", statements, bindings, err)
	}
}

func TestPostgreSQLAdditionPlanIndexes(t *testing.T) {
	old := pgDDLTestSchema()
	code, quantity := old.Schema.Properties[0].ID, old.Schema.Properties[1].ID
	old.Schema.Indexes = []c.Index{{ID: c.NewID(), FieldIDs: []string{code}}}
	next := cloneMigrationDefinition(old)
	next.Schema.Indexes[0].Name = "原索引改名"
	plain := c.Index{ID: c.NewID(), FieldIDs: []string{quantity}}
	unique := c.Index{ID: c.NewID(), FieldIDs: []string{quantity, code}, Unique: true}
	fulltext := c.Index{ID: c.NewID(), Type: "fulltext", FieldIDs: []string{code}}
	next.Schema.Indexes = []c.Index{plain, next.Schema.Indexes[0], fulltext, unique}
	addition, statements, bindings, err := pgAdditionPlan(old, next)
	spec := checkPGManagedDDL(t, next)
	ddl := spec.statements()
	if err != nil || len(addition.Properties) != 0 || !reflect.DeepEqual(addition.Indexes, []c.Index{plain, fulltext, unique}) ||
		!slices.Equal(statements, []string{ddl[1], ddl[3], ddl[4]}) || !reflect.DeepEqual(bindings, [][]any{nil, nil, nil}) {
		t.Fatalf("unexpected index-only plan: %v, %#v, %v", statements, bindings, err)
	}
}

func TestPostgreSQLAdditionPlanFulltextReplay(t *testing.T) {
	old := pgDDLTestSchema()
	old.Schema.Indexes = []c.Index{{ID: c.NewID(), Type: "fulltext", FieldIDs: []string{old.Schema.Properties[0].ID}}}
	next := cloneMigrationDefinition(old)
	body := c.Property{ID: c.NewID(), Name: "正文", DataType: "longtext", Nullable: true}
	index := c.Index{ID: c.NewID(), Type: "fulltext", FieldIDs: []string{body.ID}}
	next.Schema.Properties = append(next.Schema.Properties, body)
	next.Schema.Indexes = slices.Insert(next.Schema.Indexes, 0, index)
	after := checkPGManagedDDL(t, next)
	for range 2 {
		addition, statements, bindings, err := pgAdditionPlan(old, next)
		if err != nil || !reflect.DeepEqual(addition.Indexes, []c.Index{index}) || len(statements) != 3 ||
			!strings.HasPrefix(statements[0], "ALTER TABLE ") || !strings.HasPrefix(statements[1], "UPDATE ") ||
			statements[2] != after.statements()[1] || !reflect.DeepEqual(bindings, [][]any{nil, {nil, old.TenantID}, nil}) {
			t.Fatalf("expected only the new GIN index after backfill: %v, %#v, %v", statements, bindings, err)
		}
	}
	req := c.PrepareRequest{Definition: next, OperationID: c.NewID(), PreviousDigest: digest(old), Digest: digest(next)}
	converted := cloneMigrationDefinition(next)
	converted.Schema.Indexes[1].Type = "" // Same index ID and string field, different physical key.
	for _, status := range []string{"prepared", "ready"} {
		gate := pgPublicationGate{operation: req.OperationID, status: status, current: req.Digest,
			previous: req.PreviousDigest, signature: pgPublicationSignature(next)}
		for _, step := range []pgPublicationStep{pgPrepare, pgActivate} {
			if upgrade, err := gate.checkRequest(req, pgPublicationSignature(next), step); err != nil || upgrade {
				t.Fatalf("%s replay requested another migration: %v", gate.status, err)
			}
			if _, err := gate.checkRequest(req, pgPublicationSignature(converted), step); err == nil {
				t.Fatal("accepted a B-tree signature instead of the original GIN index on replay")
			}
		}
	}
}

func TestPostgreSQLAdditionPlanVirtual(t *testing.T) {
	old := pgDDLTestSchema()
	next := cloneMigrationDefinition(old)
	quantity := old.Schema.Properties[1].ID
	virtual := c.Property{ID: c.NewID(), Name: "双倍", DataType: "decimal", Precision: 20, ReadOnly: true, Nullable: true,
		Calculation: &c.Calculation{Strategy: "virtual", Expression: c.CalculationExpression{Op: "add",
			Args: []c.CalculationField{{FieldID: quantity}, {FieldID: quantity}}}}}
	next.Schema.Properties = slices.Insert(next.Schema.Properties, 1, virtual)
	addition, statements, bindings, err := pgAdditionPlan(old, next)
	if err != nil || len(addition.Properties) != 0 || statements == nil || len(statements) != 0 || bindings == nil || len(bindings) != 0 {
		t.Fatalf("virtual-only plan must be empty: %v, %#v, %v", statements, bindings, err)
	}
	field := c.Property{ID: c.NewID(), Name: "附注", DataType: "string", Nullable: true}
	next.Schema.Properties = append(next.Schema.Properties, field)
	addition, statements, bindings, err = pgAdditionPlan(old, next)
	if err != nil || !reflect.DeepEqual(addition.Properties, []c.Property{field}) || len(statements) != 2 ||
		!strings.Contains(statements[0], columnName(field.ID)) || !reflect.DeepEqual(bindings, [][]any{nil, {nil, old.TenantID}}) {
		t.Fatalf("virtual field entered physical plan: %v, %#v, %v", statements, bindings, err)
	}
}

func TestPostgreSQLAdditionPlanRejections(t *testing.T) {
	old := pgDDLTestSchema()
	old.Schema.Indexes = []c.Index{{ID: c.NewID(), FieldIDs: []string{old.Schema.Properties[0].ID}}}
	for _, tc := range []struct {
		name string
		edit func(*c.Definition)
	}{
		{"noAddition", func(d *c.Definition) { d.Schema.Properties = d.Schema.Properties[:2] }},
		{"otherTenant", func(d *c.Definition) { d.TenantID = "other" }},
		{"copyAndRetire", func(d *c.Definition) {
			d.Schema.Properties[0].Deprecated = true
			d.Schema.Properties[2].BackfillFromFieldID = old.Schema.Properties[0].ID
		}},
		{"retireExisting", func(d *c.Definition) { d.Schema.Properties[0].Deprecated = true }},
		{"existingDefault", func(d *c.Definition) { d.Schema.Properties[0].Default = raw("已改变") }},
		{"existingIndex", func(d *c.Definition) { d.Schema.Indexes[0].Unique = true }},
		{"reorder", func(d *c.Definition) { p := d.Schema.Properties; p[0], p[1] = p[1], p[0] }},
		{"insertMiddle", func(d *c.Definition) { p := d.Schema.Properties; p[1], p[2] = p[2], p[1] }},
		{"missingDefault", func(d *c.Definition) { d.Schema.Properties[2].Nullable = false }},
		{"nullDefault", func(d *c.Definition) { p := &d.Schema.Properties[2]; p.Nullable, p.Default = false, raw(nil) }},
		{"invalidDefault", func(d *c.Definition) { d.Schema.Properties[2].Default = raw(42) }},
		{"incompatibleCopy", func(d *c.Definition) { d.Schema.Properties[2].BackfillFromFieldID = old.Schema.Properties[1].ID }},
		{"newCopySource", func(d *c.Definition) {
			d.Schema.Properties = append(d.Schema.Properties, c.Property{ID: c.NewID(), Name: "复制", DataType: "string", Nullable: true, BackfillFromFieldID: d.Schema.Properties[2].ID})
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			next := cloneMigrationDefinition(old)
			next.Schema.Properties = append(next.Schema.Properties, c.Property{ID: c.NewID(), Name: "新列", DataType: "string", Nullable: true})
			tc.edit(&next)
			_, statements, bindings, err := pgAdditionPlan(old, next)
			if api, ok := err.(*apiError); !ok || api.status != 422 || api.code != "unsupported_migration" || len(statements) != 0 || len(bindings) != 0 {
				t.Fatalf("expected rejection without partial SQL: %v, %v", statements, err)
			}
		})
	}
}
