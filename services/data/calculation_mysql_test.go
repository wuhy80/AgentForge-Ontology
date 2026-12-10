package data

import (
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"

	c "github.com/wuhy80/AgentForge-Ontology/contracts"
)

func TestVirtualCalculationNullRoundingAndOverflow(t *testing.T) {
	field := c.Property{ID: "output", DataType: "decimal", Precision: 3, Scale: 2, Nullable: true,
		Calculation: &c.Calculation{Expression: c.CalculationExpression{Op: "multiply",
			Args: []c.CalculationField{{FieldID: "price"}, {FieldID: "count"}}}}}
	values := map[string]json.RawMessage{"price": raw("-0.335"), "count": raw("3")}
	if result, err := calculateProperty(field, values); err != nil || string(result) != `"-1.01"` {
		t.Fatalf("unexpected negative rounding: %s, %v", result, err)
	}
	values["count"] = json.RawMessage("null")
	if result, err := calculateProperty(field, values); err != nil || string(result) != "null" {
		t.Fatalf("expected null: %s, %v", result, err)
	}
	values["count"] = raw("100")
	var detail *apiError
	if _, err := calculateProperty(field, values); !errors.As(err, &detail) || detail.code != "calculation_overflow" {
		t.Fatalf("expected range failure: %v", err)
	}
}

func TestMySQLStoredCalculationBackfillAndRecovery(t *testing.T) {
	f := newPlatformMigrationFixture(t)
	row, _ := f.create("STORED", "stored-calculation")
	next := cloneMigrationDefinition(f.d)
	field := c.Property{ID: c.NewID(), Name: "价格合计", DataType: "decimal", Precision: 22, Scale: 3, Nullable: true, ReadOnly: true,
		Calculation: &c.Calculation{Strategy: "stored_sync", Expression: c.CalculationExpression{Op: "add",
			Args: []c.CalculationField{{FieldID: testFieldPrice}, {FieldID: testFieldPrice}}}}}
	next.Schema.Properties = append(next.Schema.Properties, field)
	req := c.PrepareRequest{OperationID: c.NewID(), Definition: next, PreviousDigest: digest(f.d), Digest: digest(next)}
	path := "/data/schemas/" + next.ID + "/instances/" + row.ID
	preview := f.call("POST", "/internal/publications/preview", req, "")
	f.expect(preview, 200)
	if !strings.Contains(preview.Body.String(), "GENERATED ALWAYS") {
		t.Fatal("missing generated column in preview")
	}
	if err := verifyTable(f.ctx, f.engine.DB(), f.d); err != nil {
		t.Fatal(err)
	}

	// Interrupt the ETag backfill after MySQL has committed the generated column.
	table := quote(tableName(f.d.ID))
	trigger := quote(physical("af_fail_", next.ID))
	execDDL := func(ddl string) {
		t.Helper()
		if _, err := f.engine.DB().ExecContext(f.ctx, ddl); err != nil {
			t.Fatal(err)
		}
	}
	execDDL("CREATE TRIGGER " + trigger + " BEFORE UPDATE ON " + table + " FOR EACH ROW SIGNAL SQLSTATE '45000' SET MESSAGE_TEXT='interrupt backfill'")
	f.expect(f.call("POST", "/internal/publications/prepare", req, ""), 503)
	f.expect(f.call("GET", path, nil, ""), 409)
	execDDL("DROP TRIGGER " + trigger)
	column, err := platformAddedColumn(next.Schema, field)
	if err != nil {
		t.Fatal(err)
	}
	// Same type, nullability and storage strategy with a different formula.
	execDDL("ALTER TABLE " + table + " MODIFY COLUMN " + strings.Replace(column, " + ", " - ", 1))
	f.expect(f.call("POST", "/internal/publications/prepare", req, ""), 503)
	execDDL("ALTER TABLE " + table + " MODIFY COLUMN " + column)
	f.expect(f.call("POST", "/internal/publications/prepare", req, ""), 200)
	f.activate(req)
	get := func(want string) c.Instance {
		t.Helper()
		rec := f.call("GET", path, nil, "")
		f.expect(rec, 200)
		var got c.Instance
		if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil || string(got.Values[field.ID]) != want {
			t.Fatalf("unexpected stored field: %s", rec.Body.String())
		}
		return got
	}
	after := get(`"18014398509481986.002"`)
	if after.ETag == row.ETag {
		t.Fatal("backfill kept stale record token")
	}
	f.expect(f.call("POST", "/internal/publications/prepare", req, ""), 200)
	if get(`"18014398509481986.002"`).ETag != after.ETag {
		t.Fatal("replay repeated backfill")
	}
	f.expect(f.call("PATCH", path, c.WriteRequest{Values: map[string]json.RawMessage{field.ID: raw("9.000")}}, after.ETag), 422)
	f.expect(f.call("PATCH", path, c.WriteRequest{Values: map[string]json.RawMessage{testFieldPrice: raw("-0.335")}}, after.ETag), 200)
	after = get(`"-0.670"`)
	q := c.QuerySpec{From: c.Source{SchemaID: next.ID}, Select: []string{field.ID}, Where: &c.Expression{Op: "eq", Field: field.ID, Value: raw("-0.670")},
		OrderBy: []c.Order{{Field: field.ID, Direction: "desc"}}, Page: c.Page{Limit: 1}}
	result := f.call("POST", "/data/query", q, "")
	f.expect(result, 200)
	var page c.QueryResult
	if err := json.Unmarshal(result.Body.Bytes(), &page); err != nil || len(page.Data) != 1 || string(page.Data[0].Values[field.ID]) != `"-0.670"` {
		t.Fatal("stored column projection, filter or sort failed")
	}
	if _, err := compileQuery(next, req.Digest, c.Principal{TenantID: f.d.TenantID}, c.Decision{ReadFields: []string{field.ID}}, q, f.secret); err == nil {
		t.Fatal("hidden operands exposed")
	}
	f.expect(f.call("PATCH", path, c.WriteRequest{Values: map[string]json.RawMessage{testFieldPrice: json.RawMessage("null")}}, after.ETag), 200)
	get("null")
}

func TestMySQLVirtualCalculationProjection(t *testing.T) {
	f := newPlatformMigrationFixture(t)
	row, original := f.create("VIRTUAL", "virtual-1")
	next := cloneMigrationDefinition(f.d)
	calculated := c.Property{ID: c.NewID(), Name: "价格合计", DataType: "decimal", Scale: 3, Precision: 38, ReadOnly: true, Nullable: true,
		Calculation: &c.Calculation{Strategy: "virtual", Expression: c.CalculationExpression{Op: "add",
			Args: []c.CalculationField{{FieldID: testFieldPrice}, {FieldID: testFieldPrice}}}}}
	next.Schema.Properties = append(next.Schema.Properties, calculated)
	invalid := cloneMigrationDefinition(next)
	invalid.Schema.Properties[len(invalid.Schema.Properties)-1].Calculation.Expression.Args[0].FieldID = calculated.ID
	f.expect(f.call("POST", "/internal/publications/preview", c.PrepareRequest{
		OperationID: c.NewID(), Definition: invalid, PreviousDigest: digest(f.d), Digest: digest(invalid),
	}, ""), 422)
	req := c.PrepareRequest{OperationID: c.NewID(), Definition: next, PreviousDigest: digest(f.d), Digest: digest(next)}
	preview := f.call("POST", "/internal/publications/preview", req, "")
	f.expect(preview, 200)
	var plan c.PrepareResult
	if err := json.Unmarshal(preview.Body.Bytes(), &plan); err != nil || len(plan.Statements) != 0 {
		t.Fatal("virtual-only publication must not schedule DDL")
	}
	f.expect(f.call("POST", "/internal/publications/prepare", req, ""), 200)
	f.activate(req)
	instancePath := "/data/schemas/" + next.ID + "/instances"
	got := f.call("GET", instancePath+"/"+row.ID, nil, "")
	f.expect(got, 200)
	var after c.Instance
	if err := json.Unmarshal(got.Body.Bytes(), &after); err != nil || after.ETag != row.ETag || string(after.Values[calculated.ID]) != `"18014398509481986.002"` {
		t.Fatalf("unexpected calculated record: %+v", after)
	}
	q := c.QuerySpec{From: c.Source{SchemaID: next.ID}, Select: []string{calculated.ID}, Page: c.Page{Limit: 1}}
	result := f.call("POST", "/data/query", q, "")
	f.expect(result, 200)
	var page c.QueryResult
	if err := json.Unmarshal(result.Body.Bytes(), &page); err != nil || len(page.Data) != 1 ||
		len(page.Data[0].Values) != 1 || string(page.Data[0].Values[calculated.ID]) != string(after.Values[calculated.ID]) {
		t.Fatal("query failed to project only the calculated field")
	}
	if _, err := compileQuery(next, req.Digest, c.Principal{TenantID: f.d.TenantID, Subject: "test"},
		c.Decision{ReadFields: []string{calculated.ID}}, q, f.secret); err == nil {
		t.Fatal("calculation exposed an unauthorized operand")
	}
	q.OrderBy = []c.Order{{Field: calculated.ID, Direction: "asc"}}
	q.Select = []string{testFieldCode}
	for i, price := range []json.RawMessage{raw("9007199254740993.000"), raw("9007199254740993.002"), json.RawMessage("null")} {
		body := c.WriteRequest{IdempotencyKey: fmt.Sprintf("order-%d", i), Values: map[string]json.RawMessage{
			testFieldCode: raw(fmt.Sprintf("ORDER-%d", i)), testFieldDept: raw("D1"), testFieldPrice: price,
		}}
		f.expect(f.call("POST", instancePath, body, ""), 201)
	}
	q.Where = &c.Expression{Op: "gt", Field: calculated.ID, Value: raw("18014398509481986.000")}
	for _, want := range []string{`"VIRTUAL"`, `"ORDER-1"`} {
		var page c.QueryResult
		res := f.call("POST", "/data/query", q, "")
		f.expect(res, 200)
		if err := json.Unmarshal(res.Body.Bytes(), &page); err != nil || len(page.Data) != 1 ||
			string(page.Data[0].Values[testFieldCode]) != want || len(page.Data[0].Values) != 1 {
			t.Fatalf("unexpected calculated sort page: %+v, want %s", page, want)
		}
		q.Page.Cursor = page.NextCursor
	}
	q.Page.Cursor = ""
	q.Where = nil
	q.OrderBy[0].Direction = "desc"
	for _, want := range []string{`"ORDER-1"`, `"VIRTUAL"`, `"ORDER-0"`, `"ORDER-2"`} {
		var page c.QueryResult
		res := f.call("POST", "/data/query", q, "")
		f.expect(res, 200)
		if err := json.Unmarshal(res.Body.Bytes(), &page); err != nil || len(page.Data) != 1 || string(page.Data[0].Values[testFieldCode]) != want {
			t.Fatalf("unexpected descending sort page: %+v, want %s", page, want)
		}
		q.Page.Cursor = page.NextCursor
	}
	q.Page.Cursor = ""
	q.Where = &c.Expression{Op: "isNotNull", Field: calculated.ID}
	sqlResult := f.call("POST", "/data/query/ontology-sql", c.OntologySQLRequest{
		Text: `SELECT "设备编码" FROM "资产"."设备" WHERE "价格合计" > 18014398509481986.000 ORDER BY "价格合计" ASC LIMIT 1`,
	}, "")
	f.expect(sqlResult, 200)
	var sqlPage c.OntologySQLResult
	if err := json.Unmarshal(sqlResult.Body.Bytes(), &sqlPage); err != nil || len(sqlPage.Data) != 1 ||
		string(sqlPage.Data[0].Values[testFieldCode]) != `"VIRTUAL"` {
		t.Fatalf("OntologySQL did not apply the calculated filter and sort: %+v", sqlPage)
	}
	if _, err := compileQuery(next, req.Digest, c.Principal{TenantID: f.d.TenantID, Subject: "test"},
		c.Decision{ReadFields: []string{calculated.ID, testFieldCode}}, q, f.secret); err == nil {
		t.Fatal("calculated filter accepted a hidden operand")
	}
	if _, err := compileQuery(next, req.Digest, c.Principal{TenantID: f.d.TenantID, Subject: "test"},
		c.Decision{ReadFields: []string{"*"}, RowFilter: q.Where}, q, f.secret); err == nil {
		t.Fatal("calculated authorization filter was accepted")
	}
	narrow := cloneMigrationDefinition(next)
	narrow.Schema.Properties[len(narrow.Schema.Properties)-1].Precision = 20
	if _, err := compileQuery(narrow, req.Digest, c.Principal{TenantID: f.d.TenantID, Subject: "test"},
		c.Decision{ReadFields: []string{"*"}}, q, f.secret); err == nil {
		t.Fatal("query accepted a formula that could overflow its declared output")
	}
	if _, err := buildValues(next.Schema, map[string]json.RawMessage{calculated.ID: raw("10.000")}, nil, []string{"*"}, false); err == nil {
		t.Fatal("calculated field accepted a write")
	}
	f.create("AFTER", "virtual-2")
	f.expect(f.call("POST", instancePath, original, ""), 200)

	added := cloneMigrationDefinition(next)
	replacement := added.Schema.Properties[1]
	replacement.ID, replacement.Name, replacement.Default = c.NewID(), "新采购价", raw("1.000")
	added.Schema.Properties = append(added.Schema.Properties, replacement)
	add := c.PrepareRequest{OperationID: c.NewID(), Definition: added, PreviousDigest: req.Digest, Digest: digest(added)}
	f.expect(f.call("POST", "/internal/publications/prepare", add, ""), 200)
	f.activate(add)

	// A saved cursor belongs to the formula that produced its sort key.
	q.Where, q.Page.Cursor = nil, ""
	first := f.call("POST", "/data/query", q, "")
	f.expect(first, 200)
	var previous c.QueryResult
	if err := json.Unmarshal(first.Body.Bytes(), &previous); err != nil || previous.NextCursor == "" {
		t.Fatal("missing continuation before switching the operand")
	}
	unchanged := f.call("GET", instancePath+"/"+row.ID, nil, "")
	f.expect(unchanged, 200)
	var beforeSwitch c.Instance
	if err := json.Unmarshal(unchanged.Body.Bytes(), &beforeSwitch); err != nil {
		t.Fatal(err)
	}
	switched := cloneMigrationDefinition(added)
	switched.Schema.Properties[len(next.Schema.Properties)-1].Calculation.Expression.Args[0].FieldID = replacement.ID
	change := c.PrepareRequest{OperationID: c.NewID(), Definition: switched, PreviousDigest: add.Digest, Digest: digest(switched)}
	movePreview := f.call("POST", "/internal/publications/preview", change, "")
	f.expect(movePreview, 200)
	if err := json.Unmarshal(movePreview.Body.Bytes(), &plan); err != nil || len(plan.Statements) != 0 {
		t.Fatal("changing a virtual operand returned physical migration statements")
	}
	f.expect(f.call("POST", "/internal/publications/prepare", change, ""), 200)
	f.activate(change)
	q.Page.Cursor = previous.NextCursor
	f.expect(f.call("POST", "/data/query", q, ""), 422)
	newRecord := f.call("GET", instancePath+"/"+row.ID, nil, "")
	f.expect(newRecord, 200)
	var afterSwitch c.Instance
	if err := json.Unmarshal(newRecord.Body.Bytes(), &afterSwitch); err != nil || afterSwitch.ETag != beforeSwitch.ETag ||
		string(afterSwitch.Values[calculated.ID]) != `"9007199254740994.001"` {
		t.Fatalf("unexpected switched calculation: %+v", afterSwitch)
	}
}
