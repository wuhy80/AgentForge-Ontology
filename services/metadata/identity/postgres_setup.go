package identity

import (
	"context"
	"crypto/rand"
	"database/sql"
	"fmt"

	"github.com/wuhy80/AgentForge-Ontology/libs/storage"
)

// InitializePostgreSQL runs inside the explicit Metadata migration. A missing
// seed on replay requires repair, never silent rotation of the budget key.
func InitializePostgreSQL(ctx context.Context, tx *sql.Tx, applied map[string]bool) error {
	if applied["identity_022_oauth_registration_guard"] {
		if _, err := tx.ExecContext(ctx, "INSERT INTO public.af_identity_oauth_registration_guard (id) VALUES (1)"); err != nil {
			return err
		}
	}
	if applied["identity_023_login_budget_key"] {
		var key [32]byte
		rand.Read(key[:])
		if _, err := tx.ExecContext(ctx, "INSERT INTO public.af_identity_login_budget_key (id,secret) VALUES (1,$1)", key[:]); err != nil {
			return err
		}
	}
	var valid bool
	if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM public.af_identity_oauth_registration_guard WHERE id=1)
 AND EXISTS(SELECT 1 FROM public.af_identity_login_budget_key WHERE id=1 AND octet_length(secret)=32)`).Scan(&valid); err != nil {
		return err
	}
	if !valid {
		return fmt.Errorf("%w: Metadata 身份初始化记录不完整", storage.ErrMigrationNeedsRepair)
	}
	return nil
}
