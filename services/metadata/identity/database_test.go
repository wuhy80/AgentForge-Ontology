package identity_test

import (
	"database/sql"
	"os"
	"strconv"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5/stdlib"
	"github.com/wuhy80/AgentForge-Ontology/libs/storage"
	"github.com/wuhy80/AgentForge-Ontology/libs/storage/postgresql"
	"github.com/wuhy80/AgentForge-Ontology/services/metadata"
	"github.com/wuhy80/AgentForge-Ontology/services/metadata/identity"
)

// The Docker suite explicitly migrates PostgreSQL before running the package.
// Keep the opt-in MySQL fixtures usable from the standard integration command.
func identityTestEngine(t *testing.T, driver string) *storage.Engine {
	t.Helper()
	key := "IDENTITY_TEST_DSN"
	registry := storage.NewRegistry()
	if driver == "postgresql" {
		key = "IDENTITY_POSTGRES_TEST_DSN"
		if err := postgresql.Register(registry); err != nil {
			t.Fatal(err)
		}
	}
	dsn := os.Getenv(key)
	if dsn == "" {
		t.Skip("set " + key + " for the isolated identity tests")
	}
	engine, err := registry.Open(t.Context(), storage.Config{Driver: driver, DSN: dsn, MaxOpen: 8, MaxIdle: 2})
	if err != nil {
		t.Fatal("open identity test database")
	}
	t.Cleanup(func() { engine.Close() })
	if driver == "mysql" {
		migrations := append(append([]storage.Migration{}, metadata.Migrations...), identity.Migrations...)
		if err := storage.Migrate(t.Context(), engine.DB(), "metadata", migrations); err != nil {
			t.Fatal(err)
		}
	}
	return engine
}

// Only for fixed, test-owned fixture statements. Service SQL uses its
// own dialect, and all fixture data remains in query arguments.
func fixtureSQL(db *sql.DB, q string) string {
	if _, ok := db.Driver().(*stdlib.Driver); !ok {
		return q
	}
	q = strings.ReplaceAll(q, "ON DUPLICATE KEY UPDATE publication_id=VALUES(publication_id)", "ON CONFLICT (tenant_id) DO UPDATE SET publication_id=EXCLUDED.publication_id")
	var out strings.Builder
	for i := 1; ; i++ {
		before, after, more := strings.Cut(q, "?")
		out.WriteString(before)
		if !more {
			return out.String()
		}
		out.WriteByte('$')
		out.WriteString(strconv.Itoa(i))
		q = after
	}
}
