package postgresql

import (
	"context"
	"crypto/rand"
	"database/sql"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/wuhy80/AgentForge-Ontology/libs/storage"
)

func TestMigrationInputs(t *testing.T) {
	if !errors.Is(Migrate(t.Context(), nil, "svc", nil), storage.ErrUnsupportedDriver) {
		t.Fatal("missing engine accepted")
	}
	m := storage.Migration{ID: "step", SQL: "CREATE TABLE v(id int)"}
	if validateMigrationBatch("svc", []storage.Migration{m, m}) == nil || validateMigrationBatch("x y", []storage.Migration{m}) == nil {
		t.Fatal("invalid migration batch")
	}
	for _, q := range []string{"", "COMMIT", "END", "ABORT", "begin", "CREATEOTHER", "SELECT 1", "rollback"} {
		if validateMigrationBatch("svc", []storage.Migration{{ID: "x", SQL: q}}) == nil {
			t.Fatal("non-DDL passed validation")
		}
	}
}

func TestPostgreSQLMigrations(t *testing.T) {
	e := testEngine(t)
	second := testEngine(t)
	ctx, cancel := context.WithTimeout(t.Context(), 25*time.Second)
	defer cancel()
	service := "af_migrate_" + strings.ToLower(rand.Text())
	table := service + "_data"
	db := e.DB()
	t.Cleanup(func() {
		cleanup, stop := context.WithTimeout(context.Background(), 5*time.Second)
		defer stop()
		for _, q := range []string{"DROP TABLE IF EXISTS public." + table, "DROP TABLE IF EXISTS public." + table + "_batch"} {
			if _, err := db.ExecContext(cleanup, q); err != nil {
				t.Error("failed to clean migration table")
			}
		}
		if _, err := db.ExecContext(cleanup, "DELETE FROM public.af_storage_migrations WHERE service=$1", service); err != nil {
			t.Error("failed to clean migration journal")
		}
	})
	journal := func(t *testing.T, want int) {
		t.Helper()
		var count int
		if err := db.QueryRowContext(ctx, "SELECT count(*) FROM public.af_storage_migrations WHERE service=$1", service).Scan(&count); err != nil || count != want {
			t.Fatalf("migration journal count %d, want %d", count, want)
		}
	}
	initial := storage.Migration{ID: "initial", SQL: "CREATE TABLE public." + table + " (id BIGINT PRIMARY KEY)"}
	migrate := func(steps ...storage.Migration) error { return Migrate(ctx, e, service, steps) }
	t.Run("concurrent_setup", func(t *testing.T) {
		start := make(chan struct{})
		results := make(chan error, 2)
		for _, target := range []*storage.Engine{e, second} {
			go func() { <-start; results <- Migrate(ctx, target, service, []storage.Migration{initial}) }()
		}
		close(start)
		for range 2 {
			if err := <-results; err != nil {
				t.Error(err)
			}
		}
		journal(t, 1)
		if err := migrate(initial); err != nil {
			t.Fatal(err)
		}
	})
	t.Run("changed_and_unconfirmed", func(t *testing.T) {
		changed := initial
		changed.SQL += " "
		if !errors.Is(migrate(changed), storage.ErrMigrationChanged) {
			t.Fatal("checksum mismatch ignored")
		}
		set := func(status string) {
			if _, err := db.ExecContext(ctx, "UPDATE public.af_storage_migrations SET status=$1 WHERE service=$2", status, service); err != nil {
				t.Fatal(err)
			}
		}
		defer set("succeeded")
		set("running")
		if !errors.Is(migrate(initial), storage.ErrMigrationNeedsRepair) {
			t.Fatal("unconfirmed entry replayed")
		}
	})
	t.Run("rollback_and_retry", func(t *testing.T) {
		batch := table + "_batch"
		a := storage.Migration{ID: "create", SQL: "CREATE TABLE public." + batch + " (id INT UNIQUE)"}
		b := storage.Migration{ID: "alter", SQL: "ALTER TABLE public." + batch + " ADD COLUMN id INT"}
		absent := func() {
			var missing bool
			if err := db.QueryRowContext(ctx, "SELECT to_regclass($1) IS NULL", "public."+batch).Scan(&missing); err != nil || !missing {
				t.Fatal("DDL survived rollback")
			}
			journal(t, 1)
		}
		if migrate(a, b) == nil {
			t.Fatal("invalid ALTER succeeded")
		}
		absent()
		multi := a
		multi.SQL += "; COMMIT"
		if migrate(multi) == nil {
			t.Fatal("multi-statement migration accepted")
		}
		absent()
		b.SQL = "ALTER TABLE public." + batch + " ADD COLUMN label TEXT"
		if err := migrate(a, b); err != nil {
			t.Fatal(err)
		}
		if _, err := db.ExecContext(ctx, "INSERT INTO public."+batch+" (id,label) VALUES (1,'ok')"); err != nil {
			t.Fatal(err)
		}
		journal(t, 3)
	})
	t.Run("cancel_blocked_ddl_and_resume", func(t *testing.T) {
		// The first ALTER and its journal insert have executed by the time
		// the second ALTER requests an exclusive lock on the other table.
		batch := table + "_batch"
		steps := []storage.Migration{
			{ID: "first_column", SQL: "ALTER TABLE public." + table + " ADD COLUMN first_value INT"},
			{ID: "second_column", SQL: "ALTER TABLE public." + batch + " ADD COLUMN second_value INT"},
		}
		block, err := second.DB().BeginTx(ctx, nil)
		if err != nil {
			t.Fatal(err)
		}
		defer block.Rollback()
		if _, err := block.ExecContext(ctx, "LOCK TABLE public."+batch+" IN ACCESS SHARE MODE"); err != nil {
			t.Fatal(err)
		}
		work, stop := context.WithTimeout(ctx, 5*time.Second)
		defer stop()
		done := make(chan error, 1)
		go func() { done <- Migrate(work, e, service, steps) }()
		for {
			var waiting bool
			err := db.QueryRowContext(work, "SELECT EXISTS(SELECT 1 FROM pg_catalog.pg_locks WHERE relation=to_regclass($1) AND mode='AccessExclusiveLock' AND NOT granted)", "public."+batch).Scan(&waiting)
			if err != nil {
				stop()
				<-done
				t.Fatal("second ALTER did not reach its lock")
			}
			if waiting {
				break
			}
			select {
			case err := <-done:
				t.Fatal("migration finished before cancellation", err)
			case <-time.After(10 * time.Millisecond):
			}
		}
		stop()
		if err := <-done; err == nil {
			t.Fatal("interrupted migration reported success")
		}
		if err := block.Rollback(); err != nil {
			t.Fatal(err)
		}
		journal(t, 3)
		// Reapplying both ADD COLUMN statements without IF NOT EXISTS also
		// proves that the first statement did not survive cancellation.
		if err := migrate(steps...); err != nil {
			t.Fatal(err)
		}
		if err := migrate(steps...); err != nil {
			t.Fatal(err)
		}
		journal(t, 5)
	})
	t.Run("setup_rollback_and_replay", func(t *testing.T) {
		step := storage.Migration{ID: "seed", SQL: "ALTER TABLE public." + table + " ADD COLUMN label TEXT"}
		failed := errors.New("setup aborted")
		setup := func(wantNew bool, result error) error {
			return MigrateWithSetup(ctx, e, service, []storage.Migration{initial, step}, func(tx *sql.Tx, applied map[string]bool) error {
				if applied[initial.ID] || applied[step.ID] != wantNew {
					t.Fatal("setup received incorrect migration IDs")
				}
				if wantNew {
					if _, err := tx.ExecContext(ctx, "INSERT INTO public."+table+" (id,label) VALUES (99,'ready')"); err != nil {
						return err
					}
				}
				var label string
				if err := tx.QueryRowContext(ctx, "SELECT label FROM public."+table+" WHERE id=99").Scan(&label); err != nil {
					return err
				}
				if label != "ready" {
					t.Fatal("setup record changed")
				}
				return result
			})
		}
		if err := setup(true, failed); !errors.Is(err, failed) {
			t.Fatal("setup error not propagated", err)
		}
		journal(t, 5)
		if err := setup(true, nil); err != nil {
			t.Fatal(err)
		}
		if err := setup(false, nil); err != nil {
			t.Fatal(err)
		}
		journal(t, 6)
	})
	t.Run("lock_timeout_and_release", func(t *testing.T) {
		err := second.WithTx(ctx, func(tx *sql.Tx) error {
			if err := lockMigrations(ctx, tx); err != nil {
				return err
			}
			if err := migrate(initial); !errors.Is(err, storage.ErrMigrationBusy) {
				t.Fatal("missing busy response while lock held", err)
			}
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}
		if err := migrate(initial); err != nil {
			t.Fatal("migration lock was not released", err)
		}
	})
}
