package data

import (
	"bytes"
	"net/http"
	"slices"
	"testing"
	"time"

	c "github.com/wuhy80/AgentForge-Ontology/contracts"
)

func TestMySQLManagedQueryReads(t *testing.T) {
	testManagedQueryReads(t, "mysql")
}

func TestPostgreSQLManagedQueryReads(t *testing.T) {
	testManagedQueryReads(t, "postgresql")
}

func testManagedQueryReads(t *testing.T, driver string) {
	code, note, body, ref := c.NewID(), c.NewID(), c.NewID(), c.NewID()
	count, amount, active, observed, scope := c.NewID(), c.NewID(), c.NewID(), c.NewID(), c.NewID()
	d := c.Definition{
		ID: c.NewID(), TenantID: c.NewID(), CategoryID: c.NewID(), GroupID: c.NewID(), Kind: c.KindSchema, Name: "记录",
		Schema: &c.Schema{Mode: "schema_2_db", StorageLayout: "single", Properties: []c.Property{
			{ID: code, Name: "编号", DataType: "string", Required: true},
			{ID: note, Name: "备注", DataType: "text", Required: true},
			{ID: body, Name: "正文", DataType: "longtext", Required: true},
			{ID: ref, Name: "引用", DataType: "uuid", Required: true},
			{ID: count, Name: "数量", DataType: "int64", Required: true},
			{ID: amount, Name: "金额", DataType: "decimal", Precision: 18, Scale: 2, Nullable: true},
			{ID: active, Name: "启用", DataType: "boolean", Required: true},
			{ID: observed, Name: "记录时间", DataType: "timestamp", Required: true},
			{ID: scope, Name: "范围", DataType: "string", Required: true},
		}},
	}
	visible := []string{code, note, body, ref, count, amount, active, observed}
	dec := c.Decision{Allow: true, State: c.NewID(), ReadFields: visible,
		RowFilter: &c.Expression{Op: "eq", Field: scope, Value: raw("可见")}}
	f := newManagedReadFixture(t, driver, d, dec)
	detailPath := "/data/schemas/" + d.ID + "/instances/"
	const queryPath = "/data/query"
	const low, high = "9007199254740993.11", "9007199254740993.12"
	instant := time.Date(2026, 12, 21, 0, 0, 0, 123456000, time.UTC)
	// Assign values against sorted random IDs so a lossy comparison cannot
	// accidentally give the correct order by falling back to the ID.
	ids := []string{c.NewID(), c.NewID(), c.NewID(), c.NewID(), c.NewID()}
	slices.Sort(ids)
	labels := []string{"组%_!甲", "组X_!乙", "组%X!丙", "组%_丁", "组戊"}
	amounts := []any{high, nil, low, nil, low}
	fields := func(i int, access string) map[string]any {
		return map[string]any{
			code: labels[i], note: "第一行\n第二行", body: "正文 📚", ref: c.NewID(),
			count: int64(9223372036854775807), amount: amounts[i], active: i%2 == 0,
			observed: instant.Add(-time.Duration(i) * time.Microsecond), scope: access,
		}
	}
	etags := make([]string, len(ids))
	want := make([]map[string]any, len(ids))
	for i, id := range ids {
		values := fields(i, "可见")
		etags[i] = f.insert(t, d.TenantID, id, values)
		// The public wire representation preserves integer and decimal precision.
		want[i] = map[string]any{
			code: labels[i], note: "第一行\n第二行", body: "正文 📚", ref: values[ref],
			count: "9223372036854775807", amount: amounts[i], active: i%2 == 0,
			observed: instant.Add(-time.Duration(i) * time.Microsecond).Format(time.RFC3339Nano),
		}
	}
	hidden, otherTenant, foreign := c.NewID(), c.NewID(), c.NewID()
	f.insert(t, d.TenantID, hidden, fields(0, "不可见"))
	f.insert(t, otherTenant, foreign, fields(0, "可见"))
	f.insert(t, otherTenant, ids[0], fields(1, "可见"))

	checkRow := func(t *testing.T, row c.Instance, i int, projection []string) {
		t.Helper()
		if row.ID != ids[i] || row.SchemaID != d.ID || row.ETag == "" || row.ETag != etags[i] {
			t.Fatalf("unexpected identity or ETag for fixture row %d", i)
		}
		if len(row.Values) != len(projection) {
			t.Fatal("instance has unexpected projected fields")
		}
		for pos, key := range projection {
			if !bytes.Equal(row.Values[key], raw(want[i][key])) {
				t.Fatalf("unexpected JSON value or type at fixture row %d, projection %d", i, pos)
			}
		}
	}
	base := c.QuerySpec{From: c.Source{SchemaID: d.ID}, Select: visible, Page: c.Page{Limit: 10}}
	page := func(t *testing.T, q c.QuerySpec, more bool, expected ...int) string {
		t.Helper()
		var out c.QueryResult
		f.call(t, http.MethodPost, queryPath, q, 200, &out)
		if out.RowMode || out.AggregateMode || len(out.Data) != len(expected) || len(out.Fields) != len(q.Select) {
			t.Fatal("unexpected single-model result shape")
		}
		for i, field := range out.Fields {
			if field.ID != q.Select[i] {
				t.Fatal("result metadata does not match the requested projection")
			}
		}
		for pos, i := range expected {
			checkRow(t, out.Data[pos], i, q.Select)
		}
		if out.HasMore != more || (out.NextCursor != "") != more {
			t.Fatal("page boundary and continuation cursor disagree")
		}
		return out.NextCursor
	}
	rejectQuery := func(t *testing.T, q c.QuerySpec, status int, wantCode string) {
		t.Helper()
		var failure c.Error
		f.call(t, http.MethodPost, queryPath, q, status, &failure)
		if failure.Code != wantCode {
			t.Fatalf("expected query rejection with code %s", wantCode)
		}
	}

	t.Run("detail_and_projection", func(t *testing.T) {
		for _, i := range []int{0, 1} {
			var row c.Instance
			f.call(t, http.MethodGet, detailPath+ids[i], nil, 200, &row)
			checkRow(t, row, i, visible)
		}
		f.call(t, http.MethodGet, detailPath+hidden, nil, 404, nil)
		f.call(t, http.MethodGet, detailPath+foreign, nil, 404, nil)
		page(t, base, false, 0, 1, 2, 3, 4)
	})

	t.Run("predicates", func(t *testing.T) {
		for _, tc := range []struct {
			name, op, field string
			value           any
			rows            []int
		}{
			{"literal_prefix", "startsWith", code, "组%_!", []int{0}},
			{"decimal_equal", "eq", amount, low, []int{2, 4}},
			{"decimal_greater", "gt", amount, low, []int{0}},
			{"timezone_offset", "eq", observed, "2026-12-21T08:00:00.123456+08:00", []int{0}},
			{"microsecond_boundary", "lt", observed, "2026-12-21T00:00:00.123453Z", []int{4}},
			{"boolean", "eq", active, false, []int{1, 3}},
		} {
			t.Run(tc.name, func(t *testing.T) {
				q := base
				q.Select = []string{observed, code}
				q.Where = &c.Expression{Op: tc.op, Field: tc.field, Value: raw(tc.value)}
				page(t, q, false, tc.rows...)
			})
		}
		q := base
		q.Where = &c.Expression{Op: "eq", Field: observed, Value: raw("2026-12-21T00:00:00.1234567Z")}
		rejectQuery(t, q, 422, "invalid_value")
	})

	// One row per page forces continuations within NULLs and equal values,
	// across the NULL boundary, and between adjacent decimals or microseconds.
	for _, tc := range []struct {
		name, field, direction string
		order                  []int
	}{
		{"decimal_asc", amount, "asc", []int{1, 3, 2, 4, 0}},
		{"decimal_desc", amount, "desc", []int{0, 2, 4, 1, 3}},
		{"timestamp_asc", observed, "asc", []int{4, 3, 2, 1, 0}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			q := base
			q.Select = []string{code}
			q.OrderBy = []c.Order{{Field: tc.field, Direction: tc.direction}}
			q.Page.Limit = 1
			for pos, i := range tc.order {
				q.Page.Cursor = page(t, q, pos+1 < len(tc.order), i)
			}
		})
	}

	t.Run("column_permissions", func(t *testing.T) {
		// The row policy can use a field that the caller cannot access.
		q := base
		q.Select = []string{scope}
		rejectQuery(t, q, 403, "forbidden_field")
		q = base
		q.Where = dec.RowFilter
		rejectQuery(t, q, 403, "forbidden_field")
		q = base
		q.OrderBy = []c.Order{{Field: scope, Direction: "asc"}}
		rejectQuery(t, q, 403, "forbidden_field")
	})

	t.Run("revoked_cursor", func(t *testing.T) {
		defer f.setDecision(dec)
		q := base
		q.Select = []string{code}
		q.Page.Limit = 2
		next := q
		next.Page.Cursor = page(t, q, true, 0, 1)
		page(t, next, true, 2, 3)
		narrow := dec
		narrow.ReadFields = []string{code}
		narrow.State = c.NewID()
		f.setDecision(narrow)
		rejectQuery(t, next, 422, "invalid_cursor")
		next.Page.Cursor = page(t, q, true, 0, 1)
		f.setDecision(c.Decision{Allow: false, State: c.NewID()})
		rejectQuery(t, next, 403, "forbidden")
		f.call(t, http.MethodGet, detailPath+ids[0], nil, 403, nil)
	})

	if driver == "postgresql" {
		t.Run("non_finite", func(t *testing.T) {
			bad := fields(0, "可见")
			bad[amount] = "NaN"
			id := c.NewID()
			f.setDecision(dec)
			f.insert(t, d.TenantID, id, bad)
			f.call(t, http.MethodGet, detailPath+id, nil, 422, nil)
			f.call(t, http.MethodPost, queryPath, base, 422, nil)
		})
	}
}
