package data

import (
	"bytes"
	"encoding/json"
	"slices"
	"testing"

	c "github.com/wuhy80/AgentForge-Ontology/contracts"
)

func TestMySQLManagedRowReads(t *testing.T) {
	testManagedRowReads(t, "mysql")
}

func TestPostgreSQLManagedRowReads(t *testing.T) {
	testManagedRowReads(t, "postgresql")
}

func managedRowSpec(f *managedRelationFixture, direction, joinType string) c.QuerySpec {
	root, target := f.left.ID, f.right.ID
	if direction == "in" {
		root, target = target, root
	}
	return c.QuerySpec{
		From: c.Source{SchemaID: root},
		Rows: &c.RowQuery{
			Nodes: []c.RowQueryNode{{ID: "n0", SchemaID: root, Alias: "起点"}, {ID: "n1", SchemaID: target, Alias: "终点"}},
			Joins: []c.RowQueryJoin{{From: "n0", To: "n1", LinkID: f.edge.ID, Direction: direction, Type: joinType}},
		},
		Select: []string{"n0." + testFieldCode, "n1." + testFieldCode},
		Page:   c.Page{Limit: 10},
	}
}

// Paths list only bound entities. The expected path count also bounds the
// number of requests, even if the server returns a repeating cursor.
func checkManagedRowPaths(t *testing.T, f *managedRelationFixture, q c.QuerySpec, paths [][]string) []c.QueryRow {
	t.Helper()
	seen := map[string]bool{}
	var rows []c.QueryRow
	var asOf string
	for {
		page := f.query(t, q, 200)
		n := min(q.Page.Limit, len(paths)-len(rows))
		more := len(rows)+n < len(paths)
		if !page.RowMode || page.AggregateMode || len(page.Data) != 0 || len(page.AggregateRows) != 0 ||
			len(page.Rows) != n || len(page.Fields) != len(q.Select) || page.HasMore != more || (page.NextCursor != "") != more {
			t.Fatalf("unexpected row result or page boundary at offset %d", len(rows))
		}
		if page.AsOf == "" || asOf != "" && page.AsOf != asOf {
			t.Fatal("row pagination lost the query instant")
		}
		asOf = page.AsOf
		for i, field := range page.Fields {
			if field.ID != q.Select[i] || field.Mapping != nil {
				t.Fatal("row metadata differs from the requested logical projection")
			}
			if field.ID == "n1."+testFieldCode && q.Rows.Joins[0].Type == "left" && (field.Required || !field.Nullable) {
				t.Fatal("LEFT must expose the target code as nullable")
			}
		}
		for _, row := range page.Rows {
			path := paths[len(rows)]
			if row.ID == "" || seen[row.ID] || len(row.Entities) != len(path) || len(row.Values) != len(q.Select) {
				t.Fatalf("unexpected binding or projection at row %d", len(rows))
			}
			seen[row.ID] = true
			for i, id := range path {
				node := q.Rows.Nodes[i]
				if row.Entities[i] != (c.QueryRowEntity{NodeID: node.ID, SchemaID: node.SchemaID, InstanceID: id}) {
					t.Fatalf("wrong entity at row %d, node %d", len(rows), i)
				}
			}
			for _, key := range q.Select {
				if _, ok := row.Values[key]; !ok {
					t.Fatal("missing projected row field")
				}
			}
			rows = append(rows, row)
		}
		if !more {
			return rows
		}
		q.Page.Cursor = page.NextCursor
	}
}

func checkManagedRowValues(t *testing.T, got map[string]json.RawMessage, want map[string]any) {
	t.Helper()
	if len(got) != len(want) {
		t.Fatal("unexpected number of result fields")
	}
	for field, value := range want {
		if !bytes.Equal(got[field], raw(value)) {
			t.Fatalf("incorrect JSON value or type for %s", field)
		}
	}
}

func rejectManagedRows(t *testing.T, f *managedRelationFixture, q c.QuerySpec, status int, code string) {
	t.Helper()
	var out struct {
		c.Error
		c.QueryResult
	}
	f.call(t, "POST", "/data/query", q, status, &out)
	if out.Code != code || out.Rows != nil || out.AggregateRows != nil || out.Data != nil || out.NextCursor != "" {
		t.Fatalf("expected %s without partial results, got %s", code, out.Code)
	}
}

func testManagedRowReads(t *testing.T, driver string) {
	f := newManagedRelationFixture(t, driver, nil)
	const rootCode, targetCode, price = "n0." + testFieldCode, "n1." + testFieldCode, "n1." + testFieldPrice
	const low, high = "900719925474099.991", "900719925474099.992"
	const label, otherLabel = "A%_!'?甲", "AXY!'?乙"

	// Sort random IDs so that the higher price has the smaller key. Two
	// different target identities deliberately have the same business value.
	ids := []string{c.NewID(), c.NewID(), c.NewID(), c.NewID(), c.NewID(), c.NewID(), c.NewID()}
	slices.Sort(ids)
	a, b, hiddenOnly, isolated := ids[0], ids[1], ids[2], ids[3]
	highID, lowID, nullID := ids[4], ids[5], ids[6]
	hiddenRoot, hidden1, hidden2 := c.NewID(), c.NewID(), c.NewID()
	f.add(t, f.left, a, label, "L", nil)
	f.add(t, f.left, b, otherLabel, "L", nil)
	f.add(t, f.left, hiddenOnly, "C", "L", nil)
	f.add(t, f.left, isolated, "D", "L", nil)
	f.add(t, f.left, hiddenRoot, "E", "hidden", nil)
	f.add(t, f.right, highID, "P", "R", high)
	f.add(t, f.right, lowID, "P", "R", low)
	f.add(t, f.right, nullID, "Q", "R", nil)
	f.add(t, f.right, hidden1, "P", "hidden", "1.000")
	f.add(t, f.right, hidden2, "Q", "hidden", "2.000")
	for _, pair := range [][2]string{
		{a, lowID}, {a, highID}, {a, hidden1}, {b, lowID}, {b, nullID},
		{hiddenOnly, hidden1}, {hiddenOnly, hidden2}, {hiddenRoot, highID},
	} {
		f.connect(t, c.LinkInstance{SourceID: pair[0], TargetID: pair[1]})
	}
	// The policy can filter by department without exposing it to the caller.
	grant := func(dept string, fields ...string) c.Decision {
		return c.Decision{Allow: true, State: c.NewID(), ReadFields: fields,
			RowFilter: &c.Expression{Op: "eq", Field: testFieldDept, Value: raw(dept)}}
	}
	leftGrant, rightGrant := grant("L", testFieldCode), grant("R", testFieldCode, testFieldPrice)
	f.set(t, "instance.query", f.left.ID, leftGrant)
	f.set(t, "instance.query", f.right.ID, rightGrant)

	t.Run("inner_filter_projection", func(t *testing.T) {
		q := managedRowSpec(f, "out", "")
		rows := checkManagedRowPaths(t, f, q, [][]string{{a, highID}, {a, lowID}, {b, lowID}, {b, nullID}})
		for _, row := range rows[:2] {
			checkManagedRowValues(t, row.Values, map[string]any{rootCode: label, targetCode: "P"})
		}
		q.Select = []string{price}
		q.Where = &c.Expression{Op: "and", Args: []c.Expression{
			{Op: "startsWith", Field: rootCode, Value: raw("A%_!'?")},
			{Op: "eq", Field: price, Value: raw(low)},
		}}
		rows = checkManagedRowPaths(t, f, q, [][]string{{a, lowID}})
		checkManagedRowValues(t, rows[0].Values, map[string]any{price: low})
	})

	t.Run("reverse_and_two_hops", func(t *testing.T) {
		q := managedRowSpec(f, "in", "")
		q.Page.Limit = 2
		rows := checkManagedRowPaths(t, f, q, [][]string{{highID, a}, {lowID, a}, {lowID, b}, {nullID, b}})
		checkManagedRowValues(t, rows[0].Values, map[string]any{rootCode: "P", targetCode: label})
		q = managedRowSpec(f, "out", "")
		q.Rows.Nodes = append(q.Rows.Nodes, c.RowQueryNode{ID: "n2", Alias: "同伴", SchemaID: f.left.ID})
		q.Rows.Joins = append(q.Rows.Joins, c.RowQueryJoin{From: "n1", To: "n2", Direction: "in", LinkID: f.edge.ID})
		q.Select = []string{rootCode, "n2." + testFieldCode}
		q.Where = &c.Expression{Op: "eq", Field: rootCode, Value: raw(label)}
		q.Page.Limit = 1
		rows = checkManagedRowPaths(t, f, q, [][]string{{a, highID, a}, {a, lowID, a}, {a, lowID, b}})
		checkManagedRowValues(t, rows[2].Values, map[string]any{rootCode: label, q.Select[1]: otherLabel})
	})

	t.Run("left_null_pagination", func(t *testing.T) {
		q := managedRowSpec(f, "out", "left")
		q.Page.Limit = 1
		// The unprojected sort key is NULL for one real target and for
		// two roots without a visible target. Only the latter omit n1.
		q.OrderBy = []c.Order{{Field: price, Direction: "asc"}}
		rows := checkManagedRowPaths(t, f, q, [][]string{{b, nullID}, {hiddenOnly}, {isolated}, {a, lowID}, {b, lowID}, {a, highID}})
		checkManagedRowValues(t, rows[0].Values, map[string]any{rootCode: otherLabel, targetCode: "Q"})
		checkManagedRowValues(t, rows[1].Values, map[string]any{rootCode: "C", targetCode: nil})
		checkManagedRowValues(t, rows[2].Values, map[string]any{rootCode: "D", targetCode: nil})
		q.OrderBy[0].Direction = "desc"
		checkManagedRowPaths(t, f, q, [][]string{{a, highID}, {a, lowID}, {b, lowID}, {b, nullID}, {hiddenOnly}, {isolated}})
		q.Where = &c.Expression{Op: "isNull", Field: targetCode}
		checkManagedRowPaths(t, f, q, [][]string{{hiddenOnly}, {isolated}})
	})

	aggregate := func(joinType string) c.QuerySpec {
		q := managedRowSpec(f, "out", joinType)
		q.Select, q.Page.Limit = nil, 1
		q.Aggregate = &c.AggregateQuery{Measures: []c.AggregateMeasure{
			{ID: "mPaths", Op: "count"}, {ID: "mTargets", Op: "count", Field: "n1"},
			{ID: "mDistinct", Op: "countDistinct", Field: "n1"},
			{ID: "mSum", Op: "sum", Field: price}, {ID: "mAvg", Op: "avg", Field: price},
			{ID: "mMin", Op: "min", Field: price}, {ID: "mMax", Op: "max", Field: price},
		}}
		return q
	}
	t.Run("aggregate_and_group_pages", func(t *testing.T) {
		const sum, avg = "2702159776422299.974", "900719925474099.9913333"
		read := func(q c.QuerySpec, more bool, want map[string]any) string {
			t.Helper()
			page := f.query(t, q, 200)
			if !page.AggregateMode || page.RowMode || len(page.Data) != 0 || len(page.Rows) != 0 ||
				len(page.AggregateRows) != 1 || len(page.Fields) != len(want) || page.HasMore != more || (page.NextCursor != "") != more {
				t.Fatal("unexpected aggregate shape or continuation")
			}
			checkManagedRowValues(t, page.AggregateRows[0].Values, want)
			return page.NextCursor
		}
		read(aggregate(""), false, map[string]any{
			"mPaths": "4", "mTargets": "4", "mDistinct": "3", "mSum": sum, "mAvg": avg, "mMin": low, "mMax": high,
		})
		filtered := aggregate("left")
		filtered.Where = &c.Expression{Op: "eq", Field: rootCode, Value: raw(otherLabel)}
		read(filtered, false, map[string]any{
			"mPaths": "2", "mTargets": "2", "mDistinct": "2", "mSum": low, "mAvg": low + "0000", "mMin": low, "mMax": low,
		})
		q := aggregate("left")
		q.Aggregate.GroupBy = []string{targetCode}
		q.Page.Cursor = read(q, true, map[string]any{
			targetCode: nil, "mPaths": "2", "mTargets": "0", "mDistinct": "0", "mSum": nil, "mAvg": nil, "mMin": nil, "mMax": nil,
		})
		q.Page.Cursor = read(q, true, map[string]any{
			targetCode: "P", "mPaths": "3", "mTargets": "3", "mDistinct": "2", "mSum": sum, "mAvg": avg, "mMin": low, "mMax": high,
		})
		read(q, false, map[string]any{
			targetCode: "Q", "mPaths": "1", "mTargets": "1", "mDistinct": "1", "mSum": nil, "mAvg": nil, "mMin": nil, "mMax": nil,
		})
	})

	t.Run("budget_and_invalid_plan", func(t *testing.T) {
		q := managedRowSpec(f, "out", "")
		q.Page.Limit = 101
		rejectManagedRows(t, f, q, 422, "budget_exceeded")
		q.Page.Limit = 1
		q.Rows.Joins[0].Direction = "in"
		rejectManagedRows(t, f, q, 422, "invalid_link_endpoint")
		q = aggregate("left")
		q.Select = []string{rootCode}
		rejectManagedRows(t, f, q, 422, "unsupported_row_aggregate")
	})

	t.Run("authorization_and_revocation", func(t *testing.T) {
		q := managedRowSpec(f, "out", "left")
		q.Page.Limit = 1
		// Both schemas use the same field IDs. Only n1 has price access.
		rootPrice := q
		rootPrice.Select = []string{"n0." + testFieldPrice}
		rejectManagedRows(t, f, rootPrice, 403, "forbidden_field")
		grouped := aggregate("left")
		grouped.Aggregate.GroupBy = []string{targetCode}
		grouped.Aggregate.Measures = grouped.Aggregate.Measures[:1]
		continuation := func(spec c.QuerySpec) c.QuerySpec {
			t.Helper()
			first := f.query(t, spec, 200)
			if !first.HasMore || first.NextCursor == "" {
				t.Fatal("expected a continuation before changing access")
			}
			spec.Page.Cursor = first.NextCursor
			return spec
		}
		detailNext, groupNext := continuation(q), continuation(grouped)
		f.set(t, "instance.query", f.right.ID, grant("R", testFieldCode))
		t.Cleanup(func() { f.set(t, "instance.query", f.right.ID, rightGrant) })
		// Both plans still use readable fields, but their original decisions changed.
		rejectManagedRows(t, f, detailNext, 422, "invalid_cursor")
		rejectManagedRows(t, f, groupNext, 422, "invalid_cursor")
		for _, field := range []string{price, "n0." + testFieldDept} {
			denied := q
			denied.Select = []string{field}
			rejectManagedRows(t, f, denied, 403, "forbidden_field")
			denied = q
			denied.Where = &c.Expression{Op: "isNull", Field: field}
			rejectManagedRows(t, f, denied, 403, "forbidden_field")
			denied = q
			denied.OrderBy = []c.Order{{Field: field, Direction: "asc"}}
			rejectManagedRows(t, f, denied, 403, "forbidden_field")
		}
		rejectManagedRows(t, f, aggregate("left"), 403, "forbidden_field")
		grouped.Aggregate.GroupBy = []string{price}
		rejectManagedRows(t, f, grouped, 403, "forbidden_field")
		grouped.Aggregate.GroupBy = []string{targetCode}
		f.set(t, "instance.query", f.right.ID, rightGrant)
		allow := c.Decision{Allow: true, State: c.NewID(), ReadFields: []string{"*"}}
		for _, access := range []struct {
			op, id   string
			original c.Decision
		}{
			{"definition.read", f.left.ID, allow}, {"definition.read", f.right.ID, allow}, {"definition.read", f.edge.ID, allow},
			{"instance.query", f.left.ID, leftGrant}, {"instance.query", f.right.ID, rightGrant}, {"link.query", f.edge.ID, allow},
		} {
			next := continuation(q)
			f.set(t, access.op, access.id, c.Decision{})
			rejectManagedRows(t, f, next, 403, "forbidden")
			rejectManagedRows(t, f, grouped, 403, "forbidden")
			f.set(t, access.op, access.id, access.original)
		}
	})

	t.Run("edge_properties", func(t *testing.T) {
		amount, flag, units, note := c.NewID(), c.NewID(), c.NewID(), c.NewID()
		f := newManagedRelationFixture(t, driver, func(link *c.Link) {
			link.Properties = []c.LinkProperty{
				{ID: amount, Name: "金额", DataType: "decimal"}, {ID: flag, Name: "确认", DataType: "boolean"},
				{ID: units, Name: "数量", DataType: "int64"}, {ID: note, Name: "备注", DataType: "string"},
			}
		})
		root, empty := c.NewID(), c.NewID()
		f.add(t, f.left, root, "起点", "L", nil)
		f.add(t, f.left, empty, "无匹配", "L", nil)
		amounts := []string{"9007199254740993.000000000001", "9007199254740993.000000000002"}
		for i, target := range []string{lowID, highID} {
			f.add(t, f.right, target, "目标", "R", nil)
			f.connect(t, c.LinkInstance{SourceID: root, TargetID: target, Values: map[string]json.RawMessage{
				amount: raw(amounts[i]), flag: raw(i == 1), units: raw("9223372036854775807"), note: raw("中文"),
			}})
		}
		q := managedRowSpec(f, "out", "left")
		q.Select = []string{"en1." + amount, "en1." + flag, "en1." + units, "en1." + note}
		q.OrderBy, q.Page.Limit = []c.Order{{Field: q.Select[0], Direction: "asc"}}, 1
		rows := checkManagedRowPaths(t, f, q, [][]string{{empty}, {root, lowID}, {root, highID}})
		for _, field := range q.Select {
			if string(rows[0].Values[field]) != "null" {
				t.Fatal("LEFT exposed an edge value without a bound target")
			}
		}
		for i, row := range rows[1:] {
			checkManagedRowValues(t, row.Values, map[string]any{
				q.Select[0]: amounts[i], q.Select[1]: i == 1, q.Select[2]: "9223372036854775807", q.Select[3]: "中文",
			})
		}
		reverse := managedRowSpec(f, "in", "")
		reverse.Select = q.Select[1:2]
		reverse.Where = &c.Expression{Op: "gt", Field: q.Select[0], Value: raw(amounts[0])}
		checkManagedRowPaths(t, f, reverse, [][]string{{highID, root}})
		f.set(t, "link.query", f.edge.ID, c.Decision{Allow: true, State: c.NewID(), LinkPropertyScope: true, ReadFields: []string{flag}})
		rejectManagedRows(t, f, reverse, 422, "unknown_field")
		rejectManagedRows(t, f, q, 422, "unknown_field")
		reverse.Where = &c.Expression{Op: "eq", Field: q.Select[1], Value: raw(true)}
		checkManagedRowPaths(t, f, reverse, [][]string{{highID, root}})
	})

	t.Run("temporal_boundaries", func(t *testing.T) {
		f := newManagedRelationFixture(t, driver, func(link *c.Link) { link.Temporal = true })
		const before = "2026-12-21T00:00:00.123455Z"
		const start = "2026-12-21T00:00:00.123456Z"
		const boundary = "2026-12-21T00:00:00.123457Z"
		f.add(t, f.left, a, "A", "L", nil)
		f.add(t, f.left, b, "B", "L", nil)
		f.add(t, f.right, lowID, "旧", "R", "1.000")
		f.add(t, f.right, highID, "新", "R", "2.000")
		f.connect(t, c.LinkInstance{SourceID: a, TargetID: lowID, ValidFrom: start, ValidTo: boundary})
		f.connect(t, c.LinkInstance{SourceID: a, TargetID: highID, ValidFrom: boundary})
		f.connect(t, c.LinkInstance{SourceID: b, TargetID: lowID, ValidFrom: start, ValidTo: boundary})
		q := managedRowSpec(f, "out", "")
		q.AsOf = before
		checkManagedRowPaths(t, f, q, nil)
		q.AsOf, q.Page.Limit = start, 1
		first := f.query(t, q, 200)
		if first.AsOf != start || !first.HasMore || first.NextCursor == "" || len(first.Rows) != 1 ||
			len(first.Rows[0].Entities) != 2 || first.Rows[0].Entities[0].InstanceID != a || first.Rows[0].Entities[1].InstanceID != lowID {
			t.Fatal("start of the one-microsecond interval was excluded")
		}
		q.Page.Cursor, q.AsOf = first.NextCursor, boundary
		rejectManagedRows(t, f, q, 422, "invalid_cursor")
		q.AsOf = ""
		checkManagedRowPaths(t, f, q, [][]string{{b, lowID}})
		reverse := managedRowSpec(f, "in", "left")
		reverse.AsOf = boundary
		checkManagedRowPaths(t, f, reverse, [][]string{{highID, a}, {lowID}})
		q = managedRowSpec(f, "out", "left")
		q.AsOf = "2026-12-21T08:00:00.123457+08:00"
		checkManagedRowPaths(t, f, q, [][]string{{a, highID}, {b}})
		q.Select = nil
		q.Aggregate = &c.AggregateQuery{Measures: []c.AggregateMeasure{
			{ID: "mBound", Op: "count", Field: "n1"}, {ID: "mSum", Op: "sum", Field: price},
		}}
		result := f.query(t, q, 200)
		if result.AsOf != boundary || !result.AggregateMode || len(result.AggregateRows) != 1 {
			t.Fatal("aggregate did not use the normalized boundary instant")
		}
		checkManagedRowValues(t, result.AggregateRows[0].Values, map[string]any{"mBound": "1", "mSum": "2.000"})
	})
}
