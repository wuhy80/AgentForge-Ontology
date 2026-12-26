package data

import (
	"database/sql"
	"strconv"
	"testing"
)

// SQLite is used here only to exercise the database/sql transaction lifetime.
// MySQL preparation, rollback and ownership checks also run on the real server.
func TestWriteStatementsAttemptScope(t *testing.T) {
	db, err := sql.Open("sqlite", ":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	db.SetMaxOpenConns(1)
	ctx := t.Context()
	if _, err = db.ExecContext(ctx, "CREATE TABLE sample (id INTEGER PRIMARY KEY)"); err != nil {
		t.Fatal(err)
	}
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	batch := withWriteStatements(ctx, tx)
	const insert = "INSERT INTO sample(id) VALUES (?)"
	stmt, err := writeStatement(batch, tx, insert)
	if err != nil || stmt == nil {
		t.Fatalf("prepare: %v", err)
	}
	for _, id := range []int{4, 9} {
		if _, err := execWrite(batch, tx, insert, id); err != nil {
			t.Fatal(err)
		}
		var value int
		if err := scanWrite(batch, tx, "SELECT id FROM sample WHERE id=?", []any{id}, &value); err != nil || value != id {
			t.Fatalf("scan: %v, got %d", err, value)
		}
	}
	if _, err = execWrite(batch, tx, insert, 9); err == nil {
		t.Fatal("duplicate key was accepted")
	}
	if _, err = execWrite(batch, tx, "INSERT INTO missing(id) VALUES (?)", 1); err == nil {
		t.Fatal("invalid statement was accepted")
	}
	for i := 0; i < 32; i++ {
		var value int
		if err := scanWrite(batch, tx, "SELECT ? AS col"+strconv.Itoa(i), []any{i}, &value); err != nil || value != i {
			t.Fatal(err, value)
		}
	}
	if len(batch.Value(writeStatementsKey{}).(*writeStatements).prepared) != 24 {
		t.Fatal("cache did not stay bounded")
	}
	if again, err := writeStatement(batch, tx, insert); err != nil || again != stmt {
		t.Fatal("lost cached statement after reaching the limit")
	}
	if err := tx.Rollback(); err != nil {
		t.Fatal(err)
	}
	if _, err := stmt.ExecContext(ctx, 12); err == nil {
		t.Fatal("statement survived its transaction")
	}
	retry, err := db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer retry.Rollback()
	if old, err := writeStatement(batch, retry, insert); err != nil || old != nil {
		t.Fatal("statement shared across transactions")
	}
	var rows int
	if err := scanWrite(batch, retry, "SELECT count(*) FROM sample", nil, &rows); err != nil || rows != 0 {
		t.Fatal("rollback failed", err, rows)
	}
	if _, err := execWrite(withWriteStatements(ctx, retry), retry, insert, 9); err != nil {
		t.Fatal(err)
	}
	if err := retry.Commit(); err != nil {
		t.Fatal(err)
	}
}
