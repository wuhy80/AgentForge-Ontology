// Package tenantguard coordinates definition and permission policy writes.
package tenantguard

import (
	"context"
	"database/sql"
)

// Lock obtains the tenant's definition write lock until the transaction ends.
// INSERT IGNORE could take a shared duplicate-key lock before an upgrade.
func Lock(ctx context.Context, tx *sql.Tx, tenant string) error {
	_, err := tx.ExecContext(ctx, "INSERT INTO af_meta_tenant_guards (tenant_id) VALUES (?) ON DUPLICATE KEY UPDATE tenant_id=tenant_id", tenant)
	return err
}
