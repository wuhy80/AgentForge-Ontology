package integration_test

import (
	"encoding/json"
	"strconv"
	"testing"

	c "github.com/wuhy80/AgentForge-Ontology/contracts"
)

func verifyOrderedMembers(t *testing.T, admin, foreign *publicSecurityHTTP, meta, base, tenant, password string, login func(string, string) *publicSecurityHTTP, publish func(c.Definition) c.CurrentDefinition) {
	title := c.NewID()
	schema := publish(c.Definition{Kind: c.KindSchema, Name: "顺序验收对象", Schema: &c.Schema{Mode: "schema_2_db", StorageLayout: "single", Properties: []c.Property{{ID: title, Name: "名称", DataType: "string"}}}})
	id := schema.Definition.ID
	link := publish(c.Definition{Kind: c.KindLink, Name: "顺序验收成员", Link: &c.Link{SourceSchemaID: id, TargetSchemaID: id, ForwardName: "成员", ReverseName: "来源", Cardinality: "N:M", OnDelete: "restrict", Ordered: true, StorageBinding: &c.LinkStorageBinding{Mode: "managed"}}})
	lid := link.Definition.ID
	insert := func(value string) string {
		var row c.Instance
		admin.request("POST", base+"/data/schemas/"+id+"/instances", c.WriteRequest{Values: map[string]json.RawMessage{title: raw(value)}, IdempotencyKey: c.NewID()}, nil, 201, &row)
		return row.ID
	}
	scope := insert("范围")
	a, b, hidden := insert("A"), insert("B"), insert("隐藏")
	path := base + "/data/links/" + lid + "/order"
	read := func(client *publicSecurityHTTP) c.LinkOrderPage {
		var page c.LinkOrderPage
		client.request("GET", path+"?sourceId="+scope, nil, nil, 200, &page)
		return page
	}
	add := func(target, before string) c.LinkOrderResult {
		page := read(admin)
		var result c.LinkOrderResult
		admin.request("POST", path, c.LinkOrderChange{SourceID: scope, TargetID: target, BeforeID: before}, map[string]string{"If-Match": strconv.Quote(page.ETag)}, 200, &result)
		return result
	}
	first, last := add(a, ""), add(b, "")
	middle := add(hidden, last.Instance.ID)
	page := read(admin)
	if len(page.Data) != 3 || page.Data[0].ID != first.Instance.ID || page.Data[1].ID != middle.Instance.ID || page.Data[2].ID != last.Instance.ID {
		t.Fatal("real insertion order changed")
	}
	var role c.Role
	admin.request("POST", meta+"/metadata/admin/roles", c.RoleInput{Name: "顺序验收角色"}, nil, 201, &role)
	admin.request("POST", meta+"/metadata/admin/users", c.UserInput{Username: "order-reader", DisplayName: "顺序读者", Password: password, Enabled: true, RoleIDs: []string{role.ID}}, nil, 201, nil)
	var policy c.PolicyRecord
	admin.request("GET", meta+"/metadata/admin/policy", nil, nil, 200, &policy)
	rule := func(op, resource string) c.PermissionRule {
		return c.PermissionRule{ID: c.NewID(), RoleID: role.ID, Effect: "allow", Operation: op, ResourceID: resource, ReadFields: []string{"*"}}
	}
	policy.Current.Rules = append(policy.Current.Rules, rule("definition.read", id), rule("definition.read", lid), rule("instance.read", id), rule("link.query", lid), rule("link.create", lid), rule("link.delete", lid))
	filterIndex := len(policy.Current.Rules)
	query := rule("instance.query", id)
	query.RowFilter = &c.Expression{Op: "ne", Field: title, Value: raw("隐藏")}
	policy.Current.Rules = append(policy.Current.Rules, query)
	save := func() {
		headers := admin.request("PUT", meta+"/metadata/admin/policy", policy.Current, map[string]string{"If-Match": strconv.Quote(policy.ETag)}, 200, &policy)
		admin.request("POST", meta+"/metadata/admin/policy/publish", nil, map[string]string{"If-Match": headers.Get("ETag")}, 200, &policy)
	}
	save()
	reader := login(tenant, "order-reader")
	reader.t = t
	partial := read(reader)
	if partial.Complete || len(partial.Data) != 2 || partial.Data[0].NextEdgeID != "" || partial.Data[1].PreviousEdgeID != "" {
		t.Fatal("hidden gap was treated as adjacency")
	}
	reader.request("PUT", path, c.LinkOrderChange{SourceID: scope, EdgeID: last.Instance.ID, BeforeID: first.Instance.ID}, map[string]string{"If-Match": strconv.Quote(partial.ETag)}, 403, nil)
	foreign.request("GET", path+"?sourceId="+scope, nil, nil, 404, nil)
	policy.Current.Rules[filterIndex].RowFilter = nil
	save()
	full := read(reader)
	if !full.Complete {
		t.Fatal("new query grant did not restore complete view")
	}
	var moved c.LinkOrderResult
	reader.request("PUT", path, c.LinkOrderChange{SourceID: scope, EdgeID: last.Instance.ID, BeforeID: first.Instance.ID}, map[string]string{"If-Match": strconv.Quote(full.ETag)}, 200, &moved)
	if read(reader).Data[0].ID != last.Instance.ID {
		t.Fatal("authorized move failed")
	}
	reader.request("PUT", path, c.LinkOrderChange{SourceID: scope, EdgeID: first.Instance.ID}, map[string]string{"If-Match": strconv.Quote(full.ETag)}, 412, nil)
}
