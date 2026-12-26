package data

import (
	"slices"
	"strconv"
	"strings"
	"testing"

	c "github.com/wuhy80/AgentForge-Ontology/contracts"
)

func verifyCrossSourceRows(t *testing.T, f *mappedIntegrationFixture, models []c.Definition, link c.Definition, owner int, edgeTable, root, first, second string) {
	t.Helper()
	label := "n0." + models[0].Schema.Properties[0].ID
	amount := "n1." + models[1].Schema.Properties[1].ID
	observed := "n1." + models[1].Schema.Properties[2].ID
	flag := "n1." + models[1].Schema.Properties[3].ID
	q := c.QuerySpec{From: c.Source{SchemaID: models[0].ID}, Rows: &c.RowQuery{
		Nodes: []c.RowQueryNode{{ID: "n0", SchemaID: models[0].ID, Alias: "起点"}, {ID: "n1", SchemaID: models[1].ID, Alias: "终点"}},
		Joins: []c.RowQueryJoin{{From: "n0", To: "n1", LinkID: link.ID, Direction: "out"}},
	}, Select: []string{label, amount, observed, flag}, OrderBy: []c.Order{{Field: amount, Direction: "desc"}}, Page: c.Page{Limit: 1}}
	rows := allRowPages(t, f, q)
	if len(rows) != 2 || len(rows[0].Entities) != 2 || len(rows[1].Entities) != 2 || rows[0].Entities[1].InstanceID != first || rows[1].Entities[1].InstanceID != second ||
		string(rows[0].Values[amount]) != `"9007199254740993.0010"` || string(rows[0].Values[observed]) != `"2026-11-15T12:00:00.123456Z"` || string(rows[1].Values[observed]) != "null" ||
		string(rows[0].Values[flag]) != "true" || string(rows[1].Values[flag]) != "false" {
		t.Fatalf("cross-source typed row pages: %+v", rows)
	}
	filtered := q
	filtered.Where = &c.Expression{Op: "and", Args: []c.Expression{{Op: "eq", Field: label, Value: raw("root")}, {Op: "gt", Field: amount, Value: raw("1")}}}
	if rows := allRowPages(t, f, filtered); len(rows) != 1 || rows[0].Entities[1].InstanceID != first {
		t.Fatalf("cross-source conditions: %+v", rows)
	}
	stale := q
	stale.Page.Cursor = f.query(q, 200).NextCursor
	f.exec(owner, "DELETE FROM "+edgeTable+" WHERE tenant=? AND l=? AND r=?", f.tenant, root, second)
	f.query(stale, 422)
	f.exec(owner, "INSERT INTO "+edgeTable+" VALUES (?,?,?)", f.tenant, root, second)

	counts := q
	counts.Select, counts.OrderBy = nil, nil
	counts.Aggregate = &c.AggregateQuery{GroupBy: []string{label}, Measures: []c.AggregateMeasure{
		{ID: "mRows", Op: "count"}, {ID: "mRoots", Op: "countDistinct", Field: "n0"}, {ID: "mSum", Op: "sum", Field: amount},
		{ID: "mAvg", Op: "avg", Field: amount}, {ID: "mMin", Op: "min", Field: amount}, {ID: "mMax", Op: "max", Field: amount},
	}}
	page := f.query(counts, 200)
	if !page.AggregateMode || len(page.AggregateRows) != 1 {
		t.Fatalf("cross-source groups: %+v", page)
	}
	for field, want := range map[string]string{"mRows": `"2"`, "mRoots": `"1"`, "mSum": `"9007199254740993.0012"`, "mAvg": `"4503599627370496.50060000"`, "mMin": `"0.0002"`, "mMax": `"9007199254740993.0010"`} {
		if got := string(page.AggregateRows[0].Values[field]); got != want {
			t.Fatalf("%s = %s, want %s", field, got, want)
		}
	}
	counts.Aggregate.GroupBy = []string{flag}
	page = f.query(counts, 200)
	if len(page.AggregateRows) != 1 || page.NextCursor == "" || string(page.AggregateRows[0].Values[flag]) != "false" {
		t.Fatal("expected the false group first")
	}
	counts.Page.Cursor = page.NextCursor
	page = f.query(counts, 200)
	if len(page.AggregateRows) != 1 || page.HasMore || string(page.AggregateRows[0].Values[flag]) != "true" {
		t.Fatal("missing true group on continuation")
	}
	counts.Page.Cursor = ""
	// Continue the cross-source junction through a same-source nullable FK.
	parent := c.Definition{ID: c.NewID(), TenantID: f.tenant, Kind: c.KindLink, Name: "父对象", Link: &c.Link{
		SourceSchemaID: models[1].ID, TargetSchemaID: models[1].ID, ForwardName: "父项", ReverseName: "子项", Cardinality: "N:1", OnDelete: "restrict",
		StorageBinding: &c.LinkStorageBinding{Mode: "foreign_key", DataSourceID: f.sources[1].ID, ForeignKeySide: "source", ForeignKeyColumn: "parent_id"}}}
	publishRowDefinition(t, f, parent)
	mixed := q
	mixed.Rows = &c.RowQuery{Nodes: append(slices.Clone(q.Rows.Nodes), c.RowQueryNode{ID: "n2", SchemaID: models[1].ID, Alias: "父"}),
		Joins: append(slices.Clone(q.Rows.Joins), c.RowQueryJoin{Type: "left", From: "n1", To: "n2", LinkID: parent.ID, Direction: "out"})}
	paths := allRowPages(t, f, mixed)
	if len(paths) != 2 || len(paths[0].Entities) != 2 || len(paths[1].Entities) != 3 || paths[1].Entities[2].InstanceID != first {
		t.Fatal("nullable same-source FK in a cross-source path")
	}
	hideNeighbors := func(r c.AuthorizationRequest) c.Decision {
		d := f.decision
		if r.Operation == "instance.query" && r.ResourceID == models[1].ID {
			d.RowFilter = &c.Expression{Op: "eq", Field: models[1].Schema.Properties[0].ID, Value: raw("no match")}
		}
		return d
	}
	f.authorize = hideNeighbors
	if hidden := f.query(q, 200); len(hidden.Rows) != 0 {
		t.Fatal("hidden neighbor in INNER join")
	}
	q.Rows.Joins[0].Type = "left"
	if left := f.query(q, 200); len(left.Rows) != 1 || len(left.Rows[0].Entities) != 1 || string(left.Rows[0].Values[amount]) != "null" {
		t.Fatalf("hidden neighbor in LEFT join: %+v", left)
	}
	mixed.Rows.Joins[0].Type = "left"
	if left := allRowPages(t, f, mixed); len(left) != 1 || len(left[0].Entities) != 1 {
		t.Fatal("missing parent of a hidden neighbor must also be null")
	}
	f.authorize = func(r c.AuthorizationRequest) c.Decision {
		d := f.decision
		if r.Operation == "instance.query" && r.ResourceID == models[1].ID {
			d.ReadFields = []string{models[1].Schema.Properties[0].ID}
		}
		return d
	}
	f.query(q, 403)
	f.query(counts, 403)
	checks := 0
	f.authorize = func(r c.AuthorizationRequest) c.Decision {
		d := f.decision
		if r.Operation == "link.query" {
			checks++
			d.Allow = checks == 1
		}
		return d
	}
	f.query(q, 403)
	f.authorize = nil
	// Expand out, in, out, in along the same Link using distinct roles.
	// The repeated visible bindings must survive filtering, paging and counting.
	for i := 2; i <= 4; i++ {
		id := "n" + strconv.Itoa(i)
		direction := "in"
		if i%2 == 1 {
			direction = "out"
		}
		q.Rows.Nodes = append(q.Rows.Nodes, c.RowQueryNode{ID: id, SchemaID: models[i%2].ID, Alias: id})
		q.Rows.Joins = append(q.Rows.Joins, c.RowQueryJoin{From: "n" + strconv.Itoa(i-1), To: id, LinkID: link.ID, Direction: direction})
	}
	if paths := allRowPages(t, f, q); len(paths) != 4 || len(paths[0].Entities) != 5 || paths[0].Entities[4].InstanceID != root {
		t.Fatalf("four-hop cross-source path: %+v", paths)
	}
	// Keep the mixed path above for the budget checks. Compare all INNER and
	// all LEFT over the same roles, including counts of null-extended roles.
	four := q
	four.Rows = &c.RowQuery{Nodes: q.Rows.Nodes, Joins: slices.Clone(q.Rows.Joins)}
	four.Rows.Joins[0].Type = ""
	lastLabel := "n4." + models[0].Schema.Properties[0].ID
	four.Select = append(slices.Clone(q.Select), lastLabel)
	paths = allRowPages(t, f, four)
	if len(paths) != 4 {
		t.Fatalf("four-hop INNER returned %d paths", len(paths))
	}
	targets := []string{first, second}
	for i, path := range paths {
		want := []string{root, targets[i/2], root, targets[i%2], root}
		if len(path.Entities) != len(want) || string(path.Values[lastLabel]) != `"root"` {
			t.Fatalf("four-hop INNER path %d: %+v", i, path)
		}
		for j, id := range want {
			node := four.Rows.Nodes[j]
			if path.Entities[j] != (c.QueryRowEntity{NodeID: node.ID, SchemaID: node.SchemaID, InstanceID: id}) {
				t.Fatalf("four-hop INNER path %d role %s: %+v", i, node.ID, path.Entities[j])
			}
		}
	}
	checkCounts := func(rows, neighbors, ends string) {
		t.Helper()
		spec := c.QuerySpec{From: four.From, Rows: four.Rows, Page: four.Page, Aggregate: &c.AggregateQuery{
			GroupBy: []string{label}, Measures: []c.AggregateMeasure{
				{ID: "mRows", Op: "count"}, {ID: "mNeighbors", Op: "countDistinct", Field: "n3"}, {ID: "mEnds", Op: "count", Field: "n4"},
			}}}
		page := f.query(spec, 200)
		if !page.AggregateMode || page.HasMore || len(page.AggregateRows) != 1 {
			t.Fatalf("four-hop groups: %+v", page)
		}
		values := page.AggregateRows[0].Values
		if string(values[label]) != `"root"` || string(values["mRows"]) != rows || string(values["mNeighbors"]) != neighbors || string(values["mEnds"]) != ends {
			t.Fatalf("four-hop group counts: %+v", page.AggregateRows)
		}
	}
	checkCounts(`"4"`, `"2"`, `"4"`)
	for i := range four.Rows.Joins {
		four.Rows.Joins[i].Type = "left"
	}
	f.authorize = hideNeighbors
	if left := allRowPages(t, f, four); len(left) != 1 || len(left[0].Entities) != 1 || left[0].Entities[0].InstanceID != root || string(left[0].Values[lastLabel]) != "null" {
		t.Fatalf("four-hop LEFT with hidden neighbors: %+v", left)
	}
	checkCounts(`"1"`, `"0"`, `"0"`)
	f.authorize = nil

	if root == "-9007199254740993" && first == "9007199254740993" {
		// With 32 targets the out/in/out expansion has 1,024 tuples before LIMIT 1.
		rightTable := f.qualified(1, models[1].Schema.StorageBinding.Table)
		for i := 1; i <= 30; i++ {
			f.exec(1, "INSERT INTO "+rightTable+" (tenant,id,label) VALUES (?,?,'fanout')", f.tenant, i)
			f.exec(owner, "INSERT INTO "+edgeTable+" VALUES (?,?,?)", f.tenant, root, i)
		}
		response := f.request("POST", "/data/query", q, false)
		if response.Code != 422 || !strings.Contains(response.Body.String(), "cross_source_row_budget") {
			t.Fatalf("expected intermediate path budget rejection, got %d", response.Code)
		}
		f.exec(owner, "DELETE FROM "+edgeTable+" WHERE tenant=? AND r BETWEEN 1 AND 30", f.tenant)
		f.exec(1, "DELETE FROM "+rightTable+" WHERE tenant=? AND id BETWEEN 1 AND 30", f.tenant)
		// An empty INNER input must remain empty even if an unrestricted root
		// scan would exceed the limit. LEFT must reject that same full scan.
		leftTable := f.qualified(0, models[0].Schema.StorageBinding.Table)
		args := make([]any, 0, 2*crossSourceLinkKeyLimit)
		for i := range crossSourceLinkKeyLimit {
			args = append(args, f.tenant, i)
		}
		f.exec(0, "INSERT INTO "+leftTable+" (tenant,id,label) VALUES "+strings.TrimSuffix(strings.Repeat("(?,?,'extra'),", crossSourceLinkKeyLimit), ","), args...)
		f.exec(owner, "DELETE FROM "+edgeTable+" WHERE tenant=?", f.tenant)
		empty := q
		empty.Rows = &c.RowQuery{Nodes: q.Rows.Nodes[:2], Joins: slices.Clone(q.Rows.Joins[:1])}
		empty.Rows.Joins[0].Type = ""
		if page := f.query(empty, 200); len(page.Rows) != 0 || page.HasMore {
			t.Fatal("empty cross-source edge set returned rows")
		}
		empty.Rows.Joins[0].Type = "left"
		response = f.request("POST", "/data/query", empty, false)
		if response.Code != 422 || !strings.Contains(response.Body.String(), "cross_source_row_budget") {
			t.Fatalf("expected LEFT root budget rejection, got %d", response.Code)
		}
		f.exec(0, "DELETE FROM "+leftTable+" WHERE tenant=? AND id>=0", f.tenant)
		f.exec(owner, "INSERT INTO "+edgeTable+" VALUES (?,?,?),(?,?,?)", f.tenant, root, first, f.tenant, root, second)
	}
}
