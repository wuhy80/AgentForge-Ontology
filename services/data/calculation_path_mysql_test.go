package data

import (
	"bytes"
	"context"
	"fmt"
	"net/http/httptest"
	"strings"
	"testing"

	c "github.com/wuhy80/AgentForge-Ontology/contracts"
	"github.com/wuhy80/AgentForge-Ontology/libs/platform"
)

type calculationPathFixture struct {
	*transactionFixture
	terminal                 c.CurrentDefinition
	first, secondLink, cycle c.CurrentDefinition
	fields                   []c.Property
}

func (f *calculationPathFixture) request(method, path string, body any, internal bool, want int) *httptest.ResponseRecorder {
	f.t.Helper()
	r := httptest.NewRequest(method, path, bytes.NewReader(mustMutationJSON(f.t, body)))
	r = r.WithContext(platform.WithPrincipal(context.Background(), f.p))
	if internal {
		r.Header.Set("Authorization", "Bearer "+f.core.cfg.ServiceToken)
		r.Header.Set("X-Tenant-ID", f.p.TenantID)
	}
	w := httptest.NewRecorder()
	f.handler.ServeHTTP(w, r)
	if w.Code != want {
		f.t.Fatalf("%s %s: got %d want %d: %s", method, path, w.Code, want, w.Body)
	}
	return w
}

func (f *calculationPathFixture) publish(d c.Definition, previous string) c.CurrentDefinition {
	f.t.Helper()
	req := c.PrepareRequest{Definition: d, Digest: digest(d), PreviousDigest: previous, OperationID: c.NewID()}
	f.request("POST", "/internal/publications/prepare", req, true, 200)
	current := c.CurrentDefinition{Definition: d, ETag: req.Digest, Status: "active"}
	f.defs[d.ID] = current
	f.request("POST", "/internal/publications/activate", c.ActivateRequest{DefinitionID: d.ID, Digest: req.Digest, OperationID: req.OperationID}, true, 200)
	return current
}

func newCalculationPathFixture(t *testing.T) *calculationPathFixture {
	t.Helper()
	f := &calculationPathFixture{transactionFixture: newTransactionFixture(t)}
	terminal := cloneMigrationDefinition(f.second.Definition)
	terminal.ID, terminal.Name = c.NewID(), "汇总终点"
	terminal.Schema.Properties[1].Precision = 24
	f.terminal = f.publish(terminal, "")
	t.Cleanup(func() { _, _ = f.engine.DB().Exec("DROP TABLE IF EXISTS " + quote(tableName(terminal.ID))) })
	f.first = f.addLinkDefinition(t, "N:M", "")
	link := func(source, target, name string) c.CurrentDefinition {
		return f.publishTestLink(t, c.Definition{ID: c.NewID(), TenantID: f.p.TenantID, Kind: c.KindLink, Name: name,
			Link: &c.Link{SourceSchemaID: source, TargetSchemaID: target, ForwardName: "下游", ReverseName: "上游", Cardinality: "N:M", OnDelete: "restrict", StorageBinding: &c.LinkStorageBinding{Mode: "managed"}}})
	}
	f.secondLink = link(f.second.Definition.ID, terminal.ID, "第二层")
	f.cycle = link(terminal.ID, terminal.ID, "终点环")
	for i, op := range []string{"count", "sum", "avg", "min", "max", "count", "count", "count"} {
		path := []c.CalculationRelationStep{
			{LinkID: f.first.Definition.ID, Direction: "out", NeighborSchemaID: f.second.Definition.ID},
			{LinkID: f.secondLink.Definition.ID, Direction: "out", NeighborSchemaID: terminal.ID},
		}
		if i == 5 {
			path[0].Where = &c.Expression{Op: "eq", Field: testFieldCode, Value: raw("middle-a")}
			path[1].Where = &c.Expression{Op: "gt", Field: testFieldPrice, Value: raw("1.000")}
		}
		for depth := 2; depth < i-3; depth++ {
			path = append(path, c.CalculationRelationStep{LinkID: f.cycle.Definition.ID, Direction: "out", NeighborSchemaID: terminal.ID})
		}
		field := ""
		if op != "count" {
			field = testFieldPrice
		}
		f.fields = append(f.fields, c.Property{ID: c.NewID(), Name: fmt.Sprintf("路径统计%d", i), DataType: "decimal", Precision: 30, Scale: 3, Nullable: true, ReadOnly: true,
			Calculation: &c.Calculation{Strategy: "virtual", Expression: c.CalculationExpression{Op: op, Relation: &c.CalculationRelation{FieldID: field, Path: path}}}})
	}
	next := cloneMigrationDefinition(f.current.Definition)
	next.Schema.Properties = append(next.Schema.Properties, f.fields...)
	f.current = f.publish(next, f.current.ETag)
	return f
}

func (f *calculationPathFixture) node(schema, code, price, department string) string {
	f.t.Helper()
	values := mutationValues(code)
	values[testFieldDept] = raw(department)
	if price != "" {
		values[testFieldPrice] = raw(price)
	}
	result := f.transaction(c.WriteTransactionRequest{IdempotencyKey: c.NewID(), Operations: []c.TransactionOperation{{SchemaID: schema, Operation: "create", ClientKey: "row", Values: values}}}, false, 200)
	if !result.Committed {
		f.t.Fatalf("seed failed: %+v", result.Error)
	}
	return result.Results[0].ID
}

func (f *calculationPathFixture) edge(link c.CurrentDefinition, source, target string) {
	f.t.Helper()
	f.request("POST", "/data/links/"+link.Definition.ID+"/instances", c.LinkWriteRequest{SourceID: source, TargetID: target}, false, 201)
}

func (f *calculationPathFixture) query(q c.QuerySpec, want int) c.QueryResult {
	f.t.Helper()
	w := f.request("POST", "/data/query", q, false, want)
	if want != 200 {
		return c.QueryResult{}
	}
	return mutationDecode[c.QueryResult](f.t, w)
}

func TestMySQLCalculationPathDistinctRootsPoliciesAndCycles(t *testing.T) {
	f := newCalculationPathFixture(t)
	root, other, empty := f.create("ROOT"), f.create("OTHER"), f.create("EMPTY")
	a := f.node(f.second.Definition.ID, "middle-a", "", "visible")
	b := f.node(f.second.Definition.ID, "middle-b", "", "visible")
	hidden := f.node(f.second.Definition.ID, "middle-hidden", "", "hidden")
	x := f.node(f.terminal.Definition.ID, "X", "9007199254740993.001", "visible")
	y := f.node(f.terminal.Definition.ID, "Y", "0.003", "visible")
	z := f.node(f.terminal.Definition.ID, "Z", "", "visible")
	h := f.node(f.terminal.Definition.ID, "H", "999.999", "hidden")
	for _, edge := range [][2]string{{root.ID, a}, {root.ID, b}, {root.ID, hidden}, {other.ID, b}} {
		f.edge(f.first, edge[0], edge[1])
	}
	for _, edge := range [][2]string{{a, x}, {a, z}, {b, x}, {b, y}, {hidden, h}, {b, h}} {
		f.edge(f.secondLink, edge[0], edge[1])
	}
	for _, edge := range [][2]string{{x, y}, {y, z}, {z, x}} {
		f.edge(f.cycle, edge[0], edge[1])
	}
	base := f.core.cfg.Authorizer
	hideIntermediateCondition := false
	policyState := "initial"
	f.core.cfg.Authorizer = authorizerFunc(func(ctx context.Context, p c.Principal, req c.AuthorizationRequest) (c.Decision, error) {
		d, err := base.Authorize(ctx, p, req)
		if req.Operation == "instance.query" && (req.ResourceID == f.second.Definition.ID || req.ResourceID == f.terminal.Definition.ID) {
			d.RowFilter = &c.Expression{Op: "eq", Field: testFieldDept, Value: raw("visible")}
			d.State = policyState
			if hideIntermediateCondition && req.ResourceID == f.second.Definition.ID {
				d.ReadFields = []string{testFieldPrice}
			}
		}
		return d, err
	})
	f.handler = NewHandler(f.core.cfg)
	check := func(id string, expected []string) {
		t.Helper()
		row := mutationDecode[c.Instance](t, f.request("GET", "/data/schemas/"+f.current.Definition.ID+"/instances/"+id, nil, false, 200))
		for i, want := range expected {
			if string(row.Values[f.fields[i].ID]) != want {
				t.Fatalf("field%d got %s want %s", i, row.Values[f.fields[i].ID], want)
			}
		}
	}
	check(root.ID, []string{`"3.000"`, `"9007199254740993.004"`, `"4503599627370496.502"`, `"0.003"`, `"9007199254740993.001"`, `"1.000"`, `"3.000"`, `"3.000"`})
	check(other.ID, []string{`"2.000"`, `"9007199254740993.004"`, `"4503599627370496.502"`, `"0.003"`, `"9007199254740993.001"`, `"0.000"`, `"2.000"`, `"2.000"`})
	check(empty.ID, []string{`"0.000"`, `null`, `null`, `null`, `null`, `"0.000"`, `"0.000"`, `"0.000"`})
	q := c.QuerySpec{From: c.Source{SchemaID: f.current.Definition.ID}, Select: []string{f.fields[0].ID}, Page: c.Page{Limit: 1}}
	first := f.query(q, 200)
	if !first.HasMore {
		t.Fatal("missing multi-hop continuation")
	}
	f.request("POST", "/data/query/bind", q, false, 200)
	policyState = "changed"
	q.Page.Cursor = first.NextCursor
	f.query(q, 422)
	q.Page.Cursor = ""
	q.Select = []string{f.fields[5].ID}
	hideIntermediateCondition = true
	f.query(q, 403)
	f.request("POST", "/data/query/bind", q, false, 403)
	row := mutationDecode[c.Instance](t, f.request("GET", "/data/schemas/"+f.current.Definition.ID+"/instances/"+root.ID, nil, false, 200))
	if _, found := row.Values[f.fields[5].ID]; found || string(row.Values[f.fields[0].ID]) != `"3.000"` {
		t.Fatal("hidden intermediate input not isolated")
	}
	hideIntermediateCondition = false
	// A changed middle definition also invalidates the cursor, even though the
	// root and terminal definitions have not changed.
	q.Select = []string{f.fields[0].ID}
	first = f.query(q, 200)
	middle := f.defs[f.second.Definition.ID]
	middle.ETag = "changed-middle"
	f.defs[middle.Definition.ID] = middle
	q.Page.Cursor = first.NextCursor
	f.query(q, 422)
}

func TestMySQLCalculationPathBudgetBeforeDeduplication(t *testing.T) {
	f := newCalculationPathFixture(t)
	root := f.create("BUDGET")
	x := f.node(f.terminal.Definition.ID, "only-terminal", "1.000", "visible")
	insert := func(count int) {
		t.Helper()
		rows, firstEdges, lastEdges := []any{}, []any{}, []any{}
		for range count {
			id := c.NewID()
			rows = append(rows, f.p.TenantID, id, c.NewID(), id, "visible")
			firstEdges = append(firstEdges, f.p.TenantID, c.NewID(), root.ID, id, c.NewID())
			lastEdges = append(lastEdges, f.p.TenantID, c.NewID(), id, x, c.NewID())
		}
		marks := strings.TrimSuffix(strings.Repeat("(?,?,?,?,?),", count), ",")
		if _, err := f.engine.DB().Exec("INSERT INTO "+quote(tableName(f.second.Definition.ID))+" (tenant_id,id,etag,"+quote(columnName(testFieldCode))+","+quote(columnName(testFieldDept))+") VALUES "+marks, rows...); err != nil {
			t.Fatal(err)
		}
		for _, edge := range []struct {
			id   string
			args []any
		}{{f.first.Definition.ID, firstEdges}, {f.secondLink.Definition.ID, lastEdges}} {
			if _, err := f.engine.DB().Exec("INSERT INTO "+quote(linkTableName(edge.id))+" (tenant_id,id,source_id,target_id,etag) VALUES "+marks, edge.args...); err != nil {
				t.Fatal(err)
			}
		}
	}
	insert(2048)
	q := c.QuerySpec{From: c.Source{SchemaID: f.current.Definition.ID}, Select: []string{f.fields[0].ID}, Where: &c.Expression{Op: "eq", Field: testFieldCode, Value: raw("BUDGET")}, Page: c.Page{Limit: 1}}
	result := f.query(q, 200)
	if len(result.Data) != 1 || string(result.Data[0].Values[f.fields[0].ID]) != `"1.000"` {
		t.Fatal("duplicate terminal paths were counted repeatedly")
	}
	q.Select = append(q.Select, f.fields[1].ID)
	w := f.request("POST", "/data/query", q, false, 422)
	if !strings.Contains(w.Body.String(), "calculation_relation_budget") {
		t.Fatal("aggregate fields did not share traversal budget")
	}
	q.Select = q.Select[:1]
	insert(1)
	w = f.request("POST", "/data/query", q, false, 422)
	if !strings.Contains(w.Body.String(), "calculation_relation_budget") {
		t.Fatal("deduplication hid over-budget expansion")
	}
}
