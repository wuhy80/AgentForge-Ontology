package data

import (
	"context"
	"database/sql"
	"errors"
	"strings"

	"github.com/jackc/pgx/v5/pgconn"
	c "github.com/wuhy80/AgentForge-Ontology/contracts"
)

// All control identifiers are service constants. PostgreSQL controls live
// in public even if the mapped business table is in a different schema.
func sourceControlSQL(driver, query string) string {
	if driver == "sqlite" {
		return strings.TrimSuffix(strings.TrimSuffix(query, " FOR UPDATE"), " FOR SHARE")
	}
	if driver != "postgresql" {
		return query
	}
	return sourceBind(driver, strings.ReplaceAll(query, "af_source_write_", "public.af_source_write_"))
}

func postgresErrorCode(err error) string {
	var pg *pgconn.PgError
	if errors.As(err, &pg) {
		return pg.Code
	}
	return ""
}

func validatePostgresWriteTable(ctx context.Context, d c.Definition, tables []*mappedTable) error {
	t := tables[0]
	if err := validateMappedCatalog(tables); err != nil {
		return err
	}
	key, exists := t.column(t.keyColumn)
	if !exists || key.DataType != "uuid" || key.Generated || key.Nullable {
		return mappedWriteUnsupported("mapped_write_key_unsupported")
	}
	columns := 1
	if t.tenantColumn != "" {
		columns++
		column, _ := t.column(t.tenantColumn)
		if column.MaxLength < 128 {
			return mappedWriteUnsupported("mapped_write_partition_unsupported")
		}
		for _, idx := range t.catalog.Indexes {
			if idx.Unique && (len(idx.Columns) == 0 || idx.Columns[0] != t.tenantColumn) {
				return mappedWriteUnsupported("mapped_write_partition_unsupported")
			}
		}
	}
	for _, p := range d.Schema.Properties {
		col, found := t.column(p.Mapping.Column)
		if !found || p.Mapping.Column == t.keyColumn || !mappedManagedColumnMatches(t, p, col) {
			return mappedWriteUnsupported("mapped_write_columns_unsupported")
		}
		columns++
	}
	if columns != len(t.catalog.Columns) {
		return mappedWriteUnsupported("mapped_write_columns_unsupported")
	}
	var safe bool
	// Read pg_catalog directly, including inbound foreign keys. Certify only
	// plain tables and ordinary deterministic btree indexes on full columns.
	err := t.db.QueryRowContext(ctx, `SELECT r.relkind='r' AND r.relpersistence='p' AND NOT r.relrowsecurity
 AND NOT EXISTS (SELECT FROM pg_catalog.pg_inherits WHERE inhrelid=r.oid OR inhparent=r.oid)
 AND NOT EXISTS (SELECT FROM pg_catalog.pg_trigger WHERE tgrelid=r.oid)
 AND NOT EXISTS (SELECT FROM pg_catalog.pg_rewrite WHERE ev_class=r.oid)
 AND NOT EXISTS (SELECT FROM pg_catalog.pg_constraint WHERE (conrelid=r.oid OR confrelid=r.oid) AND contype NOT IN ('p','u','n'))
 AND NOT EXISTS (SELECT FROM pg_catalog.pg_attribute a JOIN pg_catalog.pg_collation c ON c.oid=a.attcollation WHERE a.attrelid=r.oid AND NOT a.attisdropped AND NOT c.collisdeterministic)
 AND NOT EXISTS (SELECT FROM pg_catalog.pg_index i JOIN pg_catalog.pg_class ix ON ix.oid=i.indexrelid
 JOIN pg_catalog.pg_am am ON am.oid=ix.relam WHERE i.indrelid=r.oid AND
 (am.amname<>'btree' OR i.indexprs IS NOT NULL OR i.indpred IS NOT NULL OR NOT i.indisvalid OR NOT i.indisready
 OR EXISTS (SELECT FROM unnest(i.indclass) op JOIN pg_catalog.pg_opclass oc ON oc.oid=op WHERE NOT oc.opcdefault OR oc.opcnamespace<>'pg_catalog'::regnamespace)
 OR EXISTS (SELECT FROM unnest(i.indcollation) ic JOIN pg_catalog.pg_collation c ON c.oid=ic WHERE NOT c.collisdeterministic)))
 FROM pg_catalog.pg_class r JOIN pg_catalog.pg_namespace n ON n.oid=r.relnamespace
 WHERE n.nspname=$1 AND r.relname=$2`, t.namespace, t.name).Scan(&safe)
	if err != nil {
		return err
	}
	if !safe {
		return mappedWriteUnsupported("mapped_write_effects_unsupported")
	}
	// pg_catalog is visible even when information_schema.columns hides fields
	// from an account with column-only grants.
	var complete bool
	err = t.db.QueryRowContext(ctx, `SELECT count(*)=$3 FROM pg_catalog.pg_attribute a
 JOIN pg_catalog.pg_class r ON r.oid=a.attrelid JOIN pg_catalog.pg_namespace n ON n.oid=r.relnamespace
 WHERE n.nspname=$1 AND r.relname=$2 AND a.attnum>0 AND NOT a.attisdropped`, t.namespace, t.name, columns).Scan(&complete)
	if err != nil {
		return err
	}
	if !complete {
		return mappedWriteUnsupported("mapped_write_columns_unsupported")
	}
	return validateReverseIndexes(d, tables)
}

func initializePostgresWriteControls(ctx context.Context, tx *sql.Tx) error {
	// PostgreSQL DDL and source registration share the same transaction.
	if _, err := tx.ExecContext(ctx, "SELECT pg_advisory_xact_lock(734820161752832)"); err != nil {
		return err
	}
	for _, ddl := range []string{
		"CREATE TABLE IF NOT EXISTS public.af_source_write_identity (id smallint PRIMARY KEY CHECK(id=1), tenant_id text COLLATE \"C\" NOT NULL,source_id text COLLATE \"C\" NOT NULL,secret bytea NOT NULL)",
		"CREATE TABLE IF NOT EXISTS public.af_source_write_shared_owners (tenant_id text COLLATE \"C\" NOT NULL,source_id uuid NOT NULL,secret bytea NOT NULL,PRIMARY KEY(tenant_id,source_id))",
		"CREATE TABLE IF NOT EXISTS public.af_source_write_gates (tenant_id text COLLATE \"C\" NOT NULL,schema_id uuid NOT NULL,definition_digest text NOT NULL,table_key text NOT NULL UNIQUE,catalog_signature text NOT NULL,status text NOT NULL,operation_id text NOT NULL,PRIMARY KEY(tenant_id,schema_id))",
		"CREATE TABLE IF NOT EXISTS public.af_source_write_receipts (tenant_id text COLLATE \"C\" NOT NULL,schema_id uuid NOT NULL,subject_id text COLLATE \"C\" NOT NULL,operation text COLLATE \"C\" NOT NULL,request_key text COLLATE \"C\" NOT NULL,request_hash text NOT NULL,response text NOT NULL,PRIMARY KEY(tenant_id,schema_id,subject_id,operation,request_key))",
		"CREATE TABLE IF NOT EXISTS public.af_source_write_outbox (id uuid PRIMARY KEY,tenant_id text COLLATE \"C\" NOT NULL,schema_id uuid NOT NULL,entity_id uuid NOT NULL,event_type text NOT NULL,payload text NOT NULL,created_at timestamptz NOT NULL DEFAULT CURRENT_TIMESTAMP)",
	} {
		if _, err := tx.ExecContext(ctx, ddl); err != nil {
			return err
		}
	}
	return nil
}

func sourceRegistrationSQL(driver, insert, mysqlNoop string) string {
	if driver == "postgresql" || driver == "sqlite" {
		return sourceControlSQL(driver, insert+" ON CONFLICT DO NOTHING")
	}
	return insert + " ON DUPLICATE KEY UPDATE " + mysqlNoop
}
