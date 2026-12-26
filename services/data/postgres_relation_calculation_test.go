package data

import (
	"context"
	"testing"

	c "github.com/wuhy80/AgentForge-Ontology/contracts"
)

// The general relation fixture uses a different isolated database. Reuse its
// table, gate and HTTP helpers with the managed PostgreSQL test engine.
func newPGCalculationFixture(t *testing.T, configure func(*managedRelationFixture)) *managedRelationFixture {
	t.Helper()
	engine := isolatedPlatformTestEngine(t, "postgresql", "DATA_POSTGRES_MANAGED_TEST_DSN")
	f := &managedRelationFixture{
		managedReadFixture: &managedReadFixture{engine: engine},
		left:               testDefinition(),
		right:              testDefinition(),
		edge:               pgDDLTestLink("N:M"),
		grants:             map[[2]string]c.Decision{},
	}
	f.left.ID, f.right.ID, f.left.TenantID = c.NewID(), c.NewID(), c.NewID()
	f.edge.TenantID, f.right.TenantID = f.left.TenantID, f.left.TenantID
	f.edge.Link.SourceSchemaID, f.edge.Link.TargetSchemaID = f.left.ID, f.right.ID
	f.edge.Name, f.right.Name = "关联", "明细"
	configure(f)
	f.d = f.left
	createManagedReadTable(t, engine, f.left)
	createManagedReadTable(t, engine, f.right)
	f.createLink(t, f.edge)
	h, principal := managedReceiptWorker(t, f)
	h.cfg.CursorSecret, h.cfg.ServiceToken = c.NewID(), c.NewID()
	h.cfg.Authorizer = authorizerFunc(func(_ context.Context, p c.Principal, req c.AuthorizationRequest) (c.Decision, error) {
		if p.TenantID != principal.TenantID || p.Subject != principal.Subject {
			return c.Decision{}, nil
		}
		f.mu.RLock()
		defer f.mu.RUnlock()
		if grant, ok := f.grants[[2]string{req.Operation, req.ResourceID}]; ok {
			return grant, nil
		}
		return c.Decision{Allow: true, ReadFields: []string{"*"}, State: "initial"}, nil
	})
	f.app = NewHandler(h.cfg)
	return f
}

func pgCalculationField(f *managedRelationFixture, op string) c.Property {
	ref := &c.CalculationRelation{LinkID: f.edge.ID, Direction: "out", NeighborSchemaID: f.right.ID}
	if op != "count" {
		ref.FieldID = testFieldPrice
	}
	return c.Property{ID: c.NewID(), Name: "统计" + op, DataType: "decimal", Precision: 30, Scale: 3, Nullable: true, ReadOnly: true,
		Calculation: &c.Calculation{Strategy: "virtual", Expression: c.CalculationExpression{Op: op, Relation: ref}}}
}

func rejectPGCalculation(t *testing.T, f *managedRelationFixture, method, path string, body any, status int, code string) {
	t.Helper()
	var failure c.Error
	f.call(t, method, path, body, status, &failure)
	if failure.Code != code {
		t.Fatalf("%s %s: got %q, want %q", method, path, failure.Code, code)
	}
}

func TestPostgreSQLRelationCalculationReads(t *testing.T) {
	const low, high = "900719925474099.101", "900719925474099.102"
	var ids []string
	f := newPGCalculationFixture(t, func(f *managedRelationFixture) {
		for _, op := range []string{"count", "sum", "avg", "min", "max", "sum"} {
			field := pgCalculationField(f, op)
			if len(ids) == 5 {
				field.Name = "筛选合计"
				field.Calculation.Expression.Relation.Where = &c.Expression{Op: "and", Args: []c.Expression{
					{Op: "in", Field: testFieldCode, Value: raw([]string{"x", "y"})},
					{Op: "gt", Field: testFieldPrice, Value: raw(low)},
				}}
			}
			ids = append(ids, field.ID)
			f.left.Schema.Properties = append(f.left.Schema.Properties, field)
		}
	})
	root, empty, onlyNull, denied := c.NewID(), c.NewID(), c.NewID(), c.NewID()
	f.add(t, f.left, root, "A", "open", nil)
	f.add(t, f.left, empty, "B", "open", nil)
	f.add(t, f.left, onlyNull, "C", "open", nil)
	f.add(t, f.left, denied, "D", "closed", nil)
	x, y, missing, hidden := c.NewID(), c.NewID(), c.NewID(), c.NewID()
	f.add(t, f.right, x, "x", "open", low)
	f.add(t, f.right, y, "y", "open", high)
	f.add(t, f.right, missing, "z", "open", nil)
	f.add(t, f.right, hidden, "hidden", "closed", "NaN")
	for _, target := range []string{x, y, missing, hidden} {
		f.connect(t, c.LinkInstance{SourceID: root, TargetID: target})
	}
	f.connect(t, c.LinkInstance{SourceID: onlyNull, TargetID: missing})

	// Reuse root and neighbor IDs across tenants to test both the anchor
	// restriction and the tenant key in the join.
	other := &managedRelationFixture{managedReadFixture: f.managedReadFixture, left: f.left, right: f.right, edge: f.edge}
	other.left.TenantID = c.NewID()
	other.right.TenantID, other.edge.TenantID = other.left.TenantID, other.left.TenantID
	other.add(t, other.left, root, "A", "open", nil)
	other.add(t, other.right, x, "x", "open", "NaN")
	foreign := c.NewID()
	other.add(t, other.right, foreign, "other", "open", "42.000")
	other.connect(t, c.LinkInstance{SourceID: root, TargetID: foreign})

	scope := c.Decision{Allow: true, State: "visible", ReadFields: []string{"*"},
		RowFilter: &c.Expression{Op: "eq", Field: testFieldDept, Value: raw("open")}}
	f.set(t, "instance.query", f.left.ID, scope)
	f.set(t, "instance.read", f.left.ID, scope)
	scope.ReadFields = []string{testFieldCode, testFieldPrice}
	f.set(t, "instance.query", f.right.ID, scope)
	check := func(row c.Instance, id string, want ...string) {
		t.Helper()
		if row.ID != id || len(want) != len(ids) {
			t.Fatal("wrong root or number of results")
		}
		for i, value := range want {
			if string(row.Values[ids[i]]) != value {
				t.Fatalf("statistic %d: got %s, want %s", i, row.Values[ids[i]], value)
			}
		}
	}
	want := []string{`"3.000"`, `"1801439850948198.203"`, `"900719925474099.102"`, string(raw(low)), string(raw(high)), string(raw(high))}
	path := "/data/schemas/" + f.left.ID + "/instances/"
	var detail c.Instance
	f.call(t, "GET", path+root, nil, 200, &detail)
	check(detail, root, want...)
	rejectPGCalculation(t, f, "GET", path+denied, nil, 404, "not_found")
	q := c.QuerySpec{From: c.Source{SchemaID: f.left.ID}, Select: ids, Page: c.Page{Limit: 10},
		OrderBy: []c.Order{{Field: testFieldCode, Direction: "asc"}}}
	var bound c.QueryBinding
	f.call(t, "POST", "/data/query/bind", q, 200, &bound)
	result := f.query(t, bound.Query, 200)
	if len(result.Data) != 3 || result.HasMore || len(result.Fields) != len(ids) || len(result.Data[0].Values) != len(ids) {
		t.Fatal("unexpected root visibility or projection")
	}
	check(result.Data[0], root, want...)
	check(result.Data[1], empty, `"0.000"`, "null", "null", "null", "null", "null")
	check(result.Data[2], onlyNull, `"1.000"`, "null", "null", "null", "null", "null")
}

func TestPostgreSQLRelationCalculationPermissionsAndGates(t *testing.T) {
	var count, sum c.Property
	f := newPGCalculationFixture(t, func(f *managedRelationFixture) {
		count, sum = pgCalculationField(f, "count"), pgCalculationField(f, "sum")
		sum.Calculation.Expression.Relation.Where = &c.Expression{Op: "eq", Field: testFieldCode, Value: raw("x")}
		f.left.Schema.Properties = append(f.left.Schema.Properties, count, sum)
	})
	root, target := c.NewID(), c.NewID()
	f.add(t, f.left, root, "a", "D", nil)
	f.add(t, f.right, target, "x", "D", "7.125")
	f.connect(t, c.LinkInstance{SourceID: root, TargetID: target})
	path := "/data/schemas/" + f.left.ID + "/instances/" + root
	q := c.QuerySpec{From: c.Source{SchemaID: f.left.ID}, Select: []string{sum.ID}, Page: c.Page{Limit: 1}}
	full := c.Decision{Allow: true, ReadFields: []string{"*"}, State: "initial"}
	only := func(id string) c.Decision {
		return c.Decision{Allow: true, ReadFields: []string{id}, State: "restricted"}
	}
	for _, tc := range []struct {
		name, operation, resource, code string
		decision                        c.Decision
		keepCount                       bool
	}{
		{"Input", "instance.query", f.right.ID, "forbidden_field", only(testFieldCode), true},
		{"Condition", "instance.query", f.right.ID, "forbidden_field", only(testFieldPrice), true},
		{"Neighbor", "instance.query", f.right.ID, "forbidden", c.Decision{}, false},
		{"NeighborDefinition", "definition.read", f.right.ID, "forbidden", c.Decision{}, false},
		{"RootDefinition", "definition.read", f.left.ID, "forbidden", c.Decision{}, false},
		{"LinkDefinition", "definition.read", f.edge.ID, "forbidden", c.Decision{}, false},
		{"Link", "link.query", f.edge.ID, "forbidden", c.Decision{}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f.set(t, tc.operation, tc.resource, tc.decision)
			defer f.set(t, tc.operation, tc.resource, full)
			for _, route := range []string{"/data/query/bind", "/data/query"} {
				rejectPGCalculation(t, f, "POST", route, q, 403, tc.code)
			}
			var detail c.Instance
			f.call(t, "GET", path, nil, 200, &detail)
			if _, present := detail.Values[sum.ID]; present || string(detail.Values[testFieldCode]) != `"a"` {
				t.Fatal("implicit read exposed the sum or omitted an unrelated field")
			}
			value, present := detail.Values[count.ID]
			if present != tc.keepCount || present && string(value) != `"1.000"` {
				t.Fatal("incorrect visibility of independent count")
			}
		})
	}
	f.set(t, "instance.query", f.left.ID, only(count.ID))
	rejectPGCalculation(t, f, "POST", "/data/query", q, 403, "forbidden_field")
	f.set(t, "instance.query", f.left.ID, full)
	f.set(t, "instance.read", f.left.ID, only(count.ID))
	var restricted c.Instance
	f.call(t, "GET", path, nil, 200, &restricted)
	if len(restricted.Values) != 1 || string(restricted.Values[count.ID]) != `"1.000"` {
		t.Fatal("detail ignored the root field grant")
	}
	f.set(t, "instance.read", f.left.ID, full)
	badPolicy := full
	badPolicy.RowFilter = &c.Expression{Op: "eq", Field: testFieldDept, Value: raw("D")}
	f.set(t, "link.query", f.edge.ID, badPolicy)
	rejectPGCalculation(t, f, "GET", path, nil, 422, "unsupported_link_policy")
	f.set(t, "link.query", f.edge.ID, full)

	setGate := func(d c.Definition, status, etag string) {
		t.Helper()
		const sql = "UPDATE af_data_gates SET status=$1,digest=$2 WHERE tenant_id=$3 AND definition_id=$4"
		result, err := f.engine.DB().ExecContext(t.Context(), sql, status, etag, d.TenantID, d.ID)
		if err != nil {
			t.Fatalf("set gate: %T", err)
		}
		if n, err := result.RowsAffected(); err != nil || n != 1 {
			t.Fatalf("expected one changed gate, got %d (%T)", n, err)
		}
	}
	for _, d := range []c.Definition{f.left, f.right, f.edge} {
		setGate(d, "lifecycle_paused", digest(d))
		// Logical binding takes no storage locks. Both reads require every gate.
		f.call(t, "POST", "/data/query/bind", q, 200, nil)
		rejectPGCalculation(t, f, "GET", path, nil, 409, "mapping_unavailable")
		rejectPGCalculation(t, f, "POST", "/data/query", q, 409, "mapping_unavailable")
		setGate(d, "ready", digest(c.NewID()))
		rejectPGCalculation(t, f, "POST", "/data/query", q, 409, "mapping_unavailable")
		setGate(d, "ready", digest(d))
	}
	if page := f.query(t, q, 200); len(page.Data) != 1 || string(page.Data[0].Values[sum.ID]) != `"7.125"` {
		t.Fatal("restored gates did not admit the authorized sum")
	}

	// A policy change between planning and delivery invalidates the entire page.
	h, _ := managedReceiptWorker(t, f)
	linkChecks := 0
	h.cfg.Authorizer = authorizerFunc(func(_ context.Context, _ c.Principal, req c.AuthorizationRequest) (c.Decision, error) {
		d := full
		if req.Operation == "link.query" && req.ResourceID == f.edge.ID {
			linkChecks++
			if linkChecks > 1 {
				d.State = "changed"
			}
		}
		return d, nil
	})
	f.app = NewHandler(h.cfg)
	rejectPGCalculation(t, f, "POST", "/data/query", q, 409, "authorization_changed")
}

func TestPostgreSQLRelationCalculationReverseTemporalCursor(t *testing.T) {
	units := c.NewID()
	var total c.Property
	f := newPGCalculationFixture(t, func(f *managedRelationFixture) {
		f.edge.Link.Temporal = true
		f.left.Schema.Properties = append(f.left.Schema.Properties, c.Property{ID: units, Name: "数量", DataType: "int64", Nullable: true})
		total = pgCalculationField(f, "sum")
		ref := total.Calculation.Expression.Relation
		ref.Direction, ref.NeighborSchemaID, ref.FieldID = "in", f.left.ID, units
		ref.Where = &c.Expression{Op: "gt", Field: units, Value: raw("0")}
		f.right.Schema.Properties = append(f.right.Schema.Properties, total)
	})
	const start = "2020-01-01T00:00:00.000000Z"
	const before = "2020-02-01T00:00:00.123455Z"
	const boundary = "2020-02-01T00:00:00.123456Z"
	old, current := c.NewID(), c.NewID()
	f.insert(t, f.left.TenantID, old, map[string]any{testFieldCode: "old", testFieldDept: "D", units: int64(9223372036854775807)})
	f.insert(t, f.left.TenantID, current, map[string]any{testFieldCode: "current", testFieldDept: "D", units: int64(1)})
	a, b := c.NewID(), c.NewID()
	f.add(t, f.right, a, "A", "D", nil)
	f.add(t, f.right, b, "B", "D", nil)
	for _, target := range []string{a, b} {
		f.connect(t, c.LinkInstance{SourceID: old, TargetID: target, ValidFrom: start, ValidTo: boundary})
		f.connect(t, c.LinkInstance{SourceID: current, TargetID: target, ValidFrom: boundary})
	}
	q := c.QuerySpec{From: c.Source{SchemaID: f.right.ID}, Select: []string{total.ID}, AsOf: before,
		OrderBy: []c.Order{{Field: testFieldCode, Direction: "asc"}}, Page: c.Page{Limit: 1}}
	page := func(id, at, want string) string {
		t.Helper()
		out := f.query(t, q, 200)
		if out.AsOf != at || len(out.Data) != 1 || out.Data[0].ID != id || string(out.Data[0].Values[total.ID]) != want ||
			out.HasMore != (id == a) || (out.NextCursor != "") != out.HasMore {
			t.Fatal("wrong reverse sum, observation time or cursor")
		}
		return out.NextCursor
	}
	const historical = `"9223372036854775807.000"`
	cursor := page(a, before, historical)
	q.AsOf, q.Page.Cursor = "", cursor
	page(b, before, historical)
	f.set(t, "instance.query", f.left.ID, c.Decision{Allow: true, ReadFields: []string{"*"}, State: "changed"})
	rejectPGCalculation(t, f, "POST", "/data/query", q, 422, "invalid_cursor")
	q.AsOf, q.Page.Cursor = boundary, ""
	page(a, boundary, `"1.000"`)
}

func TestPostgreSQLRelationCalculationNumericErrors(t *testing.T) {
	var sum c.Property
	f := newPGCalculationFixture(t, func(f *managedRelationFixture) {
		sum = pgCalculationField(f, "sum")
		sum.Precision = 18
		f.left.Schema.Properties = append(f.left.Schema.Properties, sum)
	})
	q := c.QuerySpec{From: c.Source{SchemaID: f.left.ID}, Select: []string{sum.ID}, Page: c.Page{Limit: 1}}
	for _, tc := range []struct {
		code   string
		prices []string
	}{
		{"invalid_value", []string{"NaN"}},
		{"calculation_overflow", []string{"999999999999999.999", "0.001"}},
	} {
		root := c.NewID()
		f.add(t, f.left, root, tc.code, "D", nil)
		for _, price := range tc.prices {
			id := c.NewID()
			f.add(t, f.right, id, id, "D", price)
			f.connect(t, c.LinkInstance{SourceID: root, TargetID: id})
		}
		q.Where = &c.Expression{Op: "eq", Field: testFieldCode, Value: raw(tc.code)}
		rejectPGCalculation(t, f, "GET", "/data/schemas/"+f.left.ID+"/instances/"+root, nil, 422, tc.code)
		rejectPGCalculation(t, f, "POST", "/data/query", q, 422, tc.code)
	}
}

func TestPostgreSQLRelationCalculationSharedBudget(t *testing.T) {
	var count, sum c.Property
	f := newPGCalculationFixture(t, func(f *managedRelationFixture) {
		count, sum = pgCalculationField(f, "count"), pgCalculationField(f, "sum")
		f.left.Schema.Properties = append(f.left.Schema.Properties, count, sum)
	})
	root := c.NewID()
	f.add(t, f.left, root, "a", "D", nil)
	// 2048 visible edges, including NULL contributions, use exactly the
	// shared 4096 expansion budget for two projected statistics.
	sql := "WITH targets AS (INSERT INTO " + pgManagedIdent(tableName(f.right.ID)) +
		" (tenant_id,id,etag," + pgManagedIdent(columnName(testFieldCode)) + "," + pgManagedIdent(columnName(testFieldDept)) + ")" +
		" SELECT $1,gen_random_uuid()::text,gen_random_uuid()::text,i::text,'D' FROM generate_series(1,2048) AS g(i) RETURNING tenant_id,id)" +
		" INSERT INTO " + pgManagedIdent(linkTableName(f.edge.ID)) + " (tenant_id,id,source_id,target_id,etag)" +
		" SELECT tenant_id,gen_random_uuid()::text,$2,id,gen_random_uuid()::text FROM targets"
	if _, err := f.engine.DB().ExecContext(t.Context(), sql, f.left.TenantID, root); err != nil {
		t.Fatalf("seed relation budget: %T state %s", err, postgresErrorCode(err))
	}
	q := c.QuerySpec{From: c.Source{SchemaID: f.left.ID}, Select: []string{count.ID, sum.ID}, Page: c.Page{Limit: 1}}
	out := f.query(t, q, 200)
	if len(out.Data) != 1 || string(out.Data[0].Values[count.ID]) != `"2048.000"` || string(out.Data[0].Values[sum.ID]) != "null" {
		t.Fatal("unexpected result at the expansion limit")
	}
	extra := c.NewID()
	f.add(t, f.right, extra, "extra", "D", nil)
	f.connect(t, c.LinkInstance{SourceID: root, TargetID: extra})
	rejectPGCalculation(t, f, "POST", "/data/query", q, 422, "calculation_relation_budget")
	rejectPGCalculation(t, f, "GET", "/data/schemas/"+f.left.ID+"/instances/"+root, nil, 422, "calculation_relation_budget")
}

func TestPostgreSQLRelationCalculationMultiHop(t *testing.T) {
	var fields []string
	f := newPGCalculationFixture(t, func(f *managedRelationFixture) {
		out := c.CalculationRelationStep{LinkID: f.edge.ID, Direction: "out", NeighborSchemaID: f.right.ID}
		in := c.CalculationRelationStep{LinkID: f.edge.ID, Direction: "in", NeighborSchemaID: f.left.ID}
		for i, path := range [][]c.CalculationRelationStep{{out, in}, {out, in, out}, {out, in, out, in}} {
			field := pgCalculationField(f, "count")
			field.Name = []string{"两跳", "三跳", "四跳"}[i]
			field.Calculation.Expression.Relation = &c.CalculationRelation{Path: path}
			f.left.Schema.Properties = append(f.left.Schema.Properties, field)
			fields = append(fields, field.ID)
		}
	})
	left, right := []string{c.NewID(), c.NewID()}, []string{c.NewID(), c.NewID()}
	for i, code := range []string{"a", "b"} {
		f.add(t, f.left, left[i], code, "D", nil)
		f.add(t, f.right, right[i], code, "D", nil)
	}
	for _, src := range left {
		for _, dst := range right {
			f.connect(t, c.LinkInstance{SourceID: src, TargetID: dst})
		}
	}
	q := c.QuerySpec{From: c.Source{SchemaID: f.left.ID}, Select: fields, Page: c.Page{Limit: 10}}
	var bound c.QueryBinding
	f.call(t, "POST", "/data/query/bind", q, 200, &bound)
	check := func(want string) {
		t.Helper()
		var got c.QueryResult
		f.call(t, "POST", "/data/query", bound.Query, 200, &got)
		if len(got.Data) != 2 {
			t.Fatal("incorrect anchor count")
		}
		for _, row := range got.Data {
			for i, id := range fields {
				expected := string(raw("2.000"))
				if i == 1 {
					expected = string(raw(want))
				}
				if string(row.Values[id]) != expected {
					t.Fatalf("unexpected deduplicated count at hop %d", i+2)
				}
			}
		}
	}
	check("2.000")
	f.set(t, "instance.query", f.right.ID, c.Decision{Allow: true, State: "initial", ReadFields: []string{"*"}, RowFilter: &c.Expression{Op: "eq", Field: testFieldCode, Value: raw("a")}})
	check("1.000")
}
