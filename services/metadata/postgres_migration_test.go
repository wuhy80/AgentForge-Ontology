package metadata_test

import (
	"context"
	"errors"
	"os"
	"testing"
	"time"

	"github.com/wuhy80/AgentForge-Ontology/libs/storage"
	"github.com/wuhy80/AgentForge-Ontology/libs/storage/postgresql"
	"github.com/wuhy80/AgentForge-Ontology/services/metadata"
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
		t.Fatalf("register test adapter: %T", err)
	}
	engine, err := registry.Open(ctx, storage.Config{Driver: "postgresql", DSN: dsn, MaxOpen: 4, MaxIdle: 2})
	if err != nil {
		t.Fatalf("open test database: %T", err)
	}
	t.Cleanup(func() { engine.Close() })
	if err := pgmigration.Migrate(ctx, engine); err != nil {
		t.Fatalf("apply migrations: %T", err)
	}
	return engine
}

func TestPostgreSQLMetadataInitialization(t *testing.T) {
	engine := testMigratedPostgres(t)
	ctx := t.Context()
	var count int
	if err := engine.DB().QueryRowContext(ctx, "SELECT count(*) FROM af_storage_migrations WHERE service='metadata' AND status='succeeded'").Scan(&count); err != nil || count != 38 {
		t.Fatalf("unexpected migration count %d: %T", count, err)
	}
	// Compare row versions only. No secret is fetched into the test.
	version := func() string {
		var rev string
		if err := engine.DB().QueryRowContext(ctx, `SELECT k.xmin::text || '/' || g.xmin::text
    FROM af_identity_login_budget_key k, af_identity_oauth_registration_guard g
    WHERE k.id=1 AND g.id=1 AND octet_length(k.secret)=32`).Scan(&rev); err != nil {
			t.Fatalf("read seed row versions: %T", err)
		}
		return rev
	}
	before := version()
	checkReady := func() {
		t.Helper()
		if err := pgmigration.CheckReady(ctx, engine); err != nil {
			t.Fatalf("read-only migration check failed: %T", err)
		}
	}
	checkReady()
	if version() != before {
		t.Fatal("readiness check changed initialization rows")
	}

	// Simulate journal corruption only inside the checking transaction.
	// Other connections never see a missing migration or a damaged checksum.
	meta := metadata.PostgreSQLMigrations
	auth := identity.PostgreSQLMigrations
	for _, tc := range []struct {
		name, change, id string
		want             error
	}{
		{"missing metadata entry", `DELETE FROM public.af_storage_migrations
			WHERE service='metadata' AND migration_id=$1`, meta[0].ID, storage.ErrMigrationNeedsRepair},
		{"unrecognized identity entry", `UPDATE public.af_storage_migrations SET migration_id='identity_unknown'
			WHERE service='metadata' AND migration_id=$1`, auth[0].ID, storage.ErrMigrationNeedsRepair},
		{"metadata status", `UPDATE public.af_storage_migrations SET status='running'
			WHERE service='metadata' AND migration_id=$1`, meta[len(meta)-1].ID, storage.ErrMigrationNeedsRepair},
		{"identity checksum", `UPDATE public.af_storage_migrations SET checksum=repeat('x',64)
			WHERE service='metadata' AND migration_id=$1`, auth[len(auth)-1].ID, storage.ErrMigrationChanged},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			tx, err := engine.DB().BeginTx(ctx, nil)
			if err != nil {
				t.Fatalf("begin journal fixture: %T", err)
			}
			defer tx.Rollback()
			result, err := tx.ExecContext(ctx, tc.change, tc.id)
			if err != nil {
				t.Fatalf("prepare journal fixture: %T", err)
			}
			if n, err := result.RowsAffected(); err != nil || n != 1 {
				t.Fatal("journal fixture must affect exactly one entry")
			}
			if err := pgmigration.CheckReadyTx(ctx, tx); !errors.Is(err, tc.want) {
				t.Fatalf("unexpected readiness result for damaged journal: %T", err)
			}
		})
	}
	checkReady()
	if err := pgmigration.Migrate(ctx, engine); err != nil {
		t.Fatalf("replay migrations: %T", err)
	}
	if version() != before {
		t.Fatal("replay replaced initialization rows")
	}
	for _, table := range []string{"af_identity_login_budget_key", "af_identity_oauth_registration_guard"} {
		t.Run(table, func(t *testing.T) {
			tx, err := engine.DB().BeginTx(ctx, nil)
			if err != nil {
				t.Fatalf("begin seed fixture: %T", err)
			}
			defer tx.Rollback()
			if _, err = tx.ExecContext(ctx, "DELETE FROM "+table+" WHERE id=1"); err != nil {
				t.Fatalf("prepare seed fixture: %T", err)
			}
			if err := pgmigration.CheckReadyTx(ctx, tx); !errors.Is(err, storage.ErrMigrationNeedsRepair) {
				t.Fatalf("unexpected readiness result for missing seed: %T", err)
			}
			if err = identity.InitializePostgreSQL(ctx, tx, nil); !errors.Is(err, storage.ErrMigrationNeedsRepair) {
				t.Fatalf("missing seed silently repaired: %T", err)
			}
		})
	}
	checkReady()
	if version() != before {
		t.Fatal("rollback did not restore initialization rows")
	}
}
