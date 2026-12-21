package pgmigration

import (
	"context"
	"database/sql"

	"github.com/wuhy80/AgentForge-Ontology/libs/storage"
	"github.com/wuhy80/AgentForge-Ontology/libs/storage/postgresql"
	"github.com/wuhy80/AgentForge-Ontology/services/metadata"
	"github.com/wuhy80/AgentForge-Ontology/services/metadata/identity"
)

const service = "metadata"

func migrations() []storage.Migration {
	return append(append([]storage.Migration{}, metadata.PostgreSQLMigrations...), identity.PostgreSQLMigrations...)
}

// Migrate is only for explicit schema initialization and upgrades.
func Migrate(ctx context.Context, engine *storage.Engine) error {
	return postgresql.MigrateWithSetup(ctx, engine, service, migrations(), func(tx *sql.Tx, applied map[string]bool) error {
		return identity.InitializePostgreSQL(ctx, tx, applied)
	})
}

// CheckReady verifies the migration journal and both identity seeds in a
// single read-only snapshot before serving requests or bootstrapping an admin.
func CheckReady(ctx context.Context, engine *storage.Engine) error {
	if engine == nil || engine.Capabilities().Driver != "postgresql" {
		return storage.ErrUnsupportedDriver
	}
	tx, err := engine.DB().BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelRepeatableRead, ReadOnly: true})
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err := CheckReadyTx(ctx, tx); err != nil {
		return err
	}
	return tx.Commit()
}

// CheckReadyTx only reads the caller's snapshot. It neither repairs the
// journal nor initializes missing seeds.
func CheckReadyTx(ctx context.Context, tx *sql.Tx) error {
	expected := migrations()
	if err := storage.ValidateMigrations(service, expected); err != nil {
		return err
	}
	pending := make(map[string]string, len(expected))
	for _, migration := range expected {
		pending[migration.ID] = storage.MigrationChecksum(migration)
	}
	rows, err := tx.QueryContext(ctx, `SELECT migration_id, checksum, status
		FROM public.af_storage_migrations WHERE service = $1`, service)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var id, checksum, status string
		if err := rows.Scan(&id, &checksum, &status); err != nil {
			return err
		}
		want, ok := pending[id]
		if !ok || status != "succeeded" {
			return storage.ErrMigrationNeedsRepair
		}
		if checksum != want {
			return storage.ErrMigrationChanged
		}
		delete(pending, id)
	}
	if err := rows.Err(); err != nil {
		return err
	}
	if len(pending) != 0 {
		return storage.ErrMigrationNeedsRepair
	}
	return identity.InitializePostgreSQL(ctx, tx, nil)
}
