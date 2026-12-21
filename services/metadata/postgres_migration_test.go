package metadata_test

import (
	"context"
	"errors"
	"os"
	"testing"
	"time"

	"github.com/wuhy80/AgentForge-Ontology/libs/storage"
	"github.com/wuhy80/AgentForge-Ontology/libs/storage/postgresql"
	"github.com/wuhy80/AgentForge-Ontology/services/metadata/identity"
	"github.com/wuhy80/AgentForge-Ontology/services/metadata/internal/pgmigration"
)

func testMigratedPostgres(t *testing.T) *storage.Engine {
	t.Helper()
	dsn := os.Getenv("METADATA_POSTGRES_TEST_DSN")
	if dsn == "" {
		t.Skip("set METADATA_POSTGRES_TEST_DSN to an isolated database")
	}
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	defer cancel()
	registry := storage.NewRegistry()
	if err := postgresql.Register(registry); err != nil {
		t.Fatal(err)
	}
	engine, err := registry.Open(ctx, storage.Config{Driver: "postgresql", DSN: dsn, MaxOpen: 4, MaxIdle: 2})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { engine.Close() })
	if err := pgmigration.Migrate(ctx, engine); err != nil {
		t.Fatal(err)
	}
	return engine
}

func TestPostgreSQLMetadataInitialization(t *testing.T) {
	engine := testMigratedPostgres(t)
	ctx := t.Context()
	var count int
	if err := engine.DB().QueryRowContext(ctx, "SELECT count(*) FROM af_storage_migrations WHERE service='metadata' AND status='succeeded'").Scan(&count); err != nil || count != 38 {
		t.Fatalf("unexpected migration count %d: %v", count, err)
	}
	// Compare row versions only. No secret is fetched into the test.
	version := func() string {
		var rev string
		if err := engine.DB().QueryRowContext(ctx, `SELECT k.xmin::text || '/' || g.xmin::text
    FROM af_identity_login_budget_key k, af_identity_oauth_registration_guard g
    WHERE k.id=1 AND g.id=1 AND octet_length(k.secret)=32`).Scan(&rev); err != nil {
			t.Fatal(err)
		}
		return rev
	}
	before := version()
	if err := pgmigration.Migrate(ctx, engine); err != nil {
		t.Fatal(err)
	}
	if version() != before {
		t.Fatal("replay replaced initialization rows")
	}
	for _, table := range []string{"af_identity_login_budget_key", "af_identity_oauth_registration_guard"} {
		t.Run(table, func(t *testing.T) {
			tx, err := engine.DB().BeginTx(ctx, nil)
			if err != nil {
				t.Fatal(err)
			}
			defer tx.Rollback()
			if _, err = tx.ExecContext(ctx, "DELETE FROM "+table+" WHERE id=1"); err != nil {
				t.Fatal(err)
			}
			if err = identity.InitializePostgreSQL(ctx, tx, nil); !errors.Is(err, storage.ErrMigrationNeedsRepair) {
				t.Fatal("missing seed silently repaired", err)
			}
		})
	}
	if version() != before {
		t.Fatal("rollback did not restore initialization rows")
	}
}
