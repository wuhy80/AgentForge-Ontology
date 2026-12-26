package data

import (
	"bytes"
	"context"
	"database/sql"
	"database/sql/driver"
	"encoding/json"
	"net/http/httptest"
	"reflect"
	"strconv"
	"strings"
	"testing"

	c "github.com/wuhy80/AgentForge-Ontology/contracts"
	"github.com/wuhy80/AgentForge-Ontology/libs/platform"
)

func qualityAssertion(name, field, op string, value any, enforce bool) c.DataQualityRule {
	condition := &c.Expression{Field: field, Op: op}
	if value != nil {
		condition.Value = raw(value)
	}
	return c.DataQualityRule{ID: c.NewID(), Name: name, Kind: "assertion", Condition: condition, Enforce: enforce}
}

func qualityDuplicate(name string, fields ...string) c.DataQualityRule {
	return c.DataQualityRule{ID: c.NewID(), Name: name, Kind: "duplicate", FieldIDs: fields}
}

func setFixtureQuality(t *testing.T, f *mutationFixture, rules []c.DataQualityRule) {
	t.Helper()
	f.current.Definition.Schema.QualityRules = rules
	f.current.ETag = digest(f.current.Definition)
	encoded, _ := json.Marshal(f.current.Definition)
	if _, err := f.engine.DB().Exec(f.core.platformBind("UPDATE af_data_gates SET digest=?,definition=? WHERE tenant_id=? AND definition_id=?"), f.current.ETag, string(encoded), f.p.TenantID, f.current.Definition.ID); err != nil {
		t.Fatal(err)
	}
}

func createQualityRecord(t *testing.T, f *mutationFixture, code, department string, price any) c.Instance {
	t.Helper()
	return mutationDecode[c.Instance](t, f.call("POST", "/instances", c.WriteRequest{IdempotencyKey: c.NewID(), Values: map[string]json.RawMessage{
		testFieldCode: raw(code), testFieldDept: raw(department), testFieldPrice: raw(price),
	}}, "", 201))
}

func TestMySQLDataQualityScopePrecisionAndCorrection(t *testing.T) {
	testDataQualityScopePrecisionAndCorrection(t, "mysql")
}

func TestPostgreSQLDataQualityScopePrecisionAndCorrection(t *testing.T) {
	testDataQualityScopePrecisionAndCorrection(t, "postgresql")
}

func testDataQualityScopePrecisionAndCorrection(t *testing.T, driver string) {
	assertion := qualityAssertion("精确下界", testFieldPrice, "gt", "9007199254740993.001", false)
	duplicate := qualityDuplicate("部门重复", testFieldDept)
	f := newPlatformMutationFixture(t, driver, func(d *c.Definition) {
		d.Schema.Properties[1].Precision = 24
		d.Schema.QualityRules = []c.DataQualityRule{assertion, duplicate}
	})
	first := createQualityRecord(t, f, "A", "D1", "9007199254740993.002")
	second := createQualityRecord(t, f, "B", "D1", "9007199254740993.003")
	third := createQualityRecord(t, f, "C", "D2", nil)
	createQualityRecord(t, f, "D", "D3", "9007199254740993.004")
	catalog := mutationDecode[c.DataQualityCatalog](t, f.call("GET", "/quality", nil, "", 200))
	if len(catalog.Rules) != 2 || len(catalog.Fields) != 2 || catalog.Fields[0].Mapping != nil {
		t.Fatal("quality catalog must expose only safe required fields")
	}
	pending := map[string]struct {
		rule  string
		price json.RawMessage
	}{
		first.ID:  {duplicate.ID, raw("9007199254740993.002")},
		second.ID: {duplicate.ID, raw("9007199254740993.003")},
		third.ID:  {assertion.ID, raw(nil)},
	}
	var cursor string
	for i := 0; i < 4; i++ {
		page := mutationDecode[c.DataQualityCheckResult](t, f.call("POST", "/quality/check", c.DataQualityCheckRequest{Limit: 1, Cursor: cursor}, "", 200))
		if page.Checked != 1 || len(page.Data) > 1 || page.HasMore != (i < 3) || (page.NextCursor != "") != page.HasMore {
			t.Fatalf("unexpected quality pagination at page %d", i)
		}
		for _, issue := range page.Data {
			want, ok := pending[issue.Instance.ID]
			if !ok || len(issue.RuleIDs) != 1 || issue.RuleIDs[0] != want.rule {
				t.Fatal("unexpected, repeated or misclassified quality issue")
			}
			if len(issue.Instance.Values) != 2 || issue.Instance.Values[testFieldDept] == nil {
				t.Fatal("quality issues must only project rule inputs")
			}
			if !bytes.Equal(issue.Instance.Values[testFieldPrice], want.price) {
				t.Fatal("quality scan changed an exact decimal or NULL")
			}
			delete(pending, issue.Instance.ID)
		}
		cursor = page.NextCursor
	}
	if len(pending) != 0 {
		t.Fatal("quality scan missed a duplicate or NULL across pages")
	}
	only := mutationDecode[c.DataQualityCheckResult](t, f.call("POST", "/quality/check", c.DataQualityCheckRequest{RuleIDs: []string{assertion.ID}}, "", 200))
	if len(only.Rules) != 1 || only.Rules[0].ID != assertion.ID || len(only.Data) != 1 || only.Data[0].Instance.ID != third.ID {
		t.Fatal("explicit rule selection included another rule")
	}
	f.policy["instance.query"] = c.Decision{Allow: true, ReadFields: []string{"*"}, State: "A-only", RowFilter: &c.Expression{Op: "eq", Field: testFieldCode, Value: raw("A")}}
	visible := mutationDecode[c.DataQualityCheckResult](t, f.call("POST", "/quality/check", c.DataQualityCheckRequest{RuleIDs: []string{duplicate.ID}}, "", 200))
	if visible.Checked != 1 || len(visible.Data) != 0 {
		t.Fatal("duplicate check inferred a hidden department match")
	}
	delete(f.policy, "instance.query")
	f.call("PATCH", "/instances/"+second.ID, c.WriteRequest{Values: map[string]json.RawMessage{testFieldDept: raw("D4")}}, second.ETag, 200)
	f.call("PATCH", "/instances/"+third.ID, c.WriteRequest{Values: map[string]json.RawMessage{testFieldPrice: raw("9007199254740993.005")}}, third.ETag, 200)
	clean := mutationDecode[c.DataQualityCheckResult](t, f.call("POST", "/quality/check", c.DataQualityCheckRequest{}, "", 200))
	if clean.Checked != 4 || clean.HasMore || len(clean.Data) != 0 {
		t.Fatal("fresh check did not observe corrected values")
	}
}

func TestMySQLDataQualityHiddenRulesRowsAndCursor(t *testing.T) {
	testDataQualityHiddenRulesRowsAndCursor(t, "mysql")
}

func TestPostgreSQLDataQualityHiddenRulesRowsAndCursor(t *testing.T) {
	testDataQualityHiddenRulesRowsAndCursor(t, "postgresql")
}

func testDataQualityHiddenRulesRowsAndCursor(t *testing.T, driver string) {
	assertion := qualityAssertion("部门要求", testFieldDept, "eq", "D1", false)
	duplicate := qualityDuplicate("编码与部门", testFieldCode, testFieldDept)
	f := newPlatformMutationFixture(t, driver, func(d *c.Definition) { d.Schema.QualityRules = []c.DataQualityRule{assertion, duplicate} })
	a := createQualityRecord(t, f, "A", "D1", nil)
	b := createQualityRecord(t, f, "B", "D1", nil)
	later, visibleCode := b, "A"
	if a.ID > b.ID {
		later, visibleCode = a, "B"
	}
	f.call("PATCH", "/instances/"+later.ID, c.WriteRequest{Values: map[string]json.RawMessage{testFieldDept: raw("D2")}}, later.ETag, 200)
	first := mutationDecode[c.DataQualityCheckResult](t, f.call("POST", "/quality/check", c.DataQualityCheckRequest{Limit: 1}, "", 200))
	if first.Checked != 1 || len(first.Data) != 0 || !first.HasMore || first.NextCursor == "" {
		t.Fatal("clean scanned page must retain continuation")
	}
	second := mutationDecode[c.DataQualityCheckResult](t, f.call("POST", "/quality/check", c.DataQualityCheckRequest{Limit: 1, Cursor: first.NextCursor}, "", 200))
	if second.Checked != 1 || len(second.Data) != 1 || second.Data[0].Instance.ID != later.ID || second.HasMore || second.NextCursor != "" {
		t.Fatal("quality continuation lost the later invalid record")
	}
	rejectCursor := func(rules ...string) {
		t.Helper()
		req := c.DataQualityCheckRequest{Limit: 1, Cursor: first.NextCursor, RuleIDs: rules}
		if mutationDecode[c.Error](t, f.call("POST", "/quality/check", req, "", 422)).Code != "invalid_cursor" {
			t.Fatal("changed rules or authorization did not invalidate the cursor")
		}
	}
	rejectCursor(assertion.ID)
	f.policy["instance.query"] = c.Decision{Allow: true, ReadFields: []string{testFieldCode}, State: "only-code"}
	cat := mutationDecode[c.DataQualityCatalog](t, f.call("GET", "/quality", nil, "", 200))
	if len(cat.Rules) != 0 || len(cat.Fields) != 0 {
		t.Fatal("hidden dependency disclosed its quality rule")
	}
	for _, id := range []string{assertion.ID, c.NewID()} {
		req := c.DataQualityCheckRequest{RuleIDs: []string{id}}
		if mutationDecode[c.Error](t, f.call("POST", "/quality/check", req, "", 422)).Code != "quality_rule_unavailable" {
			t.Fatal("hidden and unknown quality rules must be indistinguishable")
		}
	}
	rejectCursor()
	f.policy["instance.query"] = c.Decision{Allow: true, ReadFields: []string{"*"}, State: "D1-only", RowFilter: &c.Expression{Op: "eq", Field: testFieldDept, Value: raw("D1")}}
	rejectCursor()
	visible := mutationDecode[c.DataQualityCheckResult](t, f.call("POST", "/quality/check", c.DataQualityCheckRequest{}, "", 200))
	if visible.Checked != 1 || len(visible.Data) != 0 {
		t.Fatal("invisible row entered quality inspection")
	}
	insert := "INSERT INTO " + quote(tableName(f.current.Definition.ID)) + " (tenant_id,id,etag," + quote(columnName(testFieldCode)) + "," + quote(columnName(testFieldDept)) + ") VALUES (?,?,?,?,?)"
	if _, err := f.engine.DB().ExecContext(t.Context(), f.core.managedSQL(insert), "foreign-tenant", c.NewID(), c.NewID(), visibleCode, "D1"); err != nil {
		t.Fatal(err)
	}
	visible = mutationDecode[c.DataQualityCheckResult](t, f.call("POST", "/quality/check", c.DataQualityCheckRequest{}, "", 200))
	if visible.Checked != 1 || len(visible.Data) != 0 {
		t.Fatal("foreign tenant affected duplicate result")
	}
}

func TestMySQLDataQualityEnforcementRollbackReplayAndDelete(t *testing.T) {
	testDataQualityEnforcementRollbackReplayAndDelete(t, "mysql")
}

func TestPostgreSQLDataQualityEnforcementRollbackReplayAndDelete(t *testing.T) {
	testDataQualityEnforcementRollbackReplayAndDelete(t, "postgresql")
}

func testDataQualityEnforcementRollbackReplayAndDelete(t *testing.T, driver string) {
	rule := qualityAssertion("部门要求", testFieldDept, "eq", "D1", false)
	f := newPlatformMutationFixture(t, driver, func(d *c.Definition) { d.Schema.QualityRules = []c.DataQualityRule{rule} })
	oldRequest := c.WriteRequest{IdempotencyKey: c.NewID(), Values: map[string]json.RawMessage{testFieldCode: raw("old"), testFieldDept: raw("D2")}}
	old := mutationDecode[c.Instance](t, f.call("POST", "/instances", oldRequest, "", 201))
	good := f.create("good")
	rule.Enforce = true
	setFixtureQuality(t, f, []c.DataQualityRule{rule})
	db := managedMutationTest{t: t, db: f.engine.DB(), postgres: f.core.platformPostgres(), d: f.current.Definition}
	db.effects(2, 2, 2, 0)
	reject := func(method, path string, body any, etag string) {
		t.Helper()
		if mutationDecode[c.Error](t, f.call(method, path, body, etag, 422)).Code != "quality_violation" {
			t.Fatal("expected enforcement of the department rule")
		}
	}
	reject("POST", "/instances", c.WriteRequest{IdempotencyKey: c.NewID(), Values: map[string]json.RawMessage{testFieldCode: raw("invalid"), testFieldDept: raw("D2")}}, "")
	reject("PATCH", "/instances/"+good.ID, c.WriteRequest{Values: map[string]json.RawMessage{testFieldDept: raw("D2")}}, good.ETag)
	batch := c.BulkWriteRequest{IdempotencyKey: c.NewID(), Items: []c.BulkWriteItem{
		{ClientKey: "first", ID: good.ID, IfMatch: strconv.Quote(good.ETag), Values: map[string]json.RawMessage{testFieldPrice: raw("1.000")}},
		{ClientKey: "second", ID: old.ID, IfMatch: strconv.Quote(old.ETag), Values: map[string]json.RawMessage{testFieldPrice: raw("2.000")}},
	}}
	reject("POST", "/instances/bulk-update", batch, "")
	// Try both failure positions. The engine processes rows in ID order, so
	// one batch must roll back an earlier successful update for either order.
	batch.IdempotencyKey = c.NewID()
	batch.Items[0].Values[testFieldDept] = raw("D2")
	batch.Items[1].Values[testFieldDept] = raw("D1")
	reject("POST", "/instances/bulk-update", batch, "")
	db.effects(2, 2, 2, 0)
	for _, before := range []c.Instance{good, old} {
		after := mutationDecode[c.Instance](t, f.call("GET", "/instances/"+before.ID, nil, "", 200))
		if !reflect.DeepEqual(after, before) {
			t.Fatal("failed quality validation changed a row or its ETag")
		}
	}
	replayed := mutationDecode[c.Instance](t, f.call("POST", "/instances", oldRequest, "", 200))
	if !reflect.DeepEqual(replayed, old) {
		t.Fatal("new quality rules changed or reexecuted an already committed request")
	}
	db.effects(2, 2, 2, 0)
	f.policy["instance.patch"] = c.Decision{Allow: true, ReadFields: []string{testFieldCode}, WriteFields: []string{"*"}, State: "hidden-rule"}
	denied := f.call("PATCH", "/instances/"+good.ID, c.WriteRequest{Values: map[string]json.RawMessage{testFieldPrice: raw("3.000")}}, good.ETag, 403)
	if mutationDecode[c.Error](t, denied).Code != "quality_field_forbidden" || strings.Contains(denied.Body.String(), rule.ID) {
		t.Fatal("a hidden rule input must block the write without disclosing the rule")
	}
	delete(f.policy, "instance.patch")
	f.call("DELETE", "/instances/"+old.ID, nil, old.ETag, 204)
	f.call("GET", "/instances/"+old.ID, nil, "", 404)
	db.effects(1, 3, 2, 0)
}

func TestMySQLDataQualityFileWritesUseEnforcement(t *testing.T) {
	fileID := c.NewID()
	f := newMutationFixture(t, func(d *c.Definition) {
		d.Schema.Properties = append(d.Schema.Properties, c.Property{ID: fileID, Name: "附件", DataType: "longtext", Nullable: true, FileKind: c.FilePropertyAttachment})
	})
	old := createQualityRecord(t, f, "file-old", "D2", nil)
	setFixtureQuality(t, f, []c.DataQualityRule{qualityAssertion("部门要求", testFieldDept, "eq", "D1", true)})
	counts := f.counts()
	r := httptest.NewRequest("PUT", "/data/schemas/"+f.current.Definition.ID+"/instances/"+old.ID+"/files/"+fileID+"?name=proof.txt", bytes.NewReader([]byte("synthetic evidence")))
	r.Header.Set("If-Match", strconv.Quote(old.ETag))
	r = r.WithContext(platform.WithPrincipal(context.Background(), f.p))
	w := httptest.NewRecorder()
	f.handler.ServeHTTP(w, r)
	if w.Code != 422 || !strings.Contains(w.Body.String(), "quality_violation") || f.counts() != counts {
		t.Fatalf("file write bypassed quality rule: %d %s", w.Code, w.Body)
	}
	var files int
	if err := f.engine.DB().QueryRow("SELECT COUNT(*) FROM af_data_property_files WHERE tenant_id=?", f.p.TenantID).Scan(&files); err != nil || files != 0 {
		t.Fatal("failed file mutation retained content")
	}
}

func TestDataQualityBudgetCountsValidScannedRows(t *testing.T) {
	fields := []c.Property{{ID: c.NewID(), Name: "正文一", DataType: "text"}, {ID: c.NewID(), Name: "正文二", DataType: "text"}}
	rule := qualityAssertion("非空正文", fields[0].ID, "isNotNull", nil, false)
	fixture := &resourceBudgetRows{catalogFixtureRows: &catalogFixtureRows{columns: []string{"id", "etag", "text1", "text2", "failed"}}}
	body := strings.Repeat("a", 60000)
	for i := 0; i < 100; i++ {
		fixture.values = append(fixture.values, []driver.Value{c.NewID(), c.NewID(), body, body, int64(0)})
	}
	db := sql.OpenDB(&catalogFixtureConnector{query: func(string) (driver.Rows, error) { return fixture, nil }})
	defer db.Close()
	rows, err := db.QueryContext(context.Background(), "synthetic quality input")
	if err != nil {
		t.Fatal(err)
	}
	result, _, err := readQualityRows(rows, qualitySource{current: c.CurrentDefinition{Definition: c.Definition{ID: c.NewID()}}}, []c.DataQualityRule{rule}, fields, 100)
	rows.Close()
	failure, ok := err.(*apiError)
	if !ok || failure.code != "response_budget" || result.Checked >= 100 || len(result.Data) != 0 || fixture.position >= 100 || !fixture.closed {
		t.Fatalf("valid rows bypassed read budget: checked=%d read=%d error=%v", result.Checked, fixture.position, err)
	}
}

func TestMySQLDataQualityRechecksAuthorization(t *testing.T) {
	testDataQualityRechecksAuthorization(t, "mysql")
}

func TestPostgreSQLDataQualityRechecksAuthorization(t *testing.T) {
	testDataQualityRechecksAuthorization(t, "postgresql")
}

func testDataQualityRechecksAuthorization(t *testing.T, driver string) {
	rule := qualityAssertion("部门要求", testFieldDept, "eq", "D1", false)
	f := newPlatformMutationFixture(t, driver, func(d *c.Definition) { d.Schema.QualityRules = []c.DataQualityRule{rule} })
	row := createQualityRecord(t, f, "first", "D2", nil)
	checks := 0
	f.core.cfg.Authorizer = authorizerFunc(func(_ context.Context, _ c.Principal, request c.AuthorizationRequest) (c.Decision, error) {
		if request.Operation == "instance.query" {
			checks++
			if checks > 1 {
				return c.Decision{Allow: false, State: "revoked"}, nil
			}
		}
		return c.Decision{Allow: true, ReadFields: []string{"*"}, State: "permitted"}, nil
	})
	f.handler = NewHandler(f.core.cfg)
	response := f.call("POST", "/quality/check", c.DataQualityCheckRequest{}, "", 403)
	if checks < 2 {
		t.Fatal("quality results were not reauthorized")
	}
	body := response.Body.String()
	if strings.Contains(body, "D2") || strings.Contains(body, rule.ID) || strings.Contains(body, row.ID) {
		t.Fatal("revoked quality response leaked computed results")
	}
}

func TestDataQualityCursorBindsRulesAndAuthority(t *testing.T) {
	d := testDefinition()
	rule := qualityDuplicate("部门重复", testFieldDept)
	d.Schema.QualityRules = []c.DataQualityRule{rule}
	current := c.CurrentDefinition{Definition: d, ETag: digest(d)}
	p := c.Principal{TenantID: d.TenantID, Subject: "quality-reader"}
	decision := c.Decision{Allow: true, ReadFields: []string{"*"}, State: "quality-policy"}
	source := qualitySource{name: quote(tableName(d.ID)), driver: "mysql", current: current}
	secret := strings.Repeat("q", 32)
	request := c.DataQualityCheckRequest{Limit: 1}
	_, _, fingerprint, err := compileQualityQuery(source, p, decision, []c.DataQualityRule{rule}, []c.Property{d.Schema.Properties[2]}, request, secret)
	if err != nil {
		t.Fatal(err)
	}
	request.Cursor, err = signCursor(secret, pageCursor{Fingerprint: fingerprint, TenantID: p.TenantID, Subject: p.Subject, SchemaID: d.ID, Digest: current.ETag, Authorization: digest(decision), LastID: c.NewID(), Expires: 9999999999})
	if err != nil {
		t.Fatal(err)
	}
	if _, _, _, err := compileQualityQuery(source, p, decision, []c.DataQualityRule{rule}, []c.Property{d.Schema.Properties[2]}, request, secret); err != nil {
		t.Fatal("unchanged continuation was rejected", err)
	}
	postgres := source
	postgres.driver = "postgresql"
	if _, _, _, err := compileQualityQuery(postgres, p, decision, []c.DataQualityRule{rule}, nil, request, secret); err == nil {
		t.Fatal("old cursor accepted another platform")
	}
	changed := decision
	changed.State = "new-policy"
	if _, _, _, err := compileQualityQuery(source, p, changed, []c.DataQualityRule{rule}, nil, request, secret); err == nil {
		t.Fatal("old cursor accepted changed authority")
	}
	changedRule := rule
	changedRule.Name = "新规则名"
	if _, _, _, err := compileQualityQuery(source, p, decision, []c.DataQualityRule{changedRule}, nil, request, secret); err == nil {
		t.Fatal("old cursor accepted changed rules")
	}
	p.Subject = "another-reader"
	if _, _, _, err := compileQualityQuery(source, p, decision, []c.DataQualityRule{rule}, nil, request, secret); err == nil {
		t.Fatal("old cursor accepted another subject")
	}
}
