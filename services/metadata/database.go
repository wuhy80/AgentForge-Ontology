package metadata

import (
	"context"
	"database/sql"
	"errors"

	"github.com/wuhy80/AgentForge-Ontology/libs/storage"
	"github.com/wuhy80/AgentForge-Ontology/services/metadata/internal/sqlbind"
	"github.com/wuhy80/AgentForge-Ontology/services/metadata/internal/tenantguard"
)

// Metadata uses the same fixed statements in a pool and a transaction.
// Keep dialect selection with the verified engine, including read-only snapshots.
type statementRunner interface {
	ExecContext(context.Context, string, ...any) (sql.Result, error)
	QueryContext(context.Context, string, ...any) (*sql.Rows, error)
	QueryRowContext(context.Context, string, ...any) *sql.Row
}

type metadataSQL struct {
	runner   statementRunner
	postgres bool
}

type metadataDB struct {
	metadataSQL
	engine *storage.Engine
}

type metadataTx struct {
	metadataSQL
	tx *sql.Tx
}

func databaseFor(engine *storage.Engine) *metadataDB {
	return &metadataDB{metadataSQL{engine.DB(), engine.Capabilities().Driver == "postgresql"}, engine}
}

func (q metadataSQL) pick(mysql, postgres string) string {
	if q.postgres {
		return postgres
	}
	return mysql
}

func (q metadataSQL) bind(statement string) string {
	if q.postgres {
		return sqlbind.PostgreSQL(statement)
	}
	return statement
}

func (q metadataSQL) ExecContext(ctx context.Context, statement string, args ...any) (sql.Result, error) {
	return q.runner.ExecContext(ctx, q.bind(statement), args...)
}

func (q metadataSQL) QueryContext(ctx context.Context, statement string, args ...any) (*sql.Rows, error) {
	return q.runner.QueryContext(ctx, q.bind(statement), args...)
}

func (q metadataSQL) QueryRowContext(ctx context.Context, statement string, args ...any) *sql.Row {
	return q.runner.QueryRowContext(ctx, q.bind(statement), args...)
}

func (db *metadataDB) BeginTx(ctx context.Context, opts *sql.TxOptions) (*metadataTx, error) {
	tx, err := db.engine.DB().BeginTx(ctx, opts)
	if err != nil {
		return nil, err
	}
	return &metadataTx{metadataSQL{tx, db.postgres}, tx}, nil
}

func (db *metadataDB) WithTx(ctx context.Context, fn func(*metadataTx) error) error {
	return db.engine.WithTx(ctx, func(tx *sql.Tx) error {
		return fn(&metadataTx{metadataSQL{tx, db.postgres}, tx})
	})
}

func (tx *metadataTx) Rollback() error { return tx.tx.Rollback() }
func (tx *metadataTx) Commit() error   { return tx.tx.Commit() }

func (tx *metadataTx) lockTenant(ctx context.Context, tenant string) error {
	if tx.postgres {
		return tenantguard.LockPostgreSQL(ctx, tx.tx, tenant)
	}
	return tenantguard.Lock(ctx, tx.tx, tenant)
}

func hasSQLState(err error, code string) bool {
	var state interface{ SQLState() string }
	return errors.As(err, &state) && state.SQLState() == code
}
