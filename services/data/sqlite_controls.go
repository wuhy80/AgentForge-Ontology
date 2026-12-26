package data

import (
	"context"
	"database/sql"
	"strings"
)

// Keep the exact DDL as a format marker. SQLite stores CREATE TABLE SQL
// without a trailing semicolon. Never repair or replace a partial control set:
// recreating a missing receipt table would silently lose idempotency.
var sqliteWriteControls = []struct{ name, ddl string }{
	{"af_source_write_identity", `CREATE TABLE af_source_write_identity (id INTEGER PRIMARY KEY CHECK(id=1),tenant_id TEXT NOT NULL,source_id TEXT NOT NULL,secret BLOB NOT NULL CHECK(length(secret)=32)) STRICT`},
	{"af_source_write_gates", `CREATE TABLE af_source_write_gates (tenant_id TEXT NOT NULL,schema_id TEXT NOT NULL,definition_digest TEXT NOT NULL,table_key TEXT NOT NULL UNIQUE,catalog_signature TEXT NOT NULL,status TEXT NOT NULL,operation_id TEXT NOT NULL,PRIMARY KEY(tenant_id,schema_id)) STRICT`},
	{"af_source_write_receipts", `CREATE TABLE af_source_write_receipts (tenant_id TEXT NOT NULL,schema_id TEXT NOT NULL,subject_id TEXT NOT NULL,operation TEXT NOT NULL,request_key TEXT NOT NULL,request_hash TEXT NOT NULL,response TEXT NOT NULL,PRIMARY KEY(tenant_id,schema_id,subject_id,operation,request_key)) STRICT`},
	{"af_source_write_outbox", `CREATE TABLE af_source_write_outbox (id TEXT PRIMARY KEY,tenant_id TEXT NOT NULL,schema_id TEXT NOT NULL,entity_id TEXT NOT NULL,event_type TEXT NOT NULL,payload TEXT NOT NULL,created_at TEXT NOT NULL DEFAULT CURRENT_TIMESTAMP) STRICT`},
}

func initializeSQLiteWriteControls(ctx context.Context, tx *sql.Tx) error {
	var existing bool
	if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM main.sqlite_schema WHERE lower(name) GLOB 'af_source_write_*')`).Scan(&existing); err != nil {
		return err
	}
	if !existing {
		for _, control := range sqliteWriteControls {
			if _, err := tx.ExecContext(ctx, control.ddl); err != nil {
				return err
			}
		}
	}
	return validateSQLiteWriteControls(ctx, tx)
}

func validateSQLiteWriteControls(ctx context.Context, tx *sql.Tx) error {
	for _, control := range sqliteWriteControls {
		var ddl string
		err := tx.QueryRowContext(ctx, `SELECT sql FROM main.sqlite_schema WHERE type='table' AND name=?`, control.name).Scan(&ddl)
		if err != nil && err != sql.ErrNoRows {
			return err
		}
		if ddl != control.ddl {
			return mappedWriteUnsupported("sqlite_write_controls_changed")
		}
		if err := sqliteWriteEffects(ctx, tx, control.name); err != nil {
			return err
		}
	}
	return nil
}

// Foreign key names in REFERENCES clauses may differ in ASCII case from the
// target name. Inspect both directions even when foreign_keys is currently off.
// Autoindexes backing the exact control-table PK/UNIQUE clauses have NULL sql.
func sqliteWriteEffects(ctx context.Context, tx *sql.Tx, name string) error {
	var unsafe bool
	err := tx.QueryRowContext(ctx, `SELECT
 EXISTS(SELECT 1 FROM main.sqlite_schema WHERE tbl_name=? COLLATE NOCASE AND
 (type='trigger' OR (type='index' AND sql IS NOT NULL))) OR
 EXISTS(SELECT 1 FROM temp.sqlite_schema WHERE tbl_name=? COLLATE NOCASE) OR
 EXISTS(SELECT 1 FROM main.sqlite_schema AS t JOIN pragma_foreign_key_list(t.name,'main') AS f
 WHERE t.type='table' AND (t.name=? COLLATE NOCASE OR f."table"=? COLLATE NOCASE))`, name, name, name, name).Scan(&unsafe)
	if err != nil {
		return err
	}
	if unsafe {
		return mappedWriteUnsupported("mapped_write_effects_unsupported")
	}
	return nil
}

func validateSQLiteWriteSnapshot(ctx context.Context, tx *sql.Tx, t *mappedTable) error {
	if t == nil || t.source.Driver != "sqlite" || t.source.TenantIsolation != "dedicated" || t.tenantColumn != "" || t.namespace != "main" || !t.primary || t.managed {
		return mappedWriteUnsupported("mapped_write_scope_unsupported")
	}
	current, err := sqliteMappingSnapshot(ctx, tx, t.source, t.name)
	if err != nil {
		return err
	}
	if current.Signature != t.catalog.Signature {
		return problem(409, "source_drift", "SQLite 来源表结构已改变，请重新核对映射")
	}
	if err := validateMappedCatalog([]*mappedTable{t}); err != nil {
		return err
	}
	key, ok := t.column(t.keyColumn)
	if !ok || !key.PrimaryKey || key.DataType != "int64" || len(current.Indexes) != 1 {
		return mappedWriteUnsupported("mapped_write_key_unsupported")
	}
	mapped := map[string]bool{t.keyColumn: true}
	for _, field := range t.properties {
		if field.Mapping.Column == t.keyColumn {
			return mappedWriteUnsupported("mapped_write_key_property_unsupported")
		}
		mapped[field.Mapping.Column] = true
	}
	if len(mapped) != len(current.Columns) || len(t.properties)+1 != len(current.Columns) {
		return mappedWriteUnsupported("mapped_write_columns_unsupported")
	}
	// A declared conflict policy may silently replace or ignore a row. SQLite
	// exposes no pragma for these clauses, so reject ambiguous declarations too.
	var ddl string
	if err := tx.QueryRowContext(ctx, `SELECT sql FROM main.sqlite_schema WHERE type='table' AND name=?`, t.name).Scan(&ddl); err != nil {
		return err
	}
	ddl = strings.ToUpper(ddl)
	if strings.Contains(ddl, "CONFLICT") || strings.Contains(ddl, "CHECK") {
		return mappedWriteUnsupported("mapped_write_effects_unsupported")
	}
	return sqliteWriteEffects(ctx, tx, t.name)
}
