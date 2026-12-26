package data

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/stdlib"
	"github.com/wuhy80/AgentForge-Ontology/libs/storage"
	"github.com/wuhy80/AgentForge-Ontology/libs/storage/postgresql"
	"gorm.io/driver/postgres"
	"gorm.io/gorm"
)

func TestPostgreSQLDataReadiness(t *testing.T) {
	dsn := strings.TrimSpace(os.Getenv("DATA_POSTGRES_READY_TEST_DSN"))
	if dsn == "" {
		t.Skip("set DATA_POSTGRES_READY_TEST_DSN for a dedicated, explicitly migrated Data database")
	}
	registry := storage.NewRegistry()
	if err := postgresql.RegisterDynamicSchema(registry); err != nil {
		t.Fatal("register PostgreSQL Data adapter")
	}
	engine, err := registry.Open(t.Context(), storage.Config{Driver: "postgresql", DSN: dsn, MaxOpen: 1, MaxIdle: 1})
	if err != nil {
		t.Fatal("open dedicated PostgreSQL Data readiness database")
	}
	defer engine.Close()

	tables := dataReadyBaseline(t, engine.DB())
	checkDataReady(t, engine, true)
	withDataReadySession(t, engine, tables)
	dataReadyBaseline(t, engine.DB())
	checkDataReady(t, engine, true)
}

func withDataReadySession(t *testing.T, engine *storage.Engine, tables []string) {
	t.Helper()
	conn, err := engine.DB().Conn(t.Context())
	if err != nil {
		t.Fatal("reserve readiness session")
	}
	defer conn.Close()
	err = conn.Raw(func(raw any) error {
		pg, ok := raw.(*stdlib.Conn)
		if !ok {
			return errors.New("expected pgx session")
		}
		runDataReadyCases(t, pg, engine.Capabilities(), tables)
		return nil
	})
	if err != nil {
		t.Fatal("borrow readiness session")
	}
}

// Derive the fixtures independently of the readiness implementation. Index
// migrations need a successful journal entry too, but are not control tables.
func dataReadyBaseline(t *testing.T, db *sql.DB) []string {
	t.Helper()
	ctx := t.Context()
	var count int
	if err := db.QueryRowContext(ctx, "SELECT count(*) FROM ONLY public.af_storage_migrations WHERE service='data'").Scan(&count); err != nil || count != len(PostgreSQLMigrations) {
		t.Fatal("expected exactly the registered Data migrations")
	}
	tables := []string{"af_storage_migrations"}
	for _, m := range PostgreSQLMigrations {
		var ok bool
		err := db.QueryRowContext(ctx, `SELECT status='succeeded' AND checksum=$2
			FROM ONLY public.af_storage_migrations WHERE service='data' AND migration_id=$1`,
			m.ID, storage.MigrationChecksum(m)).Scan(&ok)
		if err != nil || !ok {
			t.Fatalf("invalid pre-migrated Data journal at %s", m.ID)
		}
		if ddl, found := strings.CutPrefix(m.SQL, "CREATE TABLE "); found {
			qualified, _, _ := strings.Cut(ddl, " ")
			name, public := strings.CutPrefix(qualified, "public.")
			if !public || !strings.HasPrefix(name, "af_data_") {
				t.Fatalf("unexpected Data platform table DDL at %s", m.ID)
			}
			tables = append(tables, name)
		}
	}
	if len(tables) == 1 {
		t.Fatal("no Data control table migrations")
	}
	for _, name := range tables {
		var ok bool
		err := db.QueryRowContext(ctx, `SELECT c.relkind='r' AND c.relpersistence='p' AND NOT c.relispartition
			FROM pg_catalog.pg_class c JOIN pg_catalog.pg_namespace n ON n.oid=c.relnamespace
			WHERE n.nspname='public' AND c.relname=$1`, name).Scan(&ok)
		if err != nil || !ok {
			t.Fatalf("missing ordinary public table %s", name)
		}
	}
	return tables
}

func checkDataReady(t *testing.T, engine *storage.Engine, ready bool) {
	t.Helper()
	err := CheckPostgreSQLReady(t.Context(), engine.DB())
	if (err == nil) != ready {
		t.Errorf("CheckPostgreSQLReady returned error type %T, want ready=%t", err, ready)
	}
	w := httptest.NewRecorder()
	NewHandler(Config{Engine: engine}).ServeHTTP(w, httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/readyz", nil))
	status, body := http.StatusOK, `{"status":"ready"}`
	if !ready {
		status, body = http.StatusServiceUnavailable, `{"code":"not_ready","message":"数据存储未就绪"}`
	}
	// Reject extra fields and diagnostic text without logging the response.
	if w.Code != status || strings.TrimSpace(w.Body.String()) != body {
		t.Errorf("unexpected /readyz response (HTTP %d, want %d with public body only)", w.Code, status)
	}
}

// Both probes take *sql.DB. A pooled pgx session would discard an open
// transaction on checkout. Lend the reserved connection only inside Conn.Raw
// and map probe transactions to savepoints so even Commit cannot persist DDL.
type dataReadySession struct {
	*stdlib.Conn
	fixture         pgx.Tx
	unexpectedWrite bool
}

func (s *dataReadySession) Driver() driver.Driver                        { return stdlib.GetDefaultDriver() }
func (s *dataReadySession) Connect(context.Context) (driver.Conn, error) { return s, nil }
func (s *dataReadySession) ResetSession(context.Context) error           { return nil }
func (s *dataReadySession) Close() error                                 { return nil }

// Fixture DDL/DML goes directly through pgx.Tx. A rejected migration attempt
// must fail the test even if the probe also reports the expected 503.
func (s *dataReadySession) ExecContext(context.Context, string, []driver.NamedValue) (driver.Result, error) {
	s.unexpectedWrite = true
	return nil, errors.New("unexpected readiness Exec")
}

func (s *dataReadySession) Begin() (driver.Tx, error) {
	s.unexpectedWrite = true
	return nil, errors.New("readiness requires a read-only transaction")
}

func (s *dataReadySession) BeginTx(ctx context.Context, opts driver.TxOptions) (driver.Tx, error) {
	if !opts.ReadOnly || s.fixture == nil {
		return s.Begin()
	}
	sp, err := s.fixture.Begin(ctx)
	if err != nil {
		return nil, err
	}
	return dataReadySavepoint{sp}, nil
}

type dataReadySavepoint struct{ pgx.Tx }

func (sp dataReadySavepoint) Commit() error   { return sp.Tx.Commit(context.Background()) }
func (sp dataReadySavepoint) Rollback() error { return sp.Tx.Rollback(context.Background()) }

func runDataReadyCases(t *testing.T, pg *stdlib.Conn, caps storage.Capabilities, tables []string) {
	t.Helper()
	session := &dataReadySession{Conn: pg}
	registry := storage.NewRegistry()
	err := registry.Register("postgresql", func(context.Context, storage.Config) (*sql.DB, gorm.Dialector, storage.Capabilities, error) {
		db := sql.OpenDB(session)
		return db, postgres.New(postgres.Config{Conn: db}), caps, nil
	})
	if err != nil {
		t.Fatal("register reserved readiness session")
	}
	engine, err := registry.Open(t.Context(), storage.Config{Driver: "postgresql", MaxOpen: 1, MaxIdle: 1})
	if err != nil {
		t.Fatal("open reserved readiness session")
	}
	defer engine.Close()

	run := func(name string, check func(*testing.T, pgx.Tx)) {
		t.Run(name, func(t *testing.T) {
			tx, err := pg.Conn().BeginTx(t.Context(), pgx.TxOptions{IsoLevel: pgx.RepeatableRead})
			if err != nil {
				t.Fatal("begin readiness fixture")
			}
			session.fixture = tx
			session.unexpectedWrite = false
			defer func() {
				session.fixture = nil
				if err := tx.Rollback(context.Background()); err != nil {
					t.Error("rollback readiness fixture")
				}
				if session.unexpectedWrite {
					t.Error("readiness attempted Exec or a writable transaction")
				}
			}()
			check(t, tx)
		})
	}

	run("changed bigram function", func(t *testing.T, tx pgx.Tx) {
		if _, err := tx.Exec(t.Context(), "ALTER FUNCTION public.af_data_bigrams(text) VOLATILE"); err != nil {
			t.Fatal(err)
		}
		checkDataReady(t, engine, false)
	})
	run("missing bigram function", func(t *testing.T, tx pgx.Tx) {
		if _, err := tx.Exec(t.Context(), "ALTER FUNCTION public.af_data_bigrams(text) RENAME TO af_data_bigrams_changed"); err != nil {
			t.Fatal(err)
		}
		checkDataReady(t, engine, false)
	})
	run("public journal despite temporary namesake", func(t *testing.T, tx pgx.Tx) {
		if _, err := tx.Exec(t.Context(), "CREATE TEMP TABLE af_storage_migrations (LIKE public.af_storage_migrations)"); err != nil {
			t.Fatal("create empty temporary journal")
		}
		checkDataReady(t, engine, true)
	})
	run("journal read error", func(t *testing.T, tx pgx.Tx) {
		if _, err := tx.Exec(t.Context(), "ALTER TABLE public.af_storage_migrations RENAME COLUMN checksum TO ready_fixture_checksum"); err != nil {
			t.Fatal("hide journal checksum column")
		}
		checkDataReady(t, engine, false)
		var unchanged bool
		err := tx.QueryRow(t.Context(), `SELECT NOT EXISTS (SELECT FROM pg_catalog.pg_attribute
			WHERE attrelid='public.af_storage_migrations'::regclass AND attname='checksum' AND NOT attisdropped)`).Scan(&unchanged)
		if err != nil || !unchanged {
			t.Fatal("readiness restored the checksum column or left a failed transaction")
		}
	})

	const otherService = "ready_fixture_other"
	for _, tc := range []struct {
		name, service string
		ready         bool
	}{
		{"unrelated service", otherService, true},
		{"unknown Data migration", "data", false},
	} {
		run(tc.name, func(t *testing.T, tx pgx.Tx) {
			_, err := tx.Exec(t.Context(), `INSERT INTO public.af_storage_migrations
				(service,migration_id,checksum,status) VALUES ($1,'ready_fixture_extra',repeat('a',64),'succeeded')`, tc.service)
			if err != nil {
				t.Fatal("add isolated journal fixture")
			}
			checkDataReady(t, engine, tc.ready)
			var unchanged bool
			err = tx.QueryRow(t.Context(), `SELECT status='succeeded' AND checksum=repeat('a',64)
				FROM ONLY public.af_storage_migrations WHERE service=$1 AND migration_id='ready_fixture_extra'`,
				tc.service).Scan(&unchanged)
			if err != nil || !unchanged {
				t.Fatal("readiness changed the extra journal entry")
			}
		})
	}
	for _, m := range PostgreSQLMigrations {
		for _, tc := range []struct {
			name, service, status, checksum string
		}{
			{"missing", otherService, "succeeded", storage.MigrationChecksum(m)},
			{"failed", "data", "failed", storage.MigrationChecksum(m)},
			{"checksum", "data", "succeeded", strings.Repeat("0", 64)},
		} {
			run("journal/"+m.ID+"/"+tc.name, func(t *testing.T, tx pgx.Tx) {
				tag, err := tx.Exec(t.Context(), `UPDATE public.af_storage_migrations
					SET service=$2,status=$3,checksum=$4 WHERE service='data' AND migration_id=$1`,
					m.ID, tc.service, tc.status, tc.checksum)
				if err != nil || tag.RowsAffected() != 1 {
					t.Fatal("change one isolated journal entry")
				}
				checkDataReady(t, engine, false)
				var unchanged bool
				err = tx.QueryRow(t.Context(), `SELECT count(*)=1 AND bool_and(service=$2 AND status=$3 AND checksum=$4)
					FROM ONLY public.af_storage_migrations WHERE migration_id=$1 AND service IN ('data',$2)`,
					m.ID, tc.service, tc.status, tc.checksum).Scan(&unchanged)
				if err != nil || !unchanged {
					t.Fatal("readiness repaired or replaced a journal entry")
				}
			})
		}
	}
	type replacement struct{ name, ddl, kind string }
	for _, name := range tables {
		ident := pgManagedIdent(name)
		cases := []replacement{
			{"missing", "", ""},
			{"temporary", "CREATE TEMP TABLE " + ident + " (LIKE public.ready_fixture_original)", ""},
			{"view", "CREATE VIEW public." + ident + " AS SELECT * FROM public.ready_fixture_original", "v"},
		}
		// Both of these also have relkind='r'.
		if name == "af_data_gates" {
			cases = append(cases,
				replacement{"unlogged", "CREATE UNLOGGED TABLE public." + ident + " (placeholder integer)", "r"},
				replacement{"partition", "CREATE TABLE public." + ident + " PARTITION OF public.ready_fixture_parent DEFAULT", "r"})
		}
		for _, tc := range cases {
			run("table/"+name+"/"+tc.name, func(t *testing.T, tx pgx.Tx) {
				if _, err := tx.Exec(t.Context(), "ALTER TABLE public."+ident+" RENAME TO ready_fixture_original"); err != nil {
					t.Fatal("hide public control table")
				}
				if tc.name == "partition" {
					if _, err := tx.Exec(t.Context(), "CREATE TABLE public.ready_fixture_parent (id integer) PARTITION BY LIST (id)"); err != nil {
						t.Fatal("create partition parent in fixture transaction")
					}
				}
				if tc.ddl != "" {
					if _, err := tx.Exec(t.Context(), tc.ddl); err != nil {
						t.Fatal("install control table replacement")
					}
				}
				checkDataReady(t, engine, false)
				var kind string
				err := tx.QueryRow(t.Context(), `SELECT COALESCE((SELECT c.relkind::text
					FROM pg_catalog.pg_class c JOIN pg_catalog.pg_namespace n ON n.oid=c.relnamespace
					WHERE n.nspname='public' AND c.relname=$1),'')`, name).Scan(&kind)
				if err != nil || kind != tc.kind {
					t.Fatal("readiness recreated or replaced a public table")
				}
			})
		}
	}
}
