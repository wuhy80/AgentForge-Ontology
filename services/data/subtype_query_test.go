package data

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"

	c "github.com/wuhy80/AgentForge-Ontology/contracts"
	"github.com/wuhy80/AgentForge-Ontology/libs/platform"
)

type subtypeFixture struct {
	*transactionFixture
	root      c.CurrentDefinition
	children  []c.CurrentDefinition
	decisions map[string]c.Decision
}

func newSubtypeFixture(t *testing.T, mutations ...func(*c.Definition)) *subtypeFixture {
	t.Helper()
	return newPlatformSubtypeFixture(t, "mysql", mutations...)
}

func newPlatformSubtypeFixture(t *testing.T, driver string, mutations ...func(*c.Definition)) *subtypeFixture {
	t.Helper()
	var tx *transactionFixture
	if driver == "mysql" {
		tx = newTransactionFixture(t)
	} else {
		tx = &transactionFixture{mutationFixture: newPlatformMutationFixture(t, driver), defs: map[string]c.CurrentDefinition{}}
		// The mutation fixture cleans up its own table and tenant gates.
		// publishSubtype registers each family member before prepare, even on failure.
		t.Cleanup(func() {
			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()
			for id := range tx.defs {
				if _, err := tx.engine.DB().ExecContext(ctx, "DROP TABLE IF EXISTS public."+pgManagedIdent(tableName(id))); err != nil {
					t.Errorf("clean up subtype table: %v", err)
				}
			}
			if _, err := tx.engine.DB().ExecContext(ctx, "DELETE FROM af_data_transaction_receipts WHERE tenant_id=$1", tx.p.TenantID); err != nil {
				t.Errorf("clean up subtype transaction receipts: %v", err)
			}
		})
	}
	f := &subtypeFixture{transactionFixture: tx, decisions: map[string]c.Decision{}}
	meta := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("X-Tenant-ID") != f.p.TenantID || r.Header.Get("Authorization") != "Bearer "+f.core.cfg.ServiceToken {
			w.WriteHeader(404)
			return
		}
		if r.URL.Path == "/internal/schemas/"+f.root.Definition.ID+"/family" {
			all := []c.CurrentDefinition{f.root}
			all = append(all, f.children...)
			writeJSON(w, 200, c.SchemaFamily{RootID: f.root.Definition.ID, Definitions: all})
			return
		}
		id := strings.TrimPrefix(r.URL.Path, "/metadata/definitions/")
		item, ok := f.defs[id]
		if !ok {
			w.WriteHeader(404)
			return
		}
		writeJSON(w, 200, item)
	}))
	t.Cleanup(meta.Close)
	f.core.cfg.MetadataURL = meta.URL
	f.core.cfg.Authorizer = authorizerFunc(func(_ context.Context, _ c.Principal, r c.AuthorizationRequest) (c.Decision, error) {
		if v, ok := f.decisions[r.ResourceID+":"+r.Operation]; ok {
			return v, nil
		}
		return c.Decision{Allow: true, ReadFields: []string{"*"}, WriteFields: []string{"*"}, State: "subtype-policy"}, nil
	})
	f.handler = NewHandler(f.core.cfg)
	root := testDefinition()
	root.ID = c.NewID()
	root.TenantID = f.p.TenantID
	root.CategoryID, root.GroupID = f.current.Definition.CategoryID, f.current.Definition.GroupID
	root.Name = "抽象设备"
	root.Schema.Abstract = true
	root.Schema.Properties[1].Precision = 24
	for _, change := range mutations {
		change(&root)
	}
	f.root = f.publishSubtype(t, root)
	for i := 0; i < 3; i++ {
		d := cloneMigrationDefinition(root)
		d.ID = c.NewID()
		d.Name = []string{"电机", "泵", "高压电机"}[i]
		d.Schema.Abstract = false
		d.Schema.BaseSchemaRef = &c.SchemaReference{ID: root.ID}
		d.Schema.AncestorIDs = []string{root.ID}
		for n := range d.Schema.Properties {
			d.Schema.Properties[n].InheritedFrom = root.ID
		}
		for n := range d.Schema.Indexes {
			d.Schema.Indexes[n].InheritedFrom = root.ID
		}
		if i == 2 {
			d.Schema.BaseSchemaRef.ID = f.children[0].Definition.ID
			d.Schema.AncestorIDs = append(d.Schema.AncestorIDs, f.children[0].Definition.ID)
		}
		f.children = append(f.children, f.publishSubtype(t, d))
	}
	return f
}

func (f *subtypeFixture) publishSubtype(t *testing.T, d c.Definition) c.CurrentDefinition {
	t.Helper()
	current := c.CurrentDefinition{Definition: d, ETag: digest(d), Status: "active"}
	f.defs[d.ID] = current
	op := c.NewID()
	for _, step := range []struct {
		path string
		body any
	}{{"prepare", c.PrepareRequest{Definition: d, Digest: current.ETag, OperationID: op}}, {"activate", c.ActivateRequest{DefinitionID: d.ID, Digest: current.ETag, OperationID: op}}} {
		r := httptest.NewRequest("POST", "/internal/publications/"+step.path, bytes.NewReader(mustMutationJSON(t, step.body)))
		r.Header.Set("Authorization", "Bearer "+f.core.cfg.ServiceToken)
		r.Header.Set("X-Tenant-ID", f.p.TenantID)
		w := httptest.NewRecorder()
		f.handler.ServeHTTP(w, r)
		if w.Code != 200 {
			t.Fatalf("inheritance publish %s: %d %s", step.path, w.Code, w.Body)
		}
	}
	return current
}

func (f *subtypeFixture) query(t *testing.T, q c.QuerySpec, want int) c.QueryResult {
	t.Helper()
	r := httptest.NewRequest("POST", "/data/query", bytes.NewReader(mustMutationJSON(t, q)))
	r = r.WithContext(platform.WithPrincipal(r.Context(), f.p))
	w := httptest.NewRecorder()
	f.handler.ServeHTTP(w, r)
	if w.Code != want {
		t.Fatalf("subtype query: %d want %d: %s", w.Code, want, w.Body)
	}
	if want != 200 {
		return c.QueryResult{}
	}
	return mutationDecode[c.QueryResult](t, w)
}

func (f *subtypeFixture) queryPages(t *testing.T, q c.QuerySpec, want int) []c.Instance {
	t.Helper()
	var all []c.Instance
	for len(all) < want {
		page := f.query(t, q, 200)
		if len(page.Data) != min(q.Page.Limit, want-len(all)) {
			t.Fatalf("unexpected subtype page size %d after %d rows", len(page.Data), len(all))
		}
		all = append(all, page.Data...)
		more := len(all) < want
		if page.HasMore != more || (page.NextCursor != "") != more || (more && page.NextCursor == q.Page.Cursor) {
			t.Fatalf("invalid subtype continuation after %d rows", len(all))
		}
		q.Page.Cursor = page.NextCursor
	}
	return all
}

func TestMySQLSubtypeGlobalOrderingPaginationAndAggregate(t *testing.T) {
	testSubtypeGlobalOrderingPaginationAndAggregate(t, "mysql")
}

func TestPostgreSQLSubtypeGlobalOrderingPaginationAndAggregate(t *testing.T) {
	testSubtypeGlobalOrderingPaginationAndAggregate(t, "postgresql")
}

func testSubtypeGlobalOrderingPaginationAndAggregate(t *testing.T, driver string) {
	f := newPlatformSubtypeFixture(t, driver)
	ops := []c.TransactionOperation{}
	for i, entry := range []struct {
		child             int
		code, price, dept string
	}{{0, "B", "9007199254740993.001", "X"}, {1, "A", "0.002", "X"}, {2, "C", "3.003", "Y"}, {0, "A", "4.004", "Y"}, {2, "D", "", "X"}} {
		values := map[string]json.RawMessage{testFieldCode: raw(entry.code), testFieldDept: raw(entry.dept)}
		if entry.price != "" {
			values[testFieldPrice] = raw(entry.price)
		}
		ops = append(ops, c.TransactionOperation{SchemaID: f.children[entry.child].Definition.ID, Operation: "create", ClientKey: strconv.Itoa(i), Values: values})
	}
	seed := f.transaction(c.WriteTransactionRequest{IdempotencyKey: c.NewID(), Operations: ops}, false, 200)
	if !seed.Committed || len(seed.Results) != len(ops) {
		t.Fatalf("seed: %d results, error: %+v", len(seed.Results), seed.Error)
	}
	// Identical UUIDs in different concrete tables remain distinct identities.
	sharedID := seed.Results[0].ID
	stmt := "UPDATE " + quote(tableName(f.children[1].Definition.ID)) + " SET id=? WHERE tenant_id=? AND id=?"
	updated, err := f.engine.DB().ExecContext(t.Context(), f.core.managedSQL(stmt), sharedID, f.p.TenantID, seed.Results[1].ID)
	if err != nil {
		t.Fatal(err)
	}
	if n, err := updated.RowsAffected(); err != nil || n != 1 {
		t.Fatalf("set shared subtype ID: affected %d rows, error: %v", n, err)
	}
	q := c.QuerySpec{IncludeSubtypes: true, From: c.Source{SchemaID: f.root.Definition.ID}, Select: []string{testFieldCode, testFieldPrice}, OrderBy: []c.Order{{Field: testFieldCode, Direction: "asc"}}, Page: c.Page{Limit: 2}}
	all := f.queryPages(t, q, len(ops))
	identities := map[[2]string]bool{}
	for i, result := range seed.Results {
		id := result.ID
		if i == 1 {
			id = sharedID
		}
		identities[[2]string{ops[i].SchemaID, id}] = true
	}
	for i, code := range []string{"A", "A", "B", "C", "D"} {
		key := [2]string{all[i].SchemaID, all[i].ID}
		if string(all[i].Values[testFieldCode]) != string(raw(code)) || !identities[key] {
			t.Fatalf("global ordering/identity: %+v", all)
		}
		delete(identities, key)
	}
	q.IncludeSubtypes = false
	if result := f.query(t, q, 200); len(result.Data) != 0 {
		t.Fatal("abstract exact query returned descendant rows")
	}
	q.IncludeSubtypes = true
	q.OrderBy = nil
	q.Select = nil
	q.Aggregate = &c.AggregateQuery{Measures: []c.AggregateMeasure{{ID: "mCount", Op: "count"}, {ID: "mSum", Op: "sum", Field: testFieldPrice}}}
	q.Page.Limit = 10
	result := f.query(t, q, 200)
	if len(result.AggregateRows) != 1 || string(result.AggregateRows[0].Values["mCount"]) != `"5"` || string(result.AggregateRows[0].Values["mSum"]) != `"9007199254741000.010"` {
		t.Fatalf("global exact aggregate %+v", result.AggregateRows)
	}
	q.Aggregate.GroupBy = []string{testFieldDept}
	q.Aggregate.Measures = []c.AggregateMeasure{{ID: "mCount", Op: "count"}}
	q.Page.Limit = 1
	first := f.query(t, q, 200)
	if len(first.AggregateRows) != 1 || !first.HasMore || first.NextCursor == "" ||
		string(first.AggregateRows[0].Values[testFieldDept]) != `"X"` || string(first.AggregateRows[0].Values["mCount"]) != `"3"` {
		t.Fatal("incorrect first subtype group")
	}
	q.Page.Cursor = first.NextCursor
	last := f.query(t, q, 200)
	if len(last.AggregateRows) != 1 || last.HasMore || last.NextCursor != "" ||
		string(last.AggregateRows[0].Values[testFieldDept]) != `"Y"` || string(last.AggregateRows[0].Values["mCount"]) != `"2"` {
		t.Fatal("group continuation wrong")
	}
}

func TestMySQLSubtypePermissionsFamilyChangesAndAbstractWrites(t *testing.T) {
	testSubtypePermissionsFamilyChangesAndAbstractWrites(t, "mysql")
}

func TestPostgreSQLSubtypePermissionsFamilyChangesAndAbstractWrites(t *testing.T) {
	testSubtypePermissionsFamilyChangesAndAbstractWrites(t, "postgresql")
}

func testSubtypePermissionsFamilyChangesAndAbstractWrites(t *testing.T, driver string) {
	f := newPlatformSubtypeFixture(t, driver)
	child := f.children[0]
	seed := f.transaction(c.WriteTransactionRequest{IdempotencyKey: c.NewID(), Operations: []c.TransactionOperation{transactionCreate(child.Definition.ID, "a", "A"), transactionCreate(child.Definition.ID, "b", "B"), transactionCreate(f.children[1].Definition.ID, "c", "C")}}, false, 200)
	if !seed.Committed {
		t.Fatal(seed.Error)
	}
	abstract := f.transaction(c.WriteTransactionRequest{IdempotencyKey: c.NewID(), Operations: []c.TransactionOperation{transactionCreate(f.root.Definition.ID, "abstract", "IMPOSSIBLE")}}, false, 200)
	if abstract.Committed || abstract.Error == nil || abstract.Error.Code != "abstract_schema" {
		t.Fatalf("abstract write: %+v", abstract)
	}
	q := c.QuerySpec{IncludeSubtypes: true, From: c.Source{SchemaID: f.root.Definition.ID}, Select: []string{testFieldCode}, Page: c.Page{Limit: 1}}
	first := f.query(t, q, 200)
	if !first.HasMore || first.NextCursor == "" {
		t.Fatal("missing continuation")
	}
	q.Page.Cursor = first.NextCursor
	f.children[2].ETag = "changed"
	f.query(t, q, 422)
	f.children[2] = f.defs[f.children[2].Definition.ID]
	q.Page.Cursor = ""
	f.decisions[f.children[1].Definition.ID+":instance.query"] = c.Decision{Allow: false, State: "subtype-policy"}
	for _, row := range f.queryPages(t, q, 2) {
		if row.SchemaID != child.Definition.ID {
			t.Fatal("denied subtype leaked")
		}
	}
	f.decisions[child.Definition.ID+":instance.query"] = c.Decision{Allow: true, State: "subtype-policy", ReadFields: []string{testFieldDept}}
	f.query(t, q, 403)
	delete(f.decisions, child.Definition.ID+":instance.query")
	q.Rows = &c.RowQuery{}
	f.query(t, q, 422)
	q.Rows = nil
	bound, err := f.core.bindQuery(context.Background(), f.p, q)
	if err != nil || !bound.Query.IncludeSubtypes || bound.Query.AsOf != "" {
		t.Fatalf("subtype binding: %+v %v", bound, err)
	}
}

func TestMySQLSubtypeInheritedCalculationFilterAndSort(t *testing.T) {
	testSubtypeInheritedCalculationFilterAndSort(t, "mysql")
}

func TestPostgreSQLSubtypeInheritedCalculationFilterAndSort(t *testing.T) {
	testSubtypeInheritedCalculationFilterAndSort(t, "postgresql")
}

func testSubtypeInheritedCalculationFilterAndSort(t *testing.T, driver string) {
	field := c.NewID()
	f := newPlatformSubtypeFixture(t, driver, func(d *c.Definition) {
		d.Schema.Properties = append(d.Schema.Properties, c.Property{ID: field, Name: "双倍采购价", DataType: "decimal", Precision: 26, Scale: 3, Nullable: true, ReadOnly: true, Calculation: &c.Calculation{Strategy: "virtual", Expression: c.CalculationExpression{Op: "add", Args: []c.CalculationField{{FieldID: testFieldPrice}, {FieldID: testFieldPrice}}}}})
	})
	ops := []c.TransactionOperation{}
	for i, price := range []string{"1.001", "2.002"} {
		values := mutationValues(strconv.Itoa(i))
		values[testFieldPrice] = raw(price)
		ops = append(ops, c.TransactionOperation{SchemaID: f.children[i].Definition.ID, Operation: "create", ClientKey: strconv.Itoa(i), Values: values})
	}
	if seed := f.transaction(c.WriteTransactionRequest{IdempotencyKey: c.NewID(), Operations: ops}, false, 200); !seed.Committed {
		t.Fatal(seed.Error)
	}
	q := c.QuerySpec{IncludeSubtypes: true, From: c.Source{SchemaID: f.root.Definition.ID}, Select: []string{field}, Where: &c.Expression{Op: "gt", Field: field, Value: raw("3.000")}, OrderBy: []c.Order{{Field: field, Direction: "desc"}}, Page: c.Page{Limit: 1}}
	out := f.query(t, q, 200)
	if len(out.Data) != 1 || out.HasMore || out.Data[0].SchemaID != f.children[1].Definition.ID || string(out.Data[0].Values[field]) != `"4.004"` {
		t.Fatalf("inherited virtual calculation: %+v", out)
	}
}

func TestMySQLSubtypeNullSortAndPerTypeRows(t *testing.T) {
	testSubtypeNullSortAndPerTypeRows(t, "mysql")
}

func TestPostgreSQLSubtypeNullSortAndPerTypeRows(t *testing.T) {
	testSubtypeNullSortAndPerTypeRows(t, "postgresql")
}

func testSubtypeNullSortAndPerTypeRows(t *testing.T, driver string) {
	f := newPlatformSubtypeFixture(t, driver)
	ops := []c.TransactionOperation{}
	for i, entry := range []struct{ code, amount string }{{"NULL", ""}, {"ONE", "1.000"}, {"TWO", "2.000"}} {
		values := mutationValues(entry.code)
		if entry.amount != "" {
			values[testFieldPrice] = raw(entry.amount)
		}
		ops = append(ops, c.TransactionOperation{SchemaID: f.children[i].Definition.ID, Operation: "create", ClientKey: strconv.Itoa(i), Values: values})
	}
	if seed := f.transaction(c.WriteTransactionRequest{IdempotencyKey: c.NewID(), Operations: ops}, false, 200); !seed.Committed {
		t.Fatal(seed.Error)
	}
	for _, direction := range []string{"asc", "desc"} {
		q := c.QuerySpec{IncludeSubtypes: true, From: c.Source{SchemaID: f.root.Definition.ID}, Select: []string{testFieldCode, testFieldPrice}, OrderBy: []c.Order{{Field: testFieldPrice, Direction: direction}}, Page: c.Page{Limit: 1}}
		codes := []string{}
		for _, item := range f.queryPages(t, q, len(ops)) {
			var code string
			if err := json.Unmarshal(item.Values[testFieldCode], &code); err != nil {
				t.Fatal(err)
			}
			codes = append(codes, code)
		}
		want := []string{"NULL", "ONE", "TWO"}
		if direction == "desc" {
			want = []string{"TWO", "ONE", "NULL"}
		}
		if strings.Join(codes, ",") != strings.Join(want, ",") {
			t.Fatalf("%s sorted %v", direction, codes)
		}
	}
	f.decisions[f.children[2].Definition.ID+":instance.query"] = c.Decision{Allow: true, State: "subtype-policy", ReadFields: []string{"*"}, RowFilter: &c.Expression{Op: "eq", Field: testFieldCode, Value: raw("HIDDEN")}}
	q := c.QuerySpec{IncludeSubtypes: true, From: c.Source{SchemaID: f.root.Definition.ID}, Select: []string{testFieldCode}, Page: c.Page{Limit: 100}}
	for _, row := range f.queryPages(t, q, 2) {
		if row.SchemaID == f.children[2].Definition.ID {
			t.Fatal("per-type row filter exposed a hidden instance")
		}
	}
}
