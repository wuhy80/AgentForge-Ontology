package integration_test

import (
	"encoding/json"
	c "github.com/wuhy80/AgentForge-Ontology/contracts"
	"testing"
)

func verifyContextTopology(t *testing.T, admin, foreign *publicSecurityHTTP, meta, base, tenant, password string, login func(string, string) *publicSecurityHTTP, publish func(c.Definition) c.CurrentDefinition) {
	t.Helper()
	title := c.NewID()
	model := func(name string) c.CurrentDefinition {
		return publish(c.Definition{Kind: c.KindSchema, Name: name, Schema: &c.Schema{Mode: "schema_2_db", StorageLayout: "single", Properties: []c.Property{{ID: title, Name: "名称", DataType: "string"}}}})
	}
	node, flow := model("上下文节点"), model("上下文流程")
	nid, fid := node.Definition.ID, flow.Definition.ID
	insert := func(schema, name string) c.Instance {
		var row c.Instance
		admin.request("POST", base+"/data/schemas/"+schema+"/instances", c.WriteRequest{IdempotencyKey: c.NewID(), Values: map[string]json.RawMessage{title: raw(name)}}, nil, 201, &row)
		return row
	}
	a, b, leaf := insert(nid, "甲"), insert(nid, "乙"), insert(nid, "叶")
	x, y := insert(fid, "visible"), insert(fid, "hidden")
	tree := publish(c.Definition{Kind: c.KindLink, Name: "范围树", Link: &c.Link{SourceSchemaID: nid, TargetSchemaID: nid, ContextSchemaID: fid, Topology: "tree", ForwardName: "后代", ReverseName: "祖先", Cardinality: "1:N", OnDelete: "restrict", StorageBinding: &c.LinkStorageBinding{Mode: "managed"}}})
	link := tree.Definition.ID
	path := base + "/data/links/" + link
	edge := func(browser *publicSecurityHTTP, where, from, to string, want int) c.LinkInstance {
		var out c.LinkInstance
		browser.request("POST", path+"/instances", c.LinkWriteRequest{ContextID: where, SourceID: from, TargetID: to}, nil, want, &out)
		return out
	}
	first := edge(admin, x.ID, a.ID, leaf.ID, 201)
	edge(admin, y.ID, b.ID, leaf.ID, 201)
	edge(admin, y.ID, leaf.ID, a.ID, 201) // union of both contexts would form a cycle
	edge(admin, x.ID, b.ID, leaf.ID, 409)
	edge(admin, x.ID, leaf.ID, a.ID, 409)
	edge(admin, x.ID, a.ID, leaf.ID, 409)
	edge(admin, "", a.ID, b.ID, 422)
	edge(admin, c.NewID(), a.ID, b.ID, 404)
	query := c.QuerySpec{From: c.Source{SchemaID: nid}, Select: []string{title}, Via: &c.LinkTraversal{LinkID: link, Direction: "in", InstanceID: leaf.ID}, Page: c.Page{Limit: 5}}
	admin.request("POST", base+"/data/query", query, nil, 422, nil)
	for _, pair := range [][2]string{{x.ID, a.ID}, {y.ID, b.ID}} {
		query.Via.ContextID = pair[0]
		var out c.QueryResult
		admin.request("POST", base+"/data/query", query, nil, 200, &out)
		if len(out.Data) != 1 || out.Data[0].ID != pair[1] {
			t.Fatal("query mixed context edges")
		}
	}
	list := path + "/instances?direction=in&limit=10&instanceId=" + leaf.ID
	var page struct{ Data []c.LinkInstance }
	admin.request("GET", list+"&contextId="+x.ID, nil, nil, 200, &page)
	if len(page.Data) != 1 || page.Data[0].ContextID != x.ID || page.Data[0].ID != first.ID {
		t.Fatal("edge list lost context")
	}
	admin.request("DELETE", path+"/instances/"+first.ID+"?contextId="+y.ID, nil, map[string]string{"If-Match": `"` + first.ETag + `"`}, 404, nil)
	foreign.request("GET", list+"&contextId="+x.ID, nil, nil, 404, nil)
	neighborhood := path + "/neighborhood?direction=in&depth=4&limit=20&instanceId=" + leaf.ID + "&contextId="
	var graph c.LinkNeighborhood
	admin.request("GET", neighborhood+x.ID, nil, nil, 200, &graph)
	if len(graph.Edges) != 1 || graph.Edges[0].SourceID != a.ID {
		t.Fatal("neighborhood crossed contexts")
	}
	for _, tc := range []struct{ contextID, status string }{{x.ID, "found"}, {y.ID, "unreachable"}} {
		var result c.LinkNeighborhood
		url := neighborhood + tc.contextID + "&targetInstanceId=" + a.ID
		admin.request("GET", url, nil, nil, 200, &result)
		if result.PathStatus != tc.status || result.Truncated || len(result.Nodes) != len(result.Edges)+1 || result.Nodes[0].ID != leaf.ID {
			t.Fatal("incorrect shortest path scope")
		}
		if tc.status == "found" {
			if len(result.Edges) != 1 || result.Edges[0].SourceID != a.ID || result.Nodes[1].ID != a.ID {
				t.Fatal("ancestor path lost the physical edge direction")
			}
		} else if len(result.Edges) != 0 {
			t.Fatal("unreachable path disclosed unrelated records")
		}
		foreign.request("GET", url, nil, nil, 404, nil)
	}
	create := c.TransactionLinkCreate{LinkID: link, ContextID: x.ID, ClientKey: "new", Source: c.TransactionEndpoint{ID: b.ID}, Target: c.TransactionEndpoint{ID: leaf.ID}}
	remove := c.TransactionLinkDelete{LinkID: link, ContextID: x.ID, ClientKey: "old", ID: first.ID, IfMatch: `"` + first.ETag + `"`}
	body := c.WriteTransactionRequest{IdempotencyKey: c.NewID(), LinkDeletes: []c.TransactionLinkDelete{remove}, Links: []c.TransactionLinkCreate{create}}
	broken := create
	broken.ClientKey = "cycle"
	broken.Source.ID = leaf.ID
	broken.Target.ID = b.ID
	bad := body
	bad.IdempotencyKey = c.NewID()
	bad.Links = []c.TransactionLinkCreate{create, broken}
	var receipt c.WriteTransactionResult
	admin.request("POST", base+"/data/transactions", bad, nil, 200, &receipt)
	if receipt.Committed {
		t.Fatal("contextual replacement with cycle committed")
	}
	admin.request("GET", list+"&contextId="+x.ID, nil, nil, 200, &page)
	if len(page.Data) != 1 || page.Data[0].ID != first.ID {
		t.Fatal("scope rollback lost original edge")
	}
	admin.request("POST", base+"/data/transactions", body, nil, 200, &receipt)
	if !receipt.Committed || len(receipt.LinkResults) != 1 || receipt.LinkResults[0].Instance.ContextID != x.ID {
		t.Fatal("scope reparent failed")
	}
	admin.request("POST", base+"/data/transactions/status", body, nil, 200, &receipt)
	if !receipt.Replayed || !receipt.Committed {
		t.Fatal("scope receipt replay failed")
	}
	admin.request("DELETE", base+"/data/schemas/"+fid+"/instances/"+x.ID, nil, map[string]string{"If-Match": `"` + x.ETag + `"`}, 409, nil)
	var groupRole c.Role
	admin.request("POST", meta+"/metadata/admin/roles", c.RoleInput{Name: "上下文受限角色"}, nil, 201, &groupRole)
	admin.request("POST", meta+"/metadata/admin/users", c.UserInput{Username: "context-reader", DisplayName: "流程读者", Password: password, Enabled: true, RoleIDs: []string{groupRole.ID}}, nil, 201, nil)
	var policy c.PolicyRecord
	admin.request("GET", meta+"/metadata/admin/policy", nil, nil, 200, &policy)
	rule := func(op, id string) c.PermissionRule {
		return c.PermissionRule{ID: c.NewID(), RoleID: groupRole.ID, Effect: "allow", Operation: op, ResourceID: id, ReadFields: []string{"*"}}
	}
	flowRule := rule("instance.read", fid)
	flowRule.RowFilter = &c.Expression{Op: "eq", Field: title, Value: raw("visible")}
	policy.Current.Rules = append(policy.Current.Rules, flowRule, rule("instance.read", nid), rule("instance.query", nid), rule("link.query", link), rule("link.create", link))
	h := admin.request("PUT", meta+"/metadata/admin/policy", policy.Current, map[string]string{"If-Match": `"` + policy.ETag + `"`}, 200, nil)
	admin.request("POST", meta+"/metadata/admin/policy/publish", nil, map[string]string{"If-Match": h.Get("ETag")}, 200, nil)
	reader := login(tenant, "context-reader")
	reader.request("GET", neighborhood+x.ID, nil, nil, 200, nil)
	reader.request("GET", neighborhood+y.ID, nil, nil, 404, nil)
	reader.request("GET", list+"&contextId="+y.ID, nil, nil, 404, nil)
	edge(reader, y.ID, a.ID, b.ID, 404)
	// The legacy catalog cannot offer an unusable unscoped binding.
	catalog := meta + "/metadata/schemas/" + nid + "/links"
	var legacy struct{ Data []json.RawMessage }
	admin.request("GET", catalog, nil, nil, 200, &legacy)
	if len(legacy.Data) != 0 {
		t.Fatal("legacy catalog returned a scoped Link")
	}
	admin.request("GET", catalog+"?includeContexts=true", nil, nil, 200, &legacy)
	if len(legacy.Data) != 2 {
		t.Fatal("scoped directions missing from opt-in catalog")
	}
	dag := publish(c.Definition{Kind: c.KindLink, Name: "范围有向图", Link: &c.Link{SourceSchemaID: nid, TargetSchemaID: nid, ContextSchemaID: fid, Topology: "dag", ForwardName: "下游", ReverseName: "上游", Cardinality: "N:M", OnDelete: "restrict", StorageBinding: &c.LinkStorageBinding{Mode: "managed"}}})
	dagPath := base + "/data/links/" + dag.Definition.ID + "/instances"
	addArc := func(scope, from, to string, status int) {
		admin.request("POST", dagPath, c.LinkWriteRequest{ContextID: scope, SourceID: from, TargetID: to}, nil, status, nil)
	}
	addArc(x.ID, a.ID, b.ID, 201)
	addArc(x.ID, leaf.ID, b.ID, 201)
	addArc(x.ID, b.ID, a.ID, 409)
	addArc(y.ID, b.ID, a.ID, 201)
	admin.request("GET", neighborhood+x.ID+"&additionalLinkId="+dag.Definition.ID, nil, nil, 200, &graph)
	if len(graph.Edges) != 3 || len(graph.Nodes) != 3 {
		t.Fatal("scoped multi-Link traversal lost reachable paths")
	}
	for _, arc := range graph.Edges {
		if arc.LinkID == dag.Definition.ID && arc.SourceID == b.ID {
			t.Fatal("multi-Link traversal read an arc from another scope")
		}
	}
}
