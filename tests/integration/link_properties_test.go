package integration_test

import (
	"encoding/json"
	c "github.com/wuhy80/AgentForge-Ontology/contracts"
	"testing"
)

func verifyLinkPropertyPermissions(t *testing.T, admin, outsider *publicSecurityHTTP, meta, base, tenant, password string, login func(string, string) *publicSecurityHTTP, publish func(c.Definition) c.CurrentDefinition) {
	name, note, cost := c.NewID(), c.NewID(), c.NewID()
	schema := publish(c.Definition{Kind: c.KindSchema, Name: "属性授权对象", Schema: &c.Schema{Mode: "schema_2_db", StorageLayout: "single", Properties: []c.Property{{ID: name, Name: "名称", DataType: "string"}}}})
	sid := schema.Definition.ID
	link := publish(c.Definition{Kind: c.KindLink, Name: "属性授权关系", Link: &c.Link{SourceSchemaID: sid, TargetSchemaID: sid, ForwardName: "关联", ReverseName: "来源", Cardinality: "N:M", OnDelete: "restrict", StorageBinding: &c.LinkStorageBinding{Mode: "managed"}, Properties: []c.LinkProperty{{ID: note, Name: "备注", DataType: "string"}, {ID: cost, Name: "成本", DataType: "decimal"}}}})
	lid := link.Definition.ID
	insert := func(label string) string {
		var row c.Instance
		admin.request("POST", base+"/data/schemas/"+sid+"/instances", c.WriteRequest{Values: map[string]json.RawMessage{name: raw(label)}, IdempotencyKey: c.NewID()}, nil, 201, &row)
		return row.ID
	}
	a, b := insert("起点"), insert("终点")
	path := base + "/data/links/" + lid
	var edge c.LinkInstance
	admin.request("POST", path+"/instances", c.LinkWriteRequest{SourceID: a, TargetID: b, Values: map[string]json.RawMessage{note: raw("原备注"), cost: raw("9007199254740993.001")}}, nil, 201, &edge)
	var role c.Role
	admin.request("POST", meta+"/metadata/admin/roles", c.RoleInput{Name: "关系属性读写"}, nil, 201, &role)
	admin.request("POST", meta+"/metadata/admin/users", c.UserInput{Username: "edge-reader", DisplayName: "关系编辑者", Password: password, Enabled: true, RoleIDs: []string{role.ID}}, nil, 201, nil)
	var policy c.PolicyRecord
	admin.request("GET", meta+"/metadata/admin/policy", nil, nil, 200, &policy)
	rule := func(op, id string) c.PermissionRule {
		return c.PermissionRule{ID: c.NewID(), RoleID: role.ID, Effect: "allow", Operation: op, ResourceID: id}
	}
	for _, op := range []string{"instance.read", "instance.query", "definition.read"} {
		r := rule(op, sid)
		r.ReadFields = []string{"*"}
		policy.Current.Rules = append(policy.Current.Rules, r)
	}
	policy.Current.Rules = append(policy.Current.Rules, rule("definition.read", lid), rule("link.delete", lid))
	read, write := rule("link.query", lid), rule("link.create", lid)
	read.LinkPropertyScope, write.LinkPropertyScope = true, true
	read.ReadFields, write.WriteFields = []string{note}, []string{note}
	readIndex := len(policy.Current.Rules)
	policy.Current.Rules = append(policy.Current.Rules, read, write)
	save := func() {
		h := admin.request("PUT", meta+"/metadata/admin/policy", policy.Current, map[string]string{"If-Match": `"` + policy.ETag + `"`}, 200, &policy)
		admin.request("POST", meta+"/metadata/admin/policy/publish", nil, map[string]string{"If-Match": h.Get("ETag")}, 200, &policy)
	}
	save()
	user := login(tenant, "edge-reader")
	user.t = t
	list := path + "/instances?direction=out&limit=10&instanceId=" + a
	var page struct{ Data []c.LinkInstance }
	user.request("GET", list, nil, nil, 200, &page)
	if len(page.Data) != 1 || len(page.Data[0].Values) != 1 || string(page.Data[0].Values[note]) != `"原备注"` {
		t.Fatal("session read exceeded property grant")
	}
	outsider.request("GET", list, nil, nil, 404, nil)
	var caps c.LinkWriteCapabilities
	user.request("GET", path+"/write-capabilities", nil, nil, 200, &caps)
	if len(caps.EditableFields) != 1 || caps.EditableFields[0] != note {
		t.Fatal("wrong session write capability")
	}
	editPath := path + "/instances/" + edge.ID + "/values"
	user.request("PUT", editPath, map[string]any{"values": map[string]string{cost: "1"}}, map[string]string{"If-Match": `"` + edge.ETag + `"`}, 403, nil)
	var updated c.LinkInstance
	user.request("PUT", editPath, map[string]any{"values": map[string]string{}}, map[string]string{"If-Match": `"` + edge.ETag + `"`}, 200, &updated)
	if len(updated.Values) != 0 {
		t.Fatal("update disclosed hidden value")
	}
	page.Data = nil
	admin.request("GET", list, nil, nil, 200, &page)
	if len(page.Data) != 1 || len(page.Data[0].Values) != 1 || string(page.Data[0].Values[cost]) != `"9007199254740993.001"` {
		t.Fatal("clear changed hidden cost")
	}
	q := c.QuerySpec{From: c.Source{SchemaID: sid}, Rows: &c.RowQuery{Nodes: []c.RowQueryNode{{ID: "n0", SchemaID: sid, Alias: "起点"}, {ID: "n1", SchemaID: sid, Alias: "终点"}}, Joins: []c.RowQueryJoin{{From: "n0", To: "n1", LinkID: lid, Direction: "out"}}}, Select: []string{"en1." + cost}, Page: c.Page{Limit: 10}}
	user.request("POST", base+"/data/query/bind", q, nil, 422, nil)
	user.request("POST", base+"/data/query", q, nil, 422, nil)
	q.Select = []string{"en1." + note}
	user.request("POST", base+"/data/query", q, nil, 200, nil)
	policy.Current.Rules[readIndex].ReadFields = nil
	save()
	page.Data = nil
	user.request("GET", list, nil, nil, 200, &page)
	if len(page.Data) != 1 || len(page.Data[0].Values) != 0 {
		t.Fatal("empty grant changed under existing session")
	}
	user.request("POST", base+"/data/query", q, nil, 422, nil)
	policy.Current.Rules[readIndex].Effect = "deny"
	policy.Current.Rules[readIndex].LinkPropertyScope = false
	save()
	user.request("GET", list, nil, nil, 403, nil)
}
