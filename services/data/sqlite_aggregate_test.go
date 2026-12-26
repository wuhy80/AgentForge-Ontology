package data

import (
	"database/sql"
	c "github.com/wuhy80/AgentForge-Ontology/contracts"
	"path/filepath"
	"strings"
	"testing"
)

func testSQLiteAggregate(t *testing.T, f *mappedIntegrationFixture, d c.Definition, db *sql.DB) {
	title, score := d.Schema.Properties[0].ID, d.Schema.Properties[1].ID
	q := c.QuerySpec{From: c.Source{SchemaID: d.ID}, Aggregate: &c.AggregateQuery{GroupBy: []string{score}, Measures: []c.AggregateMeasure{
		{ID: "mCount", Op: "count"}, {ID: "mUnique", Op: "countDistinct", Field: score}, {ID: "mSum", Op: "sum", Field: score}, {ID: "mAvg", Op: "avg", Field: score}, {ID: "mMin", Op: "min", Field: score}, {ID: "mMax", Op: "max", Field: score},
	}}, OrderBy: []c.Order{{Field: "mSum", Direction: "desc"}}, Page: c.Page{Limit: 1}}
	if w := f.request("POST", "/data/query/bind", q, false); w.Code != 200 || strings.Contains(w.Body.String(), "sqlite:notes") {
		t.Fatal(w.Code, w.Body)
	}
	f.decision.ReadFields = []string{title}
	f.query(q, 403)
	f.decision.ReadFields = []string{"*"}
	f.decision.RowFilter = &c.Expression{Op: "gte", Field: score, Value: raw("7")}
	first := f.query(q, 200)
	if !first.HasMore || first.NextCursor == "" || string(first.AggregateRows[0].Values["mSum"]) != `"14"` {
		t.Fatalf("first group %v", first)
	}
	q.Page.Cursor = first.NextCursor
	second := f.query(q, 200)
	if second.HasMore || string(second.AggregateRows[0].Values[score]) != `"8"` {
		t.Fatal("bad continuation")
	}
	f.decision.RowFilter = nil
	f.query(q, 422)
	q.Page.Cursor = ""
	q.Aggregate.GroupBy = nil
	q.Where = &c.Expression{Op: "startsWith", Field: title, Value: raw("Z")}
	empty := f.query(q, 200).AggregateRows[0].Values
	if string(empty["mSum"]) != "null" || string(empty["mAvg"]) != "null" || string(empty["mCount"]) != `"0"` {
		t.Fatal("invalid empty totals")
	}
	if _, err := db.Exec("INSERT INTO notes VALUES(100,'Z',9223372036854775807),(101,'Z',9223372036854775806)"); err != nil {
		t.Fatal(err)
	}
	totals := f.query(q, 200).AggregateRows[0].Values
	for id, want := range map[string]string{"mSum": "18446744073709551613", "mAvg": "9223372036854775806.5000", "mMin": "9223372036854775806", "mMax": "9223372036854775807", "mUnique": "2", "mCount": "2"} {
		if string(totals[id]) != string(raw(want)) {
			t.Fatalf("%s got %s", id, totals[id])
		}
	}
	if _, err := db.Exec(`WITH RECURSIVE n(i) AS (VALUES(1) UNION ALL SELECT i+1 FROM n WHERE i<1001)
 INSERT INTO notes SELECT i+1000,'Z',i FROM n`); err != nil {
		t.Fatal(err)
	}
	q.Aggregate.GroupBy = []string{score}
	f.query(q, 422)
	if _, err := db.Exec("DELETE FROM notes WHERE title='Z'"); err != nil {
		t.Fatal(err)
	}
}

func TestSQLiteExactAggregate(t *testing.T) {
	db := sqliteReadFixture(t, `CREATE TABLE n(v INTEGER) STRICT; INSERT INTO n VALUES(-1),(NULL),(0),(0)`)
	var avg string
	for _, tc := range []struct {
		sum  int
		want string
	}{{1, "0.0001"}, {-1, "-0.0001"}, {-2, "-0.0001"}} {
		var a sqliteIntegerAggregate
		a.average = true
		a.count = 20000
		a.total.SetInt64(int64(tc.sum))
		if v, e := a.WindowValue(nil); e != nil || v != tc.want {
			t.Fatal(v, e)
		}
	}
	if err := db.QueryRow("SELECT af_int_avg(v) FROM n").Scan(&avg); err != nil || avg != "-0.3333" {
		t.Fatal(avg, err)
	}
}

func sqliteGroupedAggregateFixture(b *testing.B) *sql.DB {
	b.Helper()
	db, err := sql.Open("sqlite", filepath.Join(b.TempDir(), "bench.db"))
	if err != nil {
		b.Fatal(err)
	}
	b.Cleanup(func() { db.Close() })
	if _, err = db.Exec(`CREATE TABLE facts(id INTEGER PRIMARY KEY,bucket INT NOT NULL,amount INT NOT NULL) STRICT;
 WITH RECURSIVE n(i) AS (VALUES (1) UNION ALL SELECT i+1 FROM n WHERE i<100000)
 INSERT INTO facts SELECT i,i%100,9007199254740993+i FROM n`); err != nil {
		b.Fatal(err)
	}
	return db
}

// Benchmark only SQLite execution and scanning; fixture creation is untimed.
func BenchmarkSQLiteGroupedAggregate(b *testing.B) {
	db := sqliteGroupedAggregateFixture(b)
	for _, tc := range []struct{ name, expr string }{
		{"count", "COUNT(*)"},
		{"exact", "COUNT(*),af_int_sum(amount),af_int_avg(amount)"},
	} {
		b.Run(tc.name, func(b *testing.B) {
			statement := "SELECT bucket," + tc.expr + " FROM facts GROUP BY bucket ORDER BY bucket LIMIT 1001"
			b.ReportAllocs()
			for b.Loop() {
				rows, err := db.Query(statement)
				if err != nil {
					b.Fatal(err)
				}
				groups := 0
				for rows.Next() {
					var bucket, count int
					var sum, avg string
					if tc.name == "exact" {
						err = rows.Scan(&bucket, &count, &sum, &avg)
					} else {
						err = rows.Scan(&bucket, &count)
					}
					if err != nil || bucket != groups || count != 1000 {
						b.Fatal(groups, count, err)
					}
					if bucket == 0 && tc.name == "exact" && (sum != "9007199254791043000" || avg != "9007199254791043.0000") {
						b.Fatal(sum, avg)
					}
					groups++
				}
				if rows.Err() != nil || groups != 100 {
					b.Fatal(groups, rows.Err())
				}
				rows.Close()
			}
		})
	}
}
