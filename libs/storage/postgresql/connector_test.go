package postgresql

import (
	"context"
	"crypto/rand"
	"database/sql"
	"errors"
	"os"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/wuhy80/AgentForge-Ontology/libs/storage"
)

func testEngine(t *testing.T) *storage.Engine {
	t.Helper()
	return testRegisteredEngine(t, Register)
}

func testRegisteredEngine(t *testing.T, register func(*storage.Registry) error) *storage.Engine {
	t.Helper()
	dsn := os.Getenv("POSTGRES_STORAGE_TEST_DSN")
	if dsn == "" {
		t.Skip("requires a disposable POSTGRES_STORAGE_TEST_DSN")
	}
	reg := storage.NewRegistry()
	if err := register(reg); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	e, err := reg.Open(ctx, storage.Config{Driver: "postgresql", DSN: dsn, MaxOpen: 5})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = e.Close() })
	return e
}

func TestExplicitRegistration(t *testing.T) {
	if _, err := storage.Open(t.Context(), storage.Config{Driver: "postgresql"}); !errors.Is(err, storage.ErrUnsupportedDriver) {
		t.Fatal("default registry enabled PostgreSQL")
	}
	r := storage.NewRegistry()
	if Register(nil) == nil || Register(r) != nil || !errors.Is(Register(r), storage.ErrDuplicateDriver) {
		t.Fatal("unexpected registry behavior")
	}
	for _, dsn := range []string{"", "postgres://user:secret@localhost/", "postgres://localhost/db", "postgres://user@localhost/db?search_path=x", "postgres://user@localhost/db?default_query_exec_mode=simple_protocol", "postgres://user:secret@localhost/db?sslmode=invalid", "postgres://user@localhost/db?sslmode=require&sslmode=disable"} {
		if _, err := r.Open(t.Context(), storage.Config{Driver: "postgresql", DSN: dsn}); !errors.Is(err, errDSN) {
			t.Fatal("unexpected DSN validation")
		}
	}
	if Register(r) == nil {
		t.Fatal("registry not frozen")
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if !errors.Is(connectionError(ctx, errors.New("secret")), context.Canceled) || strings.Contains(connectionError(t.Context(), errors.New("secret")).Error(), "secret") {
		t.Fatal("unsafe dial failure")
	}
}

func TestIndependentVersionRange(t *testing.T) {
	c := new(connector)
	version := storage.DatabaseVersion{Product: "postgresql", VersionLine: "17", ServerVersion: "17.11", CapabilityProfile: "postgresql-17-v1", Signature: "first"}
	for _, s := range []string{"16.11", "17.10", "17.12", "17.110", "17.11beta1"} {
		v := version
		v.ServerVersion = s
		if c.admit(v) == nil {
			t.Fatal("unverified release admitted")
		}
	}
	if c.admit(version) != nil || c.admit(version) != nil {
		t.Fatal("certified session rejected")
	}
	version.Signature = "different"
	var problem *storage.VersionError
	if !errors.As(c.admit(version), &problem) || problem.Code != "platform_database_version_changed" {
		t.Fatal("changed signature was admitted")
	}
}

func TestPostgreSQLDynamicResultTypes(t *testing.T) {
	db := testRegisteredEngine(t, RegisterDynamicSchema).DB()
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	defer cancel()
	table := "public.af_pg_dynamic_" + strings.ToLower(rand.Text())
	exec := func(statement string) {
		t.Helper()
		if _, err := db.ExecContext(ctx, statement); err != nil {
			t.Fatal(err)
		}
	}
	exec("CREATE TABLE " + table + " (id int PRIMARY KEY, label varchar(255), amount numeric(20,3))")
	t.Cleanup(func() {
		cleanup, stop := context.WithTimeout(context.Background(), 5*time.Second)
		defer stop()
		if _, err := db.ExecContext(cleanup, "DROP TABLE "+table); err != nil {
			t.Error(err)
		}
	})
	exec("INSERT INTO " + table + " VALUES (1, '保留原值', 9007199254740993.001)")
	// Warm both readers before a separate connection commits each DDL.
	// Their first query afterwards must succeed on the very same connection.
	var readers [2]*sql.Conn
	for i := range readers {
		conn, err := db.Conn(ctx)
		if err != nil {
			t.Fatal(err)
		}
		defer conn.Close()
		readers[i] = conn
	}
	check := func() {
		t.Helper()
		for _, conn := range readers {
			var label, amount string
			if err := conn.QueryRowContext(ctx, "SELECT label,amount FROM "+table+" WHERE id=$1", 1).Scan(&label, &amount); err != nil {
				t.Fatal(err)
			}
			if label != "保留原值" || amount != "9007199254740993.001" {
				t.Fatal("unexpected values after type change")
			}
		}
	}
	check()
	exec("ALTER TABLE " + table + " ALTER COLUMN label TYPE text")
	check()
	exec("ALTER TABLE " + table + " ALTER COLUMN amount TYPE numeric(38,3)")
	check()
}

func TestPostgreSQLPool(t *testing.T) {
	e := testEngine(t)
	db := e.DB()
	db.SetMaxOpenConns(1)
	caps := e.Capabilities()
	if caps.Driver != "postgresql" || !caps.LocalTransactions || !caps.ParameterizedSQL || !caps.TransactionalDDL || db.Stats().OpenConnections != 1 {
		t.Fatal("unexpected capabilities or connection count")
	}
	ctx := t.Context()
	pid := func() int {
		var n int
		var zone, path string
		if err := db.QueryRowContext(ctx, "SELECT pg_backend_pid(),current_setting('TimeZone'),current_setting('search_path')").Scan(&n, &zone, &path); err != nil || zone != "UTC" || path != "public" {
			t.Fatal("invalid session settings")
		}
		return n
	}
	first := pid()
	if pid() != first {
		t.Fatal("healthy connection not reused")
	}
	for _, change := range []string{"SET TIME ZONE 'Asia/Shanghai'", "SET search_path TO pg_catalog", "SET default_transaction_read_only=on", "CREATE TEMP TABLE af_shadow(id int)"} {
		old := pid()
		if _, err := db.ExecContext(ctx, change); err != nil {
			t.Fatal("unable to configure test session")
		}
		if pid() == old {
			t.Fatal("changed session returned to pool")
		}
	}
	before := pid()
	db.SetMaxIdleConns(0)
	if pid() == before {
		t.Fatal("physical connection not replaced")
	}
	db.SetMaxIdleConns(1)
	if err := e.WithSession(ctx, func(s *storage.Session) error {
		if err := s.Create(strings.Repeat("a", 64), &struct{ ID int }{1}); err == nil || !strings.Contains(err.Error(), "identifier") {
			t.Fatal("overlong identifier not rejected before SQL")
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
}

func TestPostgreSQLPermissions(t *testing.T) {
	e := testEngine(t)
	ctx := t.Context()
	// Create a no-login role and test its privileges only in a rolled-back
	// transaction, without exposing a second password or persistent grants.
	var pid int
	if err := e.DB().QueryRowContext(ctx, "SELECT pg_backend_pid()").Scan(&pid); err != nil {
		t.Fatal(err)
	}
	role := "af_reader_" + strconv.Itoa(pid)
	err := e.WithTx(ctx, func(tx *sql.Tx) error {
		for _, q := range []string{"CREATE ROLE " + role + " NOLOGIN", "CREATE TABLE " + role + "(id int)", "INSERT INTO " + role + " VALUES (42)", "GRANT SELECT ON " + role + " TO " + role, "SET LOCAL ROLE " + role} {
			if _, err := tx.ExecContext(ctx, q); err != nil {
				t.Fatal("permission fixture failed")
			}
		}
		var id int
		if err := tx.QueryRowContext(ctx, "SELECT id FROM "+role).Scan(&id); err != nil || id != 42 {
			t.Fatal("read privilege missing")
		}
		_, err := tx.ExecContext(ctx, "UPDATE "+role+" SET id=43")
		return err
	})
	var code interface{ SQLState() string }
	if !errors.As(err, &code) || code.SQLState() != "42501" {
		t.Fatal("read-only role could update records")
	}
	var clean bool
	if err := e.DB().QueryRowContext(ctx, "SELECT to_regclass($1) IS NULL AND to_regrole($1) IS NULL AND current_user=session_user", role).Scan(&clean); err != nil || !clean {
		t.Fatal("rollback left role or table")
	}
}
