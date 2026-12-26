package storage

import (
	"context"
	"database/sql/driver"
	"errors"
	"strings"
	"testing"
)

// Give each physical connection its own ordered expectations, including
// close, so an inspection on a different pooled session cannot satisfy it.
type mysqlTestConn struct{ *fakeConnection }

func (c mysqlTestConn) Ping(context.Context) error { return c.f.next("ping", "", false).err }
func (c mysqlTestConn) Close() error               { return c.f.next("close", "", false).err }

func mysqlPhysicalConn(t *testing.T, steps ...expectation) driver.Conn {
	t.Helper()
	f := &fixture{expectations: append(steps, expectation{op: "close"})}
	t.Cleanup(func() { f.assert(t) })
	return &mysqlTestConn{&fakeConnection{f: f}}
}

type mysqlTestConnector struct {
	driver.Connector
	dial func(context.Context) (driver.Conn, error)
}

func (c mysqlTestConnector) Connect(ctx context.Context) (driver.Conn, error) { return c.dial(ctx) }

func mysqlSequence(conns ...driver.Conn) driver.Connector {
	queue := make(chan driver.Conn, len(conns))
	for _, conn := range conns {
		queue <- conn
	}
	close(queue)
	return mysqlTestConnector{fakeConnector{}, func(context.Context) (driver.Conn, error) {
		conn, ok := <-queue
		if !ok {
			return nil, errors.New("dial failed: password=secret")
		}
		return conn, nil
	}}
}

func TestPlatformMySQLInspectsEachPhysicalConnectionOnce(t *testing.T) {
	ctx := context.Background()
	valid := mysqlVersionFixture("26.7.0", "MySQL Community Server - GPL")
	ping := expectation{op: "ping"}
	first := mysqlPhysicalConn(t, valid, ping, ping, expectation{op: "exec", contains: "first"})
	second := mysqlPhysicalConn(t, valid, expectation{op: "exec", contains: "second"}, ping)
	db, _, caps, err := openMySQLPool(ctx, mysqlSequence(first, second))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if caps != (Capabilities{Driver: "mysql", ServerVersion: "26.7.0", LocalTransactions: true, ParameterizedSQL: true}) {
		t.Fatalf("unexpected capabilities: %+v", caps)
	}
	db.SetMaxOpenConns(2)
	held, err := db.Conn(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer held.Close()
	if _, err := db.ExecContext(ctx, "UPDATE second SET value=?", 1); err != nil {
		t.Fatal(err)
	}
	if err := db.PingContext(ctx); err != nil {
		t.Fatal(err)
	}
	if err := held.PingContext(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := held.ExecContext(ctx, "UPDATE first SET value=?", 2); err != nil {
		t.Fatal(err)
	}
}

func TestPlatformMySQLRejectsReplacementBeforeBusinessSQLAndRecovers(t *testing.T) {
	const product = "MySQL Community Server - GPL"
	valid := mysqlVersionFixture("26.7.0", product)
	changed := mysqlVersionFixture("26.7.0", product)
	changed.rows[0][5] = "NO_BACKSLASH_ESCAPES"
	invalid := mysqlVersionFixture("26.7.0", product)
	invalid.rows[0][3] = "latin1"
	for _, tc := range []struct {
		name  string
		probe expectation
		code  string
	}{
		{"product", mysqlVersionFixture("26.7.0", "TiDB"), "unsupported_database_product"},
		{"patch", mysqlVersionFixture("26.7.1", product), "unsupported_database_version"},
		{"configuration", invalid, "unsupported_database_configuration"},
		{"signature", changed, "platform_database_version_changed"},
		{"probe", expectation{op: "query", contains: "SELECT VERSION()", err: errors.New("password=secret")}, "database_version_unavailable"},
		{"broken probe", expectation{op: "query", contains: "SELECT VERSION()", err: driver.ErrBadConn}, "database_version_unavailable"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			first := mysqlPhysicalConn(t, valid, expectation{op: "ping"}, expectation{op: "exec", contains: "first", err: driver.ErrBadConn})
			rejected := mysqlPhysicalConn(t, tc.probe)
			recovered := mysqlPhysicalConn(t, valid, expectation{op: "exec", contains: "recovered"})
			db, _, _, err := openMySQLPool(ctx, mysqlSequence(first, rejected, recovered))
			if err != nil {
				t.Fatal(err)
			}
			defer db.Close()
			db.SetMaxOpenConns(1)
			_, err = db.ExecContext(ctx, "UPDATE first SET value=?", 1)
			requireVersionError(t, err, tc.code)
			if strings.Contains(err.Error(), "secret") || db.Stats().OpenConnections != 0 {
				t.Fatal("rejected connection leaked diagnostics or remained pooled")
			}
			if _, err := db.ExecContext(ctx, "UPDATE recovered SET value=?", 2); err != nil {
				t.Fatal(err)
			}
		})
	}
}

func TestPlatformMySQLRejectsFailedOpenWithoutDriverDetails(t *testing.T) {
	valid := mysqlVersionFixture("26.7.0", "MySQL Community Server - GPL")
	for _, tc := range []struct {
		base driver.Connector
		code string
	}{
		{mysqlSequence(), "database_connection_failed"},
		{mysqlSequence(mysqlPhysicalConn(t, valid, expectation{op: "ping", err: errors.New("password=secret")})), "database_connection_failed"},
		{mysqlSequence(mysqlPhysicalConn(t, mysqlVersionFixture("8.4.0", "MySQL"))), "unsupported_database_version"},
		{mysqlSequence(mysqlPhysicalConn(t, mysqlVersionFixture("8.4.13", "MySQL"))), "unsupported_platform_database_version"},
	} {
		db, dialect, caps, err := openMySQLPool(context.Background(), tc.base)
		requireVersionError(t, err, tc.code)
		if db != nil || dialect != nil || caps != (Capabilities{}) || strings.Contains(err.Error(), "secret") {
			t.Fatal("failed open exposed an adapter or driver details")
		}
	}
}

func TestPlatformMySQLCanceledAdmissionClosesSession(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	raw := mysqlPhysicalConn(t)
	base := mysqlTestConnector{fakeConnector{}, func(context.Context) (driver.Conn, error) {
		cancel()
		return raw, nil
	}}
	checked := &platformMySQLConnector{Connector: base}
	conn, err := checked.Connect(ctx)
	if conn != nil || !errors.Is(err, context.Canceled) || checked.baseline.Signature != "" {
		t.Fatal("canceled session was admitted or changed the pool baseline")
	}
}

func TestPlatformMySQLSignatureIsLocalToOnePool(t *testing.T) {
	first := mysqlVersionFixture("26.7.0", "MySQL")
	second := mysqlVersionFixture("26.7.0", "MySQL")
	second.rows[0][6] = "+08:00"
	left, right := mysqlPhysicalConn(t, first), mysqlPhysicalConn(t, second)
	checked := &platformMySQLConnector{Connector: mysqlSequence(left, right)}
	results := make(chan error, 2)
	for range 2 {
		go func() {
			conn, err := checked.Connect(context.Background())
			if conn != nil {
				_ = conn.Close()
			}
			results <- err
		}()
	}
	a, b := <-results, <-results
	if a == nil {
		a, b = b, a
	}
	requireVersionError(t, a, "platform_database_version_changed")
	if b != nil {
		t.Fatal(b)
	}
	for _, probe := range []expectation{first, second} {
		db, _, _, err := openMySQLPool(context.Background(), mysqlSequence(mysqlPhysicalConn(t, probe, expectation{op: "ping"})))
		if err != nil {
			t.Fatal(err)
		}
		_ = db.Close()
	}
}
