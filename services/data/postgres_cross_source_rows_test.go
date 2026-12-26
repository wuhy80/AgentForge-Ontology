package data

import (
	"database/sql"
	"database/sql/driver"
	"reflect"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgconn"
	c "github.com/wuhy80/AgentForge-Ontology/contracts"
)

const (
	crossTestRoot   = "-9007199254740993"
	crossTestTarget = "abcdef12-0000-4000-8000-000000000002"
	crossTestAmount = "9007199254740993.0010"
)

// Run the real path expansion and SQL compiler over in-memory driver rows.
// The MySQL root and PostgreSQL junction/target must retain their own dialects.
func boundedRowPlan(t *testing.T, amount *string, hops int) (*rowQueryPlan, c.QuerySpec) {
	t.Helper()
	plan := &rowQueryPlan{driver: "postgresql"}
	roots := &mappedTable{source: c.DataSource{ID: c.NewID(), Driver: "mysql"}, primary: true, name: "roots", namespace: "src", keyColumn: "k",
		catalog:    c.SourceTable{Columns: []c.SourceColumn{{Name: "k", DataType: "int64"}}},
		properties: []c.Property{{ID: testFieldCode, Name: "名称", DataType: "string", Mapping: &c.PropertyMapping{Column: "label"}}}}
	targets := &mappedTable{source: c.DataSource{ID: c.NewID(), Driver: "postgresql"}, primary: true, name: "targets", namespace: "src", keyColumn: "k",
		catalog: c.SourceTable{Columns: []c.SourceColumn{{Name: "k", DataType: "uuid"}}},
		properties: []c.Property{
			{ID: testFieldPrice, Name: "金额", DataType: "decimal", Precision: 22, Scale: 4, Mapping: &c.PropertyMapping{Column: "amount"}},
			{ID: c.NewID(), Name: "时间", DataType: "timestamp", Mapping: &c.PropertyMapping{Column: "observed"}},
			{ID: c.NewID(), Name: "标识", DataType: "boolean", Mapping: &c.PropertyMapping{Column: "flag"}},
		}}
	roots.db = sql.OpenDB(&catalogFixtureConnector{query: func(query string) (driver.Rows, error) {
		if !strings.Contains(query, "`src`.`roots`") || strings.Contains(query, "$1") {
			t.Fatalf("incorrect MySQL source SQL: %s", query)
		}
		if !strings.Contains(query, "`label`") {
			return catalogRows([]string{"k"}, []driver.Value{crossTestRoot}), nil
		}
		rows := [][]driver.Value{{crossTestRoot, "root"}}
		if !strings.Contains(query, " IN (") {
			rows = append(rows, []driver.Value{"7", "empty"})
		}
		return catalogRows([]string{"k", "label"}, rows...), nil
	}})
	targets.db = sql.OpenDB(&catalogFixtureConnector{query: func(query string) (driver.Rows, error) {
		if strings.Contains(query, `"src"."edges"`) {
			if strings.HasPrefix(query, `SELECT "r","l"`) {
				return catalogRows([]string{"r", "l"}, []driver.Value{crossTestTarget, crossTestRoot}), nil
			}
			return catalogRows([]string{"l", "r"}, []driver.Value{crossTestRoot, crossTestTarget}), nil
		}
		if !strings.Contains(query, `"src"."targets"`) || !strings.Contains(query, "CAST($1 AS uuid)") {
			t.Fatalf("incorrect PostgreSQL source SQL: %s", query)
		}
		if !strings.Contains(query, `"amount"`) {
			return catalogRows([]string{"k"}, []driver.Value{crossTestTarget}), nil
		}
		if strings.Contains(query, `"observed"`) {
			return catalogRows([]string{"k", "amount", "observed", "flag"}, []driver.Value{crossTestTarget, *amount, "2026-11-15T12:00:00.123456Z", true}), nil
		}
		return catalogRows([]string{"k", "amount", "flag"}, []driver.Value{crossTestTarget, *amount, true}), nil
	}})
	t.Cleanup(func() {
		roots.db.Close()
		targets.db.Close()
	})
	junction := &mappedTable{db: targets.db, source: targets.source, namespace: "src", name: "edges",
		catalog: c.SourceTable{Columns: []c.SourceColumn{{Name: "l", DataType: "int64"}, {Name: "r", DataType: "uuid"}}}}
	link := c.Definition{ID: c.NewID(), Kind: c.KindLink, Link: &c.Link{StorageBinding: &c.LinkStorageBinding{Mode: "junction", SourceColumn: "l", TargetColumn: "r"}}}
	physical := &linkPlan{definition: link, sourceTables: []*mappedTable{roots}, targetTables: []*mappedTable{targets}, junction: junction}
	q := c.QuerySpec{Rows: &c.RowQuery{}, Page: c.Page{Limit: 1}}
	for i := 0; i <= hops; i++ {
		table, direction := roots, "in"
		if i%2 == 1 {
			table, direction = targets, "out"
		}
		for _, f := range table.properties {
			f.Mapping.DataSourceID = table.source.ID
		}
		d := c.Definition{ID: table.source.ID, Kind: c.KindSchema, Schema: &c.Schema{StorageBinding: &c.StorageBinding{DataSourceID: table.source.ID, Table: table.name}, Properties: table.properties}}
		id := "n" + strconv.Itoa(i)
		n := c.RowQueryNode{ID: id, Alias: id, SchemaID: d.ID}
		q.Rows.Nodes = append(q.Rows.Nodes, n)
		plan.nodes = append(plan.nodes, rowQueryNode{node: n, current: c.CurrentDefinition{Definition: d}, table: table, decision: c.Decision{Allow: true, ReadFields: []string{"*"}}})
		if i == 0 {
			q.From.SchemaID = d.ID
			continue
		}
		join := c.RowQueryJoin{From: q.Rows.Nodes[i-1].ID, To: id, LinkID: link.ID, Direction: direction}
		if i == hops {
			join.Type = "left"
		}
		q.Rows.Joins = append(q.Rows.Joins, join)
		plan.edges = append(plan.edges, rowQueryEdge{join: join, current: c.CurrentDefinition{Definition: link}, plan: physical})
	}
	if err := plan.finalize(); err != nil {
		t.Fatal(err)
	}
	if !plan.federated || !plan.platformPostgres() {
		t.Fatal("cross-source query must finish on the PostgreSQL platform")
	}
	label, price := "n0."+testFieldCode, "n1."+testFieldPrice
	q.Select = []string{label, price, "n1." + targets.properties[1].ID, "n1." + targets.properties[2].ID}
	q.OrderBy = []c.Order{{Field: price, Direction: "desc"}}
	q.Where = &c.Expression{Op: "and", Args: []c.Expression{{Op: "eq", Field: label, Value: raw("root")}, {Op: "gt", Field: price, Value: raw("1")}}}
	return plan, q
}

func TestPostgresCrossSourceRowSQL(t *testing.T) {
	amount := crossTestAmount
	plan, q := boundedRowPlan(t, &amount, 1)
	p, secret := c.Principal{TenantID: "tenant", Subject: "user"}, strings.Repeat("s", 32)
	first, err := compileCrossSourceRows(t.Context(), plan, p, q, secret)
	if err != nil {
		t.Fatal(err)
	}
	for _, part := range []string{
		`JSON_TABLE(CAST($1 AS jsonb), '$[*]' COLUMNS ("n0_id" bigint PATH '$[0]'`,
		`"n1_id" uuid PATH '$[2]'`, `decimal(22,4) PATH '$[3]'`, `timestamp(6) with time zone PATH '$[4]'`, `boolean PATH '$[5]'`,
		`COLLATE "C" = $2`, `> CAST($3 AS decimal(22,4))`, `DESC NULLS LAST`, `"n1_id" ASC NULLS FIRST LIMIT $4`,
	} {
		if !strings.Contains(first.SQL, part) {
			t.Fatalf("missing %q in %s", part, first.SQL)
		}
	}
	if strings.ContainsAny(first.SQL, "`?") || strings.Contains(first.SQL, "BINARY") || strings.Contains(first.SQL, "MAX_EXECUTION_TIME") || strings.Contains(first.SQL, "CHARACTER SET") {
		t.Fatalf("MySQL dialect in final SQL: %s", first.SQL)
	}
	want := `[["-9007199254740993","root","abcdef12-0000-4000-8000-000000000002","9007199254740993.0010","2026-11-15 12:00:00.123456",true],["7","empty",null,null,null,null]]`
	if len(first.Args) != 4 || strings.TrimSpace(first.Args[0].(string)) != want || !reflect.DeepEqual(first.Args[1:], []any{"root", "1", 2}) {
		t.Fatalf("typed input or argument order: %#v", first.Args)
	}
	q.Page.Cursor, err = signCursor(secret, pageCursor{
		Fingerprint: first.Fingerprint, TenantID: p.TenantID, Subject: p.Subject, SchemaID: q.From.SchemaID,
		Digest: plan.definitions, Authorization: plan.authorization, LastID: "row", Expires: time.Now().Add(time.Minute).Unix(),
		LastValue: raw(rowCursorValues{Keys: []string{crossTestRoot, crossTestTarget}, Sort: raw(amount)}),
	})
	if err != nil {
		t.Fatal(err)
	}
	next, err := compileCrossSourceRows(t.Context(), plan, p, q, secret)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(next.SQL, `"n0_id"=CAST($7 AS bigint) AND "n1_id">CAST($8 AS uuid)`) || !strings.HasSuffix(next.SQL, "LIMIT $9") ||
		len(next.Args) != 9 || !reflect.DeepEqual(next.Args[3:], []any{amount, amount, int64(-9007199254740993), int64(-9007199254740993), crossTestTarget, 2}) {
		t.Fatalf("cursor binding: %s %#v", next.SQL, next.Args)
	}
	amount = "9007199254740993.0011"
	if _, err := compileCrossSourceRows(t.Context(), plan, p, q, secret); err == nil {
		t.Fatal("stale row cursor accepted after a one-unit decimal change")
	}
	amount = crossTestAmount
	plan.driver = "mysql"
	if err := plan.finalize(); err != nil {
		t.Fatal(err)
	}
	if _, err := compileCrossSourceRows(t.Context(), plan, p, q, secret); err == nil {
		t.Fatal("PostgreSQL cursor accepted on MySQL")
	}
	q.Page.Cursor = ""
	mysql, err := compileCrossSourceRows(t.Context(), plan, p, q, secret)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(mysql.SQL, "JSON_TABLE(?,") || !strings.Contains(mysql.SQL, "BINARY `n1_id`") || !strings.Contains(mysql.SQL, "MAX_EXECUTION_TIME(10000)") || !reflect.DeepEqual(first.Args, mysql.Args) {
		t.Fatalf("unexpected MySQL compilation: %s", mysql.SQL)
	}
}

func TestPostgresCrossSourceRowAggregates(t *testing.T) {
	amount := crossTestAmount
	plan, q := boundedRowPlan(t, &amount, 4)
	p, secret := c.Principal{TenantID: "tenant", Subject: "user"}, strings.Repeat("s", 32)
	price := q.Select[1]
	q.Aggregate = &c.AggregateQuery{GroupBy: []string{q.Select[0], q.Select[3]}, Measures: []c.AggregateMeasure{
		{ID: "mPaths", Op: "count"}, {ID: "mRoots", Op: "countDistinct", Field: "n0"}, {ID: "mEnds", Op: "count", Field: "n4"},
		{ID: "mSum", Op: "sum", Field: price}, {ID: "mAvg", Op: "avg", Field: price},
	}}
	q.Select, q.OrderBy = nil, nil
	first, err := compileCrossSourceRows(t.Context(), plan, p, q, secret)
	if err != nil {
		t.Fatal(err)
	}
	for _, part := range []string{
		`COUNT(*),COUNT(DISTINCT "n0_id"),COUNT("n4_id")`, ` AS NUMERIC(65,4))`, ` AS NUMERIC(85,28))),8) AS DECIMAL(65,8))`,
		`COLLATE "C" = $2`, `GROUP BY CAST(`, `ORDER BY 1 ASC NULLS FIRST,2 ASC NULLS FIRST LIMIT ` + strconv.Itoa(c.MaxAggregateGroups+1),
	} {
		if !strings.Contains(first.SQL, part) {
			t.Fatalf("missing %q in %s", part, first.SQL)
		}
	}
	if len(first.Args) != 3 || strings.TrimSpace(first.Args[0].(string)) != `[["-9007199254740993","root","abcdef12-0000-4000-8000-000000000002","9007199254740993.0010",true,"-9007199254740993","abcdef12-0000-4000-8000-000000000002","-9007199254740993"]]` {
		t.Fatalf("four-hop input: %#v", first.Args)
	}
	page, err := pageRowCounts(p, plan, first, secret, c.QueryResult{AggregateRows: make([]c.AggregateRow, 2)})
	if err != nil || page.NextCursor == "" {
		t.Fatalf("missing group cursor: %v", err)
	}
	q.Page.Cursor = page.NextCursor
	next, err := compileCrossSourceRows(t.Context(), plan, p, q, secret)
	if err != nil || next.Offset != 1 {
		t.Fatalf("group continuation: %v, offset %d", err, next.Offset)
	}
	amount = "0.0002"
	if _, err := compileCrossSourceRows(t.Context(), plan, p, q, secret); err == nil {
		t.Fatal("stale group cursor accepted")
	}
}

func TestPostgresCrossSourceRowLimits(t *testing.T) {
	amount := "12345678.123456789012345678901234567890"
	plan, q := boundedRowPlan(t, &amount, 1)
	price := &plan.nodes[1].current.Definition.Schema.Properties[0]
	price.Precision, price.Scale = 38, 30
	compiled, err := compileCrossSourceRows(t.Context(), plan, c.Principal{}, q, "")
	if err != nil || !strings.Contains(compiled.SQL, "decimal(38,30) PATH") || !strings.Contains(compiled.Args[0].(string), amount) {
		t.Fatalf("decimal at scale limit: %v, %s", err, compiled.SQL)
	}
	// Keep SQLSTATE available to the transaction's statement_timeout handler.
	timeout := sql.OpenDB(&catalogFixtureConnector{query: func(string) (driver.Rows, error) {
		return nil, &pgconn.PgError{Code: "57014"}
	}})
	defer timeout.Close()
	if _, _, err := readRowQuery(t.Context(), timeout, plan, compiled); postgresErrorCode(err) != "57014" {
		t.Fatalf("platform cancellation was masked by a source error: %v", err)
	}
	price.Scale++
	_, err = compileCrossSourceRows(t.Context(), plan, c.Principal{}, q, "")
	if api, ok := err.(*apiError); !ok || api.code != "cross_source_decimal_scale" {
		t.Fatalf("expected scale budget rejection, got %v", err)
	}
	for field, want := range map[string]string{"longtext": "text", "text": "text", "uuid": "varchar(36)", "int64": "bigint"} {
		if got, err := crossRowSQLType("postgresql", c.Property{DataType: field}, false); err != nil || got != want {
			t.Fatalf("input type %s: got %s, %v", field, got, err)
		}
	}
}
