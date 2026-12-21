package postgresql

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"regexp"
	"time"

	"github.com/wuhy80/AgentForge-Ontology/libs/storage"
)

const migrationTableDDL = `CREATE TABLE IF NOT EXISTS public.af_storage_migrations (
 service VARCHAR(64) COLLATE "C" NOT NULL,
 migration_id VARCHAR(128) COLLATE "C" NOT NULL,
 checksum VARCHAR(64) COLLATE "C" NOT NULL,
 status VARCHAR(24) NOT NULL,
 error_text TEXT,
 started_at TIMESTAMPTZ NOT NULL DEFAULT CURRENT_TIMESTAMP,
 completed_at TIMESTAMPTZ,
 PRIMARY KEY (service, migration_id)
)`

// PostgreSQL scopes advisory locks to the database. Every service must take
// the same key before even the first CREATE TABLE IF NOT EXISTS.
const migrationLockKey int64 = 0x41465f4d494752 // AF_MIGR

var ddlStart = regexp.MustCompile(`(?i)^\s*(CREATE|ALTER|DROP|COMMENT|TRUNCATE)\b`)

// Migrate applies a batch of trusted PostgreSQL DDL and records its successes
// in the same transaction. Each statement must start with a DDL keyword.
func Migrate(ctx context.Context, engine *storage.Engine, service string, migrations []storage.Migration) error {
	return MigrateWithSetup(ctx, engine, service, migrations, nil)
}

// MigrateWithSetup runs trusted service initialization after the DDL, before
// committing the same transaction. Only newly applied IDs are true in applied.
// On replay setup can validate existing state without replacing it. The callback
// must not commit or roll back the transaction or perform external operations.
func MigrateWithSetup(ctx context.Context, engine *storage.Engine, service string, migrations []storage.Migration, setup func(*sql.Tx, map[string]bool) error) error {
	if engine == nil || engine.Capabilities().Driver != "postgresql" {
		return fmt.Errorf("%w: PostgreSQL migration requires a PostgreSQL engine", storage.ErrUnsupportedDriver)
	}
	if err := validateMigrationBatch(service, migrations); err != nil {
		return err
	}
	return engine.WithTx(ctx, func(tx *sql.Tx) error {
		if err := lockMigrations(ctx, tx); err != nil {
			return err
		}
		// Bound relation-lock waits too, even with a background context.
		if _, err := tx.ExecContext(ctx, "SET LOCAL lock_timeout = '5s'"); err != nil {
			return fmt.Errorf("set DDL lock timeout: %w", err)
		}
		if _, err := tx.ExecContext(ctx, migrationTableDDL); err != nil {
			return fmt.Errorf("create migration journal: %w", err)
		}
		applied := make(map[string]bool)
		for _, m := range migrations {
			if err := applyMigration(ctx, tx, service, m, applied); err != nil {
				return fmt.Errorf("migration %s/%s: %w", service, m.ID, err)
			}
		}
		if setup != nil {
			return setup(tx, applied)
		}
		return nil
	})
}

func validateMigrationBatch(service string, migrations []storage.Migration) error {
	if err := storage.ValidateMigrations(service, migrations); err != nil {
		return err
	}
	for _, m := range migrations {
		if !ddlStart.MatchString(m.SQL) {
			return fmt.Errorf("migration %s/%s must start with a DDL keyword", service, m.ID)
		}
	}
	return nil
}

func lockMigrations(ctx context.Context, tx *sql.Tx) error {
	wait, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	retry := time.NewTicker(25 * time.Millisecond)
	defer retry.Stop()
	for {
		var acquired bool
		if err := tx.QueryRowContext(wait, "SELECT pg_catalog.pg_try_advisory_xact_lock($1)", migrationLockKey).Scan(&acquired); err != nil {
			if ctx.Err() == nil && errors.Is(wait.Err(), context.DeadlineExceeded) {
				return storage.ErrMigrationBusy
			}
			return fmt.Errorf("acquire migration lock: %w", err)
		}
		if acquired {
			return nil
		}
		select {
		case <-wait.Done():
			if ctx.Err() != nil {
				return ctx.Err()
			}
			return storage.ErrMigrationBusy
		case <-retry.C:
		}
	}
}

func applyMigration(ctx context.Context, tx *sql.Tx, service string, m storage.Migration, applied map[string]bool) error {
	checksum := storage.MigrationChecksum(m)
	var recorded, status string
	err := tx.QueryRowContext(ctx, `SELECT checksum, status FROM public.af_storage_migrations
		WHERE service = $1 AND migration_id = $2`, service, m.ID).Scan(&recorded, &status)
	switch {
	case errors.Is(err, sql.ErrNoRows):
		// Only a missing entry permits executing the DDL.
	case err != nil:
		return fmt.Errorf("read migration journal: %w", err)
	case recorded != checksum:
		return storage.ErrMigrationChanged
	case status != "succeeded":
		return fmt.Errorf("%w: status %q", storage.ErrMigrationNeedsRepair, status)
	default:
		return nil
	}

	// pgx can use the simple protocol for argument-free Exec. Prepare makes
	// PostgreSQL reject multiple statements before executing any of them.
	stmt, err := tx.PrepareContext(ctx, m.SQL)
	if err != nil {
		return fmt.Errorf("prepare DDL: %w", err)
	}
	defer stmt.Close()
	if _, err := stmt.ExecContext(ctx); err != nil {
		return fmt.Errorf("execute DDL: %w", err)
	}
	result, err := tx.ExecContext(ctx, `INSERT INTO public.af_storage_migrations
		(service, migration_id, checksum, status, completed_at)
		VALUES ($1, $2, $3, 'succeeded', clock_timestamp())`, service, m.ID, checksum)
	if err != nil {
		return fmt.Errorf("record migration: %w", err)
	}
	if n, err := result.RowsAffected(); err != nil || n != 1 {
		return errors.New("could not confirm migration journal insert")
	}
	applied[m.ID] = true
	return nil
}
