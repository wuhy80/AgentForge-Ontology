package data

import (
	"bytes"
	"context"
	"database/sql"
	"slices"
	"strings"

	c "github.com/wuhy80/AgentForge-Ontology/contracts"
)

// The caller has validated the additive change and verified the old table.
// Use the DDL compiler's physical names, including for
// non-unique indexes and indexes whose backfill cannot produce duplicates.
func preflightPGAddition(ctx context.Context, tx *sql.Tx, old c.Definition, addition c.SchemaAddition) error {
	if len(addition.Indexes) == 0 {
		return nil
	}
	spec, err := pgInitialSchemaTable(tableName(old.ID), &c.Schema{
		Properties: slices.Concat(old.Schema.Properties, addition.Properties),
		Indexes:    addition.Indexes,
	})
	if err != nil {
		return err
	}
	added := make(map[string]c.Property, len(addition.Properties))
	for _, p := range addition.Properties {
		if p.BackfillFromFieldID != "" {
			source, ok := findProperty(old.Schema, p.BackfillFromFieldID)
			if !ok || source.ID != p.BackfillFromFieldID || !c.CanCopySchemaField(source, p) {
				return problem(422, "invalid_schema_backfill", "复制回填需要已有的同类型、同精度存储属性")
			}
		}
		added[p.ID] = p
	}
	names := make([]any, 0, len(addition.Indexes))
	for _, index := range spec.indexes {
		if !index.primary {
			names = append(names, index.name)
		}
	}
	// All relation kinds share PostgreSQL's schema-wide namespace.
	occupied := `SELECT EXISTS (SELECT 1 FROM pg_catalog.pg_class r
		JOIN pg_catalog.pg_namespace n ON n.oid=r.relnamespace
		WHERE n.nspname='public' AND r.relname IN (?` + strings.Repeat(",?", len(names)-1) + "))"
	var exists bool
	if err := tx.QueryRowContext(ctx, managedSQL(occupied, true), names...).Scan(&exists); err != nil {
		return err
	}
	if exists {
		return problem(409, "unmanaged_table", "表或索引名称已占用，请核对物理结构")
	}

	return preflightPGUnique(ctx, tx, old, addition.Indexes, added)
}

func preflightPGUnique(ctx context.Context, tx *sql.Tx, old c.Definition, indexes []c.Index, added map[string]c.Property) error {
	for _, index := range indexes {
		if !index.Unique {
			continue
		}
		query := pgAdditionDuplicateQuery(tableName(old.ID), index, added)
		if query == "" {
			continue
		}
		var exists bool
		if err := tx.QueryRowContext(ctx, query, old.TenantID).Scan(&exists); err != nil {
			return err
		}
		if exists {
			return problem(422, "migration_unique_conflict", "现有数据与目标唯一索引冲突，请先处理重复值")
		}
	}
	return nil
}

// PostgreSQL's default unique indexes treat NULLs as distinct. A non-NULL
// constant cannot distinguish old rows, while a copy varies with its source.
func pgAdditionDuplicateQuery(table string, index c.Index, added map[string]c.Property) string {
	groups := []string{`"tenant_id"`}
	conditions := []string{`"tenant_id"=$1`}
	for _, id := range index.FieldIDs {
		if p, ok := added[id]; ok {
			if p.BackfillFromFieldID == "" {
				if len(p.Default) == 0 || bytes.Equal(bytes.TrimSpace(p.Default), []byte("null")) {
					return ""
				}
				continue
			}
			id = p.BackfillFromFieldID
		}
		column := pgManagedIdent(columnName(id))
		if !slices.Contains(groups, column) {
			groups = append(groups, column)
			conditions = append(conditions, column+" IS NOT NULL")
		}
	}
	return "SELECT EXISTS (SELECT 1 FROM ONLY public." + pgManagedIdent(table) +
		" WHERE " + strings.Join(conditions, " AND ") +
		" GROUP BY " + strings.Join(groups, ",") + " HAVING COUNT(*)>1)"
}
