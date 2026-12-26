package data

import (
	"context"
	"database/sql"
	"strings"

	c "github.com/wuhy80/AgentForge-Ontology/contracts"
)

// Match by stable ID, since an addition can interleave virtual fields.
func pgRetirementChanged(old, next *c.Schema) bool {
	prior := make(map[string]bool, len(old.Properties))
	for _, field := range old.Properties {
		prior[field.ID] = field.Deprecated
	}
	for _, field := range next.Properties {
		if retired, ok := prior[field.ID]; ok && retired != field.Deprecated {
			return true
		}
	}
	return false
}

// pgRetirementPlan compiles one phase only. Publication checks live dependencies
// for both phases, even when retirement produces no SQL.
func pgRetirementPlan(old, next c.Definition) (c.SchemaAlteration, []string, [][]any, error) {
	if !c.SameSchemaInheritance(old.Schema, next.Schema) {
		return c.SchemaAlteration{}, nil, nil, problem(422, "unsupported_migration", "继承模型变更须通过继承族迁移")
	}
	return pgRetirementStatements(old, next)
}

func pgRetirementStatements(old, next c.Definition) (c.SchemaAlteration, []string, [][]any, error) {
	unsupported := func() (c.SchemaAlteration, []string, [][]any, error) {
		return c.SchemaAlteration{}, []string{}, [][]any{}, problem(422, "unsupported_migration",
			"PostgreSQL 托管单表仅可单独退役普通字段，或单独移除已退役字段并保留删除标记")
	}
	s := old.Schema
	if s == nil || next.Schema == nil || s.Lifecycle != nil {
		return unsupported()
	}
	var alter c.SchemaAlteration
	var err error
	if len(s.Properties) == len(next.Schema.Properties) {
		_, err = c.ValidateSchemaFamilyRetirement(old, next)
	} else {
		alter, err = c.ValidateSchemaFamilyRemoval(old, next)
	}
	if err != nil {
		return unsupported()
	}
	// The strict comparison above permits only a subset of the original
	// physical columns. Check even the fields that survive unchanged.
	for _, field := range s.Properties {
		if field.FileKind != "" {
			return unsupported()
		}
	}
	before, err := postgresManagedTable(old)
	if err != nil {
		return unsupported()
	}
	// The original definition is valid and no references have changed, so
	// newly invalid bindings here point to a field being retired or removed.
	if err := validateSchema(next); err != nil {
		if api, ok := err.(*apiError); ok && (api.code == "invalid_index" || api.code == "invalid_calculation" || api.code == "invalid_quality_rule") {
			return c.SchemaAlteration{}, []string{}, [][]any{}, problem(422, "field_retirement_blocked", "字段仍被索引、计算属性或数据质量规则引用")
		}
		return unsupported()
	}
	if len(alter.Dropped) == 0 {
		return c.SchemaAlteration{}, []string{}, [][]any{}, nil
	}

	table := "public." + pgManagedIdent(before.name)
	clauses := make([]string, len(alter.Dropped))
	for i, field := range alter.Dropped {
		clauses[i] = "DROP COLUMN " + pgManagedIdent(columnName(field.ID))
	}
	statements := []string{
		"ALTER TABLE " + table + " " + strings.Join(clauses, ", "),
		"UPDATE " + table + ` SET "etag"=gen_random_uuid()::text WHERE "tenant_id"=$1`,
	}
	return alter, statements, [][]any{nil, {old.TenantID}}, nil
}

// DROP COLUMN may automatically discard dependent objects even without CASCADE.
// Check the locked catalog again on prepare. A physical column is table-wide,
// so refuse removal on any table containing another tenant's rows.
func preflightPGRemoval(ctx context.Context, tx *sql.Tx, old c.Definition, dropped []c.Property, preview bool) error {
	table := "public." + pgManagedIdent(tableName(old.ID))
	if !preview {
		if _, err := tx.ExecContext(ctx, "LOCK TABLE ONLY "+table+" IN ACCESS EXCLUSIVE MODE"); err != nil {
			return err
		}
	}
	var foreign bool
	if err := tx.QueryRowContext(ctx, "SELECT EXISTS (SELECT FROM "+table+" WHERE tenant_id<>$1)", old.TenantID).Scan(&foreign); err != nil {
		return err
	}
	if foreign {
		return pgManagedCatalogMismatch()
	}
	columns := make([]string, len(dropped))
	for i, field := range dropped {
		columns[i] = columnName(field.ID)
	}
	var dependent bool
	err := tx.QueryRowContext(ctx, `SELECT EXISTS (
		SELECT FROM pg_catalog.pg_attribute a
		JOIN pg_catalog.pg_depend d ON d.refclassid='pg_catalog.pg_class'::regclass
			AND d.refobjid=a.attrelid AND d.refobjsubid=a.attnum
		WHERE a.attrelid=to_regclass($1) AND a.attnum>0 AND NOT a.attisdropped
			AND a.attname::text=ANY($2::text[]))`, table, columns).Scan(&dependent)
	if err != nil {
		return err
	}
	if dependent {
		return problem(422, "field_retirement_blocked", "字段仍存在数据库依赖，请先核对存储结构")
	}
	return nil
}
