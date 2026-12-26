package data

import (
	"context"
	"database/sql"
)

// A MySQL driver otherwise prepares, executes and closes every parameterized
// statement for every item. Keep only handles, never arguments or results.
// The serial transaction callback owns this cache. database/sql closes Tx-prepared
// statements at commit or rollback, including when the request is cancelled.
type writeStatements struct {
	tx       *sql.Tx
	prepared map[string]*sql.Stmt
}

type writeStatementsKey struct{}

func withWriteStatements(ctx context.Context, tx *sql.Tx) context.Context {
	return context.WithValue(ctx, writeStatementsKey{}, &writeStatements{tx: tx, prepared: make(map[string]*sql.Stmt)})
}

func writeStatement(ctx context.Context, tx *sql.Tx, query string) (*sql.Stmt, error) {
	batch, _ := ctx.Value(writeStatementsKey{}).(*writeStatements)
	if batch == nil || batch.tx != tx {
		return nil, nil
	}
	if stmt := batch.prepared[query]; stmt != nil {
		return stmt, nil
	}
	// Bound server resources even for a batch spanning many different models.
	if len(batch.prepared) >= 24 {
		return nil, nil
	}
	stmt, err := tx.PrepareContext(ctx, query)
	if err == nil {
		batch.prepared[query] = stmt
	}
	return stmt, err
}

func execWrite(ctx context.Context, tx *sql.Tx, query string, args ...any) (sql.Result, error) {
	stmt, err := writeStatement(ctx, tx, query)
	if err != nil {
		return nil, err
	}
	if stmt == nil {
		return tx.ExecContext(ctx, query, args...)
	}
	return stmt.ExecContext(ctx, args...)
}

func scanWrite(ctx context.Context, tx *sql.Tx, query string, args []any, dest ...any) error {
	stmt, err := writeStatement(ctx, tx, query)
	if err != nil {
		return err
	}
	if stmt == nil {
		return tx.QueryRowContext(ctx, query, args...).Scan(dest...)
	}
	return stmt.QueryRowContext(ctx, args...).Scan(dest...)
}
