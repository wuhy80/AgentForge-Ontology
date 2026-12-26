package data

import (
	"strings"

	c "github.com/wuhy80/AgentForge-Ontology/contracts"
)

// pgAlterationPlan compiles the SQL shared by preview and execution. Bindings
// are positional by statement and only needed when executing the plan.
func pgAlterationPlan(old, next c.Definition) (c.SchemaAlteration, []string, [][]any, error) {
	fail := func(err error) (c.SchemaAlteration, []string, [][]any, error) {
		return c.SchemaAlteration{}, []string{}, [][]any{}, err
	}
	alter, err := c.ValidateSchemaAlteration(old, next)
	if err != nil {
		return fail(problem(422, "unsupported_migration", "PostgreSQL 托管单表可安全追加，或单独执行无损扩型和索引字段切换"))
	}
	return pgAlterationStatements(old, next, alter)
}

func pgAlterationStatements(old, next c.Definition, alter c.SchemaAlteration) (c.SchemaAlteration, []string, [][]any, error) {
	fail := func(err error) (c.SchemaAlteration, []string, [][]any, error) {
		return c.SchemaAlteration{}, []string{}, [][]any{}, err
	}
	a, b := old.Schema, next.Schema
	if len(alter.Dropped) != 0 || len(a.Properties) != len(b.Properties) {
		return fail(problem(422, "unsupported_migration", "PostgreSQL 扩型及索引切换不能同时增删属性"))
	}
	if a.Lifecycle != nil || b.Lifecycle != nil {
		return fail(problem(422, "unsupported_lifecycle", "PostgreSQL 暂不支持带生命周期的模型变更"))
	}
	// The shared validator matches by ID and ignores retirement. Check both
	// directions here, including virtual fields with no catalog column.
	for i, field := range a.Properties {
		target := b.Properties[i]
		if field.ID != target.ID || field.Deprecated != target.Deprecated {
			return fail(problem(422, "unsupported_migration", "PostgreSQL 扩型及索引切换不能重排属性或改变退役状态"))
		}
		if field.FileKind != "" || target.FileKind != "" {
			return fail(problem(422, "unsupported", "PostgreSQL 暂不支持带文件属性的模型变更"))
		}
	}
	// Both the table specification and its DDL put the primary key at
	// position zero, followed by the declared secondary indexes.
	positions := make(map[string]int, len(a.Indexes))
	for i, index := range a.Indexes {
		if index.ID != b.Indexes[i].ID {
			return fail(problem(422, "unsupported_migration", "PostgreSQL 扩型及索引切换不能重排索引声明"))
		}
		positions[index.ID] = i + 1
	}
	before, err := postgresManagedTable(old)
	if err != nil {
		return fail(err)
	}
	after, err := postgresManagedTable(next)
	if err != nil {
		return fail(err)
	}

	var statements []string
	var bindings [][]any
	emit := func(statement string, args ...any) {
		statements = append(statements, statement)
		bindings = append(bindings, args)
	}
	for _, index := range alter.Rebound {
		emit("DROP INDEX public." + pgManagedIdent(before.indexes[positions[index.ID]].name))
	}
	table := "public." + pgManagedIdent(after.name)
	var clauses []string
	for i, col := range after.columns {
		if before.columns[i].dataType == col.dataType {
			continue
		}
		clause := "ALTER COLUMN " + pgManagedIdent(col.name) + " TYPE " + col.dataType
		if col.binaryCollation {
			clause += ` COLLATE "C"`
		}
		clauses = append(clauses, clause)
	}
	if len(clauses) > 0 {
		emit("ALTER TABLE " + table + " " + strings.Join(clauses, ", "))
	}
	if len(alter.Rebound) > 0 {
		ddl := after.statements()
		for _, index := range alter.Rebound {
			emit(ddl[positions[index.ID]])
		}
	}
	// text and longtext share the PostgreSQL type but widening still changes
	// the logical value limit and invalidates the tenant's previous ETags.
	if len(alter.Widened) > 0 {
		emit("UPDATE "+table+` SET "etag"=gen_random_uuid()::text WHERE "tenant_id"=$1`, old.TenantID)
	}
	return alter, statements, bindings, nil
}
