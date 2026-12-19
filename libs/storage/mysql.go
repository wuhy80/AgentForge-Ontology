package storage

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"sync"
	"time"

	mysqlsql "github.com/go-sql-driver/mysql"
	mysqlorm "gorm.io/driver/mysql"
	"gorm.io/gorm"
)

func connectMySQL(ctx context.Context, cfg Config) (*sql.DB, gorm.Dialector, Capabilities, error) {
	base, err := newMySQLConnector(cfg.DSN)
	if err != nil {
		return nil, nil, Capabilities{}, err
	}
	return openMySQLPool(ctx, base)
}

func newMySQLConnector(rawDSN string) (driver.Connector, error) {
	dsn, err := mysqlsql.ParseDSN(rawDSN)
	if err != nil {
		return nil, errors.New("invalid MySQL DSN")
	}
	if dsn.DBName == "" {
		return nil, errors.New("MySQL DSN must name an existing database")
	}
	if dsn.MultiStatements || dsn.InterpolateParams {
		return nil, errors.New("MySQL multiStatements and interpolateParams must be disabled")
	}
	dsn.ParseTime = true
	dsn.Loc = time.UTC
	if dsn.Timeout == 0 {
		dsn.Timeout = 5 * time.Second
	}
	connector, err := mysqlsql.NewConnector(dsn)
	if err != nil {
		return nil, errors.New("invalid MySQL connector configuration")
	}
	return connector, nil
}

func openMySQLPool(ctx context.Context, base driver.Connector) (*sql.DB, gorm.Dialector, Capabilities, error) {
	connector := &platformMySQLConnector{Connector: base}
	db := sql.OpenDB(connector)
	if err := db.PingContext(ctx); err != nil {
		_ = db.Close()
		var problem *VersionError
		if errors.As(err, &problem) {
			return nil, nil, Capabilities{}, problem
		}
		return nil, nil, Capabilities{}, mysqlConnectionError(ctx)
	}
	capabilities := Capabilities{Driver: "mysql", ServerVersion: connector.baseline.ServerVersion, LocalTransactions: true, ParameterizedSQL: true, TransactionalDDL: false}
	dialect := mysqlorm.New(mysqlorm.Config{Conn: db, SkipInitializeWithVersion: true})
	return db, dialect, capabilities, nil
}

func mysqlConnectionError(ctx context.Context) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	return versionProblem("database_connection_failed", "无法连接平台MySQL数据库，请核对连接配置和权限")
}

// Each pool pins the first certified session's signature. Never hand a probe
// wrapper to the pool: the original connection owns all optional driver APIs.
type platformMySQLConnector struct {
	driver.Connector
	once     sync.Once
	baseline DatabaseVersion
}

func (c *platformMySQLConnector) Connect(ctx context.Context) (driver.Conn, error) {
	conn, err := c.Connector.Connect(ctx)
	if err != nil {
		return nil, mysqlConnectionError(ctx)
	}
	version, err := inspectPlatformMySQL(ctx, c.Driver(), conn)
	if ctx.Err() != nil {
		err = ctx.Err()
	}
	if err == nil {
		c.once.Do(func() { c.baseline = version })
		if version.Signature != c.baseline.Signature {
			err = versionProblem("platform_database_version_changed", "平台MySQL产品、版本或配置与当前连接池不一致")
		}
	}
	if err != nil {
		_ = conn.Close()
		return nil, err
	}
	return conn, nil
}

// Pin a single borrowed session so database/sql cannot retry a failed probe
// on another connection. Only the outer connector may close the physical one.
func inspectPlatformMySQL(ctx context.Context, base driver.Driver, conn driver.Conn) (DatabaseVersion, error) {
	probe := sql.OpenDB(mysqlProbeConnector{base, conn})
	defer probe.Close()
	session, err := probe.Conn(ctx)
	if err != nil {
		return DatabaseVersion{}, mysqlConnectionError(ctx)
	}
	defer session.Close()
	version, err := InspectDatabaseVersion(ctx, session, "mysql", "auto", "")
	if err != nil {
		return version, err
	}
	return version, validatePlatformDatabaseVersion(version)
}

type mysqlProbeConnector struct {
	base driver.Driver
	conn driver.Conn
}

func (p mysqlProbeConnector) Driver() driver.Driver { return p.base }
func (p mysqlProbeConnector) Connect(context.Context) (driver.Conn, error) {
	return mysqlProbeConn{p.conn}, nil
}

type mysqlProbeConn struct{ driver.Conn }

func (p mysqlProbeConn) Close() error { return nil }
func (p mysqlProbeConn) QueryContext(ctx context.Context, query string, args []driver.NamedValue) (driver.Rows, error) {
	if q, ok := p.Conn.(driver.QueryerContext); ok {
		return q.QueryContext(ctx, query, args)
	}
	return nil, driver.ErrSkip
}
