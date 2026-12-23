package data

import (
	"database/sql"
	"errors"
	"os"
	"testing"

	"github.com/wuhy80/AgentForge-Ontology/libs/storage"
	"github.com/wuhy80/AgentForge-Ontology/libs/storage/postgresql"
)

func dataPostgresTestEngine(t *testing.T) *storage.Engine {
	t.Helper()
	dsn := os.Getenv("DATA_POSTGRES_MIGRATION_TEST_DSN")
	if dsn == "" {
		t.Skip("set DATA_POSTGRES_MIGRATION_TEST_DSN for an isolated explicitly migrated PostgreSQL database")
	}
	registry := storage.NewRegistry()
	if err := postgresql.RegisterDynamicSchema(registry); err != nil {
		t.Fatal(err)
	}
	e, err := registry.Open(t.Context(), storage.Config{Driver: "postgresql", DSN: dsn, MaxOpen: 3, MaxIdle: 1})
	if err != nil {
		t.Fatal("open isolated PostgreSQL Data database")
	}
	t.Cleanup(func() { e.Close() })
	return e
}

func TestDataPostgreSQLMigrationList(t *testing.T) {
	if err := storage.ValidateMigrations("data", PostgreSQLMigrations); err != nil {
		t.Fatal(err)
	}
}

func TestPostgreSQLDataJournal(t *testing.T) {
	e := dataPostgresTestEngine(t)
	ctx := t.Context()
	expected := make(map[string]string, len(PostgreSQLMigrations))
	for _, m := range PostgreSQLMigrations {
		expected[m.ID] = storage.MigrationChecksum(m)
	}
	rows, err := e.DB().QueryContext(ctx, "SELECT migration_id,checksum,status FROM af_storage_migrations WHERE service='data'")
	if err != nil {
		t.Fatal("read Data migration journal")
	}
	defer rows.Close()
	for rows.Next() {
		var id, checksum, status string
		if err = rows.Scan(&id, &checksum, &status); err != nil || status != "succeeded" || expected[id] != checksum || checksum == "" {
			t.Fatal("Data journal differs from registered migration batch")
		}
		delete(expected, id)
	}
	if rows.Err() != nil || len(expected) != 0 {
		t.Fatal("incomplete Data migration journal")
	}
}

type dataMigrationExec func(wantState, query string, args ...any)

func dataMigrationCases(t *testing.T) func(string, func(*testing.T, *sql.Tx, dataMigrationExec)) {
	t.Helper()
	engine := dataPostgresTestEngine(t)
	return func(name string, check func(*testing.T, *sql.Tx, dataMigrationExec)) {
		t.Run(name, func(t *testing.T) {
			ctx := t.Context()
			tx, err := engine.DB().BeginTx(ctx, nil)
			if err != nil {
				t.Fatalf("begin platform fixture: %T", err)
			}
			defer tx.Rollback()
			exec := func(wantState, query string, args ...any) {
				t.Helper()
				if wantState != "" {
					if _, err := tx.ExecContext(ctx, "SAVEPOINT rejected_write"); err != nil {
						t.Fatalf("savepoint: %T", err)
					}
				}
				result, err := tx.ExecContext(ctx, query, args...)
				if wantState == "" {
					if err != nil {
						t.Fatalf("platform fixture write: %T", err)
					}
					if n, err := result.RowsAffected(); err != nil || n != 1 {
						t.Fatal("expected exactly one affected row")
					}
					return
				}
				var state interface{ SQLState() string }
				if !errors.As(err, &state) || state.SQLState() != wantState {
					t.Fatalf("expected SQLSTATE %s, got error type %T", wantState, err)
				}
				if _, err := tx.ExecContext(ctx, "ROLLBACK TO SAVEPOINT rejected_write"); err != nil {
					t.Fatalf("restore savepoint: %T", err)
				}
				if _, err := tx.ExecContext(ctx, "RELEASE SAVEPOINT rejected_write"); err != nil {
					t.Fatalf("release savepoint: %T", err)
				}
			}
			check(t, tx, exec)
		})
	}

}
