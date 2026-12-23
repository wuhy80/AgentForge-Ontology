// Package postgresql provides an opt-in storage adapter. Registering it does
// not port a service's repositories or MySQL migrations to PostgreSQL.
package postgresql

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/stdlib"
	"github.com/wuhy80/AgentForge-Ontology/libs/storage"
	"github.com/wuhy80/AgentForge-Ontology/libs/storage/internal/sessionprobe"
	"gorm.io/driver/postgres"
	"gorm.io/gorm"
)

// Register adds the adapter to an application's private registry before Open.
func Register(registry *storage.Registry) error {
	return register(registry, false)
}

// RegisterDynamicSchema is for pools that stay open across application DDL.
// A cached parameterized SELECT cannot change its result type, even if only
// a column's numeric precision has changed. Describe each statement before
// binding instead of retrying a failed statement in an aborted transaction.
func RegisterDynamicSchema(registry *storage.Registry) error {
	return register(registry, true)
}

func register(registry *storage.Registry, dynamic bool) error {
	if registry == nil {
		return errors.New("storage registry is required")
	}
	return registry.Register("postgresql", func(ctx context.Context, cfg storage.Config) (*sql.DB, gorm.Dialector, storage.Capabilities, error) {
		return connect(ctx, cfg, dynamic)
	})
}

var errDSN = errors.New("invalid PostgreSQL URL or unsupported session options")

func parseConfig(dsn string) (*pgx.ConnConfig, error) {
	u, err := url.Parse(dsn)
	if err != nil || (u.Scheme != "postgres" && u.Scheme != "postgresql") ||
		u.Hostname() == "" || u.User.Username() == "" || len(u.Path) < 2 ||
		strings.Contains(u.Path[1:], "/") || u.Fragment != "" {
		return nil, errDSN
	}
	params, err := url.ParseQuery(u.RawQuery)
	if err != nil {
		return nil, errDSN
	}
	for name, values := range params {
		if len(values) != 1 {
			return nil, errDSN
		}
		switch name {
		case "sslmode", "sslrootcert", "sslcert", "sslkey", "connect_timeout", "application_name":
		default:
			return nil, errDSN
		}
	}
	cfg, err := pgx.ParseConfig(dsn)
	if err != nil || cfg.Database != u.Path[1:] || cfg.User != u.User.Username() ||
		cfg.DefaultQueryExecMode == pgx.QueryExecModeSimpleProtocol {
		return nil, errDSN
	}
	if cfg.ConnectTimeout == 0 {
		cfg.ConnectTimeout = 5 * time.Second
	}
	cfg.RuntimeParams["timezone"] = "UTC"
	cfg.RuntimeParams["search_path"] = "public"
	return cfg, nil
}

func connect(ctx context.Context, cfg storage.Config, dynamic bool) (*sql.DB, gorm.Dialector, storage.Capabilities, error) {
	config, err := parseConfig(cfg.DSN)
	if err != nil {
		return nil, nil, storage.Capabilities{}, err
	}
	if dynamic {
		config.DefaultQueryExecMode = pgx.QueryExecModeDescribeExec
	}
	c := newConnector(config)
	db := sql.OpenDB(c)
	if err := db.PingContext(ctx); err != nil {
		_ = db.Close()
		return nil, nil, storage.Capabilities{}, connectionError(ctx, err)
	}
	caps := storage.Capabilities{
		Driver: "postgresql", ServerVersion: c.baseline.ServerVersion,
		LocalTransactions: true, TransactionalDDL: true, ParameterizedSQL: true,
	}
	return db, postgres.New(postgres.Config{Conn: db}), caps, nil
}

func connectionError(ctx context.Context, err error) error {
	if ctx.Err() != nil {
		return ctx.Err()
	}
	var problem *storage.VersionError
	if errors.As(err, &problem) {
		return problem
	}
	return &storage.VersionError{Code: "database_connection_failed", Message: "无法连接 PostgreSQL 数据库，请核对连接配置和权限"}
}

type connector struct {
	driver.Connector
	once     sync.Once
	baseline storage.DatabaseVersion
}

// Never lend a changed role, read-only session, different search path or
// shadowing temporary schema to the next transaction in this pool.
const validSession = `SELECT current_database()::text=$1 AND current_user::text=$2
 AND session_user=current_user AND current_schema()='public'
 AND current_setting('search_path')='public' AND pg_my_temp_schema()=0
 AND current_setting('TimeZone')='UTC' AND current_setting('transaction_read_only')='off'
 AND current_setting('client_encoding')='UTF8' AND current_setting('standard_conforming_strings')='on'`

func newConnector(cfg *pgx.ConnConfig) *connector {
	check := func(ctx context.Context, conn *pgx.Conn) error {
		var ok bool
		if err := conn.QueryRow(ctx, validSession, cfg.Database, cfg.User).Scan(&ok); err != nil || !ok {
			return driver.ErrBadConn
		}
		return nil
	}
	base := stdlib.GetConnector(*cfg, stdlib.OptionResetSession(check), stdlib.OptionAfterConnect(func(ctx context.Context, conn *pgx.Conn) error {
		if err := check(ctx, conn); err != nil {
			_ = conn.Close(ctx)
			return &storage.VersionError{Code: "unsupported_database_configuration", Message: "PostgreSQL 需要可写的 UTC 会话、UTF8 编码和 public 模式"}
		}
		return nil
	}))
	return &connector{Connector: base}
}

func (c *connector) Connect(ctx context.Context) (driver.Conn, error) {
	conn, err := c.Connector.Connect(ctx)
	if err != nil {
		return nil, connectionError(ctx, err)
	}
	err = sessionprobe.Run(ctx, c.Driver(), conn, func(session *sql.Conn) error {
		version, err := storage.InspectDatabaseVersion(ctx, session, "postgresql", "pinned", "17")
		if err != nil {
			return err
		}
		return c.admit(version)
	})
	if err != nil || ctx.Err() != nil {
		_ = conn.Close()
		return nil, connectionError(ctx, err)
	}
	return conn, nil
}

func (c *connector) admit(v storage.DatabaseVersion) error {
	// Independent of the broader external-source range. The common probe
	// already cross-checks the version string and server_version_num.
	patch, _, _ := strings.Cut(v.ServerVersion, " ")
	if v.Product != "postgresql" || v.VersionLine != "17" || patch != "17.11" ||
		v.CapabilityProfile != "postgresql-17-v1" || v.Signature == "" {
		return &storage.VersionError{Code: "unsupported_platform_database_version", Message: "存储适配器仅验证了 PostgreSQL 17.11"}
	}
	c.once.Do(func() { c.baseline = v })
	if c.baseline.Signature != v.Signature {
		return &storage.VersionError{Code: "platform_database_version_changed", Message: "PostgreSQL 产品、版本或配置与连接池不一致"}
	}
	return nil
}
