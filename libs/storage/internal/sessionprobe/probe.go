// Package sessionprobe lends a single physical connection to database/sql
// for read-only inspection before the pool can admit it.
package sessionprobe

import (
	"context"
	"database/sql"
	"database/sql/driver"
)

// Run does not close conn. The session is valid only during inspect.
func Run(ctx context.Context, base driver.Driver, conn driver.Conn, inspect func(*sql.Conn) error) error {
	probe := sql.OpenDB(connector{base, conn})
	defer probe.Close()
	session, err := probe.Conn(ctx)
	if err != nil {
		return err
	}
	defer session.Close()
	return inspect(session)
}

type connector struct {
	base driver.Driver
	conn driver.Conn
}

func (p connector) Driver() driver.Driver { return p.base }
func (p connector) Connect(context.Context) (driver.Conn, error) {
	return borrowed{p.conn}, nil
}

type borrowed struct{ driver.Conn }

func (p borrowed) Close() error { return nil }
func (p borrowed) QueryContext(ctx context.Context, query string, args []driver.NamedValue) (driver.Rows, error) {
	if q, ok := p.Conn.(driver.QueryerContext); ok {
		return q.QueryContext(ctx, query, args)
	}
	return nil, driver.ErrSkip
}
