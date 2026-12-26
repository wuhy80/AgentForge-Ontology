package data

import (
	"context"
	"database/sql"
	"errors"
	"time"

	"github.com/wuhy80/AgentForge-Ontology/libs/storage"
)

// CheckPostgreSQLReady checks the platform tables, search function and migration journal in one
// read-only snapshot. It does not inspect columns, indexes or business tables.
func CheckPostgreSQLReady(ctx context.Context, db *sql.DB) error {
	if db == nil || len(PostgreSQLMigrations) == 0 {
		return errors.New("PostgreSQL Data store or migration list unavailable")
	}
	ctx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	tx, err := db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true, Isolation: sql.LevelRepeatableRead})
	if err != nil {
		return err
	}
	defer tx.Rollback()

	// Check the journal itself before reading it. Relation names are unique
	// within public, so unrelated tables cannot replace a missing name.
	const dataTableCount = 34
	var found int
	err = tx.QueryRowContext(ctx, `SELECT count(*)
		FROM pg_catalog.pg_class c JOIN pg_catalog.pg_namespace n ON n.oid=c.relnamespace
		WHERE n.nspname='public' AND c.relkind='r' AND c.relpersistence='p' AND NOT c.relispartition
		AND c.relname IN (
			'af_storage_migrations',
			'af_data_gates', 'af_data_idempotency', 'af_data_outbox',
			'af_data_sources', 'af_data_source_guards', 'af_data_mapped_steps',
			'af_data_mapped_targets', 'af_data_write_receipts', 'af_data_transaction_receipts',
			'af_data_schema_migrations', 'af_data_property_files',
			'af_data_record_comments', 'af_data_comment_reply_reads', 'af_data_record_follows',
			'af_data_record_notices', 'af_data_record_approvals', 'af_data_record_lifecycles',
			'af_data_record_lifecycle_runs', 'af_data_lifecycle_computations',
			'af_data_approval_transfers', 'af_data_approval_reminders',
			'af_data_approval_delegations', 'af_data_approval_reminder_jobs',
			'af_data_saved_query_owners', 'af_data_saved_queries', 'af_data_csv_import_owners',
			'af_data_csv_imports', 'af_data_saved_query_snapshots', 'af_data_record_history',
			'af_data_schema_families', 'af_data_schema_family_members', 'af_data_semantic_vectors',
			'af_data_composition_locks', 'af_data_composition_owners'
		)`).Scan(&found)
	if err != nil {
		return err
	}
	if found != dataTableCount+1 {
		return errors.New("PostgreSQL Data platform tables or migration journal unavailable")
	}

	expected := make(map[string]string, len(PostgreSQLMigrations))
	for _, m := range PostgreSQLMigrations {
		expected[m.ID] = storage.MigrationChecksum(m)
	}
	if len(expected) != len(PostgreSQLMigrations) {
		return errors.New("duplicate PostgreSQL Data migration ID")
	}
	// One extra row detects an unexpected Data migration even when all
	// registered IDs match. Other services share the journal.
	rows, err := tx.QueryContext(ctx, `SELECT migration_id, checksum, status
		FROM ONLY public.af_storage_migrations WHERE service='data' LIMIT $1`, len(expected)+1)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var id, checksum, status string
		if err := rows.Scan(&id, &checksum, &status); err != nil {
			return err
		}
		want, ok := expected[id]
		if !ok {
			return errors.New("unexpected PostgreSQL Data migration ID")
		}
		if checksum != want {
			return storage.ErrMigrationChanged
		}
		if status != "succeeded" {
			return storage.ErrMigrationNeedsRepair
		}
		delete(expected, id)
	}
	if err := rows.Err(); err != nil {
		return err
	}
	if len(expected) != 0 {
		return errors.New("incomplete PostgreSQL Data migration journal")
	}
	return verifyPostgresBigramFunction(ctx, tx)
}
