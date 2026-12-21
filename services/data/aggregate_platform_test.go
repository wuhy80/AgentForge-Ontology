package data

import (
	"bytes"
	"net/http"
	"strings"
	"testing"
	"time"

	c "github.com/wuhy80/AgentForge-Ontology/contracts"
)

func TestMySQLManagedAggregateReads(t *testing.T) {
	testManagedAggregateReads(t, "mysql")
}

func TestPostgreSQLManagedAggregateReads(t *testing.T) {
	testManagedAggregateReads(t, "postgresql")
}

func testManagedAggregateReads(t *testing.T, driver string) {
	group, amount, units, scope := c.NewID(), c.NewID(), c.NewID(), c.NewID()
	flag, ref, observed, note, body := c.NewID(), c.NewID(), c.NewID(), c.NewID(), c.NewID()
	d := c.Definition{
		ID: c.NewID(), TenantID: c.NewID(), CategoryID: c.NewID(), GroupID: c.NewID(), Kind: c.KindSchema, Name: "统计对象",
		Schema: &c.Schema{Mode: "schema_2_db", StorageLayout: "single", Properties: []c.Property{
			{ID: group, Name: "分组", DataType: "string", Nullable: true},
			{ID: amount, Name: "金额", DataType: "decimal", Precision: 38, Scale: 6, Nullable: true},
			{ID: units, Name: "件数", DataType: "int64", Nullable: true},
			{ID: scope, Name: "范围", DataType: "string", Required: true},
			{ID: flag, Name: "有效", DataType: "boolean", Nullable: true},
			{ID: ref, Name: "引用", DataType: "uuid", Nullable: true},
			{ID: observed, Name: "记录时间", DataType: "timestamp", Nullable: true},
			{ID: note, Name: "备注", DataType: "text", Nullable: true},
			{ID: body, Name: "正文", DataType: "longtext", Nullable: true},
		}},
	}
	dec := c.Decision{Allow: true, State: c.NewID(), ReadFields: []string{group, amount, units, flag, ref, observed, note, body},
		RowFilter: &c.Expression{Op: "eq", Field: scope, Value: raw("可见")}}
	f := newManagedReadFixture(t, driver, d, dec)
	count := c.AggregateMeasure{ID: "mCount", Op: "count"}
	sum := c.AggregateMeasure{ID: "mSum", Op: "sum", Field: amount}
	query := func(measures ...c.AggregateMeasure) c.QuerySpec {
		return c.QuerySpec{From: c.Source{SchemaID: d.ID}, Aggregate: &c.AggregateQuery{Measures: measures}, Page: c.Page{Limit: 1}}
	}
	read := func(t *testing.T, q c.QuerySpec, rows int, more bool) c.QueryResult {
		t.Helper()
		var out c.QueryResult
		f.call(t, http.MethodPost, "/data/query", q, 200, &out)
		if !out.AggregateMode || out.RowMode || len(out.Data) != 0 || len(out.Rows) != 0 || len(out.AggregateRows) != rows ||
			len(out.Fields) != len(q.Aggregate.GroupBy)+len(q.Aggregate.Measures) || out.HasMore != more || (out.NextCursor != "") != more {
			t.Fatal("unexpected aggregate result shape or page boundary")
		}
		for _, field := range out.Fields {
			if !field.ReadOnly || field.Mapping != nil || len(field.Default) != 0 {
				t.Fatal("unsafe aggregate field metadata")
			}
		}
		return out
	}
	check := func(t *testing.T, row c.AggregateRow, want map[string]any) {
		t.Helper()
		if len(row.Values) != len(want) {
			t.Fatal("unexpected aggregate column count")
		}
		for key, value := range want {
			if !bytes.Equal(row.Values[key], raw(value)) {
				t.Fatal("incorrect aggregate value or JSON type")
			}
		}
	}
	reject := func(t *testing.T, q c.QuerySpec, status int, code string) {
		t.Helper()
		var failure struct {
			c.Error
			AggregateRows []c.AggregateRow
		}
		f.call(t, http.MethodPost, "/data/query", q, status, &failure)
		if failure.Code != code || failure.AggregateRows != nil {
			t.Fatalf("expected %s without partial results", code)
		}
	}

	const high = "9007199254740993.123456"
	const firstRef = "00000000-0000-4000-8000-000000000001"
	const lastRef = "00000000-0000-4000-8000-000000000002"
	start := time.Date(2026, 12, 21, 0, 0, 0, 123456000, time.UTC)
	end := start.Add(time.Microsecond)
	for _, fields := range []map[string]any{
		{scope: "可见"},
		{scope: "可见", group: "A", flag: true, amount: high, units: int64(9223372036854775807), ref: lastRef, observed: start},
		{scope: "可见", group: "A", flag: true, amount: "2.000000", units: int64(2), ref: firstRef, observed: end},
		{scope: "可见", group: "A", flag: true, units: int64(2)},
		{scope: "可见", group: "B"},
		{scope: "可见", group: "C", amount: "10.000000"},
		{scope: "可见", group: "C", flag: false, amount: "10.000000"},
		{scope: "可见", group: "a", flag: false, amount: "2.000000"},
		{scope: "隐藏", group: "A", flag: true, amount: high},
	} {
		f.insert(t, d.TenantID, c.NewID(), fields)
	}
	f.insert(t, c.NewID(), c.NewID(), map[string]any{scope: "可见", group: "A", flag: true, amount: high})

	t.Run("group_pages", func(t *testing.T) {
		// Numeric order differs from text order. Both NULL sums and equal
		// non-NULL sums span pages and require the remaining group keys.
		groups := []struct {
			label, active, total any
			rows                 string
		}{
			{nil, nil, nil, "1"},
			{"A", true, "9007199254740995.123456", "3"},
			{"B", nil, nil, "1"},
			{"C", nil, "10.000000", "1"},
			{"C", false, "10.000000", "1"},
			{"a", false, "2.000000", "1"},
		}
		for _, tc := range []struct {
			direction string
			order     []int
		}{
			{"", []int{0, 1, 2, 3, 4, 5}},
			{"asc", []int{0, 2, 5, 3, 4, 1}},
			{"desc", []int{1, 3, 4, 5, 0, 2}},
		} {
			q := query(count, sum)
			q.Aggregate.GroupBy = []string{group, flag}
			if tc.direction != "" {
				q.OrderBy = []c.Order{{Field: sum.ID, Direction: tc.direction}}
			}
			for pos, index := range tc.order {
				page := read(t, q, 1, pos+1 < len(tc.order))
				want := groups[index]
				check(t, page.AggregateRows[0], map[string]any{group: want.label, flag: want.active, count.ID: want.rows, sum.ID: want.total})
				q.Page.Cursor = page.NextCursor
			}
		}
	})

	t.Run("precision_and_extrema", func(t *testing.T) {
		q := query(count, sum,
			c.AggregateMeasure{ID: "mAvg", Op: "avg", Field: amount},
			c.AggregateMeasure{ID: "mIntSum", Op: "sum", Field: units},
			c.AggregateMeasure{ID: "mIntAvg", Op: "avg", Field: units},
			c.AggregateMeasure{ID: "mPresent", Op: "count", Field: amount},
			c.AggregateMeasure{ID: "mDistinct", Op: "countDistinct", Field: units},
		)
		q.Where = &c.Expression{Op: "eq", Field: group, Value: raw("A")}
		want := map[string]any{"mCount": "3", "mSum": "9007199254740995.123456", "mAvg": "4503599627370497.5617280000",
			"mIntSum": "9223372036854775811", "mIntAvg": "3074457345618258603.6667", "mPresent": "2", "mDistinct": "2"}
		for _, pair := range []struct{ field, name, lo, hi string }{
			{amount, "Amount", "2.000000", high}, {units, "Units", "2", "9223372036854775807"},
			{group, "Group", "A", "A"}, {ref, "Ref", firstRef, lastRef},
			{observed, "Time", start.Format(time.RFC3339Nano), end.Format(time.RFC3339Nano)},
		} {
			lo, hi := "mMin"+pair.name, "mMax"+pair.name
			q.Aggregate.Measures = append(q.Aggregate.Measures, c.AggregateMeasure{ID: lo, Op: "min", Field: pair.field}, c.AggregateMeasure{ID: hi, Op: "max", Field: pair.field})
			want[lo], want[hi] = pair.lo, pair.hi
		}
		out := read(t, q, 1, false)
		check(t, out.AggregateRows[0], want)
		for i, scale := range []int{6, 10, 0, 4} {
			if field := out.Fields[i+1]; field.DataType != "decimal" || field.Precision != 65 || field.Scale != scale || !field.Nullable {
				t.Fatal("incorrect aggregate decimal metadata")
			}
		}
		for i, kind := range []string{"decimal", "int64", "string", "uuid", "timestamp"} {
			for _, field := range out.Fields[7+i*2 : 9+i*2] {
				if field.DataType != kind || !field.Nullable {
					t.Fatal("incorrect extremum metadata")
				}
			}
		}
	})

	t.Run("filter_and_empty_input", func(t *testing.T) {
		q := query(count, sum)
		q.Where = &c.Expression{Op: "eq", Field: amount, Value: raw(high)}
		check(t, read(t, q, 1, false).AggregateRows[0], map[string]any{count.ID: "1", sum.ID: high})
		q.Where.Value = raw("9007199254740993.123457")
		check(t, read(t, q, 1, false).AggregateRows[0], map[string]any{count.ID: "0", sum.ID: nil})
		q.Aggregate.GroupBy = []string{group}
		read(t, q, 0, false)
	})

	t.Run("authorization", func(t *testing.T) {
		q := query(count, sum)
		q.Aggregate.GroupBy = []string{group}
		q.Page.Cursor = read(t, q, 1, true).NextCursor
		changed := dec
		changed.State = c.NewID()
		f.setDecision(changed)
		defer f.setDecision(dec)
		reject(t, q, 422, "invalid_cursor")
		q.Page.Cursor = ""
		changed.ReadFields = []string{group}
		f.setDecision(changed)
		reject(t, q, 403, "forbidden_field")
		changed.ReadFields = nil
		f.setDecision(changed)
		q = query(count)
		q.Aggregate.GroupBy = []string{group}
		reject(t, q, 403, "forbidden_field")
		q.Aggregate.GroupBy = nil
		check(t, read(t, q, 1, false).AggregateRows[0], map[string]any{count.ID: "8"})
		q.Where = dec.RowFilter
		reject(t, q, 403, "forbidden_field")
	})

	t.Run("unsupported_types_and_limits", func(t *testing.T) {
		for _, field := range []string{flag, note, body} {
			for _, op := range []string{"min", "max", "sum", "avg"} {
				reject(t, query(c.AggregateMeasure{ID: "m", Op: op, Field: field}), 422, "aggregate_type_unsupported")
			}
		}
		for _, field := range []string{note, body} {
			q := query(count)
			q.Aggregate.GroupBy = []string{field}
			reject(t, q, 422, "aggregate_type_unsupported")
			reject(t, query(c.AggregateMeasure{ID: "m", Op: "countDistinct", Field: field}), 422, "aggregate_type_unsupported")
		}
		q := query(count)
		q.Page.Limit = 101
		reject(t, q, 422, "aggregate_budget")
	})

	t.Run("numeric_range", func(t *testing.T) {
		// Restrict deliberate physical drift to this fixture's disposable table.
		// Valid precision-38 inputs cannot exercise the precision-65 overflow.
		table, column := quote(tableName(d.ID)), quote(columnName(amount))
		alter := "ALTER TABLE " + table + " MODIFY COLUMN " + column + " DECIMAL(65,6) NULL"
		if driver == "postgresql" {
			f.insert(t, d.TenantID, c.NewID(), map[string]any{scope: "可见", group: "非数", amount: "NaN"})
			reject(t, query(sum), 422, "aggregate_numeric_range")
			alter = "ALTER TABLE " + table + " ALTER COLUMN " + column + " TYPE NUMERIC(65,6)"
		}
		if _, err := f.engine.DB().ExecContext(t.Context(), managedReadSQL(alter, driver == "postgresql")); err != nil {
			t.Fatalf("widen isolated aggregate fixture column: %T", err)
		}
		for range 2 {
			f.insert(t, d.TenantID, c.NewID(), map[string]any{scope: "可见", group: "溢出", amount: strings.Repeat("9", 59) + ".999999"})
		}
		for _, op := range []string{"sum", "avg"} {
			q := query(c.AggregateMeasure{ID: "m", Op: op, Field: amount})
			q.Where = &c.Expression{Op: "eq", Field: group, Value: raw("溢出")}
			reject(t, q, 422, "aggregate_numeric_range")
		}
	})
}
