package data

import (
	"bytes"
	"encoding/json"
	"net/url"
	"slices"
	"strconv"
	"testing"

	c "github.com/wuhy80/AgentForge-Ontology/contracts"
)

func TestMySQLManagedLinkOrder(t *testing.T) {
	testManagedLinkOrder(t, "mysql")
}

func TestPostgreSQLManagedLinkOrder(t *testing.T) {
	testManagedLinkOrder(t, "postgresql")
}

type managedOrderTest struct {
	*managedRelationFixture
	t            *testing.T
	base, source string
}

func (f *managedOrderTest) page(params string, status int) c.LinkOrderPage {
	f.t.Helper()
	var out c.LinkOrderPage
	header := f.request(f.t, "GET", f.base+"/order?sourceId="+f.source+params, nil, nil, status, &out)
	if status == 200 && (len(out.ETag) != 64 || header.Get("ETag") != strconv.Quote(out.ETag) || out.HasMore != (out.NextCursor != "")) {
		f.t.Fatal("incorrect order snapshot tag or continuation")
	}
	return out
}

func (f *managedOrderTest) change(method, tag string, input c.LinkOrderChange, status int) c.LinkOrderResult {
	f.t.Helper()
	input.SourceID = f.source
	var headers map[string]string
	if tag != "" {
		headers = map[string]string{"If-Match": strconv.Quote(tag)}
	}
	var out c.LinkOrderResult
	header := f.request(f.t, method, f.base+"/order", input, headers, status, &out)
	if status == 200 && (len(out.ETag) != 64 || header.Get("ETag") != strconv.Quote(out.ETag) ||
		out.Instance.SourceID != f.source || out.Instance.LinkID != f.edge.ID || out.Instance.ID == "" || out.Instance.ETag == "") {
		f.t.Fatal("incorrect order change receipt")
	}
	return out
}

func (f *managedOrderTest) check(tag string, ids ...string) {
	f.t.Helper()
	page := f.page("", 200)
	if !page.Complete || page.HasMore || page.ETag != tag || len(page.Data) != len(ids) {
		f.t.Fatal("unexpected committed order scope")
	}
	for i, member := range page.Data {
		var previous, next string
		if i > 0 {
			previous = ids[i-1]
		}
		if i+1 < len(ids) {
			next = ids[i+1]
		}
		if member.ID != ids[i] || member.PreviousEdgeID != previous || member.NextEdgeID != next {
			f.t.Fatalf("incorrect order or adjacency at position %d", i)
		}
	}
}

func testManagedLinkOrder(t *testing.T, driver string) {
	setup := func(t *testing.T, properties ...c.LinkProperty) *managedOrderTest {
		t.Helper()
		f := newManagedRelationFixture(t, driver, func(link *c.Link) {
			link.Ordered, link.Properties = true, properties
		})
		source := c.NewID()
		f.add(t, f.left, source, "source", "visible", nil)
		return &managedOrderTest{managedRelationFixture: f, t: t, base: "/data/links/" + f.edge.ID, source: source}
	}
	t.Run("MembershipAndPagination", func(t *testing.T) {
		note := c.NewID()
		f := setup(t, c.LinkProperty{ID: note, Name: "备注", DataType: "string"})
		x, y, z := c.NewID(), c.NewID(), c.NewID()
		for i, id := range []string{x, y, z} {
			f.add(t, f.right, id, strconv.Itoa(i), "visible", nil)
		}
		empty := f.page("", 200)
		if !empty.Complete || len(empty.Data) != 0 {
			t.Fatal("expected empty order scope")
		}
		f.change("POST", "", c.LinkOrderChange{TargetID: y}, 428)
		b := f.change("POST", empty.ETag, c.LinkOrderChange{TargetID: y}, 200)
		f.change("POST", empty.ETag, c.LinkOrderChange{TargetID: x}, 412)
		f.change("POST", b.ETag, c.LinkOrderChange{TargetID: y}, 409)
		a := f.change("POST", b.ETag, c.LinkOrderChange{TargetID: x, BeforeID: b.Instance.ID,
			Values: map[string]json.RawMessage{note: raw("保留")}}, 200)
		f.check(a.ETag, a.Instance.ID, b.Instance.ID)
		var tail c.LinkInstance
		f.request(t, "POST", f.base+"/instances", c.LinkWriteRequest{SourceID: f.source, TargetID: z}, nil, 201, &tail)
		first := f.page("&limit=2", 200)
		if !first.HasMore || len(first.Data) != 2 || first.Data[0].TargetID != x || first.Data[1].TargetID != y ||
			first.Data[1].NextEdgeID != tail.ID || !bytes.Equal(first.Data[0].Values[note], raw("保留")) {
			t.Fatal("first page lost order, adjacency or edge values")
		}
		continuation := "&limit=2&cursor=" + url.QueryEscape(first.NextCursor)
		last := f.page(continuation, 200)
		if last.HasMore || last.ETag != first.ETag || len(last.Data) != 1 || last.Data[0].ID != tail.ID || last.Data[0].PreviousEdgeID != b.Instance.ID {
			t.Fatal("incorrect order continuation")
		}
		reverse := f.page("&direction=desc", 200)
		if len(reverse.Data) != 3 || reverse.Data[0].ID != tail.ID || reverse.Data[2].ID != a.Instance.ID {
			t.Fatal("incorrect descending order")
		}
		move := c.LinkOrderChange{EdgeID: a.Instance.ID, AfterID: tail.ID}
		f.change("PUT", "", move, 428)
		var edited c.LinkInstance
		f.request(t, "PUT", f.base+"/instances/"+a.Instance.ID+"/values",
			map[string]any{"values": map[string]string{note: "已修改"}}, map[string]string{"If-Match": strconv.Quote(a.Instance.ETag)}, 200, &edited)
		f.change("PUT", first.ETag, move, 412)
		f.page(continuation, 422)
		current := f.page("&limit=2", 200)
		if current.ETag == first.ETag || edited.ETag == a.Instance.ETag || !current.HasMore {
			t.Fatal("edge revision did not invalidate the order snapshot")
		}
		moved := f.change("PUT", current.ETag, move, 200)
		if moved.Instance.ID != a.Instance.ID || moved.Instance.ETag == edited.ETag || moved.ETag == current.ETag ||
			!bytes.Equal(moved.Instance.Values[note], raw("已修改")) {
			t.Fatal("move lost edge data or failed to rotate tags")
		}
		f.change("PUT", current.ETag, c.LinkOrderChange{EdgeID: tail.ID, BeforeID: b.Instance.ID}, 412)
		f.page("&limit=2&cursor="+url.QueryEscape(current.NextCursor), 422)
		unchanged := f.change("PUT", moved.ETag, move, 200)
		if unchanged.ETag != moved.ETag || unchanged.Instance.ETag != moved.Instance.ETag {
			t.Fatal("no-op move changed tags")
		}
		f.check(moved.ETag, b.Instance.ID, tail.ID, a.Instance.ID)
		f.request(t, "DELETE", f.base+"/instances/"+a.Instance.ID, nil, map[string]string{"If-Match": strconv.Quote(moved.Instance.ETag)}, 204, nil)
		left := f.page("", 200)
		if left.ETag == moved.ETag || len(left.Data) != 2 || left.Data[1].NextEdgeID != "" {
			t.Fatal("deleted membership remained in scope")
		}
		if f.events(t, "link.created") != 3 || f.events(t, "link.updated") != 1 ||
			f.events(t, "link.reordered") != 1 || f.events(t, "link.deleted") != 1 || f.events(t, "") != 6 {
			t.Fatal("order events did not match committed changes")
		}
	})

	t.Run("RebalanceAndScope", func(t *testing.T) {
		f := setup(t)
		other := *f
		other.source = c.NewID()
		f.add(t, f.left, other.source, "other", "visible", nil)
		ids := make([]string, 4)
		for i := range ids {
			ids[i] = c.NewID()
			f.add(t, f.right, ids[i], strconv.Itoa(i), "visible", nil)
		}
		separate := other.change("POST", other.page("", 200).ETag, c.LinkOrderChange{TargetID: ids[0]}, 200)
		a := f.change("POST", f.page("", 200).ETag, c.LinkOrderChange{TargetID: ids[0]}, 200)
		b := f.change("POST", a.ETag, c.LinkOrderChange{TargetID: ids[1]}, 200)
		last := f.change("POST", b.ETag, c.LinkOrderChange{TargetID: ids[2]}, 200)
		f.change("PUT", last.ETag, c.LinkOrderChange{EdgeID: b.Instance.ID, BeforeID: separate.Instance.ID}, 404)

		// Inserting and moving into a dense gap must rebalance this source only.
		table := quote(linkTableName(f.edge.ID))
		dense := func() string {
			t.Helper()
			stmt := managedSQL("UPDATE "+table+" SET order_key=? WHERE tenant_id=? AND source_id=? AND id=?", driver == "postgresql")
			for i, member := range f.page("", 200).Data {
				result, err := f.engine.DB().ExecContext(t.Context(), stmt, i+1, f.left.TenantID, f.source, member.ID)
				if err != nil {
					t.Fatal("could not prepare adjacent order keys")
				}
				if n, err := result.RowsAffected(); err != nil || n != 1 {
					t.Fatal("expected to change exactly one order key")
				}
			}
			return f.page("", 200).ETag
		}
		inserted := f.change("POST", dense(), c.LinkOrderChange{TargetID: ids[3], AfterID: a.Instance.ID}, 200)
		f.check(inserted.ETag, a.Instance.ID, inserted.Instance.ID, b.Instance.ID, last.Instance.ID)
		moved := f.change("PUT", dense(), c.LinkOrderChange{EdgeID: last.Instance.ID, BeforeID: inserted.Instance.ID}, 200)
		f.check(moved.ETag, a.Instance.ID, last.Instance.ID, inserted.Instance.ID, b.Instance.ID)
		other.check(separate.ETag, separate.Instance.ID)
		if f.events(t, "link.created") != 5 || f.events(t, "link.reordered") != 1 || f.events(t, "") != 6 {
			t.Fatal("internal rebalance emitted extra events")
		}
	})

	t.Run("Authorization", func(t *testing.T) {
		note, hidden := c.NewID(), c.NewID()
		f := setup(t, c.LinkProperty{ID: note, Name: "备注", DataType: "string"}, c.LinkProperty{ID: hidden, Name: "金额", DataType: "decimal"})
		f.set(t, "link.query", f.edge.ID, c.Decision{Allow: true, State: "scoped", LinkPropertyScope: true, ReadFields: []string{note}})
		values := map[string]json.RawMessage{note: raw("可见"), hidden: raw("123.45")}
		tag := f.page("", 200).ETag
		var edges []string
		for i, dept := range []string{"visible", "hidden", "visible"} {
			target := c.NewID()
			f.add(t, f.right, target, strconv.Itoa(i), dept, nil)
			added := f.change("POST", tag, c.LinkOrderChange{TargetID: target, Values: values}, 200)
			if len(added.Instance.Values) != 1 || !bytes.Equal(added.Instance.Values[note], values[note]) {
				t.Fatal("insert response ignored Link property permissions")
			}
			tag = added.ETag
			edges = append(edges, added.Instance.ID)
		}
		first := f.page("&limit=1", 200)
		if !first.HasMore || !slices.Equal(first.ReadableFields, []string{note}) || len(first.Data) != 1 || len(first.Data[0].Values) != 1 ||
			!bytes.Equal(first.Data[0].Values[note], values[note]) {
			t.Fatal("order page ignored Link property permissions")
		}
		visible := c.Decision{Allow: true, State: "visible", ReadFields: []string{"*"},
			RowFilter: &c.Expression{Op: "eq", Field: testFieldDept, Value: raw("visible")}}
		full := c.Decision{Allow: true, State: "full", ReadFields: []string{"*"}, WriteFields: []string{"*"}}
		f.set(t, "instance.query", f.right.ID, visible)
		f.page("&limit=1&cursor="+url.QueryEscape(first.NextCursor), 422)
		page := f.page("", 200)
		if page.Complete || len(page.Data) != 2 || page.Data[0].ID != edges[0] || page.Data[1].ID != edges[2] ||
			page.Data[0].NextEdgeID != "" || page.Data[1].PreviousEdgeID != "" {
			t.Fatal("hidden membership was exposed or its gap was collapsed")
		}
		move := c.LinkOrderChange{EdgeID: edges[2], BeforeID: edges[0]}
		f.change("PUT", page.ETag, move, 403)
		f.set(t, "instance.query", f.right.ID, full)
		f.set(t, "instance.read", f.right.ID, visible)
		f.change("PUT", tag, move, 403)
		f.set(t, "instance.read", f.right.ID, full)
		f.set(t, "link.create", f.edge.ID, c.Decision{})
		f.change("PUT", tag, move, 403)
		f.set(t, "link.create", f.edge.ID, full)
		f.set(t, "link.delete", f.edge.ID, c.Decision{})
		f.change("PUT", tag, move, 403)
		f.set(t, "link.delete", f.edge.ID, full)
		f.set(t, "link.create", f.edge.ID, c.Decision{Allow: true, State: "scoped", LinkPropertyScope: true, WriteFields: []string{note}})
		target := c.NewID()
		f.add(t, f.right, target, "extra", "visible", nil)
		f.change("POST", tag, c.LinkOrderChange{TargetID: target, Values: values}, 403)
		f.check(tag, edges...)
		f.set(t, "link.query", f.edge.ID, c.Decision{})
		f.page("", 403)
		f.set(t, "link.query", f.edge.ID, full)
		f.set(t, "instance.read", f.left.ID, c.Decision{})
		f.page("", 403)
		if f.events(t, "") != 3 {
			t.Fatal("denied order changes emitted events")
		}
	})
}
