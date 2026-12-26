package data

import (
	"context"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"

	c "github.com/wuhy80/AgentForge-Ontology/contracts"
	"github.com/wuhy80/AgentForge-Ontology/libs/platform"
)

func TestPostgreSQLMappedDataQuality(t *testing.T) {
	// Dedicated sources have a single owner. Keep the matrix serial.
	for _, driver := range []string{"mysql", "postgresql"} {
		for _, isolation := range []string{"dedicated", "column"} {
			t.Run(driver+"/"+isolation, func(t *testing.T) {
				testMappedDataQuality(t, driver, isolation)
			})
		}
	}
}

func testMappedDataQuality(t *testing.T, driver, isolation string) {
	const below, limit, above = "9007199254740993.1233", "9007199254740993.1234", "9007199254740993.1235"
	var assertion, duplicate, hidden c.DataQualityRule
	f := newMappedWritePlatformFixture(t, "postgresql", driver, isolation, "", func(d *c.Definition) {
		amount := d.Schema.Properties[1].ID
		assertion = qualityAssertion("金额上限", amount, "lte", limit, false)
		duplicate = qualityDuplicate("金额重复", amount)
		hidden = qualityAssertion("私有值必填", d.Schema.Properties[2].ID, "isNotNull", nil, false)
		d.Schema.QualityRules = []c.DataQualityRule{assertion, duplicate, hidden}
	})
	f.publishMappedWriteHTTP()
	d := f.current.Definition
	path := "/data/schemas/" + d.ID + "/quality"
	table, err := sourceQuote(driver, d.Schema.StorageBinding.Table)
	if err != nil {
		t.Fatal(err)
	}
	// Seed existing source data without enabling mapped writes. All rows
	// violate the private rule, which the amount-only reader must never see.
	insert := func(tenant, id, code, amount string) {
		t.Helper()
		stmt := "INSERT INTO " + table + " (id,code,amount) VALUES (?,?,?)"
		args := []any{id, code, amount}
		if isolation == "column" {
			stmt = "INSERT INTO " + table + " (id,code,amount,tenant_id) VALUES (?,?,?,?)"
			args = append(args, tenant)
		}
		if _, err := f.db.ExecContext(f.ctx, sourceBind(driver, stmt), args...); err != nil {
			t.Fatal("could not seed isolated mapped quality rows")
		}
	}
	// Assign values in scan order so the first page is clean and the
	// duplicate pair straddles the distinct, out-of-range amount.
	ids := []string{c.NewID(), c.NewID(), c.NewID(), c.NewID()}
	slices.Sort(ids)
	amounts := []string{below, limit, above, limit}
	for i, code := range []string{"A", "B", "C", "D"} {
		insert(d.TenantID, ids[i], code, amounts[i])
	}
	foreign := strings.ToUpper(d.TenantID)
	if isolation == "column" {
		// This row must neither be scanned nor turn A into a duplicate.
		insert(foreign, c.NewID(), "foreign", below)
	}
	r := httptest.NewRequest("POST", path+"/check", strings.NewReader("{}"))
	r = r.WithContext(platform.WithPrincipal(f.ctx, c.Principal{TenantID: foreign, Subject: "source-writer"}))
	w := httptest.NewRecorder()
	f.app.ServeHTTP(w, r)
	f.requireStatus(w, 404)

	check := func(req c.DataQualityCheckRequest) c.DataQualityCheckResult {
		t.Helper()
		resp := f.request("POST", path+"/check", req, "")
		f.requireStatus(resp, 200)
		return mutationDecode[c.DataQualityCheckResult](t, resp)
	}
	// First confirm the rule is active with the fixture's full read grant.
	private := check(c.DataQualityCheckRequest{RuleIDs: []string{hidden.ID}})
	if private.Checked != len(ids) || len(private.Data) != len(ids) || len(private.Fields) != 1 || private.Fields[0].ID != f.hidden {
		t.Fatal("private rule did not inspect exactly the current tenant's rows")
	}
	for i, issue := range private.Data {
		if issue.Instance.ID != ids[i] || !slices.Equal(issue.RuleIDs, []string{hidden.ID}) {
			t.Fatal("private rule matched an unexpected row or included another rule")
		}
	}

	decision := c.Decision{Allow: true, ReadFields: []string{f.amount}, State: "amount-only"}
	revokeOnRecheck := false
	cfg := f.cfg
	cfg.Authorizer = authorizerFunc(func(_ context.Context, p c.Principal, req c.AuthorizationRequest) (c.Decision, error) {
		if p.TenantID != d.TenantID || req.Operation != "instance.query" || req.Kind != c.KindSchema || req.ResourceID != d.ID {
			t.Fatal("quality check used the wrong tenant, operation or schema")
		}
		current := decision
		if revokeOnRecheck {
			decision.Allow = false
		}
		return current, nil
	})
	f.app = NewHandler(cfg)
	checkMetadata := func(schema string, rules []c.DataQualityRule, fields []c.Property) {
		t.Helper()
		if schema != d.ID || len(rules) != 2 || rules[0].ID != assertion.ID || rules[1].ID != duplicate.ID ||
			len(fields) != 1 || fields[0].ID != f.amount || fields[0].Mapping != nil {
			t.Fatal("quality metadata must expose only readable rules and safe input fields")
		}
	}
	catalog := f.request("GET", path, nil, "")
	f.requireStatus(catalog, 200)
	visible := mutationDecode[c.DataQualityCatalog](t, catalog)
	checkMetadata(visible.SchemaID, visible.Rules, visible.Fields)
	reject := func(req c.DataQualityCheckRequest, code string) {
		t.Helper()
		resp := f.request("POST", path+"/check", req, "")
		f.requireStatus(resp, 422)
		if mutationDecode[c.Error](t, resp).Code != code || strings.Contains(resp.Body.String(), hidden.ID) {
			t.Fatalf("expected %s without disclosing hidden rules", code)
		}
	}
	for _, id := range []string{hidden.ID, c.NewID()} {
		reject(c.DataQualityCheckRequest{RuleIDs: []string{id}}, "quality_rule_unavailable")
	}

	var cursor, firstCursor string
	for i, want := range []string{"", duplicate.ID, assertion.ID, duplicate.ID} {
		page := check(c.DataQualityCheckRequest{Limit: 1, Cursor: cursor})
		checkMetadata(page.SchemaID, page.Rules, page.Fields)
		more := i+1 < len(ids)
		if page.Checked != 1 || page.HasMore != more || (page.NextCursor != "") != more {
			t.Fatalf("wrong mapped scan count or continuation on page %d", i+1)
		}
		cursor = page.NextCursor
		if want == "" {
			if len(page.Data) != 0 {
				t.Fatal("clean first page reported a false duplicate or hidden rule")
			}
			firstCursor = cursor
			continue
		}
		if len(page.Data) != 1 || !slices.Equal(page.Data[0].RuleIDs, []string{want}) {
			t.Fatalf("wrong quality issue on page %d", i+1)
		}
		row := page.Data[0].Instance
		if row.SchemaID != d.ID || row.ID != ids[i] || len(row.Values) != 1 || string(row.Values[f.amount]) != strconvQuote(amounts[i]) {
			t.Fatalf("wrong mapped identity, decimal precision or field projection on page %d", i+1)
		}
	}

	only := c.DataQualityCheckRequest{RuleIDs: []string{duplicate.ID}}
	reject(c.DataQualityCheckRequest{RuleIDs: only.RuleIDs, Limit: 1, Cursor: firstCursor}, "invalid_cursor")
	pair := check(only)
	if pair.Checked != 4 || len(pair.Rules) != 1 || pair.Rules[0].ID != duplicate.ID || len(pair.Data) != 2 ||
		pair.Data[0].Instance.ID != ids[1] || pair.Data[1].Instance.ID != ids[3] {
		t.Fatal("explicit duplicate check did not return exactly the matching pair")
	}
	// Hide D through an unprojected policy column. B must lose its match.
	decision.RowFilter = &c.Expression{Op: "ne", Field: f.code, Value: raw("D")}
	reject(c.DataQualityCheckRequest{Limit: 1, Cursor: firstCursor}, "invalid_cursor")
	if filtered := check(only); filtered.Checked != 3 || len(filtered.Data) != 0 {
		t.Fatal("hidden row affected the scan or duplicate candidates")
	}

	revokeOnRecheck = true
	denied := f.request("POST", path+"/check", c.DataQualityCheckRequest{}, "")
	f.requireStatus(denied, 403)
	if strings.Contains(denied.Body.String(), above) || strings.Contains(denied.Body.String(), assertion.ID) {
		t.Fatal("revoked query permission disclosed computed quality results")
	}
	f.requireStatus(f.request("GET", path, nil, ""), 403)
}
