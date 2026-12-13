package data

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http/httptest"
	"strings"
	"testing"

	c "github.com/wuhy80/AgentForge-Ontology/contracts"
	"github.com/wuhy80/AgentForge-Ontology/libs/platform"
)

func TestMySQLTemporalQueriesSharedAsOf(t *testing.T) {
	f := newTransactionFixture(t)
	first := temporalTestLink(t, f, "N:M")
	second := f.publishTestLink(t, c.Definition{ID: c.NewID(), TenantID: f.p.TenantID, Kind: c.KindLink, Name: "第二段时间关系", Link: &c.Link{Temporal: true, SourceSchemaID: f.second.Definition.ID, TargetSchemaID: f.current.Definition.ID, Cardinality: "N:M", OnDelete: "restrict", StorageBinding: &c.LinkStorageBinding{Mode: "managed"}}})
	root, end, empty := f.create("ROOT"), f.create("END"), f.create("EMPTY")
	seed := f.transaction(c.WriteTransactionRequest{IdempotencyKey: c.NewID(), Operations: []c.TransactionOperation{transactionCreate(f.second.Definition.ID, "past", "PAST"), transactionCreate(f.second.Definition.ID, "current", "CURRENT"), transactionCreate(f.second.Definition.ID, "other", "OTHER")}}, false, 200)
	if !seed.Committed {
		t.Fatalf("seed failed: %+v", seed.Error)
	}
	past, current, other := seed.Results[0].ID, seed.Results[1].ID, seed.Results[2].ID
	edge := func(link c.CurrentDefinition, a, b, from, to string) {
		t.Helper()
		temporalHTTP(t, f, "POST", "/data/links/"+link.Definition.ID+"/instances", c.LinkWriteRequest{SourceID: a, TargetID: b, ValidFrom: from, ValidTo: to}, "", 201)
	}
	edge(first, root.ID, past, "2020-01-01T00:00:00Z", "2021-01-01T00:00:00Z")
	edge(first, root.ID, current, "2021-01-01T00:00:00Z", "")
	edge(first, root.ID, other, "2022-01-01T00:00:00Z", "")
	edge(second, past, end.ID, "2020-01-01T00:00:00Z", "")
	edge(second, current, end.ID, "2022-01-01T00:00:00Z", "")
	edge(first, end.ID, other, "2020-01-01T00:00:00Z", "2021-01-01T00:00:00Z")
	edge(second, other, empty.ID, "2020-01-01T00:00:00Z", "")
	query := func(q c.QuerySpec, want int) c.QueryResult {
		t.Helper()
		response := temporalHTTP(t, f, "POST", "/data/query", q, "", want)
		if want != 200 {
			return c.QueryResult{}
		}
		return mutationDecode[c.QueryResult](t, response)
	}
	via := c.QuerySpec{AsOf: "2020-06-01T00:00:00Z", From: c.Source{SchemaID: f.second.Definition.ID}, Via: &c.LinkTraversal{LinkID: first.Definition.ID, Direction: "out", InstanceID: root.ID}, Select: []string{testFieldCode}, Page: c.Page{Limit: 10}}
	if rows := query(via, 200); len(rows.Data) != 1 || rows.Data[0].ID != past || rows.AsOf != "2020-06-01T00:00:00.000000Z" {
		t.Fatalf("historical via: %+v", rows)
	}
	via.AsOf = "2021-01-01T00:00:00Z"
	if rows := query(via, 200); len(rows.Data) != 1 || rows.Data[0].ID != current {
		t.Fatalf("boundary via: %+v", rows)
	}
	reverse := via
	reverse.From.SchemaID = f.current.Definition.ID
	reverse.Via = &c.LinkTraversal{LinkID: first.Definition.ID, Direction: "in", InstanceID: past}
	if rows := query(reverse, 200); len(rows.Data) != 0 {
		t.Fatal("reverse expired edge remained visible")
	}
	reverse.AsOf = "2020-06-01T00:00:00Z"
	if rows := query(reverse, 200); len(rows.Data) != 1 || rows.Data[0].ID != root.ID {
		t.Fatal("reverse historical edge missing")
	}
	rootWhere := &c.Expression{Op: "eq", Field: testFieldCode, Value: raw("ROOT")}
	related := c.QuerySpec{AsOf: "2021-01-01T00:00:00Z", From: c.Source{SchemaID: f.current.Definition.ID}, Where: rootWhere, Select: []string{testFieldCode}, Relation: &c.RelationFilter{LinkID: first.Definition.ID, Direction: "out", Operator: "exists"}, Page: c.Page{Limit: 10}}
	if rows := query(related, 200); len(rows.Data) != 1 {
		t.Fatal("exists ignored current interval")
	}
	related.AsOf = "2019-01-01T00:00:00Z"
	if rows := query(related, 200); len(rows.Data) != 0 {
		t.Fatal("exists included future interval")
	}
	related.Relation.Operator = "not_exists"
	if rows := query(related, 200); len(rows.Data) != 1 {
		t.Fatal("not_exists ignored future interval")
	}
	rowsQuery := c.QuerySpec{AsOf: "2020-06-01T00:00:00Z", From: c.Source{SchemaID: f.current.Definition.ID}, Rows: &c.RowQuery{Nodes: []c.RowQueryNode{{ID: "n0", SchemaID: f.current.Definition.ID, Alias: "根"}, {ID: "n1", SchemaID: f.second.Definition.ID, Alias: "中间"}, {ID: "n2", SchemaID: f.current.Definition.ID, Alias: "终点"}}, Joins: []c.RowQueryJoin{{From: "n0", To: "n1", LinkID: first.Definition.ID, Direction: "out", Type: ""}, {From: "n1", To: "n2", LinkID: second.Definition.ID, Direction: "out", Type: ""}}}, Where: &c.Expression{Op: "eq", Field: "n0." + testFieldCode, Value: raw("ROOT")}, Select: []string{"n0." + testFieldCode, "n1." + testFieldCode, "n2." + testFieldCode}, Page: c.Page{Limit: 10}}
	if rows := query(rowsQuery, 200); len(rows.Rows) != 1 || rows.Rows[0].Entities[1].InstanceID != past {
		t.Fatalf("two-hop historical rows: %+v", rows.Rows)
	}
	four := rowsQuery
	four.Rows = &c.RowQuery{Nodes: append(append([]c.RowQueryNode(nil), rowsQuery.Rows.Nodes...), c.RowQueryNode{ID: "n3", SchemaID: f.second.Definition.ID, Alias: "第三步"}, c.RowQueryNode{ID: "n4", SchemaID: f.current.Definition.ID, Alias: "第四步"}),
		Joins: append(append([]c.RowQueryJoin(nil), rowsQuery.Rows.Joins...), c.RowQueryJoin{From: "n2", To: "n3", LinkID: first.Definition.ID, Direction: "out"}, c.RowQueryJoin{From: "n3", To: "n4", LinkID: second.Definition.ID, Direction: "out"})}
	four.Select = []string{"n4." + testFieldCode}
	if rows := query(four, 200); len(rows.Rows) != 1 || rows.Rows[0].Entities[4].InstanceID != empty.ID {
		t.Fatalf("four-hop historical result: %+v", rows.Rows)
	}
	four.AsOf = "2021-06-01T00:00:00Z"
	if rows := query(four, 200); len(rows.Rows) != 0 {
		t.Fatal("later-hop expired edge remained in result")
	}
	rowsQuery.AsOf = "2021-06-01T00:00:00Z"
	if rows := query(rowsQuery, 200); len(rows.Rows) != 0 {
		t.Fatal("second-hop future edge included")
	}
	rowsQuery.Rows.Joins[1].Type = "left"
	if rows := query(rowsQuery, 200); len(rows.Rows) != 1 || rows.Rows[0].Entities[1].InstanceID != current || len(rows.Rows[0].Entities) != 2 {
		t.Fatalf("left join dropped root or included future end: %+v", rows.Rows)
	}
	rowsQuery.Rows.Joins[0].Type = "left"
	rowsQuery.AsOf = "2019-01-01T00:00:00Z"
	if rows := query(rowsQuery, 200); len(rows.Rows) != 1 || rows.Rows[0].Entities[0].InstanceID != root.ID || len(rows.Rows[0].Entities) != 1 {
		t.Fatal("all-future left path dropped root")
	}
	rowsQuery.AsOf = "2022-06-01T00:00:00Z"
	rowsQuery.Rows.Joins[0].Type, rowsQuery.Rows.Joins[1].Type = "", ""
	rowsQuery.Select = nil
	rowsQuery.Aggregate = &c.AggregateQuery{Measures: []c.AggregateMeasure{{ID: "mCount", Op: "count"}}}
	if rows := query(rowsQuery, 200); len(rows.AggregateRows) != 1 || string(rows.AggregateRows[0].Values["mCount"]) != `"2"` {
		t.Fatalf("temporal aggregate: %+v", rows.AggregateRows)
	}
	// A cursor reuses the first page's instant when an edge expires between requests.
	via.AsOf = ""
	via.Page.Limit = 1
	frozen := context.WithValue(context.Background(), temporalQueryContextKey{}, "2022-06-01T00:00:00.000000Z")
	page, err := f.core.executeQuery(frozen, f.p, via)
	if err != nil || !page.HasMore {
		t.Fatalf("first page: %+v %v", page, err)
	}
	via.Page.Cursor = page.NextCursor
	after := context.WithValue(context.Background(), temporalQueryContextKey{}, "2019-01-01T00:00:00.000000Z")
	next, err := f.core.executeQuery(after, f.p, via)
	if err != nil || len(next.Data) != 1 || next.Data[0].ID == page.Data[0].ID || next.AsOf != page.AsOf {
		t.Fatalf("pagination changed instant: %+v %v", next, err)
	}
	via.AsOf = "2023-01-01T00:00:00Z"
	query(via, 422)
	// Binding is read-only and preserves 'current at execution', never bind-time now.
	bind := c.QuerySpec{From: c.Source{SchemaID: f.current.Definition.ID}, Where: rootWhere, Select: []string{testFieldCode}, Relation: &c.RelationFilter{LinkID: first.Definition.ID, Direction: "out", Operator: "exists"}, Page: c.Page{Limit: 10}}
	bound, err := f.core.bindQuery(context.Background(), f.p, bind)
	if err != nil || bound.Query.AsOf != "" {
		t.Fatalf("binding froze current: %+v %v", bound, err)
	}
	bind.AsOf = "2020-06-01T08:00:00+08:00"
	bound, err = f.core.bindQuery(context.Background(), f.p, bind)
	if err != nil || bound.Query.AsOf != "2020-06-01T00:00:00.000000Z" {
		t.Fatalf("binding lost historical time: %+v %v", bound, err)
	}
	// An old business time never restores historical authorization.
	f.mu.Lock()
	f.policy["instance.query"] = c.Decision{Allow: true, ReadFields: []string{"*"}, WriteFields: []string{"*"}, State: "filtered", RowFilter: &c.Expression{Op: "eq", Field: testFieldCode, Value: raw("CURRENT")}}
	f.mu.Unlock()
	via.Page.Cursor, via.Page.Limit, via.AsOf = "", 10, "2020-06-01T00:00:00Z"
	if hidden := query(via, 200); len(hidden.Data) != 0 {
		t.Fatal("historical time bypassed current row authority")
	}
	f.mu.Lock()
	delete(f.policy, "instance.query")
	f.policy["link.query"] = c.Decision{Allow: false, State: "revoked"}
	f.mu.Unlock()
	query(via, 403)
}

func TestMySQLTemporalRelationCalculationsUseQueryTime(t *testing.T) {
	f := newTransactionFixture(t)
	link := temporalTestLink(t, f, "N:M")
	root := f.create("ROOT")
	seed := f.transaction(c.WriteTransactionRequest{IdempotencyKey: c.NewID(), Operations: []c.TransactionOperation{transactionCreate(f.second.Definition.ID, "past", "PAST"), transactionCreate(f.second.Definition.ID, "future", "FUTURE")}}, false, 200)
	if !seed.Committed {
		t.Fatal("seed failed")
	}
	for i, dates := range [][2]string{{"2020-01-01T00:00:00Z", "2021-01-01T00:00:00Z"}, {"2021-01-01T00:00:00Z", ""}} {
		temporalHTTP(t, f, "POST", "/data/links/"+link.Definition.ID+"/instances", c.LinkWriteRequest{SourceID: root.ID, TargetID: seed.Results[i].ID, ValidFrom: dates[0], ValidTo: dates[1]}, "", 201)
	}
	field := c.Property{ID: c.NewID(), Name: "历史关联数", DataType: "decimal", Precision: 24, Scale: 0, ReadOnly: true, Nullable: true, Calculation: &c.Calculation{Strategy: "virtual", Expression: c.CalculationExpression{Op: "count", Relation: &c.CalculationRelation{LinkID: link.Definition.ID, NeighborSchemaID: f.second.Definition.ID, Direction: "out"}}}}
	d := cloneMigrationDefinition(f.current.Definition)
	d.Schema.Properties = append(d.Schema.Properties, field)
	current := c.CurrentDefinition{Definition: d, ETag: digest(d), Status: "active"}
	operation := c.NewID()
	for _, step := range []struct {
		path string
		body any
	}{{"prepare", c.PrepareRequest{Definition: d, Digest: current.ETag, PreviousDigest: f.current.ETag, OperationID: operation}}, {"activate", c.ActivateRequest{DefinitionID: d.ID, Digest: current.ETag, OperationID: operation}}} {
		r := httptest.NewRequest("POST", "/internal/publications/"+step.path, bytes.NewReader(mustMutationJSON(t, step.body)))
		r.Header.Set("Authorization", "Bearer "+f.core.cfg.ServiceToken)
		r.Header.Set("X-Tenant-ID", f.p.TenantID)
		if step.path == "activate" {
			f.defs[d.ID] = current
		}
		w := httptest.NewRecorder()
		f.handler.ServeHTTP(w, r)
		if w.Code != 200 {
			t.Fatalf("calculation publish %s: %d %s", step.path, w.Code, w.Body)
		}
	}
	f.current = current
	for _, at := range []string{"2019-01-01T00:00:00Z", "2020-06-01T00:00:00Z", "2021-01-01T00:00:00Z"} {
		q := c.QuerySpec{AsOf: at, From: c.Source{SchemaID: d.ID}, Select: []string{field.ID}, Where: &c.Expression{Op: "eq", Field: testFieldCode, Value: raw("ROOT")}, Page: c.Page{Limit: 10}}
		result, err := f.core.executeQuery(context.Background(), f.p, q)
		want := `"1"`
		if strings.HasPrefix(at, "2019") {
			want = `"0"`
		}
		if err != nil || len(result.Data) != 1 || string(result.Data[0].Values[field.ID]) != want {
			t.Fatalf("rollup %s: %+v %v", at, result, err)
		}
	}
	r := httptest.NewRequest("GET", "/data/schemas/"+d.ID+"/instances/"+root.ID, nil)
	r = r.WithContext(platform.WithPrincipal(r.Context(), f.p))
	w := httptest.NewRecorder()
	f.handler.ServeHTTP(w, r)
	var visible c.Instance
	if w.Code != 200 || json.Unmarshal(w.Body.Bytes(), &visible) != nil || string(visible.Values[field.ID]) != `"1"` {
		t.Fatal("instance detail omitted current relation filter")
	}
}
