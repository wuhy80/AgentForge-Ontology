package data

import (
	"bytes"
	"encoding/json"
	"net/url"
	"slices"
	"testing"

	c "github.com/wuhy80/AgentForge-Ontology/contracts"
)

func TestMySQLManagedRelationReads(t *testing.T) {
	testManagedRelationReads(t, "mysql")
}

func TestPostgreSQLManagedRelationReads(t *testing.T) {
	testManagedRelationReads(t, "postgresql")
}

func testManagedRelationReads(t *testing.T, driver string) {
	query := func(model c.Definition) c.QuerySpec {
		return c.QuerySpec{
			From: c.Source{SchemaID: model.ID}, Select: []string{testFieldCode},
			OrderBy: []c.Order{{Field: testFieldCode, Direction: "asc"}}, Page: c.Page{Limit: 10},
		}
	}
	check := func(t *testing.T, f *managedRelationFixture, q c.QuerySpec, more bool, ids ...string) c.QueryResult {
		t.Helper()
		got := f.query(t, q, 200)
		if len(got.Data) != len(ids) || got.HasMore != more || (got.NextCursor != "") != more {
			t.Fatal("unexpected relation result size or pagination")
		}
		if len(got.Fields) != 1 || got.Fields[0].ID != testFieldCode {
			t.Fatal("unexpected relation projection")
		}
		for i, id := range ids {
			row := got.Data[i]
			if row.ID != id || row.SchemaID != q.From.SchemaID || row.ETag == "" || len(row.Values) != 1 || row.Values[testFieldCode] == nil {
				t.Fatalf("unexpected relation row or field visibility at position %d", i)
			}
		}
		return got
	}
	visible := func(dept string) c.Decision {
		return c.Decision{Allow: true, State: "restricted", ReadFields: []string{testFieldCode},
			RowFilter: &c.Expression{Op: "eq", Field: testFieldDept, Value: raw(dept)}}
	}
	revoked := c.Decision{State: "revoked"}
	rejectCursor := func(t *testing.T, f *managedRelationFixture, q c.QuerySpec) {
		t.Helper()
		var failure c.Error
		f.call(t, "POST", "/data/query", q, 422, &failure)
		if failure.Code != "invalid_cursor" {
			t.Fatal("expected a stale query cursor rejection")
		}
	}
	type factPage struct {
		temporalPage
		ReadableFields []string `json:"readableFields"`
		Code           string   `json:"code"`
	}
	list := func(t *testing.T, f *managedRelationFixture, direction, anchor, params string, status int) factPage {
		t.Helper()
		path := "/data/links/" + f.edge.ID + "/instances?direction=" + direction + "&instanceId=" + anchor + "&" + params
		var page factPage
		f.call(t, "GET", path, nil, status, &page)
		return page
	}

	t.Run("ViaDirectionsAndCursor", func(t *testing.T) {
		f := newManagedRelationFixture(t, driver, nil)
		a, b, x, y, hidden := c.NewID(), c.NewID(), c.NewID(), c.NewID(), c.NewID()
		f.add(t, f.left, a, "A", "left", nil)
		f.add(t, f.left, b, "B", "other", nil)
		f.add(t, f.right, x, "X", "right", nil)
		f.add(t, f.right, y, "Y", "right", "1.000")
		f.add(t, f.right, hidden, "H", "other", nil)
		for _, target := range []string{hidden, y, x} {
			f.connect(t, c.LinkInstance{SourceID: a, TargetID: target})
		}
		f.connect(t, c.LinkInstance{SourceID: b, TargetID: x})
		f.set(t, "instance.read", f.left.ID, visible("left"))
		f.set(t, "instance.query", f.right.ID, visible("right"))
		out := query(f.right)
		out.Via = &c.LinkTraversal{LinkID: f.edge.ID, Direction: "out", InstanceID: a}
		out.Page.Limit = 1
		first := check(t, f, out, true, x)
		next := out
		next.Page.Cursor = first.NextCursor
		last := check(t, f, next, false, y)
		if first.AsOf == "" || last.AsOf != first.AsOf || !bytes.Equal(first.Data[0].Values[testFieldCode], raw("X")) {
			t.Fatal("Via changed the observation time or projected the wrong endpoint")
		}
		in := query(f.left)
		in.Via = &c.LinkTraversal{LinkID: f.edge.ID, Direction: "in", InstanceID: x}
		check(t, f, in, false, a, b)
		invalid := out
		invalid.Select = []string{testFieldDept}
		f.query(t, invalid, 403)
		invalid = out
		invalid.From.SchemaID = f.left.ID
		f.query(t, invalid, 422)
		invalid = out
		invalid.Page.Limit = 101
		f.query(t, invalid, 422)

		origin := visible("left")
		origin.State = "renewed"
		f.set(t, "instance.read", f.left.ID, origin)
		rejectCursor(t, f, next)
		check(t, f, out, true, x)
		f.set(t, "instance.read", f.left.ID, visible("other"))
		f.query(t, out, 404)
		f.set(t, "instance.read", f.left.ID, revoked)
		f.query(t, out, 403)
		f.set(t, "link.query", f.edge.ID, revoked)
		f.query(t, in, 403)
	})

	t.Run("VisibleNeighborsAndCursor", func(t *testing.T) {
		f := newManagedRelationFixture(t, driver, nil)
		a, b, hiddenOnly, empty, denied := c.NewID(), c.NewID(), c.NewID(), c.NewID(), c.NewID()
		x, y, z := c.NewID(), c.NewID(), c.NewID()
		f.add(t, f.left, a, "A", "left", nil)
		f.add(t, f.left, b, "B", "left", nil)
		f.add(t, f.left, hiddenOnly, "C", "left", nil)
		f.add(t, f.left, empty, "D", "left", nil)
		f.add(t, f.left, denied, "E", "hidden", nil)
		const low, high = "900719925474099.101", "900719925474099.102"
		f.add(t, f.right, x, "X", "right", high)
		f.add(t, f.right, y, "Y", "right", low)
		f.add(t, f.right, z, "Z", "hidden", high)
		for _, pair := range [][2]string{{a, x}, {a, y}, {b, y}, {hiddenOnly, z}, {denied, x}} {
			f.connect(t, c.LinkInstance{SourceID: pair[0], TargetID: pair[1]})
		}
		f.set(t, "instance.query", f.left.ID, visible("left"))
		neighbor := visible("right")
		neighbor.ReadFields = []string{testFieldCode, testFieldPrice}
		f.set(t, "instance.query", f.right.ID, neighbor)
		q := query(f.left)
		q.Relation = &c.RelationFilter{LinkID: f.edge.ID, Direction: "out", Operator: "exists", NeighborSchemaID: f.right.ID}
		// Multiple qualifying neighbors must not duplicate the root.
		q.Page.Limit = 1
		first := check(t, f, q, true, a)
		next := q
		next.Page.Cursor = first.NextCursor
		check(t, f, next, false, b)
		neighbor.State = "renewed"
		f.set(t, "instance.query", f.right.ID, neighbor)
		rejectCursor(t, f, next)
		q.Page.Limit = 10
		q.Relation.Operator = "not_exists"
		check(t, f, q, false, hiddenOnly, empty)
		q.Relation.Where = &c.Expression{Op: "eq", Field: testFieldPrice, Value: raw(high)}
		check(t, f, q, false, b, hiddenOnly, empty)
		q.Relation.Operator = "exists"
		check(t, f, q, false, a)
		reverse := query(f.right)
		reverse.Relation = &c.RelationFilter{LinkID: f.edge.ID, Direction: "in", Operator: "exists", NeighborSchemaID: f.left.ID,
			Where: &c.Expression{Op: "eq", Field: testFieldCode, Value: raw("B")}}
		check(t, f, reverse, false, y)
		reverse.Relation.Operator = "not_exists"
		check(t, f, reverse, false, x)

		q.Relation.NeighborSchemaID = f.left.ID
		f.query(t, q, 422)
		q.Relation.NeighborSchemaID = f.right.ID
		f.set(t, "instance.query", f.right.ID, visible("right"))
		f.query(t, q, 403)
		q.Relation.Where = nil
		q.Relation.Operator = "not_exists"
		f.set(t, "instance.query", f.right.ID, revoked)
		f.query(t, q, 403)
		f.set(t, "instance.query", f.right.ID, neighbor)
		f.set(t, "definition.read", f.right.ID, revoked)
		f.query(t, q, 403)
		f.set(t, "definition.read", f.right.ID, c.Decision{Allow: true, State: "restored", ReadFields: []string{"*"}})
		f.set(t, "link.query", f.edge.ID, revoked)
		f.query(t, q, 403)
	})

	t.Run("LinkFactsAndFieldGrants", func(t *testing.T) {
		amount, note := c.NewID(), c.NewID()
		f := newManagedRelationFixture(t, driver, func(link *c.Link) {
			link.Properties = []c.LinkProperty{{ID: amount, Name: "金额", DataType: "decimal"}, {ID: note, Name: "备注", DataType: "string"}}
		})
		a, x, y, hidden := c.NewID(), c.NewID(), c.NewID(), c.NewID()
		f.add(t, f.left, a, "A", "left", nil)
		f.add(t, f.right, x, "X", "right", nil)
		f.add(t, f.right, y, "Y", "right", nil)
		f.add(t, f.right, hidden, "H", "other", nil)
		ids := []string{c.NewID(), c.NewID(), c.NewID()}
		slices.Sort(ids)
		const exact = "9007199254740993.001"
		for i, target := range []string{x, hidden, y} {
			f.connect(t, c.LinkInstance{ID: ids[i], SourceID: a, TargetID: target,
				Values: map[string]json.RawMessage{amount: raw(exact), note: raw("内部")}})
		}
		f.set(t, "instance.query", f.right.ID, visible("right"))
		grant := c.Decision{Allow: true, State: "scoped", LinkPropertyScope: true, ReadFields: []string{amount}}
		f.set(t, "link.query", f.edge.ID, grant)
		checkFact := func(page factPage, id, target string, more bool) {
			t.Helper()
			if len(page.Data) != 1 || !slices.Equal(page.ReadableFields, []string{amount}) || page.HasMore != more || (page.NextCursor != "") != more {
				t.Fatal("unexpected fact pagination or readable fields")
			}
			edge := page.Data[0]
			if edge.ID != id || edge.LinkID != f.edge.ID || edge.SourceID != a || edge.TargetID != target || edge.ETag == "" ||
				len(edge.Values) != 1 || !bytes.Equal(edge.Values[amount], raw(exact)) {
				t.Fatal("unexpected fact identity, endpoints or projected values")
			}
		}
		first := list(t, f, "out", a, "limit=1", 200)
		checkFact(first, ids[0], x, true)
		next := "limit=1&cursor=" + url.QueryEscape(first.NextCursor)
		checkFact(list(t, f, "out", a, next, 200), ids[2], y, false)
		checkFact(list(t, f, "in", x, "limit=1", 200), ids[0], x, false)
		if list(t, f, "in", x, next, 422).Code != "invalid_cursor" {
			t.Fatal("fact cursor was not bound to its direction and anchor")
		}
		list(t, f, "out", a, "limit=101", 422)
		grant.ReadFields = nil
		f.set(t, "link.query", f.edge.ID, grant)
		if list(t, f, "out", a, next, 422).Code != "invalid_cursor" {
			t.Fatal("fact cursor was not bound to Link field grants")
		}
		redacted := list(t, f, "out", a, "limit=10", 200)
		if len(redacted.ReadableFields) != 0 || len(redacted.Data) != 2 || len(redacted.Data[0].Values) != 0 || len(redacted.Data[1].Values) != 0 {
			t.Fatal("empty Link field grant exposed protected values")
		}
		f.set(t, "instance.read", f.left.ID, visible("other"))
		list(t, f, "out", a, "limit=10", 404)
		f.set(t, "link.query", f.edge.ID, revoked)
		list(t, f, "in", x, "limit=10", 403)
	})

	t.Run("TemporalBoundaries", func(t *testing.T) {
		f := newManagedRelationFixture(t, driver, func(link *c.Link) { link.Temporal = true })
		a, old, current := c.NewID(), c.NewID(), c.NewID()
		f.add(t, f.left, a, "A", "left", nil)
		f.add(t, f.right, old, "B", "right", nil)
		f.add(t, f.right, current, "C", "right", nil)
		const (
			start    = "2020-01-01T00:00:00.000000Z"
			before   = "2020-02-01T00:00:00.123455Z"
			boundary = "2020-02-01T00:00:00.123456Z"
			offset   = "2020-02-01T08:00:00.123456+08:00"
		)
		expired := f.connect(t, c.LinkInstance{SourceID: a, TargetID: old, ValidFrom: start, ValidTo: boundary})
		open := f.connect(t, c.LinkInstance{SourceID: a, TargetID: current, ValidFrom: boundary})
		via := query(f.right)
		via.Via = &c.LinkTraversal{LinkID: f.edge.ID, Direction: "out", InstanceID: a}
		rel := query(f.right)
		rel.Relation = &c.RelationFilter{LinkID: f.edge.ID, Direction: "in", NeighborSchemaID: f.left.ID}
		for _, tc := range []struct {
			at, normalized, target, other, edge, from, to string
		}{
			{before, before, old, current, expired, start, boundary},
			{offset, boundary, current, old, open, boundary, ""},
		} {
			via.AsOf, rel.AsOf = tc.at, tc.at
			if check(t, f, via, false, tc.target).AsOf != tc.normalized {
				t.Fatal("Via returned an unexpected observation time")
			}
			rel.Relation.Operator = "exists"
			check(t, f, rel, false, tc.target)
			rel.Relation.Operator = "not_exists"
			check(t, f, rel, false, tc.other)
			page := list(t, f, "out", a, "limit=10&asOf="+url.QueryEscape(tc.at), 200)
			if page.AsOf != tc.normalized || len(page.Data) != 1 || page.Data[0].ID != tc.edge ||
				page.Data[0].TargetID != tc.target || page.Data[0].ValidFrom != tc.from || page.Data[0].ValidTo != tc.to {
				t.Fatal("fact list violated the half-open validity interval")
			}
		}
		intervals := list(t, f, "out", a, "limit=10&allIntervals=true", 200)
		if intervals.AsOf != "" || len(intervals.Data) != 2 || intervals.Data[0].ID == intervals.Data[1].ID {
			t.Fatal("expected both historical and open intervals")
		}
		list(t, f, "out", a, "limit=10&allIntervals=true&asOf="+url.QueryEscape(before), 422)

		// Continue a historical page without resending its time. The expired
		// neighbor must remain visible and a different time must be rejected.
		another := c.NewID()
		f.add(t, f.right, another, "D", "right", nil)
		f.connect(t, c.LinkInstance{SourceID: a, TargetID: another, ValidFrom: start, ValidTo: boundary})
		via.Page.Limit, via.AsOf = 1, before
		first := check(t, f, via, true, old)
		via.Page.Cursor, via.AsOf = first.NextCursor, ""
		if check(t, f, via, false, another).AsOf != before {
			t.Fatal("historical Via cursor did not retain the original time")
		}
		via.AsOf = boundary
		rejectCursor(t, f, via)
		page := list(t, f, "out", a, "limit=1&asOf="+url.QueryEscape(before), 200)
		if !page.HasMore || page.NextCursor == "" || len(page.Data) != 1 {
			t.Fatal("expected a historical fact continuation")
		}
		cursor := "&cursor=" + url.QueryEscape(page.NextCursor)
		last := list(t, f, "out", a, "limit=1&asOf="+url.QueryEscape(before)+cursor, 200)
		if last.AsOf != before || last.HasMore || last.NextCursor != "" || len(last.Data) != 1 || last.Data[0].ID == page.Data[0].ID {
			t.Fatal("unexpected historical fact continuation")
		}
		if list(t, f, "out", a, "limit=1&asOf="+url.QueryEscape(boundary)+cursor, 422).Code != "invalid_cursor" {
			t.Fatal("fact cursor was not bound to the observation time")
		}
	})
}
