package data

import (
	"database/sql"
	"errors"
	"path/filepath"
	"reflect"
	"strconv"
	"strings"
	"testing"

	_ "modernc.org/sqlite"
)

func sqliteReadFixture(t *testing.T, statements string) *sql.DB {
	t.Helper()
	db, err := sql.Open("sqlite", filepath.Join(t.TempDir(), "fixture.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	db.SetMaxOpenConns(1)
	if _, err := db.Exec(statements + ";PRAGMA trusted_schema=OFF;PRAGMA query_only=ON;"); err != nil {
		t.Fatal(err)
	}
	return db
}

func TestSQLiteReadOrdinaryTables(t *testing.T) {
	db := sqliteReadFixture(t, `
CREATE TABLE "客户""表" ("编号" INTEGER PRIMARY KEY AUTOINCREMENT, "姓""名" TEXT, balance REAL, note TEXT, flag BOOLEAN);
INSERT INTO "客户""表" VALUES (9223372036854775807,'张三',1.25,NULL,2);
CREATE VIEW report AS SELECT 1;
CREATE VIRTUAL TABLE search USING fts5(title);
CREATE TABLE af_records(id INT);
CREATE TABLE AF_RECORDS2(id INT);`)
	tables, err := sqliteTables(t.Context(), db)
	if err != nil || !reflect.DeepEqual(tables, []sqliteTable{{Name: `客户"表`}}) {
		t.Fatal("unexpected table catalog", tables, err)
	}
	for _, name := range []string{"sqlite_sequence", "sqlite_schema", "report", "search", "search_data", "af_records", "AF_RECORDS2", "unknown", `客户"表" WHERE 1`} {
		if _, err := sqlitePreview(t.Context(), db, name); err == nil {
			t.Errorf("accepted unavailable table %q", name)
		}
	}
	result, err := sqlitePreview(t.Context(), db, `客户"表`)
	if err != nil || !reflect.DeepEqual(result.Columns, []string{"编号", `姓"名`, "balance", "note", "flag"}) || len(result.Rows) != 1 || result.HasMore {
		t.Fatal("incorrect columns or row count", err)
	}
	row := result.Rows[0]
	if *row[0] != "9223372036854775807" || *row[1] != "张三" || *row[2] != "1.25" || row[3] != nil || *row[4] != "2" {
		t.Fatal("incorrect SQLite text representation")
	}
}

func TestSQLiteReadRowLimit(t *testing.T) {
	for _, n := range []int{0, 50, 51} {
		db := sqliteReadFixture(t, `CREATE TABLE sample(a TEXT); WITH RECURSIVE numbers(x) AS (SELECT 1 UNION ALL SELECT x+1 FROM numbers WHERE x<51) INSERT INTO sample SELECT '' FROM numbers WHERE x<=`+strconv.Itoa(n))
		result, err := sqlitePreview(t.Context(), db, "sample")
		if err != nil || result.Rows == nil || len(result.Rows) != min(n, 50) || result.HasMore != (n > 50) {
			t.Fatalf("incorrect limit for %d: %v", n, err)
		}
	}
}

func TestSQLiteReadLimitsAndFailures(t *testing.T) {
	var columns []string
	for i := range 33 {
		columns = append(columns, "c"+strconv.Itoa(i))
	}
	for _, test := range []struct{ name, ddl, code string }{
		{"binary", `CREATE TABLE sample(x); INSERT INTO sample VALUES ('private'),(x'02')`, "sqlite_unsupported_value"},
		{"invalid text", `CREATE TABLE sample(x); INSERT INTO sample VALUES (CAST(x'80' AS TEXT))`, "sqlite_unsupported_value"},
		{"generated", `CREATE TABLE sample(x, y GENERATED ALWAYS AS (x+1))`, "sqlite_unsupported_column"},
		{"large cell", `CREATE TABLE sample(x); INSERT INTO sample VALUES (printf('%65537s','private'))`, "budget_exceeded"},
		{"nonfinite", `CREATE TABLE sample(x); INSERT INTO sample VALUES (1e999)`, "sqlite_unsupported_value"},
		{"wide table", "CREATE TABLE sample(" + strings.Join(columns, ",") + ")", "budget_exceeded"},
		{"large JSON", `CREATE TABLE sample(x); WITH RECURSIVE numbers(x) AS (SELECT 1 UNION ALL SELECT x+1 FROM numbers WHERE x<30) INSERT INTO sample SELECT replace(printf('%65536s',''), ' ', '<') FROM numbers`, "response_budget"},
	} {
		t.Run(test.name, func(t *testing.T) {
			db := sqliteReadFixture(t, test.ddl)
			result, err := sqlitePreview(t.Context(), db, "sample")
			var detail *apiError
			if !errors.As(err, &detail) || detail.code != test.code || len(result.Rows) != 0 || strings.Contains(err.Error(), "private") {
				t.Fatalf("expected %s without partial results, got %v", test.code, err)
			}
		})
	}
}
