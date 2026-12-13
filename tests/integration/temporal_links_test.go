package integration_test

import (
	"encoding/json"
	"net/url"
	"slices"
	"strconv"
	"testing"

	c "github.com/wuhy80/AgentForge-Ontology/contracts"
)

func verifyTemporalLinks(t *testing.T, admin, foreign *publicSecurityHTTP, meta, base, tenant, password string, login func(string, string) *publicSecurityHTTP, publish func(c.Definition) c.CurrentDefinition) {
	t.Helper()
	title, scope, note := c.NewID(), c.NewID(), c.NewID()
	model := publish(c.Definition{Kind: c.KindSchema, Name: "时间关系验收对象", Schema: &c.Schema{Mode: "schema_2_db", StorageLayout: "single", Properties: []c.Property{{ID: title, Name: "编码", DataType: "string", Required: true}, {ID: scope, Name: "范围", DataType: "string", Required: true}}}})
	lid := publish(c.Definition{Kind: c.KindLink, Name: "时间关系验收", Link: &c.Link{Temporal: true, SourceSchemaID: model.Definition.ID, TargetSchemaID: model.Definition.ID, ForwardName: "有效关联", ReverseName: "有效来源", Cardinality: "N:1", OnDelete: "restrict", StorageBinding: &c.LinkStorageBinding{Mode: "managed"}, Properties: []c.LinkProperty{{ID: note, Name: "说明", DataType: "string"}}}}).Definition.ID
	insert := func(code, visibility string) c.Instance {
		var row c.Instance
		admin.request("POST", base+"/data/schemas/"+model.Definition.ID+"/instances", c.WriteRequest{IdempotencyKey: c.NewID(), Values: map[string]json.RawMessage{title: raw(code), scope: raw(visibility)}}, nil, 201, &row)
		return row
	}
	root, target, hidden, other := insert("ROOT", "public"), insert("TARGET", "public"), insert("HIDDEN", "private"), insert("OTHER", "public")
	path := base + "/data/links/" + lid + "/instances"
	create := c.LinkWriteRequest{SourceID: root.ID, TargetID: target.ID, ValidFrom: "2020-01-01T08:00:00+08:00", ValidTo: "2020-02-01T00:00:00Z", Values: map[string]json.RawMessage{note: raw("第一期")}}
	var first, second c.LinkInstance
	admin.request("POST", path, create, nil, 201, &first)
	cardinality := create
	cardinality.TargetID = other.ID
	admin.request("POST", path, cardinality, nil, 409, nil)
	invalidTime := create
	invalidTime.ValidFrom = "2020-01-01T00:00:00"
	admin.request("POST", path, invalidTime, nil, 422, nil)
	create.ValidFrom, create.ValidTo = "2020-02-01T00:00:00Z", "2020-03-01T00:00:00Z"
	admin.request("POST", path, create, nil, 201, &second)
	if first.ValidFrom != "2020-01-01T00:00:00.000000Z" {
		t.Fatal("public response did not normalize exact valid time")
	}
	create.ValidFrom = "2020-01-31T23:59:59.999999Z"
	admin.request("POST", path, create, nil, 409, nil)
	foreign.request("POST", path, create, nil, 404, nil)
	list := func(client *publicSecurityHTTP, params string) struct {
		Data       []c.LinkInstance `json:"data"`
		AsOf       string           `json:"asOf"`
		HasMore    bool             `json:"hasMore"`
		NextCursor string           `json:"nextCursor"`
	} {
		var out struct {
			Data       []c.LinkInstance `json:"data"`
			AsOf       string           `json:"asOf"`
			HasMore    bool             `json:"hasMore"`
			NextCursor string           `json:"nextCursor"`
		}
		client.request("GET", path+"?direction=out&instanceId="+root.ID+"&limit=10"+params, nil, nil, 200, &out)
		return out
	}
	if current := list(admin, ""); len(current.Data) != 0 || current.AsOf == "" {
		t.Fatal("default relation listing included expired facts")
	}
	if past := list(admin, "&asOf=2020-01-01T00:00:00Z"); len(past.Data) != 1 || past.Data[0].ID != first.ID {
		t.Fatal("validFrom was not inclusive")
	}
	if boundary := list(admin, "&asOf=2020-02-01T00:00:00Z"); len(boundary.Data) != 1 || boundary.Data[0].ID != second.ID {
		t.Fatal("adjacent relation interval boundary was not exclusive")
	}
	if all := list(admin, "&allIntervals=true"); len(all.Data) != 2 {
		t.Fatal("all intervals did not expose both nonoverlapping facts")
	}
	var role c.Role
	admin.request("POST", meta+"/metadata/admin/roles", c.RoleInput{Name: "时间关系验收角色"}, nil, 201, &role)
	admin.request("POST", meta+"/metadata/admin/users", c.UserInput{Username: "temporal-reader", DisplayName: "时间关系读者", Password: password, Enabled: true, RoleIDs: []string{role.ID}}, nil, 201, nil)
	var policy c.PolicyRecord
	admin.request("GET", meta+"/metadata/admin/policy", nil, nil, 200, &policy)
	for _, op := range []string{"definition.read", "instance.read", "instance.query"} {
		rule := c.PermissionRule{ID: c.NewID(), RoleID: role.ID, Effect: "allow", Operation: op, ResourceID: model.Definition.ID, ReadFields: []string{"*"}}
		if op != "definition.read" {
			rule.RowFilter = &c.Expression{Op: "eq", Field: scope, Value: raw("public")}
		}
		policy.Current.Rules = append(policy.Current.Rules, rule)
	}
	for _, op := range []string{"definition.read", "link.query", "link.create", "link.delete"} {
		policy.Current.Rules = append(policy.Current.Rules, c.PermissionRule{ID: c.NewID(), RoleID: role.ID, Effect: "allow", Operation: op, ResourceID: lid, ReadFields: []string{"*"}, WriteFields: []string{"*"}})
	}
	savePolicy := func() {
		headers := admin.request("PUT", meta+"/metadata/admin/policy", policy.Current, map[string]string{"If-Match": strconv.Quote(policy.ETag)}, 200, nil)
		admin.request("POST", meta+"/metadata/admin/policy/publish", nil, map[string]string{"If-Match": headers.Get("ETag")}, 200, nil)
		admin.request("GET", meta+"/metadata/admin/policy", nil, nil, 200, &policy)
	}
	savePolicy()
	reader := login(tenant, "temporal-reader")
	reader.t = t
	if len(list(reader, "&allIntervals=true").Data) != 2 {
		t.Fatal("authorized reader missed temporal facts")
	}
	withoutCSRF := *reader
	withoutCSRF.csrf = ""
	change := c.LinkValidityRequest{ValidFrom: first.ValidFrom, ValidTo: "2020-01-15T00:00:00Z"}
	withoutCSRF.request("PUT", path+"/"+first.ID+"/validity", change, map[string]string{"If-Match": strconv.Quote(first.ETag)}, 403, nil)
	reader.request("PUT", path+"/"+first.ID+"/validity", change, nil, 428, nil)
	var changed c.LinkInstance
	reader.request("PUT", path+"/"+first.ID+"/validity", change, map[string]string{"If-Match": strconv.Quote(first.ETag)}, 200, &changed)
	if changed.ETag == first.ETag || string(changed.Values[note]) != `"第一期"` {
		t.Fatal("validity correction lost property or concurrency revision")
	}
	reader.request("PUT", path+"/"+first.ID+"/validity", change, map[string]string{"If-Match": strconv.Quote(first.ETag)}, 412, nil)
	foreign.request("GET", path+"?direction=out&instanceId="+root.ID+"&limit=10&allIntervals=true", nil, nil, 404, nil)
	// Historical time filters relations only; endpoint access remains current.
	create.TargetID, create.ValidFrom, create.ValidTo = hidden.ID, "2021-01-01T00:00:00Z", "2022-01-01T00:00:00Z"
	admin.request("POST", path, create, nil, 201, nil)
	if past := list(reader, "&asOf=2021-06-01T00:00:00Z"); len(past.Data) != 0 {
		t.Fatal("historical query disclosed a currently hidden endpoint")
	}
	query := c.QuerySpec{AsOf: "2020-02-01T08:00:00+08:00", From: c.Source{SchemaID: model.Definition.ID}, Select: []string{title}, Via: &c.LinkTraversal{LinkID: lid, Direction: "out", InstanceID: root.ID}, Page: c.Page{Limit: 10}}
	var result c.QueryResult
	reader.request("POST", base+"/data/query", query, nil, 200, &result)
	if result.AsOf != "2020-02-01T00:00:00.000000Z" || len(result.Data) != 1 || result.Data[0].ID != target.ID {
		t.Fatal("public via query ignored temporal validity")
	}
	query.AsOf = "2020-01-20T00:00:00Z"
	reader.request("POST", base+"/data/query", query, nil, 200, &result)
	if len(result.Data) != 0 {
		t.Fatal("query ignored corrected historical end")
	}
	// Binding and persistence retain an explicit time and stable graph IDs.
	rows := c.QuerySpec{AsOf: "2020-02-01T00:00:00Z", From: c.Source{SchemaID: model.Definition.ID}, Select: []string{"n0." + title, "n1." + title}, Where: &c.Expression{Op: "eq", Field: "n0." + title, Value: raw("ROOT")}, Rows: &c.RowQuery{Nodes: []c.RowQueryNode{{ID: "n0", SchemaID: model.Definition.ID, Alias: "来源"}, {ID: "n1", SchemaID: model.Definition.ID, Alias: "目标"}}, Joins: []c.RowQueryJoin{{From: "n0", To: "n1", LinkID: lid, Direction: "out"}}}, Page: c.Page{Limit: 10}}
	var binding c.QueryBinding
	reader.request("POST", base+"/data/query/bind", rows, nil, 200, &binding)
	if binding.Query.AsOf != "2020-02-01T00:00:00.000000Z" {
		t.Fatal("binding lost explicit business time")
	}
	reader.request("POST", base+"/data/query", binding.Query, nil, 200, &result)
	if len(result.Rows) != 1 {
		t.Fatal("bound row query ignored time")
	}
	var saved c.SavedQuery
	reader.request("POST", base+"/data/saved-queries", c.SavedQueryInput{Name: "指定历史时点", Source: c.SavedQuerySource{Kind: "visual"}, Query: binding.Query}, nil, 201, &saved)
	reader.request("POST", base+"/data/saved-queries/"+saved.ID+"/execute", c.SavedQueryExecuteRequest{}, nil, 200, &result)
	if len(result.Rows) != 1 || result.AsOf != binding.Query.AsOf {
		t.Fatal("saved execution did not retain explicit time")
	}
	ordinary := publish(c.Definition{Kind: c.KindLink, Name: "已有普通关系不可切换时间模式", Link: &c.Link{SourceSchemaID: model.Definition.ID, TargetSchemaID: model.Definition.ID, ForwardName: "普通关联", ReverseName: "普通来源", Cardinality: "N:M", OnDelete: "restrict", StorageBinding: &c.LinkStorageBinding{Mode: "managed"}}})
	changedDefinition := ordinary.Definition
	changedLink := *ordinary.Definition.Link
	changedLink.Temporal = true
	changedDefinition.Link = &changedLink
	definitionPath := meta + "/metadata/definitions/" + ordinary.Definition.ID
	draftHeaders := admin.request("PUT", definitionPath+"/draft", changedDefinition, map[string]string{"If-Match": strconv.Quote(ordinary.ETag)}, 200, nil)
	admin.request("POST", definitionPath+"/preview", nil, nil, 422, nil)
	admin.request("POST", definitionPath+"/publish", nil, map[string]string{"If-Match": draftHeaders.Get("ETag")}, 422, nil)
	policy.Current.Rules = slices.DeleteFunc(policy.Current.Rules, func(rule c.PermissionRule) bool { return rule.RoleID == role.ID && rule.Operation == "link.query" })
	savePolicy()
	revoked := login(tenant, "temporal-reader")
	revoked.t = t
	revoked.request("POST", base+"/data/saved-queries/"+saved.ID+"/execute", c.SavedQueryExecuteRequest{}, nil, 403, nil)
	revoked.request("GET", path+"?direction=out&instanceId="+root.ID+"&limit=10&asOf="+url.QueryEscape("2020-02-01T00:00:00Z"), nil, nil, 403, nil)
}
