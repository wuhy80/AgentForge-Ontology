package data

import "github.com/wuhy80/AgentForge-Ontology/libs/storage"

// PostgreSQLMigrations creates platform control tables only. External
// source writes and business Schema tables are managed separately.
var PostgreSQLMigrations = func() []storage.Migration {
	var migrations []storage.Migration
	for _, group := range [][]storage.Migration{postgresCoreMigrations, postgresWorkflowMigrations, postgresRecordMigrations} {
		migrations = append(migrations, group...)
	}
	return migrations
}()
