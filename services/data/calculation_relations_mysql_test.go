package data

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/http/httptest"
	"strings"
	"testing"

	c "github.com/wuhy80/AgentForge-Ontology/contracts"
	"github.com/wuhy80/AgentForge-Ontology/libs/platform"
)

func TestMySQLRelationCalculationStatisticsConditionsAndBudget(t *testing.T) {
	f, link := newTransactionLinkSQLFixture(t, "N:M")
	parent, empty, onlyNull := f.create("AGGREGATE"), f.create("EMPTY"), f.create("NULL")
	createChild := func(code, price, department, parentID string) {
		t.Helper()
		values := mutationValues(code)
		values[testFieldDept] = raw(department)
		if price != "" {
			values[testFieldPrice] = raw(price)
		}
		result := f.transaction(c.WriteTransactionRequest{IdempotencyKey: c.NewID(), Operations: []c.TransactionOperation{{SchemaID: f.second.Definition.ID, Operation: "create", ClientKey: "row", Values: values}},
			Links: []c.TransactionLinkCreate{{LinkID: link.Definition.ID, ClientKey: "edge", Source: c.TransactionEndpoint{ID: parentID}, Target: c.TransactionEndpoint{ClientKey: "row"}}}}, false, 200)
		if !result.Committed {
			t.Fatalf("seed failed: %+v", result.Error)
		}
	}
	createChild("large", "9007199254740.991", "visible", parent.ID)
	createChild("small", "0.003", "visible", parent.ID)
	createChild("negative", "-0.335", "visible", parent.ID)
	createChild("null", "", "visible", parent.ID)
	createChild("hidden", "999.999", "hidden", parent.ID)
	createChild("null-only", "", "visible", onlyNull.ID)

	var fields []c.Property
	for _, op := range []string{"count", "sum", "avg", "min", "max", "count", "avg", "max"} {
		ref := &c.CalculationRelation{LinkID: link.Definition.ID, Direction: "out", NeighborSchemaID: f.second.Definition.ID}
		if op != "count" {
			ref.FieldID = testFieldPrice
		}
		fields = append(fields, c.Property{ID: c.NewID(), Name: fmt.Sprintf("统计%d", len(fields)), DataType: "decimal", Precision: 30, Scale: 3, Nullable: true, ReadOnly: true,
			Calculation: &c.Calculation{Strategy: "virtual", Expression: c.CalculationExpression{Op: op, Relation: ref}}})
	}
	for _, i := range []int{5, 6} {
		fields[i].Calculation.Expression.Relation.Where = &c.Expression{Op: "and", Args: []c.Expression{
			{Op: "in", Field: testFieldCode, Value: raw([]string{"large", "small"})},
			{Op: "not", Args: []c.Expression{{Op: "lte", Field: testFieldPrice, Value: raw("0.000")}}},
		}}
	}
	fields[7].Calculation.Expression.Relation.Where = &c.Expression{Op: "isNull", Field: testFieldPrice}
	next := cloneMigrationDefinition(f.current.Definition)
	next.Schema.Properties = append(next.Schema.Properties, fields...)
	request := func(method, path string, body any, internal bool, want int) *httptest.ResponseRecorder {
		t.Helper()
		r := httptest.NewRequest(method, path, bytes.NewReader(mustMutationJSON(t, body)))
		r = r.WithContext(platform.WithPrincipal(context.Background(), f.p))
		if internal {
			r.Header.Set("Authorization", "Bearer "+f.core.cfg.ServiceToken)
			r.Header.Set("X-Tenant-ID", f.p.TenantID)
		}
		w := httptest.NewRecorder()
		f.handler.ServeHTTP(w, r)
		if w.Code != want {
			t.Fatalf("%s %s: got %d want %d: %s", method, path, w.Code, want, w.Body)
		}
		return w
	}
	publication := c.PrepareRequest{OperationID: c.NewID(), Definition: next, Digest: digest(next), PreviousDigest: f.current.ETag}
	request("POST", "/internal/publications/prepare", publication, true, 200)
	f.current = c.CurrentDefinition{Definition: next, ETag: publication.Digest, Status: "active"}
	f.defs[next.ID] = f.current
	request("POST", "/internal/publications/activate", c.ActivateRequest{OperationID: publication.OperationID, DefinitionID: next.ID, Digest: publication.Digest}, true, 200)
	baseAuthorizer := f.core.cfg.Authorizer
	hideCondition := false
	f.core.cfg.Authorizer = authorizerFunc(func(ctx context.Context, p c.Principal, req c.AuthorizationRequest) (c.Decision, error) {
		d, err := baseAuthorizer.Authorize(ctx, p, req)
		if req.Operation == "instance.query" && req.ResourceID == f.second.Definition.ID {
			d.RowFilter = &c.Expression{Op: "eq", Field: testFieldDept, Value: raw("visible")}
			d.ReadFields = []string{testFieldPrice, testFieldCode}
			if hideCondition {
				d.ReadFields = []string{testFieldPrice}
			}
		}
		return d, err
	})
	f.handler = NewHandler(f.core.cfg)
	check := func(id string, want []string) {
		t.Helper()
		row := mutationDecode[c.Instance](t, request("GET", "/data/schemas/"+next.ID+"/instances/"+id, nil, false, 200))
		for i, expected := range want {
			if string(row.Values[fields[i].ID]) != expected {
				t.Fatalf("aggregate %d got %s want %s", i, row.Values[fields[i].ID], expected)
			}
		}
	}
	check(parent.ID, []string{`"4.000"`, `"9007199254740.659"`, `"3002399751580.220"`, `"-0.335"`, `"9007199254740.991"`, `"2.000"`, `"4503599627370.497"`, `null`})
	check(empty.ID, []string{`"0.000"`, `null`, `null`, `null`, `null`, `"0.000"`, `null`, `null`})
	check(onlyNull.ID, []string{`"1.000"`, `null`, `null`, `null`, `null`, `"0.000"`, `null`, `null`})
	negative := f.create("NEGATIVE-ROUNDING")
	createChild("negative-a", "-0.335", "visible", negative.ID)
	createChild("negative-b", "-0.336", "visible", negative.ID)
	check(negative.ID, []string{`"2.000"`, `"-0.671"`, `"-0.336"`, `"-0.336"`, `"-0.335"`, `"0.000"`, `null`, `null`})
	q := c.QuerySpec{From: c.Source{SchemaID: next.ID}, Select: []string{fields[6].ID}, Page: c.Page{Limit: 1}}
	first := mutationDecode[c.QueryResult](t, request("POST", "/data/query", q, false, 200))
	if !first.HasMore || first.NextCursor == "" {
		t.Fatal("missing continuation")
	}
	request("POST", "/data/query/bind", q, false, 200)
	hideCondition = true
	request("POST", "/data/query", q, false, 403)
	request("POST", "/data/query/bind", q, false, 403)
	row := mutationDecode[c.Instance](t, request("GET", "/data/schemas/"+next.ID+"/instances/"+parent.ID, nil, false, 200))
	if _, exists := row.Values[fields[6].ID]; exists || string(row.Values[fields[2].ID]) != `"3002399751580.220"` {
		t.Fatal("protected condition either leaked or hid unrelated aggregates")
	}
	hideCondition = false
	q.Page.Cursor = first.NextCursor
	f.policy["instance.query"] = c.Decision{Allow: true, ReadFields: []string{"*"}, State: "changed"}
	request("POST", "/data/query", q, false, 422)
	delete(f.policy, "instance.query")
	q.Page.Cursor = ""
	beforeConditionChange := mutationDecode[c.QueryResult](t, request("POST", "/data/query", q, false, 200))
	changed := cloneMigrationDefinition(f.current.Definition)
	for i := range changed.Schema.Properties {
		if changed.Schema.Properties[i].ID == fields[6].ID {
			changed.Schema.Properties[i].Calculation.Expression.Relation.Where = &c.Expression{Op: "eq", Field: testFieldCode, Value: raw("small")}
		}
	}
	change := c.PrepareRequest{OperationID: c.NewID(), Definition: changed, Digest: digest(changed), PreviousDigest: f.current.ETag}
	preview := mutationDecode[c.PrepareResult](t, request("POST", "/internal/publications/preview", change, true, 200))
	if len(preview.Statements) != 0 {
		t.Fatal("virtual condition change scheduled physical DDL")
	}
	request("POST", "/internal/publications/prepare", change, true, 200)
	f.current = c.CurrentDefinition{Definition: changed, ETag: change.Digest, Status: "active"}
	f.defs[next.ID] = f.current
	request("POST", "/internal/publications/activate", c.ActivateRequest{OperationID: change.OperationID, DefinitionID: next.ID, Digest: change.Digest}, true, 200)
	q.Page.Cursor = beforeConditionChange.NextCursor
	request("POST", "/data/query", q, false, 422)
	row = mutationDecode[c.Instance](t, request("GET", "/data/schemas/"+next.ID+"/instances/"+parent.ID, nil, false, 200))
	if string(row.Values[fields[6].ID]) != `"0.003"` {
		t.Fatal("new condition did not take effect after virtual publication")
	}

	// Four projected statistics share the same 4096 contribution budget, even
	// when every input is NULL. Invisible rows do not consume this budget.
	budgetRoot := f.create("BUDGET")
	insertRows := func(count int, department string) {
		t.Helper()
		rowArgs, edgeArgs := []any{}, []any{}
		for i := 0; i < count; i++ {
			id := c.NewID()
			rowArgs = append(rowArgs, f.p.TenantID, id, c.NewID(), id, department)
			edgeArgs = append(edgeArgs, f.p.TenantID, c.NewID(), budgetRoot.ID, id, c.NewID())
		}
		statement := "INSERT INTO " + quote(tableName(f.second.Definition.ID)) + " (tenant_id,id,etag," + quote(columnName(testFieldCode)) + "," + quote(columnName(testFieldDept)) + ") VALUES " + strings.TrimSuffix(strings.Repeat("(?,?,?,?,?),", count), ",")
		if _, err := f.engine.DB().Exec(statement, rowArgs...); err != nil {
			t.Fatal(err)
		}
		statement = "INSERT INTO " + quote(linkTableName(link.Definition.ID)) + " (tenant_id,id,source_id,target_id,etag) VALUES " + strings.TrimSuffix(strings.Repeat("(?,?,?,?,?),", count), ",")
		if _, err := f.engine.DB().Exec(statement, edgeArgs...); err != nil {
			t.Fatal(err)
		}
	}
	insertRows(1024, "visible")
	insertRows(10, "hidden")
	q = c.QuerySpec{From: c.Source{SchemaID: next.ID}, Select: []string{fields[0].ID, fields[1].ID, fields[2].ID, fields[3].ID}, Where: &c.Expression{Op: "eq", Field: testFieldCode, Value: raw("BUDGET")}, Page: c.Page{Limit: 1}}
	request("POST", "/data/query", q, false, 200)
	insertRows(1, "visible")
	rejected := request("POST", "/data/query", q, false, 422)
	if !strings.Contains(rejected.Body.String(), "calculation_relation_budget") {
		t.Fatal("over-budget result not rejected explicitly")
	}
	q.Select = []string{fields[0].ID}
	page := mutationDecode[c.QueryResult](t, request("POST", "/data/query", q, false, 200))
	if len(page.Data) != 1 || string(page.Data[0].Values[fields[0].ID]) != `"1025.000"` {
		t.Fatal("visible count under one-field budget incorrect")
	}
	// Numeric overflow must reject the result rather than clamp a statistic.
	property := fields[4]
	property.Precision, property.Scale = 3, 2
	plans, err := f.core.planRelationCalculations(context.Background(), f.p, f.current, []c.Property{property}, false)
	if err != nil {
		t.Fatal(err)
	}
	err = f.engine.WithTx(context.Background(), func(tx *sql.Tx) error {
		return applyRelationCalculations(context.Background(), tx, []c.Instance{{ID: parent.ID, Values: map[string]json.RawMessage{}}}, plans)
	})
	var failure *apiError
	if !errors.As(err, &failure) || failure.code != "calculation_overflow" {
		t.Fatalf("overflow not rejected: %v", err)
	}
}
