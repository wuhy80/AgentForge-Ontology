package data

import (
	"bytes"
	"slices"
	"strings"

	c "github.com/wuhy80/AgentForge-Ontology/contracts"
)

// pgAdditionPlan shares the SQL between preview and execution. Only execution
// receives the corresponding argument lists, one entry per statement.
func pgAdditionPlan(old, next c.Definition) (c.SchemaAddition, []string, [][]any, error) {
	fail := func(err error) (c.SchemaAddition, []string, [][]any, error) {
		return c.SchemaAddition{}, []string{}, [][]any{}, err
	}
	addition, err := c.ValidateSchemaAddition(old, next)
	if err != nil {
		return fail(problem(422, "unsupported_migration", err.Error()))
	}
	// ValidateSchemaAddition ignores retirement for platforms that perform
	// a separate dependency scan. Do not let an addition bypass that scan.
	if len(c.AffectedSchemaFields(old.Schema, next.Schema)) != 0 {
		return fail(problem(422, "unsupported_migration", "PostgreSQL 安全追加不能同时退役已有属性"))
	}
	before, err := postgresManagedTable(old)
	if err != nil {
		return fail(err)
	}
	after, err := postgresManagedTable(next)
	if err != nil {
		return fail(err)
	}
	// ADD COLUMN always appends. Catalog verification compares physical order,
	// so only virtual properties may be interleaved with the existing columns.
	addition.Properties = physicalProperties(addition.Properties)
	n := len(before.columns)
	if len(after.columns) != n+len(addition.Properties) || !slices.Equal(before.columns, after.columns[:n]) {
		return fail(problem(422, "unsupported_migration", "PostgreSQL 只能在原有物理列末尾追加属性，不能调整已有列顺序"))
	}

	statements := []string{}
	bindings := [][]any{}
	emit := func(statement string, args ...any) {
		statements = append(statements, statement)
		bindings = append(bindings, args)
	}
	table := "public." + pgManagedIdent(after.name)
	columns := after.columns[n:]
	if len(columns) > 0 {
		var sets []string
		var args []any
		for i, col := range columns {
			// Tighten nullability only after the tenant's rows are backfilled.
			column := pgManagedIdent(col.name) + " " + col.dataType
			if col.binaryCollation {
				column += ` COLLATE "C"`
			}
			emit("ALTER TABLE " + table + " ADD COLUMN " + column)
			p := addition.Properties[i]
			sets = append(sets, platformBackfillAssignment(p))
			if p.BackfillFromFieldID != "" {
				continue
			}
			var value any
			if len(p.Default) > 0 {
				value, err = typedValue(p, bytes.TrimSpace(p.Default))
				if err != nil {
					return fail(err)
				}
			}
			args = append(args, value)
		}
		sets = append(sets, `"etag"=gen_random_uuid()::text`)
		update := "UPDATE " + table + " SET " + strings.Join(sets, ",") + ` WHERE "tenant_id"=?`
		emit(managedSQL(update, true), append(args, old.TenantID)...)
		for _, col := range columns {
			if !col.nullable {
				emit("ALTER TABLE " + table + " ALTER COLUMN " + pgManagedIdent(col.name) + " SET NOT NULL")
			}
		}
	}
	if len(addition.Indexes) > 0 {
		// The initial DDL emits CREATE TABLE followed by secondary indexes in
		// declaration order. Existing indexes need not be a prefix of that list.
		ddl := after.statements()
		byID := make(map[string]string, len(next.Schema.Indexes))
		for i, index := range next.Schema.Indexes {
			byID[index.ID] = ddl[i+1]
		}
		for _, index := range addition.Indexes {
			emit(byID[index.ID])
		}
	}
	return addition, statements, bindings, nil
}
