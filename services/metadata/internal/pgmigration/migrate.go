package pgmigration

import (
	"context"
	"database/sql"

	"github.com/wuhy80/AgentForge-Ontology/libs/storage"
	"github.com/wuhy80/AgentForge-Ontology/libs/storage/postgresql"
	"github.com/wuhy80/AgentForge-Ontology/services/metadata"
	"github.com/wuhy80/AgentForge-Ontology/services/metadata/identity"
)

// Migrate prepares a fresh Metadata control database. It does not
// enable the MySQL-backed handlers or copy records from another database.
func Migrate(ctx context.Context, engine *storage.Engine) error {
	migrations := append(append([]storage.Migration{}, metadata.PostgreSQLMigrations...), identity.PostgreSQLMigrations...)
	return postgresql.MigrateWithSetup(ctx, engine, "metadata", migrations, func(tx *sql.Tx, applied map[string]bool) error {
		return identity.InitializePostgreSQL(ctx, tx, applied)
	})
}
