package data

import "github.com/wuhy80/AgentForge-Ontology/libs/storage"

// PostgreSQLMigrations creates platform control tables and search support. External
// source writes and business Schema tables are managed separately.
var PostgreSQLMigrations = func() []storage.Migration {
	var migrations []storage.Migration
	for _, group := range [][]storage.Migration{postgresCoreMigrations, postgresWorkflowMigrations, postgresRecordMigrations} {
		migrations = append(migrations, group...)
	}
	return append(migrations, storage.Migration{ID: "data_048_managed_bigrams", SQL: postgresBigramDDL})
}()
