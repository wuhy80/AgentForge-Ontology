package integration_test

import (
	"encoding/json"
	"slices"
	"testing"

	c "github.com/wuhy80/AgentForge-Ontology/contracts"
)

// Local wire fixtures deliberately exercise the public JSON contract without
// sharing the implementation's quality-rule validation helpers.
type qualityTestRule struct {
	ID        string        `json:"id"`
	Name      string        `json:"name"`
	Kind      string        `json:"kind"`
	Condition *c.Expression `json:"condition,omitempty"`
	FieldIDs  []string      `json:"fieldIds,omitempty"`
	Enforce   bool          `json:"enforce,omitempty"`
}

type qualityTestCatalog struct {
	SchemaID string            `json:"schemaId"`
	Rules    []qualityTestRule `json:"rules"`
	Fields   []c.Property      `json:"fields"`
}

type qualityTestResult struct {
	qualityTestCatalog
	Data []struct {
		Instance c.Instance `json:"instance"`
		RuleIDs  []string   `json:"ruleIds"`
	} `json:"data"`
	Checked    int    `json:"checked"`
	HasMore    bool   `json:"hasMore"`
	NextCursor string `json:"nextCursor,omitempty"`
}

func withQualityTestRules(t *testing.T, d c.Definition, rules []qualityTestRule) c.Definition {
	t.Helper()
	wire, err := json.Marshal(d.Schema)
	if err != nil {
		t.Fatal("encode quality fixture schema")
	}
	var fields map[string]json.RawMessage
	if json.Unmarshal(wire, &fields) != nil {
		t.Fatal("decode quality fixture schema")
	}
	fields["qualityRules"], err = json.Marshal(rules)
	if err != nil {
		t.Fatal("encode quality fixture rules")
	}
	wire, err = json.Marshal(fields)
	if err != nil || json.Unmarshal(wire, d.Schema) != nil {
		t.Fatal("attach quality fixture rules")
	}
	return d
}

func verifyDataQuality(t *testing.T, admin, foreign *publicSecurityHTTP, meta, base, tenant, password string,
	login func(string, string) *publicSecurityHTTP, publish func(c.Definition) c.CurrentDefinition) {
	code, amount, visibility, secret := c.NewID(), c.NewID(), c.NewID(), c.NewID()
	amountRule, duplicateRule, nullDuplicateRule, secretRule := c.NewID(), c.NewID(), c.NewID(), c.NewID()
	rules := []qualityTestRule{
		{ID: amountRule, Name: "金额达到业务下限", Kind: "assertion", Condition: &c.Expression{Op: "or", Args: []c.Expression{
			{Op: "isNull", Field: amount}, {Op: "gte", Field: amount, Value: raw("9007199254740993.001")},
		}}},
		{ID: duplicateRule, Name: "编码不重复", Kind: "duplicate", FieldIDs: []string{code}},
		{ID: nullDuplicateRule, Name: "非空金额不重复", Kind: "duplicate", FieldIDs: []string{amount}},
		{ID: secretRule, Name: "备注不得为空", Kind: "assertion", Condition: &c.Expression{Op: "isNotNull", Field: secret}},
	}
	model := publish(withQualityTestRules(t, c.Definition{Kind: c.KindSchema, Name: "数据质量对象", Schema: &c.Schema{
		Mode: "schema_2_db", StorageLayout: "single", Properties: []c.Property{
			{ID: code, Name: "编码", DataType: "string", Required: true},
			{ID: amount, Name: "金额", DataType: "decimal", Precision: 24, Scale: 3, Nullable: true},
			{ID: visibility, Name: "可见范围", DataType: "string", Required: true},
			{ID: secret, Name: "受限备注", DataType: "string", Nullable: true},
		},
	}}, rules))
	schema := model.Definition.ID
	instances := base + "/data/schemas/" + schema + "/instances"
	quality := base + "/data/schemas/" + schema + "/quality"
	match := func(etag string) map[string]string { return map[string]string{"If-Match": `"` + etag + `"`} }
	values := func(value, price, scope string) map[string]json.RawMessage {
		p := json.RawMessage("null")
		if price != "" {
			p = raw(price)
		}
		return map[string]json.RawMessage{code: raw(value), amount: p, visibility: raw(scope), secret: raw("受限内容")}
	}
	ids := []string{
		"10000000-0000-4000-8000-000000000001", "10000000-0000-4000-8000-000000000002",
		"10000000-0000-4000-8000-000000000003", "10000000-0000-4000-8000-000000000004",
		"10000000-0000-4000-8000-000000000005",
	}
	seed := []map[string]json.RawMessage{
		values("重复编码", "9007199254740993.000", "public"), values("重复编码", "9007199254740993.001", "public"),
		values("仅与隐藏记录重复", "", "public"), values("仅与隐藏记录重复", "", "private"),
		values("独立编码", "", "public"),
	}
	for i, id := range ids {
		admin.request("POST", instances+"/upsert", c.UpsertRequest{Match: c.WriteMatch{ID: id}, Values: seed[i], IdempotencyKey: c.NewID()}, nil, 201, nil)
	}
	var all qualityTestCatalog
	admin.request("GET", quality, nil, nil, 200, &all)
	if all.SchemaID != schema || len(all.Rules) != 4 {
		t.Fatal("published quality rules were not exposed to the authorized administrator")
	}
	foreign.request("GET", quality, nil, nil, 404, nil)
	foreign.request("POST", quality+"/check", map[string]any{}, nil, 404, nil)

	var role c.Role
	admin.request("POST", meta+"/metadata/admin/roles", c.RoleInput{Name: "质量检查角色"}, nil, 201, &role)
	admin.request("POST", meta+"/metadata/admin/users", c.UserInput{Username: "quality-reader", DisplayName: "质量检查员", Password: password, Enabled: true, RoleIDs: []string{role.ID}}, nil, 201, nil)
	readFields := []string{code, amount, visibility}
	visible := &c.Expression{Op: "eq", Field: visibility, Value: raw("public")}
	grant := func(operation string) c.PermissionRule {
		return c.PermissionRule{ID: c.NewID(), RoleID: role.ID, Effect: "allow", Operation: operation, ResourceID: schema,
			ReadFields: slices.Clone(readFields), WriteFields: slices.Clone(readFields), RowFilter: visible}
	}
	query, read, patch := grant("instance.query"), grant("instance.read"), grant("instance.patch")
	patch.NewRowFilter = visible
	var policy c.PolicyRecord
	admin.request("GET", meta+"/metadata/admin/policy", nil, nil, 200, &policy)
	policy.Current.Rules = append(policy.Current.Rules, query, read, patch)
	savePolicy := func() {
		headers := admin.request("PUT", meta+"/metadata/admin/policy", policy.Current, match(policy.ETag), 200, nil)
		admin.request("POST", meta+"/metadata/admin/policy/publish", nil, map[string]string{"If-Match": headers.Get("ETag")}, 200, nil)
		admin.request("GET", meta+"/metadata/admin/policy", nil, nil, 200, &policy)
	}
	savePolicy()
	reader := login(tenant, "quality-reader")
	reader.t = t
	var catalog qualityTestCatalog
	reader.request("GET", quality, nil, nil, 200, &catalog)
	if len(catalog.Rules) != 3 || slices.ContainsFunc(catalog.Rules, func(rule qualityTestRule) bool { return rule.ID == secretRule }) ||
		slices.ContainsFunc(catalog.Fields, func(field c.Property) bool { return field.ID == secret }) {
		t.Fatal("quality catalog exposed a rule or field outside the query grant")
	}
	reader.request("POST", quality+"/check", map[string]any{"ruleIds": []string{secretRule}}, nil, 422, nil)
	reader.request("POST", quality+"/check", map[string]any{"ruleIds": []string{c.NewID()}}, nil, 422, nil)
	reader.request("POST", quality+"/check", map[string]any{"limit": 101}, nil, 422, nil)
	withoutCSRF := *reader
	withoutCSRF.csrf = ""
	withoutCSRF.request("POST", quality+"/check", map[string]any{}, nil, 403, nil)

	var first qualityTestResult
	reader.request("POST", quality+"/check", map[string]any{"limit": 1}, nil, 200, &first)
	if first.Checked != 1 || !first.HasMore || first.NextCursor == "" || len(first.Data) != 1 || first.Data[0].Instance.ID != ids[0] ||
		!slices.Contains(first.Data[0].RuleIDs, amountRule) || !slices.Contains(first.Data[0].RuleIDs, duplicateRule) ||
		string(first.Data[0].Instance.Values[amount]) != `"9007199254740993.000"` || len(first.Data[0].Instance.Values[secret]) != 0 {
		t.Fatal("quality check did not preserve precise values or detect an authorized duplicate outside the first page")
	}
	oldCursor := first.NextCursor
	reader.request("POST", quality+"/check", map[string]any{"limit": 2, "cursor": oldCursor}, nil, 422, nil)
	checked, issues, emptyContinuation := first.Checked, len(first.Data), false
	cursor := first.NextCursor
	for pages := 0; cursor != ""; pages++ {
		if pages > 5 {
			t.Fatal("quality cursor did not terminate")
		}
		var next qualityTestResult
		reader.request("POST", quality+"/check", map[string]any{"limit": 1, "cursor": cursor}, nil, 200, &next)
		checked, issues = checked+next.Checked, issues+len(next.Data)
		emptyContinuation = emptyContinuation || len(next.Data) == 0 && next.HasMore
		for _, issue := range next.Data {
			if issue.Instance.ID == ids[2] || issue.Instance.ID == ids[3] || slices.Contains(issue.RuleIDs, secretRule) {
				t.Fatal("hidden duplicate or quality rule expanded the reader's scope")
			}
		}
		if next.HasMore && next.NextCursor == "" || !next.HasMore && next.NextCursor != "" {
			t.Fatal("quality continuation was inconsistent")
		}
		cursor = next.NextCursor
	}
	if checked != 4 || issues != 2 || !emptyContinuation {
		t.Fatal("quality pagination skipped visible records or treated an empty page as completion")
	}
	// A fresh check after a normal authorized edit must reflect the new row,
	// without persisting stale anomalies or using a privileged repair identity.
	var row c.Instance
	reader.request("GET", instances+"/"+ids[0], nil, nil, 200, &row)
	reader.request("PATCH", instances+"/"+ids[0], c.WriteRequest{Values: map[string]json.RawMessage{code: raw("已修正编码"), amount: raw("9007199254740993.002")}}, match(row.ETag), 200, &row)
	var repaired qualityTestResult
	reader.request("POST", quality+"/check", map[string]any{"limit": 100}, nil, 200, &repaired)
	if repaired.Checked != 4 || repaired.HasMore || len(repaired.Data) != 0 {
		t.Fatal("quality recheck retained repaired or hidden anomalies")
	}

	// Only changing runtime quality rules retains existing records. The old
	// committed receipt can still be read; new invalid writes are rejected.
	legacyIntent := c.WriteRequest{Values: values("旧回执记录", "9007199254740993.000", "public"), IdempotencyKey: c.NewID()}
	var legacy c.Instance
	admin.request("POST", instances, legacyIntent, nil, 201, &legacy)
	rules[0].Enforce = true
	updated := withQualityTestRules(t, model.Definition, rules)
	headers := admin.request("PUT", meta+"/metadata/definitions/"+schema+"/draft", updated, match(model.ETag), 200, nil)
	admin.request("POST", meta+"/metadata/definitions/"+schema+"/publish", nil, map[string]string{"If-Match": headers.Get("ETag")}, 200, nil)
	admin.request("GET", instances+"/"+ids[0], nil, nil, 200, nil)
	reader.request("POST", quality+"/check", map[string]any{"limit": 1, "cursor": oldCursor}, nil, 422, nil)
	var replay c.Instance
	admin.request("POST", instances, legacyIntent, nil, 200, &replay)
	if replay.ID != legacy.ID || replay.ETag != legacy.ETag {
		t.Fatal("quality publication reapplied an already committed write")
	}
	admin.request("POST", instances, c.WriteRequest{Values: values("不应写入", "9007199254740993.000", "public"), IdempotencyKey: c.NewID()}, nil, 422, nil)
	admin.request("POST", instances+"/bulk-create", c.BulkWriteRequest{IdempotencyKey: c.NewID(), Items: []c.BulkWriteItem{
		{ClientKey: "good", Values: values("批次应回滚", "9007199254740993.001", "public")},
		{ClientKey: "bad", Values: values("批次无效", "9007199254740993.000", "public")},
	}}, nil, 422, nil)
	var rolledBack c.QueryResult
	admin.request("POST", base+"/data/query", c.QuerySpec{From: c.Source{SchemaID: schema}, Select: []string{code}, Where: &c.Expression{Op: "eq", Field: code, Value: raw("批次应回滚")}, Page: c.Page{Limit: 10}}, nil, 200, &rolledBack)
	if len(rolledBack.Data) != 0 {
		t.Fatal("quality violation left part of a bulk write committed")
	}
	admin.request("DELETE", instances+"/"+legacy.ID, nil, match(legacy.ETag), 204, nil)

	// The old session is immediately subject to the new policy. Neither it nor
	// a fresh session can discover or run a previously known but revoked rule.
	policy.Current.Rules = slices.DeleteFunc(policy.Current.Rules, func(rule c.PermissionRule) bool { return rule.ID == query.ID })
	savePolicy()
	reader.request("GET", quality, nil, nil, 403, nil)
	reader = login(tenant, "quality-reader")
	reader.t = t
	reader.request("GET", quality, nil, nil, 403, nil)
	reader.request("POST", quality+"/check", map[string]any{"ruleIds": []string{amountRule}}, nil, 403, nil)
}
