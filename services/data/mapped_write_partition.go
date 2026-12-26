package data

import (
	"context"
	"database/sql"
	"strings"

	c "github.com/wuhy80/AgentForge-Ontology/contracts"
)

func mappedWriteScope(tables []*mappedTable) bool {
	if len(tables) != 1 || !tables[0].primary {
		return false
	}
	t := tables[0]
	if t.source.Driver == "sqlite" {
		return t.source.SQLiteWritable && t.namespace == "main" && t.source.TenantIsolation == "dedicated" && t.tenantColumn == ""
	}
	if t.source.Driver != "mysql" && t.source.Driver != "postgresql" {
		return false
	}
	switch t.source.TenantIsolation {
	case "dedicated":
		return t.tenantColumn == ""
	case "column":
		return t.tenantColumn != "" && (t.source.Driver == "postgresql" || t.namespace == t.source.Database)
	}
	return false
}

func mappedWriteTableKey(t *mappedTable) string {
	if t.tenantColumn == "" {
		return digest(t.locator())
	}
	// One schema per tenant and physical table, including source aliases.
	namespace, name := t.namespace, t.name
	if t.source.Driver == "mysql" {
		namespace, name = strings.ToLower(namespace), strings.ToLower(name)
	}
	return digest([]string{"partition", t.source.TenantID, namespace, name})
}

func validateSharedWritePartition(ctx context.Context, t *mappedTable, collations map[string]string) error {
	column, ok := t.column(t.tenantColumn)
	if !ok || column.MaxLength < 128 || collations[t.tenantColumn] != "utf8mb4_0900_bin" {
		return mappedWriteUnsupported("mapped_write_partition_unsupported")
	}
	// Every unique index must partition by the complete tenant ID. Check the
	// physical prefix length as it is absent from the public discovery model.
	var unsafe int
	err := t.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM information_schema.statistics
 WHERE table_schema=? AND table_name=? AND non_unique=0 AND seq_in_index=1
 AND (column_name IS NULL OR BINARY column_name<>BINARY ? OR sub_part IS NOT NULL)`, t.namespace, t.name, t.tenantColumn).Scan(&unsafe)
	if err != nil {
		return err
	}
	if unsafe != 0 {
		return mappedWriteUnsupported("mapped_write_partition_unsupported")
	}
	return nil
}

// Shared read-only accounts may have privileges on business tables only.
func hasMappedWriteControls(ctx context.Context, tables []*mappedTable) (bool, error) {
	if !mappedWriteScope(tables) {
		return false, nil
	}
	t := tables[0]
	if t.source.Driver == "sqlite" {
		return sqliteControlsPresent(ctx, t.db)
	}
	if t.source.Driver == "postgresql" {
		var exists bool
		err := t.db.QueryRowContext(ctx, "SELECT COALESCE(has_table_privilege(to_regclass('public.af_source_write_gates'),'SELECT'),false)").Scan(&exists)
		return exists, err
	}
	if t.tenantColumn == "" {
		return true, nil
	}
	var exists bool
	err := t.db.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM information_schema.tables
 WHERE table_schema=DATABASE() AND table_name='af_source_write_gates')`).Scan(&exists)
	return exists, err
}

type mappedIdentityReader interface {
	QueryRowContext(context.Context, string, ...any) *sql.Row
}

func mappedIdentitySecret(ctx context.Context, reader mappedIdentityReader, source c.DataSource, tenant string, lock bool) ([]byte, error) {
	query := "SELECT tenant_id,source_id,secret FROM af_source_write_identity WHERE id=1"
	var args []any
	if source.TenantIsolation == "column" {
		query = `SELECT o.tenant_id,o.source_id,o.secret FROM af_source_write_identity i
 JOIN af_source_write_shared_owners o ON o.tenant_id=? AND o.source_id=? WHERE i.id=1 AND i.tenant_id='' AND i.source_id=''`
		args = []any{tenant, source.ID}
	}
	if lock {
		query += " FOR SHARE"
	}
	var ownerTenant, ownerSource string
	var secret []byte
	if err := reader.QueryRowContext(ctx, sourceControlSQL(source.Driver, query), args...).Scan(&ownerTenant, &ownerSource, &secret); err != nil {
		return nil, err
	}
	if tenant != ownerTenant || source.ID != ownerSource || len(secret) != 32 {
		return nil, mappedWriteUnsupported("mapped_write_owner_mismatch")
	}
	return secret, nil
}
