package integration_test

import (
	"encoding/json"
	"testing"

	c "github.com/wuhy80/AgentForge-Ontology/contracts"
)

func verifyCrossModelPath(t *testing.T, admin, foreign *publicSecurityHTTP, meta, base, tenant, password string,
	login func(string, string) *publicSecurityHTTP, publish func(c.Definition) c.CurrentDefinition) {
	t.Helper()
	type point struct{ model, field, id string }
	create := func(name string) point {
		title := c.NewID()
		model := publish(c.Definition{Kind: c.KindSchema, Name: name, Schema: &c.Schema{Mode: "schema_2_db", StorageLayout: "single", Properties: []c.Property{{ID: title, Name: "名称", DataType: "string"}}}})
		var row c.Instance
		admin.request("POST", base+"/data/schemas/"+model.Definition.ID+"/instances", c.WriteRequest{IdempotencyKey: c.NewID(), Values: map[string]json.RawMessage{title: raw(name)}}, nil, 201, &row)
		return point{model.Definition.ID, title, row.ID}
	}
	a, b, z := create("路径读者"), create("路径借阅单"), create("路径图书")
	connect := func(name string, from, to point) string {
		link := publish(c.Definition{Kind: c.KindLink, Name: name, Link: &c.Link{SourceSchemaID: from.model, TargetSchemaID: to.model, ForwardName: name, ReverseName: "反向" + name, Cardinality: "N:M", OnDelete: "restrict", StorageBinding: &c.LinkStorageBinding{Mode: "managed"}}})
		admin.request("POST", base+"/data/links/"+link.Definition.ID+"/instances", c.LinkWriteRequest{SourceID: from.id, TargetID: to.id}, nil, 201, nil)
		return link.Definition.ID
	}
	first, second := connect("读者提交借阅单", a, b), connect("借阅单包含图书", b, z)
	query := func(from, to point, direction, main, extra, depth string) string {
		return base + "/data/links/" + main + "/instance-path?schemaId=" + from.model + "&instanceId=" + from.id + "&targetSchemaId=" + to.model + "&targetInstanceId=" + to.id + "&direction=" + direction + "&depth=" + depth + "&additionalLinkId=" + extra
	}
	forward := query(a, z, "out", first, second, "2")
	for _, tc := range []struct{ path, firstID, secondID string }{{forward, first, second}, {query(z, a, "in", second, first, "2"), second, first}} {
		var result c.LinkNeighborhood
		admin.request("GET", tc.path, nil, nil, 200, &result)
		if result.PathStatus != "found" || len(result.Nodes) != 3 || len(result.Edges) != 2 || result.Nodes[1].SchemaID != b.model || result.Nodes[1].ID != b.id || result.Edges[0].LinkID != tc.firstID || result.Edges[1].LinkID != tc.secondID {
			t.Fatal("two-hop path across three models failed")
		}
	}
	foreign.request("GET", forward, nil, nil, 404, nil)
	var bounded c.LinkNeighborhood
	admin.request("GET", query(a, z, "out", first, second, "1"), nil, nil, 200, &bounded)
	if bounded.PathStatus != "depth_limit" || len(bounded.Nodes) != 1 {
		t.Fatal("depth exhaustion was not distinguished")
	}
	var role c.Role
	admin.request("POST", meta+"/metadata/admin/roles", c.RoleInput{Name: "路径受限角色"}, nil, 201, &role)
	admin.request("POST", meta+"/metadata/admin/users", c.UserInput{Username: "path-reader", DisplayName: "路径读者", Password: password, Enabled: true, RoleIDs: []string{role.ID}}, nil, 201, nil)
	var policy c.PolicyRecord
	admin.request("GET", meta+"/metadata/admin/policy", nil, nil, 200, &policy)
	allow := func(op, id string, filter *c.Expression) {
		policy.Current.Rules = append(policy.Current.Rules, c.PermissionRule{ID: c.NewID(), RoleID: role.ID, Effect: "allow", Operation: op, ResourceID: id, ReadFields: []string{"*"}, RowFilter: filter})
	}
	for _, p := range []point{a, b, z} {
		allow("instance.read", p.model, nil)
		var filter *c.Expression
		if p == b {
			filter = &c.Expression{Op: "ne", Field: b.field, Value: raw("路径借阅单")}
		}
		allow("instance.query", p.model, filter)
	}
	allow("link.query", first, nil)
	allow("link.query", second, nil)
	h := admin.request("PUT", meta+"/metadata/admin/policy", policy.Current, map[string]string{"If-Match": `"` + policy.ETag + `"`}, 200, nil)
	admin.request("POST", meta+"/metadata/admin/policy/publish", nil, map[string]string{"If-Match": h.Get("ETag")}, 200, nil)
	var filtered c.LinkNeighborhood
	login(tenant, "path-reader").request("GET", forward, nil, nil, 200, &filtered)
	if filtered.PathStatus != "unreachable" || len(filtered.Nodes) != 1 || len(filtered.Edges) != 0 {
		t.Fatal("hidden intermediate row disclosed a path")
	}
}
