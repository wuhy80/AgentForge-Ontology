package data

import (
	"database/sql"
	"strconv"
	"strings"
	"testing"

	c "github.com/wuhy80/AgentForge-Ontology/contracts"
)

func sqliteSumAvgDefinition() c.Definition {
	const source = "sqlite:facts"
	return c.Definition{ID: c.NewID(), TenantID: "tenant", Kind: c.KindSchema, Name: "明细", Schema: &c.Schema{
		Mode: "db_2_schema", StorageLayout: "single",
		StorageBinding: &c.StorageBinding{DataSourceID: source, Namespace: "main", Table: "facts", IDColumn: "id"},
		Properties: []c.Property{
			{ID: c.NewID(), Name: "分组", DataType: "int64", ReadOnly: true, Mapping: &c.PropertyMapping{DataSourceID: source, Column: "bucket"}},
			{ID: c.NewID(), Name: "金额", DataType: "int64", ReadOnly: true, Nullable: true, Mapping: &c.PropertyMapping{DataSourceID: source, Column: "amount"}},
		},
	}}
}

// Keep the benchmark statements identical apart from the AVG implementation.
func sqliteSumAvgStatements(t testing.TB) (dual, shared string) {
	t.Helper()
	d := sqliteSumAvgDefinition()
	q := c.QuerySpec{From: c.Source{SchemaID: d.ID}, Page: c.Page{Limit: 100}, Aggregate: &c.AggregateQuery{
		GroupBy: []string{"分组"}, Measures: []c.AggregateMeasure{
			{ID: "mCount", Op: "count"}, {ID: "mSum", Op: "sum", Field: "金额"},
			{ID: "mAvg", Op: "avg", Field: d.Schema.Properties[1].ID},
		},
	}}
	out, err := compileAggregateQuery(d, "etag", c.Principal{TenantID: d.TenantID}, aggregateDecision(), q, "")
	if err != nil {
		t.Fatal(err)
	}
	const paired = `af_int_avg_from_sum(af_int_sum("amount"),COUNT("amount"))`
	if !strings.Contains(out.SQL, paired) || len(out.Args) != 0 || out.Fields[2].Scale != 0 || out.Fields[3].Scale != 4 {
		t.Fatalf("unexpected SQLite projection: %s %+v", out.SQL, out.Fields)
	}
	return strings.Replace(out.SQL, paired, `af_int_avg("amount")`, 1), out.SQL
}

// Count the actual per-row callbacks, since the shared SQL names the sum twice.
func checkSQLiteAggregateSteps(t testing.TB, db *sql.DB, statement string, wantSum, wantAvg int) {
	t.Helper()
	rows, err := db.Query("EXPLAIN " + statement)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	steps := map[string]int{}
	for rows.Next() {
		var unused any
		var opcode string
		var p4 sql.NullString
		if err := rows.Scan(&unused, &opcode, &unused, &unused, &unused, &p4, &unused, &unused); err != nil {
			t.Fatal(err)
		}
		if opcode == "AggStep" {
			steps[p4.String]++
		}
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	if steps["af_int_sum(1)"] != wantSum || steps["af_int_avg(1)"] != wantAvg {
		t.Fatalf("unexpected aggregate steps %v for %s", steps, statement)
	}
}

func TestSQLiteSharedSumAvg(t *testing.T) {
	db := sqliteReadFixture(t, `CREATE TABLE facts(id INTEGER PRIMARY KEY, bucket INT NOT NULL, amount INT) STRICT;
 INSERT INTO facts(bucket,amount) VALUES (0,NULL),(1,9223372036854775807),(1,NULL),(1,9223372036854775806),
 (2,-9223372036854775808),(2,-9223372036854775807),(3,-1),(3,0),(3,0),(3,NULL);
 WITH RECURSIVE n(i) AS (VALUES(1) UNION ALL SELECT i+1 FROM n WHERE i<20001)
 INSERT INTO facts(bucket,amount) SELECT 4,-(i=1) FROM n WHERE i<=20000 UNION ALL SELECT 5,-(i=1) FROM n`)
	type group struct {
		bucket, count int
		sum, avg      any
	}
	want := []group{
		{0, 1, nil, nil},
		{1, 3, "18446744073709551613", "9223372036854775806.5000"},
		{2, 2, "-18446744073709551615", "-9223372036854775807.5000"},
		{3, 4, "-1", "-0.3333"},
		{4, 20000, "-1", "-0.0001"},
		{5, 20001, "-1", "0.0000"},
	}
	dual, shared := sqliteSumAvgStatements(t)
	checkSQLiteAggregateSteps(t, db, dual, 1, 1)
	checkSQLiteAggregateSteps(t, db, shared, 1, 0)
	for _, statement := range []string{dual, shared} {
		rows, err := db.Query(statement)
		if err != nil {
			t.Fatal(err)
		}
		for _, expected := range want {
			var got group
			if !rows.Next() {
				t.Fatalf("missing group %d for %s: %v", expected.bucket, statement, rows.Err())
			}
			if err := rows.Scan(&got.bucket, &got.count, &got.sum, &got.avg); err != nil || got != expected {
				t.Fatalf("%s: got %+v, want %+v: %v", statement, got, expected, err)
			}
		}
		if rows.Next() || rows.Err() != nil {
			t.Fatalf("unexpected groups for %s: %v", statement, rows.Err())
		}
		rows.Close()
	}
}

func TestSQLiteSharedSumAvgEmptyAndStandalone(t *testing.T) {
	db := sqliteReadFixture(t, `CREATE TABLE facts(id INTEGER PRIMARY KEY, bucket INT NOT NULL, amount INT) STRICT;
 INSERT INTO facts VALUES(1,1,-9223372036854775808),(2,1,NULL),(3,1,-9223372036854775807)`)
	d := sqliteSumAvgDefinition()
	q := c.QuerySpec{From: c.Source{SchemaID: d.ID}, Page: c.Page{Limit: 1}, Aggregate: &c.AggregateQuery{
		Measures: []c.AggregateMeasure{{ID: "mAvg", Op: "avg", Field: "金额"}},
	}}
	compile := func() compiledAggregate {
		t.Helper()
		out, err := compileAggregateQuery(d, "etag", c.Principal{TenantID: d.TenantID}, aggregateDecision(), q, "")
		if err != nil {
			t.Fatal(err)
		}
		return out
	}
	avgOnly := compile()
	checkSQLiteAggregateSteps(t, db, avgOnly.SQL, 0, 1)
	var avg, sum any
	if err := db.QueryRow(avgOnly.SQL).Scan(&avg); err != nil || avg != "-9223372036854775807.5000" {
		t.Fatal(avg, err)
	}
	q.Aggregate.Measures = append(q.Aggregate.Measures, c.AggregateMeasure{ID: "mSum", Op: "sum", Field: "金额"})
	q.Where = &c.Expression{Op: "eq", Field: "分组", Value: raw("2")}
	empty := compile()
	if err := db.QueryRow(empty.SQL, empty.Args...).Scan(&avg, &sum); err != nil || avg != nil || sum != nil {
		t.Fatal(avg, sum, err)
	}
}

func TestSQLiteSharedSumAvgRows(t *testing.T) {
	db := sqliteReadFixture(t, `CREATE TABLE facts(id INTEGER PRIMARY KEY, bucket INT NOT NULL, amount INT, parent_id INT) STRICT;
 INSERT INTO facts VALUES(1,1,9007199254740993,NULL),(2,2,-1,1),(3,2,NULL,1),(4,2,-2,1)`)
	plan, q := testRowQuery()
	d := sqliteSumAvgDefinition()
	d.ID = q.From.SchemaID
	plan.driver = "sqlite"
	for i := range plan.nodes {
		plan.nodes[i].current.Definition = d
		plan.nodes[i].table = &mappedTable{source: c.DataSource{Driver: "sqlite"}, namespace: "main", name: "facts", keyColumn: "id"}
	}
	q.Rows.Joins[0].Type = "left"
	plan.edges[0].join = q.Rows.Joins[0]
	plan.edges[0].current.Definition.Link.StorageBinding = &c.LinkStorageBinding{Mode: "foreign_key", ForeignKeySide: "target", ForeignKeyColumn: "parent_id"}
	amount := d.Schema.Properties[1].ID
	q.Select = nil
	q.Aggregate = &c.AggregateQuery{GroupBy: []string{"n0." + d.Schema.Properties[0].ID}, Measures: []c.AggregateMeasure{
		{ID: "mAvg", Op: "avg", Field: "n1." + amount},
		{ID: "mRootAvg", Op: "avg", Field: "n0." + amount},
		{ID: "mCount", Op: "count"},
		{ID: "mSum", Op: "sum", Field: "n1." + amount},
		{ID: "mMin", Op: "min", Field: "n1." + amount},
		{ID: "mMax", Op: "max", Field: "n1." + amount},
	}}
	out, err := compileRowQuery(plan, c.Principal{TenantID: d.TenantID}, q, "")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out.SQL, `af_int_avg_from_sum(af_int_sum("n1"."amount"),COUNT("n1"."amount"))`) ||
		!strings.Contains(out.SQL, `af_int_avg("n0"."amount")`) {
		t.Fatal(out.SQL)
	}
	checkSQLiteAggregateSteps(t, db, out.SQL, 1, 1)
	result, err := readRowCounts(t.Context(), db, out)
	if err != nil || len(result.AggregateRows) != 2 {
		t.Fatal(err, result.AggregateRows)
	}
	for i, expected := range []map[string]string{
		{"mAvg": `"-1.5000"`, "mRootAvg": `"9007199254740993.0000"`, "mCount": `"3"`, "mSum": `"-3"`, "mMin": `"-2"`, "mMax": `"-1"`},
		{"mAvg": "null", "mRootAvg": `"-1.5000"`, "mCount": `"3"`, "mSum": "null", "mMin": "null", "mMax": "null"},
	} {
		for id, want := range expected {
			if got := string(result.AggregateRows[i].Values[id]); got != want {
				t.Errorf("group %d %s: got %s, want %s", i, id, got, want)
			}
		}
	}
}

func BenchmarkSQLiteSharedSumAvg(b *testing.B) {
	db := sqliteGroupedAggregateFixture(b)
	dual, shared := sqliteSumAvgStatements(b)
	checkSQLiteAggregateSteps(b, db, dual, 1, 1)
	checkSQLiteAggregateSteps(b, db, shared, 1, 0)
	var sums, averages [100]string
	for bucket := range sums {
		first := bucket
		if first == 0 {
			first = 100
		}
		// Each bucket holds 1000 consecutive terms with stride 100.
		mean := strconv.FormatInt(9007199254740993+int64(first)+999*100/2, 10)
		sums[bucket], averages[bucket] = mean+"000", mean+".0000"
	}
	for _, tc := range []struct{ name, statement string }{{"dual", dual}, {"shared", shared}} {
		b.Run(tc.name, func(b *testing.B) {
			b.ReportAllocs()
			for b.Loop() {
				rows, err := db.Query(tc.statement)
				if err != nil {
					b.Fatal(err)
				}
				groups := 0
				for rows.Next() {
					var bucket, count int
					var sum, avg string
					if err := rows.Scan(&bucket, &count, &sum, &avg); err != nil {
						b.Fatal(err)
					}
					if groups >= len(sums) || bucket != groups || count != 1000 || sum != sums[groups] || avg != averages[groups] {
						b.Fatal(bucket, count, sum, avg)
					}
					groups++
				}
				if rows.Err() != nil || groups != len(sums) {
					b.Fatal(groups, rows.Err())
				}
				rows.Close()
			}
		})
	}
}
