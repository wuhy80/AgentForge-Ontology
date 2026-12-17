package integration_test

import (
	"encoding/json"
	"strconv"
	"testing"

	c "github.com/wuhy80/AgentForge-Ontology/contracts"
)

func verifyCompositionLinks(t *testing.T, admin, outsider *publicSecurityHTTP, meta, data string, publish func(c.Definition) c.CurrentDefinition) {
	t.Helper()
	name := c.NewID()
	model := publish(c.Definition{Kind: c.KindSchema, Name: "组合单元", Schema: &c.Schema{Mode: "schema_2_db", StorageLayout: "single",
		Properties: []c.Property{{ID: name, Name: "名称", DataType: "string", Required: true}}}}).Definition.ID
	link := func(title string) string {
		current := publish(c.Definition{Kind: c.KindLink, Name: title, Link: &c.Link{Composition: true, SourceSchemaID: model, TargetSchemaID: model,
			Cardinality: "1:N", OnDelete: "restrict", ForwardName: "包含" + title, ReverseName: "所属" + title, StorageBinding: &c.LinkStorageBinding{Mode: "managed"}}})
		if !current.Definition.Link.Composition {
			t.Fatal("published definition dropped composition")
		}
		return current.Definition.ID
	}
	first, second := link("主件"), link("辅件")
	var directory struct {
		Data []struct {
			Composition bool
			Direction   string
		}
	}
	admin.request("GET", meta+"/metadata/schemas/"+model+"/links", nil, nil, 200, &directory)
	counts := map[string]int{}
	for _, item := range directory.Data {
		if item.Composition {
			counts[item.Direction]++
		}
	}
	if counts["out"] != 2 || counts["in"] != 2 {
		t.Fatal("both composition navigation directions required")
	}
	object := func(value string) c.Instance {
		var row c.Instance
		admin.request("POST", data+"/data/schemas/"+model+"/instances", c.WriteRequest{IdempotencyKey: c.NewID(), Values: map[string]json.RawMessage{name: raw(value)}}, nil, 201, &row)
		return row
	}
	a, b, d := object("甲"), object("乙"), object("丙")
	path := func(id string) string { return data + "/data/links/" + id + "/instances" }
	claim := c.LinkWriteRequest{SourceID: a.ID, TargetID: b.ID}
	var old c.LinkInstance
	admin.request("POST", path(first), claim, nil, 201, &old)
	outsider.request("POST", path(second), claim, nil, 404, nil)
	admin.request("POST", path(second), c.LinkWriteRequest{SourceID: d.ID, TargetID: b.ID}, nil, 409, nil)
	admin.request("POST", path(second), c.LinkWriteRequest{SourceID: b.ID, TargetID: a.ID}, nil, 409, nil)
	admin.request("DELETE", data+"/data/schemas/"+model+"/instances/"+a.ID, nil, map[string]string{"If-Match": strconv.Quote(a.ETag)}, 409, nil)
	move := c.WriteTransactionRequest{IdempotencyKey: c.NewID(),
		LinkDeletes: []c.TransactionLinkDelete{{LinkID: first, ID: old.ID, ClientKey: "old", IfMatch: strconv.Quote(old.ETag)}},
		Links:       []c.TransactionLinkCreate{{LinkID: second, ClientKey: "new", Source: c.TransactionEndpoint{ID: d.ID}, Target: c.TransactionEndpoint{ID: b.ID}}}}
	for _, replay := range []bool{false, true} {
		var receipt c.WriteTransactionResult
		admin.request("POST", data+"/data/transactions", move, nil, 200, &receipt)
		if !receipt.Committed || receipt.Replayed != replay || len(receipt.LinkResults) != 1 || receipt.LinkResults[0].Instance.SourceID != d.ID {
			t.Fatal("failed transfer or inconsistent transfer receipt")
		}
	}
	var result c.QueryResult
	admin.request("POST", data+"/data/query", c.QuerySpec{From: c.Source{SchemaID: model}, Via: &c.LinkTraversal{LinkID: second, Direction: "in", InstanceID: b.ID}, Select: []string{name}, Page: c.Page{Limit: 10}}, nil, 200, &result)
	if len(result.Data) != 1 || result.Data[0].ID != d.ID {
		t.Fatal("reverse traversal did not identify the current whole")
	}
}
